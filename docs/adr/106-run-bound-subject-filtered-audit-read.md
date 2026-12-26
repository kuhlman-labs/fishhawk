---
id: ADR-106
title: "Audit read access control: category withholding and run-reference projection"
status: accepted
date: 2026-10-21
issue: https://github.com/kuhlman-labs/fishhawk/issues/4575
supersedes: []
superseded_by: []
applies_to: ["backend/internal/audit/categories.go"]
---

# ADR-106: Audit read access control: category withholding and run-reference projection

**Status: accepted (ratified by the Captain 2026-10-21).** This record is tracker-only for now: docs/adr is frozen until 2026-11-01, so the in-repo record follows the upkeep rule after ratification. The implementation follow-up goes under E89 #4537.

## Context

#4118 (run 5702aa2e) adds the `plan_scope_overlap` audit category. Its payload names OTHER in-flight runs: their ids, issue refs and file paths. Approval condition 1 withholds that data class from run-bound (`mcp:run:*`) subjects on every surface. Three reviewers independently found that the audit log was the last surface still exposing it.

The fix makes the audit read an access-control boundary for run-bound subjects, for the first time. Until now the per-run and global audit list reads did no subject-keyed filtering. `withholdDelegationShadow` is a render preference that any caller bypasses by naming the category; it is not access control.

#4118 ships it as a **deny-list** in `backend/internal/server/reads.go` (`withholdScopeOverlapFromRunBound`):
- `plan_scope_overlap` is withheld from run-bound subjects on the non-chain per-run read and on the global feed, before pagination and regardless of the requested category;
- a run-bound `chain=true` read is refused with 403 `run_token_forbidden`, because a chain read must stay complete for hash verification.

**The design question.** A deny-list fails open for the future. Any later audit category whose payload names another run leaks to run-bound readers until someone remembers to add it to reads.go. Nothing in the audit-category checklist (AGENTS.md, `backend/internal/audit/categories.go`) prompts that.

## Options

- **(A) Keep the deny-list and add a guard test.** The test fails when a registered category whose payload can name another run's id is not classified as withheld. Smallest change. Cross-run-ness is hard to detect mechanically, so the test needs a hand-maintained classification anyway.
- **(B) Registry-driven withhold.** Add a `cross_run` (or `run_bound_readable`) flag to each entry in `backend/internal/audit/categories.go`, and drive the withhold from the registry. Registering a new category forces the decision, which mirrors the existing audit-category checklist (`TestKnownCategoriesCoversEmittedCategories`). Still fails open if the flag defaults to readable, unless the flag is required.
- **(C) Allow-list.** Run-bound readers see only categories explicitly marked readable. Fail-closed by construction. Every category an in-run agent legitimately reads today must be enumerated (for example review and stage outcomes awaited through `fishhawk_await_audit`), so it risks breaking agents until the list is complete.

## Recommendation

(B), with the flag REQUIRED on registration so there is no silent default. That gives the fail-closed property of (C) at registration time, without an up-front enumeration of everything agents read today. The overseer also leans (B).

## Decision

**Accepted 2026-10-21** by the Captain (repository maintainer): **option (B)**, with the classification flag REQUIRED on registration and no default.
- Every entry in `backend/internal/audit/categories.go` declares whether run-bound (`mcp:run:*`) subjects may read it. A category registered without the declaration fails `scripts/test verify`.
- The run-bound audit withhold (per-run non-chain read, global feed, MCP paths) is driven from that registry rather than the `withholdScopeOverlapFromRunBound` deny-list in `reads.go`. The deny-list is retired once the registry drives it.
- A run-bound `chain=true` read stays refused (403 `run_token_forbidden`).
- Implemented as a follow-up under E89 #4537. The in-repo `docs/adr/` record lands after the 2026-11-01 catch-rate re-pin under the upkeep rule.

## Consequences

- Implementation is a follow-up slice under E89 after ratification. #4118's scope is not widened for it.
- A run-bound `chain=true` read stays refused under every option.
- The audit-category checklist in AGENTS.md gains one step: classify run-bound readability.

## Amendment A1: audit reads project run references the caller cannot see (ratified by the Captain 2026-12-12)

Ratified 2026-12-12 (Captain D114 A) from the reviewed draft on #6324. ADR-106 is retitled "Audit read access control: category withholding and run-reference projection"; its original decision below is unchanged and still governs, except where this amendment decides otherwise.

**Context.** ADR-106 made the audit read an access-control boundary by *category*, for run-bound (`mcp:run:*`) subjects. #6201 adds a second control on the same boundary. It works at the *value* level, for every caller: payload values naming runs outside the caller's visibility are projected out at read time. This amendment records the policy for both controls together, and for the surfaces that serve audit data unprojected.

**Decision.**

1. **Two controls, composed.**
   - The category withhold (ADR-106) is unchanged: the registry flag is required, rows are withheld before pagination, and run-bound `chain=true` reads stay refused.
   - Run-reference projection applies after it, to every caller.
   - Projection is an **account and repository boundary**. A run is visible when it is untenanted or in the caller's account, and its repository passes the caller's repository filter. Watch seats need an exact account and repository match. The canonical predicate is `requestRunViewerErr`.
   - Projection gives run-bound subjects **no** extra protection against peer runs in the same account and repository. That remains the category withhold's job.
2. **Surfaces.**
   - Every audit read that returns payloads is projected, unless it is listed here as an unprojected surface.
   - Projected today: `GET /v0/runs/{id}/audit` and `GET /v0/audit` without `chain=true`, and every MCP path built on them (`fishhawk_await_audit`, `recent_audit`, and the drive, fix-up and acceptance consumers).
   - Unprojected: `chain=true`, `fishhawk_verify_run`, the JSON export and the CSV export.
   - A new audit-backed read must either apply the projection or be added to the unprojected list by amending this ADR. The watch-events and diagnostics routes must be classified under this rule.
3. **Unprojected surfaces need their own authorization.** A caller may read unprojected payloads only for runs whose *entire* returned set it may see: the requested run, and each descendant checked individually. The export is limited to the caller's account *and* repository visibility. An operator credential, explicitly marked, may be granted a broader scope.
4. **What projection redacts.**
   - **Hidden set.** Each entry has a hidden set: the ancestors of the entry's run that the viewer does not admit, plus the lineage-key values the viewer does not admit.
     - Ancestors are found by walking `parent_run_id` and `decomposed_from`, with a bounded walk.
     - Lineage keys are the closed set `auditLineageKeys`. A `delay_key` counts only in its `lineage:` form.
     - A value in the hidden set is removed wherever it appears: as a key, an exact value, a slice element or a substring.
   - **Structured run references** are redacted unless the viewer admits the referenced run. This covers identifier keys and nested ids, and applies whether or not the run is an ancestor.
   - **Free text.** A canonical UUID inside prose, or alone under a free-text key, is redacted unless it is the entry's own run or a run the viewer admits.
     - Free-text keys are the closed set `auditFreeTextWords` with its suffix rule.
     - Detection cannot tell run ids from other UUIDs, so stage and concern ids in prose are redacted too. Consumers must not rely on them.
   - Adding or removing a key in either closed set is a change under this ADR.
5. **Fail closed.** Uncertainty may only *increase* redaction. It never reveals a value and never skips a check.
   - **Whole-payload envelope.** The payload is replaced by `{"redacted":true,"reason":"lineage_unverifiable"}` when:
     - the entry's run cannot be loaded;
     - an ancestor read fails with any error other than not-found;
     - the walk bound is reached;
     - the payload cannot be decoded;
     - a lineage-key id cannot be verified.
   - **Deleted ancestor.** An ancestor whose row is gone is a hidden link, not an error.
   - **Prose limits.** Every foreign id in a string is redacted when any of these holds:
     - the per-response lookup budget is spent;
     - the string names more than the per-string bound of distinct ids;
     - a visibility check fails.
   - **Confidentiality is per entry.** Whether a *hidden* id is withheld never depends on page size, ordering or other rows. Only whether a *visible* id in prose is kept may depend on them.
   - The numeric bounds live in code (`auditLineageMaxHops`, `lineageTextMaxIDs`, `lineageTextMaxLoads`). The ADR fixes only that the bounds exist and fail closed.
6. **Output shape.**
   - A redacted exact value is removed and replaced by `"<key>_redacted": true`.
   - A redacted id inside a string or slice becomes `[redacted run]`.
   - A map key that names a hidden id is dropped, together with its value.
   - Markers never contain the redacted value.
   - Hidden, deleted and non-run ids render the same way, so redaction does not reveal whether a row exists.
   - There is no response-level redaction flag today.
7. **Rows without a run** skip the ancestor walk. Their payload is still subject to the free-text and structured-reference rules.
8. **The chain stays whole.**
   - Projection happens at read time only. No audit row is ever changed.
   - Envelope fields describe the row's own run, which row admission has already authorized.
   - Hash fields returned beside a projected payload must not let a caller confirm a redacted value (see D3).

**Consequences.**
- Audit consumers, both agents and the UI, must accept the redaction markers and the envelope payload described in 6.
- Unprojected reads become an explicit, separately authorized class. Unprojected output is the exception, not the default, for new surfaces.
- Verification tooling keeps byte-complete access through the surfaces in 3.

**Tracked deviations.** Today's code does not yet meet the policy above in these places. Each one has an owner issue, and is closed when that issue lands.

| # | Deviation from the decision | Issue | Closure |
|---|---|---|---|
| D1 | Structured references (identifier keys) are redacted only when they are in the ancestor hidden set. Non-ancestor hidden runs, and deleted parents whose link was nulled, stay verbatim. (Decision 4) | #6322 | The structured-reference visibility check, with RED arms |
| D2 | `chain=true` checks only the path run and returns `parent_run_id` descendants unchecked. Cookie sessions skip `read:audit`. The exports filter by account but not by repository. `fishhawk_verify_run` has the same exposure. (Decision 3) | #6325 | Per-descendant checks, the export repository filter, and stated verify_run authorization |
| D3 | `entry_hash` and `prev_hash` are returned beside projected payloads, so a caller holding a candidate id can confirm it. (Decision 8) | #6328 | Hashes withheld on projected entries |
| D4 | Envelope fields are unverified. The `actor_subject` of a row may name another run's token. For account-less callers on the global feed, row admission is wider than projection. (Decision 8) | #6329 | Writer inventory, then projection or an accepted rationale |
| D5 | Only canonical 8-4-4-4-12 UUIDs are detected. Short or hyphenless run ids in prose pass through. (Decision 4) | #6330 | Accept, or detect the extra forms |
| D6 | The watch-events and diagnostics routes are not yet classified. (Decision 2) | #6329 | Classified as projected, or listed as unprojected |

### Intake signals (advisory)

Derived automatically when this item was filed. Everything below is a candidate for a human: nothing was closed, relabelled or transitioned.

**Possible duplicates**
- none found

**Parent epic suggestion**
- none

**Provisional score**
- 2.0, citing S4, U4
  - **S4** — Missing the structure the loop needs: absent Done-means, missing label namespace, unlinked parent epic, unrecorded `depends_on` edge, `boarded:false`. Objective and reversible — the `hygiene` action class.
    (no parent epic linked)
  - **U4** — Blocks nothing, and nothing blocks it. Schedule on value alone.
    (no depends_on edge declared)

Scanned 300 existing item(s); the scan window was truncated, so an older duplicate may be missed.

<!-- fishhawk-intake:v1 {"score":{"value":2,"citations":[{"rubric_id":"S4","quote":"Missing the structure the loop needs: absent Done-means, missing label namespace, unlinked parent epic, unrecorded `depends_on` edge, `boarded:false`. Objective and reversible — the `hygiene` action class.","note":"no parent epic linked"},{"rubric_id":"U4","quote":"Blocks nothing, and nothing blocks it. Schedule on value alone.","note":"no depends_on edge declared"}],"unscored":false},"degraded":false,"scanned_items":300,"window_truncated":true,"duration_ms":2801} -->
