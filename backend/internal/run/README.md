# backend/internal/run

Run/stage domain model: state machines and transition tables, failure taxonomy, gate persistence, and the operator recovery verbs (retry, fix-up, revise, category-B recover) plus the `runner_kind` resolution model.

## `runner_kind` resolution model (#1346 / ADR-045)

`runner_kind` starts as a routing hint. Check `runner_kind_resolved` to distinguish the hint from a locked channel. **This supersedes migration 0024's "the runner never self-declares" note for the channel tag** — a self-report carried INSIDE the SIGNED bundle manifest is attestable (Ed25519-tamper-evident), not falsifiable.

Detection — the runner observes its OWN environment (`runner/cmd/fishhawk-runner/runnerkind.go::detectRunnerKind`):

- `GITHUB_ACTIONS=true` OR a non-empty `GITHUB_RUN_ID` ⇒ `github_actions`; everything else ⇒ `local`.
- **`CI=true` is NOT a signal** — a local dev shell commonly exports it, and treating it as `github_actions` would re-create the #1344 phantom-Actions-runner wedge (the GITHUB_*-authoritative assumption is load-bearing).

The runner stamps the value into the manifest (`runner_kind` field, lockstep `runner/internal/bundle/bundle.go::ManifestData` ↔ `backend/internal/bundle/bundle.go::Manifest`) and surfaces it on `runner_started`.

The first signed manifest or unstopped host-dispatch confirmation locks the channel through the same row-locked `ResolveRunnerKind`. A marker can confirm `local` even on `transitioned:false`. Queueing, a pre-admission refusal, a stopped replay or an undone grant skips confirmation. A correction emits `runner_kind_resolved`. A conflict preserves the lock and emits `runner_kind_mismatch`.

Stage admission commits before confirmation. A missing resolver, write failure or competing hosted lock can return an error with the stage already `dispatched` and slots held. Conversely, after a human-first approval, `Advance` can submit hosted work on an unresolved top-level local hint before a losing marker confirms local. The lock alone cannot identify an attempt's owner. See `TestHostDispatch_HostedWinnerAfterGuard`.

A retry before the first trace can park locally after a confirmed marker. The retry audit records the orchestrator's disposition (#6145). Check the run, stage and slots even on a handoff error. A retry need not return a park.

## `predicted_runtime_minutes` stamp (E48.62 / #2489)

`runs.predicted_runtime_minutes` (migration `0066_runs_predicted_runtime_minutes`, `INTEGER NOT NULL DEFAULT 0`) caches the approved plan artifact's own `predicted_runtime_minutes` onto the run row so the MCP surface can derive its advertised stage-wait poll cadence from a plain column instead of an artifact fetch per status read (a 115-predicted-minute fan-out drops from ~190 polls to ~7). Round-trips through `rowToRun`, the single shared mapper, so every read path (`GetRun` / `ListRuns` / `GetRunByIdempotencyKey` / `LockRunForUpdate`) picks it up from one edit, and is echoed on `GET /v0/runs/{id}` as `predicted_runtime_minutes`.

**0 is the unstamped state** — exactly ONE value (not NULL-vs-0): a legacy row, or a run whose plan has not been approved yet, notably while the plan stage itself runs (no plan exists to predict from). That is precisely the state the MCP derivation's elapsed-based fallback branch handles, so it needs no sentinel of its own. No CHECK constraint: the plan validator already enforces `predicted_runtime_minutes >= 1` on the artifact, and the column must still accept 0 for unstamped rows.

**Advisory.** Nothing gates on the value — a stale, absent or wrong prediction costs at most a coarser or finer poll interval, never a run's progress.

**The writer is OFF the `run.Repository` interface.** `(*postgresRepo).SetRunPredictedRuntimeMinutes` is a concrete-repo method only, reached through a narrow optional interface declared at the CONSUMER (`runPredictionRecorder` in `internal/server/approvals.go`) and type-asserted at runtime — the same pattern `AddRunCost` / `runCostRecorder` uses. Widening `run.Repository` would force a no-op stub into the two dozen test doubles across `webhook`, `childcompletion`, `dispatchwatchdog`, `reactionpoller`, `orchestrator` and `internal/server` that neither stamp nor read a prediction. A `Config` wired with a repo that lacks the method silently records nothing and the cadence falls back to the elapsed branch; that degrade is tested rather than assumed.

**Not check-then-write**, and deliberately not a conditional UPDATE: the value is derived solely from the IMMUTABLE approved plan artifact, so a re-approval writes the same bytes and there is no observed-then-written state to race. The sqlc `db` package was hand-edited for the same reason `working_dir` was (brew `sqlc generate` churns all 14 db packages); the 9 Run-returning queries gained the column in their SELECT/RETURNING lists and row scans, validated by the real-Postgres round-trip in `postgres_test.go`.

## `working_dir` binding (E66.42 / #2482)

`runs.working_dir` (migration `0065_runs_working_dir`, `TEXT NOT NULL DEFAULT ''`) records the local checkout a run's local (host-spawned) stages execute in, bound ONCE at `fishhawk_start_run` so every later runner-spawning MCP verb inherits it instead of re-typing the absolute path (the #2479 refusal otherwise costs a path on every call). Threaded through `CreateRunParams.WorkingDir` → `postgres.CreateRun` → `rowToRun` (the single shared mapper, so `GetRun` / `ListRuns` / `GetRunByIdempotencyKey` all pick it up from one edit) and echoed on `GET /v0/runs/{id}` as `working_dir`. Empty is 'no binding' — exactly ONE unbound value (not NULL-vs-empty), which is the state the MCP resolver's #2479 refusal still catches; a `github_actions` run has no local checkout to bind. No CHECK constraint: absolute-path validation is transport-conditional and lives in the MCP layer (`resolveWorkingDirForRun`), not the database. The sqlc `db` package was hand-edited (brew `sqlc generate` churns all 14 db packages); the 9 Run-returning queries gained the column in their SELECT/RETURNING lists and row scans, and the other 13 db packages' frozen `Run` models legitimately never scan it.

## `installation_ref` — the forge-neutral credential reference (E45.22 / #2043)

`runs.installation_ref` (migration `0076_runs_installation_ref`, `TEXT` NULLABLE) is the persisted form of `forge.CredentialScope` (ADR-057 / ADR-058). `runs.installation_id` is a `bigint`, so it can only ever name a GitHub App installation; a `gitlab_ci` run had nowhere to record WHICH GitLab project to authenticate as, which is why HIGH 1 of #2043 left every GitLab stage warn-skipping on the zero scope. The ref carries the forge: the BARE base-10 decimal of the installation id for GitHub (exactly what `forge.FromGitHubInstallationID` produces — NOT a `github:`-prefixed string, which no GitHub credential consumer parses), `gitlab:<project_id>` for GitLab.

**Three states, deliberately distinguishable.** `nil` = no ref recorded (a pre-0076 row, or a mint that stamped none) → consumers fall back to `installation_id`. A pointer to `""` = recorded-as-empty → ALSO falls back, but it is a different provenance and a caller must never store `""` to mean "absent". A value = authoritative, wrapped verbatim by `forge.FromRef`. `rowToRun` deliberately does NOT normalize `""` to `nil`; `TestCreateRun_PersistsInstallationRef` asserts all three round-trip distinctly across `CreateRun` / `GetRun` / `ListRuns`.

**Backfill.** 0076's `UPDATE` derives the ref for existing GitHub rows from `installation_id::text`, EXCLUDING `installation_id = 0`. Zero is the codebase's unresolved-installation sentinel (`forge.FromGitHubInstallationID(0)` returns the ZERO scope, and the webhook path is known to persist a pointer-to-zero — see the retry-site nil-normalization decision below), so backfilling `'0'` would silently convert a no-credentials run into one claiming installation 0. Pinned by `TestMigration0076_BackfillsInstallationRef`.

**Consumers.** `orchestrator.runCredentialScope` is the ladder: a non-nil non-empty ref wins via `forge.FromRef`, otherwise `installation_id`, otherwise the zero scope (which `runnerbackend`'s `Scope.IsZero()` guard warn-skips, unchanged). `server.runForge` reads the ref's SCHEME as one of the two signals its fail-closed approval cross-check refuses on. Inherited verbatim by every run minted from another run (`childParamsInheritance`) — a retry of a `gitlab_ci` run that dropped the ref would fall back to a GitHub installation id it does not have.

**sqlc.** Unlike `working_dir` (#2482), the `db` package was REGENERATED rather than hand-edited. **Recorded deviation (#2880):** that #2043 / C7 regeneration ran `sqlc generate` from `backend/` against a config NARROWED to the `internal/run` entry, not the plan's stated full-config procedure, and the ratified R4 `git status --porcelain` check (only `internal/run/db/` changed) was never evidenced in that PR. The narrowing was forced by two pre-existing parse errors the FULL config aborted on — `internal/account/queries.sql` used the two-argument `unnest(keys, granularities)` (sqlc's catalog has no two-argument `unnest`) and `internal/audit/queries.sql`'s `ListAuditEntriesForRunChain` anchored its recursive CTE on a bare `id` that sqlc's analyzer resolves as ambiguous — both fixed by behavior-preserving rewrites in #2880 (two `unnest(...) WITH ORDINALITY` sources joined on their ordinal; `runs.id` qualification), so the full `backend/sqlc.yaml` now parses. The regeneration also restored column-list expansions a prior hand-edit had let drift — `account_id` on the non-`GetRun` Run-returning queries, `progress` / `dispatched_at` on `ParkScopeCompleteness` — so those columns are populated on every read path (pinned by `TestPostgres_AccountID_PopulatedOnEveryRunReturningPath` and the `DispatchedAt` assertion in `TestPostgres_ParkScopeCompletenessAndAppend_RoundTrip`). **Procedure going forward:** run `sqlc generate` on the FULL config in a THROWAWAY copy of `backend/` (never in the worktree), copy back ONLY the target package's `db/`, then `git status --porcelain` must list only the intended files — the other 13 packages' `db/*.go` are hand-maintained and a full run still churns every one of them; that is drift to leave behind, not a config abort.

## `requires_charter` — the persisted grooming determination (E54.13 / #2806)

`runs.requires_charter` (migration `0082_runs_requires_charter`, `BOOLEAN` NULLABLE, NO column default, NO backfill) records, at run creation, whether the workflow the run was minted from produces a `grooming_report` — the same pure structural predicate the #2236 charter admission gate evaluates at that exact moment, when the workflow spec is known-parseable. Persisting it lets the prompt-serve path READ a fact instead of re-deriving it from a cached `workflow_spec` that may since have been corrupted (the two #2805 residuals). This package only carries the column; nothing in it reads or decides on the value.

**Three states, deliberately distinguishable.** `true` = grooming, the plan prompt must carry a charter. `false` = non-grooming. `nil` (SQL `NULL`) = **no persisted determination** — NOT "pre-migration row" exclusively: it covers a row minted before 0082 AND a child minted via `ChildParamsFrom` from such a parent, because children inherit the value verbatim, including `nil` (a child's spec IS the parent's spec, so the consumer's legacy branch decides both from the same cached bytes). The `nil` population is therefore bounded and non-growing except by descent from legacy parents. A consumer derives the determination for a `nil` row from the cached spec and fails closed when that spec is undecidable.

**No default, no promotion.** The column deliberately has no `DEFAULT false`: that would assert non-grooming for every legacy grooming row and fall the prompt-serve control open for exactly the rows it cannot decide. For the same reason `postgresRepo.CreateRun` passes `CreateRunParams.RequiresCharter` VERBATIM — unlike the `max_retries` / `runner_kind` zero-value substitution beside it — so `nil` persists as `NULL`, and `rowToRun` never coerces `NULL` to `false`.

No backfill: the determination is a property of the PARSED spec, and computing it in SQL would reintroduce the byte scan the change exists to delete. `TestCreateRun_PersistsRequiresCharter` asserts all three states round-trip distinctly across `CreateRun` / `GetRun` / `ListRuns`; `TestMigrateDown_RunsRequiresCharterReversal` (`internal/postgres`) asserts the column is nullable with no default from `information_schema`, is dropped by the down migration, and returns on re-apply.

**Rollback.** `MigrateDown` through 0082 drops the column cleanly (no index, no constraint, no backfill).

Read the consequence honestly: a rollback RESTORES the spec-derived behaviour — every consumer goes back to deciding the determination from the cached `workflow_spec` bytes — and LOSES the corruption protection this column adds, because a row whose cached spec has since been corrupted can no longer be decided from a fact recorded when the spec was known-parseable. The column carries real information for exactly that row class; it is only redundant with `workflow_spec` while that spec still parses.

**sqlc.** Hand-edited like `working_dir` (#2482), not regenerated: every Run-returning query in `db/queries.sql.go` (`CreateRun`, `GetRun`, `GetRunByIdempotencyKey`, `ListRuns`, `LockRunForUpdate`, and the `Update*` / `AddRunCost` / `SetRun*` set) gained `requires_charter` at the END of its SELECT/RETURNING list and `&i.RequiresCharter` at the end of its scan block, `CreateRun`'s explicit column list gained it as `$23`, and `db.Run` gained `RequiresCharter *bool`. A missed site is a runtime pgx column-count error, not a compile error — which is what the `ListRuns` arm of the round-trip test exists to catch.

## `document_base_commit` — the run-admission document base commit (E55.7 / #3746)

`runs.document_base_commit` (migration `0091_runs_document_base_commit`, `TEXT` NULLABLE, NO column default, NO backfill, CHECK `runs_document_base_commit_check`: `NULL` or `^[0-9a-f]{40}$`) records, ONCE when a ROOT run is minted, the commit that repo-declared documents marked run-admission (`repodoc` `BaseSourceRunAdmission`) are resolved from for the life of the run. The root mint seams stamp the repository's default-branch head captured at admission (`server` `CreateRunForTrigger`, and the GitHub / GitLab webhook dispatchers); this package only carries the column — it neither captures nor reads the value.

**Two states.** A lowercase 40-hex commit = the admission commit; documents are read there. `nil` (SQL `NULL`) = **no commit recorded at admission** — a row minted before 0091, a deployment with no document seam, or a capture that degraded (capture never blocks run creation). A consumer WITHHOLDS run-admission documents for a `nil` row with a named degradation and never falls back to a mutable ref. `nil` scans back as `nil`, never `""`, so an unrecorded row cannot pass for an empty ref.

**Inherited verbatim, including `nil`.** `ChildParamsFrom` copies it (an `inherited` row in `childParamsInheritance`), so a CI retry, operator recovery or decomposition child — and a fix-up re-serve of the same row — resolves documents at the SAME admission commit, never at a newer default-branch head and never at the run's own branch.

**The CHECK is the representability guard.** `postgresRepo.CreateRun` passes `CreateRunParams.DocumentBaseCommit` VERBATIM and does not normalize it; a branch name, a short SHA or an uppercase SHA fails the insert with SQLSTATE 23514 naming `runs_document_base_commit_check` and persists no row, so a mutable read point is unrepresentable on the row. `TestCreateRun_PersistsDocumentBaseCommit` round-trips both states across `CreateRun` / `GetRun` / `TransitionRun` / `ListRuns`; `TestCreateRun_RejectsNonCommitDocumentBaseCommit` pins the CHECK through the repository (error identity AND no persisted row); `TestChildParamsFrom_InheritsDocumentBaseCommit` pins inheritance of both states; `TestMigrateDown_RunsDocumentBaseCommitReversal` (`internal/postgres`) asserts nullable / no default / CHECK present and enforcing after `MigrateUp`, both gone after rolling back through 0091 with `runs` intact, and the same shape on re-apply.

**Rollback.** `MigrateDown` through 0091 drops the CHECK, then the column; no other table or column is touched. Read the consequence honestly: every recorded admission commit is lost, so a run created while the column existed can no longer resolve run-admission documents at the commit it was admitted against.

**Residuals (#3902).** The admission commit is the repository's DEFAULT-branch head, not the run's own base branch: a run later dispatched against a non-default `--base-branch` reads its run-admission documents from the default-branch head captured at admission — a fidelity residual, not a security one, because documents never follow the run's own branch. The `serve.go` wiring of the webhook dispatcher's capture hook has no direct automated test; deleting it leaves webhook-minted runs `NULL`, which degrades safely (withheld, never a mutable read). Both are tracked in #3902. Charter injection keeps its serve-time default-branch semantics until E71.2 #3242, which should reuse this column rather than add a second one.

**sqlc.** Hand-edited like `requires_charter`, not regenerated: every Run-returning query in `db/queries.sql.go` gained `document_base_commit` at the END of its SELECT/RETURNING list and `&i.DocumentBaseCommit` at the end of its scan block, `CreateRun`'s explicit column list gained it as `$24`, and `db.Run` / `db.CreateRunParams` gained `DocumentBaseCommit *string`.

## `auto_dispatch` — the starter-stamped host-dispatcher mark (E88.2 / #4526)

`runs.auto_dispatch` (migration `0116_runs_auto_dispatch`, `BOOLEAN NOT NULL DEFAULT false`) is the ADR-104 Q3 mark that makes a local run eligible for `fishhawk-mcp host-dispatch`. It is stamped ONCE, by the run's STARTER, and never changed afterwards: the campaign driver (`cmd/fishhawkd` `campaignRunStarter.startParams`) stamps every run it starts; an operator may opt in with `auto_dispatch: true` on `POST /v0/runs`, and on the operator campaign item start (`POST /v0/campaigns/{campaign_id}/runs`) by the same explicit `auto_dispatch: true` opt-in (#5266, ADR-104 Q3 "by operator flag"; an item run started without it stays unmarked, even on a driver-run deployment); every webhook-started run stays unmarked. A `host-dispatcher/<host>` subject can never mint (and so never mark) a run: the server's dispatcher route allowlist (`backend/internal/hostdispatcher/README.md`) answers 403 `host_dispatcher_route_forbidden` on every run-minting route, `POST /v0/runs` and `POST /v0/runs/{id}/recover` included, before the handler runs, and `POST /v0/runs` keeps its own 403 `host_dispatcher_cannot_start_runs` as defense in depth. Because the mark is inherited (below), the recover refusal is load-bearing: without it a dispatcher could mint a marked recovery child of a marked run and then spawn it. The mark makes a run DISPATCHABLE only; it grants no gate act.

Threaded through `CreateRunParams.AutoDispatch` → `postgres.CreateRun` → `rowToRun` (the single shared mapper) and echoed on `GET /v0/runs/{id}` and the list route as `auto_dispatch` (omitted when false).

**Inherited by child runs (F2 decision).** `childParamsInheritance` marks `AutoDispatch` `inherited`: a CI-retry or operator-recovery child of a campaign-driver run must stay dispatchable or the unattended campaign strands. The mark still comes from the starter of the PARENT, so this does not contradict ADR-104 Q3 (which concerns webhook-STARTED runs): a child of an unmarked webhook run stays unmarked. Pinned by `TestChildParamsFrom_InheritsAutoDispatch` (CI-retry and recovery shapes, marked and unmarked parent) and the reflection pins below.

**Tests.** `TestCreateRun_AutoDispatchRoundTrip` round-trips both values across `CreateRun` / `GetRun` / `TransitionRun` / `ListRuns`; `TestMigrateDown_RunsAutoDispatchReversal` (`internal/postgres`) asserts NOT NULL / default false after `MigrateUp` and the column gone after rolling back through 0116 with `runs` intact.

**Rollback.** `MigrateDown` through 0116 drops the column; every mark is lost, which only makes runs undispatchable by the host dispatcher (an operator can still dispatch them by hand).

**sqlc.** Hand-edited like `document_base_commit`, not regenerated: every Run-returning query in `db/queries.sql.go` gained `auto_dispatch` at the END of its SELECT/RETURNING list and `&i.AutoDispatch` at the end of its scan block, `CreateRun`'s explicit column list gained it as `$25`, and `db.Run` / `db.CreateRunParams` gained `AutoDispatch bool`.

## `ListRunsFilter.NonTerminal` — the open-runs filter (#5225)

`ListRunsFilter.NonTerminal` (default `false`, no constraint) keeps only rows whose state is non-terminal (`State.IsTerminal()` false: `pending`, `running`). It is applied IN SQL, by the `ListRuns` arm `AND (NOT sqlc.arg('non_terminal')::boolean OR state NOT IN ('succeeded', 'failed', 'cancelled'))`, BEFORE `LIMIT`/`OFFSET`. That ordering is the point: a caller that skipped terminal rows in Go after the LIMIT would miss an open run sitting behind a page of newer terminal ones. The groom start guard (`server/grooming_start_guard.go`) is the first consumer; it lists with `NonTerminal: true, Limit: 50`. The SQL literal set must track `State.IsTerminal`: `TestPostgres_ListRuns_NonTerminalFilter` creates one run per `run.State` and asserts the filter returns exactly the `!IsTerminal()` set, and that an older open run behind three newer terminal runs is returned under `Limit: 1`. The server's `fakeRepo.ListRuns` mirrors the arm before its sort and limit.

**sqlc.** `db/queries.sql.go` was hand-edited, following the documented procedure: `sqlc generate` (v1.31.1) was run on the full `backend/sqlc.yaml` in a THROWAWAY copy of `backend/`, and only the generated `listRuns` constant, `ListRunsParams` and `ListRuns` function were copied back (byte-identical to sqlc's output; the rest of the regenerated file differs only by pre-existing hand-maintained drift, such as the preserve-on-regeneration `DeletePendingAcceptanceStage` block). The new arm takes `$10`, so `off`/`lim` moved to `$11`/`$12`, and `ListRunsParams.NonTerminal bool` (`json:"non_terminal"`) sits between `AccountID` and `Off`.

## `ListRunsFilter.OldestFirst` — keep the oldest runs under a limit (#6518)

`OldestFirst` (default `false`, newest first) orders by `created_at ASC, id ASC` BEFORE `LIMIT`/`OFFSET`, so a cut leaves out the newest runs. It is a second query, `ListRunsOldestFirst`, so every existing caller keeps its statement and plan. Its filter arms must match `ListRuns`; `listRuns` converts one params struct to the other, so a drifted arm fails to compile. The attention queue is the first consumer. `TestPostgres_ListRuns_OldestFirst` pins the order, the tie-break and the cut; the server's `fakeRepo.ListRuns` mirrors it.

## `Stage.StateEnteredAt` — when a stage entered its state (#6519)

`stages.state_entered_at` (migration 0140) is stamped by a trigger on insert and whenever `state` changes, on the database clock. A write that leaves `state` alone, including `RecordStageProgress`, does not move it, so on a parked stage it is when the wait began. `updated_at` cannot answer that: `stages_set_updated_at` bumps it on every update, and the heartbeat is accepted in parked states. Nil means not recorded (a row unchanged since before 0140); do not substitute another time. `TestMigrate_StagesStateEnteredAt` pins the trigger, the missing backfill and the rollback.

**sqlc.** Same documented procedure (v1.31.1, throwaway copy): only `ListRunsOldestFirst` and the `state_entered_at` column in the `Stage` model, select lists and scans were copied back.

## Transaction reads for the all-stop watch audience (#6185)

Two package functions read runs on a caller's open `pgx.Tx`, so the read sees
that transaction's settings (`app.account_id`, `row_security`) and snapshot
rules. The all-stop watch verbs call them under the all-stop record lock, on
the seat transaction `WithLiveSeat` holds.

- `ListRunsTx(ctx, tx, f)` is `ListRuns` on `tx`: one shared `listRuns` body,
  so the same `Limit`/`Offset` validation, the same ordering and the same
  `NonTerminal` arm applied in SQL before `LIMIT`/`OFFSET`.
  `TestPostgres_ListRunsTx_SameAsListRuns` pins the same rows and order, and that
  it sees a run inserted on its own transaction which the pool read does not.
- `ListNonTerminalRunIDsTx(ctx, tx, repo, accountID)` is the decision-point
  statement: one hand-written `SELECT id FROM runs WHERE repo = $1 AND
  ($2::uuid IS NULL OR account_id = $2 OR account_id IS NULL) AND state NOT IN
  ('succeeded', 'failed', 'cancelled') ORDER BY created_at DESC, id DESC`, with
  **no** `LIMIT`. `accountID` `""` spans every account; a set account keeps its
  own runs plus the untenanted ones, exactly the runs a stop in that partition
  binds (`allstop.Binds`). A malformed account id, an empty repo or a nil tx is
  refused, never widened to every account. `TestNonTerminalLiteralTracksIsTerminal`
  seeds one run per `State` constant parsed from `run.go` and requires both reads
  to return exactly the `!IsTerminal()` set; `TestPostgres_ListNonTerminalRunIDsTx_ScopeAndStates`
  pins the account scope over 230 runs.

A pool read (`ListRuns` and the other `postgresRepo` reads) runs in its own
implicit transaction and carries no `app.account_id`; under an RLS-enforced role
it sees only the untenanted rows. Only the `Tx` reads inherit a caller's tenant
scope.

## `runs_retry_child_once_idx` — atomic CI-failure-retry dedup (E45.22 / #2043)

The same migration creates `CREATE UNIQUE INDEX runs_retry_child_once_idx ON runs (parent_run_id, retry_attempt) WHERE parent_run_id IS NOT NULL AND retry_attempt > 0`. Both CI-failure retry paths (the pre-existing GitHub `check_run` path and the GitLab pipeline path) previously deduplicated with a read followed by a write and no atomicity between them, so two concurrent deliveries for one failure could both observe "no child yet" and both insert.

**The caller contract the index CANNOT enforce.** It only dedups when both racing inserts compute the SAME `retry_attempt`. Both deliveries MUST derive it as `parent.RetryAttempt + 1`, read from the PARENT row. A value derived from the latest existing CHILD makes the two inserts disagree (`0+1` and `1+1`), the index never fires, two children land — and a concurrency test still passes, because there is exactly one row per attempt value. Any new retry mint site derives from the parent.

**Key shape and partiality are both load-bearing.** The key is `(parent_run_id, retry_attempt)`, not `parent_run_id` alone: one parent legitimately carries a CHAIN of retries (attempt 1, then 2). The predicate excludes `retry_attempt = 0` because `parent_run_id` is also the #216 follow-up/lineage column, whose ordinary children are legitimately many-per-parent. `TestMigration0076_RetryChildOnceIndexDedups` asserts all three: the duplicate is refused, the next chain link is accepted, and two attempt-0 siblings are accepted.

**Recognizing the benign loser.** `run.IsRetryChildDuplicate(err)` mirrors `audit.IsDuplicateOnConstraint`'s idiom — it matches a SQLSTATE 23505 whose `ConstraintName` is `run.RetryChildOnceIndex`, or the `run.ErrRetryChildDuplicate` sentinel a fake `Repository` can return so a retry path's benign branch is exercisable without Postgres. It deliberately does NOT match a 23505 on any other constraint the same INSERT can trip (notably `runs_idempotency_key_repo_idx`); swallowing those would treat an unrelated integrity failure as a won race and silently drop a retry that never happened.

## Stage attempts (`stages.execution`)

`stages.execution` (migration `0144_stage_execution`) numbers a stage's attempts. A trigger adds one on every change
INTO `pending`, which is what a retry, a revision, an answered clarification and a revive have in common. The number
stays the same while the stage is dispatched, run, parked or settled, and a retried approval deadline, which returns
straight to `awaiting_approval`, stays in its attempt. New stages start at 1. Stages from before the migration read 2,
"not known to be the first attempt"; that comes from the column default, so no row was rewritten. Read it through
`Stage.Attempt()`.

It is not `StageAttemptToken`, the rendered `dispatched_at`: that one keeps the earlier value between the reopening and
the next dispatch.

A request about one attempt puts its number into the context (`internal/stagepin`). `transitionStageTx`, `RetryStage`,
`artifact.Create` and audit appends with `CurrentAttemptOnly` compare it under the stage row lock and refuse the write
with `stagepin.SupersededError` once the stage is in another attempt. A context without a number changes nothing.
`PinnedStageReopener` spends a retry budget entry and reopens the stage in one such transaction. Lock order: the
stage order lock (below), the stage (`FOR NO KEY UPDATE`), then the run. Tests: `TestMigrate_StageExecution`, `TestPlanUpload_*`.

## Stage order (ADR-115 D1)

Within one run, stages keep their dependency order. For an `implement` stage the repository enforces both halves for
every caller, in the transaction that moves the stage (`refuseOutOfOrder`, `stage_order.go`):

- a stage starts only when no implement stage BEFORE it is unfinished (`ImplementNotFinishedError`);
- a finished implement stage goes back to work only when no stage AFTER it is `dispatched`, `running`,
  `awaiting_children` or `awaiting_deployment` (`LaterStageAtWorkError`). A stage that waits for its turn or for a person
  does not block it; it stays parked and starts once implement has finished again.

A stage that already started goes on; only starts and reopenings are checked. Other implement stages count by their
place in the run, not by being there. Restoring a stage to its gate or to `succeeded` puts nothing to work and is free.

**Lock order: the stage order lock, the stage row, the run row** (slot admission takes its group locks before all three).
A transaction outside this package that locks a stage row before it moves the stage takes `LockStageOrder` first.
The stage order lock is a transaction-scoped advisory lock per run (`lockStageOrder`). Without it a start and a reopening
at the same moment would each read the other's old state. An audit append locks the run and then needs the stage; it
never takes this lock, so it cannot close a cycle with it.

`LaterStageAtWorkError` names the stage and the remedy: wait, or `fishhawk_reap_stage` when its runner is gone. It also
matches `ErrFixupNotApplicable`, `ErrRetryNotApplicable`, `ErrRedriveNotApplicable` and `ErrReviveNotApplicable`, so a person's request gets the
usual answer. A caller that acts by itself treats it as "wait and try again", never as a failure of the stage or the run.

`ReviveRun` checks the order for every failed stage before it reopens the first one, so a refusal uses up no retry. A
retry that would resume child runs behind an unfinished implement stage answers "not applicable" as well.

**Known limit.** A fix-up is refused before its trigger, and nothing is spent. When a later stage starts in the moment
between trigger and reopening, the trigger is settled like every other failed reopening (#4815): the pass is refunded, but
the refund towards the absolute limit is capped at three, and acceptance triage, which does not look at refunds, has used
its one automatic fix-up. That case goes to a person; nothing wrong starts.

A person's rejection has to hold: `RejectStage` ends the stage in one transaction by the state it has locked, and one that
is parked for the host in one step (`ValidStageRejectTransition`, category D only). `FailStage` walks through `dispatched`, which is a start, so a failure
report cannot end a stage that waits behind an unfinished implement stage; the stage stays and starts later.

`AdmitStart` gives another transaction the same answer under the same lock. The approval of a deploy uses it
(`approval.SubmitParams.Admit`), so no vote is recorded for a deploy that may not start.

`FixupStage` moves implement, review and acceptance in one transaction (`reopenForFixup`), so nobody reads a review or
acceptance stage that waits again beside an implement stage that still reads finished.

Two lists in `testdata/` name every place: `stage_order_rows.txt` each function that locks or writes a stage or a run row,
with its lock order, and `stage_order_callers.txt` each caller that moves a stage, with what it does when it is refused and
what it has spent by then. `TestStageOrder_Lists` builds both from the source and fails on a place that is on neither.
**A change in any package that adds such a function, or renames one, edits these files too:**
`backend/internal/run/testdata/stage_order_rows.txt` and `backend/internal/run/testdata/stage_order_callers.txt`. Put them
into the plan's file list from the start. One sorted line per function, named by package and function.
Tests: `TestStageOrder_*`, `TestLaterStageAtWorkError`.

## Stage progress heartbeat store (`StageProgressStore`, E48.96 / #2541)

`stages.progress` (migration `0070_stages_progress`, nullable `JSONB`) carries the runner's most recent mid-execution `stage_progress` heartbeat — `{last_event, turns_this_attempt, tokens_this_attempt, reported_at}`, plus the optional #4023 phase fields below — so an operator poll during a running stage returns real activity instead of a single `running` bit. `StageProgress` (`progress.go`) is the domain type; the counters are cumulative WITHIN THE CURRENT AGENT ATTEMPT and reset on an in-driver re-spawn (the per-attempt meaning is in the field names). Stage elapsed is deliberately NOT stored — the operator-facing `elapsed_seconds` is derived from `stages.started_at`, which makes it cumulative and monotonic across re-spawns.

**Phase fields (#4023).** `StageProgress` also carries five OPTIONAL fields the runner reports once it splits an implement stage into an agent phase and a gate phase: `phase` (`agent` | `gate`), `phase_elapsed_seconds` (runner-measured MONOTONIC seconds in the CURRENT phase — a different quantity from stage elapsed, which no stage-row timestamp records), `gate_budget_seconds` and `gate_remaining_seconds` (the gate phase's total and remaining verify-execution budget) and `gate_verifying` (a verify execution is in flight). Every one is `omitempty` (the three seconds fields are `*int`, so a reported `0` stays PRESENT while an unreported value is absent), so a phase-less write stores — and a pre-#4023 row decodes to — the byte-identical four-key payload. They ride the SAME last-writer-wins replace and the same DB-stamped `reported_at`: no SQL edit, no sqlc edit, no migration. The ingest validates them (`server/README.md` § "Stage progress heartbeat ingest"); the store persists them as given. Test: `TestPostgres_RecordStageProgress_PhaseFieldsRoundTrip` (gate-phase round-trip, and a phase-less row stores exactly the four legacy keys).

`StageProgressStore` is an **optional concrete-repo capability** (three methods: `RecordStageProgress` / `StageProgressByID` / `StageProgressForRun`), deliberately NOT part of `Repository` — exactly the `runnerKindResolver` / `AddRunCost` / `ParkScopeCompletenessAndAppend` precedent. Adding it to `Repository` would fan the three progress-only methods out across the 23 hand-rolled implementations for a capability only the postgres repo and the server's ingest/read handlers use; instead the consumer type-asserts for it and degrades (503 `progress_unsupported`) when it is absent.

**The terminal refusal IS the UPDATE's own `WHERE state NOT IN ('succeeded','failed','cancelled','superseded')` predicate** (`RecordStageProgress`, `:execrows`): a heartbeat that arrives after the stage settled matches zero rows, so `RecordStageProgress` returns `applied=false` (nil error) and the handler answers 409 `stage_terminal` — there is no prior read and so no check-then-write window (#2536). The predicate tracks `StageState.IsTerminal()`, so `superseded` (#3083) is in it: a merge-superseded stage has settled and a late heartbeat must be refused exactly like one against a succeeded stage. `queries.sql` is the AUTHORITY for the literal; `db/queries.sql.go` carries a hand-mirrored copy under a preserve-on-regeneration comment and only that copy EXECUTES, so the two are edited in lockstep and the drift is caught behaviorally by `TestPostgres_RecordStageProgress_RefusedOnSupersededStage`, not by inspection. The three queries touch ONLY the `progress` column, so no existing `stages` SELECT list expands and the sqlc `db.Stage` model is unchanged (the three functions were hand-added to `db/queries.sql.go`, matching the standing practice of hand-editing in-scope `db/*.go` rather than running `sqlc generate`). Reads are fail-open: an undecodable stored payload degrades to nil rather than erroring the read.

**`stages.updated_at` side effect — RESOLVED (#2744).** The `stages_set_updated_at` BEFORE-UPDATE trigger (migration 0001) fires on any `stages` UPDATE, so each heartbeat bumps `stages.updated_at` every ~15s for the life of a running stage. That bump is BY DESIGN and remains. The `ORDER BY updated_at` queries (`ListStagesAwaitingApproval`, `ListReviewStagesAwaitingApproval`, `ListDeployStagesAwaitingDeployment`, `ListDeployStagesRollbackPending`, `ListStagesDispatched`, `ListStagesAwaitingChildren`) all filter to states in which no agent runs (`awaiting_*`, `deploy_*`), so a heartbeat — which fires only during agent execution — never touches their rows. The one former exception was the dispatch watchdog: a stage stays `dispatched` DURING agent execution (`server/trace.go` transitions `dispatched → running → terminal` only at trace-upload time), so heartbeats DO bump a dispatched stage's `updated_at`, and while the watchdog read `updated_at` a heartbeating-but-wedged stage could forge its clock. **That is now closed:** the dispatch watchdog NO LONGER reads `updated_at`. Migration `0072_stages_dispatched_at` adds a dedicated `stages.dispatched_at` column stamped only on the transition INTO `dispatched` (a transition-keyed trigger a progress-only UPDATE cannot advance), and the watchdog measures its deadline from that column via the `DispatchLivenessLister` capability below. What #2541 recorded as an accepted tradeoff — the watchdog measuring "time since last heartbeat" — is resolved, not merely bounded by the runner's 3600s wall clock.

**Dispatch-liveness capability (`DispatchLivenessLister`, #2744).** `ListDispatchedStageLiveness` returns, per `dispatched` stage, its dedicated `dispatched_at`, its `updated_at`, and its last heartbeat time decoded ATTEMPT-RELATIVE from `stages.progress` (a heartbeat whose `reported_at` predates the current `dispatched_at` — a leftover from a previous dispatch attempt on the `dispatched → running → … → dispatched` retry path — is treated as absent, so a fresh un-checked-in attempt reads `never_checked_in`, not `wedged_after_checkin`). Like `StageProgressStore` it is an **optional concrete-repo capability**, deliberately NOT part of `Repository`, so the ~23 hand-rolled doubles stay untouched; the dispatch watchdog FAILS CLOSED (refuses to start) when the wired repo lacks it rather than degrading back to the heartbeat-defeatable `Stage.UpdatedAt`. Read via a dedicated narrow query (`dispatchliveness.go`), so no existing `stages` SELECT list expands and the sqlc `db.Stage` model is unchanged.

**Clock domains — ENUMERATED, and the attempt-relative comparison is now SINGLE-domain (#3084, test half #3048).** Every timestamp on this path comes from one of three clocks, and exactly one of them survives on the comparison path. (1) **The DATABASE clock** — `stages.dispatched_at`, stamped by migration 0072's trigger with Postgres `now()` at MICROSECOND resolution, and, since #3084, `stages.progress.reported_at` too: `RecordStageProgress`'s statement is `SET progress = jsonb_set($2::jsonb, '{reported_at}', to_jsonb(now()))`, so it OVERWRITES whatever the caller marshalled. Both operands of `ListDispatchedStageLiveness`'s `hb.Before(*l.DispatchedAt)` are therefore stamped by Postgres and the comparison is correct BY CONSTRUCTION. **NO tolerance band was chosen, deliberately**: a band would have to pick an arbitrary bound, would still misclassify silently past it, and would trade a sharp failure for a quiet one. (2) **The BACKEND PROCESS clock** — no longer on this path at all (the ingest handler contributes no timestamp), but still the source of the dispatch watchdog's `now` in `handleStage`'s deadline arithmetic; see `dispatchwatchdog/README.md` for that residual. (3) **The RUNNER HOST clock** — VERIFIED not to reach the store as an INSTANT: `runner/internal/upload/upload.go`'s `reportStageProgressBody` sends `last_event` / `turns_this_attempt` / `tokens_this_attempt` plus the optional #4023 phase fields, whose only time values are DURATIONS the runner measures on Go's monotonic clock (`phase_elapsed_seconds`, `gate_budget_seconds`, `gate_remaining_seconds`), never a wall-clock timestamp, and `POST /v0/runs/{id}/stages/{id}/progress` accepts no `reported_at`, so there is no third clock on the comparison path and stamping in the DB was not ruled out. Before #3084 `reported_at` came from clock (2), so backend-vs-DB lag could report `never_checked_in` for a stage that was really `wedged_after_checkin` — the two modes #2744 exists to separate, swapped. **One legacy residual:** a heartbeat row persisted BEFORE #3084 still carries a backend-clock `reported_at` and stays skew-exposed until the next ~15s heartbeat overwrites it; no backfill is warranted for a value with a 15-second half-life.

The TEST half (#3048) now reads as HISTORY on the write side: comparative seeds no longer need anchoring THROUGH the domain write, because that write is DB-stamped and discards any caller instant. `dbAnchoredHeartbeat` survives in a narrowed role — it feeds DB-anchored instants to the RAW seeder `seedProgressAt` (which writes `reported_at` straight to the column, bypassing `RecordStageProgress`) for the boundary and prior-attempt fixtures, and supplies a deliberately SKEWED caller value to the real store in the skew tests, where the whole point is that it is discarded. The prior-attempt fixture `TestDispatchedAt_RedispatchWithStaleHeartbeatReportsNeverCheckedIn` records NATURALLY now: the DB stamp plus the forward re-stamp produce the ordering by construction. Two measured precision facts still make the EQUAL-INSTANT boundary expressible, both re-confirmed inside `pgtest`'s own `postgres:16-alpine`: `now()` stamps at microsecond resolution, and the `stages.progress` JSONB round-trip is LOSSLESS. A zero-offset anchor therefore names the dispatch instant exactly, which is what `TestListDispatchedStageLiveness_HeartbeatEqualToDispatchIsCurrent` — re-seeded via `seedProgressAt` at exactly the row's own `dispatched_at` — pins. Separately, the `to_jsonb(now())` SPELLING is load-bearing: `to_jsonb(now() AT TIME ZONE 'UTC')` renders WITHOUT an offset, Go's RFC3339 unmarshal rejects it, and every heartbeat would become an undecodable payload the fail-open read degrades to nil; `TestRecordStageProgress_ReportedAtIsDatabaseStamped` is that guard.

## Host-dispatch park state (`awaiting_host_dispatch`, #1912)

- **`awaiting_host_dispatch`** means the stage awaits a host decision (ADR-024). It is settled for polling but nonterminal and can have a queued waiter.
- **`dispatched`** is in flight. The write can precede a local process start or hosted submission. It proves neither ownership nor liveness.

State-machine edges (`transition.go`):

- `pending → awaiting_host_dispatch` — `orchestrator.dispatchStage` parks an agent stage routed to the local backend, including eligible inherited child routing.
- `pending | awaiting_host_dispatch → dispatched` — the host marker admits an eligible stage. An ordinary launch requires this caller's HTTP 200 with `transitioned:true`. An already-dispatched response leaves `dispatched_at` and any holding slots unchanged.
- `awaiting_host_dispatch → cancelled` — run cancel halts the parked stage.

`FailStage` (`failure.go`) walks a parked stage `awaiting_host_dispatch → dispatched → running → failed` (the base machine forbids a direct `→ failed` edge) in both the CAS and non-CAS arms, so a parked local spawn that is abandoned still lands `failed` through the canonical path. The up-front `awaiting_children` park refusal is unaffected — only that fan-in park is un-failable.

Migration `0053_stages_awaiting_host_dispatch` widens `stages_state_check` to admit the value (the 0035/0038 CHECK-widening precedent) and backfills existing parked local rows (`state='dispatched'` + `started_at IS NULL` on a non-terminal `runner_kind='local'` run) to the new state; a re-opened row carrying a prior attempt's `started_at` is conservatively skipped (tolerated read-side). The down reverses the backfill then narrows the CHECK.

After an uncertain attempt, check status and independently verify routing, ownership and liveness before recovery. Never replay a raw marker. See [host dispatch](../server/docs/dispatch.md#host-dispatch-admission-and-recovery-6229) for waiter and stale recovery limits (#6234).

## Merge-supersede terminal state (`superseded`, E64.2 / #3083)

`superseded` records the fact that a stage was made UNREACHABLE by the merge of the change it was gating. It exists because every pre-#3083 escape hatch recorded something untrue: `reap_stage` writes `failed` (says the work was ATTEMPTED and did not pass), `cancel_run` writes `cancelled` (says an OPERATOR halted the run), and re-dispatching a re-parked acceptance stage runs the agent against a preview bound to a commit that is no longer the change. Meanwhile `Orchestrator.completeRun`'s #968 guard correctly refuses to stamp a run `succeeded` around a non-terminal stage, so the run strands in `running` with a merged PR and a closed issue.

**Classification.** `IsTerminal()` true — which is what stamps `ended_at` in `transitionStage` and what makes the #968 guard accept it — and therefore `IsSettled()` true. It is NOT folded into `completeRun`'s failed/cancelled target arms, so a run whose acceptance stage a merge superseded still completes `succeeded`.

**Entry is a DEFAULT-DENY (stage_type, state) PAIR TABLE, not a state allow-list** (`stageMergeSupersedeTransitions`, `transition.go`). Exactly two rows:

| stage_type | state | why the merge made it unreachable |
|---|---|---|
| `acceptance` | `awaiting_host_dispatch` | a fix-up pass re-parked it; after the merge nothing re-dispatches it, and dispatching it would run the acceptance agent against a preview bound to a commit that is no longer the change |
| `review` | `awaiting_approval` | the human review gate on a change that has ALREADY merged — the judgment it exists to collect can no longer alter the outcome |

The type half is load-bearing, not decoration. Because `superseded` is terminal, the #968 guard passes it, so on the ordinary transition path this table is the ONLY thing standing between a merge and a fabricated success (the opt-in stranded arm is gated by its own table, below): a state-only allow-list would admit a `pending` plan or implement stage and complete a run `succeeded` around work never done — defeating exactly the invariant #968 protects. Adding a row here is a decision about run integrity, not a convenience.

**Enforced at the REPOSITORY boundary, not only in the sweep.** `transitionStage` (`postgres.go`) unions `ValidStageMergeSupersedeTransition(StageType(current.StageType), from, to)` as a fifth arm, consulted with the ROW-LOCKED stage's own `stage_type`. That is what makes the table binding rather than advisory guidance a caller reaching the repository directly could bypass. Two counterfactuals pin the two halves separately, because neither mutation reddens the other's test: deleting the union arm reddens `TestPostgres_TransitionStage_AdmitsSupersedeForAdmittedPair` (the POSITIVE test — the ordinary transition table contains no route into `superseded`, so the arm is the only admitter), and deleting the `p.StageType == stageType` clause inside `MergeSupersedable` degrades the predicate to state-only and reddens `TestTransitionStage_RefusesSupersedeForUnadmittedPair` (the NEGATIVE test, which re-reads the COMMITTED row rather than trusting error identity).

`MergeSupersedable(stageType, from)` is the classification half the merge sweep consults to decide WHICH parked stages a merge may terminalize; `ValidStageMergeSupersedeTransition` is the transition-admissibility half.

**Persistence.** Migration `0079_stages_superseded` widens `stages_state_check` to admit the value (the 0035/0038/0053 CHECK-widening precedent) with NO backfill and NO column change — nothing wrote the state before, so there is no legacy row to migrate. The down is NORMALIZE-THEN-NARROW (the 0040/0053 precedent): it maps every `superseded` row to `cancelled` BEFORE re-adding the narrower 0053 CHECK, because the narrower CHECK would raise SQLSTATE 23514 against a surviving row. That direction is LOSSY — after a rollback a merge-superseded stage is indistinguishable from an operator-cancelled one — and the durable record survives in the `stage_superseded_by_merge` audit rows, which the rollback does not touch.

**Internal consumers taught the state:** the `stage_not_runnable` guards in `server/prompt.go` (BOTH switches — the runner-facing endpoint and the SPA-facing render endpoint carry separate copies), the `auditcomplete` trace sweep's skip (a superseded stage was parked and never dispatched, so demanding a trace from it would red-line every merge-superseded run's audit-complete check), `issuecomment.stageStateIcon` (its own glyph, deliberately NOT cancelled's — reusing it would reintroduce the dishonesty the state removes), and the SPA `StageState` union + `stageStateStyles` badge map.

**Writers.** The server's merge sweep and the `POST /v0/runs/{run_id}/reconcile-merge` recovery verb (`server/merge_supersede.go`) write the parked rows above through `transitionStage`'s union and record each move as a `stage_superseded_by_merge` audit row. reconcile-merge's opt-in stranded arm writes the SEPARATE stranded table below through its own capability, never through the union.

## Stranded merge-supersede (`StrandedStageMergeSuperseder`, #4222)

Legacy runs whose PRs merged can hold a stage STRANDED IN FLIGHT that no runner will ever settle (e.g. `implement@running` since months ago beside a never-opened `review@pending`), so `completeRun`'s #968 guard keeps the run open. The parked table above deliberately does not admit those shapes, because the ordinary union serves every transition caller and a `running → superseded` edge there would let any of them retire a live stage.

**A second DEFAULT-DENY pair table** (`stageStrandedMergeSupersedeTransitions`, `transition.go`), exactly eight rows: `implement` @ `dispatched`/`running`; `review` @ `pending`/`dispatched`/`running`; `acceptance` @ `pending`/`dispatched`/`running`. `review@pending` and `acceptance@pending` are in it because superseding a stranded implement stage alone would make `Advance` dispatch the stale gate behind it. `plan` and `deploy` stages, `implement@pending` (the #968 work-never-done shape) and every other park state are denied. `StrandedMergeSupersedable(stageType, from)` is the classification half; `ValidStageStrandedMergeSupersedeTransition(stageType, from, to)` the admissibility half (true only for `to == superseded`).

**NOT in the `transitionStageTx` union.** The only route to the edge is the optional `StrandedStageMergeSuperseder.SupersedeStrandedStageOnMerge(ctx, stageID, from, expectedAttempt, idleCutoff)` (`repository.go`, implemented by `postgresRepo` with a `var _` compile-time assertion; off `Repository` per the `StageCASTransitioner` precedent, so fakes need no stub and the consumer refuses when the capability is absent). `TransitionStage`, `TransitionStageFrom` and `TransitionStageFromAttempt` keep refusing `running → superseded`.

**One transaction, every check under the row lock BEFORE the write** (`LockStageForUpdate`; missing row → `ErrNotFound`):

1. row state `!= from` → `StageStateChangedError`;
2. non-empty `expectedAttempt` `!= StageAttemptToken(dispatched_at)` → `StageAttemptChangedError` (empty is inert: a legacy pre-0072 row has no attempt anchor);
3. `!ValidStageStrandedMergeSupersedeTransition(row stage_type, from, superseded)` → `InvalidTransitionError`;
4. row `dispatched`/`running` and its `updated_at` AFTER `idleCutoff` → `StageRecentlyActiveError` (stage, state, last activity, cutoff). This closes the window between the caller's liveness read and the write: every transition and every runner heartbeat bumps `updated_at` through the `stages_set_updated_at` trigger (`0001_runs_stages.up.sql`), and `updated_at` dominates `dispatched_at`/`started_at` because the UPDATEs stamping those also fire the trigger. A zero cutoff refuses every in-flight row (fail-closed). A `pending` row is not liveness-checked — no runner holds it, and one dispatched since the caller's read fails the state pin instead.

Then `UpdateStageState(superseded)` with `ended_at` stamped (failure fields NULL, `started_at` COALESCEd). The cutoff is compared against a Postgres-stamped column; callers derive it from their own clock (the server: `nowFunc() − 24h`), and tests anchor it to the stage's DB-stamped `updated_at` read back from the row, never to `time.Now` (AGENTS.md cross-clock rule, #3048).

**What it does NOT decide.** Merge evidence on the run's chain, the operator opt-in (`supersede_stranded`), the idle threshold and the audit row are the reconcile-merge handler's (`backend/internal/server/`, contract in its README). The capability decides only which pair may be written and whether the locked row was active after the cutoff.

**Pins.** `TestStageStrandedMergeSupersedeTransitions` (admitted rows; `plan`/`deploy` @ admitted states, `implement@pending`, other parks and `to != superseded` refused), `TestStrandedSupersedeEdgeDoesNotLeak` (no union table, the parked one included, admits any stranded row), `TestStrandedStageInFlight`, and on real Postgres `TestPostgres_SupersedeStrandedStageOnMerge_{SupersedesRunningImplement, RefusesStateDrift, RefusesAttemptDrift, RefusesUnadmittedType, RefusesActivityAfterCutoff, ZeroCutoffRefusesInFlight, PendingGateNotLivenessChecked, NotFound}` (each refusal re-reads the COMMITTED row; `RefusesActivityAfterCutoff` records a real heartbeat after the caller's read and asserts the trigger advanced `updated_at`) and `TestPostgres_TransitionStageFrom_StillRefusesRunningToSuperseded` (the union is untouched).

## Scope-park decisions (`ScopeParkDecider`, #2559)

The operator's `exempt` and `fail` decisions on a scope-completeness park. Each verb commits the stage's move out of `awaiting_scope_decision` AND the decision's audit entry in ONE transaction, so the chain can never say `exempted` for a stage whose exemption did not apply; the server's prompt emission gate reads that entry as authorization to open a PR from the held commit.

- **Two named verbs.** `ExemptScopeParkAndAppend` moves the stage to `pending`; `FailScopeParkAndAppend` moves it to `failed`, category B, with the operator's reason. There is no target-state parameter, so a caller cannot write an arbitrary transition through this capability.
- **Attempt-pinned parked-state CAS.** Both verbs call `transitionStageTx` with `expectedFrom = awaiting_scope_decision` and the caller's `expectedAttempt`, compared under the stage row lock. The from-state pin stops a second decision on the same attempt, which would otherwise take the same-state short-circuit and append again. The attempt pin stops the ABA: a decision stalled through an exempt, a re-dispatch and a re-park would otherwise pass a state-only comparison and authorize the newer held commit. An empty `expectedAttempt` is the identity of a legacy row with no `dispatched_at` and matches only such a row: unlike `TransitionStageFromAttempt`'s empty value, it is never a wildcard here. `transitionStageTx` skips its comparison on empty for its other callers, so `decideScopePark` makes this one itself, under the same row lock and transaction.
- **Lost decisions write nothing.** `StageStateChangedError` and `StageAttemptChangedError` become `won=false` with a nil stage and a nil error, and the transaction commits a no-op with no audit row. Only `won=true` means both writes committed.
- **Atomic transition plus audit commit.** The entry is appended through `audit.AppendChainedTx` in the same transaction as the transition, so any error, including one raised at COMMIT, rolls back both and leaves the stage parked for the operator to re-decide. A missing stage returns `ErrNotFound`. Lock order is stage row then run row, as in `ResumeAwaitingInputAndAppend`.
- **Terminal observer.** The fail verb fires `StageTerminalObserver` after its winning commit, keeping the behavior `FailStage` had through `transitionStage`. A lost or rolled-back decision does not fire it, and neither does the exempt verb, because `pending` is not terminal.
- **Required capability, off `Repository`** (the `StageCASTransitioner` precedent). `var _ ScopeParkDecider = (*postgresRepo)(nil)` pins it at build time. The consumer, `server/scope_completeness.go::commitScopeParkDecision`, refuses 503 `scope_completeness_unconfigured` when a repo lacks it rather than falling back to two separate writes, which would reopen the split. The `amend` decision does not use it: `amended` is itself an invalidator at the gate, so a stale entry can only make the gate withhold.

## Guarded terminal edge (`GuardedStageTransitioner`, ADR-140 / #5047)

`TransitionStageFromAttemptGuarded` is the attempt-pinned compare-and-swap with an
evidence check decided in the same transaction. It exists because a state + attempt
CAS cannot see a recorded reject committed after the caller's last read. Declared in
`postgres.go` and kept off `Repository`, like `StageAttemptCASTransitioner`.

- **Order, in one READ COMMITTED transaction:** lock the stage row, lock the run row,
  read every `StageEdgeGuard.Categories` row, run `Decide`, compare identity, then
  `transitionStageTx`. Every chained audit append takes the run row lock, so an append
  committed before the lock is seen and one still waiting commits after this edge. A
  verdict committed after the edge's commit stays outside the guarantee.
- **Lock mode:** the first stage lock is `FOR NO KEY UPDATE`. An append holding the run
  lock takes `FOR KEY SHARE` on the stage through `audit_entries.stage_id`'s foreign key,
  so `FOR UPDATE` here deadlocks against an ordinary verdict write (40P01).
- **Later `FOR UPDATE` upgrade:** `transitionStageTx`'s own `LockStageForUpdate` then
  upgrades the stage lock to `FOR UPDATE`, but only while this transaction holds the run
  lock. That is safe because of the chained-writer invariant: every chained audit writer
  takes the run row lock BEFORE its insert takes `FOR KEY SHARE` on the stage and keeps
  both until it commits. With the run lock held here, no chained append holds or waits
  for that share lock, so the upgrade cannot close the stage -> run -> stage cycle. A new
  chained writer that inserted a stage-referencing row before taking the run lock would
  break this.
- **Pinned by** the real-Postgres tests in `server/review_shutdown_test.go`.
  `TestGuardedStageEdge_ReadFollowsRunLock_PG` holds the run row in another transaction
  and checks three things: the edge blocks on that holder before `Decide`, the stage row
  is already locked (`FOR UPDATE NOWAIT` refused), and a reject the holder then commits
  is read and refuses the edge. `TestGuardedStageEdge_HoldsBothLocksThroughDecide_PG`
  checks that both rows stay locked through `Decide` and that a chained append waits for
  the commit. `TestGuardedStageEdge_VerdictWriterNoDeadlock_PG` runs verdict appends
  against guarded edges on the same run with no 40P01.
- **`Decide`** is pure (no I/O, no lock); its error rolls back and returns unwrapped.
- **Identity:** an empty expected attempt without `LegacyIdentity`, no categories or a
  nil `Decide` return `ErrStageEdgeGuardInvalid` before any SQL. With `LegacyIdentity`,
  an empty attempt matches only a row whose `dispatched_at` is still nil, never as a
  wildcard. Generic `TransitionStageFromAttempt`'s empty-token contract is unchanged.
- **Consumer:** the server's pull-request upload edges (`backend/internal/server/docs/review.md`).

## Consolidated-PR open lock (`ConsolidatedPROpenLocker`, #4110)

The cross-process half of the decomposed parent's once-only consolidated-PR open. `orchestrator.maybeOpenConsolidatedPR` runs its read-URL → create → record-artifact → stamp-URL → audit critical section inside `WithConsolidatedPROpenLock(ctx, parentRunID, fn)`, because Helm split mode puts the child-completion sweeper (worker pod) and the event-driven settle (api pods) in different processes, where the orchestrator's in-process mutex cannot serialize them. Orchestrator side: `backend/internal/orchestrator/README.md` § "Consolidated PR on settle".

- **Optional, off `Repository`** (the `StageCASTransitioner` precedent: no hand-written fake needs a stub), probed by type assertion in the orchestrator; a repo without it leaves only the in-process mutex. `var _ ConsolidatedPROpenLocker = (*postgresRepo)(nil)` pins the production repo, which `serve.go` wires bare via `NewPostgresRepository`.
- **Contract.** fn runs while the lock is held; a concurrent call for the SAME run waits until the holder returns; distinct runs never contend for one lock, though they may wait, bounded by ctx, for a slot on the pool-wide pglock holder budget; when the lock cannot be acquired (database error, or ctx cancelled while waiting) fn is NOT run and the error is returned; fn's own error is returned unchanged. When fn returned nil but the unlock failed or found no lock (the lock session died mid-fn, so the exclusion may have lapsed), the call returns an error wrapping `pglock.ErrLockLapsed` instead of swallowing it (#4591; the #4434 unlock-error branch): the orchestrator's next `Advance` retries, and its in-lock re-read finds a stamped URL.
- **Lock order.** The orchestrator's in-process per-parent mutex FIRST, this advisory lock SECOND; every caller keeps that order. Residual: a goroutine waiting on the in-process `sync.Mutex` cannot observe ctx cancellation (the accepted #1936 posture); the advisory-lock wait can.
- **Postgres implementation** (`postgres.go`, #4591): `pglock.WithSessionLock` on the pool-wide `pglock.BudgetFor(pool)` budget every pglock helper shares (contract: `backend/internal/pglock/README.md`). A SESSION-level advisory lock, so fn's own repository writes commit independently on other connections. The lock is TRIED (`pg_try_advisory_lock`); a held lock re-tries every `pglock.Poll` holding neither a budget slot nor a connection. fn runs on a context bounded by `consolidatedPROpenFnTimeout` (5m: one forge create plus the artifact, URL-stamp and audit writes), applied even when the caller's context has no deadline, and marked as inside a pglock lock, so fn must not take another pglock lock (`pglock.ErrNestedLock`). The unlock is deferred, so a panic in fn still unlocks. Key = first 8 bytes big-endian of sha256 over the domain prefix `fishhawk:consolidated-pr-open:` + the run UUID bytes (the `captainLockKey` shape), disjoint from the refinement, captain, audit-chain and concurrency key spaces.
- **No lock-holding session returns to the pool.** When the lock query or the unlock errors (or the unlock finds no lock) the underlying connection is CLOSED before release.
- **Cost.** One budget slot and one extra pooled connection per in-flight open, held for the duration of the forge calls; opens are once per decomposed parent.
- **Pins** (`consolidated_pr_lock_test.go`, real Postgres): `TestPostgres_WithConsolidatedPROpenLock_SerializesSameRun`, `_DistinctRunsDoNotBlock`, `_CancelledWaitDoesNotRunFn` (the cancelled waiter returns an error with fn unrun; a follow-up acquisition from a second pool, a guaranteed-distinct session, proves no lock leaked), `_FnCarriesDeadline` (deadline-free caller; fn's ctx carries the 5m deadline and the nesting marker), `_PanicReleasesLock` (a second-pool acquisition succeeds after a recovered panic), `_LapsedSessionSurfaces` (`pg_terminate_backend` on the lock session mid-fn → `pglock.ErrLockLapsed`). Mixed-helper pin: `pglock.TestSharedBudget_MixedHelpersUnderLoadProgress`. Cross-boundary: `orchestrator.TestConsolidatedPROpen_TwoOrchestratorsSharedPostgres_OpensOnce`.

## Divergence answer lock (`DivergenceAnswerLocker`, #3891)

The cross-process per-question exclusion for `POST /v0/runs/{run_id}/divergence/{sequence}/answer`. The server's `handleAnswerDivergence` runs its already-answered re-read → doctrine_change filing → `precedent_divergence_answered` append section inside `WithDivergenceAnswerLock(ctx, runID, sequence, fn)`, so two concurrent submissions for one question (two api pods, or two requests on one) cannot both pass the check and both file. Server side: `backend/internal/server/docs/crew.md` § "Divergence at the gate".

- **Optional, off `Repository`** (the `ConsolidatedPROpenLocker` precedent), probed by type assertion in the server; a repo without it (the in-memory fakes) runs the section unserialized. `var _ DivergenceAnswerLocker = (*postgresRepo)(nil)` pins the production repo, which `serve.go` wires bare via `NewPostgresRepository`. Residual: a future `RunRepo` decorator that does not forward the capability silently drops the serialization (the `ConsolidatedPROpenLocker` residual).
- **Contract.** fn runs while the lock is held; a concurrent call for the SAME (run, sequence) waits until the holder returns; a different sequence or run never contends for one lock, though every call may wait, bounded by ctx, for a slot on the pool-wide pglock holder budget; when the lock cannot be acquired fn is NOT run and the error is returned (the server answers 500 `internal_error`, nothing filed or recorded); fn's own error is returned unchanged; a nil fn whose unlock failed or found no lock returns an error wrapping `pglock.ErrLockLapsed` (the server logs it at WARN and lets the completed answer stand).
- **Postgres implementation** (`postgres.go`): `pglock.WithSessionLock` on the same `r.locks` budget `WithConsolidatedPROpenLock` uses (contract: `backend/internal/pglock/README.md`). fn runs on a context bounded by `divergenceAnswerFnTimeout` (5m: the conventions load, the installation resolve, the forge filing and the audit append) and marked as inside a pglock lock. Key = first 8 bytes big-endian of sha256 over the domain prefix `fishhawk:divergence-answer:` + the run UUID bytes + the big-endian sequence, disjoint from the consolidated-PR-open, refinement, captain, audit-chain and concurrency key spaces.
- **Cost.** One budget slot and one extra pooled connection per in-flight answer, held for the duration of the forge calls. The reverse effect: EVERY answer, `one_off` included, now needs a slot on the pool-wide budget it shares with the merge-intent, consolidated-PR-open and refinement filing locks (fishhawkd's 10-connection pool admits 4 holders), and under a saturated budget the acquisition wait is bounded only by the request ctx. Answers are rare: the feature ships disabled and a question is answered once.
- **Pins.** `divergence_answer_lock_key_test.go` (hermetic): `TestDivergenceAnswerLockKey` (deterministic; distinct per sequence and per run; separated from the consolidated-PR-open key). `divergence_answer_lock_test.go` (real Postgres, probed through `NewPostgresRepository`): `TestPostgres_WithDivergenceAnswerLock_SerializesSameQuestion`, `_DistinctQuestionsDoNotBlock` ((run, seq+1) and (otherRun, seq) while (run, seq) is held), `_FnCarriesDeadline`. Cross-boundary: `server.TestDivergenceAnswerPG_ConcurrentDoctrineChangeFilesOnce`.

## `succeeded` is an absorbing run state (#2586)

No code path moves a run out of run state `succeeded`. Enforcement points:

- **One write site.** `runs.state` is written by exactly one query, `UpdateRunState` (`queries.sql`). Every other `UPDATE runs` in the tree touches other columns.
- **Three transition families under a row lock.** Each uses `LockRunForUpdate` before writing. Ordinary transitions use `ValidRunTransition`, which refuses state changes from terminal states including `succeeded`. Pool retry (`RetryRun`) and caller-owned recovery (`RedriveChildTx`) share `retryLockedRun` and its `ValidRunRetryTransition` gate for `failed → running` only. PR reopen (`ReviveRunOnReopen`) uses `ValidRunReopenTransition` for `cancelled → running` only (#4082).
- **`ReviveRun` refuses outright.** A non-`failed` run gets `ErrReviveNotApplicable` before any mutation (`revive.go`).
- **No deletion path.** There is no production `DELETE FROM runs`.

Note the STAGE machine is separate and does NOT have this property: `stageFixupTransitions` carries a `succeeded → pending` edge (the #780 fix-up re-open). Runs and stages have separate tables; only the run-level ones are constrained here.

**Downstream reader.** `server.guardDecompositionWaveOrder` (#2546) snapshots a decomposed child's SIBLING run states with `ListRuns` and then compare-and-swaps a DIFFERENT row (the child's stage). Nothing locks across the two, so that guard's soundness rests on this property rather than on serialization: a dependency the snapshot saw as `succeeded` cannot have regressed by CAS time, so the only sibling-run-state drift the window admits moves a dependency TOWARD satisfaction and yields at worst a spurious, retryable refusal. The property says nothing about the guard's other input — the parent plan's `depends_on` set can still be revised inside the same window; see `backend/internal/server/README.md` for that uncovered residual.

**Relaxing `runRetryTransitions` (or `runReopenTransitions`) re-opens that question.** Adding an out-of-`succeeded` entry to either makes the dangerous window direction reachable and must be paired with real serialization in the guard (or an explicit re-derivation of its correctness). Pinned by `TestRunSucceededIsAbsorbing` (exhaustive closure over every declared `State`, plus white-box assertions that neither table carries a `succeeded` key, so the edit itself fails) and `TestPostgres_SucceededRunNeverLeavesSucceeded` (real Postgres; each attempted escape — `ReviveRunOnReopen` included, against a cancelled review stage of the run so only its run-state check stands in the way — asserts the refusal and the re-read committed run and stage rows).

## PR-reopen revive: `cancelled` is not absorbing (#4082)

`cancelled` is terminal for every ordinary path, but it is NOT absorbing: a run whose PR close cancelled it can be revived when the PR is reopened. The edge is narrow by construction.

- **Two separate tables, one consumer.** `runReopenTransitions` (`transition.go`) holds exactly `cancelled → running` (`ValidRunReopenTransition`, no same-state shortcut). `stageReopenTransitions` is a TYPE-AWARE default-deny pair table with exactly one row, `review: cancelled → awaiting_approval` (`ValidStageReopenTransition(stageType, from, to)`). Neither edge is in `runTransitions`, `runRetryTransitions`, `stageTransitions`, `stageRetryTransitions` or the `transitionStageTx` union, so `TransitionRun`, `RetryRun` (the redrive verb), `TransitionStage`, `RetryStage` and the CAS siblings keep refusing them. The ONLY consumer is the optional `RunReopenReviver` capability.
- **`RunReopenReviver.ReviveRunOnReopen(ctx, runID, reviewStageID)`** (`repository.go`, implemented by `postgresRepo`, `postgres.go`). Optional and off `Repository` — the `StageCASTransitioner` precedent — so no hand-written fake needs a stub; `var _ RunReopenReviver = (*postgresRepo)(nil)` pins the production repo. ONE `pgx.BeginFunc` transaction, existing queries only (no new SQL, no sqlc regen): `LockStageForUpdate(reviewStageID)` → refuse unless `stage.run_id == runID` and `ValidStageReopenTransition(stage_type, state, awaiting_approval)`; then `LockRunForUpdate(runID)` → refuse unless `ValidRunReopenTransition(state, running)`; then `UpdateStageState(awaiting_approval)` (ended_at and failure fields written NULL, started_at COALESCEd so kept) and `UpdateRunState(running)`. Lock order stage row → run row, matching `TransitionStageFromLiveRunTx`. Every refusal wraps `ErrReopenNotApplicable` naming the failed precondition and rolls back, so both rows move or neither does; a missing stage row returns `ErrNotFound`.
- **What it does NOT decide.** Whether a reopen is a revive at all — the close cancelled a RUNNING run with its review parked at the gate, the reopen lands inside the window at an unchanged head, no stage is in flight, no acceptance retirement-drop row was recorded on the cancel — is the caller's decision. The only caller is the server's `pull_request.reopened` handler (`backend/internal/server/`, contract in its README). The capability re-parks only; it never calls orchestrator `Advance`.
- **Pins.** `TestRunReopenTransitions`, `TestStageReopenTransitions` (the admitted pair on every other stage type is refused), `TestStageReopenEdgeDoesNotLeak` (every other stage table refuses `cancelled → awaiting_approval`), `TestRunSucceededIsAbsorbing` (no `succeeded` key in the reopen table; `cancelled → running` absent from the retry and ordinary tables), `TestPostgres_ReviveRunOnReopen_RevivesPRClosedRun` (real close shape → revive → the ordinary merge path resolves it), `TestPostgres_ReviveRunOnReopen_Refusals` (run succeeded / failed / running, non-review stage, another run's review stage, review still `awaiting_approval`, stage not found — each re-reading every row it could have written) and `TestPostgres_ReopenEdgesRefusedByOrdinaryPaths`.

## Added run-terminal observers (`TerminalRunObserverAdder`, #5935)

`TerminalRunObservable.SetRunTerminalObserver` is a single slot, and `scopeamendment.InstallLapseHooks` owns it. A second consumer appends instead, through the optional `TerminalRunObserverAdder.AddRunTerminalObserver` capability (`repository.go`; off `Repository`, so fakes keep compiling; `var _ TerminalRunObserverAdder = (*postgresRepo)(nil)` pins the production repo). The only consumer today is `captainrequest.InstallRetirementHooks` (ADR-159 D4 retirement).

- **Order.** `notifyRunTerminal` fires the Set observer first, then each added observer in the order added. The Set slot's behaviour and its place in that order are unchanged.
- **Independence.** `SetRunTerminalObserver`, including `Set(nil)`, touches only its own slot and never clears an added observer. A nil added observer is ignored.
- **Contract.** It is the same as `TerminalRunObserver`: post-commit, synchronous on the `TransitionRun` caller's goroutine, best-effort, idempotent. `RetryRun` and `ReviveRunOnReopen` fire nothing. An added observer must bound its own work; the captain-request evaluator detaches and runs under `Limits.HookTimeout`.
- **Storage.** The added list is copy-on-write (`atomic.Pointer` to a slice; adds serialize on a mutex), so the notify path reads it without a lock.

`TestPostgres_TerminalRunObserver_AddedObserversFire` pins all four. Observed counterfactuals (#5935): the added loop made a no-op → RED (`[set:cancelled]`, want Set then both added); added fired before Set → RED (order `[added1 added2 set]`); `Set(nil)` also clearing the added list → RED (no `added*:failed` calls).

## Stage-row gate persistence (#213, #254)

The dispatcher captures the workflow-spec gate shape on each stage row at create time, alongside the existing `gate_sla` / `requires_approval` columns from #207.

- Migration 0014 added `gate_type` (`'approval' | 'check' | NULL`), `gate_blocking_checks TEXT[]`, and `gate_approvers JSONB`; migration 0018 (#254 / ADR-017) dropped `gate_blocking_checks` along with the spec field — required CI checks now live in branch protection (#251).
- `webhook.dispatcher::primaryGate` picks one gate per stage — first approval gate, else first check gate, else nil — mirroring the scoping of `gate_sla`/`requires_approval`.
- `run.Gate` (in `run.go`) is the in-memory shape; `run.postgresRepo.CreateStage` JSON-marshals approvers into the JSONB column and `rowToStage` reverses it.
- Wire shape is `Stage.gate` (omitted when nil) per `docs/api/v0.openapi.yaml::StageGate`.

## Failure taxonomy

`run.go`'s `FailureCategory` type carries the four MVP_SPEC §6 categories (A=agent, B=constraint/policy, C=infra, D=approval timeout/rejection) with `Valid()` + `Description()` methods.

`failure.go`'s `FailStage(ctx, repo, stageID, cat, reason)` helper is the single transition entry point, except for the scope-park `fail` decision, which commits with its audit entry through `FailScopeParkAndAppend` — walks `dispatched → running → failed` when needed, idempotent on already-failed stages.

Emitters:

- `server.failStageCategoryB` (trace path, B)
- `server.advanceStage` (approvals reject, D)
- `sla.handleStage` (SLA elapse, D)
- `dispatchwatchdog.handleStage` (C)
- the trace handler's `agent_failed` branch (A — the trace-bundle category-A signal)

Frontend mirrors the descriptions in `frontend/src/api/types.ts` (`FAILURE_DESCRIPTIONS`, `describeFailure`); rendered by `<FailureBanner>` (`frontend/src/components/failure-banner.tsx`) above the stage detail and as a category badge next to failed stages on the run-detail list.

## Infrastructure park (#4356, #4426, #4816)

`infrapark.go`'s `ClassifyInfraFailurePark(stages, failed, history)` is the ONE predicate `orchestrator.Advance` and the `stalesweep` settled walk consult before a failed stage completes the run. A FAILED `acceptance` or `implement` stage with `failure_category` C returns `InfraParkRetryable` (the run parks: it stays running, the stage stays failed and re-openable `failed → pending` through `RetryStage`) or `InfraParkBudgetExhausted`; everything else is `InfraParkNotApplicable` (today's `completeRun`).

- **Allow-list: acceptance + implement.** Plan, review and deploy stages keep today's path. Decomposition fan-in (`maybeAdvanceDecomposedParent`, the `childcompletion` sweeper) waits on every NON-terminal child, so a parked child keeps its parent `awaiting_children` and the parent settles when the retried child succeeds (#4426).
- **Implement-only exclusions** (`NotApplicable`), both derived by `ReadInfraParkHistory` from the run's own audit entries so `Advance` and the stalesweep decide from the same facts:
  - **Decomposed parent** (`DecomposedParent`): a `plan_decomposed` row on the run (mirrors `orchestrator.emitPlanDecomposed`). The parent's category-C implement failure is the fan-in verdict "one or more decomposed child runs failed", not an infrastructure fault. `emitPlanDecomposed` is best-effort, so a lost row lets that failure park; the harm is bounded by the retry (#1891 restores `awaiting_children`) and the budget.
  - **Re-opened pass** (`ReopenedPass`, the R4 per-producer decision): a `stage_fixup_triggered`, `stage_conflict_resolution_triggered` or `stage_merge_candidate_verify_triggered` row scoped to the failed implement stage (`InfraParkReopenedPassCategories`, bound to the server constants by a mirror test in `backend/internal/server`), OR — approval condition C1 — a `pull_request_opened`, `fixup_pushed` or `child_pushed` row scoped to it (`StagePushed`: the stage already produced a head). The carve-out was added because a failed `stage_fixup_triggered` append used to be only logged after the stage was re-opened; since #4815 the fix-up path appends first and refuses on a failed append, so it no longer produces a re-opened pass without a trigger row. `StagePushed` stays for chains written before that change. Every pass producer whose recovery falls through to `Advance` (`server.failPullRequestStage`, `server.advanceAfterFailure`, `server.refuseMergeCandidatePassToIncapableRunner`) and a reap of a pass stage therefore keep today's fail-the-run path, so no run parks with a half-restored review stage or a consumed pass trigger a retry would replay as a plain implement. The ONE re-opened pass that parks is the #4816 operator-reaped live merge-candidate verify-only pass below; `ReopenedPass` and `StagePushed` keep their meaning and the override is a separate field.
- **Audit read error** (`InfraParkHistoryOnReadError`, C1): for an implement failure the read error counts as a re-opened pass, so the run FAILS as before #4426 — a failed read never produces a new park. For an acceptance failure it answers `ok=false` and the caller surfaces the error with no transition (#4356).
- **#4816 operator-reaped live merge-candidate verify-only pass** (`ReapedLiveMergeCandidatePass`, overrides `ReopenedPass` in the implement guard; `DecomposedParent` keeps precedence). It holds when, for the failed stage: its NEWEST `stage_merge_candidate_verify_triggered` row is populated exactly as the server's `populated()` requires (branch, base_ref, expected_head_sha, a valid cause, verify_command, and the ADR-150 D3 train rule, #5647: a `train_candidate` cause needs a `candidate_id` and a full lowercase hex object-id `diff_base_sha`, and any other cause must carry neither); no same-stage `merge_candidate_verified` row is at or after it (live — the server's `liveMergeCandidateTrigger` consumption rule); no same-stage `stage_fixup_triggered` / `stage_conflict_resolution_triggered` row is after it (newest pass); and a same-stage `dispatch_reaper_failed` row is an OPERATOR reap (no `reported_by`), with reason `runner_lost` (`InfraParkRunnerLostReason`, approval condition C2), stamped with the stage's CURRENT failure episode. **Episode binding:** the operator arm of the reap-failure handler stamps `failed_at` + `retry_ordinal` from the row its own failing CAS returned (`InfraParkEpisode`: `ended_at`, `self_retry_count`). `RetryStageState` clears `ended_at` and bumps `self_retry_count` on every `failed → pending` re-open, so an earlier episode's reap never matches a later failure; an unstamped row (written before the stamp, decoding as `("", 0)`) never matches; the match takes no sequence floor. **Why a retry replays correctly:** the trigger is still live, so the prompt resolves it first and exclusively (ADR-090 D3) and the retried runner replays the same verify-only pass on the same expected head; a verify-only pass never re-opened the review stage through a recovery, so nothing is half-restored, and the retry keeps the reviewed tree's concerns (`server.retryReplaysLiveMergeCandidatePass`, receipt key `replay_kept_reviewed_tree`). The category-C check, the post-merge carve-out and the lifetime budget are shared, so such a pass parks at most `InfraFailureParkRetryBudget` times; the park row carries `reopened_pass: merge_candidate_verify`. The server's category, cause and trigger-key mirrors are bound by `TestInfraParkReopenedPassCategoriesMatchServer` in `backend/internal/server`.
- **Per-producer decision for a category-C failure of a LIVE merge-candidate verify-only pass (#4816).** The classifier reads only `dispatch_reaper_failed` (never `dispatch_watchdog_elapsed`), so every producer below that writes no stamped operator runner-loss reap row fails the run.

  | Producer | Decision | Pinned by |
  |---|---|---|
  | Manual `fishhawk_reap_stage` / reap-failure endpoint under an operator token or session, reason `runner_lost` (conditional `expected_state=dispatched` or unconditional) | **PARK** | `TestReadInfraParkHistory_ReapedLiveMergeCandidatePass` (Retryable rows, incl. the conditional row); `orchestrator` `TestAdvance_ImplementInfraFailure_ReapedLiveMergeCandidatePassParks` |
  | `mcpserver/run_stage.go` `reapDetachedRunner` non-zero exit (operator arm; reason parsed from the `runner_failed` line or synthesized `runner exited N …`) | **FAIL** unless the parsed reason is exactly `runner_lost` | run table: "detached reaper non-zero-exit reason (C2)" |
  | `mcpserver/run_stage.go` `reapZeroExitStrand` (reason `runner exited 0 without settling the stage …`) | **FAIL** | run table: "zero-exit strand reaper reason (C2)" |
  | `mcpserver/concurrency_slot.go` `releaseSlotAfterSpawnFailure` compensation (conditional `expected_state=dispatched`, reason `<source>: spawn failed after admission: …`) | **FAIL** | run table: "concurrency-slot spawn-failure compensation (C2)" |
  | Run-bound runner self-report (#3598; row carries `reported_by: runner`) | **FAIL** (N1) | run table "reported_by runner"; `orchestrator` `TestAdvance_ImplementInfraFailure_RunnerReportedReapFailsRun` |
  | Dispatch watchdog (`dispatch_watchdog_elapsed`) | **FAIL** (N1; an absence — the row is never read) | run table "dispatch_watchdog_elapsed carrying a current-episode stamp" |
  | `server.failPullRequestStage` merge-candidate record-failed (trigger live, no operator reap row) and restore-failed (trigger consumed) fallbacks; the fix-up and conflict-resolution fallbacks | **FAIL** | run table "trigger only, no reap" and "trigger consumed"; server producer pins (#4816 slices 2–3) |
  | `server.refuseMergeCandidatePassToIncapableRunner` restore-failed (trigger consumed); the `merge_candidate_supersede.go` restore-failed arm; trace `failStageCategoryC` | **FAIL** (no operator reap row) | run table "trigger only, no reap"; server producer pins (#4816 slices 2–3) |
  | Reap of a fix-up or conflict-resolution pass; a reap after the trigger was consumed or superseded by a newer pass | **FAIL** | run table "newer stage_fixup_triggered", "newer stage_conflict_resolution_triggered", "consumed" |
  | A decomposed parent | **FAIL** | run table "plan_decomposed" |
  | A failure whose only operator reap row is from an earlier episode, has a different retry ordinal, or is unstamped | **FAIL** | run table "EARLIER episode", "different retry_ordinal", "LEGACY unstamped"; `orchestrator` `TestAdvance_ImplementInfraFailure_StaleRunnerLossEpisodeFailsRun` |
  | Webhook `runner_action_failed` path | **FAIL** (writes no reap row; narrowed claim with no producer-level test) | — |

  **Line-entry consequence:** a parked operator-reaped verify pass keeps its merge-candidate line entry live (phase `verifying`), because the live trigger holds it and a parked run is not terminal; every successor on that base waits until the operator retries or cancels. Parking therefore widens an operator's ability to hold a base's queue, bounded by the 3-park budget: the next category-C failure past it fails the run and the entry drops `run_terminal`. Only an operator's own runner-loss reap creates this hold — never the dispatch watchdog, a runner self-report, or a non-`runner_lost` reaper report.
- **Post-merge carve-out** (`NotApplicable`, both types): a `pr_merged` row on the run, or a `review` stage that reads `succeeded` (only `resolveReviewStageOnMerge` resolves it there) — the merge overtook the failed stage. A post-deploy acceptance (a `deploy` stage sequenced before it) is never carved out. Every other category-C acceptance, first-execution non-decomposed-parent implement, or #4816 operator-reaped live verify-pass implement, failure parks, whether or not another stage is open.
- **Budget** `InfraFailureParkRetryBudget` = 3 counts ONLY this stage's `stage_infra_parked` audit rows (one per parked failure episode, keyed by `failed_at` + `retry_ordinal`), never `self_retry_count` (which also counts category-A and operator B-override retries). `ReadInfraParkHistory` counts rows for EARLIER episodes since the stage's last `acceptance_outcome_recorded`, so the 4th consecutive category-C acceptance failure fails the run, with a `stage_infra_park_budget_exhausted` row. That reset row is never scoped to an implement stage, so an implement stage's budget counts every park row over its LIFETIME (stricter; fails toward today's path). A malformed park row counts (tightens, never loosens).

## Retry semantics

`retry.go`'s `RetryStage(ctx, repo, stageID, opts)` is the per-category decision tree. `transition.go` keeps a separate `stageRetryTransitions` table (`failed → awaiting_approval` for D-timeout, `failed → pending` for A/C) so the regular state machine invariant "terminal states are terminal under normal transitions" stays true.

- The repo-side `RetryStage(stageID, to)` clears `failure_category`, `failure_reason`, and `ended_at`; the `updated_at` trigger fires implicitly so the SLA ticker measures from the new value on its next pass.
- `POST /v0/stages/{id}/retry` (`backend/internal/server/retry.go`) maps the helper's outcomes: 200 + updated Stage on success, 422 `retry_not_applicable` for B and D-rejected.
- For A/C the handler hands off to `Orchestrator.Advance` after the state move so the orchestrator transitions pending → dispatched and fires workflow_dispatch (E8.6 #173); orchestrator failures are logged but don't fail the request — the audit row records the retry intent and an operator can re-fire Advance.
- An A/C/D-timeout retry on a failed run also reopens the run `failed → running` (via the same `RetryRun` primitive #698's `RedriveChild` uses) before the orchestrator handoff, because `Advance` no-ops on a terminal run — re-opening only the stage stranded the run with the re-run's work landed and the next gate never opening (#798). The reopen is best-effort (logged, not fatal) and gated on `State == failed` so it is inert when no run row is resolvable.

**Audited category-B override (#698)**: the optional request body `{override: true, reason: "..."}` sets `RetryOptions.OverrideB`, which admits a genuine category-B failure onto the A/C `failed → pending` path (`RetryDecision.Overridden = true`).

- The override re-runs the stage so the policy gate re-evaluates the new diff — it does NOT accept the B-violating diff or bypass the gate.
- `reason` is mandatory (`400 validation_failed` otherwise) and the success writes a distinct `stage_override_retried` audit entry (user actor + reason + prior category B), kept separable from the ordinary `stage_retried` receipt and from #692's automatic empty-diff → C reclassification.
- The default (no body / `override:false`) leaves B non-retryable.

Frontend's `<FailureBanner>` renders a Retry button on failed-A, failed-C, and failed-D-timeout stages with optimistic update + rollback (mirrors `<ApprovalPanel>`); the optimistic state is `awaiting_approval` for D-timeout and `pending` for A/C, replaced by the canonical post-orchestrator state on the server response.

## Implement-review fix-up (#762, E22.X)

The operator verb for routing one or more *advisory* implement-review concerns (ADR-027 `approve_with_concerns`) back to the implement agent for a bounded, operator-gated fix-up pass — replacing the manual PR-branch hand-edits operators drove on 2026-06-04.

`fixup.go`'s `FixupStage(ctx, repo, stageID, opts)` re-opens the implement stage parked at the review gate via a dedicated `stageFixupTransitions` table in `transition.go` (`awaiting_approval → pending`, kept separate from `stageRetryTransitions` because a fix-up is a distinct semantic — no failure to clear, re-opened from a *healthy* gate — and consulted by `TransitionStage` in addition to `ValidStageTransition`).

It refuses with `ErrFixupNotApplicable` (non-implement stage / wrong state / no recorded concerns → 422 `fixup_not_applicable`) or `ErrFixupBudgetExhausted` (the NORMAL bounded pass count is spent → 422 `fixup_budget_exhausted`).

**`FixupApplicable` is the side-effect-free pre-flight (#4304).** `FixupStage` is split into a read-only ADMISSION (`admitFixup`: the stage type, the terminal-run guard, the implement-state switch with the review-gate classification below, the ceiling-credit clamp, the ceiling and budget bounds, and in acceptance mode the acceptance-stage type check) and its unchanged MUTATION sequence (review re-park, acceptance re-open, implement re-open LAST). `FixupApplicable(ctx, repo, stageID, opts) error` runs only the admission: it never calls `TransitionStage`, it returns nil exactly when `FixupStage` would admit the same call against the same state, and a refusal carries the same sentinel with a byte-identical message (any other error is a read failure: applicability UNKNOWN). Because both run the same `admitFixup`, the two cannot drift. A later `FixupStage` can still refuse or fail if state changes in between, a read fails in its own admission, or a write fails. Its caller is the rebase verb's conflict-resolution arm, which must spend a durable ceiling-of-one budget BEFORE the re-open (`backend/internal/server/README.md` § "Bounded conflict-resolution pass").

**`PreviewFixupStage` is the decision-returning pre-flight (#4815).** It runs the same `admitFixup` and returns the `FixupDecision` `FixupStage` would return, built by the shared `fixupAdmission.decision` from the PRE-transition rows, with no `TransitionStage` call. Its receipt fields (`PriorState`, `RemainingBudget`, `RemainingCeilingSlots`, `Forced`) equal the following `FixupStage`'s against the same state; its `Stage` / `ReparkedReview` / `ReopenedAcceptance` are valid for their ids only. A refusal carries the same sentinel and byte-identical message. Its caller is the fix-up handler (`server.triggerThenReopenFixup`), which appends `stage_fixup_triggered` from the preview BEFORE calling `FixupStage`, so a failed append refuses with no stage moved (`TestPreviewFixupStage_MatchesFixupStageAndMovesNothing`). One ordering change rode the split: the acceptance-mode acceptance-stage type check now runs in the admission, BEFORE the review re-park, so a wrong-type `AcceptanceStageID` refuses with no stage moved; it used to re-park the review to `pending` first (`TestFixupStage_AcceptanceModeWrongTypeRefusesBeforeRepark`).

**First consolidated review (#5920).** `FixupOptions.AdmitFirstFanIn` defaults to false. The caller must prove a live decomposed parent with a tracked PR, a real child and no recorded review start, and hold implement then acceptance admission. Only direct first-round fan-in verification and a bounded, nondelegated repair by a non-agent operator may supply that proof. The stage layout alone grants no authority.

`FixupApplicable`, `PreviewFixupStage` and `FixupStage` all recheck `FirstFanInStages` through `admitFixup`. They require a single ordered sequence of succeeded agent implement (the exact target), agent acceptance at `pending` or `awaiting_host_dispatch`, then pending human review. An ambiguous or changed layout refuses even if `TolerateUndispatchedAcceptance` was also set. Only implement moves to `pending`. The receipt retains `prior_state: succeeded` with no review or acceptance restoration IDs. The existing terminal, budget, refund, force and ceiling checks still apply. Acceptance-driven mode keeps its own path. The independent #4785 option still tolerates only `pending` and the #5249 category-C repair still re-parks failed acceptance. See `TestFixupStage_FirstFanInAdmission` and `TestFirstFanInLayoutRecheck`.

**The `fixup_not_applicable` refusal names the REMEDY, not only the unmet precondition (#3116).** The ordinary `findOpenReviewStage` path requires `awaiting_approval`, so in a workflow that orders acceptance BEFORE review (the shipped `feature_change` shape) a succeeded implement stage sits with its review stage still `pending` — a normal, transient window in which the generic "the review gate is not open" sentence told the operator nothing actionable. The blocker is now CLASSIFIED into four branches, each with its own test in `fixup_test.go` asserting the shipped text (the sentinel and the 422 code are unchanged on every branch). Branch (f) is decided earlier, by `admitFixup`'s implement-state switch before any review lookup (`TestFixupStage_PendingImplementRefusalIsConditional`):

| Branch | Condition | What the message says |
|---|---|---|
| (a) acceptance blocking, dispatchable | a non-terminal acceptance stage at `pending` / `awaiting_host_dispatch` | names the acceptance stage + its state, and says to **dispatch** it, let it settle, then route the fix-up — waiting consumes no budget |
| (a') acceptance blocking, in flight | the same stage at `dispatched` / `running` | says acceptance is **already in flight** and to **wait** for it to settle — "dispatch acceptance" would be advice the operator cannot act on, which is the very defect #3116 exists to stop |
| (b) gate not open, no acceptance | review present and non-terminal, no blocking acceptance stage | says the gate opens when the preceding stages settle — re-poll, and does NOT name a stage the run does not have |
| (c) review already resolved | review terminal (`succeeded`/`failed`/`cancelled`/`superseded`) | today's already-resolved wording — the gate is closed for good, so the remedy is a fresh run |
| (d) no review stage | the run declares none | says so, and points at a fresh run |
| (f) implement not yet at its gate (#5212) | the implement stage itself is `pending` / `awaiting_host_dispatch` (`pendingImplementFixupRefusal`) | ONE conditional message: if a pass is queued on this stage (a decomposed parent's fan-in or merge-candidate verify pass, an earlier fix-up, or a retry), dispatch it with `fishhawk_dispatch_stage` (stage implement), let it settle at the review gate, then route the fix-up — waiting consumes no budget; otherwise the stage has not run yet and a fix-up applies only after implement has run and its review gate is open. It does NOT claim which case holds: no stage field discriminates them (a fan-in pass reaches `pending` without ever entering `running`, and a re-open resets `ended_at`). Every other non-admitted implement state keeps the generic wording |
| (e) category-C acceptance park (#5249) | acceptance `failed` with `failure_category` C, review exactly `pending`, and `FixupOptions.AdmitInfraParkedAcceptance` set | **admits** — no refusal. Without the opt-in, or with any other category / review state, the call falls through to (b)/(c) with today's wording |

**Fix-up over a category-C acceptance park (#5249).** A change that breaks the acceptance preview parks the run with acceptance failed/C (#4356) and review still `pending`; a retry re-fails on the same head, so only a fix-up cures it. Branch (e) admits it on the OPERATOR route only (`server.handleFixupStage` sets `AdmitInfraParkedAcceptance`; the opt-in is route-keyed, so a run-bound token on its own run and a delegated `may_route_fixup` caller get it too, matching the category-C self-retry). `FixupStage` re-parks acceptance `failed → pending` with `RetryStage` (clearing the failure metadata) BEFORE re-opening implement LAST and leaves review pending; `FixupDecision.ReparkedAcceptance` reports it and `stage_fixup_triggered` records `reparked_acceptance_stage_id`, `acceptance_reparked_from: "failed_c"` and `reparked_acceptance_failure_reason`. That entry is appended before any stage moves, so a failed append aborts with acceptance still parked. If the implement re-open fails, Postgres rolls back every stage of the fix-up (only an in-memory repository undoes it by compensating writes). If the re-dispatch fails and the server's fix-up recovery restores implement, `RestoreReparkedAcceptance` puts acceptance back to failed/C with its original reason over the base `pending → failed` edge (best-effort; it refuses unless acceptance is still `pending`, atomically via the `StageCASTransitioner` compare-and-swap on the production repo, so a dispatch that lands mid-restore is left alone). The server recovery records the outcome on `stage_fixup_recovered` (`reparked_acceptance_stage_id`, `acceptance_restored`, `acceptance_restore_error`). The restored park is a FRESH #4356 park episode, not the original: the re-park's `RetryStage` bumped `self_retry_count` and the restore stamps a new `ended_at`, so `ReadInfraParkHistory` counts the original `stage_infra_parked` row as a prior park. The next Advance therefore parks again (one more park spent) or, when the original park was the last one in budget, FAILS the run terminally (`InfraParkBudgetExhausted`) — the same arithmetic as leaving acceptance pending and re-failing it on the unchanged head. When the restore does not land, the run sits at implement succeeded / acceptance pending / review pending, and the operator exit is to dispatch (or retry) the acceptance stage. The fix-up neither consumes nor resets the #4356 park budget: a post-fix-up category-C failure at the budget boundary FAILS the run (`ClassifyInfraFailurePark` → `InfraParkBudgetExhausted`).

`blockingAcceptanceStage` (a non-terminal acceptance stage, else nil) and `AcceptanceIsDispatchable` (spawn-attempt-free states) are the two predicates the split reads. The MCP surfaces mirror this rule in `mcpserver.fixupGateOpen` under a KEEP IN SYNC comment; `backend/internal/integration/mcp/fixup_test.go` is the machine check that the mirror and this endpoint still agree.

**Branches (a) and (a\') no longer spell their own sentences (E64.63 / [#3222](https://github.com/kuhlman-labs/fishhawk/issues/3222)).** Both now compose `AcceptanceBlockerAdvisory` (below), which is why the refusal text CHANGED in one visible way: it names the verb — `fishhawk_dispatch_stage, stage acceptance` — where it previously said only "Dispatch the acceptance stage", and renders the state unquoted. That is the intended consequence of single-sourcing, not drift. The split, the sentinel and the 422 code are unchanged.

## `AcceptanceBlockerAdvisory` / `AcceptanceIsDispatchable` (E64.63 / [#3222](https://github.com/kuhlman-labs/fishhawk/issues/3222))

`acceptance_advisory.go` is the SINGLE OWNER of the wording for "a non-terminal acceptance stage is blocking this." Before #3222 that wording existed as independent copies on the two surfaces that bothered to speak, while the two that did not — `fishhawk_merge_run` and `next_actions` — said nothing at all, and the operator reached for an admin bypass twice.

`AcceptanceBlockerAdvisory(shortStageID, state, reopened, tail)` renders exactly one of four shapes and appends `tail` verbatim; a TERMINAL state renders `""`, which is what keeps every composing surface byte-identical on a healthy run. The two axes:

| Axis | Values | Why it is load-bearing |
|---|---|---|
| `reopened` | a stage-scoped `acceptance_reopened` entry exists (#1682), or not | The caller selects the stage by NON-TERMINALITY (the `blockingAcceptanceStage` idiom above — never first-match-on-type, which an earlier settled acceptance row would win) and correlates the entry with THAT stage's id, never by category alone: a run can carry more than one acceptance stage in its history, and a stale entry from an earlier one would draw the stronger "a fix-up re-opened this" claim with nothing supporting it (#3222 binding condition 1). Unestablished → the GENERIC shape, still true, just less sharp. |
| `dispatchable` | `AcceptanceIsDispatchable(state)` — `pending` / `awaiting_host_dispatch` only | The in-flight shapes NEVER name a dispatch. Naming a remedy the operator cannot take sends them to redo work with false authority — the defect #3116 fixed on the fix-up refusal and #3224 on the audit-complete check (#3222 binding condition 2). |

`AcceptanceIsDispatchable` is the one exported owner of that split. It replaced `run.acceptanceIsDispatchable` (#3116) and `auditcomplete.acceptanceAwaitsRedispatch` (#3190/#3224), which were byte-identical copies the compiler could not keep in step.

The consumers, each composing the renderer with its own tail clause:

| Consumer | Surface | Tail says |
|---|---|---|
| `run/fixup.go` `findOpenReviewStage` | the `fixup_not_applicable` refusal | ", then route the fix-up — the fix-up budget is not consumed by waiting" (`fixupAcceptanceBlockerTail`, the default when `FixupOptions.AcceptanceBlockerTail` is empty) |
| `server/conflictresolution_trigger.go` `startConflictResolutionPass` (via `FixupOptions.AcceptanceBlockerTail`, #4304) | the `rebase_conflict` pre-flight refusal | ", then re-invoke fishhawk_rebase_run_branch — waiting spends no conflict-resolution budget" |
| `auditcomplete.stageNotTerminalDetail` | the `fishhawk_audit_complete` `stage_not_terminal` detail | " — this check clears on its own once acceptance settles." |
| `mcpserver/merge_run.go` `acceptanceBlockerAdvisoryFor` | the `timeout` / `checks_pending` merge checkpoints | " — the queued merge cannot fire until the acceptance stage settles and the fishhawk_audit_complete check clears." |
| `mcpserver/next_actions.go` `foldAcceptanceRedispatchAdvisory` | the merge-ritual arms of the next_actions block | the same merge tail |

Residual, stated honestly: `mcpserver/review_action_hint.go` keeps its OWN `acceptanceIsDispatchable` copy under a KEEP IN SYNC comment. It is a string-typed predicate over the MCP wire `Stage.State` on a different surface (the review-action hint), was not in #3222's scope, and is not covered by this single-sourcing.

**#860 bounded operator override**: the request's `force_additional_pass: bool` (threaded into `FixupOptions.ForceAdditionalPass`, with `HardCeiling: defaultFixupCeiling == 3` supplied by the handler) grants ONE pass beyond the normal budget — audited via a `forced` flag on the `stage_fixup_triggered` entry. At the ceiling `FixupStage` returns the DISTINCT `ErrFixupCeilingReached` → 422 `fixup_ceiling_reached` (the handler arm is ordered before `fixup_budget_exhausted` so it is not masked).

**#3335 ceiling refund credit**: a delivered-nothing fix-up pass is credited against the HARD CEILING too, not just the normal budget. The handler passes `FixupOptions.CeilingRefundedPasses` (bounded by `server.maxCeilingRefundCredits == 3`); `FixupStage` clamps it into `[0, PriorPassCount]` and compares `PriorPassCount - credit >= HardCeiling`, so the **absolute** cap is `HardCeiling + maxCeilingRefundCredits == 6` triggered passes. The two clamp bounds are SEPARATE controls: the LOWER bound (a negative value → 0) stops a caller manufacturing a refusal by driving the effective count UP; the UPPER bound (a value above `PriorPassCount` → `PriorPassCount`) cannot change the admit/refuse verdict but bounds the reported `FixupDecision.RemainingCeilingSlots` (`HardCeiling - (PriorPassCount - credit + 1)`, floored at 0). Every admission reports `RemainingCeilingSlots`; the handler surfaces it on both 422s and the audit receipt.

The MCP `review_action_hint` (`backend/cmd/fishhawk-mcp/review_action_hint.go`) no longer suppresses on a spent budget when concerns remain: it surfaces the exhaustion plus `OverrideAvailable` and counts only the LATEST review round's concerns (scoped by the most-recent `stage_fixup_triggered` audit sequence).

### Handler + concern delivery

`POST /v0/stages/{stage_id}/fixup` (`backend/internal/server/fixup.go`):

- Resolves the addressable concern set from the stage's `implement_reviewed` audit entries and validates the request's `concerns` indices against it.
- **Bounds the pass by counting prior `stage_fixup_triggered` audit entries** (default 1 — no dedicated column), pre-flights it with `PreviewFixupStage`, appends the trigger, then re-opens and hands off to `Orchestrator.Advance` exactly like retry (pending → dispatched → workflow_dispatch).
- Writes the `stage_fixup_triggered` audit entry BEFORE the re-open (#4815): a failed append refuses the fix-up (500) with no stage moved and no pass spent, and a re-open that fails after the append is settled by a `stage_fixup_recovered` void row (`backend/internal/server/docs/dispatch.md` § "Fix-up trigger ordering"). The entry carries the selected concern objects, which `server/prompt.go::resolveFixupConcerns` reads back to deliver the concerns to the agent as binding instructions (the #558 condition-delivery framing, rendered under `### Fix-up concerns` by `prompt.go`) and to fold any concern-named file into the effective `scope.files`.

**#1214**: on the non-empty narrowed path, `narrowFixupScope` ALSO auto-folds each narrowed source file's coupled `*_test.go` stem-sibling (`coupledTestSiblings` → `foldScopePaths`, source `fixup-coupled-test-sibling`, mirroring the #1083 decomposed-child fold) so a fix-up's fix+test pass lands the sibling test in the SAME commit instead of having it stripped as scope_drift.
This removes the dependency on the timing-fragile mid-stage scope amendment (#1189) for the overwhelmingly common case (a concern naming only `main.go` now also scopes `main_test.go` as `operation=modify`). The empty-narrow fail-safe is untouched.

The runner commits the fix-up onto the SAME PR branch via the rebase-from-remote shared-branch path and UPDATES the existing PR (distinct from `/retry`'s fresh diff); it stamps `push_fixup` in the trace manifest so the backend forward-gates the fix-up stage's terminal transition (#794; see `docs/ARCHITECTURE.md` §4.2.1) and reports push success via a `/pull-request` `{outcome:"fixup_pushed"}` report (or `{outcome:"failed"}` on a push/compile-gate failure).

**Auth**: `write:stages` OR `write:fixups`; a run-bound MCP token may fix up only its own run's stages (`403 cross_run_fixup`). MCP verb: `fishhawk_fixup_stage`.

### Failure recovery (#788)

A fix-up re-dispatch that FAILS must NOT destroy the intact original work (the PR is open and mergeable) — a fix-up is a best-effort optional pass on top of an already-succeeded implement + open PR.

- `run.RestoreFixupStage` (in `fixup.go`) restores the run to its pre-fix-up review gate via a dedicated `stageFixupRecoveryTransitions` table in `transition.go` — implement `failed → succeeded` (push_and_open_pr) / `failed → awaiting_approval` (commit-yourself) + review `pending → awaiting_approval` (re-park restore).
- That table is kept SEPARATE from `stageRetryTransitions`/`stageFixupTransitions` because admitting `failed → succeeded` must never leak into the ordinary path, where it would fake success; it is reachable only through `ValidStageFixupRecoveryTransition` (consulted by `TransitionStage`) and guarded by `RestoreFixupStage`.
- The server detector `server/fixup.go::maybeRecoverFixupFailure` keys off the durable `stage_fixup_triggered` audit entry (its `prior_state` + `reparked_review_stage_id`): since a fix-up re-opens from a HEALTHY gate, {entry present + implement stage failed} uniquely identifies a re-dispatch failure.
- It restores the gate, writes a `stage_fixup_recovered` audit entry (system actor; restored states + source failure category/reason; since #3395 additionally `delivered_nothing` / `reopened_concern_ids` / `concern_reopen_error`, and on a delivered-nothing pass — no `fixup_pushed` after the trigger — it re-opens the trigger's routed concerns `addressed_pending → reopened` so the round the fix-up opened is closed rather than left pending forever; long-form in `server/README.md` "Fix-up delivered-nothing round closure"), and returns true so the two implement-failure chokepoints — `trace.go::advanceAfterFailure` (cat-A agent-fail, cat-B implement-review reject, failStageCategoryB/C) and `pullrequest.go::failPullRequestStage` (the #742 PR-open / #794 fix-up push failure) — SKIP the run-failing `Orchestrator.Advance`, leaving the run `running` at its gate.

**#794 closed the gap that made this recovery unreachable for fix-ups**: before #794 a fix-up stamped no forward-gate flag, terminalized at trace upload, and so never reached `failPullRequestStage` in a `failed` state — `maybeRecoverFixupFailure` could not fire. The `push_fixup` gate (above) defers the terminal transition so a fix-up push/compile-gate failure genuinely lands the stage `failed` and triggers recovery.

With `defaultMaxFixupPasses == 1` a failed fix-up still consumes the budget, so the post-recovery operator path is "merge the original PR," not "re-fire the fix-up."

Cross-component coverage: `backend/internal/integration/mcp/fixup_test.go` drives concern → MCP-triggered fix-up → re-open → binding-instruction prompt render → bound-exhausted refusal end-to-end, plus the #794 forward-gate seam end-to-end:
a `push_fixup` trace upload leaves the fix-up stage `running` (terminal transition deferred), then the `/pull-request` `{outcome:"fixup_pushed"}` success report drives it terminal + writes a `fixup_pushed` audit entry, AND the `{outcome:"failed"}` re-dispatch-failure report restores the run to its review gate with a `stage_fixup_recovered` audit entry.

### Near-deterministic apply (#1165)

When a reviewer emits a `suggested_patch` (a unified diff) on EVERY routed concern, the fix-up can collapse to a `git apply` with no agent invocation.

- `server/fixup.go::resolveConcernsByID` carries the stored `suggested_patch` onto the routed concern set and `writeFixupAudit` records an `apply_eligible` boolean on the `stage_fixup_triggered` entry (true iff ≥1 concern and every routed concern carries a patch).
- `server/prompt.go::resolveFixupApplyPatches` reads that same entry back and, under the SAME all-or-nothing gate, serves the patches as `fixup_apply_patches[]` on the implement prompt-response (omitted when any concern lacks a patch → the runner takes the unchanged agent path).
- The runner (`runner/cmd/fishhawk-runner/main.go::attemptDeterministicFixup`, after the #967 fix-up base checkout and BEFORE the agent loop) `git apply --3way`s each patch onto the PR branch and runs the existing committed-tree verify gate (`runVerifyGateCommitted`); on a clean apply that passes the gate it skips the agent invocation entirely and the applied working tree flows into the unchanged `fixup_pushed` push path.
- On ANY failure — a patch does not apply, the verify gate fails, or the gate produced no verifiable tree — it `git reset --hard <tip> && git clean -fd`s the worktree (fail-safe: never a half-applied tree) and falls through to the agent.
- **Provenance** is two-part: the server records the `apply_eligible` boolean on the `stage_fixup_triggered` trigger audit, and the runner emits a `fixup_apply_path` trace-bundle event carrying the runtime discriminator `apply_path` (`applied` | `agent` | `apply_failed_fellback`) for every fix-up dispatch.
- The runtime `apply_path` is deliberately NOT sent on the `fixup_pushed` report — the `/pull-request` handler decodes with `DisallowUnknownFields`, so an unknown body field would 400 and break the report; persisting it onto the `fixup_pushed` audit entry (`succeedFixupPushStage`, `pullrequest.go`) is a follow-up.
- Requires a configured verify gate (`cfg.verifyCmd`) and the push path (`!cfg.noPR`); without a gate the runner conservatively re-derives with the agent.

### Operator-authored ad-hoc concern (#1311)

The request's optional free-text `operator_concern` resolves the ADR-031/ADR-035 tension for a REQUIRED external-check failure that has no Fishhawk review concern (a CodeQL/SAST alert on a clean approve-with-zero-concerns diff) — previously the operator's only route was a hand-commit on the run branch, which trips ADR-035 `foreign_commit_on_branch`.

- `server/fixup.go` converts the free text into a synthetic `[high/operator]` `planreview.Concern` folded into the same `selected` slice the existing machinery carries (capped at `maxOperatorConcernBytes == 4000` to match the renderer's per-section cap — a whitespace-only or over-length value fails LOUD with 400 rather than silently truncating a binding instruction).
- It therefore rides the unchanged budget/applicability/audit/prompt-render path and is delivered to the implement agent as a binding `### Fix-up concerns` instruction ON the run branch — a sole-writer commit through the runner, not a foreign hand-commit.
- It needs NO recorded `approve_with_concerns` verdict: `operator_concern` ALONE is admitted on a zero-concern gate-open stage (the `fixup_not_applicable` precondition is enforced only on the deprecated positional path), and at least one of `concern_ids`/`concerns`/`operator_concern` is required.
- The raw text is recorded on the `stage_fixup_triggered` entry as `operator_concern`. Option 2 (the ADR-035 vouch path) is out of scope.

### Ceiling-reached vouch surfacing (#1097)

Display-only, no gate/ceiling change: once the hard ceiling is reached, the `422 fixup_ceiling_reached` `details` map carries a `remediation` pointer and the MCP `review_action_hint` hard-ceiling arm advertises a `commit_and_vouch` action + Message.
Both name the already-shipped #1068/#1044 operator-vouched patch path (commit the late-CI/SAST fix on the run branch, then `fishhawk_vouch_commit` with the operator/operator-agent token, NOT a run-bound `fhm_` token which is rejected `run_token_forbidden`) as the sanctioned in-loop remedy, migrating operator folklore (#996 Theme 3 / ADR-040) into a server-suggested next action. It builds NO separate CI/SAST fix-up budget.

## Plan-gate revise verdict (#1099, E22.X)

The third plan-gate verdict alongside approve/reject — re-plan IN PLACE against a binding operator design constraint, instead of approving as-is or rejecting to a fresh-run replan. The plan-stage analogue of the implement-review fix-up (#762): a bounded, operator-gated re-open of a HEALTHY gate.

`revise.go`'s `RevisePlanStage(ctx, repo, stageID, opts)` re-opens the plan stage parked at `awaiting_approval` via a dedicated `stageReviseTransitions` table in `transition.go` (`awaiting_approval → pending`, kept SEPARATE from `stageFixupTransitions`/`stageRetryTransitions` because a revise re-opens a PLAN stage — no failure to clear, no review/implement stage touched — and consulted by `TransitionStage` in addition to `ValidStageTransition`). A plan stage that has `succeeded` is never reopened: the repository refuses that with `ErrPlanStageSettled` under the row lock, so a later stage may rely on it. Every write that can start a stage (out of `pending`, `awaiting_host_dispatch` or `awaiting_deploy_approval`, and a retry into `awaiting_children`) goes through `refuseOutOfOrder` in its own transaction and returns `PlanNotSucceededError` while a plan stage ahead has not succeeded; `TestPlanHold_NoOtherStageWriter` fails for a new writer without it. A stage that is held cannot be failed from `awaiting_host_dispatch` either; cancel the run. On postgres the `plan_revised` entry and the re-opening are one transaction (`PlanReviser`): a revision whose stage has left the gate, or is there with a later plan, returns `ErrReviseNotApplicable` and records nothing.

Refusals:

- `ErrReviseNotApplicable` (non-plan stage / not `awaiting_approval` → 409 `revise_not_applicable`)
- `ErrReviseBudgetExhausted` (NORMAL pass count spent → 409 `revise_budget_exhausted`)
- `ErrReviseCeilingReached` (hard ceiling of 3 → 409 `revise_ceiling_reached`, ordered before budget so it is not masked)

The bound is enforced by **counting prior `plan_revised` audit entries** for the stage (default 1 — no dedicated column, exactly as fix-up counts `stage_fixup_triggered`); `force_additional_pass: true` grants ONE pass beyond the budget (audited via a `forced` flag), hard-capped at 3.

`POST /v0/stages/{stage_id}/revise` (`backend/internal/server/revise.go::handleRevisePlan`; `write:approvals` scope — the #558 gate-answer family; a run-bound MCP token may revise only its own run's stages → 403 `cross_run_revise`) writes a `plan_revised` audit entry whose `conditions` field carries the rendered operator constraint and re-opens the stage, both in one transaction (`PlanReviser`), then hands off to `Orchestrator.Advance` (pending → dispatched → workflow_dispatch).

On the re-dispatch, `server/prompt.go::loadRevisionConstraint` reads the newest `plan_revised` entry's `conditions` into `prompt.Trigger.RevisionConstraint` and `loadRevisionBasePlan` serializes the prior plan into `RevisionBasePlan`; `buildPlan` renders a DEDICATED `### Revision constraint (binding ...)` section (NOT under the Clarification-answers heading — a dedicated field, the constraint added to the #558 `trustedMarkers` anti-injection list) carrying the base plan + the binding constraint. First-pass plan dispatch leaves both Trigger fields nil so normal plans are byte-unchanged.

MCP verb `fishhawk_revise_plan` (`backend/cmd/fishhawk-mcp/revise.go`, resolves the plan stage from a run id like approve/reject; the `next_actions` `plan_gate_parked` arm offers it between approve and reject); CLI `fishhawk plan revise <run-id> --constraint …`.

Cross-component done-means seam: `backend/internal/integration/mcp/revise_test.go` drives plan → revise-with-constraint → re-dispatched plan prompt carries the binding constraint AND the prior plan as base → re-enters the review→approve gate → approve succeeds.

## Caller-owned run transactions (#6453)

The [dormant receipt lock protocol](docs/receipt-locks.md) would supply the
transaction to a keyed writer. Adoption requires a Captain-ratified encoding
ADR and the activation checks in #6467. No writer uses it today.

The caller begins a transaction, sets tenant scope with `postgres.SetTenant`
before the first operation, and owns commit and rollback. This applies to
`CreateRunTx`, `GetRunTx`, `GetRunByIdempotencyKeyTx`, `ListRunsTx`,
`CreateStageTx`, `GetStageTx`, `ListStagesForRunTx`, `SumWorkflowCostInRangeTx`,
`LockRecoveryTx` and `RedriveChildTx`. They keep the supplied settings and
share the pool mappings. An empty tenant leaves the GUC unchanged. Under RLS,
NULL-account rows remain visible even to a named tenant. Recovery compares
account identity exactly, including the accountless case.

For API, scheduled, alert and campaign starts and fresh flat recoveries,
`server.mintRun` opens the run repository's pool transaction through
`BeginRunCreation`. It sets the tenant, inserts the run and its ordered
stages, then writes any selected recovery approvals on the same transaction.
A failure before commit rolls back the rows and frees the idempotency key.
A commit error leaves the outcome unknown. The server logs the candidate ID
and returns it to callers in `RunStartIncompleteError`. See the
[endpoint guide](../server/docs/endpoints.md) for cleanup and replay.

For the recovery locking helpers, supply the authorized target, its first implement ID and the
ordered lineage captured with `RecoveryIdentityOf`. Use READ COMMITTED.
Call `LockRecoveryTx` or the self-locking `RedriveChildTx` before any run
lock or chained audit append. Both lock all discovered stages in UUID order
with `FOR NO KEY UPDATE` (compatible with audit FK key share), then runs in
UUID order with `FOR UPDATE`. They re-read sequence-ordered stages and check
membership, ownership, lineage and selection. On `ErrRecoveryDrift`, roll
back and re-evaluate in a fresh request. A local plan retains its ID and
state even before success. The caller resolves approval on this transaction
using the verified plan identities in `LockedRecovery.Lineage`.

`RedriveChildTx` requires a failed decomposition child whose **first**
implement stage failed in category B. It resets that stage and reopens the
run together. Roll back on any error, including a failed second write.
Advance only after commit. General `RedriveChild` still selects the first
**failed** implement stage across categories and uses the pool retry calls.
The live handlers continue to use their existing paths.

## Category-B recovery (plan reuse, no replan) (#978, E22.X)

The operator recovery verb for a run whose implement stage failed category-B after its plan was approved — the gap between stage retry (refuses B) and a fresh run (replans).

`POST /v0/runs/{run_id}/recover` (`backend/internal/server/recover.go::handleRecoverRun`; MCP verb `fishhawk_resume_run`) mints a NEW plan-stage-less child run mirroring `handleCIFailureRetry`'s inheritance (repo / workflow / spec / snapshots / runner_kind / issue_context; stages via `webhook.CreateStagesFromSpec` over the now-exported `webhook.FilterOutPlanStages`).

- **`retry_attempt` is carried UNCHANGED** — operator recovery never consumes the `on_ci_failure` cap; `parent_run_id` is the provenance thread.
- Eligibility gate: parent plan stage `succeeded` AND implement stage `failed` category-B, else `409 recovery_not_eligible` with `{plan_state, implement_state, failure_category}`; a parent without a cached spec is `422 recovery_unsupported`; an ELIGIBLE decomposed parent (its parent-walked approved plan carries `decomposition.sub_plans`, or it has decomposition children) is `422 resume_unsupported_decomposed` with `{run_id, sub_plan_count, decomposed_child_count, failed_child_run_ids?, gate_runtime_minutes?, next_actions}` and nothing is minted — a flat child cannot re-fan-out, so restart instead (E72.62 / #4081; a children-lookup error fails closed with 500).
- Before the transaction the server reads approved paths on the parent implement stage. A failed read logs a warning and omits inheritance. Operator `add_scope_files` take precedence on overlap. The child must have an implement stage if either set is nonempty. Each nonempty set becomes a separate approved amendment on its first implement stage, preserving operations. Failure to create or approve either row rolls back the entire child.
- After an unconfirmed save, look up the logged child ID and inspect its approved paths. Cancel the child if those paths are unwanted. A successful replay returns the stored state without repeating approvals, provenance or budget binding.
- Provenance audit: `plan_reused_from` on the child (`{parent_run_id, parent_failure_category, added_paths, source:"operator_recovery", reason}`; internal kind, not an issue-comment surface).
- Approval carryover: `prompt.go::resolveApprovalConditions` / `resolveApprovalAddScopeFiles` gain a single-level `ParentRunID` fallback (when the run's own lookup is empty and `DecomposedFrom` is nil) so the parent's binding conditions + #824 folded paths reach the recovery (and CI-retry) implement stage; the plan itself resolves via `loadApprovedPlanForRun`'s existing parent walk.
- `Idempotency-Key` shares the `(repo, key)` keyspace with `POST /v0/runs` (ADR-164 D1). Among keyed rows, a start has no `ParentRunID` and a recovery records its immediate parent. A start replays only a start, and a flat recovery replays only a recovery of the same parent (200). Other hits return 409 `idempotency_key_conflict`. This depends on retained lineage because deleting the parent would clear the reference. Both operations require `write:runs`.

### Decomposition-child in-place recovery (#1081)

An in-place decomposition child re-drive neither checks nor stores `Idempotency-Key`.

When the recover target is itself a failed decomposition CHILD (`DecomposedFrom != nil`), `handleRecoverRun` branches BEFORE the new-child eligibility gate to `handleRecoverDecompositionChild`, which recovers the child IN PLACE rather than minting a new run — the SAME run id, re-opened via `run.RedriveChild` on the shared parent branch (`failed` implement → `pending`, `failed` run → `running`).

An in-place re-drive is deliberate: a second `DecomposedFrom` row would double-count in `childcompletion.resolveParent`'s consolidation counters, forcing supersession logic into them.

**Auth (stricter than the new-child path)**: because this branch re-opens a terminal run via the SAME `run.RedriveChild` action `POST /v0/runs/{run_id}/redrive` performs — an operator-only recovery — `handleRecoverDecompositionChild` ADDITIONALLY rejects agent (MCP subject-bound, `mcp:run:<uuid>`) tokens with `403 agent_token_forbidden`, keeping both paths to `RedriveChild` authz-consistent.
The enclosing `write:runs` gate alone is insufficient: it permits a non-agent caller but does not enforce the agent-token rejection redrive requires; runner-side `fhm_` tokens lack `write:runs` and can't clear it in practice, but the posture is enforced by construction, not by accident.

Eligibility: the child's OWN implement stage `failed` category-B AND its plan resolves via the `loadApprovedPlanForRun` parent walk, else `409 recovery_not_eligible` with `{implement_state, failure_category, plan_resolved}`.

Operator `add_scope_files` fold as a pre-approved amendment on the EXISTING implement stage (shared `createApprovedScopeAmendment` helper, created BEFORE the `Orchestrator.Advance` handoff so the prompt's `mergeApprovedScopeAmendments` fold — keyed by run + stage id — sees it on the re-opened stage, whose id `RetryStage` preserves in place).
The `plan_reused_from` entry carries `source:"decomposition_child_recovery"`; the parked parent then reconciles on the re-driven child's next terminal transition through the unchanged `maybeAdvanceDecomposedParent` path (park-on-recoverable — see `backend/internal/orchestrator/README.md`).

Discoverability: `next_actions` (`fishhawk-mcp/next_actions.go`) points a failed decomposition child (`decomposed_from != nil`) with a category-B implement failure at `fishhawk_resume_run` against that CHILD's own id (in-place, `consumes:none` — no new run), superseding the older "point resume at the parent" guidance, which would replan from scratch.

## Run-from-run child params (E67.17 / #2589)

`childparams.go` holds `run.ChildParamsFrom(parent *Run) CreateRunParams` — the ONLY sanctioned construction point for a run minted FROM another run.

**Why.** Five successive mint sites hand-copied a subset of the parent's fields into `CreateRunParams`. Each new struct field had to be remembered at every site, and `working_dir` was dropped three times that way (#2482 / #2547 / #2483). The helper inverts the default: inheritance is automatic, and a call site states only what makes it distinct — so every divergence is a visible, reviewable line rather than a silent omission.

### The three run-from-run mint sites

| Site | What it sets after the call |
|---|---|
| `orchestrator.(*Orchestrator).fanoutIfDecomposed` | `DecomposedFrom`, `SliceIndex`, and a NARROWED per-slice `IssueContext` that overrides the inherited one |
| `webhook.(*Dispatcher).handleCIFailureRetry` | `RetryAttempt = parent+1`, plus the kept `TriggerRef` / `InstallationID` normalization (below) |
| `server.(*Server).handleRecoverRun` | `RetryAttempt` carried UNCHANGED (recovery never consumes the `on_ci_failure` cap) and the request's optional `IdempotencyKey` |

The other two non-test `CreateRunParams` literals — `server.(*Server).CreateRunForTrigger` (POST /v0/runs + the campaign driver) and `webhook.(*Dispatcher).Handle` (the fresh webhook dispatch) — build their params from the REQUEST/EVENT. They have no parent to inherit from and are allow-listed, not converted.

### The inheritance table

`childParamsInheritance` in `childparams.go` carries one row per `CreateRunParams` field: a mode and a one-sentence reason. It is the decision record, and it is enforced.

- **`inherited`** — copied verbatim from the parent row. `Repo`, `WorkflowID`, `WorkflowSHA`, `TriggerSource`, `TriggerRef`, `InstallationID`, `InstallationRef`, `RunnerKind`, `WorkflowSpec`, `WorkingDir`, `RequiredChecksSnapshot`, `MaxRetriesSnapshot`, `IssueContext`, `RequiresCharter` (verbatim INCLUDING `nil` — see the `requires_charter` section above), `DocumentBaseCommit` (verbatim INCLUDING `nil` — see the `document_base_commit` section above), `AutoDispatch` (a child of a campaign-driver run stays dispatchable — see the `auto_dispatch` section above).
- **`derived`** — computed from the parent, never copied. Today only `ParentRunID = &parent.ID`; a verbatim copy of `parent.ParentRunID` would point the child at its GRANDparent.
- **`notInherited`** — deliberately left zero for the site to set. `RetryAttempt`, `DecomposedFrom`, `SliceIndex`, `IdempotencyKey`, `UpstreamRunID`, `Drive`.

`Drive` is deliberately NOT inherited: that preserves today's behavior at all three sites (no site sets it), so a child of a driven parent stays operator-driven. Changing that is a separate product decision.

A nil parent returns the zero `CreateRunParams` rather than panicking — these call sites sit inside HTTP handlers and webhook dispatch, where a nil-deref is a 500 on the whole request.

### The three behavior decisions this consolidation made

1. **A decomposition child now carries the parent's `RequiredChecksSnapshot` and `MaxRetriesSnapshot`.** `fanoutIfDecomposed` omitted both, so every fan-out child was minted with a nil protection snapshot and `MaxRetriesSnapshot` 0 (the migration default 1 on read). A child implements against the same protected branch and the same retry cap as the run that decomposed it. Pinned by `TestFanout_ChildInheritsRequiredChecksAndMaxRetriesSnapshot` and, through Postgres, by `TestDecomposition_E2E_ChildrenInheritWorkingDir`.
2. **A CI-failure retry child now carries the parent's `IssueContext`.** `IssueContext` appeared nowhere in `webhook/dispatcher.go`; the nil was an omission of the same class, not a deliberate trigger for a fresh GitHub refetch — and `handleRecoverRun` already inherited it. Pinned by `TestHandle_CIFailureRetry_ChildInheritsIssueContext`.
3. **The retry site's `TriggerRef` / `InstallationID` nil-normalization is KEPT** (a decision, not a change). `Handle` stamps `InstallationID: &installationID` from the raw event, so a webhook run with no App installation persists a pointer-to-ZERO; a pointer-to-empty-string `trigger_ref` is the same shape. Inheriting either verbatim would hand the retry child a bogus installation id where it currently gets nil and falls back to the operator token. Pinned by `TestHandle_CIFailureRetry_ChildDropsEmptyTriggerRefAndZeroInstallationID` so the decision cannot be silently deleted later.

### The three pins

1. **Schema coverage, two-sided** (`TestChildParamsFrom_InheritanceTableCoversEveryField`). Every `CreateRunParams` field must have a table row — adding a field without deciding its inheritance FAILS naming the field — and every table row must name a real field, so a rename cannot leave the decision record dangling.
2. **Mode-vs-behavior** (`TestChildParamsFrom_TableModesMatchBehavior`, guarded by `TestChildParamsFixture_EveryFieldNonZero`). The table is binding, not decorative: `inherited` fields must deep-equal the parent, `notInherited` fields must be zero, `derived` fields get an explicit per-field assertion and an UNRECOGNISED derived field fails rather than being skipped. The shared parent fixture is guarded non-zero in every field the table names, so no equality or zero assertion can pass vacuously.
3. **USE, not just correctness** (`childparams_gate_test.go`). An AST gate walks the backend module's non-test Go sources and fails, naming `file:line`, on any hand-rolled `run.CreateRunParams` composite literal or `var` declaration outside an allow-list keyed by **(file path, ENCLOSING FUNCTION)**. Keying on the function is load-bearing: `dispatcher.go` must stay closed for `handleCIFailureRetry` while `Handle` stays open. Detection is AST-based because a line regex misses `&run.CreateRunParams{}`, an aliased import, an elided element type inside `[]run.CreateRunParams{{…}}`, and `var p run.CreateRunParams`. It fails CLOSED: a missing backend tree, an unparseable file, a walk error, zero files scanned, and zero literals found are all failures, never skips. `TestChildParamsAllowListEntriesStillMatch` fails on a dead allow-list entry.

### Limitations

- **Backend module only.** No other module imports `run.CreateRunParams`. A future runner- or CLI-side mint would not be seen; widen `collectChildParamsLiterals` if that changes.
- **Non-test sources only.** A test legitimately builds `CreateRunParams` by hand (fakes, fixtures, the detector table itself), so `_test.go` files are skipped.
- **Type identity is resolved syntactically, not by `go/types`.** The qualifier is bound per file from the import spec, so `rundb.CreateRunParams` (the sqlc row type under `run/db`) and a same-named local type in a package that does not import `run` both correctly miss. A dot-import of the run package would evade it; the repo has none.
- **The vacuity guard and the allow-list are COUPLED, and a future author must update BOTH.** `TestNoHandRolledChildRunParamsLiteral` fails when it finds ZERO literals anywhere (the blind-gate guard: a detector that silently sees nothing is indistinguishable from a passing gate), and today the only literals outside the helper are the two allow-listed request-driven mints. So if `CreateRunForTrigger` and `Handle` are ever both refactored away — folded into a shared constructor, say — the vacuity guard trips ("found 0 constructions: the detector is not seeing the real literals") at the same moment `TestChildParamsAllowListEntriesStillMatch` trips on the now-dead entries. The two messages point in OPPOSITE directions: one says the detector is broken, the other says the allow-list is stale. Neither is wrong, and fixing only one leaves the other red. The correct response to that pair is to remove the dead allow-list entries AND re-anchor the vacuity guard on whatever construction sites remain (or, if the helper is the only one left, assert on it explicitly).

## Decomposition-child cancel cascade (#4186)

Before #4186, cancelling a decomposed parent transitioned only the parent, so every minted child that had not settled stayed `pending`/`running` forever — nothing could dispatch it — and surfaced as an `undispatched_child` restart blocker. `backend/internal/childcancel` now cancels those children; the run state machine itself is unchanged.

- **Sinks.** Every post-admission run-cancel sink cascades right after its cancel transition: `POST /v0/runs/{id}/cancel` (`operator_cancel`, including the idempotent already-cancelled re-entry), the per-run and blocking per-stage budget tripwires (`run_budget_exceeded`, `stage_budget_exceeded`), and the orchestrator's `stage_cancelled` resolution (the PR-closed-without-merge path). Wiring: `backend/internal/server/README.md`.
- **Cancel, not refuse, a live runner.** A child whose implement stage is `dispatched`/`running` has its RUN cancelled exactly as `POST /v0/runs/{child}/cancel` does; the stage row and the runner are untouched, the runner finishes and its stage settles, `Advance` no-ops on the terminal run, and host-dispatch refuses any further spawn (#4035). Refusing the parent cancel would block the operator's only stop verb; the audit row's `live_stage: true` keeps the in-flight spend visible.
- **Terminal skip.** A child already `succeeded`/`failed`/`cancelled` is skipped with no transition and no row. The skip runs BEFORE `TransitionRun` because a same-state transition is a successful no-op here and would otherwise mint a spurious row.
- **Dedup key.** One `decomposition_child_cancelled` row per (child chain, `parent_run_id`), atomic under the run-row lock via `audit.DedupedChainAppender` on Postgres.
- **Failed parents are excluded from the backfill.** `fishhawkd reconcile-orphan-children` cancels non-terminal children only under a `cancelled` or `succeeded` parent: `ReviveRun` can re-admit a `failed` parent, and its children are then wanted again. The cascade itself fires only on cancel sinks, so a failed parent's children are never touched by it either.
- **Parent stage settles.** The child-completion sweeper is run-state-blind: once every child of a cancelled parent is terminal it settles the parent's `awaiting_children` implement stage `failed`-C with one `children_settled` row (its `Advance` call then no-ops on the cancelled run). Unchanged by #4186; see `backend/internal/childcompletion/README.md`.
- **PR-reopen revive.** The #4082 reopen revive re-admits only a run whose REVIEW was parked at the PR close; a decomposed parent reaches review only after its children settled, so the cascade never cancelled a child that revive would want back.

## Terminal observers (#4127)

`StageTerminalObserver` / `TerminalRunObserver` are optional post-commit hooks on the postgres repo, installed through the `StageTerminalObservable` / `TerminalRunObservable` capabilities (kept off `Repository`; nil clears). fishhawkd installs `scopeamendment.InstallLapseHooks` there; the hooks fire on EVERY terminal state, and the lapse predicate (`scopeamendment.StageStateLapses` / `RunStateLapses`) then skips `failed` — a failed stage or failed run stays recoverable on `fishhawk_retry_stage`.

- **Fired by:** `transitionStage` (`TransitionStage`, `TransitionStageFrom`, `TransitionStageFromAttempt` — every `FailStage`, cancel, trace-upload and fix-up recovery path), `TransitionStageFromAttemptGuarded`, `RejectStage`, `FailScopeParkAndAppend` and `SupersedeStrandedStageOnMerge`, whenever the committed stage state is terminal; `TransitionRun` whenever the committed run state is terminal. A same-state re-application fires again, so an observer must be idempotent.
- **Not fired by:** the transaction-scoped `TransitionStageFromTx` / `TransitionStageFromLiveRunTx` (their only caller, `concurrency.Admit`, moves to dispatched), `RetryStage`, `RetryRun`, `ReviveRunOnReopen` (they leave a terminal state), or a refused transition.
- **Contract:** runs AFTER the transaction commits, synchronously on the caller's goroutine, best-effort — it returns nothing, so it can never fail or roll back the transition. It takes its own locks in its own transaction, so a caller must not invoke a transition while holding a run-row lock in an open transaction on another connection.

## Plan defect reports (ADR-165 D1, #6241)

`PlanDefectStore` is an optional Postgres capability. The server authorizes
the reporting run and current implement attempt, validates the request and
probes `PlanDefectExistsForStage` before expensive reads. The request limits
are 65,536 bytes for the complete entity and 12,000 UTF-8 bytes per decoded
string before redaction, both inclusive. A positive probe means the stage
already has a report. A negative result reserves nothing.

`LoadPlanDefectSnapshot` takes the authorized reporter and explicit readers.
Use the server's inherited-run clearance against the original reporter for
every parent lookup. The loader checks the exact account (including NULL),
repository and requested ID before reading that parent's stages. It stops
at the first plan, including an invalid one, within eight runs. Read errors
discard partial results. The reporting stage, dispatch stamp, credential
and runner-reported base stay on the child. The server cannot attest the
checkout.

`ProvePlanDefect` binds one approved dispatch to the stored plan content,
uploaded digest, generation and revision events, cached workflow and
effective gate. It joins submissions by database time and decision evidence
by chain sequence. A peer submitted before implement dispatch can publish
its audit after the reached event. Amendments retain publication order.
Only distinct eligible current humans count. For forge revalidation, an
unresolved discarded human may explain part of a recorded aggregate.
Agents and corroborated recorded-only delegated votes cannot. A proven
count-only raise still needs the raised number of matching fresh humans.
Ambiguous generations, joins or quorum fail closed.

The caller supplies pure policy and target functions and a freshly built
sanitized report. The proof holds copied pins including the original step
and criterion digest. Redaction can change the criterion text while preserving
its presence. The digest never enters the report. The store freezes the
sanitized payload before waiting. Evidence remains untrusted data.

### Transaction and query ownership

Under ADR-002 the credential-bound queries form one feature in
`mcptoken/queries.sql`. Issuance and reporting share ordered stage locks.
The token, artifact lock, capacity, source and projection queries live there
together to avoid a second generated query group. This package imports only
the generated `mcptoken/db` leaf to avoid a cycle. Bind that leaf and the
existing run, artifact, approval and audit queries to the same
`postgres.WithTenant` transaction. No pool, live repository, forge or server
lookup belongs in the locked proof.

1. Bound lock waits with the transaction-local timeout. Visit only cleared
   run IDs in UUID order. Check ownership and lock each ordered stage set
   `FOR NO KEY UPDATE` before taking any run locks. Lock the runs in the same
   order, check the accounts again and compare freshly read ordered stage
   membership. A committed sibling insert invalidates the read even when
   the executing stage is unchanged.
2. Check the active dispatch and lineage, then lock the token `FOR SHARE`.
   Check its identity, run, revocation, expiry, grant and entire binding.
   Use a separate READ COMMITTED statement under the reporting run lock
   to probe the chain again. The lock serializes chained appends through
   commit. The projection has no say in capacity.
3. Upgrade the plan stage to `FOR UPDATE` to exclude artifact and approval
   FK inserts. Lock the approved artifact `FOR SHARE`. Read all artifacts,
   submissions and ordered owner events and repeat the same proof and target
   fold. Compare the complete pins, even if the new proof succeeds. Recheck
   expiry after the waits, immediately before `audit.AppendChainedTx`.
4. Project metadata from the returned agent entry and release the receipt
   only after commit. A failed proof, lock or write aborts the transaction.
   An uncertain commit or lost receipt requires an authorized chain check.

Until #6242, #6243 and #6244, a committed report occupies the only slot for
that run and stage. Token rotation, retry, failed child or fix-up, index
loss and rollback of the schema cannot free it. Old dispatch authority
expires on redispatch. A fresh valid grant still encounters the occupied
slot. Both probes map an occupied slot to 422 `plan_defect_budget_exhausted`.
Ask an authorized operator to check the audit chain. A new token or another
attempt cannot free this slot. Further reports for this stage are unavailable
until report closure is supported. Other stages remain independent. Recording
changes no stage state, checkpoint, retry counter or disposition.

### Reconstruction

`RebuildPlanDefectsForRun` takes the same run lock and replaces just the
exact tenant/run projection from ordered chain sources. The shared projector
checks each envelope, owner, actor, binding, report shape, sequence and
entry hash. Malformed input or a write failure rolls back the replacement.
Replay needs no live credential or current approval. It neither changes
history nor verifies continuity across the omitted categories. Verify the
complete chain separately. After reapplying migration 0134 an authorized
maintenance caller must enumerate affected tenant/run pairs and compare
counts, sequences and hashes after rebuilding. There is no automatic replay
or shipped rebuild command.

## Work list reads (E40.22 / #6522)

`WorkReader` (`work.go`) is an optional capability, kept off `Repository`. `GET /v0/work` uses it. Each method is one query whatever the number of runs.

- **`ListWorkRuns`** returns unfinished work, oldest first. Every rule applies before the limit, so a cut drops the newest work.
  - Listed: a run that is not terminal; a failed run, or a succeeded run whose pull request is neither merged nor closed, that settled inside the window. A run settles when its last stage ended (`updated_at` when it has none), so a later write does not bring it back.
  - Not listed: a decomposition child; a merged run, unless a deploy stage is still open; a run with a newer attempt.
  - A newer attempt is a later run in the same repository that was made from this one (`parent_run_id`) or has the same non-empty `trigger_ref`. It hides only a run that is itself terminal: an open run is never hidden, so two open runs on one issue are two rows. Any newer attempt replaces a failed run. A succeeded run is replaced only by one that is open, succeeded or settled inside the window, so a cancelled attempt does not hide its open pull request.
- **`ListWorkChildren`** and **`ListWorkStages`** read the children of the given parents and the stages of the given runs. A stage's `LastReportAt` is its newest heartbeat from any attempt; the caller compares it with `DispatchedAt`.
- **`ListShippedWork`** returns runs with merge evidence since a time. `MergedAt` is the earliest time on the chain, so a second observation of an old merge does not make it recent.

An account id bounds each read as `ListRunsFilter.AccountID` does. A malformed one is an error here, not "no constraint".
