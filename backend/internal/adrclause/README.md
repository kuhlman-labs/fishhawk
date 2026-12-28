# Offline ADR clause checks

`adrclause` reads repository evidence for the [ADR-120 A2](../../../docs/adr/120-decision-record-scaling.md)
pilot for interactive lookup. The source prevails over a conflicting
declaration. Withhold only conclusions that depend on missing or disputed
evidence. A hash, label, selector, candidate declaration or unverified
comment alone confers no authority. This Apache core package follows [ADR-013](../../../docs/adr/013-apache-bsl-enterprise-boundary.md)
and changes no license, protocol or reviewer input.
[ADR-170 option 2](https://github.com/kuhlman-labs/fishhawk/issues/6354)
is [ratified](https://github.com/kuhlman-labs/fishhawk/issues/6354#issuecomment-7672984634)
and awaiting transcription. This offline pilot has no live provider, writer,
backfill or activation path.

## Checking paths

`Check(ctx, resolver, query, provider)` loads and validates the archive
once. It uses one independent snapshot for declaration authority, deviation
checks and requested issue rulings across all paths. Provide the pinned
index request in `Query.Index`, the independent `Repository` and `Snapshot`
instant, concrete repository-relative `Paths` and the exact
`ArtifactRevision` under evaluation. Inspect `Result.Paths[path]` for
each distinct path. An empty query or invalid path cannot be complete.
For [issue-body rulings](docs/rulings.md), set `Query.Rulings` to a
`RulingRequest` with one exact issue URL and decision IDs such as `D89`.
A nil request or empty decision list leaves `Result.Rulings` nil.

| Result | Question answered |
| --- | --- |
| `Archive` | Which files, original bytes, labels, decisions and literal citations were available at the admission commit? |
| `Report` | Which declarations and selectors are structurally valid? Which record leads and clause links agree, in both directions? |
| `Authority[id]` | Which approved statement digests remain live, how do they compare with this record and is its declaration manually approved? |
| `Paths[path]` | How is each record accounted for? Which clauses govern, are displaced, are inactive or must be withheld? |
| `Rulings` | Which requested placements have verified authors? Which claims apply on this path, what opposes them and what still needs verification? |

Both `Complete` flags cover rules. Ruling markers and requests to verify a
placement stay local to that view and leave deviation results unchanged.
A failed index or interrupted enumeration leaves the index path unmapped,
even if all completed pairs have exact proof.
Keep the original `archive_unreadable` or index finding. Other gaps
identify the affected record, file or claim. Missing coverage never proves
that no rule applies.

### Issue-body evidence

`TestCheckRulings` builds D89 C on issue 302 and D117 B on issue 301
in memory. On `src/db.go` the former cites a historical Captain and the
latter an express ADR-004 grant. The [offline examples](docs/rulings.md#reproduce-the-examples)
show how a narrower declaration removes the operator basis.

Require a dated, column-one Constraints heading and visible prose.
List indentation survives paragraph breaks. Dedented fences use the
parent or root column, and rejected backtick fences still allow comments.
The same visibility rules apply to selections, claims and both scopes.
A single proof must cover every adjacent edit since placement. Check
contrary fragments against that order, including forward changes across
several edits and competing neighbors. An outside predecessor into the
act itself cannot establish or invalidate the proof. A local
`VerifyPlacement` lead has no citation or claims. Check independent
rule coverage even with an effective claim.

### Pilot limits

1. **C1** Read `clauses/<all ID digits>.json` beside the declared index.
2. **C2** Credit an approved exclusion only outside positive scope.
3. **C3** Conditions and exceptions qualify rules in their own ADR only.
4. **C4** Withhold conclusions affected by unexplained incoming changes.
5. **C5** A confirmed proposed or rejected source cannot displace a rule.
   Withhold dependencies on superseded or uncertain sources.
6. **C6** Report `CONFLICT` and `INCOMPLETE` independently. Each reason
   retains its original code and cause ID.

### Approval evidence

Only hermetic tests implement the sealed `EvidenceProvider` today.
One authenticated independent snapshot supplies immutable preimages,
applicable histories, current comment versions and a separate resolver
for the historical Captain at each act. Check the full inventories on each source
issue and the independently designated batch issue. A known absence of a
batch issue differs from missing designation evidence. For `github` on
`github.com`, repository ID `1225682426`, only
[#6347](https://github.com/kuhlman-labs/fishhawk/issues/6347) qualifies.

An explicit Captain comment approves a [statement digest](../../../docs/spec/adr-clause-approval-v1.md)
on its source issue or a manifest digest on the designated issue. Verify the
current comment, edit history, provider-qualified numeric actor and holder,
workspace and unmarked seat at the proven instant. Product evidence, a
caller assertion, issue role, source ratification or candidate receipt alone
leaves authority incomplete. Hash every declaration byte, including whitespace.
Evaluate each manifest member independently. Manual approval cannot repair
a malformed source, invalid reference or failed selector.

Reconcile withdrawals and replacements against live predecessors on the
same issue and enclosing digest before projecting members. Compare times
by instant. Incompatible versions of one comment ID leave `comment_mismatch`.
Spend each transfer once across feasible orders. An unverified addition
cannot renew or displace an approval. A verified renewal settles earlier
dated doubt only on its issue and envelope. Only a redundant transfer with
a seat-only gap and an otherwise identical verified twin at the same proven
time and location can be coalesced. Proven competition remains visible
through transfers, including tied successors that all contest the exact
member. A later verified replacement can move a competing branch without
proving that branch individually. A withdrawal tied with the fork can
retire the predecessor first, leaving `unproven_order` instead of a proven
contest. Uncertain successors gain no authority.

Compare independently verified statements at the current region hash even
when the candidate bytes are absent. Deleting a sidecar empties `Live` and
prevents a grant. It cannot erase proven competition. Against a separate
current approval, every feasible fork outcome must retain distinct
opposition for a definite conflict. If one branch can retire, preserve
the unresolved order and actor causes. A group proof of opposition
cannot approve a declaration. `TestForkProjection` checks these outcomes
through both path views against explicit cases and a bounded oracle
with at most four tied acts per instant.

The forward search tracks incomparable sets of consumed transfers. The
reverse pass checks guaranteed support. The forward, reverse and fork passes
share per-component limits of
64 routes per vote, 262,144 logical slots and 4,194,304 work units. These
include queue work, comparisons, word reads and copies, and reason unions.
`TestHistoryBudget` measures the following bounds in both event orders.

| Steps | Shape | Peak routes | Slots | Work | Result |
| --- | --- | ---: | ---: | ---: | --- |
| 6 | Duplicate transfers | 64 | 4,976 | 101,240 | Complete |
| 6 | Diamonds | 64 | 9,651 | 133,745 | Complete |
| 7 | Duplicate transfers | 64 | 2,734 | 28,636 | Stopped |
| 7 | Diamonds | 64 | 5,452 | 42,639 | Stopped |

A fork keeps all feasible endpoints, including retirement, across later
instants. Following each tied transfer once and tracking later losses adds
work even when two branches converge. These isolated components start
with X approved and tied X → Y and X → Z replacements. The independent
exact approval has a separate allowance. `TestHistoryBudget/tied_costs`
checks each count in both event orders.

| Additional acts | Peak routes | Slots | Work |
| --- | ---: | ---: | ---: |
| Later Y → X | 1 | 178 | 495 |
| Tied withdrawal of X | 1 | 109 | 308 |
| Later Y → Z | 1 | 151 | 432 |
| Tied Y → W, later Y → Z, then withdrawal of W | 1 | 213 | 644 |
| Tied Y → W and W → Y | 1 | 232 | 673 |
| Tied Y → W and Z → W | 2 | 229 | 662 |

Exhaustion or cancellation discards partial component proof. Affected
records retain `history_limit` and original reasons. Independent grants and
conflicts survive. Bound evidence bytes, act counts, graph size and deadlines
at the caller in addition to the archive limits below.

### Historical Captain for declaration acts

[Ratified ADR-170, pending transcription](https://github.com/kuhlman-labs/fishhawk/issues/6354)
amends ADR-083 rules 2 and 5 for identity evidence and rule 6 solely for
manual declaration provenance. Live admission, predicates and quorum are
unchanged. The reader has a compile-time dependency on
[`captain`](../captain/README.md#historical-evidence-for-manual-adr-declarations).
It never calls the forge or asks for the current Captain.

After validating the envelope, pin comment versions and discard any
prefilled ownership, seat or gap on the copies. Resolve each approval,
withdrawal, replacement and edit at its own current version time. Only
the example provider restores synthetic pairs by occurrence. The ordinary
snapshot retains no handles, resolver or loaded histories. Issue-body
placements still use the provider-attested `Rulings.Captains` inventory
independently. Reconsider that boundary in #6366.

1. Use the ADR-105 provider, host and immutable repository ID. One
   ownership epoch must cover the entire act range, including forge
   precision and clock error. Only then load the owning workspace's
   ADR-057 chain through its authenticated head, once per snapshot.
   A current account match, name observation or stray report cannot
   establish historical ownership.
2. Bind the case-folded name throughout each event's possible time
   range. Continuous same-owner renames preserve proof. Gaps, reuse and
   contradictory bindings interrupt it. A transfer starts a fresh epoch
   even within the same workspace. Tenures are half-open and clipped to
   ownership, name and ADR-148 mark evidence through the cut.
3. Require contemporaneous identity and affirmative evidence of an
   unmarked or inapplicable seat. Match the actor's verified numeric ID
   on the same provider and host. The acting cookie's observation comes
   from the OAuth profile read before session creation. The seven-day
   session limit and subsequent event write allow an observation slightly
   older than seven days. After a rename and login reuse, the person
   using a login can differ from the sign-in identity.
4. Pending a Captain decision, require the matching offer to identify
   the independently proven outgoing holder at offer time. Acceptance
   ends that tenure. A verified successor cannot repair an unproven offer.
   Dependent acts retain `seat_offer_unproven` with the comment ID.

For an offline example, `TestDeclarationSeatSnapshot/offer-gap` checks
a claim followed by a proofless offer and verified acceptance. Earlier
approvals still support their clauses. Only conclusions depending on
the successor's approval become `INCOMPLETE`. For each relevant change,
an act must end strictly before the pre-commit sample minus writer error
or start strictly after the independent committed read plus observer
error. Ties and overlaps withhold proof.

### Before the pilot

This repository's workflow declares neither `min_permission` nor `member_of`.
claim_verified alone is not sufficient proof; see #6561 and #6562.

Three Captain decisions remain open in
[#6561](https://github.com/kuhlman-labs/fishhawk/issues/6561). They concern
whether an unproven offer may count, how the first proven tenure begins,
and whether `claim_verified` may count as proof.

Every production manual declaration act remains `INCOMPLETE` until
[#6366](https://github.com/kuhlman-labs/fishhawk/issues/6366) supplies
independent evidence. #6366 must not count any act before #6561 is
answered. Its collector owns authentication and retention of the
provisional ownership, visibility, clock error and resolution, continuous
observer coverage and mark inputs. Only controlled fixtures supply them
here. Writes before collection have a permanent gap. A later read cannot
recover the missing observation. A subject, flag, later sign-in, current
account match or operator assertion cannot repair missing identity,
ownership, timing or mark evidence. Any new attestation, authority or
live transition requires a separate Captain decision.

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

### Coverage and dependencies

`Validate` indexes definitions before resolving references. It rejects
duplicate IDs, wrong endpoints, self-links and repeated triples. It compares
each change claim, including a dangling one, with the source. A strict body
can refute a change or support it despite omissions in both copies and
reciprocal fields. Copies and legacy silence alone cannot refute it.
A supersession can also encode an amendment to a different clause of the
same record. A local link or incorporation never explains a record change.

Each path accounts for every indexed ADR, including legacy and off-path
sources. Only structurally valid, manually approved declarations earn
`positive` or residual `exclusion` credit. An explicit empty inventory can
cover a path. Topics and `applies_to` never extend scope. An absent sidecar
always leaves `declaration_absent`, `missing_exact` and `unmapped`. A
corroborated inactive source with a present sidecar needs current proof.
With an absent sidecar, only `missing_exact` and `unknown_declaration`
after matching H are compatible with inactivity. A surviving `stale_region`,
conflict or other doubt keeps possible changes open.

Rules depend on applicable qualifiers, incorporating clauses on their
targets and affected clauses on change sources. An amendment applies
alongside a rule. A proven supersession displaces only its target. A
displaced dependency leaves `displaced_dependency` and cannot revive
an earlier rule. Cycles withhold their dependents. A work queue forwards
each distinct cause once per clause and marker channel. Withheld clauses
lose their effects and retain any independent citation.

An unapproved link alone cannot veto a rule. Check incoming record leads
even from off-path sources and reverse copies. An approved link with a
missing source or duplicate triple can still identify the affected target.
An unresolved target leaves the possible rules in doubt even beside a
valid sibling. A refuted claim retains structural diagnostics without
blocking a rule. An unexplained change can leave qualifiers on display
beside a withheld rule, but independent uses of those qualifiers remain
blocked.

### Deviation checks

Each approved, valid deviation appears once per affected matching clause,
sorted by ID. `Departure` retains the owner issue, literal check name and
unchanged `Query.ArtifactRevision`. The citation identifies the archive
commit. Neither that commit nor an issue closure supplies an artifact
revision or proof. The reader never runs a check.

The same authenticated provider snapshot can include verified pass or
fail observations. `AsOf` is the instant at which the provider attests
that the result is current. It must equal the requested snapshot instant
and can differ from execution time. Match an `Exact` live statement member
of the declaring ADR, the full deviation ID, the exact `closure_check`
and the artifact revision byte for byte. A new declaration requires new
evidence, even if the check name stays the same. Ignore unsupported
verdicts and count identical observations once.

| Qualifying evidence | `Departure.Status` | `Departure.Resolution` |
| --- | --- | --- |
| Pass only | `resolved` | No markers |
| Fail only | `unresolved` | No markers |
| Both | Empty | Conflict `check_conflict` |
| Neither | Empty | Incomplete `missing_check` |
| Blank or invalid artifact revision | Empty | Incomplete `missing_artifact_revision` and `missing_check` |

Each reason names its deviation. These outcomes leave rule currentness,
dependencies, citations and both `Complete` flags unchanged.
`TestADR106DeviationChecks` uses synthetic checks and approvals for all
six [ADR-106 A1](../../../docs/adr/106-run-bound-subject-filtered-audit-read.md)
deviations. D4 and D6 share an owner but require independent results.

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
   no payload binds just the adjacent unit. Ignore bold delimiters in
   inline code and quotations when pairing label emphasis. For example,
   `### Final outcome ("src/**"):` followed immediately by
   `Still considering.` supplies U.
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
   A straight quote can also open immediately after masked code. In
   “Accepted. Ship in the '90s style.\n- Rejected.\nWe don't wait.” the
   apostrophes pair across the apparent bullet, leaving A. Making the last
   line another bullet exposes R as well. Here `\n` denotes a line break.
6. An unpaired bold standalone label such as `- **Decision:` cannot
   introduce an affirmative continuation. The paired `- **Decision:**`
   can. An alternative consumes its preference through its explanatory
   sentences and wraps. A new paragraph can establish a fresh preference.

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

In the fleet example in `TestDecisionBoundaries`, a `- Decision:` item and
a blank interrupt the choice. The following bold rejection is U. The
numbered `1. Decision:` step preserves the contrast. In an option,
“Fits the '90s rig if approved; don't.” hides the qualification between
apostrophes. Removing the opening apostrophe exposes it. An unquoted
question mark even in a parenthesized URL query yields U. Enclosing the
URL in code preserves the choice.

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

## Portable example

`TestPortableProjection` supplies independent synthetic approvals.
For `src/db.go`, ADR-001 through ADR-003 have positive scope and ADR-004
supplies the residual exclusion. All seven clauses retain citations.
Store (lines 24–25) governs with online (26), offline (27) and the pack
amendment (24 in ADR-003). Pack incorporates format (31) and displaces
only legacy (21). Keep (22) governs. Import and retry share issue 201.
With no check observations, each has empty status and its own
`missing_check`. A verified failure would instead give `unresolved`.
On `tools/report` only inspect (21) governs and ADR-001 through ADR-003
are unmapped. `TestLegacyProjection` checks the shipped archive without
a provider. Every record has explicit gaps and none gains an inferred
approval.

## Checks

Run from the repository root.

```sh
scripts/test single -count=1 ./backend/internal/adrclause/
scripts/test single -count=1 -run '^Test(DecisionAlternatives|DecisionHolds|DecisionEvidence|DecisionBoundaries|OpposedLabelsWithoutBody|DecisionCopies|DecisionWarnings|ConditionalAcceptance|UnsupportedOutcomes|VoteBoundaries|VoteStreamRows|VoteStreamLong|StatementBounds|ObservationSpans)$' ./backend/internal/adrclause/
scripts/test single -count=1 -run '^Test(PortableProjection|ForkProjection|DecisionProjection|NestedVerdict|AnnotatedOutcomeProjection|SelectorProjection|CoordinatedRemoval)$' ./backend/internal/adrclause/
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
