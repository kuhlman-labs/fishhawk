package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// allGreenReadinessJSON is the readiness payload for a fully-onboarded repo:
// App installed, spec fetched + valid, scopes adequate, no reviewer gaps.
// Shared with the runDoctor end-to-end tests in doctor_test.go.
const allGreenReadinessJSON = `{
  "repo": "kuhlman-labs/fishhawk",
  "app": {"installed": true, "installation_id": 42},
  "spec": {"source": "fetched", "valid": true},
  "reviewers": [{"provider": "anthropic", "model": "claude-opus-4-8", "available": true}],
  "scopes": {"adequate": true, "required": ["read:runs"], "missing": []}
}`

// findCheck returns the checkResult with the given label, or fails the test.
func findCheck(t *testing.T, results []checkResult, label string) checkResult {
	t.Helper()
	for _, r := range results {
		if r.label == label {
			return r
		}
	}
	t.Fatalf("no checkResult with label %q in %+v", label, results)
	return checkResult{}
}

// TestCheckOnboardingReadiness_AppNotInstalled asserts the app rung fails with
// the readiness reason and an install-URL remediation.
func TestCheckOnboardingReadiness_AppNotInstalled(t *testing.T) {
	withFakeDoctorHTTP(t, func(_ *http.Request) (*http.Response, error) {
		return fakeHTTPResponse(http.StatusOK, `{
			"repo": "owner/name",
			"app": {"installed": false, "reason": "GitHub App is not installed on the target repository"},
			"spec": {"source": "unavailable", "note": "app not installed"},
			"reviewers": [],
			"scopes": {"adequate": true}
		}`), nil
	})
	results, _ := checkOnboardingReadiness("http://localhost:8080", "fhk_t", "owner/name")
	app := findCheck(t, results, "app installed")
	if app.status != "fail" {
		t.Errorf("app status = %q, want fail", app.status)
	}
	if !strings.Contains(app.detail, "not installed on the target repository") {
		t.Errorf("app detail = %q, want the readiness reason", app.detail)
	}
	if !strings.Contains(app.remediate, "installations/new") {
		t.Errorf("app remediate = %q, want an install URL", app.remediate)
	}
}

// TestCheckOnboardingReadiness_ReviewerUnavailable asserts each reviewer rung
// fails carrying the adapter missing_hint verbatim.
func TestCheckOnboardingReadiness_ReviewerUnavailable(t *testing.T) {
	const hint = "set FISHHAWKD_ANTHROPIC_API_KEY to enable the anthropic reviewer"
	withFakeDoctorHTTP(t, func(_ *http.Request) (*http.Response, error) {
		return fakeHTTPResponse(http.StatusOK, `{
			"repo": "owner/name",
			"app": {"installed": true},
			"spec": {"source": "fetched", "valid": true},
			"reviewers": [{"provider": "anthropic", "available": false, "missing_hint": "`+hint+`"}],
			"scopes": {"adequate": true}
		}`), nil
	})
	results, _ := checkOnboardingReadiness("http://localhost:8080", "fhk_t", "owner/name")
	rv := findCheck(t, results, "reviewer available: anthropic")
	if rv.status != "fail" {
		t.Errorf("reviewer status = %q, want fail", rv.status)
	}
	if rv.remediate != hint {
		t.Errorf("reviewer remediate = %q, want the missing_hint verbatim %q", rv.remediate, hint)
	}
}

// reviewerRungFor drives the doctor over a readiness body carrying one reviewer
// object and returns its rung.
func reviewerRungFor(t *testing.T, reviewerJSON string) checkResult {
	t.Helper()
	withFakeDoctorHTTP(t, func(_ *http.Request) (*http.Response, error) {
		return fakeHTTPResponse(http.StatusOK, `{
			"repo": "owner/name",
			"app": {"installed": true},
			"spec": {"source": "fetched", "valid": true},
			"reviewers": [`+reviewerJSON+`],
			"scopes": {"adequate": true}
		}`), nil
	})
	results, _ := checkOnboardingReadiness("http://localhost:8080", "fhk_t", "owner/name")
	return findCheck(t, results, "reviewer available: anthropic")
}

// TestCheckOnboardingReadiness_ReviewerModelVerified: an available + verified
// model renders ok with the model as the detail (#3578).
func TestCheckOnboardingReadiness_ReviewerModelVerified(t *testing.T) {
	rv := reviewerRungFor(t, `{"provider":"anthropic","model":"claude-opus-4-8","available":true,"model_status":"verified","priced":true}`)
	if rv.status != "ok" {
		t.Errorf("status = %q, want ok", rv.status)
	}
	if rv.detail != "claude-opus-4-8" {
		t.Errorf("detail = %q, want the model", rv.detail)
	}
}

// TestCheckOnboardingReadiness_ReviewerModelUnverifiable: an available but
// unverifiable model renders warn with the model_hint as remediation.
func TestCheckOnboardingReadiness_ReviewerModelUnverifiable(t *testing.T) {
	const hint = "model could not be verified against a live model snapshot; passed to the vendor verbatim"
	rv := reviewerRungFor(t, `{"provider":"anthropic","model":"claude-opus-4-8","available":true,"model_status":"unverifiable","model_hint":"`+hint+`","priced":true}`)
	if rv.status != "warn" {
		t.Errorf("status = %q, want warn", rv.status)
	}
	if !strings.Contains(rv.detail, "unverified") {
		t.Errorf("detail = %q, want the (unverified) marker", rv.detail)
	}
	if rv.remediate != hint {
		t.Errorf("remediate = %q, want the model_hint", rv.remediate)
	}
}

// TestCheckOnboardingReadiness_ReviewerModelUnpriced: an available + verified
// but UNPRICED model renders warn carrying the (unpriced) marker.
func TestCheckOnboardingReadiness_ReviewerModelUnpriced(t *testing.T) {
	const hint = "unpriced: usage under this model is recorded at $0 (estimated)"
	rv := reviewerRungFor(t, `{"provider":"anthropic","model":"mystery-1","available":true,"model_status":"verified","model_hint":"`+hint+`","priced":false}`)
	if rv.status != "warn" {
		t.Errorf("status = %q, want warn", rv.status)
	}
	if !strings.Contains(rv.detail, "unpriced") {
		t.Errorf("detail = %q, want the (unpriced) marker", rv.detail)
	}
	if rv.remediate != hint {
		t.Errorf("remediate = %q, want the $0 model_hint", rv.remediate)
	}
}

// TestCheckOnboardingReadiness_ReviewerModelRejected: an unavailable reviewer
// whose model was authoritatively rejected renders fail with the did-you-mean
// model_hint as remediation (not the provider-level fallback).
func TestCheckOnboardingReadiness_ReviewerModelRejected(t *testing.T) {
	const hint = `model "claude-opus-4-8" is not a known "anthropic" model (did you mean "claude-opus-4-7"?); available: claude-opus-4-7`
	rv := reviewerRungFor(t, `{"provider":"anthropic","model":"claude-opus-4-8","available":false,"model_status":"rejected","model_hint":"`+strings.ReplaceAll(hint, `"`, `\"`)+`"}`)
	if rv.status != "fail" {
		t.Errorf("status = %q, want fail", rv.status)
	}
	if !strings.Contains(rv.remediate, "did you mean") {
		t.Errorf("remediate = %q, want the did-you-mean model_hint", rv.remediate)
	}
}

// TestCheckOnboardingReadiness_ReviewerLegacyPayload: an OLDER backend serves
// none of the #3578 fields (model_status empty, priced absent), so an available
// reviewer still renders ok — the additive-optional wire contract.
func TestCheckOnboardingReadiness_ReviewerLegacyPayload(t *testing.T) {
	rv := reviewerRungFor(t, `{"provider":"anthropic","model":"claude-opus-4-8","available":true}`)
	if rv.status != "ok" {
		t.Errorf("status = %q, want ok (legacy payload renders unchanged)", rv.status)
	}
}

// TestCheckOnboardingReadiness_ScopeMissing asserts the scope rung fails
// listing the missing scopes and a reissue remediation.
func TestCheckOnboardingReadiness_ScopeMissing(t *testing.T) {
	withFakeDoctorHTTP(t, func(_ *http.Request) (*http.Response, error) {
		return fakeHTTPResponse(http.StatusOK, `{
			"repo": "owner/name",
			"app": {"installed": true},
			"spec": {"source": "fetched", "valid": true},
			"reviewers": [],
			"scopes": {"adequate": false, "required": ["read:runs","write:runs"], "missing": ["write:runs"]}
		}`), nil
	})
	results, _ := checkOnboardingReadiness("http://localhost:8080", "fhk_t", "owner/name")
	sc := findCheck(t, results, "token scope adequate")
	if sc.status != "fail" {
		t.Errorf("scope status = %q, want fail", sc.status)
	}
	if !strings.Contains(sc.detail, "write:runs") {
		t.Errorf("scope detail = %q, want the missing scope listed", sc.detail)
	}
	if !strings.Contains(sc.remediate, "token issue") || !strings.Contains(sc.remediate, "write:runs") {
		t.Errorf("scope remediate = %q, want a reissue hint naming the missing scope", sc.remediate)
	}
}

// TestCheckOnboardingReadiness_SpecInvalid asserts the committed-spec rung
// fails with a `fishhawk validate` remediation when source==fetched && !valid.
func TestCheckOnboardingReadiness_SpecInvalid(t *testing.T) {
	withFakeDoctorHTTP(t, func(_ *http.Request) (*http.Response, error) {
		return fakeHTTPResponse(http.StatusOK, `{
			"repo": "owner/name",
			"app": {"installed": true},
			"spec": {"source": "fetched", "valid": false, "error": "stage[0]: missing type"},
			"reviewers": [],
			"scopes": {"adequate": true}
		}`), nil
	})
	results, _ := checkOnboardingReadiness("http://localhost:8080", "fhk_t", "owner/name")
	sp := findCheck(t, results, "workflow spec (committed) valid")
	if sp.status != "fail" {
		t.Errorf("spec status = %q, want fail", sp.status)
	}
	if !strings.Contains(sp.remediate, "fishhawk validate") {
		t.Errorf("spec remediate = %q, want a `fishhawk validate` hint", sp.remediate)
	}
	if !strings.Contains(sp.remediate, "missing type") {
		t.Errorf("spec remediate = %q, want the server error carried through", sp.remediate)
	}
}

// TestCheckOnboardingReadiness_SpecUnavailable asserts an unavailable spec
// source degrades to warn (not fail).
func TestCheckOnboardingReadiness_SpecUnavailable(t *testing.T) {
	withFakeDoctorHTTP(t, func(_ *http.Request) (*http.Response, error) {
		return fakeHTTPResponse(http.StatusOK, `{
			"repo": "owner/name",
			"app": {"installed": true},
			"spec": {"source": "unavailable", "note": "no workflow spec found on the default branch"},
			"reviewers": [],
			"scopes": {"adequate": true}
		}`), nil
	})
	results, _ := checkOnboardingReadiness("http://localhost:8080", "fhk_t", "owner/name")
	sp := findCheck(t, results, "workflow spec (committed) valid")
	if sp.status != "warn" {
		t.Errorf("spec status = %q, want warn", sp.status)
	}
}

// TestCheckOnboardingReadiness_TransportError asserts a request error degrades
// to a single WARN rather than crashing the doctor.
func TestCheckOnboardingReadiness_TransportError(t *testing.T) {
	withFakeDoctorHTTP(t, func(_ *http.Request) (*http.Response, error) {
		return nil, errors.New("connection refused")
	})
	results, _ := checkOnboardingReadiness("http://localhost:8080", "fhk_t", "owner/name")
	if len(results) != 1 || results[0].status != "warn" {
		t.Fatalf("want a single warn on transport error, got %+v", results)
	}
}

// TestCheckOnboardingReadiness_Non200 asserts a 401/403/5xx response degrades
// to a single WARN naming the status.
func TestCheckOnboardingReadiness_Non200(t *testing.T) {
	withFakeDoctorHTTP(t, func(_ *http.Request) (*http.Response, error) {
		return fakeHTTPResponse(http.StatusUnauthorized, `{"error":{"code":"unauthorized"}}`), nil
	})
	results, _ := checkOnboardingReadiness("http://localhost:8080", "fhk_t", "owner/name")
	if len(results) != 1 || results[0].status != "warn" {
		t.Fatalf("want a single warn on non-200, got %+v", results)
	}
	if !strings.Contains(results[0].detail, "401") {
		t.Errorf("detail = %q, want the HTTP status named", results[0].detail)
	}
}

// TestCheckOnboardingReadiness_RepoUnresolved asserts an empty repo degrades
// to a single WARN prompting for --repo, without any HTTP call.
func TestCheckOnboardingReadiness_RepoUnresolved(t *testing.T) {
	withFakeDoctorHTTP(t, func(_ *http.Request) (*http.Response, error) {
		t.Fatal("no HTTP call expected when repo is empty")
		return nil, nil
	})
	results, _ := checkOnboardingReadiness("http://localhost:8080", "fhk_t", "")
	if len(results) != 1 || results[0].status != "warn" {
		t.Fatalf("want a single warn when repo unresolved, got %+v", results)
	}
	if !strings.Contains(results[0].remediate, "--repo") {
		t.Errorf("remediate = %q, want a --repo hint", results[0].remediate)
	}
}

// TestCheckOnboardingReadiness_AllGreen asserts a fully-onboarded repo yields
// only ok rungs — and that the mirror struct decodes every field.
func TestCheckOnboardingReadiness_AllGreen(t *testing.T) {
	withFakeDoctorHTTP(t, func(_ *http.Request) (*http.Response, error) {
		return fakeHTTPResponse(http.StatusOK, allGreenReadinessJSON), nil
	})
	results, _ := checkOnboardingReadiness("http://localhost:8080", "fhk_t", "kuhlman-labs/fishhawk")
	for _, r := range results {
		if r.status != "ok" {
			t.Errorf("rung %q status = %q, want ok (detail: %s)", r.label, r.status, r.detail)
		}
	}
	// The reviewer rung proves the mirror struct decoded provider/model/available.
	rv := findCheck(t, results, "reviewer available: anthropic")
	if rv.detail != "claude-opus-4-8" {
		t.Errorf("reviewer detail = %q, want the model", rv.detail)
	}
	// The app rung proves installation_id decoded.
	app := findCheck(t, results, "app installed")
	if !strings.Contains(app.detail, "42") {
		t.Errorf("app detail = %q, want the installation id", app.detail)
	}
}

// TestCheckOnboardingReadiness_NonAuthoritative200 is the binding-condition-1 /
// #2480 table: a 200 whose body DECODES cleanly but carries no positive
// readiness marker FOR THE REQUESTED REPO — `{}`, `{"unrelated":1}`, `null`,
// and a verdict for a DIFFERENT repo (even with app.installed=true) — must NOT
// be treated as an answer. "Decoded without error" is not evidence the body is
// a readiness verdict at all: onboardingReadiness has no required fields, so
// each of these decodes to the zero value or a foreign verdict. For every one,
// checkOnboardingReadiness must report answered==false AND a genuine 403 on the
// /v0/runs probe must remain a token-rung FAIL, never be downgraded to warn.
//
// Deleting the `body.Repo == "" || body.Repo != repo` guard in
// checkOnboardingReadiness turns each case RED: answered becomes true and the
// token rung downgrades the 403 to warn.
func TestCheckOnboardingReadiness_NonAuthoritative200(t *testing.T) {
	const repo = "owner/name"
	cases := []struct {
		name string
		body string
	}{
		{"empty object", `{}`},
		{"unrelated field", `{"unrelated":1}`},
		{"json null", `null`},
		{"repo mismatch, app installed", `{"repo":"someone/else","app":{"installed":true}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withFakeDoctorHTTP(t, func(req *http.Request) (*http.Response, error) {
				if strings.Contains(req.URL.Path, "/v0/onboarding/readiness") {
					return fakeHTTPResponse(http.StatusOK, tc.body), nil
				}
				// A genuine credential failure on the run-driving surface.
				return fakeHTTPResponse(http.StatusForbidden, `{"error":{"code":"forbidden"}}`), nil
			})
			readinessChecks, outcome := checkOnboardingReadiness("http://localhost:8080", "fho_x", repo)
			if outcome.answered {
				t.Fatalf("outcome.answered = true for body %s; a non-authoritative 200 must not be an answer", tc.body)
			}
			if len(readinessChecks) != 1 || readinessChecks[0].status != "warn" {
				t.Fatalf("want a single warn for body %s, got %+v", tc.body, readinessChecks)
			}
			cred := doctorCredential{token: "fho_x", source: doctorSourceFlag, class: classifyCredential("fho_x")}
			r := checkToken("http://localhost:8080", cred, outcome)
			if r.status != "fail" {
				t.Errorf("checkToken status = %q for body %s, want fail (a non-authoritative readiness 200 must not suppress a 403)", r.status, tc.body)
			}
		})
	}
}

// TestCheckOnboardingReadiness_AuthoritativeMatchingRepoAnswers is the positive
// control paired with the table above: a well-formed payload whose echoed repo
// MATCHES the request is authoritative (answered==true), and a subsequent 403 on
// /v0/runs downgrades the token rung to warn — proving the repo-echo guard did
// not simply disable the cascade break the change exists to add.
func TestCheckOnboardingReadiness_AuthoritativeMatchingRepoAnswers(t *testing.T) {
	const repo = "owner/name"
	withFakeDoctorHTTP(t, func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Path, "/v0/onboarding/readiness") {
			return fakeHTTPResponse(http.StatusOK, `{
				"repo": "owner/name",
				"app": {"installed": true},
				"spec": {"source": "fetched", "valid": true},
				"reviewers": [],
				"scopes": {"adequate": true}
			}`), nil
		}
		return fakeHTTPResponse(http.StatusForbidden, `{"error":{"code":"forbidden"}}`), nil
	})
	_, outcome := checkOnboardingReadiness("http://localhost:8080", "fho_x", repo)
	if !outcome.answered {
		t.Fatalf("outcome.answered = false for a matching-repo payload; want true")
	}
	cred := doctorCredential{token: "fho_x", source: doctorSourceFlag, class: classifyCredential("fho_x")}
	r := checkToken("http://localhost:8080", cred, outcome)
	if r.status != "warn" {
		t.Errorf("checkToken status = %q, want warn (an authoritative 200 downgrades a 403)", r.status)
	}
}

// writeExecPathSpec writes a workflows.yaml with the given body under
// <dir>/.fishhawk and returns dir.
func writeExecPathSpec(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	hidden := filepath.Join(dir, ".fishhawk")
	if err := os.MkdirAll(hidden, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hidden, "workflows.yaml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestCheckExecutionPath_WithExecutor asserts ok when every stage declares an
// executor.
func TestCheckExecutionPath_WithExecutor(t *testing.T) {
	dir := writeExecPathSpec(t, `
version: "0.3"
workflows:
  feature_change:
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
      - id: implement
        type: implement
        executor:
          human: true
`)
	r := checkExecutionPath(dir)
	if r.status != "ok" {
		t.Errorf("status = %q, want ok (detail: %s, remediate: %s)", r.status, r.detail, r.remediate)
	}
}

// TestCheckExecutionPath_WithoutExecutor asserts fail when a stage declares no
// executor at all.
func TestCheckExecutionPath_WithoutExecutor(t *testing.T) {
	dir := writeExecPathSpec(t, `
version: "0.3"
workflows:
  feature_change:
    stages:
      - id: implement
        type: implement
`)
	r := checkExecutionPath(dir)
	if r.status != "fail" {
		t.Errorf("status = %q, want fail (detail: %s)", r.status, r.detail)
	}
	if !strings.Contains(r.remediate, "implement") {
		t.Errorf("remediate = %q, want the unconfigured stage named", r.remediate)
	}
}

// TestCheckExecutionPath_MixedStages is the E29.5 binding-condition case: a
// workflow where some stages declare an executor and at least one does not
// must FAIL, and the remediation must name the unconfigured stage(s). Without
// this, doctor would pass and the run would wedge on the first unconfigured
// stage.
func TestCheckExecutionPath_MixedStages(t *testing.T) {
	dir := writeExecPathSpec(t, `
version: "0.3"
workflows:
  feature_change:
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
      - id: implement
        type: implement
      - id: review
        type: review
`)
	r := checkExecutionPath(dir)
	if r.status != "fail" {
		t.Fatalf("status = %q, want fail for a mixed workflow (detail: %s)", r.status, r.detail)
	}
	// Both unconfigured stages must be named; the configured one must not
	// be listed as missing.
	if !strings.Contains(r.remediate, "implement") || !strings.Contains(r.remediate, "review") {
		t.Errorf("remediate = %q, want both unconfigured stages (implement, review) named", r.remediate)
	}
	if strings.Contains(r.remediate, "missing on: plan") ||
		strings.Contains(r.remediate, "plan,") || strings.Contains(r.remediate, ", plan") {
		t.Errorf("remediate = %q, must not list the configured stage 'plan' as missing", r.remediate)
	}
}

// TestCheckExecutionPath_NoSpec asserts warn when no spec is found (checkSpec
// is the authority on a hard-missing spec).
func TestCheckExecutionPath_NoSpec(t *testing.T) {
	r := checkExecutionPath(t.TempDir())
	if r.status != "warn" {
		t.Errorf("status = %q, want warn when no spec is found", r.status)
	}
}

// --- #2340: the rung checks the RESOLVED document ---------------------------
//
// A workflow-v2 stage may legitimately omit its own executor and inherit one
// from a `defaults` block or an `extends` base; the product accepts such a
// stage because both Go validators resolve reuse before schema validation.
// The rung must resolve reuse (spec.ResolveReuse) before checking, or it
// false-fails a valid spec. Every case drives the real cmd -> internal/spec
// seam via a spec file on disk.

// TestCheckExecutionPath_V2InheritsExecutorFromFileDefaults is the #2340
// regression / done-means: a version "2" spec whose ONLY executor is a
// file-level defaults.executor.agent returns ok. It fails on the pre-fix code
// ("N of M stage(s) without an executor"), so no comment-only touch of
// checkExecutionPath satisfies it (#1169).
func TestCheckExecutionPath_V2InheritsExecutorFromFileDefaults(t *testing.T) {
	dir := writeExecPathSpec(t, `
version: "2"
defaults:
  executor:
    agent: claude-code
workflows:
  feature_change:
    stages:
      - id: plan
        type: plan
      - id: implement
        type: implement
`)
	r := checkExecutionPath(dir)
	if r.status != "ok" {
		t.Errorf("status = %q, want ok (a v2 stage may inherit its executor from file defaults) (detail: %s, remediate: %s)", r.status, r.detail, r.remediate)
	}
}

// TestCheckExecutionPath_V2InheritsExecutorFromWorkflowDefaults is the same
// for a workflow-level defaults block.
func TestCheckExecutionPath_V2InheritsExecutorFromWorkflowDefaults(t *testing.T) {
	dir := writeExecPathSpec(t, `
version: "2"
workflows:
  feature_change:
    defaults:
      executor:
        agent: claude-code
    stages:
      - id: plan
        type: plan
      - id: implement
        type: implement
`)
	r := checkExecutionPath(dir)
	if r.status != "ok" {
		t.Errorf("status = %q, want ok (a v2 stage may inherit its executor from workflow defaults) (detail: %s)", r.status, r.detail)
	}
}

// TestCheckExecutionPath_V2InheritsExecutorViaExtends: a v2 workflow that
// inherits its stages via `extends` from a base whose stages declare
// executors returns ok.
func TestCheckExecutionPath_V2InheritsExecutorViaExtends(t *testing.T) {
	dir := writeExecPathSpec(t, `
version: "2"
workflows:
  base:
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
      - id: implement
        type: implement
        executor:
          agent: claude-code
  derived:
    extends: base
`)
	r := checkExecutionPath(dir)
	if r.status != "ok" {
		t.Errorf("status = %q, want ok (derived inherits executor-carrying stages via extends) (detail: %s)", r.status, r.detail)
	}
}

// TestCheckExecutionPath_V2StageWithNoExecutorAnywhere: a v2 stage with no
// executor from ANY rung — no defaults, no base — still fails and names that
// stage, so resolving reuse does not blind the rung.
func TestCheckExecutionPath_V2StageWithNoExecutorAnywhere(t *testing.T) {
	dir := writeExecPathSpec(t, `
version: "2"
workflows:
  feature_change:
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
      - id: implement
        type: implement
`)
	r := checkExecutionPath(dir)
	if r.status != "fail" {
		t.Fatalf("status = %q, want fail (implement has no executor from any rung) (detail: %s)", r.status, r.detail)
	}
	if !strings.Contains(r.remediate, "implement") {
		t.Errorf("remediate = %q, want the unconfigured stage 'implement' named", r.remediate)
	}
}

// TestCheckExecutionPath_V2BareTimeoutDefaultDoesNotConfigureHumanlessStage:
// a bare {timeout: 30m} default is DROPPED for a stage that selects no branch
// key, so nothing supplies that stage an executor and the rung still fails.
// This proves the branch rule's closed-branch half survives the doctor seam.
func TestCheckExecutionPath_V2BareTimeoutDefaultDoesNotConfigureBranchlessStage(t *testing.T) {
	dir := writeExecPathSpec(t, `
version: "2"
defaults:
  executor:
    timeout: 30m
workflows:
  feature_change:
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
      - id: review
        type: review
        executor:
          human: true
      - id: implement
        type: implement
        executor:
          timeout: 30m
`)
	r := checkExecutionPath(dir)
	if r.status != "fail" {
		t.Fatalf("status = %q, want fail (the branchless implement executor names no agent/human/delegate) (detail: %s)", r.status, r.detail)
	}
	if !strings.Contains(r.remediate, "implement") {
		t.Errorf("remediate = %q, want the branchless stage 'implement' named", r.remediate)
	}
}

// TestCheckExecutionPath_UnresolvableSpec: an `extends` naming an absent
// workflow cannot be resolved, so the rung degrades to warn pointing at
// `fishhawk validate` rather than hard-failing (checkSpec is the authority).
func TestCheckExecutionPath_UnresolvableSpec(t *testing.T) {
	dir := writeExecPathSpec(t, `
version: "2"
workflows:
  derived:
    extends: nope
    stages:
      - id: implement
        type: implement
        executor:
          agent: claude-code
`)
	r := checkExecutionPath(dir)
	if r.status != "warn" {
		t.Fatalf("status = %q, want warn on an unresolvable spec (detail: %s)", r.status, r.detail)
	}
	if !strings.Contains(r.remediate, "fishhawk validate") {
		t.Errorf("remediate = %q, want a `fishhawk validate` hint", r.remediate)
	}
}

// TestCheckExecutionPath_MalformedYAML: malformed YAML cannot be decoded, so
// the rung degrades to warn pointing at `fishhawk validate`.
func TestCheckExecutionPath_MalformedYAML(t *testing.T) {
	dir := writeExecPathSpec(t, "workflows: [unclosed\n")
	r := checkExecutionPath(dir)
	if r.status != "warn" {
		t.Fatalf("status = %q, want warn on malformed YAML (detail: %s)", r.status, r.detail)
	}
	if !strings.Contains(r.remediate, "fishhawk validate") {
		t.Errorf("remediate = %q, want a `fishhawk validate` hint", r.remediate)
	}
}

// --- merge gate rung, check (5) (#3161) ---

// mergeGateBackendBody is the LITERAL body the backend's end-to-end server
// test asserts on the wire (backend/internal/server/onboarding_test.go's
// TestOnboardingReadiness_MergeGate_EndToEnd fixture). Feeding the SAME bytes
// through checkOnboardingReadiness closes the mirror-drift seam: a json-tag
// typo on the CLI side zero-values a field and the render assertions go red.
const mergeGateBackendBody = `{
  "repo": "kuhlman-labs/fishhawk",
  "app": {"installed": true, "installation_id": 42},
  "spec": {"source": "fetched", "valid": true},
  "reviewers": [{"provider": "anthropic", "model": "claude-opus-4-8", "available": true}],
  "scopes": {"adequate": true, "required": ["read:runs"], "missing": []},
  "merge_gate": {
    "status": "required",
    "check": "fishhawk_audit_complete",
    "branch": "main",
    "sources": [
      {"identity": "branch_protection", "classic": true, "bypass_entries": 0,
       "enforce_admins": true, "bypassable": false},
      {"identity": "ruleset:42", "bypass_entries": 2, "bypassable": true}
    ],
    "bypassable": false,
    "authoritative": true,
    "required_contexts": ["fishhawk_audit_complete", "ci"]
  }
}`

// readinessRungs drives checkOnboardingReadiness against a canned body.
func readinessRungs(t *testing.T, repo, body string) []checkResult {
	t.Helper()
	withFakeDoctorHTTP(t, func(_ *http.Request) (*http.Response, error) {
		return fakeHTTPResponse(http.StatusOK, body), nil
	})
	results, _ := checkOnboardingReadiness("http://localhost:8080", "fhk_t", repo)
	return results
}

// TestCheckOnboardingReadiness_MergeGateRequired asserts the ok rung and the
// per-source bypass rendering, driven off the backend's own literal body.
//
// The two rendering rules binding condition 1 turns on are asserted here: a
// ruleset's bypass_actors are reported as "bypass entries (roles, teams or
// apps)" and NEVER as a count of people, and the classic source's admin
// exemption is a named condition, never a bypass count.
func TestCheckOnboardingReadiness_MergeGateRequired(t *testing.T) {
	results := readinessRungs(t, "kuhlman-labs/fishhawk", mergeGateBackendBody)
	mg := findCheck(t, results, "merge gate enforced")
	if mg.status != "ok" {
		t.Errorf("merge gate status = %q, want ok (detail: %s)", mg.status, mg.detail)
	}
	if !strings.Contains(mg.detail, "required on main") {
		t.Errorf("merge gate detail = %q, want it to name the branch", mg.detail)
	}
	if !strings.Contains(mg.detail, "branch_protection") ||
		!strings.Contains(mg.detail, "ruleset:42") {
		t.Errorf("merge gate detail = %q, want both requiring sources named", mg.detail)
	}
	if !strings.Contains(mg.detail, "2 bypass entries (roles, teams or apps)") {
		t.Errorf("merge gate detail = %q, want the ruleset's bypass ENTRIES phrasing", mg.detail)
	}
	if !strings.Contains(mg.detail, "each of which may cover multiple people") {
		t.Errorf("merge gate detail = %q, want the entry-is-not-a-person caveat", mg.detail)
	}
	// A bypass entry is never rendered as a headcount.
	if strings.Contains(mg.detail, "bypassable by") || strings.Contains(mg.detail, "actors") {
		t.Errorf("merge gate detail = %q, must not render entries as a count of actors/people", mg.detail)
	}
	// The classic source enforces admins here, so it carries no bypass note
	// and is NOT coerced into a count of 1.
	if strings.Contains(mg.detail, "branch_protection: 1 bypass") ||
		strings.Contains(mg.detail, "branch_protection: repository admins are exempt") {
		t.Errorf("merge gate detail = %q, classic enforces admins: no exemption should be rendered", mg.detail)
	}
}

// TestCheckOnboardingReadiness_MergeGateClassicAdminsExempt asserts the
// classic exemption renders as its OWN named condition — "repository admins
// are exempt" — and never as a bypass-entry count.
func TestCheckOnboardingReadiness_MergeGateClassicAdminsExempt(t *testing.T) {
	body := `{
	  "repo": "owner/name",
	  "app": {"installed": true},
	  "spec": {"source": "fetched", "valid": true},
	  "reviewers": [],
	  "scopes": {"adequate": true},
	  "merge_gate": {
	    "status": "required", "check": "fishhawk_audit_complete", "branch": "main",
	    "sources": [{"identity": "branch_protection", "classic": true,
	                 "bypass_entries": 0, "enforce_admins": false, "bypassable": true}],
	    "bypassable": true, "authoritative": true,
	    "remediation": "Every source requiring this check can be bypassed."
	  }
	}`
	mg := findCheck(t, readinessRungs(t, "owner/name", body), "merge gate enforced")
	if mg.status != "ok" {
		t.Errorf("status = %q, want ok (the check IS required)", mg.status)
	}
	if !strings.Contains(mg.detail, "branch_protection: repository admins are exempt") {
		t.Errorf("detail = %q, want the admin exemption as its own named condition", mg.detail)
	}
	if strings.Contains(mg.detail, "1 bypass") {
		t.Errorf("detail = %q, the admin exemption must never be coerced into a count of 1", mg.detail)
	}
	if mg.remediate == "" {
		t.Errorf("remediate empty, want the server's narrow-the-bypass step to ride along")
	}
}

// TestCheckOnboardingReadiness_MergeGateNotRequired asserts the warn rung and
// that the server's remediation is surfaced as the hint. warn is non-fatal to
// the doctor's exit code (only "fail" counts), so an operator who deliberately
// opts out is informed rather than blocked.
func TestCheckOnboardingReadiness_MergeGateNotRequired(t *testing.T) {
	body := `{
	  "repo": "owner/name",
	  "app": {"installed": true},
	  "spec": {"source": "fetched", "valid": true},
	  "reviewers": [],
	  "scopes": {"adequate": true},
	  "merge_gate": {
	    "status": "not_required", "check": "fishhawk_audit_complete", "branch": "trunk",
	    "authoritative": true,
	    "remediation": "Add \"fishhawk_audit_complete\" to the required status checks for \"trunk\""
	  }
	}`
	mg := findCheck(t, readinessRungs(t, "owner/name", body), "merge gate enforced")
	if mg.status != "warn" {
		t.Errorf("status = %q, want warn", mg.status)
	}
	if !strings.Contains(mg.detail, "fishhawk_audit_complete is not a required status check on trunk") {
		t.Errorf("detail = %q, want it to name the check and the branch", mg.detail)
	}
	if !strings.Contains(mg.remediate, "required status checks") {
		t.Errorf("remediate = %q, want the server's add-the-check step", mg.remediate)
	}
}

// TestCheckOnboardingReadiness_MergeGateUnknown asserts the unsettled rung
// warns naming the reason — and never claims the check is unrequired.
func TestCheckOnboardingReadiness_MergeGateUnknown(t *testing.T) {
	body := `{
	  "repo": "owner/name",
	  "app": {"installed": true},
	  "spec": {"source": "fetched", "valid": true},
	  "reviewers": [],
	  "scopes": {"adequate": true},
	  "merge_gate": {
	    "status": "unknown", "check": "fishhawk_audit_complete",
	    "reason": "administration_read_missing",
	    "detail": "reading branch protection was refused (403)",
	    "remediation": "Re-install the Fishhawk GitHub App"
	  }
	}`
	mg := findCheck(t, readinessRungs(t, "owner/name", body), "merge gate enforced")
	if mg.status != "warn" {
		t.Errorf("status = %q, want warn", mg.status)
	}
	if !strings.Contains(mg.detail, "unknown (administration_read_missing)") {
		t.Errorf("detail = %q, want unknown naming the reason", mg.detail)
	}
	if strings.Contains(mg.detail, "not a required") || strings.Contains(mg.detail, "not_required") {
		t.Errorf("detail = %q, an unknown must never read as 'not required'", mg.detail)
	}
	if !strings.Contains(mg.remediate, "Re-install") {
		t.Errorf("remediate = %q, want the server's remediation", mg.remediate)
	}
}

// TestCheckOnboardingReadiness_MergeGateUnrecognisedStatus asserts a status
// string this build does not know falls to the UNSETTLED arm — not to a
// required or not-required claim. A newer fishhawkd introducing a fourth state
// must degrade to "we cannot say", never to a verdict.
func TestCheckOnboardingReadiness_MergeGateUnrecognisedStatus(t *testing.T) {
	body := `{
	  "repo": "owner/name",
	  "app": {"installed": true},
	  "spec": {"source": "fetched", "valid": true},
	  "reviewers": [],
	  "scopes": {"adequate": true},
	  "merge_gate": {"status": "partially_required", "check": "fishhawk_audit_complete"}
	}`
	mg := findCheck(t, readinessRungs(t, "owner/name", body), "merge gate enforced")
	if mg.status != "warn" {
		t.Errorf("status = %q, want warn for an unrecognised state", mg.status)
	}
	if !strings.Contains(mg.detail, "unknown") {
		t.Errorf("detail = %q, want the unsettled rendering", mg.detail)
	}
	if mg.remediate == "" {
		t.Errorf("remediate empty, want the not-evidence caveat")
	}
}

// TestDoctorOnboarding_MergeGateAbsent_EmitsNoRung is the BACKWARD-COMPAT
// control: a pre-#3161 fishhawkd serves no `merge_gate` key at all, and the
// doctor must then draw NO rung — not a warning derived from a zero value.
// Absence is not a verdict.
//
// Deleting the nil guard in mergeGateRung makes this RED: the zero value falls
// to the unsettled arm and a bogus "merge gate enforced: unknown" warning
// appears against a backend that never made the claim.
func TestDoctorOnboarding_MergeGateAbsent_EmitsNoRung(t *testing.T) {
	// allGreenReadinessJSON predates this field and carries no merge_gate key.
	results := readinessRungs(t, "kuhlman-labs/fishhawk", allGreenReadinessJSON)
	for _, r := range results {
		if r.label == "merge gate enforced" {
			t.Fatalf("merge gate rung emitted against a response with no merge_gate key: %+v", r)
		}
	}
	if len(results) == 0 {
		t.Fatalf("no rungs at all: the fixture should still render the other four checks")
	}
}

// TestDoctorOnboarding_MergeGateNullValue_EmitsNoRung asserts an explicit JSON
// null decodes to a nil pointer and is treated the same as absence. `null` and
// `{}` are different bytes but the same claim: the backend said nothing.
func TestDoctorOnboarding_MergeGateNullValue_EmitsNoRung(t *testing.T) {
	body := `{
	  "repo": "owner/name",
	  "app": {"installed": true},
	  "spec": {"source": "fetched", "valid": true},
	  "reviewers": [],
	  "scopes": {"adequate": true},
	  "merge_gate": null
	}`
	for _, r := range readinessRungs(t, "owner/name", body) {
		if r.label == "merge gate enforced" {
			t.Fatalf("merge gate rung emitted for an explicit null: %+v", r)
		}
	}
}

// --- trace_store rung (E45.75 / #3600) ---
//
// These CLI cases are FIXTURE-based (literal bodies), as approval condition 4
// allows: the cli module cannot import the backend handler. The served-body
// cross-boundary seam lives in backend/internal/server/onboarding_test.go
// (TestOnboardingReadiness_TraceStore_SurvivesMCPMirrorDecode).

// traceStoreBody is a readiness body carrying the given trace_store JSON
// object (or no key at all when ts is empty).
func traceStoreBody(ts string) string {
	tail := ""
	if ts != "" {
		tail = `, "trace_store": ` + ts
	}
	return `{"repo": "owner/name", "app": {"installed": true}, "spec": {"source": "fetched", "valid": true},
	  "reviewers": [], "scopes": {"adequate": true}` + tail + `}`
}

func traceStoreRungFrom(t *testing.T, body string) (checkResult, bool) {
	t.Helper()
	for _, r := range readinessRungs(t, "owner/name", body) {
		if r.label == "trace store configured" {
			return r, true
		}
	}
	return checkResult{}, false
}

// TestDoctorOnboarding_TraceStoreMirrorsBackendTags decodes a body in which
// EVERY trace_store field carries a distinct non-empty value, so a tag typo
// cannot pass on zero values.
func TestDoctorOnboarding_TraceStoreMirrorsBackendTags(t *testing.T) {
	var got onboardingReadiness
	body := traceStoreBody(`{"configured": true, "kind": "memory", "note": "note-sentinel", "remediation": "remediation-sentinel"}`)
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	ts := got.TraceStore
	if ts == nil {
		t.Fatalf("TraceStore = nil, want the decoded object")
	}
	if !ts.Configured || ts.Kind != "memory" || ts.Note != "note-sentinel" || ts.Remediation != "remediation-sentinel" {
		t.Errorf("TraceStore = %+v, want every field decoded", *ts)
	}
}

// TestDoctorOnboarding_TraceStoreAbsentOrNull_EmitsNoRung pins the pointer: an
// absent key (older fishhawkd) and an explicit null both draw NO rung.
func TestDoctorOnboarding_TraceStoreAbsentOrNull_EmitsNoRung(t *testing.T) {
	for name, body := range map[string]string{
		"absent": traceStoreBody(""),
		"null":   traceStoreBody("null"),
	} {
		t.Run(name, func(t *testing.T) {
			var decoded onboardingReadiness
			if err := json.Unmarshal([]byte(body), &decoded); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if decoded.TraceStore != nil {
				t.Errorf("TraceStore = %+v, want nil", *decoded.TraceStore)
			}
			if r, ok := traceStoreRungFrom(t, body); ok {
				t.Errorf("trace store rung emitted for %s: %+v", name, r)
			}
		})
	}
}

func TestDoctorOnboarding_TraceStoreNone_FailsNamingBucket(t *testing.T) {
	r, ok := traceStoreRungFrom(t, traceStoreBody(`{"configured": false, "kind": "none", "note": "n", "remediation": "set FISHHAWKD_S3_BUCKET and run make s3-init"}`))
	if !ok {
		t.Fatalf("no trace store rung for kind none")
	}
	if r.status != "fail" {
		t.Errorf("status = %q, want fail", r.status)
	}
	if !strings.Contains(r.remediate, "FISHHAWKD_S3_BUCKET") {
		t.Errorf("remediate = %q, want it to name FISHHAWKD_S3_BUCKET", r.remediate)
	}
	if !strings.Contains(r.detail, "503") {
		t.Errorf("detail = %q, want the 503 consequence", r.detail)
	}
}

func TestDoctorOnboarding_TraceStoreMemory_WarnsEphemeral(t *testing.T) {
	r, ok := traceStoreRungFrom(t, traceStoreBody(`{"configured": true, "kind": "memory", "note": "the in-memory store is EPHEMERAL"}`))
	if !ok {
		t.Fatalf("no trace store rung for kind memory")
	}
	if r.status != "warn" {
		t.Errorf("status = %q, want warn", r.status)
	}
	if !strings.Contains(r.detail, "ephemeral") || !strings.Contains(r.remediate, "EPHEMERAL") {
		t.Errorf("rung = %+v, want the ephemerality named", r)
	}
}

// TestDoctorOnboarding_TraceStoreMemory_EmptyNoteFallback pins the DEFENSIVE
// branch of the memory rung: a backend that serves kind "memory" with no
// note (an older build, or a note dropped on the wire) must still render the
// ephemerality — and, since E45.76 / #3601, must attribute the store to BOTH
// knobs. A fallback naming only --dev-fixtures would point an operator at the
// flag that ALSO denies every forge write, which is the trap this epic closes.
func TestDoctorOnboarding_TraceStoreMemory_EmptyNoteFallback(t *testing.T) {
	r, ok := traceStoreRungFrom(t, traceStoreBody(`{"configured": true, "kind": "memory"}`))
	if !ok {
		t.Fatalf("no trace store rung for kind memory with an empty note")
	}
	if r.status != "warn" {
		t.Errorf("status = %q, want warn", r.status)
	}
	for _, want := range []string{"EPHEMERAL", "--dev-fixtures", "--dev-trace-store", "FISHHAWKD_S3_BUCKET"} {
		if !strings.Contains(r.remediate, want) {
			t.Errorf("remediate = %q, want it to name %q", r.remediate, want)
		}
	}
}

func TestDoctorOnboarding_TraceStoreS3_Passes(t *testing.T) {
	for _, kind := range []string{"s3", "other"} {
		r, ok := traceStoreRungFrom(t, traceStoreBody(`{"configured": true, "kind": "`+kind+`"}`))
		if !ok {
			t.Fatalf("no trace store rung for kind %s", kind)
		}
		if r.status != "ok" || r.detail != kind {
			t.Errorf("kind %s: rung = %+v, want ok with detail %q", kind, r, kind)
		}
	}
}

// --- review_grounding rung (E45.90 / #3625) ---
//
// FIXTURE-based (literal bodies), like the trace_store cases above: the cli
// module cannot import the backend handler. The served-body cross-boundary
// seam lives in backend/internal/server/onboarding_test.go
// (TestOnboardingReadiness_ReviewGrounding_SurvivesMCPMirrorDecode).

// reviewGroundingBody is a readiness body carrying the given review_grounding
// JSON object (or no key at all when rg is empty).
func reviewGroundingBody(rg string) string {
	tail := ""
	if rg != "" {
		tail = `, "review_grounding": ` + rg
	}
	return `{"repo": "owner/name", "app": {"installed": true}, "spec": {"source": "fetched", "valid": true},
	  "reviewers": [], "scopes": {"adequate": true}` + tail + `}`
}

func reviewGroundingRungFrom(t *testing.T, body string) (checkResult, bool) {
	t.Helper()
	for _, r := range readinessRungs(t, "owner/name", body) {
		if r.label == "review grounding" {
			return r, true
		}
	}
	return checkResult{}, false
}

// TestDoctorOnboarding_ReviewGroundingMirrorsBackendTags decodes a body in
// which EVERY review_grounding field — including every field of the nested
// adapter row — carries a distinct non-empty value, so a tag typo cannot pass
// on zero values.
func TestDoctorOnboarding_ReviewGroundingMirrorsBackendTags(t *testing.T) {
	var got onboardingReadiness
	body := reviewGroundingBody(`{"enabled": true,
	  "adapters": [{"adapter": "adapter-sentinel", "bound": "bound-sentinel", "note": "adapter-note-sentinel"}],
	  "note": "note-sentinel", "remediation": "remediation-sentinel"}`)
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	rg := got.ReviewGrounding
	if rg == nil {
		t.Fatalf("ReviewGrounding = nil, want the decoded object")
	}
	if !rg.Enabled || rg.Note != "note-sentinel" || rg.Remediation != "remediation-sentinel" {
		t.Errorf("ReviewGrounding = %+v, want every scalar decoded", *rg)
	}
	if len(rg.Adapters) != 1 {
		t.Fatalf("Adapters = %+v, want exactly one decoded row", rg.Adapters)
	}
	a := rg.Adapters[0]
	if a.Adapter != "adapter-sentinel" || a.Bound != "bound-sentinel" || a.Note != "adapter-note-sentinel" {
		t.Errorf("Adapters[0] = %+v, want every field decoded", a)
	}
}

// TestDoctorOnboarding_ReviewGroundingAbsentDrawsNoRung is the COUNTERFACTUAL
// VEHICLE for the one control this change adds: the `if rg == nil` guard in
// reviewGroundingRung. An absent key (a pre-#3625 fishhawkd) and an explicit
// null both decode to nil and must draw NO rung — absence means the backend
// cannot answer, which is NOT the 'off' verdict it never made.
//
// The bad state is seeded BY CONSTRUCTION from a readiness body literal that
// simply omits the key, never by calling the guard in the test's own setup, so
// deleting the guard lands the RED on the behavioral assertion below.
func TestDoctorOnboarding_ReviewGroundingAbsentDrawsNoRung(t *testing.T) {
	for name, body := range map[string]string{
		"absent": reviewGroundingBody(""),
		"null":   reviewGroundingBody("null"),
	} {
		t.Run(name, func(t *testing.T) {
			var decoded onboardingReadiness
			if err := json.Unmarshal([]byte(body), &decoded); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if decoded.ReviewGrounding != nil {
				t.Errorf("ReviewGrounding = %+v, want nil", *decoded.ReviewGrounding)
			}
			if r, ok := reviewGroundingRungFrom(t, body); ok {
				t.Errorf("review grounding rung emitted for %s: %+v", name, r)
			}
		})
	}
}

// TestDoctorOnboarding_ReviewGroundingOff_IsOkWithTheFlagHint pins the
// DEFAULT-posture branch: grounding off renders status OK — never warn, since
// off is the supported default and a warn would nag every correctly configured
// deployment — with the detail naming the diff-only consequence and the hint
// carrying the literal an operator greps for.
func TestDoctorOnboarding_ReviewGroundingOff_IsOkWithTheFlagHint(t *testing.T) {
	r, ok := reviewGroundingRungFrom(t, reviewGroundingBody(`{"enabled": false,
	  "adapters": [{"adapter": "codex", "bound": "confined"}, {"adapter": "claude", "bound": "blocklist"}],
	  "note": "reviews are DIFF-ONLY",
	  "remediation": "set FISHHAWKD_REVIEW_GROUNDING=true on a single-tenant host; codex gets confinement, claude gets a blocklist"}`))
	if !ok {
		t.Fatalf("no review grounding rung for enabled:false")
	}
	if r.status != "ok" {
		t.Errorf("status = %q, want ok — off is the supported default, not a warning", r.status)
	}
	if r.detail != "off (reviews are diff-only)" {
		t.Errorf("detail = %q, want the diff-only consequence named", r.detail)
	}
	if !strings.Contains(r.remediate, "FISHHAWKD_REVIEW_GROUNDING") {
		t.Errorf("remediate = %q, want it to name FISHHAWKD_REVIEW_GROUNDING", r.remediate)
	}
}

// TestDoctorOnboarding_ReviewGroundingOff_EmptyRemediationFallback pins the
// DEFENSIVE branch of the off rung: a backend that serves enabled:false with
// no remediation (an older build, or a field dropped on the wire) must STILL
// name the flag and the per-adapter asymmetry — the rung exists to surface the
// switch, so a silent hint would defeat its whole purpose.
func TestDoctorOnboarding_ReviewGroundingOff_EmptyRemediationFallback(t *testing.T) {
	r, ok := reviewGroundingRungFrom(t, reviewGroundingBody(`{"enabled": false}`))
	if !ok {
		t.Fatalf("no review grounding rung for enabled:false with an empty remediation")
	}
	if r.status != "ok" {
		t.Errorf("status = %q, want ok", r.status)
	}
	for _, want := range []string{"FISHHAWKD_REVIEW_GROUNDING=true", "codex", "confinement", "claude", "antigravity", "blocklist"} {
		if !strings.Contains(r.remediate, want) {
			t.Errorf("remediate = %q, want it to name %q", r.remediate, want)
		}
	}
}

// TestDoctorOnboarding_ReviewGroundingOn_NamesBothBounds pins the enabled
// branch: status ok, with the detail naming EACH adapter's bound in its own
// terms. Collapsing the asymmetry into one word would fail here.
func TestDoctorOnboarding_ReviewGroundingOn_NamesBothBounds(t *testing.T) {
	r, ok := reviewGroundingRungFrom(t, reviewGroundingBody(`{"enabled": true,
	  "adapters": [{"adapter": "codex", "bound": "confined"}, {"adapter": "claude", "bound": "blocklist"}, {"adapter": "antigravity", "bound": "blocklist"}],
	  "remediation": "claude and antigravity use a tool-layer blocklist, not confinement"}`))
	if !ok {
		t.Fatalf("no review grounding rung for enabled:true")
	}
	if r.status != "ok" {
		t.Errorf("status = %q, want ok", r.status)
	}
	for _, want := range []string{"codex: confined", "claude: blocklist", "antigravity: blocklist"} {
		if !strings.Contains(r.detail, want) {
			t.Errorf("detail = %q, want it to name %q", r.detail, want)
		}
	}
	if !strings.Contains(r.remediate, "not confinement") {
		t.Errorf("remediate = %q, want the asymmetry caveat", r.remediate)
	}
}

// TestDoctorOnboarding_ReviewGroundingOn_EmptyAdaptersFallback pins the
// DEFENSIVE branch of the on rung: a backend serving enabled:true with NO
// adapter rows (an older build, or the list dropped on the wire) renders the
// bare "on" detail rather than an empty parenthesis, and still carries the
// asymmetry caveat in the hint.
func TestDoctorOnboarding_ReviewGroundingOn_EmptyAdaptersFallback(t *testing.T) {
	r, ok := reviewGroundingRungFrom(t, reviewGroundingBody(`{"enabled": true}`))
	if !ok {
		t.Fatalf("no review grounding rung for enabled:true with no adapters")
	}
	if r.status != "ok" || r.detail != "on" {
		t.Errorf("rung = %+v, want status ok with detail %q", r, "on")
	}
	if !strings.Contains(r.remediate, "not equivalent") {
		t.Errorf("remediate = %q, want the asymmetry caveat", r.remediate)
	}
}

// TestDoctorOnboarding_ReviewGroundingBoundSummary_UnknownBound pins the last
// defensive branch: an adapter row whose bound the backend left EMPTY renders
// "unknown bound" rather than a dangling "codex: ", so a malformed row is
// visible instead of silently reading as a bound with no name.
func TestDoctorOnboarding_ReviewGroundingBoundSummary_UnknownBound(t *testing.T) {
	got := reviewGroundingBoundSummary([]reviewGroundingAdapterBound{{Adapter: "codex"}})
	if got != "codex: unknown bound" {
		t.Errorf("reviewGroundingBoundSummary = %q, want %q", got, "codex: unknown bound")
	}
	if reviewGroundingBoundSummary(nil) != "" {
		t.Errorf("an empty adapter list must summarise to the empty string")
	}
}

// TestDoctorOnboarding_ReviewGroundingOff_DoesNotMoveTheAggregate is the
// NO-NAG invariant, and it is the shipped-behavior done-means assertion for
// the operator's "keep the default OFF" condition: the doctor's aggregate
// verdict — the fail/warn counts doctor.go derives its summary line and exit
// code from — is IDENTICAL whether the rung is absent or present-and-off. A
// no-op touch that rendered the rung as warn would pass the
// scope-completeness gate and fail HERE.
func TestDoctorOnboarding_ReviewGroundingOff_DoesNotMoveTheAggregate(t *testing.T) {
	tally := func(rungs []checkResult) (fails, warns int) {
		for _, r := range rungs {
			switch r.status {
			case "fail":
				fails++
			case "warn":
				warns++
			}
		}
		return fails, warns
	}
	absentF, absentW := tally(readinessRungs(t, "owner/name", reviewGroundingBody("")))
	offRungs := readinessRungs(t, "owner/name", reviewGroundingBody(`{"enabled": false,
	  "adapters": [{"adapter": "codex", "bound": "confined"}, {"adapter": "claude", "bound": "blocklist"}],
	  "note": "reviews are DIFF-ONLY", "remediation": "set FISHHAWKD_REVIEW_GROUNDING=true"}`))
	offF, offW := tally(offRungs)
	if offF != absentF || offW != absentW {
		t.Errorf("present-and-off moved the aggregate: fails %d->%d, warns %d->%d; the default posture must not nag",
			absentF, offF, absentW, offW)
	}
	// Anti-vacuity: the two tallies agreeing must not be because the rung was
	// never rendered in the "off" case.
	var found bool
	for _, r := range offRungs {
		if r.label == "review grounding" {
			found = true
		}
	}
	if !found {
		t.Fatal("the off body must actually render a review grounding rung; otherwise the tallies agree vacuously")
	}
}

// --- work_item_provider rung (E45.94 / #3646) ---

// workItemProviderBody builds an otherwise all-green readiness body carrying
// the given work_item_provider object verbatim; an empty wp omits the key
// entirely (the pre-#3646 fishhawkd shape).
func workItemProviderBody(wp string) string {
	tail := ""
	if wp != "" {
		tail = `, "work_item_provider": ` + wp
	}
	return `{"repo": "owner/name", "app": {"installed": true}, "spec": {"source": "fetched", "valid": true},
	  "reviewers": [], "scopes": {"adequate": true}` + tail + `}`
}

func workItemProviderRungFrom(t *testing.T, body string) (checkResult, bool) {
	t.Helper()
	for _, r := range readinessRungs(t, "owner/name", body) {
		if r.label == "work-item provider registered" {
			return r, true
		}
	}
	return checkResult{}, false
}

// TestDoctorOnboarding_WorkItemProviderMirrorsBackendTags decodes a body in
// which EVERY work_item_provider field — including a MULTI-element registered
// array — carries a distinct non-empty value, so a tag typo cannot pass on
// zero values.
func TestDoctorOnboarding_WorkItemProviderMirrorsBackendTags(t *testing.T) {
	var got onboardingReadiness
	body := workItemProviderBody(`{"status": "status-sentinel", "provider": "provider-sentinel",
	  "registered": ["reg-one-sentinel", "reg-two-sentinel"], "reason": "reason-sentinel",
	  "note": "note-sentinel", "missing_hint": "hint-sentinel"}`)
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	wp := got.WorkItemProvider
	if wp == nil {
		t.Fatalf("WorkItemProvider = nil, want the decoded object")
	}
	for _, f := range []struct{ name, got, want string }{
		{"Status", wp.Status, "status-sentinel"},
		{"Provider", wp.Provider, "provider-sentinel"},
		{"Reason", wp.Reason, "reason-sentinel"},
		{"Note", wp.Note, "note-sentinel"},
		{"MissingHint", wp.MissingHint, "hint-sentinel"},
	} {
		if f.got != f.want {
			t.Errorf("%s = %q, want %q", f.name, f.got, f.want)
		}
	}
	want := []string{"reg-one-sentinel", "reg-two-sentinel"}
	if len(wp.Registered) != len(want) {
		t.Fatalf("Registered = %v, want %v", wp.Registered, want)
	}
	for i, id := range want {
		if wp.Registered[i] != id {
			t.Errorf("Registered[%d] = %q, want %q", i, wp.Registered[i], id)
		}
	}
}

// TestDoctorOnboarding_WorkItemProviderAbsentDrawsNoRung pins the pointer: an
// omitted key (a pre-#3646 fishhawkd) and an explicit JSON null both draw NO
// rung. A value-typed mirror would render an out-of-enum empty status and —
// because this rung CAN fail — would fail the command against a backend that
// made no claim at all.
func TestDoctorOnboarding_WorkItemProviderAbsentDrawsNoRung(t *testing.T) {
	for name, body := range map[string]string{
		"absent": workItemProviderBody(""),
		"null":   workItemProviderBody("null"),
	} {
		t.Run(name, func(t *testing.T) {
			if rung, ok := workItemProviderRungFrom(t, body); ok {
				t.Errorf("rung rendered = %+v, want none", rung)
			}
		})
	}
}

// TestDoctorOnboarding_WorkItemProviderRegistered_IsOk pins the happy path:
// the rung is ok and names the resolved provider.
func TestDoctorOnboarding_WorkItemProviderRegistered_IsOk(t *testing.T) {
	rung, ok := workItemProviderRungFrom(t, workItemProviderBody(
		`{"status": "registered", "provider": "github_projects", "registered": ["github_projects"]}`))
	if !ok {
		t.Fatal("no work-item provider rung rendered")
	}
	if rung.status != "ok" {
		t.Errorf("status = %q, want ok (detail: %s)", rung.status, rung.detail)
	}
	if !strings.Contains(rung.detail, "github_projects") {
		t.Errorf("detail = %q, want it to name the resolved provider", rung.detail)
	}
}

// TestDoctorOnboarding_WorkItemProviderUnregistered_FailsNamingTheHint pins the
// FAILURE state: the rung is "fail" (not a warn, not data), names the provider,
// names the registered set, states the 501 consequence, and carries the
// server's missing_hint verbatim as the remediation.
func TestDoctorOnboarding_WorkItemProviderUnregistered_FailsNamingTheHint(t *testing.T) {
	rung, ok := workItemProviderRungFrom(t, workItemProviderBody(
		`{"status": "unregistered", "provider": "jira", "registered": ["github_projects"],
		  "note": "501 provider_unimplemented",
		  "missing_hint": "set FISHHAWKD_JIRA_BASE_URL, FISHHAWKD_JIRA_EMAIL and FISHHAWKD_JIRA_API_TOKEN"}`))
	if !ok {
		t.Fatal("no work-item provider rung rendered")
	}
	if rung.status != "fail" {
		t.Fatalf("status = %q, want fail — a resolved-but-unregistered provider reads as a FAILURE, not data (detail: %s)",
			rung.status, rung.detail)
	}
	for _, want := range []string{"jira", "github_projects", "501 provider_unimplemented"} {
		if !strings.Contains(rung.detail, want) {
			t.Errorf("detail = %q, want it to contain %q", rung.detail, want)
		}
	}
	if rung.remediate != "set FISHHAWKD_JIRA_BASE_URL, FISHHAWKD_JIRA_EMAIL and FISHHAWKD_JIRA_API_TOKEN" {
		t.Errorf("remediate = %q, want the server's missing_hint verbatim", rung.remediate)
	}
}

// TestDoctorOnboarding_WorkItemProviderUnregistered_EmptyHintFallback pins the
// local fallback: with no server hint the rung still fails and still carries an
// actionable remediation naming the startup-registration contract. It also pins
// the EMPTY-registry rendering, which must not claim a registered set exists.
func TestDoctorOnboarding_WorkItemProviderUnregistered_EmptyHintFallback(t *testing.T) {
	rung, ok := workItemProviderRungFrom(t, workItemProviderBody(
		`{"status": "unregistered", "provider": "github_projects", "registered": []}`))
	if !ok {
		t.Fatal("no work-item provider rung rendered")
	}
	if rung.status != "fail" {
		t.Fatalf("status = %q, want fail", rung.status)
	}
	if strings.TrimSpace(rung.remediate) == "" {
		t.Error("remediate = empty, want the local fallback when the server hint is absent")
	}
	if !strings.Contains(rung.remediate, "restart") {
		t.Errorf("remediate = %q, want the fallback to name the restart requirement", rung.remediate)
	}
	if !strings.Contains(rung.detail, "no work-item provider is registered at all") {
		t.Errorf("detail = %q, want the empty-registry rendering", rung.detail)
	}
}

// TestDoctorOnboarding_WorkItemProviderUnknown_WarnsAndIsNotAClaim pins the
// FAIL-CLOSED state: unknown warns (never passes, never fails), names the
// reason, and the RENDERED remediation explicitly states the non-claim.
func TestDoctorOnboarding_WorkItemProviderUnknown_WarnsAndIsNotAClaim(t *testing.T) {
	rung, ok := workItemProviderRungFrom(t, workItemProviderBody(
		`{"status": "unknown", "registered": ["github_projects"], "reason": "conventions_unresolved",
		  "note": "not evidence", "missing_hint": "check .fishhawk/work-management.yaml"}`))
	if !ok {
		t.Fatal("no work-item provider rung rendered")
	}
	if rung.status != "warn" {
		t.Fatalf("status = %q, want warn — an unsettled question is neither a pass nor a failure (detail: %s)",
			rung.status, rung.detail)
	}
	if !strings.Contains(rung.detail, "conventions_unresolved") {
		t.Errorf("detail = %q, want it to name the reason", rung.detail)
	}
	if !strings.Contains(rung.remediate, "NOT evidence that the provider is unregistered") {
		t.Errorf("remediate = %q, want it to state that unknown is not evidence the provider is unregistered", rung.remediate)
	}
}

// TestDoctorOnboarding_WorkItemProviderUnrecognisedStatus_WarnsNotFails pins
// the forward-compatibility branch: a status this build does not recognise
// takes the unsettled path — warn, never a PASS. Rendering an unknown future
// verdict as ok would silently green a deployment on a verdict this build
// cannot read.
func TestDoctorOnboarding_WorkItemProviderUnrecognisedStatus_WarnsNotFails(t *testing.T) {
	rung, ok := workItemProviderRungFrom(t, workItemProviderBody(
		`{"status": "some_future_status", "provider": "github_projects", "registered": ["github_projects"]}`))
	if !ok {
		t.Fatal("no work-item provider rung rendered")
	}
	if rung.status != "warn" {
		t.Errorf("status = %q, want warn for an unrecognised status (detail: %s)", rung.status, rung.detail)
	}
	if rung.status == "ok" {
		t.Error("an unrecognised status rendered as a PASS")
	}
}

// TestDoctorOnboarding_WorkItemProviderUnregistered_MovesTheAggregate is the
// counterpart of TestDoctorOnboarding_ReviewGroundingOff_DoesNotMoveTheAggregate:
// where that rung must NEVER move the doctor's aggregate, this one MUST — the
// fail status has to reach the fail/warn tally doctor.go derives its summary
// line and exit code from, which is the whole point of #3646's "should read as
// a failure, not as data".
func TestDoctorOnboarding_WorkItemProviderUnregistered_MovesTheAggregate(t *testing.T) {
	tally := func(rungs []checkResult) (fails, warns int) {
		for _, r := range rungs {
			switch r.status {
			case "fail":
				fails++
			case "warn":
				warns++
			}
		}
		return fails, warns
	}
	absentF, _ := tally(readinessRungs(t, "owner/name", workItemProviderBody("")))
	unregRungs := readinessRungs(t, "owner/name", workItemProviderBody(
		`{"status": "unregistered", "provider": "jira", "registered": ["github_projects"],
		  "note": "501 provider_unimplemented", "missing_hint": "set FISHHAWKD_JIRA_BASE_URL"}`))
	unregF, _ := tally(unregRungs)
	if unregF != absentF+1 {
		t.Errorf("unregistered did not move the aggregate: fails %d -> %d, want %d; an unregistered provider must read as a FAILURE",
			absentF, unregF, absentF+1)
	}
	// Anti-vacuity: the extra fail must be THIS rung, not some other one.
	var found bool
	for _, r := range unregRungs {
		if r.label == "work-item provider registered" {
			found = true
			if r.status != "fail" {
				t.Errorf("the work-item provider rung is %q, want fail", r.status)
			}
		}
	}
	if !found {
		t.Fatal("the unregistered body must actually render a work-item provider rung; otherwise the tally moved for another reason")
	}
	// The registered verdict must NOT move it, so the failure is attributable
	// to the unregistered classification and not to the rung's mere presence.
	okF, _ := tally(readinessRungs(t, "owner/name", workItemProviderBody(
		`{"status": "registered", "provider": "github_projects", "registered": ["github_projects"]}`)))
	if okF != absentF {
		t.Errorf("a REGISTERED verdict moved the aggregate: fails %d -> %d, want unchanged", absentF, okF)
	}
}

// TestCheckOnboardingReadiness_DecodesSubject: scopes.subject and
// scopes.credential_kind (#5227) reach the readinessOutcome the token rung
// reads; an older fishhawkd that serves neither key leaves both empty.
func TestCheckOnboardingReadiness_DecodesSubject(t *testing.T) {
	for _, tc := range []struct {
		name, scopes, wantSubject, wantKind string
	}{
		{"served", `{"adequate":true,"required":["read:runs"],"missing":[],"subject":"github:alice","credential_kind":"static"}`,
			"github:alice", "static"},
		{"older backend", `{"adequate":true,"required":["read:runs"],"missing":[]}`, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"repo":"kuhlman-labs/fishhawk","app":{"installed":true},"spec":{"source":"fetched","valid":true},"scopes":` + tc.scopes + `}`
			withFakeDoctorHTTP(t, func(_ *http.Request) (*http.Response, error) {
				return fakeHTTPResponse(http.StatusOK, body), nil
			})
			_, outcome := checkOnboardingReadiness("http://localhost:8080", "fhk_x", "kuhlman-labs/fishhawk")
			if !outcome.answered {
				t.Fatal("answered = false on an authoritative 200")
			}
			if outcome.subject != tc.wantSubject || outcome.credentialKind != tc.wantKind {
				t.Errorf("outcome = (%q, %q), want (%q, %q)", outcome.subject, outcome.credentialKind, tc.wantSubject, tc.wantKind)
			}
		})
	}
}
