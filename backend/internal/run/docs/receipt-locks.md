# Receipt writer locks (dormant)

**No writer can adopt `run.WithReceiptLocks` as shipped.** The lock encoding
is a proposed architectural decision and may change until the Captain
ratifies it in an ADR. The first writer must name that ADR and remove
[`TestReceiptLockDormant`](../receipt_lock_guard_test.go) in the same change.
It also needs #6467's shared activation barrier and fresh mode proof.
Neither is implemented here. This grants no deployment or cleanup authority.

Today `server.handleCreateRun` and flat `handleRecoverRun` read by repository
and key and rely on the partial unique index on `runs` for races. Scheduled
and alert starts feed the start path. In-place child recovery bypasses the
key. No ordinary writer participates in this protocol. The two fixed
occupancy checks in #6579 alone provide no serialization.

## Which locks a writer needs

Authenticate, authorize the operation and repository or target, then validate
the request before any lookup. Use a value snapshot of the authorized
repository, exact key and resolved caller. Use the authenticated account
even for an accountless target. A verified caller without an account selects
one explicit local partition. Never infer local from a resolution failure
or use the permissive invalid-to-nil fallback in `server.identityAccountID`.

| Operation | Kind | Ordered probes |
| --- | --- | --- |
| HTTP/MCP, scheduled, alert or any other keyed start | `ReceiptStart` | R(repo, key), independent of caller |
| Flat or in-place recovery | `ReceiptRecover` | R → A(account, key) or L(key) |
| Keyed retry | `ReceiptRetry` | R → A or L |
| Keyed dispatch | `ReceiptDispatch` | R → A or L |
| Queued continuation | `ReceiptContinuation` | R → A or L from the original binding |
| Expiry of a keyed refusal | `ReceiptExpiry` | R → A or L from the original binding |

Workers reproduce the original repository, key and caller, never their own
identity. For every two-lock kind supply exactly one of a nonzero
`AccountID` UUID or `Local: true`. Verb, target ID and target account are
absent from both identities. Unkeyed work bypasses this API. Never invent a key.

The repository must be nonempty. Preserve all its bytes, including edge
spaces. The request layer trims the key once (`server/runs.go` and
`server/recover.go`). Reject empty keys and keys unequal to
`strings.TrimSpace(key)`. Preserve case, interior spaces and Unicode form.
This follows `GetRunByIdempotencyKey` in [queries.sql](../queries.sql),
migration 0011's partial (repo, idempotency_key) index, 0137's caller
index and #6579. Folded repository identity (0133) has no role. Reassess
before any index, normalization or deterministic collation change.

## Integration order for #6467

1. After authorization and validation, prepare the pairs once.
   [`pglock.WithTxAttempt`](../../pglock/README.md#local-transaction-attempts)
   owns BEGIN at READ COMMITTED. Extend the **start of try on every attempt**
   to take the shared activation barrier and obtain fresh mode proof on
   that transaction before the first key (ADR-176 §4). An outer transaction
   or a check after the keys cannot supply this. Hold the barrier through
   decision and transaction end. Reacquire it and refresh proof after every
   rollback. These are the only exceptions to a lock-only try.
2. Try R first, then A or L when required. Stop on the first miss or
   error. Every participant, including maintenance, must use only the
   nonwaiting, exclusive transaction overload on these pairs. Never
   reverse order or wait for either key. Only a clean miss and successful
   rollback permit another attempt. No occupancy, row or mutable-state
   reads and no effects in the probe loop.
3. With all locks held, issue **subsequent statements** for #6579's fixed
   start check (any legacy binding or retained receipt there) or legacy
   check (legacy binding there), then scoped lookups. Apply
   `postgres.SetTenant` before tenant-scoped access. Resolve authorized
   legacy replay first. Never infer freedom from a filtered miss or expose
   a hidden occupant. Reauthorize results. Writers own replay, conflict
   and consistency decisions before mutable preconditions and admission
   (ADR-164 D1 as amended by ADR-175 §§1–5 and ADR-177 §4).
4. Preserve group → stage → slots → run and recovery's stage-before-run
   order where applicable. Lock target run before receipt. Recheck under
   lock and hold through commit or rollback. A retained keyed refusal
   occupies its key until deletion commits. Expiry must reproduce the same
   pairs and recheck eligibility, identity, time evidence and disposition.
   Keep ADR-177 §§5–6 privileges intact. Only the dedicated maintenance
   executor may invoke the fixed no-argument operation returning a count.
   No caller-selected search, direct delete or cross-account read grant.

The trusted effect gets the exact marked, bounded context and
`ReceiptLockedTx.Tx()` from the successful attempt. Use them sequentially.
`pglock.InLock` only detects nesting and proves no key ownership. No extra
checkout, nested transaction or lock helper, independent commit or rollback,
detached work, external call or retained Tx. The raw Tx cannot enforce
these obligations. A stronger invocation-bound capability belongs to #6467.

## Results and rollback

Match errors with `errors.Is`. Only `ErrReceiptLockUnavailable` signals a
retryable pre-effect 503 for #6467. Never log inputs or results. The helper
discards diagnostic names, callback text and driver and cleanup errors.

| Outcome | Run error | Only additional cause |
| --- | --- | --- |
| Invalid request, zero or unknown kind, or nil effect | `ErrReceiptLockInvalid` | none |
| Marked context, including a canceled one | `ErrReceiptLockNested` | `pglock.ErrNestedLock` |
| Nil pool | `ErrReceiptLockNilPool` | `pglock.ErrInvalidOptions` |
| Invalid options | `ErrReceiptLockInvalidOptions` | `pglock.ErrInvalidOptions` |
| Nil or foreign budget | `ErrReceiptLockBudgetMismatch` | `pglock.ErrBudgetMismatch` |
| Fewer than four pool connections | `ErrReceiptLockPoolTooSmall` | `pglock.ErrPoolTooSmall` |
| Other failure before entry | `ErrReceiptLockUnavailable` | caller's own `ctx.Err()` if non-nil |
| Effect returns any error, including cancellation | `ErrReceiptEffect` | none |
| Failure after a nil effect result | `ErrReceiptCompletion` | none |
| Confirmed commit | nil | none |

Request checks precede budget lookup. For valid requests pglock checks
setup in table order. On slot, checkout, BEGIN, SET LOCAL, probe, backoff
or busy ROLLBACK failure, join only the caller's own non-nil `ctx.Err()`
(`context.Canceled` or `context.DeadlineExceeded`). A live caller gets
unavailable alone, even for an internal 3 s or 10 s limit or a child
context canceled by a tracer.

After entry, progress takes precedence even if the effect returns a setup
sentinel. A non-nil result requests rollback. Panic propagates after cleanup.
Cancellation before commit after a nil result, a rejected commit and a lost
reply all yield completion failure. A lost reply can hide a commit. Never
replay after entry or wrap the call in an outer retry. Publish a decision
requiring a write only on confirmed commit.

### Deliberate refusal without a write

Keep a typed result local to this call and initially unset. In this
writer sketch, `check` stands for the authorized checks above and
`write` uses the same transaction. Set the result only on the deliberate
refusal branch, immediately before returning the private rollback error.

```go
type conflict struct{ code string }

func decide(ctx context.Context, pool *pgxpool.Pool, req run.ReceiptLockRequest) (*conflict, error) {
    var refusal *conflict
    rollback := errors.New("private refusal")
    err := run.WithReceiptLocks(ctx, pool, req, func(work context.Context, locked run.ReceiptLockedTx) error {
        occupied, err := check(work, locked.Tx())
        if err != nil {
            return err
        }
        if occupied {
            refusal = &conflict{code: "idempotency_key_conflict"}
            return rollback
        }
        return write(work, locked.Tx())
    })
    if refusal != nil && errors.Is(err, run.ErrReceiptEffect) {
        return refusal, nil
    }
    return nil, err
}
```

pglock rolls back the refusal. An ordinary failure leaves the result unset.
Never project a conflict on unavailability or completion failure.
`TestReceiptLockDecisionRollback` checks a real insert from another session
after each outcome.

## Proposed v1 encoding

Reserve the two-int4 namespace with high bytes R (0x52), A (0x41) and
L (0x4c). Use one parameterized statement per pair.

```sql
SELECT pg_catalog.pg_try_advisory_xact_lock($1::integer, $2::integer)
```

PostgreSQL keeps [two-int and bigint keys separate](https://www.postgresql.org/docs/16/functions-admin.html#FUNCTIONS-ADVISORY-LOCKS).
Transaction end releases the locks. Never use session, shared, blocking or
single-bigint variants for these names.

1. Concatenate ASCII `fishhawk:receipt-key:v1`, one NUL, the one-byte tag,
   `frame(scope)` and `frame(key)`. Each frame consists of an unsigned
   64-bit big-endian byte count followed by those bytes.
2. Scope is exact repository UTF-8 for R, the 16 UUID bytes in canonical
   order for A, or zero bytes for L. Key is exact UTF-8. Hash with SHA-256.
3. Read `tag || digest[0:7]` as two consecutive signed big-endian int32
   bit patterns. Bind high word first. A query or scan error terminates the
   attempt. Only a clean false means busy.

The literal vectors below use U = `01234567-89ab-cdef-0123-456789abcdef`
and V = `11111111-2222-3333-8444-555555555555`. The composed é is U+00E9.
`\u0301` denotes the combining acute accent after an ASCII e. The key
`clé 🐟` includes one space and U+1F41F and occupies nine bytes.

| Tag | Scope | Key | High | Low |
| --- | --- | --- | ---: | ---: |
| R | acme/widgets | build-41 | 1379532565 | 1976958324 |
| A | U | build-41 | 1104557186 | 1745548860 |
| L | empty | build-41 | 1281126035 | -1972395246 |
| R | acme/ab | c | 1389989785 | -590162223 |
| R | acme/a | bc | 1377139314 | -749176140 |
| R | café/雪 | clé 🐟 | 1380193277 | -2146426762 |
| A | U | clé 🐟 | 1099255350 | 62921529 |
| L | empty | clé 🐟 | 1283166761 | 988986615 |
| R | `cafe\u0301/雪` | clé 🐟 | 1386510709 | 1872274873 |
| R | café/雪 | `cle\u0301 🐟` | 1390248779 | -1102582096 |
| A | V | build-41 | 1096125734 | 444034340 |
| R | Acme/widgets | build-41 | 1389135178 | 486333653 |
| R | acme/widgets | Build-41 | 1381085782 | 1499623173 |
| R | café/雪 | `clé  🐟` (two spaces) | 1382921479 | -986546141 |

[`TestReceiptLockKeyVectors` and `TestReceiptLockKeySQLParity`](../receipt_lock_keys_test.go)
independently check Go and SQL against the literals. A future SQL expiry
implementation must match them byte for byte.

### Collisions and version changes

For N distinct logical keys simultaneously needed in one domain, model
the 56 digest bits as independent uniform draws from H = 2^56. The tag
adds no entropy within that domain. The probability of any collision is
`1 − ∏(1 − i/H)` over i = 0…N−1, approximately
`1 − exp(−N(N−1)/(2H))` and at most `N(N−1)/(2H)`.
For 1,000 keys this is about 6.93 × 10⁻¹². Sum the within-domain bounds
for R, A and L or conservatively apply one bound to the total count.

Repeated identical logical keys serialize intentionally. A collision
between distinct requests costs extra waiting up to a retryable pre-effect
timeout. Always use original values for authorization, identity, occupancy,
binding, replay and conflict. Within one request even identical digests
give distinct R and A/L pairs because the external tags differ.
[Acquisition is reentrant](https://www.postgresql.org/docs/16/explicit-locking.html#ADVISORY-LOCKS).
The transaction can try an already held pair again successfully while a
rival session still gets false.

Writers using different lock versions can miss each other. After adoption,
changing version, namespace, framing or output requires either a coordinated
release draining and fencing **all** old writers, including expiry and
in-flight work, before any new writer runs, or a dual-acquisition transition.
In the latter, deploy both versions everywhere before allowing new-only
use. Acquire every R before any A/L, use a fixed version order within each
domain and roll back on any miss. Never overlap old-only and new-only writers.
Preserve the ADR-175/176 rollback floor and all live bindings.

## Lock inventory for integration

Paths here are relative to `backend/internal`. Recheck advisory SQL, pglock
call sites, row locks, migration and trigger SQL on the landing base. These
sites currently take no receipt keys. Nonwaiting probes add no wait edge
on these keys, but cycles involving other locks remain possible.

| Sites | Existing dependencies to preserve |
| --- | --- |
| `run/queries.sql`, `run/postgres.go` | `LockStageForUpdate` and `LockRunForUpdate` cover transitions, retry, kind resolution, reopen, merge supersession, input resume and scope parks. Guarded transitions lock stage FOR NO KEY UPDATE before run FOR UPDATE. `TransitionStageFromLiveRunTx` only reads run liveness. |
| `run/recovery_tx.go`, `run/plan_defect.go`, `mcptoken` | `LockRecoveryTx` and `RedriveChildTx` lock all discovered stages FOR NO KEY UPDATE in UUID order, then runs FOR UPDATE in UUID order before audit. Keep stage locks compatible with FK key share. Plan-defect paths also involve gate, token and artifact locks. |
| `audit/postgres.go` and chained append callers | `AppendChainedTx` locks the run FOR UPDATE, including anchored, budget, deduped, guarded and grooming-window paths. `AppendGlobalChainedTx` waits on a bigint for the account or null global partition. |
| Writes and triggers | Allow for unique-index waits on keyed inserts, stage, run, slot and `scopeamendment/postgres.go` writes and lineage, account, repository, run and stage FKs. Inert 0137 links receipts to account, target run and audit entry. The 0138 tracker writes terminal clocks only after attachment. Progress (0136), clocks and receipts confer no advisory key. |
| `server/host_dispatch.go`, `concurrency/store.go`, `specialistjob/store.go` | `LockStageAdmission` is outside PostgreSQL. `admitTx` tries sorted account/group bigints before stage FOR UPDATE and slots. `promoteTx` waits on sorted groups before stage, slots and run via audit. Specialist jobs lock a job and use `TryGroupLockTx`. Merge-window checks use mergequeue base locks. |
| Other bigint transaction locks | `mergequeue` run/base locks meet entry, candidate, occupancy, train and window rows. `captain` and `delegationconfirm` share a key. `captainrequest` desk, raise and terminal paths take subject, request and allocation keys as applicable before global audit. `allstop` uses partition/repo, `crewmessage` the thread root, `watchseat` a shared/exclusive seat gate and seat rows. |
| Session locks and administration | `WithSessionLock` covers mergequeue intent, run consolidated PR open and divergence answer, refinement filing and watchseat clearance. The migration driver and `receiptcutover/locks.go` share a migration bigint. Cutover also locks schema_migrations, runs, operator_action_receipts, run_terminal_clocks and receipt_cutover_observation tables (ADR-178/179). pgtest bootstrap is test-only. |
| Separate row locks | Alert incident claim before start, campaign rows/items/dispatch holds, concern carryover, OAuth code/refresh rows, repoacl watermarks and repoidentity backfill rows/table locks can meet other writers. Keep existing blocking work outside the retry loop. |

## Bounds and capacity

The earlier of caller deadline and 10 s bounds the retry loop. Each
attempt gets 3 s starting before the shared slot. Local lock timeout is
500 ms and statement timeout is 2 s. `FnTimeout` is 3 s. Cleanup gets
a fresh 5 s bound. These limits require cooperative callbacks. Each busy
retry waits 25 ms plus fresh uniform jitter in [0, 25 ms) with no lock,
transaction, checkout or slot held. Cancellation interrupts the wait.

`postgres/postgres.go` sets MaxConns to 10. ADR-108 and
`pglock.HolderLimit` give (10−2)/2 = 4 slots shared with session helpers
per pool. Each attempt consumes one slot and one checkout. With s slots
otherwise occupied and mean slot time t seconds, independent one-attempt
starts have an ideal ceiling of (4−s)/t per second. At 50 ms that is
80/s with no competing holders, 40/s with two and zero with four. A fifth
can exhaust its 3 s attempt waiting for a slot. Retries and same-key
contention reduce throughput. There is no FIFO guarantee or tuning change.
Measure slot time and saturation in #6467 before adoption.
