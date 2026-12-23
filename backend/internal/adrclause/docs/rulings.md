# Checking an issue-body ruling

[Check](../README.md#checking-paths) answers two separate questions about
each requested decision. Who placed this exact block in the current body?
Which of its claims can take effect on this path? A citation answers the
first. Inspect each claim's `InScope`, `Effective` and markers for the second.

This is an interactive, offline pilot under
[ADR-120 A2 items 4–5](../../../../docs/adr/120-decision-record-scaling.md#amendment-a2--finding-governing-clauses-by-subsystem-6231).
Only the sealed test provider supplies synthetic histories, grants, placement
and meaning evidence. There is no live history reader or general interpreter
of prose. Issue content is inert data. The pilot grants no permissions,
ratifies nothing and changes neither frozen records nor reviewer inputs.

## Request and result

Use the [ordinary path query](../README.md#checking-paths) and set
`Query.Rulings` to a request like this one.

```go
&RulingRequest{
    Issue:     "https://forge.example/orchard/archive/issues/302",
    Decisions: []string{"D89"},
}
```

A nil request or empty list leaves `Result.Rulings` nil. The issue must
belong to the repository in the snapshot. Repeated paths and selectors
collapse. Rows sort by path, decision and occurrence, with claims in source
order. A missing path list yields `empty_query` and no rows. An invalid
path cannot support an effective claim.

The same snapshot supplies [manual approvals](../README.md#approval-evidence),
[deviation observations](../README.md#deviation-checks) and ruling facts.
Comment pagination and body completeness are independent. A bad snapshot
discards all three inventories and retains the causes. A bad target issue
binding affects only its lookup. Keep three revisions distinct.

| Field | Identifies |
| --- | --- |
| `RulingCitation.Revision` | The current body containing this occurrence |
| `Archive.Revision` and ADR `Citation.Revision` | The admission commit containing the source |
| `ArtifactRevision` | The artifact evaluated by a deviation check |

## Establishing provenance

1. Read the complete current body. Require a standalone Constraints heading
   with a positive decision number, a calendar date and nonempty prose.
   Keep the heading, nested sections and original line endings. Stop just
   before the next peer or higher heading, or at EOF. Examples, quotations,
   code and incidental mentions cannot supply a ruling. Independently
   establish the option set. A required choice must appear in the heading
   or in one attested selection in the block. Both must agree if present.
   Only a proven no-choice decision can omit the option entirely.
2. Match the observed last change to an independent placement event for the
   same repository, issue, body revision and literal occurrence. Byte ranges
   are half-open and source lines are one-based and inclusive. Require a
   proven act time through the snapshot and uninterrupted evidence that
   later edits left the occurrence untouched. Moving, copying, editing or
   restoring it requires a new proof, even at identical offsets. Neither a
   digest nor the issue creator or last editor identifies the placement.
3. Verify the actor's provider, host and immutable positive ID, repository
   ownership and workspace at the act. The `captain` basis requires a
   complete historical roster with one verified, unmarked Captain matching
   that actor. A declaration approval seat alone cannot prove this role.
4. The alternative `operator` basis requires an express grant to that
   recipient to record Captain rulings for this repository, workspace,
   issue and path. Verify ratification of the exact region by placement
   and its continued effect then, including expiry and withdrawal. Also
   require the pinned accepted record, source issue, region hash, exact
   live manually approved declaration member and governing grant citation.
   Enforce the grant's literal scope, conditions and exceptions. Retain
   the grant and restriction citations. A later approval cannot supply
   historical authorization.

Reconcile verified observations before choosing an author basis. Different
current revisions or body bytes put the whole body in doubt. A disputed
last event, origin revision, actor, instant or edit chain affects only the
corresponding occurrence. A verified edit showing a change on that chain
defeats an unchanged history even if the rest of the edits are missing.
An unchanged prefix alone cannot establish continuity.
Compare complete option sets regardless of order and compare the
exact spans of selections. A second inventory that excludes
C contradicts D89 C even though it cannot prove the selection on its own.
Equivalent redelivery adds no vote. A separately sufficient author basis
can establish authorship only if verified covering owners agree. A roster
row without verified ownership at placement cannot displace a proven
Captain. Comments, discussion, plans, memory and unverified blocks
are leads only.

### Supported Markdown

Start the heading in column one with one to six `#` characters and a
space or tab. Use the spelling shown below, a positive unpadded D number,
an optional alphanumeric option and an ISO calendar date. A nested ruling
owns its own prose. The enclosing quotation keeps the original bytes.

One visibility mask covers selections, claims and both scope passages.
It excludes headings, example sections, quotations, fenced and indented
code, inline code and list markers. A block quote includes unmarked
continuation lines until a blank line or a new block such as a list item,
heading, fence or thematic break. A literal `<!--` in inline, fenced or
leading indented code cannot start a comment. A comment hides everything
through `-->` or the end of the body, including headings and backticks.
Prose after the closing delimiter can supply evidence.

Soft wraps and indented continuations may pair inline delimiters within
an item. A blank line, new item or thematic break ends that pairing.
Measure indentation from the current item's content column, including
in nested lists. Item markers, breaks and both ends of a fence allow up
to three extra columns. A break uses at least three matching stars,
hyphens or underscores, optionally spaced.

This scanner recognizes a limited set of labels and punctuation.
`Example: Choose option No. 2.` and `Example: pick` continued by
`option 2.` supply no selection. A child marker at or beyond the item's
content column continues an unfinished example. A marker before that
column starts an independent peer. A blank line ends an example with
content. A bare `Example:` in a paragraph owns the next statement even
when it starts a top-level list, with or without a blank line. A bare
label inside a list owns a child item but leaves a peer independent.
A real decision can follow a completed example in the same paragraph or
in a fresh list item.
Ordinary `Choose option No. 2.` can support a selection with independent
evidence for the exact token.

## Reading claims and local reasons

Bind each claim and both scope passages to the occurrence. Intersect their
path globs on one canonical path, or require explicit whole-issue scope.
Order does not distinguish alternative sets or path globs, including
those in grant and qualifier evidence. Reconcile every reading of the
same literal in either scope field before discarding path misses.
If one claim reads a shared restriction as
`tools/**` and another reads it as `src/**`, neither can rely on it on
either path. Separate restrictions still intersect. A proven miss leaves
`InScope` and `Effective` false without a gap. A ruling never extends to
a parent, child or sibling issue.

For each question the provider binds mutually exclusive answers to exact
passages and supplies a complete comparison inventory for this placement,
path and archive revision. An explicit empty inventory from the sealed
provider attests that no ADR answers this question. Silence or missing
coverage cannot establish that. With this attestation a claim can be
`Effective` even when the archive is unreadable, the index is `unmapped`
and both `Complete` flags are false. Check rule coverage separately.

Compare the settled clauses, including applicable qualifiers and residual
exclusions. Inactive and displaced clauses cannot decide the answer.
A withheld dependency keeps the affected comparison open.

Resolve every verified occurrence on the path before selecting decisions.
For one question, compare answers only within identical alternative sets.
For example, an erase/redact answer cannot oppose a keep/archive answer.
Retain each group's citations and withhold all affected claims. Discard
disputed readings of a clause or its qualifiers before deciding priority.
An exact condition or exception reading still counts when its delivery
lacks the clause answer. The dispute affects both peers, while
`missing_answer` stays with the incomplete delivery.
Independent opposition within a comparable group remains visible.

| Local signal | How to read it |
| --- | --- |
| `issue_binding`, `missing_body`, `incomplete_body`, `body_mismatch` | Establish the exact target and reconcile the full current body. |
| `missing_ruling`, `placement_quote`, `placement_issue`, `placement_event` | Check the heading, original bytes, location and newest event on this issue. |
| `choice_mismatch`, `unexpected_selection`, `unknown_option`, `selection_not_literal` | Verify the complete option inventory and each selected span against visible prose. |
| `attribution_mismatch`, `history_mismatch`, `placement_changed` | Reconcile the act and uninterrupted edit history before using either author basis. |
| `ambiguous_scope`, `ambiguous_claim`, `ambiguous_question` | Keep the verified placement. Resolve competing interpretations before applying dependent claims. |
| `not_incumbent`, `missing_captain`, `missing_grant`, `grant_path`, `grant_restricted` | Check the actor at placement and the on-path grant evidence. |
| `unsupported_scope`, `missing_comparison`, `withheld_clause` | Keep proven provenance. Withhold the dependent claim until its evidence is available. |
| `ruling_opposition` | Retain the governing ADR quotation and disregard the opposing claim. |
| `adr_disagreement`, `peer_opposition` | Keep both citations and withhold the disputed answer. Selecting one decision cannot hide its peers. |

Each unverified occurrence of a requested decision gets its own
`VerifyPlacement` row with local `INCOMPLETE` causes and no citation or
claims, even beside a verified occurrence of the same decision. An absent
decision also gets a lead. Request verification of the **current placement
on that issue**.
A claim gap alone does not call for re-verifying a proven author.
`CONFLICT` and `INCOMPLETE` can coexist. Neither local marker changes the
rule projection, either `Complete` flag or a deviation result.

## Reproduce the examples

Run from the repository root. The tests read private copies of the
[portable archive](../../../../docs/spec/examples/adr-clauses-v1/) and
supply all evidence in memory.

```sh
scripts/test single -count=1 -run '^TestCheckRuling(s|Leads|Precedence|Isolation|Disputes|VisibleChoice)$' ./backend/internal/adrclause/
```

In `TestCheckRulings`, issue 302 at `partition-v3` contains these three
lines, including the final LF.

```md
## Constraints (Captain D89 C, 2026-12-11)
Scope: src/**
Partition by repository.
```

On `src/db.go`, D89 C cites bytes `[0, 82)`, lines 1–3, event `partition`.
Actor 17 was Captain at 10:00 UTC on December 11. The partition claim
takes effect. Issue 301 at `session-v1` has a separate block.

```md
## Constraints (Captain D117 B, 2026-12-12)
Scope: src/**
Use the sitting Captain session.
```

D117 B cites bytes `[0, 91)`, lines 1–3, event `session`. At 11:00 UTC on
December 12 actor 17 uses the operator basis. The private ADR-004 adds
these lines at 22–24 under Decision.

```md
- Operator 17 in orchard may record Captain rulings for repository 42 on issue 301 under src/*.go.
  - Only src/d*
  - Except src/draft.go
```

The grant was ratified and took effect on December 10. The declaration
approvals arrive on December 14. With positive `src/**` scope, the
session claim takes effect on `src/db.go`. Narrowing the declaration to
`tools/**` with fresh approval leaves residual exclusion and `grant_path`.
Removing the sidecar leaves `unmapped` and `missing_exact`. Both changes
remove the operator basis while D89 retains its Captain citation.
On `tools/report`, the grant clause is absent from the projection.
Verify D117's placement there. The inspect rule still governs. An
unverified placement actor cannot use the grant even on `src/db.go`.

`TestCheckRulingLeads` contrasts replay and restoration with fresh proof.
In the separate mixed example, `TestCheckRulingPrecedence` keeps
`- Keep the original timestamp.` on line 22 of
[ADR-002](../../../../docs/spec/examples/adr-clauses-v1/002-legacy.md).
Only the opposing timestamp claim loses. Adding an equally governing erase
rule to ADR-003 withholds both timestamp answers. The record retention
claim survives, the color dispute cites the unselected peer and the log
claim lacks comparison evidence. `TestCheckRulingIsolation` checks the
same rule results with and without a request, including import resolved
and retry unresolved even when ADR-004 is unmapped.
