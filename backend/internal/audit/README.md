# backend/internal/audit

Append-only audit event log — the product's central artifact (MVP_SPEC §4.4).
This README is the long-form behavioral contract for the hash-chain design;
`docs/ARCHITECTURE.md` §10 points here.

## Chain partitions

Every `audit_entries` row belongs to exactly one hash chain, and each chain
links from a nil-`prev_hash` genesis entry via `prev_hash` = predecessor's
`entry_hash`:

- **Per-run chains** — rows with `run_id` set chain within their run.
  `AppendChained`/`AppendChainedTx` serialize writers with `SELECT … FOR
  UPDATE` on the run row and stamp the locked run's `account_id` on the
  entry (a stamp, not a chain key — per-run chains are already
  tenant-isolated through the run's account).
- **Run-less ("global") chains, one per account** (ADR-057 / #1828) — rows
  with `run_id IS NULL` chain within their `account_id` partition; `NULL`
  account is the untenanted legacy partition (#1829 NULL-allow window).
  `AppendGlobalChained` reads `prev_hash` from the last entry of the
  entry's partition and serializes concurrent appends with a Postgres
  advisory **transaction** lock keyed on the partition
  (`globalChainLockKey`: domain-separated sha256 over the account UUID, a
  fixed sentinel key for the NULL partition). Read committed plus a plain
  transaction is NOT sufficient here — with no run row to lock and no
  unique constraint, two concurrent appends could both observe the same
  last entry (or both see an empty partition) and fork the chain; the
  advisory lock closes that race for tenant and untenanted partitions
  alike. Migration 0058's partial index `(account_id, sequence DESC) WHERE
  run_id IS NULL` serves the last-entry lookup and the partition walk.
  `AppendGlobalChained` is a thin `pgx.BeginFunc` wrapper over
  `AppendGlobalChainedTx` (#3765), the transaction-aware core — the same
  split as `AppendChained`/`AppendChainedTx` (#1090). The Tx variant takes
  the partition lock INSIDE the caller's transaction and holds it until the
  caller commits or rolls back, so a caller can make read → validate →
  append one atomic unit: `backend/internal/captain`'s `Store.Apply` takes
  its own captain key first, then appends here, and a rolled-back caller
  leaves no row and no advanced partition head. Pinned by
  `TestPostgres_AppendGlobalChainedTx_MatchesWrapper` (byte-identical
  hashes through both entry points) and
  `TestPostgres_AppendGlobalChainedTx_RollsBackWithCallerTx`.

Readers: `ListGlobal` returns the whole run-less set across partitions
(compliance-export enumeration); `ListGlobalByAccount` returns ONE
partition in append order — the view per-account verification walks and
the JSON export emits per key.

## Atomic retry-budget append (`RetryBudgetAppender`, #2518)

`AppendChainedUnderBudget` / `AppendChainedUnderBudgetTx` are an **atomic
check-and-consume** append: they count a run's existing entries of one category
and append a fresh chained entry only when that count is below `maxEntries`,
returning `ErrRetryBudgetExhausted` (writing nothing) when the budget is spent.
The payload is built by a `stamp(attempt)` callback with `attempt = count+1`, so
the recorded attempt number is truthful. They back the plan-retry budgets the
server enforces on all three retry paths — the schema-retry (`plan_schema_retry`),
scope-retry (`plan_scope_retry`), and generated-surface-retry
(`plan_generated_surface_retry`, #3437) — where the old count-then-append had a
non-atomic window: two concurrent plan ships could both read a below-budget count
and both consume the one-shot budget. Each path counts its OWN category, so the
three one-shot budgets are independent.

**Ordering is load-bearing** and must stay: `LockRunForUpdate(run)` FIRST, THEN
count, THEN append. Because the count runs *after* the row lock is granted, and
Postgres READ COMMITTED takes a fresh snapshot per statement, a second
transaction's count observes the first's committed entry — so the budget is
strictly one-shot under concurrency. The transaction MUST run at the
server-default READ COMMITTED isolation (`AppendChainedUnderBudget` sets no
`TxOptions`): a REPEATABLE READ snapshot would predate the lock and could count
zero after the lock is granted, reopening the race. The delegate to
`AppendChainedTx` keeps the hashing/chaining path byte-identical to every other
chained append (it re-locks the same run row inside the same transaction — a
harmless re-entrant no-op).

This is deliberately a **transactional read-modify-write, NOT a partial unique
index** on `(run_id, category)` (contrast the three at-most-one indexes below).
The audit table is append-only and hash-chained: the merge-verdict / parent-await
/ approval-truncated indexes make a *distinct* category idempotent, and any
pre-existing duplicate there could in principle be removed. A plan-retry budget
guards a category the race can leave with genuine duplicates, and those cannot be
de-duplicated to make an index buildable without deleting an audit row and
breaking the very chain the verifier depends on. The read-modify-write asserts
nothing about already-written rows: a populated database holding duplicate
`plan_scope_retry` rows from the old race keeps them, verifies, and is bounded
only going forward — there is no migration, no index, and no backfill.

`RetryBudgetAppender` is an OPTIONAL capability kept OFF the `Repository`
interface (mirroring `run.StageCASTransitioner`), so the ~20 manually-written
full-interface fakes don't break; `postgres.go` carries a `var _
RetryBudgetAppender = (*postgresRepo)(nil)` compile-time assertion so a
production repo silently losing the capability is a build failure, and the
server's fallback for a non-capable repo (in-memory fakes only) is loud-logged.

## Atomic anchored append (`AnchoredChainAppender`, #2536)

`AppendChainedAnchored` / `AppendChainedAnchoredTx` are an **atomic
anchor-revalidate-and-append**: they re-read the newest entry of an ANCHOR
category and scan for a prior entry already bound to that anchor, then append —
all in ONE transaction, under the run-row lock. They back POST
`/v0/runs/{run_id}/acceptance-arbitration`, whose two controls both sat OUTSIDE
the append's transaction before #2536: the endpoint idempotence scan listed
prior arbitrations several reads earlier, and guard 7 re-read the newest
acceptance outcome immediately before `AppendChained`. So (mode 1) two
concurrent valid POSTs could each pass and each append, and (mode 2) a newer
`acceptance_outcome_recorded` entry could commit between the final re-read and
the append, persisting an arbitration that named an already-superseded outcome
while returning 200.

**Ordering is load-bearing** and must stay: `LockRunForUpdate(run)` FIRST, THEN
the anchor re-read, THEN the dedupe scan, THEN `AppendChainedTx`. Because the
reads run *after* the row lock is granted, and Postgres READ COMMITTED takes a
fresh snapshot per statement, they observe any competing append that committed
before the lock was granted. The transaction MUST run at the server-default READ
COMMITTED isolation (`AppendChainedAnchored` sets no `TxOptions`): a REPEATABLE
READ snapshot would predate the lock and could observe the stale pre-append
state, reopening the race.

**THE GUARANTEE, at the strength the mechanism delivers.** No entry is ever
persisted that named an ALREADY-SUPERSEDED anchor **at append time**. It is
explicitly **NOT** a permanent-newest property.
Anchored-append-commits-then-newer-anchor-lands is a legal, unpreventable
interleaving, and it is not a defect: the entry was valid when written, the
newer anchor supersedes it, and the authoritative gate — which requires the
entry to name the NEWEST anchor — re-wedges. For acceptance arbitration that
means `acceptanceGateState` flips back from `acceptance_arbitrated` to
`acceptance_triage` and the operator arbitrates the new outcome. Fail-closed,
and pinned deterministically by
`server.TestAcceptanceArbitration_ArbitrationFirstOrdering`.

**Two duplicate paths, one caller branch.** `*AnchoredDuplicateError` carrying
the surviving `*Entry` is returned BOTH by the in-transaction dedupe scan and by
the out-of-transaction recovery after a backstop-index 23505 (below), so the
caller has one already-recorded branch.

**Which control carries mode 1.** The migration 0080 index is a genuine
BACKSTOP, not the primary control — and on today's code paths its collision
branch is near-unreachable for a same-run duplicate. `AppendChainedTx` holds
`SELECT … FOR UPDATE` on the run row, and `audit_entries.run_id` REFERENCES
`runs`, so the FK check's `FOR KEY SHARE` on the referenced row conflicts with
that `FOR UPDATE`: while the anchored transaction holds the lock, no other
transaction can insert ANY audit row for that run. The control that actually
carries mode 1 is therefore the **lock + in-transaction dedupe scan**, and it is
pinned standing ALONE by
`TestPostgres_AppendChainedAnchored_ConcurrentExactlyOne_IndexDropped`, which
DROPs the index in its own ephemeral database and still requires exactly one
committed row.

**The 23505 recovery matches on INDEX semantics, deliberately.** On a collision
`pgx.BeginFunc` has already rolled back, so the committed colliding row is
re-read on the pool with a TEXT comparison of `payload->>'<key>'` in SQL — NOT
the typed Go decode the in-transaction scan uses. That rule is load-bearing: the
index key is the TEXT projection, so a JSON number `7` and a JSON string `"7"`
share the key `'7'` while the `*int64` decode misses the string. Re-running the
typed decode could fail to find the very row the index collided with; the text
rule always finds it.

**The not-found leg after a collision is UNREACHABLE BY CONSTRUCTION, and there
is deliberately no test for it.** A 23505 on the partial index PROVES a
committed row exists with the same textual `(run_id, payload->>'<key>')` key,
and audit rows cannot be deleted (migration 0002's BEFORE UPDATE/DELETE triggers
RAISE). Because the re-read matches on those same index semantics, it MUST find
that row. Reaching the leg would mean the index and the append disagree about
identity, which no current code path can produce. It is kept as defensive code
returning a plain error (surfaced as a 500 integrity anomaly) rather than an
unhandled nil — inventing a vehicle to force it would test the vehicle, not the
code.

`AnchoredChainAppender` is an OPTIONAL capability kept OFF the `Repository`
interface (mirroring `RetryBudgetAppender` above), so the ~20 manually-written
full-interface fakes don't break; `postgres.go` carries a `var _
AnchoredChainAppender = (*postgresRepo)(nil)` compile-time assertion so a
production repo silently losing the capability is a build failure. The handler's
fallback for a non-capable repo (in-memory fakes only) is the prior non-atomic
re-read-then-append and is debug-logged — a real residual: **the atomicity
guarantee holds only for the Postgres repository.**

The primitive is authored generically (anchor category + sequence + dedupe
payload key). #2178 was the same shape but is CLOSED as NOT_PLANNED, so there is
no second consumer today and no live coordination — the genericity is
speculative-but-cheap. Compare the store-enforced idiom in
`backend/internal/webhook/postgres.go` (`INSERT … ON CONFLICT DO NOTHING
RETURNING`, an empty result meaning already-seen) and the
`IsDuplicateOnConstraint` narrowings for #1983 / #2594 / #2622 below;
`IsAcceptanceArbitrationDuplicate` is the #2536 member of that family.

## Atomic deduped append (`DedupedChainAppender`, #3439)

`AppendChainedDeduped` / `AppendChainedDedupedTx` are an **atomic
scan-and-append**: they look for a prior entry of the appended category
carrying the same `(stage_id, <payload key> = <string value>)` and, finding
none, append — all in ONE transaction, under the run-row lock. They back the
three `acceptance_scenario_retirement_dropped` writers in `server`
(`recordAcceptanceRetirementsDroppedOnCancel`,
`recordAcceptanceScenarioRetirementDropped`,
`recordAcceptanceRetirementsUnserved`, routed through ONE helper
`appendRetirementDropOnce`), whose idempotency scan sat OUTSIDE the append's
transaction before #3439 — a check-then-act — so two cancel sinks racing on one
run could each pass the `(stage_id, reason)` scan and each append.

**Ordering is load-bearing** and mirrors `AppendChainedAnchoredTx`:
`LockRunForUpdate(run)` FIRST, THEN the same-transaction
`ListAuditEntriesByCategory` scan, THEN `AppendChainedTx`. Because the scan
runs *after* the row lock is granted, and Postgres READ COMMITTED takes a fresh
snapshot per statement, it observes any competing append that committed before
the lock was granted. The transaction MUST run at the server-default READ
COMMITTED isolation (`AppendChainedDeduped` sets no `TxOptions`).

**The guarantee:** no second row for the same `(run, stage, category,
key=value)` ever commits. `DedupeSpec.StageID`, when set, restricts the scan to
rows carrying exactly that stage (a nil-stage row is never a duplicate of a
stage-scoped spec); the key is decoded as a JSON **string** (`payloadString`,
the mirror of `payloadInt64`), and a malformed payload, an absent key, or a
non-string value is SKIPPED — an unusable row is not a duplicate, so the append
proceeds. `*DedupedDuplicateError` carries the surviving entry so the caller
can name its sequence.

**No backstop unique index, deliberately.** The #2536 IndexDropped test proves
the lock + in-transaction scan closes the window standing alone, so an index
adds no guarantee. A partial unique index on `(run_id, stage_id,
payload->>'reason')` would also FAIL TO BUILD on a production chain that
already carries a raced duplicate — the race was live before #3439 landed —
and audit rows cannot be deleted to repair it (migration 0002's triggers
RAISE). The failure direction of a missed duplicate is a duplicate
over-report on the status comment, never a lost record, so the migration cost
is not justified. Revisit only if a consumer of this primitive ever writes a
row whose duplication is a correctness (not a reporting) defect.

`DedupedChainAppender` is an OPTIONAL capability kept OFF the `Repository`
interface (the same reasoning as `AnchoredChainAppender` and
`RetryBudgetAppender` above), with a `var _ DedupedChainAppender =
(*postgresRepo)(nil)` compile-time assertion in `postgres.go`. The server
helper's fallback for a non-capable repo (in-memory fakes only) is the prior
non-atomic list-then-append and is debug-logged — a real residual: **the
atomicity guarantee holds only for the Postgres repository.** Pinned by
`deduped_test.go` (happy path chaining, in-transaction duplicate, the
stage/reason key halves, unusable-key skipping, unknown run, 8-way
`_ConcurrentExactlyOne` by direct count) and, end to end through the server
helper, `server/acceptance_retirement_drop_pg_test.go`.

**In-transaction hook: `DedupeSpec.BeforeAppend` (E94.3 / #4694, ADR-117
A1.2).** An optional `func(sameCategory []*Entry, p *ChainAppendParams)
error`, invoked INSIDE the transaction, under the run-row lock, AFTER the
duplicate scan found no duplicate and BEFORE `AppendChainedTx`.
`sameCategory` is every entry of the appended category, read on the same
transaction, so a check the hook makes against it is atomic with the append —
the escape closure (`server/escape.go`) uses it to require that its target is
an `escape_recorded` row on the same run, still `pending_judgement`, and to
copy that target's immutable escape fields into the successor by rewriting
`p.Payload`. A non-nil return aborts before any write (the caller's rollback
discards nothing) and is propagated UNWRAPPED, so the caller can `errors.As`
its own typed refusal. A duplicate short-circuits BEFORE the hook runs. `nil`
— every pre-#4694 caller (`childcancel`, `stalesweep`, `mergeoutcome`, the
retirement-drop writers) — is byte-identical to the hook-less append.

`CheckDedupeSpec(sameCategory, p, spec)` is the exported scan + hook half,
shared by `AppendChainedDedupedTx` and a caller's in-memory fallback (list,
`CheckDedupeSpec`, append — the non-atomic shape ADR-117 A1.2 allows a fake),
so the two paths cannot disagree on what a duplicate is. Pinned by
`deduped_test.go`'s `_BeforeAppendRefusesWritesNothing` (the hook's sentinel
comes back unwrapped and the committed count is unchanged),
`_BeforeAppendRewritesPayload` (the committed row carries the rewrite; a
duplicate never reaches the hook) and `TestCheckDedupeSpec_Table`.

## Grooming capture/apply window (`GroomingWindowAppender`, #2991)

`grooming_window.go` carries the capture/apply CONCURRENCY PROTOCOL that lets the
on-approval grooming apply hook safely CONSUME the per-entry dispositions #2843
captures. Two atomic operations, both taking `LockRunForUpdate(RunID)` FIRST then
reading under the lock at READ COMMITTED (no `TxOptions`, the same reason
`AppendChainedAnchoredTx` documents):

- `AppendChainedGroomingDispositionBatch` appends a whole capture batch in ONE
  transaction after scanning for an artifact-bound closing WATERMARK
  (`grooming_apply_window_closed`). A closed window returns
  `*GroomingWindowClosedError` writing NOTHING; a mid-batch failure rolls the
  WHOLE batch back — **one capture is one transaction**.
- `AppendChainedGroomingWindowClose` settles the window: it returns an EXISTING
  artifact-bound watermark UNCHANGED (**the first watermark is permanent**), else
  appends the watermark and returns it with the consumed dispositions. The
  consumed set is **artifact-scoped and below the watermark** — a run may carry
  multiple grooming reports, so a disposition against a different artifact never
  enters another's consumed set.

`GroomingWindowAppender` is an OPTIONAL capability kept OFF the `Repository`
interface (mirroring `AnchoredChainAppender` / `RetryBudgetAppender`), with a
`var _ GroomingWindowAppender = (*postgresRepo)(nil)` compile-time assertion so a
production repo silently losing it is a build failure. The server's fallback for
a non-capable repo (in-memory fakes only) is a non-atomic read-then-append —
**the atomicity guarantee holds only for the Postgres repository.** Concurrency,
rollback, permanence and the two-artifact scoping are pinned in
`grooming_window_test.go` against real Postgres.

### Family-parameterized protocol: grooming, upkeep (`UpkeepWindowAppender`, #3923) and comms (`FamilyWindowAppender`, #4012)

The two Tx cores (`windowDispositionBatchTx`, `windowCloseTx`) and the scan
helpers take a `windowFamily` — {disposition category, watermark category,
closed- and superseded-error constructors, optional report category} — so
another disposition family reuses the same lock-then-scan-then-append code. The grooming entry points
and `GroomingWindowClosedError` are thin wrappers, byte-identical in behavior and
error text. Every scan filters by the family's OWN categories, so a grooming
watermark never closes an upkeep window even when both carry the same
`artifact_id` (`TestUpkeepWindow_FamilyIsolation`).

The upkeep family is `upkeep_disposition_recorded` under the
`upkeep_apply_window_closed` watermark, exposed as the `UpkeepWindowAppender`
capability (`AppendChainedUpkeepDispositionBatch`,
`AppendChainedUpkeepWindowClose`; compile-time assertion in `postgres.go`,
forwarded by `decisionindex.IndexingRepository`). The upkeep batch adds a
**binding re-check** between the lock and the watermark scan: the
HIGHEST-sequence `upkeep_report_recorded` row on the run's chain must still name
the capture's artifact, else `*UpkeepReportSupersededError` (naming the current
artifact) and NOTHING is written. An absent or undecodable newest row refuses too.
This is what keeps a capture the server resolved against report A from landing
after report B was recorded. The watermark's production writer is the #3924
apply (`server/upkeep_apply.go`), which closes the window on approve AND reject.

The **comms** family (#4012) is `comms_disposition_recorded` under the
`comms_apply_window_closed` watermark, with the upkeep-style binding re-check
over the newest `comms_report_recorded` row. It has NO typed entry points: it is
reached through the GENERIC, family-keyed `FamilyWindowAppender` capability
(`AppendChainedFamilyDispositionBatch(ctx, family, artifactID, ps)`,
`AppendChainedFamilyWindowClose(ctx, family, p, artifactID)`; Tx cores
`AppendChainedFamilyDispositionBatchTx` / `AppendChainedFamilyWindowCloseTx`;
compile-time assertion in `postgres.go`, forwarded by
`decisionindex.IndexingRepository`). Comms refusals are the generic
`*WindowClosedError` and `*ReportSupersededError`, each carrying `Family`. The
comms writers are the later #3775 phases; nothing appends these rows yet.

- **One registry.** The family names are exported (`WindowFamilyGrooming`,
  `WindowFamilyUpkeep`, `WindowFamilyComms`) and resolve through ONE map.
  `LookupWindowFamily(name)` returns a family's {disposition, watermark, report}
  categories from that same map, so the server's non-atomic fallback cannot scan
  different categories than the atomic path.
- **Unknown family refused, writing nothing.** The generic entry resolves the
  family FIRST: an unregistered name returns `*UnknownWindowFamilyError`
  (`errors.Is(err, ErrUnknownWindowFamily)`). The Postgres wrappers check before
  `pgx.BeginFunc`, so no transaction opens; the Tx cores check again before
  touching `tx`. A zero-value family would carry empty categories and append its
  params unchecked (`TestFamilyWindow_UnknownFamilyRefusedWritesNothing`).
- **Typed families keep their typed errors.** Grooming and upkeep are known
  families on the generic entry too, and return their OWN refusals
  (`*GroomingWindowClosedError`, `*UpkeepWindowClosedError`,
  `*UpkeepReportSupersededError`), never the generic ones, so the typed and
  generic entry points cannot disagree about one family
  (`TestFamilyWindow_GenericEntryKeepsTypedErrorsForUpkeep`).
- **Isolation.** A comms and an upkeep watermark on the same `artifact_id` each
  refuse only their own family (`TestCommsWindow_FamilyIsolation`).

## At-most-one merge_verdict_recorded per run (0062 / #1983)

The `merge_verdict_recorded` category (POST `/v0/runs/{run_id}/merge`) is
gated to **at most one row per run** by migration 0062's partial unique
index `audit_entries_merge_verdict_recorded_once_idx` (`ON audit_entries
(run_id) WHERE category = 'merge_verdict_recorded'`). This closes the
endpoint's read-then-append race: two genuinely concurrent merge POSTs for
one run can no longer both observe zero rows and both append a verdict (and
double-dispatch the merge). `AppendChainedTx`'s `SELECT … FOR UPDATE` on the
run row serializes the two appends, so the race-loser's insert
deterministically violates the index.

Callers distinguish that benign collision from an unrelated integrity
failure with the **constraint-specific** helpers in `postgres.go`:
`IsMergeVerdictDuplicate(err)` matches ONLY a `unique_violation` (SQLSTATE
23505) on `MergeVerdictRecordedOnceIndex` — or the `ErrMergeVerdictDuplicate`
sentinel that fakes return — via `IsDuplicateOnConstraint(err, name)` over an
`errors.As` unwrap (`AppendChained` `%w`-wraps the driver error). A 23505 on
any OTHER constraint (hash-chain / entry-hash / `(run_id, sequence)`
uniqueness) is deliberately NOT swallowed, so an unrelated failure stays a
hard error rather than being mistaken for the concurrent-merge race.

## At-most-one parent_awaiting_child_scope_decision per (run, child stage) (0067 / #2594)

The `parent_awaiting_child_scope_decision` category (a decomposition parent's
signal that a child parked awaiting a scope-completeness decision, #2548) is
gated to **at most one row per (parent run, child stage)** by migration 0067's
partial unique index
`audit_entries_parent_awaiting_child_scope_decision_once_idx` (`ON audit_entries
(run_id, (payload->>'child_stage_id')) WHERE category =
'parent_awaiting_child_scope_decision'`). This closes the check-then-append race
between the category's TWO emitters — `server`'s park-time
`emitParentAwaitingChildScopeDecision` and `orchestrator`'s sibling-settle
`surfaceParkedChildren` — which previously de-duplicated with a read in only one
of them; two concurrent sibling terminal transitions, or the park-time emitter
racing a sibling settle, could both land an entry for the same child stage.
`AppendChainedTx`'s `SELECT … FOR UPDATE` on the run row serializes the appends,
so the race-loser's insert deterministically violates the index at the single
choke point both emitters share.

The key is `(run_id, child_stage_id)`, NOT `run_id` alone: one parent
legitimately carries ONE entry per parked child stage, so keying on `run_id`
alone would collapse distinct parked children into one signal.

Both emitters distinguish that benign collision from an unrelated integrity
failure with `IsParentAwaitingChildScopeDecisionDuplicate(err)` in `postgres.go`,
which matches ONLY a `unique_violation` on
`ParentAwaitingChildScopeDecisionOnceIndex` — or the
`ErrParentAwaitingChildScopeDecisionDuplicate` sentinel that fakes return — and
deliberately does NOT swallow a 23505 on any other constraint (mirrors the
merge-verdict narrowing above). On that collision the emitter logs INFO (the
benign already-recorded outcome) and neither unwinds the park nor the parent's
dispatch top-up.

**#2591 caveat — this key has NO episode component.** It enforces at-most-one
entry per parent run per child stage for the ENTIRE life of the run, not per park
episode, which matches today's done-means because a child stage parks exactly
once. If **#2591** (amend-and-resume for a parked child) lands and a child can be
RE-PARKED within the same parent run, the second park's advisory entry will hit
the duplicate-tolerant branch, log INFO, and append nothing — silently
suppressing a legitimate second-park signal. The #2591 implementer MUST widen the
key to carry an episode component (or emit a distinct category) before allowing
re-park; do not rely on this index to surface a second park.

## At-most-one approval_conditions_truncated per (run, source approval comment) (0068 / #2622)

The `approval_conditions_truncated` category (`server/prompt.go`'s
`loadApprovalConditions` → `appendApprovalConditionsTruncatedAudit`, #2583) is
gated to **at most one row per (run, source approval comment)** by migration
0068's partial unique index
`audit_entries_approval_conditions_truncated_once_idx` (`ON audit_entries
(run_id, (payload->>'source_entry_id')) WHERE category =
'approval_conditions_truncated'`). The emitter appends this entry on EVERY
implement-prompt build that loads a legacy over-cap approve comment, and prompt
construction for a stage repeats (retries, prompt-render fetches), so without the
index one truncation would accumulate N entries and the observability surface
(added by #2583 so a dropped operator condition is visible) would report one
dropped condition as five.

The key is `(run_id, source_entry_id)`, NOT `run_id` alone: `source_entry_id` is
the id of the `approval_submitted` entry whose comment was truncated, so a run
that carries two DISTINCT over-cap approve comments across a re-plan cycle still
records each genuine truncation ONCE under its own key. A `run_id`-only key would
silently suppress the second drop — the same class of audit lie in the other
direction.

The single emitter distinguishes the benign already-recorded collision from an
unrelated integrity failure with `IsApprovalConditionsTruncatedDuplicate(err)` in
`postgres.go`, which matches ONLY a `unique_violation` on
`ApprovalConditionsTruncatedOnceIndex` — or the
`ErrApprovalConditionsTruncatedDuplicate` sentinel that fakes return — and
deliberately does NOT swallow a 23505 on any other constraint (mirrors the
merge-verdict and parent-awaiting narrowings above). On that collision the emitter
logs INFO (the benign already-recorded outcome) and still returns the capped
conditions; every other append error keeps its WARN. Both paths are non-fatal — a
bookkeeping append never blocks prompt construction.

**Safe against the duplicates the bug already produced.** Every pre-0068 row lacks
the `source_entry_id` payload key, so `payload->>'source_entry_id'` yields SQL
NULL and — NULLs being distinct in a PostgreSQL unique index — any number of
key-less rows coexist. `CREATE UNIQUE INDEX` therefore never sees a collision
among the pre-existing accumulated rows and cannot fail loud at migrate time.

## At-most-one acceptance_triage_arbitrated per (run, discharged outcome) (0080 / #2536)

The `acceptance_triage_arbitrated` category (POST
`/v0/runs/{run_id}/acceptance-arbitration`) is gated to **at most one row per
(run, discharged acceptance outcome)** by migration 0080's partial unique index
`audit_entries_acceptance_triage_arbitrated_once_idx` (`ON audit_entries
(run_id, (payload->>'outcome_sequence')) WHERE category =
'acceptance_triage_arbitrated'`).

Unlike 0062 / 0067 / 0068, this index is explicitly a **backstop, not the
primary control** — see the anchored-append section above for why (the FK
`KEY SHARE` / `FOR UPDATE` conflict makes a same-run collision near-unreachable)
and for which control actually carries mode 1.

The key is `(run_id, outcome_sequence)`, NOT `run_id` alone: ONE run
legitimately carries ONE arbitration PER DISTINCT discharged outcome, because a
later acceptance re-run records a higher-sequence outcome that no prior
arbitration names and the operator arbitrates that one too. A `run_id`-only key
would refuse the second, legitimate discharge.

`IsAcceptanceArbitrationDuplicate(err)` (in `anchored.go`) matches ONLY a
`unique_violation` on `AcceptanceTriageArbitratedOnceIndex` — or the
`ErrAcceptanceArbitrationDuplicate` sentinel for fakes — mirroring the three
narrowings above; a 23505 on any OTHER constraint stays a hard error.

**The migration FAILS LOUD** on a pre-existing duplicate: a DO-block pre-flight
detects them and RAISEs naming the offending `(run_id, outcome_sequence)` and
entry ids, rather than surfacing an opaque index-build error. Its documented
remedy is chain-integrity-safe, and the obvious remedy is WRONG: there is no
routine "delete the redundant row". Migration 0002's append-only triggers refuse
a DELETE outright, and even with them dropped, removing a hash-chained row
breaks continuity for every later entry in that run and breaks the SHIPPED
verification surface in the separate `verifier/internal/audit` module. In this
PRE-ALPHA repo the honest remedy is to **recreate the database**; for a
hypothetical real deployment it is a chain-aware rewrite that re-hashes the
affected run's whole chain (invalidating any published export) or an explicitly
recorded, accepted chain break.

## At-most-one stage_superseded_by_merge per (run, stage) (0081 / #3133)

The `stage_superseded_by_merge` category (`server/merge_supersede.go`'s
`appendStageSupersededAudit`, #3083) is gated to **at most one row per
(run, stage)** by migration 0081's partial unique index
`audit_entries_stage_superseded_by_merge_once_idx` (`ON audit_entries
(run_id, stage_id) WHERE category = 'stage_superseded_by_merge'`).

Unlike 0080's backstop, this index is the **PRIMARY cross-process control**.
`POST /v0/runs/{run_id}/reconcile-merge`'s repair scan is a read-then-append
(is a row present? if not, write one), and #3083's fix-up serialized it only
under a PACKAGE-LEVEL mutex — so two fishhawkd PROCESSES (two replicas, or a
rolling restart's overlap) could each observe the row missing and each append.
Process memory cannot arbitrate between processes; the database can. The
in-process `supersedeRepairMu` is RETAINED and demotes to a **same-process fast
path**.

**The key is the TYPED `(run_id, stage_id)` COLUMN pair**, NOT the
`payload->>'stage_id'` text projection 0067 / 0068 / 0080 use. `audit_entries`
carries a real `stage_id` UUID column, the writer always populates it, and the
repair scan's `supersededStageIDsWithAuditRow` reads that COLUMN first (falling
back to the payload only when the column is nil). So the index key IS the
reader's primary identity — with no `IMMUTABLE`-expression argument to make and
none of 0080's documented TEXT-projection decode asymmetry (a JSON number `7`
and a JSON string `"7"` collapsing to the same key `'7'`) to reconcile.

The key is `(run_id, stage_id)`, NOT `run_id` alone: ONE run legitimately
supersedes SEVERAL stages — a merge can strand an `acceptance` stage at
`awaiting_host_dispatch` AND a `review` stage at `awaiting_approval`, and a
fan-out can park more than one child. A `run_id`-only key would refuse the
second, legitimate supersession
(`TestSupersedeAudit_PG_IndexPermitsASecondStageOfTheSameRun`).

**Honest residual.** `audit_entries.stage_id` is NULLABLE (migration 0002) and
PostgreSQL treats NULLs as DISTINCT in a unique index (`NULLS NOT DISTINCT` is
opt-in and is NOT used), so a hypothetical stage-less entry in this category is
unconstrained. The only non-test writer sets `StageID` unconditionally from the
swept stage, so the residual is hypothetical; a future writer that set the
payload key but left the column NULL would evade the index.

`IsStageSupersededByMergeDuplicate(err)` in `postgres.go` matches ONLY a
`unique_violation` on `StageSupersededByMergeOnceIndex` — or the
`ErrStageSupersededByMergeDuplicate` sentinel for fakes — mirroring the
narrowings above; a 23505 on the entry-hash or `(run_id, sequence)` constraint
stays a hard error. On that collision the emitter logs INFO (the row is durable,
it just was not written by THIS invocation) instead of the WARN that claims the
row is MISSING and repairable, and returns the error UNCHANGED so the repair
scan can omit the stage from its `Repaired` list.

**The guarantee is pinned against real Postgres, not argued.**
`TestSupersedeAudit_PG_TwoPoolsWriteExactlyOneRow` races the same
`(run, stage)` append from TWO INDEPENDENT pgxpool pools — what a second
fishhawkd replica actually is — and asserts exactly one committed row;
`TestSupersedeAudit_PG_ExactlyOneRowRequiresTheIndex` runs that identical race
with the index DROPPED and asserts TWO rows land, so the index is empirically
the control rather than presumed to be.

**The migration FAILS LOUD** on a pre-existing duplicate: a DO-block pre-flight
detects them and RAISEs naming the offending `(run_id, stage_id)` and entry ids,
rather than surfacing an opaque index-build error. Its documented remedy is
chain-integrity-safe, and the obvious remedy is WRONG: there is no routine
"delete the redundant row". Migration 0002's append-only triggers refuse a
DELETE outright, and even with them dropped, removing a hash-chained row breaks
continuity for every later entry in that run and breaks the SHIPPED verification
surface in the separate `verifier/internal/audit` module. In this PRE-ALPHA repo
the honest remedy is to **recreate the database**; for a hypothetical real
deployment it is a chain-aware rewrite that re-hashes the affected run's whole
chain (invalidating any published export) or an explicitly recorded, accepted
chain break.

## Repository feed (`RepositoryFeedReader`, 0125 / #5716)

`feed.go` is the gapless, resumable read behind the watch events route
(`GET /v0/repos/{owner}/{name}/watch-events`, ADR-151 D3). It is a separate
optional capability, `RepositoryFeedReader` (`NewRepositoryFeedReader(pool)`),
kept off `Repository` so no fake or decorator has to implement it.

**Why `sequence` alone cannot be the cursor.** The table-wide BIGSERIAL is
allocated at INSERT, but transactions commit in any order: per-run appends
serialize only on their run row lock and run-less appends on their
partition's advisory lock, so two runs' appends commit independently. A
reader that advanced past sequence N could later see a row with a lower
sequence commit, and would never deliver it.

**The commit-horizon cursor.** Migration 0125 adds `xact_id xid8 DEFAULT
pg_current_xact_id()`: the writing transaction's top-level id, the same for
every row it appends (savepoints included). The feed orders rows by
`(xact_id, sequence)` and, in ONE statement, delivers only rows whose
`xact_id` is below `pg_snapshot_xmin(pg_current_snapshot())`, the xmin of the
snapshot that same statement scans under. Every transaction below that xmin
has committed or rolled back, so the set of rows below it is fixed: no later
commit can add a row behind a cursor. A page that is not truncated resumes
from `max(After, (horizon, 0))`; a truncated page resumes from its last
position. PostgreSQL 16 facts relied on:
[transaction id and snapshot functions](https://www.postgresql.org/docs/16/functions-info.html)
and [`xid8`](https://www.postgresql.org/docs/16/datatype-oid.html);
`TestRepositoryFeed_OutOfOrderCommitNeverSkipped` fails if any of them does
not hold.

**Scope.** A row belongs to the repository when its run's `repo` matches, or
when it is run-less and its payload `campaign_id` names a campaign of the
repository. A run-less row with no `campaign_id` is never delivered. The
account rule: a set `AccountID` selects that account's rows plus untenanted
(`account_id IS NULL`) rows, the `ListAll` NULL-allow semantics; an EMPTY
`AccountID` selects untenanted rows ONLY. Unlike `ListAll`, empty never means
"no constraint", and `''` is never cast to `uuid`. The category set is
closed per read. `Limit` is 1..`RepositoryFeedMaxLimit` (500); an empty repo,
no categories, a bad limit or a non-UUID account is refused with
`ErrInvalidFeedParams` before any statement is sent.

**Start.** A read with the zero `After` returns no entries and only the
horizon, so a session starts from now. A session started at horizon H can
still receive a row committed just before it started, if that row's
transaction id is at or above H (an older transaction was still open). It
never receives a row below H. The feed is at-least-once; consumers dedupe by
entry id or sequence.

**Residuals.**

- *Latency.* The snapshot xmin is cluster-wide, so delivery waits for the
  oldest transaction that has written anything and is still open anywhere on
  the cluster. A long-running or idle-in-transaction writer delays events but
  never loses them. While it is held, the repository looks quiet. The remedy
  is `idle_in_transaction_session_timeout`. Read-only transactions take no
  transaction id and hold nothing back.
- *Legacy rows.* Rows written before 0125, or while it was rolled back, have
  a NULL `xact_id` and are never delivered. The partial index
  `audit_entries_xact_seq_idx` skips them.
- *Logical dump/restore.* `pg_dump` / `pg_restore` copies `xact_id` values
  but not the cluster's transaction counter, which restarts lower on the new
  cluster. A cursor held from before the restore is past the new cluster's
  horizon, and the read refuses it with `ErrFeedPositionAhead` (the watch
  events route answers `400 watch_events_cursor_ahead`; the remedy is to
  re-initialize without a cursor). New rows on the restored cluster sort
  BELOW the restored ones until the counter passes the highest restored
  `xact_id`. A session re-initialized there would see the restored rows
  delivered again once the counter passes them. Physical backups
  (`pg_basebackup`, point-in-time recovery) and promoted streaming replicas
  keep the counter and are not affected. After a logical restore, advance the
  stopped cluster's next transaction id past `max(xact_id)` (`pg_resetwal
  --epoch --next-transaction-id`) before serving watch events.
  `TestRepositoryFeed_CursorAheadRefused` pins the refusal.

**Hand-written SQL, not sqlc.** The feed SQL is hand-written pgx, by the same
rule as `campaign/expedite_postgres.go`. The generated `audit/db` output
intentionally omits `xact_id`: its `SELECT *` / `RETURNING *` queries were
expanded to explicit column lists at generation time. A future `sqlc generate`
would add `xact_id` to `AuditEntry` and to every `SELECT *` and `RETURNING *`
query in `queries.sql`. That change is harmless to the chain (`xact_id` is
outside `HashInputs`), but it widens every audit row scan, so regenerate
deliberately. `xact_id` is derived metadata: rolling 0125 back drops it
without losing audit data or breaking a chain.

## Sequence read (`SequenceReader`, #6019)

`SequenceReader.ReadAfterSequence(ctx, SequenceReadParams{Categories,
ActorSubjectPrefix, After, Limit})` is a system read for the watch act-notice
sweep (ADR-151 D2(c)): every row of a closed category set (1..16) with
`sequence > After`, in ASCENDING sequence order, at most `Limit`
(1..`SequenceReadMaxLimit` = 1000), over BOTH chains and EVERY account
partition. `ActorSubjectPrefix`, when set, keeps rows whose `actor_subject`
`starts_with` it. Malformed params are `ErrInvalidSequenceParams` before any
database access (`TestReadAfterSequence_InvalidParams`). Like the feed, it is
an optional capability kept off `Repository`; `NewSequenceReader(pool)` is
the constructor. Hand-written pgx, no migration.

**Keyset paging.** A caller pages by passing the last row's sequence as the
next `After` until a short page (`TestReadAfterSequence_AscendingPagesComplete`:
1,200 rows over two tenant partitions, the untenanted one and both chains,
each returned once). There is no time window. A sweep that pages every
matching row from `After` 0 each tick reads cost linear in all rows of the
registered categories (the actor prefix filters within them); this read adds
no index. The act-notice sweep's notice read starts at a FLOOR: the lowest
open act with an owed pair that is not waiting in its in-memory park cache
(parked after a claim-append failure, `lease_short` or a missing recipient,
or inside a durable `retry_at` backoff). A waiting pair is read per
obligation once due (the bounded obligation read below), so neither a
recipient with no run row nor a long backoff pins the floor, and when every
owed pair is waiting the bulk read is skipped. A parked pair below the floor
whose newer rows the bulk read returns is read per obligation at once, never
folded from the partial bulk slice. Every claim-append failure (a
write outage, a timeout, a read-only failover) stays owed and is retried on
the park ladder once the writes recover (`server/notice_obligation.go`).

## Obligation read (`ObligationReader`, #6184)

`ObligationReader.ReadObligationRows(ctx, ObligationQuery{RunID, Category,
ActSequence, Recipient, Limit, PinPhases})` (`obligation_read.go`) returns one
notice obligation's newest `Limit` rows above its act, ascending: `run_id`,
`category`, `sequence > act`, the payload's `act_sequence` and, when set, its
`recipient`. It ALSO returns the newest row of each `PinPhases` payload phase
wherever it lies (at most `ObligationPinMax`; no duplicate when it is inside
the window), so a fold that reads such a row (the notice legacy fold's
exhausted marker and newest failed row, #6184 C2) is the same on a bounded
and a full read. It is a per-run pool read on `audit_entries_run_seq_idx` (no
migration, no `row_security` change, like the `ListForRunByCategory` it
replaces); each pinned row is a `LIMIT 1` walk down that index. A nil run, an
empty category, `ActSequence <= 0`, `Limit` outside 1..`SequenceReadMaxLimit`
or more than `ObligationPinMax` (or an empty) pinned phase is
`ErrInvalidObligationQuery` before any query. The tx-bound guard reader answers it for the locked run only
(`ErrGuardReaderRunScope` otherwise). The decorator forwards it. Callers
without the capability filter `ListForRunByCategory` the same way in Go.

## Stamped guarded append (`GuardedStampAppender`, #6184)

`AppendChainedGuardedStamped(ctx, p, stamp)` is `AppendChainedGuarded` whose
payload is built under the run-row lock: the stamp runs on the locked
transaction's reader and returns the payload, so a notice claim persists the
attempt derived from the LOCKED read. A stamp error is returned unwrapped and
nothing is written; a nil stamp is `ErrNilAppendStamp`. It shares the
guarded append's lock and reader core. The decorator forwards and indexes it.

**Never persist a watermark.** `sequence` is a BIGSERIAL: values are
allocated at insert but transactions commit in any order, so a row with a
lower sequence can become visible after a higher one was read. A caller must
never persist a cursor past a possibly uncommitted row; the act-notice sweep
rescans from 0 each tick.

**Fail-closed row security.** The read runs in a read-only transaction that
first runs `SET LOCAL row_security = off` (the `allstop` `ReadAdmission`
precedent). Under a NOSUPERUSER NOBYPASSRLS role the `audit_entries` policy
applies to, PostgreSQL then RAISES (SQLSTATE 42501) instead of filtering, so
the read ERRORS and never returns a silently filtered list
(`TestReadAfterSequence_ProbeRoleFailsClosed`). It sees every partition today
only because the runtime role bypasses RLS (migration 0057). Moving the
runtime role off superuser needs a per-account sweep or a SECURITY DEFINER
read.

## Frozen HashInputs (deliberate)

`account_id` is **not** part of the canonical hash (`chain.go`
`HashInputs`). The partition membership is carried entirely by the
`prev_hash`-lookup scope. Rationale: the hash is an unkeyed sha256 over
non-omitempty canonical JSON, so adding a field would break every stored
hash and the external verifier for zero marginal protection against a
DB-writer adversary (who can recompute chains wholesale regardless). A
naive account relabel of a row IS still detected: pulling an entry out of
(or into) a partition breaks the `prev_hash` linkage of the interleaved
sequences within the affected partitions. Cryptographic tenant-ownership
binding (signed/anchored per-account export manifests) is a deliberate
follow-up, not part of this design.

## Append-only enforcement

Three layers: (1) the `Repository` interface has no Update/Delete; (2) DB
triggers (migration 0002) refuse UPDATE/DELETE on `audit_entries`; (3) the
static-analysis test (`static_analysis_test.go`) scans all backend Go/SQL
for mutation statements. Exemptions: this package's trigger tests, the
migrations dir, and `backend/internal/auditrehash`.

## Re-anchor one-shot (`fishhawkd audit-rehash`)

`backend/internal/auditrehash` is the operator-invoked, idempotent,
dry-runnable one-shot that (a) rewrites hashes under the canonical
algorithm (#302) and (b) since ADR-057 / #1828 segments the run-less rows
per `account_id`, re-anchoring each partition (including untenanted) as an
independent chain from its own genesis. It runs in one transaction with
the append-only triggers disabled inside that transaction only; any
failure rolls back both the trigger disable and every row change.
Rollout ordering for per-account verification: **backfill `account_id`
onto historical run-less rows → run `fishhawkd audit-rehash` → rely on
per-account verification.** Until the backfill lands, every historical
row is untenanted and the per-account re-anchor is a no-op.

## Newest entry per run (`NewestForRunsReader`, #6522)

`NewestForRuns` returns the newest entry of each asked category on each asked run's chain, in one query. It is an optional capability, kept off `Repository`. The caller must already be allowed to read those runs.
