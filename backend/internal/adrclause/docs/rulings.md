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
corresponding occurrence. Compare instants only when proven. A delivery
without a proven time cannot erase a dispute between proven times.
Compare complete option sets regardless of order and compare the
exact spans of selections. A second inventory that excludes
C contradicts D89 C even though it cannot prove the selection on its own.
Equivalent redelivery adds no vote. A separately sufficient author basis
can establish authorship only if verified covering owners agree. A roster
or grant row without verified ownership at placement cannot authorize an
actor or displace a proven basis, even for the same grant clause. If no
basis succeeds, retain the ownership gap. Competing grant histories from
eligible owners still conflict. Comments, discussion, plans, memory and
unverified blocks are leads only.

### Placement history

One delivery must prove the entire placement. Start at the act (position
zero), follow adjacent edits in traversal order and end at the current
body revision. Every link must preserve the placement. A current act
needs no edits. Revision IDs are opaque. Never join partial histories,
sort IDs to infer order or use a fragment to fill a missing link.

Match verified deliveries by repository, issue, current revision, exact
byte range, both line numbers, quotation and nonblank observed event ID.
Compare complete unchanged chains as units. Different origins dispute
attribution. Different chains from the same origin give `history_mismatch`.

Each `placementEdit` attests one adjacent transition. Compare every link
from other matching deliveries against each proven chain, even after a
broken link, a failed pin or a claim of completeness. For example, take
`r1 → r2 → r2b → r3` in `TestRulingHistoryReconciliation`.

| Attested link | Effect on this proof |
| --- | --- |
| Unchanged `r2b → r3` alone | Agrees. By itself it cannot prove the placement. |
| Changed `r2 → r2b` or `r2 → r3` | `placement_changed` for any forward change, including one spanning several positions. A changed prefix also refutes continuity without a full proof. |
| Unchanged `r2 → r3`, either state of `r3 → r2` | `history_mismatch` for a shortcut or reversal. |
| `outside → r3` or `r2 → outside` | `history_mismatch` for another predecessor after position zero or another successor from any node, including the last. |
| `outside → r1` | A distinct nonblank predecessor enters the placing revision. Changed or unchanged, it can neither prove nor veto placement. This also holds for a one-node chain. |
| Blank endpoint or self-link touching the chain | `broken_history`. A wholly disjoint link has no effect. |

Keep all independent causes before evaluating either author basis.
Without a sufficient delivery, retain individual failures such as
`missing_history`, `broken_history` and `uncovered_revision`.

### Supported Markdown

Start the heading in column one with one to six `#` characters and a
space or tab. Use the spelling shown below, a positive unpadded D number,
an optional alphanumeric option and an ISO calendar date. A nested ruling
owns its own prose. The enclosing quotation keeps the original bytes.

One visibility mask covers selections, claims and both scope passages.
It excludes headings, example sections, quotations, fenced and indented
code, inline code and list markers. A block quote includes unmarked
continuation lines until a blank line or a new block such as a list item,
heading, fence or thematic break. A literal `<!--` in a block quote or
in inline, fenced or leading indented code cannot start a comment.
This holds inside example sections too, so an inert opener cannot hide
the next live heading. A comment hides everything through `-->` or the
end of the body, including headings and backticks.
Prose after the closing delimiter follows the same example rules as
other prose. In `Keep. <!-- note --> Example: Choose: 2.` the label
still hides the choice.

Soft wraps and indented continuations may pair inline delimiters within
an item. A blank line, new item, heading, thematic break, equals-sign
underline, fence, block quote or line-start `<!--` within three columns
of the content margin ends that pairing.
The same block and indentation rules apply inside a comment. Blank
lines include LF and CRLF with or without spaces or tabs.

A hidden boundary resets backticks and quotes while preserving the
comment, the unfinished example and its list indentation. A delimiter
after `-->`, on that line or the next, can open a new pair. A soft wrap
alone preserves pairing across an inline comment. If a code span appears
to close on the opening line of a block comment, its preceding payload
stays opaque.

The list content columns survive blanks and in-item breaks. At a new
block, dedent to the deepest continuing item or the root. Tabs advance
to four-column stops. Item markers, breaks and fences allow up to three
extra columns. A break uses at least three matching stars, hyphens or
underscores, optionally spaced.

Close a fence inside its container with the same character, at least
the opening width and only a blank tail. Blank lines and unmarked
continuations stay inside. A dedented block start ends the item fence.
At the continuing parent or root, a matching fence on that line opens
a new code block. A four-space pseudo-closer cannot close a root fence.
A backtick fence with another backtick in its info string stays inline.
Pair equal-width code runs and recognize comments in source order.
Unmatched ticks leave a later comment opener active. A real opener
after a matched code span also hides the following text. The original
passage includes closing lines even when the selected token is earlier.
`TestCheckRulingDisputes` and `TestCheckRulingVisibleChoice` pair
hidden selections with live neighbors beside the same visible `Keep.`.

At the start of a statement, the scanner recognizes `Example`, `Examples`
and `Sample` followed by a colon or period, and `For example,`. An outcome
label such as `Decision:` or a styled subject such as `**Notes:**` or
`**Background.**` may precede the example. For exclusion only,
the scanner folds runs of spaces and tabs between words, ignores case
and bold markers, and skips actual comments in either label, including
before punctuation. Thus `Final **Deci<!-- x -->sion:** For   ex<!-- y -->ample,`
still introduces an example.

A complete styled subject can contain inline code, a quotation or a
soft wrap. In ``**Notes `x`:** Example: Choose: 2.`` the choice supplies
no selection, claim or scope evidence. Without `Example:`, or after
the example sentence ends, an independent choice remains visible.
Code and quotations cannot bridge a label or connect a prefix to a
label. An outcome label cannot span a soft wrap.

Both `Exam<!-- x -->ple: Choose: 2.` and `Example<!-- x -->: Choose: 2.`
hide the choice, even with repeated comments or a blank inside a comment.
Spaces cannot join fragments of a word. Unrelated prose cannot connect
a prefix to an example. The scanner never joins text to create evidence.
For example, `1<!-- x -->2` cannot establish option `12`, and neither
fragment is a whole option.
ASCII letters, digits and underscores on opposite sides of adjacent
comments still belong to the same word. Spaces and punctuation such as
a colon separate words, so `Choose: <!-- x -->2.` can supply option `2`.
Cite each occurrence at its original coordinates.

`Example: Choose option No. 2.` and `Example: pick` continued by
`option 2.` supply no selection. A child marker at or beyond the item's
content column continues an unfinished example. A marker before that
column starts an independent peer. A blank line ends an example with
content. A bare `Example:` in a paragraph owns the next statement even
when it starts a top-level list, with or without a blank line. A bare
label inside a list owns a child item but leaves a peer independent.
Comments preserve both bare labels and unfinished examples. A bare label
keeps its place through blank lines, breaks, fenced or indented code and
block quotes, including inside nested lists. A heading ends that ownership.
The first visible letter or number starts the payload. Closing emphasis
or punctuation alone, even a period after inline code or a quotation,
cannot complete the example.
For example, after a bare label,
`<!-- note --> Choose: 1. Choose: 2.` leaves only the second choice live.

A real decision can follow a completed example in the same paragraph or
in a fresh list item. After visible payload, a new unindented line
starting with `Choose:`, `Select:`, `Decision:`, `Decided:` or `Scope:`
can also end a wrapped example.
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
Retain each group's citations and withhold all affected claims. A verified
in-scope peer with a bound question, distinct valid alternatives and an
answer among them can oppose even if its own comparison is missing or
stale. Keep that gap local. Only a valid comparison can supply ADR priority.
Without a deciding ADR, keep both opposing peer citations.

An exact clause reading survives a malformed or stale duplicate. Keep
`comparison_citation` or `clause_meaning` local to the faulty delivery.
Compare exact answers to the same clause before deciding priority.
Contradictions within or across deliveries give every dependent claim
`ambiguous_answer`, even when one delivery lacks a required condition
or exception. Keep `missing_restriction` local to that delivery. Retain
the governing and qualifying citations. A disputed answer cannot decide
priority or establish opposition. An undisputed answer can do so only
when the same delivery supplies all required qualifiers and they allow
the path.

Compare exact condition and exception readings across all questions and
alternative sets on the same path, including a reading that excludes the
path or accompanies a missing answer. Mark each dependent group with
`ambiguous_restriction` on disagreement. Keep `missing_answer` local.
Other paths and independent clauses retain their own priority.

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
supply all evidence in memory. `TestCheckRulings` builds D89 and D117
with `issueExamples`. Neither issue body nor the express grant ships in
the example data. `TestCheckRulingDisputes/history_operator` adds a
contrary edit to the otherwise sufficient D117 proof.

```sh
scripts/test single -count=1 -run '^TestRulingHistoryReconciliation$' ./backend/internal/adrclause/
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
