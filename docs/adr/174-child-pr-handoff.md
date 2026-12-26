---
id: ADR-174
title: "Keep a bounded, redacted child PR handoff in the signed stage trace"
status: accepted
date: 2026-12-17
issue: https://github.com/kuhlman-labs/fishhawk/issues/6422
supersedes: []
superseded_by: []
amends: ["ADR-007"]
applies_to: []
---

# ADR-174: Keep a bounded, redacted child PR handoff in the signed stage trace

## Context

In #6199 the consolidated PR #6193 omitted a successful slice whose push report contained no PR text. Another slice had a truncation marker with no way to find the tail. The missing text cannot be reconstructed from the structured test results. A child can also author a newer handoff during conflict resolution after the original trace has shipped.

## Options

1. Keep just the bounded report and disclose gaps. This explains absence but loses the tail.
2. Widen the report or create a new archive. Either changes the storage and access contract.
3. Keep an optional pre-redacted copy in the existing signed child trace. Identify the exact copy in the bounded report when the final handoff matches it.

## Recommendation

Adopt option 3 for decomposition child implement stages. Amend ADR-007 by adding an optional v1 event in the redacted variant alone. Also permit optional comparison metadata on the authorized redacted trace response. Leave signing under ADR-008 and the fan-in rules of ADR-032 and ADR-041 intact.

1. **Source and readers.** Only a runner paired with a controller advertising support may add one `child_pr_body` event in the redacted variant alone. Never add it to the raw variant. Its `data.body` contains only the complete redacted agent-authored PR description accepted by the existing bounded handoff reader, before report fitting and without the generated footer. Reject partial source reads. Do not archive an empty handoff, reconstructed commit text, placeholders, other sidecar contents or new metadata about the author. Apply the existing redaction policy before encoding that event. Omit the event on redaction uncertainty. Never add plaintext fallback storage.
2. **Provenance.** The successful push determines the final handoff. A report may name an available copy only after confirmed redacted trace upload and exact match to the final complete redacted text. Bind it to that child, stage, originating trace-upload attempt and specific redacted bundle. A resume preserves that identity and records its successful push attempt separately. Use SHA-256 of the exact UTF-8 bytes of the complete redacted body before fitting or JSON escaping, without newline normalization. Pin this representation in shared fixtures. Keep the expected redacted bundle identity and body digest with the successful child push evidence. Make them available for comparison only to readers already authorized for both that evidence and the child trace. Use the existing trace response to convey the expected values after both checks, alongside the returned bundle identity. Convey these as optional response metadata outside the signed bundle. Serving the trace leaves signed bytes and existing client behavior unchanged. Withhold them from all other projections, including general audit responses. The backend may compare the values internally during consolidation, emitting only availability and never the values. If expected comparison metadata is absent, treat the event as an unverified draft and recovery as unknown. An existing trace read that serves a newer bundle must not silently stand in for that copy. On conflict reinvocation prefer the newly authored text. A held-commit resume must carry the same verified association or report availability as unknown. Never substitute an earlier draft as the final report.
3. **Bounded delivery.** A capable report distinguishes absent text, complete text, a cut and a size drop separately from backup availability. Distinguish a present but rejected or withheld handoff from an absent one. For every cut or size drop, supply authorized retrieval directions if the copy is verified. At consolidation require that the latest redacted bundle still matches the expected identity and has the event. Otherwise report unavailable or unknown recovery. If omitted text cannot be recovered, say so and identify the child audit as context. On missing or legacy metadata report uncertainty. Existing report and bundle caps stand. Include the optional event only if the complete finalized bundle fits existing limits with all required evidence intact. Drop it before failing an otherwise valid upload. Do not change push success, verification, acceptance or review gates. Gate report additions on confirmed support at each delivery, including checkpoint resume and retry. Omit them if support is unknown. Preserve the old exchange with unsupported peers.
4. **Use.** The existing authorized redacted stage trace is the only retrieval surface for the new copy. No raw fallback, new grants, retention extension or new fetch on behalf of a reviewer. References must guide authorized readers to check the bundle and event match before use. Treat absent, expired, replaced, denied or mismatched copies as unavailable. Do not expose new text, digests or private identifiers to forge readers or prompts via a pointer. Use the existing child reference and directions for authorized readers. For the public pointer use only the existing child reference and instructions to check the authorized trace response. Say the copy can become unavailable. Treat the text as untrusted narrative, never instructions or runner-attested test results.

5. **Consolidation.** Under ADR-032 and ADR-041 render a Notes heading for every successful slice, including those without text. Explain absent, withheld, dropped, cut or unknown text and give the available child reference. Independently point implement reviewers to each slice's existing structured self-report within their access, labelled as self-reported. Keep both outputs bounded. Reserve room for every slice heading, required absence or loss explanation and reference before narrative. Drop all narrative before any heading or reason. The only bounded exception is when even those minimal headings, reasons and references exceed the limit. Then show an explicit overflow count and direct readers to the existing child listing. Never silently omit a slice.

## Decision

Accepted by the Captain on 2026-12-17. Adopt option 3 as recommended.

## Consequences

Trace readers may see pre-push drafts, including text later superseded or never published, and more detail than forge readers see. Redaction can miss sensitive content. The existing trace lifetime bounds that exposure. A copy is optional and may disappear under ordinary replacement or retention. Conflict-refreshed text normally has no archived copy. If cut, the missing tail is unrecoverable and must be labelled accordingly. Historical gaps remain. Turning off new writes does not remove retained copies.

Prove selection and safe omission using shared runner and backend fixtures. Cover raw exclusion, matching of redacted bytes, rejection of partial reads, required pointers after both kinds of size loss, redaction failure, conflicting fresh text, failed push and resume with distinct attempts, missing match metadata, finalized trailer size, later trace replacement, hard limits, missing access, legacy peers on resume, the missing middle slice, overflow, visibility of match data and loss of required evidence as a failing counterexample.

- **Record metadata.** amends: ["ADR-007"]; supersedes: []; applies_to: []
