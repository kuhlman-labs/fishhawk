// Package bundle reads the *.jsonl.gz trace bundle wire format
// produced by runner/internal/bundle. The runner's package owns
// pack semantics; this package owns the read side, kept narrow to
// what backend handlers actually need.
//
// We deliberately don't import the runner package: backend and
// runner are separate Go modules, and the read-side surface is
// small enough (~100 lines) that the duplication is cheaper than
// promoting bundle to a shared module.
//
// The reader doesn't verify integrity — the trace upload handler
// already verified the Ed25519 signature over the raw bundle bytes
// before this package sees them. That signature commits to every
// byte we're about to parse; a tamper between sig-verify and
// extract is implausible without something like a library bug.
package bundle

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/policy"
)

// EventKindGitDiff is the event the runner emits ahead of policy
// evaluation. The backend's policy re-evaluation path reads from
// this event rather than re-running git on the customer's filesystem
// (which the backend doesn't have access to).
const EventKindGitDiff = "git_diff"

// EventKindManifest is the bundle's first line. Carries
// ManifestData; the trace handler reads it for the agent_failed
// signal and the bundle schema version.
const EventKindManifest = "manifest"

// EventKindPolicyEvent is the kind the runner stamps on side-channel
// policy observations that aren't the git_diff itself — notably the
// scope_drift event read by ExtractScopeDrift.
const EventKindPolicyEvent = "policy_event"

// EventKindVerifyRun is the kind the runner stamps on a committed-tree
// verify run (#651). Its payload carries the throwaway committed-tree
// WIP-commit head_sha, read by ExtractHeadSHA as the #797 implement-review
// idempotency key.
const EventKindVerifyRun = "verify_run"

// EventKindGateEvidence is the kind the runner stamps on the single
// synthesized gate-evidence event (#963): a bounded, pre-redacted
// digest of the stage's deterministic gate results (verify runs,
// verify summary, infra-flake retries, scope-enforcement facts,
// constraint violations) composed by the runner's composeGateEvidence
// immediately before packing, so both bundle variants carry it. Read
// by ExtractGateEvidence for the implement-review prompt.
const EventKindGateEvidence = "gate_evidence"

// Manifest mirrors runner/internal/bundle.ManifestData. Backend
// owns the read side; agreeing field-by-field with the runner is
// the contract — there's no schema-sync CI for this format
// (it's the wire format, not a JSON Schema), so add fields on
// both sides in lockstep. (E8.5 #163 added AgentFailed +
// AgentFailureReason.)
type Manifest struct {
	BundleSchema string `json:"bundle_schema"`
	RunID        string `json:"run_id"`
	StageID      string `json:"stage_id"`
	Agent        string `json:"agent"`
	Model        string `json:"model,omitempty"`
	// InputTokens / OutputTokens are the agent-reported token split,
	// added on the runner side alongside Model (#649). The backend's
	// cost rollup (backend/internal/cost) reads them from the signed
	// manifest to compute the authoritative per-run cost — control-
	// plane-side, not trusted from a runner span. Older bundles omit
	// the fields and decode to 0 (recorded as zero-cost). Keep in
	// lockstep with runner/internal/bundle.ManifestData.
	InputTokens  int `json:"input_tokens,omitempty"`
	OutputTokens int `json:"output_tokens,omitempty"`
	// CacheReadInputTokens / CacheWriteInputTokens are the prompt-cache split
	// of the input side (ADR-044 / #1349), added on the runner side alongside
	// InputTokens. The backend's cost rollup (backend/internal/cost) reads them
	// from the signed manifest and prices cache reads at the family discount
	// and cache writes at the premium via cost.FromManifestWithCache, instead
	// of the flat input rate. InputTokens is the FRESH (cache-exclusive) input;
	// these are the read and write portions. Older bundles omit the fields and
	// decode to 0 (priced as no cache). Keep in lockstep with
	// runner/internal/bundle.ManifestData.
	CacheReadInputTokens  int    `json:"cache_read_input_tokens,omitempty"`
	CacheWriteInputTokens int    `json:"cache_write_input_tokens,omitempty"`
	GeneratedAt           string `json:"generated_at"`
	AgentFailed           bool   `json:"agent_failed,omitempty"`
	AgentFailureReason    string `json:"agent_failure_reason,omitempty"`
	// RunnerKind is the runner's self-observed execution channel
	// (`github_actions` | `local`, #1346 / ADR-045). The trace handler
	// reads it and LOCKS the run's runner_kind to it (correcting the
	// creation-time hint), closing the #1344 local-loop wedge where an
	// omitted runner_kind:local defaulted to github_actions and the drive
	// waited on a phantom GitHub-Actions runner.
	//
	// Unlike migration 0024's note that "the runner never self-declares"
	// (which guarded against a FALSIFIABLE claim), this self-report rides
	// INSIDE the signed bundle manifest: the per-run Ed25519 signature over
	// the raw bytes makes it tamper-evident, hence attestable. The verifier
	// does NOT read runner_kind (provenance metadata, not a hash input), so
	// the rehash invariant is unaffected. Older bundles omit it and decode
	// to "" — treated as no report, skipping reconciliation. Keep in
	// lockstep with runner/internal/bundle.ManifestData.
	RunnerKind string `json:"runner_kind,omitempty"`
	// PushAndOpenPR signals an implement stage that will commit + push +
	// open a PR after the trace upload. The trace handler reads it to
	// forward-gate the implement stage's terminal transition onto the
	// /pull-request upload (#742), closing the zombie-run hole where a
	// commit/push failure stranded the run at review with a null PR. Older
	// bundles (and every non-PR-opening stage) omit it and decode to false,
	// preserving the prior trace-driven transition. Keep in lockstep with
	// runner/internal/bundle.ManifestData.
	PushAndOpenPR bool `json:"push_and_open_pr,omitempty"`
	// PushToSharedBranch signals a decomposed-child implement stage that will
	// commit + push onto the shared parent branch after the trace upload
	// (without opening its own PR). The trace handler reads it to forward-gate
	// the child stage's terminal transition onto the /pull-request upload
	// (#771), closing the decomposition-child analogue of the #742 zombie:
	// a child reaching terminal succeeded with no code on the shared branch
	// after a commit/push failure, which the childcompletion sweeper would
	// then consolidate into a PR silently missing that child's work. Older
	// bundles (and every non-child stage) omit it and decode to false. Keep
	// in lockstep with runner/internal/bundle.ManifestData.
	PushToSharedBranch bool `json:"push_to_shared_branch,omitempty"`
	// PushFixup signals a fix-up re-dispatch implement stage that will commit
	// onto the EXISTING PR branch after the trace upload (updating the open PR
	// rather than opening a new one). The trace handler reads it to forward-gate
	// the fix-up stage's terminal transition onto the /pull-request upload
	// (#794), closing the fix-up analogue of the #742/#771 zombies: a fix-up
	// re-dispatch reaching terminal succeeded after a commit/push/compile-gate
	// failure, so the implement re-review approves an unlanded diff and the #788
	// recovery never fires. Older bundles (and every non-fix-up stage) omit it
	// and decode to false. Keep in lockstep with
	// runner/internal/bundle.ManifestData.
	PushFixup bool `json:"push_fixup,omitempty"`
	// VerifyPinHeadSHA is the commit the runner pinned at
	// refs/fishhawk/checkpoints/<run>/<stage>-verify before the trace upload,
	// after a passing committed verify on a push-gated implement stage
	// (#5535). The trace handler's trace-time failure arms name it in the
	// stage's failure reason (verifyPinClause), read through PeekManifest so a
	// bundle whose later line is unreadable still names it. Older bundles and
	// unpinned stages omit it and decode to "", which renders no clause.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag MUST stay byte-identical to
	// runner/internal/bundle.ManifestData.VerifyPinHeadSHA. Pinned by the
	// shared golden testdata/wire/bundle_manifest_verify_pin.json, which the
	// runner bundle test writes and this package's test decodes, and by the
	// wirecontract bundle_manifest pair.
	VerifyPinHeadSHA string `json:"verify_pin_head_sha,omitempty"`
	// AmendmentParkPending signals an implement stage whose agent phase ended
	// with a mid-stage scope amendment still pending and which the runner will
	// PARK (#5412): it skipped the committed gates and will POST /pull-request
	// outcome amendment_park after this upload. The trace handler records the
	// trace, the trace_uploaded entry and the cost, then HOLDS the stage at
	// running: no policy re-evaluation, no implement review and no transition
	// past running, so the park CAS (running only) can win. Older bundles omit
	// it and decode to false.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag MUST stay byte-identical to
	// runner/internal/bundle.ManifestData.AmendmentParkPending. Pinned by the
	// shared golden testdata/wire/amendment_park_manifest_flags.json and by the
	// wirecontract bundle_manifest pair.
	AmendmentParkPending bool `json:"amendment_park_pending,omitempty"`
	// AgentFailureCategory qualifies AgentFailed (#5412). "C" makes the trace
	// handler fail the stage category C (a wait-expired pass that could not
	// park); "" or any other value keeps the historical category A. It is
	// meaningless without AgentFailed. Older bundles omit it and decode to "".
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag MUST stay byte-identical to
	// runner/internal/bundle.ManifestData.AgentFailureCategory. Pinned by the
	// shared golden testdata/wire/amendment_park_manifest_flags.json and by the
	// wirecontract bundle_manifest pair.
	AgentFailureCategory string `json:"agent_failure_category,omitempty"`
}

// Errors callers may want to switch on.
var (
	// ErrBadGzip means the bundle's gzip frame couldn't be opened
	// (truncated, wrong magic). Distinct from a parse error so the
	// upload handler can surface "your trace bundle is corrupt"
	// rather than "your event stream is malformed."
	ErrBadGzip = errors.New("bundle: gzip frame invalid")

	// ErrNoDiffEvent means the bundle parsed cleanly but contained
	// no git_diff event. Returned by ExtractDiff so the caller can
	// distinguish "bundle had no diff" (skip policy re-eval) from
	// "bundle was malformed."
	ErrNoDiffEvent = errors.New("bundle: no git_diff event found")

	// ErrNoManifest means the bundle's first line wasn't a manifest
	// record, or the bundle parsed but had zero lines. The trace
	// handler treats this as a malformed upload and rejects the
	// request rather than guessing at the missing context.
	ErrNoManifest = errors.New("bundle: manifest line missing or first line had wrong kind")

	// ErrNoHeadSHA means the bundle parsed cleanly but carried no
	// verify_run event with a non-empty head_sha (the common no-verify
	// case, or a bundle whose only verify_run events were gate-skipped /
	// infra-failed and so carry an empty head_sha). Returned by
	// ExtractHeadSHA so the caller can fail open — an absent head_sha must
	// never suppress the implement-review dispatch (#797). Mirrors
	// ErrNoDiffEvent.
	ErrNoHeadSHA = errors.New("bundle: no verify_run event with a head_sha found")

	// ErrNoVerifyTreeSHA means the bundle parsed cleanly but carried no
	// verify_run event with a non-empty tree_sha (no committed-tree gate
	// ran, an older runner, or every verify_run was gate-skipped). Returned
	// by ExtractVerifyTreeSHA / ExtractVerifyIdentity so the caller can fail
	// open (#3655): an absent tree must never suppress a review dispatch — it
	// only disables the review_head_mismatch check for that round (no
	// authoritative event means no change identity to pair with it either).
	// Mirrors ErrNoHeadSHA.
	ErrNoVerifyTreeSHA = errors.New("bundle: no verify_run event with a tree_sha found")

	// ErrNoGateEvidence means the bundle parsed cleanly but carried no
	// gate_evidence event — the ordinary case for older bundles (runners
	// predating the emitter) and for stages where no gate ran (the runner
	// composes nil when there is no verify_run/verify_summary/policy_event
	// to digest and no runner-owned record: gate isolation, counterfactual
	// observations or demand sources). Returned by ExtractGateEvidence so
	// the caller can fail open: an absent evidence event must never block
	// or alter the implement-review dispatch, only omit the prompt's Gate
	// evidence section. Mirrors ErrNoHeadSHA.
	ErrNoGateEvidence = errors.New("bundle: no gate_evidence event found")
)

// Line is the on-the-wire envelope for one JSONL line. Mirrors
// the runner's bundle.Line shape; we redefine here to avoid the
// cross-module import.
type Line struct {
	Seq       int             `json:"seq"`
	Timestamp time.Time       `json:"ts"`
	Kind      string          `json:"kind"`
	Data      json.RawMessage `json:"data,omitempty"`
}

// gitDiffPayload mirrors the runner's payload struct exactly.
// Adding fields requires both sides to agree. The `patch` /
// `patch_truncated` json tags — and the per-file `old_path` tag on
// gitDiffEntry (#2398) — MUST stay identical to the runner's
// gitDiffPayload / gitDiffFile (runner/cmd/fishhawk-runner/main.go) —
// this is the runner↔backend wire contract, not a JSON Schema, so the
// two sides move in lockstep. Patch is additive: older bundles omit it
// and decode to an empty string (#585). Insertions/Deletions are likewise
// additive and `omitempty` (#1137): they carry the staged-diff numstat
// totals so the MCP server reports diff stats from the event rather than
// re-deriving them from the operator checkout's HEAD, which per-run
// worktree isolation no longer carries the run's commit.
type gitDiffPayload struct {
	Kind           string         `json:"kind"`
	BaseRef        string         `json:"base_ref"`
	Files          []gitDiffEntry `json:"files"`
	NumFiles       int            `json:"num_files"`
	Patch          string         `json:"patch,omitempty"`
	PatchTruncated bool           `json:"patch_truncated,omitempty"`
	Insertions     int            `json:"insertions,omitempty"`
	Deletions      int            `json:"deletions,omitempty"`
}

// gitDiffEntry mirrors the runner's gitDiffFile
// (runner/cmd/fishhawk-runner/main.go). OldPath carries the rename/copy
// SOURCE path for R/C rows (#2398); the `old_path` json tag MUST stay
// identical to the runner's gitDiffFile — the runner↔backend wire
// contract. Additive and `omitempty`: older bundles omit the key and
// decode to an empty OldPath, no error and no fabricated default.
type gitDiffEntry struct {
	Path    string `json:"path"`
	Status  string `json:"status"`
	OldPath string `json:"old_path,omitempty"`
}

// scopeDriftPayload mirrors the runner's scope_drift policy_event
// payload exactly. The emitter is computeAndEmitDiff
// (runner/cmd/fishhawk-runner/main.go), which builds it via
// agent.MakePayload(map[string]any{"check":"scope_drift",
// "outcome":"excluded","undeclared":[...]}). Like gitDiffPayload this
// is a lockstep runner↔backend wire contract, not a JSON Schema — the
// `check` / `undeclared` json tags MUST stay identical to the emitter
// or ExtractScopeDrift silently reads nothing.
type scopeDriftPayload struct {
	Check      string   `json:"check"`
	Outcome    string   `json:"outcome"`
	Undeclared []string `json:"undeclared"`
}

// scopeAmendmentsFoldedPayload mirrors the runner's
// scope_amendments_folded policy_event payload exactly. The emitter is
// refreshScopeAmendments (runner/cmd/fishhawk-runner/main.go), which
// builds it via agent.MakePayload(map[string]any{
// "check":"scope_amendments_folded", "added":[...]}). Unlike the
// scopeDriftPayload (a PRE-fold snapshot), this is the authoritative
// per-commit FOLD record — exactly the approved-amendment paths the
// runner folded into cfg.scopeFiles for this commit. Like scopeDriftPayload
// this is a lockstep runner↔backend wire contract, not a JSON Schema — the
// `check` / `added` json tags MUST stay identical to the emitter or
// ExtractScopeAmendmentsFolded silently reads nothing.
type scopeAmendmentsFoldedPayload struct {
	Check string   `json:"check"`
	Added []string `json:"added"`
}

// verifyRunPayload mirrors the runner's verify_run event payload
// (verifyRunEvent in runner/cmd/fishhawk-runner/main.go). Only head_sha
// and tree_sha are read here; like the other payloads this is a lockstep
// runner↔backend wire contract, not a JSON Schema, so the `head_sha` and
// `tree_sha` json tags MUST stay identical to the emitter.
type verifyRunPayload struct {
	HeadSHA string `json:"head_sha"`
	// TreeSHA is the tree object hash of the committed tree the gate
	// verified (#960). Read by ExtractVerifyTreeSHA (#3655).
	TreeSHA string `json:"tree_sha"`
	// ChangeID is the gated commit's CHANGE IDENTITY (#3665): a
	// `git patch-id --stable` sum over the diff that commit introduces against
	// its OWN parent, stamped by the runner's stampVerifyRunChangeID. Read by
	// ExtractVerifyIdentity as the reviewed-CHANGE identity, which replaced the
	// whole-tree comparison on the ship-side review_head_mismatch check: a
	// routine base advance re-stages the same change onto a different tree, so
	// the trees differ while the change ids match. Absent (decoding "") on an
	// older runner and on every degrade path, which the backend reads as
	// undecidable. Lockstep tag with the emitter.
	ChangeID string `json:"change_id"`
}

// GateEvidence mirrors the runner's gate_evidence event payload
// (composeGateEvidence in runner/cmd/fishhawk-runner/gateevidence.go).
// Like gitDiffPayload this is a lockstep runner↔backend wire contract,
// not a JSON Schema — every json tag here MUST stay identical to the
// composer or ExtractGateEvidence silently reads zero values. All
// free-text fields (verify output tails, summary/violation details)
// are pre-redacted by the runner via redaction.RedactDefault before
// the event is packed, so the evidence is safe to render into the
// review prompt even from the RAW bundle variant (the raw variant is
// what dispatches the implement review, before the redacted variant
// exists).
type GateEvidence struct {
	// VerifyRuns digests each committed-tree verify_run attempt:
	// command, exit, outcome classification, and a bounded output tail.
	VerifyRuns []VerifyRunEvidence `json:"verify_runs,omitempty"`
	// VerifySummary digests the once-per-stage verify_summary event.
	// Nil when the stage emitted none.
	VerifySummary *VerifySummaryEvidence `json:"verify_summary,omitempty"`
	// FlakeRetries counts verify_infra_flake_retry absorbs (#972).
	FlakeRetries int `json:"flake_retries,omitempty"`
	// ScopeFacts carries declared-vs-staged scope counts and the
	// drift-excluded path list. Nil when the runner had no scope data.
	ScopeFacts *ScopeFactsEvidence `json:"scope_facts,omitempty"`
	// PolicyViolations digests constraint-violation policy_events
	// (check + detail), excluding scope_drift which ScopeFacts carries.
	PolicyViolations []PolicyViolationEvidence `json:"policy_violations,omitempty"`
	// BindingAssertions digests the operator-declared binding-assertion
	// checks (#1171) the runner evaluated against the committed scope-only
	// tree, each with its satisfied verdict, so the implement review sees
	// which binding conditions were machine-verified. Nil when no
	// assertions were declared.
	BindingAssertions []BindingAssertionEvidence `json:"binding_assertions,omitempty"`
	// ScopeExemptions digests the agent's validated scope self-exemptions
	// (#1153): declared scope.files paths the agent deliberately left
	// unchanged and justified in-band, each with its reason, so the implement
	// review sees what was self-exempted and why. Nil when none were validated.
	ScopeExemptions []ScopeExemptionEvidence `json:"scope_exemptions,omitempty"`
	// FixupSelfReportDivergence carries the ADVISORY fix-up self-report
	// divergence (#1210): on a fix-up pass the agent CLAIMED a verify outcome
	// that disagreed with the committed-tree verify outcome the runner computed,
	// so the implement review can arbitrate the honesty flag. Nil (the byte-
	// identical default) when there was no fix-up pass, no claim, or claim and
	// reality agreed. The json tag MUST stay identical to the composer.
	FixupSelfReportDivergence *FixupSelfReportDivergenceEvidence `json:"fixup_selfreport_divergence,omitempty"`
	// FixupReportingObligations carries the agent's VALIDATED per-obligation
	// self-reports for a fix-up pass (#2737): one {id, status} entry per routed
	// REPORTING obligation the agent answered, each already fail-closed-validated
	// by the runner (shape-constrained `ob-N` id, known status literal, `met`
	// requires a record and `declined` requires a reason — the required text is
	// checked on the runner and NOT transmitted). The backend subtracts the `met` entries from the
	// declared obligation set it re-derives at implement-review time; the
	// remainder becomes the advisory fixup_reporting_obligation_undelivered
	// signal. Absent (the byte-identical default) when there was no fix-up
	// pass, no obligation was routed, or no entry survived validation. The json
	// tag MUST stay identical to the runner's composer — a one-sided edit
	// silently DISABLES the signal, which is why the pair is pinned from BOTH
	// modules against one shared literal JSON fixture.
	FixupReportingObligations []FixupReportingObligationEvidence `json:"fixup_reporting_obligations,omitempty"`
	// FixupCounterfactuals carries the agent's VALIDATED counterfactual
	// self-report for a fix-up pass (#3042): one
	// {control_path, kind, observed, restored} quad per control the pass added or
	// tightened and then counterfactually tested (kind runner-DERIVED, #3107),
	// each already fail-closed
	// validated by the runner (control_path a member of the declared scope.files
	// set, observed one of red|green|not_run, restored PRESENT in the sidecar,
	// and a required `record` narrative that is checked on the runner and NOT
	// transmitted). The implement re-review renders these under explicitly
	// AGENT-CLAIM authority, distinct from the runner-OBSERVED verify tail.
	// Absent (the byte-identical default) when there was no fix-up pass, the
	// agent reported none, or no entry survived validation. The json tag MUST
	// stay identical to the runner's composer — a one-sided edit silently
	// DISABLES the signal, which is why the pair is pinned from BOTH modules
	// against one shared literal JSON fixture.
	FixupCounterfactuals []FixupCounterfactualEvidence `json:"fixup_counterfactuals,omitempty"`
	// DiffCoverage carries the workflow-v1.6 `diff_coverage` measurement
	// (ADR-059 / #1888): the customer coverage command, its exit code, and
	// how much of the stage's added-line set the report showed as
	// executed. Non-nil WHENEVER the stage declared the constraint —
	// including the measured-with-zero case (a diff that added no coverable
	// lines), so the policy engine can distinguish "nothing to measure"
	// from "the runner never ran". Nil when the stage did not declare it.
	// The json tag MUST stay identical to the runner's composer; a drift
	// silently DISABLES the gate.
	DiffCoverage *DiffCoverageEvidence `json:"diff_coverage,omitempty"`
	// ApprovalConditionResponses carries the `Approval conditions:` section the
	// implement agent wrote at the end of its PROPOSED commit-message sidecar
	// (#3400), peeked by the runner at bundle-pack time — BEFORE the commit
	// exists — bounded (4 KiB, Truncated) and pre-redacted. It is agent-authored
	// free text and the implement review renders it ONLY inside an UNTRUSTED
	// envelope, framed as the agent's own response to each operator approval
	// condition to be VERIFIED against the diff. Nil (the byte-identical
	// default) on an older bundle or when no sidecar carried the section. The
	// json tag MUST stay identical to the runner's composer — a one-sided edit
	// silently DISABLES the signal, which is why the pair is pinned from BOTH
	// modules against one shared literal JSON fixture.
	ApprovalConditionResponses *ApprovalConditionResponsesEvidence `json:"approval_condition_responses,omitempty"`
	// GateIsolation records which ADR-063 isolation path the stage's gates
	// ran under (#2135): the runner's OWN recorded selection, flattened and
	// pre-redacted. Nil (the byte-identical default) on an older bundle or a
	// stage where no gate reached the runner's exec seam. It is a record of
	// HOW gates ran, never a gate verdict: an isolation-only payload carries
	// no verify run or summary.
	GateIsolation *GateIsolationEvidence `json:"gate_isolation,omitempty"`
	// CounterfactualObservations carries the RUNNER-OBSERVED outcome of each
	// plan-declared counterfactual (E85.3 / #4143), in spec order and capped
	// by the runner at 8 entries (plan.MaxCounterfactuals; the backend ingest
	// enforces the same cap). Each entry is the runner's own
	// execution record — distinct from FixupCounterfactuals, which is an agent
	// CLAIM. Nil (the byte-identical default) on an older bundle or a stage
	// that executed no counterfactual. The json tag MUST stay identical to the
	// runner's composer.
	CounterfactualObservations []CounterfactualObservationEvidence `json:"counterfactual_observations,omitempty"`
	// FlakeAbsorbed records an outside-only verify flake the runner absorbed
	// at the verify-fix loop's terminal failure (#4229): the tree passed one
	// scoped re-run of the untouched failing packages, not the full test
	// loop. Nil (the byte-identical default) on an older bundle or when
	// nothing was absorbed; an older fishhawkd ignores the member. It feeds
	// the stage-scoped verify_flake_absorbed audit row. The json tag MUST
	// stay identical to the runner's composer.
	FlakeAbsorbed *FlakeAbsorbedEvidence `json:"flake_absorbed,omitempty"`
	// FixupCommitClaims records the fix-up commit-message paragraphs the
	// runner's cross-check found UNBACKED by the pass's own git_diff (#4337):
	// an Item/Finding/Concern paragraph naming files or tests the diff touches
	// none of. Nil (the byte-identical default) on an older bundle, a non-fix-up
	// pass, or when every claim was backed or undecidable; an older fishhawkd
	// ignores the member. Agent-influenced: the runner charset-limits every
	// token, and a consumer rendering it re-validates. The json tag MUST stay
	// identical to the runner's composer.
	FixupCommitClaims *FixupCommitClaimsEvidence `json:"fixup_commit_claims_unbacked,omitempty"`
	// DemandSources records where each migrated repository demand field the
	// stage resolved came from (ADR-161 D6 steps 1-2, #5996): spec (with a
	// stage | workflow level), host_fallback (naming the deprecated variable,
	// never its value) or default. The runner's OWN record, capped by the
	// runner at 32 entries. Nil (the byte-identical default) on an older
	// bundle or a stage that resolved no demand; an older fishhawkd ignores
	// the member. Runner-reported, so a consumer normalizes it fail-closed
	// against the closed vocabulary before recording. The json tag MUST stay
	// identical to the runner's composer.
	DemandSources []DemandSourceEvidence `json:"demand_sources,omitempty"`
}

// DemandSourceEvidence is the flat record of one resolved demand field
// (ADR-161 D6 / #5996): Field is the spec field path; Source is spec |
// host_fallback | default; Level (stage | workflow) is set only on spec;
// Variable names the deprecated host variable only on host_fallback;
// DeclaredUnhonored marks a spec declaration the runner could not honour,
// resolved through the field's opted-in fallback. No value is carried.
//
// CROSS-MODULE WIRE CONTRACT: mirrors the runner's demandSourceEvidence
// (runner/cmd/fishhawk-runner/gateevidence.go), paired ModeExact in
// backend/internal/wirecontract and pinned from both modules by
// testdata/wire/demand_sources_evidence.json.
type DemandSourceEvidence struct {
	Field             string `json:"field"`
	Source            string `json:"source"`
	Level             string `json:"level,omitempty"`
	Variable          string `json:"variable,omitempty"`
	DeclaredUnhonored bool   `json:"declared_unhonored,omitempty"`
}

// FixupCommitClaimsEvidence is the #4337 commit-message claims cross-check
// member: Claims are the unbacked claim paragraphs (at most 16), Truncated
// reports that the runner found more.
//
// CROSS-MODULE WIRE CONTRACT: mirrors the runner's fixupCommitClaimsEvidence
// (runner/cmd/fishhawk-runner/gateevidence.go), paired ModeExact in
// backend/internal/wirecontract and pinned from both modules by
// testdata/wire/fixup_commit_claims.json.
type FixupCommitClaimsEvidence struct {
	Claims    []FixupCommitClaimEvidence `json:"claims"`
	Truncated bool                       `json:"truncated,omitempty"`
}

// FixupCommitClaimEvidence is one unbacked claim paragraph (#4337): Marker is
// its normalized lead (`Item 3`), FileRefs and TestNames the evidence tokens it
// names that the pass's diff does not change (TestNames only when the runner
// knew the patch).
//
// CROSS-MODULE WIRE CONTRACT: mirrors the runner's fixupCommitClaimEvidence
// (runner/cmd/fishhawk-runner/gateevidence.go), paired ModeExact in
// backend/internal/wirecontract and pinned from both modules by
// testdata/wire/fixup_commit_claims.json.
type FixupCommitClaimEvidence struct {
	Marker    string   `json:"marker"`
	FileRefs  []string `json:"file_refs,omitempty"`
	TestNames []string `json:"test_names,omitempty"`
}

// FlakeAbsorbedEvidence is the flat record of one absorbed outside-only verify
// flake (#4229): Iteration is the verify-fix iteration that absorbed it;
// TreeSHA the verified tree (its full verify failed, its scoped re-run
// passed); Packages the failing import paths and PackageDirs their
// repo-relative dirs; Tests the failing test names; FailedModules the modules
// scripts/test attested as failed; PatchCoverage the attested patch-coverage
// verdict. Every string is pre-redacted by the runner.
//
// CROSS-MODULE WIRE CONTRACT: mirrors the runner's flakeAbsorbedEvidence
// (runner/cmd/fishhawk-runner/gateevidence.go), paired ModeExact in
// backend/internal/wirecontract and pinned from both modules by
// testdata/wire/verify_flake_absorbed_evidence.json.
type FlakeAbsorbedEvidence struct {
	Iteration     int      `json:"iteration"`
	TreeSHA       string   `json:"tree_sha"`
	Packages      []string `json:"packages"`
	PackageDirs   []string `json:"package_dirs"`
	Tests         []string `json:"tests"`
	FailedModules []string `json:"failed_modules"`
	PatchCoverage string   `json:"patch_coverage"`
}

// CounterfactualObservationEvidence is the flat record of one executed
// plan-declared counterfactual (E85.3 / #4143): Index joins it to the approved
// plan's counterfactuals array; ControlPath / TestRun / TestPackage echo that
// entry; HeadSHA / TreeSHA name the verified head the runner's scratch clone
// was materialized at (empty when no verified tree existed); Baseline is the
// unmutated run's outcome (green | red | timeout | error | skipped); Observed
// is the verdict (red | green | timeout | error); Reason is a closed-enum
// cause, empty for red and green; DurationMS is the entry's wall-clock time
// and TimeoutSeconds the per-run bound; MutationSHA256 is the lowercase hex
// SHA-256 identifying the applied mutation (#4300), empty when none was
// applied. No go test output or test name is carried.
//
// CROSS-MODULE WIRE CONTRACT: mirrors the runner's
// counterfactualObservationEvidence (runner/cmd/fishhawk-runner/gateevidence.go),
// paired ModeExact in backend/internal/wirecontract and pinned from both
// modules by testdata/wire/counterfactual_observation.json.
type CounterfactualObservationEvidence struct {
	Index          int    `json:"index"`
	ControlPath    string `json:"control_path"`
	TestRun        string `json:"test_run"`
	TestPackage    string `json:"test_package"`
	HeadSHA        string `json:"head_sha,omitempty"`
	TreeSHA        string `json:"tree_sha,omitempty"`
	Baseline       string `json:"baseline"`
	Observed       string `json:"observed"`
	Reason         string `json:"reason,omitempty"`
	DurationMS     int64  `json:"duration_ms"`
	TimeoutSeconds int    `json:"timeout_seconds"`
	MutationSHA256 string `json:"mutation_sha256,omitempty"`
}

// GateIsolationEvidence is the flat gate-isolation record (#2135): Path is the
// precise gateiso path (container | clone-sandbox | clone | refused), Class
// the container | fallback | refused class, ContainerUnavailable why the
// container path was not taken (empty on the container path).
//
// The fields after ContainerUnavailable (E51.3 / #2136) record a gate_container
// declaration and are all omitempty, so an undeclared stage decodes and
// re-encodes byte-identical to its #2135 form: ImageSource (stage | workflow |
// env), the image the FINAL DECIDING gate resolved (ImageDigest for a pulled
// image, ImageID the runtime's opaque local id, the Build* fields for an
// in-repo build), DistinctImagesCount when the stage's gates ran in more than
// one image, PolicyWarning, and DeclaredUnhonored when a declared image was
// not honoured because the gate ran on a host fallback path. Credentials
// (E51.26 / #4046) is the credential posture of the container path's runtime
// CLI calls — anonymous (the runner-owned config) or operator_config
// (FISHHAWK_GATE_DOCKER_CONFIG) — absent on every non-container path.
//
// CROSS-MODULE WIRE CONTRACT: mirrors the runner's gateIsolationEvidence
// (runner/cmd/fishhawk-runner/gateevidence.go), paired ModeExact in
// backend/internal/wirecontract and pinned from both modules by
// testdata/wire/gate_isolation_evidence.json.
type GateIsolationEvidence struct {
	Path                 string `json:"path"`
	Class                string `json:"class"`
	Mode                 string `json:"mode"`
	Profile              string `json:"profile"`
	Image                string `json:"image,omitempty"`
	RuntimeKind          string `json:"runtime_kind"`
	RuntimeSafe          bool   `json:"runtime_safe"`
	RuntimeReason        string `json:"runtime_reason,omitempty"`
	RuntimeVersion       string `json:"runtime_version,omitempty"`
	RuntimeRootless      bool   `json:"runtime_rootless"`
	RunnerInContainer    bool   `json:"runner_in_container"`
	SandboxAvailable     bool   `json:"sandbox_available"`
	SandboxReason        string `json:"sandbox_reason,omitempty"`
	Reason               string `json:"reason"`
	ContainerUnavailable string `json:"container_unavailable,omitempty"`
	ImageSource          string `json:"image_source,omitempty"`
	ImageDigest          string `json:"image_digest,omitempty"`
	ImageID              string `json:"image_id,omitempty"`
	BuildDockerfile      string `json:"build_dockerfile,omitempty"`
	BuildContext         string `json:"build_context,omitempty"`
	BuildContextDigest   string `json:"build_context_digest,omitempty"`
	DistinctImagesCount  int    `json:"distinct_images_count,omitempty"`
	PolicyWarning        string `json:"policy_warning,omitempty"`
	DeclaredUnhonored    string `json:"declared_unhonored,omitempty"`
	Credentials          string `json:"credentials,omitempty"`
}

// ApprovalConditionResponsesEvidence is the peeked commit-body responses
// section (#3400). Source names the sidecar it came from (implement_commitmsg |
// fixup_commitmsg), Text the bounded pre-redacted section text, Truncated
// whether the runner's 4 KiB bound cut it. Mirrors the runner's
// approvalConditionResponsesEvidence — json tags MUST stay identical.
type ApprovalConditionResponsesEvidence struct {
	Source    string `json:"source"`
	Text      string `json:"text"`
	Truncated bool   `json:"truncated,omitempty"`
}

// DiffCoverageEvidence is one diff-coverage measurement (#1888). Mirrors
// the runner's diffCoverageEvidence — the json tags MUST stay identical to
// the composer, same lockstep wire contract as the parent payload.
type DiffCoverageEvidence struct {
	Outcome         string   `json:"outcome"`
	Command         string   `json:"command,omitempty"`
	ExitCode        int      `json:"exit_code"`
	ReportPath      string   `json:"report_path,omitempty"`
	BaseRef         string   `json:"base_ref,omitempty"`
	NewLines        int      `json:"new_lines"`
	CoveredNewLines int      `json:"covered_new_lines"`
	Percent         float64  `json:"percent"`
	UncoveredFiles  []string `json:"uncovered_files,omitempty"`
	Reason          string   `json:"reason,omitempty"`
}

// FixupSelfReportDivergenceEvidence is the advisory fix-up self-report
// divergence (#1210): the agent's claimed verify status vs the runner's actual
// committed-tree verify outcome. Mirrors the runner's
// fixupSelfReportDivergenceEvidence — the json tags MUST stay identical to the
// composer, same lockstep wire contract as the parent payload.
type FixupSelfReportDivergenceEvidence struct {
	ClaimedVerifyStatus string `json:"claimed_verify_status"`
	ActualVerifyStatus  string `json:"actual_verify_status"`
}

// FixupReportingObligationEvidence is one validated per-obligation self-report
// (#2737): the obligation id the agent answered and the status literal it
// claimed (`met` | `declined`).
//
// There is deliberately NO free-text field — the agent's attestation and
// decline reason are validated on the runner and never transmitted, because a
// fix-up agent running arbitrary repository commands controls every byte of
// that text and it would otherwise reach the reviewer's prompt without ever
// appearing in the committed diff. Mirrors the runner's
// fixupReportingObligationEvidence — the json tags MUST stay identical to the
// composer, same lockstep wire contract as the parent payload.
type FixupReportingObligationEvidence struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

// FixupCounterfactualEvidence is one validated counterfactual self-report
// (#3042): the declared-scope control path the agent counterfactually tested,
// the outcome literal it CLAIMS it observed (`red` | `green` | `not_run`), and
// whether it restored the control afterwards.
//
// There is deliberately NO free-text field — the agent's `record` narrative is
// required on the runner and never transmitted, because a fix-up agent running
// arbitrary repository commands controls every byte of that text and it would
// otherwise reach the reviewer's prompt without ever appearing in the committed
// diff. Everything here is an agent CLAIM the runner never witnessed — EXCEPT
// Kind, which is RUNNER-DERIVED from the scope-member control path (#3107) and
// never agent-authored. Mirrors the runner's fixupCounterfactualEvidence — the
// json tags MUST stay identical to the composer, same lockstep wire contract as
// the parent payload.
type FixupCounterfactualEvidence struct {
	ControlPath string `json:"control_path"`
	// Kind is the runner's classification of the control (production | test),
	// derived from ControlPath, never declared by the agent (#3107). An OLDER
	// bundle carries no `kind` member and decodes to the empty string, which
	// downstream MUST treat as 'unclassified' and render exactly as it does
	// today. omitempty keeps that back-compat and keeps a no-counterfactual
	// stage byte-identical.
	Kind     string `json:"kind,omitempty"`
	Observed string `json:"observed"`
	Restored bool   `json:"restored"`
}

// ScopeExemptionEvidence is one validated scope self-exemption (#1153): a
// declared scope.files path the agent deliberately left unchanged plus the
// reason. Mirrors the runner's scopeExemptionEvidence — the json tags MUST
// stay identical to the composer, same lockstep wire contract as the parent
// payload.
type ScopeExemptionEvidence struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// BindingAssertionEvidence is one digested binding-assertion check (#1171):
// the operator-declared type/path/literal plus whether the committed tree
// satisfied it. Mirrors the runner's bindingAssertionEvidence — the json tags
// MUST stay identical to the composer, same lockstep wire contract as the
// parent payload.
type BindingAssertionEvidence struct {
	Type      string `json:"type"`
	Path      string `json:"path"`
	Literal   string `json:"literal"`
	Satisfied bool   `json:"satisfied"`
}

// VerifyRunEvidence is one digested verify_run attempt. Field names
// follow the raw verify_run event payload (verifyRunEvent in
// runner/cmd/fishhawk-runner/main.go); OutputTail is the composer's
// bounded (last 30 lines, ~4KB cap), pre-redacted tail of the raw
// event's output, and Failures (#5529) the bounded (~4KB), pre-redacted
// failure-signal excerpt of the WHOLE output for a non-passed run — the raw
// verify_run keeps the full unredacted output for compliance, only this
// derived digest is prompt-bound.
//
// CROSS-MODULE WIRE CONTRACT: mirrors the runner's verifyRunEvidence
// (runner/cmd/fishhawk-runner/gateevidence.go). The json tags MUST stay
// identical; the pair is registered in backend/internal/wirecontract's
// manifest and the marshaled bytes are pinned by the shared goldens
// testdata/wire/gate_verify_run_failures.json and (for no_verdict, #5812)
// testdata/wire/gate_verify_run_no_verdict.json.
type VerifyRunEvidence struct {
	Command  string `json:"command"`
	HeadSHA  string `json:"head_sha,omitempty"`
	TreeSHA  string `json:"tree_sha,omitempty"`
	ExitCode int    `json:"exit_code"`
	// Outcome is passed | failed | skipped, as classified by the gate.
	// On the skipped paths the tail carries the skip reason.
	Outcome    string `json:"outcome"`
	OutputTail string `json:"output_tail,omitempty"`
	// TailTruncated reports the composer cut the tail to its line/byte
	// bounds — the prompt flags it so a reviewer knows the output is
	// partial.
	TailTruncated bool `json:"tail_truncated,omitempty"`
	// Failures is the failure-signal excerpt (#5529) of a NON-passed run: the
	// go-test FAIL/panic/race lines, compiler diagnostics and a harness's
	// column-0 `FAIL: ` row, with context, selected from the WHOLE redacted
	// output — so it may carry failing rows the OutputTail lost. UNTRUSTED
	// verify output, like the tail. Additive/omitempty: older bundles decode
	// to "".
	Failures string `json:"failures,omitempty"`
	// NoVerdict is the runner-declared no-verdict disposition (#5812) of a
	// committed-tree verify that reached no verdict: one value of a CLOSED
	// vocabulary (refused, unavailable, launch_failed, timed_out,
	// lock_contended, and oom_killed: the ADR-102 A2 runtime-attested OOM
	// kill of a memory-bounded gate container, produced by the runner's
	// gateOOMKilled since #5807) that the runner stamps out of band, never
	// from the verify output. This package
	// does NOT interpret it; the backend's trace-time policy re-evaluation
	// (backend/internal/server/trace.go) validates it against its own mirror
	// of the vocabulary, and both sides are pinned to the shared golden
	// testdata/wire/verify_no_verdict_values.json. Mirrors the runner's
	// verifyRunEvidence — the json tag MUST stay identical (same lockstep wire
	// contract; the bytes are pinned by
	// testdata/wire/gate_verify_run_no_verdict.json). Additive/omitempty:
	// older bundles decode to "" (no declaration).
	NoVerdict string `json:"no_verdict,omitempty"`
	// Superseded is true when a LATER verify_run iteration superseded this
	// one in the verify-fix loop (#1205): an earlier absorbed iteration that
	// ran on a stale tree and was followed by a passing terminal run, so it
	// is NOT the committed-tree result. Only the LAST verify_run is the
	// terminal/authoritative attempt and is never marked. Mirrors the
	// runner's verifyRunEvidence — the json tag MUST stay identical to the
	// composer, same lockstep wire contract as the parent payload. Additive/
	// omitempty: older bundles decode to false (not superseded).
	Superseded bool `json:"superseded,omitempty"`
}

// VerifySummaryEvidence digests the verify_summary event (#804).
type VerifySummaryEvidence struct {
	Outcome       string `json:"outcome"`
	Iterations    int    `json:"iterations"`
	MaxIterations int    `json:"max_iterations"`
	Detail        string `json:"detail,omitempty"`
}

// ScopeFactsEvidence carries the scope-enforcement facts: how many
// files the approved plan declared, how many the runner staged into
// the commit (a pointer so "no git_diff event ran" stays
// distinguishable from a real zero-file diff), and the scope_drift
// undeclared list (paths the agent dirtied that were EXCLUDED from
// the commit). UndeclaredCategorized is the per-path A/B
// categorization of the same list (#991); older runners don't emit it,
// so it decodes nil and UndeclaredPaths stays the authoritative list.
type ScopeFactsEvidence struct {
	DeclaredFiles         int                 `json:"declared_files"`
	StagedFiles           *int                `json:"staged_files,omitempty"`
	UndeclaredPaths       []string            `json:"undeclared_paths,omitempty"`
	UndeclaredCategorized []DriftPathEvidence `json:"undeclared_categorized,omitempty"`
}

// DriftPathEvidence is one categorized scope-drift path (#991):
// category "A" is an agent edit to a tracked file excluded from the
// commit (the pushed head may be missing a required change); "B" is a
// file created out of scope. Disposition is what enforcement did with
// the path ("excluded_from_commit" | "would_fail_loud"). Mirrors the
// runner's driftPathEvidence — the json tags MUST stay identical to
// the composer, same lockstep wire contract as the parent payload.
type DriftPathEvidence struct {
	Path        string `json:"path"`
	Category    string `json:"category"`
	Disposition string `json:"disposition,omitempty"`
}

// PolicyViolationEvidence is one digested constraint-violation
// policy_event (check/constraint identifiers, pre-redacted detail,
// and the violating files when the event named them).
type PolicyViolationEvidence struct {
	Check      string   `json:"check"`
	Constraint string   `json:"constraint,omitempty"`
	Detail     string   `json:"detail,omitempty"`
	Files      []string `json:"files,omitempty"`
}

// MaxLineBytes bounds one decompressed JSONL line in ReadEvents (#5535).
// It replaced the fixed 4 MiB bufio.Scanner cap, which refused a bundle
// whose single event line (a large model-output or tool-result event)
// exceeded it and so made EVERY extractor fail on an otherwise valid
// bundle. 16 MiB is well above any practical event, including the
// runner's 256 KiB-capped git_diff patch, and bounds the per-line buffer
// a hostile bundle can force. A line over the bound fails with
// ErrLineTooLong, which the trace handler treats as an unreadable bundle
// and fails closed. The gzipped upload itself is bounded separately by
// the runner's bundle.MaxBundleBytes / the server's maxTraceBundleBytes
// (64 MiB); this bounds the DECOMPRESSED line.
const MaxLineBytes = 16 * 1024 * 1024

// MaxDecompressedBytes bounds the total decompressed size ReadEvents
// will read from one bundle (#5535). gzip expands highly repetitive input
// by orders of magnitude, so the 64 MiB upload bound alone does not bound
// decompressed memory. A bundle that inflates past this bound fails with
// ErrDecompressedTooLarge, which the trace handler treats as an
// unreadable bundle and fails closed.
const MaxDecompressedBytes = 256 * 1024 * 1024

// readBufferBytes is the bufio.Reader buffer ReadEvents reads lines
// through; a longer line is accumulated across ReadSlice chunks.
const readBufferBytes = 64 * 1024

// ErrLineTooLong means one decompressed bundle line exceeded
// MaxLineBytes. The bundle is unreadable as a whole: ReadEvents returns
// no lines.
var ErrLineTooLong = errors.New("bundle: line exceeds MaxLineBytes")

// ErrDecompressedTooLarge means the bundle decompressed past
// MaxDecompressedBytes. The bundle is unreadable as a whole: ReadEvents
// returns no lines.
var ErrDecompressedTooLarge = errors.New("bundle: decompressed size exceeds MaxDecompressedBytes")

// ReadEvents decompresses bundleBytes and returns every JSONL line
// (manifest, events, trailer) as a Line. Every Extract* reader parses
// through it, so a read error here makes the whole bundle unreadable to
// every caller.
//
// Lines are read from a bufio.Reader and accumulated across ReadSlice
// chunks, bounded per line by MaxLineBytes (ErrLineTooLong) and in total
// by MaxDecompressedBytes (ErrDecompressedTooLarge). Line splitting keeps
// bufio.ScanLines parity: a trailing "\n" and one trailing "\r" are
// stripped, a final unterminated line is still returned, a trailing
// newline at EOF yields no extra line, and an empty line is a
// `bundle: parse line` error. A read error, including gzip truncation,
// wraps as `bundle: read: %w`.
func ReadEvents(bundleBytes []byte) ([]Line, error) {
	return readEvents(bundleBytes, MaxLineBytes, MaxDecompressedBytes)
}

// readEvents is ReadEvents with injectable bounds so the tests can pin
// both limits without building a 256 MiB stream.
func readEvents(bundleBytes []byte, maxLine int, maxTotal int64) ([]Line, error) {
	zr, err := gzip.NewReader(byteReader(bundleBytes))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBadGzip, err)
	}
	defer func() { _ = zr.Close() }()

	// One byte past the bound lets the reader tell "exactly at the
	// bound" from "over it": lr.N reaches 0 only when the stream had
	// more than maxTotal bytes.
	lr := &io.LimitedReader{R: zr, N: maxTotal + 1}
	br := bufio.NewReaderSize(lr, readBufferBytes)
	overTotal := func() bool { return lr.N <= 0 }

	var out []Line
	for {
		raw, rerr := readBundleLine(br, maxLine)
		if overTotal() {
			return nil, fmt.Errorf("bundle: read: %w", ErrDecompressedTooLarge)
		}
		if rerr == io.EOF {
			return out, nil
		}
		if rerr != nil {
			return nil, fmt.Errorf("bundle: read: %w", rerr)
		}
		var line Line
		if err := json.Unmarshal(raw, &line); err != nil {
			return nil, fmt.Errorf("bundle: parse line: %w", err)
		}
		out = append(out, line)
	}
}

// readBundleLine returns the next line from br without its trailing
// "\n" (and one trailing "\r"), accumulating bufio.Reader.ReadSlice
// chunks across bufio.ErrBufferFull. It returns ErrLineTooLong once the
// accumulated line exceeds max bytes, and io.EOF only when no bytes
// remain, so a final unterminated line is still returned. The returned
// slice is a copy and stays valid across later reads.
func readBundleLine(br *bufio.Reader, max int) ([]byte, error) {
	var line []byte
	for {
		chunk, err := br.ReadSlice('\n')
		// ReadSlice's bytes are only valid until the next read: copy.
		line = append(line, chunk...)
		// The bound counts the line's content, not its "\n" terminator,
		// and is checked per chunk so at most max plus one buffer is held.
		content := len(line)
		if err == nil {
			content--
		}
		if content > max {
			return nil, ErrLineTooLong
		}
		switch {
		case err == nil:
			return trimLineEnding(line), nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case err == io.EOF:
			if len(line) == 0 {
				return nil, io.EOF
			}
			return trimLineEnding(line), nil
		default:
			return nil, err
		}
	}
}

// trimLineEnding strips a trailing "\n" and then one trailing "\r"
// (bufio.ScanLines parity).
func trimLineEnding(line []byte) []byte {
	if n := len(line); n > 0 && line[n-1] == '\n' {
		line = line[:n-1]
	}
	if n := len(line); n > 0 && line[n-1] == '\r' {
		line = line[:n-1]
	}
	return line
}

// ExtractManifest returns the parsed first-line manifest. Used by
// the trace handler to read the agent_failed flag (E8.5) before
// deciding whether to enter the policy-evaluation path or route
// to FailStage(FailureA, …).
//
// Returns ErrBadGzip on a corrupt frame and ErrNoManifest when the
// bundle is empty or the first line isn't a manifest record.
func ExtractManifest(bundleBytes []byte) (Manifest, error) {
	lines, err := ReadEvents(bundleBytes)
	if err != nil {
		return Manifest{}, err
	}
	if len(lines) == 0 || lines[0].Kind != EventKindManifest {
		return Manifest{}, ErrNoManifest
	}
	var m Manifest
	if err := json.Unmarshal(lines[0].Data, &m); err != nil {
		return Manifest{}, fmt.Errorf("bundle: parse manifest: %w", err)
	}
	return m, nil
}

// PeekManifest returns the manifest from line 1 of bundleBytes WITHOUT
// reading the rest of the bundle (#5535). The trace handler uses it to name
// a declared verify pin (Manifest.VerifyPinHeadSHA) in a trace-time failure
// reason even when a LATER line makes ReadEvents, and so ExtractManifest,
// fail: the bundle_unreadable arm is exactly that case. The body it reads has
// already passed the handler's Ed25519 signature check, so line 1 is the
// runner's signed manifest; the trailer hash is not re-checked here.
//
// Line 1 is bounded by MaxLineBytes (ErrLineTooLong). Returns ErrBadGzip on a
// corrupt frame and ErrNoManifest when the bundle is empty or line 1 is not a
// manifest record.
func PeekManifest(bundleBytes []byte) (Manifest, error) {
	return peekManifest(bundleBytes, MaxLineBytes)
}

// peekManifest is PeekManifest with an injectable line bound for the tests.
func peekManifest(bundleBytes []byte, maxLine int) (Manifest, error) {
	zr, err := gzip.NewReader(byteReader(bundleBytes))
	if err != nil {
		return Manifest{}, fmt.Errorf("%w: %v", ErrBadGzip, err)
	}
	defer func() { _ = zr.Close() }()
	// Reading at most maxLine+2 bytes is enough for readBundleLine to tell a
	// line within the bound from one over it; the rest is never inflated.
	br := bufio.NewReaderSize(&io.LimitedReader{R: zr, N: int64(maxLine) + 2}, readBufferBytes)
	raw, err := readBundleLine(br, maxLine)
	if err == io.EOF {
		return Manifest{}, ErrNoManifest
	}
	if err != nil {
		return Manifest{}, fmt.Errorf("bundle: read: %w", err)
	}
	var line Line
	if err := json.Unmarshal(raw, &line); err != nil {
		return Manifest{}, fmt.Errorf("bundle: parse line: %w", err)
	}
	if line.Kind != EventKindManifest {
		return Manifest{}, ErrNoManifest
	}
	var m Manifest
	if err := json.Unmarshal(line.Data, &m); err != nil {
		return Manifest{}, fmt.Errorf("bundle: parse manifest: %w", err)
	}
	return m, nil
}

// ExtractTiming returns the Timestamp of the first non-manifest,
// non-trailer event (agent start proxy) and the Timestamp of the last
// non-trailer event (agent end proxy). Both timestamps come from the
// runner host's clock so they are accurate relative to each other.
//
// Returns ok=false when the bundle contains fewer than two such
// intermediate events — e.g. a manifest-plus-trailer-only bundle —
// so callers can skip calibration emission without emitting a warning.
func ExtractTiming(bundleBytes []byte) (startedAt, endedAt time.Time, ok bool) {
	lines, err := ReadEvents(bundleBytes)
	if err != nil {
		return time.Time{}, time.Time{}, false
	}
	var intermediate []Line
	for _, l := range lines {
		if l.Kind == EventKindManifest || l.Kind == "trailer" {
			continue
		}
		intermediate = append(intermediate, l)
	}
	if len(intermediate) < 2 {
		return time.Time{}, time.Time{}, false
	}
	return intermediate[0].Timestamp, intermediate[len(intermediate)-1].Timestamp, true
}

// ExtractDiff returns the policy.Diff carried in the bundle's
// git_diff event, or ErrNoDiffEvent if the bundle didn't include
// one. A bundle without a git_diff event isn't an error — the
// backend's policy re-eval path treats that as "no diff to
// evaluate; skip re-eval, proceed to awaiting_approval."
//
// Invariant: the authoritative git_diff is the LAST one emitted. The
// runner re-emits a fresh scope-only git_diff after a verify-fix loop
// reinvokes the agent (#870), so the later event reflects the reconciled
// committed scope-only tree the PR ships — the diff both the implement
// review and policy re-eval must see. Single-event bundles (every bundle
// without a reconciling reinvoke) are unaffected: last == first.
func ExtractDiff(bundleBytes []byte) (policy.Diff, error) {
	lines, err := ReadEvents(bundleBytes)
	if err != nil {
		return policy.Diff{}, err
	}
	var (
		out   policy.Diff
		found bool
	)
	for _, line := range lines {
		if line.Kind != EventKindGitDiff {
			continue
		}
		var payload gitDiffPayload
		if err := json.Unmarshal(line.Data, &payload); err != nil {
			return policy.Diff{}, fmt.Errorf("bundle: parse git_diff payload: %w", err)
		}
		d := policy.Diff{
			ChangedFiles: make([]policy.ChangedFile, 0, len(payload.Files)),
			// Content for the implement-review prompt (#585) and, since
			// #2660, for policy.DetectCommentOnlyGo — the one evaluator
			// that reads Patch. Empty when the bundle predates the field
			// or the runner couldn't compute the patch, which the
			// detector refuses as patch_absent.
			Patch: payload.Patch,
			// Carried alongside Patch so the detector can refuse a patch
			// the runner cut at its 256 KiB cap rather than reading the
			// surviving prefix (#2660). Older bundles omit the field and
			// decode to false.
			PatchTruncated: payload.PatchTruncated,
		}
		for _, f := range payload.Files {
			d.ChangedFiles = append(d.ChangedFiles, policy.ChangedFile{
				Path:   f.Path,
				Status: policy.Status(f.Status),
				// Rename/copy SOURCE path for R/C rows (#2398). Empty for
				// ordinary rows and for older bundles that omit the key.
				OldPath: f.OldPath,
			})
		}
		out = d
		found = true
	}
	if !found {
		return policy.Diff{}, ErrNoDiffEvent
	}
	return out, nil
}

// ExtractScopeDrift returns the `undeclared` path list carried in the
// bundle's scope_drift policy_event, or (nil, nil) when no such event
// is present. Drift is the exception, not the norm — the runner's
// computeAndEmitDiff (runner/cmd/fishhawk-runner/main.go) emits the
// event only when StageScoped finds dirty-but-undeclared paths
// (len(drift) > 0), so an absent event is the ordinary no-drift case
// and is NOT an error. Only a corrupt gzip frame / malformed line
// propagates as an error.
//
// These paths were created or modified by the implement stage but
// excluded from the scope-bounded git_diff event, so the
// implement-review path threads them into the reviewer prompt flagged
// "operator may stage" — a required test/doc landing here is expected
// to ship even though it is absent from the scoped diff (#695). Like
// ExtractDiff this is a lockstep runner↔backend wire contract; the
// scopeDriftPayload tags move with the emitter.
func ExtractScopeDrift(bundleBytes []byte) ([]string, error) {
	lines, err := ReadEvents(bundleBytes)
	if err != nil {
		return nil, err
	}
	for _, line := range lines {
		if line.Kind != EventKindPolicyEvent {
			continue
		}
		var payload scopeDriftPayload
		if err := json.Unmarshal(line.Data, &payload); err != nil {
			return nil, fmt.Errorf("bundle: parse policy_event payload: %w", err)
		}
		if payload.Check != "scope_drift" {
			continue
		}
		return payload.Undeclared, nil
	}
	return nil, nil
}

// ExtractScopeAmendmentsFolded returns the UNION of the `added` path lists
// carried by EVERY scope_amendments_folded policy_event in the bundle, in
// bundle order and deduped by path (first occurrence wins) — the authoritative
// per-commit record of the approved scope-amendment paths the runner folded
// into the effective scope for THIS commit (#1317). It contrasts with
// ExtractScopeDrift, which returns the PRE-fold drift snapshot: the trace
// handler subtracts the folded set from the review-surface drift so an
// approved-amendment path that landed in the pushed HEAD is not reported to
// the implement reviewer as drift-excluded.
//
// The runner emits ONE event PER FOLD (#3434): refreshScopeAmendments
// (runner/cmd/fishhawk-runner/main.go) emits it for the pre-loop fold, and
// refoldScopeAmendmentsMidLoop emits another for each verify-fix iteration
// whose re-fold grew the scope — an approval that landed DURING a fix
// re-invocation. A mid-loop fold's path lands in the pushed HEAD exactly like
// a pre-loop fold's, so the review-surface subtraction needs the union; the
// pre-#3434 first-event-wins read would have left every later fold's path
// reported as drift. Each event is emitted only when it folded at least one
// approved-and-not-already-present path, so an absent event is the ordinary
// no-amendment case and is NOT an error — it returns (nil, nil). Only a
// corrupt gzip frame / malformed line propagates as an error. Like
// ExtractScopeDrift this is a lockstep runner↔backend wire contract; the
// scopeAmendmentsFoldedPayload tags move with the emitter.
func ExtractScopeAmendmentsFolded(bundleBytes []byte) ([]string, error) {
	lines, err := ReadEvents(bundleBytes)
	if err != nil {
		return nil, err
	}
	var (
		union []string
		seen  map[string]struct{}
	)
	for _, line := range lines {
		if line.Kind != EventKindPolicyEvent {
			continue
		}
		var payload scopeAmendmentsFoldedPayload
		if err := json.Unmarshal(line.Data, &payload); err != nil {
			return nil, fmt.Errorf("bundle: parse policy_event payload: %w", err)
		}
		if payload.Check != "scope_amendments_folded" {
			continue
		}
		if seen == nil {
			seen = make(map[string]struct{}, len(payload.Added))
		}
		for _, p := range payload.Added {
			if _, dup := seen[p]; dup {
				continue
			}
			seen[p] = struct{}{}
			union = append(union, p)
		}
	}
	return union, nil
}

// ExtractHeadSHA returns the head_sha carried in the bundle's verify_run
// event (#651 committed-tree verify), or ErrNoHeadSHA if the bundle parsed
// cleanly but carried no verify_run event with a non-empty head_sha. It is
// the #797 implement-review idempotency key: the raw and redacted variants
// of one pack carry the IDENTICAL verify_run head_sha (the event is emitted
// once per stage execution and copied verbatim into both variants —
// redaction strips secrets, not a git SHA), while a FixupStage re-pack runs
// a new committed-tree verify on a new diff → new WIP commit → a NEW
// head_sha. That is exactly the discrimination the (stage_id, head_sha) key
// needs to dedup a retried raw upload while still re-reviewing a fix-up.
//
// The returned SHA is the throwaway committed-tree WIP-commit SHA (the
// runner reset --soft's it away immediately), NOT the final pushed PR head
// SHA — fine for dedup since it is deterministic across raw+redacted of one
// pack and distinct per re-pack.
//
// The first NON-EMPTY head_sha wins: the gate-skipped / worktree-add-failure
// / infra-failure verify_run paths emit a verify_run with an empty head_sha,
// and a multi-iteration fix loop or a skipped first gate can place such an
// empty-head_sha event ahead of a real one. Returning the empty value would
// needlessly disable the dedup, so we skip empties and return the first real
// SHA (fail-open intent: only a genuinely head_sha-less bundle degrades to
// the variant gate). Only a corrupt gzip frame / malformed line propagates
// as an error.
func ExtractHeadSHA(bundleBytes []byte) (string, error) {
	lines, err := ReadEvents(bundleBytes)
	if err != nil {
		return "", err
	}
	for _, line := range lines {
		if line.Kind != EventKindVerifyRun {
			continue
		}
		var payload verifyRunPayload
		if err := json.Unmarshal(line.Data, &payload); err != nil {
			return "", fmt.Errorf("bundle: parse verify_run payload: %w", err)
		}
		if payload.HeadSHA != "" {
			return payload.HeadSHA, nil
		}
	}
	return "", ErrNoHeadSHA
}

// ExtractVerifyTreeSHA returns the tree_sha carried by the bundle's
// AUTHORITATIVE verify_run event — the LAST one with a non-empty tree_sha —
// or ErrNoVerifyTreeSHA if the bundle parsed cleanly but carried none. It is
// the implement-review round's REVIEWED-TREE identity (#3655): recorded on
// implement_review_started, where it is a human coordinate on a
// review_head_mismatch row. Since #3665 the row's fire condition is the
// CHANGE identity ExtractVerifyIdentity returns alongside it, NOT this tree —
// a routine base advance changes the tree without superseding any reviewed
// change, which is what made the tree comparison false-positive.
//
// LAST, deliberately the OPPOSITE of ExtractHeadSHA's first-non-empty rule.
// ExtractHeadSHA wants a deterministic dedup KEY, and any stable choice
// serves; this function wants the tree the gate CERTIFIED. A multi-iteration
// runVerifyFixLoop emits one verify_run per iteration and only the terminal
// one is authoritative (VerifyRunEvidence.Superseded marks the absorbed
// earlier ones), so first-non-empty would return a failing iteration's tree
// and manufacture a false mismatch. This mirrors ExtractGateEvidence's
// authoritative-is-last rule. Only a corrupt gzip frame / malformed line
// propagates as a different error.
func ExtractVerifyTreeSHA(bundleBytes []byte) (string, error) {
	tree, _, err := ExtractVerifyIdentity(bundleBytes)
	return tree, err
}

// ExtractVerifyIdentity returns BOTH identities carried by the bundle's
// AUTHORITATIVE verify_run event — the LAST one with a non-empty tree_sha —
// or ErrNoVerifyTreeSHA if the bundle parsed cleanly but carried none (#3665).
// treeSHA is the reviewed-TREE identity (see ExtractVerifyTreeSHA); changeID is
// the reviewed-CHANGE identity, the `git patch-id --stable` sum the runner
// stamped for that same gated commit, and is the value the ship-side
// review_head_mismatch check now compares.
//
// SAME EVENT, deliberately: changeID is read from the very event whose tree_sha
// was selected, never by an independent last-non-empty scan over change_id. An
// independent scan could pair iteration 3's tree with iteration 1's change id
// and manufacture a verdict from two different trees; this way the pair either
// describes one gated commit or the change id is EMPTY (an older runner, or a
// degrade on the authoritative iteration), which the backend reads as
// undecidable and records nothing.
//
// changeID is empty — with a nil error — whenever the authoritative event
// carries no change_id. Only a corrupt gzip frame / malformed line propagates
// as a different error.
func ExtractVerifyIdentity(bundleBytes []byte) (treeSHA, changeID string, err error) {
	lines, err := ReadEvents(bundleBytes)
	if err != nil {
		return "", "", err
	}
	tree, change := "", ""
	for _, line := range lines {
		if line.Kind != EventKindVerifyRun {
			continue
		}
		var payload verifyRunPayload
		if err := json.Unmarshal(line.Data, &payload); err != nil {
			return "", "", fmt.Errorf("bundle: parse verify_run payload: %w", err)
		}
		if payload.TreeSHA != "" {
			tree = payload.TreeSHA
			change = payload.ChangeID
		}
	}
	if tree == "" {
		return "", "", ErrNoVerifyTreeSHA
	}
	return tree, change, nil
}

// ExtractVerifyHead returns the head_sha carried by the bundle's AUTHORITATIVE
// verify_run event — the SAME last event with a non-empty tree_sha that
// ExtractVerifyIdentity reads — or ErrNoVerifyTreeSHA if the bundle parsed
// cleanly but carried no such event (ADR-117 A1.7, E94.3 / #4694). It is the
// head a trace review round actually JUDGED, recorded as the round's
// reviewed_head.sha.
//
// Deliberately DISTINCT from ExtractHeadSHA, which returns the FIRST non-empty
// head_sha as the #797 dedup key: on a multi-iteration fix loop the first head
// is an absorbed earlier iteration's, not the certified one. head is empty —
// with a nil error — when the authoritative event carries no head_sha. Only a
// corrupt gzip frame / malformed line propagates as a different error.
func ExtractVerifyHead(bundleBytes []byte) (string, error) {
	lines, err := ReadEvents(bundleBytes)
	if err != nil {
		return "", err
	}
	tree, head := "", ""
	for _, line := range lines {
		if line.Kind != EventKindVerifyRun {
			continue
		}
		var payload verifyRunPayload
		if err := json.Unmarshal(line.Data, &payload); err != nil {
			return "", fmt.Errorf("bundle: parse verify_run payload: %w", err)
		}
		if payload.TreeSHA != "" {
			tree = payload.TreeSHA
			head = payload.HeadSHA
		}
	}
	if tree == "" {
		return "", ErrNoVerifyTreeSHA
	}
	return head, nil
}

// ExtractGateEvidence returns the digested gate results carried in the
// bundle's gate_evidence event (#963), or the zero value plus
// ErrNoGateEvidence when the bundle parsed cleanly but carried none —
// the ordinary case for older bundles and no-gate stages, NOT a hard
// error (mirrors ErrNoHeadSHA's fail-open contract: absent evidence
// only omits the review prompt's Gate evidence section, never blocks
// the dispatch). Only a corrupt gzip frame / malformed line propagates
// as a different error.
//
// The runner composes exactly one gate_evidence event per pack
// (appended immediately before PackBytes, so raw and redacted variants
// carry the identical event); the LAST one wins here for symmetry with
// ExtractDiff's authoritative-is-last rule should that ever change.
func ExtractGateEvidence(bundleBytes []byte) (GateEvidence, error) {
	lines, err := ReadEvents(bundleBytes)
	if err != nil {
		return GateEvidence{}, err
	}
	var (
		out   GateEvidence
		found bool
	)
	for _, line := range lines {
		if line.Kind != EventKindGateEvidence {
			continue
		}
		var payload GateEvidence
		if err := json.Unmarshal(line.Data, &payload); err != nil {
			return GateEvidence{}, fmt.Errorf("bundle: parse gate_evidence payload: %w", err)
		}
		out = payload
		found = true
	}
	if !found {
		return GateEvidence{}, ErrNoGateEvidence
	}
	return out, nil
}

// byteReader is the smallest io.Reader over a []byte that
// gzip.NewReader needs. Avoids pulling in bytes.Reader for one
// line of glue.
func byteReader(b []byte) io.Reader {
	return &readerOverBytes{b: b}
}

type readerOverBytes struct {
	b   []byte
	off int
}

func (r *readerOverBytes) Read(p []byte) (int, error) {
	if r.off >= len(r.b) {
		return 0, io.EOF
	}
	n := copy(p, r.b[r.off:])
	r.off += n
	return n, nil
}
