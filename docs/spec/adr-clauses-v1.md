# ADR clause declarations (`adr-clauses-v1`)

This opt-in, offline pilot describes one record's governing clauses under
[ADR-120 A2](../adr/120-decision-record-scaling.md) and
[ADR-170](https://github.com/kuhlman-labs/fishhawk/issues/6354)
([ratification receipt](https://github.com/kuhlman-labs/fishhawk/issues/6354#issuecomment-7672984634)).
It changes no reviewer inputs. Every field is non-executable **repository
demand** under [ADR-161 D1 and D7](../configuration-ownership.md#repository-documents).

## Location and identity

Read `clauses/<digits>.json` beside the repository's declared decision index
at the same pinned commit. For example, ADR-0001 in `policy/log/index.json`
uses `policy/log/clauses/0001.json`. Preserve all digits, including leading
zeros. Neither the index nor the record carries the clause inventory.

The [canonical schema](adr-clauses-v1.schema.json) uses Draft 2020-12.
`TestDeclarationSchema` reads it directly. `scripts/sync-schemas` makes no
mirror. Schema validation alone cannot check tokens, glob syntax, ownership,
unique IDs across arrays or target resolution.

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
  whitespace and formatting. A missing or ambiguous quote leaves that
  clause `INCOMPLETE`.
- A relationship requires `id`, `kind` (`amends`, `supersedes` or
  `incorporates`), `from` (a local clause ID) and `to` (a clause ID).
  Declare it once at its source. Resolve references and derive both lookup
  directions across the archive. A record link alone identifies no clause.
- A deviation requires `id`, `affected` (one or more clause IDs),
  `owner_issue` (a positive integer issue number in this repository) and
  `closure_check` (a nonblank check name). Multiple deviations can share an
  issue. The rule remains in force. Only a verified pass of the named
  check at the evaluated artifact revision resolves the deviation. A failed
  check leaves it unresolved. Missing evidence leaves resolution alone
  `INCOMPLETE`. Issue text and closure cannot establish or resolve it.

## Scope and evidence

Use nonempty repository-relative globs with `spec.Predicate.Validate` and
`Match`. For each concrete path, a match in any scope glob takes precedence
over exclusions. A clause applies only if one of its own globs also matches
that same path. A positive scope can declare an empty inventory. Empty scope
requires at least one exclusion and empty clauses, relationships and deviations.
Neither discovery globs nor topics extend this coverage.

Parsing grants no authority. Keep the exact declaration bytes for SHA-256,
including whitespace, exclusions and empty sets. Manual approval requires
independent authenticated evidence binding the repository, record, source
issue, [ADR-113 D3](../adr/113-forge-verified-adr-ratification.md) region hash and complete
declaration. Source approval, issue roles and product evidence cannot
establish declaration authority. No receipt, approval flag or resolution
belongs in the document.

Account for every indexed record, including legacy records and incoming
changes. Absent, unreadable, malformed or unapproved declarations grant no
coverage. Report uncovered paths as `unmapped` and dependent conclusions as
`INCOMPLETE`. A known incoming change still needs an explanation even with
an explicit empty relationship list. Preserve source facts over conflicting
copies and report `CONFLICT` independently of missing evidence.

## Example

Mount the [synthetic archive](examples/adr-clauses-v1/index.json) at
`policy/log` in `forge.example/orchard/archive`. The older rules in
`002-legacy.md` require one file per record and preservation of timestamps.
For `src/db.go`, ADR-003 declares an amendment to store, incorporates
format and replaces only the one-file rule. ADR-002.keep remains independent.
Like ADR-002, `004-tools.md` lacks the D3 metadata line present in
`003-pack.md`. ADR-004's declaration covers tools and excludes `src/**` as a
residual scope. These files contain no approval evidence.

```sh
check-jsonschema --schemafile docs/spec/adr-clauses-v1.schema.json docs/spec/examples/adr-clauses-v1/clauses/*.json
```
