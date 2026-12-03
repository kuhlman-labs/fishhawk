package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge/stub"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

func TestHandleHealth(t *testing.T) {
	s := New(Config{})
	rec := httptest.NewRecorder()
	s.handleHealth(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json" {
		t.Errorf("content-type = %q, want application/json", got)
	}

	var body healthResponse
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Status != "ok" {
		t.Errorf("status field = %q, want ok", body.Status)
	}
	if body.Version == "" {
		t.Error("version field must not be empty")
	}
	if body.GitSHA == "" {
		t.Error("git_sha field must not be empty")
	}
	if body.MinRunnerVersion == "" {
		t.Error("min_runner_version field must not be empty")
	}
	if len(body.Schemas) == 0 {
		t.Error("schemas field must not be empty")
	}
	if body.Schemas["plan-standard-v1"] == "" {
		t.Error("schemas[plan-standard-v1] must not be empty")
	}
	if body.Schemas["workflow-v0"] == "" {
		t.Error("schemas[workflow-v0] must not be empty")
	}
	if body.Schemas["workflow-v1"] == "" {
		t.Error("schemas[workflow-v1] must not be empty")
	}
	// workflow-v2 (ADR-067 / #2213) exercises the full cross-boundary
	// seam: schema file -> go:embed -> embeddedSchemas table ->
	// computeSchemaHashes -> EmbeddedSchemaHashV2() -> handleHealth JSON.
	// It must be present, non-empty, and distinct from the v0 and v1
	// hashes (a forgotten embed directive or mistyped map key would
	// otherwise pass every unit test).
	if body.Schemas["workflow-v2"] == "" {
		t.Error("schemas[workflow-v2] must not be empty")
	}
	if v2 := body.Schemas["workflow-v2"]; v2 == body.Schemas["workflow-v0"] || v2 == body.Schemas["workflow-v1"] {
		t.Errorf("schemas[workflow-v2] = %q must differ from the v0 and v1 hashes", v2)
	}
	// grooming-report-v1 (ADR-065 §3 / #2235) is advertised per the AGENTS.md
	// schema-change checklist step 3, so a runner writing grooming reports can
	// detect drift against the backend that validates them. Assert the exact
	// value, not merely non-emptiness: a mistyped map key or a hash computed
	// over the wrong embedded file would otherwise pass.
	if got, want := body.Schemas["grooming-report-v1"], plan.EmbeddedGroomingReportSchemaHash(); got != want {
		t.Errorf("schemas[grooming-report-v1] = %q, want %q", got, want)
	}
	if body.Schemas["grooming-report-v1"] == body.Schemas["plan-standard-v1"] {
		t.Error("schemas[grooming-report-v1] must differ from the plan schema hash")
	}
	// upkeep-report-v1 (#3921, advertised by #3923): exact value, 64 lowercase
	// hex characters, and distinct from the plan and grooming hashes — a
	// mistyped key or a hash over the wrong embedded file fails here.
	upkeepHash := body.Schemas["upkeep-report-v1"]
	if want := plan.EmbeddedUpkeepReportSchemaHash(); upkeepHash != want {
		t.Errorf("schemas[upkeep-report-v1] = %q, want %q", upkeepHash, want)
	}
	if len(upkeepHash) != 64 || strings.Trim(upkeepHash, "0123456789abcdef") != "" {
		t.Errorf("schemas[upkeep-report-v1] = %q, want 64 lowercase hex characters", upkeepHash)
	}
	if upkeepHash == body.Schemas["grooming-report-v1"] || upkeepHash == body.Schemas["plan-standard-v1"] {
		t.Error("schemas[upkeep-report-v1] must differ from the grooming and plan schema hashes")
	}
	// comms-report-v1 (#4015, advertised by #4016): exact value, 64 lowercase
	// hex characters, and distinct from the plan, grooming and upkeep hashes.
	commsHash := body.Schemas["comms-report-v1"]
	if want := plan.EmbeddedCommsReportSchemaHash(); commsHash != want {
		t.Errorf("schemas[comms-report-v1] = %q, want %q", commsHash, want)
	}
	if len(commsHash) != 64 || strings.Trim(commsHash, "0123456789abcdef") != "" {
		t.Errorf("schemas[comms-report-v1] = %q, want 64 lowercase hex characters", commsHash)
	}
	if commsHash == body.Schemas["plan-standard-v1"] || commsHash == body.Schemas["grooming-report-v1"] || commsHash == upkeepHash {
		t.Error("schemas[comms-report-v1] must differ from the plan, grooming and upkeep schema hashes")
	}

	// Wire-level omission pin (#1018): with no StartNonce configured, the
	// RAW body must not carry the key at all (omitempty), so a pre-nonce
	// scripts/dev — or its degraded rc=2 path — never sees a bogus field.
	if raw := rec.Body.String(); strings.Contains(raw, "start_nonce") {
		t.Errorf("raw body contains start_nonce despite empty Config.StartNonce: %s", raw)
	}
}

// TestHandleHealth_StartNonce pins the exact compact JSON byte shape
// scripts/dev's _nonce_from_healthz_body greps for (#1018). Asserting
// on the raw body (not a struct round-trip) means a JSON-tag rename or
// a switch to indented output breaks this test before it breaks the
// zsh parser on the other side of the seam.
func TestHandleHealth_StartNonce(t *testing.T) {
	s := New(Config{StartNonce: "test-nonce-123"})
	rec := httptest.NewRecorder()
	s.handleHealth(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	raw := rec.Body.String()
	if want := `"start_nonce":"test-nonce-123"`; !strings.Contains(raw, want) {
		t.Errorf("raw body missing %s: %s", want, raw)
	}
}

// TestHandleHealth_ProcessStart pins the #2712 restart boundary on the wire:
// the exact compact JSON byte shape a client greps/decodes, in RFC3339Nano
// UTC, and its OMISSION when the boot marker is zero. The omission branch is
// load-bearing: a caller must be able to tell "no boundary published" (an
// older daemon) from a real instant, because a zero time compares as BEFORE
// every audit entry and would turn every pending review into a false strand.
func TestHandleHealth_ProcessStart(t *testing.T) {
	boot := time.Date(2026, 8, 15, 9, 30, 15, 123456789, time.UTC)
	s := New(Config{ProcessStart: boot})
	rec := httptest.NewRecorder()
	s.handleHealth(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	raw := rec.Body.String()
	want := `"process_start":"` + boot.Format(time.RFC3339Nano) + `"`
	if !strings.Contains(raw, want) {
		t.Errorf("raw body missing %s: %s", want, raw)
	}
	// It round-trips back to the same instant through the client-side parse.
	var body healthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	got, err := time.Parse(time.RFC3339Nano, body.ProcessStart)
	if err != nil {
		t.Fatalf("process_start %q does not parse as RFC3339Nano: %v", body.ProcessStart, err)
	}
	if !got.Equal(boot) {
		t.Errorf("parsed process_start = %v, want %v", got, boot)
	}
	// start_nonce is untouched — process_start is an additive sibling.
	if strings.Contains(raw, `"start_nonce"`) {
		t.Errorf("start_nonce must stay omitted when unset: %s", raw)
	}

	// Zero marker: the key is omitted entirely. New() always stamps a marker,
	// so the zero state is constructed directly.
	zeroSrv := New(Config{})
	zeroSrv.processStart = time.Time{}
	zrec := httptest.NewRecorder()
	zeroSrv.handleHealth(zrec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if strings.Contains(zrec.Body.String(), `"process_start"`) {
		t.Errorf("process_start must be omitted for a zero boot marker: %s", zrec.Body.String())
	}
}

// TestHealth_DevMode_Advertised pins the E72.13 / #3500 dev-mode posture on
// the wire: a daemon with a dev-only surface mounted answers
// /healthz with dev_mode:true (either surface alone suffices).
func TestHealth_DevMode_Advertised(t *testing.T) {
	cases := map[string]Config{
		"fixtures":   {DevFixtures: &fakeDevApplier{}},
		"stub_forge": {DevStubForge: stub.New()},
		"both":       {DevFixtures: &fakeDevApplier{}, DevStubForge: stub.New()},
	}
	for name, cfg := range cases {
		t.Run(name, func(t *testing.T) {
			s := New(cfg)
			rec := httptest.NewRecorder()
			s.handleHealth(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			if !strings.Contains(rec.Body.String(), `"dev_mode":true`) {
				t.Errorf("raw body missing \"dev_mode\":true: %s", rec.Body.String())
			}
			var body healthResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if !body.DevMode {
				t.Errorf("DevMode = false, want true")
			}
		})
	}
}

// TestHealth_Production_OmitsDevMode: with no dev surface the dev_mode key is
// ABSENT from the JSON bytes — a production /healthz stays byte-identical.
func TestHealth_Production_OmitsDevMode(t *testing.T) {
	s := New(Config{})
	rec := httptest.NewRecorder()
	s.handleHealth(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if strings.Contains(rec.Body.String(), `"dev_mode"`) {
		t.Errorf("dev_mode must be omitted on a production daemon: %s", rec.Body.String())
	}
}

// TestMCPRouteRegistered guards the route table: all three method-scoped
// /mcp patterns must reach handleMCP. Driven with a NON-loopback listener so
// the answer is the ladder's 403 — an UNREGISTERED method would instead 404
// with the mux's default not-found body, which is distinguishable from both
// the 403 and the route-off 404 (that one carries route_not_found).
func TestMCPRouteRegistered(t *testing.T) {
	s := New(Config{Addr: "0.0.0.0:8080", MCPServerFactory: testMCPServerFactory})
	for _, m := range []string{http.MethodPost, http.MethodGet, http.MethodDelete} {
		t.Run(m, func(t *testing.T) {
			req := httptest.NewRequest(m, "/mcp", strings.NewReader("{}"))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req)

			if rec.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403 (route reaches handleMCP's ladder):\n%s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), "mcp_route_loopback_only") {
				t.Errorf("body = %s, want mcp_route_loopback_only (handleMCP reached)", rec.Body.String())
			}
		})
	}
}

// TestOAuthASLoopbackGateRouteRegistered guards the route table: with the
// loopback gate on and a public bind, ALL FOUR OAuth patterns must reach
// oauthASEnabled and answer 403 oauth_as_loopback_only. An UNregistered pattern
// would 404 with the mux's default not-found body instead, distinguishable from
// the gate's 403 (#2441).
func TestOAuthASLoopbackGateRouteRegistered(t *testing.T) {
	s := New(Config{
		Addr: "0.0.0.0:8080", OAuthASRequireLoopback: true,
		OAuthASIssuer: testIssuer, OAuthStore: newFakeOAuthStore(), OAuthCIMDFetcher: newCIMDFetcher(newCIMD()),
	})
	patterns := []struct{ method, path string }{
		{http.MethodGet, "/.well-known/oauth-authorization-server"},
		// The RFC 9728 PRM routes (#2391) inherit the same loopback-gate 403 arm:
		// leaving one branch of an existing convention unpinned on brand-new
		// routes is how conventions rot (CONDITION 4).
		{http.MethodGet, "/.well-known/oauth-protected-resource"},
		{http.MethodGet, "/.well-known/oauth-protected-resource/mcp"},
		{http.MethodGet, "/v0/oauth/authorize"},
		{http.MethodPost, "/v0/oauth/authorize"},
		{http.MethodPost, "/v0/oauth/token"},
	}
	for _, p := range patterns {
		t.Run(p.method+" "+p.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(p.method, p.path, nil)
			s.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403 (route reaches oauthASEnabled):\n%s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), "oauth_as_loopback_only") {
				t.Errorf("body = %s, want oauth_as_loopback_only", rec.Body.String())
			}
		})
	}
}

// TestReleaseNotesPreviewRouteRegistered guards the route table: GET
// /v0/releases/notes/preview (#1587) must reach handleReleaseNotesPreview. The
// anonymous request reaches the handler's auth ladder and returns 401 — an
// UNregistered route would instead 404 with a default not-found body, so a 401
// here proves the route is wired in handlers.go. (handleReleaseNotesPreview
// runs the auth ladder BEFORE the nil-dependency guard so an anonymous caller
// gets 401 rather than a 503 that would leak configuration state before
// authentication.)
func TestReleaseNotesPreviewRouteRegistered(t *testing.T) {
	s := New(Config{})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v0/releases/notes/preview?repo=o/n&from=a&to=b", nil)
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 (route reaches handler auth ladder)", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "authentication_required") {
		t.Errorf("body = %s, want authentication_required (handleReleaseNotesPreview reached)", rec.Body.String())
	}
}

// TestAlertTriggerRouteRegistered guards the route table: POST
// /v0/triggers/alert (E35.4 / #1601) must reach handleAlertTrigger. The route
// takes no bearer token, so an ANONYMOUS request passes the middleware and,
// with no alert sources configured, the handler answers 503
// alert_trigger_unconfigured — an unregistered route would 404 (or 405) with
// the mux's default body instead.
func TestAlertTriggerRouteRegistered(t *testing.T) {
	s := New(Config{})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v0/triggers/alert", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (route reaches handleAlertTrigger):\n%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "alert_trigger_unconfigured") {
		t.Errorf("body = %s, want alert_trigger_unconfigured", rec.Body.String())
	}
}

// TestAcceptanceTranscriptRouteRegistered guards the route table: POST
// /v0/runs/{run_id}/acceptance/transcript (E72.5 / #3329) must reach
// handleShipAcceptanceTranscript. With no repositories configured
// requireRunAccount falls through and the handler's dependency guard answers
// 503 acceptance_transcript_upload_unconfigured — an UNregistered route would
// instead 404 with the mux's default body, so the 503 code proves the wiring.
func TestAcceptanceTranscriptRouteRegistered(t *testing.T) {
	s := New(Config{})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost,
		"/v0/runs/"+uuid.New().String()+"/acceptance/transcript?stage_id="+uuid.New().String(),
		strings.NewReader(`{}`))
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (route reaches handleShipAcceptanceTranscript):\n%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "acceptance_transcript_upload_unconfigured") {
		t.Errorf("body = %s, want acceptance_transcript_upload_unconfigured", rec.Body.String())
	}
}

// TestAccessDeniedRouteRegistered guards the route table: GET
// /access-denied (E44.31 / #2467) must reach handleAccessDenied. The route is
// PUBLIC and unauthenticated by design — the operator arriving here has no
// session, because the membership gate refused to create one — so the proof
// is a 200 text/html body carrying the page's own heading. An UNregistered
// route would instead 404 with the mux's default not-found body, which is
// exactly the bug #2467 reports.
func TestAccessDeniedRouteRegistered(t *testing.T) {
	s := New(Config{})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/access-denied", nil)
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (route reaches handleAccessDenied):\n%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("Content-Type = %q, want text/html", ct)
	}
	if !strings.Contains(rec.Body.String(), "<h1>Access denied</h1>") {
		t.Errorf("body = %s, want the access-denied page (handleAccessDenied reached)", rec.Body.String())
	}
}

// TestReleaseNotesPersistRouteRegistered guards the route table: POST
// /v0/releases/notes (#1587) must reach handleReleaseNotesPersist. The
// anonymous request reaches the handler's auth ladder and returns 401 — an
// UNregistered route would instead 404 with a default not-found body, so a 401
// here proves the route is wired in handlers.go. (handleReleaseNotesPersist
// runs the auth ladder BEFORE the nil-dependency guard so an anonymous caller
// gets 401 rather than a 503 that would leak configuration state before
// authentication.)
func TestReleaseNotesPersistRouteRegistered(t *testing.T) {
	s := New(Config{})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v0/releases/notes", strings.NewReader(`{}`))
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 (route reaches handler auth ladder)", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "authentication_required") {
		t.Errorf("body = %s, want authentication_required (handleReleaseNotesPersist reached)", rec.Body.String())
	}
}

// TestReleaseCutRouteRegistered guards the route table: POST /v0/releases/cut
// (#1590) must reach handleReleaseCut. The anonymous request reaches the
// handler's auth ladder and returns 401 — an UNregistered route would instead
// 404 with a default not-found body, so a 401 here proves the route is wired in
// handlers.go. (handleReleaseCut runs the auth ladder BEFORE the nil-dependency
// guard so an anonymous caller gets 401 rather than a 503 that would leak
// configuration state before authentication.)
func TestReleaseCutRouteRegistered(t *testing.T) {
	s := New(Config{})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v0/releases/cut", strings.NewReader(`{}`))
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 (route reaches handler auth ladder)", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "authentication_required") {
		t.Errorf("body = %s, want authentication_required (handleReleaseCut reached)", rec.Body.String())
	}
}

// TestCacheEfficiencyRouteRegistered guards the route table: GET
// /v0/runs/{run_id}/cache-efficiency (#1352) must reach
// handleGetRunCacheEfficiency. With no RunRepo configured the handler
// returns 503 — an UNregistered route would instead 404 with a default
// not-found body, so a 503 here proves the route is wired in handlers.go.
func TestCacheEfficiencyRouteRegistered(t *testing.T) {
	s := New(Config{})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v0/runs/"+"00000000-0000-0000-0000-000000000000"+"/cache-efficiency", nil)
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (route reaches handler with no RunRepo)", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "run_repo_unconfigured") {
		t.Errorf("body = %s, want run_repo_unconfigured (handleGetRunCacheEfficiency reached)", rec.Body.String())
	}
}

// TestCostRouteRegistered guards the route table: GET /v0/runs/{run_id}/cost
// (#1372) must reach handleGetRunCost. With no RunRepo configured the handler
// returns 503 — an UNregistered route would instead 404 with a default
// not-found body, so a 503 here proves the route is wired in handlers.go.
func TestCostRouteRegistered(t *testing.T) {
	s := New(Config{})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v0/runs/"+"00000000-0000-0000-0000-000000000000"+"/cost", nil)
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (route reaches handler with no RunRepo)", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "run_repo_unconfigured") {
		t.Errorf("body = %s, want run_repo_unconfigured (handleGetRunCost reached)", rec.Body.String())
	}
}

// TestLatencyRouteRegistered guards the route table: GET
// /v0/runs/{run_id}/latency (#1702) must reach handleGetRunLatency. With no
// RunRepo configured the handler returns 503 — an UNregistered route would
// instead 404 with a default not-found body, so a 503 here proves the route is
// wired in handlers.go.
func TestLatencyRouteRegistered(t *testing.T) {
	s := New(Config{})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v0/runs/"+"00000000-0000-0000-0000-000000000000"+"/latency", nil)
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (route reaches handler with no RunRepo)", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "run_repo_unconfigured") {
		t.Errorf("body = %s, want run_repo_unconfigured (handleGetRunLatency reached)", rec.Body.String())
	}
}

// TestResumeCampaignRouteRegistered guards the route table: POST
// /v0/campaigns/{campaign_id}/resume (#1446) must reach handleResumeCampaign.
// With no CampaignRepo configured the handler returns 503 — an UNregistered
// route would instead 404 with a default not-found body, so a 503 here proves
// the route is wired in handlers.go. (handleResumeCampaign checks the
// nil-CampaignRepo guard BEFORE the write-scope check precisely so this idiom
// reaches the handler.)
func TestResumeCampaignRouteRegistered(t *testing.T) {
	s := New(Config{})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v0/campaigns/"+"00000000-0000-0000-0000-000000000000"+"/resume", nil)
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (route reaches handler with no CampaignRepo)", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "campaign_repo_unconfigured") {
		t.Errorf("body = %s, want campaign_repo_unconfigured (handleResumeCampaign reached)", rec.Body.String())
	}
}

// TestCancelCampaignRouteRegistered guards the route table: POST
// /v0/campaigns/{campaign_id}/cancel (#2355) must reach handleCancelCampaign.
// With no CampaignRepo configured the handler returns 503 — an UNregistered
// route would instead 404 — so a 503 here proves the route is wired in
// handlers.go. (handleCancelCampaign checks the nil-CampaignRepo guard BEFORE the
// write-scope check precisely so this idiom reaches the handler.)
func TestCancelCampaignRouteRegistered(t *testing.T) {
	s := New(Config{})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v0/campaigns/"+"00000000-0000-0000-0000-000000000000"+"/cancel", nil)
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (route reaches handler with no CampaignRepo)", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "campaign_repo_unconfigured") {
		t.Errorf("body = %s, want campaign_repo_unconfigured (handleCancelCampaign reached)", rec.Body.String())
	}
}

// TestReviveRouteRegistered guards the route table: POST
// /v0/runs/{run_id}/revive (#1915) must reach handleReviveRun through the mux.
// The anonymous request reaches the handler's auth ladder and returns 401 — an
// UNregistered route would instead 404 with a default not-found body, so a 401
// here proves the route is wired in handlers.go. (handleReviveRun runs the auth
// ladder BEFORE the nil-dependency guard, so an anonymous caller gets 401 rather
// than a 503 that would leak configuration state before authentication.) This is
// the only test that exercises the revive registration through the ServeMux;
// revive_test.go's postRevive helper calls s.handleReviveRun directly.
func TestReviveRouteRegistered(t *testing.T) {
	s := New(Config{})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v0/runs/"+"00000000-0000-0000-0000-000000000000"+"/revive", nil)
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 (route reaches handler auth ladder)", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "authentication_required") {
		t.Errorf("body = %s, want authentication_required (handleReviveRun reached)", rec.Body.String())
	}
}

// TestMergeRunRouteRegistered guards the route table: POST
// /v0/runs/{run_id}/merge (E48.7 / #1954) must reach handleMergeRun through the
// mux. The anonymous request reaches the handler's auth ladder and returns 401
// — an UNregistered route would instead 404 with a default not-found body, so a
// 401 here proves the route is wired in handlers.go. (handleMergeRun runs the
// auth ladder BEFORE the nil-dependency guard.) merge_run_test.go's
// postMergeRun helper calls s.handleMergeRun directly.
func TestMergeRunRouteRegistered(t *testing.T) {
	s := New(Config{})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v0/runs/"+"00000000-0000-0000-0000-000000000000"+"/merge", strings.NewReader(`{}`))
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 (route reaches handler auth ladder)", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "authentication_required") {
		t.Errorf("body = %s, want authentication_required (handleMergeRun reached)", rec.Body.String())
	}
}

// TestStartCampaignItemRunRouteRegistered guards the route table: POST
// /v0/campaigns/{campaign_id}/runs (#1481) must reach handleStartCampaignItemRun.
// With no CampaignRepo configured the handler returns 503 — an UNregistered
// route would instead 404 with a default not-found body, so a 503 here proves
// the route is wired in handlers.go. (handleStartCampaignItemRun checks the
// nil-CampaignRepo guard BEFORE the write-scope check precisely so this idiom
// reaches the handler.)
func TestStartCampaignItemRunRouteRegistered(t *testing.T) {
	s := New(Config{})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v0/campaigns/"+"00000000-0000-0000-0000-000000000000"+"/runs", strings.NewReader(`{}`))
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (route reaches handler with no CampaignRepo)", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "campaign_repo_unconfigured") {
		t.Errorf("body = %s, want campaign_repo_unconfigured (handleStartCampaignItemRun reached)", rec.Body.String())
	}
}

// TestWebhookGitLabRouteRegistered guards the route table: POST
// /webhooks/gitlab (E45.6 / #1860) must reach handleWebhookGitLab.
// With no GitLabWebhookSecret configured the handler returns 503 — an
// UNregistered route would instead 404 with the default not-found body,
// so a 503 here proves the route is wired in handlers.go (not only
// reachable via a direct handler call).
func TestWebhookGitLabRouteRegistered(t *testing.T) {
	s := New(Config{})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/webhooks/gitlab", strings.NewReader(`{}`))
	s.Handler().ServeHTTP(rec, req)
	if rec.Code == http.StatusNotFound {
		t.Fatalf("POST /webhooks/gitlab returned 404 — route not registered in handlers.go")
	}
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503 (routed but secret unconfigured)", rec.Code)
	}
}

// TestGitLabLoginRouteRegistered guards the route table: GET
// /v0/auth/gitlab/login (E44.22 / #2109) must reach handleGitLabLogin.
// With no GitLabOAuth configured the handler returns 503 oauth_unconfigured
// — an UNregistered route would 404 with the default not-found body, so a
// 503 here proves the route is wired in handlers.go.
func TestGitLabLoginRouteRegistered(t *testing.T) {
	s := New(Config{})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v0/auth/gitlab/login", nil)
	s.Handler().ServeHTTP(rec, req)
	if rec.Code == http.StatusNotFound {
		t.Fatalf("GET /v0/auth/gitlab/login returned 404 — route not registered in handlers.go")
	}
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503 (routed but GitLab OAuth unconfigured)", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "oauth_unconfigured") {
		t.Errorf("body = %s, want oauth_unconfigured (handleGitLabLogin reached)", rec.Body.String())
	}
}

// TestGitLabCallbackRouteRegistered guards the route table: GET
// /v0/auth/gitlab/callback (E44.22 / #2109) must reach handleGitLabCallback.
// With no GitLabOAuth configured the handler returns 503 oauth_unconfigured —
// an UNregistered route would 404 instead, so a 503 here proves the route is
// wired in handlers.go.
func TestGitLabCallbackRouteRegistered(t *testing.T) {
	s := New(Config{})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v0/auth/gitlab/callback?code=x&state=y", nil)
	s.Handler().ServeHTTP(rec, req)
	if rec.Code == http.StatusNotFound {
		t.Fatalf("GET /v0/auth/gitlab/callback returned 404 — route not registered in handlers.go")
	}
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503 (routed but GitLab OAuth unconfigured)", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "oauth_unconfigured") {
		t.Errorf("body = %s, want oauth_unconfigured (handleGitLabCallback reached)", rec.Body.String())
	}
}

// TestOnboardingStartRouteRegistered guards the route table: GET
// /v0/onboarding/start (ADR-062, E44.7 / #1831) must reach
// handleOnboardingStart THROUGH the region-pin middleware. An anonymous,
// handoff-less request passes straight through the middleware and lands on the
// handler's auth ladder (401) — an UNregistered route would 404 instead.
func TestOnboardingStartRouteRegistered(t *testing.T) {
	s := New(Config{})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v0/onboarding/start?provider=github&account_key=acme", nil)
	s.Handler().ServeHTTP(rec, req)

	if rec.Code == http.StatusNotFound {
		t.Fatalf("GET /v0/onboarding/start returned 404 — route not registered in handlers.go")
	}
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 (route reaches handler auth ladder)", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "authentication_required") {
		t.Errorf("body = %s, want authentication_required (handleOnboardingStart reached)", rec.Body.String())
	}
}

// TestOnboardingStartRouteRefusesSignedHandoffWhenDisabled is the mounted-in-
// production half of the fail-closed contract (approval condition 8): on a
// cell with NO region configured, a request carrying fh_* parameters is
// refused 503 by the middleware ON THE REAL ROUTE — it does not fall through
// to the handler as though the handoff were absent.
func TestOnboardingStartRouteRefusesSignedHandoffWhenDisabled(t *testing.T) {
	s := New(Config{})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet,
		"/v0/onboarding/start?provider=github&account_key=acme&fh_sig=deadbeef", nil)
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (region pin disabled):\n%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "region_pin_disabled") {
		t.Errorf("body = %s, want region_pin_disabled", rec.Body.String())
	}
}

// OAuth AS route registration (ADR-076 slice 3, #2436). An UNCONFIGURED server
// answers the handler's own 503 oauth_as_unconfigured body — distinguishable
// from the mux's default 404 — so a 503 here proves the route is wired.
func TestOAuthASMetadataRouteRegistered(t *testing.T) {
	assertOAuthRouteRegistered(t, http.MethodGet, "/.well-known/oauth-authorization-server")
}

func TestOAuthAuthorizeRouteRegistered(t *testing.T) {
	assertOAuthRouteRegistered(t, http.MethodGet, "/v0/oauth/authorize")
}

func TestOAuthConsentRouteRegistered(t *testing.T) {
	assertOAuthRouteRegistered(t, http.MethodPost, "/v0/oauth/authorize")
}

func TestOAuthTokenRouteRegistered(t *testing.T) {
	assertOAuthRouteRegistered(t, http.MethodPost, "/v0/oauth/token")
}

// RFC 9728 Protected Resource Metadata route registration (#2391, CONDITION 3).
// An UNCONFIGURED server answers the handler's own 503 oauth_as_unconfigured
// body — distinguishable from the mux's default 404 — so a 503 proves the route
// is wired. The suffixed route gates on oauthASEnabled BEFORE the suffix check,
// so it too answers 503 when the AS is disabled.
func TestOAuthPRMRouteRegistered(t *testing.T) {
	assertOAuthRouteRegistered(t, http.MethodGet, "/.well-known/oauth-protected-resource")
}

func TestOAuthPRMSuffixedRouteRegistered(t *testing.T) {
	assertOAuthRouteRegistered(t, http.MethodGet, "/.well-known/oauth-protected-resource/mcp")
}

func assertOAuthRouteRegistered(t *testing.T, method, path string) {
	t.Helper()
	s := New(Config{}) // AS disabled
	req := httptest.NewRequest(method, path, nil)
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("%s %s: status = %d, want 503 (route reaches handler); body=%s", method, path, rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "oauth_as_unconfigured") {
		t.Fatalf("%s %s: body = %s, want oauth_as_unconfigured", method, path, rec.Body.String())
	}
}

// TestBulkWaiveConcernsRouteRegistered guards the route table, following this
// package's per-route convention: drive the pattern through the REAL mux and
// assert it reaches the handler's own auth ladder (401 authentication_required)
// rather than the mux's default 404. It is SELF-PAIRED against a near-miss
// sibling path that is deliberately NOT registered — so the 401-vs-404
// discrimination is demonstrated inside the test rather than assumed, and an
// unregistered route cannot green it.
func TestBulkWaiveConcernsRouteRegistered(t *testing.T) {
	s := New(Config{})
	runID := uuid.New()
	body, _ := json.Marshal(bulkWaiveRequest{ConcernIDs: []string{uuid.NewString()}, Reason: "r"})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v0/runs/"+runID.String()+"/concerns/waive", bytes.NewReader(body))
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 (the route reaches handleBulkWaiveConcerns' auth ladder):\n%s", rec.Code, rec.Body.String())
	}
	if code, _ := bulkWaiveErrorEnvelope(t, rec); code != "authentication_required" {
		t.Errorf("error code = %q, want authentication_required", code)
	}

	// Self-pairing: an UNregistered near-miss under the same prefix must 404, so
	// the assertion above genuinely distinguishes registered from not.
	missRec := httptest.NewRecorder()
	missReq := httptest.NewRequest(http.MethodPost, "/v0/runs/"+runID.String()+"/concerns/waive-all", bytes.NewReader(body))
	s.Handler().ServeHTTP(missRec, missReq)
	if missRec.Code != http.StatusNotFound {
		t.Fatalf("unregistered near-miss path returned %d, want 404 — the discrimination this test relies on does not hold:\n%s",
			missRec.Code, missRec.Body.String())
	}
}

// TestHealth_PushSinksAlwaysPresent pins the #2292 /healthz field shape: with
// no push dispatcher configured, push_sinks is PRESENT and the empty array
// (never omitted, never null), so a client can tell "no sinks" from an older
// daemon that predates the field.
func TestHealth_PushSinksAlwaysPresent(t *testing.T) {
	s := New(Config{})
	rec := httptest.NewRecorder()
	s.handleHealth(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if !strings.Contains(rec.Body.String(), `"push_sinks":[]`) {
		t.Errorf("push_sinks must be [] when no sink is configured: %s", rec.Body.String())
	}
}

// --- ADR-156 merge-window guard paths (#5753) ---
//
// These pin the defensive arms of merge_window.go that the end-to-end window
// tests do not reach: the nil-store and wiring-refusal guards, the barrier
// error mapping, the window-read failure answers on the host-dispatch checks,
// the default forge read's preconditions, the tick's nil-pull-request and
// merged-close arms, and the audit writer's payload and account handling.

// TestMergeWindowBarrierRefusal_Mapping: only a barrier error maps to a
// Transient merge_window_barrier refusal; a typed barrier names the window, a
// bare wrapped sentinel answers the generic reason, anything else answers nil.
func TestMergeWindowBarrierRefusal_Mapping(t *testing.T) {
	if r := mergeWindowBarrierRefusal(nil); r != nil {
		t.Fatalf("nil error = %+v, want nil", r)
	}
	if r := mergeWindowBarrierRefusal(errors.New("deadlock detected")); r != nil {
		t.Fatalf("non-barrier error = %+v, want nil", r)
	}
	bare := mergeWindowBarrierRefusal(fmt.Errorf("start: %w", mergequeue.ErrMergeWindowBarrier))
	if bare == nil || !bare.Transient || !strings.HasPrefix(bare.Reason, mergeWindowReasonBarrier) || strings.Contains(bare.Reason, "pull request #") {
		t.Fatalf("bare sentinel = %+v, want the generic Transient merge_window_barrier reason", bare)
	}
	id := uuid.New()
	typed := mergeWindowBarrierRefusal(fmt.Errorf("start: %w", &mergequeue.MergeWindowBarrierError{
		Window: mergequeue.MergeWindow{ID: id, PRNumber: 41, Repo: "x/y", BaseRef: "main"}}))
	if typed == nil || !typed.Transient || !strings.Contains(typed.Reason, id.String()) || !strings.Contains(typed.Reason, "pull request #41") {
		t.Fatalf("typed barrier = %+v, want a Transient refusal naming window %s and PR #41", typed, id)
	}
}

// TestMergeWindowAuditPayload_ClosedWindowAndExtras: a closed, paged, in-effect
// window carries every optional field, and a caller extra never overrides one
// of the window's own keys.
func TestMergeWindowAuditPayload_ClosedWindowAndExtras(t *testing.T) {
	now := time.Now()
	w := mergequeue.MergeWindow{
		ID: uuid.New(), Repo: "x/y", BaseRef: "main", PRNumber: 7, PRURL: "https://github.com/x/y/pull/7",
		OpenedBy: "github:ops", OpenedAt: now, WaitBound: 30 * time.Minute, OpenBound: 15 * time.Minute,
		EffectiveAt: &now, WaitPagedAt: &now, ClosedAt: &now, CloseReason: mergequeue.WindowClosePRMerged,
		ClosedBy: "github:ops", MergeCommitSHA: "m1",
	}
	p := mergeWindowAuditPayload(w, map[string]any{"repo": "other/repo", "merged_by": "octo"})
	for _, k := range []string{"effective_at", "wait_paged_at", "closed_at", "reason", "closed_by", "merge_commit_sha"} {
		if _, ok := p[k]; !ok {
			t.Fatalf("payload %v lacks %q", p, k)
		}
	}
	if p["repo"] != "x/y" || p["merged_by"] != "octo" || p["wait_bound_seconds"] != int64(1800) {
		t.Fatalf("payload = %v, want the window's own repo kept, the extra added and wait_bound_seconds 1800", p)
	}
	open := mergeWindowAuditPayload(mergequeue.MergeWindow{ID: uuid.New(), OpenedAt: now}, nil)
	for _, k := range []string{"effective_at", "wait_paged_at", "closed_at", "reason"} {
		if _, ok := open[k]; ok {
			t.Fatalf("an open waiting window's payload carries %q: %v", k, open)
		}
	}
}

// TestMergeWindowRecord_RefusesMalformedAccount: a window whose account id is
// not a uuid is refused before anything is appended (the transaction is never
// touched).
func TestMergeWindowRecord_RefusesMalformedAccount(t *testing.T) {
	rec := mergeWindowRecord(CategoryMergeWindowOpened, audit.ActorUser, "github:ops", nil)
	err := rec(context.Background(), nil, mergequeue.MergeWindow{ID: uuid.New(), AccountID: "not-a-uuid"})
	if err == nil || !strings.Contains(err.Error(), "not a uuid") {
		t.Fatalf("record = %v, want the malformed account refused", err)
	}
}

// TestMergeWindowGuards_NoWindowStore: on a server whose queue store keeps no
// windows every guard is a no-op, and the in-effect read and the tick fail
// closed under the wiring refusal.
func TestMergeWindowGuards_NoWindowStore(t *testing.T) {
	ctx := context.Background()
	plain := New(Config{Addr: "127.0.0.1:0"})
	if err := plain.mergeCandidateQueueReturnToPrePass(ctx, uuid.New(), mergeCandidateVerifyTrigger{Cause: mergeCandidateCauseBaseAdvance}); err != nil {
		t.Fatalf("return to place without a window store = %v, want nil", err)
	}
	plain.mergeWindowTakeEffectAfterPump(ctx, mergequeue.Base{Repo: "x/y", BaseRef: "main"})
	if res, err := plain.mergeWindowTryTakeEffect(ctx, uuid.New()); err != nil || res.TookEffect {
		t.Fatalf("take effect without a window store = %+v, %v; want nothing", res, err)
	}
	if plain.refuseMergeWindowPassAfterGrant(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/", nil),
		&run.Run{ID: uuid.New()}, &run.Stage{ID: uuid.New()}, nil, nil) {
		t.Fatal("the post-grant re-check refused with no resolved target")
	}
	if _, err := mergeWindowReadPR(ctx, plain, mergequeue.MergeWindow{}); err == nil || !strings.Contains(err.Error(), "no GitHub forge client") {
		t.Fatalf("default PR read without a forge = %v, want refused", err)
	}
	plain.mergeWindowWiringErr = errors.New("injected wiring refusal")
	if _, err := plain.mergeWindowInEffectFor(ctx, mergequeue.Base{Repo: "x/y", BaseRef: "main"}); err == nil {
		t.Fatal("the in-effect read answered no error under the wiring refusal")
	}
	plain.tickMergeWindows(ctx) // logs the refusal and returns without a store
}

// TestMergeWindowDefaultReadPR_Preconditions: the production forge read
// refuses a window with no recorded installation and one whose repo is not
// owner/name before any forge call.
func TestMergeWindowDefaultReadPR_Preconditions(t *testing.T) {
	f := newMCQFixture(t)
	ctx := context.Background()
	if _, err := mergeWindowReadPR(ctx, f.srv, mergequeue.MergeWindow{Repo: "x/y", PRNumber: 1}); err == nil || !strings.Contains(err.Error(), "installation") {
		t.Fatalf("read with no installation = %v, want refused", err)
	}
	if _, err := mergeWindowReadPR(ctx, f.srv, mergequeue.MergeWindow{Repo: "no-slash", PRNumber: 1,
		Installation: forge.FromGitHubInstallationID(99)}); err == nil {
		t.Fatal("read with a malformed repo answered no error")
	}
}

// TestMergeWindowGated_AppendPaths: the gated append takes the legacy path for
// a fan_in pass and for a server with no window store, refuses a train pass
// with a malformed candidate id, and answers the run read error when the run
// cannot be read to resolve its base.
func TestMergeWindowGated_AppendPaths(t *testing.T) {
	f := newMCQFixture(t)
	ctx := context.Background()
	a, _ := f.wave()
	actor := mergeCandidateSystemActor()
	trig := mergeCandidateVerifyTrigger{Branch: a.branch, BaseRef: "main", ExpectedHeadSHA: "a1", Cause: mergeCandidateCauseFanIn, VerifyCommand: "true"}
	before := len(f.triggers(a))
	if err := f.srv.appendMergeCandidateTriggerGated(ctx, a.id, a.impl.ID, trig, actor,
		mergeCandidateVerifyParams{Cause: mergeCandidateCauseFanIn}); err != nil {
		t.Fatalf("fan_in append = %v, want the legacy append", err)
	}
	if n := len(f.triggers(a)); n != before+1 {
		t.Fatalf("triggers after fan_in = %d, want %d", n, before+1)
	}
	if err := f.srv.appendMergeCandidateTriggerGated(ctx, a.id, a.impl.ID, trig, actor,
		mergeCandidateVerifyParams{Cause: mergeCandidateCauseTrainCandidate, CandidateID: "not-a-uuid"}); err == nil ||
		!strings.Contains(err.Error(), "not a uuid") {
		t.Fatalf("train append with a malformed candidate = %v, want refused", err)
	}
	if err := f.srv.appendMergeCandidateTriggerGated(ctx, uuid.New(), a.impl.ID, trig, actor,
		mergeCandidateVerifyParams{Cause: mergeCandidateCauseBaseAdvance, BaseRef: "main"}); err == nil {
		t.Fatal("an append for an unknown run answered no error")
	}
	saved := f.srv.mergeWindows
	f.srv.mergeWindows = nil
	t.Cleanup(func() { f.srv.mergeWindows = saved })
	trig.Cause = mergeCandidateCauseBaseAdvance
	if err := f.srv.appendMergeCandidateTriggerGated(ctx, a.id, a.impl.ID, trig, actor,
		mergeCandidateVerifyParams{Cause: mergeCandidateCauseBaseAdvance}); err != nil {
		t.Fatalf("no-store append = %v, want the legacy append", err)
	}
	if n := len(f.triggers(a)); n != before+2 {
		t.Fatalf("triggers after the no-store append = %d, want %d", n, before+2)
	}
}

// TestMergeWindowReturnToPrePass_Paths: a train trigger with a malformed
// candidate id is refused; a run with no live queue entry, and a held (not
// verifying) entry, change nothing.
func TestMergeWindowReturnToPrePass_Paths(t *testing.T) {
	f := newMCQFixture(t)
	ctx := context.Background()
	_, b := f.wave()
	if err := f.srv.mergeCandidateQueueReturnToPrePass(ctx, b.id,
		mergeCandidateVerifyTrigger{Cause: mergeCandidateCauseTrainCandidate, CandidateID: "not-a-uuid"}); err == nil {
		t.Fatal("a malformed train candidate id answered no error")
	}
	if err := f.srv.mergeCandidateQueueReturnToPrePass(ctx, uuid.New(),
		mergeCandidateVerifyTrigger{Cause: mergeCandidateCauseBaseAdvance}); err != nil {
		t.Fatalf("a run with no queue entry = %v, want nil", err)
	}
	if err := f.srv.mergeCandidateQueueReturnToPrePass(ctx, b.id,
		mergeCandidateVerifyTrigger{Cause: mergeCandidateCauseBaseAdvance}); err != nil {
		t.Fatalf("a held entry = %v, want nil", err)
	}
	f.requireState(b, mergequeue.StateHeld, "")
}

// TestMergeWindowPassTarget_NotApplicable: the window check does not apply to
// a non-implement stage, to a server with no window store, or to a stage with
// no live trigger; it resolves for a stage with a live non-fan_in trigger.
func TestMergeWindowPassTarget_NotApplicable(t *testing.T) {
	f := newMCQFixture(t)
	ctx := context.Background()
	a, b := f.wave()
	runA, err := f.repo.GetRun(ctx, a.id)
	if err != nil {
		t.Fatalf("read run A: %v", err)
	}
	runB, err := f.repo.GetRun(ctx, b.id)
	if err != nil {
		t.Fatalf("read run B: %v", err)
	}
	if got, err := f.srv.resolveMergeWindowPassTarget(ctx, runA, a.review); got != nil || err != nil {
		t.Fatalf("review stage target = %+v, %v; want none", got, err)
	}
	if got, err := f.srv.resolveMergeWindowPassTarget(ctx, runB, b.impl); got != nil || err != nil {
		t.Fatalf("B (no live trigger) target = %+v, %v; want none", got, err)
	}
	if got, err := f.srv.resolveMergeWindowPassTarget(ctx, runA, a.impl); got == nil || err != nil {
		t.Fatalf("A (live trigger) target = %+v, %v; want resolved", got, err)
	}
	saved := f.srv.mergeWindows
	f.srv.mergeWindows = nil
	t.Cleanup(func() { f.srv.mergeWindows = saved })
	if got, err := f.srv.resolveMergeWindowPassTarget(ctx, runA, a.impl); got != nil || err != nil {
		t.Fatalf("no-store target = %+v, %v; want none", got, err)
	}
}

// TestMergeWindowSlotGrant_WindowReadFailsClosed: when the base's window
// cannot be read, the pre-check answers 500 merge_window_unreadable with no
// slot taken, and the post-grant re-check undoes the grant (fail closed) and
// answers 500 with granted_then_undone.
func TestMergeWindowSlotGrant_WindowReadFailsClosed(t *testing.T) {
	f := newMCQFixture(t)
	ctx := context.Background()
	a, _ := f.wave()
	runA, err := f.repo.GetRun(ctx, a.id)
	if err != nil {
		t.Fatalf("read run A: %v", err)
	}
	target, err := f.srv.resolveMergeWindowPassTarget(ctx, runA, a.impl)
	if err != nil || target == nil {
		t.Fatalf("A target = %+v, %v; want resolved", target, err)
	}
	f.srv.mergeWindowWiringErr = errors.New("injected window read failure")
	t.Cleanup(func() { f.srv.mergeWindowWiringErr = nil })

	pre := httptest.NewRecorder()
	var unlock []func()
	refused, _ := f.srv.refuseMergeWindowPass(pre, httptest.NewRequest(http.MethodPost, "/", nil), runA, a.impl, &unlock)
	if !refused || pre.Code != http.StatusInternalServerError {
		t.Fatalf("pre-check = refused %v code %d, want a 500 refusal:\n%s", refused, pre.Code, pre.Body.String())
	}
	if code, details := hostDispatchDetails(t, pre.Body.Bytes()); code != "dependency_check_failed" || details["reason"] != mergeWindowReasonUnreadable {
		t.Fatalf("pre-check refusal = %s %+v, want dependency_check_failed merge_window_unreadable", code, details)
	}

	post := httptest.NewRecorder()
	if !f.srv.refuseMergeWindowPassAfterGrant(post, httptest.NewRequest(http.MethodPost, "/", nil), runA, a.impl, target, &unlock) {
		t.Fatal("the post-grant re-check did not refuse on a window read failure")
	}
	// A 500 body carries only the allow-listed detail keys, so the undo is
	// read from the message (the full details are on the server log).
	code, details := hostDispatchDetails(t, post.Body.Bytes())
	if post.Code != http.StatusInternalServerError || code != "dependency_check_failed" ||
		details["reason"] != mergeWindowReasonUnreadable || !strings.Contains(post.Body.String(), "the grant was undone") {
		t.Fatalf("post-grant refusal = %d %s %+v, want 500 merge_window_unreadable naming the undone grant:\n%s",
			post.Code, code, details, post.Body.String())
	}
}

// TestMergeWindowTick_NilPullRequestAndMergedClose: a forge read that answers
// no pull request and no error is recorded as a forge error and the window
// stands; a merged pull request closes the window pr_merged with the merge
// commit recorded.
func TestMergeWindowTick_NilPullRequestAndMergedClose(t *testing.T) {
	f := newMCQFixture(t)
	ctx := context.Background()
	var pr *forge.PullRequest
	mergeWindowReadPR = func(context.Context, *Server, mergequeue.MergeWindow) (*forge.PullRequest, error) { return pr, nil }
	t.Cleanup(func() { mergeWindowReadPR = defaultMergeWindowReadPR })
	w := f.openWindow(mergequeue.Base{Repo: "x/y", BaseRef: "main"}, 70)

	f.srv.tickMergeWindows(ctx)
	got, err := f.store.MergeWindowForBase(ctx, w.Base())
	if err != nil || got == nil || !strings.Contains(got.LastForgeError, "no pull request") {
		t.Fatalf("window after a nil read = %+v, %v; want standing with the forge error recorded", got, err)
	}

	pr = &forge.PullRequest{State: "closed", Merged: true, MergeCommitSHA: "m70", MergedBy: "octo"}
	f.srv.tickMergeWindows(ctx)
	if got, err := f.store.MergeWindowForBase(ctx, w.Base()); err != nil || got != nil {
		t.Fatalf("window after the merge = %+v, %v; want none standing", got, err)
	}
	var reason, sha string
	if err := f.pool.QueryRow(ctx, `SELECT COALESCE(close_reason,''), COALESCE(merge_commit_sha,'') FROM merge_windows WHERE id = $1`, w.ID).
		Scan(&reason, &sha); err != nil || reason != mergequeue.WindowClosePRMerged || sha != "m70" {
		t.Fatalf("close = %q %q, %v; want pr_merged at m70", reason, sha, err)
	}
	if n := f.globalRows(CategoryMergeWindowClosed); n != 1 {
		t.Fatalf("closed rows = %d, want 1", n)
	}
}

// TestMergeWindowTick_StoreFailuresKeepRetrying: with the store unreachable
// every tick step logs and leaves the next tick to retry: the two bound
// evaluations, the standing-window list, recording and clearing a forge error,
// a close and a take-effect each fail without a panic or a partial write.
func TestMergeWindowTick_StoreFailuresKeepRetrying(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.NewPool(t)
	srv := New(Config{Addr: "127.0.0.1:0", AuditRepo: audit.NewPostgresRepository(pool), MergeQueue: mergequeue.NewPostgresStore(pool)})
	if srv.mergeWindows == nil {
		t.Fatalf("window capability not wired: %v", srv.MergeWindowWiringError())
	}
	pool.Close()

	srv.tickMergeWindows(ctx) // the bounds and the listing fail; the tick returns

	w := mergequeue.MergeWindow{ID: uuid.New(), Repo: "x/y", BaseRef: "main", PRNumber: 72}
	reads := []*forge.PullRequest{nil, {State: "open"}, {State: "closed"}}
	readErrs := []error{errors.New("GET /repos/x/y/pulls/72: 502 bad gateway"), nil, nil}
	i := 0
	mergeWindowReadPR = func(context.Context, *Server, mergequeue.MergeWindow) (*forge.PullRequest, error) {
		pr, err := reads[i], readErrs[i]
		i++
		return pr, err
	}
	t.Cleanup(func() { mergeWindowReadPR = defaultMergeWindowReadPR })
	srv.tickMergeWindow(ctx, w) // forge error; recording it fails
	w.LastForgeError = "forge_read_failed: earlier"
	srv.tickMergeWindow(ctx, w) // good read; clearing fails; take-effect fails
	srv.tickMergeWindow(ctx, w) // closed; the close fails
	if i != len(reads) {
		t.Fatalf("forge reads = %d, want %d", i, len(reads))
	}
	if _, err := srv.mergeWindowTryTakeEffect(ctx, w.ID); err == nil {
		t.Fatal("take-effect on an unreachable store answered no error")
	}
}

// TestMergeWindowTakeEffectAfterPump_WaitingWindow: after a base pump a
// waiting window with no blocker takes effect; a base with no window is a
// no-op.
func TestMergeWindowTakeEffectAfterPump_WaitingWindow(t *testing.T) {
	f := newMCQFixture(t)
	ctx := context.Background()
	f.srv.mergeWindowTakeEffectAfterPump(ctx, mergequeue.Base{Repo: "x/y", BaseRef: "nothing-here"})
	base := mergequeue.Base{Repo: "x/y", BaseRef: "main"}
	w := f.openWindow(base, 71)
	f.srv.mergeWindowTakeEffectAfterPump(ctx, base)
	got, err := f.store.MergeWindowForBase(ctx, base)
	if err != nil || got == nil || got.ID != w.ID || got.EffectiveAt == nil {
		t.Fatalf("window after the pump = %+v, %v; want %s in effect", got, err, w.ID)
	}
}
