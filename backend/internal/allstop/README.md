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
| `repository_all_stop_engaged` | the engager's account (NULL when untenanted) | `repo`, `stop_id` (uuid v4), `reason`, `owner_subject`, `owner_kind`, `expires_at?`; watch only: `seat_id`, `seat_generation`, `notice_runs?` |
| `repository_all_stop_released` | the **stop's** partition | `repo`, `stop_id`, `releaser_subject`, `releaser_kind`, `release_basis` (`owner` \| `captain` \| `strictest_gate_predicate`), `identity_verified`, `releaser_partition` (null when untenanted), `cross_partition`, `stop_reason`, `acknowledgment`, `notice_to`, `notice_to_kind`; watch only: `seat_id`, `seat_generation`, `notice_runs?`, `stop_expires_at?` |

`reason` and `acknowledgment` are trimmed and bounded to 1000 bytes.

The watch-only keys (#6185) are written only on an officer-of-the-watch act and
are omitted otherwise, so a human row is byte-identical to its pre-watch shape
(`TestPayload_HumanRowsByteIdentical`). `seat_id` and `seat_generation` name the
acting seat. `notice_runs` is the decision-point notice audience: every
non-terminal run the stop binds, recorded whole and never capped (omitted when
empty). `stop_expires_at` is the stop's **original** expiry on a watch release,
so a restart rebuilds the release notice from the row alone. `Payload` refuses a
row with only one seat marker, and `notice_runs` or `stop_expires_at` on a
human row.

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
    run that links the caller to the repository must be in the caller's
    partition (an untenanted caller's newest visible run may be any
    account's). The predicate is classified by the claim path's own
    `classifyRepoPredicate`, which reads the rule from the default branch;
    the run is pinned by reading the newest run before and after it, and a
    newest run that changed in between counts as foreign. For a
    sitting captain seated by a trivial claim it uses `Related` on the
    caller's partition, the untenanted one included. A captain basis or
    predicate whose read failed (`list_runs_failed`, `rule_unavailable`,
    `identity_unavailable`)
    answers 503, never 403;
  - no captain tier is `ErrReleaseForbidden`. A captain-tier human of
    the untenanted partition can release any stop, and one of any account can
    release a NULL stop (bound-side release, `cross_partition: true`).
  - The row copies the stop's reason, records the acknowledgment, and names the
    engager as `notice_to`. `Notices` lists those for the engager's GET.

### Officer of the watch (#6185, ADR-151 D5)

The watch verbs pass `Agent: true` with a `WatchOwner{SeatID, Generation}`. Any
other agent actor stays `ErrActorIsAgent`; a `WatchOwner` with an empty seat id
or a generation below 1, or on a non-agent actor, is `ErrWatchOwnerInvalid`.
The server enables these verbs only through its PENDING allow-list entries.

- **Expiry, refused never clamped.** `CheckWatchExpiry(expiresAt, now, max)` is
  the one predicate: no expiry is `ErrWatchExpiryRequired`; a bound that is not
  positive is `ErrWatchBoundInvalid` (a server configuration fault, fail
  closed); an expiry not after now is `ErrExpiryNotFuture`; an expiry more than
  `max` after now is `ErrWatchExpiryTooFar`. An expiry exactly `max` ahead is
  admitted. The bound is the fishhawkd setting
  `FISHHAWKD_WATCH_ALL_STOP_MAX_EXPIRY` (`--watch-all-stop-max-expiry`),
  default `DefaultWatchMaxExpiry` (24h). A human engage is not bounded by it.
- **Ownership by generation.** `WatchOwns(stop, actor, partition, owner)` is the
  one predicate: true only for a watch-owned stop (`Stop.WatchOwned`, from the
  engage row's seat markers) of the same subject, the same partition and the
  same grant generation. `watch_seats_generation_idx` (migration 0123) makes
  (partition, subject, generation) name one seat; `seat_id` is evidence and is
  not compared. A watch release of a stop it does not own, a human-owned stop
  included, is `ErrWatchStopNotOwned`, whatever captain tier the caller passes:
  the watch never reaches the captain-tier rule. Its release records basis
  `owner`, `identity_verified: true`.
- **A human release of a watch stop** always needs captain tier: a human is
  never the owner of a watch-owned stop, even one naming the same subject. Its
  row carries no watch-only keys.

## Store

- `Apply` runs one verb in a `WithTenant(stop partition)` transaction under
  `pg_advisory_xact_lock` on a domain-separated sha256 key over partition and
  repo, then read, decide and `audit.AppendGlobalChainedTx` into the stop's
  partition. An event for another repo or partition is refused. The order under
  the lock is fixed: lock, fold read, `Derive`, `InLock`, decide, append.
- `ApplyParams.Tx` (the mergequeue `PromoteRequest.Tx` precedent): with a
  caller's open transaction, `Apply` takes no second connection. It first
  checks that the transaction's `app.account_id` is the stop's partition (unset
  or empty for the untenanted partition), else `ErrTxTenantMismatch` with
  nothing appended, then runs its body in a savepoint of `Tx`. The append
  commits or rolls back with the caller's transaction, and the record lock is
  held until that transaction ends. The watch verbs pass the seat transaction
  `WithLiveSeat` holds; that seat `FOR SHARE` lock is taken before the record
  lock, so the lock order has no cycle.
- `ApplyParams.InLock` runs under the record lock, after the fold and before
  decide; the watch verbs compute their notice audience there. An `InLock`
  error rolls back with nothing appended and is returned wrapped (`errors.Is`
  finds it), and it wins over a failing savepoint rollback (a connection pgx
  closed at a deadline). On the `Tx` path that rollback runs on a context
  detached from the caller's cancellation with its own short deadline
  (`applyCleanupTimeout`, 5s), so a PostgreSQL that stops answering cannot hold
  the caller, or the record lock, past it. `InLock` may open its own nested
  savepoint on the tx it is given; rolling that back keeps the record lock,
  which was taken before it. Apart from that cleanup bound, `Apply` sets no
  deadline of its own: the record-lock wait and `InLock` are bounded only by
  the caller's context.
- `Read(partition, repo)`: one partition, lock-free.
- `ReadAdmission(AdmissionScope)`: backs every admission point. A tenanted scope
  reads its own partition plus NULL inside `WithTenant`. An untenanted scope
  reads every partition in a read-only transaction that first runs
  `SET LOCAL row_security = off`. The `SET` itself succeeds under any role;
  under a NOSUPERUSER NOBYPASSRLS role the subsequent **query** on the
  policy-bearing `audit_entries` table raises (SQLSTATE 42501, fail closed)
  instead of returning a filtered list.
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
- **Watch notice audience residual (#6185):** the audience is the set of
  non-terminal runs read under the record lock before the append. A run whose
  first admission read precedes the engage COMMIT and whose row is created
  after the audience statement may start work and receives no notice for this
  act. Admission does not close that window.
- **KNOWN RESIDUAL H2 (#6191; Captain D55 deferred it from #6184):** under an
  RLS-enforced runtime role, watch-notice delivery for a TENANTED act fails
  (`AppendChainedGuarded` and `Mailbox.Send` open transactions without the
  tenant GUC) and stays owed forever, and a tenanted watch refusal row can be
  refused by the audit WITH CHECK, so a tenanted expiry refusal may write no
  audit row. It is latent while the runtime role is a superuser.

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
The `/v0/all-stop` routes answer the same code with their own texts (#6631): a
failed status read leaves it unknown whether the repository is stopped, and a
failed engage or release is unconfirmed, so read the status and repeat it if needed.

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
