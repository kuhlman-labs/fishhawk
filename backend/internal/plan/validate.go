package plan

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"golang.org/x/text/language"
	"golang.org/x/text/message"
)

//go:embed schemas/plan-standard-v1.schema.json schemas/clarification-request-v1.schema.json schemas/grooming-report-v1.schema.json schemas/upkeep-report-v1.schema.json schemas/comms-report-v1.schema.json
var schemaFS embed.FS

// compiledSchema is the JSON Schema used by Validate / Parse. Compiled
// once at package init; if the embedded schema is malformed we want
// to crash loudly at process start, not on the first call.
var compiledSchema = mustCompileSchema()

// compiledClarificationSchema is the JSON Schema for the clarification_request
// sibling artifact, compiled once at init for the same fail-loud reason.
var compiledClarificationSchema = mustCompileNamedSchema("schemas/clarification-request-v1.schema.json", "clarification-request-v1.schema.json")

// compiledGroomingReportSchema is the JSON Schema for the grooming_report
// sibling artifact (#2235), compiled once at init for the same fail-loud reason.
var compiledGroomingReportSchema = mustCompileNamedSchema("schemas/grooming-report-v1.schema.json", "grooming-report-v1.schema.json")

// compiledUpkeepReportSchema is the JSON Schema for the upkeep_report sibling
// artifact (#3921), compiled once at init for the same fail-loud reason.
var compiledUpkeepReportSchema = mustCompileNamedSchema("schemas/upkeep-report-v1.schema.json", "upkeep-report-v1.schema.json")

// compiledCommsReportSchema is the JSON Schema for the comms_report sibling
// artifact (#4015), compiled once at init for the same fail-loud reason.
var compiledCommsReportSchema = mustCompileNamedSchema("schemas/comms-report-v1.schema.json", "comms-report-v1.schema.json")

// embeddedSchemaHash is the hex-encoded SHA-256 of the canonical JSON
// bytes of the embedded plan-standard-v1 schema. Computed once at init
// so /healthz can serve it cheaply.
var embeddedSchemaHash = computeSchemaHash()

// embeddedGroomingReportSchemaHash is the hex-encoded SHA-256 of the canonical
// JSON bytes of the embedded grooming-report-v1 schema, computed once at init
// so /healthz can advertise it cheaply alongside the plan schema hash (the
// AGENTS.md schema-change checklist step 3).
var embeddedGroomingReportSchemaHash = computeNamedSchemaHash("schemas/grooming-report-v1.schema.json")

// embeddedUpkeepReportSchemaHash is the hex-encoded SHA-256 of the canonical
// JSON bytes of the embedded upkeep-report-v1 schema (#3921), computed once at
// init. The /healthz advert is #3923's.
var embeddedUpkeepReportSchemaHash = computeNamedSchemaHash("schemas/upkeep-report-v1.schema.json")

// embeddedCommsReportSchemaHash is the hex-encoded SHA-256 of the canonical
// JSON bytes of the embedded comms-report-v1 schema (#4015), computed once at
// init. The /healthz advert is phase 6's (#4016).
var embeddedCommsReportSchemaHash = computeNamedSchemaHash("schemas/comms-report-v1.schema.json")

func computeSchemaHash() string {
	return computeNamedSchemaHash("schemas/plan-standard-v1.schema.json")
}

// computeNamedSchemaHash canonicalizes and hashes one embedded schema. Panics
// on any failure so a malformed embedded schema crashes at process start rather
// than serving a wrong hash.
func computeNamedSchemaHash(path string) string {
	data, err := schemaFS.ReadFile(path)
	if err != nil {
		panic(fmt.Sprintf("plan: read embedded schema for hash %s: %v", path, err))
	}
	var raw any
	if err := json.Unmarshal(data, &raw); err != nil {
		panic(fmt.Sprintf("plan: parse embedded schema for hash %s: %v", path, err))
	}
	canonical, err := json.Marshal(raw)
	if err != nil {
		panic(fmt.Sprintf("plan: re-marshal embedded schema for hash %s: %v", path, err))
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:])
}

// EmbeddedSchemaHash returns the hex-encoded SHA-256 of the canonical JSON
// bytes of the embedded plan-standard-v1 schema. Callers use this to detect
// schema drift between the backend and runner at startup.
func EmbeddedSchemaHash() string { return embeddedSchemaHash }

// EmbeddedGroomingReportSchemaHash returns the hex-encoded SHA-256 of the
// canonical JSON bytes of the embedded grooming-report-v1 schema (#2235).
// Advertised by /healthz so a runner writing grooming reports can detect
// schema drift against the backend that validates them.
func EmbeddedGroomingReportSchemaHash() string { return embeddedGroomingReportSchemaHash }

// EmbeddedUpkeepReportSchemaHash returns the hex-encoded SHA-256 of the
// canonical JSON bytes of the embedded upkeep-report-v1 schema (#3921).
func EmbeddedUpkeepReportSchemaHash() string { return embeddedUpkeepReportSchemaHash }

// EmbeddedCommsReportSchemaHash returns the hex-encoded SHA-256 of the
// canonical JSON bytes of the embedded comms-report-v1 schema (#4015).
func EmbeddedCommsReportSchemaHash() string { return embeddedCommsReportSchemaHash }

// expensiveTestRuntimeThreshold is the minimum predicted_runtime_minutes
// value that suppresses the expensive-test-strategy advisory warning.
// Claiming a full-repo race run finishes in under 20 minutes is suspicious.
const expensiveTestRuntimeThreshold = 20

// expensiveCountRe matches -count N and -count=N flag forms in a test strategy string.
var expensiveCountRe = regexp.MustCompile(`(?i)-count[= ](\d+)`)

func mustCompileSchema() *jsonschema.Schema {
	return mustCompileNamedSchema("schemas/plan-standard-v1.schema.json", "plan-standard-v1.schema.json")
}

// mustCompileNamedSchema reads, registers, and compiles an embedded schema
// under the given path, registered to the compiler under resourceName.
// Panics on any failure so a malformed embedded schema crashes at process
// start rather than on first use.
func mustCompileNamedSchema(path, resourceName string) *jsonschema.Schema {
	data, err := schemaFS.ReadFile(path)
	if err != nil {
		panic(fmt.Sprintf("plan: read embedded schema %s: %v", path, err))
	}
	var raw any
	if err := json.Unmarshal(data, &raw); err != nil {
		panic(fmt.Sprintf("plan: parse embedded schema %s: %v", path, err))
	}
	c := jsonschema.NewCompiler()
	if err := c.AddResource(resourceName, raw); err != nil {
		panic(fmt.Sprintf("plan: register embedded schema %s: %v", path, err))
	}
	s, err := c.Compile(resourceName)
	if err != nil {
		panic(fmt.Sprintf("plan: compile embedded schema %s: %v", path, err))
	}
	return s
}

// Validate validates plan bytes against the standard_v1 schema plus TWO
// semantic rules: the delivery / remaining_scope coupling (checkDelivery,
// E83.52 / #4085) and the counterfactuals rules (checkCounterfactuals, E85.3 /
// #4143). The returned error is *ParseError (malformed JSON), *SchemaError
// (schema violation, or a counterfactuals rule) or *SemanticError (the
// delivery rule). Use errors.As to distinguish.
//
// Both rules live here, not only in semanticCheck, because the plan-upload
// path (handleShipPlan) validates through Validate and never reaches
// plan.Parse: without the delivery leg a remaining_scope paired with an absent
// or full delivery, or a whitespace-only one, shipped 201, and without the
// counterfactuals leg a ninth entry or a `_test.go` control_path would reach
// the implement runner. No other semanticCheck rule runs here. Parse does NOT
// call Validate — it calls validateSchema and then semanticCheck, which runs
// checkDelivery and checkCounterfactuals in their own positions — so Parse's
// behaviour, including which error it reports first, is unchanged.
//
// The runner (E5.4) validates through its own module's schema-only copy, so a
// plan breaking either rule passes the runner and is refused at upload.
func Validate(data []byte) error {
	if err := validateSchema(data); err != nil {
		return err
	}
	if err := checkDeliveryBytes(data); err != nil {
		return err
	}
	return checkCounterfactualsBytes(data)
}

// validateSchema is the schema-only leg of Validate: malformed JSON is a
// *ParseError, a standard_v1 violation a *SchemaError.
func validateSchema(data []byte) error {
	if len(bytes.TrimSpace(data)) == 0 {
		return &ParseError{Msg: "empty document"}
	}
	var raw any
	if err := json.Unmarshal(data, &raw); err != nil {
		return &ParseError{Msg: err.Error(), Cause: err}
	}
	if err := compiledSchema.Validate(raw); err != nil {
		var verr *jsonschema.ValidationError
		if errors.As(err, &verr) {
			return schemaErrorFrom(verr)
		}
		return &SchemaError{Path: "/", Message: err.Error()}
	}
	return nil
}

// DetectArtifactKind inspects the top-level "kind" discriminator and
// reports which plan-stage artifact the document is. A document carrying
// kind == "clarification_request" is ArtifactKindClarificationRequest, one
// carrying kind == "grooming_report" is ArtifactKindGroomingReport (#2235),
// one carrying kind == "upkeep_report" is ArtifactKindUpkeepReport (#3921) and
// one carrying kind == "comms_report" is ArtifactKindCommsReport (#4015);
// anything else (including the plan artifact, which has no "kind" field)
// defaults to ArtifactKindPlan. The bytes are only peeked, not fully
// validated — callers route to ValidateArtifact / Validate next. Returns
// *ParseError for empty or non-JSON input.
func DetectArtifactKind(data []byte) (ArtifactKind, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return "", &ParseError{Msg: "empty document"}
	}
	var disc struct {
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(data, &disc); err != nil {
		return "", &ParseError{Msg: err.Error(), Cause: err}
	}
	switch disc.Kind {
	case KindClarificationRequest:
		return ArtifactKindClarificationRequest, nil
	case KindGroomingReport:
		return ArtifactKindGroomingReport, nil
	case KindUpkeepReport:
		return ArtifactKindUpkeepReport, nil
	case KindCommsReport:
		return ArtifactKindCommsReport, nil
	}
	return ArtifactKindPlan, nil
}

// ValidateArtifact validates a plan-stage artifact, discriminating on the
// top-level "kind" field BEFORE validation so the frozen plan schema is
// never consulted for a sibling (and vice versa). A clarification_request is
// validated by ValidateClarificationRequest (schema + unique-id semantics), a
// grooming_report by ValidateGroomingReport (schema + the four id/rank
// semantics), an upkeep_report by ValidateUpkeepReport (schema +
// CheckUpkeepReportSemantics), a comms_report by ValidateCommsReport (schema +
// CheckCommsReportSemantics); anything else is validated as a plan.
func ValidateArtifact(data []byte) error {
	kind, err := DetectArtifactKind(data)
	if err != nil {
		return err
	}
	switch kind {
	case ArtifactKindClarificationRequest:
		return ValidateClarificationRequest(data)
	case ArtifactKindGroomingReport:
		return ValidateGroomingReport(data)
	case ArtifactKindUpkeepReport:
		return ValidateUpkeepReport(data)
	case ArtifactKindCommsReport:
		return ValidateCommsReport(data)
	default:
		return Validate(data)
	}
}

// ValidateClarificationRequest validates bytes against the
// clarification-request-v1 schema and then enforces the semantic
// invariant the schema cannot express: question ids must be unique
// (operator answers are keyed by id on resume, so a duplicate is
// ambiguous). The returned error is *ParseError, *SchemaError, or
// *SemanticError. This is the validate path used by the runner-equivalent
// backend ingest — the unique-id check lives here, not only in
// ParseClarificationRequest, so a duplicate-id artifact is rejected even
// by callers that never decode the typed struct.
func ValidateClarificationRequest(data []byte) error {
	if len(bytes.TrimSpace(data)) == 0 {
		return &ParseError{Msg: "empty document"}
	}
	var raw any
	if err := json.Unmarshal(data, &raw); err != nil {
		return &ParseError{Msg: err.Error(), Cause: err}
	}
	if err := compiledClarificationSchema.Validate(raw); err != nil {
		var verr *jsonschema.ValidationError
		if errors.As(err, &verr) {
			return schemaErrorFrom(verr)
		}
		return &SchemaError{Path: "/", Message: err.Error()}
	}
	// Schema accepted the shape; decode just the question ids to enforce
	// uniqueness semantically.
	var ids struct {
		Questions []struct {
			ID string `json:"id"`
		} `json:"questions"`
	}
	if err := json.Unmarshal(data, &ids); err != nil {
		return &ParseError{Msg: err.Error(), Cause: err}
	}
	seen := make(map[string]struct{}, len(ids.Questions))
	for _, q := range ids.Questions {
		if _, dup := seen[q.ID]; dup {
			return &SemanticError{Message: fmt.Sprintf("questions: duplicate id %q", q.ID)}
		}
		seen[q.ID] = struct{}{}
	}
	return nil
}

// ParseClarificationRequest validates clarification_request bytes and
// returns the typed *ClarificationRequest. Equivalent to
// ValidateClarificationRequest followed by a strict JSON decode.
func ParseClarificationRequest(data []byte) (*ClarificationRequest, error) {
	if err := ValidateClarificationRequest(data); err != nil {
		return nil, err
	}
	var cr ClarificationRequest
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cr); err != nil {
		// Schema accepted the bytes; this should only fail on an
		// internal type-mapping bug.
		return nil, fmt.Errorf("internal: decode to ClarificationRequest: %w", err)
	}
	return &cr, nil
}

// ValidateUpkeepReport validates bytes against the upkeep-report-v1 schema and
// then runs CheckUpkeepReportSemantics (rules a-t, upkeepreport.go). The
// returned error is *ParseError, *SchemaError or *SemanticError.
//
// It lives here rather than in upkeepreport.go only so that file stays
// schema-free (#3921 slice 1); upkeepreport.go owns the types and the rules.
func ValidateUpkeepReport(data []byte) error {
	_, err := ParseUpkeepReport(data)
	return err
}

// ParseUpkeepReport validates upkeep_report bytes (schema, then semantics) and
// returns the typed *UpkeepReport.
func ParseUpkeepReport(data []byte) (*UpkeepReport, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, &ParseError{Msg: "empty document"}
	}
	var raw any
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, &ParseError{Msg: err.Error(), Cause: err}
	}
	if err := compiledUpkeepReportSchema.Validate(raw); err != nil {
		var verr *jsonschema.ValidationError
		if errors.As(err, &verr) {
			return nil, schemaErrorFrom(verr)
		}
		return nil, &SchemaError{Path: "/", Message: err.Error()}
	}
	var ur UpkeepReport
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ur); err != nil {
		// Schema accepted the bytes; this should only fail on an internal
		// type-mapping bug.
		return nil, fmt.Errorf("internal: decode to UpkeepReport: %w", err)
	}
	if err := CheckUpkeepReportSemantics(&ur); err != nil {
		return nil, err
	}
	return &ur, nil
}

// ValidateCommsReport validates bytes against the comms-report-v1 schema and
// then runs CheckCommsReportSemantics (rules a-j, commsreport.go). The
// returned error is *ParseError, *SchemaError or *SemanticError.
//
// It lives here rather than in commsreport.go only so that file stays
// schema-free (#4015 slice 0); commsreport.go owns the types and the rules.
func ValidateCommsReport(data []byte) error {
	_, err := ParseCommsReport(data)
	return err
}

// ParseCommsReport validates comms_report bytes (schema, then a strict decode
// refusing unknown fields, then semantics) and returns the typed
// *CommsReport. The schema's const kind/report_version is the first line; rule
// (j) in CheckCommsReportSemantics is the defence in depth.
func ParseCommsReport(data []byte) (*CommsReport, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, &ParseError{Msg: "empty document"}
	}
	var raw any
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, &ParseError{Msg: err.Error(), Cause: err}
	}
	if err := compiledCommsReportSchema.Validate(raw); err != nil {
		var verr *jsonschema.ValidationError
		if errors.As(err, &verr) {
			return nil, schemaErrorFrom(verr)
		}
		return nil, &SchemaError{Path: "/", Message: err.Error()}
	}
	var cr CommsReport
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cr); err != nil {
		// Schema accepted the bytes; this should only fail on an internal
		// type-mapping bug.
		return nil, fmt.Errorf("internal: decode to CommsReport: %w", err)
	}
	if err := CheckCommsReportSemantics(&cr); err != nil {
		return nil, err
	}
	return &cr, nil
}

// Parse validates plan bytes and returns the typed *Plan. Equivalent
// to calling Validate followed by json.Unmarshal — provided as a
// single call so the backend (E2 audit log writer, plan-review UI
// renderer) doesn't need to import encoding/json directly.
//
// After JSON decode, semantic checks run via semanticCheck. A non-nil
// result is a hard rejection (*SemanticError).
func Parse(data []byte) (*Plan, error) {
	// validateSchema, not Validate: semanticCheck below runs checkDelivery in
	// its existing position, so Parse's error precedence is unchanged.
	if err := validateSchema(data); err != nil {
		return nil, err
	}
	var p Plan
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		// Schema accepted the bytes; this should only fail on an
		// internal type-mapping bug.
		return nil, fmt.Errorf("internal: decode to Plan: %w", err)
	}
	if err := semanticCheck(&p); err != nil {
		return nil, err
	}
	return &p, nil
}

// semanticCheck enforces invariants that JSON Schema cannot express:
//   - sub-plan titles must be unique within a decomposition;
//   - every sub-plan MUST declare its own non-empty scope.files (#1669): the
//     fan-out child for a slice is scoped (scope_handoff + scope-drift) and
//     prompted to those files, so a slice that omitted scope inherited the
//     parent's FULL scope.files and made every child implement the whole plan
//     — the disjoint slice branches then conflicted wholesale at fan-in;
//   - a file path may be scoped by at most one sub-plan (#1062): the
//     orchestrator partitions per-slice scope.files for commit bounding and
//     scope-drift detection, so a path claimed by two slices would have the
//     non-owning slice's edit drift-excluded, silently shipping inert code;
//   - a plan may carry a decomposition OR a split_proposal, never both
//     (#5392, checkDecompositionSplitExclusive): a decomposition splits ONE
//     run's implement stage into slices and the scope-cap gate still counts the
//     plan's top-level scope.files, while a split_proposal files each phase as
//     its own issue and suppresses the fan-out, so the pairing earned the
//     budget gate's decomposition credit and then ran whole and over the cap.
func semanticCheck(p *Plan) error {
	// acceptance_criteria ids must be unique — they are the join key across
	// plan → acceptance execution → evidence → triage → feedback, so a
	// duplicate is ambiguous. This runs BEFORE the decomposition early return
	// because acceptance_criteria are valid on a non-decomposed plan too.
	seenCriteria := make(map[string]struct{}, len(p.Verification.AcceptanceCriteria))
	for _, c := range p.Verification.AcceptanceCriteria {
		if _, dup := seenCriteria[c.ID]; dup {
			return &SemanticError{
				Message: fmt.Sprintf("verification.acceptance_criteria: duplicate id %q", c.ID),
			}
		}
		seenCriteria[c.ID] = struct{}{}
	}
	// acceptance_surface: none is MUTUALLY EXCLUSIVE with any drivable
	// criterion (E72.1 / #3325). The declaration says no operator-observable
	// surface exists, and at the plan gate it OMITS the acceptance stage
	// outright — so a drivable criterion (one not marked skip_expected with a
	// non-whitespace expectation_basis) alongside it would be a criterion the
	// plan promises to verify on a stage the plan also promises to drop. A
	// schema if/then cannot express "every array element satisfies X when a
	// sibling property is set", so this is enforced here, like duplicate ids.
	// Zero criteria plus none is legal (with or without out_of_scope).
	if err := checkAcceptanceSurfaceNone(p.Verification); err != nil {
		return err
	}
	// split_proposal STRUCTURAL invariants (#2055, E50.3). These run on a
	// non-decomposed plan too, so they precede the decomposition early return.
	//
	// There is deliberately NO over_cap ⇒ split_proposal coupling here. over_cap
	// is a HINT-ONLY self-declaration (see Plan.OverCap): no detection or
	// enforcement path may branch on it. An earlier revision rejected a plan
	// self-declaring over_cap:true without a split_proposal as a defensive layer,
	// but because semanticCheck has no view of the resolved cap that check was
	// count-blind — it fired for an UNDER-cap plan that merely set the hint,
	// turning the advisory hint into a server rejection across every plan.Parse
	// caller (runPlanReviews plus the fail-open scope/surface/test gate checks)
	// and breaking the under-cap-unaffected guarantee (#2055 fixup). The
	// AUTHORITATIVE over-cap enforcement is the server-side count-derived
	// overCapSplitRejection gate in handleShipPlan (len(scope.files) > resolved
	// cap, which never reads over_cap); a genuinely over-cap plan missing a split
	// is rejected there regardless of the hint. checkSplitProposal below still
	// validates the STRUCTURE of any split_proposal that IS present.
	if err := checkSplitProposal(p.SplitProposal); err != nil {
		return err
	}
	// irreducible STRUCTURAL invariants (#2412). Like checkSplitProposal these are
	// valid on a non-decomposed plan, so they precede the decomposition early
	// return. checkIrreducible adds NO cap-aware logic (semanticCheck still has no
	// view of the resolved cap), so no under-cap plan changes behaviour — the
	// cap-aware relaxation lives at the server gate (overCapSplitRejection).
	if err := checkIrreducible(p); err != nil {
		return err
	}
	// decomposition / split_proposal MUTUAL EXCLUSIVITY (#5392). Valid on any
	// plan carrying either field, so it precedes the decomposition early
	// return. A decomposition fans ONE run's implement stage out into slices,
	// while a split_proposal files each phase as its own issue and the
	// orchestrator skips the fan-out; a plan carrying both passed the budget
	// gate on the decomposition and then ran whole and over the cap.
	if err := checkDecompositionSplitExclusive(p); err != nil {
		return err
	}
	// new_architectural_decision well-formedness (E78.4 / #3748). Valid on any
	// plan, so it precedes the decomposition early return. No cap-aware or
	// cross-field coupling: the declaration gates nothing.
	if err := checkNewArchitecturalDecision(p.NewArchitecturalDecision); err != nil {
		return err
	}
	// delivery / remaining_scope coupling (E83.52 / #4085). Valid on any plan,
	// so it precedes the decomposition early return.
	if err := checkDelivery(p); err != nil {
		return err
	}
	// counterfactuals rules (E85.3 / #4143). Valid on any plan, so they precede
	// the decomposition early return; a decomposed plan's entries are not
	// executed and draw a Warnings advisory instead.
	if err := checkCounterfactuals(p.Counterfactuals); err != nil {
		return err
	}
	if p.Decomposition == nil {
		return nil
	}
	seen := make(map[string]struct{}, len(p.Decomposition.SubPlans))
	for _, sp := range p.Decomposition.SubPlans {
		if _, dup := seen[sp.Title]; dup {
			return &SemanticError{
				Message: fmt.Sprintf("decomposition.sub_plans: duplicate title %q", sp.Title),
			}
		}
		seen[sp.Title] = struct{}{}
	}
	if err := checkSubPlanScopesDeclared(p.Decomposition); err != nil {
		return err
	}
	if err := checkCrossSliceSharedFiles(p.Decomposition); err != nil {
		return err
	}
	// Reject a malformed depends_on DAG (out-of-range/negative/self index or a
	// dependency cycle) at the plan gate (#1258). Waves is pure and lives in
	// this package, so call it directly; a non-decomposed plan never reaches
	// here (guarded above).
	if _, err := Waves(p.Decomposition); err != nil {
		return &SemanticError{
			Message: fmt.Sprintf("decomposition.sub_plans: invalid depends_on: %v", err),
		}
	}
	return nil
}

// checkSubPlanScopesDeclared rejects a decomposition in which any sub-plan
// omits its own non-empty scope.files (#1669). Every slice MUST declare the
// files it owns: the fan-out child minted for a sub-plan is scoped
// (scope_handoff + scope-drift) and prompted to those files, so a sub-plan
// that inherited the parent's full scope.files silently made every child
// implement the ENTIRE plan — the disjoint slice branches then conflicted
// wholesale at fan-in and could not consolidate. The error names each
// offending slice so the plan author can add the missing per-slice scope.
func checkSubPlanScopesDeclared(d *Decomposition) error {
	var missing []string
	for _, sp := range d.SubPlans {
		if sp.Scope == nil || len(sp.Scope.Files) == 0 {
			missing = append(missing, strconv.Quote(sp.Title))
		}
	}
	if len(missing) == 0 {
		return nil
	}
	sort.Strings(missing)
	return &SemanticError{
		Message: fmt.Sprintf(
			"decomposition.sub_plans: sub-plan(s) %s declare no scope.files; every slice must declare the files it owns so the fan-out child is scoped to its slice, not the whole plan",
			strings.Join(missing, ", "),
		),
	}
}

// checkCrossSliceSharedFiles rejects a decomposition whose sub-plans
// collectively scope the same file path across two or more distinct slices.
// Every sub-plan is guaranteed to declare a scope by the time this runs
// (checkSubPlanScopesDeclared runs first); the nil guard below is retained
// defensively. A single slice listing the same path twice is collapsed to
// one claimant.
func checkCrossSliceSharedFiles(d *Decomposition) error {
	claimants := make(map[string]map[string]struct{})
	for _, sp := range d.SubPlans {
		if sp.Scope == nil {
			continue
		}
		for _, f := range sp.Scope.Files {
			titles, ok := claimants[f.Path]
			if !ok {
				titles = make(map[string]struct{})
				claimants[f.Path] = titles
			}
			titles[sp.Title] = struct{}{}
		}
	}
	var shared []string
	for path, titles := range claimants {
		if len(titles) >= 2 {
			shared = append(shared, path)
		}
	}
	if len(shared) == 0 {
		return nil
	}
	sort.Strings(shared)
	parts := make([]string, 0, len(shared))
	for _, path := range shared {
		titles := make([]string, 0, len(claimants[path]))
		for t := range claimants[path] {
			titles = append(titles, t)
		}
		sort.Strings(titles)
		quoted := make([]string, len(titles))
		for i, t := range titles {
			quoted[i] = strconv.Quote(t)
		}
		parts = append(parts, fmt.Sprintf("file %s is scoped by multiple slices (%s)", path, strings.Join(quoted, ", ")))
	}
	return &SemanticError{
		Message: fmt.Sprintf(
			"decomposition.sub_plans: %s; keep all edits to one file in a single slice or re-slice along file boundaries",
			strings.Join(parts, "; "),
		),
	}
}

// checkSplitProposal validates a plan's optional split_proposal (#2055): phase
// titles must be unique, every phase must declare a non-empty scope.files (each
// phase ships as its own within-cap plan, so an empty phase scope is
// meaningless), and the phase depends_on edges must form a valid DAG (in-range,
// non-negative, non-self, acyclic — reusing the Kahn sort behind Waves). A nil
// SplitProposal is a no-op (the field is additive-optional). These are the
// structural invariants JSON Schema cannot express. There is deliberately no
// over_cap ⇒ split_proposal coupling anywhere in the plan package — over_cap is
// hint-only; the authoritative over-cap reject is the server's count-derived
// overCapSplitRejection gate (#2055 fixup).
func checkSplitProposal(sp *SplitProposal) error {
	if sp == nil {
		return nil
	}
	seen := make(map[string]struct{}, len(sp.Phases))
	dependsOn := make([][]int, len(sp.Phases))
	for i, ph := range sp.Phases {
		if _, dup := seen[ph.Title]; dup {
			return &SemanticError{
				Message: fmt.Sprintf("split_proposal.phases: duplicate title %q", ph.Title),
			}
		}
		seen[ph.Title] = struct{}{}
		if ph.Scope == nil || len(ph.Scope.Files) == 0 {
			return &SemanticError{
				Message: fmt.Sprintf("split_proposal.phases: phase %q declares no scope.files; every phase must declare the files it owns so it ships as its own within-cap plan", ph.Title),
			}
		}
		dependsOn[i] = ph.DependsOn
	}
	if _, err := wavesFromDependsOn(dependsOn, "phase"); err != nil {
		return &SemanticError{
			Message: fmt.Sprintf("split_proposal.phases: invalid depends_on: %v", err),
		}
	}
	return nil
}

// checkIrreducible validates a plan's optional irreducible declaration (#2412).
// Two hard-rejection branches:
//   - irreducible present AND split_proposal present → contradictory: the plan
//     both DECLINES a split and PROPOSES one, so it cannot be honored either way;
//   - irreducible present with a blank/whitespace-only rationale → the schema's
//     minLength:1 admits a single space, but an unjustified declaration is exactly
//     the bare flag the design refuses (over_cap without a reason), so it is
//     rejected here.
//
// A nil Irreducible is a no-op (the field is additive-optional). This adds NO
// cap-aware logic — semanticCheck has no view of the resolved cap, so no
// under-cap plan changes behaviour; the cap-aware widen-only relaxation lives at
// the server gate (overCapSplitRejection).
func checkIrreducible(p *Plan) error {
	if p.Irreducible == nil {
		return nil
	}
	if p.SplitProposal != nil {
		return &SemanticError{
			Message: "irreducible: a plan cannot carry both irreducible and split_proposal — irreducible DECLINES a split for a compile-atomic change while split_proposal PROPOSES one; drop whichever does not apply",
		}
	}
	if strings.TrimSpace(p.Irreducible.Rationale) == "" {
		return &SemanticError{
			Message: "irreducible.rationale: an irreducible declaration must carry a non-blank rationale explaining why the change is compile-atomic — a blank rationale is a bare unjustified flag; state why the change cannot be phased into at-or-under-cap commits",
		}
	}
	return nil
}

// decompositionSplitExclusiveMessage is the ONE message every layer that
// refuses a plan carrying both a decomposition and a split_proposal reports
// (#5392): the plan.Parse rule and the plan-upload guard return it verbatim, so
// the planner's bounded re-plan reads the same remedy either way.
const decompositionSplitExclusiveMessage = "decomposition and split_proposal are mutually exclusive (#5392): " +
	"a decomposition fans ONE run's implement stage out into slices, and the scope-cap gate still counts the plan's " +
	"top-level scope.files plus any granted additions; a split_proposal files each phase as its own issue, and fan-out " +
	"is skipped for a plan carrying one; carry split_proposal (no decomposition) when scope.files is over the cap by " +
	"count, or decomposition (no split_proposal) when it is within the cap but over the implement budget"

// checkDecompositionSplitExclusive rejects a plan carrying both a
// decomposition and a split_proposal (#5392), through the shared
// Plan.CarriesDecompositionAndSplit predicate. The error names both fields and
// the remedy (decompositionSplitExclusiveMessage). A plan carrying exactly one
// of the two, or neither, is a no-op. It adds no cap-aware logic: which of the
// two a plan should carry depends on the resolved cap and budget, which the
// message states as the remedy rather than deciding here.
func checkDecompositionSplitExclusive(p *Plan) error {
	if !p.CarriesDecompositionAndSplit() {
		return nil
	}
	return &SemanticError{
		Message: fmt.Sprintf("%s (decomposition.sub_plans: %d, split_proposal.phases: %d)",
			decompositionSplitExclusiveMessage, len(p.Decomposition.SubPlans), len(p.SplitProposal.Phases)),
	}
}

// checkNewArchitecturalDecision validates a plan's optional
// new_architectural_decision declaration (E78.4 / #3748). The schema's
// minLength:1 admits whitespace-only values, so three hard-rejection branches
// close that gap, each naming the exact field path:
//   - a whitespace-only rationale (new_architectural_decision.rationale);
//   - a whitespace-only decision_summary (new_architectural_decision.decision_summary);
//   - a whitespace-only related_adrs entry (new_architectural_decision.related_adrs[i]).
//
// A nil declaration is a no-op (the field is additive-optional). An EMPTY
// related_adrs is valid: it means no existing ADR covers the direction. These
// branches match NewArchitecturalDecision.Declared field for field.
func checkNewArchitecturalDecision(d *NewArchitecturalDecision) error {
	if d == nil {
		return nil
	}
	if strings.TrimSpace(d.Rationale) == "" {
		return &SemanticError{
			Message: "new_architectural_decision.rationale: a new architectural decision must carry a non-blank rationale explaining why the plan sets new direction",
		}
	}
	if strings.TrimSpace(d.DecisionSummary) == "" {
		return &SemanticError{
			Message: "new_architectural_decision.decision_summary: a new architectural decision must carry a non-blank one-line decision_summary naming the direction",
		}
	}
	for i, id := range d.RelatedADRs {
		if strings.TrimSpace(id) == "" {
			return &SemanticError{
				Message: fmt.Sprintf("new_architectural_decision.related_adrs[%d]: an ADR id must be non-blank; use an empty related_adrs array when no existing ADR covers the direction", i),
			}
		}
	}
	return nil
}

// checkDelivery validates a plan's optional delivery declaration (E83.52 /
// #4085). The schema's root if/then already requires remaining_scope when
// delivery is partial; two hard-rejection branches close what it cannot
// express:
//   - delivery partial with a whitespace-only remaining_scope → minLength:1
//     admits a single space, but a partial delivery that states no remaining
//     scope posts nothing useful on the issue at merge;
//   - a non-empty remaining_scope with delivery absent or full → the remaining
//     scope would never be posted and the issue would close on merge anyway,
//     so the pairing is contradictory.
//
// A plan declaring neither field is a no-op. semanticCheck runs it for
// plan.Parse; checkDeliveryBytes runs it for Validate (the plan-upload path).
func checkDelivery(p *Plan) error {
	if p.IsPartialDelivery() {
		if strings.TrimSpace(p.RemainingScope) == "" {
			return &SemanticError{
				Message: "remaining_scope: a partial delivery must carry a non-blank remaining_scope stating what the issue still needs after this delivery",
			}
		}
		return nil
	}
	if p.RemainingScope != "" {
		return &SemanticError{
			Message: "remaining_scope: remaining_scope is only valid with delivery: partial; drop it for a full delivery, or set delivery to partial when this plan deliberately delivers only a slice of the issue",
		}
	}
	return nil
}

// checkDeliveryBytes is Validate's delivery leg: it decodes ONLY delivery and
// remaining_scope from schema-valid bytes and delegates to checkDelivery, the
// same function plan.Parse runs, so the two paths cannot disagree. Schema-valid
// bytes cannot fail this decode (both fields are schema-typed strings), so a
// decode failure is returned as a *ParseError — fail closed, not a skip.
func checkDeliveryBytes(data []byte) error {
	var d struct {
		Delivery       string `json:"delivery"`
		RemainingScope string `json:"remaining_scope"`
	}
	if err := json.Unmarshal(data, &d); err != nil {
		return &ParseError{Msg: "delivery check: " + err.Error(), Cause: err}
	}
	return checkDelivery(&Plan{Delivery: d.Delivery, RemainingScope: d.RemainingScope})
}

// checkCounterfactuals enforces the counterfactuals rules the schema cannot
// express (E85.3 / #4143). The schema deliberately carries no maxItems and no
// oneOf: the runner derives every plan stage's structured-output schema from
// it, and a keyword outside that derivation's supported subset silently
// degrades structured output (#1741). So the cap and the exactly-one-form rule
// live here. Every violation is a *SchemaError whose Violations name the
// offending member by JSON Pointer, at most one per member, all collected so
// the planner sees every broken field in one round trip:
//   - more than MaxCounterfactuals entries (/counterfactuals);
//   - control_path whitespace-only, absolute, containing a backslash or a `..`
//     segment, or naming a `_test.go` file (a test-side control cannot be
//     shown load-bearing by its own tests going RED, #3107);
//   - a mutation with both forms or neither, find without replace, replace
//     without find, or replace equal to find (a no-op mutation);
//   - tests.run whitespace-only;
//   - tests.package absolute or containing a `..` segment.
//
// semanticCheck runs it for plan.Parse; checkCounterfactualsBytes runs it for
// Validate (the plan-upload path). An empty or absent list is a no-op.
func checkCounterfactuals(cfs []Counterfactual) error {
	var vs []SchemaViolation
	if len(cfs) > MaxCounterfactuals {
		vs = append(vs, SchemaViolation{
			Path:    "/counterfactuals",
			Message: fmt.Sprintf("%d entries declared; at most %d are allowed — keep the counterfactuals for the controls whose deletion matters most", len(cfs), MaxCounterfactuals),
		})
	}
	for i, cf := range cfs {
		at := fmt.Sprintf("/counterfactuals/%d", i)
		if msg := counterfactualControlPathProblem(cf.ControlPath); msg != "" {
			vs = append(vs, SchemaViolation{Path: at + "/control_path", Message: msg})
		}
		if path, msg := counterfactualMutationProblem(cf.Mutation); msg != "" {
			vs = append(vs, SchemaViolation{Path: at + "/mutation" + path, Message: msg})
		}
		if strings.TrimSpace(cf.Tests.Run) == "" {
			vs = append(vs, SchemaViolation{Path: at + "/tests/run", Message: "tests.run must be a non-blank go test -run selector"})
		}
		if msg := counterfactualPackageProblem(cf.Tests.Package); msg != "" {
			vs = append(vs, SchemaViolation{Path: at + "/tests/package", Message: msg})
		}
	}
	if len(vs) == 0 {
		return nil
	}
	return &SchemaError{Path: vs[0].Path, Message: vs[0].Message, Violations: vs}
}

// counterfactualControlPathProblem returns why control_path is unacceptable, or
// "" when it is a repo-relative production file path. The path is trimmed
// BEFORE every check, as the runner's executor trims it, so padding cannot
// slip a `_test.go` control (or an absolute path) past a suffix or prefix test.
func counterfactualControlPathProblem(p string) string {
	p = strings.TrimSpace(p)
	switch {
	case p == "":
		return "control_path must be a non-blank repo-relative path"
	case strings.HasPrefix(p, "/"):
		return fmt.Sprintf("control_path %q is absolute; name the control by its repo-relative path", p)
	case strings.Contains(p, `\`):
		return fmt.Sprintf("control_path %q contains a backslash; use forward slashes", p)
	case hasDotDotSegment(p):
		return fmt.Sprintf("control_path %q contains a `..` segment; name the control by its repo-relative path", p)
	case strings.HasSuffix(p, "_test.go"):
		return fmt.Sprintf("control_path %q names a test file; a test-side control cannot be shown load-bearing by its own tests going RED — name the production control the tests pin", p)
	}
	return ""
}

// counterfactualMutationProblem returns the JSON Pointer suffix (relative to
// the mutation) and the reason a mutation is malformed, or ("", "") when it
// declares exactly one well-formed form.
func counterfactualMutationProblem(m CounterfactualMutation) (string, string) {
	hasReplaceForm := m.Find != "" || m.Replace != nil
	switch {
	case m.Patch != "" && hasReplaceForm:
		return "", "mutation declares both find/replace and patch; declare exactly one form"
	case m.Patch == "" && !hasReplaceForm:
		return "", "mutation declares no form; declare find + replace, or patch"
	case m.Patch != "":
		return "", ""
	case m.Replace == nil:
		return "/replace", "mutation.find without mutation.replace; set replace (an empty replace deletes the match)"
	case m.Find == "":
		return "/find", "mutation.replace without mutation.find; set the exact text to replace"
	case m.Replace != nil && *m.Replace == m.Find:
		return "/replace", "mutation.replace equals mutation.find, so the mutation changes nothing"
	}
	return "", ""
}

// counterfactualPackageProblem returns why tests.package is unacceptable, or ""
// when it is a repo-relative package path. A trailing `/...` is a wildcard, not
// a `..` segment.
func counterfactualPackageProblem(p string) string {
	switch {
	case strings.HasPrefix(p, "/"):
		return fmt.Sprintf("tests.package %q is absolute; use a repo-relative package path such as ./backend/internal/plan", p)
	case hasDotDotSegment(p):
		return fmt.Sprintf("tests.package %q contains a `..` segment; use a repo-relative package path such as ./backend/internal/plan", p)
	}
	return ""
}

// hasDotDotSegment reports whether a slash-separated path has a segment that is
// exactly "..". A `...` package wildcard is not one.
func hasDotDotSegment(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

// checkCounterfactualsBytes is Validate's counterfactuals leg: it decodes ONLY
// counterfactuals from schema-valid bytes and delegates to checkCounterfactuals,
// the same function plan.Parse runs, so the two paths cannot disagree.
// Schema-valid bytes cannot fail this decode, so a decode failure is returned
// as a *ParseError — fail closed, not a skip.
func checkCounterfactualsBytes(data []byte) error {
	var d struct {
		Counterfactuals []Counterfactual `json:"counterfactuals"`
	}
	if err := json.Unmarshal(data, &d); err != nil {
		return &ParseError{Msg: "counterfactuals check: " + err.Error(), Cause: err}
	}
	return checkCounterfactuals(d.Counterfactuals)
}

// Warnings returns advisory strings for a successfully-parsed Plan.
// These are soft checks — the plan is valid but the caller may want
// to surface the messages in review UI or logs. Emits a warning when:
//   - the sum of sub-plan predicted_runtime_minutes is less than the
//     parent's (agent may have compressed work — soft signal for review);
//   - test_strategy names expensive gates (-count >= 50 or full-repo
//     -race) but predicted_runtime_minutes is below expensiveTestRuntimeThreshold
//     (runtime budget is likely too optimistic for the stated gates);
//   - counterfactual_mechanism_missing (E68.28 / #3057) — test_strategy names a
//     control deletion and a RED outcome but states no MECHANISM, i.e. no
//     fixture state that makes the deletion observable. One warning per
//     offending sentence, capped;
//   - counterfactuals_not_executed_for_decomposition (E85.3 / #4143) — the plan
//     declares counterfactuals AND decomposition.sub_plans; v0 delivers
//     counterfactuals to non-child implement stages only, so none will run.
func Warnings(p *Plan) []string {
	var warns []string

	if p.Decomposition != nil && len(p.Decomposition.SubPlans) > 0 {
		sum := 0
		for _, sp := range p.Decomposition.SubPlans {
			sum += sp.PredictedRuntimeMinutes
		}
		if sum < p.PredictedRuntimeMinutes {
			warns = append(warns, fmt.Sprintf(
				"decomposition sub-plan runtime sum (%d min) is less than parent predicted_runtime_minutes (%d min); agent may have compressed scope",
				sum, p.PredictedRuntimeMinutes,
			))
		}

		if len(p.Decomposition.SubPlans) >= 2 {
			allEmpty := true
			for _, sp := range p.Decomposition.SubPlans {
				if len(sp.DependsOn) > 0 {
					allEmpty = false
					break
				}
			}
			if allEmpty {
				warns = append(warns, fmt.Sprintf(
					"decomposition has %d sub-plans and none declares depends_on; if any slice forms a producer->consumer chain "+
						"(a later slice references a symbol an earlier slice introduces), all slices will run in parallel in wave 0 "+
						"and the consumer may fail typecheck against the not-yet-integrated symbol — declare depends_on edges or "+
						"confirm the slices are independent (#1679)",
					len(p.Decomposition.SubPlans),
				))
			}
		}
	}

	strategy := p.Verification.TestStrategy
	hasExpensiveCount := false
	if m := expensiveCountRe.FindStringSubmatch(strategy); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil && n >= 50 {
			hasExpensiveCount = true
		}
	}
	hasExpensiveRace := strings.Contains(strategy, "-race") && strings.Contains(strategy, "./...")
	if (hasExpensiveCount || hasExpensiveRace) && p.PredictedRuntimeMinutes < expensiveTestRuntimeThreshold {
		warns = append(warns, fmt.Sprintf(
			"test_strategy contains an expensive gate but predicted_runtime_minutes (%d) is below %d; allocate explicit time for the expensive step",
			p.PredictedRuntimeMinutes, expensiveTestRuntimeThreshold,
		))
	}

	// E68.28 (#3057): the stated-mechanism advisory rides LAST so every existing
	// warning keeps its position — a reader (or a test) anchored on the prior
	// order is unperturbed.
	warns = append(warns, counterfactualMechanismWarnings(strategy)...)

	// E85.3 (#4143): rides after the mechanism advisory for the same reason —
	// every earlier warning keeps its position.
	if len(p.Counterfactuals) > 0 && p.Decomposition != nil && len(p.Decomposition.SubPlans) > 0 {
		warns = append(warns, fmt.Sprintf(
			"plan declares %d counterfactual(s) and decomposition.sub_plans; counterfactuals are executed only for a non-decomposed implement stage, "+
				"so none of these will run — move each into the plan of the slice that owns its control_path (%s; advisory)",
			len(p.Counterfactuals), RuleCounterfactualsNotExecutedForDecomposition,
		))
	}

	return warns
}

// RuleCounterfactualsNotExecutedForDecomposition names the advisory
// plan.Warnings rule that flags a decomposed plan declaring counterfactuals
// (E85.3 / #4143): v0 delivers counterfactuals to non-child implement stages
// only, so a decomposed plan's entries never execute.
const RuleCounterfactualsNotExecutedForDecomposition = "counterfactuals_not_executed_for_decomposition"

// RuleCounterfactualMechanismMissing names the advisory plan.Warnings rule that
// flags a counterfactual claim in verification.test_strategy which states no
// failure MECHANISM (E68.28 / #3057).
//
// The defect it closes: a plan names a control, names the deletion, and names a
// test that "goes RED" — but on the fixture the test actually uses, the deletion
// changes nothing observable (a downstream guard masks it, or the fixture would
// produce the same outcome either way), so the arm is not a control at all. In
// every reported instance the gap was in the fixture's SETUP, not its assertion,
// which is why the remedy this rule names is a setup obligation: state what the
// test would produce with the control absent.
//
// It is ADVISORY and never refuses a plan — it rides Warnings(), which is a
// soft-signal surface by construction, and reaches the operator as a
// plan_warnings audit row and through fishhawk_get_plan.
//
// RESIDUAL, stated rather than glossed: the detector is LEXICAL and therefore
// evadable by construction — writing the word "because" anywhere near a
// counterfactual sentence clears it, however hollow the reason. The PROSE in the
// plan prompt (the Counterfactual attainability rule's mechanism clause) is the
// actual prevention; this rule is the reviewer's prompt to trace one.
const RuleCounterfactualMechanismMissing = "counterfactual_mechanism_missing"

// counterfactualDeletionMarkers are lowercase substrings that mark a sentence as
// describing a control DELETION/MUTATION. Prefixes ("delet", "remov", "mutat")
// deliberately cover the inflected forms.
var counterfactualDeletionMarkers = []string{
	"delet", "remov", "comment out", "stub out", "mutat", "control absent", "counterfactual",
}

// counterfactualMechanismMarkers are lowercase substrings that count as a STATED
// mechanism. They are intentionally generous — the rule's job is to catch the
// claim with NO mechanism at all, not to grade the quality of one.
var counterfactualMechanismMarkers = []string{
	"because", "since", "so that", "otherwise", "mechanism", "fixture", "isolat",
	"only guard", "only thing in the path", "would produce", "observable", "setup",
	"seeds", "seeded",
}

// counterfactualSentenceSplit reports whether r ends a sentence for the
// mechanism scan. Bullet boundaries are covered by the newline case.
func counterfactualSentenceSplit(r rune) bool {
	return r == '.' || r == ';' || r == '\n' || r == '!' || r == '?'
}

// counterfactualOutcomeMarker reports whether a whole token names a RED/failing
// outcome. Token-scoped on purpose: a substring match on "red" hits "required",
// "predicted" and "reduce", which would make the rule fire on most plans.
func counterfactualOutcomeMarker(tok string) bool {
	switch {
	case tok == "red", strings.HasPrefix(tok, "redden"):
		return true
	case strings.HasPrefix(tok, "fail"):
		return true
	}
	return false
}

// counterfactualExcerptRunes bounds the quoted excerpt in a warning so the
// plan_warnings payload stays small regardless of test_strategy length.
const counterfactualExcerptRunes = 160

// counterfactualWarningCap bounds how many mechanism warnings one plan can draw.
// Past the cap a single suppression tail records the remainder.
const counterfactualWarningCap = 5

// counterfactualMechanismWarnings returns one advisory string per sentence of
// strategy that makes a COUNTERFACTUAL CLAIM (it names a deletion AND a RED
// outcome) while stating no MECHANISM in that sentence or the immediately
// following one.
//
// Pure: it reads only its argument, so plan.Warnings' other advisories cannot
// populate or suppress its output. An empty or whitespace-only strategy yields
// nothing.
func counterfactualMechanismWarnings(strategy string) []string {
	if strings.TrimSpace(strategy) == "" {
		return nil
	}
	sentences := strings.FieldsFunc(strategy, counterfactualSentenceSplit)
	lowered := make([]string, len(sentences))
	for i, sent := range sentences {
		lowered[i] = strings.ToLower(sent)
	}

	var warns []string
	suppressed := 0
	for i, low := range lowered {
		if !containsAnyPhrase(low, counterfactualDeletionMarkers) {
			continue
		}
		hasOutcome := false
		for _, tok := range strings.FieldsFunc(low, func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r)
		}) {
			if counterfactualOutcomeMarker(tok) {
				hasOutcome = true
				break
			}
		}
		if !hasOutcome {
			continue
		}
		// The mechanism may be stated in the SAME sentence or carried into the
		// next one ("... goes red. The fixture seeds ...").
		if containsAnyPhrase(low, counterfactualMechanismMarkers) {
			continue
		}
		if i+1 < len(lowered) && containsAnyPhrase(lowered[i+1], counterfactualMechanismMarkers) {
			continue
		}
		if len(warns) >= counterfactualWarningCap {
			suppressed++
			continue
		}
		warns = append(warns, fmt.Sprintf(
			"test_strategy states a counterfactual with NO stated mechanism: %q — name the fixture state that makes the deletion "+
				"observable (what the test would produce if the control were absent), or construct an isolating case. If the fixture "+
				"would produce the SAME observable outcome either way, the arm is not a control (%s; advisory)",
			counterfactualExcerpt(sentences[i]), RuleCounterfactualMechanismMissing,
		))
	}
	if suppressed > 0 {
		warns = append(warns, fmt.Sprintf("(%d more %s warning(s) suppressed)", suppressed, RuleCounterfactualMechanismMissing))
	}
	return warns
}

// counterfactualExcerpt trims a sentence and truncates it rune-safely to
// counterfactualExcerptRunes, so a multi-byte character is never split.
func counterfactualExcerpt(sentence string) string {
	trimmed := strings.TrimSpace(sentence)
	runes := []rune(trimmed)
	if len(runes) <= counterfactualExcerptRunes {
		return trimmed
	}
	return string(runes[:counterfactualExcerptRunes]) + "…"
}

// schemaErrorFrom collects all leaf-level failures from a
// jsonschema.ValidationError tree and returns a SchemaError whose
// Violations field enumerates every broken field. The primary Path and
// Message come from Violations[0] for backward compat with callers that
// only read those two fields.
func schemaErrorFrom(verr *jsonschema.ValidationError) *SchemaError {
	leaves := allLeaves(verr)
	if len(leaves) == 0 {
		leaves = []*jsonschema.ValidationError{verr}
	}
	violations := make([]SchemaViolation, 0, len(leaves))
	for _, leaf := range leaves {
		loc := leaf.InstanceLocation
		if len(loc) == 0 {
			loc = []string{""}
		}
		violations = append(violations, SchemaViolation{
			Path:    "/" + joinPointer(loc),
			Message: kindMessage(leaf),
		})
	}
	return &SchemaError{
		Path:       violations[0].Path,
		Message:    violations[0].Message,
		Violations: violations,
	}
}

func kindMessage(v *jsonschema.ValidationError) string {
	return v.ErrorKind.LocalizedString(message.NewPrinter(language.English))
}

// allLeaves collects every terminal node from a ValidationError tree.
// A node is terminal when none of its children have an InstanceLocation
// at least as long as the node's own (i.e., no children at a deeper or
// equal schema path). This produces one entry per independently broken
// field rather than only the first path the old deepestLeaf walked.
func allLeaves(v *jsonschema.ValidationError) []*jsonschema.ValidationError {
	var out []*jsonschema.ValidationError
	var walk func(node *jsonschema.ValidationError)
	walk = func(node *jsonschema.ValidationError) {
		hasDeeper := false
		for _, c := range node.Causes {
			if len(c.InstanceLocation) >= len(node.InstanceLocation) {
				hasDeeper = true
				walk(c)
			}
		}
		if !hasDeeper {
			out = append(out, node)
		}
	}
	walk(v)
	return out
}

func joinPointer(parts []string) string {
	if len(parts) == 0 {
		return ""
	}
	out := parts[0]
	for _, p := range parts[1:] {
		out += "/" + p
	}
	return out
}

// checkAcceptanceSurfaceNone is the E72.1 / #3325 semantic guard: a plan
// declaring verification.acceptance_surface: none may carry no drivable
// acceptance criterion. Drivable means NOT (skip_expected with a
// non-whitespace expectation_basis) — the same TrimSpace reading
// AcceptanceSkippableAllSkipWithBasis applies, so a plan that passes here with
// at least one criterion is exactly the all-skip shape by construction. The
// error names the offending criterion id and both remedies.
func checkAcceptanceSurfaceNone(v Verification) error {
	if !DeclaresNoAcceptanceSurface(v) {
		return nil
	}
	for _, c := range v.AcceptanceCriteria {
		if c.SkipExpected && strings.TrimSpace(c.ExpectationBasis) != "" {
			continue
		}
		return &SemanticError{
			Message: fmt.Sprintf("verification.acceptance_surface: %q declares no operator-observable surface, but acceptance criterion %q is drivable; "+
				"mark it skip_expected with an expectation_basis, or drop acceptance_surface so the acceptance stage is dispatched",
				AcceptanceSurfaceValueNone, c.ID),
		}
	}
	return nil
}

// CheckAcceptanceSurface is the NARROW exported entry point for the E72.1
// acceptance_surface guard, for the plan-upload path (E72.6 / #3381).
//
// checkAcceptanceSurfaceNone runs inside semanticCheck, which only plan.Parse
// reaches — and handleShipPlan validates through plan.Validate (the schema
// plus only the delivery and counterfactuals rules, never
// checkAcceptanceSurfaceNone), so
// without this a plan declaring verification.acceptance_surface: none beside
// a drivable criterion is stored, reaches the gate, and approval deletes the
// run's acceptance stage. The ship path must NOT call plan.Parse wholesale
// (its over-cap gate deliberately decodes with json.Unmarshal so the
// semanticCheck over_cap ⇒ split_proposal coupling cannot reject a monolith
// before the count-derived gate sees it; see the cap-gate comment in
// handleShipPlan), so this and CheckDecompositionSplitExclusive (#5392) are
// the semantic rules the ship path enforces directly (the delivery and
// counterfactuals rules reach it through Validate). It decodes ONLY
// `verification` from the raw
// bytes (no DisallowUnknownFields, no other semanticCheck rule) and delegates
// to the same guard plan.Parse runs, so the two paths cannot disagree.
//
// A decode failure is returned non-nil (wrapped, not a *SemanticError) so the
// caller FAILS CLOSED: schema-valid bytes cannot fail this decode, so the
// branch is defensive, not a fail-open leg.
func CheckAcceptanceSurface(data []byte) error {
	var v struct {
		Verification Verification `json:"verification"`
	}
	if err := json.Unmarshal(data, &v); err != nil {
		return fmt.Errorf("acceptance_surface check: decode verification: %w", err)
	}
	return checkAcceptanceSurfaceNone(v.Verification)
}

// CheckDecompositionSplitExclusive is the NARROW exported entry point for the
// #5392 decomposition / split_proposal exclusivity rule, for the plan-upload
// path (handleShipPlan), modelled on CheckAcceptanceSurface.
//
// checkDecompositionSplitExclusive runs inside semanticCheck, which only
// plan.Parse reaches, and the ship path validates through plan.Validate, which
// stays schema-only (plus the delivery and counterfactuals rules) for its other
// callers. So the upload handler calls this explicitly, before it stores the
// artifact: a plan carrying both is then never stored, on a gated or a gateless
// stage alike. It decodes ONLY `decomposition` and `split_proposal` from the raw
// bytes (no DisallowUnknownFields, no other semanticCheck rule) and delegates to
// the same guard plan.Parse runs, so it returns the SAME *SemanticError message
// and the two paths cannot disagree.
//
// A decode failure is returned non-nil (wrapped, not a *SemanticError) so the
// caller FAILS CLOSED: schema-valid bytes cannot fail this decode, so the branch
// is defensive, not a fail-open leg.
func CheckDecompositionSplitExclusive(data []byte) error {
	var v struct {
		Decomposition *Decomposition `json:"decomposition"`
		SplitProposal *SplitProposal `json:"split_proposal"`
	}
	if err := json.Unmarshal(data, &v); err != nil {
		return fmt.Errorf("decomposition/split_proposal exclusivity check: decode: %w", err)
	}
	return checkDecompositionSplitExclusive(&Plan{Decomposition: v.Decomposition, SplitProposal: v.SplitProposal})
}
