package wirecontract

// Mode selects how a Pair's two endpoints are compared.
type Mode int

const (
	// ModeExact requires the sorted (json name, options) tuple lists to be
	// EQUAL. Used for leaf structs that genuinely round-trip both ways, so
	// options (including omitempty) must match.
	ModeExact Mode = iota
	// ModeSubset requires every CONSUMER json name to exist on the EMITTER
	// (names only). Used when one side decodes a subset of the other's fields.
	// See checkSubset for the condition-3 option handling.
	ModeSubset
)

// Endpoint names one side of a wire contract: a repo-relative source file and
// the struct type declared in it.
type Endpoint struct {
	File string
	Type string
}

// Allowance is one emitter-only json name a ModeSubset pair tolerates, with the
// reason it is not a consumer-side omission.
type Allowance struct {
	JSONName string
	Reason   string
}

// Pair is one cross-module wire contract: an emitter struct and a consumer
// struct that must agree by json tag.
type Pair struct {
	// Name is a human label; Anchor is the tracking issue/ADR for the contract.
	Name   string
	Anchor string
	// Emitter marshals the wire bytes; Consumer decodes them.
	Emitter  Endpoint
	Consumer Endpoint
	Mode     Mode
	// AllowedEmitterOnly lists emitter json names the consumer legitimately
	// does not decode (ModeSubset only), each with a reason.
	AllowedEmitterOnly []Allowance
	// EmitterOnlyUnchecked skips the emitter-only allow-list entirely
	// (ModeSubset only): use when the emitter is a UNION whose extra names
	// belong to sibling consumers and an allow-list would restate the union.
	EmitterOnlyUnchecked bool
}

// Manifest is the declarative seed: the paired contracts, the files the
// completeness sweep scans, and the marker-bearing declarations that have no
// struct counterpart.
type Manifest struct {
	Pairs        []Pair
	CoveredFiles []string
	// UnpairedExemptions are marker-bearing declarations with no cross-module
	// struct counterpart (e.g. a marker about a field's referenced type rather
	// than the enclosing struct's own wire shape).
	UnpairedExemptions []Endpoint
}

const (
	promptFile    = "backend/internal/server/prompt.go"
	bindingsFile  = "backend/internal/server/binding_assertions.go"
	pullRequestGo = "backend/internal/server/pullrequest.go"
	// reviewRecoveryGo holds the backend twin of the runner's retained required
	// review (ADR-140 (#5047) D9).
	reviewRecoveryGo = "backend/internal/server/review_recovery.go"
	scopeCompFile    = "backend/internal/server/scope_completeness.go"
	acceptanceGo     = "backend/internal/server/acceptance.go"
	// acceptanceTranscriptGo holds the backend twins of the runner's
	// acceptance-transcript wire shapes (E72.5 / #3329).
	acceptanceTranscriptGo = "backend/internal/server/acceptance_transcript.go"
	reapFailureGo          = "backend/internal/server/reap_failure.go"
	uploadFile             = "runner/internal/upload/upload.go"
	scenarioFile           = "runner/internal/scenario/scenario.go"
	// runnerGateEvidenceGo / bundleGo hold the gate_evidence member pairs: the
	// gate_isolation evidence (#2135), the counterfactual observation (#4143),
	// the absorbed verify flake (#4229) and the fix-up commit-message claims
	// wrapper and leaf (#4337). Only those structs carry the marker in either
	// file.
	runnerGateEvidenceGo = "runner/cmd/fishhawk-runner/gateevidence.go"
	bundleGo             = "backend/internal/bundle/bundle.go"
	// specialistJobGo holds the backend's specialist-job HTTP shapes and
	// specialistJobPkgGo the completion envelope the runner ships (E85.9 /
	// #4300). The latter carries no marker (it is slice 0's contract file);
	// the manifest row is what guards it.
	specialistJobGo    = "backend/internal/server/specialist_job.go"
	specialistJobPkgGo = "backend/internal/specialistjob/specialistjob.go"
	mcpTokenGo         = "backend/internal/server/mcptoken.go"
	// stageProgressGo holds the backend's decoder for the runner's
	// stage-progress heartbeat (#2541, phase fields #4023).
	stageProgressGo = "backend/internal/server/stage_progress.go"
	// traceGo holds the trace upload's 202 body (traceUploadResponse, #5535)
	// and runnerBundleGo the runner's signed bundle manifest (ManifestData,
	// #5535 verify_pin_head_sha).
	traceGo        = "backend/internal/server/trace.go"
	runnerBundleGo = "runner/internal/bundle/bundle.go"

	captainRequestGo = "backend/internal/server/captain_request.go"
	captainViewGo    = "backend/internal/captainrequest/envelope.go"
	captainRenderGo  = "backend/internal/captainrequest/render.go"
	captainChainGo   = "backend/internal/captainrequest/chain.go"
	inboxGo          = "cli/internal/httpclient/inbox.go"
)

// SeedManifest lists the cross-module contracts checked for tag parity.
func SeedManifest() Manifest {
	return Manifest{
		Pairs: []Pair{
			{
				Name: "mcp_token_binding", Anchor: "#6241",
				Emitter:  Endpoint{File: uploadFile, Type: "mcpTokenBindingRequest"},
				Consumer: Endpoint{File: mcpTokenGo, Type: "mcpTokenBindingRequest"},
				Mode:     ModeExact,
			},
			{
				Name: "stage_read_api", Anchor: "#5419",
				Emitter:  Endpoint{File: "backend/internal/server/reads.go", Type: "stageResponse"},
				Consumer: Endpoint{File: "backend/internal/mcpserver/client.go", Type: "Stage"},
				Mode:     ModeSubset,
				AllowedEmitterOnly: []Allowance{
					{JSONName: "gate", Reason: "the MCP stage DTO does not consume gate rendering"},
					{JSONName: "resolved_model", Reason: "the MCP stage DTO does not consume model rendering"},
					{JSONName: "acceptance_provision_entitlement", Reason: "consumed by the MCP dispatch preflight (#5991), which adds the Stage DTO field; this slice (#5989) does not touch backend/internal/mcpserver"},
				},
			},
			// ---- ModeExact leaf pairs (round-trip both ways) ----
			{
				Name: "scope_file", Anchor: "#824",
				Emitter:  Endpoint{File: promptFile, Type: "scopeFile"},
				Consumer: Endpoint{File: uploadFile, Type: "ScopeFile"},
				Mode:     ModeExact,
			},
			{
				Name: "binding_assertion", Anchor: "#1171",
				Emitter:  Endpoint{File: bindingsFile, Type: "bindingAssertion"},
				Consumer: Endpoint{File: uploadFile, Type: "BindingAssertion"},
				Mode:     ModeExact,
			},
			{
				Name: "scope_exemption", Anchor: "#1229",
				Emitter:  Endpoint{File: promptFile, Type: "scopeExemption"},
				Consumer: Endpoint{File: uploadFile, Type: "ScopeExemption"},
				Mode:     ModeExact,
			},
			{
				Name: "diff_coverage_config", Anchor: "#1888",
				Emitter:  Endpoint{File: promptFile, Type: "diffCoverageConfig"},
				Consumer: Endpoint{File: uploadFile, Type: "DiffCoverageConfig"},
				Mode:     ModeExact,
			},
			{
				// The stage's effective gate_container declaration (E51.3 /
				// #2136). ModeExact: a flat leaf, and the member bytes are
				// ALSO pinned by the shared golden
				// testdata/wire/gate_container_prompt.json.
				Name: "gate_container_config", Anchor: "#2136",
				Emitter:  Endpoint{File: promptFile, Type: "gateContainerConfig"},
				Consumer: Endpoint{File: uploadFile, Type: "GateContainerConfig"},
				Mode:     ModeExact,
			},
			{
				// promptResponse.slice_gate (#5498): the decomposition-child
				// slice-gate config. ModeExact: flat leaves, and the member
				// bytes are ALSO pinned by the shared golden
				// testdata/wire/slice_gate_prompt.json.
				Name: "slice_gate_config", Anchor: "#5498",
				Emitter:  Endpoint{File: promptFile, Type: "sliceGateConfig"},
				Consumer: Endpoint{File: uploadFile, Type: "SliceGateConfig"},
				Mode:     ModeExact,
			},
			{
				Name: "fixup_apply_patch", Anchor: "#1165",
				Emitter:  Endpoint{File: promptFile, Type: "fixupApplyPatch"},
				Consumer: Endpoint{File: uploadFile, Type: "FixupApplyPatch"},
				Mode:     ModeExact,
			},
			{
				Name: "unsatisfied_assertion", Anchor: "#2501",
				Emitter:  Endpoint{File: scopeCompFile, Type: "unsatisfiedAssertion"},
				Consumer: Endpoint{File: uploadFile, Type: "BindingAssertionReport"},
				Mode:     ModeExact,
			},
			// ---- E72.4 / #3328 replayable scenario corpus (ModeExact) ----
			// The runner PRODUCES ReplaySet / ReplayedScenario (injected into the
			// validated verdict) and CONSUMES RetiredEntry / AcceptanceCriterionEntry
			// (served on the acceptance prompt). Exact mode pins the cap fields
			// (cap / corpus_size / served / sampled_out) so a renamed tag cannot
			// silently drop the replay-cap evidence from the recorded outcome.
			{
				Name: "acceptance_replay_set", Anchor: "#3328",
				Emitter:  Endpoint{File: scenarioFile, Type: "ReplaySet"},
				Consumer: Endpoint{File: acceptanceGo, Type: "acceptanceReplay"},
				Mode:     ModeExact,
			},
			{
				Name: "acceptance_replayed_scenario", Anchor: "#3328",
				Emitter:  Endpoint{File: scenarioFile, Type: "ReplayedScenario"},
				Consumer: Endpoint{File: acceptanceGo, Type: "acceptanceReplayedScenario"},
				Mode:     ModeExact,
			},
			{
				Name: "acceptance_retired_scenario", Anchor: "#3328",
				Emitter:  Endpoint{File: promptFile, Type: "retiredScenarioEntry"},
				Consumer: Endpoint{File: scenarioFile, Type: "RetiredEntry"},
				Mode:     ModeExact,
			},
			{
				Name: "acceptance_criterion_entry", Anchor: "#3328",
				Emitter:  Endpoint{File: promptFile, Type: "acceptanceCriterionEntry"},
				Consumer: Endpoint{File: uploadFile, Type: "AcceptanceCriterionEntry"},
				Mode:     ModeExact,
			},
			// ---- ModeExact: acceptance transcript (E72.5 / #3329) ----
			// The runner PRODUCES the transcript body (validated + redacted,
			// shipped to POST /v0/runs/{run_id}/acceptance/transcript) and the
			// runner-injected verdict ref; the backend decodes both. Exact mode
			// so a renamed tag cannot silently drop a field the backend
			// validator bounds at ingest (the render-safety property).
			{
				Name: "acceptance_transcript", Anchor: "#3329",
				Emitter:  Endpoint{File: uploadFile, Type: "AcceptanceTranscript"},
				Consumer: Endpoint{File: acceptanceTranscriptGo, Type: "acceptanceTranscriptBody"},
				Mode:     ModeExact,
			},
			{
				Name: "acceptance_transcript_criterion", Anchor: "#3329",
				Emitter:  Endpoint{File: uploadFile, Type: "AcceptanceTranscriptCriterion"},
				Consumer: Endpoint{File: acceptanceTranscriptGo, Type: "acceptanceTranscriptCriterion"},
				Mode:     ModeExact,
			},
			{
				Name: "acceptance_transcript_request", Anchor: "#3329",
				Emitter:  Endpoint{File: uploadFile, Type: "AcceptanceTranscriptRequest"},
				Consumer: Endpoint{File: acceptanceTranscriptGo, Type: "acceptanceTranscriptRequest"},
				Mode:     ModeExact,
			},
			{
				Name: "acceptance_transcript_ref", Anchor: "#3329",
				Emitter:  Endpoint{File: uploadFile, Type: "AcceptanceTranscriptRef"},
				Consumer: Endpoint{File: acceptanceTranscriptGo, Type: "acceptanceTranscriptRef"},
				Mode:     ModeExact,
			},
			{
				// The required supplemental review a held-commit resume owes
				// (ADR-140 (#5047) D9). ModeExact: absent, null and empty are three
				// states, so no side may add omitempty. The bytes are ALSO pinned by
				// the shared golden testdata/wire/review_obligation_wire.json.
				Name: "held_commit_review_obligation", Anchor: "ADR-140/#5047",
				Emitter:  Endpoint{File: reviewRecoveryGo, Type: "reviewObligation"},
				Consumer: Endpoint{File: uploadFile, Type: "ReviewObligation"},
				Mode:     ModeExact,
			},
			{
				// ADR-160's spec-declared acceptance provisioner block (D3 / D7,
				// #5989), served on promptResponse.acceptance_provision. The bytes
				// are ALSO pinned by the shared golden
				// testdata/wire/acceptance_provision_prompt.json.
				Name: "acceptance_provision", Anchor: "ADR-160/#5989",
				Emitter:  Endpoint{File: promptFile, Type: "acceptanceProvision"},
				Consumer: Endpoint{File: uploadFile, Type: "AcceptanceProvision"},
				Mode:     ModeExact,
			},
			// ---- ModeSubset: prompt response -> fetched prompt ----
			{
				Name: "prompt_response", Anchor: "#2501/#2596",
				Emitter:  Endpoint{File: promptFile, Type: "promptResponse"},
				Consumer: Endpoint{File: uploadFile, Type: "FetchedPrompt"},
				Mode:     ModeSubset,
				AllowedEmitterOnly: []Allowance{{
					JSONName: "scope_constraint",
					Reason:   "decomposed-child agent-facing narrowing (#2596) read by the SPA only; grep confirms no ScopeConstraint/scope_constraint reference anywhere under runner/",
				}},
			},
			// ---- ModeSubset: pullRequestBody union -> the three ship bodies ----
			// pullRequestBody is the UNION of every ship outcome, so its extra
			// names belong to sibling bodies; an allow-list would have to
			// restate the whole union, hence EmitterOnlyUnchecked.
			{
				Name: "ship_scope_park", Anchor: "#1231/#2501",
				Emitter:              Endpoint{File: pullRequestGo, Type: "pullRequestBody"},
				Consumer:             Endpoint{File: uploadFile, Type: "pullRequestScopeParkBody"},
				Mode:                 ModeSubset,
				EmitterOnlyUnchecked: true,
			},
			{
				// The amendment-pending park report (#5412). The bytes are ALSO
				// pinned by the shared fixture testdata/wire/amendment_park_report.json.
				Name: "ship_amendment_park", Anchor: "#5412",
				Emitter:              Endpoint{File: pullRequestGo, Type: "pullRequestBody"},
				Consumer:             Endpoint{File: uploadFile, Type: "pullRequestAmendmentParkBody"},
				Mode:                 ModeSubset,
				EmitterOnlyUnchecked: true,
			},
			{
				Name: "ship_failure", Anchor: "#742/#2169",
				Emitter:              Endpoint{File: pullRequestGo, Type: "pullRequestBody"},
				Consumer:             Endpoint{File: uploadFile, Type: "pullRequestFailureBody"},
				Mode:                 ModeSubset,
				EmitterOnlyUnchecked: true,
			},
			{
				Name: "ship_child_push", Anchor: "#771",
				Emitter:              Endpoint{File: pullRequestGo, Type: "pullRequestBody"},
				Consumer:             Endpoint{File: uploadFile, Type: "pullRequestChildPushBody"},
				Mode:                 ModeSubset,
				EmitterOnlyUnchecked: true,
			},
			{
				// The acceptance runner's not-pushed persist report (#5307):
				// persist_outcome, push_attempted, reason and branch. A renamed
				// tag on either side would 400 the report under
				// DisallowUnknownFields, so the acceptance verdict hold would
				// release at its window as unknown on every non-push exit.
				Name: "ship_acceptance_scenarios_not_pushed", Anchor: "#5307",
				Emitter:              Endpoint{File: pullRequestGo, Type: "pullRequestBody"},
				Consumer:             Endpoint{File: uploadFile, Type: "pullRequestAcceptanceScenariosNotPushedBody"},
				Mode:                 ModeSubset,
				EmitterOnlyUnchecked: true,
			},
			{
				// The verify-only merge-candidate pass's report (ADR-090 D3 /
				// #4018). A renamed merge_candidate_* tag on either side would
				// 400 the report under DisallowUnknownFields and strand the
				// re-opened implement stage in `running`.
				Name: "ship_merge_candidate", Anchor: "ADR-090/#4018",
				Emitter:              Endpoint{File: pullRequestGo, Type: "pullRequestBody"},
				Consumer:             Endpoint{File: uploadFile, Type: "pullRequestMergeCandidateBody"},
				Mode:                 ModeSubset,
				EmitterOnlyUnchecked: true,
			},
			{
				// The merge-candidate report's nested failing-name summary
				// (#4250). ModeExact: the runner marshals it and the backend
				// decodes it under DisallowUnknownFields and re-stores it with
				// the same tags, so the nested tags (which ship_merge_candidate
				// does not reach) must match including options.
				Name: "merge_candidate_failure_summary", Anchor: "#4250",
				Emitter:  Endpoint{File: uploadFile, Type: "MergeCandidateFailureSummary"},
				Consumer: Endpoint{File: pullRequestGo, Type: "mergeCandidateFailureSummary"},
				Mode:     ModeExact,
			},
			{
				// The runner's terminal-failure self-report (#3598). ModeExact:
				// the guard compares json TAGS (names + options), not Go types,
				// so the server's json.RawMessage expected_state/expected_attempt
				// (needed for its absent-vs-null three-state decode) and the
				// runner's plain strings agree field-for-field. The body bytes
				// are ALSO pinned by the shared golden
				// testdata/wire/reap_failure_self_report.json.
				Name: "reap_failure_request", Anchor: "#3598",
				Emitter:  Endpoint{File: uploadFile, Type: "reapFailureRequestBody"},
				Consumer: Endpoint{File: reapFailureGo, Type: "reapFailureRequest"},
				Mode:     ModeExact,
			},
			{
				// The runner's recorded gate-isolation selection (#2135), folded
				// into gate_evidence and decoded by the backend for the
				// gate_isolation_recorded audit row. ModeExact: both sides are
				// flat leaves. The member bytes are ALSO pinned for all three
				// classes by the shared golden
				// testdata/wire/gate_isolation_evidence.json.
				Name: "gate_isolation_evidence", Anchor: "#2135",
				Emitter:  Endpoint{File: runnerGateEvidenceGo, Type: "gateIsolationEvidence"},
				Consumer: Endpoint{File: bundleGo, Type: "GateIsolationEvidence"},
				Mode:     ModeExact,
			},
			{
				// One digested verify_run attempt in gate_evidence (#5529): the
				// non-passed run's failure-signal excerpt (`failures`) rides
				// beside the tail. The row also carries `no_verdict` (#5812),
				// the runner-declared closed-vocabulary disposition of a
				// committed-tree verify that reached no verdict. ModeExact: both
				// sides are flat leaves with identical tag sets. The marshaled
				// bytes are ALSO pinned by the shared goldens
				// testdata/wire/gate_verify_run_failures.json and
				// testdata/wire/gate_verify_run_no_verdict.json.
				Name: "verify_run_evidence", Anchor: "#5529",
				Emitter:  Endpoint{File: runnerGateEvidenceGo, Type: "verifyRunEvidence"},
				Consumer: Endpoint{File: bundleGo, Type: "VerifyRunEvidence"},
				Mode:     ModeExact,
			},
			{
				// The approved plan's runner-executed counterfactuals (E85.3 /
				// #4143), flattened onto the implement prompt response.
				// ModeExact: a flat leaf the runner decodes field-for-field;
				// the bytes are ALSO pinned by the shared golden
				// testdata/wire/counterfactual_spec.json.
				Name: "counterfactual_spec", Anchor: "#4143",
				Emitter:  Endpoint{File: promptFile, Type: "counterfactualSpec"},
				Consumer: Endpoint{File: uploadFile, Type: "CounterfactualSpec"},
				Mode:     ModeExact,
			},
			{
				// The runner's observation of one executed counterfactual
				// (E85.3 / #4143), folded into gate_evidence and decoded by the
				// backend for the counterfactual_observed audit row. ModeExact:
				// both sides are flat leaves; the bytes are ALSO pinned by the
				// shared golden testdata/wire/counterfactual_observation.json.
				Name: "counterfactual_observation_evidence", Anchor: "#4143",
				Emitter:  Endpoint{File: runnerGateEvidenceGo, Type: "counterfactualObservationEvidence"},
				Consumer: Endpoint{File: bundleGo, Type: "CounterfactualObservationEvidence"},
				Mode:     ModeExact,
			},
			{
				// The specialist-job read (E85.9 / #4300): fishhawkd emits it on
				// GET/POST /v0/specialist-jobs, the runner's specialist-job
				// subcommand decodes it. ModeSubset; the nested requester/subject
				// members and the bytes are pinned by
				// testdata/wire/specialist_job.json, which both modules decode.
				Name: "specialist_job", Anchor: "#4300",
				Emitter:  Endpoint{File: specialistJobGo, Type: "specialistJobResponse"},
				Consumer: Endpoint{File: uploadFile, Type: "SpecialistJob"},
				Mode:     ModeSubset,
				AllowedEmitterOnly: []Allowance{
					{
						JSONName: "provenance",
						Reason:   "result provenance (E85.15 / #4363 slice 1) emitted on the read; the runner's upload.SpecialistJob decodes it in #4363 slice 3",
					},
					{
						JSONName: "blocking_eligible",
						Reason:   "ADR-089 D4 blocking eligibility (E85.15 / #4363 slice 1) emitted on the read; the runner's upload.SpecialistJob decodes it in #4363 slice 3",
					},
				},
			},
			{
				// The admission body the runner POSTs (and re-POSTs as its
				// heartbeat). ModeExact: a flat leaf both ways.
				Name: "specialist_job_admission_request", Anchor: "#4300",
				Emitter:  Endpoint{File: uploadFile, Type: "SpecialistJobAdmissionRequest"},
				Consumer: Endpoint{File: specialistJobGo, Type: "specialistJobAdmissionRequest"},
				Mode:     ModeExact,
			},
			{
				// The admission answer. ModeSubset; the nested job member is the
				// specialist_job pair above.
				Name: "specialist_job_admission", Anchor: "#4300",
				Emitter:  Endpoint{File: specialistJobGo, Type: "specialistJobAdmissionResponse"},
				Consumer: Endpoint{File: uploadFile, Type: "SpecialistJobAdmission"},
				Mode:     ModeSubset,
				AllowedEmitterOnly: []Allowance{
					{
						JSONName: "attestation_key",
						Reason:   "job-scoped attestation key delivered once at an attester's admission (E85.15 / #4363 slice 1); the runner's upload.SpecialistJobAdmission decodes it in #4363 slice 3",
					},
					{
						JSONName: "attestation_expires_at",
						Reason:   "attestation key expiry delivered with the key (E85.15 / #4363 slice 1); the runner's upload.SpecialistJobAdmission decodes it in #4363 slice 3",
					},
				},
			},
			{
				// The runner's completion envelope, decoded by
				// specialistjob.ParseCompletion. ModeExact on the envelope (options
				// included); per-kind evidence rides as raw JSON and is pinned by
				// the shared golden testdata/wire/specialist_job.json.
				Name: "specialist_job_completion", Anchor: "#4300",
				Emitter:  Endpoint{File: uploadFile, Type: "SpecialistJobCompletion"},
				Consumer: Endpoint{File: specialistJobPkgGo, Type: "Completion"},
				Mode:     ModeExact,
			},
			{
				// The runner's record of an outside-only verify flake absorbed
				// at the verify-fix loop's terminal failure (#4229), folded into
				// gate_evidence and decoded by the backend for the
				// verify_flake_absorbed audit row. ModeExact: both sides are
				// flat leaves; the bytes are ALSO pinned by the shared golden
				// testdata/wire/verify_flake_absorbed_evidence.json.
				Name: "verify_flake_absorbed_evidence", Anchor: "#4229",
				Emitter:  Endpoint{File: runnerGateEvidenceGo, Type: "flakeAbsorbedEvidence"},
				Consumer: Endpoint{File: bundleGo, Type: "FlakeAbsorbedEvidence"},
				Mode:     ModeExact,
			},
			{
				// The fix-up commit-message claims cross-check (#4337), folded
				// into gate_evidence and decoded by the backend for the
				// implement-review render. ModeExact on the wrapper and the leaf;
				// the bytes are ALSO pinned by the shared golden
				// testdata/wire/fixup_commit_claims.json.
				Name: "fixup_commit_claims_evidence", Anchor: "#4337",
				Emitter:  Endpoint{File: runnerGateEvidenceGo, Type: "fixupCommitClaimsEvidence"},
				Consumer: Endpoint{File: bundleGo, Type: "FixupCommitClaimsEvidence"},
				Mode:     ModeExact,
			},
			{
				Name: "fixup_commit_claim_evidence", Anchor: "#4337",
				Emitter:  Endpoint{File: runnerGateEvidenceGo, Type: "fixupCommitClaimEvidence"},
				Consumer: Endpoint{File: bundleGo, Type: "FixupCommitClaimEvidence"},
				Mode:     ModeExact,
			},
			{
				// The runner's record of where each migrated repository demand
				// field came from (ADR-161 D6 / #5996), folded into
				// gate_evidence.demand_sources and decoded by the backend for
				// the demand_sources_recorded audit row. ModeExact: both sides
				// are flat leaves; the bytes are ALSO pinned by the shared
				// golden testdata/wire/demand_sources_evidence.json.
				Name: "demand_source_evidence", Anchor: "#5996",
				Emitter:  Endpoint{File: runnerGateEvidenceGo, Type: "demandSourceEvidence"},
				Consumer: Endpoint{File: bundleGo, Type: "DemandSourceEvidence"},
				Mode:     ModeExact,
			},
			{
				// The runner's stage-progress heartbeat (#2541), carrying the
				// optional agent/gate phase fields (#4023). ModeExact: a flat
				// leaf the backend decodes under DisallowUnknownFields, so a
				// renamed tag 400s every heartbeat and an option drift breaks
				// the omitempty additive shape. The gate-phase bytes are ALSO
				// pinned by the shared golden
				// testdata/wire/stage_progress_phase.json.
				Name: "stage_progress_report", Anchor: "#4023",
				Emitter:  Endpoint{File: uploadFile, Type: "reportStageProgressBody"},
				Consumer: Endpoint{File: stageProgressGo, Type: "stageProgressReport"},
				Mode:     ModeExact,
			},
			{
				// The trace upload's 202 body (#5535): the runner reads
				// stage_state and stage_failure_kind to decide whether to push.
				// ModeExact: a flat leaf, and the two additive fields must stay
				// omitempty on both sides so an older peer interoperates. The
				// bytes are ALSO pinned by the shared golden
				// testdata/wire/trace_upload_response.json.
				Name: "trace_upload_response", Anchor: "#5535",
				Emitter:  Endpoint{File: traceGo, Type: "traceUploadResponse"},
				Consumer: Endpoint{File: uploadFile, Type: "ShipResult"},
				Mode:     ModeExact,
			},
			{
				// The signed bundle manifest (line 1 of every trace bundle). The
				// backend decodes every field the runner writes (the package
				// rule is lockstep), so ModeExact, options included. The
				// verify_pin_head_sha bytes (#5535) are ALSO pinned by the
				// shared golden testdata/wire/bundle_manifest_verify_pin.json,
				// and the amendment_park_pending / agent_failure_category bytes
				// (#5412) by testdata/wire/amendment_park_manifest_flags.json.
				Name: "bundle_manifest", Anchor: "#5535/#5412",
				Emitter:  Endpoint{File: runnerBundleGo, Type: "ManifestData"},
				Consumer: Endpoint{File: bundleGo, Type: "Manifest"},
				Mode:     ModeExact,
			},
			{
				Name: "captain_request_list", Anchor: "#5939",
				Emitter:  Endpoint{File: captainRequestGo, Type: "captainRequestListResponse"},
				Consumer: Endpoint{File: inboxGo, Type: "ListCaptainRequestsResult"},
				Mode:     ModeExact,
			},
			{
				Name: "captain_request_response", Anchor: "#5939",
				Emitter:  Endpoint{File: captainRequestGo, Type: "captainRequestAgentResponse"},
				Consumer: Endpoint{File: inboxGo, Type: "CaptainRequestResponse"},
				Mode:     ModeExact,
			},
			{
				Name: "escalation_reference", Anchor: "#5939",
				Emitter:  Endpoint{File: captainRequestGo, Type: "escalationReference"},
				Consumer: Endpoint{File: inboxGo, Type: "EscalationReference"},
				Mode:     ModeExact,
			},
			{
				Name: "escalation_anchor", Anchor: "#5939",
				Emitter:  Endpoint{File: captainRequestGo, Type: "escalationAnchor"},
				Consumer: Endpoint{File: inboxGo, Type: "EscalationAnchor"},
				Mode:     ModeExact,
			},
			{
				Name: "captain_request_view", Anchor: "#5939",
				Emitter:  Endpoint{File: captainViewGo, Type: "AgentView"},
				Consumer: Endpoint{File: inboxGo, Type: "CaptainRequestView"},
				Mode:     ModeExact,
			},
			{
				Name: "captain_request_rendered", Anchor: "#5939",
				Emitter:  Endpoint{File: captainRenderGo, Type: "Rendered"},
				Consumer: Endpoint{File: inboxGo, Type: "CaptainRequestRendered"},
				Mode:     ModeSubset,
				AllowedEmitterOnly: []Allowance{
					{JSONName: "markdown", Reason: "the CLI prints the text envelope and never renders Markdown"},
				},
			},
			{
				Name: "captain_request_flags", Anchor: "#5939",
				Emitter:  Endpoint{File: captainChainGo, Type: "Flags"},
				Consumer: Endpoint{File: inboxGo, Type: "CaptainRequestFlags"},
				Mode:     ModeExact,
			},
		},
		CoveredFiles: []string{
			captainRequestGo,
			captainViewGo,
			captainRenderGo,
			captainChainGo,
			inboxGo,
			"backend/internal/server/reads.go",
			"backend/internal/mcpserver/client.go",
			promptFile,
			bindingsFile,
			pullRequestGo,
			reviewRecoveryGo,
			scopeCompFile,
			acceptanceGo,
			acceptanceTranscriptGo,
			reapFailureGo,
			uploadFile,
			scenarioFile,
			runnerGateEvidenceGo,
			bundleGo,
			specialistJobGo,
			specialistJobPkgGo,
			mcpTokenGo,
			stageProgressGo,
			traceGo,
			runnerBundleGo,
		},
		UnpairedExemptions: []Endpoint{
			// ShipPlanArgs carries the marker on its Reachability field, but the
			// contract is about reachability.Result's tags (already pinned by
			// upload_test.go's exact-wire-key test), not the args struct's own
			// wire shape — so it has no struct counterpart to pair with.
			{File: uploadFile, Type: "ShipPlanArgs"},
		},
	}
}
