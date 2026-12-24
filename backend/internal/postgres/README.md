# PostgreSQL migrations

## 0136 receipt expiry progress

0136 creates one private, unused row in `public.receipt_expiry_progress`.
The only valid contents are `(TRUE, NULL)`. There is no application writer,
repository binding, observation clock or cleanup job. Existing run writers
can continue. This migration provides no evidence of prior use or authority
to activate receipts. Installation exclusion, exact identity, single-use
authorization, session handoff and cutover timing remain prerequisites for
[#6466](https://github.com/kuhlman-labs/fishhawk/issues/6466) under ADR-164
D1 and ADR-175 through ADR-178.

### Before crossing 0136

Rehearse with the release image and equivalent database, role memberships,
defaults and connection options on a disposable copy. Run these read-only
checks as the **effective migration creator** before the Job or manual up.
Confirm the intended server and database, trusted search path, ordinary
READ COMMITTED isolation, and USAGE and CREATE in `public`.

```sql
SELECT current_database(), session_user, current_user, current_schema(),
       current_setting('search_path'), current_setting('transaction_isolation'),
       has_schema_privilege('public', 'USAGE') AS can_use,
       has_schema_privilege('public', 'CREATE') AS can_create,
       to_regclass('public.schema_migrations') AS journal,
       to_regclass('public.receipt_expiry_progress') AS progress,
       to_regclass('public.receipt_expiry_progress_pkey') AS pk,
       to_regtype('public.receipt_expiry_progress') AS row_type,
       to_regtype('public._receipt_expiry_progress') AS array_type;

SELECT CASE WHEN defaclnamespace = 0 THEN 'global' ELSE 'public' END AS scope,
       defaclrole::regrole AS creator, defaclacl
FROM pg_default_acl
WHERE defaclrole = current_user::regrole AND defaclobjtype = 'r'
  AND defaclnamespace IN (0, 'public'::regnamespace);
```

Stop on any progress name collision, even an empty lookalike. Check global
table defaults (built-in owner rights if absent) plus schema additions.
An empty grantee before `=` means PUBLIC. Extra grants to PUBLIC or a named
role, or missing owner rights, can fail up **after dirty marking**. Resolve
the privilege design before rollout. Never broaden grants to get past a
failure.

Only a verified fresh database can explain an absent journal at initial
install. Otherwise stop and investigate the target and history. For an
existing journal, confirm the driver targets this same public table.

```sql
SELECT version, dirty FROM public.schema_migrations;
SELECT relowner::regrole, relacl,
       has_table_privilege(oid, 'SELECT') AS can_read,
       has_table_privilege(oid, 'TRUNCATE') AS can_clear,
       has_table_privilege(oid, 'INSERT') AS can_insert
FROM pg_class WHERE oid = 'public.schema_migrations'::regclass;
```

Require all three rights. The journal owner can differ from the creator.
At the immediate boundary expect exactly one clean 135 row and a matching
schema. Verify the applied prefix against the release migrations and a known
good reference, including earlier objects, grants and data. Investigate
missing, extra, dirty or inconsistent rows before proceeding.

### Check the actual schema separately

Repeat the checks after up and on any failure from a fresh connection.
Use a psql client matching the server major version for catalog commands.
Compare the catalog with [0136 up](migrations/0136_receipt_expiry_progress.up.sql)
and the verified earlier prefix. If the relation exists, inspect its
definition, owner, indexes, policies, triggers and table and column grants
with `\d+ public.receipt_expiry_progress` and
`\dp public.receipt_expiry_progress`. Inspect dependencies and, only on
the expected table, verify the complete contents with full visibility.

```sql
SELECT relkind, relpersistence, relowner::regrole, relrowsecurity,
       relforcerowsecurity, coalesce(relacl, acldefault('r', relowner)) AS rights
FROM pg_class WHERE oid = 'public.receipt_expiry_progress'::regclass;
SELECT deptype, pg_describe_object(classid, objid, objsubid)
FROM pg_depend WHERE refclassid = 'pg_class'::regclass
  AND refobjid = 'public.receipt_expiry_progress'::regclass;
BEGIN READ ONLY;
SET LOCAL row_security = off;
SELECT singleton, cursor_id, xmin FROM public.receipt_expiry_progress;
ROLLBACK;
```

Expect a permanent heap, only the boolean TRUE primary key and nullable
UUID constrained to NULL, no defaults, the two validated checks and one
primary index. Expect exactly one TRUE/NULL row. The creator owns all ordinary
table rights, with no other grants. RLS is enabled without FORCE or policies.
An ordinary owner bypasses that policy barrier. Shared owner credentials,
inherited ownership and existing privileged access defeat role separation.
BYPASSRLS alone confers no SELECT. Turning row security off makes a filtered
read fail. Treat inability to verify visibility as a stop.

### Failure and recovery

Stop promotion. Preserve the first error, SQLSTATE, detail, Job logs and
release identity before another attempt. The driver commits the dirty
**destination**, sends the numbered file as one implicit transaction, then
commits the clean marker separately. Both directions refuse a dirty journal.
Use this table to interpret evidence only after checking the actual schema.

| Observed event | Journal | What to verify |
| --- | --- | --- |
| Command never reached the database | Prior state | Confirm no attempt or outstanding session and verify the original prefix. |
| Up SQL rolled back after collision (42P07), default ACL refusal or lock timeout (55P03) | Dirty 136 | 135 remains. Any pre-existing decoy or defaults remain too. |
| Down SQL refused an invalid row, filtered read, shape or dependency, timed out, or failed after DROP in the same message | Dirty 135 | 136 remains, including any drift and dependencies. |
| Final clean write failed after up committed | Dirty 136 | 136 including the seed is already applied. |
| Final clean write failed after down committed | Dirty 135 | 135 is applied and progress is absent. |
| Lost reply, commit error or uncertain phase | Unknown | Establish that work has ended and prove both durable outcomes independently. |

A retry's generic `force 136` suggestion can skip the entire rolled-back
upgrade. It would label 135 as 136 without creating the table. Neither the
retry text nor the dirty number proves the applied version. Never automate
force, erase progress or relax checks. Prefer discarding a broken fixture.
Only an authorized owner may reconcile the journal to a proven applied
prefix after resolving discrepancies. Production stays forward-only under
[ADR-006](../../../docs/adr/006-db-migration-tool.md). Leave inert storage
alone, restore compatible behavior and use a reviewed forward repair.

### Disposable local reversal only

1. From verified clean 136, exclude users and concurrent administration.
   Confirm the canonical table, unused seed, full visibility and no extra
   dependencies. Compare even automatic dependencies with a clean reference.
   RESTRICT alone can silently remove an owned sequence or secondary index.
2. Run `fishhawkd migrate down` once in the trusted local context. The
   serialized step supplies exactly one dirty 135 row. Direct execution on
   clean 136 refuses without changing the journal. The marker cannot
   authenticate a caller. Never replay the file as recovery.
3. Verify clean 135, absence of the progress objects and unchanged earlier
   catalog and rows. Reapply with `fishhawkd migrate up` on the same 0136
   release and verify clean 136 and its new seed.

Both files cap each SQL lock wait at two seconds, preserving a tighter
positive inherited limit. An earlier statement timeout can win. Down locks
the table exclusively before inspection through DROP. No new bound covers
driver startup, serialization, journal writes, commit, physical lock release
or total runtime. This supplies no ADR-178 cutover guarantee.

For a longer local rollback through 0118, also follow the
[concurrency checks](../concurrency/README.md). Drain all held multi-group
stages, check outstanding workflow specs and stop incompatible binaries.
The specific held-stage refusal leaves dirty 117 with 118 still applied.
Only verified 118 explains that historical force-118 advice. It supplies
no recovery number for 0136.
