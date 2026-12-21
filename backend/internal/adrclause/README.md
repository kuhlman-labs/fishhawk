# Offline ADR clause reader

`adrclause` reads repository evidence for the [ADR-120 A2](../../../docs/adr/120-decision-record-scaling.md)
pilot for interactive lookup. The source prevails over a conflicting
declaration. Withhold only conclusions that depend on missing or disputed
evidence. Hashes, labels, selectors, declarations and comments grant no
authority. This Apache core package follows [ADR-013](../../../docs/adr/013-apache-bsl-enterprise-boundary.md)
and changes no license, protocol or reviewer input.
[#6354](https://github.com/kuhlman-labs/fishhawk/issues/6354) tracks ADR-170
pending transcription. [#6341](https://github.com/kuhlman-labs/fishhawk/issues/6341)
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
declaration and no selectors. Its coverage remains unmapped. A transport error is `Unreadable`, zero bytes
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

Only inference joins soft wraps. Literal selection counts overlapping byte
matches across all contiguous sections with the full heading path below H1.
Unfenced, column-zero headings through H6 delimit sections. Fenced text stays
literal. A single occurrence yields the record and clause IDs, path, pinned
revision, headings, quotation and inclusive one-based source lines. A missing
or ambiguous selector has no citation and leaves independent citations intact.

## Decision evidence

`Observations` is in file order. Each entry gives the path, heading ancestry,
original inclusive lines, statement form with soft wraps joined, disposition
and any named successor. The symbols below refer to the explicit dispositions
accepted (A), rejected (R), proposed (P), superseded (S), and unsupported
(`unknown`, U). Ø emits nothing. Look at the observations even when both
result fields are unknown.

### Positions and boundaries

1. Read a whole Decision at the start of an ATX title or after a slash,
   ignoring case, until a same-or-higher heading. This includes nested,
   addendum and dated decisions. Ignore the exact undated Decision summary
   before the first Context. A nested Decision starts its own region.
   Dated decisions survive a later Context. Plural Decisions,
   preamble status and incidental mentions supply no evidence. This rule
   is independent of prompt excerpts and the archive acceptance-word gate.
2. Outcome, Vote, Review, Verdict, Result and Update headings, optionally
   prefixed by Final, and Final decision designate outcome slots through
   their descendants. Plain Decision opens ordinary prose. A label from
   this set or Decision can also introduce a heading payload, an inline
   payload or the next adjacent unit. Labels may nest, include a
   parenthesized annotation and use colon or period inside or outside
   bold. Closed bold plus whitespace and standalone labels also work.
   A label alone emits nothing. A styled subject stays with its payload.
   A dated heading opens ordinary prose. An annotated vote heading with
   no payload binds just the adjacent unit.
3. For inference, trim horizontal edges, join wraps with one space and
   allow paired bold emphasis. A visible item starts a unit even when
   indented. Recognize `-`, `+`, `*` or digits followed by `.` or `)`,
   then a space or tab. Even an empty item starts a boundary and cannot
   supply a vote label. Tabs advance to the next four-column stop.
   Unlabelled items, including their continuation lines, cannot affirm.
   Flush before a heading, blank, quote, fence, item, structural label,
   choice, bold rejection marker or EOF.
   A blank, quote, fence or heading breaks adjacency. A period, exclamation
   or semicolon followed by whitespace or end after emphasis ends a
   statement. A question also ends it and cannot confirm. Examine later
   statements independently. Keep qualifications attached across commas,
   colons, dashes and wraps. Balanced parentheses and internal punctuation
   in IDs, dates and decimals do not split a statement.
4. Ignore paired straight and curly quotations, inline code, block quotes,
   backtick and tilde fences, whole-line single italic placeholders,
   Example, Examples and Sample sections and example-labelled statements,
   including “For example,”. A fence closes with the same character,
   at least the opening length and no info string. An unclosed fence
   lasts to EOF. Opaque-only slots yield Ø.
5. Resolve equal-width backtick runs before quotations. A straight single
   quote can open at the start or after whitespace or `(`. Preserve wraps
   without intervening item markers. A closer on a later item never pairs
   back across that marker. In prose, a span ending on a non-item line
   can hide apparent list lines. Within a list, both the intervening
   markers and the non-item closing line must be deeper than the owning
   marker. A peer or outdent wins. Unmatched delimiters stay literal.
   Keep the text outside each pair and the original citation boundaries.

For example, in the following item only the last rejection is evidence.
Moving the closing line to column zero exposes both rejections.

```md
- Example: “A.
  - Rejected.
  B.”
- Rejected.
```

### Explicit forms

| Evidence | Recognized statement start and end |
| --- | --- |
| A | Accepted, Approved, Approved as drafted, Ratified, Decided, Adopted, Recorded D, Adopt option K or Accepted for PATH. Require a hard end, end of unit, colon or spaced em dash before design detail. K is alphanumeric. PATH is a relative token of nonempty slash-separated components using letters, digits, dot, underscore or hyphen. |
| A extensions | Past markers allow a valid YYYY-MM-DD date D, (D), (D, attribution), (date not stated) or a nonempty by-attribution. A date can precede a parenthesized note or “, ratified …”. Recorded requires D and allows “after …”. Option adoption permits a parenthesized description and “with …” or “, with …”. An unsupported comma continuation after any of these date, note or option forms leaves U even after a separate A. |
| R | Rejected, optionally D or on D, then a hard end. Directly under Decision or in a slot, a colon, spaced hyphen, en dash, em dash or “because” can introduce a nonempty reason subject to the option and qualification rules. A complete standalone rejection also binds in nested sections. |
| P | Proposed with a hard end. |
| S | Superseded, optionally by a different whole ADR ID, then hard end or a parenthesized note followed by hard end or colon. “This ADR” or the current ID with is or was may precede S. Outgoing supersedes supplies no S. |
| U | A question or attached if, unless, whether, provided, assuming, subject to, contingent on, pending, conditionally, hypothetically, provisionally, reportedly, possibly, only when, but, except, not yet accepted or not yet approved withholds a vote. Check through the end including attribution and design. A new outcome label cannot be part of attribution. |
| Fallback | Every other nonempty, nonopaque slot payload is U. In ordinary prose a design such as “Accepted inputs” or Recorded without D has no affirmative force. Absence and ordinary prose without an alert yield Ø. |

Ordinary alerts only produce U. Check leading Rejected, Vetoed, Withdrawn,
Rescinded, Revoked, Reversed, Superseded, Overturned or Retracted, including
after a styled detail, standalone Deferred or Withdrawal, and qualified
apparent votes. Also check for a reversal in a vote's paragraph or item,
or together with a marker in one statement. A matched disposition is not
itself a reversal. A reversal attached to an explicit affirmative adds
U alongside A, including in a slot. Compare whole tokens, retaining Unicode letters, digits,
marks, underscores, hyphens, slashes, internal dots and apostrophes.

- Markers include the exact current ID, this/the/our/that plus ADR, record,
  decision, choice or proposal, and vote, voting, voted, verdict, ballot,
  outcome, ratification, acceptance or approval.
- Reversals include reject/rejects/rejected/rejecting/rejection,
  veto/vetoes/vetoed/vetoing, withdraw/withdraws/withdrew/withdrawn/withdrawing/withdrawal,
  rescind/rescinds/rescinded, revoke/revokes/revoked/revocation,
  reverse/reverses/reversed/reversal, retract/retracts/retracted,
  overturn/overturns/overturned, overruled, voided, annulled, abandoned,
  defeated, declined, superseded, replaced, voted down, voted against,
  no longer valid/accepted/approved/in force/ratified and not/never
  accepted/adopted/approved/ratified.

### Local alternatives

Outside slots, listed bold Rejected: option K and Rejected (K): can identify
alternatives. Other exceptions require a prior positive choice in the same
Decision region. A subordinate section can present two named alternatives
with parenthesized descriptions joined by “and” or “, and” (including
“and no …”). A reuse option names one inline-code artifact with up to two
descriptive words. Generic discussion and rationale sections do not
establish this context. Paired bold names, a single two-word name and a
listed bold name with a dash explanation require an unqualified,
non-question “prefer … over …” immediately before them in the same
subsection. Only the next statement can use that preference. A second
such bullet without its own preference yields U, even if the first
bullet repeats the preference in its explanation. A question or an
unquoted qualification in the name or payload yields U even for a structural
alternative. Quoted text and inline code stay opaque. A generic
“Rejected because it …” bullet in a subordinate section is U.

In a Decision addendum a bold Decided choice (“… is …”) may be followed by
a labelled Mechanism or numbered details, then a bold standalone Rejected
marker, two adjacent distinct named bold alternatives with descriptions,
a blank, a bold section label and another described item. Inspect the
intervening text and bullet payloads. A bold label with a dash description
can close numbered steps only on an unbulleted line. Indented prose after a hard stop in a numbered
item remains part of that step. A new bullet or independent paragraph
interrupts it, even for a deeply indented styled bullet. Changing section,
interrupting the choice or withdrawing it invalidates this reading. Broken or ambiguous
alternatives and option shapes in slots yield U. Explicit labels and
genuine rejections followed by reasons remain binding. Options never grant A.

### Results and limits

Repetitions agree. A followed by S resolves to S. A return to A conflicts.
Without votes, with U anywhere, or with incompatible votes, both fields
are unknown. Otherwise Decision retains the explicit disposition. Status
also requires an available source and two matching known labels. Matching
superseded labels with identical nonempty successor lists can corroborate
later supersession of A while leaving Decision accepted. A partial successor
does not demote accepted labels or cure rejection. A named S target must
occur in each nonempty successor copy. More than one target can be supported.

A readable but unresolved status adds incomplete `status_uncertain` keyed
by record ID. Incompatible votes, opposed known labels, explicit opposition
to either known label after succession handling or a conflicting S target
also add conflict `decision_conflict` keyed by ID. U never erases conflict.
A malformed H1 or separator or an empty body leaves `invalid_source`
and `status_uncertain` even when known labels agree. Opposed known
labels also retain `identity_mismatch` and `decision_conflict`.
A missing or unknown label does not oppose a vote. Compare these causes
separately from `invalid_source`, `identity_mismatch`, `copy_mismatch`,
`metadata_malformed`, `metadata_multiple`, `metadata_uncertain` and
`metadata_conflict` at the record. File gaps use the path and file role
(index, archive, source or declaration) plus state. A zero or multiple
literal count adds `selector_missing` or `selector_ambiguous` at the clause
and invalidates the local record. Other citations survive.

This is a conservative diagnostic. Product vocabulary can trigger a hold,
and free prose outside slots can escape detection. There is no subject,
actor, negation, probability or token-distance inference. Missing sidecars,
unverified approval and unresolved dependencies remain coverage gaps.
[#6341](https://github.com/kuhlman-labs/fishhawk/issues/6341) needs independent
integration checks through Check for these fixtures, especially the four
conditional cases, withholding affected conclusions while preserving
citations and competing causes.

Bound the index, individual files, cumulative bytes, record and selector
counts, CPU and elapsed time at the caller. Supply an offline,
deadline-aware fetcher. Fetch bypasses rendered caps. Cancellation stops
new fetches and publication of an interrupted source/declaration pair.
It cannot interrupt an arbitrary blocking fetcher or every CPU operation.
Budget for cached bytes, retained source, regions, declarations, parsed
values, metadata, observations and citations. Heading depth is bounded.
Decision scanning indexes item barriers and delimiter partners once per
paragraph, with linear time and temporary space in paragraph bytes.
Each selector builds a linear prefix table and visits sections, comparing
paths and scanning matching bytes once per literal. Sum this work over
all clauses. Metadata comparison also accounts for list sorting and
membership checks across the copies.

## Checks

Run from the repository root.

```sh
scripts/test single -count=1 ./backend/internal/adrclause/
scripts/test single -count=1 -run '^Test(DecisionAlternatives|DecisionHolds|DecisionEvidence|DecisionBoundaries|OpposedLabelsWithoutBody|DecisionCopies|DecisionWarnings|ConditionalAcceptance|UnsupportedOutcomes|VoteBoundaries|VoteStreamRows|VoteStreamLong|StatementBounds|ObservationSpans)$' ./backend/internal/adrclause/
scripts/test single -count=1 -v -run '^TestLegacyArchive$' ./backend/internal/adrclause/
```

`TestLegacyArchive` checks the current index, source bytes, absent sidecars,
named legacy alternatives, metadata and hash controls. It locates the
expected lines from source text so front-matter edits can shift them.
It logs counts and uncertain accepted IDs. To compare revisions, supply the
same archived `docs/adr/` tree to each reader in isolated copies. Use the archive commit
as BaseRef and capture the ordered fetch tuples. Hold the reader fixed for
a separate corpus comparison. Compare by ID,
including reads, paths, original bytes, body hashes, metadata, both link
directions, labels, decisions, statuses and cause sets.
