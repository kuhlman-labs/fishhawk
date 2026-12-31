# Receipt cutover

[ADR-179](../../../docs/adr/179-receipt-cutover-administrative-command.md)
reserves one exception to ADR-006 for an explicit administrative command.
The release supplies the SQL for one owner transaction outside the numbered
migrations. **Only tests call the driver and passive observer or implement
their trust contracts.**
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

## Independent release evidence

The private [observer](observer.go) implements the measurement in
[ADR-178 §3](../../../docs/adr/178-receipt-cutover-timeouts.md). It is dormant.
The tests copy the first accepted reservation, the verified owner identity,
the original pre-dial epoch and the terminal result. The observer checks
the attempt and trusted names independently. It has a separate verifier,
read-only connection and finite budget. Cancellation, a slow read or loss
of that connection cannot stop the owner or extend its deadlines.

**Login assumption.** Guard S18 in [receiptObsAccept](observer_session.go)
requires the observer's login to equal the migration owner's. Only the
authority's designation and the separate session distinguish the observer
in these tests. ADR-177, ADR-178 and ADR-179 leave its login unspecified.
Reconsider S18 and decide the login with the deployment authority **before
any production caller**. Missing peer or row visibility prevents proof.
Do not grant a right, change roles or substitute a service to obtain it.

Each catalog or observation read is a separate autocommit statement.
A shared transaction could keep the first activity snapshot even at READ
COMMITTED. While the owner holds exclusion, read only catalogs. Bracket
one complete lock inventory with two fresh activity reads by PID. Check
the database, login and finite backend start on every present row.
Count every owner lock, including waits, upgrades, unrelated objects and
the session migration key, even when activity is absent.

- **Held interval.** Bound completion of the first grant from above and
  timestamp before the confirming activity read for a lower bound. Both
  checks must find the same granted `ShareRowExclusiveLock` on
  `public.runs`, backend, relation OID, virtual transaction and top-level
  XID with its exclusive grant. This depends on one top-level transaction
  without savepoint rollback. Samples before acquisition do not start
  the interval. Once a grant is seen, loss or change ends continuity
  permanently but preserves the first grant's PID, start and XID.
- **Release upper bound.** After a terminal result require owner absence
  on both sides of an empty inventory. Exit during a check, a live owner
  or remaining locks mean pending. Only pending permits another check on
  the same connection and timeline. Read the unfiltered singleton from
  `ONLY public.receipt_cutover_observation`, matching the attempt and
  backend and the insert instant if supplied. A release requires a
  witnessed grant whose pinned XID equals the row's `xmin`. If the
  cutover ends before the first look, an otherwise fitting row is
  `unwitnessed` and supplies no release evidence. Recheck full clearance
  and timestamp after the final reply drains. Missing, mismatched or
  unavailable data also yields no release bound.

Both bounds use elapsed time from the same unmodified owner start. Charge
the larger of wall and monotonic deltas plus both endpoint errors for
each upper interval. For the lower bound subtract both errors from the
smaller delta and floor at zero. Include setup, idle gaps, reads and drains.
An uncovered interval or unreliable clock invalidates the chain. Compare
database instants only to database instants. Keep late measurements.
Only the authority can judge timeliness or reconcile the attempt.

| Fixture | Driver outcome | Readback after clearance | Release upper |
| --- | --- | --- | --- |
| Confirmed rollback | aborted | missing | withheld even if a row matches |
| Failed send or watchdog during INSERT | unknown | missing | absent |
| Lost reply, grant sampled before COMMIT | unknown | matched | measured |
| Acknowledged COMMIT, observer opened after exit | committed | unwitnessed | absent |
| Latched COMMIT, grant sampled twice | committed | matched | measured late |

A refusal produces no evidence about another invocation. No measurement
changes the outcome, retries the operation or authorizes admission.

## Later migrations

Test every later migration on inert and installed databases and after an
aborted attempt. Preserve the committed observation including its original
version, uninterrupted tracking, privileges and the receipt barrier. Check
later reversals on disposable clones only. Stop at the first refused down.

A migration that adds, renames or removes a policy on `public.runs` or
`public.operator_action_receipts`, or changes their owner or row security,
**must replace both [0143 occupancy functions](../postgres/docs/0143-receipt-key-occupancy.md#changes-to-either-source-table)
in the same change** and rerun the `TestReceiptKey` tests. Otherwise every
keyed write fails with 503 once [#6467](https://github.com/kuhlman-labs/fishhawk/issues/6467)
uses the checks. The three catalog references below do not cover those functions.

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
Cutover refuses until the 0138 and 0139 REVOKEs are restored on
`public.fishhawk_track_run_terminal_clock()` and
`public.fishhawk_reject_cutover_observation_change()`.
Also restore both 0143 REVOKEs and [verify them](../postgres/docs/0143-receipt-key-occupancy.md#after-a-restore)
separately. Cutover does not check them, so its success proves nothing
about the occupancy functions.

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

## Refusal fixture isolation

`TestCutoverRefusals` keeps input, proof and session cases on one seeded
clone. The three serial `database/isolation` startup refusals share a
pristine clone. Each changes only its own connection options and has a
fresh trial, owner, ledger and before/after snapshots.

Only `drift` uses the [three workers](refusal_parallel_test.go). Run the
serial cases through cleanup first. Each drift needs its own clone and
committed defect so the separate ADR-179 owner session sees what the
writer witnessed. Review SQL, witness, indirect reads and cleanup before
admitting or changing a case. Unknown cases stay serial.

`TestCutoverRefusalSchedule/inventory` checks dispatch completeness, name
multiplicities and the serial set. It scans pooled SQL for explicit role,
user, group, membership, ownership, default-privilege, GRANT and REVOKE
statements only. Dropping and recreating a routine can change its access
list without any such keyword, so review those cases manually. The
`/serial` test checks ordering and exclusion through cleanup, and `/bound`
checks the three-worker limit. The live counter must see every child
selected by `-run` and finish with zero active cases. A filter can select
no drifts.

| Cases | Writes and reads | Schedule |
| --- | --- | --- |
| `relations/{owner,runs-owner}` | Both use one cluster role `Cutover.owner-<uuid>` per generator call. Grant membership to CURRENT_USER, grant schema CREATE and change table owner. Witness with `pg_get_userbyid`. | Serial |
| `tracking/{repo,guard,setter,tracker}-routine/owner` and `tracking/{guard,tracker}-routine/named-execute` | All six use one `Tracking.owner-<uuid>`. Change membership and routine owner or grant named EXECUTE. Check owner or exploded ACL. For both role families `commitDrift` cleanup grants SET membership, runs REASSIGN OWNED and DROP OWNED, then DROP ROLE. | Serial |
| `relations/filtered-owner`, `database/visibility/{filtered,no-select}`, `TestCutoverPreflight/visibility/{filtered,no-select}` | `restrictedOwner` creates a fresh cluster login `cutover-<uuid>`, grants membership to CURRENT_USER, changes ownership and grants in the clone, checks RLS or SELECT, then reassigns, drops owned objects and drops the role. | Serial |
| `relations/{owner-loss,table-leak,column-leak,order,generated}` | Clone ACLs, including the private routine REVOKE when the last two replay 0139. | Serial |
| All four `tracking/*-routine/{lost-execute,public-execute}` pairs, `{guard,tracker}-routine/{result,language}` and `restore-without-grants` | Clone EXECUTE grants, revocations and rebuilds with explicit REVOKE. | Serial |
| All three `unrelated-runs-column` and both `ri-recreated` cases | Successful installation and publication in the clone. | Serial |
| Remaining reviewed `relations` (31), `keys` (142), `tracking` (114) | Table, column, inheritance, dependency, policy and rule defects, checks, primary and foreign keys, indexes, RI triggers, trigger bindings, uses and routine variants. DDL and direct catalog witnesses stay in the clone. | One pool |
| `TestCutover{Relations,Keys,Tracking}` inert and installed probes | Same generators, including transactional role and ACL changes behind savepoints and rollback. Each suite reads the current user's role flags. | Serial |
| `TestCutoverAtomic/protections/restricted`, `TestCutoverSnapshot/privilege`, `TestObserverSession/profile` | Create and drop an `observer-<uuid>` login and check denied access, revoke clone TRUNCATE, or read role flags and `pg_has_role` for all-stats access. | Serial |

All three pooled families share these isolation checks.

- `newFixture` calls `pgtest.NewURL`. Bootstrap serializes migration of
  the shared digest-named template under an advisory lock. Each clone
  creates and drops its own `fh_<uuid>` database. Writer, reader, driver
  owner and fresh snapshot sessions are private. Each trial locks its own
  temporary ledger. Count the case until after session and clone cleanup.
- The driver derives the migration advisory key from the clone URL path.
  `sessionQuery` reads its own PID and settings. `testOwner.VerifyService`
  matches activity by PID, start, database and login. `requireSessionExit`
  polls that PID. `lockedHeapsQuery` and `requireLocks` filter locks by
  PID and current database.
- Preflight checks table privileges and active RLS on clone heaps.
  Relations, keys and tracking resolve only `current_user` in `pg_roles`.
  Objects, ACLs, dependencies and sequence visibility in projections and
  snapshots belong to the connected database. No pooled case changes
  roles or membership.

All other suites stay outside this pool, including `waitForLock` and
observer PID probes, timed waits, migration latches, `TestCutoverOneConnection`
environment changes and the `TestCutoverBoundary` directory change.

## Test clocks

Ordinary trials keep real waits but derive wall time from monotonic elapsed
time. Each owner budget takes its own first sample. For every sample use
`wall = first.wall + (instant - first.instant)`, preserving the instant
and certainty. The observer has its own reader anchored at the owner's
original pre-dial instant and its `Round(0)` wall time. At handoff, send
the binding and first projected sample by value. Even after a delayed open,
the observer uses that sample at sequence 1 and continues from the original
epoch. It shares no reader, recorder, budget or watchdog with the owner.
Endpoint error, gap checks and PostgreSQL timestamps remain independent.

These are the only tests that compare successive raw host wall readings.

| Test | Evidence |
| --- | --- |
| `TestCutoverBudget/host_clock` | Production reader through acquisition sampling |
| `TestCutoverHostInstall` | One claim through COMMIT, session exit and durable publication |
| `TestCutoverHostExpiry/acquisition` | Idle watchdog cancels at the acquisition limit |
| `TestCutoverHostExpiry/total` | Idle watchdog cancels at the earlier total limit |
| `TestObserverTime/real-gap` | Loss of coverage across a real pause |

The two expiry probes cover only the budget and its watchdog. Expiries
that close a connection use derived wall time. Only these two idle probes
may repeat, only for the bare `errClock` sentinel, at most twice (three
attempts total). Before each repeat log the failed attempt number, cause,
previous and current wall times, monotonic offsets, certainty and deltas.
Start fresh and retain the last failure and diagnostic on exhaustion.

The other three probes run once. The driver prefixes failures with the
phase and may join a rollback failure. Matching wrapped errors or message
text to replay an install could hide that evidence. For any of these
single-shot tests, a failure showing two certain readings with a negative
wall delta and a nonnegative monotonic delta is the rare host step from
[#6713](https://github.com/kuhlman-labs/fishhawk/issues/6713), not a
cutover regression. Compare the previous and current values in the
diagnostic. An error message alone does not establish a step. Preserve the
whole failure, including any rollback error.

`TestCutoverBudget/missing_initial_monotonic` runs in `synctest`.
`TestCutoverLastLock` freezes one reading before explicit advances.
Single origin samples, scripted owner and observer refusals (including
`TestObserverReadback/committed/setup-pause`) and database clock checks
do not compare successive host wall readings. `TestCutoverDefaultClock`
and `TestObserverDefaultClock` check the projection and replay raw scripted
samples to verify refusal. `TestCutoverClockInventory` checks the source
of these clocks. Review the actual clock path before changing its table.
The rules in [ADR-178 §§2–4](../../../docs/adr/178-receipt-cutover-timeouts.md)
and [ADR-179 §5](../../../docs/adr/179-receipt-cutover-administrative-command.md)
are unchanged.

## Timeout isolation

`TestCutoverTimeouts` overlaps at most four blocking subtests through
cleanup and joins them all. Only selected children create fixtures. Each
owns a clone, sessions, temporary ledger, clone-derived migration key and
its own writer, blockers and observer as needed. Witnesses use the clone
and backend PID, with backend start for identity checks. No child changes
roles, membership, environment, working directory or package state.
Late COMMIT, stalled clients and migrations run separately.

Use the old name on a base older than this change.

| Old filter | Current filter |
| --- | --- |
| `TestCutoverAcquisitionTimeout/deadline` | `TestCutoverTimeouts/acquisition/deadline` |
| `TestCutoverAcquisitionTimeout/tighter-lock-timeout` | `TestCutoverTimeouts/acquisition/tighter-lock-timeout` |
| `TestCutoverTotalTimeout` | `TestCutoverTimeouts/total` |
| `TestCutoverPastAcquisition` | `TestCutoverTimeouts/past-acquisition` |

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
Never include connection strings in evidence. Require passing postgres,
daemon and cutover tests including the catalog, installer, boundary,
outcome, occupancy and observer cases, with no incomplete fixtures. Check the live
peer PID and start in `TestObserverSession/profile`, the top XID in
`TestObserverLocks` and the row in `TestObserverReadback`. Hidden values
fail the profile even without superuser or `pg_read_all_stats`.

```sh
git rev-parse HEAD
export FISHHAWK_TEST_TIME_SCALE=1
scripts/test single -count=1 -v -timeout 20m -run '^Test(PG16|Migrations_EmbeddedFiles|HistoricalClient|OperatorReceipt|RunTerminalClock|ReceiptCutover|ReceiptKey|ReceiptProgress|PlanDefect|MigrateUp_(PartialMigration|FailingMigration)|MigrateDown_(ReceiptExpiryProgress|OperatorActionReceipts|RunTerminalClocks|ReceiptCutoverObservation|ReceiptKeyOccupancy|PlanDefects)Reversal)' ./backend/internal/postgres/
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

At CI scale run the package command on the base and candidate in sequence
on the same host. For the observer cost comparison use the pre-observer
base (`71db0057`).
Keep the profile, toolchain, embedded tip, warm cache and load comparable.
Record both times, coverage and delta as observations. Run the daemon and
verbose evidence checks on the integrated tree.

```sh
FISHHAWK_TEST_TIME_SCALE=5 scripts/test single -count=1 -timeout 20m -covermode=atomic -cover ./backend/internal/receiptcutover/
FISHHAWK_TEST_TIME_SCALE=5 scripts/test single -count=1 -v -timeout 20m -run '^TestServe_ReceiptCutoverInert$' ./backend/cmd/fishhawkd/
FISHHAWK_TEST_TIME_SCALE=5 scripts/test single -count=1 -v -timeout 20m -run '^Test(ObserverSession|ObserverTime|CutoverAtomic|CutoverLateCommit|CutoverReceiptKeyOccupancy)$|^TestCutoverTimeouts$/^total$' ./backend/internal/receiptcutover/
FISHHAWK_TEST_TIME_SCALE=5 scripts/test single -count=1 -v -timeout 20m -run '^Test(PG16PrincipalProfile|ReceiptKey.*|MigrateDown_ReceiptKeyOccupancyReversal)$' ./backend/internal/postgres/
```

`TestCutoverReceiptKeyOccupancy` covers the real 0143 pair on inert, aborted
and installed databases. Its attempts run at the predecessor version, so
the preserved observation is older than the journal. Empty up and down
files prove that a clean journal alone is not accepted.

At scales 1 and 5 the tests assume 1 ms per endpoint and a maximum
charged gap of 4 and 20 s respectively. The observer has 12 or 60 s
independently. These are test assumptions only. Check the first and largest
gaps and the actual fuse times. The atomic sample can race
COMMIT. Check for a release before total if it witnessed the grant,
or `unwitnessed` with no release otherwise.
For the latch require first upper < total (3 or 15 s) ≤ confirming lower
≤ release upper, pending while the migration key survives, then a matching
row and XID. Log the interval count and accumulated positive monotonic
minus wall differences through the confirming stamp. Confirm by twice
the original total, join COMMIT by three times and finish by four times.
The stalled INSERT in `TestCutoverTimeouts/total` must return unknown
without publication.

Check both packages appear in `backend-rest` and report actual job headroom
against 30 minutes. The package target is four minutes within the 20-minute
timeout. These uncached package measurements include race detection and
atomic coverage.

| Date and profile | Revision or base → candidate | Embedded tip | Scale | Whole package | Coverage | Delta | Daemon case |
| --- | --- | --- | --- | --- | --- | --- | --- |
| 2026-12-28 Docker bootstrap | `e5d031ef` | — | 1 | 192.793 s | — | — | 0.46 s |
| 2026-12-28 Docker bootstrap | `225e5452` | — | 5 | 269.595 s | — | — | 0.38 s |
| 2026-12-30 bootstrap, one observation on a host with Docker | `eb298927` → same base + Go digest `d5f98aafc89d` | 143 | 5 | 315.627 → 263.524 s | 99.8% → 99.8% | −52.103 s | Unmeasured on both |
| 2026-12-31 Docker bootstrap, one observation | `4e4f0d2e617a` → same base + Go digest `ecbf45b75482` | 144 | 5 | Carried over from before this build, 239.346 and 245.309 s (neither measured alongside candidate) → 303.595 s | 99.8% both → 99.8% | +64.249 s vs first, +58.286 s vs nearest | Unmeasured |

The December 31 runs used PostgreSQL 16.16, Go 1.27.4 and
`GOFLAGS=-trimpath` on the same host with varying load. The candidate
exceeded 240 s by **63.595 s**. The goal stays open on #6578. One
observation cannot establish a stable margin.

In the December 30 pair, separate scale-5 JSON runs measured
`TestCutoverRefusals/drift` at **97.21 → 34.16 s** (−63.05 s) and
`TestCutoverRefusals` at 124.37 → 59.78 s. All 529 passing leaf names
and multiplicities matched. The candidate peaked at three live drift
cases. Both trees used PostgreSQL 16.16, Go 1.27.4 and `GOFLAGS=-trimpath`
on the same host with Docker. Load varied, with a higher initial load on
the candidate. The package still exceeded 240 s by **23.524 s**. Reversal
tests were unchanged ([#6656](https://github.com/kuhlman-labs/fishhawk/issues/6656)).

The December 28 scale-5 run exceeded the target by 29.595 s. The same day's
269.595 s versus 352.609 s difference is unexplained. Even unchanged
`71db0057` took both 352.609 s and 265.774 s. Track the four-minute
target in [#6578](https://github.com/kuhlman-labs/fishhawk/issues/6578)
without raising timeouts or dropping a profile.

### Observer test cost

At scale 5 use verbose top-level test times with race and atomic coverage.
Sum all new `TestObserver*` times and positive growth of each extended
test over the base. Count each test once. For the total trial count only
`TestCutoverTimeouts/total`, excluding its parent. Otherwise exclude nested
rows. Include the startup rejection witness in `TestCutoverOutcome`. The limit is
**+6.00 s**. Keep whole-package observations separate. Reuse existing
writer waits and add only 100 ms (500 ms at scale 5) past the latch
deadline to cover clock error. Three short trials exercise independence
under a blocked reply, cancellation and a read error.

```sh
FISHHAWK_TEST_TIME_SCALE=5 scripts/test single -count=1 -v -timeout 20m -covermode=atomic -cover -run '^Test(Observer.*|Cutover(Atomic|Abort|LostReply|LateCommit|Boundary|Outcome))$|^TestCutoverTimeouts$/^total$' ./backend/internal/receiptcutover/
```

| Date and profile | Base → candidate | New tests | Extended test growth | Added |
| --- | --- | ---: | ---: | ---: |
| 2026-12-28 Docker bootstrap, tip 141 | `71db0057` → `4f5cc561` + slice 3 (Go digest `6944e8774b9b`) | 1.85 s | 2.55 s | **+4.40 s** |
| 2026-12-29 Docker bootstrap, tip 141 | `71db0057` → review fix (Go digest `55889d332e99`) | 2.03 s | 2.00 s | **+4.03 s** |

The digest is the SHA-256 prefix of the concatenated package Go files
in filename order. Both runs used the same host and `GOFLAGS=-trimpath`.
