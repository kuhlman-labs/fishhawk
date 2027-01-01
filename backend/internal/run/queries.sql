-- Run / stage queries consumed by the postgres adapter for the
-- run.Repository interface (E3.3 / #43). sqlc generates typed Go
-- into ./db per the config in /backend/sqlc.yaml.

-- name: CreateRun :one
-- installation_ref is the ADR-057/ADR-058 forge-neutral credential reference
-- (migration 0076). Nullable by design: a caller with no ref passes NULL and
-- the consumer falls back to installation_id, which is a DIFFERENT state from
-- a recorded-but-empty string.
-- requires_charter is the persisted grooming determination (migration 0082,
-- E54.13 / #2806). Tri-state: TRUE / FALSE are a recorded determination, NULL
-- is "no persisted determination" and is passed through verbatim — the repo
-- layer never promotes it to FALSE.
-- document_base_commit is the run-admission document base commit (migration
-- 0091, E55.7 / #3746). NULL is "no commit recorded at admission" and is
-- passed through verbatim; any non-NULL value must be a lowercase 40-hex
-- commit (runs_document_base_commit_check).
-- auto_dispatch is the ADR-104 Q3 starter-stamped host-dispatcher mark
-- (migration 0116, E88.2 / #4526); false for every run its starter did not mark.
INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, trigger_ref, state, installation_id, installation_ref, idempotency_key, parent_run_id, required_checks_snapshot, workflow_spec, retry_attempt, max_retries_snapshot, runner_kind, issue_context, decomposed_from, drive, slice_index, upstream_run_id, working_dir, requires_charter, document_base_commit, auto_dispatch)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25)
RETURNING *;

-- name: GetRun :one
SELECT * FROM runs WHERE id = $1;

-- name: GetRunAccountID :one
-- The cheap tenant-account lookup for the bearer-auth mcp:run path
-- (ADR-057 / E44.5): returns just account_id (nullable) so Identity.AccountID
-- can be populated without materializing the whole run row.
SELECT account_id FROM runs WHERE id = $1;

-- name: GetRunByIdempotencyKey :one
-- Used by POST /v0/runs to resolve an Idempotency-Key header to
-- a previously-created run. Active scope is (repo, idempotency_key);
-- the partial unique index covers this lookup with no full scan.
SELECT * FROM runs
 WHERE repo = $1
   AND idempotency_key = $2;

-- name: ListRuns :many
-- Empty string / nil in any filter means "no constraint." created_at
-- DESC + id DESC tiebreak so paginations are stable across concurrent
-- inserts at the same created_at microsecond.
--
-- pull_request_url and trigger_ref are nullable filters: pass NULL to
-- skip; pass a value to match exactly. They're indexed (partial,
-- WHERE NOT NULL) so an equality match on either is cheap. Used by
-- the threaded-runs view (#216) to render "every run on this PR."
--
-- non_terminal (#5225): TRUE keeps only rows whose state is not terminal.
-- The literal set tracks run.State.IsTerminal (succeeded, failed,
-- cancelled), pinned by TestPostgres_ListRuns_NonTerminalFilter. It is
-- applied BEFORE the LIMIT so an open run behind newer terminal runs is
-- still returned.
SELECT * FROM runs
 WHERE (sqlc.arg('repo')::text = '' OR repo = sqlc.arg('repo'))
   AND (sqlc.arg('workflow_id')::text = '' OR workflow_id = sqlc.arg('workflow_id'))
   AND (sqlc.arg('state')::text = '' OR state = sqlc.arg('state'))
   AND (sqlc.narg('pull_request_url')::text IS NULL OR pull_request_url = sqlc.narg('pull_request_url'))
   AND (sqlc.narg('trigger_ref')::text IS NULL OR trigger_ref = sqlc.narg('trigger_ref'))
   AND (sqlc.narg('runner_kind')::text IS NULL OR runner_kind = sqlc.narg('runner_kind'))
   AND (sqlc.narg('decomposed_from')::uuid IS NULL OR decomposed_from = sqlc.narg('decomposed_from'))
   AND (sqlc.narg('parent_run_id')::uuid IS NULL OR parent_run_id = sqlc.narg('parent_run_id'))
   AND (sqlc.narg('account_id')::uuid IS NULL OR account_id = sqlc.narg('account_id') OR account_id IS NULL)
   AND (NOT sqlc.arg('non_terminal')::boolean OR state NOT IN ('succeeded', 'failed', 'cancelled'))
 ORDER BY created_at DESC, id DESC
 LIMIT sqlc.arg('lim') OFFSET sqlc.arg('off');

-- name: ListRunsOldestFirst :many
-- ListRuns with the order reversed (#6518): created_at ASC, id ASC, so a
-- LIMIT keeps the OLDEST matching runs. The filter arms and parameters must
-- stay identical to ListRuns; run/postgres.go converts one params struct to
-- the other, so a drifted arm fails to compile.
SELECT * FROM runs
 WHERE (sqlc.arg('repo')::text = '' OR repo = sqlc.arg('repo'))
   AND (sqlc.arg('workflow_id')::text = '' OR workflow_id = sqlc.arg('workflow_id'))
   AND (sqlc.arg('state')::text = '' OR state = sqlc.arg('state'))
   AND (sqlc.narg('pull_request_url')::text IS NULL OR pull_request_url = sqlc.narg('pull_request_url'))
   AND (sqlc.narg('trigger_ref')::text IS NULL OR trigger_ref = sqlc.narg('trigger_ref'))
   AND (sqlc.narg('runner_kind')::text IS NULL OR runner_kind = sqlc.narg('runner_kind'))
   AND (sqlc.narg('decomposed_from')::uuid IS NULL OR decomposed_from = sqlc.narg('decomposed_from'))
   AND (sqlc.narg('parent_run_id')::uuid IS NULL OR parent_run_id = sqlc.narg('parent_run_id'))
   AND (sqlc.narg('account_id')::uuid IS NULL OR account_id = sqlc.narg('account_id') OR account_id IS NULL)
   AND (NOT sqlc.arg('non_terminal')::boolean OR state NOT IN ('succeeded', 'failed', 'cancelled'))
 ORDER BY created_at ASC, id ASC
 LIMIT sqlc.arg('lim') OFFSET sqlc.arg('off');

-- name: LockRunForUpdate :one
SELECT * FROM runs WHERE id = $1 FOR UPDATE;

-- name: UpdateRunState :one
UPDATE runs
   SET state = $2
 WHERE id = $1
RETURNING *;

-- name: UpdateRunnerKind :one
-- Locks the observed execution channel onto the run (#1346 / ADR-045):
-- sets runner_kind to the runner's self-reported value and flips
-- runner_kind_resolved=true so the create-time hint is corrected exactly
-- once. ResolveRunnerKind calls this inside a FOR UPDATE transaction only
-- when the run is not yet resolved; a later disagreeing report takes the
-- mismatch branch and never reaches this UPDATE.
UPDATE runs
   SET runner_kind = $2,
       runner_kind_resolved = true
 WHERE id = $1
RETURNING *;

-- name: SetRunPredictedRuntimeMinutes :one
-- Stamps the approved plan's predicted_runtime_minutes onto the run row
-- (E48.62 / #2489) so the MCP stage-wait poll cadence can be derived from a
-- plain column instead of an artifact fetch per status read. Idempotent by
-- construction: the value is read from the IMMUTABLE approved plan artifact,
-- so a re-approval writes the same bytes — there is no observed-then-written
-- state and no check-then-write race to serialize.
UPDATE runs
   SET predicted_runtime_minutes = $2
 WHERE id = $1
RETURNING *;

-- name: SetRunPullRequestURL :one
-- Backfills the implement-stage PR URL onto the run row when the
-- pull_request artifact lands (#216). Idempotent: a re-upload with
-- the same URL is a no-op the trigger keeps as a no-op against
-- updated_at (assignment of identical value).
UPDATE runs
   SET pull_request_url = $2
 WHERE id = $1
RETURNING *;

-- name: AddRunCost :one
-- Accumulates the estimated per-run cost rollup (#649). delta_usd is
-- the pricing-derived cost of one bundle's model usage; resolved_model
-- pins the agent model id (last-write-wins, skipped when empty so a
-- model-less bundle doesn't clobber a prior pin). Idempotency is NOT
-- claimed — each bundle receipt adds its own delta; the caller
-- (trace handler) records exactly once per bundle, keyed to the
-- cost_recorded audit entry that is the canonical per-invocation row.
UPDATE runs
   SET cost_usd_total = cost_usd_total + sqlc.arg('delta_usd'),
       resolved_model = CASE
           WHEN sqlc.arg('resolved_model')::text <> '' THEN sqlc.arg('resolved_model')::text
           ELSE resolved_model
       END
 WHERE id = sqlc.arg('id')
RETURNING *;

-- name: SumWorkflowCostInRange :one
-- Sums the per-run estimated cost rollup across every run of one
-- workflow in a repo whose created_at falls in the half-open calendar
-- period [from, to) (ADR-030 advisory budgets, #688). COALESCE returns
-- 0 when no runs match so the caller never special-cases an empty
-- period. created_at (not updated_at) buckets a run into the period it
-- was admitted under, matching budget.PeriodRange's period semantics.
SELECT COALESCE(SUM(cost_usd_total), 0)::float8 AS total_usd
  FROM runs
 WHERE repo = $1
   AND workflow_id = $2
   AND created_at >= $3
   AND created_at < $4;

-- name: CreateStage :one
INSERT INTO stages (
    id, run_id, sequence, stage_type, executor_kind, executor_ref, state,
    gate_sla, requires_approval,
    gate_type, gate_approvers
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
RETURNING *;

-- name: GetStage :one
SELECT * FROM stages WHERE id = $1;

-- name: ListStagesForRun :many
SELECT * FROM stages WHERE run_id = $1 ORDER BY sequence ASC;

-- name: LockStageForUpdate :one
SELECT * FROM stages WHERE id = $1 FOR UPDATE;

-- name: ListStagesAwaitingApproval :many
-- The SLA ticker's candidate listing for gate timeout (#1390 broadened it
-- to the deploy gate). Matches stages parked at EITHER the generic
-- awaiting_approval gate OR the deploy pre-execution gate
-- (awaiting_deploy_approval), both filtered to a non-null gate_sla so the
-- ticker doesn't pay for SLA parsing on rows where it isn't applicable.
-- Deploy stages already carry gate_sla and awaiting_deploy_approval->failed
-- (category D) is already a legal transition, so the broadening needs no new
-- transition or row field. Ordered by updated_at ASC: the oldest entry is the
-- most likely to be past SLA, so the ticker can early-exit if the first row
-- hasn't elapsed (when the parsed durations are uniform).
--
-- Consumers: the SLA ticker (backend/internal/sla) AND the reaction poller
-- (backend/internal/reactionpoller). The poller is unaffected by the deploy
-- broadening because it skips any stage whose Type != plan, so the newly
-- included deploy rows are filtered out before any GitHub call (#1390 binding
-- condition 1).
SELECT * FROM stages
 WHERE state IN ('awaiting_approval', 'awaiting_deploy_approval')
   AND gate_sla IS NOT NULL
 ORDER BY updated_at ASC;

-- name: ListReviewStagesAwaitingApproval :many
-- The merge reconciler's candidate listing — every review stage parked
-- in awaiting_approval, SLA-independent BY DESIGN. Unlike the adjacent
-- ListStagesAwaitingApproval (which the SLA ticker keeps using with its
-- `gate_sla IS NOT NULL` filter), this query must NOT filter on gate_sla:
-- the feature_change review gate has no sla, so an SLA filter would hide
-- every feature_change merge from the reconciler and park those runs at
-- review awaiting_approval forever (#725). Ordered updated_at ASC.
SELECT * FROM stages
 WHERE state = 'awaiting_approval'
   AND stage_type = 'review'
 ORDER BY updated_at ASC;

-- name: ListDeployStagesAwaitingDeployment :many
-- The deploy reconciler's candidate listing (#1386 / E23.6) — every deploy
-- stage parked in awaiting_deployment, polled to a terminal outcome against
-- the external pipeline's GitHub Actions run. Mirrors
-- ListReviewStagesAwaitingApproval's shape for the merge reconciler. Ordered
-- updated_at ASC so the oldest parked deploy is reconciled first.
SELECT * FROM stages
 WHERE state = 'awaiting_deployment'
   AND stage_type = 'deploy'
 ORDER BY updated_at ASC;

-- name: ListDeployStagesRollbackPending :many
-- The deploy reconciler's ROLLBACK candidate listing (#1398 / E23.6, #1386
-- binding condition 2) — every deploy stage with a deployment_rollback_initiated
-- audit entry that has NO matching deployment_rollback_completed entry. Keyed on
-- the rollback HANDLE (audit), not stage state: a rolled-back deploy stage is
-- already terminal (succeeded/failed), so it would never appear in
-- ListDeployStagesAwaitingDeployment. The reconciler polls each candidate's
-- github_actions rollback run to terminal and records rolled_back +
-- deployment_rollback_completed when the external pipeline never calls back.
-- Ordered updated_at ASC so the oldest pending rollback is reconciled first.
SELECT s.* FROM stages s
 WHERE s.stage_type = 'deploy'
   AND EXISTS (
     SELECT 1 FROM audit_entries ai
      WHERE ai.stage_id = s.id
        AND ai.category = 'deployment_rollback_initiated')
   AND NOT EXISTS (
     SELECT 1 FROM audit_entries ac
      WHERE ac.stage_id = s.id
        AND ac.category = 'deployment_rollback_completed')
 ORDER BY s.updated_at ASC;

-- name: ListStagesDispatched :many
-- Used by the dispatch watchdog (E8.4) to find stages stuck at
-- 'dispatched' past a configurable timeout. Ordered by updated_at
-- ASC so the oldest stuck stage is processed first; lets the
-- watchdog early-exit once it sees one that's still within the
-- window.
SELECT * FROM stages
 WHERE state = 'dispatched'
 ORDER BY updated_at ASC;

-- name: ListDispatchedStageLiveness :many
-- The dispatch watchdog's liveness source (#2744). Per dispatched stage it
-- returns the dedicated dispatch clock (dispatched_at, migration 0072), the
-- generic updated_at, and the raw progress JSONB so the caller can decode the
-- last heartbeat. Deliberately NARROW — an explicit column list, not SELECT * —
-- so it expands no existing stages SELECT and changes no sqlc Stage model (the
-- 0070 precedent). Ordered by the COALESCED dispatch clock so the oldest
-- dispatch is processed first, preserving ListStagesDispatched's oldest-first
-- contract under the new signal even for a row still on the updated_at fallback.
SELECT id, run_id, dispatched_at, updated_at, progress FROM stages
 WHERE state = 'dispatched'
 ORDER BY COALESCE(dispatched_at, updated_at) ASC;

-- name: ListStagesAwaitingChildren :many
-- Used by the child-completion sweeper (#455) to find parent
-- implement stages whose decomposed child runs may have reached
-- terminal states. Ordered by updated_at ASC.
SELECT * FROM stages
 WHERE state = 'awaiting_children'
 ORDER BY updated_at ASC;

-- name: UpdateStageState :one
UPDATE stages
   SET state            = $2,
       started_at       = COALESCE(started_at, $3),
       ended_at         = $4,
       failure_category = $5,
       failure_reason   = $6
 WHERE id = $1
RETURNING *;

-- name: ParkScopeCompleteness :one
-- Atomically sets the stage's state and its scope_completeness_park
-- payload (#1231). Used by ParkScopeCompletenessAndAppend inside a
-- transaction that first locks the row and validates the running →
-- awaiting_scope_decision transition; the JSONB payload pins the held
-- commit the runner already pushed to the run branch so the operator's
-- exempt decision can open the PR from it with no agent re-run.
UPDATE stages
   SET state                   = $2,
       scope_completeness_park = $3
 WHERE id = $1
RETURNING *;

-- name: RetryStageState :one
-- Clears failure metadata + ended_at and increments self_retry_count
-- atomically. Used by the retry handler's explicit out-of-terminal
-- transition path so retry_ordinal is always consistent.
UPDATE stages
   SET state            = $2,
       failure_category = NULL,
       failure_reason   = NULL,
       ended_at         = NULL,
       self_retry_count = self_retry_count + 1
 WHERE id = $1
RETURNING *;

-- name: DeletePendingAcceptanceStage :execrows
-- Physically removes a run's PENDING acceptance stage row (E72.1 / #3325):
-- the plan gate calls it when the approved plan declares
-- verification.acceptance_surface: none, so the run is genuinely minted
-- WITHOUT an acceptance stage rather than carrying one that would only ever
-- short-circuit. The two predicates ARE the refusal — a stage that is not
-- pending (already dispatched/settled) or not an acceptance stage matches
-- ZERO rows (execrows returns 0), so there is no check-then-write window.
-- audit_entries.stage_id and approvals.stage_id are ON DELETE RESTRICT, so a
-- row referencing the stage makes the DELETE error instead of cascading; the
-- caller treats that as fail-open (stage retained). Hand-mirrored into
-- db/queries.sql.go (see the preserve-on-regeneration note there).
DELETE FROM stages
 WHERE id = $1
   AND state = 'pending'
   AND stage_type = 'acceptance';

-- name: RecordStageProgress :execrows
-- Last-writer-wins projection of the runner's stage_progress heartbeat onto
-- the stage row (#2541). The terminal-state predicate IS the refusal: a
-- heartbeat that arrives after the stage settled matches ZERO rows (execrows
-- returns 0), so the handler answers 409 without a prior read — there is no
-- check-then-write window (#2536). Touches ONLY the progress column, so no
-- existing stages SELECT list expands and the sqlc Stage model is unchanged.
--
-- 'superseded' (#3083) is part of that terminal set: a stage a merge made
-- unreachable has settled, so a late heartbeat must be refused exactly like one
-- against a succeeded stage rather than silently mutating a terminal row. This
-- .sql is the AUTHORITY for both the predicate AND the jsonb_set expression
-- below; the generated constant in db/queries.sql.go carries a hand-mirrored
-- copy (see the preserve-on-regeneration note there) and the two MUST match.
--
-- reported_at is stamped by the DATABASE, not by the backend process (#3084):
-- the jsonb_set below OVERWRITES whatever reported_at the caller marshalled
-- into $2. That puts it in the SAME clock domain as stages.dispatched_at (also
-- Postgres now(), via migration 0072's transition-keyed trigger), which is what
-- makes ListDispatchedStageLiveness's attempt-relative hb.Before(dispatched_at)
-- comparison single-domain and correct BY CONSTRUCTION — no skew tolerance
-- band, so no arbitrary bound beyond which the classification degrades.
--
-- The `to_jsonb(now())` SPELLING IS LOAD-BEARING. Measured in postgres:16-alpine
-- (the image pgtest uses): to_jsonb(now()) renders ISO-8601 WITH an offset
-- ("2026-09-07T15:57:09.858512+00:00"), which Go's time.Time RFC3339 unmarshal
-- accepts and .UTC() normalises regardless of session TimeZone (under
-- TimeZone=America/New_York it renders "...-04:00" and still parses). But
-- to_jsonb(now() AT TIME ZONE 'UTC') renders WITHOUT an offset
-- ("2026-09-07T15:57:20.770743"), which RFC3339 REJECTS — every heartbeat would
-- become an undecodable payload the fail-open read degrades to nil. Do NOT
-- substitute the AT TIME ZONE spelling as a "normalisation" cleanup;
-- TestRecordStageProgress_ReportedAtIsDatabaseStamped is the guard.
--
-- now() rather than clock_timestamp() for symmetry with the 0072 trigger, which
-- also uses now(); heartbeat ingest is a single-statement transaction, so the
-- two are equivalent here.
UPDATE stages
   SET progress = jsonb_set($2::jsonb, '{reported_at}', to_jsonb(now()))
 WHERE id = $1
   AND state NOT IN ('succeeded', 'failed', 'cancelled', 'superseded');

-- name: GetStageProgress :one
-- Reads back just the heartbeat payload for one stage (#2541). Progress-only
-- projection: no SELECT * expansion, no Stage model dependency.
SELECT progress FROM stages WHERE id = $1;

-- name: ListStageProgressForRun :many
-- Reads every stage's heartbeat payload for a run in one round-trip (#2541),
-- so the run-stages list handler pays one query rather than N. id + progress
-- only — no SELECT * expansion.
SELECT id, progress FROM stages WHERE run_id = $1;

-- name: ListWorkRuns :many
-- The unfinished pieces of work behind GET /v0/work (E40.22 / #6522), oldest
-- first and one row each: README.md, "Work list reads". Every rule is applied
-- BEFORE the LIMIT, so a bite drops the newest work, never the oldest.
--
-- A run is listed when it is not terminal, or it failed inside the window, or
-- it succeeded inside the window with a pull request that is neither merged
-- nor closed. "Inside the window" compares settled_after with the newest stage
-- end, not with updated_at, which any later write or migration bumps.
--
-- A merged run is finished unless a deploy stage is still open. A
-- decomposition child is never listed. A run with a newer attempt (a run made
-- from it, or a later run on the same repo and trigger_ref) is not listed, but
-- only once it is itself terminal: an open run is never hidden, whatever came
-- after it. A succeeded run is replaced only by an attempt that is open,
-- succeeded or recent, so a cancelled one does not hide its open pull request.
--
-- The columns are listed, not SELECT *: workflow_spec and the issue body are
-- large and unused here.
WITH work AS (
  SELECT r.id, r.repo, r.trigger_ref, r.parent_run_id, r.state, r.created_at,
         r.state NOT IN ('succeeded', 'failed', 'cancelled') AS is_open,
         r.state IN ('succeeded', 'failed')
           AND COALESCE((SELECT max(s.ended_at) FROM stages s WHERE s.run_id = r.id), r.updated_at)
               >= sqlc.arg('settled_after')::timestamptz AS is_recent
    FROM runs r
   WHERE r.decomposed_from IS NULL
     AND (sqlc.narg('account_id')::uuid IS NULL OR r.account_id = sqlc.narg('account_id') OR r.account_id IS NULL)
)
SELECT r.id, r.repo, r.trigger_ref, r.state, r.pull_request_url, r.runner_kind,
       r.auto_dispatch, r.account_id, r.created_at,
       COALESCE(r.issue_context->>'title', '')::text AS issue_title,
       EXISTS (SELECT 1 FROM audit_entries a
                WHERE a.run_id = r.id AND a.category = ANY(sqlc.arg('merge_categories')::text[])) AS merged
  FROM work w
  JOIN runs r ON r.id = w.id
 WHERE (w.is_open
        OR (w.is_recent
            AND (w.state = 'failed'
                 OR (COALESCE(r.pull_request_url, '') <> ''
                     AND NOT EXISTS (SELECT 1 FROM audit_entries a
                                      WHERE a.run_id = r.id
                                        AND a.category = sqlc.arg('closed_category')::text)))))
   AND (NOT EXISTS (SELECT 1 FROM audit_entries a
                     WHERE a.run_id = r.id AND a.category = ANY(sqlc.arg('merge_categories')::text[]))
        OR EXISTS (SELECT 1 FROM stages s
                    WHERE s.run_id = r.id AND s.stage_type = 'deploy'
                      AND s.state NOT IN ('succeeded', 'cancelled', 'superseded')))
   -- Two anti-joins, not one with an OR, so each can hash.
   AND NOT EXISTS (
     SELECT 1 FROM work n
      WHERE n.parent_run_id = w.id AND n.repo = w.repo AND n.created_at > w.created_at
        AND NOT w.is_open
        AND (w.state = 'failed' OR n.is_open OR n.state = 'succeeded' OR n.is_recent))
   AND NOT EXISTS (
     SELECT 1 FROM work n
      WHERE n.trigger_ref = w.trigger_ref AND n.trigger_ref <> ''
        AND n.repo = w.repo AND n.created_at > w.created_at
        AND NOT w.is_open
        AND (w.state = 'failed' OR n.is_open OR n.state = 'succeeded' OR n.is_recent))
 ORDER BY r.created_at ASC, r.id ASC
 LIMIT sqlc.arg('lim');

-- name: ListWorkChildren :many
-- Every decomposition child of the given parents in one read (E40.22 / #6522).
SELECT r.id, r.decomposed_from, r.slice_index, r.repo, r.trigger_ref, r.state,
       r.runner_kind, r.auto_dispatch, r.account_id, r.created_at
  FROM runs r
 WHERE r.decomposed_from = ANY(sqlc.arg('parent_ids')::uuid[])
   AND (sqlc.narg('account_id')::uuid IS NULL OR r.account_id = sqlc.narg('account_id') OR r.account_id IS NULL)
 ORDER BY r.created_at ASC, r.id ASC;

-- name: ListWorkStages :many
-- Every stage of the given runs in one read, with its last heartbeat payload
-- (E40.22 / #6522).
SELECT id, run_id, sequence, stage_type, state, started_at, ended_at,
       dispatched_at, updated_at, state_entered_at, progress
  FROM stages
 WHERE run_id = ANY(sqlc.arg('run_ids')::uuid[])
 ORDER BY run_id ASC, sequence ASC, id ASC;

-- name: ListShippedWork :many
-- The merge-evidence rows of the runs that gained one since `since`, newest
-- merge first (E40.22 / #6522). The LIMIT counts runs, and every evidence row
-- of a kept run is returned, so the caller can take the EARLIEST merge time:
-- a repeated observation never makes an old merge look new.
WITH recent AS (
  SELECT a.run_id, max(a.ts)::timestamptz AS newest
    FROM audit_entries a
    JOIN runs r ON r.id = a.run_id
   WHERE a.category = ANY(sqlc.arg('merge_categories')::text[])
     AND a.ts >= sqlc.arg('since')::timestamptz
     AND r.decomposed_from IS NULL
     AND (sqlc.narg('account_id')::uuid IS NULL OR r.account_id = sqlc.narg('account_id') OR r.account_id IS NULL)
   GROUP BY a.run_id
   ORDER BY newest DESC, a.run_id ASC
   LIMIT sqlc.arg('lim')
)
SELECT r.id, r.repo, r.trigger_ref, r.pull_request_url, r.created_at,
       COALESCE(r.issue_context->>'title', '')::text AS issue_title,
       e.ts, COALESCE(e.payload->>'merged_at', '')::text AS payload_merged_at,
       COALESCE(e.payload->>'pr_url', e.payload->>'pull_request_url', '')::text AS payload_pr_url
  FROM recent
  JOIN runs r ON r.id = recent.run_id
  JOIN audit_entries e ON e.run_id = recent.run_id
                      AND e.category = ANY(sqlc.arg('merge_categories')::text[])
 ORDER BY recent.newest DESC, r.id ASC, e.sequence ASC;

-- name: ListRunWorkflowIDs :many
SELECT id, workflow_id FROM runs
WHERE id = ANY(sqlc.arg('run_ids')::uuid[]);
