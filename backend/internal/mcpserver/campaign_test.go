package mcpserver

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaigndriver"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concurrency"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	runpkg "github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/server"
	"github.com/kuhlman-labs/fishhawk/backend/internal/workmgmt"
	wmgithub "github.com/kuhlman-labs/fishhawk/backend/internal/workmgmt/github"
)

// --- fishhawk_start_campaign (E25.8 / #1447) ---

// TestStartCampaign_HappyPath_PostsBodyReturnsCampaign drives the whole
// tool→client→wire→decode chain in one test: the input struct's
// repo/epic_ref/pause_policy reach the backend request body, and the created
// Campaign decodes back out.
func TestStartCampaign_HappyPath_PostsBodyReturnsCampaign(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)

	_, out, err := r.startCampaign(context.Background(), nil, StartCampaignInput{
		Repo:        "kuhlman-labs/fishhawk",
		EpicRef:     "#25",
		PausePolicy: "pause_item",
	})
	if err != nil {
		t.Fatalf("startCampaign: %v", err)
	}
	if fb.createCampaignBody.Repo != "kuhlman-labs/fishhawk" ||
		fb.createCampaignBody.EpicRef != "#25" ||
		fb.createCampaignBody.PausePolicy != "pause_item" {
		t.Errorf("backend got body = %+v", fb.createCampaignBody)
	}
	if out.Campaign.ID == "" {
		t.Errorf("Campaign.ID empty; expected the fake to allocate one")
	}
	if out.Campaign.Repo != "kuhlman-labs/fishhawk" || out.Campaign.EpicRef != "#25" {
		t.Errorf("decoded Campaign = %+v", out.Campaign)
	}
	if out.Campaign.PausePolicy != "pause_item" {
		t.Errorf("Campaign.PausePolicy = %q, want pause_item", out.Campaign.PausePolicy)
	}
}

// TestStartCampaign_ThreadsWorkingDirThroughRealClient drives the PRODUCTION
// path — the tool handler → the real apiClient → the wire — and asserts the
// campaign-level binding (E48.87 / #2527) arrives in the POST body. It is
// deliberately NOT a body the test constructed and handed to the client: a test
// that marshals campaignCreateRequest itself cannot detect
// StartCampaignInput.WorkingDir never being threaded into the CreateCampaign
// call, which is exactly the seam that breaks. An un-cleaned absolute value is
// used so the Clean is pinned too, and the omitted case proves an unbound
// campaign sends no working_dir key at all.
//
// Counterfactual: drop `workingDir` from the r.api.CreateCampaign argument list
// (pass "") → the POST body carries no binding → RED.
func TestStartCampaign_ThreadsWorkingDirThroughRealClient(t *testing.T) {
	t.Parallel()
	t.Run("bound", func(t *testing.T) {
		fb, srv := newFakeBackend(t)
		r := newResolver(srv, nil)

		base := t.TempDir()
		uncleaned := base + "/./" // absolute but not cleaned
		_, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{
			Repo:       "kuhlman-labs/fishhawk",
			EpicRef:    "#25",
			WorkingDir: uncleaned,
		})
		if err != nil {
			t.Fatalf("startCampaign: %v", err)
		}
		if got := fb.createCampaignBody.WorkingDir; got != filepath.Clean(uncleaned) {
			t.Errorf("POST body working_dir = %q, want the cleaned %q — the tool must thread StartCampaignInput.WorkingDir into the client call", got, filepath.Clean(uncleaned))
		}
	})

	t.Run("omitted_sends_no_key", func(t *testing.T) {
		fb, srv := newFakeBackend(t)
		r := newResolver(srv, nil)

		_, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{
			Repo: "kuhlman-labs/fishhawk", EpicRef: "#25",
		})
		if err != nil {
			t.Fatalf("startCampaign: %v", err)
		}
		if got := fb.createCampaignBody.WorkingDir; got != "" {
			t.Errorf("POST body working_dir = %q, want empty (an unbound campaign sends no binding)", got)
		}
	})
}

// TestStartCampaign_ThreadsRunnerKindThroughRealClient drives the REAL
// startCampaign handler through the REAL apiClient (#4485): runner_kind reaches
// the POST body trimmed, the response's campaign.runner_kind decodes onto the
// tool output, and an omitted value sends no runner_kind (never defaulted
// client-side).
func TestStartCampaign_ThreadsRunnerKindThroughRealClient(t *testing.T) {
	t.Parallel()
	t.Run("recorded", func(t *testing.T) {
		fb, srv := newFakeBackend(t)
		fb.createCampaignResp = Campaign{
			ID: uuid.NewString(), Repo: "acme/widgets", EpicRef: "#25", State: "pending",
			PausePolicy: "pause_campaign", RunnerKind: "local",
		}
		r := newResolver(srv, nil)

		_, out, err := r.startCampaign(context.Background(), nil, StartCampaignInput{
			Repo: "acme/widgets", EpicRef: "#25", RunnerKind: " local ",
		})
		if err != nil {
			t.Fatalf("startCampaign: %v", err)
		}
		if got := fb.createCampaignBody.RunnerKind; got != "local" {
			t.Errorf("POST body runner_kind = %q, want the trimmed \"local\"", got)
		}
		if out.Campaign.RunnerKind != "local" {
			t.Errorf("tool output campaign.runner_kind = %q, want local", out.Campaign.RunnerKind)
		}
	})

	t.Run("omitted_sends_none", func(t *testing.T) {
		fb, srv := newFakeBackend(t)
		r := newResolver(srv, nil)

		if _, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{
			Repo: "acme/widgets", EpicRef: "#25", WorkingDir: t.TempDir(),
		}); err != nil {
			t.Fatalf("startCampaign: %v", err)
		}
		if got := fb.createCampaignBody.RunnerKind; got != "" {
			t.Errorf("POST body runner_kind = %q, want empty (never defaulted client-side)", got)
		}
	})
}

// TestStartCampaignItemRun_SurfacesRunnerKindResolution: the backend's
// runner_kind_resolution reaches the tool output through the real client.
func TestStartCampaignItemRun_SurfacesRunnerKindResolution(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	fb.startCampaignItemRunResp = StartCampaignItemRunResult{
		RunnerKindResolution: &campaignRunnerKindResolution{RunnerKind: "local", Source: "campaign_working_dir"},
	}
	r := newResolver(srv, nil)

	_, out, err := r.startCampaignItemRun(context.Background(), nil, StartCampaignItemRunInput{
		CampaignID: uuid.NewString(), IssueRef: "issue:1", WorkflowID: "feature_change",
	})
	if err != nil {
		t.Fatalf("startCampaignItemRun: %v", err)
	}
	if out.RunnerKindResolution == nil ||
		*out.RunnerKindResolution != (campaignRunnerKindResolution{RunnerKind: "local", Source: "campaign_working_dir"}) {
		t.Errorf("tool output runner_kind_resolution = %+v, want {local campaign_working_dir}", out.RunnerKindResolution)
	}
	if fb.startCampaignItemRunBody.RunnerKind != "" {
		t.Errorf("POST body runner_kind = %q, want empty (never defaulted client-side)", fb.startCampaignItemRunBody.RunnerKind)
	}
}

// campaignScratchCheckout is a real git checkout on main with
// refs/remotes/origin/HEAD resolving to origin/main at HEAD, so it is clean on
// its base. dirtySpec adds an untracked .fishhawk/workflows.yaml and moves HEAD
// to a feature branch, so W1, W2 and W3 all fire.
func campaignScratchCheckout(t *testing.T, dirtySpec bool) string {
	t.Helper()
	dir := newRealGitRepo(t)
	realGit(t, dir, "branch", "-M", "main")
	realGit(t, dir, "update-ref", "refs/remotes/origin/main", "HEAD")
	realGit(t, dir, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
	if dirtySpec {
		realGit(t, dir, "checkout", "-q", "-b", "feature")
		if err := os.MkdirAll(filepath.Join(dir, ".fishhawk"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".fishhawk", "workflows.yaml"), []byte("version: 2\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// assertCampaignCheckoutWording pins approval condition C1 on a campaign
// surface's warnings for the dirty .fishhawk/ fixture: W2 says the edit is
// INVISIBLE until committed and pushed, and neither W2 nor W3 claims the spec
// was read from (or pinned out of) the checkout.
func assertCampaignCheckoutWording(t *testing.T, ws []string) {
	t.Helper()
	text := strings.Join(ws, "\n")
	for _, want := range []string{w1Marker, `".fishhawk/`, w2Marker, "INVISIBLE to the run until it is committed and pushed to the base branch", "from the forge at workflow_ref", w3Marker, `HEAD is on branch "feature", not "main"`} {
		if !strings.Contains(text, want) {
			t.Errorf("campaign checkout_warnings must say %q:\n%s", want, text)
		}
	}
	for _, bad := range []string{"WORKING-TREE", "This run pinned", "read from this checkout"} {
		if strings.Contains(text, bad) {
			t.Errorf("campaign checkout_warnings must not claim %q:\n%s", bad, text)
		}
	}
}

// TestStartCampaign_CheckoutWarnings_Wired crosses startCampaign → the real
// probe → checkout_warnings against a real scratch checkout (criterion
// start-campaign-reports-checkout-warnings): a dirty .fishhawk/ fixture off its
// base reports in the campaign wording, a clean checkout on its base omits the
// field, and the campaign is created either way.
func TestStartCampaign_CheckoutWarnings_Wired(t *testing.T) {
	t.Parallel()
	start := func(t *testing.T, wd string) StartCampaignOutput {
		t.Helper()
		fb, srv := newFakeBackend(t)
		r := newResolver(srv, nil)
		_, out, err := r.startCampaign(context.Background(), nil, StartCampaignInput{
			Repo: "kuhlman-labs/fishhawk", EpicRef: "#25", WorkingDir: wd,
		})
		if err != nil {
			t.Fatalf("startCampaign: %v", err)
		}
		if out.Campaign.ID == "" || fb.createCampaignBody.WorkingDir != wd {
			t.Fatalf("the campaign must be created with its binding regardless of hygiene: %+v / %+v", out.Campaign, fb.createCampaignBody)
		}
		return out
	}
	t.Run("dirty_fishhawk_off_base_warns_campaign_wording", func(t *testing.T) {
		assertCampaignCheckoutWording(t, start(t, campaignScratchCheckout(t, true)).CheckoutWarnings)
	})
	t.Run("clean_on_base_omits_field", func(t *testing.T) {
		out := start(t, campaignScratchCheckout(t, false))
		raw, err := json.Marshal(out)
		if err != nil {
			t.Fatal(err)
		}
		if out.CheckoutWarnings != nil || strings.Contains(string(raw), "checkout_warnings") {
			t.Errorf("a clean checkout on its base must omit checkout_warnings: %s", raw)
		}
	})
}

// TestStartCampaignItemRun_CheckoutWarnings_Wired crosses startCampaignItemRun
// → the real probe → checkout_warnings on the binding the MINTED run carries
// (here the campaign's, with no per-item value), in the campaign wording. A
// clean checkout leaves the non-omitempty field null (approval condition C2
// keeps it on the wire), and the run is minted either way.
func TestStartCampaignItemRun_CheckoutWarnings_Wired(t *testing.T) {
	t.Parallel()
	start := func(t *testing.T, bound string) StartCampaignItemRunOutput {
		t.Helper()
		fb, srv := newFakeBackend(t)
		runID := uuid.NewString()
		fb.startCampaignItemRunResp = StartCampaignItemRunResult{
			Run:  Run{ID: runID, Repo: "x/y", State: "pending", WorkingDir: bound},
			Item: CampaignItem{ID: uuid.NewString(), IssueRef: "issue:1", RunID: runID, State: "running"},
		}
		r := newResolver(srv, nil)
		_, out, err := r.startCampaignItemRun(context.Background(), nil, StartCampaignItemRunInput{
			CampaignID: uuid.NewString(), IssueRef: "issue:1", WorkflowID: "feature_change",
		})
		if err != nil {
			t.Fatalf("startCampaignItemRun: %v", err)
		}
		if out.Run.ID != runID {
			t.Fatalf("the run must be minted regardless of hygiene: %+v", out.Run)
		}
		return out
	}
	t.Run("dirty_fishhawk_off_base_warns_campaign_wording", func(t *testing.T) {
		assertCampaignCheckoutWording(t, start(t, campaignScratchCheckout(t, true)).CheckoutWarnings)
	})
	t.Run("clean_on_base_null_on_the_wire", func(t *testing.T) {
		out := start(t, campaignScratchCheckout(t, false))
		raw, err := json.Marshal(out)
		if err != nil {
			t.Fatal(err)
		}
		if out.CheckoutWarnings != nil || !strings.Contains(string(raw), `"checkout_warnings":null`) {
			t.Errorf("a clean checkout must render checkout_warnings null (non-omitempty): %s", raw)
		}
	})
}

// TestStartCampaignItemRun_CheckoutWarnings_SurviveFloor pins approval
// condition C2 at the ADR-077 floor tier: warnings set before bounding are
// carried in reduced form (truncated to floorCarryCollectionCap, each capped),
// never zeroed, and the reduction is itemised as a computed entry with no
// pointer.
func TestStartCampaignItemRun_CheckoutWarnings_SurviveFloor(t *testing.T) {
	t.Parallel()
	in := campaignItemFloorFixture(uuid.NewString(), 1)
	in.CheckoutWarnings = nil
	for i := 0; i < floorCarryCollectionCap+2; i++ {
		in.CheckoutWarnings = append(in.CheckoutWarnings, fmt.Sprintf("checkout hygiene: warning %d %s", i, strings.Repeat("w", 200)))
	}
	out := boundCampaignItemFloor(t, in, uuid.NewString(), mcpConvergenceFloorBytes)
	if out.Elisions == nil || out.Elisions.Tier != floorTierName {
		t.Fatalf("fixture must reach the floor tier: %+v", out.Elisions)
	}
	if len(out.CheckoutWarnings) == 0 || len(out.CheckoutWarnings) > floorCarryCollectionCap {
		t.Fatalf("checkout_warnings must survive the floor truncated to %d, got %d", floorCarryCollectionCap, len(out.CheckoutWarnings))
	}
	if !strings.HasPrefix(out.CheckoutWarnings[0], "checkout hygiene: warning 0") {
		t.Errorf("the carried warnings must be the leading originals, got %q", out.CheckoutWarnings[0])
	}
	var entry *ElidedField
	for i := range out.Elisions.Fields {
		if f := &out.Elisions.Fields[i]; f.Field == "checkout_warnings" {
			entry = f
		}
	}
	if entry == nil {
		t.Fatalf("the floor must itemise the checkout_warnings reduction: %+v", out.Elisions.Fields)
	}
	if entry.Class != string(classComputed) || entry.Pointer != "" {
		t.Errorf("checkout_warnings reduction must be computed with no pointer, got %+v", *entry)
	}
}

// TestStartCampaign_RelativeWorkingDir_Refused is counterfactual C5: the MCP
// start_campaign syntactic guard (E48.87 / #2527). A relative binding would be
// inherited by every item run in the batch, so it is refused BEFORE the backend
// is dialed — asserted through the explicit never-dialed seam
// (createCampaignCalls == 0) against a REACHABLE in-test server, which
// distinguishes a local refusal from a backend rejection or a connection error.
// Refused for any campaign, exactly as the per-item guard is refused for any
// runner_kind: a relative path is unresolvable no matter who consumes it.
//
// Counterfactual: delete the `!filepath.IsAbs(workingDir)` guard in startCampaign
// → the tool dials the backend and returns no error → RED on both the error
// assertion and the zero-request assertion.
func TestStartCampaign_RelativeWorkingDir_Refused(t *testing.T) {
	t.Parallel()
	// A REACHABLE in-test server that counts every request it receives. Pointing
	// at an unreachable address instead would make a connection error
	// indistinguishable from the guard firing.
	var requests int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&requests, 1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"` + uuid.NewString() + `","repo":"kuhlman-labs/fishhawk","epic_ref":"#25","state":"pending","pause_policy":"pause_campaign"}`))
	}))
	t.Cleanup(srv.Close)
	r := &runResolver{api: newAPIClient(config{backendURL: srv.URL, apiToken: "fhk_test"})}

	_, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{
		Repo:       "kuhlman-labs/fishhawk",
		EpicRef:    "#25",
		WorkingDir: "./sub", // relative
	})
	if err == nil || !strings.Contains(err.Error(), "working_dir") || !strings.Contains(err.Error(), "absolute") {
		t.Fatalf("err = %v, want a refusal naming working_dir and absolute", err)
	}
	if n := atomic.LoadInt32(&requests); n != 0 {
		t.Errorf("backend saw %d requests; a relative-path refusal must never dial the backend", n)
	}

	// Negative control: the SAME server, an ABSOLUTE working_dir → the guard does
	// not fire and the request goes through. Without this the guard could pass by
	// refusing every campaign.
	if _, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{
		Repo:       "kuhlman-labs/fishhawk",
		EpicRef:    "#25",
		WorkingDir: t.TempDir(),
	}); err != nil {
		t.Fatalf("absolute working_dir must be accepted, got %v", err)
	}
	if n := atomic.LoadInt32(&requests); n != 1 {
		t.Errorf("backend saw %d requests after the absolute call, want exactly 1", n)
	}
}

// TestStartCampaign_ItemsSubset_PostsItemsInBody pins the optional subset
// filter (#2003): a non-empty items list travels in the POST body verbatim so
// the backend scopes the campaign to just the named children.
func TestStartCampaign_ItemsSubset_PostsItemsInBody(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)

	_, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{
		Repo:    "kuhlman-labs/fishhawk",
		EpicRef: "#25",
		Items:   []string{"issue:101", "issue:102"},
	})
	if err != nil {
		t.Fatalf("startCampaign: %v", err)
	}
	if got := fb.createCampaignBody.Items; len(got) != 2 || got[0] != "issue:101" || got[1] != "issue:102" {
		t.Errorf("backend got items = %v, want [issue:101 issue:102]", got)
	}
}

// TestStartCampaign_OmittedItems_LeavesBodyEmpty pins the backward-compatible
// default: omitting items sends no items field (nil), so the backend sweeps
// every child.
func TestStartCampaign_OmittedItems_LeavesBodyEmpty(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)

	_, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{
		Repo:    "x/y",
		EpicRef: "#1",
	})
	if err != nil {
		t.Fatalf("startCampaign: %v", err)
	}
	if len(fb.createCampaignBody.Items) != 0 {
		t.Errorf("items = %v, want empty (omit sweeps every child)", fb.createCampaignBody.Items)
	}
}

// TestStartCampaign_ItemNotChild_MapsActionableError covers the new
// campaign_item_not_child wire code: a requested item that is not a child of
// the epic maps to an actionable client-side message naming the code and epic.
func TestStartCampaign_ItemNotChild_MapsActionableError(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	fb.createCampaignStatus = http.StatusUnprocessableEntity
	fb.createCampaignErr = `{"error":{"code":"campaign_item_not_child","message":"issue:999 is not a child of the epic"}}`
	r := newResolver(srv, nil)

	_, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{
		Repo: "x/y", EpicRef: "#25", Items: []string{"issue:999"},
	})
	if err == nil {
		t.Fatal("err = nil, want campaign_item_not_child mapping")
	}
	for _, want := range []string{"campaign_item_not_child", "child", "#25"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err %q missing %q", err.Error(), want)
		}
	}
}

// TestStartCampaign_InvalidItemRef_MapsActionableError covers the new
// campaign_item_ref_invalid wire code (#2176): a malformed items ref maps to an
// actionable client-side message naming the code and the ACCEPTED ref forms —
// and, because the code fires on the no-epic path too, WITHOUT assuming an
// epic_ref is present. Driven with NO EpicRef for exactly that reason.
//
// COUNTERFACTUAL (operator condition 4, plan step 8-v) — OBSERVED, not reasoned:
// deleting the `case "campaign_item_ref_invalid":` arm from the startCampaign
// code switch in campaign.go and running this test produced:
//
//	--- FAIL: TestStartCampaign_InvalidItemRef_MapsActionableError
//	campaign_test.go:260: err "create campaign: fishhawk: HTTP 422 (campaign_item_ref_invalid): ...not-a-ref... is not a valid issue ref" missing "101", missing "#101", missing "issue:101"
//
// (the generic apiError surface, with no remedy naming the accepted ref forms).
// Restored byte-identically; green again.
func TestStartCampaign_InvalidItemRef_MapsActionableError(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	fb.createCampaignStatus = http.StatusUnprocessableEntity
	fb.createCampaignErr = `{"error":{"code":"campaign_item_ref_invalid","message":"\"not-a-ref\" is not a valid issue ref"}}`
	r := newResolver(srv, nil)

	_, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{
		Repo: "x/y", Items: []string{"not-a-ref"},
	})
	if err == nil {
		t.Fatal("err = nil, want campaign_item_ref_invalid mapping")
	}
	// The code, the offending ref (from the backend message), and every accepted
	// ref form the remedy names.
	for _, want := range []string{"campaign_item_ref_invalid", "not-a-ref", "101", "#101", "issue:101"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err %q missing %q", err.Error(), want)
		}
	}
}

// --- epic_ref classifier + capability refusals (#3648) ---

// TestStartCampaign_GroupEpicRef_MapsItemsAlternative maps the backend's 422
// campaign_epic_ref_group_unsupported onto an operator remedy naming the items
// alternative, on a provider that DOES serve items mode
// (campaign_sources_supported=["items"]).
func TestStartCampaign_GroupEpicRef_MapsItemsAlternative(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	fb.createCampaignStatus = http.StatusUnprocessableEntity
	fb.createCampaignErr = `{"error":{"code":"campaign_epic_ref_group_unsupported","message":"group epics not modeled","details":{"epic_ref_form":"gitlab_group_epic","campaign_sources_supported":["items"]}}}`
	r := newResolver(srv, nil)

	_, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{Repo: "x/y", EpicRef: "mygroup&5"})
	if err == nil {
		t.Fatal("err = nil, want campaign_epic_ref_group_unsupported mapping")
	}
	for _, want := range []string{"campaign_epic_ref_group_unsupported", "group epic", "items"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err %q missing %q", err.Error(), want)
		}
	}
}

// TestStartCampaign_EpicRefInvalid_NamesThreeForms maps 422
// campaign_epic_ref_invalid onto a remedy naming the three accepted same-repo
// ref forms.
func TestStartCampaign_EpicRefInvalid_NamesThreeForms(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	fb.createCampaignStatus = http.StatusUnprocessableEntity
	fb.createCampaignErr = `{"error":{"code":"campaign_epic_ref_invalid","message":"not a recognized issue reference","details":{"epic_ref_form":"unrecognized"}}}`
	r := newResolver(srv, nil)

	_, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{Repo: "x/y", EpicRef: "abc"})
	if err == nil {
		t.Fatal("err = nil, want campaign_epic_ref_invalid mapping")
	}
	for _, want := range []string{"campaign_epic_ref_invalid", "25", "#25", "issue:25"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err %q missing %q", err.Error(), want)
		}
	}
}

// TestStartCampaign_EpicChildrenUnsupported_ItemsSources_NamesItems maps 501
// epic_children_unsupported with campaign_sources_supported=["items"] onto a
// remedy naming items and NOT naming epic_ref (the source that just failed).
func TestStartCampaign_EpicChildrenUnsupported_ItemsSources_NamesItems(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	fb.createCampaignStatus = http.StatusNotImplemented
	fb.createCampaignErr = `{"error":{"code":"epic_children_unsupported","message":"cannot query epic children","details":{"provider":"someprov","campaign_sources_supported":["items"]}}}`
	r := newResolver(srv, nil)

	_, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{Repo: "x/y", EpicRef: "issue:99"})
	if err == nil {
		t.Fatal("err = nil, want epic_children_unsupported mapping")
	}
	if !strings.Contains(err.Error(), "items") {
		t.Errorf("err %q must name the items source that works", err.Error())
	}
	if strings.Contains(err.Error(), "epic_ref") {
		t.Errorf("err %q must NOT name epic_ref — that is the source that just 501'd", err.Error())
	}
}

// TestStartCampaign_EpicChildrenUnsupported_EmptySources_NamesNeitherMode is the
// GitLab dishonesty the issue reports: 501 epic_children_unsupported with an
// EMPTY campaign_sources_supported list must NOT advertise a mode that also 501s.
// The remedy names NEITHER items nor epic_ref and falls back to
// fishhawk_start_run (operator condition 1).
func TestStartCampaign_EpicChildrenUnsupported_EmptySources_NamesNeitherMode(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	fb.createCampaignStatus = http.StatusNotImplemented
	fb.createCampaignErr = `{"error":{"code":"epic_children_unsupported","message":"cannot query epic children","details":{"provider":"gitlab","campaign_sources_supported":[]}}}`
	r := newResolver(srv, nil)

	_, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{Repo: "x/y", EpicRef: "issue:99"})
	if err == nil {
		t.Fatal("err = nil, want epic_children_unsupported mapping")
	}
	if !strings.Contains(err.Error(), "fishhawk_start_run") {
		t.Errorf("err %q must fall back to fishhawk_start_run when no source works", err.Error())
	}
	// The dishonesty guard: the remedy must advertise NEITHER mode. The error
	// CODE ("epic_children_unsupported") legitimately contains "epic" but never
	// the literal "epic_ref"; the empty-sources remedy contains neither word.
	if strings.Contains(err.Error(), "items") {
		t.Errorf("empty-sources remedy %q must not advertise items (it also 501s)", err.Error())
	}
	if strings.Contains(err.Error(), "epic_ref") {
		t.Errorf("empty-sources remedy %q must not advertise epic_ref (it also 501s)", err.Error())
	}
}

// TestStartCampaign_EpicChildrenUnsupported_AbsentDetail_FallsBack pins the
// older-backend path: a 501 with NO campaign_sources_supported detail degrades to
// the same source-agnostic fishhawk_start_run remedy as the empty-list case.
func TestStartCampaign_EpicChildrenUnsupported_AbsentDetail_FallsBack(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	fb.createCampaignStatus = http.StatusNotImplemented
	fb.createCampaignErr = `{"error":{"code":"epic_children_unsupported","message":"cannot query epic children"}}`
	r := newResolver(srv, nil)

	_, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{Repo: "x/y", EpicRef: "issue:99"})
	if err == nil {
		t.Fatal("err = nil, want epic_children_unsupported mapping")
	}
	if !strings.Contains(err.Error(), "fishhawk_start_run") {
		t.Errorf("err %q must fall back to fishhawk_start_run when the detail is absent (older backend)", err.Error())
	}
}

// TestStartCampaign_IssueSetResolutionUnsupported_EmptySources_NamesNeitherMode
// drives the no-epic `items` path's 501 issue_set_resolution_unsupported mapping
// (campaign.go's switch case, which shares campaignSourcesRemedy with
// epic_children_unsupported). With an EMPTY campaign_sources_supported — the
// GitLab File-only case — the remedy must fall back to fishhawk_start_run and
// advertise NEITHER items nor epic_ref (both would also 501). This is the
// issue-set sibling of the group-epic fallback the concern flags as untested.
func TestStartCampaign_IssueSetResolutionUnsupported_EmptySources_NamesNeitherMode(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	fb.createCampaignStatus = http.StatusNotImplemented
	fb.createCampaignErr = `{"error":{"code":"issue_set_resolution_unsupported","message":"cannot resolve an issue set","details":{"provider":"gitlab","campaign_sources_supported":[]}}}`
	r := newResolver(srv, nil)

	_, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{Repo: "x/y", Items: []string{"101"}})
	if err == nil {
		t.Fatal("err = nil, want issue_set_resolution_unsupported mapping")
	}
	if !strings.Contains(err.Error(), "issue_set_resolution_unsupported") {
		t.Errorf("err %q must name the code", err.Error())
	}
	if !strings.Contains(err.Error(), "fishhawk_start_run") {
		t.Errorf("err %q must fall back to fishhawk_start_run when no source works", err.Error())
	}
	if strings.Contains(err.Error(), "items") {
		t.Errorf("empty-sources remedy %q must not advertise items (it also 501s)", err.Error())
	}
	if strings.Contains(err.Error(), "epic_ref") {
		t.Errorf("empty-sources remedy %q must not advertise epic_ref (it also 501s)", err.Error())
	}
}

// TestStartCampaign_IssueSetResolutionUnsupported_EpicSources_NamesEpic pins the
// hasEpic-ONLY arm of campaignSourcesRemedy through the
// issue_set_resolution_unsupported mapping: a provider that serves only
// epic_ref must have its remedy name epic decomposition (and, since items is the
// source that just 501'd, must NOT recommend items).
func TestStartCampaign_IssueSetResolutionUnsupported_EpicSources_NamesEpic(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	fb.createCampaignStatus = http.StatusNotImplemented
	fb.createCampaignErr = `{"error":{"code":"issue_set_resolution_unsupported","message":"cannot resolve an issue set","details":{"provider":"someprov","campaign_sources_supported":["epic_ref"]}}}`
	r := newResolver(srv, nil)

	_, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{Repo: "x/y", Items: []string{"101"}})
	if err == nil {
		t.Fatal("err = nil, want issue_set_resolution_unsupported mapping")
	}
	if !strings.Contains(err.Error(), "epic") {
		t.Errorf("err %q must name the epic-decomposition source that works", err.Error())
	}
	if strings.Contains(err.Error(), "pass items") {
		t.Errorf("err %q must NOT recommend items — that is the source that just 501'd", err.Error())
	}
}

// TestStartCampaign_EpicChildrenUnsupported_BothSources_NamesBoth pins the
// hasEpic&&hasItems arm of campaignSourcesRemedy: a provider serving both
// sources must have its remedy name both epic_ref and items.
func TestStartCampaign_EpicChildrenUnsupported_BothSources_NamesBoth(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	fb.createCampaignStatus = http.StatusNotImplemented
	fb.createCampaignErr = `{"error":{"code":"epic_children_unsupported","message":"cannot query epic children","details":{"provider":"someprov","campaign_sources_supported":["epic_ref","items"]}}}`
	r := newResolver(srv, nil)

	_, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{Repo: "x/y", EpicRef: "issue:99"})
	if err == nil {
		t.Fatal("err = nil, want epic_children_unsupported mapping")
	}
	for _, want := range []string{"epic_ref", "items"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("both-sources remedy %q must name %q", err.Error(), want)
		}
	}
}

// TestStartCampaign_OmittedPausePolicy_LeavesBodyEmpty pins the optional
// pause_policy: omitting it sends an empty value (the backend normalizes it).
func TestStartCampaign_OmittedPausePolicy_LeavesBodyEmpty(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)

	_, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{
		Repo:    "x/y",
		EpicRef: "#1",
	})
	if err != nil {
		t.Fatalf("startCampaign: %v", err)
	}
	if fb.createCampaignBody.PausePolicy != "" {
		t.Errorf("pause_policy = %q, want empty (omit takes the server default)", fb.createCampaignBody.PausePolicy)
	}
}

// TestStartCampaign_OperatorAgentOverride_CarriedAndReturned proves the OPTIONAL
// campaign-level operator_agent override (E25.12 / #1451) travels in the POST
// body as opaque JSON AND round-trips back on the created Campaign mirror — the
// surface that lets the rollup show the contract governing every issue-run.
func TestStartCampaign_OperatorAgentOverride_CarriedAndReturned(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	id := uuid.New()
	override := map[string]any{"may_approve": "always", "must_page_human": []any{"deploy"}}
	fb.createCampaignResp = Campaign{
		ID: id.String(), Repo: "x/y", EpicRef: "#25", State: "pending", PausePolicy: "pause_campaign",
		OperatorAgent: override,
	}
	r := newResolver(srv, nil)

	_, out, err := r.startCampaign(context.Background(), nil, StartCampaignInput{
		Repo:          "x/y",
		EpicRef:       "#25",
		OperatorAgent: override,
	})
	if err != nil {
		t.Fatalf("startCampaign: %v", err)
	}
	// The request body carried the override as a JSON object.
	if len(fb.createCampaignBody.OperatorAgent) == 0 {
		t.Fatalf("operator_agent absent from POST body: %+v", fb.createCampaignBody)
	}
	var sent map[string]any
	if err := json.Unmarshal(fb.createCampaignBody.OperatorAgent, &sent); err != nil {
		t.Fatalf("operator_agent body not valid JSON: %v", err)
	}
	if sent["may_approve"] != "always" {
		t.Errorf("sent operator_agent.may_approve = %v, want always", sent["may_approve"])
	}
	// The response round-tripped the block back onto the Campaign mirror.
	if out.Campaign.OperatorAgent["may_approve"] != "always" {
		t.Errorf("returned Campaign.OperatorAgent = %+v", out.Campaign.OperatorAgent)
	}
}

// TestStartCampaign_OmittedOperatorAgent_LeavesBodyEmpty pins the optional
// operator_agent: omitting it sends NO operator_agent key (the byte-identical
// default — each issue-run inherits its workflow contract).
func TestStartCampaign_OmittedOperatorAgent_LeavesBodyEmpty(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)

	_, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{Repo: "x/y", EpicRef: "#1"})
	if err != nil {
		t.Fatalf("startCampaign: %v", err)
	}
	if len(fb.createCampaignBody.OperatorAgent) != 0 {
		t.Errorf("operator_agent present when not supplied: %s", fb.createCampaignBody.OperatorAgent)
	}
}

// TestStartCampaign_EmptyOperatorAgent_CarriedAsEmptyObject exercises the
// JSON-UNMARSHAL boundary for the omitted-vs-explicit-{} discriminator. It
// unmarshals two distinct tool-input JSON payloads into StartCampaignInput and
// asserts that (a) an omitted operator_agent leaves the field as a nil map and
// (b) an explicit "operator_agent":{} produces a non-nil empty map — and that
// startCampaign forwards the empty map to the REST layer as the JSON object
// "{}" while dropping the omitted case. This guards the regression path where
// `len(...) > 0` incorrectly collapses both cases.
func TestStartCampaign_EmptyOperatorAgent_CarriedAsEmptyObject(t *testing.T) {
	t.Parallel()
	// Part (a): omitted operator_agent → nil map → no operator_agent key in body.
	{
		var omittedIn StartCampaignInput
		if err := json.Unmarshal([]byte(`{"repo":"x/y","epic_ref":"#1"}`), &omittedIn); err != nil {
			t.Fatalf("unmarshal omitted: %v", err)
		}
		if omittedIn.OperatorAgent != nil {
			t.Errorf("omitted operator_agent: got non-nil map %v, want nil", omittedIn.OperatorAgent)
		}

		fb, srv := newFakeBackend(t)
		r := newResolver(srv, nil)
		_, _, err := r.startCampaign(context.Background(), nil, omittedIn)
		if err != nil {
			t.Fatalf("startCampaign (omitted): %v", err)
		}
		if len(fb.createCampaignBody.OperatorAgent) != 0 {
			t.Errorf("omitted operator_agent: body has operator_agent %s, want absent", fb.createCampaignBody.OperatorAgent)
		}
	}

	// Part (b): explicit "operator_agent":{} → non-nil empty map → body carries "{}".
	{
		var emptyIn StartCampaignInput
		if err := json.Unmarshal([]byte(`{"repo":"x/y","epic_ref":"#1","operator_agent":{}}`), &emptyIn); err != nil {
			t.Fatalf("unmarshal empty {}: %v", err)
		}
		if emptyIn.OperatorAgent == nil {
			t.Fatal("explicit {}: got nil map, want non-nil empty map")
		}
		if len(emptyIn.OperatorAgent) != 0 {
			t.Errorf("explicit {}: map should be empty, got %v", emptyIn.OperatorAgent)
		}

		fb, srv := newFakeBackend(t)
		r := newResolver(srv, nil)
		_, _, err := r.startCampaign(context.Background(), nil, emptyIn)
		if err != nil {
			t.Fatalf("startCampaign (empty {}): %v", err)
		}
		if len(fb.createCampaignBody.OperatorAgent) == 0 {
			t.Fatal("explicit {}: operator_agent absent from POST body, want {}")
		}
		var decoded map[string]any
		if err := json.Unmarshal(fb.createCampaignBody.OperatorAgent, &decoded); err != nil {
			t.Fatalf("operator_agent body not valid JSON: %v", err)
		}
		if decoded == nil || len(decoded) != 0 {
			t.Errorf("explicit {}: body operator_agent decoded to %v, want non-nil empty map", decoded)
		}
		if got := string(fb.createCampaignBody.OperatorAgent); got != "{}" {
			t.Errorf("explicit {}: body operator_agent bytes = %q, want {}", got)
		}
	}
}

// TestStartCampaign_MissingRepo_FailsLocally proves the empty-repo guard
// rejects before any HTTP call.
func TestStartCampaign_MissingRepo_FailsLocally(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)

	_, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{EpicRef: "#1"})
	if err == nil || !strings.Contains(err.Error(), "repo is required") {
		t.Fatalf("err = %v, want local repo-required validation", err)
	}
	if fb.createCampaignBody.EpicRef != "" {
		t.Errorf("backend was called despite missing repo: %+v", fb.createCampaignBody)
	}
}

// TestStartCampaign_NeitherEpicRefNorItems_FailsLocally proves the
// neither-provided guard (#2051) rejects before any HTTP call: with repo set but
// NEITHER epic_ref NOR items, the tool fails locally with the actionable
// one-of-epic_ref-or-items message. (An items-only call is accepted — see
// TestStartCampaign_ItemsOnly_NoEpicRef_Forwarded.)
func TestStartCampaign_NeitherEpicRefNorItems_FailsLocally(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)

	_, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{Repo: "x/y"})
	if err == nil || !strings.Contains(err.Error(), "one of epic_ref, items or grooming_run_id is required") {
		t.Fatalf("err = %v, want local one-of-epic_ref/items/grooming_run_id validation", err)
	}
	if fb.createCampaignBody.Repo != "" {
		t.Errorf("backend was called despite neither epic_ref nor items: %+v", fb.createCampaignBody)
	}
}

// TestStartCampaign_ItemsOnly_NoEpicRef_Forwarded proves the no-epic variant
// (#2051) is accepted at the tool layer: items present with epic_ref ABSENT
// passes local validation and forwards to the backend with an EMPTY epic_ref
// (no omitempty on the wire) and the items list — the server owns the branch.
func TestStartCampaign_ItemsOnly_NoEpicRef_Forwarded(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)

	_, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{
		Repo:  "kuhlman-labs/fishhawk",
		Items: []string{"issue:101", "issue:102"},
	})
	if err != nil {
		t.Fatalf("startCampaign (items-only): %v", err)
	}
	if fb.createCampaignBody.Repo != "kuhlman-labs/fishhawk" {
		t.Errorf("backend repo = %q, want the request repo", fb.createCampaignBody.Repo)
	}
	if fb.createCampaignBody.EpicRef != "" {
		t.Errorf("backend epic_ref = %q, want empty (no-epic variant)", fb.createCampaignBody.EpicRef)
	}
	if got := fb.createCampaignBody.Items; len(got) != 2 || got[0] != "issue:101" || got[1] != "issue:102" {
		t.Errorf("backend items = %v, want [issue:101 issue:102]", got)
	}
}

func TestStartCampaign_RepoNotInstalled_MapsActionableError(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	fb.createCampaignStatus = http.StatusUnprocessableEntity
	fb.createCampaignErr = `{"error":{"code":"repo_not_installed","message":"GitHub App is not installed on the target repository"}}`
	r := newResolver(srv, nil)

	_, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{Repo: "x/y", EpicRef: "#1"})
	if err == nil {
		t.Fatal("err = nil, want repo_not_installed mapping")
	}
	for _, want := range []string{"repo_not_installed", "install the Fishhawk GitHub App", "x/y"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err %q missing %q", err.Error(), want)
		}
	}
}

// TestStartCampaign_DanglingDependency_MapsActionableError is the fallback
// branch: an error WITHOUT the #2120 category details (an older backend) keeps
// the pre-existing "not a fellow child" fix-the-edges wording.
func TestStartCampaign_DanglingDependency_MapsActionableError(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	fb.createCampaignStatus = http.StatusUnprocessableEntity
	fb.createCampaignErr = `{"error":{"code":"campaign_dangling_dependency","message":"child #27 depends on #99 which is not a fellow child"}}`
	r := newResolver(srv, nil)

	_, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{Repo: "x/y", EpicRef: "#25"})
	if err == nil {
		t.Fatal("err = nil, want campaign_dangling_dependency mapping")
	}
	for _, want := range []string{"campaign_dangling_dependency", "depends_on", "not a fellow child", "#25"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err %q missing %q", err.Error(), want)
		}
	}
	// No excluded-incomplete remedy leaks into the pure not_child fallback.
	if strings.Contains(err.Error(), "include it in items") {
		t.Errorf("fallback err %q must not name the excluded-incomplete remedy", err.Error())
	}
}

// TestStartCampaign_DanglingNotChildDetails_KeepsNotChildWording is the #2120
// not_child branch: details carrying only dangling_not_child render the
// unchanged "not a fellow child" wording, not the excluded-incomplete remedy.
func TestStartCampaign_DanglingNotChildDetails_KeepsNotChildWording(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	fb.createCampaignStatus = http.StatusUnprocessableEntity
	fb.createCampaignErr = `{"error":{"code":"campaign_dangling_dependency","message":"dangling edge","details":{"epic_ref":"#25","dangling_not_child":["issue:27->issue:999"]}}}`
	r := newResolver(srv, nil)

	_, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{Repo: "x/y", EpicRef: "#25"})
	if err == nil {
		t.Fatal("err = nil, want mapping")
	}
	for _, want := range []string{"campaign_dangling_dependency", "not a fellow child", "#25"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err %q missing %q", err.Error(), want)
		}
	}
	if strings.Contains(err.Error(), "include it in items") {
		t.Errorf("not_child-only err %q must not name the excluded-incomplete remedy", err.Error())
	}
}

// TestStartCampaign_DanglingExcludedIncompleteDetails_NamesIncludeOmitRemedy is
// the #2120 excluded-incomplete branch: details carrying only
// dangling_excluded_incomplete render the include-in-items / omit-items remedy
// naming the real cause, NOT the generic fix-the-edges wording.
func TestStartCampaign_DanglingExcludedIncompleteDetails_NamesIncludeOmitRemedy(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	fb.createCampaignStatus = http.StatusUnprocessableEntity
	fb.createCampaignErr = `{"error":{"code":"campaign_dangling_dependency","message":"dangling edge","details":{"epic_ref":"#25","dangling_excluded_incomplete":["issue:101->issue:100"]}}}`
	r := newResolver(srv, nil)

	_, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{Repo: "x/y", EpicRef: "#25"})
	if err == nil {
		t.Fatal("err = nil, want mapping")
	}
	for _, want := range []string{"campaign_dangling_dependency", "include it in items", "omit items"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err %q missing %q", err.Error(), want)
		}
	}
	if strings.Contains(err.Error(), "fix the epic's dependency edges") {
		t.Errorf("excluded-incomplete-only err %q must not name the generic fix-the-edges remedy", err.Error())
	}
}

// TestStartCampaign_DanglingBothDetails_RendersBothCauses is the #2120
// both-present branch: details carrying BOTH category keys render both the
// not_child and the excluded-incomplete remedies.
func TestStartCampaign_DanglingBothDetails_RendersBothCauses(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	fb.createCampaignStatus = http.StatusUnprocessableEntity
	fb.createCampaignErr = `{"error":{"code":"campaign_dangling_dependency","message":"dangling edges","details":{"epic_ref":"#25","dangling_not_child":["issue:27->issue:999"],"dangling_excluded_incomplete":["issue:101->issue:100"]}}}`
	r := newResolver(srv, nil)

	_, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{Repo: "x/y", EpicRef: "#25"})
	if err == nil {
		t.Fatal("err = nil, want mapping")
	}
	for _, want := range []string{"campaign_dangling_dependency", "not a fellow child", "include it in items", "omit items", "#25"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err %q missing %q", err.Error(), want)
		}
	}
}

// TestStartCampaign_DanglingDetails_SourceToConsumer closes the serialization
// seam binding condition 1(b) names: it threads a REAL categorized
// campaign.DanglingDependencyError through the REAL server details-map builder
// (server.DanglingDependencyDetails) into the REAL MCP operator-message render
// in ONE flow — so the error-categorization → details-keys → operator-message
// path is covered source-to-consumer, not split across a server-only test that
// asserts the keys and an MCP-only test fed hand-written details JSON (#2120).
//
// A key rename on only one side of the seam now fails this test: the details map
// is produced by the server (not a literal), so the MCP consumer's key lookups
// must agree with what the server actually emits for the remedy to render.
func TestStartCampaign_DanglingDetails_SourceToConsumer(t *testing.T) {
	t.Parallel()
	// A real categorized error: one out-of-epic edge (NotChild) and one
	// included→excluded-incomplete edge, exactly as campaign.Assemble returns.
	de := &campaign.DanglingDependencyError{
		NotChild:           []workmgmt.DependsEdge{{From: 27, To: 999}},
		ExcludedIncomplete: []workmgmt.DependsEdge{{From: 101, To: 100}},
	}
	// Build the 422 body with the REAL server-side details map + message, then
	// serialize the same error envelope the server writes on the wire.
	body, err := json.Marshal(map[string]any{
		"error": map[string]any{
			"code":    "campaign_dangling_dependency",
			"message": de.Error(),
			"details": server.DanglingDependencyDetails(de, "#25"),
		},
	})
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}

	fb, srv := newFakeBackend(t)
	fb.createCampaignStatus = http.StatusUnprocessableEntity
	fb.createCampaignErr = string(body)
	r := newResolver(srv, nil)

	_, _, gotErr := r.startCampaign(context.Background(), nil, StartCampaignInput{Repo: "x/y", EpicRef: "#25"})
	if gotErr == nil {
		t.Fatal("err = nil, want campaign_dangling_dependency mapping")
	}
	// Both category keys are present in the real details map, so the operator
	// message must name BOTH remedies (not_child fix-the-edges + include/omit).
	for _, want := range []string{"campaign_dangling_dependency", "not a fellow child", "include it in items", "omit items", "#25"} {
		if !strings.Contains(gotErr.Error(), want) {
			t.Errorf("err %q missing %q", gotErr.Error(), want)
		}
	}
}

// TestStartCampaign_DanglingClosedIncompleteUnreadable_SourceToConsumer threads a
// REAL categorized DanglingDependencyError carrying the two #2953 causes through
// the REAL server details-map builder into the MCP remedy renderer, asserting the
// closed-incomplete remedy (reopen/replace/drop, no widen) and the unreadable
// retry remedy both render — and that neither wrongly offers the include/omit
// (excluded) remedy.
func TestStartCampaign_DanglingClosedIncompleteUnreadable_SourceToConsumer(t *testing.T) {
	t.Parallel()
	de := &campaign.DanglingDependencyError{
		ClosedIncomplete: []workmgmt.DependsEdge{{From: 1642, To: 1641, Reason: workmgmt.DropTargetClosedIncomplete}},
		StateUnreadable:  []workmgmt.DependsEdge{{From: 2032, To: 1700, Reason: workmgmt.DropTargetStateUnreadable}},
	}
	body, err := json.Marshal(map[string]any{
		"error": map[string]any{
			"code":    "campaign_dangling_dependency",
			"message": de.Error(),
			"details": server.DanglingDependencyDetails(de, "#25"),
		},
	})
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	fb, srv := newFakeBackend(t)
	fb.createCampaignStatus = http.StatusUnprocessableEntity
	fb.createCampaignErr = string(body)
	r := newResolver(srv, nil)

	_, _, gotErr := r.startCampaign(context.Background(), nil, StartCampaignInput{Repo: "x/y", EpicRef: "#25"})
	if gotErr == nil {
		t.Fatal("err = nil, want campaign_dangling_dependency mapping")
	}
	msg := gotErr.Error()
	for _, want := range []string{"closed WITHOUT completing", "reopen or replace", "could not be read", "retry"} {
		if !strings.Contains(msg, want) {
			t.Errorf("err %q missing %q", msg, want)
		}
	}
	if strings.Contains(msg, "include it in items") {
		t.Errorf("err %q wrongly offers the excluded (include/omit) remedy", msg)
	}
}

// TestStartCampaignGroomingClosedTargetOmitsLimitRemedy pins operator condition
// 1/7: a grooming-source refusal whose ONLY cause is a closed-but-not-completed
// target must NOT offer raising grooming_order_limit — no limit value can include
// a not_planned close.
func TestStartCampaignGroomingClosedTargetOmitsLimitRemedy(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	fb.createCampaignStatus = http.StatusUnprocessableEntity
	// A closed-ONLY grooming details map (no dangling_not_child).
	fb.createCampaignErr = `{"error":{"code":"campaign_dangling_dependency","message":"batch edge closed","details":{"dangling_source":"grooming_order","grooming_run_id":"abc","grooming_order_limit":3,"dangling_closed_incomplete":["issue:1642->issue:1641"]}}}`
	r := newResolver(srv, nil)

	_, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{Repo: "x/y", GroomingRunID: "11111111-1111-1111-1111-111111111111"})
	if err == nil {
		t.Fatal("err = nil, want mapping")
	}
	if strings.Contains(err.Error(), "grooming_order_limit") {
		t.Fatalf("closed-target grooming refusal offered grooming_order_limit: %v", err)
	}
	if !strings.Contains(err.Error(), "reopen or replace") {
		t.Errorf("err %q missing the reopen/replace remedy", err.Error())
	}
}

// TestStartCampaignGroomingMixedCausesRenderBoth is the multi-cause composition
// pin (operator condition 7): a grooming refusal carrying BOTH an OPEN out-of-
// batch target (dangling_not_child) and a closed-incomplete target renders BOTH
// the WIDEN clause (offering grooming_order_limit) AND the closed clause.
func TestStartCampaignGroomingMixedCausesRenderBoth(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	fb.createCampaignStatus = http.StatusUnprocessableEntity
	fb.createCampaignErr = `{"error":{"code":"campaign_dangling_dependency","message":"batch edges","details":{"dangling_source":"grooming_order","grooming_run_id":"abc","grooming_order_limit":3,"dangling_not_child":["issue:5->issue:9"],"dangling_closed_incomplete":["issue:1642->issue:1641"]}}}`
	r := newResolver(srv, nil)

	_, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{Repo: "x/y", GroomingRunID: "11111111-1111-1111-1111-111111111111"})
	if err == nil {
		t.Fatal("err = nil, want mapping")
	}
	msg := err.Error()
	if !strings.Contains(msg, "WIDEN the batch") || !strings.Contains(msg, "grooming_order_limit") {
		t.Errorf("mixed refusal %q missing the widen clause", msg)
	}
	if !strings.Contains(msg, "reopen or replace") {
		t.Errorf("mixed refusal %q missing the closed clause", msg)
	}
}

func TestStartCampaign_RepoUnconfigured_MapsActionableError(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	fb.createCampaignStatus = http.StatusServiceUnavailable
	fb.createCampaignErr = `{"error":{"code":"campaign_repo_unconfigured","message":"campaigns endpoint requires a configured campaign repository"}}`
	r := newResolver(srv, nil)

	_, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{Repo: "x/y", EpicRef: "#1"})
	if err == nil || !strings.Contains(err.Error(), "campaign_repo_unconfigured") {
		t.Fatalf("err = %v, want campaign_repo_unconfigured mapping", err)
	}
}

// TestStartCampaign_ForbiddenScope_SurfacesError proves a runner-bound token's
// 403 (no write:campaigns) surfaces as a tool error rather than a silent
// success — the auth path the plan notes is covered by an error-mapping test.
func TestStartCampaign_ForbiddenScope_SurfacesError(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	fb.createCampaignStatus = http.StatusForbidden
	fb.createCampaignErr = `{"error":{"code":"insufficient_scope","message":"token lacks write:campaigns"}}`
	r := newResolver(srv, nil)

	_, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{Repo: "x/y", EpicRef: "#1"})
	if err == nil || !strings.Contains(err.Error(), "insufficient_scope") {
		t.Fatalf("err = %v, want the 403 insufficient_scope surfaced", err)
	}
}

// --- fishhawk_preview_campaign (#3647) ---

// TestPreviewCampaign_ValidReport_Passthrough drives the tool → real client →
// wire → decode chain on a VALID report: the source fields reach the POST body
// and the wave-ordered DAG decodes back out onto the tool result.
func TestPreviewCampaign_ValidReport_Passthrough(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	waveCount := 2
	waveZero, waveOne := 0, 1
	fb.previewCampaignResp = CampaignPreview{
		Valid: true, Repo: "kuhlman-labs/fishhawk", EpicRef: "issue:99",
		ItemCount: 2, WaveCount: &waveCount,
		Waves: [][]string{{"issue:100"}, {"issue:101"}},
		Items: []CampaignPreviewItem{
			{IssueRef: "issue:100", DependsOn: []string{}, Wave: &waveZero, Position: 0},
			{IssueRef: "issue:101", DependsOn: []string{"issue:100"}, Wave: &waveOne, Position: 1},
		},
	}
	r := newResolver(srv, nil)

	_, out, err := r.previewCampaign(context.Background(), nil, PreviewCampaignInput{
		Repo: "kuhlman-labs/fishhawk", EpicRef: "issue:99",
	})
	if err != nil {
		t.Fatalf("previewCampaign: %v", err)
	}
	if fb.previewCampaignBody.Repo != "kuhlman-labs/fishhawk" || fb.previewCampaignBody.EpicRef != "issue:99" {
		t.Errorf("backend got body = %+v", fb.previewCampaignBody)
	}
	if !out.Preview.Valid {
		t.Fatalf("Preview.Valid = false, want true: %+v", out.Preview)
	}
	if out.Preview.WaveCount == nil || *out.Preview.WaveCount != 2 || len(out.Preview.Waves) != 2 {
		t.Errorf("wave_count/waves did not decode: %+v", out.Preview)
	}
	if len(out.Preview.Items) != 2 || out.Preview.Items[1].Wave == nil || *out.Preview.Items[1].Wave != 1 {
		t.Errorf("items did not decode: %+v", out.Preview.Items)
	}
	if len(out.Preview.Items[1].DependsOn) != 1 || out.Preview.Items[1].DependsOn[0] != "issue:100" {
		t.Errorf("in-set edges did not decode: %+v", out.Preview.Items[1])
	}
}

// TestPreviewCampaign_InvalidReport_Passthrough is the load-bearing tool-level
// claim: an unassemblable set arrives as a REPORT the agent can read, not as an
// error. The dangling edges, their reasons/remedies, the closure candidates AND
// the partial item graph must all reach the tool result.
func TestPreviewCampaign_InvalidReport_Passthrough(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	fb.previewCampaignResp = CampaignPreview{
		Valid: false, Repo: "kuhlman-labs/fishhawk", ItemCount: 1,
		Items: []CampaignPreviewItem{{IssueRef: "issue:101", DependsOn: []string{}, Position: 0}},
		Dangling: []CampaignPreviewDangling{
			{From: "issue:101", To: "issue:999", Reason: "not_child", Remedy: "add it to items"},
			{From: "issue:101", To: "issue:1641", Reason: "target_closed_incomplete", Remedy: "reopen or drop the edge"},
		},
		ClosureCandidates: []string{"issue:999"},
		Message:           "campaign: dangling depends_on dependency",
	}
	r := newResolver(srv, nil)

	_, out, err := r.previewCampaign(context.Background(), nil, PreviewCampaignInput{
		Repo: "kuhlman-labs/fishhawk", Items: []string{"issue:101"},
	})
	if err != nil {
		t.Fatalf("previewCampaign returned an ERROR for an invalid set; an invalid set must be a REPORT: %v", err)
	}
	if out.Preview.Valid {
		t.Fatalf("Preview.Valid = true, want false: %+v", out.Preview)
	}
	if len(out.Preview.Dangling) != 2 {
		t.Fatalf("dangling = %+v, want both edges", out.Preview.Dangling)
	}
	if out.Preview.Dangling[0].Reason != "not_child" || out.Preview.Dangling[0].To != "issue:999" {
		t.Errorf("dangling[0] = %+v", out.Preview.Dangling[0])
	}
	if out.Preview.Dangling[1].Reason != "target_closed_incomplete" {
		t.Errorf("dangling[1] = %+v", out.Preview.Dangling[1])
	}
	if len(out.Preview.ClosureCandidates) != 1 || out.Preview.ClosureCandidates[0] != "issue:999" {
		t.Errorf("closure_candidates = %v, want [issue:999] (only the WIDENABLE cause)", out.Preview.ClosureCandidates)
	}
	// The partial graph reaches the agent too, not only the failure.
	if len(out.Preview.Items) != 1 || out.Preview.Items[0].IssueRef != "issue:101" {
		t.Errorf("items = %+v, want the resolved item on the invalid path", out.Preview.Items)
	}
	if out.Preview.Items[0].Wave != nil {
		t.Errorf("item wave = %v, want absent on an invalid set", out.Preview.Items[0].Wave)
	}
	if fb.previewCampaignBody.Items == nil || fb.previewCampaignBody.Items[0] != "issue:101" {
		t.Errorf("backend got items = %v", fb.previewCampaignBody.Items)
	}
}

// TestPreviewCampaign_RefusalMapping_ItemRefInvalid: a REQUEST-shaped refusal
// stays a refusal, and the operator message names the offending ref the backend
// reported.
func TestPreviewCampaign_RefusalMapping_ItemRefInvalid(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	fb.previewCampaignStatus = http.StatusUnprocessableEntity
	fb.previewCampaignErr = `{"error":{"code":"campaign_item_ref_invalid","message":"invalid item ref \"not-a-ref\""}}`
	r := newResolver(srv, nil)

	_, _, err := r.previewCampaign(context.Background(), nil, PreviewCampaignInput{
		Repo: "kuhlman-labs/fishhawk", Items: []string{"not-a-ref"},
	})
	if err == nil {
		t.Fatal("previewCampaign returned no error for a 422 campaign_item_ref_invalid")
	}
	if !strings.Contains(err.Error(), "campaign_item_ref_invalid") {
		t.Errorf("error = %q, want it to name the code", err)
	}
	if !strings.Contains(err.Error(), "not-a-ref") {
		t.Errorf("error = %q, want it to name the offending ref", err)
	}
	if !strings.Contains(err.Error(), "issue:101") {
		t.Errorf("error = %q, want it to name the accepted ref forms", err)
	}
}

// TestPreviewCampaign_SourceGuards_RefuseBeforeDialing pins the CLIENT-SIDE
// source guards. Each is asserted against the explicit never-dialed seam
// (previewCampaignCalls == 0) against a REACHABLE in-test server, so a local
// refusal is distinguishable from a backend rejection or a connection error.
func TestPreviewCampaign_SourceGuards_RefuseBeforeDialing(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   PreviewCampaignInput
		want string
	}{
		{"repo missing", PreviewCampaignInput{EpicRef: "#1"}, "repo is required"},
		{"no source", PreviewCampaignInput{Repo: "x/y"}, "one of epic_ref, items or grooming_run_id is required"},
		{"grooming with epic_ref", PreviewCampaignInput{Repo: "x/y", EpicRef: "#1", GroomingRunID: "11111111-1111-1111-1111-111111111111"}, "cannot be combined with epic_ref"},
		{"grooming with items", PreviewCampaignInput{Repo: "x/y", Items: []string{"#1"}, GroomingRunID: "11111111-1111-1111-1111-111111111111"}, "cannot be combined with items"},
		{"negative grooming limit", PreviewCampaignInput{Repo: "x/y", GroomingRunID: "11111111-1111-1111-1111-111111111111", GroomingLimit: -1}, "must be >= 0"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fb, srv := newFakeBackend(t)
			r := newResolver(srv, nil)
			_, _, err := r.previewCampaign(context.Background(), nil, tc.in)
			if err == nil {
				t.Fatalf("previewCampaign(%+v) returned no error", tc.in)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %q, want it to contain %q", err, tc.want)
			}
			fb.mu.Lock()
			calls := fb.previewCampaignCalls
			fb.mu.Unlock()
			if calls != 0 {
				t.Errorf("backend dialed %d times; a source-guard refusal must cost no round-trip", calls)
			}
		})
	}
}

// TestPreviewCampaign_ThreadsGroomingSourceThroughRealClient proves the grooming
// block is actually threaded into the client call rather than dropped: a test
// that marshalled campaignPreviewRequest itself could not detect that.
func TestPreviewCampaign_ThreadsGroomingSourceThroughRealClient(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	const runID = "11111111-1111-1111-1111-111111111111"

	_, _, err := r.previewCampaign(context.Background(), nil, PreviewCampaignInput{
		Repo: "kuhlman-labs/fishhawk", GroomingRunID: runID, GroomingLimit: 5, GroomingAllowSuperseded: true,
	})
	if err != nil {
		t.Fatalf("previewCampaign: %v", err)
	}
	gs := fb.previewCampaignBody.GroomingSource
	if gs == nil {
		t.Fatal("POST body carried no grooming_source block")
	}
	if gs.RunID != runID || gs.Limit != 5 || !gs.AllowSuperseded {
		t.Errorf("grooming_source = %+v, want the threaded run/limit/allow_superseded", gs)
	}
}

// TestPreviewCampaign_E2E_ThroughRealServer is the CROSS-BOUNDARY test: it
// drives fishhawk_preview_campaign through the REAL MCP client → an httptest
// server wrapping the REAL server.Handler() (so handlePreviewCampaign runs,
// including bearerAuth + requireWriteScope) → the no-epic branch → a fake
// IssueSetDependencyResolver → campaign.Assemble → the report JSON the server
// actually emits.
//
// This is what proves the CampaignPreview wire struct decodes the shape the
// server EMITS rather than a hand-written approximation: a field the server
// renames or drops turns this RED where a fakeBackend serving hand-built JSON
// would stay green.
//
// The campaign repository is campaign.BaseFake — every write method returns
// ErrNotFound — so the preview's no-write property is enforced BY CONSTRUCTION
// here: a handler that tried to persist would 500 rather than pass.
func TestPreviewCampaign_E2E_ThroughRealServer(t *testing.T) {
	t.Run("valid set", func(t *testing.T) {
		prov := &fakeMCPResolverProvider{
			name: workmgmt.Default().Provider,
			result: &workmgmt.EpicChildrenResult{
				Children: []workmgmt.EpicChild{{Number: 101, Title: "first"}, {Number: 102, Title: "second", Autonomy: "medium"}},
				Edges:    []workmgmt.DependsEdge{{From: 102, To: 101}},
			},
		}
		workmgmt.Register(prov)

		out := previewThroughRealServer(t, PreviewCampaignInput{
			Repo: "kuhlman-labs/fishhawk", Items: []string{"issue:101", "issue:102"},
		})
		if !out.Preview.Valid {
			t.Fatalf("valid = false through the real server: %+v", out.Preview)
		}
		if out.Preview.WaveCount == nil || *out.Preview.WaveCount != 2 {
			t.Errorf("wave_count = %v, want 2", out.Preview.WaveCount)
		}
		if len(out.Preview.Waves) != 2 || out.Preview.Waves[0][0] != "issue:101" || out.Preview.Waves[1][0] != "issue:102" {
			t.Errorf("waves = %v, want [[issue:101] [issue:102]]", out.Preview.Waves)
		}
		if len(out.Preview.Items) != 2 {
			t.Fatalf("items = %+v, want 2", out.Preview.Items)
		}
		second := out.Preview.Items[1]
		if second.IssueRef != "issue:102" || second.Wave == nil || *second.Wave != 1 ||
			len(second.DependsOn) != 1 || second.DependsOn[0] != "issue:101" || second.Autonomy != "medium" || second.Position != 1 {
			t.Errorf("issue:102 = %+v, want wave 1 / depends_on [issue:101] / autonomy medium / position 1", second)
		}
		if got := prov.captured.Items; len(got) != 2 || got[0] != "issue:101" {
			t.Errorf("resolver got items = %v, want the named set", got)
		}
	})

	t.Run("dangling set reports rather than refuses", func(t *testing.T) {
		prov := &fakeMCPResolverProvider{
			name: workmgmt.Default().Provider,
			result: &workmgmt.EpicChildrenResult{
				Children: []workmgmt.EpicChild{{Number: 101, Title: "first"}},
				DroppedEdges: []workmgmt.DependsEdge{
					{From: 101, To: 999, Reason: workmgmt.DropNotChild},
					{From: 101, To: 1641, Reason: workmgmt.DropTargetClosedIncomplete},
				},
			},
		}
		workmgmt.Register(prov)

		out := previewThroughRealServer(t, PreviewCampaignInput{
			Repo: "kuhlman-labs/fishhawk", Items: []string{"issue:101"},
		})
		if out.Preview.Valid {
			t.Fatalf("valid = true on a dangling set: %+v", out.Preview)
		}
		if len(out.Preview.Dangling) != 2 {
			t.Fatalf("dangling = %+v, want both edges as DATA", out.Preview.Dangling)
		}
		if len(out.Preview.ClosureCandidates) != 1 || out.Preview.ClosureCandidates[0] != "issue:999" {
			t.Errorf("closure_candidates = %v, want only the widenable [issue:999]", out.Preview.ClosureCandidates)
		}
		// Operator condition 2, end to end: the resolved item and its edges are
		// still reported on the invalid path.
		if len(out.Preview.Items) != 1 || out.Preview.Items[0].IssueRef != "issue:101" {
			t.Errorf("items = %+v, want the resolved item", out.Preview.Items)
		}
		if out.Preview.Message == "" {
			t.Error("message empty: the assembler's reason must cross the wire")
		}
	})
}

// previewThroughRealServer stands up the REAL server.Handler() over a
// write-refusing campaign.BaseFake repository and drives one
// fishhawk_preview_campaign call against it through the real MCP client.
func previewThroughRealServer(t *testing.T, in PreviewCampaignInput) PreviewCampaignOutput {
	t.Helper()
	const bearer = "fhk_preview_e2e"
	tokRepo := &stubMCPAPITokens{tok: &apitoken.Token{
		ID: uuid.New(), Subject: "github:op", Scopes: []string{"write:campaigns"}, PlainText: bearer,
	}}
	// BaseFake refuses every write (ErrNotFound), so a preview that tried to
	// persist would 500 instead of reporting — the no-write property enforced by
	// construction rather than asserted.
	s := server.New(server.Config{CampaignRepo: campaign.BaseFake{}, APITokenRepo: tokRepo})
	httpSrv := httptest.NewServer(s.Handler())
	t.Cleanup(httpSrv.Close)

	r := &runResolver{api: newAPIClient(config{backendURL: httpSrv.URL, apiToken: bearer})}
	_, out, err := r.previewCampaign(context.Background(), nil, in)
	if err != nil {
		t.Fatalf("previewCampaign through the real server: %v", err)
	}
	return out
}

// --- fishhawk_get_campaign_status (E25.8 / #1447) ---

// TestGetCampaignStatus_HappyPath_ReturnsRollupAndNextActions drives the chain
// end-to-end: the path id round-trips, and the rollup + next_action + the
// embedded next_actions classification all decode back.
func TestGetCampaignStatus_HappyPath_ReturnsRollupAndNextActions(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	id := uuid.New()
	fb.campaignStatusByID[id] = CampaignStatus{
		Campaign: Campaign{ID: id.String(), Repo: "x/y", EpicRef: "#25", State: "running", PausePolicy: "pause_campaign"},
		Items: []CampaignItem{
			{ID: uuid.NewString(), IssueRef: "#26", DependsOn: []string{}, State: "eligible"},
		},
		Rollup:     CampaignRollup{Eligible: []string{"#26"}, Blocked: []string{}, Running: []string{}, Done: []string{}, Failed: []string{}, Cancelled: []string{}, Paused: []string{}},
		NextAction: CampaignNextAction{Action: "start_run", IssueRef: "#26", Detail: "this item's dependencies are satisfied"},
	}
	r := newResolver(srv, nil)

	_, out, err := r.getCampaignStatus(context.Background(), nil, GetCampaignStatusInput{CampaignID: id.String()})
	if err != nil {
		t.Fatalf("getCampaignStatus: %v", err)
	}
	if fb.getCampaignStatusID != id {
		t.Errorf("backend got campaign id %s, want %s", fb.getCampaignStatusID, id)
	}
	if len(out.Rollup.Eligible) != 1 || out.Rollup.Eligible[0] != "#26" {
		t.Errorf("Rollup.Eligible = %+v", out.Rollup.Eligible)
	}
	if out.NextAction.Action != "start_run" || out.NextAction.IssueRef != "#26" {
		t.Errorf("NextAction = %+v", out.NextAction)
	}
	if out.NextActions == nil || len(out.NextActions.Actions) == 0 {
		t.Fatalf("NextActions should be a non-empty classification, got %+v", out.NextActions)
	}
	if out.NextActions.Actions[0].Action != "fishhawk_start_run" {
		t.Errorf("classified action = %q, want fishhawk_start_run", out.NextActions.Actions[0].Action)
	}
	if got := out.NextActions.Actions[0].Params["trigger_ref"]; got != "#26" {
		t.Errorf("classified start_run trigger_ref = %q, want #26", got)
	}
}

// TestGetCampaignStatus_OperatorAgentOverride_Returned proves a campaign-level
// operator_agent override decodes back onto the status surface's Campaign mirror
// (E25.12 / #1451) so the rollup can display the contract governing every
// issue-run wholesale.
func TestGetCampaignStatus_OperatorAgentOverride_Returned(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	id := uuid.New()
	fb.campaignStatusByID[id] = CampaignStatus{
		Campaign: Campaign{
			ID: id.String(), Repo: "x/y", EpicRef: "#25", State: "running", PausePolicy: "pause_campaign",
			OperatorAgent: map[string]any{"may_retry": "infra_flake"},
		},
		Items:      []CampaignItem{},
		Rollup:     CampaignRollup{Eligible: []string{}, Blocked: []string{}, Running: []string{}, Done: []string{}, Failed: []string{}, Cancelled: []string{}, Paused: []string{}},
		NextAction: CampaignNextAction{Action: "wait", Detail: "items are running or blocked"},
	}
	r := newResolver(srv, nil)

	_, out, err := r.getCampaignStatus(context.Background(), nil, GetCampaignStatusInput{CampaignID: id.String()})
	if err != nil {
		t.Fatalf("getCampaignStatus: %v", err)
	}
	if out.Campaign.OperatorAgent["may_retry"] != "infra_flake" {
		t.Errorf("status Campaign.OperatorAgent = %+v", out.Campaign.OperatorAgent)
	}
}

func TestGetCampaignStatus_InvalidUUID_FailsLocally(t *testing.T) {
	t.Parallel()
	_, srv := newFakeBackend(t)
	r := newResolver(srv, nil)

	_, _, err := r.getCampaignStatus(context.Background(), nil, GetCampaignStatusInput{CampaignID: "not-a-uuid"})
	if err == nil || !strings.Contains(err.Error(), "not a valid UUID") {
		t.Fatalf("err = %v, want local UUID validation error", err)
	}
}

func TestGetCampaignStatus_NotFound_MapsActionableError(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	fb.campaignStatusStatus = http.StatusNotFound
	fb.campaignStatusErr = `{"error":{"code":"campaign_not_found","message":"no campaign with that id"}}`
	r := newResolver(srv, nil)

	_, _, err := r.getCampaignStatus(context.Background(), nil, GetCampaignStatusInput{CampaignID: uuid.NewString()})
	if err == nil || !strings.Contains(err.Error(), "campaign_not_found") {
		t.Fatalf("err = %v, want campaign_not_found mapping", err)
	}
}

// TestGetCampaignStatus_AcceptanceSlot_EndToEnd drives the REAL getCampaignStatus
// handler across the three seams this feature spans (E48.71 / #2503): the
// campaign-status read, the per-run stage read, and the live network probe. One
// item's acceptance stage is running (the holder), another's is
// awaiting_host_dispatch (a waiter), and a live httptest /healthz serves a git_sha
// reached via a FISHHAWK_PREVIEW_ADDR env override on newResolver. Per-layer units
// would each pass while the seam between them broke, so this asserts the shipped
// values: the held_by issue ref, the waiting issue ref, the held state, and the
// serving git_sha the probe target actually served — a scope-satisfying no-op edit
// fails it.
func TestGetCampaignStatus_AcceptanceSlot_EndToEnd(t *testing.T) {
	shrinkSlotProbeTimeout(t, 300*time.Millisecond)
	fb, srv := newFakeBackend(t)
	hz := healthzServer(t, http.StatusOK, `{"git_sha":"abc1234def"}`)

	holder, holderRun := seedItemWithAcceptanceStage(t, fb, "#26", "running", "running")
	waiter, _ := seedItemWithAcceptanceStage(t, fb, "#27", "running", "awaiting_host_dispatch")

	id := uuid.New()
	fb.campaignStatusByID[id] = CampaignStatus{
		Campaign:   Campaign{ID: id.String(), Repo: "x/y", EpicRef: "#25", State: "running", PausePolicy: "pause_campaign"},
		Items:      []CampaignItem{holder, waiter},
		Rollup:     CampaignRollup{Running: []string{"#26", "#27"}, Eligible: []string{}, Blocked: []string{}, Done: []string{}, Failed: []string{}, Cancelled: []string{}, Paused: []string{}},
		NextAction: CampaignNextAction{Action: "wait", Detail: "items are running"},
	}
	r := newResolver(srv, map[string]string{acceptancePreviewAddrEnv: hostOf(hz.URL)})

	_, out, err := r.getCampaignStatus(context.Background(), nil, GetCampaignStatusInput{CampaignID: id.String()})
	if err != nil {
		t.Fatalf("getCampaignStatus: %v", err)
	}
	if out.AcceptanceSlot == nil {
		t.Fatal("acceptance_slot should be present when an item is at the acceptance gate")
	}
	slot := out.AcceptanceSlot
	if !slot.Shared {
		t.Error("Shared should be true (acceptance validates against ONE shared slot)")
	}
	if slot.TargetHost != hostOf(hz.URL) || slot.TargetHostSource != "env" {
		t.Errorf("TargetHost,Source = %q,%q; want %q,env", slot.TargetHost, slot.TargetHostSource, hostOf(hz.URL))
	}
	if slot.State != "held" || slot.ServingGitSHA != "abc1234def" {
		t.Errorf("State,ServingGitSHA = %q,%q; want held,abc1234def", slot.State, slot.ServingGitSHA)
	}
	if slot.HeldBy == nil || slot.HeldBy.IssueRef != "#26" || slot.HeldBy.RunID != holderRun.String() {
		t.Errorf("HeldBy = %+v, want issue #26 run %s", slot.HeldBy, holderRun)
	}
	if len(slot.Waiting) != 1 || slot.Waiting[0].IssueRef != "#27" {
		t.Errorf("Waiting = %+v, want one entry for #27", slot.Waiting)
	}
}

// TestGetCampaignStatus_NoAcceptanceParticipant_OmitsSlot is the companion
// negative (E48.71 / #2503): a campaign with no acceptance-participating item
// returns AcceptanceSlot == nil and leaves the pre-existing rollup / next_actions
// assertions intact.
func TestGetCampaignStatus_NoAcceptanceParticipant_OmitsSlot(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	id := uuid.New()
	fb.campaignStatusByID[id] = CampaignStatus{
		Campaign: Campaign{ID: id.String(), Repo: "x/y", EpicRef: "#25", State: "running", PausePolicy: "pause_campaign"},
		Items: []CampaignItem{
			{ID: uuid.NewString(), IssueRef: "#26", DependsOn: []string{}, State: "eligible"},
		},
		Rollup:     CampaignRollup{Eligible: []string{"#26"}, Blocked: []string{}, Running: []string{}, Done: []string{}, Failed: []string{}, Cancelled: []string{}, Paused: []string{}},
		NextAction: CampaignNextAction{Action: "start_run", IssueRef: "#26", Detail: "this item's dependencies are satisfied"},
	}
	r := newResolver(srv, nil)

	_, out, err := r.getCampaignStatus(context.Background(), nil, GetCampaignStatusInput{CampaignID: id.String()})
	if err != nil {
		t.Fatalf("getCampaignStatus: %v", err)
	}
	if out.AcceptanceSlot != nil {
		t.Errorf("acceptance_slot should be omitted when no item is at the acceptance gate, got %+v", out.AcceptanceSlot)
	}
	// Pre-existing assertions still hold.
	if len(out.Rollup.Eligible) != 1 || out.Rollup.Eligible[0] != "#26" {
		t.Errorf("Rollup.Eligible = %+v", out.Rollup.Eligible)
	}
	if out.NextActions == nil || len(out.NextActions.Actions) == 0 {
		t.Fatalf("NextActions should be a non-empty classification, got %+v", out.NextActions)
	}
}

// --- fishhawk_resume_campaign (E25.8 / #1447) ---

// TestResumeCampaign_HappyPath_PostsToResumePath drives the chain: the path id
// round-trips and the updated (resumed) campaign decodes back.
func TestResumeCampaign_HappyPath_PostsToResumePath(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	id := uuid.New()
	fb.resumeCampaignResp = Campaign{ID: id.String(), Repo: "x/y", EpicRef: "#25", State: "running", PausePolicy: "pause_campaign"}
	r := newResolver(srv, nil)

	_, out, err := r.resumeCampaign(context.Background(), nil, ResumeCampaignInput{CampaignID: id.String()})
	if err != nil {
		t.Fatalf("resumeCampaign: %v", err)
	}
	if fb.resumeCampaignID != id {
		t.Errorf("backend got resume id %s, want %s", fb.resumeCampaignID, id)
	}
	if out.Campaign.State != "running" {
		t.Errorf("Campaign.State = %q, want running", out.Campaign.State)
	}
}

func TestResumeCampaign_InvalidUUID_FailsLocally(t *testing.T) {
	t.Parallel()
	_, srv := newFakeBackend(t)
	r := newResolver(srv, nil)

	_, _, err := r.resumeCampaign(context.Background(), nil, ResumeCampaignInput{CampaignID: "nope"})
	if err == nil || !strings.Contains(err.Error(), "not a valid UUID") {
		t.Fatalf("err = %v, want local UUID validation error", err)
	}
}

func TestResumeCampaign_NotPaused_MapsActionableError(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	fb.resumeCampaignStatus = http.StatusConflict
	fb.resumeCampaignErr = `{"error":{"code":"campaign_not_paused","message":"campaign has no paused state to resume"}}`
	r := newResolver(srv, nil)

	_, _, err := r.resumeCampaign(context.Background(), nil, ResumeCampaignInput{CampaignID: uuid.NewString()})
	if err == nil {
		t.Fatal("err = nil, want campaign_not_paused mapping")
	}
	for _, want := range []string{"campaign_not_paused", "nothing to resume"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err %q missing %q", err.Error(), want)
		}
	}
}

func TestResumeCampaign_NotFound_MapsActionableError(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	fb.resumeCampaignStatus = http.StatusNotFound
	fb.resumeCampaignErr = `{"error":{"code":"campaign_not_found","message":"no campaign with that id"}}`
	r := newResolver(srv, nil)

	_, _, err := r.resumeCampaign(context.Background(), nil, ResumeCampaignInput{CampaignID: uuid.NewString()})
	if err == nil || !strings.Contains(err.Error(), "campaign_not_found") {
		t.Fatalf("err = %v, want campaign_not_found mapping", err)
	}
}

// --- fishhawk_cancel_campaign (#2355) ---

// TestCancelCampaignTool_RoundTrip drives the tool→client→wire→decode chain: the
// path id round-trips to the backend and the cancelled campaign decodes back.
func TestCancelCampaignTool_RoundTrip(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	id := uuid.New()
	fb.cancelCampaignResp = Campaign{ID: id.String(), Repo: "x/y", EpicRef: "#25", State: "cancelled", PausePolicy: "pause_campaign"}
	r := newResolver(srv, nil)

	_, out, err := r.cancelCampaign(context.Background(), nil, CancelCampaignInput{CampaignID: id.String()})
	if err != nil {
		t.Fatalf("cancelCampaign: %v", err)
	}
	if fb.cancelCampaignID != id {
		t.Errorf("backend got cancel id %s, want %s", fb.cancelCampaignID, id)
	}
	if out.Campaign.State != "cancelled" {
		t.Errorf("Campaign.State = %q, want cancelled", out.Campaign.State)
	}
}

func TestCancelCampaign_InvalidUUID_FailsLocally(t *testing.T) {
	t.Parallel()
	_, srv := newFakeBackend(t)
	r := newResolver(srv, nil)

	_, _, err := r.cancelCampaign(context.Background(), nil, CancelCampaignInput{CampaignID: "nope"})
	if err == nil || !strings.Contains(err.Error(), "not a valid UUID") {
		t.Fatalf("err = %v, want local UUID validation error", err)
	}
}

func TestCancelCampaign_NotCancellable_MapsActionableError(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	fb.cancelCampaignStatus = http.StatusConflict
	fb.cancelCampaignErr = `{"error":{"code":"campaign_not_cancellable","message":"campaign is already in a terminal state and cannot be cancelled"}}`
	r := newResolver(srv, nil)

	_, _, err := r.cancelCampaign(context.Background(), nil, CancelCampaignInput{CampaignID: uuid.NewString()})
	if err == nil {
		t.Fatal("err = nil, want campaign_not_cancellable mapping")
	}
	for _, want := range []string{"campaign_not_cancellable", "already terminal"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err %q missing %q", err.Error(), want)
		}
	}
}

func TestCancelCampaign_NotFound_MapsActionableError(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	fb.cancelCampaignStatus = http.StatusNotFound
	fb.cancelCampaignErr = `{"error":{"code":"campaign_not_found","message":"no campaign with that id"}}`
	r := newResolver(srv, nil)

	_, _, err := r.cancelCampaign(context.Background(), nil, CancelCampaignInput{CampaignID: uuid.NewString()})
	if err == nil || !strings.Contains(err.Error(), "campaign_not_found") {
		t.Fatalf("err = %v, want campaign_not_found mapping", err)
	}
}

// --- fishhawk_start_campaign_item_run (E26.2 / #1481) ---

// TestStartCampaignItemRun_HappyPath_PostsBodyDecodesRunItem drives the whole
// tool→client→wire→decode chain: the input's issue_ref/workflow_id/workflow_ref/
// runner_kind/working_dir reach the POST body (at the campaign-id path), and the
// {run,item} response — including the run's echoed working_dir binding (E48.69 /
// #2498) — decodes back out (E2 of the plan's cross-boundary strategy).
func TestStartCampaignItemRun_HappyPath_PostsBodyDecodesRunItem(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	id := uuid.New()
	runID := uuid.NewString()
	wd := t.TempDir() // an absolute checkout path
	fb.startCampaignItemRunResp = StartCampaignItemRunResult{
		Run:  Run{ID: runID, Repo: "kuhlman-labs/fishhawk", State: "pending", RunnerKind: "local", WorkingDir: wd},
		Item: CampaignItem{ID: uuid.NewString(), IssueRef: "issue:100", State: "running", RunID: runID},
	}
	r := newResolver(srv, nil)

	_, out, err := r.startCampaignItemRun(context.Background(), nil, StartCampaignItemRunInput{
		CampaignID:  id.String(),
		IssueRef:    "issue:100",
		WorkflowID:  "feature_change",
		WorkflowRef: "main",
		RunnerKind:  "local",
		WorkingDir:  wd,
	})
	if err != nil {
		t.Fatalf("startCampaignItemRun: %v", err)
	}
	if fb.startCampaignItemRunID != id {
		t.Errorf("path campaign_id = %s, want %s", fb.startCampaignItemRunID, id)
	}
	if fb.startCampaignItemRunBody.IssueRef != "issue:100" ||
		fb.startCampaignItemRunBody.WorkflowID != "feature_change" ||
		fb.startCampaignItemRunBody.WorkflowRef != "main" ||
		fb.startCampaignItemRunBody.RunnerKind != "local" {
		t.Errorf("backend got body = %+v", fb.startCampaignItemRunBody)
	}
	if fb.startCampaignItemRunBody.WorkingDir != wd {
		t.Errorf("working_dir did not reach the POST body: got %q, want %q", fb.startCampaignItemRunBody.WorkingDir, wd)
	}
	if out.Run.ID != runID || out.Run.RunnerKind != "local" {
		t.Errorf("decoded run = %+v, want id=%s runner_kind=local", out.Run, runID)
	}
	if out.Run.WorkingDir != wd {
		t.Errorf("decoded run working_dir = %q, want the bound %q", out.Run.WorkingDir, wd)
	}
	if out.Item.IssueRef != "issue:100" || out.Item.State != "running" || out.Item.RunID != runID {
		t.Errorf("decoded item = %+v, want issue:100 running linked to %s", out.Item, runID)
	}
}

// TestStartCampaignItemRun_OmittedOptionalFields_LeavesBodyEmpty pins that
// omitting workflow_ref/runner_kind/working_dir sends empty values (the backend
// defaults them: default branch + github_actions, unbound run). runner_kind is
// omitted here (the github_actions path), so the local-requires-working_dir
// guard does not fire.
func TestStartCampaignItemRun_OmittedOptionalFields_LeavesBodyEmpty(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)

	_, _, err := r.startCampaignItemRun(context.Background(), nil, StartCampaignItemRunInput{
		CampaignID: uuid.NewString(),
		IssueRef:   "issue:1",
		WorkflowID: "feature_change",
	})
	if err != nil {
		t.Fatalf("startCampaignItemRun: %v", err)
	}
	if fb.startCampaignItemRunBody.WorkflowRef != "" || fb.startCampaignItemRunBody.RunnerKind != "" ||
		fb.startCampaignItemRunBody.WorkingDir != "" {
		t.Errorf("optional fields not empty: %+v", fb.startCampaignItemRunBody)
	}
}

// TestStartCampaignItemRun_LocalOmittedWorkingDirReachesBackend pins the E48.87
// / #2527 RELOCATION of #2498's M1 refusal. local + omitted working_dir is no
// longer refused in the MCP tool, because an omitted value is no longer
// necessarily missing: the CAMPAIGN may carry a binding this run inherits, and
// only the backend can see it. So the call must now REACH the backend (exactly
// once) rather than being refused locally — the backend decides, and refuses
// working_dir_required when the campaign is unbound too
// (TestStartCampaignItemRun_WorkingDirRequired_MapsRemedy asserts that mapping,
// TestStartCampaignItemRun_LocalUnboundCampaign_Refused in the server package
// asserts the refusal itself). github_actions + omitted still succeeds, the
// unchanged negative control.
//
// Counterfactual: restoring the removed local+omitted guard refuses locally and
// dials nothing → RED on the reached-the-backend assertion.
func TestStartCampaignItemRun_LocalOmittedWorkingDirReachesBackend(t *testing.T) {
	t.Parallel()
	t.Run("local_no_working_dir_reaches_backend", func(t *testing.T) {
		fb, srv := newFakeBackend(t)
		r := newResolver(srv, nil)

		_, _, err := r.startCampaignItemRun(context.Background(), nil, StartCampaignItemRunInput{
			CampaignID: uuid.NewString(),
			IssueRef:   "issue:1",
			WorkflowID: "feature_change",
			RunnerKind: "local",
		})
		if err != nil {
			t.Fatalf("local with no working_dir must reach the backend (the campaign may bind it), got %v", err)
		}
		if fb.startCampaignItemRunCalls != 1 {
			t.Errorf("backend dialed %d times, want exactly 1 — the local+omitted refusal moved server-side (#2527), so the MCP tool must not short-circuit it", fb.startCampaignItemRunCalls)
		}
		// Nothing is invented on the way: an omitted value stays omitted, so the
		// backend sees "no per-item override" and applies the campaign binding.
		if fb.startCampaignItemRunBody.WorkingDir != "" {
			t.Errorf("POST body working_dir = %q, want empty (an omitted per-item value must not be back-filled by the tool)", fb.startCampaignItemRunBody.WorkingDir)
		}
	})

	t.Run("github_actions_no_working_dir_succeeds", func(t *testing.T) {
		fb, srv := newFakeBackend(t)
		r := newResolver(srv, nil)

		_, _, err := r.startCampaignItemRun(context.Background(), nil, StartCampaignItemRunInput{
			CampaignID: uuid.NewString(),
			IssueRef:   "issue:1",
			WorkflowID: "feature_change",
			RunnerKind: "github_actions",
		})
		if err != nil {
			t.Fatalf("github_actions with no working_dir must succeed, got %v", err)
		}
		if fb.startCampaignItemRunCalls != 1 {
			t.Errorf("backend dialed %d times, want exactly 1 (the negative control proves the guard does not refuse everything)", fb.startCampaignItemRunCalls)
		}
	})
}

// TestStartCampaignItemRun_RelativeWorkingDirRefusedAnyRunnerKind pins the M3
// refusal (E48.69 / #2498): a relative working_dir is refused for BOTH
// runner_kind local AND github_actions, naming working_dir and absolute, and the
// backend is never dialed. Deleting the IsAbs guard lets both through → RED.
func TestStartCampaignItemRun_RelativeWorkingDirRefusedAnyRunnerKind(t *testing.T) {
	t.Parallel()
	for _, rk := range []string{"local", "github_actions"} {
		t.Run(rk, func(t *testing.T) {
			fb, srv := newFakeBackend(t)
			r := newResolver(srv, nil)

			_, _, err := r.startCampaignItemRun(context.Background(), nil, StartCampaignItemRunInput{
				CampaignID: uuid.NewString(),
				IssueRef:   "issue:1",
				WorkflowID: "feature_change",
				RunnerKind: rk,
				WorkingDir: "./sub", // relative
			})
			if err == nil || !strings.Contains(err.Error(), "working_dir") || !strings.Contains(err.Error(), "absolute") {
				t.Fatalf("err = %v, want a refusal naming working_dir and absolute", err)
			}
			if fb.startCampaignItemRunCalls != 0 {
				t.Errorf("backend was dialed %d times; a relative-path refusal must never dial the backend", fb.startCampaignItemRunCalls)
			}
		})
	}
}

// TestStartCampaignItemRun_AbsoluteWorkingDirPassedThroughCleaned pins that an
// absolute (but un-cleaned) working_dir is filepath.Clean'd and passed through to
// the POST body (E48.69 / #2498) rather than refused.
func TestStartCampaignItemRun_AbsoluteWorkingDirPassedThroughCleaned(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)

	base := t.TempDir()
	uncleaned := base + "/./" // absolute but not cleaned
	_, _, err := r.startCampaignItemRun(context.Background(), nil, StartCampaignItemRunInput{
		CampaignID: uuid.NewString(),
		IssueRef:   "issue:1",
		WorkflowID: "feature_change",
		RunnerKind: "local",
		WorkingDir: uncleaned,
	})
	if err != nil {
		t.Fatalf("absolute working_dir must pass through, got %v", err)
	}
	if fb.startCampaignItemRunBody.WorkingDir != filepath.Clean(uncleaned) {
		t.Errorf("POST body working_dir = %q, want the cleaned %q", fb.startCampaignItemRunBody.WorkingDir, filepath.Clean(uncleaned))
	}
}

// TestStartCampaignItemRun_RefusalIsTransportIndependent pins the M5 requirement
// (E48.69 / #2498, the issue's proposal 3): the working_dir guards fire on BOTH
// the HTTP transport AND stdio. On stdio the pre-change behavior was a silent
// fall-through to the client's cwd, so this test goes red against today's code
// and against any implementation that copies start_run's HTTP-only guard.
func TestStartCampaignItemRun_RefusalIsTransportIndependent(t *testing.T) {
	t.Parallel()
	type refusalCase struct {
		name string
		in   StartCampaignItemRunInput
	}
	// The M3 (relative) refusal inputs. The M1 (local + omitted) case is NO
	// LONGER an MCP-layer refusal as of E48.87 / #2527 — it moved server-side,
	// where the campaign's binding is visible — so it is pinned by
	// TestStartCampaignItemRun_LocalOmittedWorkingDirReachesBackend and the
	// server package's TestStartCampaignItemRun_LocalUnboundCampaign_Refused
	// instead. The relative refusal, which needs no I/O, stays here and stays
	// transport-independent.
	cases := []refusalCase{
		{"relative_local", StartCampaignItemRunInput{IssueRef: "issue:1", WorkflowID: "feature_change", RunnerKind: "local", WorkingDir: "./sub"}},
		{"relative_gha", StartCampaignItemRunInput{IssueRef: "issue:1", WorkflowID: "feature_change", RunnerKind: "github_actions", WorkingDir: "./sub"}},
	}
	for _, httpTransport := range []bool{false, true} {
		for _, tc := range cases {
			t.Run(fmt.Sprintf("http=%v/%s", httpTransport, tc.name), func(t *testing.T) {
				fb, srv := newFakeBackend(t)
				r := newResolver(srv, nil)
				r.httpTransport = httpTransport
				in := tc.in
				in.CampaignID = uuid.NewString()

				_, _, err := r.startCampaignItemRun(context.Background(), nil, in)
				if err == nil || !strings.Contains(err.Error(), "working_dir") {
					t.Fatalf("err = %v, want a working_dir refusal on transport http=%v", err, httpTransport)
				}
				if fb.startCampaignItemRunCalls != 0 {
					t.Errorf("backend dialed %d times on transport http=%v; the refusal must never dial the backend", fb.startCampaignItemRunCalls, httpTransport)
				}
			})
		}
	}
}

// TestStartCampaignItemRun_BindsWorkingDirInheritedByResolver is the DIRECT test
// of the inheritance leg the operator's binding condition 1 requires (E48.69 /
// #2498): mint a campaign item run carrying an absolute working_dir, then assert
// the run-aware resolver resolveWorkingDirForRun — the seam the stage verbs
// (run_stage/dispatch_stage/run_children/drive_run) call — returns that bound
// value for an OMITTED input on that run id. This observes the issue's "resolve
// by inheritance with no per-call repetition" clause directly rather than by
// composition. The fake backend persists the minted run (POST body.working_dir →
// getRunByID) so the resolver's GET reads it back.
//
// Counterfactual: remove the `WorkingDir: workingDir` binding from the
// r.api.StartCampaignItemRun call — the minted run then carries no binding, and
// resolveWorkingDirForRun over HTTP falls through to resolveWorkingDir("") which
// refuses, so the inherit assertion goes RED (an error instead of the bound dir).
func TestStartCampaignItemRun_BindsWorkingDirInheritedByResolver(t *testing.T) {
	t.Parallel()
	_, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	r.httpTransport = true // the inheriting verbs run over HTTP; stdio would fall back to cwd

	wd := t.TempDir()
	// E66.63 / #3589: the fixture's own temp root is the allowed checkout root,
	// so both the mint and the inheritance read stay ACCEPTS and keep pinning
	// the #2498 inheritance leg rather than the confinement fail-closed default.
	r.allowedRoots = []string{wd}
	_, out, err := r.startCampaignItemRun(context.Background(), nil, StartCampaignItemRunInput{
		CampaignID: uuid.NewString(),
		IssueRef:   "issue:1",
		WorkflowID: "feature_change",
		RunnerKind: "local",
		WorkingDir: wd,
	})
	if err != nil {
		t.Fatalf("startCampaignItemRun: %v", err)
	}
	mintedRunID, err := uuid.Parse(out.Run.ID)
	if err != nil {
		t.Fatalf("minted run id %q not a UUID: %v", out.Run.ID, err)
	}

	// Inheritance: an OMITTED input on the minted run resolves to the bound dir
	// with no per-call repetition.
	got, err := r.resolveWorkingDirForRun(context.Background(), mintedRunID, "")
	if err != nil {
		t.Fatalf("resolveWorkingDirForRun on the minted run with an omitted input must inherit the binding, got %v", err)
	}
	if got != filepath.Clean(wd) {
		t.Errorf("inherited working_dir = %q, want the bound %q", got, filepath.Clean(wd))
	}
}

// TestStartCampaignItemRun_BadCampaignID_FailsLocally proves the UUID guard
// rejects before any HTTP call.
func TestStartCampaignItemRun_BadCampaignID_FailsLocally(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)

	_, _, err := r.startCampaignItemRun(context.Background(), nil, StartCampaignItemRunInput{
		CampaignID: "not-a-uuid", IssueRef: "issue:1", WorkflowID: "feature_change",
	})
	if err == nil || !strings.Contains(err.Error(), "not a valid UUID") {
		t.Fatalf("err = %v, want local UUID validation", err)
	}
	if fb.startCampaignItemRunBody.IssueRef != "" {
		t.Errorf("backend was called despite bad campaign_id: %+v", fb.startCampaignItemRunBody)
	}
}

// TestStartCampaignItemRun_MissingIssueRef_FailsLocally proves the empty
// issue_ref guard rejects before any HTTP call.
func TestStartCampaignItemRun_MissingIssueRef_FailsLocally(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)

	_, _, err := r.startCampaignItemRun(context.Background(), nil, StartCampaignItemRunInput{
		CampaignID: uuid.NewString(), WorkflowID: "feature_change",
	})
	if err == nil || !strings.Contains(err.Error(), "issue_ref is required") {
		t.Fatalf("err = %v, want local issue_ref-required validation", err)
	}
	if fb.startCampaignItemRunID != uuid.Nil {
		t.Errorf("backend was called despite missing issue_ref")
	}
}

// TestStartCampaignItemRun_MissingWorkflowID_FailsLocally proves the empty
// workflow_id guard rejects before any HTTP call.
func TestStartCampaignItemRun_MissingWorkflowID_FailsLocally(t *testing.T) {
	t.Parallel()
	_, srv := newFakeBackend(t)
	r := newResolver(srv, nil)

	_, _, err := r.startCampaignItemRun(context.Background(), nil, StartCampaignItemRunInput{
		CampaignID: uuid.NewString(), IssueRef: "issue:1",
	})
	if err == nil || !strings.Contains(err.Error(), "workflow_id is required") {
		t.Fatalf("err = %v, want local workflow_id-required validation", err)
	}
}

// TestStartCampaignItemRun_WorkingDirRequired_MapsRemedy pins the MCP rendering
// of the RELOCATED rung-3 refusal (E48.87 / #2527). The backend owns the
// decision — only it can see whether the campaign carries a binding — so the
// tool's job is to turn the working_dir_required code into an operator-actionable
// remedy. It must name BOTH ways out (bind it once at start_campaign, or pass it
// for this item); naming only one would send the operator back into the per-item
// repetition this issue removes.
//
// The stub's backend message is deliberately TERSE and carries NONE of the
// remedy wording. Without that, the generic `start campaign item run: %w`
// fallback renders the code AND the backend message, so a rich server message
// would satisfy every substring assertion with the mapping deleted — the test
// would be green against a control that is not there (observed: this exact test
// passed under the deletion until the fixture was made terse). Every assertion
// below is therefore on wording the TOOL adds.
func TestStartCampaignItemRun_WorkingDirRequired_MapsRemedy(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	fb.startCampaignItemRunStatus = http.StatusBadRequest
	fb.startCampaignItemRunErr = `{"error":{"code":"working_dir_required","message":"no checkout bound"}}`
	r := newResolver(srv, nil)

	_, _, err := r.startCampaignItemRun(context.Background(), nil, StartCampaignItemRunInput{
		CampaignID: uuid.NewString(), IssueRef: "issue:100", WorkflowID: "feature_change", RunnerKind: "local",
	})
	if err == nil {
		t.Fatal("err = nil, want a working_dir_required mapping")
	}
	// Remedy 1 (bind once at the campaign), remedy 2 (pass it for this item),
	// and the resolve-your-own-checkout instruction — none of which appear in
	// the backend message above.
	for _, want := range []string{
		"bind working_dir ONCE on the campaign at fishhawk_start_campaign",
		"pass an absolute working_dir for this item",
		"resolve your own checkout",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err %q missing %q — the remedy must name both ways out", err.Error(), want)
		}
	}
}

// TestStartCampaignItemRun_ItemNotEligible_MapsActionableError maps the DAG-gate
// refusal onto an operator-actionable error naming the surface to poll.
func TestStartCampaignItemRun_ItemNotEligible_MapsActionableError(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	fb.startCampaignItemRunStatus = http.StatusConflict
	fb.startCampaignItemRunErr = `{"error":{"code":"item_not_eligible","message":"blocked on dependency issue:99; it must succeed before this item can start"}}`
	r := newResolver(srv, nil)

	_, _, err := r.startCampaignItemRun(context.Background(), nil, StartCampaignItemRunInput{
		CampaignID: uuid.NewString(), IssueRef: "issue:100", WorkflowID: "feature_change",
	})
	if err == nil {
		t.Fatal("err = nil, want item_not_eligible mapping")
	}
	for _, want := range []string{"item_not_eligible", "issue:99", "fishhawk_get_campaign_status"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err %q missing %q", err.Error(), want)
		}
	}
}

// TestStartCampaignItemRun_ItemHumanLed_MapsActionableError maps the DISTINCT
// human-led refusal (#1697): a deps-satisfied autonomy:low item yields
// item_human_led, and the wrapper routes to out-of-band handling + re-poll
// WITHOUT the "start the ref" suffix the item_not_eligible case keeps. The fake
// backend returns the byte-real error JSON the server writes (status + code +
// the human-led detail shape), so the decode/wrap path runs against the true
// wire shape rather than a hand-built apiError.
func TestStartCampaignItemRun_ItemHumanLed_MapsActionableError(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	fb.startCampaignItemRunStatus = http.StatusConflict
	fb.startCampaignItemRunErr = `{"error":{"code":"item_human_led","message":"item is deps-satisfied but autonomy:low (human-led); a human must lead it — do not start an agent run (next_action: attend_human_led)"}}`
	r := newResolver(srv, nil)

	_, _, err := r.startCampaignItemRun(context.Background(), nil, StartCampaignItemRunInput{
		CampaignID: uuid.NewString(), IssueRef: "issue:101", WorkflowID: "feature_change",
	})
	if err == nil {
		t.Fatal("err = nil, want item_human_led mapping")
	}
	for _, want := range []string{"item_human_led", "human-led", "fishhawk_get_campaign_status"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err %q missing %q", err.Error(), want)
		}
	}
	if strings.Contains(err.Error(), "start the ref") || strings.Contains(err.Error(), "next_action names") {
		t.Errorf("err must NOT tell the caller to start a ref: %q", err.Error())
	}
}

// TestStartCampaignItemRun_CampaignNotStartable_MapsActionableError maps the
// paused/terminal-campaign refusal.
func TestStartCampaignItemRun_CampaignNotStartable_MapsActionableError(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	fb.startCampaignItemRunStatus = http.StatusConflict
	fb.startCampaignItemRunErr = `{"error":{"code":"campaign_not_startable","message":"campaign is not in a state that can start an item run"}}`
	r := newResolver(srv, nil)

	_, _, err := r.startCampaignItemRun(context.Background(), nil, StartCampaignItemRunInput{
		CampaignID: uuid.NewString(), IssueRef: "issue:1", WorkflowID: "feature_change",
	})
	if err == nil || !strings.Contains(err.Error(), "campaign_not_startable") {
		t.Fatalf("err = %v, want campaign_not_startable mapping", err)
	}
	if !strings.Contains(err.Error(), "fishhawk_resume_campaign") {
		t.Errorf("err %q should point at the resume tool", err.Error())
	}
}

// TestStartCampaignItemRun_ItemNotFound_MapsActionableError maps the
// unknown-issue_ref refusal.
func TestStartCampaignItemRun_ItemNotFound_MapsActionableError(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	fb.startCampaignItemRunStatus = http.StatusNotFound
	fb.startCampaignItemRunErr = `{"error":{"code":"campaign_item_not_found","message":"no campaign item with that issue_ref"}}`
	r := newResolver(srv, nil)

	_, _, err := r.startCampaignItemRun(context.Background(), nil, StartCampaignItemRunInput{
		CampaignID: uuid.NewString(), IssueRef: "issue:nope", WorkflowID: "feature_change",
	})
	if err == nil || !strings.Contains(err.Error(), "campaign_item_not_found") {
		t.Fatalf("err = %v, want campaign_item_not_found mapping", err)
	}
}

// --- no-epic (items-without-epic_ref) TRUE end-to-end test (E48.36 / #2051,
// binding condition 1) ---

// fakeMCPResolverProvider is a workmgmt.Provider that implements
// IssueSetDependencyResolver, so the E2E test can drive the REAL server no-epic
// branch without any GitHub. It returns a canned result over the named issues.
type fakeMCPResolverProvider struct {
	name     string
	result   *workmgmt.EpicChildrenResult
	captured workmgmt.IssueSetRequest
	// err, when non-nil, is returned INSTEAD of result — the seam the #3113
	// cross-boundary tests drive a *workmgmt.IssueSetResolutionTimeout through.
	err error
	// ctxDeadlineAtEntry is the resolver context's deadline as observed on ENTRY
	// to ResolveDependencies, and ctxHasDeadline whether it carried one at all.
	// The no-epic branch must hand the resolver a BOUNDED context (#3113); the
	// epic branch deliberately must not.
	ctxDeadlineAtEntry time.Time
	ctxHasDeadline     bool
}

func (f *fakeMCPResolverProvider) Name() string { return f.name }

func (f *fakeMCPResolverProvider) File(_ context.Context, _ workmgmt.ProviderRequest) (*workmgmt.CreatedItem, error) {
	return &workmgmt.CreatedItem{Provider: f.name}, nil
}

func (f *fakeMCPResolverProvider) ResolveDependencies(ctx context.Context, req workmgmt.IssueSetRequest) (*workmgmt.EpicChildrenResult, error) {
	f.captured = req
	f.ctxDeadlineAtEntry, f.ctxHasDeadline = ctx.Deadline()
	if f.err != nil {
		return nil, f.err
	}
	return f.result, nil
}

// stubMCPAPITokens is a minimal apitoken.Repository that resolves exactly one
// bearer string to a canned token (with write:campaigns), so the E2E test can
// drive the REAL server auth middleware. Every other method is nil via the
// embedded interface — an accidental call panics loudly.
type stubMCPAPITokens struct {
	apitoken.Repository
	tok *apitoken.Token
	// delay makes authentication deliberately expensive. requireWriteScope runs
	// INSIDE handleCreateCampaign, AFTER its requestStart anchor, so this is
	// pre-resolution work that a deadline anchored at handler entry must cover
	// and one anchored at the resolver call would not.
	delay time.Duration
}

func (s *stubMCPAPITokens) Authenticate(_ context.Context, plaintext string) (*apitoken.Token, error) {
	if s.delay > 0 {
		time.Sleep(s.delay)
	}
	if s.tok != nil && plaintext == s.tok.PlainText {
		return s.tok, nil
	}
	return nil, apitoken.ErrNotFound
}

// TestStartCampaign_NoEpic_E2E_ThroughRealServer is the binding-condition-1 TRUE
// end-to-end test: it drives fishhawk_start_campaign with items present and
// epic_ref ABSENT through the REAL MCP client request-build/serialization → an
// httptest server wrapping the REAL server.Handler() (so handleCreateCampaign
// runs, including its bearerAuth + requireWriteScope) → the no-epic branch → a
// fake IssueSetDependencyResolver → campaign.Assemble → Persist (real Postgres),
// and asserts the campaign assembles over EXACTLY the named issues. This proves
// epic_ref is emitted as "" and the server treats "" as ABSENT (routing to the
// no-epic branch) AND that the branch wiring reaches ResolveDependencies — so a
// serialization change (epic_ref dropped/renamed) or a branch-decision
// regression turns this test RED.
func TestStartCampaign_NoEpic_E2E_ThroughRealServer(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := campaign.NewPostgresRepository(pool)

	// A no-epic resolver over exactly {101, 102}: 102 depends on 101.
	prov := &fakeMCPResolverProvider{
		name: workmgmt.Default().Provider,
		result: &workmgmt.EpicChildrenResult{
			Children: []workmgmt.EpicChild{{Number: 101, Title: "first"}, {Number: 102, Title: "second"}},
			Edges:    []workmgmt.DependsEdge{{From: 102, To: 101}},
		},
	}
	workmgmt.Register(prov)

	const bearer = "fhk_noepic_e2e"
	tokRepo := &stubMCPAPITokens{tok: &apitoken.Token{
		ID: uuid.New(), Subject: "github:op", Scopes: []string{"write:campaigns"}, PlainText: bearer,
	}}
	// GitHub nil: the runless install resolution is skipped, so scope stays zero
	// and the fake resolver (which ignores scope) still runs.
	s := server.New(server.Config{CampaignRepo: repo, APITokenRepo: tokRepo})
	// Interpose a capturing middleware so the test can inspect the RAW request
	// body the real MCP client serialized. Routing to the no-epic branch alone is
	// vacuous for the load-bearing serialization claim: the server trims and
	// branches identically whether epic_ref is "" or absent, so only the raw wire
	// body proves the client emitted epic_ref as "" (non-omitempty) rather than
	// dropping the key. If a future refactor re-adds omitempty and drops the key,
	// this assertion — not the routing check — turns the test RED.
	handler := s.Handler()
	var capturedBody []byte
	capture := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodPost && req.URL.Path == "/v0/campaigns" {
			b, rerr := io.ReadAll(req.Body)
			if rerr != nil {
				t.Errorf("read captured request body: %v", rerr)
			}
			capturedBody = b
			req.Body = io.NopCloser(bytes.NewReader(b))
		}
		handler.ServeHTTP(w, req)
	})
	httpSrv := httptest.NewServer(capture)
	t.Cleanup(httpSrv.Close)

	r := &runResolver{api: newAPIClient(config{backendURL: httpSrv.URL, apiToken: bearer})}

	// items present, epic_ref ABSENT — the load-bearing no-epic serialization.
	_, out, err := r.startCampaign(context.Background(), nil, StartCampaignInput{
		Repo:  "kuhlman-labs/fishhawk",
		Items: []string{"issue:101", "issue:102"},
	})
	if err != nil {
		t.Fatalf("startCampaign (no-epic E2E): %v", err)
	}
	// The REAL client emitted epic_ref as "" on the wire (not omitted): the
	// load-bearing no-epic serialization binding condition 1 requires. This is the
	// non-vacuous assertion — routing works whether the key is "" or absent, so the
	// raw body is the only proof the client kept the key and serialized "".
	if !bytes.Contains(capturedBody, []byte(`"epic_ref":""`)) {
		t.Errorf("request body = %s, want it to carry \"epic_ref\":\"\" (client must serialize the no-epic sentinel, not drop the key)", capturedBody)
	}
	// The server routed to the no-epic branch and forwarded the named items.
	if got := prov.captured.Items; len(got) != 2 || got[0] != "issue:101" || got[1] != "issue:102" {
		t.Fatalf("resolver got items = %v, want [issue:101 issue:102] (proves epic_ref==\"\" routed to the no-epic branch)", got)
	}
	if out.Campaign.EpicRef != "" {
		t.Errorf("created epic_ref = %q, want empty (no-epic variant)", out.Campaign.EpicRef)
	}

	// The campaign assembled + persisted over EXACTLY the named issues.
	id, perr := uuid.Parse(out.Campaign.ID)
	if perr != nil {
		t.Fatalf("parse created id %q: %v", out.Campaign.ID, perr)
	}
	items, lerr := repo.ListCampaignItemsForCampaign(context.Background(), id)
	if lerr != nil {
		t.Fatalf("list items: %v", lerr)
	}
	if len(items) != 2 {
		t.Fatalf("persisted items = %+v, want exactly {101,102}", items)
	}
	byRef := map[string][]string{}
	for _, it := range items {
		byRef[it.IssueRef] = it.DependsOn
	}
	if _, ok := byRef["issue:101"]; !ok {
		t.Errorf("missing issue:101; items = %+v", items)
	}
	if deps, ok := byRef["issue:102"]; !ok || len(deps) != 1 || deps[0] != "issue:101" {
		t.Errorf("issue:102 depends_on = %v, want [issue:101]", deps)
	}
}

// TestStartCampaignItemRun_OversizedRow_BoundedThroughHandler drives the verb
// that concretely broke on 2026-08-07 at 75,963 characters (#2510). It is a
// MUTATING verb — the run is minted and the item linked by the time this
// response renders — so the row is reduced rather than the response rejected,
// and the elisions block must survive the SDK's in-handler output-schema
// validation.
func TestStartCampaignItemRun_OversizedRow_BoundedThroughHandler(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	campaignID := uuid.New()
	runID := uuid.NewString()
	fb.startCampaignItemRunResp = StartCampaignItemRunResult{
		Run:  worstCaseIssueRun(runID),
		Item: CampaignItem{ID: uuid.NewString(), IssueRef: "issue:100", State: "running", RunID: runID},
	}

	raw := callBoundedToolOverSDK(t, srv, nil, registerStartCampaignItemRun, "fishhawk_start_campaign_item_run",
		map[string]any{
			"campaign_id": campaignID.String(),
			"issue_ref":   "issue:100",
			"workflow_id": "feature_change",
			"runner_kind": "github_actions",
		})

	var out StartCampaignItemRunOutput
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	assertBoundedWithElisions(t, "fishhawk_start_campaign_item_run", raw, out.Elisions, mcpResponseByteBudgetDefault)
	if out.Run.ID != runID {
		t.Errorf("the minted run id was lost to the bound: %+v", out.Run)
	}
	if out.Item.IssueRef != "issue:100" {
		t.Errorf("the linked item was lost to the bound: %+v", out.Item)
	}
}

// TestGetCampaignStatus_Closed_E2E_ThroughRealServer is the cross-boundary
// done-means for the #2681 `closed` next_action: it drives a REAL
// Postgres-backed campaign through the REAL server.Handler() over httptest, the
// REAL MCP apiClient JSON decode, and campaignNextActionsFor rendering in ONE
// test — so a json-tag rename or an enum-name drift between the server's
// campaignNextActionPayload and this package's CampaignNextAction turns it RED
// rather than passing per-layer.
//
// It asserts BOTH terminal arms across the boundary:
//   - a CANCELLED campaign with an unfinished item decodes as `closed` +
//     NextActions.State campaign_closed carrying the single standalone
//     fishhawk_start_run;
//   - a terminal-FAILED campaign WITH a restartable item still decodes as
//     `start_run` with the reopen-flavoured detail.
func TestGetCampaignStatus_Closed_E2E_ThroughRealServer(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := campaign.NewPostgresRepository(pool)
	ctx := context.Background()

	const bearer = "fhk_closed_e2e"
	tokRepo := &stubMCPAPITokens{tok: &apitoken.Token{
		ID: uuid.New(), Subject: "github:op", Scopes: []string{"write:campaigns", "read:runs"}, PlainText: bearer,
	}}
	s := server.New(server.Config{CampaignRepo: repo, APITokenRepo: tokRepo})
	httpSrv := httptest.NewServer(s.Handler())
	t.Cleanup(httpSrv.Close)
	r := &runResolver{api: newAPIClient(config{backendURL: httpSrv.URL, apiToken: bearer})}

	// seed builds a campaign in cState whose items are driven to the given
	// states, and returns its id.
	seed := func(t *testing.T, cState campaign.State, items map[string]campaign.ItemState) uuid.UUID {
		t.Helper()
		c, err := repo.CreateCampaign(ctx, campaign.CreateCampaignParams{Repo: "kuhlman-labs/fishhawk", EpicRef: "issue:99"})
		if err != nil {
			t.Fatalf("create campaign: %v", err)
		}
		for ref, st := range items {
			it, err := repo.CreateCampaignItem(ctx, campaign.CreateCampaignItemParams{CampaignID: c.ID, IssueRef: ref})
			if err != nil {
				t.Fatalf("create item %s: %v", ref, err)
			}
			if _, err := repo.TransitionCampaignItem(ctx, it.ID, st); err != nil {
				t.Fatalf("item %s →%s: %v", ref, st, err)
			}
		}
		if _, err := repo.TransitionCampaign(ctx, c.ID, cState); err != nil {
			t.Fatalf("campaign →%s: %v", cState, err)
		}
		return c.ID
	}

	// --- arm 1: a CANCELLED campaign with an unfinished item -> closed ---
	closedID := seed(t, campaign.StateCancelled, map[string]campaign.ItemState{
		"issue:100": campaign.ItemStateSucceeded,
		"issue:101": campaign.ItemStateFailed,
	})
	_, out, err := r.getCampaignStatus(ctx, nil, GetCampaignStatusInput{CampaignID: closedID.String()})
	if err != nil {
		t.Fatalf("getCampaignStatus (closed): %v", err)
	}
	if out.NextAction.Action != "closed" {
		t.Fatalf("decoded next_action = %+v, want action \"closed\" (the server's terminal filter must survive the wire)", out.NextAction)
	}
	if out.NextAction.IssueRef != "issue:101" {
		t.Errorf("decoded issue_ref = %q, want issue:101 (the stranded ref is carried)", out.NextAction.IssueRef)
	}
	// The DETAIL arrived intact — not merely a non-empty string.
	if !strings.Contains(out.NextAction.Detail, "cancelled") || !strings.Contains(out.NextAction.Detail, "fishhawk_start_run") {
		t.Errorf("decoded detail = %q, want it to name the terminal state and the standalone verb", out.NextAction.Detail)
	}
	if out.NextActions == nil || out.NextActions.State != "campaign_closed" {
		t.Fatalf("next_actions = %+v, want State campaign_closed", out.NextActions)
	}
	if len(out.NextActions.Actions) != 1 || out.NextActions.Actions[0].Action != "fishhawk_start_run" {
		t.Errorf("next_actions actions = %+v, want exactly one fishhawk_start_run", out.NextActions.Actions)
	}
	if out.NextActions.Actions[0].Params["trigger_ref"] != "issue:101" {
		t.Errorf("next_actions params = %v, want trigger_ref issue:101", out.NextActions.Actions[0].Params)
	}

	// --- arm 2: a terminal-FAILED campaign WITH a restartable item -> start_run ---
	failedID := seed(t, campaign.StateFailed, map[string]campaign.ItemState{
		"issue:200": campaign.ItemStateSucceeded,
		"issue:201": campaign.ItemStateFailed,
	})
	_, out2, err := r.getCampaignStatus(ctx, nil, GetCampaignStatusInput{CampaignID: failedID.String()})
	if err != nil {
		t.Fatalf("getCampaignStatus (failed+restartable): %v", err)
	}
	if out2.NextAction.Action != "start_run" || out2.NextAction.IssueRef != "issue:201" {
		t.Fatalf("decoded next_action = %+v, want start_run issue:201 (the reopen keeps this arm legal)", out2.NextAction)
	}
	if !strings.Contains(out2.NextAction.Detail, "REOPENS") {
		t.Errorf("decoded detail = %q, want the reopen-flavoured detail", out2.NextAction.Detail)
	}
	// The failed restartable item rides rollup.failed, the slice of its own
	// state (#5267), never rollup.cancelled; the classifier routes a failed or
	// cancelled restartable ref to the campaign-item restart verb.
	if !slices.Contains(out2.Rollup.Failed, "issue:201") {
		t.Errorf("decoded rollup.failed = %v, want issue:201 (a restartable failed item rides failed, #5267)", out2.Rollup.Failed)
	}
	if slices.Contains(out2.Rollup.Cancelled, "issue:201") {
		t.Errorf("decoded rollup.cancelled = %v, must not contain issue:201 (a failed item is never shown as cancelled, #5267)", out2.Rollup.Cancelled)
	}
	if out2.NextActions == nil || out2.NextActions.State != "campaign_start_run" {
		t.Fatalf("next_actions = %+v, want State campaign_start_run", out2.NextActions)
	}
	if len(out2.NextActions.Actions) != 1 || out2.NextActions.Actions[0].Action != "fishhawk_start_campaign_item_run" {
		t.Errorf("next_actions actions = %+v, want exactly one fishhawk_start_campaign_item_run", out2.NextActions.Actions)
	}

	// --- arm 3 (E32.11 / #1737): a stranded item WITH a linked run carries the
	// operator-gated filing suggestion LAST. This is the cross-boundary proof
	// that the campaign's ITEMS survive the wire into campaignNextActionsFor —
	// the seam the #1737 signature widening introduces. A per-layer unit passes
	// on a hand-built []CampaignItem while a dropped `run_id` json tag or an
	// items list that never reaches the classifier would leave the operator with
	// no filing move at all.
	linkedRun, err := runpkg.NewPostgresRepository(pool).CreateRun(ctx, runpkg.CreateRunParams{
		Repo:          "kuhlman-labs/fishhawk",
		WorkflowID:    "feature_change",
		WorkflowSHA:   "deadbeef",
		TriggerSource: runpkg.TriggerCLI,
	})
	if err != nil {
		t.Fatalf("create linked run: %v", err)
	}
	linkedID := seed(t, campaign.StateCancelled, map[string]campaign.ItemState{
		"issue:300": campaign.ItemStateSucceeded,
		"issue:301": campaign.ItemStateFailed,
	})
	items, err := repo.ListCampaignItemsForCampaign(ctx, linkedID)
	if err != nil {
		t.Fatalf("list items: %v", err)
	}
	for _, it := range items {
		if it.IssueRef == "issue:301" {
			if _, err := repo.SetCampaignItemRun(ctx, it.ID, &linkedRun.ID); err != nil {
				t.Fatalf("link run to item: %v", err)
			}
		}
	}
	_, out3, err := r.getCampaignStatus(ctx, nil, GetCampaignStatusInput{CampaignID: linkedID.String()})
	if err != nil {
		t.Fatalf("getCampaignStatus (closed+linked run): %v", err)
	}
	if out3.NextActions == nil || out3.NextActions.State != "campaign_closed" {
		t.Fatalf("next_actions = %+v, want State campaign_closed", out3.NextActions)
	}
	acts := out3.NextActions.Actions
	if len(acts) != 2 || acts[0].Action != "fishhawk_start_run" || acts[1].Action != "fishhawk_report_product_issue" {
		t.Fatalf("next_actions actions = %+v, want [fishhawk_start_run fishhawk_report_product_issue] — the recovery move leads, filing is LAST", acts)
	}
	filing := acts[1]
	if filing.Params["run_id"] != linkedRun.ID.String() {
		t.Errorf("filing run_id = %q, want the STUCK ITEM'S own run id %q (not the campaign's)", filing.Params["run_id"], linkedRun.ID)
	}
	if filing.Params["kind"] != "bug" || filing.Consumes != consumesNone {
		t.Errorf("filing action = %+v, want kind=bug consumes=none", filing)
	}
	if !strings.Contains(filing.Reason, "issue:301") || !strings.Contains(filing.Reason, "failed") {
		t.Errorf("filing reason = %q, want it to name the stranded item and its state", filing.Reason)
	}
}

// TestStartCampaignItemRun_FloorTier_CarriesRunnerKindResolution (#4485,
// approval condition C1): the runner_kind_resolution survives the ADR-077 FLOOR
// tier, where the response is rebuilt from a zero value and only non-omitempty
// fields are re-installed (carryNonOmitemptyFields). The fixture forces the
// floor through the real tool handler and asserts BOTH values in the actual
// tool response, read from the raw structured content rather than a decode
// that could mask an absent key.
//
// Counterfactual: give StartCampaignItemRunOutput.RunnerKindResolution
// omitempty → the floor drops it → RED.
func TestStartCampaignItemRun_FloorTier_CarriesRunnerKindResolution(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fb, srv := newFakeBackend(t)
	campaignID := uuid.New()
	runID := uuid.NewString()
	fb.startCampaignItemRunResp = StartCampaignItemRunResult{
		Run: floorForcingRun(runID),
		Item: CampaignItem{
			ID: uuid.NewString(), IssueRef: "acme/widgets#7", RunID: runID, State: "running",
		},
		RunnerKindResolution: &campaignRunnerKindResolution{RunnerKind: "local", Source: "campaign_working_dir"},
	}

	cfg := config{backendURL: srv.URL, apiToken: "tok-test"}
	srvMCP := buildServer(cfg)
	registerTools(srvMCP, &runResolver{api: newAPIClient(cfg), getenv: envFuncFromMap(map[string]string{runStatusBudgetEnvVar: "1"})})

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := srvMCP.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer serverSession.Close()
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer clientSession.Close()

	res, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "fishhawk_start_campaign_item_run",
		Arguments: map[string]any{
			"campaign_id": campaignID.String(),
			"issue_ref":   "acme/widgets#7",
			"workflow_id": "feature_change",
		},
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if res.IsError {
		t.Fatalf("CallTool returned IsError; content: %+v", res.Content)
	}
	structured, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("marshal structured content: %v", err)
	}
	var raw struct {
		Elisions             *Elisions       `json:"elisions"`
		RunnerKindResolution json.RawMessage `json:"runner_kind_resolution"`
	}
	if err := json.Unmarshal(structured, &raw); err != nil {
		t.Fatalf("decode tool output %s: %v", structured, err)
	}
	if raw.Elisions == nil || raw.Elisions.Tier != floorTierName {
		t.Fatalf("fixture did not reach the floor tier through the handler: %s", structured)
	}
	var got map[string]any
	if err := json.Unmarshal(raw.RunnerKindResolution, &got); err != nil || got == nil {
		t.Fatalf("floor-tier response carries no runner_kind_resolution (raw %q): %s", raw.RunnerKindResolution, structured)
	}
	if got["runner_kind"] != "local" || got["source"] != "campaign_working_dir" {
		t.Errorf("floor-tier runner_kind_resolution = %v, want {runner_kind: local, source: campaign_working_dir}", got)
	}
}

// TestStartCampaignItemRun_FloorTier_BoundedThroughHandler is the cross-boundary
// test (#2576 step 9): it drives fishhawk_start_campaign_item_run through the
// fakeBackend seam AND the MCP SDK in-memory transport at a floor-clamped
// budget, with an oversized issue_context and a multi-element depends_on, so the
// floor's per-field elisions block must pass the reflected output-schema
// validation INSIDE the handler and carry the campaign-items pointer built from
// the caller's campaign_id. Per-layer units would each pass while that seam
// broke.
func TestStartCampaignItemRun_FloorTier_BoundedThroughHandler(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fb, srv := newFakeBackend(t)
	campaignID := uuid.New()
	runID := uuid.NewString()

	// Seed a run whose issue_context is oversized AND whose retained strings are
	// inflated (floorForcingRun), so the within-row tiers cannot get it under the
	// convergence floor and the ladder is driven INTO the floor tier — where the
	// three-element depends_on is truncated and itemised.
	fb.startCampaignItemRunResp = StartCampaignItemRunResult{
		Run: floorForcingRun(runID),
		Item: CampaignItem{
			ID: uuid.NewString(), IssueRef: "kuhlman-labs/fishhawk#2576",
			DependsOn: []string{"kuhlman-labs/fishhawk#2508", "kuhlman-labs/fishhawk#2510", "kuhlman-labs/fishhawk#2546"},
			RunID:     runID, State: "running",
		},
	}

	cfg := config{backendURL: srv.URL, apiToken: "tok-test"}
	srvMCP := buildServer(cfg)
	registerTools(srvMCP, &runResolver{api: newAPIClient(cfg), getenv: envFuncFromMap(map[string]string{runStatusBudgetEnvVar: "1"})})

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := srvMCP.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer serverSession.Close()
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer clientSession.Close()

	res, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "fishhawk_start_campaign_item_run",
		Arguments: map[string]any{
			"campaign_id": campaignID.String(),
			"issue_ref":   "kuhlman-labs/fishhawk#2576",
			"workflow_id": "feature_change",
		},
	})
	if err != nil {
		if strings.Contains(err.Error(), "validating tool output") {
			t.Fatalf("the floor elisions block failed the SDK's output-schema validation: %v", err)
		}
		t.Fatalf("CallTool: %v", err)
	}
	if res.IsError {
		t.Fatalf("CallTool returned IsError; content: %+v", res.Content)
	}

	structured, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("marshal structured content: %v", err)
	}
	var out StartCampaignItemRunOutput
	if err := json.Unmarshal(structured, &out); err != nil {
		t.Fatalf("decode tool output %s: %v", structured, err)
	}
	if out.Elisions == nil || out.Elisions.Tier != floorTierName {
		t.Fatalf("did not reach the floor tier through the handler: %s", structured)
	}
	if err := validateWireElisions(out.Elisions); err != nil {
		t.Errorf("round-tripped floor elisions violate their own classification: %v", err)
	}

	var saw bool
	want := "GET /v0/campaigns/" + campaignID.String() + "/items"
	for _, f := range out.Elisions.Fields {
		if f.Field == "item.depends_on" {
			saw = true
			if f.Class != string(classStored) || f.Pointer != want {
				t.Errorf("item.depends_on entry = {class %q pointer %q}, want stored + %q built from the caller's campaign_id", f.Class, f.Pointer, want)
			}
		}
	}
	if !saw {
		t.Errorf("no item.depends_on floor entry crossed the handler boundary: %s", structured)
	}
}

// TestStartCampaign_GroomingRunID_Forwarded pins the E54.6 / #2238 wire seam:
// a grooming_run_id (plus its cap and supersession acknowledgement) reaches the
// backend as the typed grooming_source block, and epic_ref/items stay empty.
func TestStartCampaign_GroomingRunID_Forwarded(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)

	const runID = "11111111-2222-3333-4444-555555555555"
	if _, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{
		Repo:                    "kuhlman-labs/fishhawk",
		GroomingRunID:           runID,
		GroomingLimit:           5,
		GroomingAllowSuperseded: true,
	}); err != nil {
		t.Fatalf("startCampaign: %v", err)
	}
	gs := fb.createCampaignBody.GroomingSource
	if gs == nil {
		t.Fatal("POST body carried no grooming_source block")
	}
	if gs.RunID != runID || gs.Limit != 5 || !gs.AllowSuperseded {
		t.Errorf("grooming_source = %+v, want run_id=%s limit=5 allow_superseded=true", gs, runID)
	}
	if fb.createCampaignBody.EpicRef != "" || len(fb.createCampaignBody.Items) != 0 {
		t.Errorf("grooming-sourced create sent epic_ref=%q items=%v, want both empty",
			fb.createCampaignBody.EpicRef, fb.createCampaignBody.Items)
	}
}

// TestStartCampaign_GroomingSourceOmittedWhenUnused proves the unchanged-path
// guarantee: an epic campaign sends NO grooming_source key at all, so a
// pre-#2238 backend sees a byte-identical body.
func TestStartCampaign_GroomingSourceOmittedWhenUnused(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)
	if _, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{
		Repo: "kuhlman-labs/fishhawk", EpicRef: "#25",
	}); err != nil {
		t.Fatalf("startCampaign: %v", err)
	}
	if fb.createCampaignBody.GroomingSource != nil {
		t.Errorf("epic campaign sent grooming_source %+v, want none", fb.createCampaignBody.GroomingSource)
	}
}

// TestStartCampaign_GroomingSourceConflicts is the CLIENT-SIDE mutual-exclusion
// refusal — one case per conflicting source, each asserting the backend was
// never dialed (the point of refusing locally).
func TestStartCampaign_GroomingSourceConflicts(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		in      StartCampaignInput
		wantSub string
	}{
		{"with epic_ref", StartCampaignInput{Repo: "x/y", GroomingRunID: "r", EpicRef: "#25"}, "cannot be combined with epic_ref"},
		{"with items", StartCampaignInput{Repo: "x/y", GroomingRunID: "r", Items: []string{"101"}}, "cannot be combined with items"},
		{"negative limit", StartCampaignInput{Repo: "x/y", GroomingRunID: "r", GroomingLimit: -1}, "must be >= 0"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fb, srv := newFakeBackend(t)
			r := newResolver(srv, nil)
			_, _, err := r.startCampaign(context.Background(), nil, tc.in)
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.wantSub)
			}
			if fb.createCampaignBody.Repo != "" {
				t.Errorf("backend was dialed despite a local refusal: %+v", fb.createCampaignBody)
			}
		})
	}
}

// TestStartCampaign_GroomingRefusalRemedies asserts, one case per backend
// refusal code, that the operator message names the ACTION rather than echoing
// the code. Each case drives the real handler against the fake backend's error
// body, so the mapping is exercised end to end rather than asserted by
// inspection.
func TestStartCampaign_GroomingRefusalRemedies(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		body    string
		status  int
		wantSub string
	}{
		{
			"superseded names the newer run and the acknowledgement",
			`{"error":{"code":"grooming_order_superseded","message":"newer order exists","details":{"superseded_by":"99999999-9999-9999-9999-999999999999"}}}`,
			422, "99999999-9999-9999-9999-999999999999",
		},
		{
			"undetermined says the acknowledgement does NOT bypass it",
			`{"error":{"code":"grooming_order_supersession_undetermined","message":"scan could not prove absence"}}`,
			422, "grooming_allow_superseded does NOT bypass this",
		},
		{
			"unreadable says explicitly NOT to reach for the acknowledgement",
			`{"error":{"code":"grooming_order_supersession_unreadable","message":"list runs failed"}}`,
			502, "do NOT reach for grooming_allow_superseded",
		},
		{
			"not approved names the gate",
			`{"error":{"code":"grooming_order_not_approved","message":"no approval"}}`,
			422, "Approve its groom stage's gate",
		},
		{
			"absent names the grooming workflow",
			`{"error":{"code":"grooming_order_absent","message":"no report"}}`,
			422, "run the backlog_grooming workflow first",
		},
		{
			"not found explains the cross-account indistinguishability",
			`{"error":{"code":"grooming_run_not_found","message":"missing"}}`,
			404, "another account is reported identically",
		},
		{
			"repo mismatch names the repo",
			`{"error":{"code":"grooming_order_repo_mismatch","message":"other repo"}}`,
			422, "only be fed by an order for its own repo",
		},
		{
			"empty explains why nothing was campaignable",
			`{"error":{"code":"grooming_order_empty","message":"no issues"}}`,
			422, "names no issue in",
		},
		{
			"invalid points at re-running the grooming workflow",
			`{"error":{"code":"grooming_order_invalid","message":"bad report"}}`,
			422, "re-run the grooming workflow",
		},
		{
			"grooming-flavored dangling names the widen/drop remedy",
			`{"error":{"code":"campaign_dangling_dependency","message":"edge outside batch","details":{"dangling_source":"grooming_order","dangling_not_child":["issue:5->issue:9"],"grooming_run_id":"abc","grooming_order_limit":3}}}`,
			422, "WIDEN the batch",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fb, srv := newFakeBackend(t)
			fb.createCampaignStatus = tc.status
			fb.createCampaignErr = tc.body
			r := newResolver(srv, nil)
			_, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{
				Repo: "kuhlman-labs/fishhawk", GroomingRunID: "11111111-2222-3333-4444-555555555555",
			})
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.wantSub)
			}
		})
	}
}

// TestStartCampaign_GroomingDanglingDoesNotStealEpicRemedy pins the branch
// ORDER: a dangling failure WITHOUT the grooming provenance detail must keep
// the pre-#2238 epic wording. Without this, adding the grooming branch could
// silently retarget every epic campaign's remedy.
func TestStartCampaign_GroomingDanglingDoesNotStealEpicRemedy(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	fb.createCampaignStatus = 422
	fb.createCampaignErr = `{"error":{"code":"campaign_dangling_dependency","message":"bad edge","details":{"dangling_not_child":["issue:5->issue:9"]}}}`
	r := newResolver(srv, nil)
	_, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{Repo: "x/y", EpicRef: "#25"})
	if err == nil || !strings.Contains(err.Error(), "fix the epic's dependency edges") {
		t.Fatalf("err = %v, want the unchanged epic remedy", err)
	}
	if strings.Contains(err.Error(), "WIDEN the batch") {
		t.Fatalf("epic campaign got the grooming-order remedy: %v", err)
	}
}

// TestStartCampaign_UnreadableUnparsableToken_NamesTokenAndExplanation is the
// #2956 consumer test: an unreadable-only details map whose edge carries an
// `unparsable:` ref renders the token INSIDE the unreadable remedy clause (which
// previously named no edges) AND the cross-repo explanation.
func TestStartCampaign_UnreadableUnparsableToken_NamesTokenAndExplanation(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	fb.createCampaignStatus = http.StatusUnprocessableEntity
	fb.createCampaignErr = `{"error":{"code":"campaign_dangling_dependency","message":"unreadable edge","details":{"epic_ref":"#25","dangling_state_unreadable":["issue:2032->unparsable:0123456789abcdef:\"other/repo#12\""]}}}`
	r := newResolver(srv, nil)

	_, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{Repo: "x/y", EpicRef: "#25"})
	if err == nil {
		t.Fatal("err = nil, want mapping")
	}
	msg := err.Error()
	for _, want := range []string{"could not be read", "other/repo#12", "unparsable:", "cross-repo"} {
		if !strings.Contains(msg, want) {
			t.Errorf("err %q missing %q", msg, want)
		}
	}
	if strings.Contains(msg, "issue:0") {
		t.Errorf("err %q renders issue:0 — forbidden", msg)
	}
}

// TestStartCampaign_UnreadableNumericToken_OmitsCrossRepoExplanation pins operator
// condition 5: a transient forge-read failure on a NUMERIC target (issue:N, no
// unparsable: prefix) must NOT append the cross-repo explanation — that would be
// misleading noise on the common transient-error case.
func TestStartCampaign_UnreadableNumericToken_OmitsCrossRepoExplanation(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	fb.createCampaignStatus = http.StatusUnprocessableEntity
	fb.createCampaignErr = `{"error":{"code":"campaign_dangling_dependency","message":"unreadable edge","details":{"epic_ref":"#25","dangling_state_unreadable":["issue:2032->issue:1700"]}}}`
	r := newResolver(srv, nil)

	_, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{Repo: "x/y", EpicRef: "#25"})
	if err == nil {
		t.Fatal("err = nil, want mapping")
	}
	msg := err.Error()
	if !strings.Contains(msg, "could not be read") || !strings.Contains(msg, "issue:1700") {
		t.Errorf("err %q missing the base unreadable clause naming issue:1700", msg)
	}
	if strings.Contains(msg, "cross-repo") || strings.Contains(msg, "unparsable:") {
		t.Errorf("err %q wrongly labels a numeric transient-read failure a cross-repo cause", msg)
	}
}

// TestStartCampaign_GroomingUnreadableUnparsableToken_NamesTokenAndExplanation
// (routed #2956 untested path): unreadableRemedyClause is called from BOTH the
// grooming-source branch and the non-grooming branch, but the sibling #2956 tests
// all drive the non-grooming path. This drives the GROOMING branch — details carry
// dangling_source: grooming_order plus a dangling_state_unreadable unparsable:
// entry — and asserts the token AND the conditional cross-repo sentence appear in
// the grooming remedy too.
func TestStartCampaign_GroomingUnreadableUnparsableToken_NamesTokenAndExplanation(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	fb.createCampaignStatus = http.StatusUnprocessableEntity
	fb.createCampaignErr = `{"error":{"code":"campaign_dangling_dependency","message":"unreadable edge","details":{"dangling_source":"grooming_order","grooming_run_id":"abc","grooming_order_limit":3,"dangling_state_unreadable":["issue:2032->unparsable:0123456789abcdef:\"other/repo#12\""]}}}`
	r := newResolver(srv, nil)

	_, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{Repo: "x/y", GroomingRunID: "11111111-1111-1111-1111-111111111111"})
	if err == nil {
		t.Fatal("err = nil, want mapping")
	}
	msg := err.Error()
	for _, want := range []string{"could not be read", "other/repo#12", "unparsable:", "cross-repo"} {
		if !strings.Contains(msg, want) {
			t.Errorf("grooming remedy %q missing %q", msg, want)
		}
	}
	if strings.Contains(msg, "issue:0") {
		t.Errorf("grooming remedy %q renders issue:0 — forbidden", msg)
	}
}

// unparsableE2EGHAPI is a minimal stub of the exported workmgmt/github.API
// interface for the #2956 end-to-end test: only GetIssue is meaningful, the rest
// return zero values (the same pattern boardSyncGHAPI uses). It records GetIssue
// calls per number so the test can pin that the anchored regex kept the cross-repo
// token from ever reaching a local lookup (operator condition 4).
type unparsableE2EGHAPI struct {
	issues   map[int]*githubclient.Issue
	getCalls map[int]int
	// blockedByCalls records IssueBlockedBy calls per number, guarded by mu.
	blockedByCalls map[int]int

	// mu guards getCalls, the fake's own bookkeeping state. ResolveDependencies
	// fetches with bounded CONCURRENCY since #3113 (fetchIssuesBounded), so
	// concurrent GetIssue calls race on the lazy-init and the increment without
	// it (#3226). This is the fake's OWN bookkeeping lock, not a lock standing
	// in for anything in the production path — the production path has no
	// shared mutable state across goroutines at all (workers return values over
	// a channel and the parent merges).
	mu sync.Mutex
}

func (f *unparsableE2EGHAPI) GetIssue(_ context.Context, _ forge.CredentialScope, _ githubclient.RepoRef, number int) (*githubclient.Issue, error) {
	f.mu.Lock()
	if f.getCalls == nil {
		f.getCalls = map[int]int{}
	}
	f.getCalls[number]++
	f.mu.Unlock()
	if iss, ok := f.issues[number]; ok {
		return iss, nil
	}
	return nil, fmt.Errorf("githubclient: issue #%d not found", number)
}

// IssueBlockedBy implements the github provider's optional blockedByReader
// extension (#4028). ResolveDependencies is a campaign path, so it reads every
// named item's native "blocked by" relation and fails closed as unsupported on
// an api without this method. The stub records NO native relation, so every
// edge stays the marker line's legacy_text edge. It is mutex-guarded like
// GetIssue because the bounded pool calls it concurrently (#3226).
func (f *unparsableE2EGHAPI) IssueBlockedBy(_ context.Context, _ forge.CredentialScope, _ githubclient.RepoRef, number int) ([]githubclient.BlockingIssueRef, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.blockedByCalls == nil {
		f.blockedByCalls = map[int]int{}
	}
	f.blockedByCalls[number]++
	return nil, nil
}

// blockedBySnapshot returns a copy of blockedByCalls taken under mu.
func (f *unparsableE2EGHAPI) blockedBySnapshot() map[int]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[int]int, len(f.blockedByCalls))
	for k, v := range f.blockedByCalls {
		out[k] = v
	}
	return out
}

// callSnapshot returns a copy of getCalls taken under mu, so callers never
// touch the fake's bookkeeping map directly.
func (f *unparsableE2EGHAPI) callSnapshot() map[int]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[int]int, len(f.getCalls))
	for k, v := range f.getCalls {
		out[k] = v
	}
	return out
}

func (f *unparsableE2EGHAPI) CreateIssue(context.Context, forge.CredentialScope, githubclient.RepoRef, githubclient.CreateIssueParams) (*githubclient.CreatedIssue, error) {
	return nil, errors.New("unused")
}
func (f *unparsableE2EGHAPI) IssueNodeID(context.Context, forge.CredentialScope, githubclient.RepoRef, int) (string, error) {
	return "", nil
}
func (f *unparsableE2EGHAPI) ProjectFields(context.Context, forge.CredentialScope, githubclient.ProjectCoord, string) (*githubclient.ProjectMeta, error) {
	return nil, nil
}
func (f *unparsableE2EGHAPI) ProjectItemStatus(context.Context, forge.CredentialScope, string, string, string) (*githubclient.ProjectItemStatus, error) {
	return nil, nil
}
func (f *unparsableE2EGHAPI) AddProjectItem(context.Context, forge.CredentialScope, string, string) (string, error) {
	return "", nil
}
func (f *unparsableE2EGHAPI) SetProjectItemSingleSelect(context.Context, forge.CredentialScope, string, string, string, string) error {
	return nil
}
func (f *unparsableE2EGHAPI) AddSubIssue(context.Context, forge.CredentialScope, string, string) error {
	return nil
}
func (f *unparsableE2EGHAPI) ListSubIssues(context.Context, forge.CredentialScope, string) ([]githubclient.SubIssue, error) {
	return nil, nil
}
func (f *unparsableE2EGHAPI) SearchIssuesByTitle(context.Context, forge.CredentialScope, string) ([]githubclient.IssueTitleResult, error) {
	return nil, nil
}
func (f *unparsableE2EGHAPI) ListRepoIssues(context.Context, forge.CredentialScope, githubclient.RepoRef, githubclient.ListRepoIssuesOptions) ([]githubclient.RepoIssue, error) {
	return nil, nil
}
func (f *unparsableE2EGHAPI) UpdateIssue(context.Context, forge.CredentialScope, githubclient.RepoRef, int, githubclient.UpdateIssueParams) (*githubclient.Issue, error) {
	return nil, nil
}
func (f *unparsableE2EGHAPI) ProjectsTokenConfigured() bool { return false }

// TestStartCampaign_UnparseableDependsOnToken_ReachesOperatorMessageEndToEnd is
// the CROSS-BOUNDARY binding test (#2956 step 9): it starts from a REAL
// `Depends on: #1639, other/repo#12, 42` marker string served by a stub of the
// exported workmgmt/github.API, drives the ACTUAL provider path
// (github.New(stub).ResolveDependencies) so RawDigest/RawDisplay/ToRef/ToRefDigest
// are populated by PRODUCTION code (no hand-built edge), carries the provider-
// produced result through campaign.Assemble -> server.DanglingDependencyDetails
// -> a json.Marshal'd 422 envelope served over the httptest fake backend ->
// r.startCampaign, and asserts the final operator text names the cross-repo token,
// carries `unparsable:`, and never `issue:0`.
//
// It ALSO pins operator condition 4: GetIssue is called exactly for the out-of-set
// numeric targets {1639, 42} (plus the in-set fetch of 2032) and NEVER for the
// reduced cross-repo number 12 — the anchored regex kept the cross-repo ref from
// ever reaching a local lookup.
func TestStartCampaign_UnparseableDependsOnToken_ReachesOperatorMessageEndToEnd(t *testing.T) {
	t.Parallel()
	stub := &unparsableE2EGHAPI{issues: map[int]*githubclient.Issue{
		// The in-set item whose body carries the mixed marker.
		2032: {Number: 2032, Title: "in-set", Body: "Depends on: #1639, other/repo#12, 42", State: "open"},
		// The two out-of-set NUMERIC targets are ordinary references (open), so
		// they still classify as dangling — and are READ by classifyOutOfSetTarget.
		1639: {Number: 1639, Title: "num a", State: "open"},
		42:   {Number: 42, Title: "num b", State: "open"},
	}, getCalls: map[int]int{}}

	// Drive the REAL provider path — the marker is parsed by production code.
	res, err := wmgithub.New(stub).ResolveDependencies(context.Background(), workmgmt.IssueSetRequest{
		Target: workmgmt.Target{Scope: forge.FromGitHubInstallationID(99), Repo: workmgmt.Repo{Owner: "kuhlman-labs", Name: "fishhawk"}},
		Items:  []string{"2032"},
	})
	if err != nil {
		t.Fatalf("ResolveDependencies: %v", err)
	}

	// Operator condition 4: GetIssue reached the two out-of-set numbers and the
	// in-set fetch, and NEVER the reduced cross-repo number 12.
	calls := stub.callSnapshot()
	if calls[1639] == 0 || calls[42] == 0 {
		t.Errorf("GetIssue calls = %v, want a read for both out-of-set numeric targets 1639 and 42", calls)
	}
	if got := calls[12]; got != 0 {
		t.Errorf("GetIssue(#12) called %d times — the cross-repo token other/repo#12 must NEVER reach a local lookup", got)
	}
	if len(calls) != 3 { // 2032 (in-set), 1639, 42
		t.Errorf("GetIssue call set = %v, want exactly {2032,1639,42}", calls)
	}
	// The native "blocked by" relation is read for the NAMED item only, never
	// for an out-of-set target (#4028).
	if native := stub.blockedBySnapshot(); len(native) != 1 || native[2032] != 1 {
		t.Errorf("IssueBlockedBy calls = %v, want exactly one for the named item 2032", native)
	}
	// Every edge the marker line yields is tagged legacy_text (#4028).
	for _, e := range res.DroppedEdges {
		if e.Source != workmgmt.DependencySourceLegacyText {
			t.Errorf("dropped edge %+v Source = %q, want legacy_text", e, e.Source)
		}
	}
	if len(res.DroppedEdges) != 3 {
		t.Errorf("dropped edges = %+v, want 3 (1639, 42, other/repo#12)", res.DroppedEdges)
	}

	// Carry the provider-produced result through Assemble (fails closed on the
	// dropped edges) -> the REAL server details-map builder -> the 422 envelope.
	_, aerr := campaign.Assemble("", res)
	var de *campaign.DanglingDependencyError
	if !errors.As(aerr, &de) {
		t.Fatalf("Assemble err = %v, want *DanglingDependencyError", aerr)
	}
	body, merr := json.Marshal(map[string]any{
		"error": map[string]any{
			"code":    "campaign_dangling_dependency",
			"message": de.Error(),
			"details": server.DanglingDependencyDetails(de, ""),
		},
	})
	if merr != nil {
		t.Fatalf("marshal envelope: %v", merr)
	}

	fb, srv := newFakeBackend(t)
	fb.createCampaignStatus = http.StatusUnprocessableEntity
	fb.createCampaignErr = string(body)
	r := newResolver(srv, nil)

	_, _, gotErr := r.startCampaign(context.Background(), nil, StartCampaignInput{Repo: "kuhlman-labs/fishhawk", Items: []string{"2032"}})
	if gotErr == nil {
		t.Fatal("err = nil, want campaign_dangling_dependency mapping")
	}
	msg := gotErr.Error()
	if !strings.Contains(msg, "other/repo#12") {
		t.Errorf("operator message %q does not name the cross-repo token", msg)
	}
	if !strings.Contains(msg, "unparsable:") {
		t.Errorf("operator message %q missing the unparsable: prefix", msg)
	}
	if strings.Contains(msg, "issue:0") {
		t.Errorf("operator message %q renders issue:0 for the unresolvable target — forbidden (#2956)", msg)
	}
}

// TestUnparsableE2EGHAPI_GetIssueIsConcurrencySafe is the DETERMINISTIC -race
// counterfactual vehicle for unparsableE2EGHAPI's mu (#3226): 64 goroutines
// hammer GetIssue 16 times each across a small number set, so a removed mutex
// races on the very first run — where the end-to-end test above only races
// intermittently at fetchIssuesBounded's 8-way fan-out.
func TestUnparsableE2EGHAPI_GetIssueIsConcurrencySafe(t *testing.T) {
	t.Parallel()
	numbers := []int{2032, 1639, 42}
	stub := &unparsableE2EGHAPI{
		issues: map[int]*githubclient.Issue{
			2032: {Number: 2032, Title: "a", State: "open"},
			1639: {Number: 1639, Title: "b", State: "open"},
			42:   {Number: 42, Title: "c", State: "open"},
		},
		getCalls: map[int]int{},
	}

	const goroutines = 64
	const perGoroutine = 16
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perGoroutine; i++ {
				n := numbers[i%len(numbers)]
				if _, err := stub.GetIssue(context.Background(), forge.CredentialScope{}, githubclient.RepoRef{}, n); err != nil {
					t.Errorf("GetIssue(#%d): %v", n, err)
				}
			}
		}()
	}
	wg.Wait()

	calls := stub.callSnapshot()
	// wantCounts mirrors the goroutine body's own i%len(numbers) cycling, so the
	// expected per-number total is exact regardless of whether perGoroutine
	// divides evenly by len(numbers).
	wantCounts := make(map[int]int, len(numbers))
	for i := 0; i < perGoroutine; i++ {
		wantCounts[numbers[i%len(numbers)]]++
	}
	for n := range wantCounts {
		wantCounts[n] *= goroutines
	}
	for _, n := range numbers {
		if got, want := calls[n], wantCounts[n]; got != want {
			t.Errorf("GetIssue(#%d) called %d times, want exactly %d", n, got, want)
		}
	}
}

// --- issue-set resolution timeout, end to end (E54.59 / #3113) ---

// noopIssueSetCampaignRepo satisfies server.Config's CampaignRepo nil-check
// without a database. Every #3113 timeout test refuses BEFORE assembly, so no
// repository method is ever called; the embedded nil interface makes an
// accidental call panic loudly rather than pass silently.
type noopIssueSetCampaignRepo struct {
	campaign.Repository
}

// startIssueSetTimeoutServer stands up the REAL server.Handler() over httptest
// with a resolver fake that returns the supplied error, and returns a
// runResolver whose apiClient is the REAL MCP client pointed at it. Every test
// below therefore crosses the full boundary the operator asked for: provider
// error type -> handleCreateCampaign's 504 -> the 5xx detail redactor -> the
// real HTTP decoder -> the real fishhawk_start_campaign renderer.
func startIssueSetTimeoutServer(t *testing.T, cfg server.Config, resolveErr error, authDelay time.Duration) (*runResolver, *fakeMCPResolverProvider) {
	t.Helper()
	prov := &fakeMCPResolverProvider{name: workmgmt.Default().Provider, err: resolveErr}
	workmgmt.Register(prov)

	const bearer = "fhk_issueset_timeout"
	cfg.CampaignRepo = &noopIssueSetCampaignRepo{}
	cfg.APITokenRepo = &stubMCPAPITokens{
		delay: authDelay,
		tok: &apitoken.Token{
			ID: uuid.New(), Subject: "github:op", Scopes: []string{"write:campaigns"}, PlainText: bearer,
		},
	}
	s := server.New(cfg)
	httpSrv := httptest.NewServer(s.Handler())
	t.Cleanup(httpSrv.Close)
	return &runResolver{api: newAPIClient(config{backendURL: httpSrv.URL, apiToken: bearer})}, prov
}

// TestStartCampaignIssueSetTimeoutRendersCounts is the CROSS-BOUNDARY test the
// plan requires. Testing the two ends separately lets a wrong detail TYPE pass
// both — the server writes Go ints, the client decodes JSON numbers as float64,
// and a renderer that asserted int would silently degrade — so this drives ONE
// path: the REAL server's 504 (built from a real
// *workmgmt.IssueSetResolutionTimeout, past the real 5xx default-deny detail
// redactor) through the REAL apiClient decoder into the REAL
// fishhawk_start_campaign renderer, and asserts the OPERATOR TEXT names the
// counts and the suggested limit.
func TestStartCampaignIssueSetTimeoutRendersCounts(t *testing.T) {
	r, prov := startIssueSetTimeoutServer(t,
		server.Config{IssueSetResolutionBudget: 90 * time.Second},
		&workmgmt.IssueSetResolutionTimeout{Resolved: 37, Total: 60, SuggestedLimit: 37, Phase: "phase 1"},
		0)

	_, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{
		Repo:  "kuhlman-labs/fishhawk",
		Items: []string{"issue:101", "issue:102"},
	})
	if err == nil {
		t.Fatal("startCampaign succeeded, want the rendered issue_set_resolution_timeout refusal")
	}
	if prov.captured.Items == nil {
		t.Fatal("the resolver was never reached — the request did not route to the no-epic branch")
	}
	msg := err.Error()
	for _, want := range []string{
		"issue_set_resolution_timeout",
		"resolved 37 of 60",
		"90s issue-set budget",
		"grooming_order_limit=37",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("rendered refusal %q does not name %q", msg, want)
		}
	}
	// The refusal must NOT be the generic create-campaign wrapper: that is what
	// shipped before the renderer arm existed, and it carries no counts.
	if strings.HasPrefix(msg, "create campaign:") {
		t.Errorf("rendered refusal fell through to the generic wrapper: %q", msg)
	}
}

// TestStartCampaignIssueSetTimeoutNoSuggestionRenders is the NO-SUGGESTION
// variant. The backend OMITS suggested_grooming_order_limit when it could not
// PROVE a fitting value (SuggestedLimit 0), so the renderer must say so and
// offer bisection rather than invent a number — in particular it must never
// advise an operator to request zero items.
func TestStartCampaignIssueSetTimeoutNoSuggestionRenders(t *testing.T) {
	r, _ := startIssueSetTimeoutServer(t,
		server.Config{IssueSetResolutionBudget: 90 * time.Second},
		&workmgmt.IssueSetResolutionTimeout{Resolved: 0, Total: 60, SuggestedLimit: 0, Phase: "phase 1"},
		0)

	_, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{
		Repo:  "kuhlman-labs/fishhawk",
		Items: []string{"issue:101", "issue:102"},
	})
	if err == nil {
		t.Fatal("startCampaign succeeded, want the rendered refusal")
	}
	msg := err.Error()
	for _, want := range []string{
		"issue_set_resolution_timeout",
		"resolved 0 of 60",
		"could not prove ANY item count that fits",
		"bisect",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("rendered refusal %q does not name %q", msg, want)
		}
	}
	if strings.Contains(msg, "grooming_order_limit=0") {
		t.Errorf("rendered refusal advises requesting ZERO items: %q", msg)
	}
}

// TestStartCampaignIssueSetTimeoutClampedBudgetOnTheWire closes operator
// condition 1(a) from the CLIENT's vantage. server.Config is exported, so a
// budget above MaxIssueSetResolutionBudget can be constructed by any caller —
// a test, an embedded use, a second binary — with fishhawkd's startup refusal
// nowhere in the picture. This builds exactly such a Config and asserts the
// EFFECTIVE budget observed on the wire (the 504's budget_seconds, rendered
// into the operator text) is the CEILING, and that the ceiling is below the
// client's own timeout. That is what makes the constant relationship pin in
// client_test.go mean something about the running system.
func TestStartCampaignIssueSetTimeoutClampedBudgetOnTheWire(t *testing.T) {
	over := server.MaxIssueSetResolutionBudget + time.Hour
	r, prov := startIssueSetTimeoutServer(t,
		server.Config{IssueSetResolutionBudget: over},
		&workmgmt.IssueSetResolutionTimeout{Resolved: 5, Total: 60, SuggestedLimit: 5, Phase: "phase 1"},
		0)

	beforeRequest := time.Now()
	_, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{
		Repo:  "kuhlman-labs/fishhawk",
		Items: []string{"issue:101", "issue:102"},
	})
	if err == nil {
		t.Fatal("startCampaign succeeded, want the rendered refusal")
	}
	msg := err.Error()
	wantCeiling := fmt.Sprintf("%ds issue-set budget", int(server.MaxIssueSetResolutionBudget/time.Second))
	if !strings.Contains(msg, wantCeiling) {
		t.Errorf("rendered refusal %q does not name the CLAMPED %s ceiling — a Config built above the maximum was honoured verbatim", msg, wantCeiling)
	}
	notClamped := fmt.Sprintf("%ds issue-set budget", int(over/time.Second))
	if strings.Contains(msg, notClamped) {
		t.Errorf("rendered refusal names the UNCLAMPED %s: the ceiling is not enforced at the read site", notClamped)
	}
	if server.MaxIssueSetResolutionBudget >= issueSetClientTimeout {
		t.Errorf("the clamped ceiling %s is not below the client's %s timeout", server.MaxIssueSetResolutionBudget, issueSetClientTimeout)
	}
	// The rendered budget_seconds is a NUMBER THE HANDLER PRINTS; the deadline
	// the resolver actually receives is the thing that bounds the work. Assert
	// the latter too, so a clamp applied only to the printed number (and not to
	// the context) cannot green this test. Measured from BEFORE the request, so
	// an unclamped Config's hour-long deadline lands well past the bound.
	if !prov.ctxHasDeadline {
		t.Fatal("the no-epic resolver received an UNBOUNDED context — the budget is not applied at all")
	}
	// beforeRequest is taken OUTSIDE the process boundary, so the handler's own
	// requestStart anchor is later than it by the request's transit latency. The
	// bound therefore carries a minute of slack for that skew — which costs no
	// discrimination here, because an UNCLAMPED Config would put the deadline a
	// full HOUR past the ceiling.
	const transitSlack = time.Minute
	if latest := beforeRequest.Add(server.MaxIssueSetResolutionBudget + transitSlack); prov.ctxDeadlineAtEntry.After(latest) {
		t.Errorf("resolver deadline %s is past beforeRequest+%s: the over-maximum Config was honoured verbatim in the CONTEXT even though the printed budget_seconds was clamped",
			prov.ctxDeadlineAtEntry.Format(time.RFC3339Nano), server.MaxIssueSetResolutionBudget)
	}
}

// TestIssueSetTimeoutRemedyDegrades covers the renderer's DEFENSIVE branches
// directly: detail values arrive as JSON numbers (float64), so a missing or
// wrong-typed value must degrade to the generic remedy rather than render a
// bogus zero. Each branch gets its own assertion.
func TestIssueSetTimeoutRemedyDegrades(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		details map[string]any
		want    []string
		notWant []string
	}{
		{
			name:    "nil details degrades on every read",
			details: nil,
			want:    []string{"did not finish", "within its issue-set budget", "could not prove ANY item count"},
			notWant: []string{"resolved 0 of 0", "grooming_order_limit="},
		},
		{
			name:    "counts present as JSON float64 render",
			details: map[string]any{"resolved": float64(12), "items_total": float64(60), "budget_seconds": float64(120), "suggested_grooming_order_limit": float64(12)},
			want:    []string{"resolved 12 of 60", "120s issue-set budget", "grooming_order_limit=12"},
		},
		{
			name:    "wrong-typed counts degrade rather than render a zero",
			details: map[string]any{"resolved": "12", "items_total": nil, "budget_seconds": true},
			want:    []string{"did not finish", "within its issue-set budget"},
			notWant: []string{"resolved 0 of 0", "0s issue-set budget"},
		},
		{
			name:    "resolved present but items_total absent degrades both",
			details: map[string]any{"resolved": float64(12)},
			want:    []string{"did not finish"},
			notWant: []string{"resolved 12 of"},
		},
		{
			name:    "a wrong-typed suggestion falls back to bisection",
			details: map[string]any{"resolved": float64(1), "items_total": float64(9), "suggested_grooming_order_limit": "9"},
			want:    []string{"resolved 1 of 9", "bisect"},
			notWant: []string{"grooming_order_limit=9"},
		},
		{
			name:    "a zero suggestion is never rendered as a number",
			details: map[string]any{"resolved": float64(0), "items_total": float64(9), "suggested_grooming_order_limit": float64(0)},
			want:    []string{"could not prove ANY item count", "bisect"},
			notWant: []string{"grooming_order_limit=0"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := issueSetTimeoutRemedy(tc.details)
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("remedy %q does not name %q", got, w)
				}
			}
			for _, nw := range tc.notWant {
				if strings.Contains(got, nw) {
					t.Errorf("remedy %q must not name %q", got, nw)
				}
			}
		})
	}
}

// TestDetailInt covers the numeric accessor's branches: JSON float64 (the wire
// path), a hand-built int (the unit-test path), and every other type / an
// absent key reporting ABSENT so callers degrade instead of rendering a zero.
func TestDetailInt(t *testing.T) {
	t.Parallel()
	details := map[string]any{
		"f": float64(7), "i": 9, "s": "7", "b": true, "n": nil, "neg": float64(-3),
	}
	for _, tc := range []struct {
		key    string
		want   int
		wantOK bool
	}{
		{"f", 7, true},
		{"i", 9, true},
		{"neg", -3, true},
		{"s", 0, false},
		{"b", 0, false},
		{"n", 0, false},
		{"absent", 0, false},
	} {
		got, ok := detailInt(details, tc.key)
		if got != tc.want || ok != tc.wantOK {
			t.Errorf("detailInt(%q) = (%d, %v), want (%d, %v)", tc.key, got, ok, tc.want, tc.wantOK)
		}
	}
}

// --- work-item provider selector (E69.x / #3645) ---

// TestStartCampaign_ProviderReachesRequestBody is the CROSS-BOUNDARY seam test
// for the new selector. Scope spans the MCP tool input schema → the MCP HTTP
// client request body → the REST handler's decoder → provider registry
// dispatch, so per-layer units are insufficient (#624/#627).
//
// It drives the REAL startCampaign against an httptest server wrapping the REAL
// server.Handler(), captures the RAW marshalled body and asserts the key is
// spelled EXACTLY `provider` with the passed value. The server-side half is
// what makes it a SEAM test rather than a serialization unit: handleCreateCampaign's
// decoder runs with DisallowUnknownFields already enabled, so a key-name drift
// between mcpserver.campaignCreateRequest and server.createCampaignRequest
// surfaces as a 400 decode failure rather than a silently dropped selector.
func TestStartCampaign_ProviderReachesRequestBody(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := campaign.NewPostgresRepository(pool)

	// Registered under the DEFAULT provider id so the explicit selector names a
	// LIVE registered id and the create reaches the provider dispatch.
	prov := &fakeMCPResolverProvider{
		name: workmgmt.Default().Provider,
		result: &workmgmt.EpicChildrenResult{
			Children: []workmgmt.EpicChild{{Number: 101, Title: "first"}},
		},
	}
	workmgmt.Register(prov)

	const bearer = "fhk_provider_seam"
	tokRepo := &stubMCPAPITokens{tok: &apitoken.Token{
		ID: uuid.New(), Subject: "github:op", Scopes: []string{"write:campaigns"}, PlainText: bearer,
	}}
	s := server.New(server.Config{CampaignRepo: repo, APITokenRepo: tokRepo})

	handler := s.Handler()
	var capturedBody []byte
	capture := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodPost && req.URL.Path == "/v0/campaigns" {
			b, rerr := io.ReadAll(req.Body)
			if rerr != nil {
				t.Errorf("read captured request body: %v", rerr)
			}
			capturedBody = b
			req.Body = io.NopCloser(bytes.NewReader(b))
		}
		handler.ServeHTTP(w, req)
	})
	httpSrv := httptest.NewServer(capture)
	t.Cleanup(httpSrv.Close)
	r := &runResolver{api: newAPIClient(config{backendURL: httpSrv.URL, apiToken: bearer})}

	t.Run("passed provider is spelled exactly provider on the wire", func(t *testing.T) {
		capturedBody = nil
		_, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{
			Repo:     "kuhlman-labs/fishhawk",
			Items:    []string{"issue:101"},
			Provider: workmgmt.Default().Provider,
		})
		if err != nil {
			t.Fatalf("startCampaign: %v — a decode failure here IS the key-drift signal (DisallowUnknownFields)", err)
		}
		want := `"provider":"` + workmgmt.Default().Provider + `"`
		if !bytes.Contains(capturedBody, []byte(want)) {
			t.Errorf("request body = %s, want it to carry %s", capturedBody, want)
		}
	})

	t.Run("omitted provider emits NO provider key (byte-identical pre-change body)", func(t *testing.T) {
		capturedBody = nil
		_, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{
			Repo:  "kuhlman-labs/fishhawk",
			Items: []string{"issue:101"},
		})
		if err != nil {
			t.Fatalf("startCampaign: %v", err)
		}
		if bytes.Contains(capturedBody, []byte(`"provider"`)) {
			t.Errorf("request body = %s, want NO provider key at all when the selector is omitted", capturedBody)
		}
	})
}

// TestStartCampaign_ProviderUnregistered_MapsActionableError pins the new
// 400 validation_failed tool-error arm: the message names the offending value
// and the registered set from the backend details.
func TestStartCampaign_ProviderUnregistered_MapsActionableError(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	fb.createCampaignStatus = http.StatusBadRequest
	fb.createCampaignErr = `{"error":{"code":"validation_failed","message":"provider must name a work-item provider this deployment has registered","details":{"field":"provider","got":"nope","registered":["github_projects","gitlab"]}}}`
	r := newResolver(srv, nil)

	_, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{
		Repo: "kuhlman-labs/fishhawk", EpicRef: "#25", Provider: "nope",
	})
	if err == nil {
		t.Fatal("startCampaign succeeded, want the validation_failed tool error")
	}
	msg := err.Error()
	for _, want := range []string{"validation_failed", "nope", "github_projects", "gitlab", "omit provider"} {
		if !strings.Contains(msg, want) {
			t.Errorf("tool error = %q, want it to name %q", msg, want)
		}
	}
}

// TestStartCampaign_OtherValidationFailed_KeepsGenericWrapper pins the OTHER
// half of the validation_failed arm's guard: a validation_failed on a DIFFERENT
// field falls out of the switch to the generic wrapper, byte-unchanged.
func TestStartCampaign_OtherValidationFailed_KeepsGenericWrapper(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	fb.createCampaignStatus = http.StatusBadRequest
	fb.createCampaignErr = `{"error":{"code":"validation_failed","message":"working_dir must be an absolute path","details":{"field":"working_dir","got":"rel"}}}`
	r := newResolver(srv, nil)

	_, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{
		Repo: "kuhlman-labs/fishhawk", EpicRef: "#25",
	})
	if err == nil {
		t.Fatal("startCampaign succeeded, want an error")
	}
	if !strings.HasPrefix(err.Error(), "create campaign:") {
		t.Errorf("tool error = %q, want the generic \"create campaign:\" wrapper for a non-provider validation_failed", err.Error())
	}
}

// TestStartCampaign_ProviderUnimplemented_SurfacesRemedy pins the new 501 arm:
// the backend's static-literal `remedy` is surfaced VERBATIM, along with the
// resolved provider and the registered set. Both named modes are driven,
// because the remedy text is what distinguishes them and a single case would
// pass with the modes flattened.
//
// THE ASSERTIONS ARE DISCRIMINATING BY CONSTRUCTION, and that is load-bearing.
// The generic `create campaign: %w` fallback renders the *apiError as
// `fishhawk: HTTP 501 (provider_unimplemented): <message>; details: {...}` —
// a JSON dump that ALREADY contains the code, the provider id, the registered
// set AND the remedy text. A substring check for any of those therefore passes
// with the arm DELETED (observed: the first draft of this test was green under
// the deletion). So the assertions are on what ONLY the arm produces: the
// absence of the `create campaign:` wrapper prefix, and the arm's own
// connective phrasing.
func TestStartCampaign_ProviderUnimplemented_SurfacesRemedy(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		body     string
		wantSubs []string
	}{
		{
			name: "m1 deployment wired no provider",
			body: `{"error":{"code":"provider_unimplemented","message":"this deployment has no work-item provider registered, so campaigns cannot be assembled","details":{"provider":"github_projects","registered":[],"remedy":"configure the GitHub App credentials (FISHHAWKD_GITHUB_APP_ID and FISHHAWKD_GITHUB_APP_PRIVATE_KEY_FILE) to register github_projects"}}}`,
			wantSubs: []string{
				"provider_unimplemented", "github_projects",
				"FISHHAWKD_GITHUB_APP_ID",
			},
		},
		{
			name: "m2 resolved id not among the registered",
			body: `{"error":{"code":"provider_unimplemented","message":"the resolved work-item provider is not implemented","details":{"provider":"jira","registered":["github_projects"],"remedy":"pass ` + "`provider`" + ` on this request naming one of the registered ids"}}}`,
			wantSubs: []string{
				"provider_unimplemented", "jira", "github_projects",
				"pass `provider` on this request",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fb, srv := newFakeBackend(t)
			fb.createCampaignStatus = http.StatusNotImplemented
			fb.createCampaignErr = tc.body
			r := newResolver(srv, nil)

			_, _, err := r.startCampaign(context.Background(), nil, StartCampaignInput{
				Repo: "kuhlman-labs/fishhawk", EpicRef: "#25",
			})
			if err == nil {
				t.Fatal("startCampaign succeeded, want the provider_unimplemented tool error")
			}
			msg := err.Error()
			// DISCRIMINATOR 1: the dedicated arm returns its own message, so the
			// generic wrapper prefix must be ABSENT. With the arm deleted the
			// error is `create campaign: fishhawk: HTTP 501 (...)`.
			if strings.HasPrefix(msg, "create campaign:") {
				t.Fatalf("tool error = %q — that is the GENERIC wrapper, so the provider_unimplemented arm did not fire", msg)
			}
			// DISCRIMINATOR 2: the arm's own connective phrasing, which appears
			// in no backend message and in no details dump.
			if !strings.Contains(msg, "and this deployment has registered") {
				t.Errorf("tool error = %q, want the arm's own phrasing naming the registered set", msg)
			}
			for _, want := range tc.wantSubs {
				if !strings.Contains(msg, want) {
					t.Errorf("tool error = %q, want it to name %q", msg, want)
				}
			}
		})
	}
}

// TestPreviewCampaign_ThreadsProviderThroughRealClient proves the OPTIONAL
// work-item provider selector (#3645) reaches the POST body rather than being
// dropped at the tool boundary. A preview resolved against a different provider
// than the start it precedes is not a preview of that start.
func TestPreviewCampaign_ThreadsProviderThroughRealClient(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	r := newResolver(srv, nil)

	_, _, err := r.previewCampaign(context.Background(), nil, PreviewCampaignInput{
		Repo: "kuhlman-labs/fishhawk", EpicRef: "issue:99", Provider: "  gitlab  ",
	})
	if err != nil {
		t.Fatalf("previewCampaign: %v", err)
	}
	if got := fb.previewCampaignBody.Provider; got != "gitlab" {
		t.Errorf("POST body provider = %q, want the trimmed \"gitlab\"", got)
	}
}

// TestPreviewCampaign_UnregisteredProvider_NamesRegisteredSet pins the
// validation_failed arm: the refusal must name the offending id AND the
// deployment's accepted set, rather than falling out to the generic wrapper.
func TestPreviewCampaign_UnregisteredProvider_NamesRegisteredSet(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	fb.previewCampaignStatus = http.StatusBadRequest
	fb.previewCampaignErr = `{"error":{"code":"validation_failed","message":"provider must name a work-item provider this deployment has registered","details":{"field":"provider","got":"nope","registered":["github_projects","gitlab"]}}}`
	r := newResolver(srv, nil)

	_, _, err := r.previewCampaign(context.Background(), nil, PreviewCampaignInput{
		Repo: "kuhlman-labs/fishhawk", EpicRef: "issue:99", Provider: "nope",
	})
	if err == nil {
		t.Fatal("previewCampaign returned no error for a 400 validation_failed on provider")
	}
	for _, want := range []string{"nope", "github_projects", "gitlab", "omit provider"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want it to contain %q", err, want)
		}
	}
}

// TestStartCampaign_AdmissionScreen_SurvivesDecode is the MCP-boundary half of
// the #3649 seam: a server create response carrying an admission_screen block
// (literal wire JSON in the backend's shape, NOT a round-trip of the client's
// own struct) decodes through the REAL client into StartCampaignOutput with
// the typed findings intact; a response omitting it decodes to nil.
func TestStartCampaign_AdmissionScreen_SurvivesDecode(t *testing.T) {
	t.Parallel()
	serve := func(body string) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != "/v0/campaigns" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, body)
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	const base = `"id":"` + "00000000-0000-0000-0000-000000000001" + `","repo":"x/y","epic_ref":"#25","state":"pending","pause_policy":"pause_campaign","created_at":"2026-09-24T00:00:00Z","updated_at":"2026-09-24T00:00:00Z"`

	r := newResolver(serve(`{`+base+`,"admission_screen":{"advisory":true,"forbidden_paths_screened":true,"workflow_id":"feature_change","findings":[`+
		`{"issue":100,"kind":"not_runnable_declared"},`+
		`{"issue":101,"kind":"forbidden_path","path":".gitlab-ci.yml","location":"body","forbidden_pattern":".gitlab-ci.yml"}]}}`), nil)
	_, out, err := r.startCampaign(context.Background(), nil, StartCampaignInput{Repo: "x/y", EpicRef: "#25"})
	if err != nil {
		t.Fatalf("startCampaign: %v", err)
	}
	sc := out.Campaign.AdmissionScreen
	want := []campaignAdmissionFinding{
		{Issue: 100, Kind: "not_runnable_declared"},
		{Issue: 101, Kind: "forbidden_path", Path: ".gitlab-ci.yml", Location: "body", ForbiddenPattern: ".gitlab-ci.yml"},
	}
	if sc == nil || !sc.Advisory || !sc.ForbiddenPathsScreened || len(sc.Findings) != 2 ||
		sc.Findings[0] != want[0] || sc.Findings[1] != want[1] {
		t.Fatalf("decoded AdmissionScreen = %+v, want advisory+screened findings %+v", sc, want)
	}
	// #5267: workflow_id names the screened workflow; a json tag drifting from
	// the server's decodes to empty.
	if sc.WorkflowID != "feature_change" {
		t.Errorf("decoded AdmissionScreen.WorkflowID = %q, want feature_change", sc.WorkflowID)
	}

	r2 := newResolver(serve(`{`+base+`}`), nil)
	_, out2, err := r2.startCampaign(context.Background(), nil, StartCampaignInput{Repo: "x/y", EpicRef: "#25"})
	if err != nil {
		t.Fatalf("startCampaign (no screen): %v", err)
	}
	if out2.Campaign.AdmissionScreen != nil {
		t.Errorf("AdmissionScreen = %+v, want nil when the response omits the block", out2.Campaign.AdmissionScreen)
	}
}

// TestPreviewCampaignToolDescription_NamesAcceptedEpicRefForms pins the
// WIRE-VISIBLE fishhawk_preview_campaign epic_ref description to the same
// contract as fishhawk_start_campaign's (#3653): the three accepted same-repo
// forms, both refusal codes, and the cross-repo owner/name#25 form named only
// as REFUSED — never presented as an example. A jsonschema tag is not
// compiler-enforced, so this is what makes the description non-droppable.
func TestPreviewCampaignToolDescription_NamesAcceptedEpicRefForms(t *testing.T) {
	t.Parallel()
	desc := toolInputPropertyDescription(t, "fishhawk_preview_campaign", "epic_ref")
	for _, want := range []string{"(25)", "#25", "issue:25", "campaign_epic_ref_invalid", "campaign_epic_ref_group_unsupported"} {
		if !strings.Contains(desc, want) {
			t.Errorf("epic_ref description missing %q: %s", want, desc)
		}
	}
	found := false
	for _, sentence := range strings.Split(desc, ". ") {
		if !strings.Contains(sentence, "owner/name#25") {
			continue
		}
		found = true
		if !strings.Contains(sentence, "refused") {
			t.Errorf("owner/name#25 appears in a sentence that does not refuse it (presented as an example): %q", sentence)
		}
	}
	if !found {
		t.Errorf("epic_ref description does not name the refused cross-repo form owner/name#25: %s", desc)
	}
}

// --- scope_overlap on fishhawk_get_campaign_status (E83.60 / #4118) ---

// overlapCampaign seeds a running campaign over items and returns its id.
func overlapCampaign(fb *fakeBackend, items []CampaignItem) uuid.UUID {
	id := uuid.New()
	fb.campaignStatusByID[id] = CampaignStatus{
		Campaign:   Campaign{ID: id.String(), Repo: "x/y", EpicRef: "#25", State: "running", PausePolicy: "pause_campaign"},
		Items:      items,
		Rollup:     CampaignRollup{Eligible: []string{}, Blocked: []string{}, Running: []string{}, Done: []string{}, Failed: []string{}, Cancelled: []string{}, Paused: []string{}},
		NextAction: CampaignNextAction{Action: "wait", Detail: "items are running"},
	}
	return id
}

// TestGetCampaignStatus_ScopeOverlap_FiltersToOtherInFlightItems: each
// in-flight item (running or paused with a run) keeps ONLY the overlap entries
// naming another in-flight item's run (run_id arm) or a decomposition slice of
// one (decomposed_from arm); a non-campaign run and a terminal item's run are
// dropped, and terminal, pending and runless items are never read.
// Counterfactual I: dropping the decomposed_from arm empties #1's overlaps.
func TestGetCampaignStatus_ScopeOverlap_FiltersToOtherInFlightItems(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runA, runB, runC := uuid.New(), uuid.New(), uuid.New()
	sliceOfB := uuid.NewString()
	external := uuid.NewString()
	items := []CampaignItem{
		{ID: uuid.NewString(), IssueRef: "#1", State: "running", RunID: runA.String()},
		{ID: uuid.NewString(), IssueRef: "#2", State: "paused", RunID: runB.String()},
		{ID: uuid.NewString(), IssueRef: "#3", State: "succeeded", RunID: runC.String()},
		{ID: uuid.NewString(), IssueRef: "#4", State: "running"},
		{ID: uuid.NewString(), IssueRef: "#5", State: "pending"},
	}
	fb.scopeOverlapByRun[runA] = scopeOverlap{RunID: runA.String(), SelfScopeResolved: true, Overlaps: []scopeOverlapRun{
		{RunID: sliceOfB, IssueRef: "#2", DecomposedFrom: runB.String(), Paths: []string{"slice.go"}},
		{RunID: external, IssueRef: "#99", Paths: []string{"shared.go"}},
		{RunID: runC.String(), IssueRef: "#3", Paths: []string{"done.go"}},
		// Defensive: an entry naming the item's OWN run, or a slice of it, is
		// never "another" item (the server's lineage exclusion already drops
		// these; the filter must not re-admit them).
		{RunID: runA.String(), IssueRef: "#1", Paths: []string{"self.go"}},
		{RunID: uuid.NewString(), IssueRef: "#1", DecomposedFrom: runA.String(), Paths: []string{"own-slice.go"}},
	}}
	fb.scopeOverlapByRun[runB] = scopeOverlap{RunID: runB.String(), SelfScopeResolved: true, Overlaps: []scopeOverlapRun{
		{RunID: runA.String(), IssueRef: "#1", Paths: []string{"slice.go"}},
		{RunID: external, IssueRef: "#99", Paths: []string{"shared.go"}},
	}}
	fb.scopeOverlapByRun[runC] = scopeOverlap{RunID: runC.String(), SelfScopeResolved: true, Overlaps: []scopeOverlapRun{}}
	id := overlapCampaign(fb, items)

	_, out, err := newResolver(srv, nil).getCampaignStatus(context.Background(), nil, GetCampaignStatusInput{CampaignID: id.String()})
	if err != nil {
		t.Fatalf("getCampaignStatus: %v", err)
	}
	so := out.ScopeOverlap
	if so == nil {
		t.Fatal("scope_overlap = nil, want the block when items are in flight")
	}
	if so.Truncated || len(so.ReadFailures) != 0 {
		t.Errorf("truncated = %v read_failures = %v, want neither", so.Truncated, so.ReadFailures)
	}
	if len(so.Items) != 2 {
		t.Fatalf("items = %+v, want the two in-flight items only", so.Items)
	}
	byRef := map[string]campaignItemScopeOverlap{}
	for _, it := range so.Items {
		byRef[it.IssueRef] = it
	}
	one := byRef["#1"]
	if one.RunID != runA.String() || !one.SelfScopeResolved || len(one.Overlaps) != 1 ||
		one.Overlaps[0].RunID != sliceOfB || one.Overlaps[0].DecomposedFrom != runB.String() {
		t.Errorf("#1 = %+v, want only the slice of #2's run (decomposed_from arm)", one)
	}
	two := byRef["#2"]
	if two.RunID != runB.String() || len(two.Overlaps) != 1 || two.Overlaps[0].RunID != runA.String() {
		t.Errorf("#2 = %+v, want only #1's run (run_id arm)", two)
	}
	read := map[uuid.UUID]bool{}
	for _, c := range fb.scopeOverlapCalls {
		read[c] = true
	}
	if len(fb.scopeOverlapCalls) != 2 || !read[runA] || !read[runB] {
		t.Errorf("scope-overlap reads = %v, want exactly runA and runB (terminal/pending/runless items never read)", fb.scopeOverlapCalls)
	}
}

// TestGetCampaignStatus_ScopeOverlap_ReadFailureListed: a per-item read failure
// lists the item in read_failures and never fails the snapshot; the other
// item's entry still lands.
func TestGetCampaignStatus_ScopeOverlap_ReadFailureListed(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	runA, runB := uuid.New(), uuid.New()
	fb.scopeOverlapByRun[runA] = scopeOverlap{RunID: runA.String(), SelfScopeResolved: true, Overlaps: []scopeOverlapRun{}}
	// runB is unkeyed: its read answers 404, a read failure.
	id := overlapCampaign(fb, []CampaignItem{
		{ID: uuid.NewString(), IssueRef: "#1", State: "running", RunID: runA.String()},
		{ID: uuid.NewString(), IssueRef: "#2", State: "running", RunID: runB.String()},
	})
	_, out, err := newResolver(srv, nil).getCampaignStatus(context.Background(), nil, GetCampaignStatusInput{CampaignID: id.String()})
	if err != nil {
		t.Fatalf("getCampaignStatus: %v (a failed overlap read must not fail the status)", err)
	}
	so := out.ScopeOverlap
	if so == nil {
		t.Fatal("scope_overlap = nil, want a partial block")
	}
	if len(so.ReadFailures) != 1 || so.ReadFailures[0] != "#2" {
		t.Errorf("read_failures = %v, want [#2]", so.ReadFailures)
	}
	if len(so.Items) != 1 || so.Items[0].IssueRef != "#1" || so.Items[0].Overlaps == nil {
		t.Errorf("items = %+v, want #1 with a non-nil empty overlaps", so.Items)
	}

	// Every read failing (a token without read:audit): every item listed, no items.
	fb.scopeOverlapStatus = http.StatusForbidden
	_, out2, err := newResolver(srv, nil).getCampaignStatus(context.Background(), nil, GetCampaignStatusInput{CampaignID: id.String()})
	if err != nil {
		t.Fatalf("getCampaignStatus: %v", err)
	}
	if out2.ScopeOverlap == nil || len(out2.ScopeOverlap.ReadFailures) != 2 || len(out2.ScopeOverlap.Items) != 0 {
		t.Errorf("scope_overlap = %+v, want both items as read failures and no item entries", out2.ScopeOverlap)
	}
}

// TestGetCampaignStatus_ScopeOverlap_AbsentWhenNothingInFlight: no running or
// paused item with a run -> no block and no read.
func TestGetCampaignStatus_ScopeOverlap_AbsentWhenNothingInFlight(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	id := overlapCampaign(fb, []CampaignItem{
		{ID: uuid.NewString(), IssueRef: "#1", State: "succeeded", RunID: uuid.NewString()},
		{ID: uuid.NewString(), IssueRef: "#2", State: "pending"},
		{ID: uuid.NewString(), IssueRef: "#3", State: "running", RunID: "not-a-uuid"},
	})
	_, out, err := newResolver(srv, nil).getCampaignStatus(context.Background(), nil, GetCampaignStatusInput{CampaignID: id.String()})
	if err != nil {
		t.Fatalf("getCampaignStatus: %v", err)
	}
	if out.ScopeOverlap != nil {
		t.Errorf("scope_overlap = %+v, want nil when nothing is in flight", out.ScopeOverlap)
	}
	if len(fb.scopeOverlapCalls) != 0 {
		t.Errorf("scope-overlap reads = %d, want 0", len(fb.scopeOverlapCalls))
	}
}

// TestGetCampaignStatus_ScopeOverlap_TruncatedPastCap: more in-flight items than
// campaignScopeOverlapMaxItemReads -> exactly the cap is read and truncated is
// set; an item beyond the cap still counts as "another in-flight item" for the
// filter, since its run id needs no read.
func TestGetCampaignStatus_ScopeOverlap_TruncatedPastCap(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	n := campaignScopeOverlapMaxItemReads + 2
	items := make([]CampaignItem, 0, n)
	runs := make([]uuid.UUID, 0, n)
	for i := 0; i < n; i++ {
		rid := uuid.New()
		runs = append(runs, rid)
		items = append(items, CampaignItem{ID: uuid.NewString(), IssueRef: fmt.Sprintf("#%d", i+1), State: "running", RunID: rid.String()})
	}
	last := runs[n-1]
	for _, rid := range runs {
		fb.scopeOverlapByRun[rid] = scopeOverlap{RunID: rid.String(), SelfScopeResolved: true, Overlaps: []scopeOverlapRun{}}
	}
	fb.scopeOverlapByRun[runs[0]] = scopeOverlap{RunID: runs[0].String(), SelfScopeResolved: true,
		Overlaps: []scopeOverlapRun{{RunID: last.String(), Paths: []string{"x.go"}}}}
	id := overlapCampaign(fb, items)

	_, out, err := newResolver(srv, nil).getCampaignStatus(context.Background(), nil, GetCampaignStatusInput{CampaignID: id.String()})
	if err != nil {
		t.Fatalf("getCampaignStatus: %v", err)
	}
	so := out.ScopeOverlap
	if so == nil || !so.Truncated {
		t.Fatalf("scope_overlap = %+v, want truncated", so)
	}
	if len(so.Items) != campaignScopeOverlapMaxItemReads || len(fb.scopeOverlapCalls) != campaignScopeOverlapMaxItemReads {
		t.Errorf("items = %d reads = %d, want exactly the cap %d", len(so.Items), len(fb.scopeOverlapCalls), campaignScopeOverlapMaxItemReads)
	}
	if len(so.Items[0].Overlaps) != 1 || so.Items[0].Overlaps[0].RunID != last.String() {
		t.Errorf("#1 overlaps = %+v, want the beyond-cap item's run kept", so.Items[0].Overlaps)
	}
}

// --- fishhawk_append_campaign_items (E86.47 / #4358) ---

// appendBackend serves POST /v0/campaigns/{id}/items with a scripted answer and
// records the request it received.
func appendBackend(t *testing.T, status int, body string) (*httptest.Server, *map[string]any, *string) {
	t.Helper()
	var got map[string]any
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.Method + " " + r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, &got, &path
}

func TestAppendCampaignItemsTool_RoundTrip(t *testing.T) {
	t.Parallel()
	id := uuid.New()
	srv, got, path := appendBackend(t, http.StatusCreated, `{"campaign":{"id":"`+id.String()+`","state":"running"},"appended":[{"id":"`+uuid.NewString()+`","issue_ref":"issue:20","depends_on":["issue:999"],"state":"pending","external_depends_on":["issue:999"]}],"satisfied_dependencies":[{"from":20,"to":500,"state":"closed","state_reason":"completed"}]}`)
	r := newResolver(srv, nil)
	_, out, err := r.appendCampaignItems(context.Background(), nil, appendCampaignItemsInput{CampaignID: id.String(), Items: []string{"20"}, AllowExternalBlockers: true})
	if err != nil {
		t.Fatalf("appendCampaignItems: %v", err)
	}
	if *path != "POST /v0/campaigns/"+id.String()+"/items" {
		t.Errorf("path = %q", *path)
	}
	if (*got)["allow_external_blockers"] != true {
		t.Errorf("body = %v, want allow_external_blockers true", *got)
	}
	if len(out.Appended) != 1 || out.Appended[0].IssueRef != "issue:20" || len(out.Appended[0].ExternalDependsOn) != 1 {
		t.Errorf("appended = %+v", out.Appended)
	}
	if len(out.SatisfiedDependencies) != 1 || out.SatisfiedDependencies[0].To != 500 {
		t.Errorf("satisfied = %+v", out.SatisfiedDependencies)
	}
}

func TestAppendCampaignItemsTool_LocalValidation(t *testing.T) {
	t.Parallel()
	srv, _, path := appendBackend(t, http.StatusCreated, `{}`)
	r := newResolver(srv, nil)
	if _, _, err := r.appendCampaignItems(context.Background(), nil, appendCampaignItemsInput{CampaignID: "nope", Items: []string{"1"}}); err == nil || !strings.Contains(err.Error(), "not a valid UUID") {
		t.Errorf("bad uuid err = %v", err)
	}
	if _, _, err := r.appendCampaignItems(context.Background(), nil, appendCampaignItemsInput{CampaignID: uuid.NewString()}); err == nil || !strings.Contains(err.Error(), "items is required") {
		t.Errorf("empty items err = %v", err)
	}
	if *path != "" {
		t.Errorf("a local refusal dialed the backend: %q", *path)
	}
}

// TestAppendCampaignItemsTool_RemedyPerRefusal: every refusal code maps to an
// operator move naming the specifics from details.
func TestAppendCampaignItemsTool_RemedyPerRefusal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status    int
		code      string
		details   string
		wantParts []string
	}{
		{422, "campaign_external_dependency", `{"edges":[{"from":"issue:20","to":"issue:999"}]}`, []string{"allow_external_blockers"}},
		{422, "campaign_dependency_cycle", `{"cycle":["issue:20","issue:21","issue:20"]}`, []string{"issue:20 -> issue:21 -> issue:20"}},
		{409, "campaign_item_duplicate", `{"duplicates":["issue:10"]}`, []string{"issue:10", "drop it"}},
		{409, "campaign_not_appendable", `{}`, []string{"terminal"}},
		{422, "campaign_item_ref_invalid", `{}`, []string{"issue:N"}},
		{404, "campaign_not_found", `{}`, []string{"fishhawk_start_campaign"}},
		{503, "campaign_audit_unavailable", `{}`, []string{"nothing was written"}},
	} {
		srv, _, _ := appendBackend(t, tc.status, `{"error":{"code":"`+tc.code+`","message":"m","details":`+tc.details+`}}`)
		r := newResolver(srv, nil)
		_, _, err := r.appendCampaignItems(context.Background(), nil, appendCampaignItemsInput{CampaignID: uuid.NewString(), Items: []string{"20"}})
		if err == nil {
			t.Fatalf("%s: err = nil", tc.code)
		}
		for _, want := range append([]string{tc.code}, tc.wantParts...) {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: err %q missing %q", tc.code, err.Error(), want)
			}
		}
	}
	// An unmapped code and a malformed detail still surface.
	srv, _, _ := appendBackend(t, 500, `{"error":{"code":"internal_error","message":"boom"}}`)
	if _, _, err := newResolver(srv, nil).appendCampaignItems(context.Background(), nil, appendCampaignItemsInput{CampaignID: uuid.NewString(), Items: []string{"20"}}); err == nil || !strings.Contains(err.Error(), "append campaign items") {
		t.Errorf("unmapped err = %v", err)
	}
	if got := detailStrings(map[string]any{"cycle": "x"}, "cycle", ","); got != "?" {
		t.Errorf("detailStrings malformed = %q, want ?", got)
	}
}

// TestGetCampaignStatusTool_PassesDependencyRefresh: the status tool passes the
// backend's dependency_refresh block through.
func TestGetCampaignStatusTool_PassesDependencyRefresh(t *testing.T) {
	t.Parallel()
	id := uuid.New()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"campaign":{"id":"`+id.String()+`","state":"running"},"items":[],"rollup":{},"next_action":{"action":"wait"},"dependency_refresh":{"performed":true,"committed":false,"warnings":["w"]}}`)
	}))
	t.Cleanup(srv.Close)
	_, out, err := newResolver(srv, nil).getCampaignStatus(context.Background(), nil, GetCampaignStatusInput{CampaignID: id.String()})
	if err != nil {
		t.Fatalf("getCampaignStatus: %v", err)
	}
	if out.DependencyRefresh == nil || !out.DependencyRefresh.Performed || len(out.DependencyRefresh.Warnings) != 1 {
		t.Errorf("dependency_refresh = %+v", out.DependencyRefresh)
	}
}

// --- fishhawk_campaign_hotfix (E83.100 / #4234) ---

const hotfixOKBody = `{"campaign":{"id":"%s","state":"running"},"item":{"id":"%s","issue_ref":"issue:77","depends_on":[],"state":"pending","position":-1,"expedited":true,"expedite_kind":"hotfix","workflow":"feature_change","expedite_reason":"prod outage","created_at":"2026-10-21T00:00:00Z","updated_at":"2026-10-21T00:00:00Z"},"dispatch_hold":{"hotfix_item_id":"%s","hotfix_issue_ref":"issue:77","held_at":"2026-10-21T00:00:00Z","expires_at":"2026-10-21T02:00:00Z"}}`

// TestCampaignHotfixTool_RoundTrip: every input maps onto the request body,
// and the 201 decodes into the expedited item, its negative head position, the
// hold and a next_step naming the recorded workflow and the hold's expiry.
func TestCampaignHotfixTool_RoundTrip(t *testing.T) {
	t.Parallel()
	id, itemID := uuid.New(), uuid.NewString()
	srv, got, path := appendBackend(t, http.StatusCreated, fmt.Sprintf(hotfixOKBody, id, itemID, itemID))
	r := newResolver(srv, nil)
	_, out, err := r.campaignHotfix(context.Background(), nil, campaignHotfixInput{
		CampaignID: id.String(), Issue: "#77", Workflow: "feature_change", Reason: "prod outage", HoldDispatch: true,
	})
	if err != nil {
		t.Fatalf("campaignHotfix: %v", err)
	}
	if *path != "POST /v0/campaigns/"+id.String()+"/hotfix" {
		t.Errorf("path = %q", *path)
	}
	want := map[string]any{"issue": "#77", "workflow": "feature_change", "reason": "prod outage", "hold_dispatch": true}
	if len(*got) != len(want) {
		t.Errorf("body = %v, want exactly %v", *got, want)
	}
	for k, v := range want {
		if (*got)[k] != v {
			t.Errorf("body[%s] = %v, want %v", k, (*got)[k], v)
		}
	}
	it := out.Item
	if !it.Expedited || it.ExpediteKind != "hotfix" || it.Workflow != "feature_change" || it.ExpediteReason != "prod outage" || it.Position != -1 {
		t.Errorf("item = %+v, want the expedited fields and position -1", it)
	}
	if out.DispatchHold == nil || out.DispatchHold.HotfixItemID != itemID || out.DispatchHold.HotfixIssueRef != "issue:77" ||
		!out.DispatchHold.ExpiresAt.Equal(time.Date(2026, 10, 21, 2, 0, 0, 0, time.UTC)) {
		t.Errorf("dispatch_hold = %+v", out.DispatchHold)
	}
	for _, part := range []string{"fishhawk_start_campaign_item_run", "issue:77", "workflow_id feature_change", "auto_dispatch: true", "HELD", "2026-10-21T02:00:00Z"} {
		if !strings.Contains(out.NextStep, part) {
			t.Errorf("next_step %q missing %q", out.NextStep, part)
		}
	}
}

// TestCampaignHotfixTool_OptionalsOmittedSoBackendDefaults: with only the
// issue set, the body carries ONLY issue, so the backend applies its own
// hotfix_change default and no hold; the unheld next_step names no hold.
func TestCampaignHotfixTool_OptionalsOmittedSoBackendDefaults(t *testing.T) {
	t.Parallel()
	id, itemID := uuid.New(), uuid.NewString()
	srv, got, _ := appendBackend(t, http.StatusCreated, `{"campaign":{"id":"`+id.String()+`"},"item":{"id":"`+itemID+`","issue_ref":"issue:77","depends_on":[],"state":"pending","position":-1,"expedited":true,"expedite_kind":"hotfix","workflow":"hotfix_change"}}`)
	_, out, err := newResolver(srv, nil).campaignHotfix(context.Background(), nil, campaignHotfixInput{CampaignID: id.String(), Issue: "77"})
	if err != nil {
		t.Fatalf("campaignHotfix: %v", err)
	}
	if len(*got) != 1 || (*got)["issue"] != "77" {
		t.Errorf("body = %v, want only issue (optionals omitted)", *got)
	}
	if out.DispatchHold != nil || strings.Contains(out.NextStep, "HELD") {
		t.Errorf("unheld hotfix reported a hold: %+v / %q", out.DispatchHold, out.NextStep)
	}
	if !strings.Contains(out.NextStep, "workflow_id hotfix_change") {
		t.Errorf("next_step %q does not name the recorded workflow", out.NextStep)
	}
	// #5562: the unheld next_step names the host-dispatcher mark too.
	for _, part := range []string{"fishhawk_start_campaign_item_run", "auto_dispatch: true", "fishhawk_dispatch_stage"} {
		if !strings.Contains(out.NextStep, part) {
			t.Errorf("next_step %q missing %q", out.NextStep, part)
		}
	}
}

// TestCampaignHotfix_ToolTextNamesAutoDispatch pins the #5562 guidance on the
// wire: the fishhawk_campaign_hotfix description tells the operator to start
// the expedited item marked, and the fishhawk_start_campaign_item_run
// description and auto_dispatch property say why. Whitespace is normalised so
// a re-wrap does not redden it.
func TestCampaignHotfix_ToolTextNamesAutoDispatch(t *testing.T) {
	t.Parallel()
	norm := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	descs := listToolDescriptions(t)
	const hotfixSentence = "Start the expedited item with auto_dispatch: true so the host dispatcher drives it."
	if got := norm(descs["fishhawk_campaign_hotfix"]); !strings.Contains(got, hotfixSentence) {
		t.Errorf("fishhawk_campaign_hotfix description %q missing %q", got, hotfixSentence)
	}
	const itemSentence = "For an expedited (hotfix) item, pass true; an unmarked item run waits on a hand dispatch for every stage, including a fix-up the campaign driver routes."
	if got := norm(descs["fishhawk_start_campaign_item_run"]); !strings.Contains(got, itemSentence) {
		t.Errorf("fishhawk_start_campaign_item_run description %q missing %q", got, itemSentence)
	}
	if got := norm(toolInputPropertyDescription(t, "fishhawk_start_campaign_item_run", "auto_dispatch")); !strings.Contains(got, itemSentence) {
		t.Errorf("auto_dispatch property %q missing %q", got, itemSentence)
	}
}

func TestCampaignHotfixTool_LocalValidation(t *testing.T) {
	t.Parallel()
	srv, _, path := appendBackend(t, http.StatusCreated, `{}`)
	r := newResolver(srv, nil)
	if _, _, err := r.campaignHotfix(context.Background(), nil, campaignHotfixInput{CampaignID: "nope", Issue: "1"}); err == nil || !strings.Contains(err.Error(), "not a valid UUID") {
		t.Errorf("bad uuid err = %v", err)
	}
	if _, _, err := r.campaignHotfix(context.Background(), nil, campaignHotfixInput{CampaignID: uuid.NewString(), Issue: "  "}); err == nil || !strings.Contains(err.Error(), "issue is required") {
		t.Errorf("blank issue err = %v", err)
	}
	if *path != "" {
		t.Errorf("a local refusal dialed the backend: %q", *path)
	}
}

// TestCampaignHotfixTool_RemedyPerRefusal: every refusal code maps to an
// operator move naming the specifics from details, and the free-text reason is
// never echoed into a remedy.
func TestCampaignHotfixTool_RemedyPerRefusal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status    int
		code      string
		details   string
		wantParts []string
	}{
		{422, "workflow_not_registered", `{"requested":"hotfix_change","registered":["docs_change","feature_change"]}`, []string{"docs_change, feature_change", "needs a reason", "hotfix_change in .fishhawk/workflows.yaml"}},
		{422, "workflow_spec_invalid", `{}`, []string{"does not parse", "fishhawk_validate"}},
		{502, "workflow_spec_unavailable", `{}`, []string{"nothing was written"}},
		{409, "campaign_hold_active", `{}`, []string{"one per campaign", "without hold_dispatch"}},
		{409, "campaign_item_duplicate", `{"duplicates":["issue:77"]}`, []string{"issue:77", "cannot be re-added"}},
		{409, "campaign_not_appendable", `{}`, []string{"terminal", "fishhawk_start_run"}},
		{422, "campaign_item_ref_invalid", `{}`, []string{"issue:N"}},
		{404, "campaign_not_found", `{}`, []string{"fishhawk_start_campaign"}},
		{503, "campaign_audit_unavailable", `{}`, []string{"nothing was written"}},
		{500, "dependency_check_failed", `{}`, []string{"dispatch hold"}},
		{403, "run_token_forbidden", `{}`, []string{"operator token", "write:campaigns"}},
		{403, "operator_agent_forbidden", `{}`, []string{"human operator"}},
		{400, "validation_failed", `{"field":"reason","workflow":"feature_change"}`, []string{"non-empty reason", "hotfix_change"}},
	} {
		srv, _, _ := appendBackend(t, tc.status, `{"error":{"code":"`+tc.code+`","message":"m","details":`+tc.details+`}}`)
		_, _, err := newResolver(srv, nil).campaignHotfix(context.Background(), nil, campaignHotfixInput{CampaignID: uuid.NewString(), Issue: "77", Reason: "SECRET-REASON-TEXT"})
		if err == nil {
			t.Fatalf("%s: err = nil", tc.code)
		}
		for _, want := range append([]string{tc.code}, tc.wantParts...) {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: err %q missing %q", tc.code, err.Error(), want)
			}
		}
		if strings.Contains(err.Error(), "SECRET-REASON-TEXT") {
			t.Errorf("%s: the free-text reason leaked into the error: %q", tc.code, err.Error())
		}
	}
	// A validation_failed on another field, and an unmapped code, pass through
	// with no remedy.
	for _, body := range []string{
		`{"error":{"code":"validation_failed","message":"issue is required","details":{"field":"issue"}}}`,
		`{"error":{"code":"internal_error","message":"boom"}}`,
	} {
		srv, _, _ := appendBackend(t, 400, body)
		_, _, err := newResolver(srv, nil).campaignHotfix(context.Background(), nil, campaignHotfixInput{CampaignID: uuid.NewString(), Issue: "77"})
		if err == nil || !strings.HasPrefix(err.Error(), "campaign hotfix:") || strings.Contains(err.Error(), "non-empty reason") {
			t.Errorf("unmapped err = %v, want the generic wrap with no reason remedy", err)
		}
	}
}

// TestGetCampaignStatusTool_PassesDispatchHoldAndExpeditedTags: the status
// tool passes the dispatch_hold block and the expedited item tags through, and
// an ordinary item re-emits with no expedite key at all.
func TestGetCampaignStatusTool_PassesDispatchHoldAndExpeditedTags(t *testing.T) {
	t.Parallel()
	id, hot := uuid.New(), uuid.NewString()
	body := `{"campaign":{"id":"` + id.String() + `","state":"running"},"items":[` +
		`{"id":"` + hot + `","issue_ref":"issue:77","depends_on":[],"state":"pending","expedited":true,"expedite_kind":"hotfix","workflow":"hotfix_change","expedite_reason":"prod outage"},` +
		`{"id":"` + uuid.NewString() + `","issue_ref":"issue:10","depends_on":[],"state":"pending"}],` +
		`"rollup":{"eligible":["issue:77","issue:10"]},"next_action":{"action":"start_run","issue_ref":"issue:77"},` +
		`"dispatch_hold":{"hotfix_item_id":"` + hot + `","hotfix_issue_ref":"issue:77","held_at":"2026-10-21T00:00:00Z","expires_at":"2026-10-21T02:00:00Z"}}`
	srv, _, _ := appendBackend(t, http.StatusOK, body)
	_, out, err := newResolver(srv, nil).getCampaignStatus(context.Background(), nil, GetCampaignStatusInput{CampaignID: id.String()})
	if err != nil {
		t.Fatalf("getCampaignStatus: %v", err)
	}
	if out.DispatchHold == nil || out.DispatchHold.HotfixItemID != hot || out.DispatchHold.HotfixIssueRef != "issue:77" {
		t.Fatalf("dispatch_hold = %+v, want the hold passed through", out.DispatchHold)
	}
	if it := out.Items[0]; !it.Expedited || it.ExpediteKind != "hotfix" || it.Workflow != "hotfix_change" || it.ExpediteReason != "prod outage" {
		t.Errorf("expedited item = %+v", it)
	}
	raw, err := json.Marshal(out.Items[1])
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"expedited"`, `"expedite_kind"`, `"workflow"`, `"expedite_reason"`} {
		if bytes.Contains(raw, []byte(key)) {
			t.Errorf("ordinary item re-emits %s: %s", key, raw)
		}
	}
	// Absent upstream block → absent output key.
	srv2, _, _ := appendBackend(t, http.StatusOK, `{"campaign":{"id":"`+id.String()+`"},"items":[],"rollup":{},"next_action":{"action":"wait"}}`)
	_, out2, err := newResolver(srv2, nil).getCampaignStatus(context.Background(), nil, GetCampaignStatusInput{CampaignID: id.String()})
	if err != nil {
		t.Fatalf("getCampaignStatus (unheld): %v", err)
	}
	if out2.DispatchHold != nil {
		t.Errorf("unheld campaign reported dispatch_hold %+v", out2.DispatchHold)
	}
}

// hotfixRealServerRepo is a campaign repository holding ONE running,
// untenanted campaign with no items and no hold, so the real hotfix handler
// gets past every campaign check to the workflow-registration gate.
type hotfixRealServerRepo struct {
	campaign.BaseFake
	c *campaign.Campaign
}

func (f hotfixRealServerRepo) GetCampaign(_ context.Context, id uuid.UUID) (*campaign.Campaign, error) {
	if id != f.c.ID {
		return nil, campaign.ErrNotFound
	}
	return f.c, nil
}

func (f hotfixRealServerRepo) GetCampaignAccountID(context.Context, uuid.UUID) (string, error) {
	return "", nil
}

// TestCampaignHotfixTool_ThroughRealServer drives the REAL MCP client against
// the REAL server.Handler() (bearer auth, requireWriteScope, the strict
// DisallowUnknownFields decoder). With every optional input set, the body the
// client serializes is accepted and the handler runs through every campaign
// check to the fail-closed workflow-registration gate, which answers 503
// workflow_spec_unavailable because no GitHub client is wired — so a renamed or
// extra request key (a 400) cannot pass. The two token-class refusals cross
// the same boundary with their remedies.
func TestCampaignHotfixTool_ThroughRealServer(t *testing.T) {
	t.Parallel()
	c := &campaign.Campaign{ID: uuid.New(), Repo: "kuhlman-labs/fishhawk", State: campaign.StateRunning, PausePolicy: campaign.PausePolicyPauseCampaign}
	call := func(subject string) error {
		const bearer = "fhk_hotfix_e2e"
		tokRepo := &stubMCPAPITokens{tok: &apitoken.Token{ID: uuid.New(), Subject: subject, Scopes: []string{"write:campaigns"}, PlainText: bearer}}
		s := server.New(server.Config{CampaignRepo: hotfixRealServerRepo{c: c}, APITokenRepo: tokRepo})
		httpSrv := httptest.NewServer(s.Handler())
		t.Cleanup(httpSrv.Close)
		r := &runResolver{api: newAPIClient(config{backendURL: httpSrv.URL, apiToken: bearer})}
		_, _, err := r.campaignHotfix(context.Background(), nil, campaignHotfixInput{
			CampaignID: c.ID.String(), Issue: "#77", Workflow: "feature_change", Reason: "prod outage", HoldDispatch: true,
		})
		return err
	}
	err := call("github:op")
	if err == nil || !strings.Contains(err.Error(), "workflow_spec_unavailable") || !strings.Contains(err.Error(), "nothing was written") {
		t.Errorf("operator call err = %v, want 503 workflow_spec_unavailable with its remedy (the body crossed the strict decoder)", err)
	}
	if err := call("mcp:run:" + uuid.NewString()); err == nil || !strings.Contains(err.Error(), "run_token_forbidden") || !strings.Contains(err.Error(), "operator token") {
		t.Errorf("run-bound call err = %v, want run_token_forbidden with its remedy", err)
	}
	if err := call("operator-agent/v1"); err == nil || !strings.Contains(err.Error(), "operator_agent_forbidden") || !strings.Contains(err.Error(), "human operator") {
		t.Errorf("operator-agent call err = %v, want operator_agent_forbidden with its remedy", err)
	}
}

// TestGetCampaignStatus_PassesThroughPendingAmendments (E86.85 / #4486): a
// present pending_amendments block passes through intact, a present EMPTY block
// stays present, and an absent block stays ABSENT on the tool output's wire
// bytes — absent (not computed) is not the same claim as items [].
func TestGetCampaignStatus_PassesThroughPendingAmendments(t *testing.T) {
	t.Parallel()
	base := func(id uuid.UUID) CampaignStatus {
		return CampaignStatus{
			Campaign:   Campaign{ID: id.String(), Repo: "acme/widgets", EpicRef: "#25", State: "running", PausePolicy: "pause_campaign"},
			Items:      []CampaignItem{},
			Rollup:     CampaignRollup{Eligible: []string{}, Blocked: []string{}, Running: []string{}, Done: []string{}, Failed: []string{}, Cancelled: []string{}, Paused: []string{}},
			NextAction: CampaignNextAction{Action: "wait"},
		}
	}
	entry := campaignAmendmentEntry(uuid.New(), uuid.New(), "acme/widgets#2", true)
	for _, tc := range []struct {
		name    string
		block   *campaignPendingAmendments
		wantRaw string // substring of the output JSON; "" asserts the key absent
	}{
		{"present", &campaignPendingAmendments{Items: []campaignPendingAmendment{entry}, Truncated: true}, `"pending_amendments":{"items":[{"issue_ref":"acme/widgets#2"`},
		{"present_empty", &campaignPendingAmendments{Items: []campaignPendingAmendment{}}, `"pending_amendments":{"items":[],"truncated":false}`},
		{"absent", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fb, srv := newFakeBackend(t)
			id := uuid.New()
			st := base(id)
			st.PendingAmendments = tc.block
			fb.campaignStatusByID[id] = st
			r := newResolver(srv, nil)

			_, out, err := r.getCampaignStatus(context.Background(), nil, GetCampaignStatusInput{CampaignID: id.String()})
			if err != nil {
				t.Fatalf("getCampaignStatus: %v", err)
			}
			raw, err := json.Marshal(out)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if tc.wantRaw == "" {
				if strings.Contains(string(raw), `"pending_amendments"`) || out.PendingAmendments != nil {
					t.Fatalf("absent block surfaced: %s", raw)
				}
				return
			}
			if !strings.Contains(string(raw), tc.wantRaw) {
				t.Fatalf("output JSON = %s, want it to carry %s", raw, tc.wantRaw)
			}
			if tc.block.Truncated && !out.PendingAmendments.Truncated {
				t.Error("truncated flag dropped in pass-through")
			}
			if len(tc.block.Items) == 1 {
				got := out.PendingAmendments.Items[0]
				if got.Amendment.ID != entry.Amendment.ID || got.Amendment.RunID != entry.Amendment.RunID || !got.DecisionLive || got.StageState != "running" {
					t.Errorf("passed-through entry = %+v, want %+v", got, entry)
				}
			}
		})
	}
}

// TestGetCampaignStatus_PassesThroughAutoStartRefusal (E88.1 / #4525): a
// present auto_start_refusal block passes through fishhawk_get_campaign_status
// verbatim, and an absent block stays ABSENT on the tool output's wire bytes.
func TestGetCampaignStatus_PassesThroughAutoStartRefusal(t *testing.T) {
	t.Parallel()
	block := &campaignAutoStartRefusal{
		Reason:           "working_dir_unbound",
		RunnerKind:       "local",
		RunnerKindSource: "auto_start_flag",
		Detail:           "the campaign binds no working_dir",
		Remedy:           "start each item with fishhawk_start_campaign_item_run passing an absolute working_dir",
	}
	for _, tc := range []struct {
		name  string
		block *campaignAutoStartRefusal
	}{
		{"present", block},
		{"absent", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fb, srv := newFakeBackend(t)
			id := uuid.New()
			fb.campaignStatusByID[id] = CampaignStatus{
				Campaign:         Campaign{ID: id.String(), Repo: "acme/widgets", EpicRef: "#25", State: "running", PausePolicy: "pause_campaign"},
				Items:            []CampaignItem{},
				Rollup:           CampaignRollup{Eligible: []string{}, Blocked: []string{}, Running: []string{}, Done: []string{}, Failed: []string{}, Cancelled: []string{}, Paused: []string{}},
				NextAction:       CampaignNextAction{Action: "wait"},
				AutoStartRefusal: tc.block,
			}
			r := newResolver(srv, nil)

			_, out, err := r.getCampaignStatus(context.Background(), nil, GetCampaignStatusInput{CampaignID: id.String()})
			if err != nil {
				t.Fatalf("getCampaignStatus: %v", err)
			}
			raw, err := json.Marshal(out)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if tc.block == nil {
				if strings.Contains(string(raw), `"auto_start_refusal"`) || out.AutoStartRefusal != nil {
					t.Fatalf("absent block surfaced: %s", raw)
				}
				return
			}
			if out.AutoStartRefusal == nil || *out.AutoStartRefusal != *tc.block {
				t.Fatalf("auto_start_refusal = %+v, want %+v", out.AutoStartRefusal, tc.block)
			}
		})
	}
}

// autoStartStatusRepo is a read-only campaign repository holding one campaign
// and its items for the real-server status read.
type autoStartStatusRepo struct {
	campaign.BaseFake
	c     *campaign.Campaign
	items []*campaign.Item
}

func (f *autoStartStatusRepo) GetCampaign(_ context.Context, id uuid.UUID) (*campaign.Campaign, error) {
	if f.c == nil || id != f.c.ID {
		return nil, campaign.ErrNotFound
	}
	cp := *f.c
	return &cp, nil
}

func (f *autoStartStatusRepo) ListCampaignItemsForCampaign(_ context.Context, id uuid.UUID) ([]*campaign.Item, error) {
	if f.c == nil || id != f.c.ID {
		return nil, nil
	}
	return f.items, nil
}

// TestGetCampaignStatus_AutoStartRefusal_ThroughRealServer (C6, #4525) drives
// the REAL server handler (server.New behind httptest) through the real MCP
// HTTP client to the fishhawk_get_campaign_status result: a running campaign
// that recorded runner_kind local and binds no working_dir, on a deployment
// whose campaign driver runs, carries auto_start_refusal {reason
// working_dir_unbound, remedy}; with the driver off the block is absent.
func TestGetCampaignStatus_AutoStartRefusal_ThroughRealServer(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		driverKind string
		wantBlock  bool
	}{
		{"driver on", runpkg.RunnerKindGitHubActions, true},
		{"driver off", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().UTC()
			c := &campaign.Campaign{
				ID: uuid.New(), Repo: "kuhlman-labs/fishhawk", EpicRef: "issue:1",
				State: campaign.StateRunning, PausePolicy: campaign.PausePolicyPauseCampaign,
				RunnerKind: runpkg.RunnerKindLocal, CreatedAt: now, UpdatedAt: now,
			}
			repo := &autoStartStatusRepo{c: c, items: []*campaign.Item{
				{ID: uuid.New(), CampaignID: c.ID, IssueRef: "issue:2", State: campaign.ItemStatePending, CreatedAt: now, UpdatedAt: now},
			}}
			const bearer = "fhk_auto_start_status_e2e"
			tokRepo := &stubMCPAPITokens{tok: &apitoken.Token{
				ID: uuid.New(), Subject: "github:op", Scopes: []string{"read:campaigns", "read:runs"}, PlainText: bearer,
			}}
			s := server.New(server.Config{CampaignRepo: repo, APITokenRepo: tokRepo, CampaignAutoStartRunnerKind: tc.driverKind})
			httpSrv := httptest.NewServer(s.Handler())
			t.Cleanup(httpSrv.Close)
			r := &runResolver{api: newAPIClient(config{backendURL: httpSrv.URL, apiToken: bearer})}

			_, out, err := r.getCampaignStatus(context.Background(), nil, GetCampaignStatusInput{CampaignID: c.ID.String()})
			if err != nil {
				t.Fatalf("getCampaignStatus through the real server: %v", err)
			}
			if !tc.wantBlock {
				if out.AutoStartRefusal != nil {
					t.Fatalf("driver off: auto_start_refusal = %+v, want absent", out.AutoStartRefusal)
				}
				return
			}
			got := out.AutoStartRefusal
			if got == nil {
				t.Fatal("auto_start_refusal absent, want reason working_dir_unbound")
			}
			if got.Reason != "working_dir_unbound" || got.RunnerKind != runpkg.RunnerKindLocal || got.RunnerKindSource != "campaign" {
				t.Fatalf("auto_start_refusal = %+v, want reason working_dir_unbound, runner_kind local, source campaign", got)
			}
			if got.Detail == "" || !strings.Contains(got.Remedy, "fishhawk_start_campaign_item_run") {
				t.Fatalf("auto_start_refusal detail/remedy = %q / %q", got.Detail, got.Remedy)
			}
		})
	}
}

// awaitingStatusRunRepo serves one running run and its stages to the status
// read's per-item awaiting block (E88.4 / #4528).
type awaitingStatusRunRepo struct {
	runpkg.BaseFake
	r      *runpkg.Run
	stages []*runpkg.Stage
}

func (f *awaitingStatusRunRepo) GetRun(_ context.Context, id uuid.UUID) (*runpkg.Run, error) {
	if f.r == nil || id != f.r.ID {
		return nil, runpkg.ErrNotFound
	}
	cp := *f.r
	return &cp, nil
}

func (f *awaitingStatusRunRepo) ListStagesForRun(_ context.Context, id uuid.UUID) ([]*runpkg.Stage, error) {
	if f.r == nil || id != f.r.ID {
		return nil, nil
	}
	return f.stages, nil
}

// awaitingStatusAudit serves one current decision marker on the run chain.
type awaitingStatusAudit struct {
	audit.BaseFake
	runID uuid.UUID
	entry *audit.Entry
}

func (a *awaitingStatusAudit) ListForRunByCategory(_ context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	if runID == a.runID && category == a.entry.Category {
		return []*audit.Entry{a.entry}, nil
	}
	return nil, nil
}

// TestGetCampaignStatus_Awaiting_ThroughRealServer drives the REAL status
// handler through the real MCP HTTP client: a running item parked at a plan
// gate carries the awaiting block verbatim — the decision for a caller with
// read:audit (decision_unavailable too, because no scope-amendment repository
// is wired, so pending amendments were not computed), decision_withheld for a
// caller without it — and an unstarted item carries no awaiting key.
func TestGetCampaignStatus_Awaiting_ThroughRealServer(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	c := &campaign.Campaign{
		ID: uuid.New(), Repo: "acme/widgets", EpicRef: "issue:1",
		State: campaign.StateRunning, PausePolicy: campaign.PausePolicyPauseCampaign,
		CreatedAt: now, UpdatedAt: now,
	}
	runRow := &runpkg.Run{ID: uuid.New(), Repo: "acme/widgets", State: runpkg.StateRunning,
		AutoDispatch: true, RunnerKind: runpkg.RunnerKindLocal, CreatedAt: now, UpdatedAt: now}
	plan := &runpkg.Stage{ID: uuid.New(), RunID: runRow.ID, Sequence: 1, Type: runpkg.StageTypePlan,
		State: runpkg.StageStateAwaitingApproval, CreatedAt: now, UpdatedAt: now}
	runID := runRow.ID
	repo := &autoStartStatusRepo{c: c, items: []*campaign.Item{
		{ID: uuid.New(), CampaignID: c.ID, IssueRef: "issue:2", State: campaign.ItemStateRunning, RunID: &runID, CreatedAt: now, UpdatedAt: now},
		{ID: uuid.New(), CampaignID: c.ID, IssueRef: "issue:3", State: campaign.ItemStatePending, Position: 1, CreatedAt: now, UpdatedAt: now},
	}}
	body, _ := json.Marshal(map[string]any{
		"campaign_id": c.ID.String(), "issue_ref": "issue:2", "run_id": runID.String(),
		"gate": plan.ID.String(), "decision_state": "human_quorum_required", "action": "approve",
	})
	au := &awaitingStatusAudit{runID: runID, entry: &audit.Entry{
		Sequence: 7, Category: campaigndriver.CategoryCampaignGateDecisionRequired, Timestamp: now, Payload: body,
	}}
	for _, tc := range []struct {
		name         string
		scopes       []string
		wantDecision bool
	}{
		{"read:audit caller sees the decision", []string{"read:campaigns", "read:runs", "read:audit"}, true},
		{"caller without read:audit is withheld", []string{"read:campaigns", "read:runs"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const bearer = "fhk_awaiting_status_e2e"
			tokRepo := &stubMCPAPITokens{tok: &apitoken.Token{ID: uuid.New(), Subject: "github:op", Scopes: tc.scopes, PlainText: bearer}}
			s := server.New(server.Config{CampaignRepo: repo, RunRepo: &awaitingStatusRunRepo{r: runRow, stages: []*runpkg.Stage{plan}},
				AuditRepo: au, APITokenRepo: tokRepo})
			httpSrv := httptest.NewServer(s.Handler())
			t.Cleanup(httpSrv.Close)
			r := &runResolver{api: newAPIClient(config{backendURL: httpSrv.URL, apiToken: bearer})}

			_, out, err := r.getCampaignStatus(context.Background(), nil, GetCampaignStatusInput{CampaignID: c.ID.String()})
			if err != nil {
				t.Fatalf("getCampaignStatus through the real server: %v", err)
			}
			if len(out.Items) != 2 {
				t.Fatalf("items = %+v, want 2", out.Items)
			}
			var parked, unstarted *CampaignItem
			for i := range out.Items {
				switch out.Items[i].IssueRef {
				case "issue:2":
					parked = &out.Items[i]
				case "issue:3":
					unstarted = &out.Items[i]
				}
			}
			if unstarted == nil || unstarted.Awaiting != nil {
				t.Fatalf("unstarted item = %+v, want no awaiting block", unstarted)
			}
			blk := parked.Awaiting
			if blk == nil || blk.Kind != "human" || blk.Reason != "gate_approval" || blk.RunID != runID.String() ||
				blk.StageID != plan.ID.String() || blk.StageType != "plan" || blk.StageState != "awaiting_approval" || blk.NextStep == "" {
				t.Fatalf("awaiting = %+v, want human/gate_approval on the plan stage", blk)
			}
			if !tc.wantDecision {
				if !blk.DecisionWithheld || blk.Decision != nil || blk.DecisionUnavailable {
					t.Fatalf("awaiting = %+v, want decision_withheld and no decision", blk)
				}
				return
			}
			if blk.DecisionWithheld || !blk.DecisionUnavailable {
				t.Fatalf("withheld/unavailable = %v/%v, want false/true", blk.DecisionWithheld, blk.DecisionUnavailable)
			}
			d := blk.Decision
			if d == nil || d.Gate != plan.ID.String() || d.DecisionState != "human_quorum_required" || d.Action != "approve" || d.RecordedAt.IsZero() {
				t.Fatalf("decision = %+v, want the plan-gate marker", d)
			}
			// Re-emitting the item keeps the block verbatim (passthrough).
			raw, _ := json.Marshal(parked)
			if !strings.Contains(string(raw), `"awaiting":{"kind":"human","reason":"gate_approval"`) {
				t.Fatalf("re-emitted item = %s, want the awaiting block", raw)
			}
		})
	}
}

// TestGetCampaignStatus_AwaitingConcurrency_ThroughRealServer (ADR-154 D3,
// #5745) drives the REAL status handler through the real MCP HTTP client: a
// running item whose implement stage is queued at awaiting_host_dispatch
// carries the server's concurrency block on its awaiting block, and each
// group's recorded source and ignored_declaration decode into the
// fishhawk_get_campaign_status output, for a caller that may read decision
// sources; a caller without read:audit gets no block.
func TestGetCampaignStatus_AwaitingConcurrency_ThroughRealServer(t *testing.T) {
	now := time.Now().UTC()
	c := &campaign.Campaign{
		ID: uuid.New(), Repo: "acme/widgets", EpicRef: "issue:1",
		State: campaign.StateRunning, PausePolicy: campaign.PausePolicyPauseCampaign,
		CreatedAt: now, UpdatedAt: now,
	}
	runRow := &runpkg.Run{ID: uuid.New(), Repo: "acme/widgets", State: runpkg.StateRunning,
		AutoDispatch: true, RunnerKind: runpkg.RunnerKindLocal, CreatedAt: now, UpdatedAt: now}
	impl := &runpkg.Stage{ID: uuid.New(), RunID: runRow.ID, Sequence: 1, Type: runpkg.StageTypeImplement,
		State: runpkg.StageStateAwaitingHostDispatch, CreatedAt: now, UpdatedAt: now}
	runID := runRow.ID
	repo := &autoStartStatusRepo{c: c, items: []*campaign.Item{
		{ID: uuid.New(), CampaignID: c.ID, IssueRef: "issue:2", State: campaign.ItemStateRunning, RunID: &runID, CreatedAt: now, UpdatedAt: now},
	}}
	conc := &wsmConc{rows: map[uuid.UUID]concurrency.Status{impl.ID: {
		State: concurrency.SlotQueued, GroupKey: "local-implement:h1", Limit: 2, Position: 1,
		Holders: []concurrency.Holder{}, EnqueuedAt: now, WaiterLive: true,
		Groups: []concurrency.GroupState{
			{Key: "host:h1:capacity", Scope: concurrency.ScopeHost, Limit: 3, Position: 1, Holders: []concurrency.Holder{},
				Provenance: concurrency.LimitProvenance{Source: concurrency.LimitSourceDeclaration}},
			{Key: "local-implement:h1", Scope: concurrency.ScopeHost, Limit: 2, Position: 1, Holders: []concurrency.Holder{},
				Provenance: concurrency.LimitProvenance{Source: concurrency.LimitSourceFishhawkdDefault,
					IgnoredDeclaration: concurrency.IgnoredDeclarationStale, IgnoredDeclarationLimit: 3}},
		},
	}}}
	for _, tc := range []struct {
		name     string
		scopes   []string
		wantConc bool
	}{
		{"read:audit caller sees the recorded provenance", []string{"read:campaigns", "read:runs", "read:audit"}, true},
		{"caller without read:audit gets no block", []string{"read:campaigns", "read:runs"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const bearer = "fhk_awaiting_concurrency_e2e"
			tokRepo := &stubMCPAPITokens{tok: &apitoken.Token{ID: uuid.New(), Subject: "github:op", Scopes: tc.scopes, PlainText: bearer}}
			s := server.New(server.Config{CampaignRepo: repo, RunRepo: &awaitingStatusRunRepo{r: runRow, stages: []*runpkg.Stage{impl}},
				Concurrency: conc, APITokenRepo: tokRepo})
			httpSrv := httptest.NewServer(s.Handler())
			t.Cleanup(httpSrv.Close)
			r := &runResolver{api: newAPIClient(config{backendURL: httpSrv.URL, apiToken: bearer})}

			_, out, err := r.getCampaignStatus(context.Background(), nil, GetCampaignStatusInput{CampaignID: c.ID.String()})
			if err != nil {
				t.Fatalf("getCampaignStatus through the real server: %v", err)
			}
			if len(out.Items) != 1 || out.Items[0].Awaiting == nil {
				t.Fatalf("items = %+v, want one item with an awaiting block", out.Items)
			}
			blk := out.Items[0].Awaiting
			if blk.StageID != impl.ID.String() || blk.StageState != "awaiting_host_dispatch" {
				t.Fatalf("awaiting = %+v, want the awaiting_host_dispatch implement stage", blk)
			}
			if !tc.wantConc {
				if blk.Concurrency != nil || !blk.DecisionWithheld {
					t.Fatalf("awaiting = %+v (concurrency %+v), want decision_withheld and no concurrency", blk, blk.Concurrency)
				}
				return
			}
			cb := blk.Concurrency
			if cb == nil || cb.Status != concurrencyStatusAwaitingSlot || cb.Group != "local-implement:h1" || len(cb.Groups) != 2 {
				t.Fatalf("concurrency = %+v, want the queued block with two groups", cb)
			}
			capG, ig := cb.Groups[0], cb.Groups[1]
			if capG.Group != "host:h1:capacity" || capG.Limit != 3 || capG.Source != "declaration" || capG.IgnoredDeclaration != nil {
				t.Fatalf("capacity group = %+v, want {3, declaration}", capG)
			}
			if ig.Group != "local-implement:h1" || ig.Limit != 2 || ig.Source != "fishhawkd_default" || ig.IgnoredDeclaration == nil ||
				ig.IgnoredDeclaration.Reason != "stale" || ig.IgnoredDeclaration.Limit != 3 {
				t.Fatalf("implement group = %+v (ignored %+v), want {2, fishhawkd_default} beside a stale 3", ig, ig.IgnoredDeclaration)
			}
		})
	}
}

// --- #5214: campaign-start guidance folded into the campaign surfaces ---

// toolOutputSchemaPropertyDescription returns one TOP-LEVEL output-schema
// property's wire-visible description for toolName, read from the tools/list
// result an agent actually sees (not the Go struct tag).
func toolOutputSchemaPropertyDescription(t *testing.T, toolName, property string) string {
	t.Helper()
	res := &mcp.ListToolsResult{Tools: toolRegCacheTools(t)}
	for _, tool := range res.Tools {
		if tool.Name != toolName {
			continue
		}
		if tool.OutputSchema == nil {
			t.Fatalf("%s: no output schema on the wire", toolName)
		}
		raw, err := json.Marshal(tool.OutputSchema)
		if err != nil {
			t.Fatalf("%s: marshal output schema: %v", toolName, err)
		}
		var schema struct {
			Properties map[string]struct {
				Description string `json:"description"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(raw, &schema); err != nil {
			t.Fatalf("%s: decode output schema: %v", toolName, err)
		}
		prop, ok := schema.Properties[property]
		if !ok {
			t.Fatalf("%s: output schema has no %q property: %s", toolName, property, raw)
		}
		return prop.Description
	}
	t.Fatalf("%s is not registered/visible over ListTools", toolName)
	return ""
}

// TestPreviewCampaign_HumanLed_ListsOnlyLowAutonomy drives the tool → real
// client → wire → decode chain: of three items tiered low, medium and unset,
// human_led names exactly the low one. A filter that drops everything misses
// issue:100; one that admits everything adds issue:101 and issue:102.
func TestPreviewCampaign_HumanLed_ListsOnlyLowAutonomy(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	waveCount := 1
	waveZero := 0
	fb.previewCampaignResp = CampaignPreview{
		Valid: true, Repo: "x/y", EpicRef: "issue:99",
		ItemCount: 3, WaveCount: &waveCount,
		Waves: [][]string{{"issue:100", "issue:101", "issue:102"}},
		Items: []CampaignPreviewItem{
			{IssueRef: "issue:100", DependsOn: []string{}, Wave: &waveZero, Autonomy: "low", Position: 0},
			{IssueRef: "issue:101", DependsOn: []string{}, Wave: &waveZero, Autonomy: "medium", Position: 1},
			{IssueRef: "issue:102", DependsOn: []string{}, Wave: &waveZero, Position: 2},
		},
	}
	r := newResolver(srv, nil)

	_, out, err := r.previewCampaign(context.Background(), nil, PreviewCampaignInput{Repo: "x/y", EpicRef: "issue:99"})
	if err != nil {
		t.Fatalf("previewCampaign: %v", err)
	}
	if len(out.HumanLed) != 1 {
		t.Fatalf("human_led = %+v, want exactly one entry (only the autonomy:low item)", out.HumanLed)
	}
	if got := out.HumanLed[0]; got.IssueRef != "issue:100" || got.Position != 0 ||
		got.BlockedDependents == nil || len(got.BlockedDependents) != 0 || got.Remedy == "" {
		t.Fatalf("human_led[0] = %+v, want {issue:100, position 0, blocked_dependents [], a remedy}", got)
	}

	// No low item: the field is absent from the wire shape (omitempty), not [].
	fb.previewCampaignResp.Items[0].Autonomy = "high"
	_, out, err = r.previewCampaign(context.Background(), nil, PreviewCampaignInput{Repo: "x/y", EpicRef: "issue:99"})
	if err != nil {
		t.Fatalf("previewCampaign (no low): %v", err)
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(raw), `"human_led"`) {
		t.Errorf("human_led present with no autonomy:low item: %s", raw)
	}
}

// TestPreviewHumanLed_ReportsTransitiveBlockedDependents pins the human_led
// entry shape (#5221): A is low and heads a chain B → A, C → B, so C waits on A
// only THROUGH B (a direct-dependents-only walk drops it); D is independent and
// high (never listed); E is low with nothing behind it, so its
// blocked_dependents marshal as [] rather than null.
func TestPreviewHumanLed_ReportsTransitiveBlockedDependents(t *testing.T) {
	t.Parallel()
	items := []CampaignPreviewItem{
		{IssueRef: "issue:1", DependsOn: []string{}, Autonomy: "low", Position: 0},
		{IssueRef: "issue:2", DependsOn: []string{"issue:1"}, Autonomy: "medium", Position: 1},
		{IssueRef: "issue:3", DependsOn: []string{"issue:2"}, Position: 2},
		{IssueRef: "issue:4", DependsOn: []string{}, Autonomy: "high", Position: 3},
		{IssueRef: "issue:5", DependsOn: []string{}, Autonomy: "low", Position: 4},
	}
	got := previewHumanLed(items, false)
	if len(got) != 2 {
		t.Fatalf("human_led = %+v, want exactly the two autonomy:low items", got)
	}
	if a := got[0]; a.IssueRef != "issue:1" || a.Position != 0 || strings.Join(a.BlockedDependents, ",") != "issue:2,issue:3" {
		t.Errorf("human_led[0] = %+v, want {issue:1, position 0, blocked_dependents [issue:2 issue:3]}", a)
	}
	if e := got[1]; e.IssueRef != "issue:5" || e.Position != 4 || e.BlockedDependents == nil || len(e.BlockedDependents) != 0 {
		t.Errorf("human_led[1] = %+v, want {issue:5, position 4, blocked_dependents []}", e)
	}
	raw, err := json.Marshal(got[1])
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(raw), `"blocked_dependents":[]`) {
		t.Errorf("issue:5 marshals %s, want \"blocked_dependents\":[] (an array, never null)", raw)
	}

	// Sorted by position, not walk order: the walk from issue:1 reaches
	// issue:3 (position 2) before issue:2 (position 1), which waits on it.
	reordered := []CampaignPreviewItem{
		{IssueRef: "issue:1", DependsOn: []string{}, Autonomy: "low", Position: 0},
		{IssueRef: "issue:2", DependsOn: []string{"issue:3"}, Position: 1},
		{IssueRef: "issue:3", DependsOn: []string{"issue:1"}, Position: 2},
	}
	if got := previewHumanLed(reordered, false); len(got) != 1 || strings.Join(got[0].BlockedDependents, ",") != "issue:2,issue:3" {
		t.Errorf("human_led = %+v, want blocked_dependents [issue:2 issue:3] in position order", got)
	}
}

// TestPreviewCampaign_HumanLed_GroomingSourceRemedy drives the tool handler with
// grooming_run_id, so the remedy takes the grooming_order_limit form: the
// handler, not just the remedy function, must know the source.
func TestPreviewCampaign_HumanLed_GroomingSourceRemedy(t *testing.T) {
	t.Parallel()
	fb, srv := newFakeBackend(t)
	fb.previewCampaignResp = CampaignPreview{
		Valid: true, Repo: "x/y", ItemCount: 3,
		Items: []CampaignPreviewItem{
			{IssueRef: "issue:100", DependsOn: []string{}, Autonomy: "medium", Position: 0},
			{IssueRef: "issue:101", DependsOn: []string{}, Autonomy: "medium", Position: 1},
			{IssueRef: "issue:102", DependsOn: []string{}, Autonomy: "low", Position: 2},
		},
	}
	r := newResolver(srv, nil)
	_, out, err := r.previewCampaign(context.Background(), nil, PreviewCampaignInput{Repo: "x/y", GroomingRunID: uuid.NewString()})
	if err != nil {
		t.Fatalf("previewCampaign: %v", err)
	}
	if len(out.HumanLed) != 1 || !strings.Contains(out.HumanLed[0].Remedy, "grooming_order_limit=2") {
		t.Fatalf("human_led = %+v, want issue:102 with the grooming_order_limit=2 remedy", out.HumanLed)
	}
}

// TestPreviewHumanLed_CycleTerminates: A (low) depends on B and B on A. The
// visited set must stop the walk; A's dependents are [B] and never A itself.
func TestPreviewHumanLed_CycleTerminates(t *testing.T) {
	t.Parallel()
	items := []CampaignPreviewItem{
		{IssueRef: "issue:1", DependsOn: []string{"issue:2"}, Autonomy: "low", Position: 0},
		{IssueRef: "issue:2", DependsOn: []string{"issue:1"}, Position: 1},
	}
	done := make(chan []previewHumanLedItem, 1)
	go func() { done <- previewHumanLed(items, false) }()
	select {
	case got := <-done:
		if len(got) != 1 || got[0].IssueRef != "issue:1" || strings.Join(got[0].BlockedDependents, ",") != "issue:2" {
			t.Fatalf("human_led = %+v, want one entry issue:1 with blocked_dependents [issue:2]", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("previewHumanLed did not terminate on a depends_on cycle")
	}
}

// TestPreviewHumanLed_RemedyByPositionAndSource pins the remedy per source and
// position. grooming_order_limit=N keeps the top N, and 0 means no cap, so a
// position-0 grooming item must NOT be told grooming_order_limit=0.
func TestPreviewHumanLed_RemedyByPositionAndSource(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		position int
		grooming bool
		want     []string
		notWant  []string
	}{
		{"grooming position 0", 0, true, []string{"0 means no cap", "item_human_led", "out of band"}, []string{"grooming_order_limit=0"}},
		{"grooming position 3", 3, true, []string{"grooming_order_limit=3", "zero-based", "item_human_led"}, nil},
		{"items position 0", 0, false, []string{"explicitly without it", "blocked_dependents"}, []string{"grooming_order_limit="}},
		{"items position 5", 5, false, []string{"explicitly without it", "blocked_dependents"}, []string{"grooming_order_limit="}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := previewHumanLedRemedy(tc.position, tc.grooming)
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("remedy missing %q: %s", w, got)
				}
			}
			for _, nw := range tc.notWant {
				if strings.Contains(got, nw) {
					t.Errorf("remedy must not contain %q: %s", nw, got)
				}
			}
		})
	}
}

// previewOutputSchema returns fishhawk_preview_campaign's advertised
// outputSchema, read over ListTools, as a generic map.
func previewOutputSchema(t *testing.T) map[string]any {
	t.Helper()
	tool := toolRegCacheTool(t, "fishhawk_preview_campaign")
	if tool.OutputSchema == nil {
		t.Fatal("fishhawk_preview_campaign advertises no output schema")
	}
	return outputMap(t, tool.OutputSchema)
}

// schemaProps returns a schema object's properties map.
func schemaProps(t *testing.T, schema any, where string) map[string]any {
	t.Helper()
	m, ok := schema.(map[string]any)
	if !ok {
		t.Fatalf("%s: not a schema object: %#v", where, schema)
	}
	props, ok := m["properties"].(map[string]any)
	if !ok {
		t.Fatalf("%s: no properties: %#v", where, m)
	}
	return props
}

// humanLedKeys returns the property names containing "human_led", sorted.
func humanLedKeys(m map[string]any) []string {
	var out []string
	for k := range m {
		if strings.Contains(k, "human_led") {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// TestPreviewCampaign_OutputSchema_ExactlyOneHumanLedBlock pins ONE human-led
// surface (#5221 V1): the top level advertises exactly human_led, its items
// carry the four entry fields, and the backend preview mirror carries none.
func TestPreviewCampaign_OutputSchema_ExactlyOneHumanLedBlock(t *testing.T) {
	t.Parallel()
	top := schemaProps(t, previewOutputSchema(t), "outputSchema")
	if got := humanLedKeys(top); strings.Join(got, ",") != "human_led" {
		t.Fatalf("top-level human_led-named properties = %v, want exactly [human_led]", got)
	}
	hl, ok := top["human_led"].(map[string]any)
	if !ok {
		t.Fatalf("human_led schema = %#v", top["human_led"])
	}
	entry := schemaProps(t, hl["items"], "human_led.items")
	for _, f := range []string{"issue_ref", "position", "blocked_dependents", "remedy"} {
		if _, ok := entry[f]; !ok {
			t.Errorf("human_led.items.properties missing %q: %v", f, entry)
		}
	}
	if got := humanLedKeys(schemaProps(t, top["preview"], "preview")); len(got) != 0 {
		t.Errorf("preview properties carry a human_led-named block %v: the backend report must add none", got)
	}
}

// TestPreviewCampaign_Description_NamesScreens pins the wire-visible guidance
// on the two advisory screen blocks and the path_overlap remedy.
func TestPreviewCampaign_Description_NamesScreens(t *testing.T) {
	t.Parallel()
	desc := listToolDescriptions(t)["fishhawk_preview_campaign"]
	for _, want := range []string{"admission_screen", "path_overlap", "docs_only", "blocked-by", "writes no audit row"} {
		if !strings.Contains(desc, want) {
			t.Errorf("fishhawk_preview_campaign description missing %q:\n%s", want, desc)
		}
	}
	preview := schemaProps(t, schemaProps(t, previewOutputSchema(t), "outputSchema")["preview"], "preview")
	for _, key := range []string{"admission_screen", "path_overlap"} {
		prop, ok := preview[key].(map[string]any)
		if !ok {
			t.Fatalf("preview.%s not advertised: %#v", key, preview[key])
		}
		if d, _ := prop["description"].(string); !strings.Contains(d, "ADVISORY") {
			t.Errorf("preview.%s description = %q, want it to say ADVISORY", key, d)
		}
	}
}

// TestPreviewCampaign_ScreensPassthrough serves RAW server-shaped JSON (the
// backend's json tags, not a round-trip of the client's own struct) and reads
// the tool output back as a generic map, so a client mirror tag that drifts
// from the server's drops the field and fails here.
func TestPreviewCampaign_ScreensPassthrough(t *testing.T) {
	t.Parallel()
	srv := campaignJSONBackend(t, "/v0/campaigns/preview", http.StatusOK, `{
		"valid":true,"repo":"kuhlman-labs/fishhawk","item_count":2,"wave_count":1,
		"waves":[["issue:1","issue:2"]],
		"items":[{"issue_ref":"issue:1","depends_on":[],"wave":0,"position":0},{"issue_ref":"issue:2","depends_on":[],"wave":0,"position":1}],
		"edges":[],
		"admission_screen":{"advisory":true,"forbidden_paths_screened":true,"truncated":true,"findings":[
			{"issue":1,"kind":"not_runnable_declared"},
			{"issue":2,"kind":"forbidden_path","path":".gitlab-ci.yml","location":"body","forbidden_pattern":".gitlab-ci.yml"}]},
		"path_overlap":{"advisory":true,"total_pairs":3,"truncated":true,"pairs":[
			{"items":["issue:1","issue:2"],"paths":["backend/internal/x/y.go"],"class":"code","remedy":"add a native blocked-by link"}]}
	}`)
	r := newResolver(srv, nil)
	_, out, err := r.previewCampaign(context.Background(), nil, PreviewCampaignInput{
		Repo: "kuhlman-labs/fishhawk", Items: []string{"issue:1", "issue:2"},
	})
	if err != nil {
		t.Fatalf("previewCampaign: %v", err)
	}
	m := outputMap(t, out)
	for _, c := range []struct {
		path []any
		want any
	}{
		{[]any{"preview", "admission_screen", "advisory"}, true},
		{[]any{"preview", "admission_screen", "forbidden_paths_screened"}, true},
		{[]any{"preview", "admission_screen", "truncated"}, true},
		{[]any{"preview", "admission_screen", "findings", 0, "issue"}, float64(1)},
		{[]any{"preview", "admission_screen", "findings", 0, "kind"}, "not_runnable_declared"},
		{[]any{"preview", "admission_screen", "findings", 1, "path"}, ".gitlab-ci.yml"},
		{[]any{"preview", "admission_screen", "findings", 1, "location"}, "body"},
		{[]any{"preview", "admission_screen", "findings", 1, "forbidden_pattern"}, ".gitlab-ci.yml"},
		{[]any{"preview", "path_overlap", "advisory"}, true},
		{[]any{"preview", "path_overlap", "total_pairs"}, float64(3)},
		{[]any{"preview", "path_overlap", "truncated"}, true},
		{[]any{"preview", "path_overlap", "pairs", 0, "items", 0}, "issue:1"},
		{[]any{"preview", "path_overlap", "pairs", 0, "items", 1}, "issue:2"},
		{[]any{"preview", "path_overlap", "pairs", 0, "paths", 0}, "backend/internal/x/y.go"},
		{[]any{"preview", "path_overlap", "pairs", 0, "class"}, "code"},
		{[]any{"preview", "path_overlap", "pairs", 0, "remedy"}, "add a native blocked-by link"},
	} {
		if got := dig(t, m, c.path...); got != c.want {
			t.Errorf("%v = %#v, want %#v", c.path, got, c.want)
		}
	}
}

// previewToolThroughRealServer stands up the REAL server.Handler() (over a
// write-refusing campaign.BaseFake) behind httptest, registers the MCP tools on
// a resolver pointed at it, and calls fishhawk_preview_campaign over in-memory
// MCP transports. It returns the call result as the MCP client sees it.
func previewToolThroughRealServer(t *testing.T, scopes []string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	ctx := context.Background()
	const bearer = "fhk_preview_screens_e2e"
	tokRepo := &stubMCPAPITokens{tok: &apitoken.Token{
		ID: uuid.New(), Subject: "github:op", Scopes: scopes, PlainText: bearer,
	}}
	s := server.New(server.Config{CampaignRepo: campaign.BaseFake{}, APITokenRepo: tokRepo})
	httpSrv := httptest.NewServer(s.Handler())
	t.Cleanup(httpSrv.Close)

	cfg := config{backendURL: httpSrv.URL, apiToken: bearer}
	srv := buildServer(cfg)
	registerTools(srv, &runResolver{api: newAPIClient(cfg), getenv: envFuncFromMap(nil)})
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := srv.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	t.Cleanup(func() { _ = serverSession.Close() })
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { _ = clientSession.Close() })
	res, err := clientSession.CallTool(ctx, &mcp.CallToolParams{Name: "fishhawk_preview_campaign", Arguments: args})
	if err != nil {
		t.Fatalf("CallTool fishhawk_preview_campaign: %v", err)
	}
	return res
}

// TestPreviewCampaign_E2E_ScreensThroughRegisteredTool is the cross-boundary
// test (#5221): server handler → JSON wire → client mirror → MCP-side
// human_led composition → SDK output schema → structuredContent. 101 is
// autonomy:low with 102 blocked behind it; 103 and 104 both name one code path
// with no edge between them; 104 is runnable:no.
func TestPreviewCampaign_E2E_ScreensThroughRegisteredTool(t *testing.T) {
	prov := &fakeMCPResolverProvider{
		name: workmgmt.Default().Provider,
		result: &workmgmt.EpicChildrenResult{
			Children: []workmgmt.EpicChild{
				{Number: 101, Title: "first", Autonomy: "low"},
				{Number: 102, Title: "second"},
				{Number: 103, Title: "third", Body: "Change backend/internal/x/y.go to add the field."},
				{Number: 104, Title: "fourth", Body: "Also edits backend/internal/x/y.go.", NotRunnable: true},
			},
			Edges: []workmgmt.DependsEdge{{From: 102, To: 101}},
		},
	}
	workmgmt.Register(prov)
	args := map[string]any{
		"repo":  "kuhlman-labs/fishhawk",
		"items": []string{"issue:101", "issue:102", "issue:103", "issue:104"},
	}

	t.Run("screens and human_led reach structuredContent", func(t *testing.T) {
		res := previewToolThroughRealServer(t, []string{"write:campaigns"}, args)
		if res.IsError {
			t.Fatalf("tool error: %+v", res.Content)
		}
		m := outputMap(t, res.StructuredContent)

		hl, ok := m["human_led"].([]any)
		if !ok || len(hl) != 1 {
			t.Fatalf("human_led = %#v, want exactly one entry", m["human_led"])
		}
		if got := dig(t, hl, 0, "issue_ref"); got != "issue:101" {
			t.Errorf("human_led[0].issue_ref = %v, want issue:101", got)
		}
		if got := dig(t, hl, 0, "position"); got != float64(0) {
			t.Errorf("human_led[0].position = %v, want 0", got)
		}
		if deps, _ := dig(t, hl, 0, "blocked_dependents").([]any); len(deps) != 1 || deps[0] != "issue:102" {
			t.Errorf("human_led[0].blocked_dependents = %#v, want [issue:102]", dig(t, hl, 0, "blocked_dependents"))
		}
		if remedy, _ := dig(t, hl, 0, "remedy").(string); !strings.Contains(remedy, "explicitly without it") {
			t.Errorf("human_led[0].remedy = %q, want the items-source remedy", remedy)
		}

		if got := dig(t, m, "preview", "admission_screen", "findings", 0, "issue"); got != float64(104) {
			t.Errorf("admission_screen.findings[0].issue = %v, want 104", got)
		}
		if got := dig(t, m, "preview", "admission_screen", "findings", 0, "kind"); got != "not_runnable_declared" {
			t.Errorf("admission_screen.findings[0].kind = %v, want not_runnable_declared", got)
		}
		// #5267 / K2: the server's workflow_id tag survives the real
		// server-to-MCP boundary and names the driver workflow (the default).
		if got := dig(t, m, "preview", "admission_screen", "workflow_id"); got != "feature_change" {
			t.Errorf("admission_screen.workflow_id = %v, want feature_change", got)
		}
		if got := dig(t, m, "preview", "path_overlap", "pairs", 0, "items", 0); got != "issue:103" {
			t.Errorf("path_overlap.pairs[0].items[0] = %v, want issue:103", got)
		}
		if got := dig(t, m, "preview", "path_overlap", "pairs", 0, "items", 1); got != "issue:104" {
			t.Errorf("path_overlap.pairs[0].items[1] = %v, want issue:104", got)
		}
		if got := dig(t, m, "preview", "path_overlap", "pairs", 0, "class"); got != "code" {
			t.Errorf("path_overlap.pairs[0].class = %v, want code", got)
		}

		preview, _ := m["preview"].(map[string]any)
		keys := append(humanLedKeys(m), humanLedKeys(preview)...)
		if strings.Join(keys, ",") != "human_led" {
			t.Errorf("human_led-named keys across the top level and preview = %v, want exactly one [human_led]", keys)
		}
	})

	// The preview route keeps its write:campaigns gate: a token without it is
	// refused and no screen leaks into a result.
	t.Run("token without write:campaigns is refused", func(t *testing.T) {
		res := previewToolThroughRealServer(t, []string{"read:runs", "write:runs"}, args)
		if !res.IsError {
			t.Fatalf("a read-only token previewed: %+v", res.StructuredContent)
		}
		var text string
		for _, c := range res.Content {
			if tc, ok := c.(*mcp.TextContent); ok {
				text += tc.Text
			}
		}
		if !strings.Contains(text, "insufficient_scope") {
			t.Errorf("refusal = %q, want insufficient_scope", text)
		}
		if res.StructuredContent != nil {
			if strings.Contains(fmt.Sprint(res.StructuredContent), "path_overlap") {
				t.Errorf("refused call leaked path_overlap: %#v", res.StructuredContent)
			}
		}
	})
}

// TestStartCampaign_Description_PointsAtPreviewAndNoEdgeProse pins the
// wire-visible fishhawk_start_campaign description to the preview-first and
// prose-sequencing rules (#5214 rules 3 and 16).
func TestStartCampaign_Description_PointsAtPreviewAndNoEdgeProse(t *testing.T) {
	t.Parallel()
	desc := listToolDescriptions(t)["fishhawk_start_campaign"]
	for _, want := range []string{
		"Preview first",
		"fishhawk_preview_campaign",
		"edges[].source",
		"warnings[]",
		"produces NO edge",
		"lands in wave 0",
		"clean, current checkout of the base branch",
		"re-run the preview after any tracker edit",
	} {
		if !strings.Contains(desc, want) {
			t.Errorf("fishhawk_start_campaign description missing %q:\n%s", want, desc)
		}
	}
}

// TestPreviewCampaign_Description_NamesHumanLed pins both the tool description
// and the human_led output-schema description an agent reads.
func TestPreviewCampaign_Description_NamesHumanLed(t *testing.T) {
	t.Parallel()
	desc := listToolDescriptions(t)["fishhawk_preview_campaign"]
	for _, want := range []string{"human_led", "never agent-starts", "item_human_led", "blocked_dependents", "zero-based", "0 means no cap"} {
		if !strings.Contains(desc, want) {
			t.Errorf("fishhawk_preview_campaign description missing %q:\n%s", want, desc)
		}
	}
	field := toolOutputSchemaPropertyDescription(t, "fishhawk_preview_campaign", "human_led")
	for _, want := range []string{"autonomy tier is low", "NEVER agent-start", "item_human_led", "out of band", "blocked_dependents", "zero-based", "0 means no cap"} {
		if !strings.Contains(field, want) {
			t.Errorf("human_led output-schema description missing %q: %s", want, field)
		}
	}
}

// TestGetCampaignStatus_ScopeOverlapDescription_NamesPredecessorRule pins the
// overlapping-predecessor rule (#5214 rule 2) on the wire-visible scope_overlap
// output-schema description.
func TestGetCampaignStatus_ScopeOverlapDescription_NamesPredecessorRule(t *testing.T) {
	t.Parallel()
	desc := toolOutputSchemaPropertyDescription(t, "fishhawk_get_campaign_status", "scope_overlap")
	for _, want := range []string{"LAST still-open overlapping item in queue order", "PR has opened", "unstarted item has no plan scope"} {
		if !strings.Contains(desc, want) {
			t.Errorf("scope_overlap description missing %q: %s", want, desc)
		}
	}
}

// --- #5402: the stdio host-dispatch status overlay on campaign status ---

// TestGetCampaignStatus_HostDispatchOverlay_Gated pins the enable gate: the
// overlay reads the host only on the operator's stdio process with a
// non-run-bound bearer.
func TestGetCampaignStatus_HostDispatchOverlay_Gated(t *testing.T) {
	campaignID, runID, stageID := uuid.New(), uuid.NewString(), uuid.NewString()
	var runReads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/v0/campaigns/"+campaignID.String()+"/status" {
			body, _ := json.Marshal(CampaignStatus{
				Campaign: Campaign{ID: campaignID.String(), State: "running"},
				Items:    []CampaignItem{hdoItem(runID, stageID)},
			})
			writeJSON(w, http.StatusOK, string(body))
			return
		}
		if req.Method == http.MethodGet && req.URL.Path == "/v0/runs/"+runID {
			runReads.Add(1) // the overlay's working_dir read (other helpers read sub-paths)
		}
		writeJSON(w, http.StatusNotFound, apiErrBody("not_found", "not served"))
	}))
	t.Cleanup(srv.Close)
	hdoEmptyTMPDIR(t)
	dir := filepath.Join(t.TempDir(), "state")
	paused := hdoStatus()
	paused.Paused = true
	hdoWrite(t, dir, paused)

	for _, tc := range []struct {
		name           string
		localHostRungs bool
		runBound       bool
		wantReason     string
	}{
		{"http /mcp (localHostRungs false)", false, false, hostDispatchReasonDispatch},
		{"run-bound bearer", true, true, hostDispatchReasonDispatch},
		{"operator stdio", true, false, hostDispatchReasonPaused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runReads.Store(0)
			r := newResolver(srv, map[string]string{hostDispatchStateDirEnv: dir})
			r.localHostRungs, r.runBoundToken = tc.localHostRungs, tc.runBound
			r.getwd = func() (string, error) { return t.TempDir(), nil }
			r.hostDispatchNow = func() time.Time { return hdoNow }
			_, out, err := r.getCampaignStatus(context.Background(), nil, GetCampaignStatusInput{CampaignID: campaignID.String()})
			if err != nil {
				t.Fatalf("getCampaignStatus: %v", err)
			}
			blk := out.Items[0].Awaiting
			if blk.Reason != tc.wantReason {
				t.Fatalf("reason = %q; want %q", blk.Reason, tc.wantReason)
			}
			if tc.wantReason == hostDispatchReasonPaused {
				// Through the real SDK handler: the overlaid block passes the
				// reflected output schema.
				wire := hdoCallOverSession(t, r, "fishhawk_get_campaign_status", map[string]any{"campaign_id": campaignID.String()})
				if got := hdoWireState(t, wire, "items", 0, "awaiting"); got != hostDispatchStatePaused || !strings.Contains(wire, `"reason":"host_dispatch_paused"`) {
					t.Fatalf("wire host_dispatch.state = %q; want paused with reason host_dispatch_paused: %s", got, wire)
				}
			}
			if tc.wantReason == hostDispatchReasonDispatch {
				raw, _ := json.Marshal(blk)
				if blk.Kind != hostDispatchAwaitKind || blk.NextStep != hdoBackendNext || strings.Contains(string(raw), "host_dispatch\":{") || runReads.Load() != 0 {
					t.Fatalf("gated off: block %s, run reads %d; want the backend block unchanged, no host_dispatch key, zero reads", raw, runReads.Load())
				}
			}
		})
	}
}

// TestGetCampaignStatus_HostDispatchCapped_ThroughRealDispatcherAndServer is
// the cross-boundary test (#5402 done-means 1): a REAL dispatcher loop writes
// status.json, the REAL server computes the awaiting block, and the MCP
// overlay turns host_dispatcher/host_dispatch into human/host_dispatch_capped.
func TestGetCampaignStatus_HostDispatchCapped_ThroughRealDispatcherAndServer(t *testing.T) {
	hdoEmptyTMPDIR(t)
	// Step 1: the real loop, DailyCap 1 over two marked runs.
	lh := newHDLoopHarness(t)
	lh.add(0, nil)
	capped := lh.add(time.Minute, nil)
	l := lh.loop(func(c *HostDispatcherConfig) { c.DailyCap = 1 })
	lh.tick(l)
	st, err := ReadHostDispatcherStatus(lh.dir)
	if err != nil {
		t.Fatalf("read the real status file: %v", err)
	}
	if st.RunRefusals[capped.ID].Code != hdRefuseCapDaily || st.LastCompleteTickAt.IsZero() {
		t.Fatalf("status.json = %+v; want a cap_reached:daily entry for %s and a completed tick", st, capped.ID)
	}

	// Step 2: the real server, serving an item linked to run B.
	now := time.Now().UTC()
	c := &campaign.Campaign{ID: uuid.New(), Repo: "acme/widgets", EpicRef: "issue:1", State: campaign.StateRunning,
		PausePolicy: campaign.PausePolicyPauseCampaign, CreatedAt: now, UpdatedAt: now}
	runID := uuid.MustParse(capped.ID)
	runRow := &runpkg.Run{ID: runID, Repo: "acme/widgets", State: runpkg.StateRunning, AutoDispatch: true,
		RunnerKind: runpkg.RunnerKindLocal, CreatedAt: now, UpdatedAt: now}
	stage := &runpkg.Stage{ID: uuid.MustParse(capped.Stages[0].ID), RunID: runID, Sequence: 1, Type: runpkg.StageTypePlan,
		State: runpkg.StageStateAwaitingHostDispatch, CreatedAt: now, UpdatedAt: now}
	repo := &autoStartStatusRepo{c: c, items: []*campaign.Item{
		{ID: uuid.New(), CampaignID: c.ID, IssueRef: "issue:2", State: campaign.ItemStateRunning, RunID: &runID, CreatedAt: now, UpdatedAt: now},
	}}
	const bearer = "fhk_host_dispatch_overlay_e2e"
	tokRepo := &stubMCPAPITokens{tok: &apitoken.Token{ID: uuid.New(), Subject: "github:op", Scopes: []string{"read:campaigns", "read:runs"}, PlainText: bearer}}
	s := server.New(server.Config{CampaignRepo: repo, RunRepo: &awaitingStatusRunRepo{r: runRow, stages: []*runpkg.Stage{stage}}, APITokenRepo: tokRepo})
	httpSrv := httptest.NewServer(s.Handler())
	t.Cleanup(httpSrv.Close)

	// The server's own block, read with the overlay off.
	off := &runResolver{api: newAPIClient(config{backendURL: httpSrv.URL, apiToken: bearer})}
	_, raw, err := off.getCampaignStatus(context.Background(), nil, GetCampaignStatusInput{CampaignID: c.ID.String()})
	if err != nil {
		t.Fatalf("getCampaignStatus (overlay off): %v", err)
	}
	if b := raw.Items[0].Awaiting; b == nil || b.Kind != hostDispatchAwaitKind || b.Reason != hostDispatchReasonDispatch || b.StageID != capped.Stages[0].ID {
		t.Fatalf("server block = %+v; want host_dispatcher/host_dispatch on stage %s", b, capped.Stages[0].ID)
	}

	// Step 3: the operator's stdio resolver, env rung = the harness state dir.
	r := &runResolver{api: newAPIClient(config{backendURL: httpSrv.URL, apiToken: bearer}), localHostRungs: true,
		getenv: envFuncFromMap(map[string]string{hostDispatchStateDirEnv: lh.dir}), getwd: func() (string, error) { return t.TempDir(), nil },
		hostDispatchNow: func() time.Time { return lh.clock }}
	_, out, err := r.getCampaignStatus(context.Background(), nil, GetCampaignStatusInput{CampaignID: c.ID.String()})
	if err != nil {
		t.Fatalf("getCampaignStatus (overlay on): %v", err)
	}
	blk := out.Items[0].Awaiting
	if blk.Kind != "human" || blk.Reason != hostDispatchReasonCapped || blk.HostDispatch == nil || blk.HostDispatch.RefusalCode != hdRefuseCapDaily {
		t.Fatalf("awaiting = %+v (host_dispatch %+v); want human/host_dispatch_capped with refusal_code %s", blk, blk.HostDispatch, hdRefuseCapDaily)
	}
	reset := time.Date(lh.clock.Year(), lh.clock.Month(), lh.clock.Day(), 0, 0, 0, 0, time.UTC).Add(24 * time.Hour).Format(time.RFC3339)
	hdoContainsAll(t, "next_step", blk.NextStep, "--daily-cap 1", reset, "fishhawk_dispatch_stage")
	hdoContainsNone(t, "next_step", blk.NextStep, "no operator action is needed")
}

// --- #5266: item-start claim refusals, abandoned runs and lost responses ---

// itemStartErrEnvelope renders the backend error envelope for the fake
// item-start route.
func itemStartErrEnvelope(t *testing.T, code, message string, details map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"error": map[string]any{
		"code": code, "message": message, "details": details, "error_ref": "req-5266",
	}})
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	return string(raw)
}

// startItemAgainst runs the real tool handler against the fake backend's
// item-start route answering status with body, and returns the tool error.
func startItemAgainst(t *testing.T, status int, body string) error {
	t.Helper()
	fb, srv := newFakeBackend(t)
	fb.startCampaignItemRunStatus = status
	fb.startCampaignItemRunErr = body
	r := newResolver(srv, nil)
	_, _, err := r.startCampaignItemRun(context.Background(), nil, StartCampaignItemRunInput{
		CampaignID: uuid.NewString(), IssueRef: "issue:100", WorkflowID: "feature_change",
	})
	if err == nil {
		t.Fatalf("startCampaignItemRun succeeded against a %d answer, want an error", status)
	}
	return err
}

func requireContains(t *testing.T, err error, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("error %q\n  does not contain %q", err.Error(), w)
		}
	}
}

func requireNotContains(t *testing.T, err error, nots ...string) {
	t.Helper()
	for _, n := range nots {
		if strings.Contains(err.Error(), n) {
			t.Errorf("error %q\n  must not contain %q", err.Error(), n)
		}
	}
}

// TestStartCampaignItemRun_TransportTimeout_ReportsUnknownOutcome: a backend
// slower than the item-start client is a lost response, so the start may have
// landed; the error says so and names the status read.
func TestStartCampaignItemRun_TransportTimeout_ReportsUnknownOutcome(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(func() { close(release); stub.Close() })
	r := &runResolver{api: newAPIClient(config{backendURL: stub.URL, apiToken: "t"}), getenv: envFuncFromMap(nil)}
	r.api.httpCampaignItemStart = &http.Client{Timeout: 50 * time.Millisecond}
	_, _, err := r.startCampaignItemRun(context.Background(), nil, StartCampaignItemRunInput{
		CampaignID: uuid.NewString(), IssueRef: "issue:100", WorkflowID: "feature_change",
	})
	if err == nil {
		t.Fatal("startCampaignItemRun succeeded against a stalled backend")
	}
	requireContains(t, err, "outcome unknown", "may already exist", "item_not_eligible", "fishhawk_get_campaign_status", "fishhawk_list_runs")
}

// TestStartCampaignItemRun_Unmapped5xx_ReportsUnknownOutcome: a 5xx the switch
// does not map (and that names no abandoned run) is not definitive.
func TestStartCampaignItemRun_Unmapped5xx_ReportsUnknownOutcome(t *testing.T) {
	t.Parallel()
	err := startItemAgainst(t, http.StatusInternalServerError,
		itemStartErrEnvelope(t, "internal_error", "something broke", map[string]any{"item_id": uuid.NewString()}))
	requireContains(t, err, "outcome unknown", "fishhawk_get_campaign_status", "fishhawk_list_runs")
}

// TestStartCampaignItemRun_UndecodableSuccessBody_ReportsUnknownOutcome: a 201
// whose body cannot be decoded means the start likely LANDED; the caller is
// told to read the status, never that it failed.
func TestStartCampaignItemRun_UndecodableSuccessBody_ReportsUnknownOutcome(t *testing.T) {
	t.Parallel()
	err := startItemAgainst(t, http.StatusCreated, "{not json")
	requireContains(t, err, "outcome unknown", "decode response", "fishhawk_get_campaign_status")
}

// TestStartCampaignItemRun_RunStartIncomplete_Cancelled_NamesRunAndSaysRestartable.
func TestStartCampaignItemRun_RunStartIncomplete_Cancelled_NamesRunAndSaysRestartable(t *testing.T) {
	t.Parallel()
	runID := uuid.NewString()
	err := startItemAgainst(t, http.StatusInternalServerError, itemStartErrEnvelope(t, "campaign_run_start_incomplete",
		"the backend minted a run for the campaign item but could not create its stages; the run was not linked to the item",
		map[string]any{"run_id": runID, "issue_ref": "issue:100", "cancelled_run_id": runID}))
	requireContains(t, err, "campaign_run_start_incomplete", runID, "cancelled it", "can be started again", "fishhawk_get_campaign_status")
	requireNotContains(t, err, "outcome unknown", "still live")
}

// TestStartCampaignItemRun_RunStartIncomplete_CancelFailed_NamesLiveRunAndCancelRun.
func TestStartCampaignItemRun_RunStartIncomplete_CancelFailed_NamesLiveRunAndCancelRun(t *testing.T) {
	t.Parallel()
	runID := uuid.NewString()
	err := startItemAgainst(t, http.StatusInternalServerError, itemStartErrEnvelope(t, "campaign_run_start_incomplete",
		"the backend minted a run for the campaign item but could not create its stages; the run was not linked to the item",
		map[string]any{"run_id": runID, "issue_ref": "issue:100", "cancel_failed_run_id": runID}))
	requireContains(t, err, "campaign_run_start_incomplete", runID, "still live", "fishhawk_cancel_run", "fishhawk_get_campaign_status")
	requireNotContains(t, err, "cancelled it", "can be started again", "outcome unknown")
}

// TestStartCampaignItemRun_RunStartFailed502_StaysDefinitive: a 502 is a
// pre-mint failure (nothing was minted), so the mapped case wins over the
// >=500 outcome-unknown branch.
func TestStartCampaignItemRun_RunStartFailed502_StaysDefinitive(t *testing.T) {
	t.Parallel()
	err := startItemAgainst(t, http.StatusBadGateway, itemStartErrEnvelope(t, "campaign_run_start_failed",
		"could not start a run for the campaign item", map[string]any{"issue_ref": "issue:100"}))
	requireContains(t, err, "campaign_run_start_failed", "workflow_id exists")
	requireNotContains(t, err, "outcome unknown")
}

// TestStartCampaignItemRun_StartInProgress409_SaysDoNotRetry: another
// starter's live claim holds the item; this call minted nothing.
func TestStartCampaignItemRun_StartInProgress409_SaysDoNotRetry(t *testing.T) {
	t.Parallel()
	err := startItemAgainst(t, http.StatusConflict, itemStartErrEnvelope(t, "item_not_eligible",
		"another start of this item is in progress; poll fishhawk_get_campaign_status for its run_id instead of retrying",
		map[string]any{"campaign_id": uuid.NewString(), "issue_ref": "issue:100", "item_state": "pending",
			"start_in_progress": true, "claim_starter": "campaign_driver", "claim_expires_at": "2026-11-21T12:10:00Z"}))
	requireContains(t, err, "in progress", "campaign_driver", "minted nothing", "Do not retry", "fishhawk_get_campaign_status", "carries a run_id")
	requireNotContains(t, err, "start the ref its next_action names")
}

// TestStartCampaignItemRun_ClaimBudgetShort409_SaysNothingMinted: this
// start's OWN claim was too short to start under (X4), so it is not "another
// starter" and the item may be started again after a status read.
func TestStartCampaignItemRun_ClaimBudgetShort409_SaysNothingMinted(t *testing.T) {
	t.Parallel()
	err := startItemAgainst(t, http.StatusConflict, itemStartErrEnvelope(t, "item_not_eligible",
		"this start's item claim no longer covers the start and cleanup budgets, so no run was minted",
		map[string]any{"campaign_id": uuid.NewString(), "issue_ref": "issue:100", "item_state": "pending",
			"start_in_progress": true, "claim_starter": "operator", "claim_expires_at": "2026-11-21T12:10:00Z", "claim_budget_short": true}))
	requireContains(t, err, "own item claim", "no run was minted", "fishhawk_get_campaign_status")
	requireNotContains(t, err, "Do not retry", "another start of this item")
}

// TestStartCampaignItemRun_AlreadyLinked409_NamesRun: the item already carries
// a run (X3), so the error names it to drive rather than the generic DAG text.
func TestStartCampaignItemRun_AlreadyLinked409_NamesRun(t *testing.T) {
	t.Parallel()
	runID := uuid.NewString()
	err := startItemAgainst(t, http.StatusConflict, itemStartErrEnvelope(t, "item_not_eligible",
		"item is running", map[string]any{"campaign_id": uuid.NewString(), "issue_ref": "issue:100", "item_state": "running", "run_id": runID}))
	requireContains(t, err, "already linked to run "+runID, "drive that run")
	requireNotContains(t, err, "start the ref its next_action names", "cancel")
}

// TestStartCampaignItemRun_PlainNotEligible409_KeepsDAGText: a refusal with no
// claim keys keeps the pre-#5266 text.
func TestStartCampaignItemRun_PlainNotEligible409_KeepsDAGText(t *testing.T) {
	t.Parallel()
	err := startItemAgainst(t, http.StatusConflict, itemStartErrEnvelope(t, "item_not_eligible",
		"blocked on issue:99", map[string]any{"campaign_id": uuid.NewString(), "issue_ref": "issue:100", "item_state": "pending"}))
	requireContains(t, err, "item_not_eligible: blocked on issue:99", "start the ref its next_action names")
}

// TestStartCampaignItemRun_ClaimLost409_Cancelled_SaysCancelled.
func TestStartCampaignItemRun_ClaimLost409_Cancelled_SaysCancelled(t *testing.T) {
	t.Parallel()
	minted, winner := uuid.NewString(), uuid.NewString()
	err := startItemAgainst(t, http.StatusConflict, itemStartErrEnvelope(t, "item_not_eligible",
		"another starter won this campaign item while this start was minting; the run this call minted was abandoned",
		map[string]any{"campaign_id": uuid.NewString(), "issue_ref": "issue:100", "claim_lost": true, "cancelled_run_id": minted, "run_id": winner}))
	requireContains(t, err, "minted run "+minted, "cancelled run "+minted, "linked to run "+winner)
	requireNotContains(t, err, "still live", "fishhawk_cancel_run")
}

// TestStartCampaignItemRun_ClaimLost409_CancelFailed_NeverSaysCancelled: the
// cancel failed, so the error must never claim the run was cancelled.
func TestStartCampaignItemRun_ClaimLost409_CancelFailed_NeverSaysCancelled(t *testing.T) {
	t.Parallel()
	minted := uuid.NewString()
	err := startItemAgainst(t, http.StatusConflict, itemStartErrEnvelope(t, "item_not_eligible",
		"another starter won this campaign item while this start was minting; the run this call minted was abandoned",
		map[string]any{"campaign_id": uuid.NewString(), "issue_ref": "issue:100", "claim_lost": true, "cancel_failed_run_id": minted}))
	requireContains(t, err, "minted run "+minted, "still live", "fishhawk_cancel_run")
	requireNotContains(t, err, "cancelled")
}

// TestStartCampaignItemRun_AbandonedOn500_NamesTheRunsOutcome: a link or
// transition failure is an unmapped code that still names its abandoned run,
// so the outcome is definitive, not unknown.
func TestStartCampaignItemRun_AbandonedOn500_NamesTheRunsOutcome(t *testing.T) {
	t.Parallel()
	minted := uuid.NewString()
	err := startItemAgainst(t, http.StatusInternalServerError, itemStartErrEnvelope(t, "internal_error",
		"link campaign item to run failed", map[string]any{"item_id": uuid.NewString(), "run_id": minted, "cancelled_run_id": minted}))
	requireContains(t, err, "internal_error", "cancelled run "+minted, "fishhawk_get_campaign_status")
	requireNotContains(t, err, "outcome unknown")
}

// TestStartCampaignItemRun_RunTokenForbidden_Mapped: X2 refuses every
// run-bound subject on the item start.
func TestStartCampaignItemRun_RunTokenForbidden_Mapped(t *testing.T) {
	t.Parallel()
	err := startItemAgainst(t, http.StatusForbidden, itemStartErrEnvelope(t, "run_token_forbidden",
		"a run-bound agent token may not start a campaign item run", nil))
	requireContains(t, err, "run_token_forbidden", "operator action", "operator token")
	requireNotContains(t, err, "outcome unknown")
}

// TestStartCampaignItemRun_AutoDispatchInput_ReachesTheRequest: the tool
// input's auto_dispatch reaches the POST body; omitted, it stays false.
func TestStartCampaignItemRun_AutoDispatchInput_ReachesTheRequest(t *testing.T) {
	t.Parallel()
	for _, flag := range []bool{true, false} {
		fb, srv := newFakeBackend(t)
		r := newResolver(srv, nil)
		if _, _, err := r.startCampaignItemRun(context.Background(), nil, StartCampaignItemRunInput{
			CampaignID: uuid.NewString(), IssueRef: "issue:1", WorkflowID: "feature_change", AutoDispatch: flag,
		}); err != nil {
			t.Fatalf("startCampaignItemRun(auto_dispatch=%v): %v", flag, err)
		}
		if fb.startCampaignItemRunBody.AutoDispatch != flag {
			t.Errorf("POST body auto_dispatch = %v, want %v", fb.startCampaignItemRunBody.AutoDispatch, flag)
		}
	}
}

// itemStartFullPathSpec is a minimal valid workflow spec the GitHub stub
// serves to the item start's GetWorkflowSpec.
const itemStartFullPathSpec = `version: "0.5"
workflows:
  feature_change:
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
        produces:
          - artifact: plan
            schema: standard_v1
      - id: implement
        type: implement
        executor:
          agent: claude-code
        produces:
          - artifact: pull_request
`

type itemStartFullPathTokens struct{}

func (itemStartFullPathTokens) Token(context.Context, int64) (string, error) { return "ghs_t", nil }

// itemStartFullPath is the T6 rig (#5266): server.New behind httptest over
// pgtest campaign and run repos and a local GitHub API stub behind a real
// githubclient.Client, driven by the REAL newAPIClient.
type itemStartFullPath struct {
	campaigns campaign.Repository
	runs      runpkg.Repository
	r         *runResolver
}

func newItemStartFullPath(t *testing.T) *itemStartFullPath {
	t.Helper()
	pool := pgtest.NewPool(t)
	f := &itemStartFullPath{campaigns: campaign.NewPostgresRepository(pool), runs: runpkg.NewPostgresRepository(pool)}
	specJSON := `{"path":".fishhawk/workflows.yaml","sha":"spec_sha","content":"` +
		base64.StdEncoding.EncodeToString([]byte(itemStartFullPathSpec)) + `","encoding":"base64","type":"file"}`
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/{owner}/{repo}/installation", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"id":12345,"app_id":1}`)
	})
	mux.HandleFunc("GET /repos/{owner}/{repo}/contents/", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, specJSON)
	})
	mux.HandleFunc("GET /repos/{owner}/{repo}/issues/{number}/comments", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `[]`)
	})
	mux.HandleFunc("GET /repos/{owner}/{repo}/issues/{number}", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"number":100,"title":"Campaign item","body":"body","state":"open"}`)
	})
	gh := httptest.NewServer(mux)
	t.Cleanup(gh.Close)

	const bearer = "fhk_item_start_full_path"
	tokRepo := &stubMCPAPITokens{tok: &apitoken.Token{
		ID: uuid.New(), Subject: "github:op", Scopes: []string{"write:campaigns", "read:campaigns", "read:runs"}, PlainText: bearer,
	}}
	s := server.New(server.Config{
		CampaignRepo: f.campaigns, RunRepo: f.runs, APITokenRepo: tokRepo,
		GitHub: &githubclient.Client{
			BaseURL: gh.URL, Tokens: itemStartFullPathTokens{},
			HTTP:   &http.Client{Timeout: 5 * time.Second},
			AppJWT: func() (string, error) { return "gha_app_jwt", nil },
		},
	})
	httpSrv := httptest.NewServer(s.Handler())
	t.Cleanup(httpSrv.Close)
	f.r = &runResolver{api: newAPIClient(config{backendURL: httpSrv.URL, apiToken: bearer}), getenv: envFuncFromMap(nil)}
	return f
}

// seed creates a running campaign bound to a local absolute checkout with
// one pending item, through the pg repository.
func (f *itemStartFullPath) seed(t *testing.T) (*campaign.Campaign, *campaign.Item) {
	t.Helper()
	ctx := context.Background()
	c, err := f.campaigns.CreateCampaign(ctx, campaign.CreateCampaignParams{
		Repo: "kuhlman-labs/fishhawk", EpicRef: "issue:99", WorkingDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("create campaign: %v", err)
	}
	item, err := f.campaigns.CreateCampaignItem(ctx, campaign.CreateCampaignItemParams{CampaignID: c.ID, IssueRef: "issue:100"})
	if err != nil {
		t.Fatalf("create item: %v", err)
	}
	if c, err = f.campaigns.TransitionCampaign(ctx, c.ID, campaign.StateRunning); err != nil {
		t.Fatalf("campaign->running: %v", err)
	}
	return c, item
}

// TestStartCampaignItemRun_FullPath_AutoDispatchReachesPersistedRunAndStatus
// (T6) crosses the MCP tool input -> the real client serialization -> the real
// handler -> the pg run row's AutoDispatch -> GET /status awaiting. A second
// start of the started item crosses the eligibility gate (X3) and must name
// the linked run.
func TestStartCampaignItemRun_FullPath_AutoDispatchReachesPersistedRunAndStatus(t *testing.T) {
	f := newItemStartFullPath(t)
	for _, tc := range []struct {
		name       string
		flag       bool
		wantKind   string
		wantReason string
	}{
		{"auto_dispatch true", true, "host_dispatcher", "host_dispatch"},
		{"auto_dispatch omitted", false, "human", "operator_dispatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			c, _ := f.seed(t)
			_, out, err := f.r.startCampaignItemRun(ctx, nil, StartCampaignItemRunInput{
				CampaignID: c.ID.String(), IssueRef: "issue:100", WorkflowID: "feature_change", AutoDispatch: tc.flag,
			})
			if err != nil {
				t.Fatalf("startCampaignItemRun through the real server: %v", err)
			}
			if out.Run.AutoDispatch != tc.flag || out.Run.RunnerKind != "local" {
				t.Fatalf("tool output run auto_dispatch/runner_kind = %v/%q, want %v/local", out.Run.AutoDispatch, out.Run.RunnerKind, tc.flag)
			}
			runID, err := uuid.Parse(out.Run.ID)
			if err != nil {
				t.Fatalf("run id %q: %v", out.Run.ID, err)
			}
			persisted, err := f.runs.GetRun(ctx, runID)
			if err != nil {
				t.Fatalf("GetRun: %v", err)
			}
			if persisted.AutoDispatch != tc.flag {
				t.Fatalf("persisted run AutoDispatch = %v, want %v", persisted.AutoDispatch, tc.flag)
			}
			_, st, err := f.r.getCampaignStatus(ctx, nil, GetCampaignStatusInput{CampaignID: c.ID.String()})
			if err != nil {
				t.Fatalf("getCampaignStatus: %v", err)
			}
			if len(st.Items) != 1 || st.Items[0].RunID != out.Run.ID {
				t.Fatalf("status items = %+v, want the one item linked to %s", st.Items, out.Run.ID)
			}
			blk := st.Items[0].Awaiting
			if blk == nil || blk.Kind != tc.wantKind || blk.Reason != tc.wantReason {
				t.Fatalf("awaiting = %+v, want %s/%s", blk, tc.wantKind, tc.wantReason)
			}

			// X3: the started item is refused at the eligibility gate, and the
			// 409 names its linked run across the real wire.
			_, _, err = f.r.startCampaignItemRun(ctx, nil, StartCampaignItemRunInput{
				CampaignID: c.ID.String(), IssueRef: "issue:100", WorkflowID: "feature_change",
			})
			if err == nil {
				t.Fatal("second start of a running item succeeded")
			}
			requireContains(t, err, "item_not_eligible", "already linked to run "+out.Run.ID)
		})
	}
}

// TestStartCampaignItemRun_FullPath_ClaimHeld_ReportsStartInProgress seeds a
// live driver claim through the pg repository: the real handler refuses
// before minting, and the tool error, crossing the real client and renderer,
// says another start is in progress and names the status read. It pins the
// 409 detail keys across the wire.
func TestStartCampaignItemRun_FullPath_ClaimHeld_ReportsStartInProgress(t *testing.T) {
	f := newItemStartFullPath(t)
	ctx := context.Background()
	c, item := f.seed(t)
	if _, err := f.campaigns.ClaimCampaignItemStart(ctx, campaign.ClaimCampaignItemStartParams{
		ItemID: item.ID, Starter: campaign.StarterCampaignDriver, Clock: func() time.Time { return time.Now().UTC() },
	}); err != nil {
		t.Fatalf("seed driver claim: %v", err)
	}
	_, _, err := f.r.startCampaignItemRun(ctx, nil, StartCampaignItemRunInput{
		CampaignID: c.ID.String(), IssueRef: "issue:100", WorkflowID: "feature_change",
	})
	if err == nil {
		t.Fatal("start under a live driver claim succeeded")
	}
	requireContains(t, err, "another start of this item is in progress", "campaign_driver", "Do not retry", "fishhawk_get_campaign_status")
	runs, err := f.runs.ListRuns(ctx, runpkg.ListRunsFilter{Repo: "kuhlman-labs/fishhawk", Limit: 10})
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	if len(runs) != 0 {
		t.Fatalf("runs minted under a held claim = %d, want 0", len(runs))
	}
}

// TestStartCampaignItemRun_Unmapped4xx_StaysDefinitive: an unmapped 4xx is a
// refusal the backend decided before minting, so it is never outcome unknown.
func TestStartCampaignItemRun_Unmapped4xx_StaysDefinitive(t *testing.T) {
	t.Parallel()
	err := startItemAgainst(t, http.StatusBadRequest, itemStartErrEnvelope(t, "validation_failed",
		"workflow_id is required", map[string]any{"field": "workflow_id"}))
	requireContains(t, err, "validation_failed", "workflow_id is required")
	requireNotContains(t, err, "outcome unknown")
}

// --- fishhawk_drop_campaign_dependencies (E86.95 / #4512) ---

// dropDepsOKBody is a drop 200: the item released from its external blocker.
const dropDepsOKBody = `{"campaign":{"id":"%s","state":"running"},"item":{"id":"%s","issue_ref":"issue:20","depends_on":["issue:10"],"state":"pending","created_at":"2026-12-04T00:00:00Z","updated_at":"2026-12-04T00:00:00Z"},"dropped":[{"ref":"issue:999","shape":"external"},{"ref":"issue:11","shape":"cancelled_member","target_state":"cancelled"}],"eligibility":"blocked","remaining_blockers":["issue:10"]}`

// TestDropCampaignDependenciesTool_RoundTrip: every input maps onto the
// request body (exactly the backend's three keys), and the 200 decodes into
// the dropped edges, the eligibility, the remaining blockers and a next_step
// naming them; an eligible item's next_step names the start verb.
func TestDropCampaignDependenciesTool_RoundTrip(t *testing.T) {
	id, itemID := uuid.New(), uuid.NewString()
	srv, got, path := appendBackend(t, http.StatusOK, fmt.Sprintf(dropDepsOKBody, id, itemID))
	r := newResolver(srv, nil)
	_, out, err := r.dropCampaignDependencies(context.Background(), nil, dropCampaignDependenciesInput{
		CampaignID: id.String(), Item: "#20", Refs: []string{"999", "issue:11"}, Reason: "blocker abandoned",
	})
	if err != nil {
		t.Fatalf("dropCampaignDependencies: %v", err)
	}
	if *path != "POST /v0/campaigns/"+id.String()+"/drop-dependencies" {
		t.Errorf("path = %q", *path)
	}
	if len(*got) != 3 || (*got)["item"] != "#20" || (*got)["reason"] != "blocker abandoned" {
		t.Errorf("body = %v, want exactly item, refs, reason", *got)
	}
	if refs, _ := (*got)["refs"].([]any); len(refs) != 2 || refs[0] != "999" || refs[1] != "issue:11" {
		t.Errorf("body refs = %v", (*got)["refs"])
	}
	if out.Item.IssueRef != "issue:20" || len(out.Item.DependsOn) != 1 {
		t.Errorf("item = %+v", out.Item)
	}
	if len(out.Dropped) != 2 || out.Dropped[0].Shape != "external" || out.Dropped[0].TargetState != "" ||
		out.Dropped[1].Shape != "cancelled_member" || out.Dropped[1].TargetState != "cancelled" {
		t.Errorf("dropped = %+v", out.Dropped)
	}
	if out.Eligibility != "blocked" || len(out.RemainingBlockers) != 1 || out.RemainingBlockers[0] != "issue:10" {
		t.Errorf("eligibility = %q remaining = %v", out.Eligibility, out.RemainingBlockers)
	}
	if !strings.Contains(out.NextStep, "still blocked by issue:10") {
		t.Errorf("next_step %q does not name the remaining blocker", out.NextStep)
	}

	// No reason → the key is omitted; an eligible item's next_step names the
	// start verb, and absent arrays re-emit as [].
	srv2, got2, _ := appendBackend(t, http.StatusOK, `{"campaign":{"id":"`+id.String()+`"},"item":{"id":"`+itemID+`","issue_ref":"issue:20","depends_on":[],"state":"pending"},"eligibility":"eligible"}`)
	_, out2, err := newResolver(srv2, nil).dropCampaignDependencies(context.Background(), nil, dropCampaignDependenciesInput{CampaignID: id.String(), Item: "20", Refs: []string{"999"}})
	if err != nil {
		t.Fatalf("dropCampaignDependencies (eligible): %v", err)
	}
	if _, ok := (*got2)["reason"]; ok || len(*got2) != 2 {
		t.Errorf("body = %v, want item and refs only (reason omitted)", *got2)
	}
	if !strings.Contains(out2.NextStep, "fishhawk_start_campaign_item_run") || out2.Dropped == nil || out2.RemainingBlockers == nil {
		t.Errorf("eligible output = %+v", out2)
	}
	for _, tc := range []struct{ elig, want string }{
		{"human_led", "human-led"},
		{"running", "issue:20 is running"},
	} {
		if got := dropCampaignDependenciesNextStep("issue:20", tc.elig, nil); !strings.Contains(got, tc.want) {
			t.Errorf("next_step(%s) = %q, want %q", tc.elig, got, tc.want)
		}
	}
}

// TestDropCampaignDependenciesTool_LocalValidation: a non-UUID campaign_id, a
// blank item, and refs outside 1..50 are refused BEFORE the HTTP hop. The fake
// backend ACCEPTS any body and counts requests, so a missing local bound would
// reach it; exactly 1 and exactly 50 refs do reach it.
func TestDropCampaignDependenciesTool_LocalValidation(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"campaign":{},"item":{"issue_ref":"issue:20"},"dropped":[],"eligibility":"eligible","remaining_blockers":[]}`)
	}))
	t.Cleanup(srv.Close)
	r := newResolver(srv, nil)
	refs := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("issue:%d", 1000+i)
		}
		return out
	}
	for _, tc := range []struct {
		name string
		in   dropCampaignDependenciesInput
		want string
	}{
		{"bad uuid", dropCampaignDependenciesInput{CampaignID: "nope", Item: "20", Refs: refs(1)}, "not a valid UUID"},
		{"blank item", dropCampaignDependenciesInput{CampaignID: uuid.NewString(), Item: "  ", Refs: refs(1)}, "item is required"},
		{"zero refs", dropCampaignDependenciesInput{CampaignID: uuid.NewString(), Item: "20"}, "between 1 and 50"},
		{"51 refs", dropCampaignDependenciesInput{CampaignID: uuid.NewString(), Item: "20", Refs: refs(51)}, "between 1 and 50"},
	} {
		if _, _, err := r.dropCampaignDependencies(context.Background(), nil, tc.in); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("a local refusal dialed the backend %d time(s)", n)
	}
	for _, n := range []int{1, 50} {
		if _, _, err := r.dropCampaignDependencies(context.Background(), nil, dropCampaignDependenciesInput{CampaignID: uuid.NewString(), Item: "20", Refs: refs(n)}); err != nil {
			t.Errorf("%d refs: err = %v, want admitted", n, err)
		}
	}
	if n := hits.Load(); n != 2 {
		t.Errorf("backend hits = %d, want 2 (the 1-ref and 50-ref calls)", n)
	}
}

// TestDropCampaignDependenciesTool_RemedyPerRefusal: every code in the backend
// drop error map (and the run-bound refusal) maps to an operator move naming
// the specifics from details, and the free-text reason is never echoed into a
// remedy.
func TestDropCampaignDependenciesTool_RemedyPerRefusal(t *testing.T) {
	for _, tc := range []struct {
		status    int
		code      string
		details   string
		wantParts []string
	}{
		{503, "campaign_audit_unavailable", `{}`, []string{"nothing was dropped", "retry"}},
		{409, "campaign_item_started", `{"state":"running","linked":true}`, []string{"state running", "linked run true"}},
		{422, "campaign_dependency_not_held", `{"refs":["issue:7"],"depends_on":["issue:5","issue:6"]}`, []string{"issue:7", "issue:5, issue:6", "fishhawk_get_campaign_status"}},
		{409, "campaign_dependency_drop_unsafe", `{"targets":[{"ref":"issue:5","state":"pending"},{"ref":"issue:6","state":"succeeded"}]}`, []string{"issue:5 (pending), issue:6 (succeeded)", "no override", "cancel it first"}},
		{404, "campaign_not_found", `{}`, []string{"fishhawk_start_campaign"}},
		{404, "campaign_item_not_found", `{"issue_ref":"issue:20"}`, []string{"no such item", "fishhawk_get_campaign_status"}},
		{409, "campaign_terminal", `{"state":"cancelled"}`, []string{"terminal", "nothing to release"}},
		{422, "campaign_item_ref_invalid", `{}`, []string{"issue:N"}},
		{400, "validation_failed", `{"field":"refs"}`, []string{"1..50 distinct refs", "1000 bytes"}},
		{403, "run_token_forbidden", `{}`, []string{"operator token", "write:campaigns"}},
		{500, "internal_error", `{}`, []string{"unexpected", "still holds the ref"}},
	} {
		srv, _, _ := appendBackend(t, tc.status, `{"error":{"code":"`+tc.code+`","message":"m","details":`+tc.details+`}}`)
		_, _, err := newResolver(srv, nil).dropCampaignDependencies(context.Background(), nil, dropCampaignDependenciesInput{
			CampaignID: uuid.NewString(), Item: "20", Refs: []string{"999"}, Reason: "SECRET-REASON-TEXT",
		})
		if err == nil {
			t.Fatalf("%s: err = nil", tc.code)
		}
		for _, want := range append([]string{tc.code}, tc.wantParts...) {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: err %q missing %q", tc.code, err.Error(), want)
			}
		}
		if strings.Contains(err.Error(), "SECRET-REASON-TEXT") {
			t.Errorf("%s: the free-text reason leaked into the error: %q", tc.code, err.Error())
		}
	}
	// An unmapped code passes through the generic wrap with no remedy, and
	// malformed details render as "?".
	srv, _, _ := appendBackend(t, 403, `{"error":{"code":"insufficient_scope","message":"needs write:campaigns"}}`)
	if _, _, err := newResolver(srv, nil).dropCampaignDependencies(context.Background(), nil, dropCampaignDependenciesInput{CampaignID: uuid.NewString(), Item: "20", Refs: []string{"999"}}); err == nil || !strings.HasPrefix(err.Error(), "drop campaign dependencies:") {
		t.Errorf("unmapped err = %v, want the generic wrap", err)
	}
	if got := formatUnsafeDropTargets("x"); got != "?" {
		t.Errorf("formatUnsafeDropTargets malformed = %q, want ?", got)
	}
	if got := formatUnsafeDropTargets([]any{"x", map[string]any{"ref": "issue:5"}}); got != "?, issue:5 (?)" {
		t.Errorf("formatUnsafeDropTargets partial = %q", got)
	}
}
