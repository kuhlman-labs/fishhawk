# Offline ADR clause checks

`Check(ctx, resolver, query, provider)` evaluates
[ADR-120 A2](../../../docs/adr/120-decision-record-scaling.md) for concrete
repository paths. This pilot has no live provider, writer, reviewer input or
activation path. The examples carry no approvals.
The pilot uses the unchanged `adr-clauses-v1` declaration,
`adr-clause-statement-v1` and `adr-clause-manifest-v1` encodings.

## Inputs and evidence

- Set `Query.Index` to a [repodoc](../repodoc/README.md) request with the
  declared index path and pinned commit. `Load` fetches every indexed source
  and its [declaration](../../../docs/spec/adr-clauses-v1.md) once. The
  declaration for ADR-0001 is `clauses/0001.json` beside that index.
- Supply the independently established repository identity and snapshot
  instant. `VerifyAuthority` uses one authenticated, independent snapshot
  for the entire archive. [ADR-170](https://github.com/kuhlman-labs/fishhawk/issues/6354)
  ([ratification receipt](https://github.com/kuhlman-labs/fishhawk/issues/6354#issuecomment-7672984634))
  requires manual approval of the [statement or manifest](../../../docs/spec/adr-clause-approval-v1.md),
  verified act history at the source and any designated batch issue, and
  contemporaneous Captain evidence. For `github` on `github.com`, repository
  ID `1225682426`, the only designated manifest issue is #6347.
  A source approval, product evidence, candidate receipt or matching
  digest alone leaves authority incomplete.
  Issue roles confer no authority.
  The provider boundary is reserved for #6366 and historical seats for #6365.
- Set `Paths` to the files under evaluation and `ArtifactRevision` to the
  exact revision being checked. This revision can differ from the archive
  commit on a citation. Every deviation retains its own ID, owner issue and
  named check. Only verified passage of that check at that exact revision
  resolves the deviation. Failure leaves it unresolved. Issue text and
  closure can neither establish nor resolve a deviation. This pilot has no
  check evidence, so resolution alone remains `INCOMPLETE` (#6344).
  Omitting `ArtifactRevision` adds `missing_artifact_revision` alongside
  `missing_check` on each affected resolution without changing rule coverage.

## Reading a result

`Archive` retains the original files, hashes, status evidence and literal
selector spans. `Report` gives structural validity, field findings, both
directions of record leads and both directions of clause relationships.
`Authority` records each declaration's proof separately. Manual approval
cannot repair a selector or reference. A localized error preserves other
supported citations. `Check` uses the same archive, report and authority
for all paths. An empty query or invalid repository path cannot be complete.

### Approval history and limits

A replacement needs a live predecessor on the same issue. An unbound
comment copy leaves every compatible location in play. Tied consumers
can disagree even when one successor is stale. Proven competing current
approvals yield `CONFLICT`. A possible competitor leaves authority
`INCOMPLETE` even with independent evidence of the exact approval.
Original reasons follow dependent replacements through stale votes. A
later proven approval settles earlier dated doubt for that issue and
envelope only. An unverified additive repeat can neither displace nor
renew a vote. An undated addition could follow a dated withdrawal.

Each transfer can be spent only once. The forward pass retains incomparable
sets of spent transfers. The backward pass checks guaranteed support over
the same groups. For unordered redelivery, compare the entire observation
before assigning a transfer bit. Compare the current and attested times and
both ends of the ownership and seat intervals by instant, preserving precision
and open bounds. Different comment IDs, bytes or proof flags remain distinct.
Incompatible current versions of one comment ID anywhere in the snapshot
leave a `comment_mismatch` gap on affected authority. Neither version
can establish a grant.

A replacement uncertain only about the Captain's seat can be redundant
when an independently verified replacement has the same issue,
proven instant, predecessor and successor. The optional act supplies no
additional transfer. Both passes preserve other uncertainty.

When a proven live predecessor has a verified consumer and every possible
consumer at that instant agrees on the successor, a competing member of
that successor stays visible. An unverified actor on a second transfer
still leaves its own gap. Competition follows later verified transfers
with an agreed successor. A possible intervening loss leaves the original
competitor visible but cannot prove its successor. This evidence cannot
grant an exact member.
Evaluate each manifest member separately.

For each record, grouping and comparison are polynomial in the supplied
acts, catalog bytes and members. Connected components join votes by issue
and envelope digest, including every possible placement of an ambiguous act.
Each component has a single budget of 262,144 logical state slots and
4,194,304 work units shared across both passes and all time groups.
Each vote retains at most 64 incomparable routes.
Allocation includes temporary storage and copies.
Work also counts queue operations, subset comparisons, words inspected and
reason unions. These limits measure logical operations.

`TestHistoryBudget` measures these cases in both event orders at production
limits. Each step has two possible transfers. A diamond uses distinct
intermediate digests.

| Steps | Shape | Peak routes | Slots | Work | Subset comparisons | Spent words copied | Result |
|---|---|---:|---:|---:|---:|---:|---|
| 6 | Duplicate links | 64 | 4,976 | 101,240 | 27,105 | 496 | Complete |
| 6 | Diamonds | 64 | 9,651 | 133,745 | 33,806 | 874 | Complete |
| 7 | Duplicate links | 64 | 2,734 | 28,636 | 6,950 | 376 | Stopped |
| 7 | Diamonds | 64 | 5,452 | 42,639 | 9,746 | 758 | Stopped |

Work includes checking agreed transfers and merging competitor evidence.
The seven-step cases stop before completing the forward pass. Exhaustion
or cancellation discards the component's partial proof. A separate linear
reachability scan over its events, links, members and causes identifies
affected records. They retain `history_limit` keyed by ADR ID and the
original reasons. A reachable competitor still prevents approval even if
another component proves the exact digest. Independent evidence and conflicts
survive. A disconnected stale-only component cannot contest a current vote.

### Coverage and source status

[ADR-113 D3](../../../docs/adr/113-forge-verified-adr-ratification.md) body
fields take precedence over conflicting copies. A change survives even when
both external copies and reciprocal links omit it. Readable legacy silence
supplies no negative evidence. Historical forms can supply positive leads.
Unknown targets expose every potentially affected rule on the path. A
record lead alone never establishes a clause effect. A supersedes-only
encoding can explain a missing amendment link, but an unknown amendment
target still disputes that edge.

`Paths[path]` accounts for every record, including inactive and legacy records.
Only structurally valid, approved declarations earn coverage. Positive
scope wins over overlapping exclusions and can explicitly declare an empty
inventory. Only a residual exclusion covers a path outside positive scope.
Discovery through topics or `applies_to` grants
no coverage. Missing, unreadable, malformed or unapproved inputs leave named
gaps. `unmapped` identifies missing coverage. Complete rule coverage requires
a nonempty archive and query, full accounting and no unresolved rule blockers.

Only a corroborated proposed or rejected Decision can make a source
inactive. A present declaration also needs current approval. An empty,
unreadable or malformed sidecar cannot establish inactivity. `Absent`
records a resolver observation that can include a 404, inaccessible file
or nil result. It always leaves `declaration_absent`, `missing_exact` and
`unmapped`. With that observation, an independently corroborated inactive
Decision stands only when no conflicting, stale or unresolved source evidence
remains. A member with matching source hash but missing declaration bytes
adds `unknown_declaration` without disputing that Decision. A surviving
`stale_region` names the member digest and keeps possible effects open.
A catalog entry alone or a proven retired vote supplies no stale evidence.

### Decision grammar

The reader follows Decision headings through H6. The first H2 Context
clears preamble votes. Under Decision, a nested Outcome, Vote, Review,
Verdict, Result, Final decision or Update heading can carry a contrary
vote after a colon, as in `### Outcome: Rejected`. Other heading text
supplies no vote. Fences, block quotes, quoted examples and inline code
supply no verdict.

For inference only, join soft wraps with a space. Blank lines, headings,
fences, block quotes, new list items and lines ending in `.`, `!`, `?`
or `;` break the scan. Citations retain the original bytes and line
numbers. Recognition folds case and removes bold markup. Words retain
Unicode letters, marks and numbers, underscores, apostrophes, slashes,
hyphens and internal dots. Other punctuation forms separate tokens.

Only an explicit leading statement can establish acceptance. Scan its
tokens through the first sentence, semicolon or “because”, allowing long
dated attributions. A condition or question there supplies no acceptance.
With only a conditional statement, the status stays unknown.

Allow up to 12 tokens before a rejection, veto, withdrawal, rescission
or revocation predicate, including the subject, auxiliaries and modifiers.
Check up to three target tokens for the complete current ID or a record
noun such as “this decision”, including a possible explicit ID or modifier.
Possessives, clause IDs and longer IDs are distinct. An option, alternative,
proposal, clause, amendment or template modified by the record name
is a different object. A later explanation cannot retarget a vote.
A passive subject may follow introductory text or start a subordinate
clause. Exclude objects of prepositions such as “in ADR-003”. A passive
needs a form of “be” and a participle. Allow an intervening modifier in
“has … been” as well as adverbs ending in “ly”.

Negation and modals suppress a vote within their clause. A comma ends
a negative reason but retains a preceding condition such as “unless”.
Look up to eight tokens past the predicate and target for a condition or
question. “Regardless of whether” states independence from a condition.
A reason beginning with “because” or a next step after “and”
has its own polarity. “Pending review” alone does not make a vote hypothetical.

A plausible vote with uncertain voice, a hedge or an exceeded bound
leaves the decision unknown. Withdrawal alone cannot establish rejection.
Under a verdict heading, a standalone participle with an unresolved
continuation such as “Withdrawn pending review” also leaves it unknown.
An unresolved or contrary vote alongside acceptance yields both
`decision_conflict` and `status_uncertain`.

Outcome and Review ancestry, styled Final decision or Update labels and
references to the current record take precedence over option syntax.
A list marker, bare reason, generic label or pair of parenthetical
explanations alone cannot establish a rejected option. Legacy forms
include a listed numbered option,
a local Storage alternative after acceptance, an explicit preference over
named alternatives and reuse of a code artifact. A Decision addendum needs
an intact local choice and structured per-unit and shared alternatives.
Under Storage, `- **Per-user storage.** Rejected — it duplicates data.`
rejects a named option. The same line under Outcome disputes acceptance.
Section boundaries and reversals end the choice. Two reasons followed by
another list cannot hide a reversal.

These conventions depend on the source format. `TestLegacyArchive` checks
the shipped index and every record for pinned reads, unchanged bytes and
absent declarations. It pins verdict examples in ADR-056, ADR-063 and
ADR-065, and the source hash and amendment in ADR-168. Reading a new
record does not require a conclusive verdict.
Review the examples when the archive or its conventions change.

### Incoming changes and dependencies

A conflicting vote or label leaves status uncertain and carries both
findings to affected clauses. Superseded or uncertain change sources and
unexplained incoming changes withhold dependent conclusions. Even an approved
empty relationship list cannot explain a positive lead. A candidate link
alone cannot block an independent rule. A local clause link cannot explain
a record lead. An unexplained change withholds a matching qualifier when
all its rules are off-path. Otherwise the qualifier stays on display
alongside the withheld rule. In either case, the same reasons withhold
clauses that incorporate the qualifier and clauses it amends or supersedes.
Those reasons propagate to further consumers without adding a reverse
dependency on the rule.

For an approved amendment or supersession, a missing source clause or
duplicate triple leaves the named target uncertain. Each invalid claim
keeps its own cause. A missing target leaves the record's rules
uncertain unless the body refutes the change. Copies alone cannot refute
a dangling claim. These gaps survive a resolved sibling, an unmapped source
path or the absence of a separate record lead for that kind. Incorporation
runs in the opposite direction and affects the incorporating clause. A
refuted claim with a structural defect still invalidates coverage but cannot
withhold or displace a rule.
A resolved copy conflict stays visible in `Report` alongside supported
conclusions.

Each conclusion keeps its citation separate from its state. Rules depend on
applicable local conditions and exceptions, incorporating clauses on their
targets, and changed clauses on their sources. An amendment adds to a rule.
Only a proven supersession displaces the named target. A displaced amender,
superseder, incorporated clause or qualifier leaves its dependents withheld
with `displaced_dependency` naming that clause. No predecessor revives.
Each deviation appears once per affected clause, keyed by deviation ID even
when several share an issue. Cycles seed `INCOMPLETE`. Dependencies carry
original `(code, cause ID)` pairs to a fixed point, keeping `CONFLICT` and
`INCOMPLETE` independent.

## Portable example

`TestPortableProjection` mounts the [four records](../../../docs/spec/examples/adr-clauses-v1/index.json)
at `policy/log` and supplies independent synthetic approvals. On `src/db.go`,
001–003 have positive scope and 004 supplies the residual exclusion.
Both 002 and 004 lack the body metadata found in 003. Store governs
with online and offline qualifiers and the pack amendment. Pack incorporates
format and displaces only legacy. Keep remains in force. All seven matching
clauses retain citations. The import and retry deviations share issue 201
but have separate checks. Both remain unresolved alongside complete rule
coverage. On `tools/report` only inspect governs and records 001–003
remain unmapped.

```sh
scripts/test single -run 'TestPortableProjection|TestCoordinatedRemoval' ./backend/internal/adrclause/
```
