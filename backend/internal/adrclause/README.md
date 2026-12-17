# Offline ADR clause checks

`Check(ctx, resolver, query, provider)` evaluates
[ADR-120 A2](../../../docs/adr/120-decision-record-scaling.md) for concrete
repository paths. This pilot has no live provider, writer, reviewer input or
activation path. The examples carry no approvals.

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
  contemporaneous Captain evidence. A source approval, product evidence,
  candidate receipt or matching digest alone leaves authority incomplete.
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
supported citations.

A replacement needs a live predecessor on the same issue. An unbound
comment copy leaves every compatible location in play. Tied consumers
can disagree even when one successor is stale. Proven competing current
approvals yield `CONFLICT`. A possible competitor leaves authority
`INCOMPLETE` even with independent evidence of the exact approval.
Original reasons follow dependent replacements through stale votes. A
later proven approval settles earlier dated doubt for that issue and
envelope only. An unverified additive repeat can neither displace nor
renew a vote. An undated addition could follow a dated withdrawal.

[ADR-113 D3](../../../docs/adr/113-forge-verified-adr-ratification.md) body
fields take precedence over conflicting copies. A change survives even when
both external copies and reciprocal links omit it. Readable legacy silence
supplies no negative evidence. Historical forms can supply positive leads.
Unknown targets expose every potentially affected rule on the path. A
record lead alone never establishes a clause effect. A supersedes-only
encoding can explain a missing amendment link, but an unknown amendment
target still disputes that edge.

`Paths[path]` accounts for every record, including inactive and legacy records.
Approved positive scope wins over overlapping exclusions and can explicitly
declare an empty inventory. Only an approved residual exclusion covers a
path outside positive scope. Discovery through topics or `applies_to` grants
no coverage. Missing, unreadable, malformed or unapproved inputs leave named
gaps. `unmapped` identifies missing coverage. Complete rule coverage requires
a nonempty archive and query, full accounting and no unresolved rule blockers.

Only corroborated proposed or rejected sources are inactive. When a sidecar
is present, its approval must also be current. A stale approval leaves
the source and possible incoming effects withheld.

The reader recognizes explicit Decision statements, with limited exceptions
for legacy alternatives after acceptance. Nested `Rejected:` labels can name
a repo option, describe two alternatives with separate parenthetical
explanations, or describe reuse of a code span. Vote and review headings
keep rejections visible. Nested bullets and labelled options can give a
rejection reason without voting on the record. Explicit record rejections
still count. Numbering or labelling a reversal ends the previous choice.
The addendum exception requires a local decided choice and a
structured pair of rejected per-unit and shared options. Two reasons and
a following list alone cannot hide a reversal.

These conventions depend on the source format. `TestLegacyArchive` checks
the shipped index and every record for pinned reads, unchanged bytes and
absent declarations. It pins verdict examples in ADR-056, ADR-063 and
ADR-065. Reading a new record does not require a conclusive verdict.
Review the examples when the archive or its conventions change.

A conflicting vote or label leaves status uncertain and carries both
findings to affected clauses. Superseded or uncertain change sources and
unexplained incoming changes withhold dependent conclusions. Even an approved
empty relationship list cannot explain a positive lead. A candidate link
alone cannot block an independent rule. A local clause link cannot explain
a record lead. When all qualified rules are off-path, an unexplained change
withholds the matching qualifier and any clause that incorporates it.

For an approved amendment or supersession, a missing source clause leaves
the named target uncertain. A missing target leaves the record's rules
uncertain unless the body refutes the change. Copies alone cannot refute
a dangling claim. These gaps survive a resolved sibling, an unmapped source
path or the absence of a separate record lead for that kind. Incorporation
runs in the opposite direction and affects the incorporating clause. A
refuted claim with a missing target still invalidates coverage but cannot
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
format and displaces only legacy. Keep remains in force. Both store deviations
have incomplete resolution alongside complete rule coverage.

```sh
scripts/test single -run 'TestPortableProjection|TestCoordinatedRemoval' ./backend/internal/adrclause/
```
