# Offline ADR clause reader

`adrclause` reads repository evidence for the [ADR-120 A2](../../../docs/adr/120-decision-record-scaling.md)
pilot. A declaration, a matching hash or a unique citation establishes no
approval or coverage. [#6341](https://github.com/kuhlman-labs/fishhawk/issues/6341)
owns approval, cross-record validation and projection.

## Reading one revision

- `ParseDeclaration(raw)` keeps a private copy of the original bytes and
  checks the closed [v1 declaration](../../../docs/spec/adr-clauses-v1.md),
  including decoded keys, local IDs, rule qualifiers and globs. An explicit
  empty inventory is valid. The parser does not resolve external targets.
- `Declaration.Match(path)` takes one concrete repository path. It intersects
  positive scope with each clause's paths and returns the matching IDs.
  Exclusions apply only outside positive scope. A glob error is returned to
  the caller.
- `Load(ctx, resolver, req)` uses the [repodoc](../repodoc/README.md)
  repository, credentials, admission commit and declared index path.
  Provide a 40-hex commit in `BaseRef`. A branch never triggers a lookup.
  The reader checks wire shape and runs [ParseIndex](../decisionrecord/README.md)
  on the same untruncated bytes. A failed index ends enumeration. Otherwise
  every indexed path and every `clauses/<digits>.json` beside the index is
  read in index order. All ID digits survive. Each physical path has one
  cached result, including errors. Cancellation stops further fetches. If it
  interrupts enumeration, the archive retains completed records and reports
  `archive_unreadable` against the index path.

For example, mount the [example archive](../../../docs/spec/examples/adr-clauses-v1/)
at `policy/log/` as in `TestArchiveReads`. The declaration for ADR-003 is
`policy/log/clauses/003.json`. Matching `src/db.go` selects `ADR-003.pack`.
The literal under Decision → Amendment is on line 24 of `003-pack.md`.

## Interpreting the result

Inspect file states and findings independently. A missing, inaccessible or
nil fetch is `Absent`. An absent sidecar leaves `declaration_absent`, a nil
declaration and no selectors. A transport error is `Unreadable`, zero bytes
are `Empty`, and invalid syntax or a mismatched record ID is `Malformed`.
A local failure leaves the other reads intact. `Record.Valid` describes local
structure and selector validity. It can be true on a disputed source.

`Source.Raw`, `Region` and the original metadata lines retain their spelling
and line endings. For [ADR-113 D3](../../../docs/adr/113-forge-verified-adr-ratification.md),
`RegionSHA256` covers the body after the H1 separator, with CRLF converted
to LF, trailing document whitespace removed and one final LF. Index and
front matter retain both directions of each link. Strict body fields are
compared separately with both copies. A different order is reported apart
from conflicting values. Legacy silence and imperfect entries cannot
disprove links. Readable members survive malformed or repeated entries
with their spans and uncertainty.

`Decision` records the bounded reading of Decision prose. `Status` also
requires corroborating labels, allowing a supported later supersession.
An explicit leading acceptance can have a long attribution. The contrary
vote scan considers up to 12 prefix tokens, a three-token target and eight
trailing tokens. Negated, hypothetical, interrogative and conditional votes
provide no confirmation. A withdrawal, hedge or unclear voice can dispute
acceptance without establishing rejection. A disagreement between votes
leaves both fields unknown with `decision_conflict` and `status_uncertain`.
A label disagreement preserves the readable Decision. Check the separate
conflict and incomplete cause sets even when literals resolve.

Only inference joins soft wraps. Literal selection counts overlapping byte
matches across all contiguous sections with the full heading path below H1.
Unfenced, column-zero headings through H6 delimit sections. Fenced text stays
literal. A single occurrence yields the record and clause IDs, path, pinned
revision, headings, quotation and inclusive one-based source lines. A missing
or ambiguous selector has no citation and leaves independent citations intact.

## Checks

Run from the repository root.

```sh
scripts/test single -count=1 ./backend/internal/adrclause/
scripts/test single -count=1 -run '^Test(DecisionAlternatives|ConditionalAcceptance|VoteBoundaries)$' ./backend/internal/adrclause/
scripts/test single -count=1 -v -run '^TestLegacyArchive$' ./backend/internal/adrclause/
```

`TestLegacyArchive` checks the current index, source bytes, absent sidecars,
named legacy alternatives, metadata and hash controls. It logs counts and
uncertain accepted IDs. To compare revisions, supply each archived
`docs/adr/` tree to the same reader in an isolated copy. Compare by ID,
including reads, paths, original bytes, body hashes, metadata, both link
directions, labels, decisions, statuses and cause sets.
