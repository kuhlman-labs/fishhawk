# backend/internal/stagecheck

Stage blocking-check ingestion (#228): typed surface over the `stage_checks` table.

## Data model and API

The `stage_checks` table (migration 0015) records every observed state of every blocking check declared on a stage's gate. Append-only; the latest row per `(stage_id, check_name)` is what consumers see.

This package exposes the typed surface: `Append`, `LatestForStage`, `LatestForStageAndName`, `FindMatchingStages` (the repository-scoped `GitHubCheckRunMatch` → stage_id lookup the GitHub ingester uses, below) and `FindMatchingStagesForGitLabPipeline` (the project-scoped `GitLabPipelineMatch` → `[]StageRef` lookup the GitLab ingester uses, below).

**Two writers** feed the table (E45.55 / #3490): the GitHub `check_run` ingester (`server/checkrun.go`) and the GitLab Pipeline Hook ingester (`server/gitlab_pipeline.go`), which records every pipeline event under the check name `gitlab/pipeline`. GitLab rows carry the pipeline's instance-global `object_attributes.id` in `stage_checks.gitlab_pipeline_id` (migration 0084, nullable BIGINT, `Check.GitLabPipelineID *int64`); GitHub rows carry NULL there.

State derivation lives in `DeriveState(status, conclusion)`:

- pass on `success`/`neutral`/`skipped`
- fail on `failure`/`timed_out`/`cancelled`/`action_required`/`stale`/`startup_failure`
- fail on `skipped_not_allowed` — the ONE non-GitHub conclusion: the GitLab ingester records a `skipped` pipeline under it when the run's `RequiredChecksSnapshot` does not carry `gitlab_allow_skipped_pipeline`, because GitLab itself would refuse the merge; a snapshot carrying the flag records plain `skipped` (pass)
- pending on anything still in progress or carrying a conclusion we haven't catalogued

### Precedence is structural (#3490)

Both latest-row readers (`queries.sql::ListStageChecksLatest`, `::GetStageCheckLatest`, mirrored verbatim in the Go consts in `db/queries.sql.go` — the Go const is what executes) order by

```
[check_name,] gitlab_pipeline_id DESC NULLS LAST, ts DESC
```

so within `(stage, gitlab/pipeline)` the **highest pipeline id is the latest row regardless of `ts` or webhook delivery order**. The same `head_sha` can carry several pipelines (retry / manual re-run / merge-request vs branch pipeline) and GitLab pipeline ids are monotonically increasing per instance, so the newest id is authoritative; an older id appended LATER, or carrying a LATER `ts`, can never become the latest row. Postgres `NULLS LAST` sorts every NULL after every non-NULL on that key and falls through to `ts` only among equal keys, so GitHub rows (all NULL) keep byte-identical pure-`ts` ordering. `DISTINCT ON (check_name)` requires the ORDER BY to lead with `check_name`, which the clause preserves.

This is a property of the SQL, **not a guard in the writer**. The ingester's `latest.GitLabPipelineID > incoming → skip` is write-avoidance only: with it deleted, a redundant older row is appended and the readers never surface it. The same latest read has ONE correctness-bearing use — the same-id restart floor: a retried job keeps its pipeline id, so the id key ties and `ts DESC` decides, and the ingester stamps a same-id row `latest.ts + 1µs` when the payload timestamp would not out-sort the latest row (`backend/internal/server/README.md` § GitLab pipeline ingest, `TestGitLabPipelinePG_SameIDRestart`). `TestLatestForStageAndName_GitLabPipelineIDPrecedence` pins both readers against the Go const with the adversarial seed (id 100 carries the later `ts` and is appended last; the reader must return 101) plus a NULL-id check name that must stay `ts`-ordered.

### Project-scoped match (#3490)

`FindMatchingStagesForGitLabPipeline(ctx, GitLabPipelineMatch{Repo, InstallationRef, HeadSHA, MergeRequestIID})` (`queries.sql::FindRunStagesForGitLabPipeline`) walks `pull_request` artifact → implement stage → run → review stage(s) like `FindMatchingStages`, and returns `StageRef{StageID, RunID}` pairs (the ingester appends to the stage and re-runs the post-CI policy evaluation for the run). It requires **BOTH** `runs.repo = Repo` AND `runs.installation_ref = InstallationRef`: GitLab pipeline hooks are delivered per project, and a fork can carry the same `head_sha` and the same merge-request iid, so either predicate alone admits a decoy sharing the other. `MergeRequestIID` 0 disables the `pr_number` predicate (a branch pipeline still matches by sha). `TestFindMatchingStagesForGitLabPipeline_ProjectScoped` seeds one decoy per predicate — (same repo, different ref), (different repo, same ref) — plus a both-different decoy, so deleting either predicate reddens on the decoy only it excludes.

### Repository-scoped match (GitHub)

`FindMatchingStages(ctx, GitHubCheckRunMatch{Repo, Scope, PRNumber, HeadSHA, CheckName})` matches only runs of the event's own repository (`lower(runs.repo)`, as GitHub names ignore case). Two repositories can carry the same commit under the same pull request number, so those two alone do not identify a run. When the event and the run both name an App installation, the two must be equal; a zero `Scope` (a repository webhook) and a run without one (NULL or 0) skip that comparison. A scope that is not a GitHub installation id is an error, never "none". A GitLab run (`runner_kind` `gitlab_ci` or `installation_ref` `gitlab:…`, the server's `runForge` rule) never matches. `TestFindMatchingStages_RepositoryScoped` seeds one decoy per predicate.

Both latest-row readers apply the same rule to the stored event: a row whose payload names another repository or installation than the run, or a GitHub row on a GitLab run, is never returned. This covers rows stored before the ingester compared them; a payload that names neither is read as before (`TestLatestReaders_SkipRowsOfAnotherRepository`).

After a repository is renamed, new events no longer match the runs started before. The same holds after the App is reinstalled, for runs that recorded the old installation id. Their new results are not recorded; results recorded earlier stay in force. Start a new run.

The comparison uses the repository's name, not its immutable id (ADR-105): a different repository that takes over a name within the same installation is not told apart.

### RedVerdict vs StateFail (#3414)

`DeriveState` maps `cancelled` and `stale` to `StateFail` — a check superseded by a newer head reads not-green, keeping the SPA fail rendering and the conservative approval/merge-gate posture unchanged. But a superseded conclusion carries **no verdict about the code**: `cancelled` is what `ci.yml`'s `concurrency: cancel-in-progress` assigns to the in-flight run's check runs when a new push lands, and `stale` is what GitHub assigns when a check run is superseded.

Two predicates express that distinction WITHOUT touching `DeriveState`:

- `ConclusionSuperseded(conclusion)` — true for exactly `cancelled` and `stale`; nil and every other value false.
- `(*Check).RedVerdict()` — `State == StateFail && !ConclusionSuperseded(Conclusion)`. A `StateFail` with a nil conclusion stays red (production never produces it, so it can only come from a fake, and the conservative direction is to park).

**The drive `ci_failed` park keys on `RedVerdict`, not `StateFail`** (`server.go::reviewChecksFailed`), so a superseded cancelled/stale conclusion never trips `ci_failed`; the recovery lifecycle is in `backend/internal/drive/README.md`.

**Head-aware supersession (#4706).** "Superseded" is a claim about heads, so two more predicates take the run's current head explicitly:

- `(*Check).CancelledAtHead(currentHead)` — `StateFail`, a superseded conclusion, a non-empty `currentHead`, and `HeadSHA == currentHead`. A cancelled/stale check AT the current head was not superseded by anything, so nothing re-runs it; the drive surfaces it (`ci_cancelled`) instead of ignoring it.
- `SupersededByHead(conclusion, checkHead, currentHead)` — a superseded conclusion whose check head and current head are BOTH non-empty and differ. Supersession must be proven: an unknown (empty) head never equals or differs from anything, so it returns false. The webhook CI-failure retry refuses only on this.

The current head is Fishhawk's **recorded** head — the audit-ledger head `auditcomplete.LatestReportedHeadSHA` resolves — not a forge read. When the ledger lags the forge, a check at an unrecorded newer head reads as not-current; the ledger-trust and ingest limits are in `backend/internal/webhook/README.md` § "CI-failure retry: superseded-head refusal".

## Ingest and read paths

- Ingest (GitHub): `backend/internal/server/checkrun.go::ingestCheckRun` parses the `check_run` event, walks `pull_requests[]`, asks the repo for matching stages via the repository-scoped `GitHubCheckRunMatch`, and appends a row per match.
- Ingest (GitLab): `backend/internal/server/gitlab_pipeline.go::ingestGitLabPipeline` parses the Pipeline Hook, asks the repo for matching stages via the project-scoped `GitLabPipelineMatch`, appends a `gitlab/pipeline` row per match carrying the pipeline id, and re-runs the post-CI policy evaluation per run (contract: `backend/internal/server/README.md`).
- Read: `GET /v0/stages/{id}/checks` returns the gate's declared list + the latest observed state per name.

### Readers (#3489)

`FindMatchingStages` (`queries.sql::FindRunStagesForCheckRun`) and `FindMatchingStagesForGitLabPipeline` (`::FindRunStagesForGitLabPipeline`) both target the run's **review** stage(s) — it walks `pull_request` artifact → implement stage → run → every stage with `stage_type = 'review'` (#254), so the ingester's rows land on the review stage and on no other. Every server-side reader of the CI signal — the deploy gate's `ci_green` verdict (`server/approvals.go::deployCIGreenVerdict`) and the post-CI policy re-eval (`server/policy_reeval.go::reevaluateCIPolicyForPR`) — resolves the stage it passes to `LatestForStage` through `server.findCISignalStage`, the ONLY sanctioned way to pick that stage. Before #3489 both readers read the implement stage, which never receives a row, so the signal was permanently pending. Changing this SQL filter requires changing `findCISignalStage` in lockstep; `server/ci_signal_stage_pg_test.go` drives a real `check_run` through this repository into both readers and fails if the two disagree.

**The approval handler does NOT gate on this data as of #253 / ADR-017** — reviewers approve based on plan + diff; GitHub branch protection blocks the merge until the repository's required checks report green. `fishhawk_audit_complete` is **published** as a Check Run per #231, but whether it is one of those required checks is the repository's own branch-protection configuration, not something Fishhawk sets — the `merge_gate` readiness rung reconciles the published check against the forge and reports it (E64.44 / [#3161](https://github.com/kuhlman-labs/fishhawk/issues/3161)). The `stage_checks` table still feeds the review-page panel as informational live state.

The `fishhawk_audit_complete` self-derivation is the unfilled half of the same data model — see `backend/internal/auditcomplete/README.md` and `docs/architecture/audit-complete.md`.
