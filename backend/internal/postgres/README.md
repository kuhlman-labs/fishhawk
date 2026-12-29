# PostgreSQL migrations

Before a fresh install or upgrade, check each boundary in order.
Each file commits separately. Rehearse intermediate boundaries on a
disposable copy when one up command will cross several versions.

1. [0136 receipt expiry progress](#before-crossing-0136)
2. [0137 operator action receipts](#before-crossing-0137)
3. [0138 dormant run terminal clocks](docs/0138-run-terminal-clocks.md)
   and [recovery](docs/0138-run-terminal-clocks.md#waits-and-recovery)
4. [0139 dormant receipt cutover observation](docs/0139-receipt-cutover-observation.md)
   and [recovery](docs/0139-receipt-cutover-observation.md#waits-and-recovery)
5. [0143 dormant repository key occupancy checks](docs/0143-receipt-key-occupancy.md)
   and [recovery](docs/0143-receipt-key-occupancy.md#waits-and-recovery)

For exclusive disposable reversal, check these boundaries in reverse order.
Identify the attempted file and direction before interpreting a dirty marker.
Stop at the first refusal.

Numbered migrations never perform the [ADR-179 cutover](docs/0139-receipt-cutover-observation.md#cutover-states).
At the same version, a database can be inert or already tracking terminal
transitions. Consult the [two migration waits](docs/0139-receipt-cutover-observation.md#waits-and-recovery)
and [cutover recovery](docs/0139-receipt-cutover-observation.md#cutover-failure-and-recovery).
After a restore without grants, cutover refuses until the 0138 and 0139
REVOKEs again remove PUBLIC EXECUTE from both
[private routines](../receiptcutover/README.md#later-migrations).
Restore the two 0143 REVOKEs as well. Cutover does not check those, but the
[occupancy checks](docs/0143-receipt-key-occupancy.md#after-a-restore) refuse to answer without them.
Later migration authors must [test both states and review the release catalog](../receiptcutover/README.md#later-migrations).
A changed policy, owner or row security on `runs` or `operator_action_receipts`
also requires [replacing both 0143 functions](docs/0143-receipt-key-occupancy.md#changes-to-either-source-table).

## 0136 receipt expiry progress

0136 creates one private, unused row in `public.receipt_expiry_progress`.
The only valid contents are `(TRUE, NULL)`. There is no application writer,
repository binding, observation clock or cleanup job. Existing run writers
can continue. This migration provides no evidence of prior use or authority
to activate receipts. Installation exclusion, exact identity, single-use
authorization, session handoff and cutover timing remain prerequisites for
[#6466](https://github.com/kuhlman-labs/fishhawk/issues/6466) under ADR-164
D1 and ADR-175 through ADR-179.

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
no recovery number for 0136 or any later migration.

## 0137 operator action receipts

[0137 up](migrations/0137_operator_action_receipts.up.sql) creates an empty
`public.operator_action_receipts` heap. No route writes it. The migration
does not backfill keys, rewrite runs or audit history, move the 0136 cursor,
or authorize deployment, observation, cutover, activation, attachment or
cleanup. Existing run writers remain compatible. Schedule a quiet window
for foreign key locks.

### Before crossing 0137

Use the release image, actual connection options and effective creator.
Repeat the [identity, defaults and journal queries](#before-crossing-0136).
At 136 the progress objects in that query must already exist.
Require trusted resolution to `public`, READ COMMITTED, schema USAGE and
CREATE, and SELECT, TRUNCATE and INSERT on `public.schema_migrations`.
Inspect role memberships and the creator's global and public table defaults.
Even a single inherited PUBLIC or named grant, or a missing owner right
such as TRUNCATE, makes the owner-only ACL check fail after dirty marking.
Keep application, reader and maintenance identities separate from ownership.

At the immediate boundary require exactly one clean 136 journal row and
[verify 0136](#check-the-actual-schema-separately). Record the single
`(TRUE, NULL)` progress row and its `xmin`, earlier object identities, grants,
repository names and bindings, keyed and unkeyed runs, stages, tokens, audit
chain and evidence. Use an already authorized observer for complete reads.
On a fresh install check names and defaults up front and verify parent
rights and the intermediate state in rehearsal.

Run the first read-only query once the parents exist. Require REFERENCES
on each public parent `id`. Run the second even on a fresh database. Expect
both result columns to be NULL for all eight names, including the row and
array types. Stop on collisions. Up never adopts an existing table.

```sql
SELECT parent, has_column_privilege(parent, 'id', 'REFERENCES') AS can_reference
FROM (VALUES ('public.accounts'), ('public.runs'), ('public.audit_entries')) p(parent);

SELECT name, to_regclass(name) AS relation, to_regtype(name) AS type
FROM (VALUES ('public.operator_action_receipts'),
             ('public._operator_action_receipts'),
             ('public.operator_action_receipts_pkey'),
             ('public.operator_action_receipts_caller_key_idx'),
             ('public.operator_action_receipts_key_target_idx'),
             ('public.operator_action_receipts_target_id_idx'),
             ('public.operator_action_receipts_expiry_idx'),
             ('public.operator_action_receipts_attempt_idx')) n(name);
```

### Verify 0137

On a fresh connection verify clean 137 and compare the actual catalog
against the release SQL and a known good installation. Repeat this inspection
after any failure, checking which objects exist before querying them.
Compare earlier objects and data with the baseline, accounting for known
writer commits. Require the same 0136 seed **and xmin**. Repeated up at
this tip leaves object identities and the seed unchanged.

On the expected table inspect `\d+ public.operator_action_receipts` and
`\dp public.operator_action_receipts`. Expect a permanent standalone heap,
22 ordered columns with no defaults or generators, the creator-owned row
and array types, all validated constraints and six valid, ready btrees.
Each FK adds two internal check triggers on the receipt and two action
triggers on its parent. Match all twelve to the three FK OIDs. There are
no user triggers, policies or new routines.
Verify both ENABLE and FORCE RLS, the complete default owner ACL, no
column grants and the local validated `operator_action_receipts_inert`
`CHECK (false)`. Even a privileged insert of an otherwise valid row fails
that check (23514).

```sql
SELECT relowner::regrole, relrowsecurity, relforcerowsecurity,
       coalesce(relacl, acldefault('r', relowner)) AS rights,
       has_table_privilege(oid, 'SELECT') AS can_read, row_security_active(oid)
FROM pg_class WHERE oid = 'public.operator_action_receipts'::regclass;
SELECT c.oid, c.conname, t.tgrelid::regclass, t.tgisinternal, t.tgenabled,
       pg_get_triggerdef(t.oid)
FROM pg_constraint c JOIN pg_trigger t ON t.tgconstraint = c.oid
WHERE c.conrelid = 'public.operator_action_receipts'::regclass AND c.contype = 'f';
SELECT refobjsubid, deptype, classid::regclass, objid,
       pg_describe_object(classid, objid, objsubid)
FROM pg_depend WHERE refclassid = 'pg_class'::regclass
  AND refobjid = 'public.operator_action_receipts'::regclass;
BEGIN READ ONLY;
SET LOCAL row_security = off;
SELECT count(*) FROM public.operator_action_receipts;
ROLLBACK;
```

Require zero rows with complete visibility. A non-bypassing owner can
install the table yet see a filtered zero and get 42501 on insert before
the check. FORCE applies even to that owner. BYPASSRLS alone supplies no
SELECT. With `row_security = off`, a filtered query raises 42501 even on
an empty table. **Stop on incomplete visibility.** Never add grants, switch
roles mid-migration or disable protections to obtain a passing result.

### Decision rows behind the barrier

All UUIDs are nonzero when present. Each decision has a primary key `id`,
finite `decided_at`, `actor_kind` (user, agent or system), nonblank
`actor_subject`, optional full lowercase 40- or 64-hex `head_at_decision`
and a 32-byte `payload_fingerprint` at `fingerprint_version = 1`. Store no
raw payload, credentials, error prose or unstructured evidence.

- Resolve repository and optional `repository_id` solely via
  `runs.id = target_run_id`, even for an accountless target. Target deletion
  cascades to receipts subject to existing restrictions such as target-bound
  audit history. Stage and result UUIDs are historical snapshots without FKs.
- Deleting a referenced caller account or audit entry is restricted.
  Deleting a receipt leaves the append-only audit chain intact. Every row,
  **including a refusal**, requires `audit_entry_id` and a positive
  `audit_sequence` (plain nonunique bigint). For refusals this is an inert
  storage choice for decision provenance only.
- Only an authenticated accountless caller uses NULL `caller_account_id`.
  Keyed rows are unique on `(caller_account_id, idempotency_key)` with
  `NULLS NOT DISTINCT` across targets, repositories, verbs and dispositions.
  Unkeyed history may repeat. Preserve the existing `TrimSpace` result and
  0011 text equality and collation. Reject empty keys and 0134 edge
  whitespace. Keep internal spaces, case and punctuation without further
  normalization or a new length limit.
- The other indexes cover keyed `(idempotency_key, target_run_id)`, all
  `(target_run_id, id)`, expiry candidates by id (unkeyed **or** refused)
  and unique non-NULL dispatch attempts. Index membership alone never
  proves expiry.

| Verb and target | Accepted result | Only allowed refusal codes |
| --- | --- | --- |
| recover, run only | `pending` on a different new child or `running` on the target in place | `recovery_not_eligible` for failed mutable eligibility |
| retry, run and stage | `pending`, `awaiting_approval` or `awaiting_children` | `retry_not_applicable` for an ineligible transition, `delegation_condition_unmet` for an action-time authority failure |
| dispatch, run and stage | `dispatched` | `dispatch_not_admissible` for a state veto, `slot_waiter_expired` for expiry or terminal closure of an existing queued attempt |

Retry and dispatch require `target_stage_id`, which must be NULL for
recovery. Only accepted recovery has a `result_run_id`. Only dispatch can
be `queued`, with `result_state = queued` for the slot and no stage transition.
Refused rows have neither result field and exactly one matching code. All
other rows require a result state and NULL code. Accepted and queued dispatches
require a distinct `dispatch_attempt_id`. Only `slot_waiter_expired` retains
it on refusal. No other row carries one. This supplies no spawn claim or
ADR-173 protected dispatch identity.

Only accepted dispatch has `outcome = unknown`, `unknown_effect = runner_spawn`
and finite `unknown_since` at or after decision. Every other outcome is
`none` with both details NULL. The schema cannot record `observed` or
`failed` without a later design binding external evidence.

### Before lifting the barrier

These five codes exhaust 0137 and cover only part of the live routes.
Before [#6466](https://github.com/kuhlman-labs/fishhawk/issues/6466) or
[#6233](https://github.com/kuhlman-labs/fishhawk/issues/6233) enables
writes, inventory every branch and caller in
[ADR-164 D1](../../../docs/adr/164-operator-action-receipts-and-situation-read.md)
order. Authenticate, authorize and validate shape before lookup and
reservation, then evaluate mutable conditions and admission. Review at least
these branches.

- [Recovery](../server/recover.go) includes `recovery_unsupported`,
  `resume_unsupported_decomposed`, `invalid_state_transition`,
  `agent_token_forbidden` and `amendment_path_owned_by_sibling_slice`.
- [Retry](../server/retry.go) includes `delegation_not_configured` and
  operator-only override and acceptance reopen paths.
- [Dispatch](../server/host_dispatch.go) includes `dependency_not_satisfied`,
  `wave_not_integrated` and `acceptance_integration_incomplete`.

Classify by actual decision point and reason, never HTTP status or token
alone. Test a lossless mapping for every receiptable post-lookup state or
authority decision to a safe code, or first review and extend the constraint
and replay contract by forward migration. No catch-all. Require a
**same-transaction audit for every receipted refusal** or first review and
migrate the row shape. Authentication, initial authorization, missing or
malformed input, pre-lookup failures, replays, key conflicts, parked admission,
capacity, rate limits, availability and pre-decision server errors create no
new receipt. A queue lease differs from an admission refusal. Continuations
use the existing attempt.

For #6466 require a clean preflight and exclude competing installations
before creating protected state. An empty table cannot prove unused history.
Before writing, validate the exact audit ID and sequence, actor, stage, head,
result and stable target repository together under lock. Foreign keys and
row checks alone cannot establish those relationships.

- Under [ADR-175](../../../docs/adr/175-repository-start-keys-and-account-receipts.md),
  preserve repository-scoped start and legacy keys. Prevent a receipt and a
  legacy key from sharing the same repository and key. Serialize reservation,
  decision and expiry across both key scopes with every intersecting start,
  including scheduled and alert starts. Enforce authorized visibility in
  both database modes. Never infer key availability from filtered absence.
- Under [ADR-176](../../../docs/adr/176-recovery-receipt-writer-compatibility.md),
  fence incompatible writers, drain in-flight work and require externally
  proven admission and a durable compatibility floor across rollback,
  restart and restore.
- Under [ADR-177](../../../docs/adr/177-receipt-retention-clock-and-database-privileges.md)
  and [ADR-178](../../../docs/adr/178-receipt-cutover-timeouts.md) as amended
  by [ADR-179](../../../docs/adr/179-receipt-cutover-administrative-command.md), require
  independent history, single-use authorization, writer exclusion and atomic
  observation with continuous tracking. Prove acquisition and total blocking
  through physical release against separate deadlines. Require externally
  confirmed timing and uninterrupted tracking through attachment and expiry.
  Unknown history or an unresolved commit blocks use and repeat installation.

### 0137 waits and recovery

Both files use a transaction-local `pg_catalog, pg_temp` path and cap
**each lock acquisition** at 2,000 ms, preserving tighter positive limits
(including 750 ms). Up can wait for SHARE ROW EXCLUSIVE on the referenced
parents during FK installation, as with concurrent runs DML. Down first
needs ACCESS EXCLUSIVE on the receipt. While holding it, DROP can wait for
ACCESS EXCLUSIVE on **each of accounts, runs and audit_entries** to remove
parent triggers, even behind readers. Lock timeout gives 55P03. An earlier
inherited `statement_timeout` can win (57014). Local settings unwind on
success or error. No new deadline covers driver startup, advisory locking,
journal writes, commit, physical release or total elapsed time.

Stop promotion and save the first error, SQLSTATE, detail, release and Job
logs. Establish that the attempt ended. Check the durable journal and
actual schema separately on fresh connections. The driver commits the dirty
destination, sends the whole file in one transaction, then commits the clean
marker separately. The injected errors below distinguish those boundaries.

| Event | Journal | Durable state to verify |
| --- | --- | --- |
| No attempt reached the database | Unchanged | Original prefix and no outstanding work |
| Up body rolled back, including table or index collision (42P07), type collision (42710), ACL refusal (P0001), timeout or late SQL error (test 22012) | Dirty 137 | 136, no new objects, original defaults and any collision intact |
| Down body refused or rolled back, including missing table (42P01), visibility (42501), guard (P0001), dependent view (2BP01), timeout or error after DROP (test 22012) | Dirty 136 | 137 as found, including any drift, receipt and dependents if present |
| Clean journal INSERT failed after up committed (test 23514) | Dirty 137 | 137, empty protected table and FK triggers installed |
| Clean journal INSERT failed after down committed (test 23514) | Dirty 136 | 136, receipt objects and added triggers gone |
| Lost reply, uncertain commit or unknown phase | Unknown | Prove session completion and both durable outcomes before acting |

Both directions refuse a dirty journal without changing it. Never blindly
force a version, edit away evidence, replay direct SQL or weaken protection.
Discard broken fixtures. Only an authorized owner may reconcile the journal
to a separately proven prefix. Before deployment revert the integrated
change as a unit if needed. In production keep storage inert and compatible
writers in place for reviewed forward repair under
[ADR-006](../../../docs/adr/006-db-migration-tool.md).

### Disposable 0137 reversal

1. Exclude all other users and administration. As the trusted owner verify
   clean 137, the exact catalog, intact barrier, complete visibility, zero
   rows and no unexpected dependencies. Check relation **and column** edges
   by OID. In particular, an identity sequence (internal `i`) or an ordinary
   sequence OWNED BY `audit_sequence` (automatic `a`, even without a default)
   could disappear silently under RESTRICT. Both cause the unexpected
   dependency refusal and survive it.
2. Run `fishhawkd migrate down` once. The serialized step supplies exactly
   one dirty 136 row. Direct execution of
   [0137 down](migrations/0137_operator_action_receipts.down.sql)
   on clean 137 refuses with P0001 and leaves the journal unchanged. The
   marker does not authenticate the caller. Down holds the exclusive lock
   on the receipt from before inspection through DROP. It checks shape
   and unfiltered emptiness before the barrier, then RLS, policies, ACLs
   and dependencies. For attached 0137 constraints it matches local columns
   and, for foreign keys, the parent table, referenced ID and delete action.
   For indexes it checks key count as well as column order, uniqueness,
   NULL treatment and predicate. An included column cannot replace a key.
   It also permits verified row type and TOAST internals. DROP RESTRICT
   still rejects normal dependents.
3. Verify clean 136, absence of all 0137 additions and unchanged earlier
   catalog, data and seed xmin. Reapply with `fishhawkd migrate up` from the
   same 0137 release and [verify 0137](#verify-0137) again. Stop on drift.
