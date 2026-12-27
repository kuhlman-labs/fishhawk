# ADR clause declarations (`adr-clauses-v1`)

[ADR-120 A2](../adr/120-decision-record-scaling.md#amendment-a2--finding-governing-clauses-by-subsystem-6231)
limits this offline pilot to evidence for interactive lookup. The source
prevails over a conflicting declaration. Withhold only conclusions that
depend on disputed or missing evidence. A hash, label, selector, candidate
declaration or unverified comment alone confers no authority. Reviewer inputs stay unchanged.

Every field is non-executable **repository demand** under
[ADR-161 D1 and D7](../configuration-ownership.md#repository-documents).
The parser belongs to the Apache core under
[ADR-013](../adr/013-apache-bsl-enterprise-boundary.md). This pilot changes
no license or protocol. For reference, [#6354](https://github.com/kuhlman-labs/fishhawk/issues/6354)
records the ratified ADR-170 option 2 pending transcription.

## Location and identity

Read `clauses/<digits>.json` beside the repository's declared decision index
at the same pinned commit. For example, ADR-0001 in `policy/log/index.json`
uses `policy/log/clauses/0001.json`. Preserve all digits, including leading
zeros. Neither the index nor the record carries the clause inventory.

The [canonical schema](adr-clauses-v1.schema.json) uses Draft 2020-12.
`TestDeclarationSchema` reads it directly. `scripts/sync-schemas` makes no
mirror. The site generator has no consumer for this schema. Schema validation
alone cannot check duplicate keys, glob syntax, ownership, unique IDs across
arrays or target resolution.

`adrclause.ParseDeclaration` requires one UTF-8 JSON object. Compare decoded
member names exactly. Reject duplicates even across escape spellings, aliases,
unknown keys, missing fields, nulls, invalid UTF-8, unpaired surrogates, U+FFFD
and trailing data. All objects are closed. All lists are explicit arrays.
A nonblank string contains at least one character outside Unicode whitespace.
Preserve text exactly, including indentation.

| Required field | Meaning |
|---|---|
| `schema_version` | The string `adr-clauses-v1`. |
| `adr_id` | The indexed record ID matching `^ADR-[0-9]{3,}$`. |
| `scope` | Positive path globs for this inventory. |
| `clauses` | Rules and their conditions and exceptions. |
| `relationships` | Directed links, including an explicit `[]` when there are none. |
| `exclusions` | Path globs covering only the residual area outside positive scope. |
| `deviations` | Tracked departures from named clauses. |

Authors assign stable IDs matching `^ADR-[0-9]{3,}\.[a-z0-9][a-z0-9-]*$`.
The record prefix of each definition must equal `adr_id`. IDs are unique
across all three kinds of entry. Keep them independent of order, title,
heading and text. Use the full ID for every reference, including local ones.

## Entries

- A clause requires `id`, `kind`, `paths`, `heading_path`, `quote` and
  `qualifies`. A `rule` has `qualifies: []`. A `condition` or `exception`
  names one or more rules in this record in `qualifies`. Use one or more
  path globs. The selector comprises a nonempty array of nonblank heading
  texts below the record H1 and a nonblank literal quotation. Require exactly
  one occurrence under that full heading path, retaining list markers,
  whitespace and formatting.
- A relationship requires `id`, `kind` (`amends`, `supersedes` or
  `incorporates`), `from` (a local clause ID) and `to` (a clause ID).
  Declare it once at its source. A record link alone identifies no clause.
- A deviation requires `id`, `affected` (one or more clause IDs),
  `owner_issue` (a positive integer issue number in this repository) and
  `closure_check` (a nonblank check name). Multiple deviations can share an
  issue. Issue text and closure cannot establish or resolve a deviation.
  The reader never executes a check.

The parser checks the number of `qualifies` entries and the exact record
prefix of each reference there and in `from`. A rule may follow its
qualifiers. `adrclause.Validate` indexes all definitions before
checking reference ownership, existence and kind. It rejects self-links and
duplicate relationship triples and derives both directions from each
resolved, compatible link.

## Scope and evidence

Use nonblank repository-relative globs with `spec.Predicate.Validate` and
`Match`. For each concrete path, a match in any scope glob takes precedence
over exclusions. A clause applies only if one of its own globs also matches
that same path. A positive scope can declare an empty inventory. Empty scope
requires at least one exclusion and empty clauses, relationships and deviations.
Neither discovery globs nor topics extend this coverage.

`ParseDeclaration` keeps a private copy of the complete input, including
whitespace, exclusions and empty sets. `Declaration.Match` reports path
matches against that inventory. Neither operation establishes approval or
governing coverage. No receipt, approval flag or resolution belongs in the
document.

## Offline validation

`adrclause.Check(ctx, resolver, query, provider)` loads one pinned archive,
validates it and verifies authority once for all distinct concrete paths.
Supply the declared index at an admission commit, independent repository
identity, snapshot instant and evaluated artifact revision. One independent
snapshot supplies declaration approvals, deviation checks and optional
issue-body evidence. A failed snapshot or archive identity check leaves
the original gaps and supplies no usable observations. Preserve the
archive, structural report and authority results separately from the view
on each path. See the [package guide](../../backend/internal/adrclause/README.md)
for the Decision evidence rules, history limits and diagnostics.

Only explicit Captain approval of the [exact v1 digest](adr-clause-approval-v1.md)
can authorize the declaration. Require an independent authenticated
snapshot of preimages, applicable comment histories and contemporaneous
ownership and seat evidence. Verify statements on their source issues
and manifests on the independently designated batch issue. Reconcile
withdrawals and replacements against live predecessors there. No product
statement, issue role or caller assertion supplies missing authority.
The offline pilot has only a synthetic test provider.

Loss of declaration bytes prevents an exact match. Independently proven
conflicts between current statements survive that loss. A fork establishes
competition with an independent approval only if every feasible outcome
retains a distinct current member. A possible later retirement can leave
the order unresolved. Neither conflict nor uncertainty grants approval.

Account for every indexed record, including older records and possible
incoming changes outside the selected paths. Only a structurally valid
and manually approved inventory or residual exclusion earns coverage.
An interrupted enumeration or missing evidence leaves explicit gaps.
An absent sidecar always leaves `missing_exact` and `unmapped`. Neither
legacy silence nor an incomplete view proves that no rule applies.

Keep `CONFLICT` for disagreements and `INCOMPLETE` for missing evidence
independently, with original causes. Body evidence prevails over conflicting
copies. A confirmed proposed or rejected source cannot displace a rule.
Stale proof cannot establish inactivity by deleting a declaration.
Withhold conclusions that depend on uncertain or superseded sources,
unexplained incoming changes, cycles or unavailable dependencies.
Retain independent rules and literal citations. Amendments apply alongside
rules. Supersession displaces only its proven target. Incorporation makes
the incorporating clause depend on its target.

### Deviation resolution

Show each valid approved deviation once per affected matching clause.
Keep the evaluated artifact revision unchanged on the result and each
deviation. The citation retains the archive commit.

Only the same independent snapshot can supply check observations. Require
a verified result attested current at the snapshot instant (`AsOf`),
an exact live statement member for the declaring ADR, the full deviation
ID, the exact check name and a byte-for-byte match to the artifact
revision. The check may have run earlier. Check names are inert. Shared
owners, issue closure and declaration text supply no verdict.

Count repeated results once. A pass alone gives `resolved` and a failure
alone gives `unresolved`, both without gaps. Opposing verified results
leave the status empty with conflict `check_conflict`. No qualifying result
leaves it empty with incomplete `missing_check`. A blank revision, invalid
UTF-8 or U+FFFD also leaves `missing_artifact_revision` even if the
observation repeats those bytes. Key these reasons by deviation ID.
They affect only resolution. The rule, citation and coverage stand
independently.

### Issue-body rulings

Under [ADR-120 A2 items 4–5](../adr/120-decision-record-scaling.md#amendment-a2--finding-governing-clauses-by-subsystem-6231),
`Query.Rulings` selects decision IDs on one bound issue URL.
`Result.Rulings` labels issue-body citations separately from ADR clauses.
These are offline query and result fields. All v1 declaration, statement
and manifest encodings stay unchanged.

Verify the dated Constraints block, any required option and the exact
current placement through the observed body revision. Require independent
proof that the actor was the Captain at placement or held an express,
ratified grant to record Captain rulings then. Check the grant against
the current approved governing clause and its restrictions on this path.
An approval comment alone cannot establish authorship. A copy or restoration
requires fresh proof. If provenance is missing, show local `INCOMPLETE`
and request verification of that decision on its originating issue.

Use a column-one heading such as `## Constraints (Captain D89 C, 2026-12-11)`
and visible prose. Keep original half-open bytes and inclusive one-based
lines. A list retains its content column across blanks and breaks. A
dedented fence belongs to the continuing parent or root. Rejected
backtick openers remain inline, so comments still mask selections,
claims and scope text.

Require one uninterrupted unchanged history from act to current revision.
Each edit asserts adjacency. Compare matching verified fragments against
the proven order even when their own history fails. A changed forward
span gives `placement_changed`. Reversals, unchanged shortcuts, competing
successors and competing predecessors after the act give `history_mismatch`.
A distinct nonblank outside predecessor into the act itself neither
proves nor refutes placement, including at a current act. Never assemble
a proof from partial histories.

Reconcile the full option sets and literal selections for the same current
occurrence and event before crediting a placement. Reconcile shared passages
across both scope fields before intersecting block and claim limits on a
path. Compare all verified peers before filtering the result by decision.
Different alternative sets for one question withhold dependent claims.
Only comparable answers can establish opposition. Retain the governing
ADR citation and `CONFLICT` when it overrides an opposing claim. If equally
governing ADRs disagree, or opposing peers lack a deciding ADR, cite both
sides and withhold the disputed conclusion. Preserve independent claims
and any simultaneous `INCOMPLETE`. Rulings cannot amend records, extend to
another issue, change rule coverage or resolve deviations. See the
[worked examples and verification steps](../../backend/internal/adrclause/docs/rulings.md).
`TestCheckRulings` builds D89 C and D117 B privately on issues 302 and
301. An explicitly empty comparison can support a claim even with
incomplete rule coverage. Missing comparison evidence cannot.

## Example

Mount the [synthetic archive](examples/adr-clauses-v1/index.json) at
`policy/log` in `forge.example/orchard/archive`. The older rules in
`002-legacy.md` require one file per record and preservation of timestamps.
For `src/db.go`, ADR-003 declares an amendment to store, incorporates
format and replaces only the one-file rule. ADR-002.keep remains independent.
Like ADR-002, `004-tools.md` lacks the D3 metadata line present in
`003-pack.md`. ADR-004's declaration covers tools and excludes `src/**` as a
residual scope. ADR-001 tracks two deviations against issue 201. The
synthetic `import` check covers persisted imports and the synthetic `retry`
check covers queued writes. These files contain no approvals or results.

With the independent synthetic approvals in `TestPortableProjection`,
`src/db.go` has complete rule coverage and seven citations, including
both store qualifiers and the displaced legacy rule. Without check
observations both statuses are empty, each with its own `missing_check`.
In `TestCheckSnapshot`, a synthetic pass resolves import and a synthetic
failure leaves retry unresolved. On `tools/report` only ADR-004.inspect
governs. ADR-001 through ADR-003 remain unmapped.

```sh
check-jsonschema --schemafile docs/spec/adr-clauses-v1.schema.json docs/spec/examples/adr-clauses-v1/clauses/*.json
```
