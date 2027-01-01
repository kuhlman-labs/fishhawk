// Package spec parses and validates Fishhawk workflow specs (the YAML
// at .fishhawk/workflows.yaml in customer repos). The canonical schema
// lives at docs/spec/workflow-v0.schema.json; a copy is embedded under
// schemas/ in this package so the parser is self-contained at runtime.
// CI enforces that the two copies stay in sync.
//
// Two-stage validation:
//
//  1. Schema validation — the parsed YAML is round-tripped through JSON
//     Schema (Draft 2020-12) using the embedded workflow-v0 schema.
//     Catches structure errors: missing required fields, unknown stage
//     types, malformed identifiers, etc.
//  2. Semantic validation — graph-shape checks the schema can't express:
//     stage IDs unique within a workflow, from_stage references resolve,
//     approver role references resolve, plan-producing stages declare
//     schema: standard_v1.
//
// Both layers run inside Parse; callers usually don't need to invoke
// Validate directly. Build a *Spec programmatically in tests, then call
// Validate to exercise just the semantic layer.
package spec

import (
	"encoding/json"
	"sort"
	"time"

	"go.yaml.in/yaml/v3"
)

// Duration wraps time.Duration so YAML/JSON values like "30m" or "10m"
// round-trip cleanly via time.ParseDuration. A zero Duration means "not
// set" — callers should interpret zero as "fall through to the next
// precedence level."
type Duration struct {
	time.Duration
}

// UnmarshalJSON decodes a duration string like "30m" into a Duration.
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	if s == "" {
		return nil
	}
	dur, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	d.Duration = dur
	return nil
}

// UnmarshalYAML decodes a YAML scalar duration string into a Duration.
func (d *Duration) UnmarshalYAML(value *yaml.Node) error {
	var s string
	if err := value.Decode(&s); err != nil {
		return err
	}
	if s == "" {
		return nil
	}
	dur, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	d.Duration = dur
	return nil
}

// Policy is the per-workflow execution policy.
type Policy struct {
	MaxStageRuntime Duration `json:"max_stage_runtime,omitempty" yaml:"max_stage_runtime,omitempty"`
}

// DefaultStageTimeout is the value ResolveStageTimeout uses when neither
// the stage executor nor the workflow policy declares a timeout.
const DefaultStageTimeout = 15 * time.Minute

// ResolveStageTimeout enforces the three-level timeout precedence:
// stage executor timeout > workflow policy max_stage_runtime > def.
// A zero Duration at any level means "not set" and falls through to the next.
// This is the single source of truth for stage timeout resolution; it is
// called by the prompt handler to populate agent_timeout_seconds on the
// fetch-prompt response.
func ResolveStageTimeout(wf Workflow, st Stage, def time.Duration) time.Duration {
	if st.Executor.Timeout.Duration != 0 {
		return st.Executor.Timeout.Duration
	}
	if wf.Policy != nil && wf.Policy.MaxStageRuntime.Duration != 0 {
		return wf.Policy.MaxStageRuntime.Duration
	}
	return def
}

// Spec is a parsed and validated workflow specification document.
type Spec struct {
	Version string `json:"version" yaml:"version"`
	// Roles is the top-level role map that gate approvers resolve against. It
	// is a v0/v1-ONLY surface: workflow-v2 removed the top-level `roles` map
	// (E52.2 / #2214), so a routed major >= 2 document can never populate it —
	// the v2removed sweep rejects a raw `roles` key before the typed decode
	// runs. The field is RETAINED because the Spec struct is shared across
	// every major and v0/v1 documents still carry it.
	Roles     map[string]Role     `json:"roles,omitempty" yaml:"roles,omitempty"`
	Workflows map[string]Workflow `json:"workflows" yaml:"workflows"`
	// TestConventions are optional per-repo test-location conventions
	// that generalize the plan-gate test sweep (#1004) beyond the
	// built-in Go + colocated-TS defaults. Declared entries are
	// additive to the defaults. Empty/absent → the sweep uses the
	// built-in defaults only. Round-trips through ParseBytes'
	// DisallowUnknownFields decode, so this field MUST stay in lockstep
	// with the schema's top-level test_conventions property.
	TestConventions []TestConvention `json:"test_conventions,omitempty" yaml:"test_conventions,omitempty"`
	// ReviewConventions are the named repo-declared review conventions
	// (ADR-068 / E55.2 / #2243): a convention name -> the document a review
	// stage selects by name through ReviewersConfig.Conventions. Declared,
	// never auto-discovered. Validated by validateReviewConventionDeclarations
	// and validateReviewConventionsReferenced; selected per stage by
	// SelectReviewConventions. A v2-only surface (no v0/v1 schema declares
	// it). Round-trips through ParseBytes' DisallowUnknownFields decode, so
	// this field MUST stay in lockstep with the schema's top-level
	// review_conventions property.
	ReviewConventions map[string]ReviewConvention `json:"review_conventions,omitempty" yaml:"review_conventions,omitempty"`
	// ReviewerPersonas are the named reviewer personas (ADR-084 / E55.8 /
	// #3753): a persona name -> a model configuration plus a remit document,
	// attached to a plan or implement stage by name through
	// ReviewersConfig.Personas. Declared, never auto-discovered. Validated by
	// validateReviewerPersonaDeclarations and
	// validateReviewerPersonasReferenced; selected per stage by
	// SelectReviewerPersonas (reviewer_personas.go). A v2-only surface (no
	// v0/v1 schema declares it). Round-trips through ParseBytes'
	// DisallowUnknownFields decode, so this field MUST stay in lockstep with
	// the schema's top-level reviewer_personas property.
	ReviewerPersonas map[string]ReviewerPersona `json:"reviewer_personas,omitempty" yaml:"reviewer_personas,omitempty"`
	// VerdictTransfer is the repository's declared merge-candidate
	// verdict-transfer surface (ADR-124 / #4657, amending ADR-098): one
	// top-level block per repository, read from the run's cached ADMISSION
	// spec by basedelta.ResolveSurface. nil means undeclared, which the
	// classifier refuses as surface_undeclared. A v2-only surface: no v0/v1
	// schema declares it, so an older spec never populates it and never
	// transfers (ADR-124 Consequences). Round-trips through ParseBytes'
	// DisallowUnknownFields decode, so this field MUST stay in lockstep with
	// the schema's top-level verdict_transfer property ($defs/verdict_transfer).
	VerdictTransfer *VerdictTransfer `json:"verdict_transfer,omitempty" yaml:"verdict_transfer,omitempty"`
	// MergeMethod is the repository's declared forge merge method
	// (ADR-110 portability; E93.2 / #4658): one of MergeMethodSquash,
	// MergeMethodMerge or MergeMethodRebase, or empty when undeclared. One
	// top-level value per repository, read from the run's cached ADMISSION
	// spec through ResolveMergeMethod, which maps empty to the squash
	// default. A v2-only surface: no v0/v1 schema declares it, so an older
	// spec never populates it and always merges squash. Round-trips through
	// ParseBytes' DisallowUnknownFields decode, so this field MUST stay in
	// lockstep with the schema's top-level merge_method property.
	MergeMethod string `json:"merge_method,omitempty" yaml:"merge_method,omitempty"`
	// ForgeChecks is repository policy only. Nil distinguishes absence from {}.
	ForgeChecks *ForgeChecks `json:"forge_checks,omitempty" yaml:"forge_checks,omitempty"`
	// MergeQueue declares the speculative merge-train depth (ADR-150 D1,
	// E115.1 / #5644); absent means 1. The effective depth is resolved by
	// the merge queue (ADR-150 D1, #5645). A v2-only surface: no v0/v1
	// schema declares it. Round-trips through ParseBytes'
	// DisallowUnknownFields decode, so this field MUST stay in lockstep with
	// the schema's top-level merge_queue property ($defs/merge_queue).
	MergeQueue *MergeQueue `json:"merge_queue,omitempty" yaml:"merge_queue,omitempty"`
}

// ForgeChecks declares repository-wide forge check policy (ADR-157).
type ForgeChecks struct {
	Mode               string                   `json:"mode,omitempty" yaml:"mode,omitempty"`
	Checks             []ForgeCheck             `json:"checks,omitempty" yaml:"checks,omitempty"`
	OutsideVerify      []string                 `json:"outside_verify,omitempty" yaml:"outside_verify,omitempty"`
	TestedTree         string                   `json:"tested_tree,omitempty" yaml:"tested_tree,omitempty"`
	DisqualifyingPaths []string                 `json:"disqualifying_paths,omitempty" yaml:"disqualifying_paths,omitempty"`
	Wait               Duration                 `json:"wait,omitempty" yaml:"wait,omitempty"`
	Attestations       *ForgeChecksAttestations `json:"attestations,omitempty" yaml:"attestations,omitempty"`
	PatchCoverageCheck *string                  `json:"patch_coverage_check,omitempty" yaml:"patch_coverage_check,omitempty"`
	PathFilteredJobs   []ForgePathFilteredJob   `json:"path_filtered_jobs,omitempty" yaml:"path_filtered_jobs,omitempty"`
}

// ForgeCheck identifies a leaf job that performs verify work.
type ForgeCheck struct {
	Name     string `json:"name,omitempty" yaml:"name,omitempty"`
	App      string `json:"app,omitempty" yaml:"app,omitempty"`
	Workflow string `json:"workflow,omitempty" yaml:"workflow,omitempty"`
}

// ForgePathFilteredJob keeps a conditional job with its own verify paths.
type ForgePathFilteredJob struct {
	Name  string   `json:"name,omitempty" yaml:"name,omitempty"`
	Paths []string `json:"paths,omitempty" yaml:"paths,omitempty"`
}

// ForgeChecksAttestations records the operator’s assurances.
type ForgeChecksAttestations struct {
	Coverage         bool `json:"coverage,omitempty" yaml:"coverage,omitempty"`
	CheckCredentials bool `json:"check_credentials,omitempty" yaml:"check_credentials,omitempty"`
	TestedTree       bool `json:"tested_tree,omitempty" yaml:"tested_tree,omitempty"`
	PatchCoverage    bool `json:"patch_coverage,omitempty" yaml:"patch_coverage,omitempty"`
}

// MergeQueue is the workflow-v2 `merge_queue` block.
type MergeQueue struct {
	// Depth is the declared train depth. 0 means undeclared: the schema's
	// minimum of 1 makes 0 unreachable from a parsed document that names it.
	Depth int `json:"depth,omitempty" yaml:"depth,omitempty"`
}

// DefaultMergeQueueDepth is the depth an undeclared repository declares.
const DefaultMergeQueueDepth = 1

// DeclaredMergeQueueDepth returns the DECLARED train depth:
// DefaultMergeQueueDepth for a nil Spec, a nil MergeQueue or a zero Depth,
// otherwise the declared Depth. It is never the effective depth, which the
// merge queue resolves (ADR-150 D1, #5645), and it does not clamp or
// re-check a programmatically built Spec.
func (s *Spec) DeclaredMergeQueueDepth() int {
	if s == nil || s.MergeQueue == nil || s.MergeQueue.Depth == 0 {
		return DefaultMergeQueueDepth
	}
	return s.MergeQueue.Depth
}

// The closed set of workflow-v2 `merge_method` values (the schema's enum).
// MergeMethodSquash is also the product default an undeclared repository
// resolves to.
const (
	MergeMethodSquash = "squash"
	MergeMethodMerge  = "merge"
	MergeMethodRebase = "rebase"
)

// MergeMethodDecision is a run's resolved merge method. Method is always one
// of the MergeMethod* constants; Declared reports whether the admission spec
// named it (true) or the squash default applied (false), so a refusal can
// cite which.
type MergeMethodDecision struct {
	Method   string
	Declared bool
}

// ResolveMergeMethod resolves the merge method from a run's cached admission
// spec bytes (run.WorkflowSpec), the one resolver every merge path shares:
//
//   - nil or zero-length bytes (no cached spec: a CLI or pre-cache run)
//     resolve to {squash, false}, today's behaviour;
//   - bytes ParseBytes refuses return that error, and the caller FAILS
//     CLOSED rather than silently merging squash — the spec it would read
//     the declaration from is undeterminable;
//   - a spec that declares no merge_method, including every v0/v1 document,
//     resolves to {squash, false};
//   - otherwise the declared value, with Declared true.
//
// The schema's enum has already constrained a declared value to the closed
// set by the time ParseBytes returns.
func ResolveMergeMethod(specBytes []byte) (MergeMethodDecision, error) {
	if len(specBytes) == 0 {
		return MergeMethodDecision{Method: MergeMethodSquash}, nil
	}
	s, err := ParseBytes(specBytes)
	if err != nil {
		return MergeMethodDecision{}, err
	}
	if s.MergeMethod == "" {
		return MergeMethodDecision{Method: MergeMethodSquash}, nil
	}
	return MergeMethodDecision{Method: s.MergeMethod, Declared: true}, nil
}

// VerdictTransfer is the workflow-v2 `verdict_transfer` block (ADR-124 D1):
// the verdict-wide (G) patterns, the shared-artifact directory prefixes, the
// doc-check inputs, the declared-inert and opaque patterns, and the name of
// the completeness check. The schema enforces only the member types and the
// closed member set; semantic validation (an empty G, a malformed pattern, a
// non-canonical directory) is deliberately left to the classifier, which
// refuses transfer for each (ADR-124 D2), so a bad declaration never fails a
// repository's unrelated runs at admission. Validate checks nothing here.
//
// CompletenessCheck is a DECLARATIVE reference to the conformance test or
// harness that proves the declaration complete (ADR-124 D4). fishhawkd NEVER
// executes, evaluates or interpolates it: it is plain text whose presence
// alone lets enforce mode act; without it the repository stays in shadow.
type VerdictTransfer struct {
	GlobalSurface      []string `json:"global_surface,omitempty" yaml:"global_surface,omitempty"`
	SharedArtifactDirs []string `json:"shared_artifact_dirs,omitempty" yaml:"shared_artifact_dirs,omitempty"`
	DocCheckInputs     []string `json:"doc_check_inputs,omitempty" yaml:"doc_check_inputs,omitempty"`
	InertPaths         []string `json:"inert_paths,omitempty" yaml:"inert_paths,omitempty"`
	OpaquePaths        []string `json:"opaque_paths,omitempty" yaml:"opaque_paths,omitempty"`
	CompletenessCheck  string   `json:"completeness_check,omitempty" yaml:"completeness_check,omitempty"`
}

// TestConvention is one test-location convention (#1004): production
// files whose repo-relative path matches Match are expected to have a
// test at one of Candidates. Candidates are path templates with the
// variables {dir}, {name}, {ext}, {relpath}; see the workflow-v0 schema
// $defs/test_convention for their meaning. Consumed by the plan-gate
// test sweep (backend/internal/server/test_sweep.go).
type TestConvention struct {
	Match      string   `json:"match" yaml:"match"`
	Candidates []string `json:"candidates" yaml:"candidates"`
}

// Role names a group of GitHub user/team references that gates can
// resolve to. Member values follow GitHub conventions: "@user" or
// "@org/team".
type Role struct {
	Members []string `json:"members" yaml:"members"`
}

// Workflow is one named pipeline (e.g. "feature_change") with an
// ordered list of stages.
type Workflow struct {
	Description string           `json:"description,omitempty" yaml:"description,omitempty"`
	Stages      []Stage          `json:"stages" yaml:"stages"`
	OnCIFailure *OnCIFailure     `json:"on_ci_failure,omitempty" yaml:"on_ci_failure,omitempty"`
	Policy      *Policy          `json:"policy,omitempty" yaml:"policy,omitempty"`
	Budgets     []PeriodicBudget `json:"budgets,omitempty" yaml:"budgets,omitempty"`
	// Drive opts the workflow's runs into auto-advancement of
	// mechanical transitions (#1023 / #996 theme 1). Default false.
	// The workflow-level value is the per-run default; POST /v0/runs
	// accepts a per-run override that wins, and the resolved flag is
	// snapshotted onto the run row at create time.
	//
	// SPEC SURFACE vs FIELD NAME (E52.6 / #2218): v0 and v1 spell this
	// `drive`; workflow-v2 spells it `auto_advance`. The rename is a spec
	// surface rename ONLY — the parser rewrites `auto_advance` to the
	// `drive` key before the typed decode, so this field, the runs.drive
	// column, the POST /v0/runs override and every auto-advance /
	// next_action read site are untouched and see the identical value
	// whichever spelling the document used.
	Drive bool `json:"drive,omitempty" yaml:"drive,omitempty"`
	// OperatorAgent is the workflow-level delegation default for the
	// operator agent (ADR-040 / #1026). Nil means nothing is delegated
	// — fail-closed, every judgment pages the human. A gate-level
	// block overrides it wholesale; see EffectiveOperatorAgent.
	//
	// SPEC SURFACE vs FIELD (ADR-066 / E52.10 / #2222): v0 and v1 declare
	// this block directly. workflow-v2 REMOVED it — on a v2 document this
	// field is DERIVED, never author-declared: the parser resolves the
	// `autonomy` / `actions` grammar below and projects the result here
	// (see v2autonomy.go's DerivedOperatorAgent), so every enforcement
	// site keeps reading this one field on every major.
	OperatorAgent *OperatorAgent `json:"operator_agent,omitempty" yaml:"operator_agent,omitempty"`
	// Autonomy is workflow-v2's tier shorthand (ADR-066 / E52.10 / #2222):
	// low | medium | high, expanding to a full action matrix. v2-only —
	// v0/v1 documents never populate it. Empty means the workflow declared
	// no tier.
	Autonomy AutonomyTier `json:"autonomy,omitempty" yaml:"autonomy,omitempty"`
	// Actions is workflow-v2's per-action-class matrix (ADR-066 / E52.10 /
	// #2222). v2-only. Nil means the workflow declared no matrix; declaring
	// EITHER this or Autonomy declares the block, which a gate then
	// overrides WHOLESALE. Round-trips through ParseBytes'
	// DisallowUnknownFields decode via ActionMatrix's custom unmarshaller,
	// which is what lets the class-name set stay open.
	Actions *ActionMatrix `json:"actions,omitempty" yaml:"actions,omitempty"`
	// Decomposition holds the per-workflow decomposition controls
	// (E24.6 / #1146). Nil means the block was absent — no per-workflow
	// override, so EffectiveMaxParallel falls through to the global
	// default. Round-trips through ParseBytes' DisallowUnknownFields
	// decode, so this field MUST stay in lockstep with the schema's
	// workflow.decomposition property.
	Decomposition *Decomposition `json:"decomposition,omitempty" yaml:"decomposition,omitempty"`
	// AppliesTo is the workflow's routing declaration (E53.3 / #2226):
	// the changes this workflow may be used for, expressed as the shared
	// Predicate (E53.1 / #2224) rather than a second matcher. Nil means
	// the workflow declared no `applies_to` and therefore accepts any
	// change — the back-compat reading every pre-#2226 document gets.
	//
	// The field is REQUIRED for the schema-permitted property to survive
	// ParseBytes: the typed decode runs with DisallowUnknownFields, so a
	// key the schema accepts but the struct omits fails the decode.
	//
	// This package owns the field, its validation (see validateWorkflow)
	// and its round-trip; the two fail-closed enforcement points that
	// CONSUME it — the `labels`/`trigger` admission check at POST /v0/runs
	// and the `paths` check at the plan gate — live in
	// backend/internal/server (applies_to.go, applies_to_plan_gate.go) and
	// are live as of #2226.
	AppliesTo *Predicate `json:"applies_to,omitempty" yaml:"applies_to,omitempty"`
	// Escalations are the workflow's per-path escalation rules (E53.4 /
	// #2227): each entry RAISES the requirements applying to a change its
	// `match` predicate matches. Nil means the workflow declares no
	// escalation and behaves byte-identically to a pre-#2227 document —
	// nothing is raised, and the enforcement seams short-circuit before
	// any extra read.
	//
	// The field is REQUIRED for the schema-permitted property to survive
	// ParseBytes, for the same reason AppliesTo's comment records: the
	// typed decode runs with DisallowUnknownFields, so a key the schema
	// accepts but the struct omits fails the decode.
	//
	// This package owns the grammar, its only-ever-raise validation and
	// the pure autonomy clamp (see escalation.go); the two enforcement
	// seams that consume them — the approval gate and delegation
	// resolution — live in backend/internal/server and
	// backend/internal/delegation.
	Escalations []Escalation `json:"escalations,omitempty" yaml:"escalations,omitempty"`
	// Schedule is the workflow's declared cadence (E79.1 / #3725). Nil means
	// the scheduler never starts this workflow. It is declared BESIDE
	// AppliesTo rather than inside it — AppliesTo is the shared Predicate
	// and a cadence is not a match criterion — and validateSchedule holds
	// the two together (a schedule requires applies_to.trigger to list
	// `scheduled`). Like AppliesTo, the field is REQUIRED for the
	// schema-permitted property to survive ParseBytes'
	// DisallowUnknownFields decode, and it is not inherited through
	// `extends`. The grammar, evaluator (Next/Prev) and validation live in
	// schedule.go; the scheduler that consumes it is
	// backend/internal/scheduler.
	Schedule *Schedule `json:"schedule,omitempty" yaml:"schedule,omitempty"`
	// GateContainer is the workflow-level gate container declaration
	// (E51.3 / #2136): the image every gate command of every stage runs
	// in unless a stage declares its own. Nil means undeclared. v2-only
	// (v0/v1 schemas reject the key). REQUIRED for the schema-permitted
	// key to survive ParseBytes' DisallowUnknownFields decode. Not
	// inherited through `extends` and not a `defaults` key. Read it
	// through EffectiveGateContainer, never directly.
	GateContainer *GateContainer `json:"gate_container,omitempty" yaml:"gate_container,omitempty"`
}

// GateContainer is a declared gate container (E51.3 / #2136): exactly one
// source — a registry Image, OR an in-repo build from Dockerfile + Context
// (both repository-relative). The schema's oneOf enforces the
// exactly-one-source rule and the path shape; this package does not
// re-check them. The runner owns the image policy, pull and build.
type GateContainer struct {
	Image      string `json:"image,omitempty" yaml:"image,omitempty"`
	Dockerfile string `json:"dockerfile,omitempty" yaml:"dockerfile,omitempty"`
	Context    string `json:"context,omitempty" yaml:"context,omitempty"`
}

// Gate container declaration sources, as EffectiveGateContainer reports
// them and the prompt wire carries them.
const (
	GateContainerSourceStage    = "stage"
	GateContainerSourceWorkflow = "workflow"
)

// EffectiveGateContainer resolves the gate container a stage's gates run
// in (E51.3 / #2136): the stage's own block with source "stage", else the
// workflow's block with source "workflow", else (nil, ""). The caller
// resolves `st` by stage IDENTITY — two stages of one type may declare
// different blocks. The runner's FISHHAWK_GATE_IMAGE and the
// clone-sandbox / clone fallback sit below both and are not this
// package's concern.
func EffectiveGateContainer(wf Workflow, st Stage) (*GateContainer, string) {
	if st.GateContainer != nil {
		return st.GateContainer, GateContainerSourceStage
	}
	if wf.GateContainer != nil {
		return wf.GateContainer, GateContainerSourceWorkflow
	}
	return nil, ""
}

// Decomposition is the per-workflow decomposition control block (E24.6 /
// #1146). MaxParallel bounds how many decomposed child runs may dispatch
// concurrently for a run of the workflow; 0 (and an absent block) means
// unlimited. It is a per-workflow override of the global
// FISHHAWKD_MAX_PARALLEL_CHILDREN — see Workflow.EffectiveMaxParallel.
type Decomposition struct {
	MaxParallel int `json:"max_parallel,omitempty" yaml:"max_parallel,omitempty"`
}

// EffectiveMaxParallel resolves the concurrency cap for the workflow's
// decomposed children (E24.6 / #1146). Precedence: the per-workflow
// decomposition.max_parallel knob wins when set to a positive value;
// otherwise the supplied globalDefault (wired from
// FISHHAWKD_MAX_PARALLEL_CHILDREN) applies. The result is interpreted as
// 0 = unlimited — consistent with budget.ParallelDecision's cap semantics
// — so a zero knob and a zero global both resolve to unlimited. This
// resolves and surfaces the cap; concurrency enforcement that consumes it
// lands in E24.3 (#1143).
func (w *Workflow) EffectiveMaxParallel(globalDefault int) int {
	if w != nil && w.Decomposition != nil && w.Decomposition.MaxParallel > 0 {
		return w.Decomposition.MaxParallel
	}
	return globalDefault
}

// DelegationCondition names a backend-evaluable predicate under which
// the operator agent may take a delegated action (ADR-040 / #1026).
// v0 ships exactly one condition per knob; the schema's per-knob
// enums enforce the closed set, so an unknown condition never reaches
// this type.
type DelegationCondition string

// v0 delegation conditions, one per operator_agent knob.
const (
	// ConditionCleanDualApproval (may_approve): every configured
	// reviewer for the gated stage returned an approve verdict and
	// zero concerns are open.
	ConditionCleanDualApproval DelegationCondition = "clean_dual_approval"
	// ConditionConvergentConcerns (may_route_fixup): all reviewer
	// verdicts are in, at least one concern is open, no reviewer
	// rejected.
	ConditionConvergentConcerns DelegationCondition = "convergent_concerns"
	// ConditionSoloLow (may_waive): exactly one open concern and its
	// severity is low.
	ConditionSoloLow DelegationCondition = "solo_low"
	// ConditionInfraFlake (may_retry): the latest stage failure is
	// classified as an infrastructure flake.
	ConditionInfraFlake DelegationCondition = "infra_flake"
	// ConditionGatesResolvedCIGreen (may_merge): no pending gate
	// approvals, zero open concerns, PR open, required checks green.
	ConditionGatesResolvedCIGreen DelegationCondition = "gates_resolved_ci_green"
	// ConditionObjectiveReversible is the BACKLOG-GROOMING condition
	// (ADR-065 / E54.4 / #2236), legal for the `hygiene` action class
	// only: every mutation the grooming report proposes is an objective,
	// reversible hygiene defect fix (a missing label, an absent parent
	// link, a stale status) and none of them is destructive.
	//
	// HONESTLY: it ships with NO EVALUATOR. The grooming apply-stage
	// consumer that would answer the predicate is out of this slice, and
	// no enforcement site queries it today. That is fail-CLOSED, not a
	// gap: DerivedOperatorAgent maps only the five run-driving classes
	// onto may_* knobs, so a `hygiene: {mode: auto}` class derives an
	// EMPTY OperatorAgent knob block and therefore delegates NOTHING at
	// any enforcement site. The posture is the one the non-diff trigger
	// forms originally shipped with — declarable grammar accepted before
	// any producer emitted it, rather than rejected. Both have producers
	// now: run.TriggerOnDemand (E54.22 / #2826) and run.TriggerScheduled,
	// minted only by fishhawkd's in-process scheduler for a workflow
	// declaring a `schedule` (E79.1 / #3725) — so this condition alone
	// carries the precedent.
	ConditionObjectiveReversible DelegationCondition = "objective_reversible"
)

// must_page_human events — the closed set of events that always page
// the human regardless of the may_* knobs. The reviewer-reject taxonomy
// carries the explicit advisory/gating classes (#1378, workflow-v0.7);
// workflow-v0 and workflow-v1 additionally accept the legacy bare token,
// which workflow-v2 removed (E52.3 / #2215).
const (
	// PageEventReviewerReject is the legacy bare reviewer-reject token,
	// accepted by workflow-v0 and workflow-v1 ONLY — workflow-v2 removed
	// it from the must_page_human enum (E52.3 / #2215), where
	// PageEventGatingReviewerReject expresses the same intent. The
	// constant is RETAINED because v0/v1 documents still parse into this
	// type: on those majors a bare reviewer_reject still resolves to the
	// gating sense (PageEventGatingReviewerReject) and pages the human
	// exactly as before #1378.
	PageEventReviewerReject = "reviewer_reject"
	// PageEventAdvisoryReviewerReject (#1378, workflow-v0.7): an agent
	// reject under advisory review authority (agent + human reviewers).
	// The human approver is the gate, so the reject is arbitrable /
	// auto-routed — it does not page on its own.
	PageEventAdvisoryReviewerReject = "advisory_reviewer_reject"
	// PageEventGatingReviewerReject (#1378, workflow-v0.7): an agent
	// reject under gating review authority (agent-only review). The
	// reject blocks and pages the human; this is the class the legacy
	// bare reviewer_reject resolves to.
	PageEventGatingReviewerReject   = "gating_reviewer_reject"
	PageEventPlanRejection          = "plan_rejection"
	PageEventScopeAmendment         = "scope_amendment"
	PageEventBudgetOverride         = "budget_override"
	PageEventPolicyOverride         = "policy_override"
	PageEventExceptionRequest       = "exception_request"
	PageEventRequirementArbitration = "requirement_arbitration"
	// PageEventClarificationRequest (#1057): the planner parked the plan
	// stage at awaiting_input with a clarification_request because the
	// issue was not yet plannable. The operator must answer the parked
	// questions before planning resumes — a judgment a delegation never
	// absorbs.
	PageEventClarificationRequest = "clarification_request"
)

// OperatorAgent holds the delegation knobs for the operator agent
// (ADR-040 / #1026). Each may_* knob names the single condition under
// which the corresponding action is delegated; an empty knob means
// that action is not delegated. MustPageHuman lists events that always
// page the human regardless of the knobs. Declared at workflow level
// (default) or on an approval gate (override; wins wholesale — knobs
// are never merged across levels).
type OperatorAgent struct {
	MayApprove    DelegationCondition `json:"may_approve,omitempty" yaml:"may_approve,omitempty"`
	MayRouteFixup DelegationCondition `json:"may_route_fixup,omitempty" yaml:"may_route_fixup,omitempty"`
	MayWaive      DelegationCondition `json:"may_waive,omitempty" yaml:"may_waive,omitempty"`
	MayRetry      DelegationCondition `json:"may_retry,omitempty" yaml:"may_retry,omitempty"`
	MayMerge      DelegationCondition `json:"may_merge,omitempty" yaml:"may_merge,omitempty"`
	// RouteFixupMinSeverity is the minimum open-concern severity (low |
	// medium | high) that satisfies may_route_fixup's convergent_concerns
	// condition when EVERY implement-review verdict is approve-class
	// (approve / approve_with_concerns) — the severity-aware tune (#1964).
	// When at least one verdict is a reject the threshold is BYPASSED:
	// advisory arbitration and the gating-reject page are unchanged. Absent
	// defaults to medium; "low" restores the legacy route-on-any-concern
	// behavior. No Go-side validation — the JSON schema enum enforces the
	// closed set for spec-declared blocks, and the delegation evaluator
	// treats an out-of-enum value (reachable only via campaign-override
	// bytes, which bypass JSON-schema validation) defensively as medium.
	// Inherited under the SAME wholesale-override semantics as the may_*
	// knobs (campaign > gate > workflow, never merged across levels).
	RouteFixupMinSeverity string   `json:"route_fixup_min_severity,omitempty" yaml:"route_fixup_min_severity,omitempty"`
	MustPageHuman         []string `json:"must_page_human,omitempty" yaml:"must_page_human,omitempty"`
	// ModelPolicy is the scenario-A operator-agent model-selection
	// contract (#1421). It is part of the operator_agent block and so is
	// inherited under the SAME wholesale-override semantics as the may_*
	// knobs — a gate-level operator_agent block replaces the
	// workflow-level one entirely; model_policy is never merged across
	// levels. Declarative only: surfaced on the run-status delegation
	// block for the operator agent to read and apply via #1416's per-stage
	// override channels, bounded by the deployment per-adapter allow-list.
	// No backend resolution/enforcement code reads it.
	ModelPolicy *ModelPolicy `json:"model_policy,omitempty" yaml:"model_policy,omitempty"`
}

// ModelPolicyStrategy selects how the operator agent decides each
// stage's model under the operator_agent.model_policy contract (#1421,
// scenario A). The values are a closed set mirrored by the schema enum.
type ModelPolicyStrategy string

const (
	// ModelPolicyFollowPlanRecommendation has the operator agent follow the
	// plan artifact's per-stage model recommendation.
	ModelPolicyFollowPlanRecommendation ModelPolicyStrategy = "follow_plan_recommendation"
	// ModelPolicyExplicitDefaults has the operator agent apply the
	// model_policy.defaults map, falling back to the deployment default for
	// any unset stage.
	ModelPolicyExplicitDefaults ModelPolicyStrategy = "explicit_defaults"
)

// ModelPolicyDefaults names the per-stage model the operator agent
// applies under the explicit_defaults strategy. Each field is optional;
// an unset stage falls back to the deployment default.
type ModelPolicyDefaults struct {
	Plan      string `json:"plan,omitempty" yaml:"plan,omitempty"`
	Implement string `json:"implement,omitempty" yaml:"implement,omitempty"`
	Review    string `json:"review,omitempty" yaml:"review,omitempty"`
}

// ModelPolicy is the scenario-A operator-agent model-selection contract
// (#1421): an operator agent pinned to a frontier model decides each
// stage's model from this spec-declared, per-repo-configurable policy
// rather than from ad-hoc per-gate overrides. It is declarative only —
// this issue adds NO backend resolution/enforcement code; the existing
// resolveImplementModel/resolvePlanModel/resolveReviewModel ladders are
// untouched. The operator agent reads the resolved policy from the
// run-status delegation block and applies it through #1416's existing
// per-stage override channels, bounded by — never widening — the
// deployment per-adapter allow-list. All sub-fields are optional; an
// absent ModelPolicy leaves behavior byte-identical to today.
type ModelPolicy struct {
	Strategy ModelPolicyStrategy  `json:"strategy,omitempty" yaml:"strategy,omitempty"`
	Defaults *ModelPolicyDefaults `json:"defaults,omitempty" yaml:"defaults,omitempty"`
	Allowed  []string             `json:"allowed,omitempty" yaml:"allowed,omitempty"`
}

// EffectiveOperatorAgent resolves the operator_agent block that
// governs a gate: the gate-level block when present (it wins wholesale
// — knobs from the two levels are never merged), else the
// workflow-level block, else nil. Nil means fail-closed: nothing is
// delegated and every judgment pages the human. g may be nil for
// callers evaluating outside any gate context (workflow-level only).
func (w *Workflow) EffectiveOperatorAgent(g *Gate) *OperatorAgent {
	if g != nil && g.OperatorAgent != nil {
		return g.OperatorAgent
	}
	if w != nil {
		return w.OperatorAgent
	}
	return nil
}

// ResolveOperatorAgent resolves the effective operator_agent block
// across the full three-level ladder, OUTERMOST first: a campaign-level
// override (E25.12 / #1451) wins over the gate-level block, which wins
// over the workflow-level block — campaign > gate > workflow. The win is
// WHOLESALE at every level: a higher level's block replaces the lower
// one entirely; knobs are never merged across levels (matching
// EffectiveOperatorAgent's gate-vs-workflow semantics, now extended with
// the campaign rung). campaignOverride is nil when the run has no
// campaign context or the campaign declares no override; in that case
// resolution falls through to EffectiveOperatorAgent(g) unchanged, so a
// run with no campaign override resolves byte-identically to today.
// Returns nil when no level declares a block — fail-closed: nothing is
// delegated and every judgment pages the human.
func ResolveOperatorAgent(campaignOverride *OperatorAgent, w *Workflow, g *Gate) *OperatorAgent {
	if campaignOverride != nil {
		return campaignOverride
	}
	return w.EffectiveOperatorAgent(g)
}

// PeriodicBudget is a workflow-level recurring cost ceiling (ADR-030).
// It caps total USD spend across all runs of the workflow within a
// calendar period (weekly or monthly), resetting at the period
// boundary. Distinct from the per-stage Budget (token/runtime caps on
// a single stage execution): a PeriodicBudget governs aggregate spend
// across runs, not a single stage's resource use.
//
// Enforcement reuses the BudgetEnforcement modes:
//
//   - advisory — a budget_alert audit entry + issue comment fires when
//     period spend crosses WarnAt and again at 100%; runs never block.
//   - blocking — a NEW run is refused at admission once the calendar
//     period's spend exhausts LimitUSD; in-flight runs are untouched
//     and an operator can override.
//
// WarnAt is an optional fraction in [0,1] (e.g. 0.8 for 80%) at which
// the advisory warning fires ahead of the 100% crossing. A nil WarnAt
// means only the 100% threshold is surfaced.
type PeriodicBudget struct {
	Period      string            `json:"period" yaml:"period"`
	LimitUSD    float64           `json:"limit_usd" yaml:"limit_usd"`
	Enforcement BudgetEnforcement `json:"enforcement,omitempty" yaml:"enforcement,omitempty"`
	WarnAt      *float64          `json:"warn_at,omitempty" yaml:"warn_at,omitempty"`
}

// Budget period values for PeriodicBudget.Period.
const (
	BudgetPeriodWeekly  = "weekly"
	BudgetPeriodMonthly = "monthly"
)

// OnCIFailure is the per-workflow auto-retry policy (#276 / #277).
// When set, the dispatcher fires a fresh implement workflow_dispatch
// on a required-check failure (#251 / branch protection snapshot)
// up to MaxRetries times, chaining each retry via `parent_run_id`.
//
// Nil-vs-zero distinction matters: a nil pointer means the workflow
// doesn't declare a policy at all (use the documented default of 1
// retry — `DefaultMaxRetries`). An explicit `max_retries: 0` is the
// opt-out signal — useful for low-autonomy workflows that prefer a
// human re-trigger. The consumer (dispatcher) reads MaxRetries
// directly when the pointer is non-nil; resolves to
// DefaultMaxRetries otherwise.
type OnCIFailure struct {
	MaxRetries int `json:"max_retries,omitempty" yaml:"max_retries,omitempty"`
}

// DefaultMaxRetries is the value the dispatcher uses when a
// workflow doesn't declare an `on_ci_failure` block. Centralized
// here so the consumer side has a single source of truth.
const DefaultMaxRetries = 1

// ReviewersConfig holds the plan-review reviewer counts for a plan stage
// (ADR-027). Authority is resolved by planreview.ResolveAuthority. When the
// Authority field is EMPTY, the count-derived DEFAULT applies:
//
//   - agent>0 && human==0 → gating (agent rejections block stage advancement)
//   - agent>0 && human>0  → advisory (agent verdicts surfaced; cannot block)
//   - agent==0            → gateless
//
// A non-empty Authority (E53.2 / #2225) WINS over that default — see the
// Authority field doc.
//
// A nil pointer on Stage.Reviewers means the field was absent in the spec and
// NO reviewers are configured: callers interpret that nil DIRECTLY, AgentCount
// is 0, and planreview.ResolveAuthority resolves gateless. There is no
// {Human:1} default — no consumer in the backend, runner or CLI materializes
// one, and none should. Materializing it would be inert anyway:
// ResolveAuthorityWithSource short-circuits on AgentCount()==0 BEFORE reading
// Human, so Human participates only in the gating-vs-advisory tiebreak that is
// unreachable with zero agent reviewers. A human approval requirement is
// declared by a stage gate of type approval (read by webhook.hasApprovalGate),
// NOT by reviewers.human — so an absent block never confers a human approval
// gate that a {Human:1} default would appear to promise (E52.12 / #2322).
//
// Agents (#955) declares heterogeneous reviewers — one entry per
// invocation, each naming its provider (and optionally model). When the
// list is present and non-empty it supersedes the bare Agent count;
// AgentCount is the single source of truth for the effective count and
// must be used wherever authority or invocation counts are derived.
type ReviewersConfig struct {
	// Agent is the bare agent-reviewer count accepted by workflow-v0 and
	// workflow-v1 ONLY — workflow-v2 removed the `agent` property from its
	// reviewers block (E52.3 / #2215), where Agents is the sole agent-reviewer
	// declaration. The field is RETAINED because v0/v1 documents still parse
	// into this shared type; a v2-parsed spec never populates it.
	Agent  int             `json:"agent,omitempty" yaml:"agent,omitempty"`
	Agents []AgentReviewer `json:"agents,omitempty" yaml:"agents,omitempty"`
	Human  int             `json:"human,omitempty" yaml:"human,omitempty"`
	// Authority is the OPTIONAL explicit review-authority declaration
	// (E53.2 / #2225): "advisory" or "gating". When empty (the common
	// case, and every pre-#2225 spec), authority falls back to the
	// count-derived ADR-027 DEFAULT (see the type doc). When non-empty it
	// WINS over the counts, so "gating" alongside Human>0 gates and
	// "advisory" alongside Human==0 stays advisory. "gateless" is NOT
	// declarable — it is the zero-agent outcome, not a policy; a
	// declaration with no agent reviewers is rejected at semantic
	// validation (Validate) in both the backend and the CLI. Resolution
	// stays behind planreview.ResolveAuthority / ResolveAuthorityWithSource
	// — no reader re-derives it. The field lives on this shared cross-major
	// struct, but only a v2-parsed document can populate it: v0/v1 schemas
	// are additionalProperties:false with no `authority` property. The
	// schema's reviewers_config is additionalProperties:false, so this
	// field MUST stay in lockstep with the schema's authority property (the
	// same lockstep note ReviewTimeout carries).
	Authority string `json:"authority,omitempty" yaml:"authority,omitempty"`
	// ReviewTimeout is the optional per-stage review-budget floor (#1494). A
	// non-empty value OVERRIDES the FISHHAWKD_PLAN_REVIEW_TIMEOUT deployment
	// default — it sets the Floor rung of the size-aware review-wait budget
	// for this stage's agent reviews; the deployment-level PerKB and Cap are
	// unchanged. Parsed by time.ParseDuration via ResolveReviewTimeout; an
	// empty or unparseable value falls back to the deployment default. The
	// schema's reviewers_config is additionalProperties:false, so this field
	// MUST stay in lockstep with the schema's review_timeout property.
	ReviewTimeout string `json:"review_timeout,omitempty" yaml:"review_timeout,omitempty"`
	// Conventions selects, by name, the top-level review_conventions entries
	// this stage's agent reviewers are handed (ADR-068 / E55.2 / #2243), in
	// list order. Semantic validation refuses an undeclared name, a selection
	// on a stage type other than plan/implement, and a selection on a stage
	// with no agent reviewers (validateStageReviewConventions). Because a
	// defaults.reviewers block is taken WHOLE, a file-level reviewers default
	// carrying Conventions lands on every inheriting stage and is checked
	// there. Grammar only: SelectReviewConventions is the consumer contract
	// #2244 / #2797 call. The schema's reviewers_config is
	// additionalProperties:false, so this field MUST stay in lockstep with
	// the schema's conventions property.
	Conventions []string `json:"conventions,omitempty" yaml:"conventions,omitempty"`
	// Personas attaches, by name, the top-level reviewer_personas entries
	// that review this stage IN ADDITION to Agents (ADR-084 / E55.8 /
	// #3753), in list order: each is a separate reviewer invocation with its
	// own model configuration and its own prompt, and the standard
	// reviewers' prompt is unchanged. Semantic validation refuses an
	// undeclared name, an attachment on a stage type other than
	// plan/implement, and an attachment on a stage with no agent reviewers
	// (validateStageReviewerPersonas). Like Conventions it travels with a
	// defaults.reviewers block taken WHOLE. The schema's reviewers_config is
	// additionalProperties:false, so this field MUST stay in lockstep with
	// the schema's personas property.
	Personas []string `json:"personas,omitempty" yaml:"personas,omitempty"`
}

// ResolveReviewTimeout resolves the review-wait budget floor for a stage,
// mirroring ResolveStageTimeout's precedence: the per-stage spec
// review_timeout WINS over the deployment default. When reviewers is non-nil
// and its ReviewTimeout parses via time.ParseDuration to a non-zero duration,
// that value is returned; on a nil block, an empty string, a parse error, or a
// zero duration, the supplied deflt (the FISHHAWKD_PLAN_REVIEW_TIMEOUT
// deployment default) applies. This is the single source of truth for
// review-timeout resolution. Returning deflt on a bad string (rather than zero)
// guarantees the Floor never collapses to zero, which would silently kill
// reviewers on tiny prompts.
func ResolveReviewTimeout(reviewers *ReviewersConfig, deflt time.Duration) time.Duration {
	if reviewers == nil || reviewers.ReviewTimeout == "" {
		return deflt
	}
	dur, err := time.ParseDuration(reviewers.ReviewTimeout)
	if err != nil || dur == 0 {
		return deflt
	}
	return dur
}

// AgentReviewer is one declared reviewer in the heterogeneous `agents`
// list (#955). Provider is the adapter name (anthropic | claudecode |
// codex — closed set enforced by the schema); Model optionally overrides
// the provider's deployment-configured default model.
type AgentReviewer struct {
	Provider string `json:"provider" yaml:"provider"`
	Model    string `json:"model,omitempty" yaml:"model,omitempty"`
	// ReasoningEffort is the optional per-reviewer reasoning-effort override
	// (#1493). For codex it is one rung of the per-reviewer ladder
	// (deployment default FISHHAWKD_CODEX_REASONING_EFFORT < this value);
	// empty falls back to the deployment default, and the resolved value
	// reaches the codex CLI as -c model_reasoning_effort=<effort>. For
	// claudecode (#3896) this value alone is passed as --effort <effort> (no
	// env fall-through; empty = no --effort). The anthropic (API) adapter
	// takes no reasoning-effort parameter and ignores it. The schema enum
	// (low|medium|high|xhigh|max) is the sole guard before the value
	// reaches either CLI.
	ReasoningEffort string `json:"reasoning_effort,omitempty" yaml:"reasoning_effort,omitempty"`
	// AgentVersion is the optional per-reviewer agent-version compatibility
	// RANGE (E32.13 / #1743): a semver comparator range (e.g. ">=0.30
	// <0.31") of this reviewer's agent CLI versions the workflow was
	// validated against. Enforced ONLY for a codex reviewer — the backend
	// probes the codex CLI version and fails the review dispatch loudly on
	// an out-of-range version via MatchAgentVersionRange (the reviewer
	// enforcement is a sibling slice; this slice owns the field + matcher).
	// The anthropic and claudecode adapters take no CLI version and ignore
	// it. Empty falls back to no constraint. The schema's $defs/agent_reviewer
	// (the agents items AND every reviewer_personas.<name>.agent, E55.8 /
	// #3753) is additionalProperties:false, so this field MUST stay in
	// lockstep with the schema's agent_version property. Validated syntactically by
	// ValidAgentVersionRange in the semantic layer.
	AgentVersion string `json:"agent_version,omitempty" yaml:"agent_version,omitempty"`
	// Optional is the per-reviewer degradation policy (#1495). It frames the
	// FISHHAWKD_ENABLE_* / FISHHAWKD_ANTHROPIC_API_KEY env flags as deployment
	// CAPABILITY gates (is this provider available here) rather than policy
	// switches — the spec is authoritative for WHICH reviewers run. When this
	// reviewer's provider is unavailable on the deployment, run creation does
	// NOT hard-fail; the reviewer degrades at the runtime review loop with a
	// capability-framed *_review_skipped audit. false (default) means the
	// deployment SHOULD run it — an unavailable provider surfaces LOUDLY (ERROR
	// log + capability audit) but still does not block; true means a quiet,
	// graceful advisory-skip. The coarser case of NO reviewer backend wired at
	// all is a deployment-wide misconfiguration that still hard-fails run
	// creation irrespective of this flag (the run-create coarse gate, symmetric
	// with the webhook dispatcher's !PlanReviewerConfigured hard-fail).
	Optional bool `json:"optional,omitempty" yaml:"optional,omitempty"`
}

// AgentCount returns the effective number of agent reviewers: len(Agents)
// when the heterogeneous list is present and non-empty (it supersedes the
// bare count), else Agent. The Agent fallback branch is retained for v0/v1
// documents and is UNREACHABLE for a spec parsed at major 2 or above —
// workflow-v2 removed the `agent` property (E52.3 / #2215), so a v2 spec
// always resolves through len(Agents).
func (r ReviewersConfig) AgentCount() int {
	if len(r.Agents) > 0 {
		return len(r.Agents)
	}
	return r.Agent
}

// Stage is one unit of work in a workflow. The closed set of types
// (plan / implement / review, plus the v1 deploy / acceptance additions) is
// enforced by the schema.
//
// The v0 type names read as if every workflow ships code, but they are
// GENERAL: plan / implement / review are conceptually propose / apply / gate
// (ADR-067 §2 — the names are deliberately RETAINED, not renamed, so no
// existing spec, DB row or API field churns). A workflow that proposes a
// backlog grooming report, gates it on an approval, and applies the approved
// mutations uses exactly these three types and produces no diff at all.
//
// What follows from that (E52.7 / #2219): at workflow-v2 the post-hoc diff
// constraints bind to what a stage PRODUCES, not to its type name — see
// producesDiff and the Constraint doc.
type Stage struct {
	ID       string    `json:"id" yaml:"id"`
	Type     StageType `json:"type" yaml:"type"`
	Executor Executor  `json:"executor" yaml:"executor"`
	// Inputs are the stage's declared inputs. A workflow-v2 stage may
	// spell artifact wiring with the `needs: [<stage_id>]` shorthand
	// (E52.6 / #2218), which the parser expands into the equivalent
	// entries here BEFORE this struct is populated — so a parsed Stage may
	// carry needs-derived inputs, appended after any longhand-declared
	// ones in `needs` order, and the resolved set is identical however the
	// author spelled it. There is no `needs` field: the shorthand does not
	// survive parsing.
	Inputs   []Input    `json:"inputs,omitempty" yaml:"inputs,omitempty"`
	Produces []Produces `json:"produces,omitempty" yaml:"produces,omitempty"`
	// Constraints is always the LIST representation, on every major. A
	// workflow-v2 stage spells its constraints as one OBJECT, which the
	// parser normalizes into a ONE-ELEMENT slice here (see the Constraint
	// doc); v0/v1 lists are carried through verbatim.
	Constraints []Constraint     `json:"constraints,omitempty" yaml:"constraints,omitempty"`
	Budget      *Budget          `json:"budget,omitempty" yaml:"budget,omitempty"`
	Gates       []Gate           `json:"gates,omitempty" yaml:"gates,omitempty"`
	Reviewers   *ReviewersConfig `json:"reviewers,omitempty" yaml:"reviewers,omitempty"`
	// Egress is the egress allowance (ADR-050 / #1532; generalized E53.5 /
	// #2228): the declared target-instance host(s) a stage's agent may reach.
	// On an acceptance stage the allow-list IS enforced today by the runner's
	// default-deny egress proxy; on any other stage type at major >= 2 it is a
	// declaration only, not enforced until E51 #2133. Below major 2 it stays
	// acceptance-stage-only (Validate rejects it on any other type). At major
	// >= 2 the acceptance/non-acceptance split is version-gated in Validate and
	// the binding is keyed on the executor branch (agent) rather than the type.
	//
	// A v2 `permissions.network` declaration is normalized INTO this field
	// after the typed decode (see permissions.go), so every enforcement
	// consumer keeps reading this ONE field whichever spelling the author used.
	Egress *StageEgress `json:"egress,omitempty" yaml:"egress,omitempty"`
	// Permissions is the workflow-v2 declaration-only per-stage permissions
	// block (E53.5 / #2228): network / write / shell. It is DECLARATION-ONLY —
	// validated, audited and surfaced but NOT enforced until E51 #2133; do not
	// rely on it as containment. REQUIRED for the schema-permitted key to
	// survive ParseBytes' DisallowUnknownFields decode. `permissions.network`
	// is a SPELLING of Egress and is normalized into it after decode; declaring
	// both on one stage is a validation error, never a precedence rule.
	Permissions *StagePermissions `json:"permissions,omitempty" yaml:"permissions,omitempty"`
	// Concurrency is the workflow-v2 per-stage concurrency group or group
	// set (#3964 / ADR-087; ADR-094 / #4240, #4241). Nil = the shipped
	// default set for the stage type: every host-dispatched agent stage
	// holds one slot of the host capacity group host:<host>:capacity, an
	// implement stage also holds `local-implement:<host>` at limit 1, and a
	// merge-candidate verify pass also holds `local-verify:<host>`. A
	// declaration ADDS to that set (ADR-094 A2). REQUIRED for the
	// schema-permitted key to survive ParseBytes' DisallowUnknownFields
	// decode. Honoured only for host-dispatched agent stages; inert
	// elsewhere.
	Concurrency *StageConcurrency `json:"concurrency,omitempty" yaml:"concurrency,omitempty"`
	// GateContainer is the per-stage gate container override (E51.3 /
	// #2136); it wins over Workflow.GateContainer. Nil means the stage
	// declared none. REQUIRED for the schema-permitted key to survive
	// ParseBytes' DisallowUnknownFields decode. Read it through
	// EffectiveGateContainer.
	GateContainer *GateContainer `json:"gate_container,omitempty" yaml:"gate_container,omitempty"`
	// Target is the workflow-v2 acceptance target declaration (ADR-086
	// decision 4 / #3796; ADR-160 D1): EXACTLY ONE of the NAME of the
	// operator-registered provisioner that brings the acceptance target up
	// (or ProvisionerNone), and a spec-declared Provision block. Nil means
	// the stage declared none (the runner host's legacy
	// FISHHAWK_ACCEPTANCE_PREVIEW_CMD behaviour). Valid only on an
	// acceptance stage (Validate). REQUIRED for the schema-permitted key to
	// survive ParseBytes' DisallowUnknownFields decode.
	Target *StageTarget `json:"target,omitempty" yaml:"target,omitempty"`
	// Replay holds this acceptance stage's resolved advisory declarations.
	Replay *StageReplay `json:"replay,omitempty" yaml:"replay,omitempty"`
}

// StageReplay preserves explicit zero and the author's duration spelling.
// Nil members leave resolution to the runner.
type StageReplay struct {
	MaxScenarios *int    `json:"max_scenarios,omitempty" yaml:"max_scenarios,omitempty"`
	TimeCap      *string `json:"time_cap,omitempty" yaml:"time_cap,omitempty"`
}

// StageTarget is an acceptance stage's target declaration (ADR-086 decision
// 4 / #3796; ADR-160 D1). It declares EXACTLY ONE of a provisioner NAME and a
// Provision block (the schema's oneOf, and Validate's semantic copy). A name
// is resolved on the runner host from
// FISHHAWK_ACCEPTANCE_PROVISIONER_<NAME>_CMD and its siblings; the schema
// pins its shape (^[a-z][a-z0-9_]{0,31}$, no `_teardown` / `_ready` suffix).
// A Provision block carries the argv itself, which the runner executes only
// as served from the run's pinned spec (ADR-160 D2).
type StageTarget struct {
	Provisioner string `json:"provisioner,omitempty" yaml:"provisioner,omitempty"`
	// Provision is the spec-declared provisioner (ADR-160 D1): the provision
	// and teardown argv and their budgets. Nil means the block names a
	// Provisioner instead.
	Provision *StageProvision `json:"provision,omitempty" yaml:"provision,omitempty"`
	// StageEnvironment is ADR-115's per-stage environment opt-in (#4019):
	// true declares that the declared provisioner's provision and teardown
	// commands (a NAMED provisioner's, or Provision's argv) and the
	// acceptance agent consume FISHHAWK_STAGE_PORT_BASE,
	// FISHHAWK_STAGE_NAMESPACE and FISHHAWK_STAGE_ID, and the runner
	// rebinds the single declared egress target host to its allocated port.
	// Validate refuses it with ProvisionerNone, with anything but exactly
	// one egress target host `localhost:<port>` or `127.0.0.1:<port>`, and
	// alongside a declared host preview-target group (the target is
	// per-stage, ADR-094 D5's exit condition). False and absent are the
	// same declaration: the fixed target and today's admission set.
	StageEnvironment bool `json:"stage_environment,omitempty" yaml:"stage_environment,omitempty"`
}

// StageProvision is a spec-declared acceptance provisioner (ADR-160 D1). The
// runner execs Argv (and TeardownArgv) directly, with no shell and no
// templating; inputs arrive only through FISHHAWK_PREVIEW_SHA,
// FISHHAWK_PREVIEW_TARGET_HOST and the FISHHAWK_STAGE_* variables. The
// budgets are pointers and TeardownArgv keeps nil distinct from empty, so
// Validate's semantic copy tells absent (the runner's 300 s / 60 s defaults,
// no teardown) from an explicit zero or an empty list (both refused).
type StageProvision struct {
	Argv             []string `json:"argv" yaml:"argv"`
	TeardownArgv     []string `json:"teardown_argv,omitempty" yaml:"teardown_argv,omitempty"`
	TimeoutSecs      *int     `json:"timeout_secs,omitempty" yaml:"timeout_secs,omitempty"`
	ReadyTimeoutSecs *int     `json:"ready_timeout_secs,omitempty" yaml:"ready_timeout_secs,omitempty"`
}

// ProvisionerNone is the reserved provisioner name declaring an externally
// managed acceptance target: nothing is provisioned, and the target-identity
// gate still runs.
const ProvisionerNone = "none"

// StageConcurrency is a stage's declared concurrency groups (#3964 /
// ADR-087; group sets ADR-094 D2/D3 / #4240; add-only ADR-094 A2 / #4241).
// The schema's minProperties 1 forbids the empty block, and its
// dependentSchemas makes the two forms mutually exclusive. Every form ADDS to
// the stage type's default set, which always includes the host capacity
// group (ADR-094 D5; A2 item 1 replaces A1 decision 5's replace rule). The
// single-group shorthand (Group/Limit): an empty Group declares the host
// implement group `local-implement:<host>` at the declared limit, resizing
// the implement default on an implement stage and adding it elsewhere; a
// named Group adds the repository-scoped group at the declared limit, and on
// an implement stage the host implement group stays in the set at its
// default limit 1 (A2 item 6). The set form (Groups) adds every listed
// group; the stage is admitted to its whole set all-or-nothing.
type StageConcurrency struct {
	// Group names a repository-scoped group (schema pattern
	// ^[a-z0-9][a-z0-9._-]{0,62}$). Empty = the host implement group
	// local-implement:<host>.
	Group string `json:"group,omitempty" yaml:"group,omitempty"`
	// Limit is how many stages of the group may hold a slot at once
	// (schema range 1..64). Zero = absent; read it through EffectiveLimit.
	Limit int `json:"limit,omitempty" yaml:"limit,omitempty"`
	// Groups is the set form (schema 1..8 entries), added to the default
	// set. Validate refuses a duplicate (scope, group) pair, a Limit on any
	// scope-host entry, and the reserved scope-host names verify and
	// capacity.
	Groups []StageConcurrencyGroup `json:"groups,omitempty" yaml:"groups,omitempty"`
}

// Concurrency group scopes a `groups` entry may declare (ADR-094 D3).
const (
	// ConcurrencyScopeHost groups are shared by every repository on the
	// host, so a spec cannot set their limit: the host operator sizes the
	// capacity group (FISHHAWK_HOST_CAPACITY), host implement keeps the host
	// default, and preview-target and any other host group are held at 1.
	ConcurrencyScopeHost = "host"
	// ConcurrencyScopeRepository groups are shared by the repository's
	// stages across runs.
	ConcurrencyScopeRepository = "repository"
)

// StageConcurrencyGroup is one entry of StageConcurrency.Groups.
type StageConcurrencyGroup struct {
	// Group is the group name (the Group pattern). With scope host,
	// "implement" names the host's legacy group local-implement:<host> and
	// "preview-target" the built-in host:<host>:preview-target; "verify"
	// (local-verify:<host>, ADR-094 A1) and "capacity" (host:<host>:capacity,
	// ADR-094 A2) are reserved and refused.
	Group string `json:"group" yaml:"group"`
	// Scope is ConcurrencyScopeHost or ConcurrencyScopeRepository.
	Scope string `json:"scope" yaml:"scope"`
	// Limit is the slot count (schema range 1..64). Zero = absent; read it
	// through EffectiveLimit. Always zero on a validated scope-host entry.
	Limit int `json:"limit,omitempty" yaml:"limit,omitempty"`
}

// EffectiveLimit returns the declared limit, or 1 when the limit is absent
// (zero). A nil receiver also yields 1, the shipped default.
func (c *StageConcurrency) EffectiveLimit() int {
	if c == nil || c.Limit <= 0 {
		return 1
	}
	return c.Limit
}

// EffectiveLimit returns the entry's declared limit, or 1 when absent.
func (g StageConcurrencyGroup) EffectiveLimit() int {
	if g.Limit <= 0 {
		return 1
	}
	return g.Limit
}

// StagePermissions is the declaration-only per-stage permissions block (E53.5 /
// #2228). Every field is optional individually; the schema's minProperties 1
// forbids the empty block. DECLARATION-ONLY: validated, audited and surfaced
// but NOT enforced until E51 #2133 — do not rely on it as containment.
type StagePermissions struct {
	// Network is a SPELLING of the stage Egress allowance, the same
	// host/host:port grammar. normalizeStagePermissions copies it into
	// Stage.Egress after decode, so every egress consumer reads one field;
	// declaring both Network and Egress on one stage is a validation error.
	Network *StageEgress `json:"network,omitempty" yaml:"network,omitempty"`
	// Write is a list of doublestar globs naming the paths the stage's agent
	// is expected to write, validated and matched THROUGH the shared Predicate
	// (WritePredicate) so the dialect cannot drift from applies_to/escalations.
	Write []string `json:"write,omitempty" yaml:"write,omitempty"`
	// Shell is the declared shell posture, a closed enum (ShellPosture).
	Shell ShellPosture `json:"shell,omitempty" yaml:"shell,omitempty"`
}

// ShellPosture is the closed set of declarable shell postures (E53.5 / #2228).
// DECLARATION-ONLY — nothing enforces the value until E51 #2133.
type ShellPosture string

// Shell postures per the schema enum.
const (
	ShellPostureNone         ShellPosture = "none"
	ShellPostureRestricted   ShellPosture = "restricted"
	ShellPostureUnrestricted ShellPosture = "unrestricted"
)

// ValidShellPostures returns the closed set of shell postures, in declaration
// order. It is the accessor a doc or consumer reads rather than re-listing the
// constants, mirroring ValidTriggerForms in predicate.go.
func ValidShellPostures() []ShellPosture {
	return []ShellPosture{ShellPostureNone, ShellPostureRestricted, ShellPostureUnrestricted}
}

// StageEgress declares the customer-controlled slot of a stage's egress
// allow-list (ADR-050 decision #1; generalized E53.5 / #2228). Entries are host
// or host:port — never URLs — because scheme and path are not egress-relevant.
// The runner adds the model API endpoint and the Fishhawk backend itself; they
// are not declarable here. ENFORCEMENT is not uniform: on an ACCEPTANCE stage
// the allow-list is enforced today by the runner's default-deny proxy; on any
// other stage type (reachable at major >= 2, and via the permissions.network
// spelling) it is a declaration only, not enforced until E51 #2133.
type StageEgress struct {
	TargetHosts []string `json:"target_hosts" yaml:"target_hosts"`
}

// StageType is the stage's kind, drawn from a closed set.
type StageType string

// Stage types. plan/implement/review are the v0 closed set per
// MVP_SPEC §4.1; deploy + acceptance are the v1 additions (deploy: the
// delegating release stage, ADR-038 / #925, E23.2; acceptance: the
// runner-hosted advisory acceptance stage, ADR-049 / #1519, E31.2). The
// v0 schema rejects both before Validate runs, so the semantic binding
// rules in validate.go stay version-agnostic.
const (
	StageTypePlan       StageType = "plan"
	StageTypeImplement  StageType = "implement"
	StageTypeReview     StageType = "review"
	StageTypeDeploy     StageType = "deploy"
	StageTypeAcceptance StageType = "acceptance"
)

// Executor describes what runs the stage. Exactly one of Agent, Human,
// or Delegate is set. The schema enforces the mutual exclusion (a
// three-branch oneOf); Validate enforces the type<->executor binding
// (Delegate is valid only on a deploy stage; Agent/Human only off one).
type Executor struct {
	Agent string `json:"agent,omitempty" yaml:"agent,omitempty"`
	// Model is the optional per-stage model override (#1013). One rung of
	// the implement-model resolution ladder: deployment default < this
	// executor.model < plan model_recommendation < operator gate decision.
	// Empty falls through to the next-lower rung (ultimately the deployment
	// default spawn). Declared in the agent branch of the executor oneOf;
	// the schema rejects it on a human executor.
	Model string `json:"model,omitempty" yaml:"model,omitempty"`
	// AgentVersion is the optional executor agent-version compatibility
	// RANGE (E32.13 / #1743): a semver comparator range (space-separated
	// AND list, e.g. ">=2.1 <2.2") of coding-agent CLI versions the stage
	// was validated against. Threaded to the runner (via
	// promptResponse.agent_version_range), which fails the stage loudly
	// pre-spawn (category C) when its resolved #1769-probed CLI version
	// falls outside the range, and degrades-and-proceeds on an unprobeable
	// version. Empty/absent = no constraint (mirrors MinRunnerVersion).
	// Declared in the agent branch of the executor oneOf; the schema
	// additionalProperties/unevaluatedProperties lockstep rejects it on a
	// human executor, so this field MUST stay in lockstep with the schema's
	// executor agent-branch agent_version property. Validated syntactically
	// by ValidAgentVersionRange in the semantic layer.
	AgentVersion string `json:"agent_version,omitempty" yaml:"agent_version,omitempty"`
	// ReasoningEffort is the optional per-stage reasoning-effort pin
	// (E28.5 / #3896): one of low|medium|high|xhigh|max, passed to the
	// coding agent verbatim (claude-code `--effort <e>`, codex
	// `-c model_reasoning_effort=<e>`). Empty/absent = today's spawn,
	// byte-identical. The value set is enforced by the schema enum, and
	// the field is declared in the agent branch of the executor oneOf only
	// (unevaluatedProperties rejects it on a human/delegate executor), so
	// this field MUST stay in lockstep with the schema's executor
	// agent-branch reasoning_effort property.
	ReasoningEffort string        `json:"reasoning_effort,omitempty" yaml:"reasoning_effort,omitempty"`
	Human           bool          `json:"human,omitempty" yaml:"human,omitempty"`
	Timeout         Duration      `json:"timeout,omitempty" yaml:"timeout,omitempty"`
	Verify          *VerifyConfig `json:"verify,omitempty" yaml:"verify,omitempty"`
	AgentSelfRetry  bool          `json:"agent_self_retry,omitempty" yaml:"agent_self_retry,omitempty"`
	// Delegate is the v1 delegating-executor declaration for a deploy
	// stage (ADR-038 / #925). Nil on non-deploy stages. Names the
	// external pipeline a deploy stage delegates to — Fishhawk holds no
	// deploy logic or credentials. The schema rejects it on a non-deploy
	// stage only via the validator (the executor oneOf itself permits it
	// on any stage type); Validate enforces the type<->executor binding.
	Delegate *DelegateConfig `json:"delegate,omitempty" yaml:"delegate,omitempty"`
}

// DelegateConfig is the delegating-executor declaration for a deploy
// stage (ADR-038 / #925). Target is the pipeline-kind discriminator:
//
//   - github_actions — dispatch a workflow via workflow_dispatch;
//     WorkflowRef is required (the workflow file or id), GitRef is the
//     optional branch/tag/sha to dispatch against.
//   - webhook — POST the deploy trigger to URL (required). The optional
//     secret channel (E45.57 / #3497, workflow-v2 only) authenticates
//     the POST without the credential ever appearing in the spec:
//     SecretEnv NAMES an environment variable fishhawkd reads from its
//     own process environment at dispatch; SecretHeader is the request
//     header carrying the value (default DelegateDefaultSecretHeader);
//     SecretField is the alternative placement as a top-level JSON body
//     key (GitLab's `token`). The schema enforces that either placement
//     requires SecretEnv (dependentRequired) and that the two placements
//     are mutually exclusive (not:{required:[secret_header,secret_field]});
//     Validate additionally refuses a SecretEnv in Fishhawk's own config
//     namespace and a SecretField in WebhookReservedBodyKeys.
//
// The schema's nested oneOf enforces which fields each target requires;
// the unset fields stay empty.
type DelegateConfig struct {
	Target       string `json:"target" yaml:"target"`
	WorkflowRef  string `json:"workflow_ref,omitempty" yaml:"workflow_ref,omitempty"`
	GitRef       string `json:"git_ref,omitempty" yaml:"git_ref,omitempty"`
	URL          string `json:"url,omitempty" yaml:"url,omitempty"`
	SecretEnv    string `json:"secret_env,omitempty" yaml:"secret_env,omitempty"`
	SecretHeader string `json:"secret_header,omitempty" yaml:"secret_header,omitempty"`
	SecretField  string `json:"secret_field,omitempty" yaml:"secret_field,omitempty"`
}

// Delegate targets per the schema's delegate.target discriminator.
const (
	DelegateTargetGitHubActions = "github_actions"
	DelegateTargetWebhook       = "webhook"
)

// DelegateDefaultSecretHeader is the request header a webhook delegate's
// resolved secret rides when secret_env is set and neither secret_header
// nor secret_field is declared. PRIVATE-TOKEN is GitLab's personal/project
// access-token header, the first-class target of the secret channel.
const DelegateDefaultSecretHeader = "PRIVATE-TOKEN"

// WebhookReservedBodyKeys is the SINGLE source of truth for the top-level
// JSON keys the two webhook deploy POSTs (the forward trigger and the
// rollback re-dispatch in backend/internal/server) write into the trigger
// body. A webhook delegate's secret_field MUST NOT collide with one of them
// — the correlation marker would otherwise be overwritten silently, and for
// fishhawk_rollback the receiver would lose the rollback/forward distinction
// — so Validate refuses such a spec at run admission, and the server's
// request builder asserts at runtime that it never writes a key OUTSIDE this
// set, keeping the writers and this list in lockstep.
var WebhookReservedBodyKeys = []string{
	"fishhawk_run_id",
	"fishhawk_stage_id",
	"fishhawk_rollback",
	"repo",
	"workflow_id",
	"variables",
}

// IsWebhookReservedBodyKey reports whether k is one of WebhookReservedBodyKeys.
func IsWebhookReservedBodyKey(k string) bool {
	for _, r := range WebhookReservedBodyKeys {
		if r == k {
			return true
		}
	}
	return false
}

// SecretPlacement resolves where a webhook delegate's secret value is
// placed: (header, "") for a request header, ("", field) for a top-level
// JSON body key. It applies the DelegateDefaultSecretHeader default when
// SecretEnv is set and neither placement is declared, and returns ("", "")
// when the delegate declares no secret channel at all.
func (d *DelegateConfig) SecretPlacement() (header, field string) {
	if d == nil || d.SecretEnv == "" {
		return "", ""
	}
	if d.SecretField != "" {
		return "", d.SecretField
	}
	if d.SecretHeader != "" {
		return d.SecretHeader, ""
	}
	return DelegateDefaultSecretHeader, ""
}

// VerifyConfig holds the optional in-band test gate for a stage.
// Command is a shell expression (passed to sh -c) that must exit 0
// for the stage to succeed. Timeout caps the gate's wall-clock run;
// zero means the runner applies its own 10-minute fallback.
//
// MaxIterations is the verify-fix loop budget: 0 (default) preserves
// today's single-shot demote-on-failure gate; >0 enables a bounded
// evaluator-optimizer fix loop run against the committed scope-only
// tree, capping total verify-fix agent invocations across the stage at
// this value. No behavior consumes it yet — it is wired through the
// prompt response so the runner can read it.
//
// ScopedPrepass is executor.verify.scoped_prepass (E118.30 / #6000,
// ADR-161 D6): when the runner's scoped verify pre-pass runs inside the
// verify-fix loop — "auto", "always" or "never" (the #5693 modes), ""
// when the spec is silent. The schema enum is the whole validation rule
// (both validators), so no semantic check reads it. It is repository
// demand (ADR-161 D1) and ADVISORY: the full verify form always decides,
// so it ships no runner capability token. The runner resolves it ahead of
// the deprecated FISHHAWK_GATE_SCOPED_PREPASS host fallback, else the
// product default "auto". It inherits key-wise through defaults.executor
// and extends like every other verify key (mergeKeyWise).
type VerifyConfig struct {
	Command       string   `json:"command" yaml:"command"`
	Timeout       Duration `json:"timeout,omitempty" yaml:"timeout,omitempty"`
	MaxIterations int      `json:"max_iterations,omitempty" yaml:"max_iterations,omitempty"`
	ScopedPrepass string   `json:"scoped_prepass,omitempty" yaml:"scoped_prepass,omitempty"`
}

// Input is either a trigger (Source set) or an artifact handoff from
// a prior stage in the same run (Artifact + FromStage set).
type Input struct {
	Source    InputSource `json:"source,omitempty" yaml:"source,omitempty"`
	Required  bool        `json:"required,omitempty" yaml:"required,omitempty"`
	Artifact  string      `json:"artifact,omitempty" yaml:"artifact,omitempty"`
	FromStage string      `json:"from_stage,omitempty" yaml:"from_stage,omitempty"`
}

// InputSource is the trigger kind for inputs that come from outside
// the workflow (issue, PR).
type InputSource string

// Input source values per the schema.
const (
	InputSourceGitHubIssue InputSource = "github_issue"
	InputSourcePullRequest InputSource = "pull_request"
)

// Produces declares an artifact emitted by a stage and how it's
// persisted.
type Produces struct {
	Artifact    ArtifactKind  `json:"artifact" yaml:"artifact"`
	Schema      string        `json:"schema,omitempty" yaml:"schema,omitempty"`
	Persistence []Persistence `json:"persistence,omitempty" yaml:"persistence,omitempty"`
}

// ArtifactKind is the closed artifact set.
type ArtifactKind string

// Artifact kinds per the schema. plan/pull_request are the v0 set;
// deployment is the v1 deploy-stage artifact (ADR-038 / #925) — valid
// only on a deploy stage as a produced artifact, and at v2 also the one
// non-default INPUT artifact (E35.1 / #1598, ADR-053): an acceptance stage
// may consume it longhand from an earlier deploy stage (post-deploy
// acceptance, bound by Validate's validateDeploymentInput); acceptance is the v1.2 acceptance-stage
// artifact (ADR-049 / #1531) — valid only on an acceptance stage;
// grooming_report is the v2 propose-stage artifact (ADR-065 §3 / #2235)
// — valid only on a `plan`-typed stage, which ADR-067 §2 reads as
// PROPOSE; upkeep_report is the v2 upkeep-scan proposal (E79.2 / #3726)
// and comms_report the v2 user-report-scan proposal (E81.5 / #3775), both
// bound the same way. All five stage-type bindings are enforced by Validate.
const (
	ArtifactPlan        ArtifactKind = "plan"
	ArtifactPullRequest ArtifactKind = "pull_request"
	ArtifactDeployment  ArtifactKind = "deployment"
	ArtifactAcceptance  ArtifactKind = "acceptance"
	// ArtifactGroomingReport is the backlog-grooming proposal a `plan`-typed
	// PROPOSE stage emits instead of a plan (ADR-065 §3 / E54.3 #2235).
	// Declared only at workflow-v2 (v0 and v1 are frozen majors whose
	// produces enums keep rejecting it). A stage declaring it MUST also
	// declare schema: grooming_report_v1, and may not ALSO declare the plan
	// artifact — a propose stage proposes one thing.
	ArtifactGroomingReport ArtifactKind = "grooming_report"
	// ArtifactUpkeepReport is the upkeep-scan proposal a `plan`-typed
	// PROPOSE stage emits instead of a plan (E79.2 / #3726). Declared only
	// at workflow-v2 (v0 and v1 are frozen majors whose produces enums keep
	// rejecting it). A stage declaring it MUST also declare schema:
	// upkeep_report_v1, and may not ALSO declare the plan, grooming_report or
	// comms_report artifact — a propose stage proposes one thing. The upkeep_report_v1
	// contract and its ingest handler land in #3921.
	ArtifactUpkeepReport ArtifactKind = "upkeep_report"
	// ArtifactCommsReport is the user-report-scan proposal a `plan`-typed
	// PROPOSE stage emits instead of a plan (E81.5 / #3775). Declared only
	// at workflow-v2 (v0 and v1 are frozen majors whose produces enums keep
	// rejecting it). A stage declaring it MUST also declare schema:
	// comms_report_v1, and may not ALSO declare the plan, grooming_report
	// or upkeep_report artifact — a propose stage proposes one thing. The
	// comms_report_v1 contract and its ingest handler land in #4015.
	ArtifactCommsReport ArtifactKind = "comms_report"
)

// WorkflowRequiresCharter is the STRUCTURAL discriminator for a backlog-
// grooming workflow: true when any stage declares the grooming_report
// artifact in its produces list (ADR-065 / E54.4 / #2236). Not the workflow's
// NAME (`backlog_grooming`), which a rename evades, and not a `kind:` field,
// which the epic's AC1 forbids — a grooming workflow is built on the standard
// stage types and is recognised by what it PRODUCES.
//
// It is PURE (no receiver, no I/O) and lives in this package rather than in
// server (which wraps it, keeping its exported surface) because it is
// evaluated at EVERY seam that mints a run: the charter admission gate in
// server, and the requires_charter stamp on the run row (E54.13 / #2806) at
// CreateRunForTrigger AND the GitHub / GitLab webhook dispatchers — and
// server imports webhook, so the dispatchers cannot import server. One
// predicate, evaluated where the spec is known-parseable, is what the
// prompt-serve path later reads back as a persisted fact instead of
// re-deriving from a cached spec that may since have been corrupted. The CLI
// reruns an independent structural twin over its raw YAML tree (separate Go
// module); TestCharterMessageParityAcrossModules holds the two together.
//
// An upkeep_report workflow (E79.2) requires NO charter: the discriminator
// keys on grooming_report only, because an upkeep scan ranks nothing against
// a vision document.
//
// A comms_report workflow (E81.5 / #3775) is deliberately NOT keyed here
// either, although the user-report scan does need a comms charter: extending
// this predicate would route the scan prompt into the grooming builder
// through assertCharterInjected. The comms charter requirement is enforced
// instead when the scan prompt is served (phase 4, #4014), so `fishhawk
// validate` and run admission accept a charterless user_report_scan.
func WorkflowRequiresCharter(wf Workflow) bool {
	for _, st := range wf.Stages {
		for _, p := range st.Produces {
			if p.Artifact == ArtifactGroomingReport {
				return true
			}
		}
	}
	return false
}

// GroomingReportSchemaVersion is the `schema:` token a grooming_report-producing
// stage must declare, mirroring the plan artifact's standard_v1 rule
// (MVP_SPEC §4.3: artifacts are schema-versioned for forward compatibility).
const GroomingReportSchemaVersion = "grooming_report_v1"

// UpkeepReportSchemaVersion is the `schema:` token an upkeep_report-producing
// stage must declare (E79.2 / #3726), the upkeep sibling of
// GroomingReportSchemaVersion.
const UpkeepReportSchemaVersion = "upkeep_report_v1"

// StageProducesUpkeepReport reports whether st declares the upkeep_report
// artifact in its produces list. Pure — no I/O — and keyed on what the stage
// PRODUCES, not on a workflow or stage name, like WorkflowRequiresCharter.
func StageProducesUpkeepReport(st Stage) bool {
	for _, p := range st.Produces {
		if p.Artifact == ArtifactUpkeepReport {
			return true
		}
	}
	return false
}

// CommsReportSchemaVersion is the `schema:` token a comms_report-producing
// stage must declare (E81.5 / #3775), the user-report-scan sibling of
// UpkeepReportSchemaVersion.
const CommsReportSchemaVersion = "comms_report_v1"

// StageProducesCommsReport reports whether st declares the comms_report
// artifact in its produces list. Pure — no I/O — and keyed on what the stage
// PRODUCES, not on a workflow or stage name, like StageProducesUpkeepReport.
func StageProducesCommsReport(st Stage) bool {
	for _, p := range st.Produces {
		if p.Artifact == ArtifactCommsReport {
			return true
		}
	}
	return false
}

// Persistence says where an artifact is stored.
type Persistence struct {
	Target         PersistenceTarget `json:"target" yaml:"target"`
	Mode           PersistenceMode   `json:"mode" yaml:"mode"`
	UpdateOnChange bool              `json:"update_on_change,omitempty" yaml:"update_on_change,omitempty"`
}

// PersistenceTarget is where the artifact is written.
type PersistenceTarget string

// Persistence targets per the schema.
const (
	PersistenceOriginatingIssue PersistenceTarget = "originating_issue"
	PersistenceFishhawkAuditLog PersistenceTarget = "fishhawk_audit_log"
)

// PersistenceMode describes the form of the persisted artifact.
type PersistenceMode string

// Persistence modes per the schema.
const (
	ModeRenderedComment PersistenceMode = "rendered_comment"
	ModeCanonical       PersistenceMode = "canonical"
)

// IssueEchoPolicy is the resolved projection of an artifact-producing
// stage's persistence declarations onto the living-anchor issue comment
// (E45.41 / #3346, issue-anchor mechanism #1054). It is the ONLY consumer
// of the four persistence fields (target / mode / update_on_change) this
// package declares — fishhawk_audit_log/canonical persistence is always
// satisfied unconditionally by the artifact store + audit chain,
// independent of this policy.
type IssueEchoPolicy struct {
	// Declared is true iff some matching stage declares a persistence entry
	// with target originating_issue and mode rendered_comment. False means
	// the anchor projects no plan content — only a run-page pointer.
	Declared bool
	// UpdateOnChange is the OR of update_on_change across the matching
	// originating_issue/rendered_comment entries ONLY; a flag set on a
	// fishhawk_audit_log/canonical entry is ignored — canonical storage is
	// unconditional and carries no revision-echo semantics.
	UpdateOnChange bool
}

// IssueEchoPolicyFor resolves the issue-echo policy for the artifacts of
// kind produced by wf's stages (E45.41 / #3346). It scans every stage's
// Produces entries matching kind and every Persistence entry on each
// match; Declared is true iff at least one entry declares target
// originating_issue and mode rendered_comment; UpdateOnChange is the OR of
// update_on_change across those matching entries only. A workflow with no
// matching stage, or a matching stage with no matching persistence entry,
// resolves to the zero value (not declared).
func IssueEchoPolicyFor(wf Workflow, kind ArtifactKind) IssueEchoPolicy {
	var policy IssueEchoPolicy
	for _, st := range wf.Stages {
		for _, p := range st.Produces {
			if p.Artifact != kind {
				continue
			}
			for _, persist := range p.Persistence {
				if persist.Target != PersistenceOriginatingIssue || persist.Mode != ModeRenderedComment {
					continue
				}
				policy.Declared = true
				if persist.UpdateOnChange {
					policy.UpdateOnChange = true
				}
			}
		}
	}
	return policy
}

// Constraint carries constraint kinds for a stage. SURFACE vs
// REPRESENTATION (E52.6 / #2218): v0 and v1 spell a stage's constraints as
// a LIST of objects each pinned to exactly one kind (maxProperties:1), which
// is what this type models one-for-one. workflow-v2 spells them as ONE
// object keyed by kind — and the parser normalizes that object into a
// ONE-ELEMENT []Constraint carrying every declared kind, because an object
// has unique keys and so denotes exactly one Constraint value. The Go type,
// the field set and every consumer are therefore UNCHANGED by v2, and a
// v0/v1 document's list is never re-resolved: the five consumer folds
// disagree with each other on a duplicate-kind document (concat, min-wins,
// max-wins, last-wins, first-wins), so preserving them meant declining a
// canonical merge rule entirely. A v2-parsed Constraint may set SEVERAL
// kinds at once; use preflightKindName / postHocKindName when a message
// needs to name one deterministically.
//
// Two families:
//
//   - Post-hoc diff constraints (max_files_changed, forbidden_paths,
//     allowed_paths, required_outcomes, diff_coverage,
//     agent_instruction_paths) — evaluated against a stage's
//     produced diff. The v0 closed set, plus diff_coverage (v1.6) and the
//     v2-only agent_instruction_paths opt-out, which Validate further binds
//     to an implement stage. Valid on a non-deploy stage that
//     actually PRODUCES a diff: at major >= 2 the binding is keyed on the
//     stage's produced-artifact set (Stage.producesDiff, E52.7 / #2219), so a
//     stage declaring no pull_request artifact cannot carry one. Below major 2
//     the binding stays type-keyed (valid on any non-deploy stage), because
//     v0/v1 documents legitimately declare these constraints on a stage with
//     no `produces` list at all.
//   - Pre-flight deploy constraints (allowed_environments, change_freeze,
//     required_upstream; ADR-038 / #925) — evaluated BEFORE a delegating
//     deploy stage executes. Valid only on a deploy stage.
//
// Validate enforces the type<->constraint binding. ChangeFreeze is a
// presence-aware *bool, NOT a plain bool: `{change_freeze: false}` is a
// VALID declaration whose key is PRESENT — in v0/v1 as a single-key list
// entry, in v2 as one key of the constraints object — and the "pre-flight
// constraints are deploy-only" rule must reject it on a non-deploy stage. A
// plain bool zero-value cannot distinguish "present and false" from
// "absent"; the pointer makes presence (ChangeFreeze != nil) detectable.
type Constraint struct {
	MaxFilesChanged  int      `json:"max_files_changed,omitempty" yaml:"max_files_changed,omitempty"`
	ForbiddenPaths   []string `json:"forbidden_paths,omitempty" yaml:"forbidden_paths,omitempty"`
	AllowedPaths     []string `json:"allowed_paths,omitempty" yaml:"allowed_paths,omitempty"`
	RequiredOutcomes []string `json:"required_outcomes,omitempty" yaml:"required_outcomes,omitempty"`
	// DiffCoverage is the v1.6 opt-in new-line coverage constraint
	// (ADR-059 / #1888) — a post-hoc diff kind like the four above, so it
	// is rejected on a deploy stage by the same isPostHoc binding.
	DiffCoverage *DiffCoverageConstraint `json:"diff_coverage,omitempty" yaml:"diff_coverage,omitempty"`
	// AgentInstructionPaths is the workflow-v2 per-stage OPT-OUT from the
	// built-in agent-instruction-path constraint (E80.12 / #3942). The
	// built-in is ON for every implement stage at every major whether or not
	// this key is declared; the key only relaxes it, and Stage.
	// AgentInstructionPathsRule is the one place that resolves the default.
	// It is a post-hoc diff kind, so the isPostHoc bindings reject it on a
	// deploy stage and, at v2, on a stage producing no pull_request; Validate
	// additionally binds it to an implement stage. v0/v1 schemas do not
	// declare it, so a v0/v1 document cannot opt out.
	AgentInstructionPaths *AgentInstructionPathsConstraint `json:"agent_instruction_paths,omitempty" yaml:"agent_instruction_paths,omitempty"`
	// Pre-flight deploy constraint kinds (ADR-038 / #925). See the type
	// doc; ChangeFreeze is *bool for presence detection.
	AllowedEnvironments []string `json:"allowed_environments,omitempty" yaml:"allowed_environments,omitempty"`
	ChangeFreeze        *bool    `json:"change_freeze,omitempty" yaml:"change_freeze,omitempty"`
	RequiredUpstream    []string `json:"required_upstream,omitempty" yaml:"required_upstream,omitempty"`
}

// DiffCoverageConstraint declares the v1.6 opt-in new-line coverage gate
// (ADR-059 / #1888): the coverage command the runner executes against the
// stage's committed tree, the repo-relative report the command writes, and
// the minimum percentage of the stage's ADDED lines that report must show
// as executed.
//
// The runner MEASURES and emits the result as gate evidence; the BACKEND is
// authoritative for the verdict (backend/internal/policy). Format is an enum
// with "lcov" its only v1.6 member; the schema supplies the default, so an
// empty Format here means "lcov". BaseRef empty means the run's base branch,
// resolved by the runner at measurement time — an empty ref never reaches
// git.
//
// Required-field, enum, and 0..100 range checks live in the JSON Schema,
// which is expressive enough for all three; do not duplicate them here.
type DiffCoverageConstraint struct {
	Command            string `json:"command" yaml:"command"`
	ReportPath         string `json:"report_path" yaml:"report_path"`
	Format             string `json:"format,omitempty" yaml:"format,omitempty"`
	MinNewLineCoverage int    `json:"min_new_line_coverage" yaml:"min_new_line_coverage"`
	BaseRef            string `json:"base_ref,omitempty" yaml:"base_ref,omitempty"`
}

// AgentInstructionPathsConstraint declares a stage's relaxation of the
// built-in agent-instruction-path constraint (E80.12 / #3942). The two forms
// are mutually exclusive (the schema's `not` clause rejects both together):
//
//   - Enforce false turns the built-in off for the stage.
//   - Writable lists EXACT, case-sensitive repo-relative paths the stage may
//     write even though they are agent-instruction paths. No glob: each
//     entry must be clean, relative, `..`-free and itself an
//     agentpaths.IsInstructionPath match (validate.go), so an exemption can
//     never widen past the class it relaxes.
//
// Enforce is a *bool for presence detection, mirroring ChangeFreeze:
// `{enforce: false}` must read as declared-and-false, not as absent.
type AgentInstructionPathsConstraint struct {
	Enforce  *bool    `json:"enforce,omitempty" yaml:"enforce,omitempty"`
	Writable []string `json:"writable,omitempty" yaml:"writable,omitempty"`
}

// AgentInstructionPathsRule is the ONE resolution of the built-in
// agent-instruction-path constraint's default (E80.12 / #3942): an implement
// stage is enforced unless it opts out. It returns enforced false for a
// non-implement stage and for an implement stage where any constraint entry
// declares enforce: false. Otherwise it returns enforced true together with
// the sorted, de-duplicated union of every entry's writable exemptions (nil
// when none is declared).
//
// Every consumer (the post-implement policy gate, the plan-gate scope
// precheck, permdrift) reads this method rather than re-deriving the default,
// so the three cannot disagree about which stages carry the built-in. The
// rule is major-agnostic: v0/v1 stages are implement-enforced too, and only
// v2 can declare the key that relaxes it.
func (s Stage) AgentInstructionPathsRule() (enforced bool, writable []string) {
	if s.Type != StageTypeImplement {
		return false, nil
	}
	seen := map[string]bool{}
	for _, c := range s.Constraints {
		aip := c.AgentInstructionPaths
		if aip == nil {
			continue
		}
		if aip.Enforce != nil && !*aip.Enforce {
			return false, nil
		}
		for _, w := range aip.Writable {
			if !seen[w] {
				seen[w] = true
				writable = append(writable, w)
			}
		}
	}
	sort.Strings(writable)
	return true, writable
}

// isPreflight reports whether the constraint is one of the pre-flight
// deploy kinds (allowed_environments, change_freeze, required_upstream).
// change_freeze presence is detected via the pointer (ChangeFreeze !=
// nil), so `{change_freeze: false}` counts as a pre-flight constraint.
func (c Constraint) isPreflight() bool {
	return len(c.AllowedEnvironments) > 0 || c.ChangeFreeze != nil || len(c.RequiredUpstream) > 0
}

// isPostHoc reports whether the constraint is one of the post-hoc diff
// kinds (max_files_changed, forbidden_paths, allowed_paths,
// required_outcomes, diff_coverage, agent_instruction_paths). diff_coverage
// and agent_instruction_paths presence is detected via the pointer, so a
// `{diff_coverage: {...}}` entry on a deploy stage is rejected by the same
// binding as its four siblings (#1888), and so is an agent_instruction_paths
// opt-out (E80.12 / #3942).
func (c Constraint) isPostHoc() bool {
	return c.MaxFilesChanged != 0 || len(c.ForbiddenPaths) > 0 ||
		len(c.AllowedPaths) > 0 || len(c.RequiredOutcomes) > 0 ||
		c.DiffCoverage != nil || c.AgentInstructionPaths != nil
}

// preflightKindName names the first pre-flight kind this Constraint sets, in
// a FIXED declaration order, or "" when it sets none. Used by validate.go to
// report a workflow-v2 binding violation at `/constraints/<kind>` (E52.6 /
// #2218) — an index into the one-element slice a v2 object normalizes to
// names nothing the author wrote. The fixed order makes the reported kind
// deterministic for a v2 object that mixes several kinds. Presence detection
// mirrors isPreflight exactly, including ChangeFreeze's pointer.
func (c Constraint) preflightKindName() string {
	switch {
	case len(c.AllowedEnvironments) > 0:
		return "allowed_environments"
	case c.ChangeFreeze != nil:
		return "change_freeze"
	case len(c.RequiredUpstream) > 0:
		return "required_upstream"
	}
	return ""
}

// producesDiff reports whether the stage declares the pull_request artifact —
// the signal that it produces a reviewable code diff (E52.7 / #2219).
//
// pull_request is the diff signal because it is the only member of the closed
// artifact set that DENOTES a code change: `deployment` is delegated to an
// external pipeline (Fishhawk never sees its diff), `acceptance` is a verdict,
// and `plan` is a proposal. So the produced-artifact set answers "does this
// stage emit something the post-hoc diff constraints can be evaluated
// against?" without consulting the stage's type name.
//
// An ABSENT or empty Produces list therefore reads as "produces no diff". That
// reading is deliberate and is what gives the binding teeth: the permissive
// "absent means unknown" alternative would leave a stage able to carry diff
// constraints simply by omitting `produces`, which is the exact case #2219
// wants rejected. It is a real behaviour change for a v2 author, so
// validate.go applies it ONLY at major >= 2 — v0/v1 documents keep the
// type-keyed binding, and the error message names both fixes.
func (s Stage) producesDiff() bool {
	for _, p := range s.Produces {
		if p.Artifact == ArtifactPullRequest {
			return true
		}
	}
	return false
}

// postHocKindName is preflightKindName's post-hoc twin, in the same fixed
// declaration order the type declares its fields.
func (c Constraint) postHocKindName() string {
	switch {
	case c.MaxFilesChanged != 0:
		return "max_files_changed"
	case len(c.ForbiddenPaths) > 0:
		return "forbidden_paths"
	case len(c.AllowedPaths) > 0:
		return "allowed_paths"
	case len(c.RequiredOutcomes) > 0:
		return "required_outcomes"
	case c.DiffCoverage != nil:
		return "diff_coverage"
	case c.AgentInstructionPaths != nil:
		return "agent_instruction_paths"
	}
	return ""
}

// Budget caps token / runtime / cost usage for a stage.
//
// SPELLINGS ACROSS MAJORS (E52.5 / #2217). v0 and v1 spell the runtime cap as
// the bare-integer MaxRuntimeMinutes; workflow-v2 spells it as the Go-duration
// MaxRuntime and adds the primary USD ceiling LimitUSD. All four fields live on
// this ONE shared type because the typed decode is shared across majors — it is
// the per-major JSON Schemas, not Go, that partition the spellings: each major's
// $defs/budget is additionalProperties:false, so a v0/v1 document can never
// declare max_runtime / limit_usd and a v2 document can never declare
// max_runtime_minutes. Use Runtime() to read the runtime cap without caring
// which spelling a document used.
//
// LimitUSD is now READ by the server's per-stage enforcement path (E48.55 /
// #2328): at spec major 2 and above, a stage's summed cost_recorded spend is
// compared against LimitUSD on each raw trace upload — enforcement: blocking
// cancels the run, advisory (the default) audits only. See
// backend/internal/server/trace.go's checkStageBudget and
// backend/internal/budget/stagebudget.go.
//
// MaxTokens and MaxRuntime/MaxRuntimeMinutes remain DECLARED BUT UNENFORCED
// (#2328). Under the cache-aware four-bucket token sum (ADR-044 / #1349) real
// E52 runs show 43k–93k output tokens against 11M–25M cache-read tokens, so a
// max_tokens: 500000 ceiling is breached by every stage of every run before it
// does anything interesting; those numbers are calibration-pending, not
// enforcement-pending. limit_usd is the ceiling that becomes real.
type Budget struct {
	MaxTokens         int `json:"max_tokens,omitempty" yaml:"max_tokens,omitempty"`
	MaxRuntimeMinutes int `json:"max_runtime_minutes,omitempty" yaml:"max_runtime_minutes,omitempty"`
	// MaxRuntime is the workflow-v2 runtime cap as a Go duration (#2217),
	// parsed by time.ParseDuration exactly as executor.timeout,
	// verify.timeout and policy.max_stage_runtime are — the single code path
	// that makes AC-1's "one duration form throughout" literal. Zero on a
	// v0/v1 document, which spells the cap as MaxRuntimeMinutes instead.
	MaxRuntime Duration `json:"max_runtime,omitempty" yaml:"max_runtime,omitempty"`
	// LimitUSD is the workflow-v2 primary per-stage cost ceiling in USD
	// (#2217), in the same unit as PeriodicBudget.LimitUSD. Zero on a v0/v1
	// document, which has no stage-level USD ceiling.
	LimitUSD    float64           `json:"limit_usd,omitempty" yaml:"limit_usd,omitempty"`
	Enforcement BudgetEnforcement `json:"enforcement,omitempty" yaml:"enforcement,omitempty"`
}

// Runtime resolves the stage's runtime cap through a SINGLE time.ParseDuration
// code path regardless of spelling (E52.5 / #2217): the workflow-v2 Go-duration
// MaxRuntime when non-zero, else the legacy v0/v1 integer MaxRuntimeMinutes
// converted to a Duration, else zero meaning "not set". MaxRuntime already
// carries a time.ParseDuration'd value (spec.Duration decodes via
// time.ParseDuration), so its parse is byte-identical to the one
// ResolveStageTimeout reads for executor.timeout / verify.timeout /
// policy.max_stage_runtime. DECLARED BUT UNENFORCED — see the Budget doc:
// limit_usd is the enforced ceiling (#2328); the runtime cap is
// calibration-pending, so no consumer reads this yet.
func (b Budget) Runtime() time.Duration {
	if b.MaxRuntime.Duration != 0 {
		return b.MaxRuntime.Duration
	}
	if b.MaxRuntimeMinutes != 0 {
		return time.Duration(b.MaxRuntimeMinutes) * time.Minute
	}
	return 0
}

// BudgetEnforcement says whether overruns are reported (advisory) or
// blocked (blocking; v0.x).
type BudgetEnforcement string

// Budget enforcement modes per the schema.
const (
	EnforcementAdvisory BudgetEnforcement = "advisory"
	EnforcementBlocking BudgetEnforcement = "blocking"
)

// Gate is either an approval gate (humans must act) or a check gate
// (a placeholder that delegates merge-readiness to GitHub branch
// protection). v0.2 dropped the gate-level `blocking_checks` field
// (ADR-017 / #254); required CI checks are derived from branch
// protection at run-create time and snapshotted onto the run row
// (#251). The check-gate variant carries no spec-level fields and
// is effectively a no-op until #255 wires routine_change to
// `gh pr merge --auto`.
type Gate struct {
	Type GateType `json:"type" yaml:"type"`
	// Approvers is the legacy GitHub-handle role allow-list. It is a v0/v1-ONLY
	// surface: workflow-v2 removed the gate `approvers` property (E52.2 /
	// #2214), so a routed major >= 2 gate can never populate it — the
	// v2removed sweep rejects a raw `approvers` key before the typed decode
	// runs, and at major 2 an approval gate always carries Approvals (the
	// schema lists it in the branch's required set) with Approvers always nil.
	// The field is RETAINED because the Gate struct is shared across every
	// major and v0/v1 gates still carry it.
	Approvers *Approvers `json:"approvers,omitempty" yaml:"approvers,omitempty"`
	// Approvals is the forge-neutral approval predicate (E39.2 / #1707). On v0
	// and v1 it is the additive alternative to the GitHub-handle Approvers
	// allow-list — an approval gate declares EXACTLY ONE of Approvers or
	// Approvals, enforced by the schema's inner oneOf, so both-nil or both-set
	// never reaches a validated Spec, and this is nil when the gate uses the
	// legacy Approvers form. At workflow-v2 the inner oneOf is GONE (E52.2 /
	// #2214): Approvals is the SOLE predicate and is REQUIRED on an approval
	// gate, so a v2-parsed approval gate always sets Approvals and always
	// leaves Approvers nil. The re-decode into Spec uses DisallowUnknownFields,
	// so this field MUST stay in lockstep with the schema's gate
	// approval-branch `approvals` property.
	Approvals *Approvals `json:"approvals,omitempty" yaml:"approvals,omitempty"`
	SLA       string     `json:"sla,omitempty" yaml:"sla,omitempty"`
	// OperatorAgent is the per-gate delegation override (ADR-040 /
	// #1026, approval gates only — the schema rejects it on check
	// gates). When non-nil it wins wholesale over the workflow-level
	// block; resolve via Workflow.EffectiveOperatorAgent.
	//
	// As at workflow level, on a workflow-v2 document this field is
	// DERIVED from the gate's own Autonomy / Actions block rather than
	// author-declared (ADR-066 / E52.10 / #2222); v2 removed the gate
	// `operator_agent` property.
	OperatorAgent *OperatorAgent `json:"operator_agent,omitempty" yaml:"operator_agent,omitempty"`
	// Autonomy is workflow-v2's per-gate tier shorthand (ADR-066 / E52.10 /
	// #2222; approval gates only). v2-only.
	Autonomy AutonomyTier `json:"autonomy,omitempty" yaml:"autonomy,omitempty"`
	// Actions is workflow-v2's per-gate action matrix (ADR-066 / E52.10 /
	// #2222; approval gates only). v2-only. Declaring EITHER this or
	// Autonomy makes the gate supply the WHOLE block — nothing is
	// inherited from the workflow level, matching the wholesale-override
	// semantics the gate operator_agent block had.
	Actions *ActionMatrix `json:"actions,omitempty" yaml:"actions,omitempty"`
}

// GateType is approval or check.
type GateType string

// Gate types per the schema.
const (
	GateTypeApproval GateType = "approval"
	GateTypeCheck    GateType = "check"
)

// Approvers names roles whose members can satisfy the gate. Exactly
// one of AnyOf or AllOf is set; the schema enforces the mutual
// exclusion.
//
// v0/v1-ONLY surface: workflow-v2 removed the gate `approvers` allow-list and
// the top-level `roles` map it references (E52.2 / #2214), so a routed major
// >= 2 gate never populates this type — the v2removed sweep rejects the raw
// key before the typed decode. RETAINED because the shared Gate struct still
// carries it for v0/v1 gates.
type Approvers struct {
	AnyOf []string `json:"any_of,omitempty" yaml:"any_of,omitempty"`
	AllOf []string `json:"all_of,omitempty" yaml:"all_of,omitempty"`
}

// Approvals is the forge-neutral approval predicate for an approval gate
// (E39.2 / #1707) — the additive alternative to the GitHub-handle
// Approvers allow-list. It carries no repo-specific @-handle, so a gate
// can declare its approval requirement without a per-repo role map.
//
// Count is REQUIRED by the schema (integer >= 1, always explicit per
// ADR-055) so an empty `approvals: {}` is rejected as a no-op; it is a
// *int here only so the decoded value is observable and testable, never
// to model absence (a schema-valid Approvals always carries it). The
// other predicates are optional: Not excludes relationship classes
// (author / agent); MinPermission is the forge-neutral minimum
// repository permission tier (identity.Permission vocabulary, sans
// none); MemberOf is a forge-neutral org/team; Members are plain
// forge-neutral subject strings (NOT the @-prefixed GitHub member-ref).
// MinPermission and MemberOf are annotated x-intended-required in the
// schema — optional now, intended to become required in a future major.
type Approvals struct {
	Count         *int     `json:"count,omitempty" yaml:"count,omitempty"`
	Not           []string `json:"not,omitempty" yaml:"not,omitempty"`
	MinPermission string   `json:"min_permission,omitempty" yaml:"min_permission,omitempty"`
	MemberOf      string   `json:"member_of,omitempty" yaml:"member_of,omitempty"`
	Members       []string `json:"members,omitempty" yaml:"members,omitempty"`
}
