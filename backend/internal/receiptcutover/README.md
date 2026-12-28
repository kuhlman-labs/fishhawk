# Receipt cutover

[ADR-179](../../../docs/adr/179-receipt-cutover-administrative-command.md)
reserves one exception to ADR-006 for an explicit administrative command.
The release supplies the SQL for one owner transaction outside the numbered
migrations. **Only tests call the driver or implement its trust contracts.**
There is no registered command, production authority, database installer
routine, grant or automatic path from migration, startup, HTTP or MCP.
This package reads `postgres.Migrations()`. The migrator never imports
`receiptcutover`.

The [0139 guide](../postgres/docs/0139-receipt-cutover-observation.md#cutover-states)
describes the two possible states at one version, the write pause and
forward recovery. The observation marks the start of tracking. It grants
no permission to deploy, activate, attach receipts or clean up.

## Transaction contract

1. [Claim](attempt.go) the exact 0139 service text, reserved non-nil UUID,
   separate finite positive acquisition and total limits, stamped `Version`
   and `GitSHA`, and highest numeric embedded migration version. Require
   unambiguous up/down pairs and a tip above 139. Compare durations exactly
   before conversion to server milliseconds. Each limit must be exactly
   representable in nanoseconds and at least 1 ms. Reject leading or trailing
   Unicode whitespace and any C0, DEL or C1 control in the service name
   before consuming the claim. Before any dial the external
   authority must durably consume the authorization, designate the observer
   and grant this invocation alone the right to submit the unresolved attempt.
   Both authority and owner must attest complete unused history and exclusive
   administrative control. A consumed ID stays spent across abort and restart.
2. Start [both budgets](budget.go) before connecting. Use [one pgx session](session.go)
   with at most one physical dial across address and TLS fallback paths. The
   trusted migration URL pins one database and `search_path=public`. The
   owner session uses `pg_catalog, pg_temp`, qualified objects, replication
   role `origin` and `row_security=off`. Verify effective settings, login,
   database, handshake PID and unmasked backend start. The owner must match
   the actual peer and session to independent service evidence. Neither a
   label nor a connection string proves the service.
3. [Exclude migrations](locks.go) before BEGIN with the exclusive session
   advisory key from `database.GenerateAdvisoryLockId(parsedURL.Path, "public", "schema_migrations")`
   including the leading slash. Hold it through transaction end and discard
   the connection. See the [two migrator waits](../postgres/docs/0139-receipt-cutover-observation.md#waits-and-recovery).
   Begin at READ COMMITTED and lock each table with `ONLY` in this order.

   | Table | Mode |
   | --- | --- |
   | `public.schema_migrations` | SHARE |
   | `public.runs` | SHARE ROW EXCLUSIVE to drain and exclude run writers |
   | `public.operator_action_receipts` | SHARE ROW EXCLUSIVE |
   | `public.run_terminal_clocks` | ACCESS EXCLUSIVE |
   | `public.receipt_cutover_observation` | ACCESS EXCLUSIVE |

4. [Recheck](preflight.go) the same claim without consuming it again.
   Fresh statements after drain verify the release, histories, session,
   actual locks, complete visibility, exactly one clean journal row at the
   authorized release version, three empty heaps and the inert catalog.
   The owner and administrators must separately exclude privileged DDL,
   role changes and migrations using other lock identities throughout.
5. [Install](install.go) on that checked transaction. Drop the observation
   barrier, insert one TRUE singleton with service, migration version, ID,
   database `clock_timestamp()`, PID and backend start, then drop the clock
   barrier and attach [`track_terminal`](../postgres/docs/0138-run-terminal-clocks.md#tracking-after-cutover).
   Check the returned row and count, installed catalog and [final readback](installed.sql).
   Preserve the 0137 barrier, immutable guard, forced RLS, ACLs and journal.
   There is no backfill or rewrite of earlier data.

## Deadlines and outcomes

Count connect, queueing and drain from one start. Arm `lock_timeout`,
`statement_timeout`, `idle_session_timeout` and
`idle_in_transaction_session_timeout` at startup. Refresh from remaining
time, retaining tighter positive caps and rounding down to whole positive
milliseconds. Stop if none remain. Charge the longer wall or monotonic
interval at each sample. Uncertain or regressing samples and equality at
either applicable deadline fail.

The last required lock reply must land inside both original limits. Only
then may installation proceed on total time alone. Any later required lock
or upgrade needs fresh acquisition evidence against both original limits.
The server cutoff uses an early database sample plus at most the total
time remaining **after** its reply. The locked session reading, observation
and final database clock must each be finite, no earlier than the preceding
sample and strictly before that original cutoff.

The [driver](driver.go) checks the client budget again before sending COMMIT
at most once. The independent watchdog stays armed between calls and through
the reply, without grace. Keep the error phase, PID/start and acquisition
start, elapsed upper bound and completion flag when available.

| Result | Meaning for this invocation |
| --- | --- |
| `refused` | No submission. A denied repeat says nothing about the first attempt. |
| `aborted` | No commit is possible, for example after confirmed rollback or a definitive ROLLBACK tag on COMMIT. |
| `unknown` | The watchdog closes the transport on expiry. Without a definitive reply the server may still commit. A COMMIT error also leaves the outcome unknown. |
| `committed` | A positive COMMIT tag from pgx stands even if the watchdog closes the connection or the caller cancels before the driver returns. It proves no release time. |

Roll back on the original session while possible. Never reconnect or replay.
Only the deployment authority can [reconcile the attempt](../postgres/docs/0139-receipt-cutover-observation.md#cutover-failure-and-recovery).
The designated observer measures release independently. No result proves
timely installation.

## Later migrations

Test every later migration on inert and installed databases and after an
aborted attempt. Preserve the committed observation including its original
version, uninterrupted tracking, privileges and the receipt barrier. Check
later reversals on disposable clones only. Stop at the first refused down.

Review the complete 0137–0139 objects against the [migration SQL](../postgres/migrations/).
The embedded [relations](catalog/relations.json), [keys](catalog/keys.json)
and [tracking](catalog/tracking.json) references cover ownership, types,
columns, dependencies, protections, indexes, both FK ends, routines and
trigger definitions. Comparisons account for exactly the two removed
checks and their dependencies and the one new trigger. For `public.runs`
pin only relation identity, kind, persistence and owner, the names, types
and nullability of `id`, `state` and `repository_id`, the complete trigger
inventory including internal FK triggers, and tracker bindings. An unrelated
column is allowed. Check each generated RI name against its local trigger
OID. Compare RI rows by content in byte order, preserving duplicates.
Restores may change their relative name order. On `public.runs` every RI
trigger must still sort before `track_terminal` for changed-ID reopens.

A restore without grants leaves PUBLIC able to execute the private routines.
Cutover refuses until both migration REVOKEs are restored on
`public.fishhawk_track_run_terminal_clock()` and
`public.fishhawk_reject_cutover_observation_change()`.

A new FK **to** `public.runs` adds parent triggers. Update the tracking
reference, independent inventory, counts and order tests in the same
change. Review the other projections and both state expectations. After
re-recording, update affected row numbers in the drift tables in
[relations_test.go](relations_test.go), [keys_test.go](keys_test.go) and
[tracking_test.go](tracking_test.go) and in `firstMismatch` in
[refusal_test.go](refusal_test.go).

To refresh deliberately, use a disposable source copy and pristine pgtest
clones from the release migrations. From the repository root run

```sh
scripts/test single -count=1 -run '^TestRecordCutover' ./backend/internal/receiptcutover/ -args -record-cutover
```

The [recorder](relations_test.go) writes all three JSON files only on
explicit request. Never capture from the candidate database. The reviewer
compares the diff with the migration SQL and investigates every unexplained
change. Rebuild before testing because the old binary embeds the previous
files. Normal tests compare without rewriting. Require `TestCutoverRelations`,
`TestCutoverKeys` and `TestCutoverTracking` to reproduce the same references
on both profiles.

## Integrated verification

At the same integrated SHA run the following from the repository root
on **each** disposable PostgreSQL 16.16 route. Leave
`FISHHAWK_SKIP_INTEGRATION` unset. Use separate environments.

| Route in `TestPG16PrincipalProfile` | Fixture and expected `fishhawk` login |
| --- | --- |
| `bootstrap` | Development host, ordinary pgtest Docker bootstrap, no `FISHHAWK_TEST_PG_URL` or gate marker. Superuser with CREATEDB, CREATEROLE, REPLICATION, BYPASSRLS and all-stats access. |
| `gate` | Inside the runner gate with its supplied `FISHHAWK_TEST_PG_URL` over a Unix socket and `FISHHAWK_GATE_CONTAINER=1`. Non-superuser with CREATEDB, CREATEROLE and BYPASSRLS, without REPLICATION or all-stats access. |

`scripts/test single` supplies `-race`. Record the verbose principal line
including route, `server_version_num=160016` and actual flags. Treat a missing
service, wrong profile, `external` route or skipped case as a failed check.
Never include connection strings in evidence.

```sh
scripts/test single -count=1 -v -timeout 20m -run '^Test(PG16|Migrations_EmbeddedFiles|HistoricalClient|OperatorReceipt|RunTerminalClock|ReceiptCutover|ReceiptProgress|PlanDefect|MigrateUp_(PartialMigration|FailingMigration)|MigrateDown_(ReceiptExpiryProgress|OperatorActionReceipts|RunTerminalClocks|ReceiptCutoverObservation|PlanDefects)Reversal)' ./backend/internal/postgres/
scripts/test single -count=1 -v -timeout 20m -run '^TestServe_ReceiptCutoverInert$' ./backend/cmd/fishhawkd/
scripts/test single -count=1 -v -timeout 20m -covermode=atomic -cover ./backend/internal/receiptcutover/
scripts/ci-test-leg --plan backend-rest
```

Record date, SHA, profile, scale, embedded tip, fixture setup/body/teardown,
connect, uncontended lock, writer-ready and checked installation times.
When tuning competing waits, use the same day's unscaled controls on that
host and profile. Allow at least 3 s and five times the largest relevant
control before applying `timescale.D`. Allow several windows for the loose
bound and teardown. Keep 20 ms readiness polls unscaled.

Keep waiter/blocker PIDs, lock modes, keys or relation OIDs, acquisition and
release samples, result and independently observed data and journal state.
Distinguish real watchdog timeouts from `TestCutoverLostReply` withholding
the COMMIT reply and `TestCutoverLateCommit` simulating ineffective
cancellation at a test barrier outside the driver. For the latter,
timestamp **before** the confirming lock read to prove continuous ownership
through expiry and **after** the successful release check for an upper bound.
In `TestCutoverMigrationOrder` record which side waited. Infer the
migrator's open phase from golang-migrate v4.20.1 call order. The
advisory wait alone cannot distinguish the two acquisitions.
The deliberate overlap is capped at `min(timescale.D(5s), 8s)`.
The test's 12-second migrator settings and the later 15-second migration
timer stay fixed. Recheck the key and both waits on golang-migrate upgrades.

Measure the whole package and the incremental daemon test at CI scale.

```sh
FISHHAWK_TEST_TIME_SCALE=5 scripts/test single -count=1 -timeout 20m -covermode=atomic -cover ./backend/internal/receiptcutover/
FISHHAWK_TEST_TIME_SCALE=5 scripts/test single -count=1 -v -timeout 20m -run '^TestServe_ReceiptCutoverInert$' ./backend/cmd/fishhawkd/
```

Check both packages appear in `backend-rest` and report actual job headroom
against 30 minutes. The package target is four minutes within the 20-minute
timeout. These uncached Docker bootstrap measurements from 2026-12-28
include race detection and atomic coverage for the package.

| Revision | Scale | Whole package | Daemon case |
| --- | --- | --- | --- |
| `e5d031ef` | 1 | 192.793 s | 0.46 s |
| `225e5452` | 5 | 269.595 s | 0.38 s |

The scale-5 run exceeded the target by 29.595 s. Recheck at integration
and investigate excess cost without increasing timeouts or dropping
either profile.
