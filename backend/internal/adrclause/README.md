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
  requires manual approval of the [statement or manifest](../../../docs/spec/adr-clause-approval-v1.md),
  verified act history at the source and any designated batch issue, and
  contemporaneous Captain evidence. A source approval, product evidence,
  candidate receipt or matching digest alone leaves authority incomplete.
  The provider boundary is reserved for #6366 and historical seats for #6365.
- Set `Paths` to the files under evaluation and `ArtifactRevision` to the
  exact revision being checked. This revision can differ from the archive
  commit on a citation. Every deviation retains its own ID, owner issue and
  named check. Only verified passage of that check at that exact revision
  resolves the deviation. Failure leaves it unresolved. Issue text and
  closure can neither establish nor resolve a deviation. This pilot has no
  check evidence, so resolution alone remains `INCOMPLETE` (#6344).

## Reading a result

`Archive` retains the original files, hashes, status evidence and literal
selector spans. `Report` gives structural validity, field findings, both
directions of record leads and both directions of clause relationships.
`Authority` records each declaration's proof separately. Manual approval
cannot repair a selector or reference. A localized error preserves other
supported citations.

An unordered withdrawal can leave a later replacement without a proven
predecessor. Its original reason follows the dependent replacement, even
through a stale intermediate vote. An unverified repeat of an existing
approval can neither displace nor renew it. An independent exact approval
can still support an unrelated conclusion.

[ADR-113 D3](../../../docs/adr/113-forge-verified-adr-ratification.md) body
fields take precedence over conflicting copies. A change survives even when
both external copies and reciprocal links omit it. Readable legacy silence
supplies no negative evidence. Historical forms can supply positive leads.
Unknown targets expose every potentially affected rule on the path. A
record lead alone never establishes a clause effect.

`Paths[path]` accounts for every record, including inactive and legacy records.
Approved positive scope wins over overlapping exclusions and can explicitly
declare an empty inventory. Only an approved residual exclusion covers a
path outside positive scope. Discovery through topics or `applies_to` grants
no coverage. Missing, unreadable, malformed or unapproved inputs leave named
gaps. `unmapped` identifies missing coverage. Complete rule coverage requires
a nonempty archive and query, full accounting and no unresolved rule blockers.

Only corroborated proposed or rejected sources are inactive. If both labels
contradict an accepted Decision, the status stays uncertain. Superseded or
uncertain change sources and unexplained incoming changes withhold dependent
currentness. Even an approved empty relationship list cannot explain a
positive lead. A refuted claim has no effect. A resolved copy conflict stays
visible in `Report` alongside supported conclusions.

Each conclusion keeps its citation separate from its state. Rules depend on
applicable local conditions and exceptions, incorporating clauses on their
targets, and changed clauses on their sources. An amendment adds to a rule.
Only a proven supersession displaces the named target. Cycles seed
`INCOMPLETE`. Dependencies carry original `(code, cause ID)` pairs to a fixed
point, keeping `CONFLICT` and `INCOMPLETE` independent.

## Portable example

`TestPortableProjection` mounts the [four records](../../../docs/spec/examples/adr-clauses-v1/index.json)
at `policy/log` and supplies independent synthetic approvals. On `src/db.go`,
001–003 have positive scope and 004 supplies the exclusion. Store governs
with online and offline qualifiers and the pack amendment. Pack incorporates
format and displaces only legacy. Keep remains in force. Both store deviations
have incomplete resolution alongside complete rule coverage.

```sh
scripts/test single -run 'TestPortableProjection|TestCoordinatedRemoval' ./backend/internal/adrclause/
```
