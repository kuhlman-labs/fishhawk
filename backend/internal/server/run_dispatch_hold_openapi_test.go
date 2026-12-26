package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

// run_dispatch_hold_openapi_test.go pins the documented wire contract of the
// until_merged release condition (#4762) in docs/api/v0.openapi.yaml against
// the server's own types and constants, so a renamed key, a new state or a
// new refusal reason fails here instead of drifting silently.

type untilMergedOpenAPIProp struct {
	Ref      string                 `yaml:"$ref"`
	Type     interface{}            `yaml:"type"`
	Enum     []string               `yaml:"enum"`
	MinItems *int                   `yaml:"minItems"`
	MaxItems *int                   `yaml:"maxItems"`
	Items    map[string]interface{} `yaml:"items"`
}

type untilMergedOpenAPISchema struct {
	Description          string                            `yaml:"description"`
	AdditionalProperties *bool                             `yaml:"additionalProperties"`
	Required             []string                          `yaml:"required"`
	Properties           map[string]untilMergedOpenAPIProp `yaml:"properties"`
	OneOf                []untilMergedOpenAPIProp          `yaml:"oneOf"`
}

type untilMergedOpenAPIOp struct {
	Summary     string `yaml:"summary"`
	Description string `yaml:"description"`
	Responses   map[string]struct {
		Description string `yaml:"description"`
	} `yaml:"responses"`
}

type untilMergedOpenAPIDoc struct {
	// A path item mixes operations with a parameters list, so each entry is
	// decoded on demand.
	Paths      map[string]map[string]yaml.Node `yaml:"paths"`
	Components struct {
		Schemas map[string]untilMergedOpenAPISchema `yaml:"schemas"`
	} `yaml:"components"`
}

func untilMergedLoadOpenAPI(t *testing.T) untilMergedOpenAPIDoc {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "docs", "api", "v0.openapi.yaml"))
	if err != nil {
		t.Fatalf("read openapi: %v", err)
	}
	var doc untilMergedOpenAPIDoc
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse openapi: %v", err)
	}
	return doc
}

// untilMergedJSONKeys returns v's marshalled top-level keys, sorted.
func untilMergedJSONKeys(t *testing.T, v any) []string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func untilMergedPropKeys(s untilMergedOpenAPISchema) []string {
	keys := make([]string, 0, len(s.Properties))
	for k := range s.Properties {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// TestOpenAPI_RunDispatchHoldUntilMergedDocumented (O1): the request field,
// the target schema, the projection fields and the 422 code with every
// refusal reason are documented, each derived from the server's own types
// and constants.
func TestOpenAPI_RunDispatchHoldUntilMergedDocumented(t *testing.T) {
	doc := untilMergedLoadOpenAPI(t)
	schemas := doc.Components.Schemas

	// Request: exactly the handler's decoded keys, closed, with until_merged
	// a bounded array (1..untilMergedMaxTargets).
	req := schemas["RunDispatchHoldRequest"]
	wantReq := untilMergedJSONKeys(t, runDispatchHoldRequest{UntilMerged: json.RawMessage(`["#1"]`)})
	if got := untilMergedPropKeys(req); strings.Join(got, ",") != strings.Join(wantReq, ",") {
		t.Errorf("RunDispatchHoldRequest properties = %v; want the handler's keys %v", got, wantReq)
	}
	if req.AdditionalProperties == nil || *req.AdditionalProperties {
		t.Error("RunDispatchHoldRequest must keep additionalProperties: false")
	}
	um := req.Properties["until_merged"]
	if um.Type != "array" || um.MinItems == nil || *um.MinItems != 1 || um.MaxItems == nil || *um.MaxItems != untilMergedMaxTargets {
		t.Errorf("RunDispatchHoldRequest.until_merged = %+v; want an array with minItems 1 and maxItems %d", um, untilMergedMaxTargets)
	}

	// Projection: exactly runDispatchHoldPayload's keys with every
	// until_merged field populated; both lists reference the target schema.
	full := runDispatchHoldPayload{
		UntilMerged:              []untilMergedTargetState{{Ref: "#1"}},
		UntilMergedUnsatisfiable: []untilMergedTargetState{{Ref: "#1"}},
		UntilMergedSatisfied:     true,
		Setter:                   &dispatchHoldSetter{Kind: dispatchHoldSetterWatch},
		ExpiresAt:                &time.Time{},
		EvidencePaths:            []string{"p"},
	}
	// RunDispatchHold is a oneOf since #6198: the visible payload is its
	// closed RunDispatchHoldFull branch.
	hold := schemas["RunDispatchHoldFull"]
	if got, want := untilMergedPropKeys(hold), untilMergedJSONKeys(t, full); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("RunDispatchHoldFull properties = %v; want the payload's keys %v", got, want)
	}
	if hold.AdditionalProperties == nil || *hold.AdditionalProperties {
		t.Error("RunDispatchHoldFull must set additionalProperties: false (a mixed payload must match neither oneOf branch)")
	}
	for _, k := range []string{"until_merged", "until_merged_unsatisfiable"} {
		p := hold.Properties[k]
		if p.Type != "array" || p.Items["$ref"] != "#/components/schemas/RunDispatchHoldTarget" {
			t.Errorf("RunDispatchHoldFull.%s = %+v; want an array of RunDispatchHoldTarget", k, p)
		}
	}
	if hold.Properties["until_merged_satisfied"].Type != "boolean" {
		t.Error("RunDispatchHoldFull.until_merged_satisfied must be a boolean")
	}

	// Target: exactly untilMergedTargetState's keys; the state and reason
	// enums are exactly the evaluator's tokens.
	target := schemas["RunDispatchHoldTarget"]
	wantTarget := untilMergedJSONKeys(t, untilMergedTargetState{Ref: "#1", RunID: "r", PRNumber: 1, State: "pending", Reason: "x"})
	if got := untilMergedPropKeys(target); strings.Join(got, ",") != strings.Join(wantTarget, ",") {
		t.Errorf("RunDispatchHoldTarget properties = %v; want %v", got, wantTarget)
	}
	wantStates := []string{untilMergedStatePending, untilMergedStateMerged, untilMergedStateUnsatisfiable, untilMergedStateUnknown}
	if got := target.Properties["state"].Enum; strings.Join(got, ",") != strings.Join(wantStates, ",") {
		t.Errorf("RunDispatchHoldTarget.state enum = %v; want %v", got, wantStates)
	}
	wantReasons := []string{untilMergedReasonRunCancelled, untilMergedReasonRunFailed, untilMergedReasonPRClosed}
	if got := target.Properties["reason"].Enum; strings.Join(got, ",") != strings.Join(wantReasons, ",") {
		t.Errorf("RunDispatchHoldTarget.reason enum = %v; want %v", got, wantReasons)
	}
	if strings.Join(target.Required, ",") != "ref,run_id,state" {
		t.Errorf("RunDispatchHoldTarget required = %v; want [ref run_id state]", target.Required)
	}

	// Route: the 422 names the code and every refusal reason; the 503 names
	// the missing guarded append; the summary names the release condition.
	node, ok := doc.Paths["/v0/runs/{run_id}/dispatch-hold"]["post"]
	if !ok {
		t.Fatal("POST /v0/runs/{run_id}/dispatch-hold is not documented")
	}
	var op untilMergedOpenAPIOp
	if err := node.Decode(&op); err != nil {
		t.Fatalf("decode the dispatch-hold operation: %v", err)
	}
	if !strings.Contains(op.Summary, "until named runs or PRs merge") {
		t.Errorf("summary %q does not name the until_merged release condition", op.Summary)
	}
	r422 := op.Responses["422"].Description
	for _, want := range []string{runDispatchHoldCodeUntilMergedTarget,
		untilMergedRefuseNotFound, untilMergedRefuseNoRunForPR, untilMergedRefuseLineage,
		untilMergedRefuseDecomposition, untilMergedRefuseCannotMerge, untilMergedRefuseAlreadyMerged} {
		if !strings.Contains(r422, "`"+want+"`") {
			t.Errorf("422 description does not name `%s`: %q", want, r422)
		}
	}
	if !strings.Contains(op.Responses["503"].Description, "guarded append") {
		t.Errorf("503 description %q does not name the missing atomic guarded append", op.Responses["503"].Description)
	}
	for _, want := range []string{runDispatchHoldReasonUntilMerged, runDispatchHoldSystemActor, CategoryRunDispatchHoldUntilMergedUnsatisfiable, "clears_set_sequence"} {
		if !strings.Contains(op.Description, want) {
			t.Errorf("route description does not name %q", want)
		}
	}
}

// TestOpenAPI_RunDispatchHoldWatchCodesDocumented (#5714): the request's
// renew action and bounds, the response's notice fields, every new refusal
// code under its status, and the expiry / supersede release tokens are
// documented.
func TestOpenAPI_RunDispatchHoldWatchCodesDocumented(t *testing.T) {
	doc := untilMergedLoadOpenAPI(t)
	schemas := doc.Components.Schemas
	req := schemas["RunDispatchHoldRequest"]
	if got := strings.Join(req.Properties["action"].Enum, ","); got != "set,clear,renew" {
		t.Errorf("RunDispatchHoldRequest.action enum = %s; want set,clear,renew", got)
	}
	if em := req.Properties["evidence_paths"]; em.MaxItems == nil || *em.MaxItems != holdEvidenceMaxPaths {
		t.Errorf("RunDispatchHoldRequest.evidence_paths maxItems = %+v; want %d", em.MaxItems, holdEvidenceMaxPaths)
	}
	resp := schemas["RunDispatchHoldResponse"]
	want := untilMergedJSONKeys(t, runDispatchHoldResponse{DispatchHold: &runDispatchHoldPayload{}, DispatchHoldUnavailable: true, AuditSequence: 1, NoticeSequence: 1, NoticeUnavailable: true})
	if got := untilMergedPropKeys(resp); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("RunDispatchHoldResponse properties = %v; want %v", got, want)
	}
	node, ok := doc.Paths["/v0/runs/{run_id}/dispatch-hold"]["post"]
	if !ok {
		t.Fatal("POST /v0/runs/{run_id}/dispatch-hold is not documented")
	}
	var op untilMergedOpenAPIOp
	if err := node.Decode(&op); err != nil {
		t.Fatalf("decode the dispatch-hold operation: %v", err)
	}
	for status, codes := range map[string][]string{
		"403": {dispatchHoldCodeClearForbidden, dispatchHoldCodeRenewForbidden, dispatchHoldCodeSupersedeForbidden, watchHoldCodeNotOwned},
		"409": {dispatchHoldCodeNotRenewable, dispatchHoldCodeExpired, dispatchHoldCodeReasonNotFresh, dispatchHoldCodeRenewShortens,
			watchHoldCodeHotfixItem, watchHoldCodeLineageUnresolved, watchHoldCodeResetLimit, watchHoldCodeReasonNotFresh},
		"422": {watchHoldCodeReleaseRequired, watchHoldCodeEvidenceRequired},
		"503": {dispatchHoldCodeClearUnevaluable, watchHoldCodeLineageUnavailable, watchHoldCodeSeatUnverifiable},
	} {
		for _, c := range codes {
			if !strings.Contains(op.Responses[status].Description, "`"+c+"`") {
				t.Errorf("%s description does not name `%s`", status, c)
			}
		}
	}
	for _, want := range []string{dispatchHoldReleaseExpired, dispatchHoldReleaseSuperseded, "supersedes_watch_set_sequence", "superseded_by_set_sequence", CategoryRunDispatchHoldClearRefused, "episode_sequence"} {
		if !strings.Contains(op.Description, want) {
			t.Errorf("route description does not name %q", want)
		}
	}
}

// untilMergedFlatten collapses runs of whitespace, so a YAML block scalar's
// line wrapping does not decide a phrase match.
func untilMergedFlatten(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// TestOpenAPI_RunDispatchHoldRedactedShapeDocumented (#6198): RunDispatchHold
// is exactly oneOf [RunDispatchHoldFull, RunDispatchHoldRedacted]; the
// redacted branch is closed and carries exactly the keys the server marshals
// for redactedInheritedDispatchHold(), both required and both enum [true];
// the full branch is closed and has no held key, so a mixed payload matches
// neither branch; and the schema and the marker's 409 name the redaction.
func TestOpenAPI_RunDispatchHoldRedactedShapeDocumented(t *testing.T) {
	doc := untilMergedLoadOpenAPI(t)
	schemas := doc.Components.Schemas

	wrapper, ok := schemas["RunDispatchHold"]
	if !ok {
		t.Fatal("RunDispatchHold is not documented")
	}
	refs := make([]string, 0, len(wrapper.OneOf))
	for _, b := range wrapper.OneOf {
		refs = append(refs, b.Ref)
	}
	wantRefs := []string{"#/components/schemas/RunDispatchHoldFull", "#/components/schemas/RunDispatchHoldRedacted"}
	if strings.Join(refs, ",") != strings.Join(wantRefs, ",") {
		t.Errorf("RunDispatchHold oneOf = %v; want exactly %v", refs, wantRefs)
	}
	if len(wrapper.Properties) != 0 || len(wrapper.Required) != 0 {
		t.Errorf("RunDispatchHold must carry only the oneOf, got properties %v required %v", untilMergedPropKeys(wrapper), wrapper.Required)
	}
	desc := untilMergedFlatten(wrapper.Description)
	for _, want := range []string{
		`{"held": true, "inherited": true}`,
		"could this caller GET the ancestor directly",
		"EXACT account match",
		"repository visibility",
		"A visibility evaluation fault redacts",
	} {
		if !strings.Contains(desc, want) {
			t.Errorf("RunDispatchHold description does not name %q", want)
		}
	}

	// Redacted: exactly the server's redacted marshal keys, closed, both
	// required, both a boolean pinned to true.
	red, ok := schemas["RunDispatchHoldRedacted"]
	if !ok {
		t.Fatal("RunDispatchHoldRedacted is not documented")
	}
	wantKeys := untilMergedJSONKeys(t, redactedInheritedDispatchHold())
	if got := untilMergedPropKeys(red); strings.Join(got, ",") != strings.Join(wantKeys, ",") {
		t.Errorf("RunDispatchHoldRedacted properties = %v; want the server's redacted keys %v", got, wantKeys)
	}
	if red.AdditionalProperties == nil || *red.AdditionalProperties {
		t.Error("RunDispatchHoldRedacted must set additionalProperties: false")
	}
	req := append([]string(nil), red.Required...)
	sort.Strings(req)
	if strings.Join(req, ",") != strings.Join(wantKeys, ",") {
		t.Errorf("RunDispatchHoldRedacted required = %v; want %v", red.Required, wantKeys)
	}
	var redEnums struct {
		Components struct {
			Schemas struct {
				Redacted struct {
					Properties map[string]struct {
						Type string `yaml:"type"`
						Enum []any  `yaml:"enum"`
					} `yaml:"properties"`
				} `yaml:"RunDispatchHoldRedacted"`
			} `yaml:"schemas"`
		} `yaml:"components"`
	}
	raw, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "docs", "api", "v0.openapi.yaml"))
	if err != nil {
		t.Fatalf("read openapi: %v", err)
	}
	if err := yaml.Unmarshal(raw, &redEnums); err != nil {
		t.Fatalf("parse openapi: %v", err)
	}
	for _, k := range wantKeys {
		p := redEnums.Components.Schemas.Redacted.Properties[k]
		if p.Type != "boolean" || len(p.Enum) != 1 || p.Enum[0] != true {
			t.Errorf("RunDispatchHoldRedacted.%s = %+v; want type boolean, enum [true]", k, p)
		}
	}

	// Full: closed, and no held key (the key that marks the redacted branch).
	full := schemas["RunDispatchHoldFull"]
	if full.AdditionalProperties == nil || *full.AdditionalProperties {
		t.Error("RunDispatchHoldFull must set additionalProperties: false")
	}
	if _, ok := full.Properties["held"]; ok {
		t.Error("RunDispatchHoldFull must not declare held (it marks RunDispatchHoldRedacted)")
	}

	// The marker's 409 names the redacted details and the rule.
	node, ok := doc.Paths["/v0/runs/{run_id}/stages/{stage_id}/host-dispatch"]["post"]
	if !ok {
		t.Fatal("POST /v0/runs/{run_id}/stages/{stage_id}/host-dispatch is not documented")
	}
	var marker untilMergedOpenAPIOp
	if err := node.Decode(&marker); err != nil {
		t.Fatalf("decode the host-dispatch operation: %v", err)
	}
	r409 := untilMergedFlatten(marker.Responses["409"].Description)
	for _, want := range []string{
		"`details` is exactly `{run_id, stage_id, held: true, inherited: true}`",
		"could not GET directly",
		"the message names no ancestor",
	} {
		if !strings.Contains(r409, want) {
			t.Errorf("host-dispatch 409 description does not name %q", want)
		}
	}

	// The dispatch-hold route names the redacted shape on its own response.
	hnode, ok := doc.Paths["/v0/runs/{run_id}/dispatch-hold"]["post"]
	if !ok {
		t.Fatal("POST /v0/runs/{run_id}/dispatch-hold is not documented")
	}
	var hop untilMergedOpenAPIOp
	if err := hnode.Decode(&hop); err != nil {
		t.Fatalf("decode the dispatch-hold operation: %v", err)
	}
	if !strings.Contains(untilMergedFlatten(hop.Description), "redacted to `{\"held\": true, \"inherited\": true}`") {
		t.Error("dispatch-hold route description does not name the redacted shape")
	}
}
