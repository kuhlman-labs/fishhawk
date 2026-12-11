# backend/internal/mergequeue

Persisted held-pass queue for ADR-092 D1 (#4200, `docs/adr/092-serialize-merge-candidate-verify-passes.md`).
At most ONE merge-candidate verify pass is live per `(repository, base ref)`
inside one account. Every other eligible pass is held FIFO by eligibility time
and consumes no runner slot. Table: `merge_candidate_queue_entries`
(migration 0101; `merge_intent_at` added by 0107 for ADR-093 D2, #4295; `merge_intent_sequence`, `admission_epoch` and the `merge_dispatch_claims` ledger by 0108 for ADR-093 slice 2, #4296; the yield marker and the approval-wait anchor by 0109 for ADR-112 R3, #4632; the promote `order_key` by 0111 for ADR-093 slice 3, #4297; ADR-093 D8's resume phases and `Resumer` with no migration, #4298; the ADR-150 speculative train's entry columns and four train tables by 0122, #5646, § "Train").
ADR-093's merge queue (slice 1) reuses these rows, the FIFO order, the
one-live-per-base rule and the lock order UNCHANGED; it adds only the
operator's recorded merge intent and the line-turn read below. The SQL is hand-written pgx, with no sqlc (same precedent as
`backend/internal/concurrency`).

This package is persistence plus one pure evaluator (§ "Effective depth (D1)"). It never reads stage, PR or forge state and
never writes audit rows. The server's serializer (pump, auto-advance, pass
start, verdict/merge/close hooks, audit categories) owns when each method is
called and what reason a settle carries.

## Rows

One row per queue EPISODE of a run.

| Column | Meaning |
|---|---|
| `state` | `held`, `live` (ACTIVE); `merged`, `ejected`, `dropped` (TERMINAL, never change again). CHECK-constrained. |
| `phase` | Free TEXT, no CHECK, NULL when unset. ADR-092 writes `admitted`, `verifying`, `passed`, `unverified`; ADR-093 D8 (#4298) adds `advancing` (stamped before the behind-probe), `merging` (stamped in-lock after the verdict row, BEFORE the merge-dispatch claim) and `settling` (after the forge accepted the merge), without a migration. It records the LAST RECORDED step of the head-of-line cycle, NOT a liveness signal: a process that died mid-step leaves the phase it last wrote, and the server's restart resume continues from it (`backend/internal/server/README.md` § "Merge-queue durability (ADR-093 D8)"). |
| `eject_reason` | Required (non-empty) for `ejected`/`dropped` (DB CHECK + `ErrInvalidRequest`). |
| `enqueued_at` | Eligibility time, the FIFO key (ties broken by `id`). Kept across re-anchor and `Unadmit`, and never rewritten by a promotion. |
| `order_key` | The operator promote's ordering key (0111, ADR-093 slice 3; § "Promote"). NULL = ordered by `enqueued_at`. The EFFECTIVE queue key everywhere order matters (`AdmitNext`, `ListForBase`, the held `Position`) is `(COALESCE(order_key, enqueued_at), id)`, so every unpromoted row is strict FIFO. Set only by `Promote`; kept by `Unadmit`, `Yield`, `ClearYield` and the re-anchors; a FRESH row (a re-entry after a terminal row, a base change) carries none and joins at the tail (`Entry.OrderKey`, `Entry.Promoted()`). |
| `anchored_head_sha` / `anchored_base_sha` / `anchored_at` | The head the pass is bound to, the base tip it was produced against (NULL when unknown), and when. |
| `admitted_at` | Set by `AdmitNext`; required while `live` (DB CHECK). |
| `settled_at` | Set exactly when the row is terminal (DB CHECK). |
| `merge_intent_at` | The operator's merge intent on this episode (0107, ADR-093 D2): NULL = none (every ADR-092 rebase/base-advance entry and every pre-0107 row). Stamped once from the database clock by `Enqueue{MergeIntent}` or `MarkMergeIntent`, never cleared; a terminal row keeps it as history, and a re-entry after a terminal row starts a FRESH row without it. |
| `merge_intent_sequence` | The audit sequence of the `merge_queue_entered` row that recorded the intent (0108, ADR-093 slice 2). Stamped in the SAME statement as `merge_intent_at` (`EnqueueRequest.IntentSequence`, `MergeIntentRequest.IntentSequence`), only on the NULL-to-set transition, never overwritten. NULL (read as `Entry.MergeIntentSequence` 0) = no intent, or an intent recorded before 0108; merge-on-pass then resolves the newest `merge_queue_entered` row naming the base. |
| `admission_epoch` | `BIGINT NOT NULL DEFAULT 0` (0108). Bumped by every admission: `AdmitNext`'s admit AND its stale re-claim, and `AdmitNextReclaiming`'s boot re-claim. The admission-owned writes are compare-and-swaps on it (§ "Admission-epoch CAS"). |
| `yield_reason` / `yield_detail` / `yielded_at` | The YIELD MARKER (0109, ADR-112 R3; § "Yield"). NULL = not marked. `yield_reason` is the server's closed vocabulary (`backend/internal/server/merge_queue_yield.go`); `yield_detail` is untrusted forge-derived text every read surface sanitises (`Entry.YieldDetail`, `""` for NULL). DB CHECKs: `yielded_at` is set exactly when a non-empty `yield_reason` is, and a `live` row never carries a marker; a terminal row keeps it as history. `AdmitNext` skips a marked row. |
| `approval_wait_started_at` | The persisted head-of-line approval-wait anchor (0109): stamped ONCE per yield episode by `ApprovalWait` or `ApprovalWaitPassed` (COALESCE), never reset by `Unadmit`, a re-admission, a stale re-claim, the boot re-claim or (docs/adr/112 A3.7, 0115) `ClearYield`: RETAINED for the whole episode, so a later approval-fold block in the same episode judges expired at once. |
| `approval_wait_open` | `BOOLEAN NOT NULL DEFAULT false` (0115, A3.7): an approval wait is open. Set by `ApprovalWait` and `ApprovalWaitPassed`, cleared by `ClearYield`; 0115 backfills it `true` on every row whose anchor is set (pre-0115 `ClearYield` nulled the anchor, so every set anchor was an open wait). The server's #4748 readvance deadline fires only while it is set (`Entry.ApprovalWaitOpen`). |
| `yield_revision` | `BIGINT NOT NULL DEFAULT 0` (0115, A3.6): bumped by EVERY marker write (`Yield`, `Enqueue`'s mark, a marked insert = 1, `UpdateYield`, `ClearYield`, `ReanchorYielded`); a marker-less re-anchor does not. The yielded-row compare-and-swap key with `anchored_head_sha` (`Entry.YieldRevision`). |
| `row4_flag` | `BOOLEAN NOT NULL DEFAULT false` (0115, A3.6): the row-4 obligation. ORed in by a marker write whose `YieldMarker.Row4` is true (no reason transition clears it); cleared only by `ClearYield(clearRow4=true)` (`Entry.Row4Flag`). 0115 backfills it `true` on every row yielded `forge_review_required` (pre-0115 the obligation was that stored reason). |
| `gate_wait_started_at` / `gate_wait_epoch` | The per-admission-epoch merge-gate window (0115, A3.2): its start and the admission epoch that opened it; both NULL or both set (DB CHECK). Written only by `GateWait`. |
| `gate_hold_tokens` / `gate_tokens_refilled_at` | The merge-gate hold budget (0115, A3.7): `SMALLINT NOT NULL DEFAULT 3`, CHECK `BETWEEN 0 AND 3` (`GateHoldBudget`), and its refill clock (NULL = never spent). Written only by `GateWait`; kept by every other write, a clear and a head move included. |
| `train_conflict_at` | The ADR-150 D6 train-conflict hold (0122): set by `HoldForConflict` when the entry's candidate conflicts with Cₖ₋₁. The entry keeps its queue position but is skipped by the derived train (never a slot, never a predecessor). Cleared, in the settle path every settle reaches, when an entry AHEAD of it settles: `Settle`, `SettleAt`, `SettlePassed`, `Enqueue`'s base-change drop and `WithdrawIntent`, with "ahead" in queue order `(COALESCE(order_key, enqueued_at), id)` INCLUDING yielded entries (`Entry.TrainConflictAt`). |
| `train_barrier` | The ADR-150 D2 train barrier (0122): NULL, or a non-empty reason from the closed set `{no_verify_command}` (`TrainBarrier`). The first barred entry TRUNCATES the derived train: no candidate is built for or across it. Written only by `SetTrainBarrier` (`Entry.TrainBarrier`, `""` for NULL). |
| `updated_at` | `fishhawk_set_updated_at()` trigger; a call that "writes nothing" leaves it unchanged. |

0122 adds four train tables (§ "Train"), each with a nullable `account_id`,
uniqueness over `COALESCE(account_id, nil UUID)` and the 0121 RLS policy:

| Table | Row |
|---|---|
| `merge_queue_trains` | One per (account, repo, base): the train `revision`, the persisted D6 stop (`stopped`, `stopped_at`, `stop_reason`, `stop_detail`), the operator resume record (`resumed_at`, `resumed_by`, `resume_reason`) and the last D1 capability outcome (`capability_outcome` `present`/`absent`, `capability_recorded_at`). CHECKs: a stopped row names when and why; the resume record and the capability pair are each whole or absent. |
| `merge_queue_candidates` | One immutable candidate identity: entry, run, `position` 1..8, CREATION `train_revision` (never rewritten), `admission_epoch` (rebound by admission, § "Admission-epoch CAS"), predecessor candidate (NULL exactly at position 1, no FK), Cₖ₋₁ and its tree (the base tip B at position 1), Hₖ, Cₖ and its tree (NULL until built), `verify_config`, `state` (`building`, `verifying`, `passed`, `failed` live; `invalidated`, `landed` terminal), `verdict_reused`, the D4 `invalidation_cause` with `invalidated_at`, and the per-candidate `test_merge_wait_started_at`. |
| `merge_queue_verdicts` | One per three-part key within (account, repo): (`verify_config`, Cₖ₋₁ tree, Cₖ tree) → `passed` or `failed` (never `not_required`, D2), latest outcome wins. |
| `merge_queue_landing_reservations` | A landing reservation naming a candidate, its entry, run, head, Cₖ and the train revision it was taken at; `resolved_at` / `resolution` are written only by the landing child (#5649). |

Invariants: at most one ACTIVE row per run (partial `UNIQUE (run_id) WHERE
state IN ('held','live')`); at most one `live` row per base and account (the
advisory lock, below — not a DB constraint, because the table carries no
account column). `run_id` cascades on run delete. The train adds three (D7):
at most one LIVE candidate per entry (`merge_queue_candidates_live_entry_idx`);
at most *d* entries with live candidates on a base (`CreateCandidate`'s cap
under the base lock, `ErrTrainFull`); at most one UNRESOLVED landing
reservation per base (`merge_queue_landing_reservations_unresolved_idx`, and
`ReserveLanding`'s `ErrReservationHeld`).

## Contract

All methods return wrapped sentinels: `ErrInvalidRequest` (refused before any
SQL), `ErrNotFound` (unknown run or entry; wraps `run.ErrNotFound`), and
`ErrStateConflict` (entry not in a state the call accepts). `Base{AccountID,
Repo, BaseRef}` takes `AccountID` in `run.Run.AccountID`'s shape (`""` =
untenanted); a non-UUID account is `ErrInvalidRequest`.

- **`Enqueue(EnqueueRequest{RunID, BaseRef, HeadSHA, BaseSHA, MergeIntent, RecordIntent, Yield})`**. `RunID`,
  `BaseRef`, `HeadSHA` are required. Repository and account come from the run
  row, never the caller. Merge intent (`MergeIntent`): an inserted row
  (`EnqueueInserted`, `EnqueueBaseChanged`) is stamped at its enqueue
  instant; a same-base active entry is stamped only when its
  `merge_intent_at` is NULL. `IntentRecorded` reports THIS call moved it
  NULL → set (false on a repeat, and always false without `MergeIntent`;
  `MergeIntent=false` never clears an existing intent). A base change carries
  the intent onto the NEW row only.
  - No active entry (none, or only terminal ones) → a new `held` row at the
    TAIL, `EnqueueInserted`. A run re-entering after a terminal row gets a
    FRESH row at the tail (ADR-093 Q2); the terminal row is untouched.
  - Active entry on the SAME base → re-anchored in place (`EnqueueReanchored`):
    head/base SHA and `anchored_at` move; `state`, `phase` and `enqueued_at`
    are kept. `AnchorChanged` reports whether either SHA differed; an
    unchanged anchor writes nothing. Phase is NOT reset: a caller that
    re-anchors a `passed` live entry sets the phase it wants.
  - Active entry on ANOTHER base → that entry is `dropped` with
    `ReasonBaseChanged` and a new `held` row is inserted at the new base's
    tail (`EnqueueBaseChanged`, `Dropped` = the old entry). When the dropped
    entry was live, its base has no live entry now: the caller pumps it. The
    new row is a NEW approval-wait episode (ADR-112 R3's no-reset rule applies
    within one base): it carries no yield marker (unless this call's `Yield`
    marks it) and no `approval_wait_started_at`; the dropped row keeps its
    marker as history (`TestEnqueue_BaseChangeStartsNewWaitEpisode`).
  - Yield marker (`Yield *YieldMarker`, ADR-112 R3, the merge_run queue arm):
    an inserted row (`EnqueueInserted`, `EnqueueBaseChanged`) is inserted
    `held` WITH the marker, `yielded_at` = its enqueue instant; a same-base
    HELD entry is re-anchored and marked, taking the request's reason and
    detail and keeping an existing `yielded_at` (COALESCE: the same episode,
    while the head CAS still defeats a stale probe); a same-base LIVE entry is
    NEVER marked. `Marked` reports the entry carries the marker after the call
    (false for the live entry). An empty reason is `ErrInvalidRequest`. A nil
    `Yield` never clears or moves an existing marker: a marker-less re-anchor
    (the ADR-092 rebase-path re-enqueue) keeps the marker, `yielded_at` and
    the wait anchor (`TestEnqueue_MarkerlessReanchorPreservesMarker`,
    `TestEnqueue_YieldMarkerNeverOnLiveRow`, `TestEnqueue_YieldMarkerArms`).
- **`AdmitNext(base)`**.
  - Base has a live entry → no admission; `Entry` = that live entry.
  - …unless that live entry is in phase `admitted` or `advancing` (the
    admission's own steps) with `admitted_at` older than
    `AdmissionStaleAfter`: `admitted_at` is re-stamped, the epoch bumped, and
    the call returns `Admitted=true, Readmitted=true` for it, so exactly one
    pump re-runs a crashed admission. The re-claim writes ONLY `admitted_at`
    and `admission_epoch`; the phase, anchor, `order_key`, `enqueued_at`, the
    yield columns and `approval_wait_started_at` are kept. A live entry in
    any other phase (`verifying`, `unverified`, `passed`, `merging`,
    `settling`) is never re-claimed
    (`TestAdmitNext_StaleReclaimCoversAdvancing`).
  - No live entry → the first UNMARKED `held` entry by
    `(COALESCE(order_key, enqueued_at), id)` becomes `live`, phase `admitted`, `admitted_at = now`; `Admitted=true`. A
    yielded (marked) entry is skipped entirely, however old
    (`TestAdmitNext_SkipsYieldedRows`).
  - Empty base, or a base holding only yielded entries → zero `Admission`
    (`Entry` nil).
  - No live entry on an OCCUPIED base (§ "Base ownership") → only the one
    occupant's own UNMARKED held entry is admitted, ahead of the line
    (`Occupant=true`); otherwise nothing is admitted and `Occupied` names the
    occupants (`Entry` nil)
    (`TestBaseOwnAdmit_OccupiedBaseAdmitsNothing`,
    `TestBaseOwnAdmit_OccupantEntryAdmittedAhead`).
- **`Unadmit(id, epoch)`**: `live` → `held` at its ORIGINAL place
  (`enqueued_at` kept), phase and `admitted_at` cleared. Caller: the pump's
  transient admission failure
  (`backend/internal/server/merge_candidate_queue.go`). Epoch CAS: not live,
  or live at another epoch → `ErrStateConflict`, nothing written.
- **`UnadmitPassed(id, epoch)`** (#4876): `Unadmit` with one more
  compare-and-swap condition, phase `passed`. Caller: merge-on-pass's
  readvance, applied by the pump OUTSIDE the run's merge-intent lock.
  `SetPhase` keeps the admission epoch, so the epoch check alone cannot see a
  concurrent pump that stamped `merging` (or `settling`) under the lock and
  claimed the dispatch; a live entry at `epoch` in any other phase →
  `ErrStateConflict`, nothing written (`phaseConflict`). Not live, or another
  epoch → `ErrStateConflict` as `Unadmit` (`TestUnadmitPassed_PhaseGuard`,
  asserted on read-back).
- **`SetPhase(id, epoch, phase)`**: `live` at `epoch` only (epoch CAS;
  `ErrStateConflict` otherwise, nothing written); empty phase is
  `ErrInvalidRequest`; an unchanged phase writes nothing.
- **`ReanchorAt(id, epoch, head, base)`**: `Reanchor` under the epoch CAS, for
  the admission owner.
- **`SettleAt(id, epoch, state, reason)`**: `Settle` under the epoch CAS, for
  the admission owner and merge-on-pass's resume-branch settles. An
  already-terminal row answers `Settled=false` like `Settle`; held, or live at
  another epoch → `ErrStateConflict`.
- **`SettlePassed(id, epoch, state, reason)`** (#5154): `SettleAt` with one
  more compare-and-swap condition, phase `passed`. Caller: merge-on-pass's
  passed-branch settles, applied by the pump OUTSIDE the run's merge-intent
  lock. `SetPhase` keeps the admission epoch, so the epoch check alone cannot
  see a concurrent pump that stamped `merging` (or `settling`) under the lock
  and claimed the dispatch; a live entry at `epoch` in any other phase →
  `ErrStateConflict`, nothing written (`phaseConflict`). The phase check runs
  BEFORE the settle's train step, so a refusal also invalidates nothing
  (ADR-150 D4): no candidate, no train revision, no `InvalidationHook` call,
  no train-conflict hold cleared. An already-terminal row is `SettleAt`'s
  no-op (`Settled=false`); held, or another epoch → `ErrStateConflict` as
  `SettleAt` (`TestSettlePassed_PhaseGuard`, asserted on read-back and, for
  the train, on the hook capture, the committed candidates and the revision).
- **`Reanchor(id, head, base)`**: active entries only; same in-place semantics
  as the Enqueue re-anchor arm.
- **`Settle(id, state, reason)`**: `state` ∈ `merged|ejected|dropped`
  (`ErrInvalidRequest` otherwise); `reason` required for `ejected`/`dropped`.
  Idempotent: on an already-terminal row it writes nothing and returns
  `Settled=false` with the row's FIRST state and reason.
- **`MarkMergeIntent(id, req *MergeIntentRequest)`** (`req.IntentSequence`
  stamped with the intent, `req.Record` the callback; nil = neither) → `MergeIntentResult{Entry,
  IntentRecorded}`: stamps an ACTIVE entry's `merge_intent_at`
  (`ErrStateConflict` on terminal, nothing written). Idempotent: an
  already-set intent writes nothing (`updated_at` unchanged), calls no
  `record`, and answers `IntentRecorded=false`. For the merge_run arm on a run
  that already holds a held/live entry.
- **Record-before-commit (`RecordIntentFunc`)**: `EnqueueRequest.RecordIntent`
  and `MarkMergeIntent`'s `record` are called INSIDE the call's transaction
  only when it records intent (`IntentRecorded`), after every write and
  before commit, with the entry's `Status` (position, live run) read in that
  transaction. A non-nil error rolls the WHOLE call back — no inserted row,
  no re-anchor, no `base_changed` drop, no `merge_intent_at` — and the call
  returns `ErrIntentUnrecorded` wrapping it. Because nothing committed, a
  retry records again (`IntentRecorded=true`), so a failed audit append is
  never followed by an unrecorded intent. The callback runs under the call's
  advisory and row locks and must not call back into the Store
  (`TestRecordIntent_FailureRollsBackAndRetryRecords`). The server's
  `merge_queue_entered` row does NOT use this seam: a chained append locks
  the runs row `FOR UPDATE` and would wait on the insert's own `FOR KEY
  SHARE`. It appends BEFORE the write instead, under `WithMergeIntentLock`.
- **`WithMergeIntentLock(runID, fn)`**: runs `fn(ctx)` while holding the
  run's merge-intent lock (§ "Merge-intent lock"); `fn`'s context is bounded
  by `intentFnTimeout` and must not take another pglock lock. Returns `fn`'s
  error as is, the context's error (fn not run) when the wait ends first,
  `ErrIntentLockLapsed` (wrapping `pglock.ErrLockLapsed`) when `fn` returned
  nil but the lock could not be confirmed held through its release,
  `pglock.ErrNestedLock` when called from inside another pglock `fn`, and
  `ErrInvalidRequest` for a nil run id.
- **`ActiveForRun(runID)`** → `(Status, found, error)`: the run's active entry,
  its 1-based `Position` among the base's held entries in `ListForBase`'s
  order (unmarked before yielded, then the effective key; 0 when live), and
  `LiveRunID` (the base's live run; the entry's own run when it is live; nil
  when none). Position and live run count the run's OWN account only.
- **`ListForBase(base)`**: the base's active entries, live first, then
  unmarked held by `(COALESCE(order_key, enqueued_at), id)`, then yielded
  held by the same key (`TestListForBaseAndPosition_YieldedOrderedLast`,
  `TestPromote_MovesHeldEntryToHead`). Never nil. The seed for ADR-093's
  queue read surface.
- **`ActiveBases()`**: every base with a held or live entry, one per
  `(account, repo, base ref)`, ordered by those fields. Never nil. The
  periodic pump's sweep list; spans every account.
- **`RecentLineTurns(base, limit)`** → `[]time.Duration`: the line turn
  (`settled_at − admitted_at`, database clock) of the base's newest `limit`
  `merged` entries, newest settle first, account-scoped like `ListForBase`
  (`TestRecentLineTurns_MergedOnlyNewestFirstAccountScoped` seeds a newer
  merged row in a second account on the same base). Ejected/dropped rows and
  a merged row never admitted are skipped; `limit < 1` is
  `ErrInvalidRequest`; never nil. It is the ETA basis of ADR-093's per-base
  queue read: a line turn spans admission to merge, so until ADR-093 slice 2's
  merge-on-pass lands it INCLUDES the operator's merge step after a `passed`
  verdict (a slow merge lengthens every estimate behind it).

- **`LatestForRun(runID)`** → `(Entry, found, error)` (`EjectionReader`): the
  run's NEWEST row in any state, by `(enqueued_at, id)` descending; a run's
  rows are inserted one episode at a time on the database clock, so that is
  its latest episode. `found=false` for a run that never queued; nil run id
  is `ErrInvalidRequest` (`TestLatestForRun`).
- **`UnresolvedEjections(base, limit)`** (`EjectionReader`): the base's
  `ejected` rows that are STILL their run's newest row (no re-entry, no later
  episode), newest `settled_at` first, account-scoped like `ListForBase`, at
  most `limit`. A re-entered run, a `dropped` row and another account's
  ejection are excluded; `limit < 1` is `ErrInvalidRequest`; never nil
  (`TestUnresolvedEjections`). The queue read's `ejections[]`.
- **`ReentryCandidates(after, limit)`** (`ReentryReader`): `ejected` rows
  with `ReentryReason` (`verify_failed`) that carry merge intent, are their
  run's newest row, and belong to a run that is not terminal (`succeeded`,
  `failed`, `cancelled`), oldest settle first by `(settled_at, id)`, strictly
  after the exclusive keyset cursor `after` (`ReentryCursor`, from
  `ReentryCursorAt`; nil starts at the oldest), at most `limit`, ACROSS every
  account (the server's re-entry sweep, like `ActiveBases`, which pages with
  it so never-passing candidates cannot crowd newer ones out, #4297).
  `limit < 1` is `ErrInvalidRequest`; never nil (`TestReentryCandidates`,
  `TestReentryCandidates_KeysetCursorPages`). Eligibility, the
  fix-up evidence and the forge are the caller's; the store only narrows.
  `Entry.SettledAge` (`clock_timestamp() − settled_at`, computed in the read;
  0 on an active row) is the database-clock age the sweep's backoff keys on,
  so no Go `time.Now()` is compared against `settled_at`.

- **`WithdrawIntent(WithdrawIntentRequest{RunID, Record})`** →
  `Withdrawal{Entry, LiveRunID}` (`IntentWithdrawer`): settles the run's
  YIELDED held entry `dropped` with `ReasonIntentWithdrawn` in one
  transaction, `Record` before COMMIT (§ "Withdraw intent").

**Capabilities.** `Promoter`, `IntentWithdrawer` (§ "Withdraw intent"),
`EjectionReader`, `ReentryReader` and `Resumer` (§ "AdmitNextReclaiming")
are SEPARATE interfaces, not part of `Store`; `PostgresStore` implements all
five. A caller type-asserts the capability on its `Store`, so a fake that
embeds a (possibly nil) `Store` and does not implement one degrades instead of
panicking on a nil embedded call (approval condition M1 of #4297).

Merge intent is written only for a run the server judged queue-eligible
(`backend/internal/server/README.md`). Known deviation from ADR-093 D6 in
slice 1: that eligibility requires a LIVE forge approval and approval
transfer across a clean advance is deferred to slice 2, so in a
dismiss-stale repository a rebase answers `not_queued` until then. The
store itself never judges eligibility.

### AdmitNextReclaiming

ADR-093 D8's restart resume (#4298) through the `Resumer` capability. The
server's boot pump runs it as each base's FIRST admission, so an admission a
dead process left is re-run at once instead of after `AdmissionStaleAfter`.

- **`DatabaseNow()`** → `time.Time`: `SELECT clock_timestamp()`. fishhawkd
  reads it BEFORE it can admit anything (the boot instant) and passes it back
  as `AdmittedBefore`, so the comparison stays on the database clock and an
  admission THIS process makes after boot is never re-claimed (`TestDatabaseNow`).
- **`AdmitNextReclaiming(ReclaimRequest{Base, AdmittedBefore, Record})`** →
  `Admission`: `AdmitNext` in the SAME admit transaction (one internal path:
  the same base lock, live check, held select and re-claim UPDATE, so the
  yielded-row skip and the re-claim's column preservation cannot drift apart),
  whose live check ALSO re-claims a live `admitted`/`advancing` entry with
  `admitted_at < AdmittedBefore`, stale or not. No other phase is re-claimed
  before the instant (`TestAdmitNextReclaiming_BootInstant`). An empty live
  slot admits the first unmarked held row exactly as `AdmitNext`, and a
  yielded row is skipped and keeps its marker, `yielded_at` and wait anchor;
  a re-claimed row keeps its wait anchor, anchor, `order_key`, `enqueued_at`
  and NULL yield columns (`TestAdmitNextReclaiming_SkipsYieldedAndPreservesWaitState`,
  ruling R6). A zero `AdmittedBefore`, a nil `Record` or an invalid base is
  `ErrInvalidRequest` before any SQL.
- **`Record(ctx, tx, reclaimed)`** (`ReclaimRecordFunc`) is REQUIRED and runs
  on EVERY re-claim the call makes (the boot instant or the stale bound),
  inside the transaction after the re-claim write and before COMMIT, with the
  re-claimed entry (new epoch and `admitted_at`, phase unchanged). It is never
  called for an admission of a held row or when nothing is re-claimed. A
  non-nil error rolls the WHOLE call back (no epoch bump, no `admitted_at`
  change) and returns `ErrReclaimUnrecorded` wrapping it
  (`TestAdmitNextReclaiming_RecordFailureRollsBack`, read as committed
  state). The server appends `merge_queue_resumed` (action `reclaim`) with
  `audit.AppendChainedTx` on that `tx`: the re-claim UPDATE touches no key
  column, so, as with `PromoteRequest.Record`, no foreign-key lock on the
  runs row is taken. Plain `AdmitNext`'s stale re-claim (the periodic ticks)
  records nothing.

### Yield

ADR-112 R3: an entry whose forge approval does not qualify at the head of the
line waits (bounded) and then YIELDS: it steps aside, held and marked, so the
line continues. The store owns the persistence; the server decides when, and
which reason (`backend/internal/server/README.md`). Every time is the
database clock: `Entry.YieldAge` is `clock_timestamp() − yielded_at` computed
in the read (0 when unmarked), and the wait's expiry is judged in SQL, so no
Go `time.Now()` is compared against a stored instant.

- **`ApprovalWait(id, epoch, window)`** → `ApprovalWaitResult{Entry, Expired,
  Remaining}`: live at `epoch` only (epoch CAS; `ErrStateConflict`, nothing
  written). Stamps `approval_wait_started_at =
  COALESCE(approval_wait_started_at, clock_timestamp())` and judges `Expired`
  (`started + window <= now`) and `Remaining` (0 when expired) in the same
  transaction. `window <= 0` is `ErrInvalidRequest`. The anchor survives
  `Unadmit`, the re-admission and a stale re-claim
  (`TestApprovalWait_AnchorSurvivesUnadmitAndReadmission`) and, docs/adr/112
  A3.7, a `ClearYield`: a later epoch's call on a retained anchor past the
  window reports `Expired` at once (`TestApprovalWait_RetainedAnchorAfterClear`).
  It sets `approval_wait_open`. Plain `ApprovalWait` keeps its any-phase
  contract for the in-lock expired-wait judgement, which re-reads the phase
  under the merge-intent lock.
- **`ApprovalWaitPassed(id, epoch, window)`** (#5154): `ApprovalWait` with one
  more compare-and-swap condition, phase `passed`, for the merge-on-pass
  `await_approval` wait the pump applies OUTSIDE the run's merge-intent lock.
  `SetPhase` keeps the admission epoch, so the epoch check alone cannot see a
  concurrent pump that stamped `merging` (or `settling`) under the lock and
  claimed the dispatch; a live entry at `epoch` in any other phase →
  `ErrStateConflict` and nothing is written (no anchor stamped,
  `approval_wait_open` and `updated_at` unchanged, nothing judged). `window <=
  0` is `ErrInvalidRequest`; a landed write is `ApprovalWait`'s
  (`TestApprovalWaitPassed_PhaseGuard`, asserted on read-back).
- **`GateWait(id, epoch, window)`** → `GateWaitResult{Entry, Opened, Expired,
  NoToken, Remaining}` (docs/adr/112 A3.2/A3.7): live at `epoch` only (epoch
  CAS; `ErrStateConflict`, nothing written); `window <= 0` is
  `ErrInvalidRequest`. ONE window per admission epoch: when `gate_wait_epoch
  = epoch` it CONTINUES (no spend: a (b) hold then a (c) hold in one epoch
  spends one token) and `Expired` is judged against `gate_wait_started_at`;
  otherwise it opens a FRESH window in one statement: the previous window's
  hold, bounded by `window`, is first charged to the refill clock (holding
  never refills), then `k = floor((now − gate_tokens_refilled_at) /
  GateHoldRefill)` CLAMPED to `[0, GateHoldBudget]` (a future clock accrues
  nothing; no negative remainder), one token is spent atomically with the
  window stamp, and the refill clock moves to now (full, capped, NULL or
  future) or keeps its remainder, never past now. An empty budget answers
  `NoToken` and writes nothing. It never reads or writes the approval wait
  (`TestGateWait_*`). Call it OUTSIDE the merge-intent lock.
- **`Yield(id, epoch, YieldMarker{Reason, Detail, Row4})`**: live at `epoch`
  only (epoch CAS). ONE statement moves the row to `held` (phase and
  `admitted_at` cleared, `enqueued_at` kept), stamps `yield_reason`,
  `yield_detail` and `yielded_at`, bumps `yield_revision` and ORs `Row4` into
  `row4_flag`; `approval_wait_started_at` is kept. Empty reason →
  `ErrInvalidRequest` (`TestYield_OneTransactionUnderEpochCAS`).
  `YieldMarker.Continue` (the entry's last cleared episode on its base ref,
  supplied by the server, docs/adr/112 A3.7) makes `yielded_at` that
  episode's instead of the database clock when the row's `base_ref` equals
  the episode's, WHATEVER the head or reason; `Enqueue` marking an unmarked
  held entry applies it after its re-anchor. An already-marked entry keeps
  its own `yielded_at` (`TestYield_ContinuesLastClearedEpisodeOnSameBaseRef`).
- **`YieldPassed(id, epoch, YieldMarker{Reason, Detail, Row4})`** (#4876):
  `Yield` with one more compare-and-swap condition, phase `passed`, for the
  merge-on-pass yields the pump applies OUTSIDE the run's merge-intent lock
  (the expired `await_approval` and the immediate yield). `SetPhase` keeps the
  admission epoch, so the epoch check alone cannot see a concurrent pump that
  stamped `merging` (or `settling`) under the lock and claimed the dispatch;
  a live entry at `epoch` in any other phase → `ErrStateConflict` and nothing
  is written (no marker, `yield_revision` unchanged, still live). The marker
  is validated first (empty reason → `ErrInvalidRequest`); a landed write is
  `Yield`'s (`TestYieldPassed_PhaseGuard`, asserted on read-back). `Yield`
  keeps its any-phase contract for the admission-site yield and the in-lock
  enforcements, which re-read the phase under the lock.
- **`ClearYield(id, head, revision, clearRow4)`**: the ONLY way back in. Under
  the base lock, a compare-and-swap on `state = 'held' AND yielded_at IS NOT
  NULL AND anchored_head_sha = head AND yield_revision = revision`: clears
  the marker and CLOSES the approval wait (`approval_wait_open = false`)
  while RETAINING `approval_wait_started_at` (A3.7), and clears `row4_flag`
  only when `clearRow4`. The row rejoins at its original effective key
  (`enqueued_at`, or a kept promote `order_key`). A row whose head moved,
  whose marker was rewritten since (another revision) or that is not held →
  `ErrStateConflict` and the marker stays (`TestClearYield_CompareAndSwap`,
  `TestClearYield_StaleRevisionRefused`, asserted on read-back).
- **`UpdateYield(id, head, revision, YieldMarker)`**: the same CAS; rewrites
  reason and detail and ORs `Row4` into `row4_flag` (a yield transition).
  `TestUpdateYield_RewritesReasonOnly`,
  `TestUpdateYield_StaleRevisionCannotOverwriteNewerReason`, `TestRow4Flag_Lifecycle`.
- **`ReanchorYielded(id, head, revision, newHead, newBase)`**: the same CAS
  on the OLD head; moves the anchor to the PR's current head and KEEPS the
  marker, `yielded_at`, `approval_wait_started_at`, `row4_flag` and the hold
  budget (the same episode). A head move never clears a marker, so a push
  loop cannot buy a fresh wait window per push; the new head is judged by the
  same probe and cleared at the NEW head (`TestReanchorYielded_KeepsMarkerAndEpisode`).

Every marker write bumps `yield_revision` in its own statement
(`TestYieldRevision_EveryMarkerWriteBumps`), so a delayed probe that read an
earlier revision misses the CAS even when the episode continued the same
(head, `yielded_at`). `head` is required and `revision` must be non-negative
on the three marker CASes (`ErrInvalidRequest`); `revision` is the value read
back from the row (`Entry.YieldRevision`).

### Promote

ADR-093 D2's operator promote (#4297, the shape #4191 gave concurrency slots
in `backend/internal/concurrency`). `Promote(PromoteRequest{RunID, Record})` →
`Promotion{Entry, Changed, OldPosition, NewPosition, LiveRunID, Invalidated}` moves the
run's held entry to the head of its base's line among the UNMARKED held
entries in its account.

- **Order.** The run's account (unknown run → `ErrNotFound`), the per-run
  lock (Enqueue holds it across a base change, so the peeked entry cannot be
  swapped for another base's row), an unlocked peek of the active entry, the
  base lock BLOCKING, the entry re-read `FOR UPDATE`.
- **Refusals.** No active entry (none, or only terminal rows; or settled
  between the peek and the lock) → `ErrNotQueued`; live → `ErrEntryLive`
  (the live entry is never preempted); yielded → `ErrEntryYielded` (`AdmitNext`
  skips a marked row whatever its order); nil `RunID` or nil `Record` →
  `ErrInvalidRequest` before any SQL. Every refusal writes nothing
  (`TestPromote_RefusalsWriteNothing`, read back).
- **Write.** Already first → `Changed=false`, positions 1/1, nothing written,
  `Record` not called. Otherwise ONE guarded UPDATE sets `order_key` to the
  minimum effective key of the OTHER unmarked held entries on the base and
  account minus 1 ms, ONLY while one is still strictly ahead (evaluated in the
  same statement; a miss is the already-first answer:
  `TestPromote_AlreadyFirstNoop`). The newest promote therefore wins, and the
  key survives `Unadmit`, `Yield` (the row sorts last while marked) and
  `ClearYield` (it rejoins at its promoted place)
  (`TestPromote_NewestPromoteWinsAndSurvivesUnadmitYieldClear`). Another
  account's rows never count (`TestPromote_AccountScoped`).
- **Record.** `Record(ctx, tx, Promotion)` is REQUIRED and runs inside the
  promotion transaction after the write and before COMMIT, only when the
  order changed. A non-nil error rolls the WHOLE promotion back and is
  returned wrapped (`TestPromote_RecordErrorRollsBack`, read as committed
  state). The server appends `merge_queue_promoted` through it with
  `audit.AppendChainedTx` on that `tx`: unlike `RecordIntentFunc` (whose
  append would run on another connection and wait on the insert's own `FOR
  KEY SHARE`), `Record` receives the transaction, and Promote only UPDATEs a
  non-key column, so no foreign-key lock on the runs row is taken.
- **Protected entries (ADR-150 D4, #5646).** On a base with a train row,
  `promoteTarget` reads the OLD train snapshot. A held entry ahead of the
  promoted one is PROTECTED, never displaced, when it is: position 1 (the
  first active unmarked entry in queue order) and busy, i.e. holding a
  candidate in any state but `invalidated` (`landed` included) or a reserved
  one; the head of the DERIVED train (after the landed filter and the
  conflict skip) holding a live candidate; or any entry whose live candidate
  an unresolved landing reservation names. The entry is then ordered
  DIRECTLY BEHIND the last protected entry: one guarded UPDATE writes ONLY
  its own `order_key`, `next.key - LEAST(1 ms, (next.key - protected.key) /
  2)`, guarded in the same statement on `(protected.key, protected.id) < (new
  key, id) < (next.key, next.id)`. A protected entry's `order_key` is never
  written, so an unpromoted position 1 never reads as `Promoted()`. Already
  directly behind it → `Changed=false`, `OldPosition = NewPosition` (2 behind
  a busy held position 1), nothing written, `Record` not called. A guard miss
  (the two keys within 2 µs) → `ErrPromoteNoRoom` with nothing written; the
  server maps it, like any unmapped store error, to 500
  `merge_queue_promote_failed`. A live position 1 is never displaced either
  way, and a base with no train row, or a held position 1 holding only
  invalidated candidates, keeps today's to-the-head promote. The key write
  runs through `reorderStep` (cause `promoted`), so `Promotion.Invalidated`
  is set and the invalidation hook runs before `Record`
  (`TestPromote_BehindBusyPositionOne`, `TestPromote_BehindDerivedHeadPastConflictHold`,
  `TestPromote_BehindReservedEntry`, `TestPromote_NoKeyRoomRefuses`,
  `TestReorder_LandedFilterPromote`; end to end in
  `integration/mcp/merge_queue_promote_test.go`).

### Promote guard

`PromoteRequest.Guard` (#6019, ADR-151 D2(c)) is OPTIONAL: nil is today's
promote. The server installs it for the officer of the watch, so the watch
decides INSIDE the base serialization and a refusal rolls everything back.

- **Call point.** Only on a CHANGED write, inside the promotion transaction
  under the base lock: AFTER the order key is written through `reorderStep`
  and `steps.invalidated()` is computed (so `PromoteCheck.Invalidated` is the
  ADR-150 D4 set, cause `promoted`), and BEFORE `recordInvalidations` (the
  hook) and `Record`. The no-change paths (already first, already directly
  behind the protected entries) and `ErrPromoteNoRoom` never call it
  (`TestPromote_NoChangeNeverCallsGuard`).
- **What it sees.** `PromoteCheck{Base, Entry, OldPosition, NewPosition,
  Passed, Invalidated}`. `Passed` is every unmarked held entry of the base
  that was ahead of the promoted entry before the write and is behind it
  after, in the OLD queue order, as `PassedEntry{EntryID, RunID, Promoted}`
  (`Promoted` is `order_key IS NOT NULL`). Only the promoted entry's key is
  written, so one read after the write (`promoteGuardPassedSQL`: strictly
  between the new and the old key) is that set. It has NO LIMIT: complete,
  never capped (`TestPromote_GuardSeesPassedEntries`,
  `TestPromote_GuardPassedIsUncapped` with 205 entries).
- **Refusal.** A non-nil error is returned wrapped (`%w`); `pgx.BeginFunc`
  rolls back the order key, the candidate invalidations and the train
  revision bump, and neither the hook nor `Record` runs
  (`TestPromote_GuardRefusalRollsBackInvalidation`, read as committed state:
  order unchanged, the verifying candidate still verifying).
- **Connections.** The Guard's reads must run on the `tx` it is handed (it
  holds the base lock); a read on another pooled connection could wait on a
  connection the lock's waiters hold. A guarded promote therefore uses ONE
  connection (`TestPromote_GuardOnSmallPoolCompletes`: six guarded promotes
  and an Enqueue on a 3-connection pool all complete). `PromoteRequest.Tx`,
  when set, runs the promotion on a savepoint of the caller's transaction
  instead of a new one on the pool: no second connection, and it commits or
  rolls back with the caller. The watch promote passes `WithLiveSeat`'s
  transaction (server `TestWatchTraffic_SaturatedPoolWatchPromotesProgress`,
  `TestWatchTraffic_SeatTxFailureRollsBackPromotion`).

### Withdraw intent

ADR-112 R3's withdraw-intent verb (#4685). A yielded entry still carries the
operator's merge intent, so the queue owns the run's merge (ADR-109) and the
inline `merge_run` is refused. `WithdrawIntent(WithdrawIntentRequest{RunID,
Record})` → `Withdrawal{Entry, LiveRunID}` takes the merge out of the queue by
SETTLING the entry, never by clearing `merge_intent_at` (0107's "set once,
never cleared" holds; no migration).

- **Order.** Promote's: the run's account (unknown run → `ErrNotFound`), the
  per-run lock, an unlocked peek of the active entry, the base lock BLOCKING,
  the entry re-read `FOR UPDATE`.
- **Refusals**, classified on the re-read row in this order: no active entry
  (none, only terminal rows, or settled between the peek and the lock) →
  `ErrNotQueued`; live → `ErrEntryLive` (never withdrawn mid-pass); no merge
  intent → `ErrNoIntent`; held but UNMARKED → `ErrEntryNotYielded` (it is
  progressing to the queue's own head-pinned merge); then any
  `merge_dispatch_claims` row for the run, `dispatched` or
  `dispatch_failed`, read inside the transaction → `ErrDispatchClaimed`,
  naming the claim's state, path and head. Nil `RunID` or nil `Record` →
  `ErrInvalidRequest` before any SQL. Every refusal writes nothing
  (`TestWithdrawIntent_RefusalsWriteNothing`, read back, including the
  claim).
- **Write.** `settleTx(..., StateDropped, ReasonIntentWithdrawn)`: only
  `state`, `eject_reason` and `settled_at` change, so `enqueued_at`,
  `merge_intent_at`, `merge_intent_sequence` and the yield columns are
  retained as history (`TestWithdrawIntent_SettlesYieldedEntryDropped`).
  `LiveRunID` is the base's live run, read inside the transaction.
- **Record.** REQUIRED, called after the settle and before COMMIT; a non-nil
  error rolls the whole withdrawal back (`TestWithdrawIntent_RecordErrorRollsBack`).
  The server appends `merge_queue_intent_withdrawn` through it on `tx`; the
  settle touches no key column, so (the `PromoteRequest.Record` precedent)
  the append takes no foreign-key lock on the runs row.
- **Ledger.** The claim is READ, never written: a `dispatch_failed` claim is
  never silently cleared, and still needs reconciliation or the operator
  re-arm (§ "Merge-dispatch ledger"). The server calls `WithdrawIntent` under
  `WithMergeIntentLock`, the lock every `ClaimMergeDispatch` caller holds,
  so no claim lands between the read and the settle.
- **Every intent lookup then reads the intent as absent.** The entry is
  terminal: `ActiveForRun` (the server's queue-ownership check and the
  delegated arm) and the held arm of the merge-candidate gate find nothing,
  `AdmitNext` never sees it, and `ReentryCandidates` / `UnresolvedEjections`
  need an `ejected` newest row, so a later red-pass eject of the dropped row
  settles nothing and the run never re-enters
  (`TestWithdrawIntent_SuppressesAutoReentry`). A later `merge_run` that the
  merge-candidate gate routes back to the queue records intent on a FRESH
  row.

### Admission-epoch CAS

A pump's decision is made against the entry as it read it; another pump may
have Unadmitted and re-admitted it since. The epoch makes that stale decision
change nothing (ADR-093 slice 2, rejection item 1):

| Write | Guard | Who |
|---|---|---|
| `Unadmit` | live AND `admission_epoch = epoch` | admission transient failure |
| `UnadmitPassed` | live AND epoch AND phase `passed` (#4876) | merge-on-pass readvance, applied outside the merge-intent lock |
| `SetPhase` | live AND epoch | admission (incl. the D8 `advancing` stamp), verdict hook, transfer re-anchor, merge-on-pass's `merging` / `settling` stamps, the D8 resume |
| `ReanchorAt` | live AND epoch | admission re-anchor |
| `SettleAt` | live AND epoch (terminal: no-op) | admission settles, merge-on-pass resume-branch settle outcomes |
| `SettlePassed` | live AND epoch AND phase `passed` (#5154) (terminal: no-op) | merge-on-pass passed-branch settles applied outside the merge-intent lock |
| `ApprovalWait` / `GateWait` / `Yield` | live AND epoch | the in-lock expired-wait judgement, the merge-gate wait (`GateWait`, out of the lock and its in-lock re-judgement; not phase-guarded), the in-lock wait enforcements' yields, admission yields |
| `ApprovalWaitPassed` | live AND epoch AND phase `passed` (#5154) | merge-on-pass `await_approval` wait applied outside the merge-intent lock |
| `YieldPassed` | live AND epoch AND phase `passed` (#4876) | merge-on-pass yields applied outside the merge-intent lock (expired `await_approval`, immediate yield) |
| `ClearYield` / `UpdateYield` / `ReanchorYielded` | held AND marked AND `anchored_head_sha` AND `yield_revision` | the yield re-probe |
| `Settle` / `Reanchor` | active (unconditional) | EXTERNAL facts only: PR resolved, cancel / re-open release, run terminal, the rebase transfer re-anchor, the merged settle after the forge accepted a queue merge |
| `MarkBuilt` / `RecordVerdict` / `AdoptVerdict` / `StartTestMergeWait` / `ReserveLanding` / `HoldForConflict` / `InvalidateCandidate` / `EjectOnTrainRed` | candidate id AND creation `train_revision` AND from-state AND the caller's `CandidateRef.AdmissionEpoch` AND `candidate.admission_epoch = entry.admission_epoch` (ADR-150 D7; `fenceCandidate`, on rows locked under the base lock) | the train builder, D6 and landing (#5647, #5648, #5649) |

Admission REBINDS the candidate fence: `AdmitNext`'s promotion to live, its
stale re-claim and `AdmitNextReclaiming`'s boot re-claim update the
admitted entry's live candidates to the new `admission_epoch` in the SAME
transaction (`rebindCandidateEpochTx`). A commit carrying the pre-bump epoch
then changes nothing, and a candidate built while its entry was held still
commits after admission
(`TestRecordVerdict_HeldBuiltCandidateCommitsAfterAdmission`,
`TestAdmitNext_RebindsWithoutInvalidating`). A plain admission changes no
order, so it invalidates nothing and leaves the train revision alone. The
occupant admission (§ "Base ownership") is the exception: it admits the
occupant's entry AHEAD of held entries, so it runs through `reorderStep` with
cause `promoted` like a `Promote`.

### Merge-dispatch ledger

`merge_dispatch_claims` (0108, approval condition D1): one row per run,
`UNIQUE (run_id)` (`merge_dispatch_claims_run_id_key`), with `state`
(`dispatched` | `dispatch_failed`), `path` (`inline` | `delegated` | `queue`),
`head_sha`, `claimed_at`, and `failed_at` / `failure_cause` on a failure.

- **`ClaimMergeDispatch(runID, path, head)`**: a plain INSERT. The UNIQUE
  constraint, not any lock, admits exactly one claim per run: a duplicate is
  `ErrAlreadyDispatched`, returned with the existing claim. Every merge
  dispatch path (queue merge-on-pass, the inline `merge_run`, the delegated
  `may_merge` arm) calls it under `WithMergeIntentLock` and BEFORE the forge;
  `ErrAlreadyDispatched` means the forge is never called.
- **After a claim, the forge outcome is classified ONCE**
  (`server.classifyMergeDispatchOutcome`, first-officer ruling R1), the same
  on all three paths:
  - **Release** (the forge guarantees nothing was applied), on TYPED
    sentinels only: our own pre-call `checks_pending` refusal
    (`forge.ErrPullRequestUnstableStatus`) and the REST merge PUT's 405 (not
    mergeable, `forge.ErrPullRequestNotMergeable`), 409 (head-SHA mismatch,
    `forge.ErrMergeConflict`) or 422 (`forge.ErrMergeUnprocessable`, wrapped
    alongside `forge.ErrValidation`), and a head-pinned GitHub dispatch's
    not-merge-ready refusal (`forge.ErrPullRequestNotMergeReady`, Conflicting
    or not, [#4676](https://github.com/kuhlman-labs/fishhawk/issues/4676)):
    the leaf refused before sending any merge PUT, so no PUT was sent and the
    forge applied nothing. A bare `forge.ErrValidation` is NOT a
    release: it also carries a generic HTTP-200 GraphQL error envelope,
    whose outcome is uncertain. A head-PINNED inline or delegated dispatch
    the forge refuses for a head mismatch
    ([#4641](https://github.com/kuhlman-labs/fishhawk/issues/4641)) carries
    `forge.ErrMergeConflict` on every arm with a
    `*githubclient.HeadMismatchError`, and its basis decides the claim
    ([#4749](https://github.com/kuhlman-labs/fishhawk/issues/4749)): the
    client pre-check (`precheck`, no mutation sent) and the pinned REST PUT's
    409 (`rest_sha`: any 409 on that PUT, which GitHub documents as a `sha`
    mismatch, so the label names the status, not a proven mismatch) are
    refusals where nothing applied and release. The
    pinned auto-merge enable's `graphql_reread` basis is NO LONGER PRODUCED
    (#4676: a pinned dispatch sends no enable) and is retained for rows and
    claims recorded before it. It named a GraphQL error, then a fresh read
    showing a different head, and is INFERRED: a GraphQL execution
    error can accompany an applied mutation, so that enable may in fact have
    armed auto-merge at the pinned head. It is UNCERTAIN: the claim moves to
    `dispatch_failed` and only reconciliation or the operator re-arm clears
    it; an empty or unrecognised basis is treated the same (fail closed). A
    bare `forge.ErrMergeConflict` with no `HeadMismatchError` (the REST PUT
    409 on the queue's leaf, the unpinned ladder, GitLab) still releases.
    The settle's `merge_dispatch_settled` row records `refusal_basis`,
    `expected_head_sha` and `observed_head_sha` as separate keys
    (`backend/internal/server/docs/merge-queue.md` § "ADR-112 forge-approval
    fold", head-pinned bullets). Before #4676 a pinned GraphQL
    error whose re-read showed the SAME head, or whose re-read failed, stayed
    a bare `forge.ErrValidation`: uncertain; an unpinned enable's GraphQL
    error still is. A pre-forge head-pin refusal
    (`ErrHeadPinnedMergeUnsupported`) is deliberately uncertain too: it is a
    deterministic capability refusal, and a release would re-dispatch into it
    (#4683, ADR-093 D4). **`ReleaseMergeDispatch(claim)`**
    DELETEs the claim as a compare-and-swap on the EXACT claim (`run_id`,
    `state = 'dispatched'`, `path`, `head_sha`, `claimed_at`); a claim that
    no longer matches is `ErrStateConflict` and is never deleted, so a
    release cannot remove another holder's claim. A later dispatch (the
    `merge_checks_pending` re-invoke, a re-advanced entry's next
    merge-on-pass) claims again.
  - **Uncertain** (everything else: 5xx, timeout, transport error, context
    cancel, 403 that may be a rate limit, 404, a generic GraphQL error):
    **`MarkMergeDispatchFailed(runID, cause)`** moves the claim to
    `dispatch_failed` (first cause and time kept). It is UPDATED, never
    deleted, so nothing re-dispatches on its own. The SAME statement marks
    the run's base occupancy, if any, uncertain (§ "Base ownership"), so it
    never moves and no typed release ends it
    (`TestBaseOwnMarkFailed_SetsUncertainAt`).
  - The ledger write runs on `context.WithoutCancel` with a bounded timeout,
    so a cancelled request cannot strand a `dispatched` claim; a release
    that does not land is recorded as `dispatch_failed` instead. Each
    outcome appends a `merge_dispatch_settled` audit row (`outcome`
    `released` | `dispatch_failed`, `path`, `head_sha`, `reason`); an
    uncertain one also logs at WARN.
- **Reconciliation before a re-arm.** Every path re-reads the PR before it
  touches the ledger (the inline, DELEGATED and queue paths re-observe a
  landed merge BEFORE settling a claim after a failed dispatch, so a merge
  that landed leaves the claim `dispatched`; the delegated path does so with
  or without a claim, except on its own checks_pending refusal, and reports
  the acted outcome `mergeDispatchLandedOnReobserve`, #4617). The next
  merge-on-pass or `merge_run` touching a run with a claim re-reads the PR:
  merged → merge-on-pass reads the claim and settles the entry merged
  (`pr_merged`) only when there is no claim or the claim names the merged
  head, else it holds `merged_claim_head_mismatch` (WARN); the inline answer
  is `already_merged`. A claim recorded at head `unresolved` (an empty gate
  head; inline or delegated only, never a queue claim) names ANY merged head,
  in merge-on-pass and in the ADR-093 D8 resume (#4617). On both paths a
  reconciled `dispatch_failed` claim appends `merge_dispatch_settled`
  `reconciled_merged`, at most ONCE per run: deduped on (run, outcome),
  atomic on Postgres (`AppendChainedDeduped` under the run-row lock), with a
  non-atomic list-then-append fallback for the in-memory fakes. Unmerged → the claim
  stands (except a crash-left queue claim still `dispatched`, which
  merge-on-pass releases: "Crash-left claims" below): merge-on-pass holds
  `merge_already_dispatched` (WARN), the inline answer is
  `409 merge_already_dispatched` naming the claim, and the merge-queue read
  surfaces it on the entry (`dispatch_claim`: state, path, head, age,
  reason).
- **Operator re-arm** (operator-only, and only for an UNCERTAIN outcome; no
  HTTP route, MCP tool or Fishhawk code path deletes a `dispatch_failed`
  claim): after confirming on the forge that the PR did not merge and
  resolving the cause, the operator removes the failed claim with
  `DELETE FROM merge_dispatch_claims WHERE run_id = '<run id>' AND state = 'dispatch_failed';`
  against fishhawkd's database. On the INLINE (and delegated) path the
  operator then re-invokes `fishhawk_merge_run`. On the QUEUE path no
  `fishhawk_merge_run` re-invocation is needed: the queue's next pump
  re-decides from scratch (the ADR-112 forge-approval fold and veto run
  in-lock) and merges at most once. A `dispatched` claim is never re-armed
  by the operator: its merge was handed to the forge (a crash-left queue
  one is released by ADR-109 Amendment A1, below). That includes an inline
  or delegated claim whose head-pinned auto-merge was ARMED BEFORE the #4676
  deploy: Fishhawk cannot re-dispatch it (a re-invoke answers
  `merge_already_dispatched`), so the operator disables that auto-merge and
  merges by hand (`backend/internal/server/docs/merge-queue.md` §
  "ADR-112 forge-approval fold", Residuals).
- **Crash-left claims (ADR-093 D8, #4298; ADR-109 Amendment A1, #4711).** A
  process that dies between `ClaimMergeDispatch` and classifying the forge
  outcome leaves a `dispatched` claim no live process owns. The server's
  restart resume (`backend/internal/server/README.md` § "Merge-queue
  durability (ADR-093 D8)") reconciles it with ONE forge re-read under the
  run's merge-intent lock and dispatches NO merge (ADR-109); its only claim
  writes are the `orphaned_by_restart` transition and, since A2 (#4862), the
  release of an open-PR orphan below (merge-on-pass step 8 keeps A1's
  release as the backstop):
  - Only a `queue`-path claim is ever reconciled or released. An `inline` or
    `delegated` claim stays `dispatched` while the forge's auto-merge is
    armed (an unpinned dispatch) or, after a synchronous head-pinned GitHub
    merge (#4676), until the pull_request webhook settles the run, which is
    normal, as is a GitLab claim: neither the resume nor
    merge-on-pass ever transitions, releases or rewrites one, and any arm
    meeting one holds with no ledger write.
  - A queue claim is crash-left only when it is observed while HOLDING the
    merge-intent lock AND its `claimed_at` is older than the database clock
    (`DatabaseNow`, never Go `time.Now()`) minus `IntentFnTimeout` (the
    ADR-108 lock fn deadline) + the pinned merge-call timeout + a margin (the
    server names the constant and its derivation); a zero `claimed_at`, an
    unreadable clock or a store with no database clock is never crash-left
    (fail closed). There is no boot-time cutoff: a younger claim holds with
    nothing written (`merge_dispatch_in_progress`) and a later tick
    re-decides.
  - Merged at the claimed head → the normal merged reconcile and tail.
    Closed unmerged → the EXISTING `MarkMergeDispatchFailed(run,
    "orphaned_by_restart")` and the entry settles closed.
  - Not merged, PR OPEN (A2, #4862) → the resume records `merge_queue_resumed`
    `{redecide, orphaned_claim_open}`, then RELEASES the claim through the
    server's one release body: a strict `merge_dispatch_settled`
    `{released, released_orphaned_claim}` row FIRST, then
    `ReleaseMergeDispatch` (the CAS DELETE on `state = 'dispatched'`), then
    returns the entry to `passed`. Ordinary merge-on-pass then decides with no
    claim standing: the ADR-112 forge-approval fold, waits and yields act as
    on any other entry, and a merge is the ordinary `ClaimMergeDispatch` and
    pinned merge (no bespoke retry). A failed row holds `resume_unrecorded`
    with the claim standing; a failed DELETE holds
    `orphaned_claim_release_failed` after the row, and the next resume
    re-judges the claim. Merge-on-pass step 8's not-claimed branch keeps the
    same release (A1) as the BACKSTOP for an orphan stranded on a non-merging
    entry before A2 (and step 1's in-lock acceptance of a merging entry after
    a stale pre-lock read): that release is CONDITIONAL on the decision's
    fold approving, so such an orphan holds the head until a qualifying
    approval arrives or the operator acts; the ADR-109 pre-yield refusal
    still never yields a claimed entry.
  - Not merged, PR read INDETERMINATE (a failed read) → the EXISTING
    `MarkMergeDispatchFailed(run, "orphaned_by_restart")` (its
    `merge_dispatch_settled` row carries reason `orphaned_by_restart`), then
    the entry HOLDS with a remedy naming the operator re-arm above. The
    queue-path re-arm needs NO `fishhawk_merge_run` re-invocation: the next
    pump re-decides. An entry in phase `settling` (the forge accepted) is
    never orphaned: PR open or an indeterminate read holds
    `settling_unconfirmed` with no ledger write.
  - What A1/A2 changed and what stays operator-only: the open-PR release
    above (the resume's, with step 8's as backstop, sharing one body) is the
    ONE automatic release of a `dispatched` claim. A `dispatch_failed`
    claim (an uncertain outcome, or `orphaned_by_restart`, including those
    left before A1) is NEVER released automatically: only reconciliation or
    the operator re-arm clears it. Nothing is retried in a loop; the
    retry-once and the moved head/base release are not implemented, and any
    later automatic retry must re-run the ADR-112 forge-approval fold and
    veto in-lock, failing closed, before calling the forge.
  - Visibility: the merge-queue read labels a queue claim
    `dispatch_claim.orphan` (`orphaned`: still `dispatched` and crash-left on
    the database clock; `orphaned_by_restart`: `dispatch_failed` with that
    cause, awaiting the re-arm), and the run read's
    `merge_candidate_queue.dispatch_claim_orphan` carries the same label. A
    released claim is deleted, so its record is the `released_orphaned_claim`
    audit row.

## Train

ADR-150's speculative train (#5646, D2, D4, D6, D7): persistence only. Nothing
here builds a candidate, runs a verify or calls the forge. `reorder.go` holds
the snapshot and invalidation core, `candidate.go` the `CandidateStore`, and
`train.go` the `TrainStore` (the `Train` and `TrainOrder` reads plus `Stop`,
`Resume`, `RecordCapabilityOutcome`, `CapabilityOutcome`, `Rebuild` and
`SetTrainBarrier`). A base with no `merge_queue_trains` row is the depth-1
fast path: every order mutation runs its write only and reads or writes no
train state (`TestReorderStep_NoTrainRowFastPath`).

- **Snapshot.** `readSnapshotTx` is ONE statement: the base's ACTIVE UNMARKED
  entries in `ListForBase`'s order (`(state = 'live') DESC`, effective key,
  id; yielded entries excluded, as `AdmitNext` skips them), scoped through
  `runs.account_id`, each with its conflict hold, barrier, live candidate,
  whether it holds a `landed` candidate and whether an unresolved reservation
  names that candidate. `deriveSlots` applies, in order: (1) the landed
  filter, dropping the LEADING run of entries holding a landed candidate, on
  BOTH snapshots, so a landed but unsettled head and its later settle leave
  the slots behind it unchanged; (2) the barrier, where the first barred
  entry TRUNCATES the train; (3) the conflict hold, where a held entry is
  SKIPPED, keeping its queue position but never a slot or a predecessor.
  Slot *i* is position *i+1* and its predecessor is slot *i−1*.
- **Order comparison.** `firstChange` returns the first index whose (entry,
  predecessor entry) differs, or the shorter length. With index-aligned
  slots a predecessor change at index *i* implies an entry change at *i−1*,
  so the predecessor term never decides a result on its own; it is kept as
  the D4 definition, and no separate counterfactual exists for it.
- **Invalidation (D4).** `reorderStep` reads the old snapshot, runs the
  write (a no-change write skips everything), reads the new snapshot and the
  pool (every live candidate of the train, by `train_id`), and invalidates
  in the same transaction: (a) every live candidate whose entry is outside
  the unchanged prefix `new[:firstChange]`; (b) for D4's per-entry events
  (`head_changed`, `base_changed`, `entry_merged`, `entry_ejected`,
  `entry_dropped`, `entry_yielded`, `promoted`, `intent_withdrawn`,
  `merge_conflict`, `branch_missing`, `operator_window`, `build_stale`,
  `pass_not_executed`), the mutated entry's own live candidate and everything behind it even when the order
  diff is empty.
  `entry_unadmitted` is NOT a rule-(b) cause: `Unadmit` and `UnadmitPassed`
  invalidate only what their order diff does. A candidate an unresolved
  landing reservation names is NEVER invalidated, and nothing in this
  package releases, replaces or resolves a reservation
  (`TestReserveLanding_InvalidationLeavesReservation`).
- **Revision.** The train revision bumps when the slot list changed or
  anything was invalidated, and on `Stop`, `Resume` and `Rebuild`. A
  candidate keeps its CREATION revision; `CreateCandidate` and
  `ReserveLanding` require the caller's observed revision to be current, so
  a builder that raced an order change re-reads (a retry, not a strand).
- **Hook.** `WithInvalidationHook(h)` installs the `InvalidationHook` every
  invalidating write calls ONCE per base per transaction, after its writes
  and before COMMIT, with the revision it left and the `[]Invalidation`
  (each names only the invalidated candidate's own id, entry, run, creation
  position and revision, head and cause). A hook error rolls the WHOLE
  mutation back (`ErrInvalidationUnrecorded`). fishhawkd installs the
  production hook (#5648, server `NewTrainInvalidationHook`), which appends
  `merge_queue_candidate_invalidated` on each invalidated candidate's run
  chain IN RUN-ID ORDER inside the invalidating transaction (which already
  holds the base lock), returns any append error (so the invalidation rolls
  back) and only then publishes each branch to the server's pending
  branch-deletion set. A HOOKLESS store
  still invalidates, so state stays correct and no mutation is refused, and
  logs one warning naming the count and the causes; rows invalidated
  hookless carry NO audit row (`TestReorder_HooklessStoreInvalidates`).
  `CreateCandidate` refuses on a hookless store (`ErrNoInvalidationHook`), so
  in production no candidate exists to be invalidated unaudited.
- **Causes.** The closed `InvalidationCause` vocabulary: `entry_joined`,
  `head_changed`, `base_changed`, `entry_merged`, `entry_ejected`,
  `entry_dropped`, `entry_unadmitted`, `entry_yielded`, `yield_cleared`,
  `promoted`, `intent_withdrawn`, `merge_conflict`, `barrier_changed`,
  `train_stopped`, `base_tree_changed`, `depth_changed`, `branch_missing`,
  `operator_window` (ADR-156 D3: a candidate build whose result commits
  while an operator merge window stands; § "Operator merge window"),
  `build_stale` (a candidate left building past the build bound, or whose
  build failed) and `pass_not_executed` (D3's fetch-failure class: the
  candidate's pass could not run at Cₖ) — 20 causes, pinned by
  `TestInvalidationCause_ClosedSetAndRuleB`.
- **Order-changing writes** (each through `reorderStep`): `Enqueue`'s insert
  (`entry_joined`), base-change drop on the old base (`base_changed`), and
  same-base re-anchor arm (`head_changed`, then the held-entry yield mark,
  `entry_yielded`); `Settle`, `SettleAt` and `SettlePassed` (`entry_merged`,
  `entry_ejected`, `entry_dropped`); `Unadmit`, `UnadmitPassed`
  (`entry_unadmitted`); `Yield`, `YieldPassed` (`entry_yielded`);
  `ClearYield` (`yield_cleared`); `Promote` (`promoted`); `WithdrawIntent`
  (`intent_withdrawn`); `Reanchor`, `ReanchorAt`, `ReanchorYielded`
  (`head_changed`, only when the anchor moved); `HoldForConflict`
  (`merge_conflict`); `InvalidateCandidate` (the candidate-scoped causes
  `branch_missing`, `merge_conflict` at position 1 only, `head_changed`,
  `base_changed`, `build_stale`, `operator_window`, `pass_not_executed`;
  each is a rule-(b) cause because the call changes no order, so a non-(b)
  cause would commit an EMPTY invalidation; anything else is
  `ErrInvalidRequest`, `TestCandidateStore_InvalidateCandidateCauses`);
  `SetTrainBarrier` (`barrier_changed`). `Stop` (`train_stopped`) and
  `Rebuild` (`base_tree_changed`, `depth_changed`) invalidate every
  unreserved live candidate (`invalidateAllTx`).
- **Deliberately NOT order-changing:** `SetPhase`, `MarkMergeIntent`,
  `ApprovalWait`, `ApprovalWaitPassed`, `GateWait`, `UpdateYield`, the
  dispatch ledger, `AdmitNext` and `AdmitNextReclaiming`. Admission picks the
  entry that is already first, so it changes no slot; it only rebinds the admitted entry's
  candidates to the new epoch (§ "Admission-epoch CAS").
- **Stop and resume (D6).** `Stop(StopRequest{Base, Reason, Detail})`
  ensures the train row and stamps `stopped`, `stopped_at` (database clock),
  `stop_reason` (required; D6's is `StopReasonLandedTreeMismatch`) and
  `stop_detail`, invalidates every unreserved live candidate
  (`train_stopped`) and bumps the revision. A repeat on a stopped base keeps
  the FIRST stop and writes nothing (`Changed=false`). The stop is a row, so a
  restart restores it by reading `Train` (`TestStop_PersistsAndInvalidatesUnreserved`
  reads it through a NEW store). A stopped train refuses `CreateCandidate`
  and `ReserveLanding` (`ErrTrainStopped`). `Resume(ResumeRequest{Base,
  StoppedAt, Actor, Reason, Record})` requires `Record`, as `Promote` does,
  and is ONE guarded UPDATE on `stopped AND stopped_at = req.StoppedAt`, so
  a stale resume never clears a newer stop. It clears `stopped`, records
  `resumed_at` (database clock), `resumed_by` and `resume_reason`, RETAINS
  the stop columns as history, bumps the revision and calls
  `Record(ctx, tx, TrainResumed)` before COMMIT; a `Record` error rolls it
  back. Not stopped, or stopped at another instant, is `ErrStateConflict`
  with nothing written (`TestResume_RecordsOperatorResume`). A later stop
  leaves the previous resume record in place; `Stopped` is the authority.
- **Capability (D1).** `RecordCapabilityOutcome(base, present|absent)`
  stamps `capability_outcome` and `capability_recorded_at` on the database
  clock on EVERY call (the newest pass decides) and reports whether the
  outcome changed; it invalidates nothing (a D1 input change is the caller's
  `Rebuild(depth_changed)`). `CapabilityOutcome(account, repo)` reads the
  NEWEST outcome across the repository's bases in that account, D1's
  per-repository clamp input (`TestCapabilityOutcome_NewestPerRepoAccountScoped`).
- **Barrier (D2).** `SetTrainBarrier(entryID, reason)` runs through
  `withEntry` and `reorderStep` (`barrier_changed`) with the closed set
  `{no_verify_command}`; `""` clears it. Setting it truncates the train at the
  entry, so its candidate and every one behind it are invalidated and
  `CreateCandidate` refuses them; clearing it invalidates nothing and bumps
  the revision. An unchanged barrier writes nothing; a settled entry is
  `ErrStateConflict` (`TestSetTrainBarrier_TruncatesAndClears`).
- **Candidates (D7).** `CreateCandidate` refuses, writing nothing, an
  invalid request, a hookless store, a stopped train, a stale revision, an
  entry that is not the derived train's slot `Position−1` at `HeadSHA`
  (inactive, yielded, conflict-held, behind a barrier or another account's
  entry all fail this one check), a predecessor that is not that slot's
  predecessor's live BUILT candidate (id, Cₖ₋₁ and tree), an entry already
  holding a live candidate, a base ANOTHER run occupies (`ErrBaseOccupied`,
  #4832; the entry's own run's occupancy is not a refusal) and a train
  already holding *d* live candidates (`ErrTrainFull`). Results commit through the fence in § "Admission-epoch
  CAS". `RecordVerdict` upserts the verdict on the candidate's OWN key
  (INSERT ... ON CONFLICT on the expression index
  `merge_queue_verdicts_key_idx`); `AdoptVerdict` takes a stored outcome
  only on an exact key match (`ErrNoReusableVerdict`); `ReusableVerdict`
  matches every key term, the account by IS NOT DISTINCT FROM, so an
  untenanted verdict persists and is reused by an untenanted key only.
  `StartTestMergeWait` stamps a passed candidate's start ONCE on the
  database clock and judges expiry there (`TestStartTestMergeWait_PersistsStartOnce`).
  `HoldForConflict` sets the D6 hold on a building or verifying candidate's
  entry past position 1 (a position-1 conflict is the depth-1 cycle's,
  `ErrStaleCandidate`).
- **Train-red ejection (D6, #5648).** `EjectOnTrainRed(ref, EntryEpoch,
  LiveHeadVerifiedTreeSHA, Reason)` settles a failed candidate's entry
  ejected under the base lock ONLY when the candidate is current
  (`fenceCandidate`, from-state `failed`), its entry is active at
  `EntryEpoch`, the candidate is its entry's derived slot built on the slot
  ahead's live candidate, and EVERY slot ahead holds a live candidate in
  state `passed` — except a LIVE position 1, which counts only when
  `LiveHeadVerifiedTreeSHA` is non-empty and equals that slot's candidate
  tree. The settle runs through the fenced `settleStep` core (its
  `entry_ejected` step invalidates the candidate and everything behind it
  through the hook); any failed check writes nothing and answers
  `Settled=false` with the check in `Refusal`, so the red stays held
  (`TestCandidateStore_EjectOnTrainRed`).
- **Locked liveness read (#5648 K2).** `CandidateLiveUnderBaseLock(base, id)`
  reads whether a candidate is live in a transaction holding the SAME
  per-base advisory lock every invalidating transaction holds until COMMIT,
  so the branch-deletion drain waits out an in-flight invalidation instead
  of reading its pre-commit row (`TestCandidateStore_CandidateLiveUnderBaseLock`).
- **`ErrBaseOccupied`.** The exported sentinel (wrapping `ErrStateConflict`)
  `CreateCandidate` and `StartCandidatePass` answer when a run OTHER than the
  candidate's occupies the base (`merge_base_occupancies`). Nothing was
  written; a train pump treats it, like `ErrStaleCandidate` from
  `StartCandidatePass`, as "skip this candidate this pump" (no eject, no
  invalidation).
- **Reservation (D7).** `ReserveLanding(ref, trainRevision)` refuses, writing
  nothing, a stopped train, an unresolved reservation on the base
  (`ErrReservationHeld`; the partial unique index backs it), a candidate not
  `passed` at `ref`, an entry no longer anchored at the candidate's head, a
  train revision moved since the caller read it, and a candidate whose entry
  does not head the derived train. `UnresolvedReservation(base)` is the
  read.

## Reasons

The store writes two reasons itself: `base_changed` (`ReasonBaseChanged`,
`Enqueue`'s base change) and `intent_withdrawn` (`ReasonIntentWithdrawn`,
`WithdrawIntent`, both dropped). Every other reason is the caller's string. It READS one: `ReentryCandidates`
matches `ReentryReason` (`verify_failed`), the only ejection ADR-093 D4
re-enters automatically. ADR-092's set (owned by the server
serializer): dropped `run_terminal`, `run_cancelled`, `pr_merged_externally`,
`pr_closed`, `base_changed`; ejected `verify_failed`, `advance_conflict`,
`pass_not_startable`. Re-open releases (#4352, server-owned, dropped):
`reopened_for_fixup`, `reopened_for_conflict_resolution`, `head_reset`.

## Base ownership

ADR-152 D1-D2 (#4832, migration 0126). `merge_base_occupancies` holds one
row per run whose merge-dispatch claim is bound to a base: the run OCCUPIES
that (account, repo, base) until its dispatch is observed merged or closed,
or a first dispatch's typed refusal ends it. Two capabilities, each pinned on
`PostgresStore` and reached by type assertion: `BaseOwnershipStore`
(`store_ownership.go`, `store_ownership_claim.go`) and `OccupancyStore`
(`store_occupancy.go`).

**Who owns a base.** `OwnershipSnapshot.Owned()` is the ONE decision the
read-only pre-check (`BaseOwnership`) and the claim (`ClaimMergeDispatchAt`
with `RequireBaseFree`) share. It follows ADR-152 D1 as amended by
Amendment A2 (docs/adr/152-per-base-merge-ownership.md), in this order:

1. the run's own claim in any state → not owned (the claim's UNIQUE `run_id`
   answers, so a `dispatch_failed` claim is `merge_already_dispatched`);
   then an operator merge window IN EFFECT on the base
   (`MergeWindowInEffect`) → owned (ADR-156 D5; a waiting window owns
   nothing; § "Operator merge window");
2. the run's own live or held entry on THIS account, repo and base that
   carries NO merge intent → owned (A2 item 3: only an intent-bearing own
   entry is excluded; that run is refused `merge_queue_owns_merge` before the
   pre-check and merges through the queue's merge-on-pass);
3. another run's live entry → owned;
4. another run's unresolved landing reservation on the base's train → owned;
5. another run's occupancy → owned;
6. another run's held entry, yielded included → owned, for the occupant too
   (A2 item 2: an occupant re-claims inline only on an otherwise empty base;
   otherwise it enqueues and admission admits its entry next);
7. otherwise not owned.

**The occupant's own entry goes next (A2 item 1).** On a base the run X
occupies, admission admits only X's own non-yielded held entry, ahead of
other runs' held entries (an ADR-150 D4 order mutation: a reorder recorded as
`promoted` invalidates the suffix it changes; an entry already first is a
plain admission). It is not admitted while another run's entry is live, and a
protected position (`promoteTarget`: a busy position 1, the derived train's
head holding a live candidate, or an entry a landing reservation names) is
never displaced: X's entry is placed directly behind the last protected
entry, as a promotion would place it, and the base waits for D2's End or
Bound. A yielded X entry rejoins only through ADR-112's re-probe clear.

**The claim.** `ClaimMergeDispatchAt` runs ONE transaction under the base
lock: the run's existing claim → `ErrAlreadyDispatched`; on path `queue` the
claiming entry must still be the base's live entry at its admission epoch
(`ErrClaimEntryNotLive`, nothing written, the forge never called); with
`RequireBaseFree` an owned base → `*BaseOwnedError` (`errors.Is
ErrBaseOwned`); then the claim INSERT and the occupancy UPSERT commit
together. `occupied_since` is kept across re-claims of the same base.

**Uncertain never moves.** `uncertain_at` is set when the dispatch outcome
is unknown: `MarkMergeDispatchFailed` (in its own statement) and
`MarkMergeBaseOccupancyUncertain` (the orphan release). An uncertain
occupancy never moves: a re-claim on another repo or base, or a base-less
one, is `ErrOccupancyBaseMismatch` and rolls the whole claim back. The typed
release (`ReleaseMergeDispatch`) and the operator re-arm DELETE never touch
the occupancy, so a re-arm keeps the base occupied with no admission gap
(`TestBaseOwnRearm_KeepsOccupancy`).

**Admission.** Inside admit's base lock, after the live check: an
unoccupied base runs today's held select. On a base occupied by exactly one
run X, X's own UNMARKED held entry is admitted ahead of the first held entry
(`Admission.Occupant`), reordering the train like a `Promote`. The store
admit NEVER clears a yield marker: a yielded occupant entry rejoins only
through the ADR-112 re-probe clear (`ClearYield` and its
`merge_queue_yield_cleared` row). Otherwise (X has no unmarked held entry,
or two runs occupy the base) nothing is admitted and `Admission.Occupied`
names the occupants. This occupancy predicate (`admitOccupiedTx`) is the
extension point ADR-156's merge window
([#5753](https://github.com/kuhlman-labs/fishhawk/issues/5753)) will widen.

**Ending.** `EndMergeBaseOccupancy(EndRequest{RunID, Reason, OnlyIfCertain,
Record})` is the ONE ending (`pr_merged` | `pr_closed` | `released`): it
reads the occupancy unlocked, takes its base lock, re-reads it `FOR UPDATE`
(a move in between is `ErrStateConflict`, nothing written), DELETEs it (only
a certain one with `OnlyIfCertain`) and calls `Record` in the same
transaction before COMMIT, so a failed record keeps the occupancy standing
(fail closed). `ended=false` with no error when there is nothing to end; a
repeat is a no-op (`TestBaseOwnEnd_Lifecycle`). The server's single ender
calls it; nothing else deletes an occupancy (a run deletion cascades).

**Reads** (database clock): `OccupiedBases` (an occupied base may have no
active entry), `OccupanciesForBase` and `OccupanciesOlderThan(bound)` (each
with its run's claim state, `""` for none, its stored failure cause and its
age; a non-positive bound is `ErrInvalidRequest`), and
`DispatchedClaims(path)` (each claim still `dispatched` with its occupancy or
nil, and its age). `WithStandingOccupancy(run, occupiedSince, fn)` runs fn in
one transaction holding the base lock and the occupancy row lock only while
the occupancy with exactly that `occupied_since` stands, else
`ErrOccupancyGone` with fn not run (`TestBaseOwnWithStandingOccupancy`).

**Tenancy.** `account_id` is NULL for the untenanted scope, written from
`runs.account_id` inside the claim transaction, never from caller input. RLS
is OFF by design, as for the entries and the dispatch ledger: every read and
write scopes by account with `IS NOT DISTINCT FROM`, so another account's
occupancy neither blocks nor is disclosed.

**Lock order.** The server's merge-intent SESSION lock (§ "Merge-intent
lock"), then the base xact lock, then rows: `BaseOwnership`,
`ClaimMergeDispatchAt` and admit take the base lock before any occupancy row
lock; `EndMergeBaseOccupancy` and `WithStandingOccupancy` read the
occupancy's base UNLOCKED first, so they too take no row lock before the
advisory lock.

## Operator merge window

ADR-156 (#5753): an operator schedules an outside merge of ONE run-less pull
request on a base between line turns. `store_window.go` is the
`MergeWindowStore` capability on `PostgresStore`; callers reach it through a
type assertion, so fakes are untouched.

- **Record (0127).** `merge_windows`: one row per window, per (account,
  repo, base ref). `account_id` is the caller's account, never the request
  body; `opened_by` / `closed_by` are server-derived actors. At most ONE
  window STANDS (`closed_at IS NULL`) per base: `OpenMergeWindow` refuses
  `ErrMergeWindowExists` under the base lock, and the partial unique index
  over `COALESCE(account_id, nil UUID)` is the backstop (its 23505 is not
  mapped to the typed error). A window WAITS until `effective_at` is set,
  and is IN EFFECT from then until it closes. RLS is off, as for 0101/0108/
  0126; every statement carries an explicit account predicate.
- **Open.** One transaction under `lockKey(base)`: the one-window check,
  then the PR-has-run check, then the INSERT, then the caller's `Record`
  before COMMIT. The PR-has-run check selects the runs in the base's account
  and repository that are non-terminal or hold an active entry and compares
  `PRNumberOf(pull_request_url)` with the requested number, so URL text
  equality is never the test (`ErrMergeWindowPRHasRun`). It runs at open
  only: a run that later adopts the pull request is not re-checked (an
  accepted residual, X8e).
- **Close.** `ReleaseMergeWindow` (reason `released`, `closed_by` the
  actor; scoped to the caller's account and repository, `ErrMergeWindowNotFound`
  outside it; any operator allowed to release may release any window in
  scope, not only its opener) and `CloseMergeWindow` (`pr_merged` with an
  optional `merge_commit_sha`, or `pr_closed`). Both are idempotent: an
  already-closed window answers `closed=false` and writes nothing.
- **Bounds (D6).** `wait_bound_seconds` runs from `opened_at`,
  `open_bound_seconds` from `effective_at`; the server resolves both (the
  per-request override, else configuration). `PageWaitOverdue` stamps
  `wait_paged_at` ONCE on a waiting window past its wait bound and never
  closes it; `ExpireOpenBound` closes an in-effect window past its open bound
  with `open_bound_expired`, once. Each window is its own transaction under
  its base lock with `Record` before COMMIT. Both read only stored
  timestamps on the database clock (`clock_timestamp()`), never the forge,
  so the bounds survive a restart and a failing forge read never extends or
  suppresses them (X7).
- **Forge error.** `RecordWindowForgeError` stamps `last_forge_error` /
  `_at` on a standing window; the server passes only a sanitised detail and
  the store truncates to `MaxWindowForgeErrorBytes` (512) on a rune boundary
  as a backstop (the column CHECK caps it too). `ClearWindowForgeError`
  clears both after a good read.
- **Take-effect (D4).** `TryTakeEffect` re-reads the window under its base
  lock and stamps `effective_at` only when NONE of these stands, each a
  separate named check (`TakeEffectBlockers`):
  (a) `running_pass`: a live entry in phase `verifying`; a candidate in
  state `verifying` with `pass_started_at` set (0127; a built candidate whose
  pass has not started does not block); or a live entry whose run holds an
  unsettled non-`fan_in` merge-candidate trigger (no same-stage
  `merge_candidate_verified` row at a later chain sequence), whatever the
  entry's phase, so a started pass is visible from its trigger append until
  it settles;
  (b) `landing_head`: a live entry in phase `passed` with merge intent;
  (c) `green_prefix`: the position-1 candidate `passed`, its entry active
  and neither yielded nor train-conflict held (a yielded or held entry needs
  re-admission before it can land);
  (d) `landing_reservation`: an unresolved landing reservation;
  (e) `outstanding_dispatch`: an occupancy whose ledger claim is
  `dispatched` or `dispatch_failed` (the claim row joined to its occupancy),
  or a live entry in phase `merging` or `settling`.
  It returns the blockers it saw; `Record` runs before COMMIT. A test-only
  seam (`afterTakeEffectBlockerReadHook`) runs between the blocker read and
  the UPDATE.
- **Barrier seams (D3) for the barrier slice and #5648.**
  `MergeWindowStandsTx(ctx, tx, base)` reads the standing window row-locked,
  and `MergeWindowInEffectTx` narrows it to an in-effect one. Both REQUIRE
  the caller to hold `lockKey(base)` in `tx`: admission, candidate creation
  and pass start check them in the same transaction as their existing
  compare-and-swap. `ErrMergeWindowBarrier` is their refusal;
  `ErrMergeWindowInEffect` is the in-effect claim refusal; `Admission.Window`
  names the window that kept an admission from admitting.
- **Barrier wiring (D3, D5).** Each check runs under the base lock in the
  write's own transaction and writes nothing when it refuses:
  - *Admission* (`admit`): after the live check and BEFORE the occupancy
    gate, so the A2 occupant exemption is barred too; a standing window
    answers `Admission{Window}` with nothing admitted. A stale live re-claim
    and a live entry holding the line are untouched.
  - *Atomic pass start (W2).* `StartEntryPass` refuses a standing window
    (`*MergeWindowBarrierError`, `errors.Is ErrMergeWindowBarrier`, naming
    the window; `Record` is not called), then calls `Record` (the server's
    trigger append), then compare-and-swaps the run's live entry on the
    base to `verifying` from ANY pre-pass phase (`admitted`, `advancing`,
    `unverified` and `passed`: a same-base rebase keeps `passed`, approval
    condition C2), then commits. A non-live entry, or one `verifying`,
    `merging` or `settling`, commits the trigger alone. A `Record` error or
    a crash before COMMIT rolls both back, so a committed `verifying` phase
    always has its trigger; take-effect blocker (a) also counts a live
    non-`fan_in` trigger whatever the phase, so a started pass is visible
    from its trigger append until it settles. `StartCandidatePass` is the
    same shape for a candidate in state `verifying`, stamping
    `pass_started_at` (kept when already set). AFTER its window check (so
    ADR-156's refusal precedence is unchanged) it also refuses, with `Record`
    not called, a candidate whose admission epoch differs from its entry's
    and an entry that is LIVE or terminal (`ErrStaleCandidate`), and a base
    another run occupies (`ErrBaseOccupied`); #5648 S2,
    `TestCandidateStore_StartCandidatePassFences`.
  - *Return to place (W1).* `ReturnEntryToPrePass` is `Unadmit` with a
    `verifying` phase compare-and-swap: the entry returns to held at its
    ORIGINAL `enqueued_at`, phase and `admitted_at` cleared, so the next
    admission after close re-admits it first. Its `entry_unadmitted` step
    invalidates only what the order diff does: none for the FIFO-first
    entry; an entry admitted ahead of its FIFO place (a promote or the A2
    occupant admission) can move back, which is an accepted residual.
    `ReturnCandidateToPrePass` clears `pass_started_at` and never
    invalidates.
  - *Candidates.* `CreateCandidate` refuses after the stopped-train check.
    A late `MarkBuilt` (the build result commits while a window stands)
    records no `Cₖ`: it invalidates the candidate and everything behind it
    with `operator_window`, COMMITS that, and then answers
    `*MergeWindowBarrierError`. `ReserveLanding`, `RecordVerdict`,
    `AdoptVerdict`, `InvalidateCandidate`, `Rebuild`, `Stop` and the sweeps
    are NOT gated.
  - *In-effect claim refusal (D5).* `ClaimMergeDispatchAt`, after the
    run's own-claim check, refuses every base-bound claim while a window is
    IN EFFECT: `*BaseOwnedError` with `RequireBaseFree`, else
    `ErrMergeWindowInEffect`. The server's earlier merge-on-pass hold is the
    primary stop; this is the backstop. `MergeWindowPassStarter` names the
    four pass methods for the server's type assertion.
- **Reads.** `StandingMergeWindows` (the pump tick, so a window-only base is
  covered); `MergeWindowForBase` (unlocked: the queue read; #5721's
  ADR-152 D4 record reads `MergeWindowsForAdvance`, § "External advances"); `MergeWindowStands` and `MergeWindowInEffect` (their
  `Tx` forms in their own transaction under the base lock: the X1 post-CAS
  slot-grant re-check and the merge-on-pass hold); `BaseOccupancies`, which
  lists each ledger-claim occupancy (`ledger_claim`, with its run) and an
  IN-EFFECT window (`operator_window`, run nil, with its window id and pull
  request). A waiting window is not an occupancy (D1). `OccupanciesForBase`
  is unchanged.
- **Pool identity (X8b).** `Pool()` answers the store's pool. The server
  compares it with `audit.PostgresPool` of its (unwrapped) audit repository,
  so a `Record` callback's `audit.AppendGlobalChainedTx` rides the same
  database as the window write it records.
- **Audit.** The `Record` callbacks append `merge_window_opened`,
  `merge_window_in_effect`, `merge_window_wait_overdue` and
  `merge_window_closed`: run-less global-chain rows, withheld from run-bound
  and watch-seat readers (audit `categories.go`).
- **Lock order.** As § "Atomicity and lock order": the in-process stage
  admission fence (when held) before the base advisory lock, then rows. Every
  window method reads the window's base unlocked first, then takes the base
  lock, then re-reads the row `FOR UPDATE`.

## External advances

ADR-152 D4, as amended by ADR-156 D5 (#5721): a base advance that is NOT a
queue landing, on a base in scope, is recorded once in
`merge_queue_external_advances` (migration 0132). `store_external_advance.go`
is the persistence half; the server's push observer decides scope and
attribution and calls it (server `docs/merge-queue.md` § "External
advances"). `ExternalAdvanceStore` is the capability, pinned to
`PostgresStore`; callers reach it by type assertion.

- **Identity.** One row per `(account, repo, base_ref, observed_tip_sha)`:
  a unique index over `COALESCE(account_id, nil UUID)`, so the untenanted
  scope is one scope and each account is its own. A replayed push (a fresh
  delivery id, or a restarted server on the same database) writes nothing.
- **`RecordExternalAdvance`.** Validates (below), then in ONE transaction:
  the account scope (an `AttributedRunID` must name a run whose
  `account_id IS NOT DISTINCT FROM` the base's, else
  `ErrAttributedRunAccountMismatch`; a `WindowID` must name a window on the
  same account, repository and base ref, else
  `ErrExternalAdvanceWindowMismatch`), then `INSERT ... ON CONFLICT DO
  NOTHING` on the identity. A fresh insert runs `Record` before COMMIT (the
  server's `merge_queue_external_advance` global-chain append through
  `audit.AppendGlobalChainedTx`); a `Record` error rolls the insert back. A
  conflict answers the existing row with `recorded=false` and runs no
  `Record`. A refusal writes nothing. `attributed_run_id` and `window_id`
  carry no foreign key, so a record outlives a run or window delete; the
  scope check is at write time.
- **Validation** (`ErrInvalidRequest`, before any SQL): a valid base; a
  non-empty tip; a pull request (`PRNumber > 0`) or a pushed commit; a
  pull-request URL only with its number; a basis from the closed vocabulary
  paired with its ONE attribution (fishhawk: `queue_claim_other_head`,
  `queue_claim_dispatch_failed`, `dispatch_claim`, `dispatch_settled`;
  external: `merged_by`, `push_sender`; unknown: `pr_evidence_unreadable`,
  `runs_unreadable`, `claim_unreadable`, `settled_unreadable`,
  `evidence_timeout`, `no_actor`, `pr_association_missing`); a fishhawk attribution names its run and
  no other attribution names one; a window id names the window's own merged
  pull request; `PrescanReadFailed` is `""`, `ownership` or
  `merge_windows`, and `merge_windows` carries no window id. The actor is
  sanitised by the server and truncated here to
  `MaxExternalAdvanceActorBytes` (256) on a rune boundary as a backstop.
- **Pre-scan evidence field.** `PrescanReadFailed` names the ONE pre-scan
  read that failed while the other established the base in scope (approval
  condition K6). It is evidence, never an attribution: the record keeps the
  attribution its forge and run evidence support. A window-base record whose
  window read failed carries no `window_id`, and the field says why.
- **`ExternalAdvanceRecorded`.** The replay pre-check the observer runs per
  base before any forge read.
- **`ExternalAdvancesForBase`.** The base's records newest first
  (`observed_at`, then id), account-scoped, at most `limit`
  (1..`MaxExternalAdvancesRead`, 100); never nil.
- **`OwnedBasesForRef`.** Every account's base on `(repo, base_ref)` the
  queue owns for D4: a live or held entry (a yielded entry is held) or an
  unresolved landing reservation on the base's train. Terminal entries and
  resolved reservations own nothing. Unlocked, one row per account; never
  nil.
- **`MergeWindowsForAdvance`.** Every account's window on `(repo,
  base_ref)` an advance to `tip` falls under, IN EFFECT only
  (`effective_at` set): a standing window, or a closed one whose
  `merge_commit_sha` is the tip. A waiting window is excluded: a merge while
  it waits is an ordinary outside merge (ADR-156 D5). Never nil.
- **`ExternalAdvanceDispatchWithin`.** The PR-less advance's positive "not
  the queue" evidence: whether the base, account-scoped, carries a dispatch
  claim (either state, any path) of a run with a queue entry on the base
  claimed at or after the database clock minus `within`, or of a run whose
  occupancy still stands on the base (not time-bounded: a standing
  occupancy is a dispatch in flight). `within` must be positive. Only
  `false` lets the server record a PR-less advance `external`; a read error
  is never "none".
- **Occupied bases.** No new read: the queue read reuses
  `OccupiedBases(ctx)` (§ "Base ownership") and filters by account and
  repository in the handler (approval condition K1).
- **Tenancy.** RLS is OFF, as for 0126 and 0127; every read and write
  scopes by account explicitly.

## Atomicity and lock order

Every mutation is ONE transaction on ONE pooled connection under
`pg_advisory_xact_lock(lockKey(account, repo, base))` — a BLOCKING lock (a
mutation waits its turn; it never answers without deciding) whose key is the
first 8 bytes of `sha256("fishhawk:mergequeue:" + account-or-"untenanted" +
0x00 + repo + 0x00 + base)`, a domain disjoint from `concurrency.lockKey`.

- `Enqueue`: per-run lock (`"fishhawk:mergequeue-run:" + run id`) → peek the
  run's active entry → every base lock it needs (new base, and the active
  entry's base) in ascending key order → re-read the peeked entry `FOR UPDATE`.
  The run lock serializes every Enqueue of one run, so the peeked entry can
  only stay put or be settled by a by-entry mutation; a settled one is treated
  as absent (fresh row), never re-anchored
  (`TestEnqueue_EntrySettledBetweenPeekAndLockGetsFreshRow`).
- By-entry mutations (`Unadmit`, `UnadmitPassed`, `SetPhase`, `Reanchor`, `Settle`, `SettlePassed`,
  `MarkMergeIntent`, `ApprovalWait`, `ApprovalWaitPassed`, `GateWait`, `Yield`, `YieldPassed`, `ClearYield`, `UpdateYield`,
  `ReanchorYielded`): read the entry's base → its base lock → the row
  `FOR UPDATE`. `repo`/`base_ref` never change on a row, so the derived key
  stays correct.
- `AdmitNext` / `AdmitNextReclaiming` (one shared admit transaction): the
  base lock → the live check (and its re-claim, whose `Record` runs under the
  base lock and the live row's lock, before COMMIT) → the occupancy gate
  (§ "Base ownership") → the first unmarked held row by effective key.
- `ClaimMergeDispatchAt` and `BaseOwnership`: the base lock (none for a
  base-less read or claim) → the occupancy row `FOR UPDATE`;
  `EndMergeBaseOccupancy` and `WithStandingOccupancy`: an unlocked read of
  the occupancy's base → its base lock → the row `FOR UPDATE`.
- `Promote` and `WithdrawIntent`: per-run lock → peek → the entry's base
  lock → the row `FOR UPDATE` (Enqueue's order with one base).
- Train writes: `Stop`, `Resume`, `RecordCapabilityOutcome` and `Rebuild`
  take the base lock, then the train row `FOR UPDATE`; `SetTrainBarrier` is a
  by-entry mutation; the candidate writes (`withCandidate`) read the
  candidate's base unlocked → its base lock → the candidate row and its entry
  row `FOR UPDATE`; `CreateCandidate` takes the base lock, then the train and
  entry rows. Every order mutation's `reorderStep` and its hook run inside
  the mutation's own transaction under that base lock, so concurrent
  mutations of one base invalidate each candidate exactly once
  (`TestReorder_ConcurrentMutationsSerialize`).

No path takes a row lock before an advisory lock, and multi-key acquisition is
ascending, so the order is acyclic. The one-live-per-base guarantee is the
base lock: `TestAdmitNext_LockSerializesTheLiveCheck` (deterministic, parks an
admitter between its live check and its held select) and
`TestAdmitNext_ConcurrentAdmittersAdmitExactlyOne` (8 goroutines) both go RED
with the lock removed. Reads (`ActiveForRun`, `ListForBase`,
`RecentLineTurns`, `ActiveBases`, `LatestForRun`, `UnresolvedEjections`,
`ReentryCandidates`) are single statements without the lock.

Every time comparison uses the database clock (`clock_timestamp()`); no Go
`time.Now()` value is passed into SQL (the marker CASes pass back a
`yielded_at` READ from the row, compared for equality, never against the
clock; `AdmitNextReclaiming`'s `AdmittedBefore` is an instant READ from
`DatabaseNow`).

### Merge-intent lock

`WithMergeIntentLock` serializes the server's merge-intent decision for one
run across requests AND processes: read the entry, append
`merge_queue_entered`, then `Enqueue{MergeIntent}` / `MarkMergeIntent`. The
append runs on its own connection, so the decision cannot share one
transaction with the write.

- **Lock.** A SESSION-level `pg_try_advisory_lock` on
  `sha256("fishhawk:mergequeue-intent:" + run id)`, taken through
  `pglock.WithSessionLock` and held on one dedicated pooled connection that
  runs no transaction while `fn` runs on others (the shape every pglock
  helper shares; contract in the `backend/internal/pglock` package doc). The
  session is never idle in a transaction, so a server-side
  `idle_in_transaction_session_timeout` cannot end it mid-`fn`
  (`TestWithMergeIntentLock_SurvivesIdleInTransactionTimeout`). The domain
  is disjoint from the per-run Enqueue key, so `fn`'s own Enqueue never
  waits on its holder.
- **Lapse.** After `fn` the lock is released with `pg_advisory_unlock`.
  When that fails or finds no lock (the session died mid-`fn`, so another
  holder may have overlapped it), a nil from `fn` becomes
  `ErrIntentLockLapsed` wrapping `pglock.ErrLockLapsed`
  (`TestWithMergeIntentLock_LapsedSessionSurfaces`). A connection whose
  lock or unlock query failed is closed before release, so a lock-holding
  session never returns to the pool.
- **Connection budget.** A holder keeps one connection for its lock and its
  `fn` uses at most one more at a time. Holders draw on the pool-wide
  `pglock.BudgetFor(pool)` budget, shared with every pglock helper on the
  same pool (`run.WithConsolidatedPROpenLock`, `refinement.WithFilingLock`),
  not a per-store bound (`TestWithMergeIntentLock_SharesThePoolBudget`). It
  admits `pglock.HolderLimit` = max(1, (`MaxConns` − `pglock.ReservedConns`)
  / 2) concurrent holders, with `ReservedConns` = 2 (4 of fishhawkd's 10),
  so at least 2 connections stay free for non-lock work even when every
  slot is taken, and concurrent merges of DISTINCT runs make progress
  without any caller timeout
  (`TestWithMergeIntentLock_DistinctRunsSaturatingThePoolProgress`: eight
  runs on a 6-connection pool). A pool of fewer than `pglock.MinPoolConns`
  (4) connections refuses every holder with `pglock.ErrPoolTooSmall`.
  Detached work `fn` spawns (the server's detached queue pump) is ordinary
  non-lock load bounded by its own context, not `fn`'s extra connection.
- **fn deadline.** `fn` gets a `context.Context` bounded by
  `intentFnTimeout` (90 s since ADR-093 slice 2: the fn now also covers a
  forge merge call, each forge call with its own shorter timeout), applied even when the caller's context has no
  deadline, so every DB call in the decision is bounded
  (`TestWithMergeIntentLock_FnCarriesDeadline`). The bound is cooperative:
  it reaches `fn` only through that context. The context is marked as
  inside a pglock lock, so a nested pglock lock from `fn` is refused with
  `pglock.ErrNestedLock`; work `fn` spawns detached starts from
  `pglock.Detach`.
- **Panic safety.** The unlock is deferred: a panic in `fn` still unlocks
  and releases the connection and the budget slot, then propagates
  (`TestWithMergeIntentLock_PanicReleasesLock`).
- **Waiting.** A held lock releases both the budget slot and the connection
  and re-tries every 25 ms (`pglock.Poll`), so a waiter holds neither
  between tries. The wait is bounded only by the caller's context
  (`TestWithMergeIntentLock_SerializesOneRun`,
  `TestWithMergeIntentLock_ErrorsAndCancel`).

## Tenancy

No `account_id` column and no RLS, like `stage_concurrency_slots` (0097;
`TestMigrateDown_MergeCandidateQueueReversal` pins both absent). Every
per-base read joins `runs.account_id` and matches the base's account with
`IS NOT DISTINCT FROM` (untenanted runs share one scope), and the lock key is
per account, so another account's live entry neither blocks nor is disclosed
(`TestAdmitNext_OtherAccountsLiveEntryDoesNotBlock`). Residual, as in the
concurrency README: under a future NOBYPASSRLS runtime role these reads need
the BYPASSRLS system context.

The four 0122 train tables differ: each carries a nullable `account_id`,
uniqueness over `COALESCE(account_id, nil UUID)` and the 0121 RLS policy
(`account_id IS NULL OR account_id = NULLIF(current_setting('app.account_id',
true), '')::uuid`), so untenanted rows persist and are reused, and an
untenanted train is its own row, distinct from a tenanted one
(`TestTrainStore_UntenantedDistinctFromTenanted`). The entries table keeps
0101's explicit `runs.account_id` join. Residual: this store runs on the raw
pool with no tenant GUC set (`store.go`'s `PostgresStore`), so under a future
NOBYPASSRLS runtime role the policy would HIDE every tenanted train,
candidate, verdict and reservation row. Every base-keyed train statement
therefore keeps its explicit account predicate (IS NOT DISTINCT FROM),
including the id-keyed writes that follow a scoped read: the invalidation
write and revision bump (`commitInvalidationTx`,
`TestCommitInvalidationTx_ScopesWritesToTheTrainAccount`) and the stop,
resume and capability writes. The by-reference candidate methods are the
exception (§ "Residuals"): they key on the candidate id alone. Such a role
needs the BYPASSRLS system context or a per-transaction `app.account_id`
first.

## Constants

| Constant | Value | Why |
|---|---|---|
| `AdmissionStaleAfter` | 10 min | Bounds phases `admitted` and `advancing`. Admission work (auto-advance merge + bounded post-merge read + trigger append + re-open) takes seconds; 10 min is far past a slow forge, so a re-claim means a crash, not a slow pump. The re-run is idempotent (advance is a no-op when up to date; the pass start is per-head idempotent). At boot, `AdmitNextReclaiming` re-claims a pre-boot admission at once instead. |
| `GateHoldBudget` | 3 | docs/adr/112 A3.7's hold budget N: at most three merge-gate windows per refill period; the 0115 CHECK's upper bound. |
| `GateHoldRefill` | 1 h | A3.7's refill period R: one token per hour the row spends not holding. |
| `IntentFnTimeout` | 90 s (`intentFnTimeout`) | The merge-intent lock's fn deadline (§ "Merge-intent lock"), exported for the D8 resume's crash-left queue-claim age window (§ "Merge-dispatch ledger"). |

## Residuals

- The `landed` candidate transition is owned by the landing child (#5649).
  Until it ships, `landed` rows exist only in tests (seeded by SQL), and so
  does the landed filter's effect.
- By-reference candidate methods (`MarkBuilt`, `RecordVerdict`,
  `AdoptVerdict`, `StartTestMergeWait`, `ReserveLanding`, `HoldForConflict`,
  `InvalidateCandidate`) take no caller account: they act on the candidate
  the id names. Any future route over them must authorize the caller against
  the candidate's account first.
- A hookless store's invalidations (a test or tool constructing the store
  without `WithInvalidationHook`) carry no `merge_queue_candidate_invalidated`
  row (one warning each); `CreateCandidate` refuses hookless, and fishhawkd
  installs the production hook, so none can exist in production.

- The store never observes run or PR state. A `live` entry holds its base
  until a caller settles it; the serializer drops a terminal-run live entry
  when it pumps, and fishhawkd pumps every `ActiveBases` base once at boot and
  then on a 1-minute ticker (`backend/internal/server/README.md`, "Periodic
  pump"), so for a run that goes terminal without a settle the bound is one
  pump tick. The run's cancel path releases at once.
- A `passed` live entry holds the line until its PR merges (ADR-092 D4); an
  operator who never merges stalls the base. Exception: a re-open of the run
  (fix-up, conflict resolution) or a head reset drops it (#4352), and the run
  re-enters at the tail. ADR-093 merge-on-pass removes the stall.

## Effective depth (D1)

`depth.go` is ADR-150 D1's effective-depth evaluator (#5645). It is PURE:
`ResolveDepth(DepthInputs) EffectiveDepth` performs no I/O. The caller reads
every input (the server's `trainDepthResolver`, `merge_queue_depth.go`, owns
the forge read, its cache and the `TrainStore` read) and this package only
decides.

| Reason (`DepthReason`) | Input (`DepthInputs`) | Source the caller reads |
|---|---|---|
| `merge_method_rebase` | `MergeMethodRebase` | the admission spec's `merge_method: rebase` |
| `forge_unsupported` | `ForgeUnsupported` | the run's forge family is not GitHub |
| `base_requires_up_to_date` | `ClassicStrict`, `RulesetStrict`, `MergeQueueRule` (any) | classic `required_status_checks.strict`; an active ruleset's `strict_required_status_checks_policy`; an active `merge_queue` rule or a merge queue GitHub reports for the branch (GraphQL `Repository.mergeQueue`, including one required through classic protection) |
| `protection_unreadable` | `ProtectionUnreadable` | the protection read failed or could not be made |
| `capability_absent` | `CapabilityAbsent` | `CapabilityOutcome`'s newest outcome is `absent` |
| `base_stopped` | `Stopped` | `Train(base).Stopped` (D6) |
| `declaration_unreadable` | `DeclarationUnreadable` | the admission spec does not parse — extension beyond ADR-150 D1's list |
| `train_state_unreadable` | `TrainStateUnreadable` | the `Train` or `CapabilityOutcome` read failed — extension beyond ADR-150 D1's list |

- **Order.** `Reasons` lists every reason that fired in the table's order
  (`DepthReasons()` is the closed list); `nil` when none fired.
- **Depth.** 1 when any reason fired, else `Declared`. A `Declared` below 1 is
  treated as 1.
- **Declared 1 carries no reason.** A declared depth of 1 is the declaration,
  not a clamp, so it resolves `(1, nil)` whatever else is set.
- **Fail closed.** `declaration_unreadable` short-circuits: the result is
  `(1, [declaration_unreadable])` and no other reason is listed, because no
  declaration was read. `train_state_unreadable` extends D1's
  `protection_unreadable` rule to the train-state inputs.
- **Capability lift.** The store keeps only the newest outcome per base, and
  `CapabilityOutcome` reads the newest across the repository's bases, so a
  newer `present` lifts an `absent` clamp.
- **Rebuild signal.** `EffectiveDepth.Signal()` returns `DepthSignal{Depth,
  Inputs}`, comparable with `==`. A caller keeps the signal it built against
  and compares it with the current one; a change is the caller's
  `Rebuild(depth_changed)`. `DepthInputs` holds comparable scalars only, and
  `TestDepthSignal_ChangesOnEveryInput` requires a flip per field, so a new
  input cannot be added without reaching the signal.

## Queue read surface (D8)

Two optional read capabilities back ADR-150 D8's per-base queue read
(#5651). Each is a separate interface like `EjectionReader`, so every
existing fake keeps compiling and a caller without one degrades. Neither
writes, takes a row lock or takes an advisory lock. This section extends
§ "Contract", § "Train", § "Atomicity and lock order" and § "Tenancy" for
these two reads.

- **`LandingWaitReader.RecentLandingWaits(base, limit)`** → `[]time.Duration`
  (`landing_wait.go`): the landing wait (`settled_at − enqueued_at`, database
  clock) of the base's newest `limit` `merged` entries, newest settle first
  (`settled_at DESC, id DESC`), account-scoped through `runs.account_id` like
  `ListForBase`. It differs from `RecentLineTurns` in its start: a line turn
  starts at admission, and a landing wait starts at enqueue, so a merged
  entry never admitted still counts. Ejected and dropped rows are skipped. A
  negative interval reads as 0. `limit < 1` is `ErrInvalidRequest`; never
  nil. One statement.
  `TestRecentLandingWaits_EnqueueToSettleNewestTwentyAccountScoped` seeds 21
  merged rows with `admitted_at` distinct from `enqueued_at` on every row (an
  admission basis reads different durations), a never-admitted merged row
  among them, a huge wait on the 21st and oldest row (beyond the limit of
  20), and a newer ejected row, a newer merged row on another base and a
  newer merged row in a second account on the same base, each of which would
  lead the list if its predicate were gone.
- **`TrainViewReader.TrainView(base)`** → `TrainView` (`train_view.go`): the
  train row, the derived slots, the live candidates and the unresolved
  landing reservation, read in ONE `RepeatableRead` + `ReadOnly` transaction,
  so the revision, the positions and their candidates come from one
  snapshot. `Found=false` (no train row) reads `Revision` 0, and `Slots` are
  still derived from the queue (`deriveSlots` over `readSnapshotTx`). `Slots`
  and `Candidates` are never nil; `Reservation` is nil when none is
  unresolved. `Candidates` are `Candidates`' rows in its order, and the
  reservation is `UnresolvedReservation`'s row. Every statement is
  lock-free: the train row is `Train`'s unlocked query, NOT `trainRowTx`,
  because a read-only transaction refuses `SELECT ... FOR UPDATE` (SQLSTATE
  25006). The train, candidate and reservation statements each carry the
  explicit account predicate (`IS NOT DISTINCT FROM`), per § "Tenancy".
  `TestTrainView_ConsistentSnapshot` runs on the real store, so a locking
  read inside the transaction fails it. It stops the base through `Stop`
  BEFORE seeding candidates (a stop invalidates unreserved candidates) and
  pins the revision, the stop columns, three slots with their live
  candidates, an invalidated candidate excluded, and the reservation, then a
  resolved reservation reading as nil. `TestTrainView_NoTrainRowDerivesSlots`
  pins the no-row read and `TestTrainView_AccountScoped` an untenanted, a
  tenanted and a third account's view of the same repository and base.
