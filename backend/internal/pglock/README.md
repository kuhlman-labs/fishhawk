# pglock

Postgres session locks and local transaction attempts share one holder
budget per pool (#4591, ADR-108). The store lock helpers, including
[merge intent](../mergequeue/README.md), share the `WithSessionLock`
contract. The lock session runs no transaction while `fn` runs on other
connections. `WithTxAttempt` owns one transaction on one connection and
leaves lock acquisition to the caller.

## Hazard

A session holder keeps its lock connection for as long as `fn` runs, and `fn`
acquires further connections from the SAME pool. With enough concurrent
holders the lock connections alone exhaust the pool and every `fn` waits for
a connection only another waiting `fn` could release (hold-and-wait). A
per-helper bound does not close it: two helpers with independent bounds can
together fill the pool. The budget must be shared by every helper on the
pool.

## Budget

- `BudgetFor(pool)` returns the ONE `*Budget` every caller on that pool
  shares. Registry: a package-level `map[weak.Pointer[pgxpool.Pool]]*Budget`
  under a mutex; `weak.Make` on one pool yields equal keys. A miss builds the
  budget and registers `runtime.AddCleanup(pool, forget, key)` (the cleanup
  arg is the weak key, never the pool), so a collected pool's entry is
  dropped. `Budget` holds no strong pool reference. A nil pool gets a fresh,
  unregistered 1-slot budget.
- `HolderLimit(pool)` = max(1, (`MaxConns` − `ReservedConns`) / 2), with
  `ReservedConns` = **R = 2**. Holders together hold at most `HolderLimit`
  lock connections plus `HolderLimit` fn connections, so at least R
  connections stay free for non-lock work (health checks, the boot sweep,
  tickers, handlers) even when every slot is taken. fishhawkd's pool
  (`MaxConns` = 10, `backend/internal/postgres`) admits 4 holders.
- `MinPoolConns` = R + 2 = 4. A smaller pool cannot run a holder without
  eating into the reserve, so both APIs refuse it with `ErrPoolTooSmall`
  before running any callback.

## Invariants the sizing relies on

1. **At most one extra connection per session fn.** A session holder's `fn`
   holds at most one further pool connection at a time (sequential queries
   or one transaction at a time). A `fn` that holds a transaction open while it acquires a
   second connection reopens hold-and-wait. Not enforced at runtime; pinned
   for the merge-intent, consolidated-PR-open and refinement filing fns by
   the mixed-helper test. The divergence-answer fn (sequential audit reads, a
   forge filing that holds no DB connection, one `AppendChained`
   transaction) shares the run repo's budget with the consolidated-PR-open
   helper the mixed test already drives; it is exercised end to end by
   `server.TestDivergenceAnswerPG_ConcurrentDoctrineChangeFilesOnce`.
2. **No nesting.** The session `fn` and both transaction callbacks run on
   marked contexts. Both APIs refuse a marked context or its descendants
   with `ErrNestedLock` before taking a slot or connection. `InLock(ctx)`
   reports the marker.

**Detached work from a session fn.** Goroutines spawned from `fn`
and detached from it — e.g. the server's `pumpMergeCandidateQueueDetached`
from the merge-intent decision — are ordinary NON-lock load bounded by their
own contexts. They must start from `Detach(ctx)`: it drops fn's cancellation
and deadline (`context.WithoutCancel`, values kept) and CLEARS the nesting
marker, so a lock the detached work legitimately takes later is not refused
as nested. `context.WithoutCancel` alone keeps the marker.

## Local transaction attempts

`WithTxAttempt(ctx, pool, BudgetFor(pool), opts, try, effect)` owns the
transaction. It applies the session validation below in the same order,
then rejects either nil callback with `ErrInvalidOptions` before acquisition.
The following limits and callback rules apply only to this API.

- The earlier of caller expiry and 10s bounds the whole retry loop. Each
  attempt has at most 3s starting **before** waiting for the shared slot.
  It then checks out one connection, begins at READ COMMITTED and sets
  transaction-local `lock_timeout` to 500ms and `statement_timeout` to 2s.
  A shorter positive `FnTimeout` further bounds both callbacks together
  and commit. Cancellation is checked before each callback and commit.
- The caller chooses the keys and their order. The lock-only
  `try(ctx, tx) (ready bool, err error)` may take several sequential
  `pg_try_advisory_xact_lock` locks. Only `(false, nil)` with a live
  context and successful rollback requests a retry. After releasing the
  connection and then the slot, wait for `Poll` (25ms) by default.
  `Options.JitterTxPoll` spreads competing retries by adding a fresh uniform
  delay in `[0, Poll)` on each miss, for a total in `[25ms, 50ms)`.
  Overall cancellation interrupts either wait. A fresh attempt starts with
  no locks from the previous one. `WithSessionLock` ignores this option.
- On `(true, nil)`, `effect(ctx, tx) error` runs once on the same transaction.
  A nil result permits commit. Errors retain their phase and wrapped cause.
  **Never replay on error.** In particular, a commit error can mean the
  server committed and the reply was lost. Session lapse semantics apply
  only to `WithSessionLock`.
- Unfinished work rolls back even after cancellation or panic. Rollback
  and any necessary close share a fresh cancellation-independent
  `UnlockTimeout` (5s) outside the work deadline. A failed rollback or
  uncertain commit discards the connection before release. Cleanup errors
  accompany the primary error, including on a busy attempt. Panics propagate
  after cleanup.

These are **trusted internal callbacks**. A raw `pgx.Tx` exposes transaction
control and its underlying connection, and Go deadlines require cooperation.
Use only the supplied context and transaction, sequentially, including any
required tenant setup before tenant-scoped access. Never begin a nested
transaction, commit, roll back, take a session lock, check out another
connection, detach work, make external calls or retain the transaction.
The helper waits for callbacks to return before releasing their locks.

## Session acquisition

`WithSessionLock(ctx, pool, b, key, opts, fn)`. Refused
before any slot or connection (fn never run): a marked ctx
(`ErrNestedLock`), a nil pool or `FnTimeout <= 0` (`ErrInvalidOptions`), a
nil budget or one built for another pool (`ErrBudgetMismatch`), a pool below
`MinPoolConns` (`ErrPoolTooSmall`). Otherwise each attempt takes a budget
slot, then a pooled connection, then runs `pg_try_advisory_lock`. A held lock
releases both and re-tries every `Poll` (25ms), so a waiter holds nothing
between tries; the wait is bounded only by the caller's ctx, and a canceled
ctx returns its error with fn never run. A ctx that ends mid-query returns
its error even when pgx reports the interrupted write as a net timeout
(`ctxTimeoutErr` wraps both, #5159). A try-lock query error closes the
connection before release (the lock may have been granted). Trade-off: no
FIFO fairness for same-key waiters (same-key contention is one run or one
draft).

## Session fn deadline, unlock, lapse

- `fn` runs on a context bounded by `FnTimeout` (required), applied even when
  the caller's ctx has no deadline. Cooperative: it reaches fn only through
  that context; `WithSessionLock` never abandons a running fn, because
  releasing the lock under it would break the exclusion.
- The unlock is DEFERRED, so a panic in fn still unlocks, releases the
  connection and the slot, then propagates. It runs on
  `context.WithoutCancel(ctx)` bounded by `UnlockTimeout` (5s).
- When the unlock errors or finds no lock held, the connection is CLOSED
  before release (a lock-holding session never returns to the pool) and, if
  fn returned nil, the call returns an error wrapping `ErrLockLapsed`: the
  session died mid-fn, so the exclusion may have lapsed. fn's own error
  always wins.

## Session helpers on the budget

| Helper | Key domain | FnTimeout | Lapse surfaces as |
|---|---|---|---|
| `mergequeue.(*PostgresStore).WithMergeIntentLock` | per-run intent key | `intentFnTimeout` 90s | `ErrIntentLockLapsed` wrapping `ErrLockLapsed` |
| `run` postgres repo `WithConsolidatedPROpenLock` | sha256 `fishhawk:consolidated-pr-open:` + run | `consolidatedPROpenFnTimeout` 5m | `ErrLockLapsed` (was swallowed) |
| `refinement` postgres repo `WithFilingLock` | draft UUID first 8 bytes | `filingLockFnTimeout` 30m | `ErrLockLapsed` (was discarded) |
| `run` postgres repo `WithDivergenceAnswerLock` (#3891) | sha256 `fishhawk:divergence-answer:` + run + sequence | `divergenceAnswerFnTimeout` 5m | `ErrLockLapsed`, logged at WARN by the server's answer handler |

Each store takes `BudgetFor(pool)` in its constructor. A new session lock
helper must go through `WithSessionLock` with the shared budget; a hand-rolled
session lock bypasses both the budget and the nesting check.

Separate from the ADR-094 admission groups: those are server-coordinated,
persisted slots bounding host and provider resources across stages and review
rounds; this is an in-memory bound on connection holders inside one process's
pool, and admits nothing.

## Pins

`TestWithTxAttemptValidation`, `TestWithTxAttemptLimits`,
`TestWithTxAttemptBusy` and `TestWithTxAttemptOutcome` exercise PostgreSQL
and per-call faults, including a real commit followed by a lost reply.
`TestWithTxAttemptJitter` pins the default and opt-in delays, release
before waiting and terminal failures during retry.
`TestSharedBudget_MixedTxAndSession` checks checkout order, progress and
reserved headroom with both APIs on the same six-connection pool.

`pglock_test.go` (real Postgres): `TestHolderLimit`,
`TestBudgetFor_OneBudgetPerPool`, `TestBudgetFor_ForgetDropsEntry`,
`TestWithSessionLock_RefusesInvalidCalls` (one subtest per refusal),
`_SerializesOneKey`, `_DistinctKeysDoNotBlock`, `_WaiterHoldsNoSlot`,
`_CanceledWaitNeverRunsFn`, `_BoundsFnWithDeadline`,
`_PanicInFnReleasesLock` (separate non-pooled probe session: advisory locks
are re-entrant per session), `_LapsedSessionSurfaces`, `_ReservesHeadroom`,
`_RefusesNestedLock`, `TestDetach_ChildCanAcquire`,
`TestCtxTimeoutErr` (hermetic, one case per guard branch),
`_WriteTimeoutAtDeadline` (a wrapping `DialFunc` trips a hand-fired ctx at the
try-lock write, once on the Prepare flush and once on the cached-statement
Bind flush, so no timer decides the injection; asserts the injection landed
on the intended message, `DeadlineExceeded` reachable, fn not run). pgx 5.12
normalizes these write errors before returning them and discards the socket
cause; `TestCtxTimeoutErr` separately pins preservation of a raw timeout when
one reaches the helper.

`mixed_test.go` (the merge-intent, consolidated-PR-open and refinement
filing helpers over ONE 6-connection pool,
`HolderLimit` 2):

- `TestSharedBudget_MixedHelpersUnderLoadProgress` — #4591's done-means: 12
  distinct-key holders (4 per helper) under 3 non-lock load loops, each fn
  needing two further connections, all return within `timescale.D(20s)` with
  no caller cancellation, max concurrent fns ≤ `HolderLimit`. Each fn waits
  (bounded) for 6 holders inside before it acquires, so a per-store budget
  (3 × 2 = 6 lock sessions on 6 connections) deadlocks — observed RED.
  6 is the smallest pool where that happens under R = 2.
- `TestSharedBudget_MixedHelpersReserveHeadroom` — every slot taken, every fn
  holding its extra connection, under load: a plain `SELECT 1` completes
  within `timescale.D(1s)`. R = 0 → observed RED.
- `TestSharedBudget_CrossHelperNestingRefused` — each helper inside another's
  fn gets `ErrNestedLock`; a `Detach`ed child acquires.

Per-helper pins: `mergequeue/store_test.go` `TestWithMergeIntentLock_*`,
`run/consolidated_pr_lock_test.go`, `refinement/postgres_test.go`
`TestPostgres_WithFilingLock_*` (each: `_FnCarriesDeadline`,
`_PanicReleasesLock`, `_LapsedSessionSurfaces`). The divergence answer lock:
`run/divergence_answer_lock_key_test.go` `TestDivergenceAnswerLockKey` and
`run/divergence_answer_lock_test.go` `TestPostgres_WithDivergenceAnswerLock_*`
(`_SerializesSameQuestion`, `_DistinctQuestionsDoNotBlock`,
`_FnCarriesDeadline`); its panic, cancelled-wait and lapse paths are the
shared `WithSessionLock` code those helpers' pins cover.
