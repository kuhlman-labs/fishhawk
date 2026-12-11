# decisionindex

`decision_index` (migration 0088) is a **derived, rebuildable projection** of the decision-bearing entries on the audit chain — E75.2 / #3730, implementing ADR-082 (#3728) decision (a)2 and binding rules 1, 3 and 4.

## Contract

- **The chain is the sole authority.** The index is never a source of truth. Each row cites its source entry by `source_sequence` (the primary key) and `source_entry_hash` (tamper detection). The recorded reason is a POINTER — `reason_sequence` + `reason_key` (the payload key holding it) — and the prose is never copied (ADR-082 rule 1).
- **Rebuildable, so no append-only trigger.** The table can be truncated and reconstructed from the chain at any time with `fishhawkd decision-index backfill --rebuild`.
- **Rebuild is byte-identical, structurally.** `audit_entries.sequence` is a table-wide BIGSERIAL, so it is a sound primary key: exactly one row per decision-bearing entry. Every column is a pure function of the entry plus its joined `RowContext`, and there is deliberately no `indexed_at` or other operational metadata the chain does not carry (#3730 approval condition 4). The backfill and the live writer share ONE `Extract` (pure, no DB, no clock) and ONE context query (`resolveContexts`), so they produce the same row for the same entry. Pinned by `TestBackfill_RebuildIsByteIdentical` (backfill vs backfill) and `TestIndexingRepository_IndexesLikeBackfill` (live writer vs backfill), both comparing complete rows.
- **Tenant isolation.** Forced RLS keyed on `account_id`, and the `decision_index_tenant_isolation` predicate is byte-identical to 0057's `audit_entries` policy (NULL-account rows stay visible — the #1829 window). `TestDecisionIndex_RLSIsolation` runs under a NOBYPASSRLS probe role, because the admin test role is a superuser and bypasses even FORCE.

## The nine decision classes

`decisionBearing` in `decisionindex.go` is the single source of truth, read by the extractor, the backfill, the gap check and the writer. `TestDecisionBearingCategories_AllRegistered` pins every key against `audit.KnownCategories`, so renaming a category fails a test instead of silently removing it from the index.

| Audit category | `decision_class` | Reaches the chain through |
|---|---|---|
| `approval_submitted` | `plan_approval` | `AppendChained` |
| `concern_waived` | `concern_waive` | `AppendChained`; a confirmed waive proposal (E80.28 / #5229) **`audit.GuardedChainAppender` only** |
| `concern_deferred` | `concern_defer` | `AppendChained` |
| `concern_addressed_by_condition` | `concern_addressed_by_condition` | `AppendChained` |
| `scope_amendment_decided` | `scope_amendment` | `AppendChained` |
| `acceptance_triage_arbitrated` | `acceptance_arbitration` | **`audit.AnchoredChainAppender` only** |
| `merge_verdict_recorded` | `merge_verdict` | `AppendChained` / `audit.DedupedChainAppender` |
| `clarification_answered` | `clarification` | `AppendChained` |
| `grooming_disposition_recorded` | `grooming_disposition` | **`audit.GroomingWindowAppender` only** |

Every class is run-scoped. An entry with no run ID, or whose run row no longer exists, is never guessed at. `Extract` returns `ErrNoRun`, the resolver returns `ErrRunMissing`, the backfill counts the entry as `rows_skipped_no_run`, and the gap check reports it as orphaned.

## Columns worth knowing

- `outcome`: for concern_waive, concern_defer, concern_addressed_by_condition and clarification, the category itself implies the outcome. Every other class reads the payload ladder `decision` → `verdict` → `outcome`.
- `reject_class`: approval_submitted's E75.1 (#3729) `reject_class` (scope/approach/verification/other). It is empty for an approval, for a rejection recorded without a class, and for an entry that predates E75.1.
- `concern_category_raw` / `concern_category` / `concern_category_unmapped` / `severity`: taken from the payload's `category` / `severity` when those keys are present (E75.1 added them to concern_addressed_by_condition). Otherwise they are joined from the `review_concerns` row that the payload's `concern_id` names.
- `touched_paths`: the `scope.files[].path` values from the run's LATEST plan artifact, sorted and de-duplicated. The value is empty when the run has no plan, or when the plan predates the `scope.files` object shape — decoding is shape-TOLERANT so a historical plan never fails indexing: a `scope` that is not an object, a `files` that is not an array, and any element that is not an object carrying a string `path` (a legacy bare-string entry such as `{"scope":{"files":["a.go"]}}`) each contribute nothing, and only content that is not JSON at all is an error. An intolerant decode aborts the whole backfill page and fails live indexing for every decision on that run.
- `escalation_keys`: the `fired_keys` of the LATEST `escalation_fired` entry with the SAME stage and a LOWER sequence than the decision, sorted and de-duplicated (#3730 approval condition 3). An escalation fired on a different stage never contributes. The value is empty when no such entry exists. An `escalation_fired` entry's stage is its `stage_id` COLUMN, falling back to its payload `stage_id` when the column is unset; that fallback is matched case-insensitively at BOTH layers (the candidate SQL lowercases the payload value, `escalationStage` parses it), so a non-canonically-rendered payload uuid is not silently dropped by one filter and accepted by the other.
- `doctrine_version`: `runs.workflow_sha` today. ADR-082 rule 4's charter revision will replace the column's VALUE, not the column, once E71.2 (#3242) binds it at admission.

## Concern-category normalization

`NormalizeConcernCategory` trims the value, lowercases it, and collapses whitespace and underscores to hyphens. It then looks the result up in `concernCategoryAliases`. The correctness family is seeded verbatim from `server/defer_concern.go`'s `deferDefectCategories`. The other families (testing, performance, documentation, maintainability, scope) are the common reviewer synonyms.

**An unmapped value is indexed as ITSELF**, with `concern_category_unmapped = true`. It is never dropped and never coerced. The backfill reports the sorted, distinct set as `unmapped_categories`, which tells you which aliases to add next.

## The live writer (`writer.go`)

`NewIndexingRepository(inner, store, resolver, logger)` wraps the concrete audit repository at the SINGLE construction point, `newAuditRepository` in `backend/cmd/fishhawkd/serve.go`.

- **Best-effort, never failing a decision.** The decorator delegates every method. After a SUCCESSFUL append of a decision-bearing entry, it resolves the context, extracts the row, and upserts it. A failure at any of those three steps is logged at WARN (naming the sequence, category and failing step) and swallowed. The caller gets back exactly the entry and `nil` error the inner repository returned. An inner-repository error is returned unchanged, and nothing is indexed. Tests: `TestIndexingRepository_{IndexFailure,ResolveFailure,ExtractFailure}DoesNotFailAppend` (each reads the committed audit row back) and `TestIndexingRepository_InnerErrorPropagatesUnchanged`.
- **Detached from caller cancellation.** The index write runs on `context.WithoutCancel(ctx)`, bounded by `IndexTimeout` (5s). A client that disconnects after its decision committed therefore does not also lose the row. Test: `TestIndexingRepository_IndexSurvivesCallerCancellation`.
- **Capability-forwarding obligation.** `server/*.go` type-asserts nine OPTIONAL capabilities off `cfg.AuditRepo`: `AnchoredChainAppender`, `DedupedChainAppender`, `FamilyWindowAppender` (#4012, the generic family-keyed window capability the report seam's comms settlement asserts), `GroomingWindowAppender`, `GuardedChainAppender` (E80.28 / #5229, the lock-then-guard-then-append every waive-proposal state write uses; the waive-proposal verbs fail closed with 503 without it), `GuardedStampAppender` (#6184, the guarded append whose payload is stamped under the run-row lock; every notice-obligation claim uses it), `ObligationReader` (#6184, the bounded per-obligation notice read, forwarded unchanged because it is a read), `RetryBudgetAppender` and `UpkeepWindowAppender` (#3923). If a decorator carried only `audit.Repository`, each assertion would return `ok=false`. That would silently disable acceptance arbitration's atomic path, grooming capture and the upkeep capture's atomic path (its in-transaction binding re-check and watermark scan), and it would drop two of the nine decision classes, which reach the chain only through those capabilities, plus every proposal-linked `concern_waived` (a human's confirm of an agent's waive proposal), which reaches the chain only through `GuardedChainAppender`. The decorator therefore embeds `FullRepository` (Repository plus all nine), overrides every append method so the result is indexed, and `NewIndexingRepository` **fails closed** (`ErrMissingCapability`) on an inner repository that lacks one. A decorator that claimed a capability the inner could not honour would defeat the server's non-atomic fallback. `AppendChainedGroomingWindowClose`, `AppendChainedUpkeepWindowClose` and `AppendChainedFamilyWindowClose` index only the watermark, which is not decision-bearing. The consumed dispositions were indexed when they were appended. `upkeep_disposition_recorded` and `comms_disposition_recorded` are not decision classes today; their batches still route every entry through `r.index` (a no-op until classified). The generic `AppendChainedFamilyDispositionBatch` is a THIRD path to `grooming_disposition_recorded` (family `grooming`), so its `r.index` routing is load-bearing; `TestIndexingRepository_CapabilityPathsIndex`'s `FamilyWindowAppender/grooming-batch-indexes` subtest pins it (the comms subtest cannot: comms rows are not decision-bearing).
- **Drift guard by source scan.** `TestIndexingRepository_ForwardsEveryOptionalCapability` parses `backend/internal/audit/*.go` (non-test files) with `go/parser` and collects every exported interface whose name ends in `Appender`. A name it does not recognise lands in the switch's default arm, and the test goes RED. **Adding another `*Appender` to package audit therefore obliges this package:** add the interface to `FullRepository`, add an overriding method that calls `r.index`, and list the new interface in the test's switch. Reflection cannot enumerate a package's declared interfaces, which is why the guard scans source (#3730 approval condition 5). `serve_test.go`'s `TestNewAuditRepository_WiredRepoKeepsEveryCapability` keeps an explicit assertion for each of the nine capabilities against the wired value, and `TestIndexingRepository_CapabilityPathsIndex` drives the upkeep, family (comms + grooming), guarded (admit indexes, refusal writes and indexes nothing) and stamped guarded (stamp indexes, refusal writes and indexes nothing) paths, and the obligation read's forward, through the decorator over real Postgres. `TestNewAuditRepository_GuardedWaiveIndexes` drives the wired value's guarded append end to end. `AppendChainedGuarded` and `AppendChainedGuardedStamped` return a guard or stamp refusal unwrapped and unindexed, so the server's `errors.As` on its typed refusal keeps working.
- **Coverage residual.** Only appends made through the wired repository are indexed. An append through an `audit.Repository` built anywhere else (tests, one-off commands) is not. That is acceptable because the chain is the authority: `check` names the shortfall and `backfill` closes it.

## Gaps and orphaned entries (`fishhawkd decision-index check`)

`Store.Gaps` finds every decision-bearing audit entry that has no index row and splits the results into two groups:

- **True gaps**: the run row still exists, so a backfill can close the gap. `check` exits 1 when any true gap exists, so a cron job can alert on it.
- **Orphaned entries**: the run row no longer exists, or the entry carries no run ID. These are reported as `orphaned_entries` (a count plus sequences) and **never fail `check`** (#3730 approval condition 6). `decision_index.run_id` references `runs`, so no backfill can ever index such an entry. Counting it as a gap would make `check` fail forever on a state the operator cannot repair.

`Store.GapsInWindow(GapFilter{Repo, FromSequence, ToSequence, Limit})` is the same query narrowed to one repository and an INCLUSIVE sequence window (0 leaves a side unbounded); `Gaps(limit)` is implemented as `GapsInWindow(GapFilter{Limit: limit})`, so `check` and the digest (`backend/internal/digest`, E75.6 / #3734) share one query path. A `Repo` filter matches through the run row, so a repo-scoped report carries no orphaned entries by construction. The read has no SQL `LIMIT`: `GapCount` must be exact, and the scanned set is only UNINDEXED decision-bearing entries (normally near zero). `ListFilter` gained the same inclusive `FromSequence`/`ToSequence` bounds; migration 0089's `decision_index_repo_sequence_idx` serves the windowed read, and a zero-valued filter reads exactly what it did before.

## Operator commands

```sh
fishhawkd decision-index backfill [--db <url>] [--rebuild] [--dry-run] [--page-size N]
fishhawkd decision-index check    [--db <url>] [--limit N]
```

`--db` falls back to `FISHHAWKD_DATABASE_URL`. `backfill` without `--rebuild` is a converging top-up: the upsert is keyed on `source_sequence`, so re-running it converges instead of erroring. `--rebuild` truncates first. `--dry-run` extracts and counts but writes nothing. The backfill pages `audit_entries` by keyset with a bounded LIMIT and never uses `audit.Repository.ListAll`, which has no LIMIT. It resolves each page's context with one batched join. A decision-bearing entry whose payload is not a JSON object fails the run loudly and names its sequence.

## Read affordances for the precedent query (E75.3 / #3731)

Two ADDITIVE reads `GET /v0/precedent` needs. Both are match-all when zero, so
every pre-#3731 caller (the backfill, `check`, the writer parity tests) is
byte-unchanged.

### `ListFilter.AccountID` + `ListFilter.AccountScoped` + `ListFilter.Newest`

- `AccountID` is a `*uuid.UUID`. **NON-NIL** matches a row whose `account_id`
  EQUALS it **OR IS NULL** — the same predicate as the
  `decision_index_tenant_isolation` RLS policy, so a tenanted caller sees its own
  rows plus the untenanted ones and never another account's. Admitting the NULL
  rows is deliberate parity, not a leak: a single-tenant deployment writes
  NULL-account rows and would otherwise see nothing (the #1829 window).
- `AccountScoped` decides what a **NIL** `AccountID` means, and the two readings
  are not interchangeable:
  - `false` (the zero value) — NIL matches **any** row. This is the ROW-SET
    predicate the backfill and the CLI depend on; they run as the deployment,
    not as a caller.
  - `true` — NIL matches **only untenanted** rows. This is the READ SCOPE a
    request-serving path must use, because an identity carrying no workspace
    account (a bearer token, the untenanted posture) is a legitimate caller and
    nil-matches-all would hand it every account's decisions and their query-time
    reason prose. Repository visibility cannot stand in for it: two accounts can
    share a repository, so a repo-only check does not separate tenants.
    `GateRef.AccountID` already applies exactly this stricter rule to a run read
    (below); `AccountScoped` is the same rule for the row set, which is what
    makes a read path isolated by ACCOUNT rather than by repository alone.
  The rendered arm is one predicate: `account_id IS NULL OR account_id = $5 OR
  (NOT $6 AND $5 IS NULL)`.
- `Newest` flips `ORDER BY source_sequence` to `DESC`, so a bounded `Limit`
  yields the NEWEST N rather than the oldest N: what a precedent candidate
  window needs. Consumers re-sort, so no wire order depends on the flag.

`TestList_AccountNarrowing` and
`TestList_AccountScopedNarrowsAnAccountLessCaller` both run as the admin role,
which BYPASSES RLS, so the SQL predicate is the only thing in the path — were
they run under RLS the policy would mask a deleted `WHERE` arm and the cases
would prove nothing. Both seed their tenanted and untenanted rows in the SAME
repository, so no other `WHERE` arm can stand in for the account one either.

### `Store.GateContext(ctx, GateRef)`

Derives `(repo, workflow id, doctrine version, stage kind, touched paths,
escalation keys)` for a run+stage pair, through the SAME joins and the SAME two
helpers the indexer used — `contextSQL`'s LATERAL plan join with
`TouchedPathsFromPlan`, and `LatestEscalationKeys` over `escalationSQL`'s
candidates. That reuse is the point: a divergent second derivation would make a
gate-reference query score differently from the very rows it is compared
against.

**Account scope is part of the reference, not a later check** (#3731 binding
condition 1). `GateRef.AccountID` narrows the resolve itself, with the predicate
`account_id IS NULL OR account_id = $n` — `server.enforceAccount`'s ownership
rule byte for byte, including that a NIL account (a caller carrying no workspace
account) matches ONLY untenanted runs, exactly as `requireRunAccount` refuses
such a caller on a tenanted run. This matches
`ListFilter` under `AccountScoped: true` and is STRICTER than `ListFilter`'s
default nil-matches-all, which is the backfill's row-set predicate rather than a
caller-serving read.

The stage predicate is an `EXISTS` in the `WHERE`, not the `LEFT JOIN`'s
condition, so a stage id naming a stage on a DIFFERENT run makes the whole
resolve MISS rather than yielding a partially-derived context with an empty stage
kind. A nonexistent run, a run in another account and a stage not on the run all
return the named `ErrRunMissing`, which the handler renders as one
indistinguishable 404.

## Rollback

The change is purely additive. Dropping the wrap in `newAuditRepository` disables live indexing and leaves backfill available. `fishhawkd migrate down` reverts 0088, pinned by `TestMigrateDown_DecisionIndexReversal`. Because the index holds no fact the chain lacks, dropping the table loses nothing.
