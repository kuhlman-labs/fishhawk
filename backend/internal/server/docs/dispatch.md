# backend/internal/server: Host dispatch, decomposition, stage lifecycle and fix-ups

Split out of `backend/internal/server/README.md` (the index) on 2026-10-29 so concurrent runs stop colliding on one file. Section text is moved verbatim.

## Writer-side anchor intent marker + gate (`operator_visible.go`, #3406)

`issuecomment.activityCategories` is a closed set in another package: an audit category a writer here appends and refreshes the anchor for, but never registers there, renders NOTHING (the #3392 shape). Nothing bound the writer's intent to that registration, so `(*Server).notifyOperatorVisible(ctx, runID, category)` is the explicit marker — "I appended category X and intend the operator to see it on the anchor / status comment." It logs at ERROR naming the category when `issuecomment.RendersActivity` rejects it (runtime defence in depth, checked BEFORE and independent of the notifier nil-guard) and then delegates to `notifyStatusUpdate` unconditionally, so the refresh is byte-identical to a direct call; the rendered-category writers (`acceptance_scenario_retirement_dropped` ×2, `fixup_pushed`, `deployment_rollback_initiated`, `pr_merged`, `pr_closed_without_merge`, `run_revived_on_reopen`, among others) use it, and every existing call-count test on the `pageClassRecorder` fake is unaffected. `notifyStatusUpdate`'s `source` is a call-site TRANSITION tag, never an audit category.

The static gate `operator_visible_gate_test.go` (in-loop via `go test -race ./...`) type-checks this package's non-test files with `go/types` (`importer.ForCompiler(fset, "source", nil)`, one cached check shared by both gate tests, ~25s) and sweeps every call of both helpers. `resolveStringArg` accepts ONLY a string `BasicLit` or an `Ident`/`SelectorExpr` whose `types.Info.Uses` object is a string-kinded `*types.Const` (value via `constant.StringVal`) — a `*types.Var`, parameter, shadowing local, call or concatenation fails closed naming `file:line`; resolution is never by identifier name, and `TestCollectNotifyCalls_ShapeCoverage`'s two-package fixture (literal, in-package const, cross-package selector, local, parameter, field, call, concatenation, conversion, and a SHADOWING row whose local `category` must never resolve to the package const `"fixup_pushed"`) is the counterfactual for that. `TestNotifyOperatorVisibleCategoriesRender` asserts each marked category is admitted by `issuecomment.RendersActivity` AND `audit.IsKnownCategory` (floor 5 sites). `TestNotifyStatusUpdateSourceIsNotAnAuditCategory` asserts no `notifyStatusUpdate` source (outside the delegating call in `operator_visible.go`) is an `audit.KnownCategories` member unless the `auditOnlyStatusRefreshSources` table names it with a per-category reason (floor 30 sites); the table is kept honest by three checks — a key that is now `RendersActivity` fails as STALE (convert the site to `notifyOperatorVisible`, drop the exemption), a key no site references fails as ORPHANED, and a key that is not a Known category fails as inert. Every degrade (parse error, type error, no files, unresolvable argument) is `t.Fatalf`/`t.Errorf`, never a skip. The runtime branch is pinned by `operator_visible_test.go` (unrenderable → ERROR + refresh still fires; renderable → silent + one refresh; nil notifier → ERROR still emitted). Residual, stated: a writer that appends a new category and refreshes with a non-category transition tag is bound by neither half.

## Host dispatch admission and recovery (#6229)

An ordinary launch requires **HTTP 200 and `transitioned:true` on this request**.
`fishhawk_dispatch_stage` and `fishhawk_run_stage` refresh the stage list after
resolution. An unreadable list, a missing target or a dispatched target
stops them before attribution, admission or launch. A later race can still
leave an attribution row. The [marker](endpoints.md#host-dispatch-spawn-marker-host_dispatchgo-1912)
decides admission. A false result can confirm local routing even over an
outstanding hosted submission. It grants no ordinary launch.

- **Queued.** On `409 concurrency_slot_queued` the caller starts no runner.
  A deduplicated waiter polls the same marker with its own nonce and can
  launch once on admission. A received 5xx is transient and neither sets
  nor clears transport-loss evidence. A definite queue clears it. Only
  after transport loss can the waiter use a false response and a fresh
  `dispatched` read with a holding slot and matching nonempty nonce to
  recover its own admission. A clean 500 followed by false can leave even
  that waiter's slot held without a start.
- **Uncertain.** Start with `fishhawk_get_run_status`, `GET /v0/runs/{run_id}`
  and its `/stages` list. Check `runner_kind`, `runner_kind_resolved`, the
  attempt stamp, slot, waiter, original host, `log_path`, active sessions
  and hosted jobs. A process can fail to start or exit before its first
  prompt. Either can leave `dispatched`. A conditional failure report
  can also fail, lose its precondition or leave a terminal winner intact.
  Read back the stage and slot. Wait with `fishhawk_await_stage` while
  activity is possible. Escalate unclear ownership, routing or liveness.
- **Abandoned.** Only consider `fishhawk_reap_stage` after independent
  checks establish a stable, quiescent abandoned attempt. Refresh on a
  race or false result. Follow a restored fix-up back to its review gate.
  Use `fishhawk_retry_stage` for an actual eligible category C failure.
  Check the run, stage and slot even on a handoff error. Hosted work may
  already be dispatched. There is no guaranteed return to a park. Only
  dispatch a fresh eligible local park with stops settled and no competing work.

Never replay a raw marker as recovery. Coordinate upgrades across spawning
sessions. Older sessions and raw clients can still act on false or confirm
local routing. Drive's stale dead-probe recovery (#1955) and the eligible
host dispatcher's one dead-probe respawn per stage and marker epoch
(ADR-104 Q2) cannot fence delayed or cross-host launches. See
[#6234](https://github.com/kuhlman-labs/fishhawk/issues/6234).

## Preview/dev-mode host-dispatch refusal (`devmode.go`, E72.13 / #3500)

#3500: the acceptance agent host-dispatched stages on the PREVIEW fishhawkd
(`scripts/dev preview`), whose spawned runners pushed branches and opened pull
requests on the real forge with the operator's credentials. The controls here
are deliberately identity-independent — the escape did not depend on which
credential the agent held (the preview's fixed Postgres role can mint a
`write:runs` operator token), so nothing below keys on identity.

- **Dev mode IS the presence of a dev surface.** `devModeSurfaces()` returns
  the mounted dev-only surfaces in fixed order (`dev_fixtures` when
  `Config.DevFixtures != nil`, `dev_stub_forge` when `Config.DevStubForge !=
  nil`); `devModeActive()` is `len > 0`. There is no separate flag or env var:
  `scripts/dev preview` mounts both (`FISHHAWKD_DEV_FIXTURES=1` +
  `FISHHAWKD_DEV_STUB_FORGE=1`) and a production deployment mounts neither, so
  the posture cannot drift from the surfaces that define it.
- **Host-dispatch refuses every caller.** `handleHostDispatchStage` checks
  `devModeActive()` FIRST — after the run_id/stage_id parse (a malformed id
  still answers 400) but BEFORE the auth ladder and every dependency guard —
  and answers **403 `host_dispatch_refused_dev_mode`** with `details
  {reason: dev_mode, dev_surfaces: [...]}`. An anonymous caller, an `fhm_`
  token and a `write:runs` operator bearer are refused identically. The stage
  row is never read on that path, so its state is untouched (the regression
  test re-reads it and asserts `awaiting_host_dispatch`, committed state not
  error identity). Because every MCP host-spawn verb (`fishhawk_run_stage` /
  `dispatch_stage` / `run_children` / `drive_run`, the embedded `/mcp` route
  included) calls the marker fail-closed before `cmd.Start`, no runner is
  spawned — that fail-closed behaviour is pre-existing and pinned in
  `backend/internal/mcpserver`, untouched here.
- **Audit row.** `refuseHostDispatchDevMode` appends a `host_dispatch_refused`
  row (`CategoryHostDispatchRefused`, registered in `audit.KnownCategories`)
  on the run chain — ActorKind system, stage-scoped, payload `{reason:
  dev_mode, dev_surfaces, stage_id, subject (the caller's subject or
  "anonymous"), source: host_dispatch}`. Best-effort, mirroring
  `emitHostDispatchAcceptanceAnchor`: a nil `AuditRepo` or a failed append
  WARN-logs and the 403 is still written. Placing the refusal before auth
  means an anonymous caller learns the daemon is in dev mode and causes a row
  to be written; on a dev-mode daemon the credential-less `/v0/dev/*` routes
  already reveal and mutate dev state, and the row is bounded to an existing
  run's chain.
- **`/healthz` `dev_mode: true`** (`handleHealth`, omitempty) advertises the
  posture; **`forge_writes: "deny"`** is stamped on EVERY prompt response
  (`forgeWritesPolicy()`, both `handleGetStagePrompt` and
  `handleGetStagePromptRender`) — a CROSS-MODULE WIRE field mirrored by
  `runner/internal/upload.FetchedPrompt.ForgeWrites` and registered in the
  `wirecontract` `prompt_response` ModeSubset pair, so a tag drift fails
  `TestCrossModuleWireParity`. The runner's pre-spawn gate that refuses on it
  (`runner_failed` reason `forge_writes_denied`, category C) is the sibling
  slice, documented in `runner/README.md`; since E72.16 / #3510 the runner
  ALSO probes the `/healthz` `dev_mode` field once pre-spawn on both launch
  paths, so that gate no longer depends on a prompt fetch (a `--prompt-file`
  launch with a scrubbed env is refused by the probe). Both fields are
  omitted on a production daemon, keeping its wire surfaces byte-identical.
- **MCP-token pin.** `TestHandleIssueMCPToken_ScopesNeverReachHostDispatch`
  pins that the run-bound MCP token — the one token the acceptance sandbox can
  mint via its signing key — never carries `write:runs` or `write:approvals`
  on any stage type, so it cannot reach the marker (#3500 done-means 2).
- **Tests** (`host_dispatch_test.go`): refuses anonymous / `write:runs`
  bearer / each surface alone; nil `AuditRepo` and a failing append still
  refuse; a malformed id still 400s with no row; and the no-dev-surface
  control (`TestHostDispatch_ProductionNoDevSurface_Unchanged`) proves the
  production path still transitions `awaiting_host_dispatch → dispatched`
  with no refusal row. Counterfactual: deleting the `devModeActive()` branch
  answers 200 with the stage `dispatched`.

## Interim host memory hold (`host_dispatch.go`, E85.11 / [#4330](https://github.com/kuhlman-labs/fishhawk/issues/4330))

An optional, default-off dispatch hold on the host-dispatch marker. It is
**INTERIM**: ADR-100's adaptive concurrency controller absorbs it, and #4330
stays open (this is a partial delivery; the first-officer seat half is
remaining scope).

- **Seam.** `Config.HostAdmissionHold` is the package-local interface
  `HostAdmissionHold { Held(now) (bool, reason string); Host() string }`; nil
  (the default) leaves the marker unchanged. fishhawkd wires it only under
  `--enable-ops-monitor --ops-monitor-dispatch-hold` on a `local` deployment,
  with the SAME `*opsmonitor.AdmissionHold` the ops monitor ticker updates
  (`backend/cmd/fishhawkd/README.md` § "Interim dispatch hold"). That hold is
  held while the memory probe reads CRITICAL pressure and reads not-held once
  the ticker has not updated it for 3 × its effective interval, so a dead
  ticker cannot pin admissions shut (`backend/internal/opsmonitor/README.md`).
- **Keyed to the measured host** ([#5619](https://github.com/kuhlman-labs/fishhawk/issues/5619)).
  `Host()` is the label of the host whose memory the hold measured, in the
  marker's `{"host"}` vocabulary (`""` reads as `unknown`). A held hold
  refuses a marker (`hostAdmissionHoldApplies`) when the request's label is
  the measured one, or is `unknown` (a bodyless or pre-#4212 client cannot
  show that it spawns elsewhere), and refuses EVERY marker when the measured
  label is itself unresolved. Both are fail-closed. Any other label is
  admitted, and the marker logs a WARN carrying `stage_id`, `run_id`,
  `measured_host`, `request_host` and `reason`. The label is client-supplied:
  this is a resource guard, not an authorization control.
- **Body.** With the hold wired the optional marker body is parsed even with
  no slot store, so the 400 `validation_failed` body refusals
  (`parseHostDispatchBody`) apply whenever the hold is wired, held or not.
- **Where it fires.** After every eligibility and dependency guard (dev mode,
  auth, runner_kind/executor, terminal run, wave order, post-deploy hold,
  decomposed-parent acceptance), the state switch, the operator per-run
  dispatch hold (`run_dispatch_held`, #5486, above), the decomposed-parent
  fan-in verify hold refusal (#4846, below) and the superseded
  merge-candidate pass refusal (#4811, below), and BEFORE the bare CAS
  or the concurrency slot admission. Only the two admissible arms reach it —
  `pending` (a first plan-stage spawn) and `awaiting_host_dispatch` — so it
  refuses only new admissions, and it commits nothing: no transition, no
  queue row, no slot.
- **Refusal.** `409 host_memory_pressure`, details `{stage_id, state, reason,
  retry: "re-dispatch once the ops monitor clears the condition", host,
  request_host}`; `host` is the measured label (also named in the message) and
  `request_host` the marker's. A plain
  409, not the queued `concurrency_slot_queued`: an MCP slot waiter stops on
  it. Recheck eligibility after the condition clears.
- **What it never touches.** The already-`dispatched` arm returns before
  the hold is consulted. It grants no new admission and kills no work.
- **Tests** (`host_dispatch_test.go`):
  `TestHostDispatch_HostMemoryHold_RefusesBothAdmissibleArms` (a held hold on a
  `pending` and on an `awaiting_host_dispatch` stage: 409 with reason + retry,
  and the re-read stage is unchanged — committed state, since with the check
  deleted the CAS moves it to `dispatched`), `…_NotHeldAdmits`,
  `…_NilIsDefault`, `…_AlreadyDispatchedUntouched` (the hold is not even
  consulted) and `…_PrecedesSlotAdmission` (a grouped implement stage: a held
  hold never calls `concurrency.Store.Admit`; the not-held control does).
  Host keying (#5619): `…_MeasuredHostHeld`, `…_OtherHostAdmitted` (200,
  committed `dispatched`, the WARN), `…_UnlabelledMarkerHeld`,
  `…_UnresolvedMeasuredHostHoldsEvery`, `…_InvalidBodyRefused` (400 with no
  slot store, state unchanged) and `…_OpsMonitorTickerEndToEnd` (a real
  `opsmonitor.NewAdmissionHold` turned held by a real ticker tick).

## Operator per-run dispatch hold (`run_dispatch_hold.go`, E110.50 / [#5486](https://github.com/kuhlman-labs/fishhawk/issues/5486))

An operator hold that parks every NEW host dispatch of a run and of every run
below it in its lineage, so a decomposition wave cannot be spawned in the
same tick its predecessor integrates.

- **Verb.** `POST /v0/runs/{run_id}/dispatch-hold` `{"action":
  "set"|"clear"|"renew" (default set), "reason": string, "until_merged"?:
  [string], "expires_in_minutes"?: int, "evidence_paths"?: [string],
  "episode_sequence"?: int}` (MCP `fishhawk_hold_dispatch`; the #5714 members
  and rungs are in "Watch-set holds, expiry, renew and supersede" below). Rungs, each decided before any write: 401
  `authentication_required`, 403 `run_token_forbidden` (a run-bound agent
  token), 403 `insufficient_scope` (no `write:runs`), 400 `validation_failed`
  (non-UUID run id, unknown action, unknown field or trailing content, a
  trimmed reason empty or over 1000 bytes, or an `until_merged` that is null,
  empty, over 10 entries, holds a ref that is neither a run UUID nor a PR
  number `#123` / `123`, or rides on `clear`), 503 `dispatch_hold_unavailable`
  (no run or audit repository, or the audit repository lacks
  `audit.GuardedChainAppender`: set and clear fail closed rather than append
  unguarded), 404 `run_not_found`, 409 `run_terminal` (set on a terminal run;
  clear is always allowed), 422 `until_merged_target_invalid` (below), 500
  `dispatch_hold_failed` (a read or the append failed; nothing written). A set
  first runs the write-capable own-episode `until_merged` evaluation
  (`evaluateOwnUntilMerged`), so an episode whose release is due but not yet
  committed is auto-cleared BEFORE the own-state pre-check and the set lands
  as a fresh episode (200 `changed:true`), rather than being skipped as
  already held and then lost to the post-act read's auto-clear. A set while
  still own-held is a 200 `changed:false` no-op (an `until_merged` on it is
  NOT applied: clear and re-set to change the release condition), as is a
  clear while not own-held; a clear runs no pre-evaluation. The 200 body
  carries the EFFECTIVE hold after the act, so a clear on a child that still
  inherits a parent's hold says which run to clear. Tier: `requireRunAccount(memberWrite)`; a delegated operator-agent
  token is admitted (a hold grants no gate act), and a host-dispatcher token is
  refused by its route allowlist.
- **State: episodes (#4762).** No column and no migration. The run's OWN
  chain carries `run_dispatch_hold_set` (payload `{action, reason, actor,
  until_merged?}`) and `run_dispatch_hold_cleared` (payload `{action, reason,
  actor, clears_set_sequence}`) rows. `deriveRunDispatchEpisode` is the pure
  derivation: the latest set row S is the active episode unless a cleared row
  stamped `clears_set_sequence == S.sequence` ends it, or a LEGACY cleared row
  (no `clears_set_sequence`, written before #4762) is newer than S
  (latest-wins, so old chains read unchanged). A clear stamped for an older set
  never ends a newer one. Set and clear commit through
  `AppendChainedGuarded`, the guard re-deriving the episode under the run-row
  lock: a set refuses when the run is already own-held, so concurrent sets
  produce ONE set row; a clear is stamped with the set row it OBSERVED and its
  guard refuses when that episode already ended or a newer set landed, so **a
  clear releases the episode it observed** and never a newer one (200
  `changed:false`, `dispatch_hold` naming the newer hold). This replaces the
  pre-#4762 latest-wins clear. The set row's actor is the full authenticated
  subject (a watch seat is `watch/<repository>`).
- **Release condition: `until_merged`** (`run_dispatch_hold_until_merged.go`).
  A set may name up to 10 targets: run ids, or PR numbers in the held run's
  repository. The list is resolved at set time and recorded on the set row as
  `[{ref, run_id, pr_number?}]`. A PR ref resolves through a newest-first scan
  of at most 500 runs of the repository (the same account) to the NEWEST run,
  in any state, whose PR URL carries that number and project path; a PR whose
  run is older than the bound, or that has no Fishhawk run (an
  operator-authored PR), is refused `no_run_for_pr_in_repository` (name the run
  id instead). Every target must match the held run's account and repository;
  a missing, cross-account or other-repository target answers the IDENTICAL
  `not_found` detail. Refusals answer 422 `until_merged_target_invalid` with
  `details.targets[] = [{ref, run_id?, reason, remedy}]` and write nothing:
  `not_found`, `no_run_for_pr_in_repository`, `lineage` (the held run itself,
  an ancestor or descendant within 8 hops, or a sibling slice sharing its
  DecomposedFrom parent: the hold would never release), `decomposition_child`
  (the remedy names the parent run, whose consolidated PR carries the merge),
  `cannot_merge` (the target is already unsatisfiable, for a run ref and a PR
  ref alike), and `already_merged` only when EVERY target already merged
  (nothing to wait for). An already-merged target among pending ones counts as
  satisfied and reads `merged`. Duplicates resolving to the same run collapse.
- **Evaluation.** Per target, in order: `merged` when the run's own chain
  carries `pr_merged`, `post_merge_observed` or `merge_observation_recorded`
  (`runPRObservablyMerged`; checked first, so a cancelled run whose PR merged
  still counts); `unsatisfiable` only on positive evidence: the run is
  cancelled (`run_cancelled`) or failed (`run_failed`), or its latest
  `pr_closed_without_merge` row is newer than its latest
  `run_revived_on_reopen` row (`pr_closed_without_merge`, read whatever the
  run's state); `pending` otherwise, including a succeeded run with a PR and
  no close row; `unknown` when a read fails (the hold stays). Unsatisfiable is
  not sticky: a revive re-evaluates as pending. The episode releases only when
  EVERY target merged.
- **Release and notices.** `resolveRunDispatchHold` is WRITE-CAPABLE: for each
  run on the ancestry walk whose own episode carries `until_merged` it
  evaluates the condition; when satisfied it appends, through
  `AppendChainedGuarded` (guard: the episode is still active),
  `run_dispatch_hold_cleared {reason: until_merged_satisfied, actor:
  system:dispatch-hold, clears_set_sequence}` (actor kind system), so
  concurrent evaluations and a racing manual clear produce exactly one cleared
  row per episode. For each unsatisfiable target it appends one guarded
  `run_dispatch_hold_until_merged_unsatisfiable {set_sequence, target_run_id,
  target_ref, target_pr_number?, reason}` per (set_sequence, target), and the
  hold STAYS set. After any append attempt it re-derives the episode (at most 3
  passes), so a clear plus a re-set racing in returns the NEWER hold from the
  same evaluation. A committed notice fires the page DETACHED (a goroutine in
  `bgHoldNotices`, 30 s budget, drained at shutdown), never inline on a read or
  marker path. Without the guarded capability the resolver writes nothing
  (WARN) and the hold stays. Writers: the host-dispatch marker guard, the
  verb's post-act read, `GET /v0/runs/{id}` for an authenticated
  account-authorized caller, the campaign status `awaiting` block for a
  `campaignRefreshAccess` caller, and the merge-observation sweep in
  `pullrequest_review_events.go`. `projectRunDispatchHold` is the PURE variant
  (same derivation and evaluation, never appends or pages; a due release reads
  `until_merged_satisfied: true`): the ADR-151 watch status, an anonymous or
  other-account read and every other no-write path use it. The projection adds
  `until_merged` (`[{ref, run_id, pr_number?, state, reason?}]`),
  `until_merged_unsatisfiable` and `until_merged_satisfied`. The marker's 409
  details are unchanged and carry no target list. A system release of a
  WATCH-PROTECTED episode (expired, `until_merged_satisfied`, superseded) owes
  the mandatory notice below (#5714); a release of any other episode sends
  none.
- **Known limits, each with the manual-clear remedy** (`fishhawk_hold_dispatch`
  action `clear`): merge evidence attaches to the NEWEST run carrying a PR URL
  (`findRunByPullRequestURL`), so a target whose PR later gains a newer run may
  never see its own `pr_merged` row and never self-release; a review-less
  target has no merge reconciler, so its merge is seen only when a webhook or
  `record-merge-observation` writes the evidence; cancel and fail transitions
  are not swept, only read on the next write-capable read (the read backstop);
  the `record-merge-observation` verb, the ADR-036 implement-review hold and
  the members hold are not swept either (the latter two return before
  `pr_merged` is written; the reconciler re-poll that writes it runs the
  sweep). A **reopen without a revive row**: a live review-less target whose PR
  is closed and then reopened stays unsatisfiable until it merges, because only
  a `run_revived_on_reopen` row clears the close evidence; clear the hold by
  hand, or revive the target. A mutual hold (A until B merges, B until A
  merges, across lineages) is not detected. A target older than the 500-run PR
  scan must be named by run id.
- **Ancestry.** `resolveRunDispatchHold` checks the run, then walks
  `runParentID` (DecomposedFrom, else ParentRunID) up to
  `maxCampaignAncestorDepth` (8) hops; the first held run wins and
  `inherited` is true when it is an ancestor. A missing ancestor, a cycle or
  the depth bound stops the walk with a WARN naming the run and decides on the
  runs read so far (a hold is only ever placed through a readable run, and
  failing closed would wedge a broken lineage with no remedy). Any other read
  error is returned. With no `AuditRepo` the resolver is inert. The walk reads
  every ancestor whatever the caller can see, and records the held run on the
  payload (`heldRun`, never serialized) so each render site can redact
  (**Visibility**, below); visibility never changes the walk or the decision.
- **Marker placement.** `guardRunDispatchHold` runs right after the marker's
  state switch (the idempotent `dispatched` arm is exempt, so in-flight work is
  never touched) and BEFORE the fan-in verify hold, the superseded-pass
  settle, the host memory hold, the campaign dispatch hold and the CAS / slot
  admission, for every stage type. A hold answers a plain `409
  run_dispatch_held` (details `run_id, stage_id, held_run_id, inherited,
  reason, held_by, held_at, audit_sequence`; for an inherited hold whose
  ancestor the caller could not GET, exactly `run_id, stage_id, held,
  inherited` with `runDispatchHeldRedactedMessage`, which names no ancestor
  and carries no reason), so an MCP slot waiter re-POSTing
  the marker stops (#4826) and its stale queue row stops counting after
  `concurrency.QueueTTL`. A resolver read error answers `500
  dependency_check_failed` (fail closed).
- **No override.** There is no per-dispatch bypass flag: the audited clear is
  the explicit operator override, so every bypass is on the chain.
- **Reads.** `GET /v0/runs/{run_id}` projects `dispatch_hold` (own or
  inherited) for a non-terminal run, or `dispatch_hold_unavailable` on a read
  error (the read still answers 200; the marker re-checks fail closed). The
  hold is projected through `forViewer` first (**Visibility**, below). For a
  run-bound `mcp:run:` caller a VISIBLE INHERITED hold's `reason` and `held_by` are
  emptied (they come from another run's chain), and `until_merged` /
  `until_merged_unsatisfiable` are emptied on an own or inherited hold (they
  name other runs). `run_dispatch_hold_set` and
  `run_dispatch_hold_until_merged_unsatisfiable` are withheld WHOLE from
  run-bound audit reads (per category, no payload decode);
  `run_dispatch_hold_cleared` stays run-bound readable (no target ids). Since
  #5714 a run-bound caller also gets `setter`, `evidence_paths` and
  `expires_at` blanked on an own or inherited hold, and
  `run_dispatch_hold_renewed`, `run_dispatch_hold_notice` and
  `run_dispatch_hold_delay_escalated` are withheld whole (interim under
  ADR-106; see "Watch-set holds" below). The
  campaign status `awaiting` block attaches it for a readable caller and reads
  `human`/`dispatch_held` for a block waiting on a dispatch or on its
  children; a running stage keeps `in_flight`.
- **Visibility (#6198, `run_dispatch_hold_redact.go`).** Each render site
  passes the walked hold through `forViewer(visible)`. An own hold, and an
  inherited hold whose held run `visible` admits, render byte-for-byte as
  before; any other inherited hold (a hidden ancestor, or an unknown held run)
  renders as exactly `{"held":true,"inherited":true}`
  (`redactedInheritedDispatchHold`, OpenAPI `RunDispatchHoldRedacted`).
  `forViewer` never returns nil for a non-nil hold, so redaction never drops
  the hold. The rule is "could this caller GET the ancestor directly"
  (`requestHoldViewer`): a watch seat needs the EXACT account (an untenanted
  ancestor is not the seat's) and the seat's repository, as `fenceWatchRun`
  decides, and a watch subject with no seat sees nothing; every other caller
  needs `enforceAccount` ownership (`watchRowVisible`) plus the request's
  repository filter, resolved lazily once per viewer, and a resolution or
  evaluation fault reads hidden. Surface inventory:
  - `GET /v0/runs/{run_id}` `dispatch_hold`, the marker's 409
    `run_dispatch_held` details and message, the hold verb's post-act 200
    `dispatch_hold`, and the campaign status `awaiting.dispatch_hold`
    (`campaignItemAwaitingForStatus`, one viewer per request): the request
    rule above.
  - Watch status `runs[].dispatch_hold` and `items[].awaiting.dispatch_hold`:
    the watch composer's `runRowVisible` (the same rule for a seat). The
    `dispatch_hold_until_merged` `unavailable` entries come from the
    PROJECTED hold on both watch paths, so a hidden ancestor's unknown target
    names nothing. A redacted hold is still a hold: the run never reads
    stranded.
  - Watch `plan_gate`: presence only. It keeps the UNREDACTED hold to decide
    suppression and renders no hold field.
  - Campaign and watch `awaiting`: a redacted hold leaves the classification
    alone (a `gate_approval` or `in_flight` block keeps its reason, and
    `plan_gate` stays suppressed); a `dispatch_held` block's `next_step` is
    the inherited-hold wording, which names no ancestor.
  - Host dispatcher refusal detail (stored in the heartbeat's `run_refusals`
    and re-served by the watch status) and the MCP overlay's `next_step`:
    never name an inherited hold's ancestor, reason or holder, whatever the
    dispatcher can see; a legacy or unrecognized detail is rendered with the
    generic inherited wording (`backend/internal/mcpserver/README.md`).
  - Hold verb refusals render no ancestor hold field, but not every one is
    confined to the run's own chain: a watch `set` / `renew` consults the
    run's campaign ancestry (`watchHoldLineage`,
    `run_dispatch_hold_watch_policy.go`), so its `watch_hold_hotfix_item`
    refusal returns the `campaign_item_id` of a hotfix item found on an
    ANCESTOR's campaign link; the `until_merged` `decomposition_child`
    target refusal's remedy names the target's parent run
    (`run_dispatch_hold_until_merged.go`). Both are named residuals below.
    The campaign hotfix's host-dispatch refusal (`campaign_dispatch_hold.go`)
    names the holding campaign's hotfix item and the refused item under the
    campaign-account rule, never a run id.
  - `GET /v0/runs` (the list): no hold read. Run-anchored hold notices: the
    held run's own chain only.
  - Watch-set `setter.delay_key` (#6201 C1): outside a campaign it is
    `lineage:<topmost ancestor run id>`, so an OWN hold of a visible run can
    name a hidden root. `forViewer` projects it on every hold it passes
    through (`projectHoldLineage` / `projectHoldSetter`,
    `run_lineage_redact.go`): an id other than the held run's own is kept
    only when the request's lineage viewer admits it, else it renders as
    `[redacted run]`. Every hold render passes the request's viewer (D108
    R1): GET run, the hold-verb echo, the host-dispatch hold guard, watch
    status and campaign status, so a visible root reads the same everywhere;
    a site passing no viewer would keep only the held run's own id (fail
    closed). The MCP mirror renders the server's projected value.
  - The operator-typed hold `reason` (D115 H1) and the scope-amendment
    decision echo (D115 H2: the decision's 200 `reason` / `decision_reason`
    and the 409 `amendment_lapsed` `details.decision_reason`) are projected
    through the request viewer's text rule (`projectText`, keyed to the
    held / amendment run's own id; `projectAmendmentText` for amendments).
- **Run lineage visibility (#6201).** The run's own lineage links use the
  same direct-GET rule (`requestRunViewer`, which `requestHoldViewer` wraps,
  so the two cannot drift):
  - Lineage projection (`runLineageViewer`, `run_lineage_redact.go`):
    `parent_run_id` and `decomposed_from` are serialized only when the viewer
    admits the linked run; a rejected, missing or unreadable target is
    omitted and flagged `parent_run_id_redacted` / `decomposed_from_redacted`
    (absent = no link, id = visible link, flag = link outside visibility).
    A redacted `decomposed_from` also withholds `slice_depends_on` and
    `lineage_complete`. `include=dispatch_budget` blanks `override_run_id`
    when it names another run the viewer rejects (status stays exempt). A
    visibility REJECTION on a successful read answers 200 redacted; an
    ancestor read ERROR that reaches `include=campaign_link` keeps its
    fail-closed 503 (C4). The list projects links per row with page
    membership unchanged (a listed row can be another row's redacted link),
    one memoized `GetRun` per distinct off-page ancestor. Every `runResponse`
    site goes through the viewer: GET, the list, and the create / replay,
    cancel, recover (three), redrive, revive and campaign start-item echoes;
    `toRunResponse` has exactly one caller. `GET
    /v0/runs/{run_id}/scope-amendments` replaces every run uuid the viewer
    rejects in `reason` / `decision_reason` with `[redacted run]` (the
    recovery reasons embed the parent id); watch status
    `pending_amendments` and the campaign pending-amendments read (and so
    campaign status) project the reason the same way (D108 R3). That text
    projection is BOUNDED: more than 8 distinct foreign uuids in one text
    redact them all unread, a response spends at most 32 memo-miss reads on
    text (ONE viewer per response: watch status shares its viewer across the
    top-level `pending_amendments` and every campaign's, D108 F6), and one
    unverifiable id (a run read error, a repository-visibility or role
    store error, D108 F2, or the spent budget) redacts every foreign uuid of
    that text. A watch-set `setter.delay_key` is
    projected ONLY in its `lineage:<root run id>` form, through the
    request's viewer at every hold render (GET run, the hold verb echo, the
    host-dispatch hold guard, watch status, campaign status), so a visible
    root reads the same everywhere; `campaign:<campaign id>` is verbatim and
    never looked up (D108 R1).
  - Review points (the gate view, `GET /v0/runs/{run_id}/concerns`, the run's
    `concerns` block and the attention queue), the attention queue's scope
    request reasons and parked questions, and the gate view's crew messages and
    consults go through `projectRunIDs`. It decides per id: only the id of an
    existing run the viewer rejects reads `[redacted run]`, and the ids of
    stages, review points and anything else that names no run stay. An
    unreadable id, or one past the 32 memo-miss reads of the response, is
    replaced too; the first one past the limit is logged. Settled points and
    items that the response leaves out cost no lookup, nor does a field that it
    doesn't show. The part of a shown text that is cut off does. The lookups go
    in the order in which a person needs the texts: in the gate view the open
    points, their history, the waive proposals, the settled points, the
    precedents, the crew messages and the consults; in the queue the commands of
    the requests shown, the reviewers' text, the rest of the requests and the
    other texts. The rule: what a person, an agent or a reviewer
    writes for people goes through the filter, also a reviewer's `severity`,
    `category`, `settled_ref` and `resolution`. The queue's captain
    requests and the literals of unmet assertions, the gate view's and the run's
    precedent excerpts, and the run's `all_stop` and delegation reasons go
    through it too, and so do a precedent's outcome and its copy in the summary,
    because a merge verdict is free text.
    `TestRunIDsInReviewText_EveryField` counts the unfiltered text fields of
    these four reads, so a new one needs a decision there.
  - Audit read-time projection (`run_lineage_audit_redact.go`): the non-chain
    `GET /v0/runs/{run_id}/audit` and every `GET /v0/audit` page (the MCP
    `recent_audit` read) rewrite response copies, never stored rows.
    Hidden-id CONFIDENTIALITY is per entry and never page-dependent (D108
    R2): no hidden id's redaction depends on another row of the page, so a
    category filter or a page boundary cannot reveal one. RETENTION of a
    visible non-ancestor run id in prose is budget-dependent (D108 F5): the
    response shares one text lookup budget (32 memo-miss reads), and once
    it is spent an unchecked id reads `[redacted run]` (over-redaction);
    exhaustion always redacts and never reveals. One helper
    (`resolveLineage`: visible / hidden / deleted / unverifiable) decides
    every id. A uuid under a lineage key (`parent_run_id`, `decomposed_from`,
    `decomposed_from_run_id`, root / lineage / ancestor ids, a
    `lineage:`-form `delay_key`; case-insensitive) is kept only when the
    viewer admits THAT id, the entry's own run included, so a deleted
    parent, a grand-ancestor or a root is judged on its own; an exact value
    becomes `<key>_redacted: true` (`plan_reused_from.parent_run_id` →
    `parent_run_id_redacted: true`). A uuid in PROSE is kept only when the
    viewer admits it as a run (the bounded text rule above), so a deleted
    parent named only in a reason redacts on its own page; a non-run uuid in
    prose (a stage or concern id) also reads `[redacted run]` there. A
    BARE uuid value under a free-text key (`reason`, `detail`, `message`,
    `note`, `error`, `summary`, ...) takes the same value check as prose
    (D108 F3: a reason that is only a deleted parent's id redacts read
    alone). Under an identifier key (`stage_id`, `run_id`, `duplicate_of`,
    `concern_ids`, ...) it is redacted only when it is a hidden ancestor of
    the entry's run, so consumers still correlate by id. This covers the
    `plan_reused_from`,
    `ci_failure_retry_dispatched` and child-cancel rows that copy the parent
    id onto the child's chain. The fixed envelope
    `{"redacted":true,"reason":"lineage_unverifiable"}` replaces the payload
    (whatever it names, a uuid-free one included) when the entry's run
    cannot be loaded, when the ancestor walk meets any read error but
    not-found (a deleted ancestor is a terminal hidden link) or still has a
    frontier at 16 hops, when a lineage-key id is unverifiable, and on an
    undecodable payload (decoded before any uuid check, so a malformed
    uuid-free payload too, D108 F4) or a re-marshal failure; never the
    original. Each
    distinct entry run costs one `GetRun` per response, shared with the
    global feed's repository filter.
  - Host dispatcher `parent_unreadable` (D108 R4): the refusal detail is
    the code only, never the parent id (the dispatcher may see a parent its
    readers cannot). The MCP overlay and REST watch status also replace a
    pre-upgrade dispatcher's detail with the code.
    Named residuals: `chain=true` (behind `read:audit`, refused to run-bound
    subjects) and the JSON export `GET /v0/audit/export` stay byte-complete
    for hash verification; a projected payload no longer hashes to its
    `entry_hash`. `export.csv` truncates `payload_summary`, so it is not
    hash-complete either.
  - Watch stranded `since`: `latestHoldClear` folds an ancestor's
    `run_dispatch_hold_cleared` rows only when `runRowVisible` admits that
    ancestor; the walk continues past a hidden one, so a visible
    grand-ancestor's clear still counts.
  - Other surfaces carrying lineage, with their disposition:
    `restartBlocker.parent_run_id` (`restart_blockers.go`, `GET
    /v0/restart-blockers`): account-filtered on the child, the parent is the
    actionable `run_children` target; cross-account case is a residual.
    `merge_candidate_pass.go` `headOfLineWireRefusalBlocker`,
    `merge_overlap_guard.go` `mergeOverlapBlocker` and `scope_overlap.go`:
    blocker payloads naming OTHER runs and their `decomposed_from` under
    their own contracts (withheld from run-bound subjects, operator-gated);
    unchanged. Consolidate and integrate-wave `not_a_decomposed_parent`
    refusals (`consolidate.go`) return `details.decomposed_from`, and the
    `until_merged` `decomposition_child` remedy names the target's parent:
    residuals (the caller names the run itself, but its parent may still be
    outside the caller's visibility). The watch-set hotfix refusal
    above is a residual of the same kind. Watch-status rows carry no lineage
    field. The run-bound prompt's `decomposed_from_run_id` is the runner's
    own stage. `campaign_link` names campaign and item ids under the
    campaign-account rule, never a run id. These residuals are for one
    operator-filed follow-up (restart blockers, refusal details, the
    mixed-version guard).
  - MIXED VERSIONS, a deploy-ordering GATE: an older `fishhawk-mcp` or CLI
    ignores `*_redacted`, so its lineage-keyed guards (cancel decomposition
    refusal, unbound-local-child refusal, no-PR implement guard, lineage-lock
    probe, CLI shared-branch routing) see "no lineage" and open. Before
    serving tenanted runs from the new server, rebuild `fishhawk-mcp` and the
    CLI with it (`scripts/dev`), reconnect every MCP session, and confirm the
    running version with `scripts/dev`'s version check (a version-returning
    tool call reports the new GitSHA). In the default local deployment the
    runs and the operator token are untenanted, so no link redacts there.
- **Untrusted text.** The reason is operator free text. It is rendered only as
  a data field (`details.reason`, `dispatch_hold.reason`); no message and no
  `next_step` embeds it.
- **Accepted risks.** Any `memberWrite` caller can clear a hold that is NOT
  watch-protected (the audit row records the actor); a watch-protected episode
  needs the clear authority below (#5714). There is a one-marker window between the guard's read
  and the CAS: a set that lands in it admits that one marker.
- **Tests** (`run_dispatch_hold_test.go`): `TestRunDispatchHold_*` (set/clear
  audited, one row per refusal rung with a committed-chain read, no-op
  idempotency, inherited clear, the end-to-end parent-holds-child-marker
  test over HTTP, the episode tests: concurrent sets one episode, a manual
  clear racing a re-set, the observed-sequence stamp, legacy latest-wins, the
  fail-closed 503 without the guarded append),
  `TestResolveRunDispatchHold_Ancestry`, `TestHostDispatch_RunDispatchHold*`
  (every stage type, the decomposed child, clear readmits, read fails closed,
  the queued waiter refused before Admit, the dispatched arm unaffected);
  `TestUntilMerged_*` (`run_dispatch_hold_until_merged_test.go`: request
  shape, every target refusal, PR-ref resolution, the evaluator modes,
  auto-clear, raced episodes, concurrent evaluations, the detached page, the
  pure projection); `TestRunDispatchHoldPG_*` (`run_dispatch_hold_pg_test.go`,
  the real run-row lock); `TestGetRun_DispatchHold` (`runs_get_test.go`);
  `TestCampaignItemAwaiting_DispatchHeld` (`campaign_item_awaiting_test.go`).
  Visibility (#6198): `TestRunDispatchHoldRedaction_*` and
  `TestRequestHoldViewer_*` (`run_dispatch_hold_redact_test.go`: one per
  hidden mode, account, repository, visibility fault, seat account, seat
  repository, run-bound, plus the visible and own-hold no-over-redaction
  cases on GET, the marker and the verb); the watch and campaign surfaces in
  `watch_status_dispatch_hold_redact_test.go` and
  `campaign_item_awaiting_test.go`; the OpenAPI oneOf in
  `TestOpenAPI_RunDispatchHoldRedactedShapeDocumented`
  (`run_dispatch_hold_openapi_test.go`). Carried into #6201:
  `TestRunDispatchHoldRedaction_VerbSeatPostActUntenantedAncestor` (a seat
  holding `write:runs` reaches the post-act render),
  `TestRunDispatchHoldRedaction_RoutedRoleFaultRedacts` (through
  `s.Handler()` with a session cookie), the strengthened
  `TestRunDispatchHeldRefusal_ReadBackThroughWatchStatus` and the isolated
  own-detail arms of `TestObserveHostDispatch_RunDispatchHeldInheritedNextStep`
  (`backend/internal/mcpserver`). Lineage (#6201): `TestRunLineageRedaction_*`
  (`run_lineage_redact_test.go`), `TestRunLineageAuditRedaction_*` and
  `TestOpenAPI_RunLineageRedactionDocumented`
  (`run_lineage_audit_redact_test.go`),
  `TestWatchStatusDispatchHoldRedaction_StrandedSinceIgnoresHiddenAncestorClear`
  and `_OwnHoldDelayKeyHiddenAncestor`, and
  `TestRunDispatchHoldRedaction_VerbEchoOwnHoldDelayKeyHidden`.

### Watch-set holds, expiry, renew and supersede (E116.5 / [#5714](https://github.com/kuhlman-labs/fishhawk/issues/5714), ADR-151 D2(a))

The Officer of the Watch may set a run dispatch hold on any run of its
repository (ADR-151 D2(a)). #5714 adds the rules that bound it, plus an
expiry, renew and an episode compare-and-swap for every hold. Shared
vocabulary: `run_dispatch_hold_watch.go`; policy:
`run_dispatch_hold_watch_policy.go`; notices: `run_dispatch_hold_notice.go`;
bounded delay: `run_dispatch_hold_delay.go`; sweep:
`run_dispatch_hold_watch_sweep.go`. No migration: payload keys and four
INTERNAL categories only.

- **Setter.** Every new set row stamps `setter`: `{kind: watch, subject,
  seat_id, seat_generation, delay_threshold_minutes, campaign_id?,
  delay_key}` for a watch seat, else `{kind: operator|human, subject}`. A
  legacy row (no `setter`) reads as `operator`. An episode is
  WATCH-PROTECTED when its setter is a watch, or when it carries
  `supersedes_watch_set_sequence` (a supersede of a watch episode).
- **Expiry (any hold) and lapse by derivation.** A set may carry
  `expires_in_minutes` (1..1440); the row records `expires_at`. The EFFECTIVE
  expiry is the newest `run_dispatch_hold_renewed` row stamped
  `renews_set_sequence == S`, else the set's `expires_at`. At `effective
  expiry <= now` the episode LAPSES BY DERIVATION: the derivation reads it as
  inactive, so the marker, the host dispatcher and `GET /v0/runs/{id}` stop
  enforcing it with no write. A write-capable caller then records the guarded
  system release `run_dispatch_hold_cleared {clears_set_sequence S, release:
  expired, actor: system:dispatch-hold}`; the guard requires, under the
  run-row lock, that S is still the latest set with no clear and that its
  effective expiry (renewals re-read) is still `<= now`, so a release racing a
  renewal ends nothing. Release callers: every caller of the shared
  write-capable evaluator (`evaluateOwnUntilMerged`): the marker, the verb,
  `GET /v0/runs/{id}` for an authorized caller, the campaign `awaiting` block,
  the merge-observation sweep and the watch-hold sweep. Terminal runs are not
  skipped.
- **Renew.** `action: renew` with `expires_in_minutes` (required;
  `until_merged` and `evidence_paths` refused) REPLACES the active episode's
  effective expiry with `now + N` and appends `run_dispatch_hold_renewed
  {renews_set_sequence, reason, expires_at, actor}`. Refusals (nothing
  written): 409 `dispatch_hold_not_renewable` (no active episode, or one with
  no expiry), 409 `dispatch_hold_expired` (lapsed), 409
  `dispatch_hold_reason_not_fresh` (the trimmed reason equals the set reason
  or any earlier renewal's), 409 `dispatch_hold_renew_shortens` (`now + N`
  before the current effective expiry). The guard re-checks lapse, freshness
  and shortening under the lock. Replace-from-now, the no-shorten 409, the
  1..1440 bound, the 20 x 512-byte evidence bound, the 2-minute settle and
  lease and the 5 notice attempts are approver-accepted plan choices (#5714
  Q5).
- **Episode CAS.** `episode_sequence` (clear and renew; refused on set; must be
  positive) names the episode the caller observed. When another episode is
  current the act records nothing: 200 `changed:false` naming the current
  hold. The watch MUST pass it on clear and renew (400 otherwise).
- **Watch admission.** When the caller is a watch seat (`watchSeatFrom`), a
  set needs a release condition, `expires_in_minutes` or `until_merged` (422
  `watch_hold_release_condition_required`), then evidence, `until_merged` or
  `evidence_paths` (422 `watch_hold_evidence_required`), then a resolved
  lineage (`watchHoldLineage` over `resolveCampaignAncestry`): 503
  `watch_hold_lineage_unavailable` (no campaign repository), 409
  `watch_hold_lineage_unresolved`, 409 `watch_hold_hotfix_item` (any item on
  the lineage is a hotfix; re-checked on renew). One campaign gives
  `delay_key campaign:<id>`; a run whose lineage reaches items of MORE than one
  campaign uses the NEAREST campaign item (the first `resolveCampaignAncestry`
  returns) as its single key (#5714 Q6); a run outside every campaign is
  ADMITTED with `delay_key lineage:<root run id>` (ADR-151 D2(a) admits any
  run of the repository). A seat with no verifiable delay threshold fails
  closed (503 `watch_seat_unverifiable`). After the newest HUMAN clear of a
  watch-protected episode the watch may set ONE new episode
  (`watch_hold_reset_limit` otherwise) whose reason differs from the cleared
  episode's set and renewal reasons (`watch_hold_reason_not_fresh`). The watch
  clears or renews only episodes its own seat generation set (403
  `watch_hold_not_owned`). Every watch act commits under the seat's live lock
  (`commitWatchHoldAct` over `WatchSeatRepo.WithLiveSeat`): a seat retired
  between authentication and commit gets 401 `watch_seat_retired` and nothing
  is recorded.
- **Clear authority** (`dispatchHoldClearAuthority`). A non-watch clear or
  renew of a watch-protected episode needs it. An agent subject is refused
  before any read. CREDENTIAL GATE: every human leg needs a token holding
  `write:approvals`, or a cookie session; otherwise 403
  `dispatch_hold_clear_forbidden` with `details.required_scope:
  write:approvals` (the verb itself needs only `write:runs`). Legs, in order:
  (1) the SITTING CAPTAIN, met only when the record's subject is the caller,
  the record is identity-verified and the caller's credential is
  forge-verified (`identity.ForgeVerifiedCredential`); a nil captain reader is
  a permanent unconfigured leg (403 with a remedy, never 503), a read error a
  transient one; (2) each APPROVAL GATE of the held run's cached spec, met only
  when EVERY declared leg passes (members, `min_permission`, `member_of`, the
  legacy approvers list, and `not`: `not: author` refuses the change author,
  skips the check when no author is on record and marks a read error
  transient as `not:author_unavailable`. Any human passing the credential
  gate meets a count-only gate); (3) CAPTAIN TIER via
  `classifyRepoRule` (crew.md § "Captain record"), mapped outcome by outcome; a
  Trivial tier admits unverified EXCEPT when the rule that tier folded (the
  default branch's, from the same single read) declares any
  `approvals.members` gate. No run's spec decides that exception, and an
  unreadable rule fails closed. Result: admitted (stamped
  as `authority {kind, basis, unverified}` on the row), 403
  `dispatch_hold_clear_forbidden` / `dispatch_hold_renew_forbidden` with the
  remedy, or 503 `dispatch_hold_clear_unevaluable` ONLY when nothing admitted
  and some leg was transient (nothing recorded). Each 403 appends ONE
  deduplicated `run_dispatch_hold_clear_refused {set_sequence, setter_kind,
  actor, code, action}` per (set_sequence, actor, code). **Accepted
  trade-off (#5714 Q9):** on a repository whose rule declares no `members`,
  `min_permission` or `member_of` the captain tier is TRIVIALLY met, so any human with `write:approvals` or a
  session may clear a watch-protected episode.
- **Supersede.** A non-watch set while the active episode S is watch-protected
  does not no-op: it appends S2 `{setter operator|human,
  supersedes_watch_set_sequence: S}` (guarded on S still active and still
  watch-protected), then a guarded system clear of S `{release: superseded,
  superseded_by_set_sequence: S2}`. The run stays held throughout. S2 may carry
  `expires_in_minutes` or `until_merged` ONLY when the caller passes the clear
  authority (else 403 `dispatch_hold_supersede_forbidden`, one `clear_refused`
  row with `action: supersede`, and S still binds; a 503 records nothing).
  **Disclosure (#5714 Q9): a supersede without the clear authority creates an
  INDEFINITE, clear-protected operator episode. S2 inherits S's clear
  protection and has no expiry and no `until_merged`, so the agent that set it
  can neither clear nor shorten it; only an authorized human clear ends it.** A
  supersede therefore never releases earlier, or by an easier condition, than a
  clear would. REPAIR: when the second append is lost, the verb still answers
  200 `changed:true` (S2 holds the run) and the shared evaluator (every release
  caller above, the watch sweep included) appends the missing `{release:
  superseded}` clear of S, guarded on "S still has no clear". The repair walks
  EVERY set carrying `supersedes_watch_set_sequence`, not only the latest: a
  concurrent second supersede can commit S3 over S2 and release S2 before S1's
  lost release is repaired, and S1's release and notice are still appended,
  once.
- **Hotfix exemption.** `walkRunDispatchHold` evaluates
  `watchHoldExemptForHotfix` ONCE, on the run BEING DISPATCHED (never on the
  ancestor that owns the hold). When it positively resolves to a hotfix item,
  a WATCH-set hold met on the walk is skipped and the walk CONTINUES to the
  next ancestor; an operator or human hold (S2 included) still parks the run.
  Unwired, unresolved or erroring lineage keeps the hold.
- **Mandatory notices (by reference for cross-run detail).** Obligations are
  DERIVED from the held run's chain: every watch-setter set, clear or renew
  row, every system release of a watch-protected episode (expired,
  `until_merged_satisfied`, superseded), a human clear of one and a supersede
  owe an OPERATOR notice; a human clear and a supersede also owe a WATCH
  notice. Protocol per (act_sequence, recipient), each a
  `run_dispatch_hold_notice` row, is the SHARED notice-obligation model
  (`notice_obligation.go`, #6184: its header is the contract): an
  obligation is OWED, SENT or REFUSED. CLAIM (`noticeClaim`: the attempt is
  derived under the held run's row lock; refused when the obligation is sent
  or refused, or before its `retry_at`), SEND only after a winning claim and
  under the claim's ABSOLUTE lease-derived deadline (`noticeSendDeadline`:
  stamp + lease - 30 s margin, applied with `context.WithDeadline`, so a pause
  before the send shortens it and never moves its end; below 10 s left, checked
  again immediately before the mailbox call, a `failed` `lease_short` row is
  written instead and the mailbox is not called), OUTCOME (`sent`; `refused` for `message_invalid`, logged at ERROR
  and never retried; else `failed` with `retry_at`). RETRY SPACING (#5714
  concern 0a59b183, capped by #6184): a failed attempt n admits the next
  claim from its claim time + `noticeRetryBackoff(n)` (30 s, 1 m, 2 m, 4 m,
  8 m, 16 m, then 30 min), an outcome-less claim from its claim time + max(2
  m lease, that backoff); there is no attempt bound, so a recoverable failure
  stays owed and is delivered once the mailbox recovers. Passes at one instant
  (the verb, every write-capable walk, the sweep) spend at most one attempt.
  A pre-#6184 `exhausted` row reopens the obligation unless its newest failed
  class is `message_invalid` (D60 Q2); a terminal held run is notified as any
  other. Every claim and outcome row and the notice detail carry the stable
  `dedupe_key`. The verb runs one inline pass per committed act. The dormant
  clearance commit has the same hook. A walk-committed release and a walk
  read finding a due obligation run one detached pass (`holdNoticeDetachedBudget` 30 s; each
  outcome append has its own `noticeOutcomeTimeout` deadline, so the drain
  bound is 30 s + 30 s). The sweep marks its context sweep-owned, so a release
  it commits spawns no detached pass: the tick's fair scheduler
  (`scheduleNotices`, 100 fresh + 100 retry shares, 200 per tick, 45 s wall
  budget after discovery) delivers it, and a failed pre-read or claim append
  parks the obligation in the sweep's in-memory park cache (kept while its
  run's evaluation or read fails). A deadline derived from the rows (a
  durable backoff, an outcome-less claim) never passes the earliest instant
  the obligation could become due. A failure-ladder park (30 s doubling to
  30 min) is independent of that instant; it is overridden only when a tick
  reads a newer row of the obligation (discovery or the settle read), and
  the durable state then decides. A run cached past such a row waits at most
  the park's due, bounded by the 30-minute cap. Every obligation read also returns the newest `exhausted`
  and `failed` rows outside its 32-row window, so bounded and full reads fold
  the legacy rule the same. RESIDUALS: the lease is
  stamp-relative on the claimant's clock, so a replica whose clock leads by
  more than the 30 s margin can claim while a send is in flight; under an
  RLS-enforced runtime role the guarded appends and `Mailbox.Send` set no
  tenant GUC, so tenanted delivery fails and the obligation stays owed (H2,
  #6191). CONTENT (#5714
  Q3): the operator notice is run-anchored (the crew schema admits only a run
  anchor for the `operator` recipient, and a run-bound reader of the held run
  can read that lane), so it carries the act's REASON INLINE (`GET
  /v0/runs/{id}` already shows that reader its own hold's reason) plus a
  closed-vocabulary summary, and its evidence is exactly `[{audit_entry: act
  sequence}, {run: held run}]`. The CROSS-RUN detail, `evidence_paths`,
  `until_merged` target run ids and PR numbers and `expires_at`, never enters
  it: the operator reads it BY REFERENCE through the `audit_entry`, a row
  withheld from run-bound readers. The watch notice is repository-anchored
  (the global chain, unreadable by a run-bound token) and may carry the clear
  reason and the acting subject. The SENDER ROLE follows the actual actor
  (watch, `first_officer`, else `captain`; a system release sends as the
  released episode's setter role); the real subject is always the mailbox
  actor. The verb sends inline and answers `notice_sequence`, or
  `notice_unavailable: true` when the send failed now (the act stands); the
  walk and the sweep retry once the failed attempt's backoff ends (the walk's
  owed rule fires no delivery before it).
- **Bounded delay.** Watch-set hold time is summed per DELAY KEY from every
  watch-setter set row carrying it, on any run (replaced campaign item runs
  included; item membership is never consulted). An episode ends at the
  earliest of its stamped (or legacy) clear, the next set row on its run, its
  effective expiry, the run's `updated_at` when terminal, and now. With
  threshold T (the newest counted row's `delay_threshold_minutes`) and k =
  floor(total / T), ONE escalation (`crew-message-v1` escalation, sender
  watch, recipient captain, repository anchor; `recommended_default` "clear
  or let the holds expire") is claimed for the HIGHEST crossed multiple only
  (skipped multiples are never back-filled), as a guarded
  `run_dispatch_hold_delay_escalated` claim on the key's STABLE ANCHOR: the
  run of the lowest-sequence watch-set row for the key whose timestamp is at
  least 2 minutes old (`watchHoldDelayAnchor`). The dedupe key is (delay_key,
  multiple). Two halves bound it: (i) the claim is refused under the anchor
  run's row lock once that run holds a sent or exhausted row, or an in-lease
  claim, at a multiple >= k, so each anchor escalates at most once per
  multiple; (ii) right before claiming, the evaluator re-reads the key's set
  rows (`holdDelayLowerRow`) and claims nothing while a LOWER-sequence row is
  visible, so the anchor only moves down and an evaluator with a stale listing
  never claims on a higher anchor. A failed escalation send is spaced exactly
  like a notice: the next claim at that multiple waits for the failed claim's
  time + 30 s, 1 m, 2 m or 4 m, and the multiple is recorded `exhausted`
  after 5 failed attempts. A non-campaign run's key is its lineage root and the root's
  earliest settled row anchors it. The lineage-keyed bound extends ADR-151's
  per-campaign bound; recording it needs a Captain-ratified ADR-151 note (an
  operator follow-up).
- **Traffic-independent sweep** (`StartWatchHoldSweep`, every
  `WatchHoldSweepInterval` = 60 s, started in `serve.go`). Each tick lists
  EVERY `run_dispatch_hold_set` row (`ListAll`, no limit, no account filter,
  no time window) and keeps every run with a watch-protected row, TERMINAL
  RUNS INCLUDED; it also lists every `run_dispatch_hold_cleared` and
  `run_dispatch_hold_renewed` row for the cache key. For each it runs the shared evaluator (due expiry,
  `until_merged` or supersede-repair release), then `deliverHoldNotices`, then
  `evaluateWatchHoldDelay` once per distinct (account, delay key). The settled
  cache (#5714 Q1) skips a run only while it holds the run's newest hold-row
  sequence across the set, cleared AND renewed categories (so any later clear
  or renewal unsettles it, not only a new set) AND the entry's DEADLINE (the
  active episode's effective expiry or a failed notice's retry backoff end;
  for a key, its next delay multiple, anchor settle, claim lease or a failed
  escalation send's retry backoff end) has not passed. A run is never settled
  while it owes a release, a supersede repair (of ANY superseded episode, not
  only the latest set's) or ANY notice DUE now (never claimed, a claim with
  no outcome, or a failed outcome under the 5-attempt cap whose backoff has
  ended), or while its active episode carries `until_merged`. A failed notice
  still inside its backoff stays OWED but caches the run only until the
  backoff ends: the run is re-evaluated when the next attempt is due and is
  not hammered before it. The owed checks re-read the chain and the notice
  rows AFTER delivery, so an act committed between delivery's read and the
  sweep's own read is never settled over.
- **Run-bound exposure.** For a run-bound `mcp:run:` caller, `GET
  /v0/runs/{id}` blanks `setter`, `evidence_paths` and `expires_at` on an own
  or inherited hold, beside the existing blanking. Audit reads withhold
  `run_dispatch_hold_renewed`, `run_dispatch_hold_notice` and
  `run_dispatch_hold_delay_escalated` whole; these deny-list entries are
  INTERIM under ADR-106 (a registry flag replaces them: the #4599 follow-up).
  `run_dispatch_hold_cleared` and `run_dispatch_hold_clear_refused` stay
  readable (a release token, the setter kind, same-run sequences and an
  authority naming repository policy). The watch status envelopes
  `dispatch_hold.evidence_paths[]` as untrusted (`watch_containment.go`).
- **Known limits.** Delivery of notices and escalations is AT-LEAST-ONCE, not
  exactly-once: `Mailbox.Send` owns its own transaction, so a crash after a
  committed send and before its outcome row re-sends once the 2-minute lease
  passes (#5714 Q4). A NOTICE has no attempt bound (#6184): a mailbox outage
  of any length leaves it owed, retried at most once per 30 minutes, and it is
  delivered after recovery within its next due plus the sweep's fairness
  bound. A DELAY ESCALATION keeps the 5-attempt bound until #6190: a mailbox
  failure lasting past about 7.5 minutes (30 s + 1 m + 2 m + 4 m after the
  first failure) still records its multiple `exhausted` (approver-accepted,
  #5714 Q4/Q5). The escalation guarantee is AT MOST ONE escalation per
  (key, multiple) under IN-ORDER audit commits. Otherwise it is at most 1 +
  the number of times the anchor moves to a lower sequence (#5714 Q2,
  operator ruling): audit sequences are allocated at insert and transactions
  commit in any order, so EACH lower-sequence watch-set row that commits more
  than the 2-minute settle after its timestamp moves the anchor down once
  more, and an evaluator already past both checks on the old anchor can still
  claim it. Moves are monotone downward and each anchor escalates at most once
  per multiple, so k late lower-sequence commits allow at most k duplicates.
  The "never repeated" claim does not hold. Lapse by derivation follows each
  replica's clock, so skew shifts the lapse by the skew. The sweep lists every
  set row per tick; a cursor-based sweep is a follow-up if the category grows.
  A reverted binary ignores `expires_at`: a lapsed hold that no write path
  released reads HELD again until an operator clears it.

## Blocking budget at host dispatch (`dispatch_budget.go`, ADR-030 Amendment A1 / [#5473](https://github.com/kuhlman-labs/fishhawk/issues/5473))

The ADR-104 host dispatcher reads `GET /v0/runs/{run_id}?include=dispatch_budget`
before every spawn. It refuses `budget_blocked` while a blocking periodic
budget of the run's workflow is over its limit, and `budget_check_failed`
while the verdict is undecided. Nothing in flight is stopped. Admission's
refusal (`budget_admission.go`, the webhook dispatcher) is unchanged; its
override arm now also binds the grant to the run (below).

- **Verdict.** `dispatch_budget` is `{status, budget_source, exempt_reason,
  override_run_id, budget, verify_pass_stage_ids}`. `status` is `clear`,
  `blocked` or `exempt`. `budget` is the offending budget on `blocked`:
  `{workflow_id, period, period_start, period_end, limit_usd, spent_usd,
  enforcement}`, where `limit_usd` is the EFFECTIVE limit
  (`effectiveBudgetLimit`, `FISHHAWKD_BUDGET_LIMIT_OVERRIDE_USD`).
- **Order (`dispatchBudgetFor`).** (1) The exemptions are decided FIRST, before
  any budget read (approval condition D1): the verify-pass stages are listed,
  then the override binding is walked. A bound run reads `exempt` with no
  budget read, so it spawns even when the live read would fail. (2)
  `currentWorkflowBudgets` resolves the budgets. (3) No blocking budget, or a
  RunRepo without `webhook.CostSummer`, clears. (4) Every budget runs through
  `webhook.CheckBlockingBudget` at its effective limit, not only `Budgets[0]`;
  a sum error is undecided (`spend_sum_failed`). (5) Over a blocking budget is
  `blocked`. A binding read error is held from step 1 and answers
  `override_binding_unreadable` only when the verdict would not be clear.
- **Live source (ruling C1).** A GitHub run on a server with a GitHub client
  reads the repository's CURRENT default-branch `.fishhawk/workflows.yaml`
  (`GetWorkflowSpec` with an empty ref, the read `StartRunForCampaignIssue` and
  `campaign_hotfix.go` make), so a `limit_usd` raise, an `enforcement:
  advisory` switch or a period rollover readmits an in-flight run on the next
  tick, and a lowered limit or a new blocking budget parks one. Only the
  budgets come from the live spec: stages, verify, slot routing, prompts and
  alerts keep `runs.workflow_spec`. A GitLab run, or a server with no GitHub
  client, has no server-side spec read and evaluates the cached admission spec
  (`budget_source admission_spec`). A non-default
  `--campaign-driver-workflow-ref` is not honoured: the read is the default
  branch.
- **Read failure (approval condition D2).** A failed live read
  (`live_spec_installation_unresolved`, `live_spec_unavailable` (a forge error
  or rate limit), `live_spec_not_found`, `live_spec_invalid`,
  `workflow_absent_from_live_spec`) falls back to the run's admission spec. An
  admission spec that declares a blocking budget fails closed: `503
  budget_check_failed` with `details.reason`. One that declares none clears
  with `budget_source admission_spec_fallback` (WARN-logged), so an
  advisory-only repository never stalls on a read error. `budget_source` names
  the deciding source on every clear or blocked verdict: `live_spec`,
  `admission_spec_fallback` or `admission_spec`.
- **503 body (approval condition D5(c)).** `details` carries `run_id`, the
  enumerated `reason` and, when present, `verify_pass_stage_ids`. The raw
  cause is WARN-logged server-side with the run id and never reaches the body.
- **Override exemption (ruling C2).** An ADR-030 `budget_override` admission
  binds the grant to the created run with one `run_budget_override_bound`
  run-chain row (actor system, payload `{workflow_id, repo, period, limit_usd,
  spent, admitted_via: create|recover}`), appended post-replay by
  `bindBudgetOverride`. `budgetOverrideBinding` walks the run, then
  `budgetExemptionParent`, which is `DecomposedFrom` ONLY, never
  `ParentRunID`: a recovery, CI-retry or follow-up run needs its own override.
  The row must name the same repo and `workflow_id` as the run. The walk takes
  at most `maxCampaignAncestorDepth` hops; a missing parent, a cycle or the
  depth bound stops it with a WARN and no exemption. A plain create cannot
  nominate a parent: `createRunRequest` has no lineage field and decodes with
  `DisallowUnknownFields`, and every non-decomposition create path leaves
  `DecomposedFrom` nil (only `lineage.go` / `consolidate.go` children carry
  it). Runs admitted with an override before #5473 have no row and are not
  exempt.
- **Binding failure.** An append error leaves the run admitted but unbound
  (fail-safe): the create / recover 201 carries `budget_override_binding
  {recorded: false, remedy}` and the server WARN-logs with the run id. The run
  is not abandoned, because the admitted override is already recorded globally
  (`run_admitted_budget_override`); only the dispatch exemption is lost, and
  the stages stay hand-dispatchable. A replayed create returns no block.
- **Confidentiality (approval condition D3).** `run_budget_override_bound` is
  INTERNAL and OPERATOR-ONLY (`audit/categories.go`): `reads.go`
  `withholdScopeOverlapFromRunBound` withholds it from run-bound audit reads
  because it carries spend figures. Both are interim under ADR-106. A revert
  of #5473 KEEPS the deny-list entry and the registration, because rows
  persisted before the revert outlive it; a revert that drops them must re-add
  the entry by hand.
- **Verify-pass exemption.** `verify_pass_stage_ids` lists the run's implement
  stages in `pending`, `awaiting_host_dispatch` or `dispatched` for which
  `isMergeCandidateVerifyPass` holds (a live
  `stage_merge_candidate_verify_triggered` row, written only by the server; an
  unreadable trigger is not exempt). The list rides on a blocked verdict and on
  the 503, so a verify-only pass spawns even when the budget read fails.
- **Display parity.** `GET /v0/runs/{run_id}/budget` resolves the same source
  (one forge read per call; a read error WARN-logs and falls back to the
  cached admission spec, since the display is never a gate) and reports the
  GOVERNING budget: the first blocking budget Over at its effective limit,
  else `Budgets[0]`. `budget.tier` and the dispatcher verdict therefore agree.
  An exempt run still reads tier `over`: the tier describes the budget, not
  the run. A run-bound `mcp:run:` caller is the exception: it is served the
  cached admission spec and triggers no forge read, so an in-runner agent
  cannot spend the App installation's rate limit by looping the route (its
  display can then lag a default-branch budget edit).
- **Access.** Either include value is refused `403 run_token_forbidden` for a
  run-bound `mcp:run:` subject; an unknown value is `400 validation_failed`
  listing `campaign_link` and `dispatch_budget`.
- **Tests** (`dispatch_budget_test.go`): `TestDispatchBudget_*` (live raise and
  advisory switch, each unreadable mode with the fallback rows,
  `UndecidableAdmissionSpec_LiveReadFailed_Clears`,
  `NoLiveSource_EvaluatesAdmissionSpec`, `EveryBudgetEvaluated`,
  `VerdictMatchesBudgetTier`, `ExemptionsDecidedBeforeLiveRead`, the override,
  descendant, eight-hop, ParentRunID, broken-ancestry, repo/workflow match,
  binding-read and ancestor-read rows, `VerifyPassStageListed`); `TestGetRun_IncludeDispatchBudget_*`
  and `TestGetRun_Include_UnknownValueListsBoth` (`runs_test.go`);
  `TestCreateRun_BlockingBudget_Override_*`,
  `TestCreateRun_CannotNominateParentForBudgetExemption`,
  `TestCreateRun_Replay_DoesNotReappendBudgetOverride`
  (`budget_admission_test.go`); `TestRecoverRun_BlockingBudget_Override_BindsRecoveryRun`;
  `TestRunBudgetOverrideBound_WithheldFromRunBoundAuditRead`;
  `TestGetRunBudget_LiveSpecAndGoverningBudget`,
  `TestGetRunBudget_RunBoundCallerMakesNoForgeRead`. The dispatcher half is in
  [`backend/internal/mcpserver/README.md`](../../mcpserver/README.md).

## Superseded merge-candidate pass refusal (`host_dispatch.go`, [#4811](https://github.com/kuhlman-labs/fishhawk/issues/4811))

The host-dispatch marker's arm of the stale-pass supersede
(`merge_candidate_supersede.go`; the producer arm on a held / `not_queued`
queue answer is in [merge-queue.md](merge-queue.md)). An ADR-090
verify-only pass is triggered for head H1; when the run's head then moves to
H2 while the pass is still undispatched, spawning it only burns a slot to
record the runner's `head_moved` not_executed.

- **Ledger rule.** `refuseSupersededMergeCandidatePass` reads the run's
  implement stage (`implementStageStrict`) and its live
  `stage_merge_candidate_verify_triggered` row. The pass is superseded when a
  recorded head write (any `gateViewCurrentHeadSources` row, with
  `gateViewCurrentHead`'s per-source rules) sequenced STRICTLY after the
  trigger names a different head. A row before the trigger, or one naming the
  trigger's own head, never supersedes it. The handler passes its own stage
  ID, so a stage that is not the run's implement stage short-circuits before
  any write. It is inert, with no reads, for a non-implement stage.
- **Placement.** After the state switch (only the `pending` and
  `awaiting_host_dispatch` arms reach it) and BEFORE the host memory hold,
  the campaign hold and the CAS / slot admission, inside the held stage
  admission lock. The core runs on a context marked as holding that fence,
  so a nested acquisition on the stage stays re-entrant.
- **Settle.** `settleMergeCandidatePassNotExecutedPinned`, the ADR-090/092
  not_executed settle, PINNED to the checked trigger's sequence (a
  compare-and-swap): `merge_candidate_verified{not_executed, "superseded:
  ..."}`, then `run.FailStage` C, then `RestoreFixupStage` to the trigger's
  prior gate. A replacement trigger appended since detection makes the
  record refuse and write nothing (`trigger_replaced`). begin's PENDING
  REPLACEMENT arm takes the same fence (bounded by `stageAdmissionTryWait`),
  so in-process a replacement cannot land inside the record's own
  read-to-append window. The process-local fence is the only thing closing
  that window (one fishhawkd per database, as #1936 already assumes).
- **Refusal.** `409 dispatch_not_admissible`, details `{stage_id, reason:
  merge_candidate_pass_superseded, trigger_sequence, expected_head_sha,
  superseding_head_sha, superseding_category, superseding_sequence,
  settled}`, plus `settle_step` when not settled and `left_state` on
  `before_restore_failed`. A settle that did not finish answers the same 409,
  so the stale pass is never spawned. The stage is never `dispatched`; a
  settled one is back at its prior gate.
- **Advance.** On `settled` and on `restore_failed` (the producer arm's
  condition, `mergeCandidateSupersedeAdvances`), `Orchestrator.Advance` is
  queued on the handler's `postUnlock` hooks. They run after the admission
  fence is released and after the 409 is written, on
  `context.WithoutCancel`. No Orchestrator wired means no Advance.
- **Fail-closed reads.** A stage-list read error (R2: never read as "no
  implement stage"), an audit-chain read error during detection, and a
  settle-time trigger read error each answer `500 dependency_check_failed`
  with the stage untouched and nothing written, never 409 or an admit. This
  is a behaviour change: a trigger read error used to reach concurrency
  routing and be admitted as an implement (WARN-logged). That fallback now
  covers only a malformed trigger and a missing audit repository
  (`backend/internal/concurrency/README.md`,
  `TestHostDispatch_UnreadableTriggerRoutesAsImplement`).
- **Malformed trigger (R6).** A malformed or half-populated newest trigger
  reads as no live pass, matching `resolveMergeCandidateVerifyTrigger`, so
  the marker admits and the prompt serves no pass, as before. A manual caller
  stops on a 500. The slot waiter handles transient responses as above.
- **FailStage walk residual (R5).** `run.FailStage` walks
  `awaiting_host_dispatch → dispatched → running → failed`. When a step of
  that walk fails after the not_executed row landed (`before_restore_failed`),
  the trigger is consumed and the stage is left EXACTLY where the walk
  stopped (`running` or `dispatched`; a `pending` stage stays `pending`) with
  no runner. Confirm abandonment as above before considering `fishhawk_reap_stage` (`POST
  /v0/runs/{run_id}/stages/{stage_id}/reap-failure`); a stage left
  `dispatched` is also failed by the dispatch watchdog when
  `--enable-dispatch-watchdog` is set. The WARN names both.
- **Dispatched arm (R3).** The `dispatched` arm grants no new launch. An
  independently authorized stale recovery can still fetch the stale pass.
  Its guard remains the runner's `head_moved` not_executed. Follow-up
  [#5164](https://github.com/kuhlman-labs/fishhawk/issues/5164).
- **Tests** (`host_dispatch_test.go`, fake-backed over `newSupFixture`):
  `TestHostDispatch_SupersededMergeCandidatePass_RefusesAndSettles`,
  `TestHostDispatch_CurrentMergeCandidatePass_Admits`,
  `…_ReadErrorFailsClosed`, `…_StageListErrorFailsClosed` (`Sequence` 0 so
  the resolver's list read is the only one), `…_SettleTimeReadErrorFailsClosed`,
  `…_SettleRecordFails`, `…_AdvanceCondition`, `…_AdvancesAfterUnlock` (the
  Advance seam probes the fence), `…_NoOrchestrator`,
  `…_DispatchedArmUnchanged`, `…_NonImplementStageInert`,
  `TestHostDispatch_MalformedMergeCandidateTrigger_Admits` and
  `TestHostDispatch_ConcurrentReplacementStaysDispatchable`. The core's modes
  are in `merge_candidate_supersede_test.go`.

## Decomposed-parent fan-in verify hold refusal (`host_dispatch.go`, [#4846](https://github.com/kuhlman-labs/fishhawk/issues/4846))

A top-level decomposed parent's acceptance stage must not spawn before its
consolidated head's fan-in merge-candidate verify settles (the #4785 hold).
`Orchestrator.Advance` holds it `pending`; before #4846 a direct
host-dispatch of that `pending` stage bypassed the hold. The marker now
consults the same read-only predicate Advance uses
(`orchestrator.DecomposedParentFanInHold`, which shares
`decideFanInAcceptance` with Advance) and refuses a held stage
(`refuseFanInVerifyPending`).

- **Placement.** Check pending acceptance and, during first-round recovery
  (#5920), also `awaiting_host_dispatch`. Check under the acceptance admission
  lock after the state switch and before the #4811 superseded-pass refusal,
  host memory hold, campaign dispatch hold and CAS / slot admission. It reuses the
  post-deploy hold's stage list when that block ran (one read otherwise; a
  read error answers 500 `dependency_check_failed`). A child run is never
  held and costs no read.
- **Refusal.** `409 dispatch_not_admissible`, details `{stage_id, reason:
  fan_in_verify_pending, hold_cause, consolidated_branch, head_sha,
  implement_stage_id, implement_state}`. `hold_cause` is
  `fan_in_verify_unsettled` (the head the hook judged is in `head_sha`) or
  `consolidated_pr_not_opened` (no consolidated PR yet and the open would not
  skip gracefully; `head_sha` empty). The implement fields come from the same
  stage list, with no extra read. The message names the remedy for the
  implement state (below).
- **Read-only (R7).** The refusal appends NO audit row, performs NO CAS,
  queues NO `Orchestrator.Advance` and fires NO `DispatchConsolidatedReview`.
  The checks read the current stage layout, parent and children, audit history
  and live forge comparison. The initial #4785 hold releases on a settled
  verdict, including the first failure. A recovery can hold beyond settlement
  until the first review starts. See [acceptance admission](acceptance.md).
  The #4811 superseded-pass `postUnlock` Advance is unchanged.
- **Fail-closed reads (approval condition C5).** With the Orchestrator wired, a
  children-read (`ListRuns`) error or a hook error answers 500
  `dependency_check_failed` and mutates nothing. The hook-error message names
  the remedy: fix the forge cause, then dispatch the pending acceptance stage
  again.
- **Release record timing (approval condition C3).** A released answer lets
  the admit proceed. A fail-open release (`UnavailableReason` set, #4792) is
  recorded by `Orchestrator.RecordFanInHoldRelease` only AFTER the CAS has
  admitted the stage, so a request the #4811 refusal, the host memory hold, the
  campaign dispatch hold or a concurrency-slot queue refuses or queues appends
  no `fan_in_verify_unavailable` row. A concurrency-slot waiter's ~5s re-POSTs
  repeat the read-only hold evaluation (children read plus forge compare) and
  record nothing until one is admitted. The row is deduplicated per (stage,
  reason).
- **Remedies, one per case where the hold cannot release** (the full list is in
  `backend/internal/orchestrator/README.md` § "Consolidation before
  acceptance"):
  1. *Implement re-opened* (`pending` or `awaiting_host_dispatch`): the
     verify-only pass or repair is queued. Dispatch the IMPLEMENT stage
     (`fishhawk_dispatch_stage`), not acceptance. *Implement `dispatched` or
     `running`*: the pass is running; wait for its report.
  2. *Unverified head or missing first review after a pass or runner-gated
     repair.* With a declared verify command, use plain
     confirmed `fishhawk_rebase_run_branch`. For eligible advisory reviewers
     `fishhawk_rerun_review` can also request the first round. D5 can start a
     direct fan-in pass on an unverified head. Wait for that pass if it starts.
     On another failure choose a reasoned, confirmed `rerun_failed_verify` for
     infrastructure or a [bounded operator repair](#first-round-operator-repair-5920)
     for a real defect. No automation infers which applies.
  3. *Persistent dependency error* (500). Restore the missing read or forge
     access and retry. If reviewers are configured but unavailable, restore
     the reviewer backend and retry, or cancel the run.
  4. *`consolidated_pr_not_opened`*: the open is retried only by Advance, and
     both `fishhawk_rebase_run_branch` and `fishhawk_rerun_review` need the PR.
     Fix the cause the Advance error names (`open consolidated pr`:
     installation id, App permission, default-branch read); if the open keeps
     failing, cancel with `fishhawk_cancel_run` and start a fresh run.
- **The `awaiting_host_dispatch` carve-out (#4846 R1).** An ordinary park
  retains its earlier admission, including the PR-less park in run 819c130f.
  Reopening implement before first review invalidates that assumption.
  During evidenced recovery both the marker and the admission walk recheck
  the hold on either dispatchable state. The first `implement_review_started`
  on the parent ends this extra hold permanently, even if the head later moves.
  A rerun request alone starts nothing. A verified release with no declared
  agent reviewers needs no start. The idempotent dispatched arm is unchanged.
- **No Orchestrator wired.** The marker reads the children (Limit 1) and, for a
  decomposed parent, WARN-logs `host-dispatch: decomposed parent acceptance
  admitted with no fan-in verify hold: no orchestrator wired` with `run_id`,
  `stage_id` and the #4792 record-not-hold posture, then admits; a read error
  WARNs and admits. Production never takes this arm: fishhawkd always wires
  the Orchestrator.
- **Tests** (`host_dispatch_test.go`):
  `TestHostDispatch_DecomposedParentAcceptance_FanInVerifyPending` (the 409
  details and remedy per implement state, `consolidated_pr_not_opened`, the
  `awaiting_host_dispatch` carve-out, settled and fail-open admits, a release a
  later hold refuses recording nothing, hook and children-read errors failing
  closed, the dispatched arm, a non-parent and a non-acceptance stage never
  consulting the hook, and both nil-Orchestrator arms),
  `…_RefusalReadOnly_EndToEnd` (the real `*Server` as both hooks: zero new
  audit rows and no trigger) and `…_ConcurrentRefusalsReadOnly` (N = 3
  barrier-synchronised refusals: every stage byte-equal to its snapshot,
  exactly N hook calls, zero consolidated-review calls, zero appends). The
  remedy is pinned by `rebase_branch_test.go`'s
  `TestRebaseRunBranch_UpToDateStartsHeldDecomposedParentFanInPass`.

## Decomposition wave-order host-dispatch guard (`decomposition_dispatch_guard.go`, E48.99 / #2546)

The host-dispatch marker is the fail-closed chokepoint every host-spawn verb
(`fishhawk_dispatch_stage`, `fishhawk_run_stage`, `fishhawk_drive_run`,
`fishhawk_run_children`) calls immediately before spawning a runner. For a run
carrying `decomposed_from` + `slice_index`, `guardDecompositionWaveOrder`
resolves the child's declared dependencies from the parent's approved plan
(`decomposition.sub_plans[slice_index].depends_on` — the same authority
`plan.Waves` topologically sorts into the `plan_decomposed` `waves` payload),
maps each dependency slice onto its minted sibling child run, and refuses `409
dependency_not_satisfied` naming the LOWEST-indexed blocking sibling when any
dependency has not reached run state `succeeded`. Mirrors
`start_campaign_item_run`'s `item_not_eligible` "blocked on dependency issue:N"
precedent on a different surface.

- **Authority**: the parent's approved plan, loaded via `loadApprovedPlanForRun(*decomposed_from)` — the parent OWNS the plan stage, so the walk resolves on its first hop. Siblings are enumerated with the paged `listDecomposedSiblings` (mandatory explicit page size: `postgresRepo.ListRuns` rejects `Limit<=0`), mirroring `listAllDecomposedChildren`.
- **The absent / errored / unmet partition** (`resolveSliceDependencies`): an ABSENT input is NOT a violation — admit and log (not a fan-out child, plan resolves nil / no decomposition, or `slice_index` out of range, the same defensive degrade `matchDecomposedSubPlan` takes; the prompt-fetch path stays the fail-closed authority for a slice/plan mismatch via `409 decomposed_scope_unresolved`). An ERRORED read is retryable — `500 dependency_check_failed`, never a silent admit. Only a positively-UNMET dependency refuses. Refusing on absence instead would wedge every legitimate dispatch behind an unresolvable plan — a strictly worse failure than the operator error being guarded.
- **Ordering relative to the CAS**: wired into `handleHostDispatchStage` AFTER the runner_kind/executor eligibility checks and BEFORE the state switch/CAS, inside the already-held stage-admission lock. A refusal commits NO state and the stage stays parked at `awaiting_host_dispatch` (pinned by the committed-state handler assertion — error identity alone is insufficient, since a guard placed after the CAS would 409 with the stage already flipped). Because it precedes the `switch stage.State`, it also runs AHEAD of the idempotent already-`dispatched` no-op branch: a fan-out child already `dispatched` whose dependency has since regressed out of `succeeded` (a revived/re-opened sibling) is refused `409 dependency_not_satisfied` before the `200 {transitioned:false}` response, and the `dispatched` state is left unchanged (pinned by `TestHostDispatch_DecompositionAlreadyDispatched_RegressedDependency_Refuses`).
- **The deliberate no-N+1 split**: `slice_index` is a pure row projection surfaced by `toRunResponse` (so it rides both `GET /v0/runs/{id}` and the list endpoint), while `slice_depends_on` is resolved by `handleGetRun` ONLY (the single-run read, best-effort like Concerns/Delegation) — the list endpoint never pays the per-row plan load.
- **Atomicity of the predicate vs the CAS (#2586)**: the guard's `ListRuns` sibling snapshot is NOT atomic with the caller's stage CAS, and NO lock spans the two rows — the guard reads sibling RUN rows while the caller writes this child's STAGE row, and the held stage-admission lock is keyed to the stage and serializes no sibling-run write. The window is real. What makes it safe is run-state MONOTONICITY, not serialization: run state `succeeded` is **absorbing** — all three transition families guard `UpdateRunState` under `SELECT … FOR UPDATE`. `ValidRunTransition` refuses moves out of terminal states. `RetryRun` and `RedriveChildTx` share `ValidRunRetryTransition` for `failed → running` only. `ReviveRunOnReopen` uses `ValidRunReopenTransition` for `cancelled → running` only. `ReviveRun` refuses a non-failed run outright, and there is no run-deletion path. Enumerated window directions: a dependency **reaching** `succeeded`, or a dependency slice gaining a freshly-minted (`pending`) sibling, leaves the guard deciding on a stale snapshot and **refusing** — fail closed, a spurious 409 the operator clears by re-dispatching; a dependency **leaving** `succeeded` would admit out of wave order and is the dangerous direction, unreachable precisely because `succeeded` is absorbing. Because enforcement is repository-layer under a row lock rather than an in-process mutex, this argument survives multiple `fishhawkd` replicas — unlike the #1936 stage-admission fence, whose residual is single-process by construction. **Scope**: this covers SIBLING-RUN-STATE staleness only. NOT covered — the dependency SET is read from the parent's approved plan, so a parent plan revised between that read and the CAS can change `depends_on` and leave the guard deciding against a stale dependency set; the absorbing-succeeded argument constrains run STATE, not plan CONTENT. That plan-revision window is an operator-level anomaly rather than a caller-drivable race, and it is untested and unfixed here.
- **What the concurrency test does and does not pin (#2586)**: `TestHostDispatch_ConcurrentDecomposedDispatch_AdmitsExactlyOne` fires 8 concurrent host-dispatch POSTs at one fan-out child stage and asserts exactly one `transitioned:true`, with the rest 200-idempotent or 409 and the stage settled at `dispatched`. That pins **the stage CAS admits one dispatcher** — and nothing more. Deleting the `LockStageAdmission` acquisition was run as a counterfactual and the test still PASSES without `-race` (under `-race` the deletion fails, but on an unsynchronized counter in the `guardCountingRepo` test fake, not on a second transition). So no admission-lock serialization claim is made from it; the #1936 fence's own contract is pinned separately by `TestHostDispatch_AdmissionWalkInFlight_MarkerBlocksThen409`.

Tests: `decomposition_dispatch_guard_test.go` (one case per branch, plus the three window directions — `TestGuard_Window_DependencyReachesSucceeded_StillRefuses`, `TestGuard_Window_DependencySiblingMintedLate_StillRefuses`, `TestGuard_Window_DependencyLeavesSucceeded_AdmitsOnSnapshot` — driven through a deterministic `onListRuns` hook rather than sleep-based racing), `host_dispatch_test.go` (the handler refusal/admit + committed-state, `TestHostDispatch_ConcurrentDecomposedDispatch_AdmitsExactlyOne`, and the pgtest-backed cross-layer round trip whose step (c) asserts a satisfied dependency cannot be falsified after the fact), `runs_get_test.go` / `runs_list_test.go` (the run-row surface + the no-N+1 pin). The absorbing-succeeded premise itself is pinned in the run package by `TestRunSucceededIsAbsorbing` and `TestPostgres_SucceededRunNeverLeavesSucceeded`.

## Per-wave integration guard + `base_branch` derivation (`decomposition_dispatch_guard.go`, E50.13 / #2363)

The wave-ORDER guard above proves a dependent child's dependency slices have
SUCCEEDED. That is deliberately NOT sufficient to spawn it. Run state flips to
`succeeded` BEFORE the between-wave integration merges the slice branches onto
the parent's consolidated branch, so a child admitted on state alone would build
on a base missing its predecessors' symbols (#1302). `resolveDependentChildBase`
closes that gap and, in the same step, makes the marker the AUTHORITY on the
per-wave re-base: the 200 body gains `base_branch`, and the client derives
nothing.

- **The admission rule**: for a fan-out child with a non-empty resolved
  `depends_on`, read the parent's NEWEST `slices_integrated` audit entry and
  ADMIT with `base_branch = consolidated_branch` only when (a) that branch is
  non-empty AND (b) `wavecoverage.Covered(depends_on, sliceRunID, child_run_ids)`
  holds. **A non-empty consolidated branch is NOT on its own sufficient** — that
  is precisely the STALE case (wave 1 integrated; this wave-2 child's
  newly-succeeded dependency not yet merged), which `consolidatedBranchFromAudit`
  cannot distinguish because it reads only the branch name. Anything else
  refuses `409 wave_not_integrated` with `details` `{slice_index, depends_on,
  missing_dependency_slices, consolidated_branch_present}`.
- **One predicate, three callers**: the coverage question is answered by the
  shared leaf package `backend/internal/wavecoverage`, the SAME function the
  child-completion sweeper's steady-state short-circuit and the MCP await verb's
  `children_dispatchable` release use. A reconstruction here — or a caller keying
  on predecessor run STATE — would announce dispatchability this endpoint then
  refuses; that drift is the class the repo already names load-bearing (the
  `SliceBranch`/`childSliceBranch` "MUST stay byte-identical" note).
- **One entry, both fields**: `latestSlicesIntegrated` decodes
  `consolidated_branch` AND `child_run_ids` from THE SAME newest entry. Reading
  them through separate walks would let a child be admitted onto a branch whose
  coverage was proved by a different integration (pinned by
  `TestResolveDependentChildBase_DoesNotSpliceAcrossEntries`).
- **Ordering relative to the CAS**: derived AFTER `guardDecompositionWaveOrder`
  and BEFORE the state switch/CAS, so a refusal commits NO state and the child
  stays cleanly re-dispatchable once the sweeper integrates — and the wave-ORDER
  refusal still decides first when a dependency has not succeeded (a
  wave-order violation must never be reported as an integration wait, since
  waiting would never clear it). `base_branch` also rides the idempotent
  already-`dispatched` arm for a waiter independently recovering its own lost admission.
- **Absent vs errored**, the same partition the wave-order guard uses: a
  non-fan-out run, an empty `depends_on`, or an unresolvable parent plan are
  ABSENT — admit with no `base_branch`, i.e. byte-identical to pre-#2363
  behaviour. A DEPENDENT child (non-empty `depends_on`) with an UNCONFIGURED
  `AuditRepo` is NOT absent — it REFUSES (fail-closed): with no audit repository
  there is no integration record to prove its predecessors merged, and admitting
  would spawn it onto an unproven base (the #1302 stale-base class the guard
  exists to close). A wave-0 child with no dependencies still admits, so an
  unconfigured deployment's INDEPENDENT dispatches are never wedged — only a
  genuinely dependent child is refused, and in practice `AuditRepo` is always
  configured (`serve.go`), so this is a test-posture fail-closed. An undecodable
  newest payload is ABSENT for the coverage question and therefore REFUSES
  (it must not admit on bytes the server could not read). An ERRORED read
  (plan load, audit list, sibling list) is `500 dependency_check_failed`,
  retryable, never a silent admit.
- **Wire fixture (#2660 lesson)**: `testdata/host_dispatch_dependent_child.json`
  is proven byte-identical to the handler's own 200 body by
  `TestHostDispatch_DependentChild_ResponseMatchesWireFixture`, and the MCP
  client test serves THOSE bytes to a real `apiClient` — so the client cannot
  share a wrong json tag with a fake that re-marshals its own struct. The
  sibling decode (`child_run_ids`) is tied to the emitter the same way by
  `TestLatestSlicesIntegrated_DecodesRealEmitterPayload`, which drives the REAL
  fan-in and decodes its genuine entry: drifting the decoder tag and the
  hand-seeded fixture key TOGETHER leaves every coverage test green and reddens
  only that test.

Tests: `decomposition_dispatch_guard_test.go` (`TestResolveDependentChildBase_*`
— one case per admit/refuse/degrade branch, including the unconfigured-audit
refusal for a dependent child, the undecodable payload, the
covered-but-empty-branch refusal and the cross-entry splice pin),
`host_dispatch_test.go`
(`TestHostDispatch_DependentChild_EndToEnd`, the two counterfactual controls
`TestHostDispatch_RefusesDependentChildWhenWaveNotIntegrated` /
`…WhenIntegrationIsStale` — each asserting error IDENTITY *and* reading the
stage row back, since the control's effect is committed state — the wave-order
precedence pin, the wire-fixture equality and the emitter-fidelity decode), and
`mcpserver/client_test.go` (`TestHostDispatchStage_WireShape`: the fixture-bytes
decode and the `wave_not_integrated` annotation).

## Decomposed-parent fix-up policy increment (#4391)

- **What.** `promptResponse.fixup_policy_increment` (`prompt.go`) is set ONLY on a decomposed PARENT's fix-up serve — the runner-facing dispatch and the SPA preview — and is the parent analogue of [#765](https://github.com/kuhlman-labs/fishhawk/issues/765)'s per-child increment base. A parent fix-up commits onto the consolidated head, which already carries every slice's fan-in commit, so a policy diff measured against the base branch counts the WHOLE fan-out and fails `max_files_changed` on an over-cap decomposed change however small the fix-up is.
- **One predicate.** The flag and `fixup_branch`'s consolidated branch both derive from `isDecomposedParentRun`, so they cannot disagree. A verify-only merge-candidate pass, an ordinary implement dispatch, an ordinary run's fix-up and a decomposed CHILD's fix-up never carry it; a probe error omits it (today's cumulative diff).
- **Effect.** The runner measures both `git_diff` emitters against the consolidated tip it fetched for the pass (`runner/cmd/fishhawk-runner/README.md` § "Decomposed-parent fix-up policy increment"), so the in-band constraint check and `reEvaluatePolicy` — which reads the bundle's LAST `git_diff` — see only the increment, with no backend policy change. The backend keeps re-evaluating the runner-reported diff, exactly as for #765's child increments; a runner predating the field ignores it and keeps the cumulative diff. Reviewers still see a forge comparison. The first consolidated review covers the default base through the pushed head, and a later fix-up review covers the repair delta. `prompt_fixup_increment_test.go` pins the serve and, through the trace-upload path, the persisted policy result.

## Plan-revision dispatch signal (#4867)

- **What.** `promptResponse.plan_revision` (`prompt.go`) is set by `planRevisionDispatch(trigger.RevisionConstraint)` in BOTH prompt handlers (`handleGetStagePrompt`, `handleGetStagePromptRender`). `trigger.RevisionConstraint` is loaded by `loadRevisionConstraint` only inside each handler's plan-stage branch, so the signal and the prompt's "Revision constraint" section share one source: a first-pass plan and every non-plan stage omit the key.
- **Durable.** `loadRevisionConstraint` matches any `plan_revised` row with a non-empty constraint, so once a revise recorded one, a clarification resume, a retry and a `plan_scope_retry` re-dispatch of that run's plan stage carry the signal too. Before any revise they do not.
- **Effect.** The runner fast-forwards the reused lineage worktree to the declared base before it captures the plan seed (`runner/cmd/fishhawk-runner/README.md` § "Plan-revision base advance (#4867)"), so `plan_generated.seed_sha` and the plan review's export follow with no export change (`docs/review.md` § "Plan-review seed (#4436)").
- **Wire.** CROSS-MODULE twin of `upload.FetchedPrompt.PlanRevision`, swept by the `prompt_response` wirecontract Pair; the shared golden is `testdata/wire/plan_revision_prompt.json`. Tests: `prompt_plan_revision_test.go` (`TestPromptPlanRevision_*`).

### Decomposed-parent fix-up scope union (#4338)

- **What.** `parent_fixup_scope.go::decomposedParentFixupScope` widens a decomposed PARENT's fix-up `scope_files` on BOTH prompt surfaces (`handleGetStagePrompt`, `handleGetStagePromptRender`), called in the fix-up block just before `effectiveFixupScope`. The parent's own sources are its plan's TOP-LEVEL `scope.files`, its flat `add_scope_files` and its own stage's amendments, so a fix-up editing a path a SLICE owned or was granted was drift-excluded and failed category B (run af08d34e / #4250). The union adds: every sub_plan's declared scope (`scopeFilesFromApprovedPlanFull`, operations preserved); every slice's `add_scope_files_to_slice` paths (`parentSliceGrantRecords`, read STRICTLY from the parent's plan-stage approval behind the #2598 wall, flattened in ascending slice-index order so the served order never follows Go map order); and every child's APPROVED mid-stage amendment with its operation preserved (`childApprovedAmendmentEntries`, the operation-preserving projection of the #2820 walk). The gate-time `remove_scope_files` is then subtracted AGAIN, because the sub_plan union can re-introduce a removed path and a removal must win exactly as it does in each child's slice scope. `effectiveFixupScope`'s coupled `*_test.go`, `allow_create` and stage-amendment folds run over the union.
- **Why `modify` is the right operation for a slice grant.** On the consolidated branch the slice's commit has already made the granted path TRACKED, so the runner's #818 untracked-path (created-out-of-scope) gate does not apply to it, and drift exclusion is decided by path membership in `cfg.scopeFiles` alone, never by the declared operation.
- **One predicate.** Gated on `isDecomposedParentRun`, the same predicate behind `fixupBranchForRun`'s consolidated branch and the `fixup_policy_increment` flag (#4391). A non-fix-up parent dispatch, a merge-candidate verify-only pass (no fix-up block), an ordinary run and a decomposed CHILD keep today's `scope_files` byte-for-byte; a child's slice narrowing and single-owner-file property are untouched.
- **Degrade: fail toward today.** A children-probe error reads the predicate false and serves today's narrower scope; a per-child amendment list error makes only that child contribute nothing. An empty scope or a missing plan stays unchanged (the runner's `git add -A` fallback). Refusing the prompt would block every parent fix-up on a transient read error. The slice-grant read is the exception: it is strict (#6192 D96, § "Watch clearance effective scope"), because a failed stage lookup would widen the union.
- **No runner or backend-policy change.** The runner's `cfg.scopeFiles` has a single writer: the served `scope_files` plus `refreshScopeAmendments` over the run's OWN amendments (which never sees a child's). `reEvaluatePolicy` and the plan-gate scope precheck evaluate `forbidden_paths`, `allowed_paths`, `max_files_changed` and `agent_instruction_paths` against the diff or plan, never `scope.files` membership.
- **`max_files_changed` stays bounded.** The approval gate already counted every slice grant (`checkPlanScopeCap`, with `effectiveScopePathSet` folding a prior approval's per-slice paths), and on a parent fix-up the cap measures the fix-up's own increment (#4391), so widening the permission set cannot let a pass exceed it; `forbidden_paths` and `agent_instruction_paths` still run on the real diff. The conflict-resolution pass is authorized by its conflicted-path set, not `scope_files`.
- **Review baseline.** The sub_plan and slice-grant channels come from `decomposedParentScopeChannels`, the same resolver the parent's implement-review baseline reads, so serve and review cannot disagree on them: § "Decomposed-parent review scope baseline (#4425)" below.
- **Tests.** `parent_fixup_scope_test.go` drives both surfaces (served union, the five unchanged shapes, removal-wins, deterministic slice-grant order); `child_scope_amendment_test.go` pins the entries projection and, unmodified, the review projection.

### Decomposed-parent review scope baseline (#4425)

- **What.** A decomposed parent's first consolidated review covers every slice. Later fix-up deltas can touch any of those paths. The old baseline used only the plan's top-level `scope.files` plus the flat approval adds. An edit to a sub_plan-only path or a slice-granted path (both admitted by the #4338 serve) read as scope drift under criterion 4 and as an `unexplained by provenance` residual. `parent_fixup_scope.go::parentFanOutScopeForReview` projects the fan-out for the review: sub_plan-only paths (operation preserved, Detail naming the first declaring sub_plan) then slice grants (`modify`, Detail naming the slice), skipping top-level plan paths and flat approval adds, deduped first-wins.
- **One resolver, two consumers.** `decomposedParentScopeChannels` owns the two plan/approval channels (the indexed full-plan walk `subPlanScopeChannel`, which applies `scopeFilesFromApprovedPlanFull`'s first-seen rule and records each path's first sub_plan in the same walk, and `parentSliceGrantRecords`, whose path projection `parentSliceGrantPaths` keeps its order and dedup). It is gated on `isDecomposedParentRun` and subtracts the gate-time `remove_scope_files` from both channels, so a removal wins on the review side too (the serve keeps its trailing re-subtraction for the top-level and child-amendment entries). The child-amendment channel keeps its own shared walk (`childApprovedAmendmentRecords`).
- **Where the paths land.** `runImplementReviewsForTree` appends the fan-out paths to `trig.AmendedScopeFiles` (`appendFanOutPaths`), so they render in the 'Scope amended at approval' section criterion 4 reads, and threads them into `scopeProvenanceForReview`, which folds them under `parent-sub-plan-scope` / `parent-slice-add-scope-files` with a per-path Detail. The fold order mirrors the serve: plan, the flat approval adds (`approval-add-scope-files`, as `modify`), `scope-amendment`, then the fan-out, then `child-scope-amendment` and the fix-up folds. The declared operation rides into the coupled-test fold, so a sub_plan `delete` yields no `*_test.go` sibling — unless a flat add already declared the path `modify`, exactly as on the serve side.
- **Deliberate #1407 omission.** The operator-scope-undelivered union reads the UNWIDENED approval list (`approvalScopeAdds`): a fan-out path is a slice's permission, not a work-order on the parent (the #2820 precedent), so an untouched sub_plan path or slice grant never surfaces as an undelivered operator path.
- **Degrade: fail toward today.** A children-probe error reads the predicate false and the review keeps today's narrower baseline (the false drift can reappear on a transient error); it never blocks review dispatch. An ordinary run and a decomposed CHILD are untouched — a child keeps exactly its own slice grant through `resolveApprovalSliceAddScopeFiles`.
- **Prompt README follow-up.** `backend/internal/prompt/README.md` is deliberately NOT edited here (that path triggers `scripts/check-review-prompt-eval`, and `backend/internal/prompt/` is frozen until 2026-11-01). Its fold-source list does not yet name `parent-sub-plan-scope` / `parent-slice-add-scope-files`, and its line-415 sentence calling `child-scope-amendment` "the only channel that populates `GateScopeFold.Detail`" is now false (both parent channels populate it): operator follow-up.
- **Tests.** `parent_review_scope_test.go` drives the real `runImplementReviews` builder over the #4338 fixture with `DeclaredFiles` taken from the SERVED scope (no-drift on a fix-up re-review and on the first consolidated round, serve/review set parity, removal-wins, ordinary/child unchanged, the #1407 omission); `trace_test.go::TestScopeProvenanceForReview_ParentFanOutFold` pins labels, Detail, operation-driven siblings and the residual; `parent_fixup_scope_test.go` pins the projection and the indexed walk.

## Advisory watch clearance (#6188)

With a current seat, the server checks other campaigns’ live work after
ordinary stage decisions and human notifications. It runs synchronously
before the POST returns. A recommendation can arrive after the next stage
has started. A hold then stops only later stages. The check never sets,
renews or releases a hold and leaves approvals to the operator. The captain
or a watch granted `hold_dispatch` can use `fishhawk_hold_dispatch` with
`action: set`, a reason and appropriate `until_merged` targets. The usual
refusals apply. ADR-151 D4’s automatic `until_merged` hold for confirmed
overlap with the `hold_dispatch` grant follows in #6632.

- `plan_submitted` binds the validated post-coercion body used for the new
  plan artifact to its original run and plan stage. It combines top-level
  scope, sub-plans and coupled siblings without reselecting a plan or applying
  approval overlays. Replays, sibling artifacts and overtaken uploads skip
  the check. An automatic retry by the upload itself still qualifies.
- `scope_amendment_pending` takes one cross-stage amendment snapshot for
  the subject, including pending and approved entries. The triggering id and
  stage must match. If that request is denied or lapsed, skip the check
  and keep the 201. Other denied and lapsed entries contribute nothing. Peers,
  children and watch status still take only approved amendments. A stored
  deletion counts as a touch. Empty or absolute paths, paths containing `..`
  and operations outside `modify`, `create` and `delete` invalidate evidence.
  Missing, malformed or unreadable scope yields `unknown`.

Count each live peer once across states, excluding the same campaign,
lineage and recovered slices. A run with an account counts an overlapping
code peer without an account anonymously. Two runs without accounts can
name one another. Named peers and targets require the exact id, account and
repository at every hop. Map code peers to distinct top parents, separate
stale and excluded targets, and report at most ten `live_targets` plus
`overflow`. Peer path counts and target ids serve different purposes.

| Answer | Decision |
|---|---|
| `unknown` | Incomplete evidence takes precedence, including `check_timeout` or `hold_state_unknown`. |
| `clearance` | No actionable code overlap. Documentation alone needs no hold. |
| `clearance_stale` | Only stale targets remain after exclusions. |
| `hold_recommended` | Check `target_overflow`, `no_grant`, admission and pairwise reciprocity (`reciprocal_hold_present`) in order. Even an admissible set yields `automatic_holds_unavailable`. |
| `hold_withheld` | `untenanted_peer_only`, `seat_unverifiable` and `hotfix_lineage` require the captain. The captain can set a hold by hand. A watch cannot hold a hotfix lineage. An effective hold can yield `already_held`. |

If `WithLiveSeat` cannot confirm the seat, skip both answer and notice.
A missing answer means not checked, never clear. Once confirmed, lock
the subject and ancestors in UUID order, verify membership and links
again, and read effective holds on that transaction.
An active own or ancestor hold overrides clear, stale and recommendable
results. Hotfixes bypass only watch-set holds. An own `until_merged` episode
permits `hold_recommended/satisfied_hold_new_overlap` only with positive merge
evidence for every old target, a new live target and no binding ancestor.
Closure or cancellation alone proves nothing. The old episode stays intact.
`reciprocal_hold_present` takes precedence over `satisfied_hold_new_overlap`.
The other run already waits for this one. A hold here would make both wait.

**Time limits.** Both routes target 25 seconds. The finish deadline is the
later of handler entry + 23 seconds and check entry + 4.5 seconds. Slow
earlier work can exceed the target. Reads end 2.4 seconds before finish and
the answer transaction ends 1.2 seconds before finish. The run locks share
two seconds from `WithLiveSeat` admission start, ending at least 100 ms
before the row deadline. The callback through commit has at most five seconds
and cannot extend the row deadline. Only the stored event can outlive client
cancellation. See `crew.md` for notice delivery and `review.md` for the
independent test sweep and amendment response clock.

## Watch clearance effective scope (`scope_overlap.go::clearanceResolveScope`, [#6192](https://github.com/kuhlman-labs/fishhawk/issues/6192))

- **What.** `clearanceResolveScope` supplies approved-amendment scope for each peer (`watch_overlap.go::watchClearancePairs`) and the watch-status `cross_campaign_overlap` section (`watch_status_overlap.go`, over the confined reader: `endpoints.md` § "Cross-campaign overlap"). It is a read-only COPY of the implement stage's scope composition above over the run's whole lifetime. Contract (coordinator D77): the resolver may report a lifetime superset of served scope; it is never narrower. Where it cannot mirror implement exactly it returns unknown evidence, never a narrower set (D75). An unknown run is never clear and never in a pair, and a superset-only path (resolved, but not served on the current dispatch) still pairs, never clears.
- **Composition, in order.**
  1. Plan: `clearanceLoadApprovedPlanForRun`, the `ParentRunID` walk, each hop admitted by `clearanceInheritedRun` (below).
  2. Approval channels: ONE strict `approval_submitted` read (`clearanceLoadApprovalScope`, newest first; each channel takes the first `approve` entry carrying it whose stage is verified as the plan stage, the per-channel rule of the `loadApproval*` readers). A channel the run leaves empty falls back to its parent (`DecomposedFrom`, else `ParentRunID`), read only after `clearanceInheritedRun` admits it: `add_scope_files` and `remove_scope_files` for every run, `add_scope_files_to_slice` and `move_scope_files_to_slice` only for a slice child (`DecomposedFrom` and `SliceIndex` set), as the `resolveApproval*` walks do.
  3. Base: a decomposed child under implement's narrowing predicate (`DecomposedFrom` and either `SliceIndex` or a decomposed plan) takes its slice (`clearanceSliceFiles`: the moved-away paths are dropped BEFORE the slice's coupled `*_test.go` fold, as `resolveDecomposedScopeFiles` does). Any other run takes the full plan union, top-level plus every sub_plan: a deliberate superset covering the recovery-child and decomposed-parent fix-up shapes.
  4. Pre: the base plus the flat add, the slice's grant, the paths the slice gained by a move and, for a fan-out parent, every slice's grant (ascending numeric key, #4338).
  5. Removal: `remove_scope_files` is subtracted under `subtractScopePaths`' would-empty guard, judged on the amendment-free set implement's guard sees: a slice child's pre, and for every other run the plan's top-level scope plus the flat add (`prompt.go`'s `approval-remove-scope-files` subtraction, which every non-slice pass runs, including those that skip `decomposedParentFixupScope`: a merge-candidate verify, a conflict resolution and the `split_proposal` backstop). A removal that would empty that set keeps every path.
  6. Lifetime re-folds, AFTER the subtraction (a fix-up serves an amended path the gate removed, through `effectiveFixupScope` and the runner's `refreshScopeAmendments`): every stage's approved amendments (plus pending for the triggering subject only, `clearanceRunAmendments`), the union of every `stage_fixup_triggered` `allow_create` on the run's own chain (`clearanceLoadFixupAllowCreate`) and, for a fan-out parent, every child's APPROVED amendments (`clearanceChildAmendments`, the strict twin of `childApprovedAmendmentEntries`).
  7. The final coupled `*_test.go` sibling fold (#1214). It is operation-insensitive: a path any channel declares create or modify derives its sibling even when another channel declared it delete (a sub_plan delete plus a flat add, a stage-1 delete plus a stage-2 modify, an amendment re-fold); an own amendment counts as modify because the fix-up re-folds it through `foldScopePaths`.
- **Superset argument.** For every implement stage, served = guard(base + adds + that stage's amendments) plus the fix-up folds. Every base is inside the full union or the slice; the resolver's guard fires whenever implement's does (a stage's amendments only make implement's guard fire less); and every amendment, `allow_create` path and child amendment is folded after the subtraction. So each served set is inside the resolved one. The lifetime widenings (the full-plan union for a non-slice run, every stage's amendments, every `allow_create` entry, a fan-out parent's grants and child amendments, the final sibling fold) mean more code pairs: a run planning `foo.go` now pairs with one planning `foo_test.go`.
- **Visibility.** Every inherited or child read goes through `clearanceInheritedRun(origin, id)`, judged against the ORIGIN run on every hop and for every child: `GetRun`, then refuse a nil row, a row `overlapSameTenant` rejects, or a row in another repository (`errClearanceScopeUnresolved`), so a foreign parent's stages, plan and approval and a foreign child's amendments are never read. `overlapSameTenant` admits an untenanted row, so an untenanted parent in the same repository IS read (D75 item 11): the widening is conservative for clearance. This is not the watch seat's rule: on a seat's watch-status read the confined reader's `GetRun` applies `accountVisible`, an EXACT account match for a seat, and refuses an untenanted parent before `clearanceInheritedRun` is reached. A `GetRun` error is returned wrapped (`scope_read_failed`, or `scope_unresolved` when it wraps the confined reader's refusal).
- **Unknown shapes.** Evidence is `""` on success, else one value and no set:
  - `plan_absent`: no plan on the run or its `ParentRunID` walk;
  - `scope_unresolved`: an unwired artifact, run, audit or scope amendment repository; a depth-capped walk; an approval entry whose plan stage cannot be verified; a parent, ancestor or fan-out child in another account or repository; a decomposed child whose slice does not resolve (an out-of-range `slice_index`, a sub_plan with no scope, or a slice the moves emptied: `requireDecomposedScope`'s 409); a non-slice run whose top-level plan scope is empty (implement serves it unbounded, the runner's `git add -A` fallback);
  - `scope_read_failed`: any read error (plan, approval, `stage_fixup_triggered`, amendments, the children list, a child's amendments, a parent `GetRun`), a malformed plan (never a walk to the parent), or an undecodable approval or `stage_fixup_triggered` payload.
- **Every approval read feeding implement's served scope fails closed at dispatch (#6192 H1, D92).** A partial approval read can serve a WIDER scope than a later successful clearance read resolves, leaving the runner holding a path the clearance no longer reports. A missing `remove_scope_files` leaves the removal unsubtracted. A missing `move_scope_files_to_slice` leaves a moved-away path, and its `*_test.go` sibling, in the source slice. A missing `add_scope_files` or `add_scope_files_to_slice` can trip `subtractScopePaths`' would-empty guard on a set the clearance's guard does not judge empty, so a removed path is kept. A failed `GetStage` lookup would count a row recorded on a non-plan stage as a plan row. So both prompt endpoints read every channel strictly (`prompt.go::readApprovalScopeChannel`, strict): `resolveApprovalAddScopeFilesStrict` for the flat add, the slice grant and the moves' gained side, `requireDecomposedScope` for the moves' lost side, `resolveApprovalRemoveScopeFilesStrict` for the removal, and, on a decomposed parent's fix-up, `parentSliceGrantRecords` (strict) for the union's slice grants (D96). Each walks the run's own read and then its `DecomposedFrom` or `ParentRunID` parent, and each candidate row's stage goes through `approvalEntryStageIsPlanStrict`. Any read or lookup error refuses an implement stage with a retryable 503 `scope_approval_unreadable` and no scope set (`writeScopeApprovalUnreadable`; the message names the failed read, never its cause; the runner's `FetchPrompt` retries a 5xx). `scope_removal_unreadable`, the code the removal-only refusal carried, is a documented alias: treat the two alike. A genuinely absent row (no matching row, or no audit repository) is empty, not an error. A stage the store reports as not found, or a row with no `stage_id`, still folds: a retry cannot change that answer, and the clearance reads such a row as unknown (`clearanceApprovalEntryStageIsPlan`). `scope_overlap_parity_test.go::TestClearanceResolveScope_DispatchApprovalReadsFailClosed` fails exactly ONE read per serve (a per-call selector), swept over every approval read and every lookup of an approval row's stage on both surfaces, in five shapes (the move, add, slice-grant, stage-lookup and removal reads). The sweep (`sweepSingleReadFailures`) rejects a 200 with an empty scope (the runner treats it as unbounded) and requires the named refusal on the dispatch and the render surface independently. `TestClearanceResolveScope_ParentFixupGrantReadFailsClosed` fails only a decomposed parent fix-up's grant row lookup, or one of its approval reads, and `TestClearanceResolveScope_RecoveryChildParentReadsFailClosed` fails each of a recovery child's `ParentRunID` reads alone. `TestClearanceResolveScope_DispatchRemovalReadFailsClosed` fails every read of the run's own, a slice child's parent and a recovery child's parent.
- **Fail-open consumers stay fail-open.** They are advisory or verdict inputs, not served scope, so a refusal would block an acceptance or a review for no scope gain. They are the acceptance prompt's dropped paths (`loadApprovalRemoveScopeFilesFailOpen` on both acceptance surfaces: a missing removal drops the contested-path context, never a criterion), the advisory `overlayOverlapScope`, and the implement-review baseline (`parent_fixup_scope.go::parentFanOutScopeForReview`, through `resolveApprovalRemoveScopeFiles`). A failed read applies no removal. The prompt text's shown set (`shownScopeFilesForPrompt`), trace provenance, the approve-time cap gate's `effectiveScopePathSet` and the acceptance amendment fold also keep the fail-open loaders: none is served scope. The decomposed-parent fix-up union's grant read (`parentSliceGrantRecords`) is NOT fail-open: it is strict on both prompt surfaces (#6192 D96), because a failed stage lookup would count a grant row recorded on a non-plan stage as a plan row and widen the union past the resolved set. Only the review baseline's read of the same channel (`parentFanOutScopeForReview`) stays fail-open. Pinned by `prompt_test.go::TestAcceptancePrompt_ApprovalReadFailsOpen` and `scope_overlap_parity_test.go::TestApprovalRemoveReadFailOpenConsumers`.
- **Why a strict copy, not shared code.** Apart from the approval reads above, implement's readers swallow read errors and log per fold (they degrade toward a narrower serve rather than block a dispatch); the clearance must turn every failed or unconfinable read into unknown evidence and never log (the watch read polls). The resolver reuses the pure helpers (`matchDecomposedSubPlan`, `scopeFilesFromScope`, `scopeFilesFromApprovedPlanFull`, `pathIsLost`, `coupledTestSiblings`) and pins parity by test instead.
- **Read cost.** Per resolved run: one `approval_submitted` and one `stage_fixup_triggered` read, at most one `approval_submitted` read for an inheriting parent, one amendment read and, for a fan-out parent only (a plan with non-empty `decomposition.sub_plans`, the only shape the orchestrator mints children for), one paged children list plus one `GetRun` and one amendment read per child. An ordinary run issues no `ListRuns`. The indexed folds are linear in the declared entries: each fold chain (the full-plan fold, the pre chain, the post-subtraction re-folds) folds into ONE `clearanceScopeIndex` built once, so a wide plan's sub_plans and per-slice grants each cost their own size rather than a copy of the union, and a slice child never computes the full-plan fold (#6192 H2). The `clearanceWorkObserved` seam counts those folds only. Outside them, the slice-grant keys and the lost paths are sorted, and a slice child's move filter (`pathIsLost` in `clearanceSliceFiles`) compares every slice entry with every lost path: slice entries × lost paths comparisons. The watch-status cost and memoization are in `endpoints.md` § "Cross-campaign overlap".
- **Residuals.** (i) `writeApprovalAudit` logs and returns on an append failure (`approvals.go`), so an empty approval read cannot prove that no grant exists; implement shares that blind spot and the resolver mirrors it. (ii) The combined approval scan reads past a channel's first match, so an older undecodable approval row yields `scope_read_failed` where implement would ignore it. (iii) Conservative unknowns allowed by D75: a plan-stage-less recovery child whose top-level scope is empty reads `scope_unresolved` though implement serves the full union; an older undecodable `stage_fixup_triggered` row is `scope_read_failed`; one foreign or unreadable child makes its fan-out parent unknown.
- **Tests.** `scope_overlap_test.go` (`TestClearanceResolveScope_*`: one behavioural arm per fold and guard, each with a by-hand counterfactual recorded in the PR); `scope_overlap_parity_test.go` (`TestClearanceResolveScope_ImplementParity`) serves the REAL implement prompt endpoint (dispatch and render surfaces, dispatch and fix-up passes) and runs the resolver on the same server state per row, asserting served ⊆ resolved plus an explicit want set, or `scope_unresolved`, plus the dispatch-time approval-read refusals (`TestClearanceResolveScope_DispatchApprovalReadsFailClosed`, `TestClearanceResolveScope_DispatchRemovalReadFailsClosed`, `TestClearanceResolveScope_ParentFixupGrantReadFailsClosed`, `TestClearanceResolveScope_RecoveryChildParentReadsFailClosed`), the fail-open consumers (`TestApprovalRemoveReadFailOpenConsumers`) and the linear indexed-fold bound counted through the `clearanceWorkObserved` seam (`TestClearanceResolveScope_BoundedCompositionWork`, no moves seeded); `watch_status_overlap_test.go` pins the reader's id provenance (`TestWatchStatus_OverlapInheritedReadProvenance`: a visible parent's or child's id reaches the audit or amendment read, a hidden or foreign one's never), the seat's refusal of an untenanted parent (`TestWatchStatus_OverlapSeatRefusesUntenantedParent`), a superset-only path pairing (`TestWatchStatus_OverlapSupersetOnlyPathPairs`) and, over `GET watch-status`, the slice-grant, parent-removal and foreign-parent arms (`TestWatchStatus_OverlapInheritedScope`); `watch_status_overlap_bounds_test.go` pins one amendment read per run per composition (`TestWatchStatus_OverlapChildAmendmentReadOnce`).

## Concurrency-group promote (`stage_concurrency_promote.go`, E83.81 / [#4191](https://github.com/kuhlman-labs/fishhawk/issues/4191))

`POST /v0/stages/{stage_id}/concurrency/promote` moves one QUEUED waiter in a local stage concurrency group (ADR-087 `stage_concurrency_slots`) to the front of its group, so a stage that unblocks everyone else is admitted at the next free slot. The ordering, lock order and refusal semantics are the store's: `backend/internal/concurrency/README.md` § "Promote". This file owns the HTTP ladder, the error mapping and the audit row.

- **Ladder, each rung decided before any write.** 503 `concurrency_promote_unconfigured` (nil `Config.Concurrency` or `RunRepo` — without the run repo `requireStageAccount` cannot resolve the account, so the verb refuses rather than run untenanted); 401 `authentication_required`; 403 `run_token_forbidden` (`runBoundTokenRunID`, even for the token's own run — reordering a queue is an operator action); 403 `insufficient_scope` (`id.TokenID != "" && !hasScope(id, "write:runs")`, the `review_rerun.go` shape); 400 `validation_failed` (non-UUID `stage_id`; a body that is not exactly one `{"reason": string}` object; a reason empty after `TrimSpace` or over 1000 bytes). Route tier: `requireStageAccount(memberWrite, …)`, the sibling `/v0/stages` operator controls' (retry, fixup).
- **Strict body decoder (approval condition 2).** `parsePromoteBody` uses its OWN `json.Decoder` with `DisallowUnknownFields` plus a trailing-document check, NOT `decodeSingleJSONBody`, which accepts unknown keys. `{"reason":"x","unexpected":true}` is 400.
- **Delegated operator-agent tokens are ADMITTED**, unlike `review_rerun.go` (which refuses `operator_agent_forbidden`). This is an operational ordering control like dispatch and retry, not an approval; the audit row records `actor` and `actor_kind` (`agent`). Pinned by `TestPromoteQueuedStage_OperatorAgentAdmitted`, so a later tightening is deliberate.
- **Store error mapping.** `run.ErrNotFound` → 404 `stage_not_found`; `concurrency.ErrSlotHeld` → 409 `concurrency_slot_held` (holders are never preempted); `ErrNotQueued` → 409 `concurrency_slot_not_queued`; `ErrWaiterNotLive` → 409 `concurrency_waiter_not_live` (the message tells the operator to re-dispatch first, which re-queues at the tail, then promote); `ErrSlotChanged` → 409 `concurrency_slot_changed`; anything else → 500 `concurrency_promote_failed`, its cause carried only through `internalCauseKey` (the store's transaction rolled back, so nothing changed).
- **Atomic audit.** The handler passes `concurrency.PromoteRequest.Record`, which the store calls INSIDE the promotion transaction after writing `order_key`. It appends `stage_concurrency_promoted` `{stage_id, run_id, group, limit, old_position, new_position, reason, actor}` (actor_kind from `actorKindForSubject`, actor_subject the caller) through `(*Server).promoteAuditAppend` — `audit.AppendChainedTx` in production, or the test-only `promoteAuditAppendOverride` seam on `Server`. A failed append returns an error from `Record`, so the promotion rolls back and the caller sees 500. Lock order is the store's: group lock → stage row → slot row → run row (the append's `LockRunForUpdate`). Unlike `stage_concurrency_queued` / `_admitted` (post-commit, best-effort), the promoted row is never skipped: no promotion commits unaudited.
- **Response.** 200 `{stage_id, run_id, group, limit, promoted, old_position, new_position, holders, audit_sequence}`; a stage already first is `promoted:false` with no `audit_sequence` and nothing written (the store does not call `Record`).
- **Read surface.** `stageConcurrency.Promoted` (`promoted,omitempty`) mirrors `concurrency.Status.Promoted` on the queued arm only; `position` already reflects the new order with no read-path change.
- **Not the merge queue.** This verb never touches `backend/internal/mergequeue`; ADR-093 D7's `merge_queue_promoted` belongs to #4297's own verb.
- **Tests** (`stage_concurrency_promote_test.go`, the `newSCPG` real-Postgres harness): the cross-layer case (handler → store → Postgres → audit → stage reads → host-dispatch marker), one case per auth/body rung and per store refusal (each reads back `order_key` NULL and zero audit rows), the injected append failure (500 and `order_key` read back NULL), the operator-agent admission, the no-op, a mux-level route check, and the OpenAPI assertion for the path and `StageConcurrency.promoted`.

### Watch promotion of a queued stage (`watch_promotion.go`, ADR-151 D2(c) / [#6019](https://github.com/kuhlman-labs/fishhawk/issues/6019))

A watch seat holding `promotion` runs an extra arm on this verb; every other caller is unchanged (no Guard, no new payload keys, no notice). The `promoteQueuedStageRecorded` callers (campaign hotfix, A7 head-of-line) never run it.

- **Before any write.** 401 `watch_seat_invalid` (a watch subject with no resolved seat on the context); 403 `watch_grant_not_held` (defense in depth behind the fence); the stage's run is resolved because this route's binding is payload: missing or of another account is 404 `stage_not_found`, another repository of the seat's account is 403 `watch_repository_mismatch`; a live merge-candidate verify trigger on the stage (a held verify pass, ADR-092 Q4) is 403 `watch_promotion_not_granted`, and an unreadable trigger is 503 `watch_promotion_unverifiable`.
- **Commit.** The store's promote runs INSIDE `WatchSeatRepo.WithLiveSeat`, ON its transaction (`PromoteRequest.Tx`, a savepoint; a seat retired first answers 401 `watch_seat_retired`, nothing recorded) with `PromoteRequest.Guard` (concurrency README § "Promote guard"), under every group lock and before the order-key write, so a refusal writes nothing. The order key, the act row and the seat's FOR SHARE lock commit or roll back together: a failed seat commit leaves nothing committed (`TestWatchTraffic_SeatTxFailureRollsBackPromotion`). The Guard reads only on the transaction it is handed, so one act holds ONE connection and never waits for a second while holding it: concurrent watch promotes progress on a saturated pool (`TestWatchTraffic_SaturatedPoolWatchPromotesProgress`).
- **Guard rules.** The held verify pass is re-checked first, under the locks (403 `watch_promotion_not_granted`). A passed waiter of another repository is 403 `watch_promotion_crosses_repository`, with no details: the refusal names no foreign stage, run or repository. A passed waiter carrying an order key is checked against its LATEST `stage_concurrency_promoted` row for that `stage_id`: an agent row admits; the ADR-094 A7 head-of-line row admits, exactly actor kind `system` AND reason `head_of_line` AND subject `system:merge-queue-head-of-line-promote` (an A7 promote does not count as a non-agent promotion, ADR-094 A7); every other non-agent row, the campaign-hotfix auto-promote included (it carries the operator's expedite intent), stands: 403 `watch_promotion_past_human_promotion` with `details.basis` `non_agent_promotion`; a newer row on that run whose payload cannot be read is the latest and is not passable (basis `non_agent_promotion`); no matching row fails closed with the same code and basis `promotion_record_missing`. A chain read error is 503 `watch_promotion_unverifiable`.
- **Refusal rows.** 403s write their `watch_action_refused` row through `writeError`'s hook; the 401s, the 404 and the 503s append it explicitly, so each refusal writes exactly one.
- **Act and notices.** A changed watch act's `stage_concurrency_promoted` row adds `seat_id`, `seat_generation`, `passed` (stage ids) and `notice_runs` (the promoted run plus every passed run, deduplicated, never capped); after commit `startWatchActNoticeDelivery` owes each a notice (`watch_act_notice.go`). A no-change promote writes no act and sends nothing. The act takes effect at the next admission only: holders are never preempted (`concurrency_slot_held`).
- **Host-group counts.** When the binding group is host-scoped (`host:*`, `local-implement:*`, `local-verify:*`), the watch's 200 and `promoted:false` bodies withhold `limit`, `old_position`, `new_position` and `holders[]` (zero values and `[]`), and so does the act row's payload (`watchWithholdHostGroupCounts`' rule): those groups count other repositories' work.
- **Tests** (`watch_promotion_test.go`): one per rung and Guard rule, the A7 exemption and its near misses, the in-Guard held-pass re-check, the host-group redaction, the retired seat, the notice fan-out, the no-change path and the unchanged human caller.

## Head-of-line admission (`stage_concurrency_head_of_line.go`, ADR-094 A7 / [#5683](https://github.com/kuhlman-labs/fishhawk/issues/5683))

The host-dispatch marker promotes a LIVE merge-queue head's verify pass in its concurrency set, so the pass the whole base waits on takes the next free slot instead of queueing FIFO behind work that does not unblock the line. The store placement is `backend/internal/concurrency/README.md` § "Placement modes".

- **Trigger.** `headOfLineAdmitPromote` runs on EVERY not-admitted (queued 409) answer of `admitGroupedStage`, at any position, 1 included, AFTER the campaign-hotfix auto-promote (A7 item 3). It acts only when the stage is an implement, its resolved set contains `local-verify:<host>` (only a stage with a live merge-candidate verify trigger routes there, `resolveStageConcurrency`), and `mergeCandidateQueueForRun` returns the run's entry in state `live`. A held entry, a run with no entry or an ordinary implement is never promoted.
- **Once per episode.** A `StatusForStages` pre-check skips a waiter already `Promoted` (any writer: operator, hotfix or an earlier A7 pass) before the promote transaction is entered (the `campaign_dispatch_hold.go` shape); inside it, the store's `ErrAlreadyPromoted` stays the authority.
- **Placement.** `promoteQueuedStageRecorded(..., concurrency.PlaceBehindPromoted)`: behind every fresh waiter carrying a promotion, ahead of every fresh unpromoted waiter, in every group of the set. A pass already in place is still keyed through an audited promote that does not move it (`old_position == new_position`), so a later A7 pass for another base lands behind it. A later operator promote of another waiter wins (the operator's default mode keys ahead of everyone), and the pass is not re-promoted over it.
- **Actor and audit.** `stage_concurrency_promoted` with reason `head_of_line`, actor kind `system` and subject `system:merge-queue-head-of-line-promote`, appended inside the promote transaction like every promote row. Holders are never preempted (`ErrSlotHeld`).
- **Hotfix interplay (intended).** An expedited campaign item's live-head pass behind another waiter is promoted by the hotfix (default mode) and A7 then skips it. At position 1 the hotfix does nothing (it acts only on position > 1), so A7 keys it in place; a later operator promote of another waiter then puts that waiter first, and neither the hotfix nor A7 re-promotes the pass, because both see `Promoted`.
- **Fail open (A7 item 4).** Every failure keeps the FIFO answer and the 409; the next marker re-POST retries. A queue or status read error and `ErrNoPlacement` log WARN, a promote or audit failure rolls back and logs WARN, `ErrAlreadyPromoted` logs at debug. An unreadable trigger routes the stage as an ordinary implement, so A7 is not attempted.
- **Tests** (`stage_concurrency_head_of_line_test.go`, real Postgres through the marker; the merge-queue entry state is scripted over the real store): ahead of capacity-bound waiters with one holder released (`AheadOfCapacityWaiters`), ahead of a verify waiter, a held entry not promoted, behind an earlier operator promote, a later operator promote wins with no second store call, two live heads in promote order, in-place keying at position 1, the hotfix first, the hotfix pass keyed in place at position 1 and not re-promoted, one fail-open subtest per failure mode (entry read error, status read error, `ErrNoPlacement`, promote error, audit append rolled back, unreadable trigger), and a rewritten status read (`StaleStatus`: a not-queued status reaches no promote; a status that misses the pass's promotion reaches the store, whose `ErrAlreadyPromoted` keeps the operator's later promote first with no second row).

## Stale-restart forfeit on stage_concurrency_queued (`stage_concurrency.go`, [#5725](https://github.com/kuhlman-labs/fishhawk/issues/5725))

When a waiter's queued rows lapsed past `QueueTTL` and its next marker re-POST restarted the set at the tail, it lost its FIFO place. The concurrency store reports that forfeit on the queued verdict (`Admission.RestartReason`, `PreviousEnqueuedAt`, `RefreshGap`; `backend/internal/concurrency/README.md` § "Admit, step by step" step 4), and `emitStageConcurrencyQueued` makes it visible on the existing `stage_concurrency_queued` category. No category is added.

- **Keys.** The stage_concurrency_queued row's `restart_reason: stale_restart`, `refresh_gap_seconds` (whole seconds the stage went unrefreshed, from two database clock values, at least 60) and `previous_enqueued_at` (RFC 3339, the forfeited episode's `enqueued_at`). They appear together, on the lock-hit and the contended (lock-miss) queued paths alike.
- **Absent otherwise.** A first enqueue, a held previous episode's restart, and a set change with no stale row write the row with none of the three keys: absent, never null or empty. The admitted row, the 409 `concurrency_slot_queued` details, the auto-promote calls and the read surfaces are unchanged.
- **Ordering unchanged.** The forfeit is reported, not repaired: ADR-104 A3 item 3 keeps the restart at the tail.
- **Best-effort.** Post-commit like the rest of the row: a nil `AuditRepo` or a failed append logs a WARN and never changes the response.
- **Tests** (`stage_concurrency_test.go`, the `newSCPG` real-Postgres harness): `TestHostDispatch_StaleRestartQueuedAuditRow` crosses marker HTTP, handler, store, Postgres, audit append and the audit list handler (`GET /v0/runs/{run_id}/audit`). It asserts the three keys on the stale restart's row and their absence on the first episode's row. `TestHostDispatch_ConcurrencyAuditRows` asserts their absence on a fresh queued row.

## Stage terminal-wait long-poll (#1252, E24.X)

The SDK-independent REST analogue of the scope-amendment `?wait` long-poll, applied to stage settledness so a DETACHED operator-side watcher (a backgrounded shell poll) has ONE authoritative completion signal.

`GET /v0/runs/{run_id}/stages/{stage_id}` (`run_stage_wait.go::handleGetRunStage`) resolves a stage by the durable ADR-037 `(run_id, stage_id)` handle and returns the canonical `Stage` shape plus a wait envelope (`state`, `terminal`, optional `next_action`).

- `terminal` is keyed off the `run.StageState.IsSettled()` classifier (`backend/internal/run/run.go`) — true for the three terminal states (`succeeded`/`failed`/`cancelled`) AND the parked states (`awaiting_approval`/`awaiting_children`/`awaiting_input`/`awaiting_scope_decision`/`awaiting_deploy_approval`/`awaiting_host_dispatch`), false for the in-flight states (`pending`/`dispatched`/`running`/`awaiting_deployment`). `awaiting_host_dispatch` (#1912) is settled — a runner_kind-locked-`local` agent stage parked for a host/operator spawn, released by the host-dispatch marker. `IsTerminal()` is left UNTOUCHED for its narrower transition-table callers.
- Optional `?wait=<0..30>` (`parseRunStageWaitSeconds`, clamped) holds the connection via `awaitStageSettled` — a `time.After(deadline)` / `time.NewTicker(runStageWaitPollInterval)` / `r.Context().Done()` select modeled byte-for-byte on `awaitScopeAmendmentDecision` — returning the moment the stage settles, at the cap (last-read still-unsettled stage), or on client disconnect. A transient re-read error returns the last-good stage at 200 (never a 500).
- Auth mirrors `handleListScopeAmendments`: anonymous → 401; a run-bound `fhm_` token needs `mcp:read` (else 403 `insufficient_scope`) AND must match the path run (else 403 `cross_run_stage`); operator bearers pass. A stage whose `RunID` != the path run is 404 `stage_not_found` (handle consistency).
- `next_action` reuses `applyDriveSurfaces` (`runs.go`) — best-effort, omitted for non-drive/terminal runs, never fabricated.
- Composes existing repo reads only (`RunRepo.GetStage`/`GetRun`, `AuditRepo.ListForRunByCategory`); no orchestration/runner/MCP-tool contract change.
- Companion to the `dispatch_stage` durable non-blocking dispatch work (#1232) that will make the single-session in-band decision native.

## Runner terminal-failure self-report on reap-failure (`reap_failure.go`, E45.73 / #3598)

`POST /v0/runs/{run_id}/stages/{stage_id}/reap-failure` gains a second caller: the runner itself, when a terminal signed-egress upload (the trace upload that would otherwise settle the stage) is what failed, so the stage no longer sits `running` behind a dead process until the dispatch watchdog.

- **Entitlement switch (mirrors `handleFileProductReport`, #1274).** Anonymous → 401 first. A run-bound `fhm_` token (`runBoundTokenRunID`) for ANOTHER run → 403 `run_not_entitled`; for ITS OWN run → admitted WITHOUT `write:runs` (run-bound tokens carry `mcp:read`, never `write:runs`); any other bearer keeps the `write:runs` requirement (403 `insufficient_scope`); an empty-`TokenID` cookie session is admitted. The route stays `requireRunAccount(adminWrite, …)`: `enforceAccount` role-bounds only a resolved OAuth cookie, so a bearer is governed by ownership plus this switch. Nothing is tightened — the auth-change impact inventory is empty.
- **Both pins are REQUIRED on the run-bound arm.** `expected_state` (400 `expected_state_required`) and `expected_attempt` (400 `expected_attempt_required`), the latter decoded as `json.RawMessage` with the same absent/null/empty three-state discipline as `expected_state` (`validateReapExpectedAttempt`). WHY a state pin alone is insufficient: a retried attempt is ALSO `running`, so attempt A's late report satisfies `expected_state=running` against attempt B.
- **The attempt identity** is `run.StageAttemptToken(stage.DispatchedAt)` — migration 0072's trigger re-stamps `dispatched_at` on every transition INTO `dispatched`. The prompt envelope echoes it as `stage_attempt`; the runner sends it back verbatim; it is compared only as an opaque string rendered by that one helper (no cross-clock comparison, #3048).
- **The control is the in-transaction predicate, not the pre-check.** With an attempt pin, `failStageForReap` routes EVERY write of the walk (both `dispatched → running` and `→ failed`) through `run.StageAttemptCASTransitioner.TransitionStageFromAttempt`, which compares state and attempt against ONE row-locked read inside the write's own transaction. A `StageAttemptChangedError` → 409 `stage_attempt_superseded` (`details {stage_id, expected_attempt, actual_attempt}`), no audit, no advance. The handler ALSO compares the pin against its loaded row, answering the byte-identical 409 — a FAST PATH only: the load and the write are separate reads, and a full running(A) → failed → retry → pending → dispatched → running(B) cycle between them satisfies a state-only predicate. Deleting the pre-check leaves behaviour identical (`TestReapStageFailure_RunBoundStaleAttemptAfterRetryRefused` stays green); reverting the predicate to state-only reddens `TestReapStageFailure_RunBoundReDispatchBetweenLoadAndWriteRefused`, whose repo wrapper re-dispatches between the load and the write.
- **Capability absent → loud refusal.** A repo that implements `StageCASTransitioner` but not the attempt sibling makes an attempt-pinned reap return `errReapRepoNotAttemptCAS` → 503 `attempt_pinned_reap_unsupported`, nothing transitioned — never a degrade to a state-only write. An EMPTY pin never probes for the capability, so the detached reaper's and `run_children`'s unconditional walk is byte-for-byte unchanged. Unreachable against postgres (compile-time assertion in `run/postgres.go`).
- **Audit provenance, run-bound arm only.** The `dispatch_reaper_failed` payload adds `reported_by: "runner"` and `reported_attempt` (the accepted token) — derived from the verified identity and the verified precondition, never a caller field — and NOT in the shared `reapFailureAuditPayload`. The run-bound arm gets no #4816 episode stamp, so a runner self-report never produces parking evidence.
- **Operator episode stamp (#4816).** The OPERATOR `dispatch_reaper_failed` row (a `write:runs` token or a session, conditional or not) carries `failed_at` + `retry_ordinal`: the failed stage's failure episode (`run.InfraParkEpisode` over the row the failing CAS returned — `ended_at`, `self_retry_count`), never a request field (the body decoder disallows unknown fields). It is written only when this handler performed the transition, never on the run-bound arm or the `acceptance_verdict_unshipped` marker (which shares the builder and keeps its key set). The operator payload's key set is therefore the shared builder's keys plus these two — a conscious, FO-ratified supersession of #2699's "unconditional key set is unchanged" condition, pinned by `TestReapStageFailure_UnconditionalAuditPayloadKeySet`. Its only reader is `run.ReadInfraParkHistory`: a `runner_lost` operator reap of a live merge-candidate verify-only pass, stamped for the stage's current episode, parks the run instead of failing it.
- **Why the category is reused.** `dispatch_reaper_failed` with category C is what the fix-up delivered-nothing refund (#1957) and its mcpserver `review_action_hint` mirror union on; a new category would be invisible to both.
- **Wire contract.** `reapFailureRequest` ↔ the runner's `upload.reapFailureRequestBody` is the `reap_failure_request` `ModeExact` pair in `backend/internal/wirecontract` (tag parity holds across the `json.RawMessage`/`string` type asymmetry), and the shared golden `testdata/wire/reap_failure_self_report.json` is read by the prompt-envelope test, the end-to-end handler test and the runner's client test.

## Attempts of a plan stage (`plan_execution.go`)

Every plan upload, trace upload, prompt request and failure report is about one attempt of a stage, `stages.execution`
(`run/README.md` § "Stage attempts"). It counts only while the stage is in that attempt.

| Request | Names the attempt with | Without it |
|---|---|---|
| plan upload | `X-Fishhawk-Stage-Execution`: the prompt's `stage_execution` | accepted in the first attempt, then 409 `stage_attempt_required` |
| trace upload | the same | plan stages: as above. Other stages: accepted |
| prompt | the same header: the number of the host's admission, `manual`, or `unknown` | plan stages: as above. Other stages: accepted |
| `reap-failure` | `expected_execution`: the number of the host's admission | plan stages, unless `expected_state` is sent: as above. Other stages: accepted |

A number that is not the stage's current attempt is 409 `stage_attempt_superseded`. A refused request does not change the current attempt; what it had stored before the stage was reopened stays with the earlier one.

- **The control is the comparison under the stage lock**, in every stage change, stored plan and entry that starts a
  review or accepts the upload. Entries that only report something are not compared. The check at the start of the request is the
  fast path. The uploads' branches log a failed transition and go on, so `attemptWriter` replaces their answer with the
  refusal once a write was refused.
- **A refused upload leaves a `plan_upload_refused` or `trace_upload_refused` entry** with its hash and size, never its
  text. What the runner of a refused trace has spent is still recorded (`cost_recorded`) and counts for the budgets.
- **A trace settles a plan stage only with a plan of the same attempt** (`planArtifactExists`): the runner sends the
  trace first, and the plan of the attempt before would open the gate or, without one, start the next stage.
- **No upload moves a stage out of `failed`** (`settleStage`). A failure that arrives while a trace or a plan is
  processed stands. A failed fix-up still goes back to its gate (`run.RestoreFixupStage`).
- **The Advance that a trace triggers and the answer to the trace** write nothing to the stage, so they are not under its
  lock. The attempt is read again right before each of them. If the read before the Advance finds the stage reopened,
  the run is not advanced and the runner gets the 409; if only the read before the answer finds it, the run has been
  advanced and the answer becomes the 409. A reopening after a read, or a read that fails, is not noticed by it.
- **A plan belongs to its attempt** (`artifacts.execution`). The same bytes in the same attempt return the stored plan;
  in a new attempt they are stored again, with their own id and review round.
- **Automatic retries** (`plan_schema_retry`, `plan_scope_retry`, `plan_generated_surface_retry`) spend their entry and
  reopen the stage in one transaction (`reopenPlanStageUnderBudget`).
- **A stage whose runner was refused stays `dispatched`** until its host reports the exit. A host that names no attempt
  cannot, so clear it with `fishhawk_reap_stage`.
- **Not signed.** The header protects an attempt from a runner that comes back late, not from a holder of the run's key.

Tests: `plan_upload_attempt_pg_test.go`, `trace_attempt_pg_test.go`.

## Reap-path fix-up recovery (`reap_failure.go`, [#4856](https://github.com/kuhlman-labs/fishhawk/issues/4856))

The #788 fix-up recovery (`fixup.go::maybeRecoverFixupFailure`) had two callers: the trace path (`trace.go::advanceAfterFailure`) and the PR-failure path (`pullrequest.go`). A fix-up re-dispatch that died before it uploaded anything reached neither. The runner's pre-agent `fixup_base_mismatch` exit is one such death. It lands on the reap-failure endpoint, which failed the stage and called `Orchestrator.Advance`, so the intact original work and its review gate were lost to an optional fix-up. `handleReapStageFailure` is now the third caller, through `maybeRecoverReapedFixupFailure`.

- **Both reap arms.** The recovery runs for the operator reap (a `write:runs` token or a session, conditional or not) and for the run-bound, attempt-pinned runner self-report (#3598). The pre-agent `fixup_base_mismatch` exit reaches the self-report arm. A run-bound token is admitted only on that arm, with both pins (400 `expected_state_required` / `expected_attempt_required` otherwise) and only for its own run (403 `run_not_entitled`); each refusal comes before the recovery.
- **Ordering.** The call runs AFTER the `dispatch_reaper_failed` append and BEFORE the `Advance` block. The reaper row is therefore the first delivered-nothing signal in the pass's refund window, and `stage_fixup_recovered` follows it. On recovery the handler re-reads the stage, answers 200 `{transitioned:true, stage_state:<restored state>}` (`succeeded` or `awaiting_approval`) and returns without `Advance`, as the trace path does. A failed re-read is a WARN and reports `failed`. Every non-recovered path is unchanged.
- **Guards, each falling through to today's fail-and-`Advance` path.** (1) A LIVE merge-candidate verify-only pass owns the stage (`liveMergeCandidateTrigger` non-nil), or its trigger is unreadable or malformed. #4816's `runner_lost` park of such a pass is untouched. (2) A LIVE conflict-resolution pass owns the stage (`liveConflictResolutionTrigger` non-nil), or its state is unreadable. Either live pass restores from its OWN trigger anchors, so restoring from an older fix-up trigger would be wrong. (3) The newest `stage_fixup_triggered` is no longer ACTIVE (`reported_head.go::fixupTriggerActive`): `fixup_pushed`, `fixup_no_changes` or `stage_fixup_recovered` after it, or a confirmed supersession, has spent it, or its state is unreadable. A spent trigger means the reaped dispatch is not that pass, for example a later `retry_stage` re-dispatch. A pass that pushed and then died is therefore not recovered here. The handler's own `dispatch_reaper_failed` row spends nothing. A read error never restores from a possibly stale trigger. After the guards, `maybeRecoverFixupFailure` keeps every rule it applies on the other two paths: the implement-stage check, the most-recent trigger, `run.RestoreFixupStage`, the #5249 acceptance re-park restore, the #3395 round closure and the `stage_fixup_recovered` row. Any miss there, such as an unparseable `reparked_review_stage_id`, also falls through.
- **Refund.** A category-C reap leaves two category-C signals in the pass's window: `dispatch_reaper_failed` and `stage_fixup_recovered` with `source_failure_category: C`. `fixupRefundedPasses` asks one question per window, so the pass is refunded exactly once and the next `fishhawk_fixup_stage` is admitted within the normal budget. A category-B reap still recovers the stage but consumes the pass.
- **MCP.** `fishhawk_reap_stage` mirrors the restored `stage_state`, and on a transitioned reap that is not `failed` its `next_step` names the restored gate instead of `fishhawk_retry_stage` (`mcpserver/reap_stage.go`). The detached reaper, `run_children`, the host dispatcher and the runner discard the result.
- Tests (`reap_failure_fixup_recovery_test.go`): `TestReapStageFailure_FixupRedispatch_RestoresReviewGate` (operator arm), `_SelfReportFixupRedispatch_RestoresReviewGate` (run-bound arm), `_RealFixupThenReap_RestoresGateAndRefundsPass` (real fix-up, reap and second fix-up handlers), `_LiveMergeCandidatePass_NotFixupRecovered`, `_LiveConflictResolutionPass_NotFixupRecovered`, `_RecoveryTriggerReadError_KeepsFailurePath`, `_MalformedMergeCandidateTrigger_KeepsFailurePath`, `_SpentFixupTrigger_StaysFailed`, `_SpentTriggerThenRetryRedispatch_StaysFailed`, `_FixupRestoreFails_FallsThroughToAdvance`, `_NoFixupTrigger_FailsAndAdvances`, `_RecoveredStageRereadFails_ReportsFailed` and `_RunBoundTokenRefusedOnOperatorRoute`.

## Verify-failure (reverify) held-commit resume (`prompt.go` / `pullrequest.go`, E83.80 / [#4190](https://github.com/kuhlman-labs/fishhawk/issues/4190))

A standalone open-PR stage whose committed gate failed category C after a successful agent pass can report a `reverify` checkpoint for the original agent change. Dispatch requires a recorded `verify_resume_checkpoint`. The runner's local `refs/fishhawk/checkpoints/<run>/<stage>-verify` ref alone cannot authorize a resume.

If the first and last committed verify trees differ (#5596), the runner can save the last headed `verify_run` for inspection even after a scope fold, later Git failure or amendment wait expiry. It excludes later uncommitted edits. The category A manifest or B/C failure report names the full SHA and ref as `inspection-only verify head`. The failed head can contain unreviewed fix or auto-format edits outside policy evaluation. The failed trace can describe only the original diff and reverify sends no replacement trace. Retry needs a fresh agent pass. Review and verify the edits before reuse.

Before retry, use `inspect_checkpoint_ref`’s `params.ref` with `git show <ref>` in the runner host's repository. Compare the commit with the failure SHA. The next pin for this run and stage can replace even a previously verified head, and a successful push releases the ref. Look up a displaced commit with `git show <earlier-sha>` while the local repository retains it.

- **Recording (`pullrequest.go`).** A `/pull-request` failure report with `resume_kind: "reverify"` records `{branch, head_sha, base_sha}` (+ the optional agent PR text) under its OWN audit category, `verify_resume_checkpoint` (`CategoryVerifyResumeCheckpoint`), appended AFTER `pull_request_failed` so it wins newest-wins — and ONLY when the report newly fails the stage category C (`newlyFailedC`: the handler-loaded state is not `failed` and `FailStage` succeeded). A stage the trace upload already failed (a category-B policy violation or gating-review reject, or a trace-time category C: `no_diff_captured`, the #5264 `verify_infra_tempfail` exit-75 reclassification, the #5812 `verify_gate_no_verdict` runner-declared no-verdict reclassification or the #5807 `diff_coverage_not_measured` OOM-attested coverage reclassification), a category-B report, or a `FailStage` error records nothing, so a later override retry is never served a rejected tree. A trace-time `verify_infra_tempfail`, `verify_gate_no_verdict` or `diff_coverage_not_measured` stage therefore retries as a full agent re-run with the full review path, never a reverify resume: for `verify_gate_no_verdict` the runner still sends its `/pull-request` failure report (its committed gate failed, so the #5535 short-circuit does not apply), but `failPullRequestStageWith` sees the stage already failed, keeps the trace-time C and arms no checkpoint. For `diff_coverage_not_measured` the #4190 report does not fire: the runner computes `committedGateFailed` before the post-gate diff-coverage demotion, so it is false. The runner sends a report only through the #5535 held-stage backstop, and only when the trace 202 left the stage `running`; when the trace arm has already failed the stage C, it sends no report. Either way no checkpoint arms. It cannot loop: each failure is one infra-park episode, and once `run.InfraFailureParkRetryBudget` parks are spent the next exit-75 failure fails the run with a `stage_infra_park_budget_exhausted` row (`TestShipTrace_VerifyInfraTempFail_ParkBudgetExhaustsToTerminal`). The loaded state decides because `FailStage` on an already-failed stage is a same-state no-op that returns nil. `recordPushResumeCheckpoint` is generalized over `(category, kind)`; the push call's payload is byte-identical. A reverify checkpoint records NO `verified_tree_sha`, even when the report sends one: the held tree is the one that FAILED verify, and a recorded tree would be named as "verified" by any later `verified_tree_discarded` row. The empty-kind allow-list on the `pull_request_failed` payload is unchanged, so `reverify` can never be laundered into a `pr_open` `push_checkpoint`.
- **Rollback property.** Same as `push_resume_checkpoint`: a backend that predates the category never queries it, so a reverted resolver sees only a checkpoint-less `pull_request_failed` and the retry is a full agent re-run. An OLD backend receiving `resume_kind: reverify` records nothing (the allow-list skips it and the post-append switch has no default).
- **Resolution (`prompt.go`).** `newestPushCheckpoint` walks the category as a carrier AND an invalidator (`pushCheckpointCategories`) and derives `resumeKindReverify` from the category alone. `resolvePushCheckpointResume` serves it as `held_commit_resume_kind: reverify` with the held coordinates and PR text and NO `held_commit_verified_tree_sha`. TOTAL DECLINES (no held-commit fields; the retry is an ordinary agent re-run): no `reverify-resume` token in `X-Fishhawk-Runner-Capabilities` → `runner_capability_absent`; a decomposition child → `child_resume_kind_unsupported` (the runner never arms reverify for a child, and its consume arm ends in the standalone PR-open tail); a fix-up dispatch → declined by the fix-up arm after the newest-wins read (reason `fixup_dispatch`, #3641). With no recorded tree, a decline writes no `verified_tree_discarded` row.
- **Retry.** `retryStageAs`' keep-concerns decision reads `newestPushCheckpoint`, so a resumable reverify checkpoint keeps the prior round's implement-review concerns exactly like a push one (the optimistic #3621 rule: if the dispatch later falls back to an agent pass, the concerns are stale and get waived — for example, an OLD runner claims the dispatch and the prompt gate declines it, recording `verified_tree_discarded`; and when `maybeRecoverFixupFailure` returns false the stage stays failed, a retry keeps the concerns, and the re-dispatch is a fix-up that now declines with `fixup_dispatch`). Ahead of it, the #4816 gate (`retryReplaysLiveMergeCandidatePass`): a retry (ordinary or override) of an implement stage whose newest merge-candidate verify trigger is still live and populated replays that verify-only pass (the prompt resolves the trigger first and exclusively, ADR-090 D3), so it keeps the concerns, writes no `verified_tree_discarded` row, and records `replay_kept_reviewed_tree: true` on its `stage_retried` / `stage_override_retried` receipt (the key is present only when true). An unreadable, malformed or consumed trigger falls back fail-safe to today's supersede.
- **Not an activity category.** `verify_resume_checkpoint` is registered in `backend/internal/audit/categories.go` and deliberately NOT in `issuecomment`'s `activityCategories`, like `push_resume_checkpoint`.
- **Wire.** `resumeKindReverify = "reverify"`, `capabilityReverifyResume = "reverify-resume"` and the category are pinned by `TestResumeKindWireValues` against the same literals the runner's twin test pins; the full capability header a current runner sends is `push-resume,merge-candidate-verify,child-push-resume,reverify-resume,review-obligation-resume,merge-candidate-train-verify`. The shared golden `testdata/wire/reverify_failure_report.json` is the runner-marshalled failure body: the backend posts it through the real handler (`TestShipPullRequest_FailedReverifyRecordsVerifyResumeCheckpoint`, and the handler → audit → resolver crossing `TestReverifyCheckpoint_FailureReportThenPromptServes`), the runner asserts its marshalled body equals it. No struct field is added on either side, so `wirecontract` gains no row.

## Stage progress heartbeat ingest (`stage_progress.go`, E48.96 / #2541)

`POST /v0/runs/{run_id}/stages/{stage_id}/progress` (`handleReportStageProgress`) projects the runner's mid-execution `stage_progress` heartbeat onto the stage row so an operator poll returns `last_event` / `turns_this_attempt` / `tokens_this_attempt` (via the `Stage.progress` field, and the derived `elapsed_seconds` on the MCP stage-wait status) instead of a single `running` bit.

- **Tier + own-run entitlement (#4483).** Registered at `memberWrite` on the byte-identical path shape as the sibling host-dispatch route; the tier bounds the tenant account only. `authorizeStageProgress` then runs right after `run_id` parses, before `stage_id` parsing and the body decode: a run-bound `mcp:run:<uuid>` token (the runner's heartbeat bearer, `mcp:read` only) is admitted when its run equals the path `run_id` and refused 403 `run_not_entitled` (`details.run_id`) otherwise; every other caller goes through `requireWriteScope("write:runs")` (anonymous 401, a bearer without `write:runs` 403 `insufficient_scope`, a cookie session admitted). **No new token capability is introduced**: `runner/internal/upload`'s `ReportStageProgress` already sends the `fhm_` token minted for its own run. Tests: `TestReportStageProgress_ForeignRunBoundToken_Refused`, `_ReadOnlyToken_Refused`, `_Anonymous_Unauthorized` (each reads the stage's committed progress back) and `_WriteRunsOperator_Admitted`; the mux-driven suite carries the run's own run-bound bearer through the real `bearerAuth`.
- **Consumer-side narrow capability.** The handler type-asserts `s.cfg.RunRepo` for `stageProgressStore` (the `runCostRecorder` / `runnerKindResolver` precedent); a RunRepo that does not implement it answers `503 progress_unsupported` rather than panicking. `run.StageProgressStore` is the concrete-repo capability it mirrors.
- **Input validation.** `run_id`/`stage_id` are parsed as UUIDs (400 `validation_failed`); the body is decoded with `DisallowUnknownFields` (an unknown field → 400); a negative `turns_this_attempt`/`tokens_this_attempt` → 400; the optional #4023 phase fields are checked by `validateProgressPhase` right after the counters and before the stage lookup — a `phase` other than empty / `agent` / `gate`, or a negative `phase_elapsed_seconds` / `gate_budget_seconds` / `gate_remaining_seconds`, → 400 `validation_failed` with `details.field` naming it; `last_event` is CLAMPED to `progressLastEventMaxLen = 128` runes; `reported_at` is NOT read from the body at all — the ingest UPDATE stamps it from the DATABASE clock (`jsonb_set(..., to_jsonb(now()))`, #3084), so the runner cannot set it and the backend process contributes no timestamp either.
- **Phase fields + wire contract (#4023).** `stageProgressReport` carries `phase`, `phase_elapsed_seconds`, `gate_budget_seconds`, `gate_remaining_seconds` and `gate_verifying`, all `omitempty`, mapped one-for-one onto `run.StageProgress` and served back on the stage read (`reads.go` `stageProgress`, omitempty, so a phase-less row serves the pre-#4023 shape). The struct is the consumer of the `stage_progress_report` ModeExact pair in `backend/internal/wirecontract` (emitter: the runner's `reportStageProgressBody`), and the gate-phase bytes are the shared golden `testdata/wire/stage_progress_phase.json`, which the runner asserts its marshalled body against and `TestReportStageProgress_GatePhaseGoldenPersisted` POSTs through the real mux. Version skew: an OLD fishhawkd 400s a phase-bearing heartbeat under `DisallowUnknownFields`; the runner's reporter logs and drops it, so only the display is lost. Tests: `TestReportStageProgress_InvalidPhaseRejected`, `_NegativePhaseElapsedRejected`, `_NegativeGateBudgetRejected`, `_NegativeGateRemainingRejected` (each reads the seeded progress back unchanged), `_AgentPhaseAccepted`, and `TestGetStage_ProgressCarriesPhaseFields` (raw read bytes).
- **The 409 `stage_terminal` refusal IS the UPDATE's own `WHERE state NOT IN (...)` predicate** (`RecordStageProgress`, `:execrows`): a heartbeat that arrives after the stage settled matches zero rows (`applied=false`) and is answered 409 with `details {stage_id, state}` — no read-then-write window (#2536). Success is `204 No Content` (the reader is the stage read). The stage-belongs-to-run handle is verified (404 `stage_not_found` on mismatch), mirroring host-dispatch.
- **`updated_at` side effect (condition 4).** The heartbeat UPDATE bumps `stages.updated_at` every ~15s via the `stages_set_updated_at` trigger. The one consumer that observes it is the dispatch watchdog (`state='dispatched'`, which a stage holds during agent execution); the audit + the design-question note live in `run/README.md` and migration 0070.

## Fix-up concern delivery: route-time fit + id pairing (#4284)

The fix-up prompt carries EVERY routed concern. Before #4284 the renderer packed the operator concern and every routed note into one 4000-byte block and tail-dropped the rest, so a pass could mark a concern `addressed_pending` that the agent never saw (run `ea938249` lost the operator's liveness concern, run `1f4c218c` the executor items). The renderer now never drops a list item (`backend/internal/prompt/README.md`, `MaxFixupConcernBytes = 12000`); the server side is three pieces.

- **One mapping (`prompt.go::fixupPromptConcerns`).** The prompt-serve resolver and the route-time check map `[]planreview.Concern` onto `[]prompt.FixupConcern` through the same helper: `Text = fixupConcernLine(c)`, `AcceptanceDerived` from the acceptance provenance, `Operator` for an `operator`-category concern that is not acceptance-derived (rendered first and never trimmed). The server's `selected` order and the audit `concerns` array are never reordered — the operator-first partition happens inside the renderer.
- **Id pairing (`resolveFixupConcerns`).** The newest stage-bound `stage_fixup_triggered` payload's `concern_ids[i]` is stamped on `concerns[i]` ONLY when the two arrays have the same length — the rule `resolveRoutedFixupConcerns` already applies. The HTTP `concern_ids` path (with or without a minted operator concern) and auto-drive are length-matched, so each concern renders as `(concern <id>) [sev/cat] …`. The deferred-acceptance release (id-less acceptance concerns beside id'd review concerns), a degraded operator-concern mint, the positional path and merge-candidate are not, and render every concern id-less rather than under a misattributed id.
- **Route-time fit (`fixup.go::fixupStageAs`, before the pre-flight and `run.FixupStage`).** `fixupRouteFit` renders the pass's concerns with the REAL renderer (`prompt.FixupConcernsFit`), with `prompt.FixupConcernIDPlaceholder` (36 bytes) on every concern: the operator concern's id is not minted yet (it is minted after this check, once `run.PreviewFixupStage` admits the pass and before the trigger append, #4815), and a block never shrinks as an id grows, so a set that fits here fits at serve time. When the trusted block cannot fit even at its minimum (every summary line, operator concerns in full), `fixupStageAs` returns `*fixupConcernsOverflowError`. Because the check precedes the pre-flight, the mint and the transition, a refusal spends no pass, writes no `stage_fixup_triggered` entry, mints no operator concern and marks nothing `addressed_pending` — a concern the agent cannot see can no longer be recorded as routed. The HTTP handler maps it to **422 `fixup_concerns_overflow`** (details `bytes`, `max_bytes`, `overflow_bytes`, `concern_count`, `concern_ids` bounded at `maxOverflowDetailConcernIDs = 50`, `remedy`); the auto-drive `route_fixup` arm maps it to `DecisionRequired` / `DecisionState: "fixup_concerns_overflow"`, mirroring the #2091 budget/ceiling arms; merge-candidate logs the refusal like any other route refusal.
- **Acceptance exemption (#4284 C9).** Acceptance triage must not newly page. Acceptance-derived concerns are not measured for the refusal (the trusted-block fit excludes them), and an acceptance triage pass (`FixupOptions.AcceptanceStageID` set — `routeAcceptanceFixupPass`, both its immediate route and the deferred release that folds review concerns in) is never refused: the no-drop renderer lists every concern even past the budget.
- **Truncation record (#4284 C4).** An ADMITTED pass whose note bodies the fit trimmed records `concern_bodies_truncated: true` and `truncated_concern_ids` on its `stage_fixup_triggered` entry (both keys absent otherwise, so other payloads stay byte-identical). The list comes from the same route-time fit over both blocks. It is a CONSERVATIVE SUPERSET: the fit renders with the longest id the serve-time render can carry, and when the routed ids do not pair with the concerns by position every caller-routed id is listed if any reviewer concern was trimmed (`fixupTruncatedConcernIDs`). It may be empty when only id-less (acceptance) concerns were trimmed. The minted operator id is never listed — an operator concern is never trimmed.
- **Cap relationship.** `maxOperatorConcernBytes` (4000, the 400 cap on `operator_concern` / `operator_evidence`) no longer mirrors the renderer cap; it must stay AT MOST `prompt.MaxFixupConcernBytes` so a lone operator concern always fits — pinned by `TestFixupStage_OperatorConcernCapWithinRendererBudget`.

## Fix-up delivered-nothing refund — one chokepoint (#3085)

`fixup.go::fixupRefundedPasses(ctx, runID, stageID) (refunded, crashedWithoutPush int, err error)` is the SINGLE derivation behind the fix-up budget refund. It replaces the earlier `countFixupNoChangeRefunds` + `countFixupInfraRefunds` pair, whose independently **summed** counts double-counted a window holding more than one delivered-nothing signal, and it is called by BOTH `handleFixupStage` and the in-process campaign auto-driver (`autodrive.go::autoFixup`) so the two cannot disagree — the auto-driver previously counted only the #967 no-change refund and so already diverged from the HTTP handler by missing the #1957 category-C refund entirely.

- **One question per window, not a sum.** Each `stage_fixup_triggered` entry opens a window `(trigger[i].Sequence, trigger[i+1].Sequence)` — open-ended (`math.MaxInt64`) for the newest. Exactly one question is asked per window: does it hold at least one DELIVERED-NOTHING signal and **no** `fixup_pushed` entry? A window refunds **at most once** however many signals of however many kinds land inside it. Window matching is STRICT on both sides (`sig > lo && sig < hi`), so a signal sequenced before the first trigger — an original-dispatch death, not a fix-up — matches no window.
- **Four unioned signal shapes.** `fixup_no_changes` (#967 — the re-dispatch produced no commit; **not** a crash, the agent ran); `dispatch_reaper_failed` with `failure_category` `C` (#1957 — the #1747 pre-agent spawn-phase reaper death); `stage_fixup_recovered` with `source_failure_category` `C` (#1957 — the #788 post-agent-work death on the push/report); and `stage_fixup_recovered` with `source_failure_category` **`A`** (#3085 — the harness death: a 400, a zero-token hang). Category **B** (policy) still consumes a pass: it is a verdict on delivered work, not a delivery failure.
- **Push veto, applied UNIFORMLY — a deliberate behaviour correction, not a refactor side effect.** A window holding a `fixup_pushed` entry contributes nothing: that pass DID land a commit and a later death does not undo the push. `countFixupInfraRefunds` documented exactly this invariant ("a category-C death that landed no commit on the PR branch") but never read `fixup_pushed` at all, so it did not enforce what it documented. **A category-C pass that pushed and then died now CONSUMES budget where it previously did not** — a real tightening of an operator-visible limit, pinned by its own test (`TestFixupStage_InfraRefund_CategoryCAfterPushNotRefunded`), not left incidental.
- **`crashed_without_push`** counts the refunding windows whose delivered-nothing signal was a **death** (category A or category C), and deliberately EXCLUDES a window that refunded only on `fixup_no_changes` — that pass did not crash, the agent ran and produced nothing. It rides the `422 fixup_budget_exhausted` details alongside `max_passes`, `used` and `refunded_passes`, so an operator reaching for `force_additional_pass` can see whether they are overriding a real limit or a crash. The zero case is pinned by `TestFixupStage_BudgetExhaustedDetailsNameCrashedWithoutPush`.
- **Every read FAILS CLOSED.** All five audit reads (`stage_fixup_triggered`, `fixup_no_changes`, `dispatch_reaper_failed`, `stage_fixup_recovered`, `fixup_pushed`) return a wrapped error → `500 internal_error` with NO state transition and NO `stage_fixup_triggered` entry. A read failure must never silently produce a smaller refund (wrongly refusing an admissible pass) or a smaller veto set (wrongly admitting one); the `fixup_pushed` read runs unconditionally rather than behind a no-signal early return for exactly that reason. Per-entry `StageID` double-checks keep another stage's signal out, and an entry whose payload fails to unmarshal is SKIPPED (never counted). One test per named read/skip branch (`TestFixupStage_RefundReadErrorsFailClosed`, `TestFixupStage_RefundSignalSkipBranches`).
- **A refund credits the HARD CEILING too, bounded (#3335).** `MaxPasses` is `defaultMaxFixupPasses + refunded`, and the ceiling comparison is now credited: the handler passes `FixupOptions.CeilingRefundedPasses = min(refunded, maxCeilingRefundCredits)` so `run.FixupStage` compares `priorPasses - credit >= HardCeiling`. The runaway-cost guard `maxCeilingRefundCredits = 3` keeps the **absolute** cap at `defaultFixupCeiling + maxCeilingRefundCredits = 6` triggered passes, so a pathologically crashing agent can never loop unbounded, while two harness loop-detector kills that pushed nothing no longer exhaust a run's whole remediation budget (the run-26663b11 strand). Three triggers with three refunding windows are now ADMITTED (`TestFixupStage_CrashRefundCreditsRawCeiling` / `TestFixupStage_InfraRefundCreditsCeiling`); the cap still refuses at seven (`TestFixupStage_CeilingRefundCreditsAreCapped`). Both 422s (`fixup_ceiling_reached`, `fixup_budget_exhausted`) and the `stage_fixup_triggered` receipt carry `ceiling_refunded_passes` + `remaining_ceiling_slots`. The push veto survives the credit — a pushed-then-crashed pass credits neither budget nor ceiling (`TestFixupStage_PushedThenCrashedStillConsumesCeiling`). `maxCeilingRefundCredits` is a single named constant here and mirrored in `mcpserver.maxCeilingRefundCredits` (RATIFIED POLICY NUMBER, KEEP IN SYNC).
- **The MCP `review_action_hint` mirrors the SAME single unioned per-window evaluation** (`mcpserver/review_action_hint.go::fixupRefundedPasses`), so `remaining_fixup_budget` / `override_available` agree with the backend's admit decision. A mirror that double-counts where the backend does not is worse than no mirror.

## Fix-up delivered-nothing round closure (#3395)

A fix-up trigger writes NO `implement_review_started` entry — the "round" it opens is purely the floor `mcpserver.reviewStatusFor` applies at the trigger's sequence (#894). So a pass that died having pushed nothing left the prior round's real verdicts BELOW that floor: `implement_review_status` read `pending` with `reviews:[]` forever, `await_review` held, `reconcile_reviews` (correctly) found no server-side round to synthesize, and the routed concerns sat in `addressed_pending` looking addressed. The recovery already restores two states; the orphaned round is the third, so `fixup.go::maybeRecoverFixupFailure` closes it AFTER `run.RestoreFixupStage` commits — every step best-effort (WARN + continue), the return value unchanged (true iff the restore landed).

- **Delivered-nothing decision** (`fixupDeliveredNothing`): true iff NO `fixup_pushed` entry for the stage is sequenced after the recovered trigger — the IDENTICAL push veto `fixupRefundedPasses` applies per window, so the refund, the MCP marker and the round closure can never disagree about whether a pass delivered. A pass that pushed and THEN died keeps its trigger as the floor (the pushed head's re-review round governs) and keeps its concerns `addressed_pending`. A `fixup_pushed` read failure leaves the decision UNDECIDED: the key is omitted and nothing else runs (fail toward pre-#3395 behaviour, never a guess).
- **Concern reopen** (`reopenRoutedConcernsAfterDeliveredNothing`): the trigger payload's `concern_ids` still in `addressed_pending` are rolled back to the existing open state `reopened` (the state machine has `addressed_pending → reopened`; no `→ raised` edge, and `reopened` already means "open again after a fix-up round" and is routable) via `ConcernRepo.ApplyResolution`, with a `state_reason` naming the pass ordinal, source failure category/reason and "re-opened, not addressed". The reason is UNTRUSTED (produced while an agent ran commands against an untrusted repository) and `state_reason` travels with the row onto the gate view and issue-comment surfaces, so `fixupRecoveryReasonLabel` runs it through `neutralizeUntrustedFixupText` — a byte-for-byte duplicate of `mcpserver.neutralizeUntrustedFailureText` (control characters → single spaces; runs of 3+ `<`/`>`/`` ` ``/`~` run-split into pairs, so no live `<<<…>>>` delimiter or fence can survive) — BEFORE the 200-byte `truncate`, never length-bounded alone (`TestMaybeRecoverFixupFailure_ReopenReasonIsStructureNeutralized` drives a crafted reason end to end and asserts on the committed row). Rows in any other state (waived / deferred / addressed during the pass) are untouched. Per-row failures WARN and continue.
- **Three new payload keys on `stage_fixup_recovered`:** `delivered_nothing` (bool; present only when the push read succeeded), `reopened_concern_ids` (present only when non-empty) and `concern_reopen_error` (present only when the reopen could not be ATTEMPTED — no concern store while ids were routed — or partially failed; names each failure). The third key is what lets a reader tell "no concern needed reopening" from "reopening did not happen": an empty `reopened_concern_ids` is NEVER a clean-ledger claim while `concern_reopen_error` is set, and the MCP `fixup_recovery` marker renders the two distinctly (`mcpserver/fixup_recovery_surface.go::fixupRoundClosureSentence`). An empty `concern_ids` list with no store is a CLEAN outcome (nothing to reopen), not an error.
- **Reconcile reporting reorder** (`review_reconcile.go`): the round's landed-terminal count now runs BEFORE the boot-marker gate, so `round_already_settled` takes precedence over `review_dispatched_by_this_process` and `landed_before` is real on every skip past the anchor checks (it always reported 0 on an in-flight skip, which the #3395 report read as "the round is genuinely empty"). Synthesis behaviour is unchanged; `TestReconcileRunReviews_Endpoint_RefusesLiveRound` is the pin.
- **Gate view** (`gateview.go`): `stage_fixup_recovered` joins as a third fix-up outcome `recovered` so a delivered-nothing pass stops rendering `pending` forever; only the entry's sequence/stage are read (a malformed payload cannot hide it), and `earliestOutcomeAfter` still lets a `fixup_pushed` that precedes the recovery win as `pushed`.
- Tests: `TestMaybeRecoverFixupFailure_DeliveredNothing_ReopensRoutedConcerns` / `_PushedPass_KeepsConcernsAddressedPending` / `_PushBeforeTriggerStillDeliveredNothing` / `_PushedReadError_OmitsDeliveredNothing` / `_NilConcernRepo_StillStampsDeliveredNothing` / `_ApplyResolutionError_ContinuesBestEffort` / `_NoRoutedConcerns_NoReopenError` (one per branch), `TestReconcileStageOrphanedReviews_SkipReasons` (the two after-boot rows), `TestGateView_FixupJoin_RecoveredOutcome`, and end to end over real Postgres + the real `fishhawk-mcp` binary `TestE2E_Fixup_FailedRedispatchRestoresReviewGate` / `TestE2E_Fixup_DeliveredNothingRecoveryReopensConcern` (`integration/mcp/fixup_test.go`).

## First-round operator repair (#5920)

A non-agent operator credential is required. Only a nondelegated stage fix-up
request can reopen a succeeded parent implement stage ahead of acceptance.
A run-bound or operator-agent credential cannot use this exception. Neither
can auto-drive, acceptance triage, conflict resolution or a delegated D6 or
train route. Ordinary route authorization and #5249 category C stay unchanged.

`holdFixupAdmission` takes bounded implement then acceptance locks for this
layout. It refreshes the live parent, tracked PR, actual child, ordered
implement → pending or host-parked acceptance → pending human review, and
absence of any parent review start. The pinned workflow must declare verify.
The live consolidated tip needs an effective failed depth-one verdict on this
implement stage with stored cause `fan_in`, even if the current classification
is `base_advance`. A live verify trigger blocks repair. On capped commit lists
the forge ref supplies the tip and the comparison is pinned to that SHA.
Uncertain reads, changed budget or missing proof cannot authorize repair.

An operator can supply `operator_concern` without review concerns. Verify
output remains untrusted evidence. The normal budget, refunds, ceiling,
force choice, concern checks and append ordering apply. Only implement
reopens, with prior state `succeeded` and no downstream restoration IDs.
The prompt targets the consolidated branch. Both locks release before
Advance. See `TestFixupStage_FirstFanIn` and
`TestRouteMergeCandidateFailure_FirstFanIn`.

## Fix-up trigger ordering: append-then-reopen (#4815)

`fixupStageAs` used to re-open the implement stage first and append `stage_fixup_triggered` after, logging a failed append. That left a re-opened stage with no trigger on the chain: no budget slot consumed, no routed concerns for the prompt, no review floor, and a dispatch that ran as a plain implement re-run. The fix-up now records the trigger BEFORE the re-open, for the reason the conflict-resolution pass's ORDERING comment gives (`conflictresolution_trigger.go`): a re-open cannot be walked back, so a trigger that cannot be recorded must refuse the pass with every stage untouched.

- **Order (`fixup.go::triggerThenReopenFixup`).** Under the admission locks (`holdFixupAdmission`, held for the helper's scope only): (1) `run.PreviewFixupStage`, the read-only pre-flight sharing `admitFixup` with `run.FixupStage`, so a deterministic refusal still mints, appends and spends nothing; (2) `mintOperatorConcern`; (3) the `stage_fixup_triggered` append, built from the preview's receipt fields (`fixupTriggerPayload` is byte-identical for the preview and the post-transition decision); (4) `run.FixupStage`, whose own admission re-decides the call. The fence is released before `fixupStageAs` continues, so `Advance` never runs under it. The four callers (HTTP handler, AutoDrive `route_fixup`, acceptance triage, the merge-candidate verdict route) hold no admission fence at the call site: acceptance's `appendAcceptanceOutcomeSerialized` releases its narrow hold before triage runs.
- **Unrecorded trigger.** A failed append (or payload marshal) retires the minted operator concern and refuses with `fixupTriggerNotRecorded`: HTTP 500 `internal_error` whose message says the fix-up was refused, nothing was re-opened and no pass was spent; in-process callers see a non-sentinel error (AutoDrive propagates it, merge-candidate reports `routed=false` with the cause).
- **Re-open failure after the trigger.** `settleUnopenedFixupTrigger` (on a cancellation-detached context) retires the minted concern and appends a `stage_fixup_recovered` void row: `delivered_nothing: true`, `source_failure_category: "C"`, `source_failure_reason` naming the failed re-open, and `restored_state` = the implement stage's ACTUAL state read back from the repository (no transition is made, so the row claims no restoration; only when that read fails does it record the preview's pre-trigger state, saying so in the reason and a WARN). The existing refund (`fixupRefundedPasses`), MCP review-floor void and gate-view `recovered` outcome readers honour it, so the settled trigger refunds its slot. Repeated settlements are still bounded by the absolute ceiling (`defaultFixupCeiling + maxCeilingRefundCredits`). The caller gets the re-open error verbatim, so every sentinel mapping is unchanged. No audit category was added.
- **Retired operator concerns.** A minted-but-unrouted operator concern moves `raised → superseded` with a self-contained `state_reason` naming the refusal, so it does not wedge the open-concern gate. The row stays in the concern ledger and its history and can still be routed by id (`superseded` is routable). A failed retirement WARN-logs and the fix-up still refuses (fail-closed).
- **Residuals.** (a) A process crash, or a failed settle append, between the append and the re-open leaves an unsettled trigger: one budget slot spent and the MCP review floor at that trigger until a later fix-up or review round; no agent pass runs. Reconciliation is deferred to [#5042](https://github.com/kuhlman-labs/fishhawk/issues/5042). (b) `run.FixupStage` moves implement, review and acceptance in one Postgres transaction, so a failed re-open leaves all of them as they were. Only a repository without that capability (in-memory fakes) still re-parks the review first ([#5043](https://github.com/kuhlman-labs/fishhawk/issues/5043)). (c) Readers that floor on the newest trigger without the void rule see a settled trigger as they already see a #3395 delivered-nothing recovery. (d) The fence is single-process; a racing loser is settled via `run.FixupStage`'s re-admission. (e) Acceptance triage passes `MaxPasses` with no refund widening, so a settled trigger consumes that path's budget (unchanged policy).
- **Sibling writers (audited, unchanged).** `startConflictResolutionPass` (`conflictresolution_trigger.go`) and `beginMergeCandidateVerifyPass` (`merge_candidate_verify.go`) already append before `run.FixupStage` and refuse on a failed append; the pending-replacement arm and `beginSupersededFixupPass` refuse and move no stage. Pinned by the conflict refusal table's `trigger append fails` case and `TestStartMergeCandidateVerifyPass_FailedAppendLeavesStageUntouched`. The `run.InfraParkHistory` `StagePushed` carve-out stays for chains written before this change.
- Tests (`fixup_test.go`): `TestFixupStage_TriggerAppendFails_StageNeverReopened` (three shapes), `_RetiresMintedOperatorConcern`, `_RetireFailure_StillRefuses`, `TestFixupStage_ReopenFailsAfterTrigger_VoidsTriggerAndRefunds`, `_ReopenFails_SettleReadFails_RecordsPreTriggerState`, `_ReopenFails_SettleReadReturnsNoRow_RecordsPreTriggerState`, `_ReopenFailsAfterReviewRepark_RecordsActualState`, `_ReopenRefusedAfterTrigger_KeepsSentinel`, `_ReopenFails_SettleAppendFails_StillRefuses`, `_ReopenFails_SettleSurvivesCancelledRequest`, `_TriggerAppendedBeforeReopen`, `_TriggerPayloadMatchesPostTransitionDecision`, `_RepeatedSettlements_RespectsAbsoluteCeiling`, `TestFixupStageAs_HoldsAdmissionFenceAcrossTriggerAndReopen`; callers `TestAutoDriveRunGate_RouteFixupTriggerAppendFailurePropagates`, `TestRouteMergeCandidateFailure_TriggerAppendFails_NotRouted`; run-level `TestPreviewFixupStage_MatchesFixupStageAndMovesNothing`.

## Who reopens an implement stage while a later stage is at work (ADR-115 D1)

The repository refuses it (`run.LaterStageAtWorkError`). For a person that is an answer with the remedy: wait, or `fishhawk_reap_stage` when the runner of that stage is gone. For the server's own writers it means wait and try again. None of them fails a stage or a run.

| Writer | What it does |
|---|---|
| Merge queue (`beginMergeCandidateVerifyPass`) | a transient refusal: the entry stays `held` in its place and the next pump tries again; a trigger that was already written is settled `not_executed` with the reason `later_stage_at_work` and the server-set field `not_started`, which uses up neither the retry of a train candidate nor the one re-dispatch of a crashed pass |
| Conflict-resolution pass | refused before the trigger; when the race is lost after it, the trigger is settled with `not_started: true` and the slot is given back |
| Automatic fix-up (`autoFixup`) | observe-only, nothing recorded; when the race is lost after the trigger, the pass is refunded (#4815; known limit in `run/README.md` § Stage order). The next drive pass decides again |
| Automatic retry | waits also for an unfinished implement stage before the one it would retry into its child runs: not acted, the note says it waits; the next drive pass tries again |
| Acceptance triage (immediate and deferred), delegated fix-up after a failed merge candidate | hands over to a person, as with every other refusal of the fix-up; the text names the stage at work, the remedy and `fishhawk_fixup_stage` |
| Dispatch watchdog, stale-run sweep, child completion | reopen no implement stage |

`fishhawk_fixup_stage`, `fishhawk_retry_stage`, `fishhawk_revive_run` and the re-drive of a child answer with their usual "not applicable" code and the sentence above. Tests: `stage_order_test.go`.

## Fix-up re-review backstop (#1932)

Since #2884 a `push_fixup` manifest defers review to the push report.
The trace can name a temporary verify commit that never reaches the PR.
For an ordinary re-review the report drives `maybeBackstopFixupReReview`
against the pushed head. A legacy trace without that flag can still trigger
an ordinary review.

**First consolidated review after repair (#5920).** Advance, the push report
and an eligible legacy raw trace converge on `runConsolidatedReviewRound`.
A raw trace needs a repair push receipt. If the first read cannot classify
the run, the trace dispatch rechecks under `reviewDispatchMu`. Only a proven
ordinary run keeps its bundle review and gating result. A first-round parent
or an unreadable classification logs a warning and skips the bundle review
without blocking stage advancement.
After implement succeeds, compare the resolved default base to the consolidated
branch. If the repair delivered nothing or the tip moved after `fixup_pushed`,
D5 can still start or await verification of the live tip. With a declared verify
command, only the repair's reported SHA or a tip with its own passed verdict
can enter review. An unresolved
ref or a failed comparison defers review. There is no WIP or repair-delta
fallback. The full patch retains permission-drift checks, file truncation
signals, routed concerns and uploaded verify evidence. A capped commit list
requires a ref lookup and a new comparison against that immutable SHA.

The `implement_review_started` payload records the consolidated origin, base,
reviewed SHA and full reviewed file inventory. A routed `addressed_pending`
concern cannot substitute a ledger delta on this source, including advisory
rerun and boot replay. Subsequent fix-up rounds retain their delta.
`TestFirstFanInReview_FullDiff` checks the actual prompt and audit feed.

The producers recheck first-start eligibility under `reviewDispatchMu`.
First-round verify starts from rebase and D5 take implement admission,
then acceptance admission, then this mutex. They recheck for a review
start and keep the mutex through the trigger append and implement reopen.
A delayed review also checks the latest implement verify or fix-up trigger
sequence. A newer trigger invalidates the comparison even when the reopen
failed and implement stayed succeeded. Notification follows mutex release.
Only a successful first append with a sequence wakes pending recovery.
After unlocking and before waiting for reviewers, the writer rereads
stages on a detached context and calls `AdvanceAfterFirstReviewStart` once
for still-pending acceptance. This walk suppresses repeat review dispatch.
Duplicates, failed appends and replays do not wake acceptance. A host park
waits for its normal marker. Human approval remains behind acceptance.
See `TestFirstFanInReview_StartWake`.

**Accepted consequence (#2884 condition 2): a fix-up stage no longer has a trace-time GATING-reject path.** `runImplementReviews` returns "gating reject" only when reviewers reject AND `human == 0`, which the trace handler turns into a category-B stage failure. The push-report path deliberately IGNORES that return (the stage is terminal/restored at push-report time, so there is no in-flight transition to fail — the `#1932` rationale). So suppressing the trace-time dispatch removes the only path by which a rejecting fix-up re-review could FAIL the stage under a spec with zero human approvers on implement. **Every implement stage in this repo declares `reviewers: agents:[…] human: 1`** (`.fishhawk/workflows.yaml` and all three `backend/internal/spec/presets/workflow-preset-*.yaml`), so agent reviewers are ADVISORY and the practical regression is NIL here — this is a real semantic change only for a hypothetical spec with zero human approvers on implement. The protection that holds in an advisory-reviewer deployment is that a rejecting re-review still leaves its concerns OPEN, so they surface at the operator's merge gate (pinned by `TestImplementReviewLoop_AdvisoryReject_LeavesConcernOpenForMergeGate`: a rejecting advisory review's raised concern stays in an `IsOpen()` state that `ListOpenByRun` — the merge gate's source — returns). The trace-time dispatch is NOT preserved as a fallback: it read the wrong artifact, so it is not a safety property worth keeping.

**Ledger provenance (#2884 control 3).** `applyConcernResolutions` stamps the reviewed head sha into a `confirmed` resolution's `state_reason` — that function's only writer of `StateAddressed` (since E45.84 / #3619 the clean-round auto-close is a second writer, and it appends the byte-identical suffix, so both closing paths speak one provenance vocabulary) — as a ` [verified at <headSHA>]` suffix (`applyRoundConcernResolutions` threads the head through from `runImplementReviewInvocations`). So when a future review reads a head that has diverged from the PR head, the divergence is visible IN THE LEDGER instead of requiring a hand diff of the PR head against the ledger's claims (the manual detection path that surfaced #2884). An empty head passes the reason through byte-identical; `reopened`/`superseded` are never stamped.

- **Why a second path (the run-1-vs-run-3 distinction).** The trace-time hook only runs when control reaches the review block. On the observed wedge (run 98020210, audit seq 34408–34418) the retried fix-up's raw trace failed backend **policy re-evaluation as category-B** — the bundle diff spanned 79 files against `max_files_changed: 45`, a **stale-base diff** — so the handler routed to `failStageCategoryB` and never reached the hook. `#788` fix-up recovery then restored the implement stage to `succeeded` (`stage_fixup_recovered`), and the later `fixup_pushed` report (new head `5d33d25f`) recorded the head with **nothing re-arming the review**, so `implement_review_status` stayed `pending` forever and the `fishhawk_audit_complete` merge gate wedged. A DIFFERENT run whose fix-up raw trace passed policy re-eval fired the trace-time hook normally and never wedged — the category-B-on-stale-base-diff is the whole difference. The separate runner-side stale-base-diff defect (the spurious policy violation) is out of scope here; the backstop makes the re-review contract robust to ANY trace-time miss, whatever its cause.
- **Trigger.** `fixup_pushed` report with no `implement_review_started` entry for the new head (`implementReviewAlreadyStarted(started, stage.ID, headSHA)` false).
- **Ordinary re-review skip modes**, each fail-closed to no-second-review (a double dispatch is the worse failure — 2× cost, divergent verdicts, `#777` hint over-fire): (a) nil `AuditRepo` (started ledger unreadable — a list error skips too); (b) an `implement_review_started` entry already exists for `(stage, new head)` — the normal path where the trace-time hook already dispatched, so the backstop is a no-op and review cost is unchanged; (c) the NEWEST `implement_review_started` for the stage carries an empty `head_sha` (`newestImplementReviewStartedHead`) — an unkeyed prior round is indistinguishable from a missed one, WARN-logged; (d) GitHub client / run installation not wired (CLI/dev posture). When NO started entry exists for the stage the trace-time hook never fired at all, so the backstop proceeds (a genuine miss).
- **Later rounds.** Compare the repair base and pushed head from `fixup_pushed` for the #1725 delta. Load the stage's own stored bundle with `resolveStageGateEvidence` and render a named absence on a load failure (#3042).
- **Dispatch shape.** Detached, shutdown-tracked goroutine (`context.WithoutCancel` + `s.bgReviews`), mirroring `DispatchConsolidatedReview`; the `runImplementReviews` `(stage_id, head_sha)` guard (`#797`) is the second line against a double dispatch, and the gating-reject return is intentionally ignored (the stage is already terminal/restored at push-report time). Called AFTER the `fixup_pushed` audit entry so a `fishhawk_await_audit` anchored on `fixup_pushed` observes the backstop's `implement_review_started` strictly after its anchor; the handler's `(stage_id, head_sha)` dedup early-return structurally prevents the backstop from running twice on a redelivered report.
- **Check-and-start atomicity.** The pre-goroutine check is a fast path.
  All producers converge on `reviewDispatchMu` in `runImplementReviewsForTree`.
  Ordinary reviews check the stage and head. First consolidated reviews also
  refresh the parent, stages, child proof and audit history under the lock.
  The winner records its start before unlocking. A losing producer skips
  dispatch. The mutex covers one backend process. Multiple replicas would
  need database-level deduplication. See
  `TestRunImplementReviews_ConcurrentDispatch_SingleStarted` and
  `TestFirstFanInReview_FullDiff`.

## Default-branch resolution (`default_branch.go`, #4660)

- `Config.DefaultBranch` (`defaultbranch.Source`) is the run repository's base-branch source. fishhawkd wires the GitHub client's shared resolver (`githubclient.Client.DefaultBranches()`), the SAME instance the orchestrator holds; `server.New` derives nothing, so a fixture that wires no source reads `resolver_unconfigured` instead of guessing a branch or reading its forge fake.
- `resolveRunDefaultBranch(ctx, run)` is the one server-side read: an unparseable `owner/name` → `repository_invalid`; a GitLab run (`isGitLabRun`) → `forge_unsupported` (these consumers are GitHub-only, ADR-110 3(c)); otherwise the scope from the run's installation id (nil → `no_installation`) and the resolver decides (`repository_not_visible`, `forbidden`, `default_branch_missing`, `lookup_failed`). Every refusal is a typed `*defaultbranch.UnresolvedError`; callers surface `defaultbranch.ReasonOf` on their own existing failure surface. No audit category is added.
- Slice A consumer: the first-round review re-run (`review_rerun.go`), which resolves BEFORE its `review_round_rerun_requested` append and refuses `409 review_rerun_ineligible` / `default_branch_unresolved` write-free (§ "Operator re-run"). The deploy trigger, rollback and the `GET /v0/runs/{run_id}` fields are slice B of #4660.
- A skipped consolidated-review dispatch (the orchestrator's WARN `orchestrator: consolidated review not dispatched: default branch unresolved`, `orchestrator/README.md` § "Base-branch resolution") surfaces here as a parent whose implement review status stays `none`; the re-run verb is the remedy.
- Pinned by `default_branch_test.go` (one arm per reason) and `review_rerun_test.go` (`TestRerunReview_FirstConsolidatedRound`'s acme/widgets → `trunk` arm through the production resolver; `TestRerunReview_FirstRoundDefaultBranchUnresolved`).
