# ADR ratification bytes

This package implements the offline statement, body checks, ordinary rendering
and editorial comparison for [ADR-113](../../../docs/adr/113-forge-verified-adr-ratification.md)
as amended by ADR-169. It has no production caller. It cannot authenticate,
grant, count, apply or record an approval. Ratification remains disabled.

## Statement v2

The [text contract and synthetic vectors](../../../docs/spec/adr-ratification-statement-v2.md)
define the field order and issuer choices. `Statement.Canonical` emits UTF-8
with one space after each key's colon, LF delimiters and one final LF.
`Parse` checks the header first (`ErrLegacyStatement` for any non-v2),
then layout and values (`*FieldError` with field and reason), requiring
identical re-encoding. Values exclude Unicode White_Space, controls, format
characters, line and paragraph separators and `<!--`. Preserve the issued
nonce, expiry spelling, repository path and numeric identifiers.

The caller supplies `approvals_sha256`. Never derive it by re-marshalling
approvals. #6357 owns the approvals blob SHA and digest. The forge prefix
must match the subject provider. The supported hosts have nonempty lowercase
ASCII alphanumeric or hyphen labels separated by dots, no edge hyphens and
no all-digit final label. Other spellings, including ports, give
`unsupported_forge_host`. [Offline identity](../repoidentity/README.md)
preserves ports (#5327). Never strip them or use an allow-list as identity.
#5329 must settle host compatibility and serving authority.

ADR-169 was ratified on [#6353](https://github.com/kuhlman-labs/fishhawk/issues/6353).
The [receipt](https://github.com/kuhlman-labs/fishhawk/issues/6353#issuecomment-7672981915)
records H `fa4c32727814648147e3c33c4726d209aeb4ecda9b7e49b5493c67c3b9995b1c`.
The First Officer verified item 6 below. `TestREADMEQuotesItem6` pins its
664 bytes excluding the terminating LF, SHA-256
`2e70af64fdbe643958d7385b05529bc3dfc5a2fd17b3131325f83fba535eb710`.

```text
6. From first release replace the statement header with `fishhawk-adr-ratification v2`. Immediately before `repo`, insert three lines in order, `account: <lowercase hyphenated workspace UUID>`, `forge: <provider>:<forge_host>` and `forge_repo_id: <immutable numeric repository ID>`, using ADR-105 D1’s identity. Insert `subject_id: <immutable decimal forge user ID>` immediately after `subject`, matching the authenticated subject on that forge. Define v2 in `docs/spec/` before release. Keep the remaining D2 format. Reject v1 for new approvals. Replace D2’s global-chain instruction with the workspace partition of the run-less chain for all four categories.
```

## Body model and digest

`ValidateBody` returns a snapshot with original line bytes, LF or CRLF
terminators (or none at EOF), fence state and section spans. It checks the
first offending line, then any unclosed fence, Decision count, Consequences
count and metadata count, location and syntax. `*BodyError` reports a reason
and one-based line, using the opener for an unclosed fence, second occurrence
for a duplicate and EOF for a missing item.

- `ErrBodyUnrenderable` (`adr_body_unrenderable`) covers structural and
  Decision failures. Exactly one unfenced `## Decision` is required.
  At column zero, `#` or `##` followed by space or TAB starts a section.
  Bare hashes, lone CR and headings indented one to three spaces are refused.
  Other Python whitespace immediately after those hashes gives
  `heading_whitespace`. This includes U+001C–U+001F as well as Unicode
  White_Space. For example, an NBSP before Risks would let the Go excerpt
  reader absorb a section that `scripts/check-adr` sees as separate.
- Fences start at column zero with at least three backticks or tildes.
  Backtick info cannot contain a backtick. A closer uses the same marker
  at least as many times with only space or TAB after it. A whitespace-
  prefixed marker or a marker that fails to toggle gives `fence_disagreement`.
  Fenced headings and metadata are examples. The subset targets
  [DecisionExcerpt](../decisionrecord/excerpt.go) and
  [check-adr](../../../scripts/check-adr).
- `ErrMetadataLineInvalid` (`adr_metadata_line_invalid`) covers Consequences
  and record metadata. Exactly one `## Consequences` must contain the sole
  unfenced metadata line. Use this spelling and order with JSON string arrays.

      - **Record metadata.** amends: []; supersedes: []; applies_to: []

  Both ID arrays require `^ADR-[0-9]{3,}$`. `applies_to` follows
  `adrclause.validateGlobs`, excluding blank strings and U+FFFD and applying
  `spec.Predicate` path validation. Record references and the offline
  stem-in-body check belong to recording.

`H` converts CRLF to LF, trims `unicode.IsSpace` only at document end,
appends one LF and returns lowercase SHA-256. Interior whitespace and
U+001F survive, unlike a trailing U+001F under Python `rstrip`.
`RegionSHA256` in [backend/internal/adrclause/source.go](../adrclause/source.go)
is a second implementation of H. #4637 owns a shared conformance test over
the same `TestH_Vectors` inputs.

## Ordinary rendering (D2)

`Render` returns nil bytes on every refusal. The order matters.

1. Require `accept` or `reject`, count at least one and a real `YYYY-MM-DD`
   render date. `*RenderInputError` identifies the field and matches
   `ErrRenderInputInvalid`. Validate the base once and propagate its error.
2. Decision text must be nonblank valid UTF-8. Reject Cc and Cf except
   TAB and LF, U+2028, U+2029, `<!--`, a line starting `**Status:` and
   either `**Accepted` or `**Rejected` anywhere. `*DecisionTextError`
   matches `ErrDecisionTextUnsafe` and reports `blank` (line 1),
   `invalid_utf8`, `unsafe_rune`, `comment`, `status` or `disposition`
   on the first offending text line.
3. Replace the first unfenced line starting `**Status:` in full, preserving
   its terminator. Overlap with Decision gives `status_in_decision`
   (`ErrBodyUnrenderable`). If absent, prepend the status and two LFs.
   Replace only the Decision content. Use the heading's terminator (LF at
   unterminated EOF), a blank line, the dated disposition and count, then
   the verbatim prose. Terminate unless already LF-ended and add a blank
   line before a following boundary. See the [base](testdata/render-base.md)
   and [accepted result](testdata/render-final-accept.md).
4. Validate the result once. Translate any failure to `*DecisionTextError`
   with the reason and one-based final body line, matching only
   `ErrDecisionTextUnsafe`. Compare both scans' ordered unfenced boundary
   lines without terminators. A new section gives `boundary_changed` on
   its heading line.

For a count change, render again from the fixed base with the fixed date
and text (ADR-169 item 4). Both count slots change together.

## Editorial comparison (D6)

Only a present `prior_final_body_sha256` selects `Statement.Editorial`.
It must be a valid digest and the base and final hashes must be equal.
Equal hashes without the prior field are ordinary. `CheckEditorial` validates
the prior final body first, then the proposed base, once each. For each body
require one exact `## Recommendation`. Check other unfenced column-zero
hash lines containing folded “recommendation” before checking the count.

`*EditorialError` identifies `prior` or `base` and matches exactly one sentinel.

- `ErrEditorialStructure` carries the original reason for `body` without
  wrapping the body error, or `recommendation_alias`,
  `recommendation_missing` or `recommendation_multiple` for `recommendation`.
- `ErrEditorialChanged` reports `base`, `bytes_changed` and the first changed
  part in order — `recommendation`, `decision`, `metadata`. Compare sections
  from their headings through the last byte before the next boundary or EOF,
  and the entire metadata line, including terminators. Never normalize or
  re-render. A CRLF-only edit can preserve H and still fail D6.

The candidate itself is the editorial final body. Equal H cannot establish
prior application (ADR-169 item 5). The caller needs independent evidence.

## Compatibility risks and activation

These checks are **STRICTER than ADR-113**. They refuse ADR-113's own body
because of its indented fences. The campaign coordinator allowed this subset
on 2026-12-25 for inert code only. Activation is blocked until the Captain
rules on the stricter checks under #6358. That issue must also address the
following limits before activation.

- Incidental unfenced hash headings containing “decision” trigger
  `decision_alias`, even after Consequences. Folding includes dotted and
  dotless i. Indented and container fences, setext headings and line-start
  HTML can prevent rendering. A complete single-line HTML comment with
  only space or TAB after its first closer is allowed. An unclosed inline
  comment is refused. Mid-line HTML is possible in the base body and in
  supplied decision text, including its first line, which follows the
  generated disposition. There is no general Markdown parity guarantee.
- A decorated Recommendation heading can render ordinarily but fails D6.
- Control, format and bidi characters and invalid UTF-8 in the **base body**
  are hashed but are not refused as a class.
- Status or disposition look-alikes can pass with one to three leading
  spaces or different emphasis (for example, `__Accepted`). In supplied
  decision text, `**Accepted` and `**Rejected` are still refused anywhere.
- `Parse` has no input size limit. The caller must cap the input before parsing.

Activation also needs the operator declaration, #5329 authority reads,
#6355 credentials and verified identity, #6356 grants and admission,
#6357 pending state, quorum and audit, and #6358 routes, identity continuity,
reconciliation and apply. #6359 owns the CLI, #4637 recording and verification,
and #4638 schema and portability. ADR-148 D4 remains dormant (#5362).
