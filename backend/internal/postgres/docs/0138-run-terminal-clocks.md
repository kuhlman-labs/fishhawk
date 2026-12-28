# 0138 dormant run terminal clocks

[0138 up](../migrations/0138_run_terminal_clocks.up.sql) prepares
[ADR-177 §3](../../../../docs/adr/177-receipt-retention-clock-and-database-privileges.md).
It installs an empty, write-blocked heap and an **unattached** trigger
function. The foreign key adds internal triggers, including on `runs`.
There is no user trigger installation, backfill, observation, attachment,
activation or cleanup. Existing clients can keep writing runs.

## Before crossing 0138

Rehearse the release on a disposable copy with the Job's connection
options and effective creator. For a fresh install or a longer upgrade
check [0136](../README.md#before-crossing-0136), then
[0137](../README.md#before-crossing-0137), then this boundary. Each file
commits separately. Check names and defaults before starting. Rehearse
the journal and parent checks at the intermediate versions.

Use a trusted session on the intended database. Verify the path resolves
application objects in `public`, READ COMMITTED isolation, schema USAGE
and CREATE and PL/pgSQL USAGE. Identify every principal that can exercise
owner rights, including through membership or SET ROLE. Keep application,
reader and maintenance credentials separate from the controlled owner.
Check privileged logins and who controls them even without membership.

```sql
SELECT current_database(), session_user, current_user, current_schema(),
       current_setting('search_path'), current_setting('transaction_isolation'),
       has_schema_privilege('public','USAGE') AS schema_usage,
       has_schema_privilege('public','CREATE') AS schema_create,
       has_language_privilege('plpgsql','USAGE') AS language_usage;
WITH creator AS (SELECT oid AS creator_oid FROM pg_catalog.pg_roles WHERE rolname = current_user)
SELECT rolname, rolsuper, rolbypassrls, rolcanlogin,
       pg_has_role(oid, creator_oid, 'USAGE') AS inherits_owner,
       pg_has_role(oid, creator_oid, 'SET') AS can_set_owner,
       pg_has_role(creator_oid, oid, 'MEMBER') AS creator_is_member
FROM pg_catalog.pg_roles CROSS JOIN creator
WHERE rolsuper OR rolbypassrls OR pg_has_role(oid, creator_oid, 'MEMBER')
   OR pg_has_role(creator_oid, oid, 'MEMBER');

SELECT defaclobjtype, CASE WHEN defaclnamespace=0 THEN 'global' ELSE 'public' END AS scope,
       defaclacl
FROM pg_default_acl
WHERE defaclrole = (SELECT oid FROM pg_catalog.pg_roles WHERE rolname = current_user)
  AND defaclobjtype IN ('r','f')
  AND defaclnamespace IN (0,'public'::regnamespace);

SELECT name, to_regclass(name) AS relation, to_regtype(name) AS type
FROM (VALUES ('public.run_terminal_clocks'), ('public._run_terminal_clocks'),
             ('public.run_terminal_clocks_pkey')) n(name);
SELECT to_regprocedure('public.fishhawk_track_run_terminal_clock()') AS tracker;
```

Stop on any collision. Include type names because PostgreSQL can silently
choose a different array name. Check global table and function defaults
(built-ins if absent) **plus** schema additions for the actual creator.
Require full ordinary owner table rights and no other grants. Up revokes
PUBLIC function execution in the same transaction. Only the owner's own
EXECUTE may remain. A named grant or a lost owner right can abort up
after dirty marking, even when the migration creator owns both new objects.

At the immediate boundary require one clean 137 row in the driver's journal,
all four privileges below and the verified [0137 prefix](../README.md#verify-0137).
The journal owner may differ. Record the earlier catalog, dependencies,
rows and `xmin`, including bound and terminal runs and the TRUE/NULL seed.

```sql
SELECT version, dirty, xmin FROM public.schema_migrations;
SELECT has_table_privilege('public.schema_migrations','SELECT') AS can_read,
       has_table_privilege('public.schema_migrations','TRUNCATE') AS can_clear,
       has_table_privilege('public.schema_migrations','INSERT') AS can_insert,
       has_column_privilege('public.runs','id','REFERENCES') AS can_reference;
```

## Verify 0138

On a fresh connection repeat the identity, defaults, names and journal
checks. A prepared query can retain old type OIDs across drop and reapply.
Expect clean 138, the new objects and no change to earlier state
apart from known writer commits and the FK internals. On failure establish
which objects exist before inspecting them. Compare with the release SQL
and a verified reference. Check effective owners, policies, table and
column grants, the exact function definition and triggers in all schemas.

```sql
SELECT c.oid, c.relname, c.relowner::regrole, c.relkind, c.relpersistence, am.amname,
       c.relrowsecurity, c.relforcerowsecurity, row_security_active(c.oid),
       has_table_privilege(c.oid,'SELECT') AS can_read,
       coalesce(c.relacl,acldefault('r',c.relowner)) AS rights,
       EXISTS (SELECT FROM pg_policy WHERE polrelid=c.oid) AS policies
FROM pg_class c JOIN pg_am am ON am.oid=c.relam
WHERE c.oid IN ('public.run_terminal_clocks'::regclass,
                'public.operator_action_receipts'::regclass);
SELECT attnum, attname, format_type(atttypid,atttypmod), attnotnull, atthasdef, attacl
FROM pg_attribute WHERE attrelid='public.run_terminal_clocks'::regclass AND attnum>0
ORDER BY attnum;
SELECT indexrelid, indisprimary, indisvalid, indisready, pg_get_indexdef(indexrelid)
FROM pg_index WHERE indrelid='public.run_terminal_clocks'::regclass;
SELECT oid, conname, convalidated, conislocal, pg_get_constraintdef(oid)
FROM pg_constraint WHERE conrelid='public.run_terminal_clocks'::regclass
   OR (conrelid='public.operator_action_receipts'::regclass
       AND conname='operator_action_receipts_inert');
SELECT oid, proowner::regrole, coalesce(proacl,acldefault('f',proowner)) AS rights,
       proconfig, pg_get_functiondef(oid)
FROM pg_proc WHERE oid='public.fishhawk_track_run_terminal_clock()'::regprocedure;
SELECT oid, tgrelid::regclass, tgfoid::regprocedure, tgconstraint,
       tgisinternal, tgenabled, pg_get_triggerdef(oid)
FROM pg_trigger
WHERE tgfoid='public.fishhawk_track_run_terminal_clock()'::regprocedure
   OR tgrelid IN ('public.runs'::regclass,'public.run_terminal_clocks'::regclass)
   OR tgconstrrelid='public.run_terminal_clocks'::regclass;
SELECT refclassid::regclass, refobjid, refobjsubid, deptype, classid::regclass,
       objid, objsubid, pg_describe_object(classid,objid,objsubid)
FROM pg_depend
WHERE (refclassid='pg_class'::regclass AND refobjid='public.run_terminal_clocks'::regclass)
   OR (refclassid='pg_proc'::regclass AND refobjid='public.fishhawk_track_run_terminal_clock()'::regprocedure);
```

- Expect one permanent standalone heap with only `run_id uuid` and
  `terminal_since timestamptz`, both required without defaults. Check the
  primary btree on `run_id`, the cascading FK to `public.runs(id)`, the finite
  check and the local false check `run_terminal_clocks_inert`. All four
  constraints must be validated. Both private heaps retain owner-only
  rights, ENABLE and FORCE RLS, zero policies and no column grants.
- Match exactly four new enabled internal triggers to the clock FK OID,
  two on each end. All previous triggers must match. No trigger anywhere,
  even disabled, may reference the tracker. Expect the same controlled
  owner, zero arguments, trigger result, PL/pgSQL, VOLATILE SECURITY DEFINER,
  owner-only EXECUTE, `search_path = pg_catalog, pg_temp` and
  `row_security = off`. Compare the body too. An OID can survive replacement.
- Repeat the [0137 checks](../README.md#verify-0137), including its validated
  false barrier. As an already authorized observer with complete visibility
  verify the same single TRUE/NULL row and `xmin`, and two zero counts.

```sql
BEGIN READ ONLY;
SET LOCAL row_security = off;
SELECT singleton, cursor_id, xmin FROM public.receipt_expiry_progress;
SELECT count(*) FROM public.operator_action_receipts;
SELECT count(*) FROM public.run_terminal_clocks;
ROLLBACK;
```

A non-bypassing creator can install 0138. FORCE subjects even that owner
to RLS. A filtered zero proves nothing and an insert can hit 42501 before
the false check (23514). Turning row security off makes filtered queries
fail, including on empty tables. Stop on incomplete visibility. Before any
future use verify ordinary object rights and complete visibility under the
controlled owner with BYPASSRLS or an existing superuser. BYPASSRLS alone
confers no object privileges. Never transfer owner authority to the writer.

## Waits and recovery

Schedule a quiet window. Up can wait for SHARE ROW EXCLUSIVE on `runs`
behind DML. Down takes ACCESS EXCLUSIVE on the clock before inspection,
holds it through both drops and can wait for ACCESS EXCLUSIVE on `runs`
even behind a reader during FK removal. Both files cap **each lock wait**
at 2,000 ms, preserving a tighter positive limit. A shorter inherited
statement timeout can win. Local settings unwind on success or abort.
There is no new bound on startup, advisory locks, journal writes, commit,
physical release or total elapsed time.

Stop promotion. Preserve the first SQLSTATE, message, detail, context,
release and Job logs. Confirm the attempt has ended. Read the journal and
physical schema independently on fresh connections. The driver commits
the dirty destination, executes the file in one transaction, then separately
commits the clean marker. Lock timeout (55P03), statement timeout (57014)
and a late error in that transaction (test 22012) roll back the whole file.

| Failure | Journal | Durable prefix to verify |
| --- | --- | --- |
| Up body, including relation/index collision 42P07, type 42710, function 42723, array name or ACL refusal P0001 | Dirty 138 | 137, with prior objects, defaults and any decoy intact |
| Down body, including missing table 42P01, incomplete visibility 42501, drift P0001 or dependent 2BP01 | Dirty 137 | 138 as found, including drift and dependents. A table veto restores the function too. |
| Clean journal write after committed up (test 23514) | Dirty 138 | 138 with both protected objects |
| Clean journal write after committed down (test 23514) | Dirty 137 | 137 with both additions gone |
| Lost reply or unknown phase | Unknown | Establish session completion and both durable outcomes, including whether the attempt reached the database. |

Both retries refuse a dirty journal. **Dirty 137 can also mean a failed
0137 up.** Identify the file and direction from the logs and consult the
[0137 matrix](../README.md#0137-waits-and-recovery) when applicable. Never
infer the applied version from retry advice, force blindly, replay SQL,
relax protections or cascade. Discard failed fixtures. Only the authorized
migration owner may reconcile to a proven prefix. Before rollout revert
the integrated change as a unit if needed. After rollout keep barriers
and compatible clients in place for reviewed forward repair under
[ADR-006](../../../../docs/adr/006-db-migration-tool.md).

## Disposable reversal only

These steps apply only to the inert prefix. On an installed clone,
[0139 down](0139-receipt-cutover-observation.md#disposable-reversal-only)
refuses the attached tracker with P0001 and leaves dirty 138. Stop there.
Test 0138 down separately. On clean 138 fixtures with the installed
clock changes, 0138 down refuses nonempty
clocks or, if empty, the missing barrier (P0001, dirty 137). Discard those
fixtures. Preserve real tracking and use [forward recovery](0139-receipt-cutover-observation.md#cutover-failure-and-recovery).

1. Exclude all other users and DDL, including routine replacement. As the
   controlled owner verify clean 138, exact definitions, unfiltered emptiness,
   no attachment and no extra dependencies. Inspect relation and column
   edges by catalog class and OID. Even RESTRICT can silently remove an
   automatic index, owned sequence or internal identity sequence.
2. Use the serialized `fishhawkd migrate down` once. [0138 down](../migrations/0138_run_terminal_clocks.down.sql)
   requires exactly one dirty 137 marker. Direct execution on clean 138
   refuses with P0001 and `0138 down: expected exactly one dirty 137 migration marker`.
   The marker does not authenticate the caller. Down
   locks the table, verifies shape and unfiltered emptiness before the
   barrier, then verifies protections, keys, routine and dependencies.
   It drops the exact function first and the heap second, both RESTRICT.
3. Verify the exact clean 137 prefix and earlier rows, including receipt
   protection and seed xmin. Reapply with the same 0138 release's
   `fishhawkd migrate up` and [verify again](#verify-0138). For a longer
   disposable reversal check [0137](../README.md#disposable-0137-reversal)
   and then [0136](../README.md#disposable-local-reversal-only).

## Tracking after cutover

Numbered migrations never attach the tracker. Under
[ADR-179](../../../../docs/adr/179-receipt-cutover-administrative-command.md)
the [owner transaction](../../receiptcutover/README.md) lifts the clock
barrier and attaches tracking atomically with the immutable observation.
Only tests call it. The installed state requires exactly one origin-enabled
`track_terminal` on `public.runs`, AFTER INSERT OR UPDATE FOR EACH ROW,
calling `public.fishhawk_track_run_terminal_clock()`. The driver checks
both events and excludes arguments, UPDATE OF and WHEN filters. The
function alone cannot detect those filters.

The function samples database wall time on terminal insert or entry into
succeeded, failed or cancelled. With the run ID unchanged, edits and switches
within the terminal or nonterminal states preserve the clock or its absence.
Reopening with the same ID clears it, and re-entry starts a new interval.
Clock errors abort the run write.

With `track_terminal` attached, an ID-only update or an ID change combined
with reopening fails with `23503` on `run_terminal_clocks_run_id_fkey` for a
run that holds a clock row. The reopening refusal depends on the foreign key's
internal trigger firing before `track_terminal` because PostgreSQL fires
same-event row triggers in name order. Every internal FK trigger on
`runs` must sort before `track_terminal`. Their order relative to each
other can change as trigger OIDs change. Retest changed IDs after any
trigger or FK change (#6508). A clockless running or
historical terminal run can change its ID alone and stay clockless, and a
clockless run that changes its ID on terminal entry gets a clock under the new ID.

## Still required before use

Keep the [ADR-164 D1 and ADR-175–176 prerequisites](../README.md#before-lifting-the-barrier),
including decision mapping and audit, authorization before lookup,
serialization across intersecting account and repository keys, writer
fencing and drain, external admission and a durable compatibility floor
across rollback and restore. Empty storage proves no installation history.

[ADR-177](../../../../docs/adr/177-receipt-retention-clock-and-database-privileges.md)
and [ADR-178](../../../../docs/adr/178-receipt-cutover-timeouts.md) still
require [independent cutover evidence](0139-receipt-cutover-observation.md#write-pause-and-evidence).
An unresolved attempt blocks retry. Never replace a committed observation,
even after an overrun. Require timely installation, separate activation
and uninterrupted tracking before attachment or expiry. Never infer elapsed
time from run timestamps. Cleanup still requires independent time evidence,
a fresh final check of 720 continuous hours for eligible receipts and
reconciliation after outages, restore or promotion.
