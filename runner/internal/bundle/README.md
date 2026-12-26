# runner/internal/bundle

`*.jsonl.gz` trace-bundle pack/unpack per ADR-007 (#71). The manifest is a wire format shared with `backend/internal/bundle` — the two `ManifestData` structs live in separate Go modules with **no schema-sync CI** (the bundle is a wire format, not a JSON Schema), so add fields on both sides in lockstep; a shared golden under `testdata/wire/` pins a new field where one exists (see Verify pin claim).

## Category-A signal (E8.5 / #163)

The runner stamps category-A failures into the bundle manifest: `ManifestData` carries `AgentFailed bool` + `AgentFailureReason string` (both `omitempty`, so older bundles parse as `AgentFailed=false`); `runner/cmd/fishhawk-runner/main.go` sets them when `agent.Result.FailureCategory == "A"`.

The backend's `bundle.ExtractManifest` reads the field; the trace handler in `server/trace.go` routes to `run.FailStage(stageID, run.FailureA, reason)` when `AgentFailed` is true, skipping both the policy re-evaluation and the `awaiting_approval` advance (no plan exists when the agent fails). The one exception is `AgentFailureCategory == "C"`, which fails the stage category C instead (#5412; see "Amendment-park flags" below).

ADR-007 (#71) records the additive change.

## Push forward-gate booleans

The same lockstep rule governs three mutually-exclusive booleans — exactly one of the three may be set per stage kind, and each is `omitempty` → false on older bundles:

- **`PushAndOpenPR bool` (#742):** the runner stamps it for standalone implement stages; the trace handler reads it in `pushAndOpenPRGated` to forward-gate the implement terminal transition onto the `/pull-request` upload — see the push-and-open-pr advancement invariant in `docs/ARCHITECTURE.md` §4.2.1.
- **`PushToSharedBranch bool` (#771, mutually exclusive with `PushAndOpenPR`):** extends the same forward-gate to decomposed children. The runner stamps it for decomposed-child implement stages; the trace handler reads it in `childPushGated` to defer the child's terminal transition onto a `/pull-request` `{outcome:"pushed"}`/`{outcome:"failed"}` report — closing the decomposition-child analogue of the #742 zombie.
- **`PushFixup bool` (#794, mutually exclusive with both):** extends the forward-gate to fix-up re-dispatches. The runner stamps it for fix-up implement passes; the trace handler reads it in `fixupPushGated` to defer the fix-up's terminal transition onto a `/pull-request` `{outcome:"fixup_pushed"}`/`{outcome:"failed"}` report — closing the fix-up analogue of the #742 zombie, where the un-gated fix-up swallowed a push/compile-gate failure and let the implement re-review approve an unlanded diff.

## Bounds (#5535)

Pack never writes a bundle the backend's bounded reader must refuse, and Open reads with the same bounds. Both constants are KEEP IN SYNC with `backend/internal/bundle`: `MaxLineBytes` (16 MiB) caps one decompressed line, measured as `json.Marshal` output (HTML escaping included) without its `\n`, and `MaxDecompressedBytes` (256 MiB) caps the whole decompressed stream. `agent.MaxTraceLineBytes` equals `MaxLineBytes`. `MaxBundleBytes` (64 MiB) still caps the gzipped output.

`Open` reads through an `io.LimitedReader` of `MaxDecompressedBytes+1` and fails with `ErrDecompressedTooLarge` past it, and with `ErrLineTooLong` on a line over `MaxLineBytes`.

`Pack` marshals every line first, applies the bounds, then hashes the final lines and writes the trailer, so the trailer's hash and `event_count` describe exactly what ships. Count the emitted lines between manifest and trailer, including placeholders. Captured events named `child_pr_body` are discarded before numbering on both variants.

- **Per line.** An ordinary event over `MaxLineBytes` becomes a `KindEventElided` (`event_elided`) placeholder with the original `seq` and `ts`. Its data (`ElidedEventData`) carries `elided_kind`, `original_bytes`, the `sha256` of the original line, `bound: "line"`, `max_line_bytes`, and a bounded `excerpt_head`/`excerpt_tail`. Pack takes these from the bytes it is given, so in the redacted variant they come from the already-redacted event. A `verify_run` line is never elided wholesale: only its `output` becomes a head+tail excerpt with an elision marker, and `output_elided_bytes` is added. `head_sha`, `tree_sha`, `change_id`, `command`, `exit_code` and `outcome` keep their values, because the backend's `ExtractHeadSHA`, `ExtractVerifyHead` and `ExtractVerifyIdentity` read them.
- **Total.** If the manifest, events and trailer exceed `MaxDecompressedBytes`, ordinary events are elided largest first (ties: higher `seq` first, `bound: "total"`) until the total fits, then `verify_run` outputs are trimmed largest first.
- **Fail closed.** A manifest, `git_diff`, `gate_evidence` or `policy_event` line over `MaxLineBytes`, or a `verify_run` still over it after trimming (or with no string `output`), fails with `ErrLineTooLarge`. A bundle still over the total after both passes fails with `ErrDecompressedTooLarge`. The backend reads those kinds (`ExtractManifest`, `ExtractDiff`, `ExtractGateEvidence`, `ExtractScopeDrift`, `ExtractScopeAmendmentsFolded`), so dropping one would change what it decides.
- **Log.** Each elision writes `{"event":"bundle_event_elided", run_id, stage_id, variant, kind, seq, original_bytes, sha256, bound}` and each trim writes `bundle_verify_output_trimmed` to `PackInputs.Log`; nil writes to `os.Stderr`. `variant` is `PackInputs.LogVariant`, omitted when empty; the runner passes its log sink with `raw` and `redacted`.

The tests inject small bounds through the unexported `pack`/`open` (`packLimits`).

## Optional child PR handoff (ADR-174, #6199)

`PackWithChildPRBody(in, events, body)` takes a **separate** complete, pre-redacted, footer-free body from the runner. The caller owns peer negotiation, a complete sidecar read and redaction before JSON encoding. Use only on a successful, unparked child implement pass. `LogVariant` must be `redacted` and only the shared-branch push flag can be set. Raw and local diagnostic packs stay on `PackBytes`. Neither captured events nor `gate_evidence` supply this record.

1. Pack the baseline normally, including ordinary elision and verify trimming. Freeze its lines and times. A baseline failure is fatal.
2. Trial one additional v1 line, `kind: "child_pr_body"` with just `{"body":"…"}` in `data`. Recompute sequence, time, event count and trailer. Measure the escaped lines including the trailer, the full stream including every LF, and the closed gzip against the bounds above. No existing event yields space to this line. The line is never cut, elided or logged.
3. `Baseline` is available for legacy delivery and retries. A nil `Candidate` with `Omitted` equal to `line`, `total`, `compressed`, `ineligible` or `invalid_body` means send only the baseline. A non-size packing error still fails the pack. Sign the bytes selected for each delivery. An earlier candidate or a baseline acknowledgment cannot confirm a copy.

The storage identity is SHA-256 of the **compressed** object. The trailer hashes preceding JSONL bytes including terminators. The body comparison hashes the complete decoded UTF-8 bytes before JSON escaping or report fitting, preserving CRLF, LF and spaces. Only a live comparison with protected expectations bound to the successful push can verify recovery. Missing proof means unknown. A cut or a size drop alone says nothing about recovery. The existing authorized trace can expose superseded or unpublished drafts, redaction can miss sensitive data, and replacement or expiry can remove a copy. Without a commit sidecar the existing commit-message fallback can already put the full PR description, including a tail omitted from a report, in Git on a child push or a synthesized checkpoint. Neither Git nor a prior draft proves recovery.

The handoff is untrusted narrative outside the prompt channels. Under ADR-167 a future prompt manifest should account separately for each consulted child implement self-report from `gate_evidence.data.fixup_counterfactuals` with its source reference and available/rendered byte counts. Record compacted rows as truncated and omitted rows as dropped with reasons. No narrative or private comparison data belongs in that channel.

`testdata/wire/child_pr_handoff.json` pins the signed bytes. Expand `{{x:N}}` to N ASCII x bytes. The request strings retain field order and Go JSON HTML escaping, with no terminal LF. The trace uses the decoded base64 gzip verbatim. Sign the binary SHA-256 with the fixture's test-only Ed25519 key. The prompt fetch signs the hash of `prompt:<stage_id>`. The capability headers and response projections are unsigned. `TestPack_ChildPRBodyRetained` and the backend's `TestChildPRBundleMatch` check the same artifacts.

## Verify pin claim (#5535)

`ManifestData.VerifyPinHeadSHA` (`verify_pin_head_sha`, `omitempty`) is the commit the runner pinned at `refs/fishhawk/checkpoints/<run>/<stage>-verify` before the trace upload. It is a CROSS-MODULE WIRE CONTRACT with `backend/internal/bundle.Manifest.VerifyPinHeadSHA`, pinned by the shared golden `testdata/wire/bundle_manifest_verify_pin.json`: `TestPack_ManifestVerifyPinGolden` packs a fixed `PackInputs` and asserts the manifest data equals it, and asserts the manifest line is unchanged when the field is empty.

## Amendment-park flags (#5412)

Two `omitempty` manifest fields, set through `PackInputs`, carry the amendment-pending park. Unset, neither key is written, so every existing manifest (and the verify-pin golden above) is byte-identical.

- `AmendmentParkPending` (`amendment_park_pending`) marks a park-bound implement stage: its agent phase ended with a mid-stage scope amendment still pending, the runner skipped the committed gates, and it will POST `/pull-request` outcome `amendment_park` after this upload. The backend's trace handler records the trace, `trace_uploaded` and the cost, then HOLDS the stage at `running`: no policy re-evaluation, no implement review, no transition past `running`. The runner sets it only when the prompt advertised `supports_amendment_park`, so a backend that would ignore the flag never sees it. Like `push_fixup`, it defers the stage's terminal transition onto a later `/pull-request` report.
- `AgentFailureCategory` (`agent_failure_category`) qualifies `agent_failed`. `"C"` makes the backend fail the stage category C at trace time, for an empty or a non-empty diff; this is the scope-amendment wait-expired pass that could not park. `""` or any other value keeps the historical category A.

Both are CROSS-MODULE WIRE CONTRACTS with `backend/internal/bundle.Manifest`, pinned by the wirecontract `bundle_manifest` pair (ModeExact) and the shared golden `testdata/wire/amendment_park_manifest_flags.json` (`park_pending` and `wait_expired_failed`). `TestPack_AmendmentParkFlags_MatchGoldenAndOmitByDefault` packs each case and asserts the manifest data equals it; the backend's `TestExtractManifest_AmendmentParkFlags` and its trace-handler tests decode the same golden.
