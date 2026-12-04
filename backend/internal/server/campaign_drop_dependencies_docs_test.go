package server

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/google/uuid"
	"go.yaml.in/yaml/v3"

	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
)

// campaign_drop_dependencies_docs_test.go pins the documentation of POST
// /v0/campaigns/{campaign_id}/drop-dependencies (E86.95 / #4512) to the
// handler, and drives the route through the REAL mux. A refusal code added to
// campaign_drop_dependencies.go (its ladder or mapDropError) without its docs
// fails here, naming the sites to update:
//
//   - docs/api/v0.openapi.yaml: the route, its request and result schemas, and
//     every refusal code in the operation's responses;
//   - docs/api/v0.md: the route line and an error-table row per new code;
//   - site/src/content/docs/reference/api.md: regenerate with
//     scripts/gen-site-reference (never hand-edited).

const dropDocsOpenAPIPath = "../../../docs/api/v0.openapi.yaml"
const dropDocsV0MDPath = "../../../docs/api/v0.md"
const dropDocsRoute = "/v0/campaigns/{campaign_id}/drop-dependencies"

// dropLadderCodes are the refusal-ladder codes handleDropCampaignDependencies
// answers before the error map (401 rides the shared Unauthorized response).
var dropLadderCodes = []string{
	"campaign_repo_unconfigured", "insufficient_scope", "run_token_forbidden",
	"validation_failed", "campaign_item_ref_invalid", "campaign_not_found",
	"account_forbidden", "repo_forbidden",
}

// dropErrorMapCodes derives every code mapDropError answers by driving it
// with each drop sentinel and an unexpected error, so a new arm is covered
// without editing this list by hand.
func dropErrorMapCodes(t *testing.T) []string {
	t.Helper()
	errs := []error{
		campaign.ErrDropUnrecorded,
		&campaign.ItemNotDroppableError{IssueRef: "issue:10", State: campaign.ItemStateRunning},
		&campaign.DependencyNotHeldError{Refs: []string{"issue:7"}},
		&campaign.UnsafeDependencyDropError{Targets: []campaign.UnsafeDropTarget{{Ref: "issue:11", State: campaign.ItemStatePending}}},
		campaign.ErrCampaignItemNotFound,
		campaign.ErrCampaignNotFound,
		campaign.InvalidTransitionError{Kind: "campaign", From: "cancelled", To: "drop_dependencies"},
		campaign.ErrInvalidDependencyRef,
		campaign.ErrDropInvalid,
		errors.New("unexpected"),
	}
	seen := map[string]bool{}
	var out []string
	for _, err := range errs {
		ref := mapDropError(uuid.New(), "issue:10", err)
		if ref == nil || ref.Code == "" {
			t.Fatalf("mapDropError(%v) = %+v, want a code", err, ref)
		}
		if !seen[ref.Code] {
			seen[ref.Code] = true
			out = append(out, ref.Code)
		}
	}
	return out
}

// TestOpenAPI_CampaignDropDependenciesDocumented pins the route, its request
// and result schemas, every refusal code in the operation, and the v0.md route
// line and error-table rows.
func TestOpenAPI_CampaignDropDependenciesDocumented(t *testing.T) {
	raw, err := os.ReadFile(dropDocsOpenAPIPath)
	if err != nil {
		t.Fatalf("read %s: %v", dropDocsOpenAPIPath, err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse %s: %v", dropDocsOpenAPIPath, err)
	}
	at := func(path ...string) map[string]any {
		t.Helper()
		cur := doc
		for _, k := range path {
			next, ok := cur[k].(map[string]any)
			if !ok {
				t.Fatalf("docs/api/v0.openapi.yaml: no mapping at %s", strings.Join(path, " > "))
			}
			cur = next
		}
		return cur
	}
	op := at("paths", dropDocsRoute, "post")
	if op["operationId"] != "dropCampaignDependencies" {
		t.Errorf("docs/api/v0.openapi.yaml: operationId = %v, want dropCampaignDependencies", op["operationId"])
	}
	opYAML, err := yaml.Marshal(op)
	if err != nil {
		t.Fatalf("marshal operation: %v", err)
	}
	codes := append(append([]string{}, dropLadderCodes...), dropErrorMapCodes(t)...)
	for _, code := range codes {
		if !strings.Contains(string(opYAML), code) {
			t.Errorf("docs/api/v0.openapi.yaml POST %s does not name refusal code %q", dropDocsRoute, code)
		}
	}
	if !strings.Contains(string(opYAML), "write:campaigns") {
		t.Errorf("docs/api/v0.openapi.yaml POST %s does not name the write:campaigns scope", dropDocsRoute)
	}
	responses := at("paths", dropDocsRoute, "post", "responses")
	for _, status := range []string{"200", "400", "401", "403", "404", "409", "422", "500", "503"} {
		if _, ok := responses[status]; !ok {
			t.Errorf("docs/api/v0.openapi.yaml POST %s has no %s response", dropDocsRoute, status)
		}
	}

	req := at("components", "schemas", "DropCampaignDependenciesRequest")
	if req["additionalProperties"] != false {
		t.Errorf("DropCampaignDependenciesRequest additionalProperties = %v, want false (the handler refuses unknown fields)", req["additionalProperties"])
	}
	if got := req["required"]; !reflect.DeepEqual(got, []any{"item", "refs"}) {
		t.Errorf("DropCampaignDependenciesRequest required = %v, want [item refs]", got)
	}
	props := at("components", "schemas", "DropCampaignDependenciesRequest", "properties")
	wantReq := jsonFieldNames(reflect.TypeOf(dropCampaignDependenciesRequest{}))
	if got := sortedKeys(props); !reflect.DeepEqual(got, wantReq) {
		t.Errorf("DropCampaignDependenciesRequest properties = %v, want the handler's body fields %v", got, wantReq)
	}
	refs := at("components", "schemas", "DropCampaignDependenciesRequest", "properties", "refs")
	if refs["maxItems"] != maxDropDependencyRefs || refs["minItems"] != 1 {
		t.Errorf("refs bounds = %v..%v, want 1..%d", refs["minItems"], refs["maxItems"], maxDropDependencyRefs)
	}
	if reason := at("components", "schemas", "DropCampaignDependenciesRequest", "properties", "reason"); reason["maxLength"] != maxDropReasonBytes {
		t.Errorf("reason maxLength = %v, want %d", reason["maxLength"], maxDropReasonBytes)
	}
	res := at("components", "schemas", "DropCampaignDependenciesResult", "properties")
	wantRes := jsonFieldNames(reflect.TypeOf(dropCampaignDependenciesResponse{}))
	if got := sortedKeys(res); !reflect.DeepEqual(got, wantRes) {
		t.Errorf("DropCampaignDependenciesResult properties = %v, want the handler's response fields %v", got, wantRes)
	}
	shape := at("components", "schemas", "DroppedCampaignDependency", "properties", "shape")
	if got := shape["enum"]; !reflect.DeepEqual(got, []any{campaign.DropShapeExternal, campaign.DropShapeCancelledMember}) {
		t.Errorf("DroppedCampaignDependency shape enum = %v, want [external cancelled_member]", got)
	}

	md, err := os.ReadFile(dropDocsV0MDPath)
	if err != nil {
		t.Fatalf("read %s: %v", dropDocsV0MDPath, err)
	}
	if !strings.Contains(string(md), "POST   "+dropDocsRoute) {
		t.Errorf("docs/api/v0.md has no route line for POST %s", dropDocsRoute)
	}
	for _, code := range []string{"campaign_item_started", "campaign_dependency_not_held", "campaign_dependency_drop_unsafe", "campaign_terminal"} {
		if !strings.Contains(string(md), "| `"+code+"` |") {
			t.Errorf("docs/api/v0.md has no error-table row for %q", code)
		}
	}
}

// jsonFieldNames returns a struct type's JSON field names, sorted.
func jsonFieldNames(rt reflect.Type) []string {
	var out []string
	for i := 0; i < rt.NumField(); i++ {
		name, _, _ := strings.Cut(rt.Field(i).Tag.Get("json"), ",")
		if name != "" && name != "-" {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

func sortedKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// TestDropCampaignDependencies_ThroughRealMux drives s.Handler() with a real
// Authorization header, crossing bearerAuth, the Go 1.22 method+wildcard
// pattern, the strict decoder, the handler and the JSON wire: a
// write:campaigns bearer releases the held edge (200, one audit row), a
// read-only bearer is refused 403 insufficient_scope with nothing written, and
// a GET on the POST-only pattern is 405.
func TestDropCampaignDependencies_ThroughRealMux(t *testing.T) {
	post := func(h *appendHarness, c *campaign.Campaign, bearer string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v0/campaigns/"+c.ID.String()+"/drop-dependencies", strings.NewReader(dropExternal999))
		req.Header.Set("Authorization", "Bearer "+bearer)
		w := httptest.NewRecorder()
		h.s.Handler().ServeHTTP(w, req)
		return w
	}

	t.Run("write_campaigns_bearer", func(t *testing.T) {
		api := stubToken("write:campaigns")
		h := newAppendHarness(t, Config{APITokenRepo: api})
		c := h.seed(cItem("issue:10", []string{"issue:999"}, campaign.ItemStatePending))
		w := post(h, c, api.tok.PlainText)
		if w.Code != http.StatusOK {
			t.Fatalf("drop = %d %s, want 200", w.Code, w.Body.String())
		}
		b := decodeDrop(t, w)
		if b.Eligibility != "eligible" || len(b.Dropped) != 1 || b.Dropped[0].Ref != "issue:999" || b.Dropped[0].Shape != campaign.DropShapeExternal {
			t.Errorf("response = %+v, want issue:999 dropped external, eligible", b)
		}
		if got := h.itemDeps(c.ID, "issue:10"); len(got) != 0 {
			t.Errorf("depends_on = %v, want empty", got)
		}
		if n := h.aud.count(categoryCampaignDependenciesDropped); n != 1 {
			t.Errorf("campaign_dependencies_dropped rows = %d, want 1", n)
		}
	})

	t.Run("read_only_bearer", func(t *testing.T) {
		api := stubToken("read:campaigns")
		h := newAppendHarness(t, Config{APITokenRepo: api})
		c := h.seed(cItem("issue:10", []string{"issue:999"}, campaign.ItemStatePending))
		w := post(h, c, api.tok.PlainText)
		if w.Code != http.StatusForbidden || decodeCampaignError(t, w) != "insufficient_scope" {
			t.Fatalf("drop = %d %s, want 403 insufficient_scope", w.Code, w.Body.String())
		}
		if got := h.itemDeps(c.ID, "issue:10"); !reflect.DeepEqual(got, []string{"issue:999"}) || h.repo.droppedCount() != 0 ||
			h.aud.count(categoryCampaignDependenciesDropped) != 0 {
			t.Errorf("refusal wrote: depends_on %v, drops %d, rows %d", got, h.repo.droppedCount(), h.aud.count(categoryCampaignDependenciesDropped))
		}
	})

	t.Run("get_is_not_routed", func(t *testing.T) {
		api := stubToken("write:campaigns")
		h := newAppendHarness(t, Config{APITokenRepo: api})
		c := h.seed(cItem("issue:10", []string{"issue:999"}, campaign.ItemStatePending))
		req := httptest.NewRequest(http.MethodGet, "/v0/campaigns/"+c.ID.String()+"/drop-dependencies", nil)
		req.Header.Set("Authorization", "Bearer "+api.tok.PlainText)
		w := httptest.NewRecorder()
		h.s.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusMethodNotAllowed {
			t.Errorf("GET = %d %s, want 405 (POST-only pattern)", w.Code, w.Body.String())
		}
	})
}
