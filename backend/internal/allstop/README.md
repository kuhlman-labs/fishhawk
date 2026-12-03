# allstop

The repository all stop record (E116.1 / #5710, ADR-151 D5): a dispatch freeze
for one repository, refused with `repository_all_stop` at each admission point
below. The chain is the sole authority: there is no table and no migration.
Several stops may bind one repository at once; it stays frozen while any does.

## Events

Both are run-less global-chain rows keyed by `payload.repo`, registered in
`audit.KnownCategories`. Neither is issue-thread activity. Both carry operator
prose, so `server/reads.go` withholds them from run-bound callers (an interim
ADR-106 deny-list entry pending the per-category registry flag, E89 #4537) and,
per the operator's ruling (V4), from anonymous callers on the global audit feed.

| Category | Partition | Payload keys |
|---|---|---|
| `repository_all_stop_engaged` | the engager's account (NULL when untenanted) | `repo`, `stop_id` (uuid v4), `reason`, `owner_subject`, `owner_kind`, `expires_at?` |
| `repository_all_stop_released` | the **stop's** partition | `repo`, `stop_id`, `releaser_subject`, `releaser_kind`, `release_basis` (`owner` \| `captain` \| `strictest_gate_predicate`), `identity_verified`, `releaser_partition` (null when untenanted), `cross_partition`, `stop_reason`, `acknowledgment`, `notice_to`, `notice_to_kind` |

`reason` and `acknowledgment` are trimmed and bounded to 1000 bytes.

## Fold and binding

- `Derive(repo, entries)` folds entries in sequence order into `State{Engaged,
  Released}`. A release clears a stop only when its `stop_id` **and** its
  partition match the engage row's, so a cross-partition release is written
  into the stop's own partition.
- `Binds(stopPartition, runPartition)` is the one admission predicate: true when
  the partitions are equal, when the stop is untenanted (NULL binds every
  account's runs), or when the run is untenanted (every stop binds the
  untenanted runs).
- An expired stop still binds. Past its expiry the server escalates; it never
  releases the stop.

## Verbs (pure)

- `Engage`: any human credential the route accepts may engage (ADR-151 D5 as
  ratified; the operator's ruling V2 removed the relation rule). It refuses an
  agent actor, an empty or over-long reason, and an `expires_at` not in the
  future. The stop is written into the engager's partition. **Residual:** a
  human holding any credential, including one from another account, may engage
  a stop on any repository name; the follow-up is #5742.
- Prose visibility (server render, operator ruling on #5710's final fix-up): a
  stop's `reason`, `owner_subject` and `owner_kind` render iff the caller is
  neither anonymous nor run-bound and the stop is in the caller's own
  partition, the same rule for a human and an agent subject. The release 200
  body always carries `stop_reason` and `notice_to` to the releaser.
  **Residual:** a cross-partition captain cannot read the stop's reason on
  `GET /v0/all-stop` before releasing it; it reads it in the release answer.
- `Release`, against the fold of the stop's partition:
  - a stop that does not bind the releaser's partition, or is unknown, is
    `ErrStopNotFound`; an already-released one is `ErrStopAlreadyReleased`;
  - the owner (same subject **and** same partition) may release;
  - any other release needs captain tier computed in the releaser's own
    partition: the sitting captain (ADR-083 rule 2) or a caller meeting the
    repository's strictest human gate predicate (rule 4); a trivial predicate is
    recorded `identity_verified: false`;
  - an unverified trivial claim resolved through another partition's rows
    does not count (`ReleaseInput.UnverifiedViaForeignNullRow`, operator
    ruling V3). The server sets it by PROVENANCE for a trivial predicate: the
    run the predicate was derived from must be in the caller's partition (an
    untenanted caller's newest visible run may be any account's). The
    predicate is classified by the claim path's own `classifyRepoPredicate`;
    the run is pinned by reading the newest run before and after it, and a
    newest run that changed in between counts as foreign. For a
    sitting captain seated by a trivial claim it uses `Related` on the
    caller's partition, the untenanted one included. A captain basis or
    predicate whose read failed (`list_runs_failed`, `identity_unavailable`)
    answers 503, never 403;
  - no captain tier is `ErrReleaseForbidden`. A captain-tier human of
    the untenanted partition can release any stop, and one of any account can
    release a NULL stop (bound-side release, `cross_partition: true`).
  - The row copies the stop's reason, records the acknowledgment, and names the
    engager as `notice_to`. `Notices` lists those for the engager's GET.

## Store

- `Apply` runs one verb in a `WithTenant(stop partition)` transaction under
  `pg_advisory_xact_lock` on a domain-separated sha256 key over partition and
  repo, then read, decide and `audit.AppendGlobalChainedTx` into the stop's
  partition. An event for another repo or partition is refused.
- `Read(partition, repo)`: one partition, lock-free.
- `ReadAdmission(AdmissionScope)`: backs every admission point. A tenanted scope
  reads its own partition plus NULL inside `WithTenant`. An untenanted scope
  reads every partition in a read-only transaction that first runs
  `SET LOCAL row_security = off`, so a role the `audit_entries` policy applies
  to errors (fail closed) instead of seeing a filtered list.
- `ReadVisible(account, repo)`: backs GET; the union of the caller's own and the
  untenanted admission reads, each stop tagged with the scopes it binds.
- `Related(partition, repo)`: a strict `account_id IS NOT DISTINCT FROM` read
  over runs and campaigns (no NULL-row visibility). It is not an engage check;
  the server uses it only for a sitting captain seated by a trivial claim. A
  trivial predicate is judged by the partition of the run it came from, not
  by whether the caller's partition holds a run or campaign.
- Every read filters `category = ANY` (served by `audit_entries_category_idx`)
  and `payload->>'repo'`. **Repo keys are exact text:** `Acme/Widgets` and
  `acme/widgets` are different records (the ADR-105 case-folding residual).
- **Race:** the admission read is lock-free. An admission already past its stop
  read when an engage commits can still complete. The merge-candidate pump
  re-reads the stop before every fresh admission (operator ruling V1), which
  narrows the window to one admission.

## Where it binds

| Admission point | Refusal |
|---|---|
| Host-dispatch marker, pending and `awaiting_host_dispatch` stages | 409 `repository_all_stop` before every other hold and the CAS / slot admission; the dispatched arm and the post-CAS state-changed arm answer 200 `transitioned:false` carrying the `all_stop` block, so no MCP spawner re-spawns |
| Specialist-job create (every named repository) and admission (queued to running, stale takeover) | 409; a same-nonce heartbeat drains |
| Inline merge (`POST /v0/runs/{id}/merge`) and delegated `may_merge` | 409 / no claim, before any verdict, intent, ledger claim or forge call |
| Merge-on-pass | held with `ExpiryYield` |
| Fresh merge-queue admission (each `AdmitNext` and boot admit) | nothing admitted; live entries keep draining; every release pumps the repository's active bases |
| Operator review re-run (`POST /v0/runs/{id}/reviews/rerun`) | 409 before any row |

A read error answers 503 `repository_all_stop_unavailable` at every point.

**Drain rule.** Running stages and in-flight forge calls continue. By the
operator's reading of ADR-151 D5, review rounds that complete an admitted stage
drain; only the operator re-run is refused.

**After release.** The host dispatcher re-posts refused local stages on its next
tick. `drive_run` and slot waiters do **not** retry after a release; anything
other than the host dispatcher needs a manual re-dispatch.

## Paths not yet bound

- The orchestrator's `auto_merge` stage and its auto-merge arming (#5737).
- Agent stages of a run whose runner is not host-local (alpha is local-only,
  ADR-080), and the Advance callers that would branch on that refusal.
- The webhook first-stage `workflow_dispatch` and `ci_failure_retry`
  `TriggerStage` paths, and the GitLab first-stage and CI-retry `TriggerStage`.
- `fishhawk runner start` / `--fetch-prompt`, which starts an
  `awaiting_host_dispatch` stage without calling the marker
  (`cli/cmd/fishhawk/runner.go`, `server/prompt.go`). It is the same marker-only
  gap the other dispatch holds share.

## Exemptions

Human-approved deploys are not gated: the deploy trigger
(`server/deploy_trigger.go`) and the deploy rollback
(`server/deploy_rollback.go`).

## Independence

A stop is independent of the host dispatcher pause file and the charter kill
switch. No verb here reads or clears either.
