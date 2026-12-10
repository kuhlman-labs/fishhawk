---
name: record-adr
description: Record a ratified Fishhawk ADR and update its status, relationships and index. Use for accepted, amended or superseded decisions.
---

# Record an ADR

The format contract is `docs/adr/README.md`; read it before writing. The record **transcribes and never corrects**: the body below the H1 is the tracker issue body byte for byte. The only normalisations are CRLF → LF and exactly one trailing newline.

## 1. Fetch the source

```sh
gh issue view <N> --json number,title,body,url
```

- **Number:** the ADR number comes from the title (`[ADR-NNN] …`).
- From ADR-119 onward, keep the record title within 100 characters. Follow the [ADR title rule](../../../docs/adr/README.md) when shortening a tracker title.
- **File name:** `docs/adr/NNN-<kebab-slug>.md`, with a zero-padded 3-digit prefix.

## 2. Write the record

```
---
id: ADR-NNN
title: "<record title without the [ADR-NNN] prefix>"
status: <accepted|proposed|rejected|superseded|unknown>
date: YYYY-MM-DD
issue: https://github.com/kuhlman-labs/fishhawk/issues/<N>
supersedes: []
superseded_by: []
applies_to: []
---

# ADR-NNN: <title>

<issue body, verbatim>
```

### Front-matter grammar

It is restricted:

- one `key: value` per line
- strings are JSON double-quoted, or a bare token
- list keys are JSON arrays, always present (`[]` when empty)
- no unknown or duplicate keys
- `date` is optional

### `status`: fail-closed inference

- **`accepted`:** only when a Decision-headed section states acceptance (`Recorded <date>`, `Accepted`, `Approved`, `Decided`, `Adopt option X`).
- **`unknown`:** a placeholder (`_To be recorded._`) or a design with no acceptance statement. **Never guess upward.** List unknowns for the user to confirm.
- **`superseded` / `rejected`:** only when a source says so.

### `date`

The date the Decision section states. Omit it if none is stated; it is not the implementation date.

### `applies_to`

- **Default:** `[]`, unless the Decision or Consequences section names a repo path as the decision's *subject*. Citations and "see also" don't count.
- **Wildcards:** a `<placeholder>` segment becomes `*`; a directory gets a trailing `**`.
- **Check:** the gate verifies that each glob's literal stem appears in the body as a bounded path token.
- **When in doubt:** `[]`.

### Supersession and amendments

Both relations are reciprocal, and both records must exist:

- **Supersession:** if the new ADR states it supersedes ADR-X, add `ADR-X` to the new record's `supersedes`, add the new id to ADR-X's `superseded_by`, and set ADR-X's `status: superseded` if the source says so.
- **Amendments:** if the new ADR states it amends ADR-X (and does not supersede it), add `ADR-X` to the new record's optional `amends` list and add the new id to ADR-X's optional `amended_by` list. Omit empty `amends` / `amended_by` keys.

## 3. Index and table

```sh
scripts/check-adr --write-index      # regenerates docs/adr/index.json; never hand-edit it
scripts/check-adr                    # the gate; must pass
scripts/test single -run TestShippedIndex ./backend/internal/decisionrecord/
```

In `docs/adr/README.md`:

- Add the row under "Records", matching the existing rows:
  ```
  | [ADR-NNN](NNN-slug.md) | <title> | `<status>` | [#N](<issue url>) |
  ```
- If the status is `unknown`, also add a bullet under "Status unknown — needs captain confirmation" that quotes the source verbatim.

## 4. Gate and ship

- **Gate:** `scripts/check-adr` runs inside `scripts/test verify`, and `TestShippedIndex_*` (run by `Go (test backend-rest)` in CI whenever `docs/adr/**` changes) checks strict parsing, front-matter relation parity (`TestShippedIndex_EncodesAmendments`), injection-cap headroom, and ADR-040 assembly.
- **Timing:** commit in the same change that records the ratification, or the one right after. ADR-081 onward are added one at a time under the upkeep rule.
- **Tracker:** if the ADR was just resolved, also edit the issue's Decision section and close it (Git flow step 7).
