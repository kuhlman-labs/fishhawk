# Manual ADR consolidations v1

This is the offline `scripts/check-adr` contract for
[#6360](https://github.com/kuhlman-labs/fishhawk/issues/6360).
It approves no consolidation. Resolve proof provisioning
([#5272](https://github.com/kuhlman-labs/fishhawk/issues/5272)) and the
recording procedure ([#6362](https://github.com/kuhlman-labs/fishhawk/issues/6362))
before live use.

## Authority

- [ADR-120 D4](../adr/120-decision-record-scaling.md) requires a self-contained
  Decision made of verbatim clauses tagged by source ID and section. Only
  headings may connect them. Full supersession requires every decision clause
  of the replaced source. Use amendment for partial replacement.
- [ADR-113 D2 and D3](../adr/113-forge-verified-adr-ratification.md) supply
  H, Status rendering, the hashed region, record metadata and reciprocal
  links. The [record layout](../adr/README.md#record-layout) still applies.
- [ADR-171, option 2](https://github.com/kuhlman-labs/fishhawk/issues/6364)
  amends ADR-120 D4 and ADR-113 D2/D3 for manual consolidations.
  Until transcription, read the ratified body on #6364.
  Its body H is `37554194aaa0366555b38c9d53d13e36251b6febc051631ce90a7d3772397937`.
  Items 1–5 below apply only where ADR-113 permits manual ratification.
  Check the signing cutoff (`types.adr.record.signed_from`, ADR-113 D5/D6)
  and [ADR-148](../adr/148-human-authority-ladder.md) first. Stop if a signed
  record is required. Refuse product ratification of either verdict.

**V1 choices.** The whitespace, ATX and JSON details, file layouts,
CLI switches, Git selection, inventory census and diagnostics below define
v1 interoperability. They let the checker compare the candidate tuple
with independent evidence and verify quotations offline against locally
pinned history. They confer no authority. There are no new front-matter
or index fields, schema, mirror, API, registry, generator or site inputs.
Ordinary record rules, A2 selection and reviewer inputs stay unchanged.

## Text and boundaries

Apply D3 to the transcription after front matter, the exact matching
`# ADR-NNN: <title>` line and its blank separator. Refuse a missing or
mismatched header or separator. Drafts contain the body alone. For D2 H,
replace CRLF with LF once, strip whitespace only at document end, append
one LF and take SHA-256 of the UTF-8 bytes. V1 uses Unicode `White_Space`
for that final trim. Never normalize individual lines or quotations.

Scan on LF alone, retaining offsets into the original bytes. Interior lone
CR and Unicode separators are data. Use the same scanner for discovery,
drafts, finals, Consequences and sources.

- A blank line contains only ASCII spaces or tabs, possibly none.
- An unquoted ATX heading starts with zero to three ASCII spaces, one to
  six `#` characters and a space, tab or end of line. Compare the complete
  line literally, including indentation and any closing hashes.
- Item 3 uses only unquoted [CommonMark 0.31.2 §4.5 fences](https://spec.commonmark.org/0.31.2/#fenced-code-blocks).
  After zero to three spaces, open with at least three backticks or at
  least three tildes. Backtick info cannot contain a backtick. Close with
  zero to three spaces, the same marker at least as long and only spaces
  or tabs after it. Quoted fences do nothing. Ignore headings and markers
  inside fences. An unclosed fence fails consolidation input.

## Item 1. Preserve the reviewed Decision

Require one exact unquoted, unfenced `## Decision` line. Its section ends
before the next such level-one or level-two heading or at EOF. A child
like `### Decision` stays inside. The first nonblank draft line in the
section must be exactly `### Consolidated clauses`. Insert the matching
disposition and **two LF bytes** immediately before that heading. This
makes the disposition the first nonblank Decision line.

| Disposition | D2 Status |
|---|---|
| `**Accepted YYYY-MM-DD** by the Captain (manual ratification).` | `**Status: accepted (ratified YYYY-MM-DD).**` |
| `**Rejected YYYY-MM-DD** by the Captain (manual ratification).` | `**Status: rejected (YYYY-MM-DD).**` |

Use the same real calendar date for Status and disposition. Replace the
first line beginning `**Status:` in full. If absent, prepend Status and
one blank line.
Compare the entire rendered body with the final under H. Preserve the
reserved heading through section end and every other unaffected byte.
Refuse overrides, including `--decision`.

## Item 2. Bind the check to approval

1. Before rendering, declare the intended ID, positive block count and
   one default-branch source commit P independently of the reviewed draft.
   Keep that draft. Check the exact final and its companion in a disposable
   complete candidate.
2. Before approval and again before first application, refresh the current
   default-branch commit B. Require the same accepted sources at P and B,
   unchanged bodies and unchanged amendment and supersession links in both
   directions. Compare with the ratified tracker bodies and check for
   unrecorded changes at both checkpoints. Local ancestry cannot establish
   freshness or tracker parity. Stop on missing proof, mismatch or failure.
3. Before approval post the expectation, result and H(final body) on the
   issue. The Captain must explicitly approve all four values for the
   stated verdict. Require equality before applying. Include all four in
   the ratification comment and commit them in `consolidations/NNN.json`
   beside the record. This companion checks drift only. It supplies
   neither approval nor a signed sidecar.

### V1 expectation

Both independent and candidate copies are strict UTF-8 JSON objects
without BOM. Require exactly these four decoded keys, each once. Reject
invalid Unicode, duplicate keys even through escapes, nulls, non-JSON
constants and trailing data. Compare all four values.

| Key | Required value |
|---|---|
| `adr_id` | String `ADR-NNN` matching the record and filename. NNN is exactly three ASCII digits. |
| `block_count` | Positive JSON integer, excluding booleans and floating-point numbers. Count blocks, including repeats. |
| `source_commit` | Full lowercase hexadecimal Git commit OID of P in the repository's native format (40 digits here). |
| `final_body_sha256` | H of the final transcription as 64 lowercase hexadecimal digits. |

## Items 3 and 4. Identify and match every block

Outside fenced examples either the reserved heading or column-one prefix
`> adr-quote:` triggers checking. Refuse near misses in case, indentation
or spacing even in isolation. A companion or independent expectation also
triggers checking, even if both markers disappear. Require agreement of
the expectation, one reserved heading and at least one cited block.
Refuse misplaced markers and blocks. After the reserved heading allow
only H3–H6 headings, blank lines and cited blocks until section end.
Fenced prose is still prose. Start a block with
`> adr-quote: ADR-NNN ["## Decision"]`, substituting the source ID and
exact section path. The second block of the example cites a child section.

```text
> adr-quote: ADR-001 ["## Recommendation","### Section \"Résumé\""]
>
> Keep the title.
>   - Preserve accents.
>
> Keep the byline.
```

- Use exactly one ASCII space between `>`, `adr-quote:`, another record's
  `ADR-NNN` and a nonempty JSON array of strings. Decode the array once.
  Require exact heading lines without line breaks, invalid Unicode or
  a suffix after the array.
- Follow the citation with a bare `>`. For each subsequent source line,
  encode an empty line as bare `>` and a nonempty line as `>`, one ASCII
  space and the entire line. A padded empty line is invalid. Preserve
  whitespace-only lines inside a quote. Require nonblank first and last decoded lines.
  Separate consecutive blocks with a blank line or heading.
- Resolve a unique exact H2, then a unique immediate child one level
  deeper for each remaining component, within its parent. Search after
  the last heading through all subsections up to the next equal or
  higher-level heading or EOF. Require a contiguous run of whole lines.
  Repeated occurrences are fine. A one-line paragraph must appear in
  full, with indentation, punctuation and every other byte intact under H.

## Item 5. Scope, verdict and effects

The Captain decides scope. The operator must show adoption, exceptions,
completeness and proposed relations in the draft. The Decision alone must
carry all governing clauses, conditions, exceptions and precedence.
Quote adopted wording where it lives,
including Recommendations or Amendments, and include the adopting text for
adoption by reference. Headings cannot supply rules. Stop if verbatim text
cannot express the result. Quotation proves neither adoption nor completeness.

Before proposal check that the self-contained Decision fits the declared
record budget. The synthetic excerpt bridge only checks D4 self-containment
by comparing the scanner span, including heading and terminators, with the
unchanged [Go reader](../../backend/internal/decisionrecord/excerpt.go) on
the same bytes. The reader uses column-zero boundaries and joins additional
H2 sections beginning with the word Decision or Decisions, ignoring case.
Stop on missing or differing excerpts. Equality cannot decide semantic scope.

Only the first nonblank Decision line supplies the verdict and required
front-matter date. Quoted dispositions are historical. Require the initial
status to match and `superseded_by: []` for either verdict, even if a new
successor would be reciprocal. An accepted record may later be legitimately
superseded. Keep its original disposition and date.

D3 requires one unquoted, unfenced line in `## Consequences` with these
keys in order and JSON string arrays in place of the examples.

```text
- **Record metadata.** amends: ["ADR-001"]; supersedes: ["ADR-002"]; applies_to: ["manual/**"]
```

Check actual front matter and index against the verdict's projection.
Always retain and check `applies_to`. Missing optional `amends` or
`amended_by` means `[]`. Omit empty optional links when writing the index.

| Verdict | Outgoing links | Partner effects at application |
|---|---|---|
| Accepted | Exactly the declared `amends` and `supersedes` | Add reciprocal `amended_by` without changing status. Add reciprocal `superseded_by` and set the superseded partner's status to `superseded`. |
| Rejected | Both empty, with the proposal intact in the body | No reciprocal changes or status changes. Never hide actual links by clearing them before checking. |

Compare partners with B, including uncited targets. Allow unrelated later
acts. Quotation alone creates no edge. Supersession replaces the reference
only. Quoted rules retain their authority, dates, limits and precedence.
Omission or later quotation cannot revive displaced law. On discrepancy
the pinned source prevails within its original authority. Stop and resolve
drift separately. Never repair an applied Decision in place.

## V1 offline verification

```text
usage: scripts/check-adr [--write-index | --records-table] [ADR_DIR]
usage: scripts/check-adr [--write-index | --records-table] --proof HISTORY BASE INPUTS [ADR_DIR]
```

Use Python 3.8 or later with the standard library. The excerpt comparison
also requires a local Go toolchain. Use at most one mode and one complete
`--proof` in the positions shown. Refuse invalid arguments before writes.
The default directory is `docs/adr`. Preserve ordinary record, index,
Records table and optional sibling `topics.json` checks. An explicit
directory skips the table unless `--records-table` is present.
`--write-index` checks records and proof only. It opens no old index,
README or topic map and creates no temporary output on refusal.

### History selection and census

| Invocation | Independent evidence |
|---|---|
| With `--proof` | Use only the independent local checkout `HISTORY` outside the candidate, full commit OID `BASE` (B) and external `INPUTS`. |
| Explicit `ADR_DIR` alone | Isolated, with no borrowed history or inventory, even for `docs/adr`. |
| Default without proof | Inspect `.git` at the physical script root. A directory or linked-worktree gitfile requires working Git **even with no signals**. Verify the canonical top level and capture the exact direct `refs/remotes/origin/main` once as B. Use only committed tuples at B. |

A missing `.git` means an export even inside another repository. An export
without signals or independent evidence needs no Git. A proven absent ref
also preserves ordinary behavior, including missing or empty records.
Without explicit proof, signals in either case fail with `C-d4-history`.
Reject redirects, warnings and ambiguous ref absence, including contrary
loose or packed evidence. Never select by working directory, parent
repository, HEAD, index or network.

Use bounded Git commands with explicit arguments, a fresh environment,
no inherited repository, object or config overrides, no global or system
config, prompts, replacements, lazy fetching or transports. For implicit
checkout ownership only, recognize the gate's `safe.directory=/work` at
`/work` or the host gate image's `safe.directory=*` with a decimal
`GIT_CONFIG_COUNT` backed by complete indexed key/value pairs. Narrow
either to the exact canonical root on every invocation including the
probe. Never forward a wildcard or other pair. Malformed, reset or
unsupported allowances and explicit history get no exception or retry.

- Inventory B before any empty success. Take the union of markers,
  companions, external expectations and B evidence by filename and parsed
  ID even with damaged front matter. Require one `NNN-slug.md` and one
  `ADR_DIR/consolidations/NNN.json` per consolidation, with no extras.
  If both markers and the companion disappear, detection depends on
  independent inventory. Text alone cannot reconstruct intent.
- `INPUTS/expectations/NNN.json` covers the full set. Supply one reviewed
  `INPUTS/drafts/NNN.md` per new ID and none for established IDs. Require
  separate inputs outside the candidate. For proof files require exact names and
  regular files, no aliases, symlinks, nested entries or candidate reuse.
  Open relative to directory descriptors without following links, use
  nonblocking opens and read the validated descriptors.
- A new ID must be absent even as an ordinary record at B and needs
  external proof (`C-d4-expect` if B exists but lacks the new pair and
  no independent expectation was supplied). An established pair must
  match B as well as any external proof. Check H at B and in the candidate.
  If both files disappear, name B, the ID and both omissions. Even an
  unrelated older branch can be behind main. Verify B and investigate
  deletion or branch age, then integrate current main or restore the
  omissions and rerun. Never update automatically.

### Pinned occurrence and current drift

Verify full commit identity and type for B and P. Require P equal to B
or proven ancestral. Read committed trees under `docs/adr` and regular
blobs by OID, using NUL-delimited tree entries. Never substitute working
bytes, ref expressions or a fetch. Keep all pins and ancestry local.

For each citation at P require one valid accepted record with matching
filename and ID. Parsing and `status: accepted` alone are insufficient.
An ordinary source lacking Decision acceptance wording fails the existing
`C-accepted` rule even when its quotation matches. Only consolidations
take their verdict from the manual disposition. Check every occurrence.

At first application compare the accepted sources at P and B by H and
all four link lists. Candidate sources must match B except for the
permitted effects above. Thereafter recheck pinned proof and verify the
current sections and quotations independently at B and in the candidate.
Later status changes, including supersession, or valid link changes alone
preserve historical proof. Report missing or changed current quotations
as drift, even when the candidate masks drift at B.

### Results

Report each block in order on stdout, including matches after failures.
Give path, ID, physical line, ordinal, source, escaped section, pin and
span when known. Bound excerpts. Label matches `occurrence evidence only`.
Check count and H even on syntax errors. Show the tuple, verdict and date
on success. Keep error summaries on stderr and never report a clean result
on error.

| Exit | Result |
|---|---|
| 0 | All eligible checks pass. |
| 1 | Violation. `C-d4-history` covers unavailable proof history or a missing or demonstrably invalid required object, including a deleted or corrupt proof object (`broken-object`). Name unavailable proof for each affected block. |
| 2 | Usage error or `FAILED` for tool or I/O failure. Missing Git in a default checkout, timeout, broken checkout, ownership refusal and repository or ref read errors are operational failures even without signals. An arbitrary read error does not establish object corruption. |

| Other consolidation violations | What to inspect |
|---|---|
| `C-d4-expect` | Inventory, ID, count, pin or digest mismatch |
| `C-d4-source` | Invalid pinned source (including failed `C-accepted`) or changed first-use source field |
| `C-d4-drift` | Current section or quotation lost or changed |
| `C-d4-section`, `C-d4-quote` | Pinned path resolution or whole-line match |
| `C-d4-fence`, `C-d4-marker`, `C-d4-citation`, `C-d4-block` | Structure of the input |
| `C-d4-decision`, `C-d4-status`, `C-d4-draft` | Disposition, date, Status or retained bytes |
| `C-d4-metadata`, `C-d4-relations` | Metadata or verdict effects |

## Literal vectors

[The JSON example](examples/adr-consolidations-v1.json) is a synthetic
fixture for `901-manual.md`. Only each verdict's `expectation` object
has the companion shape. Replace its forty `1` digits with the actual
fixture commit P in independent and candidate copies. No body contains
that slot.

- `sources` maps IDs to filenames, titles, accepted transcription bodies
  and H values. `draft` and each verdict's `body` are literal UTF-8 texts
  after JSON decoding, including the last LF. `metadata` is the proposal
  for both verdicts.
- `blocks` gives the three decoded quotations in Decision order. Within
  each source body `source_lines` is one-based and inclusive.
  `source_span` and each final body's `decision_span` are zero-based,
  half-open UTF-8 byte ranges including line terminators. The latter
  starts at the Decision heading and stops before Consequences.
- With initially unlinked partners, acceptance leaves ADR-001 accepted
  with `amended_by: ["ADR-901"]` and makes ADR-002 superseded with
  `superseded_by: ["ADR-901"]`. Rejection leaves both accepted and
  unlinked despite the quoted acceptance. Both finals retain `manual/**`.
