# 0143 dormant repository key occupancy checks

[0143 up](../migrations/0143_receipt_key_occupancy.up.sql) adds the two
fixed checks of [ADR-177 §4](../../../../docs/adr/177-receipt-retention-clock-and-database-privileges.md).
Each answers one question about one exact repository and key.

| Function | True when that repository and key has |
| --- | --- |
| `public.fishhawk_start_key_occupied(text, text)` | a legacy run **or** a retained receipt whose target run is in that repository |
| `public.fishhawk_legacy_key_occupied(text, text)` | a legacy run |

The arguments are the repository, then the key. Nothing calls either
function yet. The migration grants no access, changes no table, policy or
row and leaves the 0137 receipt barrier in place. Neither function reserves
a key. An occupied answer authorizes no replay.

- [Before crossing 0143](#before-crossing-0143) and [function defaults](#function-defaults)
- [Verify 0143](#verify-0143) and [what the functions cannot prove](#what-the-functions-cannot-prove)
- [After a restore](#after-a-restore)
- [Waits and recovery](#waits-and-recovery)
- [Changes to either source table](#changes-to-either-source-table)
- [Caller contract](#caller-contract)
- [Disposable reversal only](#disposable-reversal-only)

## Before crossing 0143

Rehearse with the release image, connection options and effective creator
on a disposable copy. For a fresh install or a longer upgrade check
[0136](../README.md#before-crossing-0136), [0137](../README.md#before-crossing-0137),
[0138](0138-run-terminal-clocks.md#before-crossing-0138) and
[0139](0139-receipt-cutover-observation.md#before-crossing-0139) first.
Run every query here in a trusted session as the migration creator.

```sql
SELECT current_database(), session_user, current_user, current_schema(),
       current_setting('search_path'), current_setting('transaction_isolation'),
       has_schema_privilege('public','USAGE') AS schema_usage,
       has_schema_privilege('public','CREATE') AS schema_create,
       has_language_privilege('plpgsql','USAGE') AS language_usage,
       to_regclass('schema_migrations') = to_regclass('public.schema_migrations') AS public_journal;
SELECT version, dirty, xmin FROM public.schema_migrations;
SELECT oid::regprocedure AS collision, proowner::regrole
FROM pg_proc WHERE pronamespace = 'public'::regnamespace
  AND proname IN ('fishhawk_start_key_occupied','fishhawk_legacy_key_occupied');
```

Require one clean 142 row, all four privilege and path checks true and no
collision. A same-signature function fails up with 42723. Up never replaces
it. Investigate any other overload too. Both cutover states are valid here.

### Function defaults

Up revokes PUBLIC execution in the same transaction, then requires exactly
the owner's own EXECUTE without grant option on both functions. It refuses
any other result with P0001 after dirty marking. Check the creator's
effective defaults first. Schema defaults add to the global ones.

```sql
WITH creator AS (
  SELECT oid FROM pg_roles WHERE rolname = current_user
), defaults AS (
  SELECT 'global' AS scope, coalesce(
    (SELECT defaclacl FROM pg_default_acl
     WHERE defaclrole = creator.oid AND defaclobjtype = 'f' AND defaclnamespace = 0),
    acldefault('f', creator.oid)) AS acl
  FROM creator
  UNION ALL
  SELECT 'public', defaclacl FROM pg_default_acl JOIN creator ON defaclrole = creator.oid
  WHERE defaclobjtype = 'f' AND defaclnamespace = 'public'::regnamespace
)
SELECT scope, CASE WHEN grantee = 0 THEN 'PUBLIC' ELSE grantee::regrole::text END AS grantee,
       privilege_type, is_grantable
FROM defaults CROSS JOIN LATERAL aclexplode(acl) ORDER BY scope, grantee;
```

| Rows | Up |
| --- | --- |
| Owner EXECUTE, with or without PUBLIC EXECUTE | Succeeds and leaves owner-only access |
| Any named grantee | Refuses. Resolve the privilege design first. |
| No owner EXECUTE in either scope | Refuses, even for a superuser |

Never broaden a default to get past a refusal.

### Source tables

Both functions refuse to answer unless every row below matches, so check
them before and after up.

```sql
SELECT c.oid::regclass AS source, c.relowner::regrole AS owner,
       c.relrowsecurity, c.relforcerowsecurity, row_security_active(c.oid) AS filtered,
       EXISTS (SELECT FROM aclexplode(coalesce(c.relacl, acldefault('r', c.relowner)))
               WHERE grantee = c.relowner AND privilege_type = 'SELECT') AS owner_select,
       ARRAY(SELECT polname FROM pg_policy WHERE polrelid = c.oid) AS policies
FROM pg_class c
WHERE c.oid IN ('public.runs'::regclass, 'public.operator_action_receipts'::regclass);
SELECT polrelid::regclass, polname, polcmd, polpermissive,
       polroles = ARRAY[0::oid] AS for_public,
       pg_get_expr(polqual, polrelid) AS using_expression,
       pg_get_expr(polwithcheck, polrelid) AS check_expression
FROM pg_policy
WHERE polrelid IN ('public.runs'::regclass, 'public.operator_action_receipts'::regclass);
```

Require the migration creator as owner of both tables, ENABLE and FORCE
row security, `filtered` false and direct owner SELECT. `runs` has exactly
the policy `runs_tenant_isolation`. Receipts have none. Compare the command
(`*`), PUBLIC role and both expressions with migration 0057. The creator
must already see every row. If it does not, stop. Adding a role, grant or
policy exception needs an architectural decision.

## Verify 0143

Use a fresh session after each step, including failures. Expect clean 143,
or the later version you installed.

```sql
SELECT version, dirty, xmin FROM public.schema_migrations;
SELECT p.oid::regprocedure, p.proowner::regrole, p.prosecdef, p.provolatile, p.proisstrict,
       p.proretset, p.prorettype::regtype, p.pronargdefaults, p.proconfig, pg_get_functiondef(p.oid)
FROM pg_proc p WHERE p.pronamespace = 'public'::regnamespace
  AND p.proname IN ('fishhawk_start_key_occupied','fishhawk_legacy_key_occupied');
SELECT p.oid::regprocedure, p.proacl IS NULL AS built_in,
       CASE WHEN a.grantee = 0 THEN 'PUBLIC' ELSE a.grantee::regrole::text END AS grantee,
       a.privilege_type, a.is_grantable
FROM pg_proc p CROSS JOIN LATERAL aclexplode(coalesce(p.proacl, acldefault('f', p.proowner))) a
WHERE p.pronamespace = 'public'::regnamespace
  AND p.proname IN ('fishhawk_start_key_occupied','fishhawk_legacy_key_occupied');
SELECT p.proname, r.rolname, r.rolsuper, r.rolbypassrls, r.rolcanlogin,
       has_function_privilege(r.oid, p.oid, 'EXECUTE') AS can_execute,
       pg_has_role(r.oid, p.proowner, 'USAGE') AS inherits_owner,
       pg_has_role(r.oid, p.proowner, 'SET') AS can_set_owner
FROM pg_proc p CROSS JOIN pg_roles r
WHERE p.pronamespace = 'public'::regnamespace
  AND p.proname IN ('fishhawk_start_key_occupied','fishhawk_legacy_key_occupied')
  AND (has_function_privilege(r.oid, p.oid, 'EXECUTE') OR pg_has_role(r.oid, p.proowner, 'MEMBER'));
SELECT CASE WHEN d.classid = 'pg_proc'::regclass AND d.objid = p.oid THEN 'uses' ELSE 'used by' END AS direction,
       p.proname, d.deptype,
       CASE WHEN d.classid = 'pg_proc'::regclass AND d.objid = p.oid
            THEN pg_describe_object(d.refclassid, d.refobjid, d.refobjsubid)
            ELSE pg_describe_object(d.classid, d.objid, d.objsubid) END AS other
FROM pg_proc p JOIN pg_depend d
  ON (d.classid = 'pg_proc'::regclass AND d.objid = p.oid)
  OR (d.refclassid = 'pg_proc'::regclass AND d.refobjid = p.oid)
WHERE p.pronamespace = 'public'::regnamespace
  AND p.proname IN ('fishhawk_start_key_occupied','fishhawk_legacy_key_occupied');
```

| Check | Clean 142 | Clean 143 |
| --- | --- | --- |
| Functions | none | exactly the two signatures above |
| Definition | none | body matches the release SQL. SECURITY DEFINER, STABLE (`s`), not strict, scalar boolean, `search_path=pg_catalog, pg_temp` and `row_security=off` |
| Rights | none | one row each: owner EXECUTE, not grantable, `built_in` false |
| Effective access (fourth query) | no rows | only the owner, superusers (they always appear) and logins you designated in advance. **Stop** if `can_execute`, `inherits_owner` or `can_set_owner` is true for any other role. |
| Dependencies | none | uses schema `public` and language `plpgsql`. Nothing uses the functions. |
| Receipt barrier | `operator_action_receipts_inert` present | unchanged |
| Inert database | no observation, tracker unattached | unchanged |
| Database after [cutover](0139-receipt-cutover-observation.md#cutover-states) | one observation, tracking attached | same observation, version, instant, tracker and clocks |

The observation keeps the release version of its own cutover. On a database
cut over at 142 it still says 142 at 143.

Prove that both answers work without printing stored keys. The second
query shows that the pair for the negative answer is really unused. All
queries share one snapshot.

```sql
BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY;
SET LOCAL row_security = off;
SELECT EXISTS (SELECT FROM public.runs WHERE idempotency_key IS NOT NULL) AS keyed_runs,
       count(*) AS sampled,
       count(*) FILTER (WHERE public.fishhawk_start_key_occupied(repo, idempotency_key)) AS start_hits,
       count(*) FILTER (WHERE public.fishhawk_legacy_key_occupied(repo, idempotency_key)) AS legacy_hits
FROM (SELECT repo, idempotency_key FROM public.runs
      WHERE repo <> ''
        AND idempotency_key ~ '^[[:graph:]]([[:graph:] ]*[[:graph:]])?$'
        -- The functions' whitespace list. [[:graph:]] can match U+00A0.
        AND idempotency_key = btrim(idempotency_key, E' \t\n\u000B\f\r\u0085\u00A0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200A\u2028\u2029\u202F\u205F\u3000')
      LIMIT 20) s;
SELECT EXISTS (SELECT FROM public.runs
               WHERE repo = 'no/such-repository' AND idempotency_key = 'no-such-key') AS pair_in_runs,
       EXISTS (SELECT FROM public.operator_action_receipts a
               JOIN public.runs target ON target.id = a.target_run_id
               WHERE target.repo = 'no/such-repository' AND a.idempotency_key = 'no-such-key') AS pair_in_receipts;
SELECT public.fishhawk_start_key_occupied('no/such-repository', 'no-such-key') AS start_miss,
       public.fishhawk_legacy_key_occupied('no/such-repository', 'no-such-key') AS legacy_miss;
ROLLBACK;
```

| Result | Meaning |
| --- | --- |
| `keyed_runs` true, `sampled` above zero | Require three equal counts. Anything else is a stop. |
| `keyed_runs` true, `sampled` zero | No stored key fits the sample filter. That is neither positive evidence nor a stop. Replace the `~` condition with `idempotency_key <> ''` and repeat, still without printing a key. The filter then finds every stored key the functions accept. If `sampled` is still zero, continue as for `keyed_runs` false. |
| `keyed_runs` false | A new installation can have no keyed run. Three zero counts are then expected and do not refuse the installation. They are no positive evidence. Repeat the check once keyed runs exist, before the first use. |
| `pair_in_runs` or `pair_in_receipts` true | The pair is in use and proves nothing. Choose another pair in both statements and repeat. |
| Both pair columns false | Require two false answers. |

Never insert a row into a shared database to get a hit.

### What the functions cannot prove

Each call checks that its own signature resolves in `public` without PUBLIC
execution. For each table it reads, it checks the owner, row security,
direct owner SELECT and the policy **names**. The legacy check never touches
receipts. Any mismatch gives `55000`.

A function cannot vouch for its own replacement or for a change that keeps
those facts intact. Under ADR-177 §5 verify the following independently at
installation and again before the first use. Keep concurrent administrative
changes out while checking. Refuse to rely on the functions if any proof is
missing.

- The designated owner, its unrestricted visibility and every login that
  can inherit or assume it.
- Exact bodies, settings and effective rights, including named grants and
  column rights on both tables.
- The policy expressions, commands and roles from 0057.
- Column types and collations, the 0011 key index, constraints and triggers.
- The receipt barrier and continuous tracking since any cutover.

```sql
SELECT a.attrelid::regclass, a.attname, a.atttypid::regtype, a.attcollation::regcollation, a.attacl
FROM pg_attribute a
WHERE (a.attrelid = 'public.runs'::regclass AND a.attname IN ('id','repo','idempotency_key'))
   OR (a.attrelid = 'public.operator_action_receipts'::regclass
       AND a.attname IN ('target_run_id','idempotency_key'));
SELECT indexrelid::regclass, indisunique, indisvalid, indisready, pg_get_indexdef(indexrelid)
FROM pg_index WHERE indexrelid = to_regclass('public.runs_idempotency_key_repo_idx');
SELECT conrelid::regclass, conname, convalidated, pg_get_constraintdef(oid)
FROM pg_constraint WHERE conrelid = 'public.operator_action_receipts'::regclass;
```

Sharing the owner's login between the application and the migrator removes
any role separation (ADR-179 §6). Execution rights then restrict nobody.

## After a restore

A restore without ACLs gives both functions built-in rights, including
PUBLIC EXECUTE. The functions detect that and answer every call with
`55000`. Repeat [Verify 0143](#verify-0143). If `built_in` is true or
PUBLIC appears, reapply both revokes as the owner and verify again:

```text
REVOKE EXECUTE ON FUNCTION public.fishhawk_start_key_occupied(text, text) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION public.fishhawk_legacy_key_occupied(text, text) FROM PUBLIC;
```

This is separate from the 0138 and 0139 revokes. The cutover checks those
two and does not look at the 0143 functions.

## Waits and recovery

Both files set a local `pg_catalog, pg_temp` path and cap **each lock wait**
at 2,000 ms, preserving a tighter positive limit. The settings end with the
transaction. Neither file locks `runs` or `operator_action_receipts`. Up can
wait on another transaction creating the same signature. Down can wait on
a transaction that comments on or drops a function.

The cap does not cover the migration driver. Its
[two advisory waits](0139-receipt-cutover-observation.md#waits-and-recovery)
come first. The driver then commits the dirty version, runs the file as one
transaction and commits the clean marker separately. Find a blocker without
printing query text:

```sql
SELECT pid, backend_start, xact_start, state, wait_event_type, wait_event,
       pg_blocking_pids(pid) AS blocked_by
FROM pg_stat_activity
WHERE datname = current_database()
  AND (cardinality(pg_blocking_pids(pid)) > 0
       OR pid IN (SELECT unnest(pg_blocking_pids(w.pid)) FROM pg_stat_activity w));
SELECT l.pid, l.locktype, l.mode, l.granted,
       CASE WHEN l.locktype = 'object' THEN pg_describe_object(l.classid, l.objid, l.objsubid)
            ELSE l.relation::regclass::text END AS object
FROM pg_locks l
WHERE l.pid IN (SELECT pid FROM pg_stat_activity WHERE datname = current_database())
  AND (NOT l.granted OR l.locktype IN ('advisory','object'));
```

Stop promotion on any failure. Save the direction, first SQLSTATE and Job
logs. Prove the backend has exited, then check journal and functions
separately on a fresh session.

| Event | Journal | Functions to verify |
| --- | --- | --- |
| No attempt reached the database | Unchanged | Unchanged |
| Up refused: 42723 collision, P0001 `requires owner-only EXECUTE`, 55P03, 57014 or another error | Dirty 143 | Absent, with any earlier same-name function intact |
| Down refused: 42883 missing signature, 2BP01 dependent object, 55P03, 57014 or another error | Dirty 142 | Both as found |
| Clean marker failed after up committed | Dirty 143 | Both installed |
| Clean marker failed after down committed | Dirty 142 | Both absent |
| Lost reply or uncertain phase | Unknown | Establish both outcomes first |

Dirty 142 can also mean a failed 0142 up. The number never identifies the
file, direction or applied schema. Never force a version from the retry text,
replay a file, add CASCADE or undo a cutover. Production stays forward-only
under [ADR-006](../../../../docs/adr/006-db-migration-tool.md). Leave the
functions dormant and use a reviewed forward repair.

### Errors from a call

| SQLSTATE | Meaning | Look at |
| --- | --- | --- |
| 22023 `invalid occupancy input` | NULL or empty argument, or a key with leading or trailing whitespace | The caller. Never trim and retry in SQL. |
| 55000 `occupancy check unavailable` | A source table, policy, owner or right drifted, or a read failed | [Source tables](#source-tables), then [Verify 0143](#verify-0143) |
| 42883 | Function missing, moved or called with other argument types | Migration version and typed binds |
| 42501 | Caller lacks EXECUTE or schema USAGE | The designated writer's rights |
| 55P03, 57014, 40P01, 40001 | Lock timeout, statement timeout or cancellation, deadlock, serialization failure | Blockers above. These keep PostgreSQL's own message and context. |

`55000` deliberately hides the cause. No failure ever returns a boolean.

## Changes to either source table

A migration that adds, renames or removes a policy on `public.runs` or
`public.operator_action_receipts`, or changes their owner or row security,
**must replace both functions in the same change** and rerun the
`TestReceiptKey` tests. Otherwise every keyed write fails with 503 once
[#6467](https://github.com/kuhlman-labs/fishhawk/issues/6467) uses the checks.
The functions compare the exact policy names and refuse anything else.

A changed policy expression under the same name is not detected at all.
Review it against both functions by hand. The same applies to a new column
type, collation or index on the key columns. Follow
[Later migrations](../../receiptcutover/README.md#later-migrations) too.

## Caller contract

This is the contract for the first caller in #6467. The functions stay
unused until then. See the [writer lock guide](../../run/docs/receipt-locks.md)
for the order of operations. ADR-182
([#6655](https://github.com/kuhlman-labs/fishhawk/issues/6655)) fixes the
lock keys. The lock helper has no production caller yet.

1. Authenticate, authorize the operation and the repository or target, then
   validate the request. Skip unkeyed work.
2. The server resolves the exact pair and picks the function by operation.
   A client never supplies a free probe or a search mode.

   | Operation | Function |
   | --- | --- |
   | Any keyed start | `fishhawk_start_key_occupied` |
   | Recovery, keyed retry, dispatch or continuation | `fishhawk_legacy_key_occupied` |

3. On every attempt take the shared activation barrier and verify the mode.
   Then take the repository and key lock. Operations other than a start also
   take the account and key lock, or the local one for a verified caller
   without an account. A continuation uses its original binding. Hold all of
   them to transaction end.
4. In a **later** statement of that READ COMMITTED transaction, call the
   schema-qualified function with typed binds, never with values in the SQL
   text. Earlier writes of the same transaction count. The function's read
   locks neither reserve the key nor serialize writers.

   ```text
   SELECT public.fishhawk_start_key_occupied($1::text, $2::text)
   ```

5. Require exactly one non-NULL boolean. Treat everything else as below.

| Result | Response |
| --- | --- |
| false | The key is free of the bindings this function checks. Continue under the same locks. |
| true | Resolve an authorized legacy replay first. Otherwise return the generic 409 without naming an owner, count or result. |
| 22023, 55000, 42883, 42501, a native error, a lost connection, NULL or a malformed reply | Abort before any effect with a retryable 503. Never treat it as free. Never forward the diagnostic. |

The legacy check says nothing about receipts. Recovery, keyed retry,
dispatch and continuation find receipts with ordinary scoped reads in the
caller's own partition, in both database modes. Reauthorize any result
before replaying it. Refuse inconsistent duplicates.

## Disposable reversal only

Only on an exclusive disposable copy at clean 143. For a later version
reverse each later file first.

1. Exclude users and administration. Repeat [Verify 0143](#verify-0143).
   PostgreSQL does not record callers inside quoted function bodies, so
   search for them separately:

   ```sql
   SELECT oid::regprocedure FROM pg_proc
   WHERE prosrc ~ 'fishhawk_(start|legacy)_key_occupied'
     AND NOT (pronamespace = 'public'::regnamespace
              AND proname IN ('fishhawk_start_key_occupied','fishhawk_legacy_key_occupied'));
   ```

2. Run one `fishhawkd migrate down`. [0143 down](../migrations/0143_receipt_key_occupancy.down.sql)
   drops both signatures together with RESTRICT. A missing signature or a
   dependent object refuses the whole step and leaves dirty 142. Discard
   the copy then.
3. Verify clean 142 with both functions absent and everything else as
   before. An installed cutover keeps its observation and tracking. Reapply
   with `fishhawkd migrate up` and verify clean 143.

`TestCutoverReceiptKeyOccupancy` runs this cycle on an inert database, after
an aborted cutover and after a cutover committed at the predecessor version.
Run both profiles of the [integrated verification](../../receiptcutover/README.md#integrated-verification).
