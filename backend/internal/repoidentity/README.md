# Offline repository identity backfill

[ADR-105](../../../docs/adr/105-repository-identity-forge-id.md) D1, D2 and D7
steps 1, 2 and 5 cover this package. `Run` previews every legacy row whose
`repository_id` is NULL. Only explicit apply (`--apply` on the daemon command)
can fill those links. Serving readers and writers still use the original text.
A link records **current evidence** and grants no access.

**Apply requires an offline maintenance window with quiescent writers.**
Arrange that window before inventory. The command neither stops services nor
runs migrations. Use an already authorized offline connection (superuser or
BYPASSRLS with the necessary table privileges) and a schema through `0133`.
Partial RLS visibility fails before inventory or forge requests.

## Inventory

The [registry](tables.go) orders parents before children. Each target has a
nullable UUID foreign key to `repositories.id`. Primary keys are UUIDs unless
marked bigint or text. A question mark marks nullable text. The account column
describes physical storage. “Forced” means ENABLE and FORCE RLS, “own” means
nullable `account_id` and “none” means no account column. All observation
clocks are `timestamptz`.

| Table | Migration | Primary key | Text | Account / RLS | Provider, scope or parent evidence | Observation clock |
|---|---|---|---|---|---|---|
| `runs` | 0001, 0005, 0024, 0036, 0054, 0076 | id | repo | own / forced | runner_kind, installation_ref and installation_id, independent of lineage | created_at at mint |
| `campaigns` | 0039, 0113 | id | repo | own / forced | only gitlab_ci identifies a provider | created_at at creation |
| `refinement_drafts` | 0046, 0110 | id | repo? | own / forced | unknown | created_at of revision |
| `refinement_filing_sessions` | 0048 | draft_id | repo | own / forced | own pinned target, check draft | created_at at first filing |
| `repo_acl_entries` | 0059 | id | repo | none / off | provider only | created_at of entry, checked_at refreshes |
| `decision_index` | 0088 | source_sequence bigint | repo | own / forced | required run_id | decided_at of event |
| `captain_read_watermarks` | 0089 | id | repo | own / forced | unknown | updated_at at latest advance |
| `crew_messages` | 0090, 0124 | sent_sequence bigint | repository | own / forced | exclusive repository anchor, default empty | sent_at at send |
| `user_report_cursors` | 0096 | id | repo | own / forced | unknown | updated_at of latest write, cursor_at bounds the scan |
| `alert_incidents` | 0099 | source_id, repo, fingerprint (all text) | repo | none / off | inherit run_id when present | first_seen_at of incident, claim can renew |
| `merge_candidate_queue_entries` | 0101 | id | repo | none / off | required run_id supplies account | enqueued_at of episode |
| `specialist_jobs` | 0103 | id | subject_repo? | own / off | unknown, ignore subject pointers | requested_at of request |
| `merge_queue_trains` | 0122 | id | repo | own / forced | unknown | created_at of base state |
| `merge_queue_verdicts` | 0122 | id | repo | own / forced | source_candidate_id only records provenance | recorded_at of latest upsert |
| `watch_seats` | 0123 | id | repository | own / forced | unknown, active and retired | attached_at of seat |
| `merge_base_occupancies` | 0126 | run_id | repo | own / off | required run_id | occupied_since retained across reclaims |
| `merge_windows` | 0127 | id | repo | own / off | positive installation_id means GitHub, NULL unknown | opened_at of window |
| `captain_requests` | 0128 | raised_sequence bigint | repository | own / forced | unknown | raised_at of event |
| `merge_queue_external_advances` | 0132 | id | repo | own / off | ignore attribution and window references | observed_at of advance |

Of 19 targets, 16 store an account and 12 force RLS (0055 and 0057 cover
the first four). The required link on `repository_names` is separate.
Credential authorization (`installations.project_path`), run-only children,
JSON, URLs and `audit_entries` stay outside the inventory.

## Proof for one key

1. Read candidates, bound parents, accounts, registrations, identities and
   all live and closed claims in one read-only repeatable-read snapshot. End
   the transaction before network I/O. A run's positive decimal ref or fallback
   positive installation number selects GitHub. NULL or empty refs without a
   positive number default to GitHub unless `gitlab_ci` selects GitLab.
   `gitlab:<id>` works even for local runs. Zero is unset only for the run
   number. Contradictions, negative numbers and noncanonical refs refuse the
   row. An invalid registration ref blocks collection for the batch.
2. Freeze HTTPS routes from installation API overrides or deployment defaults.
   Preserve the API prefix and lowercase authority including port. Only GitHub's
   exact `api.github.com` maps to `github.com`. Reject ambiguous API roots.
   `api.<slug>.ghe.com` remains unsupported pending #5328/#5329. Provider
   allowlists apply to overrides. A tenant can use only compatible registered
   routes in its partition. A local NULL account can also use explicit local
   GitHub scopes. Without hints, check every compatible provider and route,
   including configured deployment visibility for local rows.
3. Finish all GitHub installation lists (100 per page, at most 50 pages) and
   registered GitLab project reads by number before looking up remaining names.
   Group by lowercase spelling per relevant route. A GitHub list hit settles
   only that scope. An unlisted hit needs current App membership matching
   the installation and a fresh by-id check. A single numeric move supplies
   only the id for a fresh request on the frozen API. Never follow its authority.
   GitLab requires consistent path and numeric reads, same-origin moves and
   the registered project's exact authorized path and namespace. Visibility
   alone cannot prove ownership. A positive GitHub App discovery for an
   unknown installation competes with other matches for that spelling on
   compatible routes, even without a repository ID. It cannot authorize a
   binding. A discovery 404 supplies no competing match. Identity and
   membership reads require one bounded JSON document (8 MiB) and positive
   ids. Clients use 30-second timeouts. Work scales with distinct names
   times relevant scopes.
4. Require one consistent `(provider, forge_host, forge_repo_id)` with a
   canonical positive decimal repository or project id. If the fresh GitHub
   by-ID read contradicts a name or creation time, discard every candidate
   for that identity, including earlier list hits. Both returned names and
   the lookup alias still count against competing claims on the same provider
   and host. A contested current name blocks its aliases too. GitHub installation
   numbers select credentials. They do not identify repositories. Check
   observed, current and prior live names against competing ids and all
   recorded history. Refuse rows earlier than forge creation. A run child
   inherits the run's partition and hints and must agree on folded text,
   any physical account and the already bound or newly proven parent UUID.
   A filing can resolve with a NULL-repo draft but must respect existing
   draft pins and any bound identity.
5. Require a matching registered owner for tenant rows. A local row can link
   to a unique proven registration while retaining its NULL partition.
   A namespace move needs proof of the same identity within the same account,
   including proven local NULL to local NULL. A local move requires a physical
   or inherited NULL account and either a matching installation hint or a
   prior local record for that identity. ACL entries and unlinked incidents
   have no partition evidence for a move. Unknown prior ownership,
   conflicting proof and transfers cannot authorize a move. Only unambiguous
   registration proof in the same namespace can enrich a NULL observed owner.
   Never replace or clear a recorded owner, change prior partitions or adopt
   history.

## Apply and reporting

Recheck registrations after collection even for preview. Only a nonempty
accepted batch enters the five-minute repeatable-read write transaction.
With a five-second lock timeout, take SHARE on accounts then installations
and SHARE ROW EXCLUSIVE on repositories then repository_names before reading
the fresh snapshot. Recheck visibility, the entire registration and history
sets, versions, routes and proofs. Lock parents first, carrying forward any
new binding and returned version. Compare each typed key, NULL link, exact
spelling, clock, account, hints, anchors and `xmin` before binding. Require
one matching returned key. A link alone preserves operational clocks.

Only accepted rows drive writes. Each identity has one UUID and at most one
live spelling. Each provider, authority and folded name has at most one live
claim. Keep forge case and the original first observation on refresh. Close
only this identity's old live name. Record a previously unseen verified
redirect alias once, already superseded at observation time.

A conflict, lock timeout, drift or write failure rolls back the whole batch.
On **changed since read**, repeat inventory in an offline window with writers
quiescent. Recount NULL keys at the apply snapshot or in a fresh read after
rollback. Late keys are unobserved. Report absent keys separately with later
readback. If commit or readback is uncertain, inspect persisted bindings
before retrying. Never repeat a committed apply to recover lost output.

The report distinguishes planned and committed keys. It gives each unresolved
key a reason in priority order, starting with absent text (excluded), then
invalid hints or anchors, parent conflicts, unavailable evidence, no match or
ambiguity, insufficient ownership proof, and reuse or age. Excluded keys count
within unresolved totals. A name 404 can mean invisible. A failed listing,
mint or required id read leaves evidence incomplete for every dependent key.

| Exit | Meaning |
|---|---|
| 0 | Completed preview or apply, including ordinary residue. Without credentials preview only inventories. Explicit help also succeeds. |
| 1 | Configuration, preflight, source, transaction, readback or report failure, including apply without credentials. A failed scope can coexist with committed independent keys. Check commit status. |
| 2 | Usage error, including missing database configuration for a backfill. |

## Boundaries and rollback

[ADR-057 tenant isolation](../../../docs/adr/057-multi-tenancy-model-tenant-isolation.md)
and ADR-105 govern both offline tables. Both force RLS with no allow policies
or new reader grants. **#5329 must address scoped reads and policies before
use.** A historical FK carries no authority. Before downstream activation,
D5 still requires suspension and reconciliation, including ACL refresh,
captain and delegation reconfirmation and queue re-admission on owner change.

Observation timestamps, including zero-width redirected aliases, establish
**no prior validity window**. #5330 must address historical interpretation
before use. Mutable clocks, rebuilt projections, clock skew, missing redirects,
invisible names and endpoint changes can obscure age or reuse. `xmin` is
short-lived evidence. Locks cannot freeze a forge or reveal a registration
inserted and removed between snapshots.

For D7 step 5, stop invoking backfill and revert the binary to the prior
text-only release. Leave tables, nullable links, history and legacy text
intact. Never run a production down migration or automatically clear bindings.
An incorrect committed link needs operator-reviewed forward repair preserving
partitions and history. Reversal through 0133 is for disposable tests only.

## Generated projections

Full sqlc v1.31.1 generation on disposable exports before and after 0133
changed model output in 17 existing packages. Only four existing query
packages consume the added column. Their 24 projections and matching scans
append nullable `RepositoryID` (10 Run, 7 Campaign, 3 RefinementDraft,
2 RefinementFilingSession and 2 RepoAclEntry). The new [db](db/) package
uses the full generated output. Leave unused models and unrelated drift alone.

Preserve the checked-in projections when transposing those deltas. All ten
Run and three draft scans include `account_id`. Only GetCampaign and
ListCampaigns include it among the seven campaign scans. Both creates,
idempotency lookup, lock and state update omit it, as do filing-session
create and get. Inventory reads physical columns directly. Expanded queries
require schema 0133, and serving domain mappers ignore the new UUID.
