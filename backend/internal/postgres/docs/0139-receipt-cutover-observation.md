# 0139 dormant receipt cutover observation

[0139 up](../migrations/0139_receipt_cutover_observation.up.sql) creates
an empty, write-blocked observation table. Its comment about a “later
authorized migration” predates [ADR-179](../../../../docs/adr/179-receipt-cutover-administrative-command.md).
Numbered migrations leave a fresh database inert. Existing run clients
can keep writing. No deployment Job or server startup performs a cutover.

The checks through [disposable reversal](#disposable-reversal-only) describe
the **numbered boundary**. At a later version the same clean journal can
accompany two different schemas. See [cutover states](#cutover-states)
before interpreting evidence or planning recovery.

## Before crossing 0139

Rehearse with the release image, connection options, memberships and
defaults on a disposable copy. For a fresh install or longer upgrade
check [0136 progress](../README.md#before-crossing-0136),
[0137 receipts](../README.md#before-crossing-0137) and
[0138 clocks](0138-run-terminal-clocks.md#before-crossing-0138) in order.
Each numbered file commits independently. Check names and defaults before
starting and verify each intermediate boundary in rehearsal.

Use the effective migration creator on the intended service and database.
Repeat the 0138 identity, membership, schema and default ACL queries.
Require a trusted path resolving the journal in `public`, READ COMMITTED,
USAGE and CREATE in `public` and PL/pgSQL USAGE. Identify who can inherit
or assume ownership and all privileged logins. Keep application, reader and
maintenance roles separate from the controlled owner.

```sql
SELECT current_database(), session_user, current_user, current_schema(),
       current_setting('search_path'), current_setting('transaction_isolation'),
       to_regclass('schema_migrations') = to_regclass('public.schema_migrations') AS public_journal;
SELECT version, dirty, xmin FROM public.schema_migrations;
SELECT relowner::regrole, has_table_privilege(oid,'SELECT') AS can_read,
       has_table_privilege(oid,'TRUNCATE') AS can_clear,
       has_table_privilege(oid,'INSERT') AS can_insert
FROM pg_class WHERE oid='public.schema_migrations'::regclass;
SELECT name, to_regclass(name) AS relation, to_regtype(name) AS type
FROM (VALUES ('public.receipt_cutover_observation'),
             ('public._receipt_cutover_observation'),
             ('public.receipt_cutover_observation_pkey')) n(name);
SELECT to_regprocedure('public.fishhawk_reject_cutover_observation_change()') AS guard;
```

Require exactly one clean 138 row and all three journal privileges, even
if the journal owner differs. Stop on any name collision, including a type
that would cause array renaming. Check global defaults for this creator
(built-ins if absent) plus schema additions. Require full ordinary owner
table rights, no other grants and no column grants. Up revokes PUBLIC
EXECUTE in the same transaction. Only owner EXECUTE may remain before
trigger creation. Named grants or lost owner rights can fail up after dirty
marking. Never broaden privileges to pass these checks.

Record the [verified 0138 state](0138-run-terminal-clocks.md#verify-0138)
including catalog definitions, OIDs, dependencies, grants, defaults,
sequences, rows and `xmin`. Include bound, keyed and terminal runs, stages,
tokens, audit history and the TRUE/NULL seed. Require unchanged receipt
and clock barriers, zero receipts and clocks and no tracker use anywhere.

## Verify 0139

Use fresh sessions after each step, including failures. Repeat identity,
journal and name checks before querying objects by OID. Expect clean 139
after up. Compare the actual catalog to the release SQL and a verified
reference, including the earlier state apart from known writer commits
and the journal transition. No FK or internal trigger is added.

```sql
SELECT c.oid, c.relowner::regrole, c.relkind, c.relpersistence, am.amname,
       c.relispartition, c.reloftype, c.relrowsecurity, c.relforcerowsecurity,
       row_security_active(c.oid), coalesce(c.relacl,acldefault('r',c.relowner)) AS rights,
       r.oid, r.typname, r.typowner::regrole, a.oid, a.typname, a.typowner::regrole,
       EXISTS (SELECT FROM pg_policy WHERE polrelid=c.oid) AS policies,
       EXISTS (SELECT FROM pg_inherits WHERE c.oid IN (inhrelid,inhparent)) AS inheritance
FROM pg_class c JOIN pg_am am ON am.oid=c.relam
JOIN pg_type r ON r.oid=c.reltype JOIN pg_type a ON a.oid=r.typarray
WHERE c.oid='public.receipt_cutover_observation'::regclass;
SELECT attnum, attname, format_type(atttypid,atttypmod), attnotnull, attisdropped,
       attislocal, attinhcount, atthasdef, atthasmissing, attidentity, attgenerated,
       attcollation, attndims, attacl
FROM pg_attribute WHERE attrelid='public.receipt_cutover_observation'::regclass
  AND attnum>0 ORDER BY attnum;
SELECT oid, conname, conkey, convalidated, conislocal, condeferrable, pg_get_constraintdef(oid)
FROM pg_constraint WHERE 'public.receipt_cutover_observation'::regclass IN (conrelid,confrelid);
SELECT indexrelid, indisprimary, indisvalid, indisready, indislive, indimmediate,
       pg_get_indexdef(indexrelid)
FROM pg_index WHERE indrelid='public.receipt_cutover_observation'::regclass;
SELECT oid, proowner::regrole, coalesce(proacl,acldefault('f',proowner)) AS rights,
       proconfig, pg_get_functiondef(oid)
FROM pg_proc WHERE oid='public.fishhawk_reject_cutover_observation_change()'::regprocedure;
SELECT oid, tgrelid::regclass, tgfoid::regprocedure, tgtype, tgenabled, tgisinternal,
       tgconstraint, pg_get_triggerdef(oid)
FROM pg_trigger WHERE tgrelid IN ('public.runs'::regclass,'public.receipt_cutover_observation'::regclass)
   OR tgfoid IN ('public.fishhawk_track_run_terminal_clock()'::regprocedure,
                 'public.fishhawk_reject_cutover_observation_change()'::regprocedure);
SELECT refclassid::regclass, refobjid, refobjsubid, deptype, classid::regclass,
       objid, objsubid, pg_describe_object(classid,objid,objsubid)
FROM pg_depend
WHERE (refclassid='pg_class'::regclass AND refobjid='public.receipt_cutover_observation'::regclass)
   OR (refclassid='pg_proc'::regclass AND refobjid='public.fishhawk_reject_cutover_observation_change()'::regprocedure);
```

Require a permanent standalone heap, matching public row and underscore
array types and one controlled owner. Check ENABLE and FORCE RLS, zero
policies and the private ACLs above. Match all seven local columns below
in order, required without defaults, identity or generation. Match the
exact validated local `receipt_cutover_observation_` checks by suffix and
expression, including `inert` (`CHECK (false)`). Only the immediate primary
btree `receipt_cutover_observation_pkey` on `singleton` is expected.

| Column | Type | Check suffix and requirement |
| --- | --- | --- |
| `singleton` | boolean | `singleton` requires TRUE |
| `database_service` | text | `service` requires nonempty text already trimmed using the explicit 0137 whitespace set, without ASCII controls under C collation |
| `migration_version` | bigint | `version` requires > 139. Record the exact clean, authorized release migration version at cutover. Later migrations leave it unchanged. |
| `observation_id` | uuid | `id` excludes the nil UUID |
| `observed_at` | timestamptz | `instant` requires a finite observation |
| `backend_pid` | integer | `pid` requires a positive PID |
| `backend_start` | timestamptz | `start` requires a finite session start |

- Compare the exact zero-argument guard definition, including its body.
  Expect a VOLATILE, non-strict, parallel-unsafe PL/pgSQL SECURITY INVOKER
  trigger function with only `search_path = pg_catalog, pg_temp`. It always
  raises `receipt_cutover_observation is immutable`. Its sole binding is
  `receipt_cutover_observation_immutable`, ALWAYS BEFORE UPDATE OR DELETE
  OR TRUNCATE FOR EACH STATEMENT on the observation heap, without arguments
  or filters. Even a same-value update fails. TRUNCATE needs this protection
  independently of RLS.
- Preserve every internal FK trigger and both ordinary enabled BEFORE UPDATE
  row triggers on `runs`, `runs_set_updated_at` calling `fishhawk_set_updated_at()`
  and `zz_repo_bind_time` on `repository_id` calling `fishhawk_keep_repo_bind_time()`.
  Match the 0138 definitions exactly. The tracker must resolve and have
  zero references in `pg_trigger`, including disabled triggers in other schemas.

Verify the following with an already authorized observer with SELECT and
complete visibility. FORCE applies even to a non-bypassing owner.
`row_security = off` makes filtered reads fail. BYPASSRLS alone grants no
object rights. Stop on incomplete visibility. Require the same single
TRUE/NULL seed and `xmin`, then three empty results.

```sql
BEGIN READ ONLY;
SET LOCAL row_security = off;
SELECT singleton, cursor_id, xmin FROM public.receipt_expiry_progress;
SELECT xmin, * FROM public.operator_action_receipts;
SELECT xmin, * FROM public.run_terminal_clocks;
SELECT xmin, * FROM public.receipt_cutover_observation;
ROLLBACK;
```

## Waits and recovery

Both files set a local `pg_catalog, pg_temp` path and cap **each lock wait**
at 2,000 ms, preserving a tighter positive limit. Up can wait on the
transaction creating a same-name object. Down locks ONLY `public.runs` in
SHARE UPDATE EXCLUSIVE mode to serialize trigger DDL, then ONLY the
observation heap in ACCESS EXCLUSIVE mode before inspection. A reader can
block the second lock. Both are held to transaction end. READ COMMITTED
allows fresh checks after waiting. A newly committed attachment or index
can veto down. There is no FK parent removal wait.

The first lock conflicts with itself and stronger modes, so `VACUUM`,
`ANALYZE`, `CREATE INDEX CONCURRENTLY`, and trigger or other DDL on
`public.runs` can block it. Ordinary reads and row writes do not conflict.
A normal autovacuum worker usually gives way to the waiter after
`deadlock_timeout`, but an anti-wraparound worker does not.

Lock timeout gives 55P03. A shorter inherited statement timeout can win
(57014). Local settings unwind on success and abort. These limits do not
bound driver startup, advisory locking, journal writes, commit, physical
release or total time. They cannot establish timely cutover.

In golang-migrate v4.20.1 the migrator takes the same session advisory
key twice at different stages. During pgx5 Open, `ensureVersionTable`
calls `pg_advisory_lock` without a timer of its own. If the cutover holds
the key, this first wait is bounded only by the migration connection's
settings and can be indefinite. Only the later `Migrate.lock` call has
the fixed 15-second limit. Neither wait uses the cutover owner's budgets.
Avoid scheduling migrations during the run-write pause.

Stop promotion. Preserve release, direction, first SQLSTATE, message,
detail, context and Job logs. Prove the backend has exited. Check durable
journal and physical objects independently on fresh connections. The
driver commits the dirty destination, executes the file as one implicit
transaction, then commits the clean marker separately.

| Event | Journal | Durable prefix to verify |
| --- | --- | --- |
| No attempt reached the database | Unchanged | Confirm the original prefix and no outstanding work |
| Up body rolled back, including relation/index collision 42P07, type 42710, function 42723, array or ACL refusal P0001, timeout or late error | Dirty 139 | 138 with any decoy and defaults intact |
| Down body rolled back, including missing table 42P01, rights or visibility 42501, drift or evidence P0001, dependency 2BP01, timeout or error after DROP | Dirty 138 | 139 as found, including defects, dependents and any evidence |
| Clean marker failed after up committed | Dirty 139 | 139 with all protected objects |
| Clean marker failed after down committed | Dirty 138 | 138 with all 0139 additions gone |
| Lost reply, disconnect or uncertain phase | Unknown | Establish completion and both durable outcomes |

Both directions refuse a dirty journal. Dirty 138 can also mean a failed
[0138 up](0138-run-terminal-clocks.md#waits-and-recovery). Retry text
cannot identify the applied prefix. Never force blindly, replay the file,
relax protection, cascade or replace evidence. Discard failed disposable
fixtures. Before rollout revert the integrated change as a unit if needed.
Keep production dormant with compatible clients and use reviewed forward
repair under [ADR-006](../../../../docs/adr/006-db-migration-tool.md).
Preserve any observation or tracking for deployment authority reconciliation.

## Disposable reversal only

On an installed clone, reversing later pairs to clean 139 preserves
tracking. The 0139 down then refuses the attached tracker with P0001
and leaves dirty 138. Stop there and discard the clone. The
[0138 refusal tests](0138-run-terminal-clocks.md#disposable-reversal-only)
use separate fixtures. The steps below apply to the inert boundary only.

1. Exclude users and concurrent administration, including routine changes
   and unrelated trigger DDL. Verify clean 139 and the entire inert catalog
   above. Require the controlled owner with existing rights to take both
   locks, own the guard and heap and read without filtering. On a disposable
   rehearsal confirm actual lock access, including SHARE UPDATE EXCLUSIVE
   on `runs`. Check dependencies by catalog class, OID, subobject and kind.
   Only the verified row type, TOAST, constraints and guard account for
   automatic or internal edges on the heap and its columns. RESTRICT alone
   could silently remove an extra index or owned sequence.
2. Run one serialized `fishhawkd migrate down`. [0139 down](../migrations/0139_receipt_cutover_observation.down.sql)
   requires exactly one dirty 138 marker. Direct execution on clean 139
   refuses with P0001. The marker cannot authenticate the caller. Down checks
   unfiltered emptiness before the barrier and drops the checked trigger,
   guard function and heap in that order with RESTRICT. A dependent view or
   other guard use aborts the transaction and restores earlier drops.
3. Verify clean 138, absence of the additions, both earlier barriers, all
   prior data and `xmin`. Reapply with the same 0139 release's
   `fishhawkd migrate up` and [verify 0139](#verify-0139) again. For longer
   disposable rollback continue with [0138](0138-run-terminal-clocks.md#disposable-reversal-only)
   then 0137 and 0136.

## Cutover states

ADR-179 makes one exception to ADR-006. The “one atomic migration” of
[ADR-177 §2](../../../../docs/adr/177-receipt-retention-clock-and-database-privileges.md)
becomes **one owner transaction** run by an explicit `fishhawkd`
administrative command using release SQL outside the numbered files.
An ordinary up file has no attempt inputs. Its separate dirty and clean
markers cannot enforce single use and can leave an aborted attempt
blocking subsequent migrations.
The [driver](../../receiptcutover/README.md) has only test callers and test
authorities. There is no registered command, callable installer routine,
cutover migration or journal update. This grants no deployment authority.

| State at the same migration version above 139 | Expected evidence |
| --- | --- |
| Inert, including after a proven abort from this state | All three false checks intact, all three heaps empty, tracker unattached |
| Committed | Only the 0139 and 0138 false checks removed, one immutable observation, exact [tracking trigger](0138-run-terminal-clocks.md#tracking-after-cutover) attached. Clocks start on subsequent terminal transitions. |

In both states retain the ALWAYS guard, owner-only rights, FORCE RLS and
the 0137 receipt barrier. No old run, key, receipt, audit entry or progress
row is rewritten. Later migrations must work and be tested in both states,
preserving the observation and uninterrupted tracking. A mixed state,
filtered read or missing external history requires investigation. Even a
pristine snapshot cannot prove that a previous attempt never committed.

### Write pause and evidence

Schedule a quiet window and announce that run writes can queue through
drain, checks, installation and transaction end. Decline cutover if a hard
physical release deadline is required. An irreversible commit or slow
rollback can hold writers beyond the authorized pause.

Before any submission the authority must durably consume the exact
single-use authorization outside PostgreSQL, reserve the ID as unresolved
and name the observer and sole submitter. Bind the service, observation
UUID, both finite positive limits, release version and Git SHA, and exact
migration version. Require independent owner proof of the connected service
and complete histories from both parties excluding activation, bindings,
prior observation and unresolved predecessors. Fence competing privileged
changes. After writer drain recheck all evidence, the clean release journal,
unfiltered emptiness and the intact catalog with fresh READ COMMITTED
statements under migration exclusion.

Under [ADR-178 §§2–3](../../../../docs/adr/178-receipt-cutover-timeouts.md)
measure both limits from one start before submission. The owner records
the last required lock reply, including any later acquisition, strictly
inside both limits. Installation may then pass the acquisition deadline.
There is no extra time for COMMIT. The designated observer must independently
bound **physical release of every writer-blocking lock** strictly before
the total deadline. Match the attempt and PID/start. End the measurement
after a successful independent check returns and any probe locks are
released. Include pauses, gaps and uncertainty. Equality fails. Neither
final SQL, a visible commit nor writer latency establishes timely release.

### Passive release check

Only tests call the dormant [observer](../../receiptcutover/README.md#independent-release-evidence).
It has its own read-only session, verifier and deadline. **Guard S18** in
[receiptObsAccept](../../receiptcutover/observer_session.go) requires its
login to equal the migration owner's. This is an open test assumption.
Only the authority's designation and a separate session distinguish the
observer. ADR-177, ADR-178 and ADR-179 leave the login unspecified.
Reconsider S18 and settle the login with the deployment authority before
any production caller. Refuse evidence on insufficient visibility. Do not
add privileges, switch roles or use another service.

During exclusion use catalogs only. Each read runs in its own autocommit
statement, including both PID-only activity reads around one complete
lock inventory. A shared transaction can cache activity. Require the same
owner, database, `public.runs` OID, granted SHARE ROW EXCLUSIVE mode,
virtual transaction, top-level XID and transaction grant across samples.
This relies on one transaction without savepoint rollback. Ignore empty
samples before acquisition. The first grant pins the PID, backend start
and XID even if a later loss or change ends continuity. The first upper
includes its reply. The confirming lower precedes the activity read.

After a terminal result require owner exit and zero locks for that PID,
including the session migration key. A live owner, exit between reads
or a remaining lock means pending. Only then may the observer repeat a
check on the same session. After clearance match the sole unfiltered
committed row, including the inserted instant if supplied. Release requires
a witnessed grant and a row `xmin` equal to its pinned XID. If the cutover
ends before the observer's first look, an otherwise fitting row is
`unwitnessed` and supplies no release evidence.
Repeat full clearance before ending the release upper bound. Include all
setup, wait and read intervals from the original pre-dial start. Charge
the larger wall or monotonic delta plus both errors for each upper step.
Use the smaller delta less both errors, floored at zero, for each lower
step. An uncovered gap invalidates timing. Keep database and client clocks
separate. Only the deployment authority decides whether the bounds suffice.

| Event | Result and readback in the fixture | Release bound |
| --- | --- | --- |
| Refusal | refused, no read | none |
| Confirmed rollback | aborted, missing | withheld even for a match |
| Failed send or stalled INSERT at total expiry | unknown, missing | none |
| Lost reply, grant sampled before COMMIT | unknown, matched | measured |
| Acknowledged COMMIT, observer opened after exit | committed, unwitnessed | none |
| Latched COMMIT, grant sampled twice | committed, matched | measured late |

Missing, mismatched or unavailable data never supplies a release bound.
An observer cannot change the driver result or authorize another submission.

### Cutover failure and recovery

Stop on failure or uncertainty. Cancel outstanding work and roll back on
the original session while possible. Preserve the claim, phase, error,
release, backend identity, timing and lock evidence. Do not reconnect,
resubmit COMMIT, force the journal or attempt a production down. Check
durable state independently. Only the deployment authority can reconcile
against complete external history under ADR-178 §4, including after
restart, outage, restore or promotion.

| Evidence | Required response |
| --- | --- |
| Refusal before submission | Do not infer the outcome of any earlier attempt or reuse a consumed authorization. |
| Proven terminal abort | Require independent proof that the attempt never committed and cannot commit. Only then could a new ID and fresh authorization meet the original prerequisites. |
| Unknown, including loss of the COMMIT reply | Keep the attempt unresolved. Block repeat installation, activation, receipt attachment and cleanup. A missing row, even after restore, cannot prove abort. |
| Committed, even late | Never repeat or replace. Preserve the observation and continuous tracking. Use reviewed forward repair under ADR-006. |

Only the authority can confirm timely installation, matching the committed
service, migration version, ID, `observed_at`, PID/start and tracking to
the external build record and both original bounds. Missing proof or an
overrun blocks activation, attachment and cleanup. A delayed reply requires
independent evidence of both bounds. A known overrun cannot be waived or
remeasured. Using a late observation or relaxing either limit requires
another ADR. Timely installation alone grants no admission or activation.

[#6466](https://github.com/kuhlman-labs/fishhawk/issues/6466) retains
external authorization, release evidence and admission. Keep the
[ADR-164 D1 and ADR-175 requirements](../README.md#before-lifting-the-barrier)
for authorization before lookup, decision mapping, atomic audit, scoped
access and serialization across intersecting keys. Require separate
[ADR-176 activation](../../../../docs/adr/176-recovery-receipt-writer-compatibility.md),
independent first-deployment evidence, a frozen writer inventory, fencing
and drain, transaction barriers and external compatibility floor readback
matching the committed generation before clearing the pending marker.
Recheck admission and continuity after rollback or restore.

Attach only after activation with uninterrupted tracking proven in the
transaction. For a previously terminal target without a later transition,
materialize the observation at first attachment under lock. Never reconstruct
a missing bound clock. Retain keyed accepted and queued receipts with the
target. For unkeyed or refused receipts require at least 720 continuous
terminal hours by database time and independent conservative evidence.
Recheck freshness, identity, disposition and eligibility under lock before
deletion. Reopening resets the interval. Keep keys occupied through deletion
commit. Missing proof blocks expiry.

## Integrated verification

Run the [two-profile matrix](../../receiptcutover/README.md#integrated-verification)
at the same integrated SHA on PostgreSQL 16.16 Docker bootstrap and
the runner gate socket. Require peer start, XID and row visibility on both,
including gate without superuser or all-stats access. Reject skips and
external substitutions. At scales 1 and 5 check the late grant through
3 and 15 s, pending with the migration key, then release with a matching
row. Test-only coverage assumes 1 ms endpoint errors and charged gaps
at most 4 and 20 s respectively. The stalled INSERT must time out
without publishing. The late test adds only 100 or 500 ms to its
existing wait. Three short trials separately stall, cancel and interrupt
the observer while the original owner proceeds.
Limit [added scale-5 test time](../../receiptcutover/README.md#observer-test-cost)
to 6 s using new test times plus growth per extended test. Track the
four-minute package target separately in #6578.

The original 0139 sqlc comparison applies only to
the 0138 → 0139 schema change. For that comparison regenerate all entries
with the same sqlc version in separate disposable exports of those two
revisions. Allow only an unused observation model in `models.go` or no
difference. The administrative transaction adds no numbered schema input.
