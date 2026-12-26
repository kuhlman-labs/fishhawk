# 0139 dormant receipt cutover observation

[0139 up](../migrations/0139_receipt_cutover_observation.up.sql) reserves
one private record for a later migration. **The table must remain empty.**
There is no installer, observation, backfill, change to `runs` triggers,
receipt writer, activation or cleanup. Existing run clients can continue
writing. Even a completely empty database cannot establish unused history.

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
| `migration_version` | bigint | `version` requires greater than 139, the later migration |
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

## Installer still open

[#6504](https://github.com/kuhlman-labs/fishhawk/issues/6504) still
requires a separately reviewed, owner-only installer with PUBLIC execution
revoked, no new grants and object resolution fixed to trusted objects.
It needs its own later numbered migration and a local down that removes
the installer or refuses. The [ADR-177 §2](../../../../docs/adr/177-receipt-retention-clock-and-database-privileges.md)
question remains open. How will one numbered migration receive the
authorized inputs and pre-armed timeouts? A separate call after a committed
unlock would break atomicity.

- Schedule a quiet period and announce the run-write pause. Require
  independent proof of no activation, receipt bindings, previous observation
  or unresolved attempt. Before submission the deployment authority must
  reserve a unique ID and durably consume a single-use authorization outside
  the database. Record the unresolved attempt, service, migration, ID,
  finite positive acquisition and total limits and designated observer.
  The migration owner must validate this evidence, arm bounded lock and
  statement waits and enforce an independent external deadline.
- In **one transaction** exclude run writers, drain prior writes, then
  recheck history, visibility, empty heaps, untouched protections and
  absence of attachments at READ COMMITTED. Lift the 0138 and 0139 false
  checks, record one database wall-clock instant with validated service,
  migration, reserved ID and actual backend PID and session start, and
  attach the exact enabled 0138 AFTER INSERT OR UPDATE FOR EACH ROW tracker
  to `public.runs` without UPDATE OF or WHEN. Keep FORCE RLS and owner-only
  access throughout. Refuse masked or missing backend identity. Only
  `observed_at` marks the observation. No backfill or replacement. Leave
  0137 blocked until separate receipt-writer authorization.
- Under [ADR-178](../../../../docs/adr/178-receipt-cutover-timeouts.md)
  start one unreset elapsed measurement before submission and any exclusion.
  Count queueing and drain. Check both remaining budgets during acquisition.
  The owner must prove the last required lock, including any later lock,
  strictly before the acquisition deadline. After timely acquisition,
  installation may continue within the total budget. Recheck total time
  before statement return. Cancel promptly on exhaustion or uncertainty
  and roll back while possible. Allow no extra time for commit.
- Require physical release of every writer-blocking lock strictly before
  the total deadline. Equality fails either bound. Neither final SQL nor
  commit visibility proves release. Require the designated observer's
  independent conservative upper bound through release, including pauses,
  uncertainty and any probe release, matched to this attempt and backend.
  Only the deployment authority can record timely installation after
  independently confirming the committed service, migration, ID, instant,
  backend, both bounds and continuous tracking. The row stores no
  authorization, deadline verdict, admission or activation.
- Reconcile against independent durable history across restart, outage,
  restore or promotion. Retry only with proof the old attempt never
  committed and cannot commit, fresh authorization and a new ID. Preserve
  every committed observation and continuous tracking even after overrun.
  Never repeat installation after commit. Unresolved history blocks retry
  and use. Missing timing proof or late release blocks activation, attachment
  and cleanup. Never reset the baseline.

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

The operator runs the integrated head on disposable PostgreSQL 16.16
fixtures under both the bootstrap superuser and the gate's non-superuser
CREATEDB CREATEROLE BYPASSRLS login. Record route, server version 160016
and actual role flags from `TestPG16PrincipalProfile`. Require the
`TestReceiptCutover` suites, historical clients, PG16, operator receipts,
terminal clocks, embedded files, partial migration and reversals for
0136–0139 and plan defects on both routes. Record fixture and uncached
whole-package race times and investigate skips or regressions. An external
fixture or a skip cannot substitute for either profile.

Compare separate disposable backend exports of merged 0138 and the
integrated head. Record the same sqlc version for both and regenerate
all 18 entries of `backend/sqlc.yaml` in each export, never in the checkout.
Compare regenerated outputs to each other. Allow only an unused observation
model in `models.go` or no difference. Reject changes to queries, existing
models, interfaces or callers.
