# Captain-request store: chain, projection and rebuild

The chain layer (`chain.go`), the derived projection (`store.go`) and its rebuild (`rebuild.go`) for [ADR-159](../../../../docs/adr/159-captain-requests.md) D1 Storage. The package contract is [`../README.md`](../README.md).

## Categories

Every entry rides the account's GLOBAL audit chain (`run_id` NULL), appended with `audit.AppendGlobalChainedTx` inside the transaction that makes the transition. Each payload carries `repository`, `kind` and `number`, so readers select a repository or a request by comparing payload keys as text.

| Category | Payload (`chain.go`) | Actor columns |
|---|---|---|
| `captain_request_raised` | `RaisedPayload`: the validated body, the server-assigned `id` and option `key`s | the raiser's subject and actor kind |
| `captain_request_answered` | `AnsweredPayload`: `choice`, `text`, `reason`, `credential_kind`, `confirmed`, `flags` | the answerer |
| `captain_request_withdrawn` | `WithdrawnPayload`: `route: withdraw`, `reason`, `note` | the raiser |
| `captain_request_dismissed` | `DismissedPayload`: `route: dismiss`, `reason`, `note`, `credential_kind`, `confirmed`, `flags` | the dismisser |
| `captain_request_retired` | `RetiredPayload`: `predicate` (a D4 predicate or `superseded`), `superseded_by`, `evidence` (`sequence`, or `observed_state` + `observed_at`) | system |

`flags` is `{answered_by_raiser, non_session_credential, not_sitting_captain}` (ADR-159 D3). The answered state (`answered`, `done` or `declined`) is derived from the kind and the choice, not stored twice. The categories are registered in `audit/categories.go` and recorded as internal in `docs/issue-comment-surfaces.md`. The production writers are the captain-request routes (`backend/internal/server/captain_request*.go`, #5934) and the retirement evaluator (#5935). In the generic `GET /v0/audit` feed, a caller without `read:audit` sees none of these entries; #5936's containment envelopes them for every caller that holds it, so agent and run-bound readers with `read:audit` see enveloped entries of their account plus untenanted ones, and no further withhold is stacked on it. The envelope covers injection, not confidentiality. That agent-feed posture is interim under ADR-106 (an agent-reader readability dimension needs an ADR-106 amendment before E89 #4537 can absorb it).

## Readers

Each reader filters `run_id IS NULL AND account_id IS NOT DISTINCT FROM $account` and the five categories, and orders by sequence.

- `readRepositoryEntries(account, repository)`: one repository's entries.
- `readRequestEntries(account, id)`: one request's entries, by `kind` and `number` compared as text. It does not filter on repository; the caller compares the folded request's repository with its qualifier.
- `maxNumber(account, kind)`: `MAX((payload->>'number')::bigint)` over raised entries, guarded by `payload->>'number' ~ '^[1-9][0-9]{0,17}$'` in the same `WHERE`, so a malformed number is skipped and the cast cannot fail. The order is numeric: D10 follows D9. The caller holds the allocation lock.

## The shared fold

`fold(entries)` is the only state derivation. Raise, the terminal operations, `Get` and `Rebuild` all use it, and `Request.Row` is the only row builder, so "live equals rebuild" is structural. In ascending sequence order:

- a raised entry opens a request; a second raised entry for one (account, kind, number) is `ErrDuplicateID` and the fold fails;
- the FIRST terminal entry closes the request; a later one is skipped as `later_terminal_ignored` (ADR-159 D4);
- a terminal entry with no raised entry, or naming another repository, is skipped as `orphan_terminal`;
- an entry that does not decode, or names no valid request (unknown kind, number outside the guard's grammar, empty repository, an `id` that disagrees with its number, a route that does not match its category, an unknown predicate) is skipped as `undecodable`.

## Projection

`captain_requests` (migration 0128) is a DERIVED index under ENABLE + FORCE row-level security, with the `captain_requests_tenant_isolation` policy byte-identical to `audit_entries`'. The primary key is `raised_sequence`. `captain_requests_id_key` is `UNIQUE NULLS NOT DISTINCT (account_id, kind, number)`, so two untenanted rows cannot share an ID. No request prose is copied: question, options, command, detail, reasons and notes stay on the chain. There is no trigger and no operational-metadata column.

`Store` offers `Insert` (never overwrites), `Upsert`, `Get(account, id)`, `List(ListFilter)` in raised-sequence order, and `Truncate`. `ListFilter`'s account is a tri-state, as it is for `Get` and the chain readers: a nil `Account` lists only the untenanted rows, a set `Account` lists that account's rows, and `AnyAccount` drops the account predicate (exclusive with `Account`). `AnyAccount` is for admin and rebuild paths only: isolation then rests wholly on row-level security, which the superuser runtime role bypasses (`postgres/tenant.go`), so a route caller (#5934) must never set it for a request-scoped identity. `Truncate` is a `DELETE`, not a `TRUNCATE`: row-level security filters a `DELETE` but never a `TRUNCATE`, so a tenant-scoped caller deletes only its own and the untenanted rows, and the admin connection empties the table. `Upsert` is the monotonic guarded upsert: `ON CONFLICT (raised_sequence) ... WHERE last_applied_sequence < EXCLUDED.last_applied_sequence`. A stale projection is a no-op, never a regression.

**The projection never vetoes (approval condition C2).** The Desk writes the projection in the same transaction as each append, with `Upsert` of the row the fold derives from the chain after the append. There is no pending-only close: a missing or stale row never refuses a chain-valid operation, and no projection condition produces `captain_request_closed` or `captain_request_not_found`. Every refusal reads the chain.

## Rebuild

`Rebuild(ctx, db, RebuildOptions{Truncate, PageSize, Logger})` runs in ONE transaction. It deletes the rows the caller can see when asked (`Store.Truncate`), pages every captain-request global entry in ascending order, folds them, and upserts every request's row. `ErrDuplicateID` aborts the replay, so the transaction rolls back and the prior index is unchanged. Undecodable, orphan and later terminal entries are counted in `RebuildStats` and logged at WARN.

Rebuild runs in the caller's tenancy context, as `crewmessage.Rebuild` does. Under FORCE row-level security, a non-superuser with no `app.account_id` sees only untenanted rows, so a cross-account rebuild needs the admin connection or one call per account. `Truncate` is safe in both: its delete is filtered by the same policy as the chain read, so each per-account call deletes and re-creates only its own and the untenanted rows and never touches another account's. (`crewmessage.Rebuild` still issues a whole-table `TRUNCATE`; this package deliberately does not.)

## Migration path

- **0128 is additive with no backfill.** No `captain_request_*` entry existed before this change. The production writers are the routes (#5934) and the evaluator (#5935), and both write through the Desk, which projects in the append transaction.
- **Order.** Deploy migrates before the new binary starts. A reverted binary ignores the table.
- **Down.** `0128_captain_requests.down.sql` drops the policy and the table. Nothing is lost, because the chain holds every fact.
- **Re-apply.** Re-applying 0128 and running `Rebuild` reconstructs every row from the chain.
- **Requirement.** `UNIQUE NULLS NOT DISTINCT` needs PostgreSQL 15 or later; the pinned image is postgres 16.

## Store controls

Each control was mutated, run, observed red and restored. The PR's counterfactual record lists the output.

| Control | Test | Mutation that turns it red |
|---|---|---|
| first terminal wins | `TestFold_FirstTerminalWins`, `TestRebuild_ReproducesIndependentlyComputedRows` | drop the `r.Terminal != nil` skip |
| duplicate ID refused | `TestFold_DuplicateRaisedIsErrDuplicateID`, `TestRebuild_RefusesDuplicateID` | delete the duplicate check (the rebuild then fails on the pg unique violation, not `ErrDuplicateID`) |
| numeric MAX | `TestMaxNumber_OrdersNumericallyAndSkipsMalformed` | compare as text (returns 9, not 10) |
| MAX cast guard | `TestMaxNumber_OrdersNumericallyAndSkipsMalformed` | drop the regular expression (the cast fails, 22P02) |
| terminal repository match | `TestFold_SkipsOrphanAndUndecodable` | drop the repository comparison |
| raised id consistency | `TestFold_SkipsOrphanAndUndecodable` | drop the id check |
| route matches category | `TestFold_SkipsOrphanAndUndecodable` | accept any withdraw route |
| answered state from kind and choice | `TestFold_TerminalStates` | always `answered` |
| reader account scope | `TestReaders_ScopeToAccountRepositoryAndRequest` | drop `account_id IS NOT DISTINCT FROM $1` |
| reader repository scope | `TestReaders_ScopeToAccountRepositoryAndRequest` | drop the repository comparison |
| reader global-chain scope | `TestReaders_ScopeToAccountRepositoryAndRequest` | drop `run_id IS NULL` from `chainScope` (a same-account per-run dismissal of the same request is read by both readers) |
| `List` account tri-state | `TestStore_InsertGetListTruncate` | read a nil `Account` as any account (the untenanted listing returns every account's rows on the admin pool); drop the `AnyAccount`/`Account` exclusivity check |
| tenant-scoped rebuild truncate | `TestRebuild_TenantScopedTruncateKeepsOtherAccounts` | make `Truncate` a whole-table `TRUNCATE` (the probe, granted `TRUNCATE`, wipes another account's rows) |
| known category on append | `TestAppendEntry_RefusesUnknownCategory` | drop `isCategory` |
| monotonic upsert | `TestStore_UpsertIsMonotonic` | drop the `WHERE` guard |
| rebuild truncate | `TestRebuild_ReproducesIndependentlyComputedRows` | skip the truncate (the stale row survives) |
| `NULLS NOT DISTINCT` | `TestMigrate_CaptainRequestsTable` | plain `UNIQUE` |
| tenant policy | `TestMigrate_CaptainRequestsTable`, `TestCaptainRequests_RLSIsolation` | `USING (true) WITH CHECK (true)` |
| category registration | `TestKnownCategories_CaptainRequest` | remove a map entry |
