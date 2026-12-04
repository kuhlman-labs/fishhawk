package main

import (
	"encoding/json"
	"strings"
	"unicode/utf8"

	"github.com/kuhlman-labs/fishhawk/redaction"
	"github.com/kuhlman-labs/fishhawk/runner/internal/agent"
	"github.com/kuhlman-labs/fishhawk/runner/internal/demandsource"
	"github.com/kuhlman-labs/fishhawk/runner/internal/gateiso"
)

/*
 * Gate evidence (#963). The runner already holds every machine-verified
 * gate result for the stage — verify_run / verify_summary /
 * verify_infra_flake_retry events from the verify gates, the scope_drift
 * and constraint-violation policy_events, and the git_diff staged-file
 * count. composeGateEvidence folds them into ONE bounded, pre-redacted
 * `gate_evidence` event appended before bundle.PackBytes, so the backend
 * can render the facts into the review-agent prompts without re-deriving
 * them from the raw events.
 *
 * Pre-redaction is load-bearing, not belt-and-braces: the implement
 * review dispatches on the RAW bundle variant (#793), before the
 * redacted variant exists, so any free text destined for a reviewer
 * prompt must already be redacted inside the raw bundle. The raw
 * verify_run events keep their full unredacted output for compliance —
 * only this derived summary is pre-redacted. The redacted variant's
 * redactEvents pass re-redacts the payload; that second pass is a no-op
 * because the replacement markers don't match the credential patterns
 * (asserted in tests).
 */

// gateEvidenceTailLines / gateEvidenceTailBytes bound each diagnostic
// tail: last 30 lines, hard-capped at ~4KB, so a megabyte of `go test`
// output can't blow up the review prompt.
const (
	gateEvidenceTailLines = 30
	gateEvidenceTailBytes = 4096
)

// gateEvidenceFailuresBytes bounds each non-passed verify run's failure-signal
// excerpt (#5529): failureSignalExcerpt over the WHOLE redacted output, so a
// failing row that scrolled out of the 30-line / 4KB tail above (a harness's
// column-0 `FAIL: <case>` among hundreds of `PASS: ` rows) still reaches the
// implement review.
const gateEvidenceFailuresBytes = 4096

// diffCoverageMaxUncovered bounds the uncovered-file sample carried in the
// diff-coverage evidence (#1888). The list exists to make the violation
// actionable, not to be exhaustive — a stage that leaves 400 files
// uncovered must not push 400 paths into the review prompt.
const diffCoverageMaxUncovered = 10

// gateEvidenceCounterfactualCap bounds the counterfactual_observations member
// AND the specs runPlanCounterfactuals executes (E85.3 / #4143). It equals the
// plan's cap (plan.MaxCounterfactuals) and the backend ingest's, so an
// over-long delivery is neither executed past it nor able to grow the signed
// bundle's evidence beyond what the backend records.
const gateEvidenceCounterfactualCap = 8

// gateEvidenceDemandSourceCap bounds the demand_sources member (ADR-161 D6 /
// #5996). It equals the backend ingest's reported-entry cap, so a stage that
// resolved more fields cannot grow the signed bundle's evidence past what the
// backend records.
const gateEvidenceDemandSourceCap = 32

// gateEvidencePayload is the body of a gate_evidence event in the
// bundle. The json tags MUST stay identical to the backend's
// bundle.ExtractGateEvidence mirror structs — this is the
// runner↔backend wire contract, agreed field-by-field in lockstep,
// same as gitDiffPayload.
type gateEvidencePayload struct {
	VerifyRuns       []verifyRunEvidence       `json:"verify_runs,omitempty"`
	VerifySummary    *verifySummaryEvidence    `json:"verify_summary,omitempty"`
	FlakeRetries     int                       `json:"flake_retries,omitempty"`
	ScopeFacts       *scopeFactsEvidence       `json:"scope_facts,omitempty"`
	PolicyViolations []policyViolationEvidence `json:"policy_violations,omitempty"`
	// BindingAssertions digests the operator-declared binding-assertion
	// checks evaluated against the committed scope-only tree (#1171),
	// each with its satisfied verdict, so the implement review sees which
	// binding conditions were machine-verified. Absent (the byte-identical
	// default) when no assertions were declared.
	BindingAssertions []bindingAssertionEvidence `json:"binding_assertions,omitempty"`
	// ScopeExemptions digests the agent's validated scope self-exemptions
	// (#1153): declared scope.files paths deliberately left unchanged and
	// justified in-band, folded from the scope_files_exempted event. Absent
	// when none were validated. The json tag MUST stay identical to the
	// backend's bundle.ScopeExemptionEvidence mirror.
	ScopeExemptions []scopeExemptionEvidence `json:"scope_exemptions,omitempty"`
	// FixupSelfReportDivergence digests the ADVISORY fix-up self-report
	// divergence (#1210): on a fix-up pass the agent CLAIMED a verify outcome
	// (via its structured sidecar) that disagreed with the committed-tree verify
	// outcome the runner computed. Folded from the fixup_selfreport_divergence
	// event. Absent (the byte-identical default) when there was no fix-up pass,
	// no claim, or claim and reality agreed. The json tag MUST stay identical to
	// the backend's bundle.FixupSelfReportDivergenceEvidence mirror.
	FixupSelfReportDivergence *fixupSelfReportDivergenceEvidence `json:"fixup_selfreport_divergence,omitempty"`
	// FixupReportingObligations digests the agent's VALIDATED per-obligation
	// self-reports for a fix-up pass (#2737): one {id, status} entry per routed
	// REPORTING obligation the agent answered, already fail-closed-validated by
	// validateFixupObligationReports, which retains NO agent-authored free text.
	// Folded from the fixup_reporting_obligations event. Absent (the byte-identical default) when there was no fix-up pass,
	// no obligation was routed, or no entry survived validation. The json tag
	// MUST stay identical to the backend's
	// bundle.FixupReportingObligationEvidence mirror — a one-sided edit silently
	// DISABLES the backend's undelivered signal, which is why the pair is pinned
	// from BOTH modules against one shared literal JSON fixture.
	FixupReportingObligations []fixupReportingObligationEvidence `json:"fixup_reporting_obligations,omitempty"`
	// FixupCounterfactuals digests the agent's VALIDATED counterfactual
	// self-report for a fix-up pass (#3042): one
	// {control_path, kind, observed, restored} quad per control the pass added or
	// tightened and then deleted, re-ran and restored (kind is runner-DERIVED,
	// #3107). Already fail-closed
	// validated by validateFixupCounterfactuals, which retains NO agent-authored
	// free text — the required `record` narrative is checked on the runner and
	// discarded there, exactly as #2737 does for obligation record/reason.
	// Folded from the fixup_counterfactuals event. Absent (the byte-identical
	// default) when there was no fix-up pass, the agent reported none, or no
	// entry survived validation. The json tag MUST stay identical to the
	// backend's bundle.FixupCounterfactualEvidence mirror — a one-sided edit
	// silently DISABLES the reviewer's counterfactual signal, which is why the
	// pair is pinned from BOTH modules against one shared literal JSON fixture.
	FixupCounterfactuals []fixupCounterfactualEvidence `json:"fixup_counterfactuals,omitempty"`
	// DiffCoverage digests the workflow-v1.6 `diff_coverage` measurement
	// (ADR-059 / #1888): what the customer coverage command was, how it
	// exited, and how much of the stage's added-line set the resulting
	// report showed as executed. Present WHENEVER the stage declared the
	// constraint — including when the diff added no coverable lines, which
	// is reported as an explicit measured-with-zero result. Absent (the
	// byte-identical default) when the stage did not declare it. The json
	// tag MUST stay identical to the backend's bundle.DiffCoverageEvidence
	// mirror; a drift silently DISABLES the gate, because the backend then
	// sees no signal and the constraint reports nothing wrong.
	DiffCoverage *diffCoverageEvidence `json:"diff_coverage,omitempty"`
	// ApprovalConditionResponses carries the `Approval conditions:` section the
	// agent wrote at the end of its PROPOSED commit-message sidecar (#3400),
	// peeked at pack time by peekApprovalConditionResponses: bounded (4 KiB,
	// Truncated flag), pre-redacted, and rendered by the backend inside an
	// UNTRUSTED envelope as the agent's OWN response to each operator approval
	// condition. Absent (the byte-identical default) when no conditions were
	// answered or no sidecar carried the section. The json tag MUST stay
	// identical to the backend's bundle.ApprovalConditionResponsesEvidence
	// mirror — a one-sided edit silently DISABLES the signal, which is why the
	// pair is pinned from BOTH modules against one shared literal JSON fixture.
	ApprovalConditionResponses *approvalConditionResponsesEvidence `json:"approval_condition_responses,omitempty"`
	// GateIsolation records which ADR-063 isolation path the stage's gates ran
	// under (#2135), taken from the runner's OWN recorded selection
	// (gateIsolationEvidenceFor) — never folded from a stream event. Absent
	// (the byte-identical default) when no gate reached the exec seam.
	GateIsolation *gateIsolationEvidence `json:"gate_isolation,omitempty"`
	// CounterfactualObservations records the RUNNER-OBSERVED outcome of each
	// plan-declared counterfactual (E85.3 / #4143), taken in spec order from
	// the observations runPlanCounterfactuals RETURNED (passed to
	// composeGateEvidence as runnerCounterfactualObservations) — never folded
	// from a stream event, the gate_isolation precedent — and capped at
	// gateEvidenceCounterfactualCap. Unlike FixupCounterfactuals (an agent
	// CLAIM), every entry here is the runner's own execution record. Absent
	// (the byte-identical default) when the stage executed no counterfactual.
	CounterfactualObservations []counterfactualObservationEvidence `json:"counterfactual_observations,omitempty"`
	// FlakeAbsorbed records an outside-only verify flake absorbed at the
	// verify-fix loop's terminal failure (#4229): the tree passed on one
	// scoped re-run of the untouched failing packages, NOT on the full test
	// loop. Folded from the LAST verify_flake_absorbed event, every string
	// pre-redacted. Absent (the byte-identical default) when nothing was
	// absorbed. The json tag MUST stay identical to the backend's
	// bundle.GateEvidence.FlakeAbsorbed, which feeds the verify_flake_absorbed
	// audit row.
	FlakeAbsorbed *flakeAbsorbedEvidence `json:"flake_absorbed,omitempty"`
	// FixupCommitClaims records the fix-up commit-message paragraphs the
	// runner's cross-check found UNBACKED by the pass's own git_diff (#4337):
	// an Item/Finding/Concern paragraph naming files or tests the diff touches
	// none of. Folded from the LAST fixup_commit_claims_unbacked event; every
	// token is charset-limited at the emit site (emitFixupCommitClaims). Absent
	// (the byte-identical default) on a non-fix-up pass or when every claim is
	// backed or undecidable. The json tag MUST stay identical to the backend's
	// bundle.GateEvidence.FixupCommitClaims.
	FixupCommitClaims *fixupCommitClaimsEvidence `json:"fixup_commit_claims_unbacked,omitempty"`
	// DemandSources records where each migrated repository demand field this
	// stage resolved came from (ADR-161 D6 steps 1-2, #5996): spec (with its
	// stage | workflow level), host_fallback (naming the deprecated variable,
	// never its value) or default. Taken only from the runner's OWN
	// demandsource.Recorder (passed to composeGateEvidence as
	// runnerDemandSources) — never folded from a stream event, the
	// gate_isolation precedent — and capped at gateEvidenceDemandSourceCap.
	// Absent (the byte-identical default) when the stage resolved no demand.
	// The json tag MUST stay identical to the backend's
	// bundle.GateEvidence.DemandSources.
	DemandSources []demandSourceEvidence `json:"demand_sources,omitempty"`
}

// demandSourceEvidence is the FLAT record of one resolved demand field
// (ADR-161 D6 / #5996). Field is the spec field path; Source is spec |
// host_fallback | default; Level (stage | workflow) is set only on spec;
// Variable names the deprecated host variable only on host_fallback;
// DeclaredUnhonored marks a spec declaration this runner could not honour
// (ADR-160 D4), resolved through the field's opted-in fallback. No value is
// ever carried: every string is a validated field path, a closed-vocabulary
// word or a validated variable NAME.
//
// CROSS-MODULE WIRE CONTRACT: mirrored by backend/internal/bundle's
// DemandSourceEvidence, paired ModeExact in backend/internal/wirecontract and
// pinned from both modules by testdata/wire/demand_sources_evidence.json.
type demandSourceEvidence struct {
	Field             string `json:"field"`
	Source            string `json:"source"`
	Level             string `json:"level,omitempty"`
	Variable          string `json:"variable,omitempty"`
	DeclaredUnhonored bool   `json:"declared_unhonored,omitempty"`
}

// fixupCommitClaimsEvidence is the gate_evidence member of the #4337
// commit-message claims cross-check: Claims are the unbacked claim paragraphs,
// at most fixupClaimsMaxClaims; Truncated reports that more were found.
//
// CROSS-MODULE WIRE CONTRACT: mirrored by backend/internal/bundle's
// FixupCommitClaimsEvidence, paired ModeExact in backend/internal/wirecontract
// and pinned from both modules by testdata/wire/fixup_commit_claims.json.
type fixupCommitClaimsEvidence struct {
	Claims    []fixupCommitClaimEvidence `json:"claims"`
	Truncated bool                       `json:"truncated,omitempty"`
}

// fixupCommitClaimEvidence is one unbacked claim paragraph (#4337): Marker is
// its normalized lead (`Item 3`), FileRefs the file references and TestNames
// the test names it names, none of which the pass's diff changes. TestNames is
// populated only when the patch was known. No free text: each string matched a
// fixed charset on the runner.
//
// CROSS-MODULE WIRE CONTRACT: mirrored by backend/internal/bundle's
// FixupCommitClaimEvidence, paired ModeExact in backend/internal/wirecontract
// and pinned from both modules by testdata/wire/fixup_commit_claims.json.
type fixupCommitClaimEvidence struct {
	Marker    string   `json:"marker"`
	FileRefs  []string `json:"file_refs,omitempty"`
	TestNames []string `json:"test_names,omitempty"`
}

// verifyFlakeAbsorbedEvent is the trace event kind the verify-fix loop emits
// when it absorbs an outside-only flake at exhaustion (#4229), and the kind
// composeGateEvidence folds into gate_evidence.flake_absorbed.
const verifyFlakeAbsorbedEvent = "verify_flake_absorbed"

// flakeAbsorbedEvidence is the FLAT record of one absorbed outside-only verify
// flake (#4229). Iteration is the verify-fix iteration that absorbed it;
// TreeSHA the tree whose full verify failed and whose scoped re-run passed (the
// verified tree); Packages the failing import paths and PackageDirs their
// repo-relative dirs (the scoped re-run's --packages set); Tests the failing
// test names the full run's output named; FailedModules the modules
// scripts/test's attest named as failed; PatchCoverage the attest's
// patch-coverage verdict over the failed full run's profiles.
//
// Tests are names parsed from go test output, so every string is redacted
// before it reaches the signed bundle (composeGateEvidence).
//
// CROSS-MODULE WIRE CONTRACT: mirrored by backend/internal/bundle's
// FlakeAbsorbedEvidence, paired ModeExact in backend/internal/wirecontract and
// pinned from both modules by testdata/wire/verify_flake_absorbed_evidence.json.
type flakeAbsorbedEvidence struct {
	Iteration     int      `json:"iteration"`
	TreeSHA       string   `json:"tree_sha"`
	Packages      []string `json:"packages"`
	PackageDirs   []string `json:"package_dirs"`
	Tests         []string `json:"tests"`
	FailedModules []string `json:"failed_modules"`
	PatchCoverage string   `json:"patch_coverage"`
}

// flakeAbsorbedEvent builds the verify_flake_absorbed trace event. Its payload
// IS the evidence struct, so the emitter and composeGateEvidence's fold share
// one shape.
func flakeAbsorbedEvent(ev flakeAbsorbedEvidence) agent.Event {
	return agent.Event{
		Kind:    verifyFlakeAbsorbedEvent,
		Payload: agent.MakePayload(ev),
	}
}

// redactFlakeAbsorbed returns ev with every string field and list entry run
// through redactEvidenceText.
func redactFlakeAbsorbed(ev flakeAbsorbedEvidence) flakeAbsorbedEvidence {
	list := func(in []string) []string {
		if in == nil {
			return nil
		}
		out := make([]string, len(in))
		for i, s := range in {
			out[i] = redactEvidenceText(s)
		}
		return out
	}
	ev.TreeSHA = redactEvidenceText(ev.TreeSHA)
	ev.Packages = list(ev.Packages)
	ev.PackageDirs = list(ev.PackageDirs)
	ev.Tests = list(ev.Tests)
	ev.FailedModules = list(ev.FailedModules)
	ev.PatchCoverage = redactEvidenceText(ev.PatchCoverage)
	return ev
}

// counterfactualObservationEvidence is the FLAT record of one executed
// plan-declared counterfactual (E85.3 / #4143). Index joins it to the plan's
// counterfactuals array; ControlPath / TestRun / TestPackage echo the
// approved plan's entry; HeadSHA / TreeSHA name the verified head the scratch
// clone was materialized at (empty when no verified tree existed). Baseline is
// the unmutated run's outcome (green | red | timeout | error | skipped) and
// Observed the entry's verdict (red | green | timeout | error); Reason is a
// closed-enum cause, empty for red and green. DurationMS is the entry's
// wall-clock time and TimeoutSeconds the per-run bound it ran under.
// MutationSHA256 is the lowercase hex SHA-256 identifying the applied
// mutation, so a later battery (#4300) can tell two observations of one
// mutation from two different mutations; it is empty when no mutation was
// applied (an invalid spec, or a failure before the mutation step).
//
// There is deliberately NO output text and NO test name: go test output and
// test names are agent-authored strings, so they never cross the upload
// boundary. Every string here is either an approved-plan echo, a git object
// id, or a closed vocabulary.
//
// CROSS-MODULE WIRE CONTRACT: mirrored by backend/internal/bundle's
// CounterfactualObservationEvidence, paired ModeExact in
// backend/internal/wirecontract and pinned from both modules by
// testdata/wire/counterfactual_observation.json.
type counterfactualObservationEvidence struct {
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

// gateEvidenceRecord is a runner-owned record composeGateEvidence takes beside
// the event stream: *gateIsolationEvidence, runnerCounterfactualObservations or
// runnerDemandSources. The marker method keeps any other type (and so any
// stream-derived value) out.
type gateEvidenceRecord interface{ gateEvidenceRecord() }

func (*gateIsolationEvidence) gateEvidenceRecord() {}

// runnerCounterfactualObservations wraps the observations runPlanCounterfactuals
// returned so composeGateEvidence can take them as a runner-owned record.
type runnerCounterfactualObservations []counterfactualObservationEvidence

func (runnerCounterfactualObservations) gateEvidenceRecord() {}

// runnerDemandSources wraps the resolutions the stage's demandsource.Recorder
// recorded (ADR-161 D6 / #5996) so composeGateEvidence can take them as a
// runner-owned record.
type runnerDemandSources []demandsource.Resolution

func (runnerDemandSources) gateEvidenceRecord() {}

// demandSourcesEvidence flattens at most gateEvidenceDemandSourceCap
// resolutions, in recorded order, into the wire shape. Nil when there are
// none.
func demandSourcesEvidence(rs runnerDemandSources) []demandSourceEvidence {
	if len(rs) == 0 {
		return nil
	}
	if len(rs) > gateEvidenceDemandSourceCap {
		rs = rs[:gateEvidenceDemandSourceCap]
	}
	out := make([]demandSourceEvidence, 0, len(rs))
	for _, r := range rs {
		out = append(out, demandSourceEvidence{
			Field:             r.Field,
			Source:            string(r.Source),
			Level:             string(r.Level),
			Variable:          r.Variable,
			DeclaredUnhonored: r.DeclaredUnhonored,
		})
	}
	return out
}

// counterfactualObservedEvent builds the counterfactual_observed trace event
// for one executed counterfactual (E85.3 / #4143). The counterfactual phase
// emits exactly one per delivered spec. It is a TRACE record only:
// gate_evidence.counterfactual_observations is built from the observations the
// phase returned, never from an event of this kind, so a forged
// counterfactual_observed line in the agent's stream cannot shadow or displace
// a genuine observation. The observation rides under one `observation` key, in
// the gate_evidence wire shape.
func counterfactualObservedEvent(cfg config, obs counterfactualObservationEvidence) agent.Event {
	return agent.Event{
		Kind: "counterfactual_observed",
		Payload: agent.MakePayload(map[string]any{
			"run_id":      cfg.runID,
			"stage_id":    cfg.stageID,
			"observation": obs,
		}),
	}
}

// gateIsolationEvidence is the FLAT, pre-redacted digest of a recorded
// gateiso.Selection (#2135): Path is the precise path, Class the
// container|fallback|refused class. The runtime endpoint (raw value, socket
// path) is deliberately NOT carried.
//
// The image fields after ContainerUnavailable (E51.3 / #2136) are all
// omitempty, so a selection without a gate_container declaration marshals
// byte-identical to its #2135 form. ImageSource is stage | workflow | env;
// ImageDigest / ImageID / BuildDockerfile / BuildContext / BuildContextDigest
// flatten the image the FINAL DECIDING gate resolved (the last verify gate to
// reach the container path — absent when that gate's resolution failed);
// DistinctImagesCount is set only when the stage's gates ran in more than one
// distinct image; DeclaredUnhonored marks a declared gate_container that ran
// on a host fallback path instead. Credentials (E51.26 / #4046) is the
// credential posture the container path's runtime CLI calls ran under —
// anonymous (the runner-owned config) or operator_config
// (FISHHAWK_GATE_DOCKER_CONFIG) — and is absent on every non-container path.
//
// CROSS-MODULE WIRE CONTRACT: mirrored by backend/internal/bundle's
// GateIsolationEvidence, paired ModeExact in backend/internal/wirecontract
// and pinned from both modules by testdata/wire/gate_isolation_evidence.json.
type gateIsolationEvidence struct {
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

// gateIsolationEvidenceFor digests st's RECORDED selection — nil when no gate
// reached the exec seam (or st is nil). Every free-text field is redacted
// BEFORE it is bounded, like every sibling evidence tail: the runtime and
// selection reasons can quote an operator-set endpoint or image reference.
func gateIsolationEvidenceFor(st *gateIsolationState) *gateIsolationEvidence {
	sel, ok := st.recordedSelection()
	if !ok {
		return nil
	}
	return newGateIsolationEvidence(sel)
}

// newGateIsolationEvidence flattens and redacts one selection.
func newGateIsolationEvidence(sel gateiso.Selection) *gateIsolationEvidence {
	text := func(s string) string {
		out, _ := boundEvidenceTail(redactEvidenceText(s))
		return out
	}
	ev := &gateIsolationEvidence{
		Path:                 string(sel.Path),
		Class:                string(sel.Path.Class()),
		Mode:                 string(sel.Mode),
		Profile:              string(sel.Profile),
		Image:                text(sel.Image),
		RuntimeKind:          string(sel.Runtime.Kind),
		RuntimeSafe:          sel.Runtime.Safe,
		RuntimeReason:        text(sel.Runtime.Reason),
		RuntimeVersion:       text(sel.Runtime.Version),
		RuntimeRootless:      sel.Runtime.Rootless,
		RunnerInContainer:    sel.Runtime.RunnerInContainer,
		SandboxAvailable:     sel.Sandbox.Available,
		SandboxReason:        text(sel.Sandbox.Reason),
		Reason:               text(sel.Reason),
		ContainerUnavailable: text(sel.ContainerUnavailable),
		ImageSource:          text(sel.ImageSource),
		DistinctImagesCount:  sel.DistinctImagesCount,
		PolicyWarning:        text(sel.PolicyWarning),
		DeclaredUnhonored:    text(sel.DeclaredUnhonored),
		Credentials:          string(sel.Credentials),
	}
	if img := sel.ResolvedImage; img != nil {
		ev.ImageDigest = text(img.Digest)
		ev.ImageID = text(img.ImageID)
		ev.BuildDockerfile = text(img.BuildDockerfile)
		ev.BuildContext = text(img.BuildContext)
		ev.BuildContextDigest = text(img.ContextDigest)
	}
	return ev
}

// approvalConditionResponsesEvidence is the peeked commit-body responses
// section (#3400): Source names the sidecar it came from
// (implement_commitmsg | fixup_commitmsg), Text is the bounded pre-redacted
// section text and Truncated reports whether the 4 KiB bound cut it. Mirrors
// bundle.ApprovalConditionResponsesEvidence — json tags MUST stay identical.
type approvalConditionResponsesEvidence struct {
	Source    string `json:"source"`
	Text      string `json:"text"`
	Truncated bool   `json:"truncated,omitempty"`
}

// diffCoverageEvidence digests one diff-coverage measurement (#1888).
// Bounded like every sibling: no report body, no command output beyond the
// existing tail cap, and UncoveredFiles capped at diffCoverageMaxUncovered.
// The json tags MUST stay identical to the backend's
// bundle.DiffCoverageEvidence mirror — the same lockstep runner↔backend
// wire contract as the parent payload.
type diffCoverageEvidence struct {
	// Outcome is "measured" (the command ran, the report parsed, the
	// counts below are meaningful), "failed" (the measurement could not
	// be completed; Reason names why) or "not_measured" (#5807, ADR-102
	// A2: the container runtime attested that the coverage command's
	// memory-bounded gate container was OOM-killed, so nothing was
	// measured; Reason names FISHHAWK_GATE_MEMORY). not_measured is
	// runner-declared from the out-of-band runtime attestation, never from
	// the command's output, and is never reported as "failed".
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

// fixupSelfReportDivergenceEvidence digests an advisory fix-up self-report
// divergence (#1210): the agent's claimed verify status vs the runner's actual
// committed-tree verify outcome. The json tags MUST stay identical to the
// backend's bundle.FixupSelfReportDivergenceEvidence mirror — the same lockstep
// runner↔backend wire contract as the parent payload.
type fixupSelfReportDivergenceEvidence struct {
	ClaimedVerifyStatus string `json:"claimed_verify_status"`
	ActualVerifyStatus  string `json:"actual_verify_status"`
}

// fixupReportingObligationEvidence is one validated per-obligation self-report
// (#2737): the obligation id the agent answered and the status literal it
// claimed (`met` | `declined`).
//
// There is deliberately NO free-text field. The agent's attestation and decline
// reason are validated on the runner and discarded there
// (validateFixupObligationReports): the fix-up agent runs arbitrary repository
// commands, so that text is agent-controlled and would cross this upload
// boundary into the reviewer's prompt without ever appearing in the committed
// diff. Only the shape-constrained join key and the status literal are
// transmitted.
//
// The json tags MUST stay identical to the backend's
// bundle.FixupReportingObligationEvidence mirror — the same lockstep
// runner↔backend wire contract as the parent payload.
type fixupReportingObligationEvidence struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

// fixupCounterfactualEvidence is one validated counterfactual self-report
// (#3042): the declared-scope control path the agent counterfactually tested,
// the outcome literal it claims it observed (`red` | `green` | `not_run`), and
// whether it restored the control afterwards.
//
// There is deliberately NO free-text field. The agent's `record` narrative —
// what it mutated and what it saw — is REQUIRED (it forces the agent to have
// actually run the mutation) but validated on the runner and discarded there
// (validateFixupCounterfactuals): the fix-up agent runs arbitrary repository
// commands, so that text is agent-controlled and would cross this upload
// boundary into the reviewer's prompt without ever appearing in the committed
// diff. ControlPath is not free text either — it must be a member of the
// stage's already-declared scope.files set, so it can carry nothing the
// reviewer prompt does not already name.
//
// Everything here is an agent CLAIM, not a runner observation: the runner never
// witnessed the mutation, so `observed: red` does NOT close the
// no-op-mutation class. The reviewer prompt says so explicitly.
//
// Kind is the ONE exception to that agent-CLAIM framing: it is RUNNER-DERIVED
// from the already-scope-validated ControlPath by classifyCounterfactualControlKind,
// never authored by the agent (fixupCounterfactualReport carries no Kind member,
// so an agent-supplied `kind` key is ignored by encoding/json). It lets the
// reviewer tell an EXPECTED green on a test-side guard from an ANOMALOUS green on
// an unpinned production control.
//
// The json tags MUST stay identical to the backend's
// bundle.FixupCounterfactualEvidence mirror — the same lockstep runner↔backend
// wire contract as the parent payload.
type fixupCounterfactualEvidence struct {
	ControlPath string `json:"control_path"`
	// Kind is RUNNER-DERIVED (production | test) from the scope-member control
	// path, NEVER agent-authored — see the type doc. omitempty is deliberate: it
	// keeps a stage with no counterfactuals byte-identical and lets an older
	// bundle carrying no `kind` decode to the empty string, which downstream
	// treats as unclassified and renders exactly as it does today. The json tag
	// MUST stay identical to backend/internal/bundle's mirror, the same lockstep
	// contract the sibling fields carry.
	Kind     string `json:"kind,omitempty"`
	Observed string `json:"observed"`
	Restored bool   `json:"restored"`
}

// scopeExemptionEvidence is one validated scope self-exemption (#1153): a
// declared scope.files path the agent deliberately left unchanged plus the
// reason. The json tags MUST stay identical to the backend's
// bundle.ScopeExemptionEvidence mirror — the same lockstep runner↔backend wire
// contract as the parent payload.
type scopeExemptionEvidence struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// bindingAssertionEvidence is one digested binding-assertion check (#1171):
// the operator-declared type/path/literal plus whether the committed tree
// satisfied it. The json tags MUST stay identical to the backend's
// bundle.BindingAssertionEvidence mirror — the same lockstep runner↔backend
// wire contract as the parent payload.
type bindingAssertionEvidence struct {
	Type      string `json:"type"`
	Path      string `json:"path"`
	Literal   string `json:"literal"`
	Satisfied bool   `json:"satisfied"`
}

// verifyRunEvidence summarizes one verify_run event. OutputTail is the
// bounded, redacted tail of the command's combined output; on the
// gates' skip paths it carries the skip reason (e.g. "worktree_tmp:
// ..."), so a skipped outcome is never reason-less.
//
// CROSS-MODULE WIRE CONTRACT: mirrored by backend/internal/bundle's
// VerifyRunEvidence (#5529). The json tags MUST stay identical; the pair is
// registered in backend/internal/wirecontract's manifest and the marshaled
// bytes are pinned by the shared goldens testdata/wire/gate_verify_run_failures.json,
// (for no_verdict, #5812) testdata/wire/gate_verify_run_no_verdict.json and
// (for the runtime-attested OOM kill, #5807) testdata/wire/gate_verify_run_oom_killed.json.
type verifyRunEvidence struct {
	Command       string `json:"command"`
	ExitCode      int    `json:"exit_code"`
	Outcome       string `json:"outcome"`
	HeadSHA       string `json:"head_sha,omitempty"`
	TreeSHA       string `json:"tree_sha,omitempty"`
	OutputTail    string `json:"output_tail,omitempty"`
	TailTruncated bool   `json:"tail_truncated,omitempty"`
	// Failures is the failure-signal excerpt (#5529) of a NON-passed run:
	// failureSignalExcerpt over the WHOLE redacted output, bounded to
	// gateEvidenceFailuresBytes. It carries the go-test FAIL/panic/race lines,
	// compiler diagnostics and a harness's column-0 `FAIL: ` row with context,
	// including rows the OutputTail lost. Empty for a passed run and when the
	// output carries no signal line; additive/omitempty, so older bundles
	// decode to "".
	Failures string `json:"failures,omitempty"`
	// NoVerdict is the runner-declared no-verdict disposition (#5812) of a
	// committed-tree verify that reached no verdict — one value of the CLOSED
	// vocabulary in verifynoverdict.go (refused, unavailable, launch_failed,
	// timed_out, lock_contended, and oom_killed — produced since #5807 by the
	// gateOOMKilled disposition, a runtime-attested OOM kill of the
	// memory-bounded gate container, ADR-102 A2). It is copied
	// verbatim from the verify_run payload, which only
	// runVerifyCommittedTreeEnv's stampVerifyRunNoVerdict sets, so it is
	// present only on the run the gate declared; an executed run never
	// carries it. Additive/omitempty: older bundles decode to "".
	NoVerdict string `json:"no_verdict,omitempty"`
	// Superseded is true when a LATER verify_run iteration superseded this
	// one in the verify-fix loop (#651/#800), so it is NOT the committed-tree
	// result — the loop re-ran the SAME gate on a newer tree and only the
	// LAST verify_run reflects the pushed/committed tree (it agrees with
	// verify_summary.Outcome). The terminal (last) run is NEVER marked, so a
	// genuine terminal failure stays a committed-tree blocker (#1205).
	// Additive/omitempty: older bundles decode to false (not superseded).
	Superseded bool `json:"superseded,omitempty"`
}

// verifySummaryEvidence mirrors the verify-fix loop's verify_summary
// outcome. Detail is redacted and tail-bounded like the run tails.
type verifySummaryEvidence struct {
	Outcome       string `json:"outcome"`
	Iterations    int    `json:"iterations"`
	MaxIterations int    `json:"max_iterations"`
	Detail        string `json:"detail,omitempty"`
}

// scopeFactsEvidence carries the declared-vs-staged scope facts.
// StagedFiles is a pointer so "no git_diff event ran" (nil) stays
// distinguishable from a real zero-file diff. UndeclaredPaths is the
// scope_drift list of agent-touched paths excluded from the commit.
// UndeclaredCategorized is the per-path A/B categorization of the same
// list (#991); it is additive and may be absent (categorization is
// best-effort at the emit site), so UndeclaredPaths stays the
// authoritative drift list.
type scopeFactsEvidence struct {
	DeclaredFiles         int                 `json:"declared_files"`
	StagedFiles           *int                `json:"staged_files,omitempty"`
	UndeclaredPaths       []string            `json:"undeclared_paths,omitempty"`
	UndeclaredCategorized []driftPathEvidence `json:"undeclared_categorized,omitempty"`
}

// driftPathEvidence is one categorized scope-drift path (#991).
// Category "A" is an agent edit to a tracked file that was EXCLUDED
// from the commit (the pushed head may be missing a required change);
// category "B" is a file created out of scope (where the #818/#825
// created-out-of-scope gate applies). Disposition records what the
// enforcement did with the path: "excluded_from_commit" or
// "would_fail_loud". The json tags MUST stay identical to the backend's
// bundle.DriftPathEvidence mirror — same lockstep wire contract as the
// parent payload.
type driftPathEvidence struct {
	Path        string `json:"path"`
	Category    string `json:"category"`
	Disposition string `json:"disposition,omitempty"`
}

// policyViolationEvidence is one policy_event with outcome
// "violation" (today: the constraint enforcer's per-violation
// events). Detail is redacted.
type policyViolationEvidence struct {
	Check      string   `json:"check"`
	Constraint string   `json:"constraint,omitempty"`
	Detail     string   `json:"detail,omitempty"`
	Files      []string `json:"files,omitempty"`
}

// composeGateEvidence scans the stage's collected events and
// synthesizes the single gate_evidence event described above.
// declaredScopeCount is the number of declared scope.files paths
// (post-amendment-fold, the same count every gate enforces).
//
// Returns nil when no gate ran — no verify_run, verify_summary, or
// policy_event in the slice and no isolation, counterfactual or demand-source
// record — so stages without
// gates add no event and the backend's no-evidence prompt path stays
// byte-identical. Individual payloads that fail to decode are skipped
// best-effort: the evidence is advisory prompt context, never a gate
// itself.
//
// records are the runner's OWN records — never stream events:
//   - *gateIsolationEvidence: the recorded selection digest
//     (gateIsolationEvidenceFor; nil when no gate reached the seam). It is the
//     ONLY source of the gate_isolation member: a `gate_isolation`-kind event
//     in the stream is not folded and does not count as a gate having run
//     (#2135).
//   - runnerCounterfactualObservations: the plan-declared counterfactual
//     observations runPlanCounterfactuals returned (E85.3 / #4143). They are
//     the ONLY source of the counterfactual_observations member, on the same
//     rule: a counterfactual_observed-kind event in the stream is not folded
//     and does not count as a gate having run, so a forged one can neither
//     fill the cap ahead of a genuine GREEN nor supply the member on its own.
//   - runnerDemandSources: the stage's demandsource.Recorder resolutions
//     (ADR-161 D6 / #5996). They are the ONLY source of the demand_sources
//     member, on the same rule. A non-empty record is evidence-bearing on its
//     own: a stage that resolved a demand but ran no gate still emits
//     gate_evidence (scope_facts + demand_sources), which moves a gate-less
//     stage's review prompt off the no-evidence path. An empty record leaves
//     the payload byte-identical.
func composeGateEvidence(events []agent.Event, declaredScopeCount int, records ...gateEvidenceRecord) *agent.Event {
	var iso *gateIsolationEvidence
	var observations []counterfactualObservationEvidence
	var demandSources []demandSourceEvidence
	for _, r := range records {
		switch v := r.(type) {
		case *gateIsolationEvidence:
			if v != nil {
				iso = v
			}
		case runnerCounterfactualObservations:
			observations = v
		case runnerDemandSources:
			demandSources = demandSourcesEvidence(v)
		}
	}
	gateRan := iso != nil || len(observations) > 0 || len(demandSources) > 0
	for _, e := range events {
		switch e.Kind {
		case "verify_run", "verify_summary", "policy_event", "binding_assertion", "scope_files_exempted", "fixup_selfreport_divergence", "fixup_reporting_obligations", "fixup_counterfactuals", "diff_coverage", "approval_condition_responses", fixupCommitClaimsUnbackedEvent:
			gateRan = true
		}
	}
	if !gateRan {
		return nil
	}

	payload := gateEvidencePayload{
		ScopeFacts:    &scopeFactsEvidence{DeclaredFiles: declaredScopeCount},
		GateIsolation: iso,
	}
	if len(observations) > gateEvidenceCounterfactualCap {
		observations = observations[:gateEvidenceCounterfactualCap]
	}
	if len(observations) > 0 {
		payload.CounterfactualObservations = append([]counterfactualObservationEvidence(nil), observations...)
	}
	payload.DemandSources = demandSources

	for _, e := range events {
		switch e.Kind {
		case "verify_run":
			var w struct {
				Command  string `json:"command"`
				ExitCode int    `json:"exit_code"`
				Output   string `json:"output"`
				Outcome  string `json:"outcome"`
				HeadSHA  string `json:"head_sha"`
				TreeSHA  string `json:"tree_sha"`
				// NoVerdict (#5812): the runner's own closed-vocabulary
				// declaration, never derived from the untrusted output.
				NoVerdict string `json:"no_verdict"`
			}
			if json.Unmarshal(e.Payload, &w) != nil {
				continue
			}
			redacted := redactEvidenceText(w.Output)
			tail, truncated := boundEvidenceTail(redacted)
			var failures string
			if w.Outcome != "passed" {
				failures = failureSignalExcerpt(redacted, gateEvidenceFailuresBytes)
			}
			payload.VerifyRuns = append(payload.VerifyRuns, verifyRunEvidence{
				Command:       w.Command,
				ExitCode:      w.ExitCode,
				Outcome:       w.Outcome,
				HeadSHA:       w.HeadSHA,
				TreeSHA:       w.TreeSHA,
				OutputTail:    tail,
				TailTruncated: truncated,
				Failures:      failures,
				NoVerdict:     w.NoVerdict,
			})
		case "verify_summary":
			var w struct {
				Outcome       string `json:"outcome"`
				Iterations    int    `json:"iterations"`
				MaxIterations int    `json:"max_iterations"`
				Detail        string `json:"detail"`
			}
			if json.Unmarshal(e.Payload, &w) != nil {
				continue
			}
			detail, _ := boundEvidenceTail(redactEvidenceText(w.Detail))
			payload.VerifySummary = &verifySummaryEvidence{
				Outcome:       w.Outcome,
				Iterations:    w.Iterations,
				MaxIterations: w.MaxIterations,
				Detail:        detail,
			}
		case "verify_infra_flake_retry":
			payload.FlakeRetries++
		case verifyFlakeAbsorbedEvent:
			// Last-write-wins. Not a gate on its own: the absorbing loop
			// always emits verify_run + verify_summary beside it, so it
			// is deliberately absent from the gateRan kinds above.
			var w flakeAbsorbedEvidence
			if json.Unmarshal(e.Payload, &w) != nil {
				continue
			}
			fa := redactFlakeAbsorbed(w)
			payload.FlakeAbsorbed = &fa
		case "policy_event":
			var w struct {
				Check                 string              `json:"check"`
				Outcome               string              `json:"outcome"`
				Undeclared            []string            `json:"undeclared"`
				UndeclaredCategorized []driftPathEvidence `json:"undeclared_categorized"`
				Constraint            string              `json:"constraint"`
				Detail                string              `json:"detail"`
				Files                 []string            `json:"files"`
			}
			if json.Unmarshal(e.Payload, &w) != nil {
				continue
			}
			switch {
			case w.Check == "scope_drift" && w.Outcome == "excluded":
				payload.ScopeFacts.UndeclaredPaths =
					append(payload.ScopeFacts.UndeclaredPaths, w.Undeclared...)
				payload.ScopeFacts.UndeclaredCategorized =
					append(payload.ScopeFacts.UndeclaredCategorized, w.UndeclaredCategorized...)
			case w.Outcome == "violation":
				payload.PolicyViolations = append(payload.PolicyViolations, policyViolationEvidence{
					Check:      w.Check,
					Constraint: w.Constraint,
					Detail:     redactEvidenceText(w.Detail),
					Files:      w.Files,
				})
			}
		case "binding_assertion":
			var w struct {
				Assertions []bindingAssertionEvidence `json:"assertions"`
			}
			if json.Unmarshal(e.Payload, &w) != nil {
				continue
			}
			payload.BindingAssertions = append(payload.BindingAssertions, w.Assertions...)
		case "scope_files_exempted":
			var w struct {
				Exemptions []scopeExemptionEvidence `json:"exemptions"`
			}
			if json.Unmarshal(e.Payload, &w) != nil {
				continue
			}
			payload.ScopeExemptions = append(payload.ScopeExemptions, w.Exemptions...)
		case "fixup_selfreport_divergence":
			var w struct {
				ClaimedVerifyStatus string `json:"claimed_verify_status"`
				ActualVerifyStatus  string `json:"actual_verify_status"`
			}
			if json.Unmarshal(e.Payload, &w) != nil {
				continue
			}
			payload.FixupSelfReportDivergence = &fixupSelfReportDivergenceEvidence{
				ClaimedVerifyStatus: w.ClaimedVerifyStatus,
				ActualVerifyStatus:  w.ActualVerifyStatus,
			}
		case "fixup_reporting_obligations":
			var w struct {
				Obligations []fixupReportingObligationEvidence `json:"obligations"`
			}
			if json.Unmarshal(e.Payload, &w) != nil {
				continue
			}
			payload.FixupReportingObligations = append(payload.FixupReportingObligations, w.Obligations...)
		case "fixup_counterfactuals":
			var w struct {
				Counterfactuals []fixupCounterfactualEvidence `json:"counterfactuals"`
			}
			if json.Unmarshal(e.Payload, &w) != nil {
				continue
			}
			payload.FixupCounterfactuals = append(payload.FixupCounterfactuals, w.Counterfactuals...)
		case "approval_condition_responses":
			var w approvalConditionResponsesEvidence
			if json.Unmarshal(e.Payload, &w) != nil {
				continue
			}
			// Already bounded + pre-redacted at the emit site
			// (peekApprovalConditionResponses); carried verbatim.
			acr := w
			payload.ApprovalConditionResponses = &acr
		case fixupCommitClaimsUnbackedEvent:
			// Last-write-wins. Already bounded and charset-limited at the emit
			// site (emitFixupCommitClaims); carried verbatim.
			var w fixupCommitClaimsEvidence
			if json.Unmarshal(e.Payload, &w) != nil {
				continue
			}
			fcc := w
			payload.FixupCommitClaims = &fcc
		case "diff_coverage":
			var w diffCoverageEvidence
			if json.Unmarshal(e.Payload, &w) != nil {
				continue
			}
			// Pre-redact + bound the only free-text field, exactly like
			// every other evidence tail: Reason can quote the coverage
			// command's stderr, which is agent/customer-controlled text.
			w.Reason, _ = boundEvidenceTail(redactEvidenceText(w.Reason))
			w.Command = redactEvidenceText(w.Command)
			if len(w.UncoveredFiles) > diffCoverageMaxUncovered {
				w.UncoveredFiles = w.UncoveredFiles[:diffCoverageMaxUncovered]
			}
			dc := w
			payload.DiffCoverage = &dc
		case "git_diff":
			var w struct {
				NumFiles int `json:"num_files"`
			}
			if json.Unmarshal(e.Payload, &w) != nil {
				continue
			}
			// Last-write-wins, matching the backend's ExtractDiff: the
			// #870 post-fix-loop re-emit supersedes the pre-reconcile diff.
			n := w.NumFiles
			payload.ScopeFacts.StagedFiles = &n
		}
	}

	// Mark every verify_run EXCEPT the last as superseded (#1205). The
	// verify-fix loop re-runs the SAME committed-tree gate per iteration; an
	// earlier failing iteration that the loop then absorbed and re-ran green
	// operates on a stale tree, so surfacing it as the committed-tree result
	// false-rejects the review (run fa5a6416/#1199). Only the LAST verify_run
	// reflects the pushed/committed tree and agrees with verify_summary.Outcome,
	// so it is NEVER marked — a genuine terminal failure (including a
	// budget-exhausted [fail,fail] loop) still surfaces as a blocker.
	if len(payload.VerifyRuns) > 1 {
		for i := 0; i < len(payload.VerifyRuns)-1; i++ {
			payload.VerifyRuns[i].Superseded = true
		}
	}

	return &agent.Event{
		Kind:    "gate_evidence",
		Payload: agent.MakePayload(payload),
	}
}

// redactEvidenceText runs RedactDefault over one free-text field.
// Redaction happens BEFORE bounding: if the tail cut ran first, it
// could slice a credential in half and the remaining fragment would no
// longer match any pattern — leaking half a secret into the evidence.
func redactEvidenceText(s string) string {
	if s == "" {
		return s
	}
	red, _ := redaction.RedactDefault([]byte(s))
	return string(red)
}

// boundEvidenceTail bounds a diagnostic text to its last
// gateEvidenceTailLines lines and gateEvidenceTailBytes bytes,
// reporting whether anything was cut. The byte cap keeps the suffix
// (failures conventionally end with the summary line) and trims any
// leading partial UTF-8 rune the cut exposed.
func boundEvidenceTail(s string) (string, bool) {
	s = strings.TrimRight(s, "\n")
	if s == "" {
		return "", false
	}
	truncated := false
	lines := strings.Split(s, "\n")
	if len(lines) > gateEvidenceTailLines {
		lines = lines[len(lines)-gateEvidenceTailLines:]
		truncated = true
	}
	out := strings.Join(lines, "\n")
	if len(out) > gateEvidenceTailBytes {
		out = out[len(out)-gateEvidenceTailBytes:]
		for len(out) > 0 && !utf8.RuneStart(out[0]) {
			out = out[1:]
		}
		truncated = true
	}
	return out, truncated
}
