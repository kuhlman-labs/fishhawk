# ADR topic map `adr-topics-v1`

[ADR-120 D2](../adr/120-decision-record-scaling.md) lets a repository
classify decision records without changing their front matter or index entries.
Look for `topics.json` in the directory of the declared index. For example,
`governance/decisions/index.json` pairs with `governance/decisions/topics.json`.
An absent file means no topics (the product default). A present, invalid map
fails closed.

**Integration status.** The [#5033](https://github.com/kuhlman-labs/fishhawk/issues/5033)
foundation parses and validates maps. The parser, touched set, selection and
Go/script parity tests have no production prompt entry point. Adding a map
does not change reviewer input. The later D1–D3 integration will read the
map at the admission revision, attribute it and render excerpts.

## Example

For a repository whose index contains just ADR-001 and ADR-002, a change to
`cli/main.go` touches both topics. Only ADR-001 qualifies through them.

```json
{
  "schema_version": "adr-topics-v1",
  "topics": [
    {"name": "commands", "paths": ["cli/**"], "records": ["ADR-001"]},
    {"name": "interfaces", "paths": ["cli/**", "api/**"], "records": ["ADR-001"]}
  ],
  "standing": ["ADR-002"]
}
```

## Fields

The [canonical schema](adr-topics-v1.schema.json) requires every field below
and closes both objects to additional keys. Arrays may be empty except for
`paths`. No budget, coverage cutoff or pin list belongs in the map.

| Field | Meaning |
|---|---|
| `schema_version` | The literal string `adr-topics-v1`. |
| `topics` | Array of topic objects. Their names define the entire vocabulary. |
| `topics[].name` | Unique topic name matching `^[a-z0-9][a-z0-9-]*$`. |
| `topics[].paths` | One or more non-empty path globs. Any matching glob touches the topic. |
| `topics[].records` | Array of distinct index ids. An id may occur in several topics. |
| `standing` | Array of distinct index ids for standing excerpts. Listing an id here alone neither touches a topic nor selects the record. |

Both id lists use `^ADR-[0-9]{3,}$`. Match the entire decoded name or id
using ASCII ranges. A trailing newline and non-ASCII digits fail.

## Shared validation contract

`decisionrecord.ParseTopics` enforces the format in Go.
`TestTopicsSchemaParity` reads the canonical file directly, so
`scripts/sync-schemas` recognizes it without creating an embedded mirror.
Schema validation alone cannot check the original tokens, glob syntax, name
uniqueness or references. The Go parser and `scripts/check-adr` share the
following rules.

### First shape error

Report **exactly one** `C-topics-shape` error for a malformed map. Stop at
the first shape failure in token/document order. Do no semantic walk after
that failure. This exception to reporting every violation applies only to
topic shape. It does not suppress record, index or Records-table diagnostics.

1. Require strict UTF-8 without a BOM and exactly one JSON document. Reject
   syntax errors, trailing data and non-JSON constants (`NaN`, `Infinity`,
   `-Infinity`). Reject U+FFFD and unpaired surrogates in decoded keys and
   strings. A valid escaped surrogate pair decodes to one scalar and is allowed.
2. Visit object members in input order and arrays by increasing index. Compare
   decoded keys exactly, with no case folding, Unicode folding or normalization.
   Reject unknown and duplicate keys as encountered. For example, `Standing`
   or `ſtanding` in place of `standing` is an unknown root key. A second
   `"stand\u0069ng"` after `"standing"` is a duplicate. Each gives one shape
   error at `""`. Check missing required keys only at object close, in the
   schema's required order. An invalid first topic name wins at
   `"/topics/0/name"` even if a later token is malformed or the document
   has trailing data.
3. Check types at the value, including array elements. Reject unexpected
   containers, nulls, booleans and numbers. Preserve number tokens as
   non-string values without converting digits, so even a 4,301-digit integer
   in the first name fails at `"/topics/0/name"`. Use Go `UseNumber` and
   Python `parse_int` and `parse_float` callbacks. Python must catch
   `ValueError` (including `parse_constant` rejection) and `RecursionError`
   as shape failures without a traceback.
4. Shape also includes the version, name and id grammars, repeated topic
   names, an empty `paths` array and repeated ids within one list. Report
   the first repeated occurrence. An empty **string** in `paths` belongs to
   the glob check below.

### Checks after shape succeeds

For a well-shaped map, `scripts/check-adr` reports **all** violations across
all three classes, even when a different class also fails.

| Class | Check | Location |
|---|---|---|
| `C-topics-glob` | Every glob must be non-empty and pass `spec.Predicate.Validate` (`doublestar.ValidatePattern` with `/` separator). | `/topics/i/paths/j` |
| `C-topics-ref` | Every id must name a record in the declared index. Go checks this in `ValidateTopics`. | `/topics/i/records/j` or `/standing/j` |
| `C-topics-coverage` | With a map present, every record numbered ADR-121 or higher must have non-empty `applies_to` or belong to at least one topic. Standing alone does not count. | The map root `""`, with each uncovered id in the detail. |

The script tracks the doublestar version resolved by `go.work` (v4.10.7).
`TestCheckADRTopicsParity_Globs` compares it with the workspace predicate.

Coverage is a repository lint rule only. Go's `Uncovered` takes the cutoff
as an argument and returns uncovered ids in index order. Coverage never
refuses admission. The script checks the map after the table comparison if
records and index passed, even if the table failed. Without a map, output
is unchanged. `--write-index` ignores the map.

### Diagnostics

Use quoted RFC 6901 JSON pointers. The root, syntax errors and invalid byte
encoding use `""`. Key errors point to the containing object, for example
`"/topics/0"`. Value errors point to the field or zero-based array element,
including a forbidden code point in a decoded string. Escape `~` as `~0` and
`/` as `~1` within pointer segments. Keep each diagnostic to one bounded
line. Quote and escape input in the detail, limiting the length of quoted
values. For type errors the script shows the rejected scalar (up to 80
characters before escaping, with `...` on truncation) or the container
kind. It preserves numeric spelling and uses JSON literals for booleans
and null. Strings use JSON quoting with ASCII escaping, for example

```text
check-adr: docs/adr/topics.json: [C-topics-shape] at "": unknown key "Standing"
```

## Matching and D2 ranking

`TouchTopics` counts **distinct change paths** matched by `spec.Predicate.Match`
per topic. Duplicate paths and overlapping globs never inflate the count.
Omit topics with zero matches. A match error fails the entire operation
(`C-topics-glob`). Use `NoTopics()` for absence. A nil map is invalid.

1. Keep the path membership of [`Select`](../../backend/internal/decisionrecord/README.md#selection-and-ranking-select),
   including transitive successors and amendments. Empty `applies_to` prevents
   a direct path match only. A record reached both ways remains path-kind.
2. Each other id listed by a touched topic is a topic root. Follow successors
   and amendments transitively from these roots too. Select each id once.
   Preserve path `MatchedPaths` and `RankPaths`. Derive `Via` and `AmendsVia`
   from the full union, so even a path match can gain links. With an empty
   touched set, `SelectWithTopics` returns the exact `Select` matches in order.
3. A topic-kind record inherits the most specific topic among **all** roots
   reaching it, including itself if it is a root. As in `TopicOf`, choose the
   fewest matched paths (`TopicPaths`), then the lexically smallest topic name.
   For example, if `interfaces` matches two paths and `commands` one, distinct
   roots in those topics give their shared successor `commands` and count 1,
   even if the `interfaces` root was visited first. The same applies when the
   `commands` root reaches the `interfaces` root itself.
4. Rank path before topic, then accepted before all other statuses. Within
   those groups use descending `RankPaths` for path matches and ascending
   `TopicPaths` for topic matches. Break ties by newer record (higher numeric
   id), then id ascending.
5. **A1 exception across match kinds.** Apply `placeAmendmentsAfterAmended`
   after sorting. An amendment follows the selected records it amends, even
   when a path-matched amendment would otherwise outrank a topic-matched
   record it amends. Assign one-based ranks after placement.
