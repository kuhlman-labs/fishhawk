# Captain-request Desk: terminal transitions

The Desk (`desk.go`) and its terminal transitions (`terminal.go`) for [ADR-159](../../../../docs/adr/159-captain-requests.md) D3 and D4: `Answer`, `Withdraw`, `Dismiss` and the `Retire` primitive, plus the lock-free `Get`. The package contract is [`../README.md`](../README.md); the chain and projection are in [`store.md`](store.md), the raise in [`raise.md`](raise.md), and the evaluator that calls `Retire` in [`evaluate.md`](evaluate.md).

## The Desk

`NewDesk(pool, Options{Limits, Now})`. A zero `Limits` selects `DefaultLimits()`; a nil `Now` selects `time.Now`. `Actor{Subject, Kind, CredentialKind}` is who acts: subject and kind ride the appended entry's actor columns.

Every mutation runs in ONE `postgres.WithTenant` transaction (READ COMMITTED). In that transaction it takes its advisory locks, re-reads the CHAIN, appends, and writes the projection with the monotonic `Store.Upsert` of the row the shared fold derives from the chain after the append. Every lock is `pg_advisory_xact_lock`, held through commit. A projection failure rolls the operation back; `Rebuild` is the repair path.

## Lock keys and lock order

Each key is the first 8 bytes of a sha256 over a domain prefix, the account UUID (or `untenanted`), and length-prefixed parts:

| Key | Domain | Parts | Serializes |
|---|---|---|---|
| `subjectLockKey` | `fishhawk:captain-request:subject:` | repository, subject | one subject's raises in one account and repository (D4 Raise serialization) |
| `requestLockKey` | `fishhawk:captain-request:request:` | kind, number | every terminal transition of one request (D4 Terminal ordering) |
| `allocLockKey` | `fishhawk:captain-request:alloc:` | kind | ID allocation, one counter per account and kind (D1) |

The global lock order is **subject → target request → alloc → the audit global-chain partition lock** (taken inside `audit.AppendGlobalChainedTx`). The terminal operations take **request → partition**. No path takes them in another order.

## `Get`

`Get(ctx, account, repository, id)` reads the request's entries from the chain and folds them, in a READ ONLY transaction with no lock. It writes nothing: no entry, no projection repair (D4: admitted reads write nothing). An unknown ID and an ID whose repository differs from the qualifier return the same `ErrNotFound` (D5).

## Terminal transitions

`Answer`, `Withdraw`, `Dismiss` and `Retire` share `closeLocked`. In one transaction it:

1. takes `requestLockKey(account, id)`;
2. re-reads the request's entries from the CHAIN and folds them;
3. refuses `ErrNotFound` (an unknown ID, or another repository) or `ErrClosed` (any terminal entry already on the chain);
4. runs the operation's own check;
5. appends the terminal entry;
6. projects with `Upsert` of the post-append fold.

Only AFTER that transaction committed does the Desk fire its request-terminal observer (`notifyTerminal`), which `NewEvaluator` installs: the `request_closed` cascade ([`evaluate.md`](evaluate.md)). The cascade retires each dependent in its OWN `Retire` transaction, taking only that dependent's lock, so it never holds the closed request's lock while it waits. A refused operation fires nothing. A superseding `Raise` fires the observer for its target after the raise committed.

**The chain check under the request lock is the SOLE terminal-ordering control (approval condition C2).** The first terminal entry in chain order wins; a later operation appends nothing and is refused `captain_request_closed`. The projection is never read to admit or refuse: a missing or stale row is overwritten by `Upsert`, and no projection condition produces `captain_request_closed` or `captain_request_not_found`. Every refusal appends nothing.

| Operation | Own check | Entry |
|---|---|---|
| `Answer(AnswerParams)` | `ValidateAnswer` against the kind and option count read from the chain | `captain_request_answered`: choice, text, reason, `credential_kind`, `confirmed`, flags; state `answered`, `done` or `declined` |
| `Withdraw(CloseParams)` | `ValidateClose`; the actor's subject equals the raiser's, else `ErrNotRaiser` | `captain_request_withdrawn`: route `withdraw`, reason, note |
| `Dismiss(CloseParams)` | `ValidateClose` | `captain_request_dismissed`: route `dismiss`, reason, note, `credential_kind`, `confirmed`, flags |
| `Retire(RetireParams)` | the predicate is one the request declared; `Recheck` holds with evidence before its deadline | `captain_request_retired` by the system actor `system:captain-request`: predicate, evidence |

Every operation needs a non-empty actor subject and kind (`Retire` acts as the system actor). The Desk computes D3's `answered_by_raiser` (actor subject equals the raiser's) and `non_session_credential` (credential kind is not `session`). `not_sitting_captain` and `confirmed` are caller inputs.

## No authorization in the store

**The store performs NO authorization for `Answer`, `Dismiss` or `Retire` (approval condition C6 d).** The callers (#5934) must refuse agent, run-bound, seat and dispatcher subjects, and must derive `NotSittingCaptain`, `Confirmed` and `CredentialKind` server-side. Only the evaluator (`evaluate.go`) may call `Retire`. `Withdraw`'s raiser check is the only identity check inside the package, and the caller still owns raise eligibility and the `write:stages` check (D4).

## `Retire` and its `Recheck` contract

`Retire(ctx, RetireParams{Account, Repository, ID, Predicate, Recheck})` returns `(request, retired, err)`.

- `Recheck` is REQUIRED; nil is `ErrInvalid`. `Predicate` must be a D4 predicate; `superseded` is the raise's path and is `ErrInvalid` here.
- Under the request lock, after the chain check, the request must have declared `Predicate` in `retire_when`, else `ErrInvalid` and `Recheck` is not called.
- **`Recheck` must be read-only and must take no advisory lock (approval condition C6 e).** It runs in the Desk's transaction, under a context the Desk bounds with `Limits.RecheckTimeout` (5 s by default, documented in the README).
- Only `true` with non-empty evidence, returned before the deadline, retires. `false` returns the open request with `retired = false`. An error, empty evidence (no sequence, and not both an observed state and time) or an expired deadline returns an error. **A deadline expiry retires nothing**, even when `Recheck` ignores its context and then claims success.

## Controls

Each control was mutated, run, observed red and restored. The PR's counterfactual record lists the output.

| Control | Test | Mutation that turns it red |
|---|---|---|
| chain terminal check (first terminal wins) | `TestDesk_SecondTerminalRefused` | delete the `!r.Open()` refusal: 4 terminal entries on the chain |
| request lock | `TestDesk_RacingTerminalOps_ExactlyOneTerminal` | drop the `requestLockKey` acquisition: 4 terminal entries on the chain, 4 ops succeed |
| projection never vetoes (C2) | `TestDesk_TerminalOpAfterTruncateReprojects` | a pending-only `UPDATE ... WHERE state = 'open'` mapped to `ErrNotFound`: every op refused; no projection at all: rows missing |
| repository qualifier | `TestDesk_GetRefusesOtherRepository` | drop the repository comparison in `loadRequest` |
| `Get` writes nothing | `TestDesk_GetWritesNothing` | `Get` projects: the read-only transaction refuses the write (25006) |
| withdraw ownership | `TestDesk_WithdrawOwnershipAndRoute` | delete the subject comparison |
| close reason and note | `TestDesk_WithdrawOwnershipAndRoute`, `TestDesk_DismissRecordsRouteAndFlags` | skip `ValidateClose` in `Withdraw` or `Dismiss` |
| answer form | `TestDesk_AnswerInvalidFormAppendsNothing` | skip `ValidateAnswer` |
| actor required | `TestDesk_AnswerInvalidFormAppendsNothing` | `requireActor` admits an empty subject |
| D3 flags and passthroughs | `TestDesk_AnswerRecordsFlagsAndCredential` | hard-code `answered_by_raiser`, `non_session_credential`, `not_sitting_captain` or `confirmed` false |
| `Recheck` required, result, evidence, deadline, declared predicate, `superseded` refused | `TestDesk_RetireRequiresRecheck` | drop each check |
| lock-key separation | `TestLockKeys_DomainSeparated` | drop the length prefix; drop the account |
| observer fires after commit, once, never on a refusal | `TestDesk_TerminalObserverFiresAfterCommit` | fire inside the transaction: the observer's pool read sees the request open |

The racing test's barrier (approval condition C5) releases an op that passed the chain check as soon as every other op is past its check or observed waiting on that request's advisory lock in `pg_locks` (`granted = false`). Five seconds is only a backstop; on correct code each iteration takes about 0.1 s.
