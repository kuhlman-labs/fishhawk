// Package plan parses and validates Fishhawk plan artifacts (the
// JSON output of `type: plan` workflow stages, schema standard_v1).
// The canonical schema lives at docs/spec/plan-standard-v1.schema.json;
// an embedded copy under schemas/ keeps the package self-contained at
// runtime, with the CI's schema-sync guard ensuring the two stay in
// lockstep.
//
// Two entry points:
//
//   - Validate validates raw bytes against the schema. Used by the
//     runner (E5.4) before declaring a plan-stage successful.
//   - Parse validates and returns the typed *Plan. Used by the
//     backend for rendering, persistence, and audit log writes.
//
// Semantic checks (title uniqueness within decomposition) run inside
// Parse after JSON decode. Cross-document checks against the producing
// workflow spec live at the runner / backend layer where both sides are
// available.
package plan

import (
	"fmt"
	"strings"
	"time"
)

// Plan is a parsed and schema-validated plan_version: standard_v1
// artifact. JSON tags mirror the schema; the canonical wire format
// is JSON.
type Plan struct {
	PlanVersion                string            `json:"plan_version"`
	TicketReference            TicketReference   `json:"ticket_reference"`
	GeneratedBy                GeneratedBy       `json:"generated_by"`
	Summary                    string            `json:"summary"`
	Scope                      Scope             `json:"scope"`
	Approach                   []ApproachStep    `json:"approach"`
	Verification               Verification      `json:"verification"`
	RisksAndAssumptions        []string          `json:"risks_and_assumptions,omitempty"`
	PredictedRuntimeMinutes    int               `json:"predicted_runtime_minutes"`
	PredictedRuntimeConfidence RuntimeConfidence `json:"predicted_runtime_confidence"`
	// RawPredictedRuntimeMinutes is the planner's optional PRE-calibration
	// runtime estimate (#2862): the number it arrived at BEFORE multiplying by
	// the fleet calibration factor the plan-stage calibration hint supplied.
	// PredictedRuntimeMinutes keeps its existing meaning — the CALIBRATED value
	// — so the dynamic implement kill cap and the runtime_observed calibration
	// series are unperturbed; this field carries the raw one alongside it.
	//
	// It exists because folding the factor into PredictedRuntimeMinutes DESTROYS
	// the raw estimate at the source: a raw 90 times a 0.56 fleet ratio lands at
	// ~50, the implement-budget gate sees 50 <= 60, and a required decomposition
	// dissolves with nothing in the artifact recording it was ever triggered.
	// GateRuntimeMinutes is the one place the remedy is expressed.
	//
	// Additive-optional within standard_v1; the field must exist on the struct
	// because plan.Parse strict-decodes with DisallowUnknownFields, so a
	// raw_predicted_runtime_minutes artifact would otherwise fail to decode.
	// Zero means the planner reported none (legacy plans, and any plan whose
	// prompt rendered no calibration hint), and the gate reduces to its prior
	// behavior. Equal to PredictedRuntimeMinutes is legitimate (factor 1.0), so
	// semanticCheck deliberately adds NO coupling between the two values.
	RawPredictedRuntimeMinutes int            `json:"raw_predicted_runtime_minutes,omitempty"`
	Decomposition              *Decomposition `json:"decomposition,omitempty"`
	// ModelRecommendation is the agent's optional complexity-informed
	// recommendation for which model executes the implement stage (#1013).
	// Advisory: the operator ratifies or overrides it at the plan gate, and
	// the resolved model is validated against the deployment's per-adapter
	// allowed-model set. Nil means no recommendation — the implement-model
	// resolver falls through to the spec executor.model, then the
	// deployment default.
	ModelRecommendation *ModelRecommendation `json:"model_recommendation,omitempty"`
	// SurfaceSweepExemptions carries the plan's optional machine-readable
	// declarations that a surface-sweep lockstep pattern's sibling correctly
	// needs no change in this plan (#1544) — the structured form of the prose
	// "justify why a sibling needs no change" escape hatch. The plan-gate
	// surface sweep honors a matching (pattern, sibling) entry to suppress the
	// would-be missing-sibling finding, recording the applied exemption in the
	// audit payload + plan-review evidence so a bogus reason stays reviewer-
	// challengeable. Additive-optional within standard_v1; nil/empty means the
	// plan declares none (the sweep reduces to its prior behavior). JSON tags
	// mirror the surface-sweep-exemption $def in the schema.
	SurfaceSweepExemptions []SurfaceSweepExemption `json:"surface_sweep_exemptions,omitempty"`
	// ScopeRemovals carries the plan's optional machine-readable declarations
	// that a path present in the REVISION BASE plan is deliberately dropped by
	// this revision (#2516) — the structured form of "the constraint genuinely
	// obsoletes this file". The plan-gate scope-regression sweep REFUSES an
	// undeclared narrowing (bounded in-run re-dispatch); a matching entry
	// suppresses the refusal for exactly that path, with the reason riding in
	// the plan artifact reviewers read so a bogus reason stays challengeable.
	// The refusal itself stays computed from the machine diff — a declaration
	// explains a drop, it never exempts the planner from the check. An entry
	// naming a path that was NOT dropped is a harmless no-op, so semanticCheck
	// adds no coupling (exactly as an unmatched SurfaceSweepExemption is).
	// Additive-optional within standard_v1; the field must exist on the struct
	// because plan.Parse strict-decodes with DisallowUnknownFields. JSON tags
	// mirror the scope-removal $def in the schema.
	ScopeRemovals []ScopeRemoval `json:"scope_removals,omitempty"`
	// OverCap is the planner's optional SELF-DECLARATION HINT that scope.files
	// exceeds the resolved implement-stage max_files_changed cap (#2053).
	// Additive-optional within standard_v1; the field must exist on the struct
	// because plan.Parse strict-decodes with DisallowUnknownFields, so an
	// over_cap artifact would otherwise fail to decode. HINT-ONLY: NO
	// enforcement or detection path may branch on this flag to decide whether a
	// plan is over-cap. The AUTHORITATIVE over-cap signal is the server-side
	// count-derived reject/advisory (len(scope.files) > resolved cap), which
	// never reads this field: the authoritative enforcement is the server
	// overCapSplitRejection gate in handleShipPlan (overCapByCount, which does
	// NOT read OverCap). semanticCheck deliberately enforces NO
	// over_cap ⇒ split_proposal coupling — a count-blind rejection branched on
	// this hint made plan.Parse reject an under-cap plan that merely set
	// over_cap:true, contradicting the hint-only contract (#2055 fixup). Omitted
	// (false) for a plan that declares nothing.
	OverCap bool `json:"over_cap,omitempty"`
	// SplitProposal is the plan's optional ordered-phase split (#2055, E50.3):
	// the expand->migrate->contract phase sequence a plan carries when
	// scope.files exceeds the resolved implement-stage max_files_changed cap BY
	// COUNT. A plan over the cap by count MUST carry it or the server rejects it
	// (plan_review_failed / category-B) REGARDLESS of the OverCap hint — the
	// authoritative over-cap signal is the server-derived count, not OverCap.
	// Each phase carries its own scope.files (intended at or under the cap) and
	// depends_on edges. Additive-optional within standard_v1; nil means the plan
	// declares no split. JSON tags mirror the split_proposal / split-phase $defs
	// in the schema.
	SplitProposal *SplitProposal `json:"split_proposal,omitempty"`
	// Irreducible is the plan's optional structured DECLINE-A-SPLIT declaration
	// for a compile-atomic over-cap change (#2412). It is the deliberate CONTRAST
	// to the adjacent OverCap block: OverCap is HINT-ONLY and unreadable by
	// enforcement, whereas Irreducible IS read by exactly one enforcement site —
	// server.overCapSplitRejection — and there ONLY to WIDEN acceptance (it
	// converts the count-derived over-cap hard reject into an operator-decidable
	// advisory when no split_proposal is present), never to reject. Because it can
	// only widen, it cannot become the count-blind coupling #2055's fixup removed:
	// an under-cap plan is decided over/under by the count first and never reaches
	// the Irreducible read. It NEVER suppresses the count-derived over-cap
	// advisory, and it does NOT make the change landable — the implement stage
	// re-checks max_files_changed against the real diff, so an approved irreducible
	// over-cap plan still needs a governed spec raise. Mutually exclusive with
	// SplitProposal (semanticCheck rejects the pairing). Additive-optional within
	// standard_v1; the field must exist on the struct because plan.Parse
	// strict-decodes with DisallowUnknownFields. JSON tags mirror the irreducible
	// $def in the schema.
	Irreducible *Irreducible `json:"irreducible,omitempty"`
	// NewArchitecturalDecision is the planner's optional declaration that this
	// plan sets NEW architectural direction (E78.4 / #3748): a new component
	// boundary, persistence shape, protocol or wire contract, trust boundary, or
	// a departure from a cited ADR. As with Irreducible, PRESENCE is the
	// declaration. Unlike Irreducible, NO enforcement site reads it: it is read
	// only by the plan-gate advisory pass (server.runPlanWarnings), which surfaces
	// it to the captain as one plan_warnings advisory, and by the review and
	// revision-base renders. Additive-optional within standard_v1; the field must
	// exist on the struct because plan.Parse strict-decodes with
	// DisallowUnknownFields. JSON tags mirror the new-architectural-decision $def
	// in the schema.
	NewArchitecturalDecision *NewArchitecturalDecision `json:"new_architectural_decision,omitempty"`
	// Delivery is the plan's optional delivery declaration (E83.52 / #4085):
	// DeliveryPartial declares that the approved plan deliberately delivers only
	// a slice of the triggering issue, so the PR references the issue with
	// `Refs #N` instead of `Closes #N` and Fishhawk posts RemainingScope on the
	// issue at merge. Empty (absent) and DeliveryFull both mean a full delivery.
	// Read it through IsPartialDelivery, never by comparing the string.
	// Additive-optional within standard_v1; the field must exist on the struct
	// because plan.Parse strict-decodes with DisallowUnknownFields.
	Delivery string `json:"delivery,omitempty"`
	// RemainingScope is the short statement of what the triggering issue still
	// needs after a partial delivery (E83.52 / #4085). The schema's root if/then
	// requires it when Delivery is DeliveryPartial; checkDelivery, run by both
	// semanticCheck (Parse) and Validate (the plan-upload path), rejects a
	// whitespace-only value and any value paired with an absent or full
	// Delivery. Additive-optional within standard_v1.
	RemainingScope string `json:"remaining_scope,omitempty"`
	// Counterfactuals are the plan's optional runner-executed counterfactuals
	// (E85.3 / #4143): for each entry the implement runner mutates ControlPath
	// in a scratch clone of the verified head, runs the named Go tests, and
	// records whether they went RED. checkCounterfactuals, run by both
	// semanticCheck (Parse) and Validate (the plan-upload path), enforces the
	// rules the schema cannot express, including the MaxCounterfactuals cap (the
	// schema carries no maxItems: an unsupported keyword would reach every plan
	// stage's structured-output schema). Additive-optional within standard_v1;
	// the field must exist on the struct because plan.Parse strict-decodes with
	// DisallowUnknownFields. JSON tags mirror the counterfactual $def.
	Counterfactuals []Counterfactual `json:"counterfactuals,omitempty"`
}

// MaxCounterfactuals is the most entries Plan.Counterfactuals may carry (E85.3
// / #4143). It bounds the runner's counterfactual phase (each entry is a
// baseline plus a mutated go test run). Enforced by checkCounterfactuals, not
// by a schema maxItems.
const MaxCounterfactuals = 8

// CounterfactualExpectRed is the only defined Counterfactual.Expect value: the
// named tests must FAIL with the control mutated.
const CounterfactualExpectRed = "red"

// Counterfactual is one entry in Plan.Counterfactuals (E85.3 / #4143): mutate
// the production control at ControlPath and expect Tests to go RED. Every
// member is required by the schema, so none carries omitempty and a
// re-marshalled plan keeps them all. JSON tags mirror the counterfactual $def.
type Counterfactual struct {
	ControlPath string                 `json:"control_path"`
	Mutation    CounterfactualMutation `json:"mutation"`
	Tests       CounterfactualTests    `json:"tests"`
	Expect      string                 `json:"expect"`
}

// CounterfactualMutation is how a Counterfactual mutates its control: exactly
// one of Find+Replace or Patch (enforced by checkCounterfactuals). Replace is a
// pointer so an ABSENT replace (a malformed find-only mutation) is
// distinguishable from an EMPTY one (a deletion of the match); a non-nil
// pointer to "" survives omitempty, so a re-marshalled deletion keeps its key.
// JSON tags mirror the counterfactual-mutation $def.
type CounterfactualMutation struct {
	Find    string  `json:"find,omitempty"`
	Replace *string `json:"replace,omitempty"`
	Patch   string  `json:"patch,omitempty"`
}

// CounterfactualTests names the Go tests a Counterfactual runs: Run is the go
// test -run selector and Package the repo-relative package path. JSON tags
// mirror the counterfactual-tests $def.
type CounterfactualTests struct {
	Run     string `json:"run"`
	Package string `json:"package"`
}

// Delivery values for Plan.Delivery (E83.52 / #4085). An absent delivery is a
// full delivery.
const (
	DeliveryFull    = "full"
	DeliveryPartial = "partial"
)

// IsPartialDelivery reports whether the plan declares a PARTIAL delivery of its
// triggering issue (E83.52 / #4085). It is the ONE shared definition every
// consumer reads (the PR-body producers, the ship-time closing-reference guard,
// the merge-time remaining-scope comment, the plan-gate advisory and the issue
// anchor), so they cannot disagree about which plans keep the issue open. A nil
// receiver is not partial.
//
// It deliberately does NOT require a non-blank RemainingScope: consumers decode
// the artifact with json.Unmarshal and skip semanticCheck, and reading a
// malformed declaration as partial keeps the issue open, which is the safe
// direction. Each consumer renders a blank RemainingScope on its own terms.
func (p *Plan) IsPartialDelivery() bool {
	return p != nil && p.Delivery == DeliveryPartial
}

// CarriesDecompositionAndSplit reports whether the plan carries BOTH a
// decomposition with at least one sub-plan AND a split_proposal with at least
// one phase (#5392). The two are mutually exclusive: a decomposition fans ONE
// run's implement stage out into slices, while a split_proposal files each phase
// as its own issue and makes the orchestrator skip the fan-out. A plan carrying
// both passed the budget gate on the decomposition's credit and then ran whole,
// over the cap, with no override.
//
// This is the ONE shared predicate behind every layer that refuses the pairing:
// the plan.Parse semantic rule (checkDecompositionSplitExclusive), the
// plan-upload guard (CheckDecompositionSplitExclusive) and the approval-time
// classifier, so the layers cannot drift. The len() guards mirror the
// orchestrator's fanoutIfDecomposed: an empty phases array files nothing and
// does not suppress fan-out (TestFanout_EmptySplitProposalStillFansOut), so a
// plan with an empty split_proposal is not refused here. A nil receiver reports
// false.
func (p *Plan) CarriesDecompositionAndSplit() bool {
	return p != nil &&
		p.Decomposition != nil && len(p.Decomposition.SubPlans) > 0 &&
		p.SplitProposal != nil && len(p.SplitProposal.Phases) > 0
}

// GateRuntimeMinutes returns the runtime estimate the implement-budget gate must
// evaluate: max(PredictedRuntimeMinutes, RawPredictedRuntimeMinutes) (#2862).
//
// This is the ONE place the structure-ADDING-direction rule is expressed, so the
// gate and any future consumer cannot disagree about which number decides. The
// rule: a calibration factor BELOW 1.0 shrinks PredictedRuntimeMinutes, and
// taking the maximum keeps the raw estimate in charge, so calibration can never
// pull a plan under the budget and dissolve a decomposition requirement. A
// factor ABOVE 1.0 grows PredictedRuntimeMinutes past the raw one, and the
// maximum lets it — calibration is still free to DEMAND more structure.
//
// A zero or absent RawPredictedRuntimeMinutes (a legacy plan, or one whose
// prompt rendered no calibration hint) returns PredictedRuntimeMinutes
// unchanged: exact legacy behavior, no gate movement.
func (p *Plan) GateRuntimeMinutes() int {
	if p.RawPredictedRuntimeMinutes > p.PredictedRuntimeMinutes {
		return p.RawPredictedRuntimeMinutes
	}
	return p.PredictedRuntimeMinutes
}

// SplitProposal is the plan's optional ordered-phase split (#2055, E50.3): the
// Rationale for splitting and the ordered Phases (shaped expand->migrate->
// contract for compile-atomic changes). Carried when scope.files exceeds the
// resolved implement-stage cap by count. JSON tags mirror the split_proposal
// $def in the schema.
type SplitProposal struct {
	Rationale string       `json:"rationale"`
	Phases    []SplitPhase `json:"phases"`
}

// SplitPhase is one phase within a SplitProposal. Each phase declares its own
// non-empty Scope.Files (intended at or under the resolved implement-stage cap
// so the phase ships as its own within-cap plan) and DependsOn edges (0-based
// indices of sibling phases it depends on, mirroring SubPlanSummary.DependsOn).
// JSON tags mirror the split-phase $def in the schema.
type SplitPhase struct {
	Title     string `json:"title"`
	ScopeHint string `json:"scope_hint,omitempty"`
	// Scope is the phase's own file list. Non-nil and non-empty is enforced by
	// semanticCheck when a SplitProposal is present.
	Scope *Scope `json:"scope,omitempty"`
	// DependsOn lists the 0-based indices of sibling phases this phase depends
	// on within the same SplitProposal. Validated by semanticCheck (in-range,
	// non-negative, non-self, acyclic) reusing the Waves Kahn sort. Omitted/
	// empty means no dependency.
	DependsOn []int `json:"depends_on,omitempty"`
}

// Irreducible is the plan's optional structured DECLINE-A-SPLIT declaration
// (#2412): a compile-atomic over-cap change the planner cannot phase into
// independently-landable at-or-under-cap commits. Rationale is required and
// non-blank (why the change is atomic); AtomicityBasis optionally names the
// language/toolchain rule (e.g. Go requiring a method's receiver base type in
// the method's own package). JSON tags mirror the irreducible $def in the
// schema.
type Irreducible struct {
	Rationale      string `json:"rationale"`
	AtomicityBasis string `json:"atomicity_basis,omitempty"`
}

// Declared reports whether the receiver is a WELL-FORMED irreducible
// declaration: non-nil AND carrying a non-whitespace Rationale. It is the ONE
// shared definition of a valid declaration so every consumer (the plan-gate
// reject relaxation, the plan-gate advisory, the planner prompt) agrees — a nil
// receiver or a whitespace-only rationale is not a declaration. The schema's
// minLength:1 admits a single space, so this trims before deciding; the
// semantic validator (checkIrreducible) rejects the whitespace-only case
// outright, but Declared stays defensive because it is called from enforcement
// paths that consume a plan without re-running semanticCheck.
func (i *Irreducible) Declared() bool {
	return i != nil && strings.TrimSpace(i.Rationale) != ""
}

// NewArchitecturalDecision is the planner's optional new-architectural-decision
// declaration (E78.4 / #3748). Rationale says why the plan sets new direction,
// RelatedADRs names the ADRs it relates to or departs from (an EMPTY slice means
// no existing ADR covers it), and DecisionSummary is ONE line naming the
// direction. RelatedADRs deliberately carries NO omitempty: the schema REQUIRES
// the key, so a re-marshalled plan (the revise_plan revision base is
// json.MarshalIndent of the typed Plan) must keep `[]` rather than drop the key.
// A decoded `[]` is a non-nil empty slice and re-marshals as `[]`. JSON tags
// mirror the new-architectural-decision $def in the schema.
type NewArchitecturalDecision struct {
	Rationale       string   `json:"rationale"`
	RelatedADRs     []string `json:"related_adrs"`
	DecisionSummary string   `json:"decision_summary"`
}

// Declared reports whether the receiver is a WELL-FORMED new-architectural-
// decision declaration: non-nil, a non-whitespace Rationale, a non-whitespace
// DecisionSummary, and every RelatedADRs entry non-whitespace. It is the ONE
// shared definition of a valid declaration, matching the semantic validator
// (checkNewArchitecturalDecision) field for field, so every consumer (the
// plan-gate advisory, the plan-review render, the revision-base digest) agrees.
// The schema's minLength:1 admits a single space, so this trims before
// deciding. It stays defensive because server.runPlanWarnings decodes the plan
// with json.Unmarshal and never re-runs semanticCheck.
func (d *NewArchitecturalDecision) Declared() bool {
	if d == nil || strings.TrimSpace(d.Rationale) == "" || strings.TrimSpace(d.DecisionSummary) == "" {
		return false
	}
	for _, id := range d.RelatedADRs {
		if strings.TrimSpace(id) == "" {
			return false
		}
	}
	return true
}

// SurfaceSweepExemption is one entry in Plan.SurfaceSweepExemptions (#1544):
// a declaration that the named surface-sweep lockstep Pattern's named Sibling
// correctly needs no change in this plan, with the Reason surfaced to plan
// reviewers as a challengeable justification. Pattern is the pattern's human
// label (as surfaced in the plan-gate surface-coupling sibling map); Sibling
// is the repo-relative sibling path; Reason is why it needs no change.
type SurfaceSweepExemption struct {
	Pattern string `json:"pattern"`
	Sibling string `json:"sibling"`
	Reason  string `json:"reason"`
}

// ScopeRemoval is one entry in Plan.ScopeRemovals (#2516): a declaration that
// the named Path, present in the revision base plan's scope, is deliberately
// dropped by this revision, with the Reason surfaced to plan reviewers as a
// challengeable justification. Path is the repo-relative path; Reason is why
// the revision constraint genuinely obsoletes it.
type ScopeRemoval struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// ModelRecommendation is the agent's optional recommendation for the
// implement-stage model, keyed to its complexity assessment (#1013). It
// is one rung of the implement-model resolution ladder (deployment
// default < spec executor.model < plan model_recommendation < operator
// gate decision); the operator ratifies or overrides it at the approval
// gate. JSON tags mirror the model-recommendation $def in the schema.
type ModelRecommendation struct {
	ImplementModel     string     `json:"implement_model"`
	Rationale          string     `json:"rationale"`
	ComplexityAssessed Complexity `json:"complexity_assessed"`
}

// Complexity is the agent's assessment of a change's complexity, drawn
// from a closed set. It informs the model recommendation and is stamped
// onto calibration history.
type Complexity string

// Complexity levels per the schema.
const (
	ComplexityLow    Complexity = "low"
	ComplexityMedium Complexity = "medium"
	ComplexityHigh   Complexity = "high"
)

// KindClarificationRequest is the top-level discriminator value carried
// by a clarification_request artifact. A plan artifact has no "kind"
// field (it carries plan_version), so the two are routed apart before
// validation without touching the frozen plan schema.
const KindClarificationRequest = "clarification_request"

// ArtifactKind identifies which plan-stage artifact a document is, as
// determined by the top-level discriminator. The plan artifact is the
// default (it predates the discriminator and carries plan_version).
type ArtifactKind string

// Artifact kinds produced by the plan stage.
const (
	ArtifactKindPlan                 ArtifactKind = "plan"
	ArtifactKindClarificationRequest ArtifactKind = "clarification_request"
	// ArtifactKindGroomingReport is the grooming_report sibling (#2235,
	// ADR-065 §3): the proposal a `plan`-typed PROPOSE stage emits when it
	// grooms a backlog slice instead of planning a code change.
	ArtifactKindGroomingReport ArtifactKind = "grooming_report"
	// ArtifactKindUpkeepReport is the upkeep_report sibling (#3921, E79): the
	// maintenance findings a `plan`-typed PROPOSE stage declaring
	// `produces: upkeep_report` emits instead of a plan.
	ArtifactKindUpkeepReport ArtifactKind = "upkeep_report"
	// ArtifactKindCommsReport is the comms_report sibling (#4015, E81.5): the
	// draft issues a `plan`-typed PROPOSE stage declaring
	// `produces: comms_report` emits after reading the gathered user reports.
	ArtifactKindCommsReport ArtifactKind = "comms_report"
)

// AllArtifactKinds returns every ArtifactKind the plan stage can produce.
//
// EVERY ArtifactKind const declared in this package MUST appear here. This is
// not a convenience list: it is the enumeration the cross-sibling settle table
// test drives (backend/internal/server: TestShipPlan_EverySiblingSettlesItsStage),
// so a new plan-stage sibling cannot land without declaring the stage state its
// ingest settles to. The guard behind that promise is
// TestAllArtifactKinds_EnumeratesEveryDeclaredConst, which parses this
// package's OWN non-test source and fails when a declared ArtifactKind const is
// absent here (or a member here has no declaring const) — so the two cannot
// silently drift, even if a future kind is declared in a different file of this
// package (#2837).
func AllArtifactKinds() []ArtifactKind {
	return []ArtifactKind{
		ArtifactKindPlan,
		ArtifactKindClarificationRequest,
		ArtifactKindGroomingReport,
		ArtifactKindUpkeepReport,
		ArtifactKindCommsReport,
	}
}

// ClarificationRequest is a parsed and schema-validated clarification_request
// artifact — the additive standard_v1 sibling the plan stage emits when an
// issue is not yet plannable (lacks a non-derivable fact or needs an operator
// decision). JSON tags mirror clarification-request-v1.schema.json.
type ClarificationRequest struct {
	Kind            string                  `json:"kind"`
	TicketReference TicketReference         `json:"ticket_reference"`
	GeneratedBy     GeneratedBy             `json:"generated_by"`
	Summary         string                  `json:"summary"`
	Questions       []ClarificationQuestion `json:"questions"`
}

// ClarificationQuestion is one parked question within a ClarificationRequest.
// IDs must be unique within Questions — operator answers are keyed by ID on
// resume, so a duplicate is ambiguous.
type ClarificationQuestion struct {
	ID                 string `json:"id"`
	Question           string `json:"question"`
	WhatICanInfer      string `json:"what_i_can_infer,omitempty"`
	RecommendedDefault string `json:"recommended_default"`
	Tradeoffs          string `json:"tradeoffs"`
}

// RuntimeConfidence is the agent's confidence level in a runtime estimate.
type RuntimeConfidence string

// Runtime confidence levels per the schema.
const (
	RuntimeConfidenceLow    RuntimeConfidence = "low"
	RuntimeConfidenceMedium RuntimeConfidence = "medium"
	RuntimeConfidenceHigh   RuntimeConfidence = "high"
)

// SubPlanSummary describes one sub-plan within a Decomposition.
type SubPlanSummary struct {
	Title     string `json:"title"`
	ScopeHint string `json:"scope_hint"`
	// Scope is the optional per-sub-plan file list. When set, the
	// decomposition fan-out child for this sub-plan bounds its run scope
	// (scope_handoff + scope-drift) to these files instead of the parent
	// plan's full scope.files. Nil means inherit the parent plan's full
	// scope.
	Scope                      *Scope            `json:"scope,omitempty"`
	PredictedRuntimeMinutes    int               `json:"predicted_runtime_minutes"`
	PredictedRuntimeConfidence RuntimeConfidence `json:"predicted_runtime_confidence"`
	// ModelRecommendation is this sub-plan's optional per-child model
	// recommendation (#1013). When set, the decomposition child minted for
	// this sub-plan resolves it through the same chokepoint as a top-level
	// recommendation. Nil means the child has no per-slice recommendation.
	ModelRecommendation *ModelRecommendation `json:"model_recommendation,omitempty"`
	// DependsOn lists the 0-based indices of sibling sub_plans this slice
	// depends on within the same Decomposition (#1258). Waves consumes it to
	// derive the topological dispatch order: a slice runs only after every
	// slice it depends on has completed. Omitted/empty means no dependency —
	// the slice is eligible in the first wave. Validated by Waves (wired into
	// semanticCheck): out-of-range, negative, self, or cyclic indices are
	// rejected at the plan gate.
	DependsOn []int `json:"depends_on,omitempty"`
}

// Decomposition holds the rationale and sub-plan summaries when
// the agent's runtime estimate exceeds the implement-stage budget.
// Stored in the audit log but not acted upon until D3/D4.
type Decomposition struct {
	Rationale string           `json:"rationale"`
	SubPlans  []SubPlanSummary `json:"sub_plans"`
}

// Waves derives the topological dispatch order for a decomposition's
// sub_plans from their depends_on edges (#1258), returning ordered waves of
// 0-based sub-plan indices. Wave 0 holds every slice with no unsatisfied
// dependency; each subsequent wave holds the slices whose dependencies all
// appeared in an earlier wave. Within a wave, indices are emitted in
// ascending order for deterministic output. A decomposition with no
// depends_on anywhere collapses to a single wave [[0,1,...,n-1]]
// (back-compat). It is a pure Kahn topological sort with no side effects;
// no downstream dispatch consumes the result yet (slice B, #1278).
//
// Waves fails loud rather than silently dropping a slice:
//   - a depends_on index outside [0, len(sub_plans)) (out-of-range or negative);
//   - a slice depending on itself (self-dependency);
//   - a dependency cycle that leaves some slices unplaceable.
//
// A nil decomposition or one with no sub_plans returns (nil, nil).
func Waves(d *Decomposition) ([][]int, error) {
	if d == nil || len(d.SubPlans) == 0 {
		return nil, nil
	}
	dependsOn := make([][]int, len(d.SubPlans))
	for i, sp := range d.SubPlans {
		dependsOn[i] = sp.DependsOn
	}
	return wavesFromDependsOn(dependsOn, "sub_plan")
}

// wavesFromDependsOn is the shared Kahn topological sort behind Waves (#1258)
// and the split_proposal phase DAG check (#2055). dependsOn[i] holds node i's
// 0-based dependency indices; label names the node kind in error messages
// ("sub_plan" / "phase"). It validates every edge (in-range, non-negative,
// non-self) before layering so a malformed index is reported as such rather
// than masquerading as a cycle, then returns ordered waves of node indices
// (wave 0 = every node with no unsatisfied dependency; within a wave indices
// are ascending for deterministic output). A dependency cycle that leaves some
// nodes unplaceable is a hard error. A zero-length input returns (nil, nil).
func wavesFromDependsOn(dependsOn [][]int, label string) ([][]int, error) {
	n := len(dependsOn)
	if n == 0 {
		return nil, nil
	}

	// Validate every edge before layering so a malformed index is reported
	// as such rather than masquerading as a cycle.
	for i, deps := range dependsOn {
		for _, dep := range deps {
			if dep < 0 || dep >= n {
				return nil, fmt.Errorf("%s %d depends_on index %d out of range [0,%d)", label, i, dep, n)
			}
			if dep == i {
				return nil, fmt.Errorf("%s %d depends_on itself (index %d)", label, i, dep)
			}
		}
	}

	// Kahn layering: a node joins a wave once every node it depends on has
	// been placed in an earlier wave. Iterating i ascending keeps each wave
	// (and the cycle report below) in ascending index order.
	placed := make([]bool, n)
	remaining := n
	var waves [][]int
	for remaining > 0 {
		var wave []int
		for i := 0; i < n; i++ {
			if placed[i] {
				continue
			}
			ready := true
			for _, dep := range dependsOn[i] {
				if !placed[dep] {
					ready = false
					break
				}
			}
			if ready {
				wave = append(wave, i)
			}
		}
		if len(wave) == 0 {
			// No node became ready this pass: every unplaced node sits on a
			// dependency cycle.
			var stuck []int
			for i := 0; i < n; i++ {
				if !placed[i] {
					stuck = append(stuck, i)
				}
			}
			return nil, fmt.Errorf("dependency cycle among %ss %v", label, stuck)
		}
		for _, i := range wave {
			placed[i] = true
		}
		remaining -= len(wave)
		waves = append(waves, wave)
	}
	return waves, nil
}

// TicketReference identifies the originating ticket. v0 closed set:
// type = "github_issue".
type TicketReference struct {
	Type TicketType `json:"type"`
	URL  string     `json:"url"`
	ID   string     `json:"id"`
}

// TicketType is the ticket-tracker enum.
type TicketType string

// Ticket types per the schema.
const (
	TicketTypeGitHubIssue TicketType = "github_issue"
)

// GeneratedBy identifies the agent + model + wall-clock time of plan
// generation. Recorded in the audit log alongside the trace.
type GeneratedBy struct {
	Agent     string    `json:"agent"`
	Model     string    `json:"model"`
	Version   string    `json:"version,omitempty"`
	Timestamp time.Time `json:"timestamp"`
}

// Scope lists the files the agent intends to touch. The runner's
// post-hoc constraint check (E5.5) compares this to the actual diff
// and against the stage's forbidden_paths / allowed_paths.
type Scope struct {
	Files                 []ScopeFile `json:"files"`
	EstimatedLinesChanged int         `json:"estimated_lines_changed,omitempty"`
}

// ScopeFile is one entry in Scope.Files.
type ScopeFile struct {
	Path      string        `json:"path"`
	Operation FileOperation `json:"operation"`
}

// FileOperation enumerates the per-file intent.
type FileOperation string

// File operations per the schema.
const (
	FileOpCreate FileOperation = "create"
	FileOpModify FileOperation = "modify"
	FileOpDelete FileOperation = "delete"
)

// ApproachStep is one entry in Plan.Approach. Steps are 1-indexed.
type ApproachStep struct {
	Step        int    `json:"step"`
	Description string `json:"description"`
}

// Verification describes how the change will be tested and rolled
// back if needed.
type Verification struct {
	TestStrategy string `json:"test_strategy"`
	RollbackPlan string `json:"rollback_plan"`
	// AcceptanceCriteria is the optional structured acceptance-criteria
	// contract (ADR-049 #3, E31 wave 0). Additive-optional within
	// standard_v1; annotated x-intended-required in the schema to signal a
	// future required-promotion soak. Nil/empty means the plan predates the
	// typed contract (older plans validate unchanged).
	AcceptanceCriteria []AcceptanceCriterion `json:"acceptance_criteria,omitempty"`
	// OutOfScope lists what the change deliberately does NOT cover, so
	// reviewers and downstream acceptance don't treat an omission as a gap.
	OutOfScope []string `json:"out_of_scope,omitempty"`
	// AcceptanceSurface is the plan's explicit declaration about the
	// operator-observable surface the change exposes (E72.1 / #3325). The
	// schema enumerates exactly ONE value, AcceptanceSurfaceValueNone: the
	// change has no HTTP route/response, MCP tool result, CLI exit/stderr/
	// stdout, rendered prompt, or persisted audit row an acceptance agent
	// could observe. When set, the plan gate records an
	// acceptance_stage_omitted audit row and then omits the run's acceptance
	// stage at approval instead of minting a not_validated short-circuit, and
	// the moot all_criteria_skip_expected advisory is suppressed.
	// semanticCheck rejects it alongside ANY drivable criterion — a drivable
	// criterion needs no declaration, its verify_hint names the surface.
	// Observable-surface values are deliberately NOT enumerated for that same
	// reason. Additive-optional within standard_v1; empty means undeclared.
	AcceptanceSurface string `json:"acceptance_surface,omitempty"`
}

// AcceptanceSurfaceValueNone is the sole legal Verification.AcceptanceSurface
// value: the plan declares that no operator-observable surface exists
// (E72.1 / #3325). The schema enum constrains the wire value, so
// DeclaresNoAcceptanceSurface compares exactly — no trimming, no casing.
const AcceptanceSurfaceValueNone = "none"

// DeclaresNoAcceptanceSurface reports whether a plan's verification declares
// acceptance_surface: none. It is the single predicate the plan gate's
// acceptance-stage omission hook, the acceptance pre-check headline, and the
// all_criteria_skip_expected suppression dispatch through, so the three agree
// by construction. Exact match only: the schema enum already constrains the
// value, and a decoded struct built in-process with a variant spelling is a
// caller bug this predicate must not paper over.
func DeclaresNoAcceptanceSurface(v Verification) bool {
	return v.AcceptanceSurface == AcceptanceSurfaceValueNone
}

// AcceptanceCriterion is one entry in Verification.AcceptanceCriteria. Its
// ID is the unique join key threaded across plan → acceptance execution →
// evidence → triage → feedback; semanticCheck enforces uniqueness within a
// plan. JSON tags mirror the acceptance-criterion $def in the schema.
type AcceptanceCriterion struct {
	// ID is the slug join key — unique within a plan's acceptance_criteria —
	// tying this criterion to its downstream execution, evidence, triage, and
	// feedback records.
	ID        string          `json:"id"`
	Statement string          `json:"statement"`
	Source    CriterionSource `json:"source"`
	SourceRef string          `json:"source_ref,omitempty"`
	Rationale string          `json:"rationale,omitempty"`
	// Blocking is a pointer so an omitted value (nil) is distinguishable from
	// an explicit false; consumers apply the schema default (true) when nil.
	Blocking      *bool    `json:"blocking,omitempty"`
	VerifyHint    string   `json:"verify_hint,omitempty"`
	Preconditions []string `json:"preconditions,omitempty"`
	// SkipExpected marks a criterion the acceptance agent cannot validate
	// against the localhost preview (its trigger needs an external event the
	// default-deny egress sandbox cannot produce). When true, ExpectationBasis
	// is required (enforced by the schema's presence-aware if/then). A plan
	// whose every criterion is so marked short-circuits acceptance dispatch to
	// an AcceptanceVerdictNotValidated verdict (basis
	// AcceptanceBasisAllSkipWithBasis), NEVER a passed one (#2347): the
	// short-circuit spawns no runner and verifies ZERO criteria, so the run is
	// merge-eligible but is NOT a validated pass. Additive-optional (#1748).
	SkipExpected bool `json:"skip_expected,omitempty"`
	// ExpectationBasis cites where the criterion's expectation is actually
	// validated (e.g. the integration/e2e test with a fake). Required when
	// SkipExpected is true.
	ExpectationBasis string `json:"expectation_basis,omitempty"`
	// RequiresLiveValidation marks a criterion whose TRUE verification needs a
	// LIVE forge/deploy/external target the default-deny sandbox lacks (not
	// merely an external trigger event, which SkipExpected covers). When true,
	// the criterion should ALSO be SkipExpected with an ExpectationBasis so
	// acceptance short-circuits via all-skip-with-basis; on plan approval the
	// system auto-files-or-links an operator-validation walk so the live check
	// is tracked rather than shipped silently unvalidated. Additive-optional
	// (#2045); LiveValidationCriteria selects the marked subset.
	RequiresLiveValidation bool `json:"requires_live_validation,omitempty"`
}

// CriterionSource is the provenance of an acceptance criterion, drawn from a
// closed set: explicit (stated in the ticket/spec) or inferred (derived by
// the agent, which requires a rationale per the schema conditional).
type CriterionSource string

// Criterion provenance values per the schema.
const (
	CriterionSourceExplicit CriterionSource = "explicit"
	CriterionSourceInferred CriterionSource = "inferred"
)
