package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.yaml.in/yaml/v3"

	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/configsource"
	"github.com/kuhlman-labs/fishhawk/backend/internal/dispatcherheartbeat"
	"github.com/kuhlman-labs/fishhawk/backend/internal/hostdispatcher"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/scaffold"
	"github.com/kuhlman-labs/fishhawk/backend/internal/server"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
	"github.com/kuhlman-labs/fishhawk/backend/internal/workmgmt"
)

// --- fishhawk_doctor (E29.6 / #1506) ---

// doctorFakeBackend is a self-contained backend stub for the doctor tool: it
// serves only GET /v0/onboarding/readiness. lastRepo / lastForge capture the
// last repo and forge query values so tests assert the env fallbacks and the
// forge passthrough (E45.43 / #3348); status drives the HTTP status
// (default 200); errBody, when set, is written verbatim for the error-path
// tests; rawBody, when set, is written verbatim as a 200 body so a test can
// serve a payload the Go struct cannot express (a response that OMITS
// merge_gate, as a pre-#3161 fishhawkd does); resp overrides the default
// echoed report. It also serves GET /v0/host-dispatchers/{host}/capacity
// (#5615): capHosts records each requested host; capStatus (0: 404, an
// older fishhawkd) and capBody drive the answer, and capHandler, when set,
// replaces it.
type doctorFakeBackend struct {
	mu         sync.Mutex
	lastRepo   string
	lastForge  string
	calls      int
	status     int
	errBody    string
	rawBody    string
	resp       *OnboardingReadinessReport
	capHosts   []string
	capStatus  int
	capBody    string
	capHandler http.HandlerFunc
}

func newDoctorFakeBackend(t *testing.T) (*doctorFakeBackend, *httptest.Server) {
	fb := &doctorFakeBackend{status: http.StatusOK}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v0/onboarding/readiness", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fb.mu.Lock()
		fb.calls++
		fb.lastRepo = r.URL.Query().Get("repo")
		fb.lastForge = r.URL.Query().Get("forge")
		status := fb.status
		errBody := fb.errBody
		rawBody := fb.rawBody
		resp := fb.resp
		fb.mu.Unlock()
		w.WriteHeader(status)
		if errBody != "" {
			_, _ = w.Write([]byte(errBody))
			return
		}
		if rawBody != "" {
			_, _ = w.Write([]byte(rawBody))
			return
		}
		if resp == nil {
			resp = &OnboardingReadinessReport{
				Repo: r.URL.Query().Get("repo"),
				App:  OnboardingApp{Installed: true, InstallationID: 4242},
				Spec: OnboardingSpec{Source: "fetched", Valid: true},
				Reviewers: []OnboardingReviewer{
					{Provider: "claudecode", Model: "claude-opus-4-8", Available: true, ModelStatus: "verified", Priced: boolPtr(true)},
				},
				Scopes: OnboardingScopes{
					Adequate: true,
					Required: []string{"read:runs", "write:runs"},
					Missing:  []string{},
				},
			}
		}
		_ = json.NewEncoder(w).Encode(resp)
	})
	mux.HandleFunc("GET /v0/host-dispatchers/{host}/capacity", func(w http.ResponseWriter, r *http.Request) {
		fb.mu.Lock()
		fb.capHosts = append(fb.capHosts, r.PathValue("host"))
		status, body, h := fb.capStatus, fb.capBody, fb.capHandler
		fb.mu.Unlock()
		if h != nil {
			h(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if status == 0 {
			status = http.StatusNotFound
			body = `{"error":{"code":"not_found","message":"404 page not found"}}`
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return fb, srv
}

func TestDoctor_HappyPath_MapsReport(t *testing.T) {
	fb, srv := newDoctorFakeBackend(t)
	r := newResolver(srv, nil)

	_, out, err := r.doctor(context.Background(), nil, DoctorInput{Repo: "kuhlman-labs/fishhawk"})
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	if fb.calls != 1 {
		t.Errorf("backend called %d times, want 1", fb.calls)
	}
	if fb.lastRepo != "kuhlman-labs/fishhawk" {
		t.Errorf("query repo = %q, want kuhlman-labs/fishhawk", fb.lastRepo)
	}
	if !out.Report.App.Installed || out.Report.App.InstallationID != 4242 {
		t.Errorf("App = %+v, want installed with id 4242", out.Report.App)
	}
	if out.Report.Spec.Source != "fetched" || !out.Report.Spec.Valid {
		t.Errorf("Spec = %+v, want fetched+valid", out.Report.Spec)
	}
	if len(out.Report.Reviewers) != 1 || out.Report.Reviewers[0].Provider != "claudecode" {
		t.Errorf("Reviewers = %+v, want one claudecode reviewer", out.Report.Reviewers)
	}
	// The #3578 model-validity fields round-trip: model_status and a non-nil
	// priced pointer.
	if rv := out.Report.Reviewers[0]; rv.ModelStatus != "verified" || rv.Priced == nil || !*rv.Priced {
		t.Errorf("reviewer model fields = %+v, want model_status=verified priced=&true", rv)
	}
	if !out.Report.Scopes.Adequate {
		t.Errorf("Scopes.Adequate = false, want true")
	}
}

// TestDoctor_ReviewerModelFields_RoundTrip pins the #3578 mirror: a payload
// carrying priced:false maps to a non-nil false pointer, and a payload OMITTING
// priced maps to nil — the three-state distinction the CLI rendering keys on.
func TestDoctor_ReviewerModelFields_RoundTrip(t *testing.T) {
	fb, srv := newDoctorFakeBackend(t)
	fb.rawBody = `{
	  "repo": "kuhlman-labs/fishhawk",
	  "app": {"installed": true, "installation_id": 4242},
	  "spec": {"source": "fetched", "valid": true},
	  "reviewers": [
	    {"provider": "codex", "model": "gpt-mystery", "available": true, "model_status": "verified", "model_hint": "unpriced: usage under this model is recorded at $0 (estimated)", "priced": false},
	    {"provider": "anthropic", "available": true}
	  ],
	  "scopes": {"adequate": true, "required": [], "missing": []}
	}`
	r := newResolver(srv, nil)

	_, out, err := r.doctor(context.Background(), nil, DoctorInput{Repo: "kuhlman-labs/fishhawk"})
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	if len(out.Report.Reviewers) != 2 {
		t.Fatalf("Reviewers = %d, want 2", len(out.Report.Reviewers))
	}
	unpriced := out.Report.Reviewers[0]
	if unpriced.Priced == nil || *unpriced.Priced {
		t.Errorf("codex Priced = %v, want a non-nil false pointer", unpriced.Priced)
	}
	if unpriced.ModelStatus != "verified" || !strings.Contains(unpriced.ModelHint, "$0") {
		t.Errorf("codex model fields = %+v, want verified + $0 hint", unpriced)
	}
	if omitted := out.Report.Reviewers[1]; omitted.Priced != nil {
		t.Errorf("anthropic Priced = %v, want nil (priced omitted from the payload)", omitted.Priced)
	}
}

func TestDoctor_RepoFromEnv(t *testing.T) {
	fb, srv := newDoctorFakeBackend(t)
	r := newResolver(srv, map[string]string{"GITHUB_REPOSITORY": "kuhlman-labs/fishhawk"})

	_, _, err := r.doctor(context.Background(), nil, DoctorInput{})
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	if fb.lastRepo != "kuhlman-labs/fishhawk" {
		t.Errorf("query repo = %q, want env fallback", fb.lastRepo)
	}
	if fb.lastForge != "" {
		t.Errorf("query forge = %q, want empty (GITHUB_REPOSITORY implies no forge default)", fb.lastForge)
	}
}

// TestDoctor_ForgePassthrough: an explicit forge input and a nested GitLab
// path reach the backend query untouched (E45.43 / #3348).
func TestDoctor_ForgePassthrough(t *testing.T) {
	fb, srv := newDoctorFakeBackend(t)
	r := newResolver(srv, nil)

	const nested = "gitlab-com/customer-success/solutions-architecture/coe/gitlab-migrator"
	_, _, err := r.doctor(context.Background(), nil, DoctorInput{Repo: nested, Forge: "gitlab"})
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	if fb.lastRepo != nested {
		t.Errorf("query repo = %q, want the nested path untouched", fb.lastRepo)
	}
	if fb.lastForge != "gitlab" {
		t.Errorf("query forge = %q, want gitlab", fb.lastForge)
	}
}

// TestDoctor_RepoFromCIProjectPath: with only GitLab CI's CI_PROJECT_PATH set,
// the repo comes from it AND forge defaults to gitlab.
func TestDoctor_RepoFromCIProjectPath(t *testing.T) {
	fb, srv := newDoctorFakeBackend(t)
	r := newResolver(srv, map[string]string{"CI_PROJECT_PATH": "acme/platform/widgets"})

	_, _, err := r.doctor(context.Background(), nil, DoctorInput{})
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	if fb.lastRepo != "acme/platform/widgets" {
		t.Errorf("query repo = %q, want CI_PROJECT_PATH fallback", fb.lastRepo)
	}
	if fb.lastForge != "gitlab" {
		t.Errorf("query forge = %q, want gitlab (CI_PROJECT_PATH supplied the repo)", fb.lastForge)
	}
}

// TestDoctor_GitHubRepositoryOutranksCIProjectPath: both env vars set →
// GITHUB_REPOSITORY wins and no forge default is applied.
func TestDoctor_GitHubRepositoryOutranksCIProjectPath(t *testing.T) {
	fb, srv := newDoctorFakeBackend(t)
	r := newResolver(srv, map[string]string{
		"GITHUB_REPOSITORY": "kuhlman-labs/fishhawk",
		"CI_PROJECT_PATH":   "acme/platform/widgets",
	})

	_, _, err := r.doctor(context.Background(), nil, DoctorInput{})
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	if fb.lastRepo != "kuhlman-labs/fishhawk" {
		t.Errorf("query repo = %q, want GITHUB_REPOSITORY to outrank CI_PROJECT_PATH", fb.lastRepo)
	}
	if fb.lastForge != "" {
		t.Errorf("query forge = %q, want empty", fb.lastForge)
	}
}

// TestDoctor_ForgeInputOverridesEnvDefault: CI_PROJECT_PATH supplies the repo
// but an explicit forge:github input outranks the gitlab env default.
func TestDoctor_ForgeInputOverridesEnvDefault(t *testing.T) {
	fb, srv := newDoctorFakeBackend(t)
	r := newResolver(srv, map[string]string{"CI_PROJECT_PATH": "acme/widgets"})

	_, _, err := r.doctor(context.Background(), nil, DoctorInput{Forge: "github"})
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	if fb.lastRepo != "acme/widgets" {
		t.Errorf("query repo = %q, want CI_PROJECT_PATH fallback", fb.lastRepo)
	}
	if fb.lastForge != "github" {
		t.Errorf("query forge = %q, want github (explicit input outranks the env default)", fb.lastForge)
	}
}

func TestDoctor_MissingRepoNoEnv_FailsLocally(t *testing.T) {
	fb, srv := newDoctorFakeBackend(t)
	r := newResolver(srv, nil)

	_, _, err := r.doctor(context.Background(), nil, DoctorInput{})
	if err == nil || !strings.Contains(err.Error(), "repo is required") {
		t.Fatalf("err = %v, want repo-required error", err)
	}
	if fb.calls != 0 {
		t.Errorf("backend called %d times, want 0 (fast local fail)", fb.calls)
	}
}

func TestDoctor_AuthRequired_MapsToolError(t *testing.T) {
	fb, srv := newDoctorFakeBackend(t)
	fb.status = http.StatusUnauthorized
	fb.errBody = `{"error":{"code":"authentication_required","message":"an authenticated token or session is required"}}`
	r := newResolver(srv, nil)

	_, _, err := r.doctor(context.Background(), nil, DoctorInput{Repo: "o/n"})
	if err == nil {
		t.Fatal("want a tool error on a 401")
	}
	if !strings.Contains(err.Error(), "authentication_required") || !strings.Contains(err.Error(), "FISHHAWK_API_TOKEN") {
		t.Errorf("err = %v, want authentication_required + token hint", err)
	}
}

func TestDoctor_ValidationFailed_MapsToolError(t *testing.T) {
	fb, srv := newDoctorFakeBackend(t)
	fb.status = http.StatusBadRequest
	fb.errBody = `{"error":{"code":"validation_failed","message":"repo must be in owner/name format"}}`
	r := newResolver(srv, nil)

	_, _, err := r.doctor(context.Background(), nil, DoctorInput{Repo: "not-a-repo"})
	if err == nil {
		t.Fatal("want a tool error on a 400")
	}
	if !strings.Contains(err.Error(), "validation_failed") || !strings.Contains(err.Error(), "owner/name") {
		t.Errorf("err = %v, want validation_failed + owner/name hint", err)
	}
}

func TestDoctor_UnmappedError_Propagates(t *testing.T) {
	fb, srv := newDoctorFakeBackend(t)
	fb.status = http.StatusInternalServerError
	fb.errBody = `{"error":{"code":"internal","message":"boom"}}`
	r := newResolver(srv, nil)

	_, _, err := r.doctor(context.Background(), nil, DoctorInput{Repo: "o/n"})
	if err == nil {
		t.Fatal("want a tool error on a 500")
	}
	// The default branch surfaces the wrapped apiError without an added hint.
	if !strings.Contains(err.Error(), "onboarding readiness") || !strings.Contains(err.Error(), "HTTP 500") {
		t.Errorf("err = %v, want the generic wrapped error", err)
	}
}

// --- fishhawk_init (E29.6 / #1506) ---

// TestInit_EachPreset_ReturnsValidSpec is the behavioral done-means test: the
// SHIPPED scaffold for every tier must parse AND validate as a workflow spec,
// not merely be non-empty. It crosses the tool handler -> spec.PresetBytes
// in-process path with no HTTP hop (init generates locally).
func TestInit_EachPreset_ReturnsValidSpec(t *testing.T) {
	r := &runResolver{getenv: envFuncFromMap(nil)}
	for _, preset := range []string{"low", "medium", "high"} {
		_, out, err := r.init(context.Background(), nil, InitInput{Preset: preset})
		if err != nil {
			t.Fatalf("init(%q): %v", preset, err)
		}
		if out.Preset != preset {
			t.Errorf("init(%q) Preset = %q", preset, out.Preset)
		}
		if strings.TrimSpace(out.WorkflowYAML) == "" {
			t.Fatalf("init(%q) returned empty WorkflowYAML", preset)
		}
		if out.TargetPath != ".fishhawk/workflows.yaml" {
			t.Errorf("init(%q) TargetPath = %q, want .fishhawk/workflows.yaml", preset, out.TargetPath)
		}
		sp, perr := spec.ParseBytes([]byte(out.WorkflowYAML))
		if perr != nil {
			t.Fatalf("init(%q) scaffold does not parse: %v", preset, perr)
		}
		if verr := spec.Validate(sp); verr != nil {
			t.Fatalf("init(%q) scaffold does not validate: %v", preset, verr)
		}
	}
}

// TestInit_NextStepNamesValidate (E45.65 / #3579): fishhawk_init's output
// must point the agent at fishhawk_validate as the pre-commit check and say
// why fishhawk_doctor cannot stand in (it reads the default branch). RED when
// the NextStep population is deleted.
func TestInit_NextStepNamesValidate(t *testing.T) {
	r := &runResolver{getenv: envFuncFromMap(nil)}
	for _, preset := range []string{"", "low", "medium", "high"} {
		_, out, err := r.init(context.Background(), nil, InitInput{Preset: preset})
		if err != nil {
			t.Fatalf("init(%q): %v", preset, err)
		}
		for _, want := range []string{"fishhawk_validate", "BEFORE committing", "fishhawk_doctor", "DEFAULT BRANCH"} {
			if !strings.Contains(out.NextStep, want) {
				t.Errorf("init(%q) NextStep missing %q: %q", preset, want, out.NextStep)
			}
		}
	}
}

func TestInit_DefaultPresetIsMedium(t *testing.T) {
	r := &runResolver{getenv: envFuncFromMap(nil)}
	_, out, err := r.init(context.Background(), nil, InitInput{})
	if err != nil {
		t.Fatalf("init: %v", err)
	}
	if out.Preset != "medium" {
		t.Errorf("default Preset = %q, want medium", out.Preset)
	}
	// The default must also be a valid spec, not just labeled medium.
	sp, perr := spec.ParseBytes([]byte(out.WorkflowYAML))
	if perr != nil {
		t.Fatalf("default scaffold does not parse: %v", perr)
	}
	if verr := spec.Validate(sp); verr != nil {
		t.Fatalf("default scaffold does not validate: %v", verr)
	}
}

func TestInit_UnknownPreset_FailsCleanly(t *testing.T) {
	r := &runResolver{getenv: envFuncFromMap(nil)}
	_, _, err := r.init(context.Background(), nil, InitInput{Preset: "extreme"})
	if err == nil || !strings.Contains(err.Error(), "unknown preset") {
		t.Fatalf("err = %v, want unknown-preset error", err)
	}
	if !strings.Contains(err.Error(), "low, medium, high") {
		t.Errorf("err = %v, want the valid-tiers hint", err)
	}
}

// TestMCPInit_ReturnsSameFileSetAsCLI (E74.3 / #3718) calls the fishhawk_init
// handler in-process and requires its file set to be EXACTLY the four
// documents the CLI `fishhawk init` writes, each byte-identical to an expected
// value whose ORIGIN is stated below. A returned document with no expected
// source fails the test, as does an expected document the tool omits.
func TestMCPInit_ReturnsSameFileSetAsCLI(t *testing.T) {
	r := &runResolver{getenv: envFuncFromMap(nil)}
	in := InitInput{Preset: "high", ProjectOwner: "acme", ProjectNumber: 7}
	_, out, err := r.init(context.Background(), nil, in)
	if err != nil {
		t.Fatalf("init: %v", err)
	}

	type expected struct {
		origin string
		data   []byte
	}
	want := map[string]expected{}

	// (1) .fishhawk/workflows.yaml — NOT produced by scaffold.Files. Its origin
	// is the canonical preset docs/spec/workflow-preset-high.yaml, which
	// scripts/sync-schemas mirrors into BOTH backend/internal/spec/presets/
	// (fishhawk_init's source, via spec.PresetShapeBytes) and
	// cli/internal/spec/presets/ (the CLI's source, via spec.Generate). The
	// test reads the canonical file and the CLI mirror over the repo root and
	// requires them equal, so the expected bytes are the shared source.
	canonical, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "spec", "workflow-preset-high.yaml"))
	if err != nil {
		t.Fatalf("read canonical preset: %v", err)
	}
	cliPreset, err := os.ReadFile(filepath.Join("..", "..", "..", "cli", "internal", "spec", "presets", "workflow-preset-high.yaml"))
	if err != nil {
		t.Fatalf("read CLI preset mirror: %v", err)
	}
	if !bytes.Equal(canonical, cliPreset) {
		t.Fatal("cli/internal/spec/presets/workflow-preset-high.yaml drifted from docs/spec/: run scripts/sync-schemas")
	}
	want[specFileName] = expected{"docs/spec/workflow-preset-high.yaml (canonical preset; CLI mirror verified equal)", canonical}

	// (2)-(4) .fishhawk/charter.md, .fishhawk/operator.yaml,
	// .fishhawk/work-management.yaml — origin is scaffold.Files for the SAME
	// options the CLI would resolve (autonomy = preset, github_projects with
	// the supplied owner/number). backend/internal/scaffold's templates are
	// held byte-identical to cli/internal/scaffold's by
	// TestScaffoldTemplateParityAcrossModules, so this is the CLI's output too.
	docs, err := scaffold.Files(scaffold.Options{
		Provider: scaffold.ProviderGitHubProjects, Autonomy: "high", ProjectOwner: "acme", ProjectNumber: 7,
	})
	if err != nil {
		t.Fatalf("scaffold.Files: %v", err)
	}
	for _, path := range scaffold.Paths() {
		want[path] = expected{"scaffold.Files (backend mirror of cli/internal/scaffold)", docs[path]}
	}
	if len(want) != 4 {
		t.Fatalf("expected set has %d documents, want 4: %v", len(want), want)
	}

	for path, got := range out.Files {
		exp, ok := want[path]
		if !ok {
			t.Errorf("fishhawk_init returned %s, which has NO expected source: the CLI writes no such file", path)
			continue
		}
		if got != string(exp.data) {
			t.Errorf("%s differs from its expected source %s", path, exp.origin)
		}
	}
	for path := range want {
		if _, ok := out.Files[path]; !ok {
			t.Errorf("fishhawk_init omitted %s", path)
		}
	}

	// The named fields are the same bytes as the files map, at the same paths.
	for path, field := range map[string]struct{ target, data string }{
		specFileName:                {out.TargetPath, out.WorkflowYAML},
		scaffold.CharterPath:        {out.CharterPath, out.CharterMD},
		scaffold.OperatorPath:       {out.OperatorPath, out.OperatorYAML},
		scaffold.WorkManagementPath: {out.WorkManagementPath, out.WorkManagementYAML},
	} {
		if field.target != path {
			t.Errorf("target path field = %q, want %q", field.target, path)
		}
		if field.data != out.Files[path] {
			t.Errorf("named field for %s differs from files[%s]", path, path)
		}
	}
	if out.Forge != "github" || len(out.Incomplete) != 0 {
		t.Errorf("forge = %q incomplete = %v, want github and none", out.Forge, out.Incomplete)
	}
	// The complete github config passes the backend's full semantic parse.
	if _, err := workmgmt.Parse(strings.NewReader(out.WorkManagementYAML)); err != nil {
		t.Errorf("returned work-management config fails workmgmt.Parse: %v", err)
	}
}

// TestInit_ForgeResolution pins each forge branch's rendered connection.
func TestInit_ForgeResolution(t *testing.T) {
	r := &runResolver{getenv: envFuncFromMap(nil)}
	for name, tc := range map[string]struct {
		in         InitInput
		wantForge  string
		provider   string
		wantInWM   string
		incomplete []string
	}{
		"default github, nothing known": {InitInput{}, "github", "github_projects", "FILL ME IN (project.owner, project.number)", []string{"project.owner", "project.number"}},
		"github owner only":             {InitInput{ProjectOwner: "acme"}, "github", "github_projects", "#   owner: acme", []string{"project.number"}},
		"github complete":               {InitInput{Forge: "github", ProjectOwner: "acme", ProjectNumber: 3}, "github", "github_projects", "number: 3", nil},
		"gitlab inferred":               {InitInput{GitLabProject: "grp/sub/proj"}, "gitlab", "gitlab", `project: "grp/sub/proj"`, nil},
		"gitlab explicit, own path":     {InitInput{Forge: "gitlab"}, "gitlab", "gitlab", "gitlab: {}", nil},
	} {
		t.Run(name, func(t *testing.T) {
			_, out, err := r.init(context.Background(), nil, tc.in)
			if err != nil {
				t.Fatalf("init: %v", err)
			}
			if out.Forge != tc.wantForge {
				t.Errorf("forge = %q, want %q", out.Forge, tc.wantForge)
			}
			if !strings.Contains(out.WorkManagementYAML, "provider: "+tc.provider+"\n") {
				t.Errorf("work-management provider is not %s:\n%s", tc.provider, out.WorkManagementYAML)
			}
			if !strings.Contains(out.WorkManagementYAML, tc.wantInWM) {
				t.Errorf("work-management lacks %q:\n%s", tc.wantInWM, out.WorkManagementYAML)
			}
			if !reflect.DeepEqual(out.Incomplete, tc.incomplete) {
				t.Errorf("incomplete = %v, want %v", out.Incomplete, tc.incomplete)
			}
		})
	}
}

// TestInit_ContradictoryForgeInputsFailCleanly pins every fail-closed branch
// of initScaffoldOptions: each returns a tool error naming the conflict and
// no scaffold.
func TestInit_ContradictoryForgeInputsFailCleanly(t *testing.T) {
	r := &runResolver{getenv: envFuncFromMap(nil)}
	for name, tc := range map[string]struct {
		in   InitInput
		want string
	}{
		"unknown forge":            {InitInput{Forge: "bitbucket"}, `unknown forge "bitbucket"`},
		"gitlab_project on github": {InitInput{Forge: "github", GitLabProject: "g/p"}, "gitlab_project is set but forge is github"},
		"owner on gitlab":          {InitInput{Forge: "gitlab", ProjectOwner: "acme"}, "forge is gitlab"},
		"number on gitlab":         {InitInput{GitLabProject: "g/p", ProjectNumber: 2}, "forge is gitlab"},
		"negative number":          {InitInput{ProjectNumber: -1}, "project_number -1 is invalid"},
	} {
		t.Run(name, func(t *testing.T) {
			_, out, err := r.init(context.Background(), nil, tc.in)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one containing %q", err, tc.want)
			}
			if len(out.Files) != 0 || out.CharterMD != "" {
				t.Errorf("a refused init still returned a scaffold: %+v", out.Files)
			}
		})
	}
}

// TestInit_NextStepStatesCharterRule: the next_step carries the charter is
// human-authored / never-overwrite rule, alongside the validate guidance.
func TestInit_NextStepStatesCharterRule(t *testing.T) {
	r := &runResolver{getenv: envFuncFromMap(nil)}
	_, out, err := r.init(context.Background(), nil, InitInput{})
	if err != nil {
		t.Fatalf("init: %v", err)
	}
	for _, want := range []string{
		"four files",
		"ONLY where that path does not already exist",
		"NEVER overwrite an existing .fishhawk/charter.md",
		"The charter is human-authored",
		"FILL every fill-me-in marker",
		"incomplete",
	} {
		if !strings.Contains(out.NextStep, want) {
			t.Errorf("NextStep missing %q: %q", want, out.NextStep)
		}
	}
}

// TestOnboardingSkill_Step2NamesFourFilesAndCharterRule pins the SHIPPED skill
// resource's Step 2 section (E74.3 / #3718): it names all four returned files
// and the never-overwrite charter rule.
func TestOnboardingSkill_Step2NamesFourFilesAndCharterRule(t *testing.T) {
	_, rest, ok := strings.Cut(onboardingSkillMarkdown, "## Step 2")
	if !ok {
		t.Fatal("onboarding skill has no Step 2 section")
	}
	step2, _, _ := strings.Cut(rest, "## Step 3")
	step2 = strings.Join(strings.Fields(step2), " ")
	for _, want := range []string{
		"returns FOUR files",
		"`workflow_yaml` → `.fishhawk/workflows.yaml`",
		"`charter_md` → `.fishhawk/charter.md`",
		"`operator_yaml` → `.fishhawk/operator.yaml`",
		"`work_management_yaml` → `.fishhawk/work-management.yaml`",
		"ONLY where that path does not already exist",
		"**Never overwrite an existing `.fishhawk/charter.md`**",
		"`project_owner` + `project_number`",
	} {
		if !strings.Contains(step2, want) {
			t.Errorf("onboarding skill Step 2 missing %q:\n%s", want, step2)
		}
	}
}

// TestInitToolDescription_DescribesScaffoldFiles pins the SHIPPED description's
// E74.3 claims (#1169: a comment-only touch must not satisfy it).
func TestInitToolDescription_DescribesScaffoldFiles(t *testing.T) {
	desc := strings.Join(strings.Fields(registeredToolDescription(t, "fishhawk_init")), " ")
	for _, want := range []string{
		"charter_md (.fishhawk/charter.md)",
		"human-authored charter SKELETON",
		"never overwrite an existing charter",
		"operator_yaml (.fishhawk/operator.yaml)",
		"work_management_yaml (.fishhawk/work-management.yaml)",
		"files map keyed by path",
		"forge (github | gitlab), project_owner, project_number and gitlab_project",
		"ONLY where its path does not already exist",
	} {
		if !strings.Contains(desc, want) {
			t.Errorf("fishhawk_init description missing %q:\n%s", want, desc)
		}
	}
}

// --- merge gate mirror, check (5) (#3161) ---

// mergeGateServerBody is the LITERAL merge_gate JSON the backend serves — the
// same shape backend/internal/server/onboarding_test.go's end-to-end test
// asserts on the wire. Decoding this body through OnboardingReadinessReport is
// the mirror-drift control: a json-tag typo on the MCP side zero-values the
// field and the assertions below go red.
//
// It lives here rather than in client_test.go because that file carries no
// readiness references at all, while this one already constructs
// OnboardingReadinessReport (operator condition 4b).
const mergeGateServerBody = `{
  "repo": "kuhlman-labs/fishhawk",
  "app": {"installed": true, "installation_id": 12345},
  "spec": {"source": "fetched", "valid": true},
  "reviewers": [],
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

// TestOnboardingReadinessReport_MergeGateMirrorsBackendTags decodes the
// literal backend body and asserts every merge_gate field lands. A tag typo
// silently zero-values one — which is exactly the drift this asserts against.
func TestOnboardingReadinessReport_MergeGateMirrorsBackendTags(t *testing.T) {
	var got OnboardingReadinessReport
	if err := json.Unmarshal([]byte(mergeGateServerBody), &got); err != nil {
		t.Fatalf("decode backend body: %v", err)
	}
	if got.MergeGate == nil {
		t.Fatalf("MergeGate = nil, want the decoded object")
	}
	mg := got.MergeGate
	if mg.Status != "required" {
		t.Errorf("Status = %q, want required", mg.Status)
	}
	if mg.Check != "fishhawk_audit_complete" {
		t.Errorf("Check = %q, want fishhawk_audit_complete", mg.Check)
	}
	if mg.Branch != "main" {
		t.Errorf("Branch = %q, want main", mg.Branch)
	}
	if !mg.Authoritative {
		t.Errorf("Authoritative = false, want true")
	}
	if mg.Bypassable {
		t.Errorf("Bypassable = true, want false (one requiring source has no bypass path)")
	}
	if len(mg.RequiredContexts) != 2 {
		t.Errorf("RequiredContexts = %v, want 2 entries", mg.RequiredContexts)
	}
	if len(mg.Sources) != 2 {
		t.Fatalf("len(Sources) = %d, want 2: %+v", len(mg.Sources), mg.Sources)
	}
	classic, ruleset := mg.Sources[0], mg.Sources[1]
	if classic.Identity != "branch_protection" || !classic.Classic || !classic.EnforceAdmins {
		t.Errorf("Sources[0] = %+v, want the classic source with enforce_admins on", classic)
	}
	if classic.Bypassable {
		t.Errorf("classic Bypassable = true, want false")
	}
	if ruleset.Identity != "ruleset:42" || ruleset.BypassEntries != 2 || !ruleset.Bypassable {
		t.Errorf("Sources[1] = %+v, want ruleset:42 with 2 bypass entries, bypassable", ruleset)
	}
}

// TestDoctor_MergeGate_ReachesToolOutput proves the field survives the whole
// tool path — backend response → apiClient decode → DoctorOutput — rather than
// only the struct decode above.
func TestDoctor_MergeGate_ReachesToolOutput(t *testing.T) {
	fb, srv := newDoctorFakeBackend(t)
	fb.resp = &OnboardingReadinessReport{
		Repo: "kuhlman-labs/fishhawk",
		App:  OnboardingApp{Installed: true, InstallationID: 4242},
		Spec: OnboardingSpec{Source: "fetched", Valid: true},
		Scopes: OnboardingScopes{
			Adequate: true, Required: []string{"read:runs"}, Missing: []string{},
		},
		MergeGate: &OnboardingMergeGate{
			Status: "unknown",
			Check:  "fishhawk_audit_complete",
			Reason: "administration_read_missing",
			Detail: "reading branch protection was refused (403)",
		},
	}
	r := newResolver(srv, nil)

	_, out, err := r.doctor(context.Background(), nil, DoctorInput{Repo: "kuhlman-labs/fishhawk"})
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	if out.Report.MergeGate == nil {
		t.Fatalf("MergeGate = nil, want the served object")
	}
	if out.Report.MergeGate.Status != "unknown" {
		t.Errorf("MergeGate.Status = %q, want unknown", out.Report.MergeGate.Status)
	}
	if out.Report.MergeGate.Reason != "administration_read_missing" {
		t.Errorf("MergeGate.Reason = %q, want administration_read_missing", out.Report.MergeGate.Reason)
	}
	if out.Report.MergeGate.Check != "fishhawk_audit_complete" {
		t.Errorf("MergeGate.Check = %q, want fishhawk_audit_complete", out.Report.MergeGate.Check)
	}
}

// preMergeGateReadinessBody is the LITERAL 200 body a PRE-#3161 fishhawkd
// serves: every field this build knows EXCEPT merge_gate, which that backend
// has no code to emit. The explicitly supported older-backend compatibility
// path — the one the CLI mirror pins with
// TestDoctorOnboarding_MergeGateAbsent_EmitsNoRung and its explicit-null
// sibling, and the one the MCP mirror had no coverage for at all, which is
// exactly why the value-vs-pointer asymmetry survived review.
//
// It is a raw string rather than an OnboardingReadinessReport because the
// omission is the whole point: the Go struct cannot express "no key".
const preMergeGateReadinessBody = `{
  "repo": "kuhlman-labs/fishhawk",
  "app": {"installed": true, "installation_id": 4242},
  "spec": {"source": "fetched", "valid": true},
  "reviewers": [],
  "scopes": {"adequate": true, "required": ["read:runs"], "missing": []}
}`

// nullMergeGateReadinessBody is the sibling shape: the key is PRESENT but
// JSON null. Absent, null and empty are three distinct states; the first two
// must both resolve to the same "this backend made no claim" outcome, and
// neither may become the third by way of an empty-status verdict.
const nullMergeGateReadinessBody = `{
  "repo": "kuhlman-labs/fishhawk",
  "app": {"installed": true, "installation_id": 4242},
  "spec": {"source": "fetched", "valid": true},
  "reviewers": [],
  "scopes": {"adequate": true, "required": ["read:runs"], "missing": []},
  "merge_gate": null
}`

// TestDoctor_MergeGateAbsent_PreservesAbsence walks the whole MCP tool path
// against a backend response that carries NO merge_gate verdict, and pins the
// invariant the routed regression names: the fishhawk_doctor report NEVER
// carries a merge_gate whose status is the empty string.
//
// The control under test is the POINTER on
// OnboardingReadinessReport.MergeGate. With a value field the decode produces
// a zero-valued struct and DoctorOutput re-emits
// `"merge_gate":{"status":"","check":"",...}` — a verdict outside the
// documented required|not_required|unknown enum that no forge read ever
// established. So the assertion is made on the RE-EMITTED WIRE BYTES, not only
// on the in-memory field: a value field cannot satisfy it, while the in-memory
// check alone would not even compile under the mutation.
func TestDoctor_MergeGateAbsent_PreservesAbsence(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{"key_omitted", preMergeGateReadinessBody},
		{"key_explicit_null", nullMergeGateReadinessBody},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fb, srv := newDoctorFakeBackend(t)
			fb.rawBody = tc.body
			r := newResolver(srv, nil)

			_, out, err := r.doctor(context.Background(), nil, DoctorInput{Repo: "kuhlman-labs/fishhawk"})
			if err != nil {
				t.Fatalf("doctor: %v", err)
			}
			// Prove the body decoded — otherwise an absent merge_gate would be
			// indistinguishable from a wholesale decode failure and the
			// assertion below would pass for the wrong reason.
			if out.Report.Repo != "kuhlman-labs/fishhawk" || !out.Report.App.Installed {
				t.Fatalf("report did not decode: %+v", out.Report)
			}
			if out.Report.MergeGate != nil {
				t.Errorf("MergeGate = %+v, want nil: the backend served no verdict, and nil is not the same claim as status unknown", *out.Report.MergeGate)
			}

			encoded, err := json.Marshal(out)
			if err != nil {
				t.Fatalf("marshal DoctorOutput: %v", err)
			}
			if strings.Contains(string(encoded), "merge_gate") {
				t.Errorf("DoctorOutput re-emits a merge_gate the backend never served:\n%s", encoded)
			}
			if strings.Contains(string(encoded), `"status":""`) {
				t.Errorf("DoctorOutput carries an empty-string status - a verdict outside required|not_required|unknown:\n%s", encoded)
			}
		})
	}
}

// registeredToolDescription returns a tool's WIRE-VISIBLE description, read
// back over an in-memory MCP session through the same registration path
// tools_test.go walks (the once-per-process listing in
// toolregistry_cache_test.go). Reading the shipped string (rather than the source
// literal) is what makes the assertion a done-means test: a comment-only touch
// of onboard.go cannot satisfy it (#1169).
func registeredToolDescription(t *testing.T, name string) string {
	t.Helper()
	return toolRegCacheTool(t, name).Description
}

// TestDoctorToolDescription_DescribesMergeGate pins the SHIPPED tool
// description: it must name the fifth check and state the fail-closed reading
// of `unknown`. A prose-only surface no compiler enforces, so a comment-only
// touch of onboard.go must not satisfy it (#1169).
func TestDoctorToolDescription_DescribesMergeGate(t *testing.T) {
	// Collapse the description's hard wrapping: the shipped string breaks
	// lines at ~80 columns, so a claim is routinely split across two lines.
	// Asserting on short load-bearing fragments of the collapsed text keeps
	// the test from being deleted by the next copy-edit's rewrap.
	desc := strings.Join(strings.Fields(registeredToolDescription(t, "fishhawk_doctor")), " ")
	for _, want := range []string{
		"five server-side-only checks",
		"merge_gate",
		"required | not_required | unknown",
		"NOT evidence the check is unrequired",
		// The corrected backward-compat claim: the key is omitted, not
		// zero-valued, against a pre-#3161 fishhawkd.
		"OMITTED ENTIRELY against an older fishhawkd",
		"never emitted with an empty status",
	} {
		if !strings.Contains(desc, want) {
			t.Errorf("fishhawk_doctor description missing %q:\n%s", want, desc)
		}
	}
	if strings.Contains(desc, "returns four server-side-only checks") {
		t.Errorf("fishhawk_doctor description still says four checks")
	}
}

// TestOnboardingToolDescriptions_NameTheSkillResource pins the #1516
// discoverability sentence on both onboarding tool descriptions: a
// connecting agent reading either tool's description learns the
// fishhawk://onboarding-skill resource exists without operator memory.
func TestOnboardingToolDescriptions_NameTheSkillResource(t *testing.T) {
	doctorDesc := registeredToolDescription(t, "fishhawk_doctor")
	if !strings.Contains(doctorDesc, "fishhawk://onboarding-skill") {
		t.Errorf("fishhawk_doctor description missing fishhawk://onboarding-skill:\n%s", doctorDesc)
	}
	initDesc := registeredToolDescription(t, "fishhawk_init")
	if !strings.Contains(initDesc, "fishhawk://onboarding-skill") {
		t.Errorf("fishhawk_init description missing fishhawk://onboarding-skill:\n%s", initDesc)
	}
	// #3579: init's description must hand off to the pre-commit check, and
	// the check's own description must point back at the skill.
	if !strings.Contains(initDesc, "fishhawk_validate") {
		t.Errorf("fishhawk_init description missing the fishhawk_validate hand-off:\n%s", initDesc)
	}
	validateDesc := registeredToolDescription(t, "fishhawk_validate")
	if !strings.Contains(validateDesc, "fishhawk://onboarding-skill") {
		t.Errorf("fishhawk_validate description missing fishhawk://onboarding-skill:\n%s", validateDesc)
	}
}

// gitlabReadinessBody is a literal gitlab-family backend body (E45.43 /
// #3348): it carries forge, app.note, NO installation_id and NO merge_gate —
// and, since E45.66 / #3580, the GitLab-shaped gitlab_merge_gate sibling, and
// since E45.68 / #3582 app.resolvable plus the gitlab_registration rung.
const gitlabReadinessBody = `{
  "repo": "gitlab-com/customer-success/solutions-architecture/coe/gitlab-migrator",
  "forge": "gitlab",
  "app": {"installed": true, "resolvable": true, "note": "gitlab: installed means a gitlab installation is registered for exactly this project path (fishhawkd installation register — the authorization POST /v0/runs checks) AND the project resolves with the deployment credential (resolvable); no App installation applies on GitLab — see gitlab_registration"},
  "spec": {"source": "fetched", "valid": true},
  "reviewers": [{"provider": "anthropic", "model": "claude-opus-4-8", "available": true}],
  "scopes": {"adequate": true, "required": ["read:runs"], "missing": []},
  "gitlab_merge_gate": {"status": "unknown", "reason": "forbidden", "authoritative": false, "note": "gitlab: ..."},
  "gitlab_registration": {"status": "registered", "project_path": "gitlab-com/customer-success/solutions-architecture/coe/gitlab-migrator", "installation_ref": "gitlab:5", "resolved_ref": "gitlab:5", "ref_matches": true, "note": "gitlab: this rung reports ..."}
}`

// TestOnboardingReadinessReport_GitLabBodyMirrorsBackendTags decodes the
// literal gitlab-family body and asserts the two new fields land (a tag typo
// on either side zero-values one) and MergeGate stays nil.
func TestOnboardingReadinessReport_GitLabBodyMirrorsBackendTags(t *testing.T) {
	var got OnboardingReadinessReport
	if err := json.Unmarshal([]byte(gitlabReadinessBody), &got); err != nil {
		t.Fatalf("decode backend body: %v", err)
	}
	if got.Forge != "gitlab" {
		t.Errorf("Forge = %q, want gitlab", got.Forge)
	}
	if !got.App.Installed || got.App.InstallationID != 0 {
		t.Errorf("App = %+v, want installed with no installation id", got.App)
	}
	if !strings.HasPrefix(got.App.Note, "gitlab: installed means a gitlab installation is registered") {
		t.Errorf("App.Note = %q, want the gitlab note", got.App.Note)
	}
	if got.App.Resolvable == nil || !*got.App.Resolvable {
		t.Errorf("App.Resolvable = %v, want &true", got.App.Resolvable)
	}
	if got.MergeGate != nil {
		t.Errorf("MergeGate = %+v, want nil on a gitlab-family body", *got.MergeGate)
	}
}

// TestDoctor_GitLabReport_ReemitsForgeAndNoteAndNoMergeGate walks the whole
// tool path against the gitlab-family body and asserts the RE-EMITTED WIRE
// BYTES carry "forge":"gitlab" and "note", and NO merge_gate key — the
// deliberate omission on GitLab must survive the mirror exactly as the
// pre-#3161 absence does (TestDoctor_MergeGateAbsent_PreservesAbsence).
func TestDoctor_GitLabReport_ReemitsForgeAndNoteAndNoMergeGate(t *testing.T) {
	fb, srv := newDoctorFakeBackend(t)
	fb.rawBody = gitlabReadinessBody
	r := newResolver(srv, nil)

	_, out, err := r.doctor(context.Background(), nil, DoctorInput{
		Repo: "gitlab-com/customer-success/solutions-architecture/coe/gitlab-migrator", Forge: "gitlab"})
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	if !out.Report.App.Installed {
		t.Fatalf("report did not decode: %+v", out.Report)
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal DoctorOutput: %v", err)
	}
	body := string(encoded)
	if !strings.Contains(body, `"forge":"gitlab"`) {
		t.Errorf("DoctorOutput lacks \"forge\":\"gitlab\":\n%s", body)
	}
	if !strings.Contains(body, `"note":"gitlab: installed means a gitlab installation is registered`) {
		t.Errorf("DoctorOutput lacks the app note:\n%s", body)
	}
	// The QUOTED key: `"merge_gate":` cannot match the sibling
	// `"gitlab_merge_gate":` key the body now carries (E45.66 / #3580), so
	// the omission assertion stays exact rather than tripping on the sibling.
	if strings.Contains(body, `"merge_gate":`) {
		t.Errorf("DoctorOutput re-emits a merge_gate on a gitlab-family report:\n%s", body)
	}
	if strings.Contains(body, "installation_id") {
		t.Errorf("DoctorOutput re-emits an installation_id on a gitlab-family report:\n%s", body)
	}
}

// TestDoctorToolDescription_DescribesForgeFamily pins the SHIPPED description's
// GitLab claims (E45.43 / #3348): the forge input, the CI_PROJECT_PATH
// fallback, and the deliberate merge_gate omission on GitLab.
func TestDoctorToolDescription_DescribesForgeFamily(t *testing.T) {
	desc := strings.Join(strings.Fields(registeredToolDescription(t, "fishhawk_doctor")), " ")
	for _, want := range []string{
		"ALSO OMITTED on a GitLab-family report",
		"CI_PROJECT_PATH",
		"pass forge=gitlab",
		"nested groups",
		"gitlab_merge_gate",
		"pipeline_gated | not_pipeline_gated | unknown",
		"no per-context required status check",
	} {
		if !strings.Contains(desc, want) {
			t.Errorf("fishhawk_doctor description missing %q:\n%s", want, desc)
		}
	}
}

// --- gitlab_merge_gate mirror (E45.66 / #3580) ---

// gitlabMergeGateServerBody is the LITERAL gitlab_merge_gate JSON the backend
// serves on an authoritative read — the shape
// backend/internal/server/onboarding_test.go's
// TestOnboardingReadiness_GitLabMergeGate_EndToEnd asserts on the wire.
// Decoding it through OnboardingReadinessReport is the mirror-drift control:
// a json-tag typo on the MCP side zero-values the field and the assertions
// below go red.
const gitlabMergeGateServerBody = `{
  "repo": "acme/widgets",
  "forge": "gitlab",
  "app": {"installed": true, "resolvable": true, "note": "gitlab: installed means a gitlab installation is registered for exactly this project path (fishhawkd installation register — the authorization POST /v0/runs checks) AND the project resolves with the deployment credential (resolvable); no App installation applies on GitLab — see gitlab_registration"},
  "spec": {"source": "fetched", "valid": true},
  "reviewers": [],
  "scopes": {"adequate": true, "required": ["read:runs"], "missing": []},
  "gitlab_merge_gate": {
    "status": "pipeline_gated",
    "branch": "main",
    "protected": true,
    "matched_rules": ["main", "m*"],
    "allow_force_push": true,
    "push_access_levels": [{"level": 0, "description": "No one"}],
    "merge_access_levels": [{"level": 30, "description": "Developers + Maintainers"}, {"level": 40, "description": "Maintainers"}],
    "pipeline_must_succeed": true,
    "allow_skipped_pipeline": false,
    "discussions_must_be_resolved": true,
    "authoritative": true,
    "note": "gitlab: this rung reports whether the project's real default branch is protected ..."
  }
}`

// TestOnboardingReadinessReport_GitLabMergeGateMirrorsBackendTags decodes the
// literal backend body and asserts every gitlab_merge_gate field lands, the
// sibling of TestOnboardingReadinessReport_MergeGateMirrorsBackendTags.
func TestOnboardingReadinessReport_GitLabMergeGateMirrorsBackendTags(t *testing.T) {
	var got OnboardingReadinessReport
	if err := json.Unmarshal([]byte(gitlabMergeGateServerBody), &got); err != nil {
		t.Fatalf("decode backend body: %v", err)
	}
	if got.MergeGate != nil {
		t.Errorf("MergeGate = %+v, want nil on a gitlab-family body", *got.MergeGate)
	}
	if got.GitLabMergeGate == nil {
		t.Fatalf("GitLabMergeGate = nil, want the decoded object")
	}
	g := got.GitLabMergeGate
	if g.Status != "pipeline_gated" {
		t.Errorf("Status = %q, want pipeline_gated", g.Status)
	}
	if g.Branch != "main" {
		t.Errorf("Branch = %q, want main", g.Branch)
	}
	if g.Protected == nil || !*g.Protected {
		t.Errorf("Protected = %v, want &true", g.Protected)
	}
	if len(g.MatchedRules) != 2 || g.MatchedRules[0] != "main" || g.MatchedRules[1] != "m*" {
		t.Errorf("MatchedRules = %v, want [main m*]", g.MatchedRules)
	}
	if g.AllowForcePush == nil || !*g.AllowForcePush {
		t.Errorf("AllowForcePush = %v, want &true", g.AllowForcePush)
	}
	if len(g.PushAccessLevels) != 1 || g.PushAccessLevels[0].Level != 0 || g.PushAccessLevels[0].Description != "No one" {
		t.Errorf("PushAccessLevels = %+v, want [{0 No one}]", g.PushAccessLevels)
	}
	if len(g.MergeAccessLevels) != 2 || g.MergeAccessLevels[0].Level != 30 || g.MergeAccessLevels[1].Level != 40 {
		t.Errorf("MergeAccessLevels = %+v, want ascending [30 40]", g.MergeAccessLevels)
	}
	if g.PipelineMustSucceed == nil || !*g.PipelineMustSucceed {
		t.Errorf("PipelineMustSucceed = %v, want &true", g.PipelineMustSucceed)
	}
	if g.AllowSkippedPipeline == nil || *g.AllowSkippedPipeline {
		t.Errorf("AllowSkippedPipeline = %v, want &false (read, not absent)", g.AllowSkippedPipeline)
	}
	if g.DiscussionsMustBeResolved == nil || !*g.DiscussionsMustBeResolved {
		t.Errorf("DiscussionsMustBeResolved = %v, want &true", g.DiscussionsMustBeResolved)
	}
	if !g.Authoritative {
		t.Errorf("Authoritative = false, want true")
	}
	if !strings.HasPrefix(g.Note, "gitlab: this rung reports") {
		t.Errorf("Note = %q, want the backend note", g.Note)
	}
	if g.Reason != "" || g.Detail != "" || g.Remediation != "" {
		t.Errorf("reason/detail/remediation = %q/%q/%q, want empty on an authoritative verdict", g.Reason, g.Detail, g.Remediation)
	}
}

// TestOnboardingReadinessReport_GitLabMergeGateUnknownKeepsPointersNil pins
// the absence half of the mirror: an `unknown` body that omits every signal
// decodes with every pointer bool nil — the mirror never invents a false.
func TestOnboardingReadinessReport_GitLabMergeGateUnknownKeepsPointersNil(t *testing.T) {
	var got OnboardingReadinessReport
	if err := json.Unmarshal([]byte(gitlabReadinessBody), &got); err != nil {
		t.Fatalf("decode backend body: %v", err)
	}
	g := got.GitLabMergeGate
	if g == nil {
		t.Fatalf("GitLabMergeGate = nil, want the unknown object")
	}
	if g.Status != "unknown" || g.Reason != "forbidden" || g.Authoritative {
		t.Errorf("got status=%q reason=%q authoritative=%v, want unknown/forbidden/false", g.Status, g.Reason, g.Authoritative)
	}
	if g.Protected != nil || g.AllowForcePush != nil || g.PipelineMustSucceed != nil ||
		g.AllowSkippedPipeline != nil || g.DiscussionsMustBeResolved != nil {
		t.Errorf("an unread signal decoded non-nil: %+v", *g)
	}
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, key := range []string{`"protected"`, `"allow_force_push"`, `"pipeline_must_succeed"`, `"allow_skipped_pipeline"`, `"discussions_must_be_resolved"`, `"branch"`} {
		if strings.Contains(string(encoded), key) {
			t.Errorf("re-emitted unknown carries %s (an unread signal rendered as a value):\n%s", key, encoded)
		}
	}
}

// gitlabMergeGateUnprotectedBody is the AUTHORITATIVE-but-UNPROTECTED wire
// shape (#3591): the rule list was read (authoritative true, protected false),
// so the three rule-derived signals are OMITTED — there is nothing to
// OR/union and an unprotected GitLab branch permits force pushes to anyone
// with push access. This is a DIFFERENT state from the unknown-degrade body
// above (which omits the signals because nothing was read).
const gitlabMergeGateUnprotectedBody = `{
  "repo": "acme/widgets",
  "forge": "gitlab",
  "app": {"installed": true, "resolvable": true, "note": "gitlab: ..."},
  "spec": {"source": "fetched", "valid": true},
  "reviewers": [],
  "scopes": {"adequate": true, "required": ["read:runs"], "missing": []},
  "gitlab_merge_gate": {
    "status": "not_pipeline_gated",
    "branch": "main",
    "protected": false,
    "pipeline_must_succeed": true,
    "allow_skipped_pipeline": false,
    "discussions_must_be_resolved": true,
    "authoritative": true,
    "detail": "default branch main is not covered by any protected-branch rule",
    "note": "gitlab: this rung reports whether the project's real default branch is protected ..."
  }
}`

// TestOnboardingReadinessReport_GitLabMergeGateUnprotectedOmitsRuleSignals pins
// the new absence-on-unprotected shape (#3591): on an AUTHORITATIVE read where
// no rule matched, AllowForcePush is nil and both access-level slices are
// empty, while Protected is a non-nil false and the project-level settings are
// still mapped. Sibling of the unknown-degrade absence test above.
func TestOnboardingReadinessReport_GitLabMergeGateUnprotectedOmitsRuleSignals(t *testing.T) {
	var got OnboardingReadinessReport
	if err := json.Unmarshal([]byte(gitlabMergeGateUnprotectedBody), &got); err != nil {
		t.Fatalf("decode backend body: %v", err)
	}
	g := got.GitLabMergeGate
	if g == nil {
		t.Fatalf("GitLabMergeGate = nil, want the unprotected object")
	}
	if g.Status != "not_pipeline_gated" || !g.Authoritative {
		t.Errorf("status=%q authoritative=%v, want not_pipeline_gated/true", g.Status, g.Authoritative)
	}
	if g.Protected == nil || *g.Protected {
		t.Errorf("Protected = %v, want a non-nil false (authoritative unprotected read)", g.Protected)
	}
	if g.AllowForcePush != nil {
		t.Errorf("AllowForcePush = %v, want nil (absent on an unprotected read — never false, which would read as blocked)", *g.AllowForcePush)
	}
	if len(g.PushAccessLevels) != 0 || len(g.MergeAccessLevels) != 0 {
		t.Errorf("access levels = push:%v merge:%v, want empty on an unprotected read", g.PushAccessLevels, g.MergeAccessLevels)
	}
	if g.PipelineMustSucceed == nil || !*g.PipelineMustSucceed {
		t.Errorf("PipelineMustSucceed = %v, want &true (project setting still mapped)", g.PipelineMustSucceed)
	}
}

// TestDoctor_GitLabReport_ReemitsGitLabMergeGate walks the whole tool path
// against the authoritative gitlab body and asserts the RE-EMITTED WIRE BYTES
// carry `"gitlab_merge_gate":{` with its status and NO `"merge_gate":` key.
func TestDoctor_GitLabReport_ReemitsGitLabMergeGate(t *testing.T) {
	fb, srv := newDoctorFakeBackend(t)
	fb.rawBody = gitlabMergeGateServerBody
	r := newResolver(srv, nil)

	_, out, err := r.doctor(context.Background(), nil, DoctorInput{Repo: "acme/widgets", Forge: "gitlab"})
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	if !out.Report.App.Installed {
		t.Fatalf("report did not decode: %+v", out.Report)
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal DoctorOutput: %v", err)
	}
	body := string(encoded)
	if !strings.Contains(body, `"gitlab_merge_gate":{`) {
		t.Errorf("DoctorOutput lacks the gitlab_merge_gate object:\n%s", body)
	}
	if !strings.Contains(body, `"status":"pipeline_gated"`) {
		t.Errorf("DoctorOutput lacks the pipeline_gated status:\n%s", body)
	}
	if !strings.Contains(body, `"matched_rules":["main","m*"]`) {
		t.Errorf("DoctorOutput lacks matched_rules:\n%s", body)
	}
	if strings.Contains(body, `"merge_gate":`) {
		t.Errorf("DoctorOutput re-emits a merge_gate on a gitlab-family report:\n%s", body)
	}
}

// TestDoctor_GitHubReport_NoGitLabMergeGateKey pins the pointer on the mirror
// side: a github-family body (mergeGateServerBody) walked through the tool
// path re-emits NO `gitlab_merge_gate` substring at all. Counterfactual:
// making OnboardingReadinessReport.GitLabMergeGate a VALUE type turns this red
// — the re-emitted bytes then carry `"gitlab_merge_gate":{"status":"",...}`,
// a verdict outside the documented enum that no forge read established.
func TestDoctor_GitHubReport_NoGitLabMergeGateKey(t *testing.T) {
	fb, srv := newDoctorFakeBackend(t)
	fb.rawBody = mergeGateServerBody
	r := newResolver(srv, nil)

	_, out, err := r.doctor(context.Background(), nil, DoctorInput{Repo: "kuhlman-labs/fishhawk"})
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	if out.Report.MergeGate == nil || out.Report.MergeGate.Status != "required" {
		t.Fatalf("report did not decode the github merge_gate: %+v", out.Report)
	}
	if out.Report.GitLabMergeGate != nil {
		t.Errorf("GitLabMergeGate = %+v, want nil on a github-family report", *out.Report.GitLabMergeGate)
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal DoctorOutput: %v", err)
	}
	if strings.Contains(string(encoded), "gitlab_merge_gate") {
		t.Errorf("DoctorOutput re-emits a gitlab_merge_gate on a github-family report:\n%s", encoded)
	}
}

// --- gitlab_registration rung (E45.68 / #3582) ---

// gitlabRegistrationServerBody is a literal gitlab-family backend body in which
// EVERY gitlab_registration field is NON-EMPTY — a ref-mismatch report carries
// them all — so a tag typo on either side zero-values one and the mirror test
// below cannot pass on zero values (the #3580 review's empty-fixture gap).
const gitlabRegistrationServerBody = `{
  "repo": "acme/platform/api",
  "forge": "gitlab",
  "app": {"installed": true, "resolvable": true, "note": "gitlab: installed means a gitlab installation is registered for exactly this project path (fishhawkd installation register — the authorization POST /v0/runs checks) AND the project resolves with the deployment credential (resolvable); no App installation applies on GitLab — see gitlab_registration"},
  "spec": {"source": "fetched", "valid": true},
  "reviewers": [],
  "scopes": {"adequate": true, "required": ["read:runs"], "missing": []},
  "gitlab_merge_gate": {"status": "unknown", "reason": "forbidden", "authoritative": false, "note": "gitlab: ..."},
  "gitlab_registration": {
    "status": "registered",
    "project_path": "acme/platform/api",
    "installation_ref": "gitlab:99",
    "resolved_ref": "gitlab:5",
    "ref_matches": false,
    "reason": "registry_lookup_failed",
    "detail": "the registered installation_ref gitlab:99 names a different project than acme/platform/api resolves to (gitlab:5); a run would act on the registered project",
    "remediation": "Re-register with the resolved ref: fishhawkd installation register --provider gitlab --account-key acme --installation-ref gitlab:5 --project-path acme/platform/api",
    "note": "gitlab: this rung reports whether an installations row is registered for EXACTLY this project_path ..."
  }
}`

// TestOnboardingReadinessReport_GitLabRegistrationMirrorsBackendTags decodes
// the all-fields-populated literal body and asserts EVERY gitlab_registration
// field lands with its non-zero value, plus app.resolvable — condition 3.
func TestOnboardingReadinessReport_GitLabRegistrationMirrorsBackendTags(t *testing.T) {
	var got OnboardingReadinessReport
	if err := json.Unmarshal([]byte(gitlabRegistrationServerBody), &got); err != nil {
		t.Fatalf("decode backend body: %v", err)
	}
	if got.App.Resolvable == nil || !*got.App.Resolvable {
		t.Errorf("App.Resolvable = %v, want &true", got.App.Resolvable)
	}
	if got.GitLabRegistration == nil {
		t.Fatalf("GitLabRegistration = nil, want the decoded object")
	}
	g := got.GitLabRegistration
	for _, f := range []struct{ name, got, want string }{
		{"Status", g.Status, "registered"},
		{"ProjectPath", g.ProjectPath, "acme/platform/api"},
		{"InstallationRef", g.InstallationRef, "gitlab:99"},
		{"ResolvedRef", g.ResolvedRef, "gitlab:5"},
		{"Reason", g.Reason, "registry_lookup_failed"},
		{"Detail", g.Detail, "the registered installation_ref gitlab:99 names a different project than acme/platform/api resolves to (gitlab:5); a run would act on the registered project"},
		{"Remediation", g.Remediation, "Re-register with the resolved ref: fishhawkd installation register --provider gitlab --account-key acme --installation-ref gitlab:5 --project-path acme/platform/api"},
		{"Note", g.Note, "gitlab: this rung reports whether an installations row is registered for EXACTLY this project_path ..."},
	} {
		if f.got != f.want {
			t.Errorf("%s = %q, want %q", f.name, f.got, f.want)
		}
	}
	if g.RefMatches == nil || *g.RefMatches {
		t.Errorf("RefMatches = %v, want &false (read, not absent)", g.RefMatches)
	}
	// Re-emitted, the pointer bool survives as a literal false — never
	// dropped by omitempty as a zero value would be.
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(encoded), `"ref_matches":false`) {
		t.Errorf("re-emitted body lost ref_matches:false:\n%s", encoded)
	}
}

// TestOnboardingReadinessReport_GitLabRegistrationAbsentKeepsNil pins the
// absence half: a github-family body (no gitlab_registration key, no
// app.resolvable) decodes with BOTH pointers nil — the mirror never invents a
// zero-valued rung or a false resolvable.
func TestOnboardingReadinessReport_GitLabRegistrationAbsentKeepsNil(t *testing.T) {
	var got OnboardingReadinessReport
	if err := json.Unmarshal([]byte(mergeGateServerBody), &got); err != nil {
		t.Fatalf("decode backend body: %v", err)
	}
	if got.GitLabRegistration != nil {
		t.Errorf("GitLabRegistration = %+v, want nil on a github-family body", *got.GitLabRegistration)
	}
	if got.App.Resolvable != nil {
		t.Errorf("App.Resolvable = %v, want nil on a github-family body", *got.App.Resolvable)
	}
}

// TestOnboardingReadinessReport_ResolvableFalseSurvivesReemit pins WHY
// app.resolvable is a pointer: a not-visible project's `"resolvable": false`
// is a READ fact and must survive the mirror's re-emit as a literal false.
// Counterfactual: a value bool under omitempty drops it — the agent would then
// see neither a true nor a false and could not tell "not visible" from "never
// read" (forge unconfigured).
func TestOnboardingReadinessReport_ResolvableFalseSurvivesReemit(t *testing.T) {
	const body = `{"repo": "acme/widgets", "forge": "gitlab",
	  "app": {"installed": false, "resolvable": false, "reason": "project is not visible to the deployment GitLab credential (FISHHAWKD_GITLAB_TOKEN); confirm the token can read the project path"},
	  "spec": {"source": "unavailable"}, "reviewers": [], "scopes": {"adequate": true, "required": [], "missing": []},
	  "gitlab_registration": {"status": "registered", "project_path": "acme/widgets", "installation_ref": "gitlab:7", "note": "gitlab: ..."}}`
	var got OnboardingReadinessReport
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("decode backend body: %v", err)
	}
	if got.App.Resolvable == nil || *got.App.Resolvable {
		t.Fatalf("App.Resolvable = %v, want &false (read, not absent)", got.App.Resolvable)
	}
	if g := got.GitLabRegistration; g == nil || g.RefMatches != nil || g.ResolvedRef != "" {
		t.Errorf("GitLabRegistration = %+v, want registered with ref_matches and resolved_ref ABSENT (never compared)", g)
	}
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(encoded), `"resolvable":false`) {
		t.Errorf("re-emitted body lost resolvable:false (a read fact rendered as absence):\n%s", encoded)
	}
	if strings.Contains(string(encoded), `"ref_matches"`) {
		t.Errorf("re-emitted body invented a ref_matches on an uncompared pair:\n%s", encoded)
	}
}

// TestDoctor_GitLabReport_ReemitsGitLabRegistration walks the whole tool path
// against the gitlab body and asserts the RE-EMITTED WIRE BYTES carry the
// gitlab_registration object with its status and refs, and app.resolvable.
func TestDoctor_GitLabReport_ReemitsGitLabRegistration(t *testing.T) {
	fb, srv := newDoctorFakeBackend(t)
	fb.rawBody = gitlabRegistrationServerBody
	r := newResolver(srv, nil)

	_, out, err := r.doctor(context.Background(), nil, DoctorInput{Repo: "acme/platform/api", Forge: "gitlab"})
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	if out.Report.GitLabRegistration == nil || out.Report.GitLabRegistration.Status != "registered" {
		t.Fatalf("report did not decode the registration rung: %+v", out.Report)
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal DoctorOutput: %v", err)
	}
	body := string(encoded)
	for _, want := range []string{
		`"gitlab_registration":{`,
		`"status":"registered"`,
		`"installation_ref":"gitlab:99"`,
		`"resolved_ref":"gitlab:5"`,
		`"ref_matches":false`,
		`"resolvable":true`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("DoctorOutput lacks %s:\n%s", want, body)
		}
	}
}

// TestDoctor_GitHubReport_NoGitLabRegistrationKey pins the pointers on the
// mirror side: a github-family body walked through the tool path re-emits
// NEITHER `gitlab_registration` NOR `resolvable`. Counterfactual: making
// either a VALUE type turns this red — the bytes then carry a zero-valued
// rung (status "") or `"resolvable":false`, claims no read established.
func TestDoctor_GitHubReport_NoGitLabRegistrationKey(t *testing.T) {
	fb, srv := newDoctorFakeBackend(t)
	fb.rawBody = mergeGateServerBody
	r := newResolver(srv, nil)

	_, out, err := r.doctor(context.Background(), nil, DoctorInput{Repo: "kuhlman-labs/fishhawk"})
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	if out.Report.MergeGate == nil || out.Report.MergeGate.Status != "required" {
		t.Fatalf("report did not decode the github merge_gate: %+v", out.Report)
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal DoctorOutput: %v", err)
	}
	for _, key := range []string{"gitlab_registration", `"resolvable"`} {
		if strings.Contains(string(encoded), key) {
			t.Errorf("DoctorOutput re-emits %s on a github-family report:\n%s", key, encoded)
		}
	}
}

// TestDoctorToolDescription_DescribesGitLabRegistration pins the SHIPPED
// description's #3582 claims: the six-on-GitLab framing, the rung, its
// fail-closed reason codes, and the redefined installed.
func TestDoctorToolDescription_DescribesGitLabRegistration(t *testing.T) {
	desc := strings.Join(strings.Fields(registeredToolDescription(t, "fishhawk_doctor")), " ")
	for _, want := range []string{
		"five server-side-only checks the first feature_change run needs on GitHub and six on GitLab",
		"gitlab_registration — GitLab only",
		"registry_unwired",
		"registry_lookup_failed",
		"422 gitlab_project_not_registered",
		"ref_matches",
		"registered for EXACTLY this project path",
		"account_key binding",
	} {
		if !strings.Contains(desc, want) {
			t.Errorf("fishhawk_doctor description missing %q:\n%s", want, desc)
		}
	}
}

// --- fishhawk_init shape axis (E45.67) ---

// implementStageOfYAML parses workflow YAML and returns its implement stage.
func implementStageOfYAML(t *testing.T, workflowYAML string) spec.Stage {
	t.Helper()
	sp, err := spec.ParseBytes([]byte(workflowYAML))
	if err != nil {
		t.Fatalf("scaffold does not parse: %v", err)
	}
	if err := spec.Validate(sp); err != nil {
		t.Fatalf("scaffold does not validate: %v", err)
	}
	wf, ok := sp.Workflows["feature_change"]
	if !ok {
		t.Fatal("no feature_change workflow")
	}
	for _, st := range wf.Stages {
		if st.ID == "implement" {
			return st
		}
	}
	t.Fatal("no implement stage")
	return spec.Stage{}
}

// TestInit_ConfigOnlyShape_ReturnsValidSpecWithoutVerify crosses the tool
// handler -> spec.PresetShapeBytes -> ParseBytes+Validate path for every tier
// and asserts the config-only structural delta on the parsed implement stage.
func TestInit_ConfigOnlyShape_ReturnsValidSpecWithoutVerify(t *testing.T) {
	r := &runResolver{getenv: envFuncFromMap(nil)}
	for _, preset := range []string{"low", "medium", "high"} {
		_, out, err := r.init(context.Background(), nil, InitInput{Preset: preset, Shape: "config-only"})
		if err != nil {
			t.Fatalf("init(%q, config-only): %v", preset, err)
		}
		if out.Shape != "config-only" {
			t.Errorf("init(%q) Shape = %q, want config-only", preset, out.Shape)
		}
		impl := implementStageOfYAML(t, out.WorkflowYAML)
		if impl.Executor.Verify != nil {
			t.Errorf("init(%q, config-only) implement executor still carries Verify: %+v", preset, impl.Executor.Verify)
		}
		if len(impl.Constraints) == 0 {
			t.Fatalf("init(%q, config-only) implement stage has no constraints", preset)
		}
		c := impl.Constraints[0]
		if len(c.RequiredOutcomes) != 1 || c.RequiredOutcomes[0] != "ci_green" {
			t.Errorf("init(%q, config-only) required_outcomes = %v, want [ci_green]", preset, c.RequiredOutcomes)
		}
		if c.MaxFilesChanged != 150 {
			t.Errorf("init(%q, config-only) max_files_changed = %d, want 150", preset, c.MaxFilesChanged)
		}
	}
}

// TestInit_DefaultShapeIsApp: an omitted shape echoes "app" and returns bytes
// identical to the app-shape PresetBytes, whose implement stage still carries
// the app defaults (make test / [tests_added_or_updated, ci_green] / 45).
func TestInit_DefaultShapeIsApp(t *testing.T) {
	r := &runResolver{getenv: envFuncFromMap(nil)}
	_, out, err := r.init(context.Background(), nil, InitInput{Preset: "medium"})
	if err != nil {
		t.Fatalf("init: %v", err)
	}
	if out.Shape != "app" {
		t.Errorf("default Shape = %q, want app", out.Shape)
	}
	want, err := spec.PresetBytes(spec.PresetMedium)
	if err != nil {
		t.Fatalf("PresetBytes(medium): %v", err)
	}
	if out.WorkflowYAML != string(want) {
		t.Errorf("default-shape WorkflowYAML differs from spec.PresetBytes(medium)")
	}
	impl := implementStageOfYAML(t, out.WorkflowYAML)
	if impl.Executor.Verify == nil || impl.Executor.Verify.Command != "make test" {
		t.Errorf("app implement verify = %+v, want command 'make test'", impl.Executor.Verify)
	}
	if len(impl.Constraints) == 0 {
		t.Fatalf("app implement stage has no constraints")
	}
	c := impl.Constraints[0]
	if len(c.RequiredOutcomes) != 2 || c.RequiredOutcomes[0] != "tests_added_or_updated" || c.RequiredOutcomes[1] != "ci_green" {
		t.Errorf("app required_outcomes = %v, want [tests_added_or_updated ci_green]", c.RequiredOutcomes)
	}
	if c.MaxFilesChanged != 45 {
		t.Errorf("app max_files_changed = %d, want 45", c.MaxFilesChanged)
	}
}

// TestInit_UnknownShape_FailsCleanly covers the unknown-shape error branch.
func TestInit_UnknownShape_FailsCleanly(t *testing.T) {
	r := &runResolver{getenv: envFuncFromMap(nil)}
	_, _, err := r.init(context.Background(), nil, InitInput{Preset: "medium", Shape: "container"})
	if err == nil || !strings.Contains(err.Error(), "unknown shape") {
		t.Fatalf("err = %v, want unknown-shape error", err)
	}
	if !strings.Contains(err.Error(), "app, config-only") {
		t.Errorf("err = %v, want the valid-shapes hint", err)
	}
}

// TestInitToolDescription_DescribesShape pins the SHIPPED tool description's
// shape claims: it names the config-only shape and states shape is chosen, not
// inferred. A prose surface no compiler enforces, so a comment-only touch must
// not satisfy it (#1169).
func TestInitToolDescription_DescribesShape(t *testing.T) {
	desc := strings.Join(strings.Fields(registeredToolDescription(t, "fishhawk_init")), " ")
	for _, want := range []string{
		"SHAPE axis",
		"config-only",
		"chosen EXPLICITLY — never inferred",
		"raises max_files_changed",
	} {
		if !strings.Contains(desc, want) {
			t.Errorf("fishhawk_init description missing %q:\n%s", want, desc)
		}
	}
}

// TestDoctor_TraceStore_ReemitsWireBytes walks the tool path and pins the
// RE-EMITTED bytes (E45.75 / #3600): a body carrying trace_store re-emits the
// object with its kind and configured verdict; a body WITHOUT it (an older
// fishhawkd — mergeGateServerBody predates the rung) re-emits NO quoted
// "trace_store" key. Counterfactual: a value-typed mirror field re-emits a
// zero-valued `"trace_store":{"configured":false,"kind":""}` on the second
// body — an out-of-enum verdict no read established.
func TestDoctor_TraceStore_ReemitsWireBytes(t *testing.T) {
	const populated = `{"repo": "x/y", "forge": "github",
	  "app": {"installed": false, "reason": "not installed"}, "spec": {"source": "unavailable", "note": "n"},
	  "reviewers": [], "scopes": {"adequate": true, "required": [], "missing": []},
	  "trace_store": {"configured": false, "kind": "none", "note": "no trace store", "remediation": "set FISHHAWKD_S3_BUCKET"}}`
	for _, tc := range []struct {
		name    string
		body    string
		present bool
	}{
		{"populated", populated, true},
		{"absent", mergeGateServerBody, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fb, srv := newDoctorFakeBackend(t)
			fb.rawBody = tc.body
			r := newResolver(srv, nil)
			_, out, err := r.doctor(context.Background(), nil, DoctorInput{Repo: "x/y"})
			if err != nil {
				t.Fatalf("doctor: %v", err)
			}
			encoded, err := json.Marshal(out)
			if err != nil {
				t.Fatalf("marshal DoctorOutput: %v", err)
			}
			body := string(encoded)
			if !tc.present {
				if strings.Contains(body, `"trace_store"`) {
					t.Errorf("DoctorOutput re-emits trace_store on a body that omitted it:\n%s", body)
				}
				return
			}
			for _, want := range []string{
				`"trace_store":{`,
				`"configured":false`,
				`"kind":"none"`,
				`"remediation":"set FISHHAWKD_S3_BUCKET"`,
			} {
				if !strings.Contains(body, want) {
					t.Errorf("DoctorOutput lacks %s:\n%s", want, body)
				}
			}
		})
	}
}

// TestDoctorToolDescription_DescribesTraceStore pins the SHIPPED description's
// #3600 claims: the rung, its four kinds, the no-cascade property and the
// absence-is-not-configured:false distinction.
func TestDoctorToolDescription_DescribesTraceStore(t *testing.T) {
	desc := strings.Join(strings.Fields(registeredToolDescription(t, "fishhawk_doctor")), " ")
	for _, want := range []string{
		"trace_store",
		"DEPLOYMENT-scoped",
		"kind is s3",
		"memory (the --dev-fixtures in-memory store",
		"none (configured:false",
		"other (a non-S3",
		"NEVER cascades",
		"NOT the same claim as configured:false",
	} {
		if !strings.Contains(desc, want) {
			t.Errorf("fishhawk_doctor description lacks %q", want)
		}
	}
}

// TestDoctor_ReviewGrounding_ReemitsWireBytes walks the tool path and pins the
// RE-EMITTED bytes (E45.90 / #3625): a body carrying review_grounding re-emits
// the object with its enabled verdict and adapter rows; a body WITHOUT it (an
// older fishhawkd — mergeGateServerBody predates the rung) re-emits NO quoted
// "review_grounding" key. Counterfactual: a value-typed mirror field re-emits
// a zero-valued `"review_grounding":{"enabled":false}` on the second body — a
// posture verdict no read established.
func TestDoctor_ReviewGrounding_ReemitsWireBytes(t *testing.T) {
	const populated = `{"repo": "x/y", "forge": "github",
	  "app": {"installed": false, "reason": "not installed"}, "spec": {"source": "unavailable", "note": "n"},
	  "reviewers": [], "scopes": {"adequate": true, "required": [], "missing": []},
	  "review_grounding": {"enabled": false,
	    "adapters": [{"adapter": "codex", "bound": "confined"}, {"adapter": "claude", "bound": "blocklist"}],
	    "note": "reviews are DIFF-ONLY", "remediation": "set FISHHAWKD_REVIEW_GROUNDING=true"}}`
	for _, tc := range []struct {
		name    string
		body    string
		present bool
	}{
		{"populated", populated, true},
		{"absent", mergeGateServerBody, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fb, srv := newDoctorFakeBackend(t)
			fb.rawBody = tc.body
			r := newResolver(srv, nil)
			_, out, err := r.doctor(context.Background(), nil, DoctorInput{Repo: "x/y"})
			if err != nil {
				t.Fatalf("doctor: %v", err)
			}
			encoded, err := json.Marshal(out)
			if err != nil {
				t.Fatalf("marshal DoctorOutput: %v", err)
			}
			body := string(encoded)
			if !tc.present {
				if strings.Contains(body, `"review_grounding"`) {
					t.Errorf("DoctorOutput re-emits review_grounding on a body that omitted it:\n%s", body)
				}
				return
			}
			for _, want := range []string{
				`"review_grounding":{`,
				`"enabled":false`,
				`"adapter":"codex"`,
				`"bound":"confined"`,
				`"adapter":"claude"`,
				`"bound":"blocklist"`,
				`"remediation":"set FISHHAWKD_REVIEW_GROUNDING=true"`,
			} {
				if !strings.Contains(body, want) {
					t.Errorf("DoctorOutput lacks %s:\n%s", want, body)
				}
			}
		})
	}
}

// TestDoctorToolDescription_DescribesReviewGrounding pins the SHIPPED
// description's #3625 claims: the rung, that enabled:false is the SUPPORTED
// DEFAULT rather than a misconfiguration, the two-value bound vocabulary with
// its asymmetry stated honestly, the no-cascade property, the static-table
// caveat, and the absence-is-not-enabled:false distinction.
func TestDoctorToolDescription_DescribesReviewGrounding(t *testing.T) {
	desc := strings.Join(strings.Fields(registeredToolDescription(t, "fishhawk_doctor")), " ")
	for _, want := range []string{
		"review_grounding",
		"DEPLOYMENT-scoped",
		"enabled:false is the SUPPORTED DEFAULT",
		"FISHHAWKD_REVIEW_GROUNDING",
		"UNTRACED / UNESTABLISHED",
		"bound=confined",
		"bound=blocklist",
		"defence-in-depth, NOT confinement",
		"STATIC restatement of the shipped posture, never a live probe",
		"NEVER cascades",
		"NOT the same claim as enabled:false",
	} {
		if !strings.Contains(desc, want) {
			t.Errorf("fishhawk_doctor description lacks %q", want)
		}
	}
}

// --- work_item_provider rung (E45.94 / #3646) ---

// TestDoctor_WorkItemProvider_ReemitsWireBytes walks the tool path and pins the
// RE-EMITTED bytes (E45.94 / #3646) in BOTH directions: a body carrying
// work_item_provider re-emits the object with its status, provider, registered
// array and hint; a body WITHOUT it (an older fishhawkd — mergeGateServerBody
// predates the rung) re-emits NO quoted "work_item_provider" key.
// Counterfactual: a value-typed mirror field re-emits a zero-valued
// `"work_item_provider":{"status":"","registered":null}` on the second body —
// an out-of-enum verdict no read established.
func TestDoctor_WorkItemProvider_ReemitsWireBytes(t *testing.T) {
	const populated = `{"repo": "x/y", "forge": "github",
	  "app": {"installed": false, "reason": "not installed"}, "spec": {"source": "unavailable", "note": "n"},
	  "reviewers": [], "scopes": {"adequate": true, "required": [], "missing": []},
	  "work_item_provider": {"status": "unregistered", "provider": "jira",
	    "registered": ["github_projects"],
	    "campaign_sources": [],
	    "note": "501 provider_unimplemented",
	    "missing_hint": "set FISHHAWKD_JIRA_BASE_URL"}}`
	for _, tc := range []struct {
		name    string
		body    string
		present bool
	}{
		{"populated", populated, true},
		{"absent", mergeGateServerBody, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fb, srv := newDoctorFakeBackend(t)
			fb.rawBody = tc.body
			r := newResolver(srv, nil)
			_, out, err := r.doctor(context.Background(), nil, DoctorInput{Repo: "x/y"})
			if err != nil {
				t.Fatalf("doctor: %v", err)
			}
			encoded, err := json.Marshal(out)
			if err != nil {
				t.Fatalf("marshal DoctorOutput: %v", err)
			}
			body := string(encoded)
			if !tc.present {
				if strings.Contains(body, `"work_item_provider"`) {
					t.Errorf("DoctorOutput re-emits work_item_provider on a body that omitted it:\n%s", body)
				}
				return
			}
			for _, want := range []string{
				`"work_item_provider":{`,
				`"status":"unregistered"`,
				`"provider":"jira"`,
				`"registered":["github_projects"]`,
				`"campaign_sources":[]`,
				`"note":"501 provider_unimplemented"`,
				`"missing_hint":"set FISHHAWKD_JIRA_BASE_URL"`,
			} {
				if !strings.Contains(body, want) {
					t.Errorf("DoctorOutput lacks %s:\n%s", want, body)
				}
			}
		})
	}
}

// TestDoctorToolDescription_DescribesWorkItemProvider pins the SHIPPED
// description's #3646 claims, read off the REGISTERED tool over a real
// in-memory MCP session (not the source constant): the key, the hybrid scope,
// the closed status vocabulary, the 501 consequence naming the three foreclosed
// surfaces, the fail-closed unknown, the empty-registry sub-case, the restart
// requirement, the no-cascade property, and the absence-is-not-unregistered
// distinction.
func TestDoctorToolDescription_DescribesWorkItemProvider(t *testing.T) {
	desc := strings.Join(strings.Fields(registeredToolDescription(t, "fishhawk_doctor")), " ")
	for _, want := range []string{
		"work_item_provider",
		"HYBRID-scoped",
		"registered | unregistered | unknown",
		"status=unregistered is a FAILURE, not data",
		"fishhawk_start_campaign, fishhawk_file_issue and the whole backlog-grooming loop respond 501 provider_unimplemented",
		"Read status=unknown FAIL-CLOSED",
		"it is NOT evidence the provider is unregistered",
		"fabricates no env var",
		"a credential set after boot changes nothing until fishhawkd restarts",
		"set OUTSIDE every repo-scoped cascade",
		"NOT the same claim as unregistered",
		"campaign_sources[] (#3658)",
		"ALWAYS an array",
		"[] on a registered provider means fishhawk_start_campaign refuses 501 in either mode",
	} {
		if !strings.Contains(desc, want) {
			t.Errorf("fishhawk_doctor description lacks %q", want)
		}
	}
}

// --- runner_credentials rung (E45.82 / #3617) ---

// runnerCredsSentinel is a distinctive value seeded as the env token so the
// redaction assertions cannot pass by accident: it appears NOWHERE else in the
// package, so any occurrence in the marshalled rung is a real echo.
const runnerCredsSentinel = "glpat-SENTINEL-NEVER-ECHOED"

// TestRunnerCredentials_BranchPerStatus pins one case per named branch of the
// resolver. The seeding is BY CONSTRUCTION (a forge literal and a map with or
// without the key), never by calling the control inside the setup, so a RED
// under the control's deletion lands on the status assertion.
func TestRunnerCredentials_BranchPerStatus(t *testing.T) {
	cases := []struct {
		name            string
		forge           string
		env             map[string]string
		nilGetenv       bool
		wantStatus      string
		wantRemediation bool
	}{
		{
			name: "gitlab_token_present", forge: "gitlab",
			env:        map[string]string{gitLabRunnerPushCredentialEnv: runnerCredsSentinel},
			wantStatus: runnerCredentialPresent,
		},
		{
			name: "gitlab_token_absent", forge: "gitlab",
			env:        map[string]string{},
			wantStatus: runnerCredentialMissing, wantRemediation: true,
		},
		{
			// Whitespace-only is not a credential — the same tightening the
			// runner's resolveGitLabPushToken applies.
			name: "gitlab_token_whitespace_only", forge: "gitlab",
			env:        map[string]string{gitLabRunnerPushCredentialEnv: "   \t "},
			wantStatus: runnerCredentialMissing, wantRemediation: true,
		},
		{
			name: "github_not_applicable", forge: "github",
			env:        map[string]string{gitLabRunnerPushCredentialEnv: runnerCredsSentinel},
			wantStatus: runnerCredentialNotApplicable,
		},
		{
			// An older fishhawkd serves no `forge` key: applicability could not
			// be decided, which is NOT a finding that the credential is missing.
			name: "empty_forge_unknown", forge: "",
			env:        map[string]string{},
			wantStatus: runnerCredentialUnknown,
		},
		{
			name: "unrecognised_forge_unknown", forge: "bitbucket",
			env:        map[string]string{},
			wantStatus: runnerCredentialUnknown,
		},
		{
			// A nil getenv must not panic; it reads as unset.
			name: "gitlab_nil_getenv_missing", forge: "gitlab", nilGetenv: true,
			wantStatus: runnerCredentialMissing, wantRemediation: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			getenv := envFuncFromMap(tc.env)
			if tc.nilGetenv {
				getenv = nil
			}
			got := runnerCredentials(tc.forge, getenv)
			if got == nil {
				t.Fatal("runnerCredentials returned nil — the rung is rendered on every branch")
			}
			if got.Status != tc.wantStatus {
				t.Errorf("status = %q, want %q", got.Status, tc.wantStatus)
			}
			if (got.Remediation != "") != tc.wantRemediation {
				t.Errorf("remediation = %q, want present=%v", got.Remediation, tc.wantRemediation)
			}
			if got.Note == "" {
				t.Error("every branch must carry a human note")
			}
			// BINDING CONDITION 2: the scope sentence bounds the claim on EVERY
			// branch — it is the MCP server's spawning environment (local
			// runner) and says nothing about gitlab_ci.
			if got.Scope != runnerCredentialsScope {
				t.Errorf("scope = %q, want the fixed sentence", got.Scope)
			}
			for _, want := range []string{"local runner", "gitlab_ci", "PRESENCE only"} {
				if !strings.Contains(got.Scope, want) {
					t.Errorf("scope sentence lacks %q: %s", want, got.Scope)
				}
			}
			// REDACTION: the rung must never echo the token value, on any
			// branch. Marshalled, not field-by-field, so a future field is
			// covered automatically.
			encoded, err := json.Marshal(got)
			if err != nil {
				t.Fatalf("marshal rung: %v", err)
			}
			if strings.Contains(string(encoded), runnerCredsSentinel) {
				t.Errorf("the rung echoed the token value:\n%s", encoded)
			}
		})
	}
}

// TestRunnerCredentials_VariableIsTheRunnerLiteral pins the duplicated env-var
// name. The runner and backend are separate modules with no import edge, so
// this literal is the cross-module contract: a rename on the runner side must
// redden here rather than silently decouple the rung from the runner.
func TestRunnerCredentials_VariableIsTheRunnerLiteral(t *testing.T) {
	for _, forge := range []string{"gitlab", "github", ""} {
		got := runnerCredentials(forge, envFuncFromMap(nil))
		if got.Variable != "FISHHAWK_GITLAB_TOKEN" {
			t.Errorf("forge %q: variable = %q, want the literal FISHHAWK_GITLAB_TOKEN", forge, got.Variable)
		}
		// The near-identical DAEMON variable must never be named as THIS
		// rung's variable (the #3617 near-miss).
		if got.Variable == "FISHHAWKD_GITLAB_TOKEN" {
			t.Errorf("forge %q: the rung names the DAEMON credential", forge)
		}
	}
}

// TestDoctor_RunnerCredentials_PopulatedAndReportUnchanged is the end-to-end
// check through the real handler: a gitlab-family report yields a populated
// runner_credentials SIBLING key, and `report` stays the byte-mirror of what
// the backend served — the cross-boundary proof that the new key did not
// perturb the backend-body mirror.
func TestDoctor_RunnerCredentials_PopulatedAndReportUnchanged(t *testing.T) {
	const served = `{"repo": "group/project", "forge": "gitlab",
	  "app": {"installed": true, "resolvable": true}, "spec": {"source": "fetched", "valid": true},
	  "reviewers": [], "scopes": {"adequate": true, "required": [], "missing": []}}`
	fb, srv := newDoctorFakeBackend(t)
	fb.rawBody = served
	r := newResolver(srv, map[string]string{gitLabRunnerPushCredentialEnv: runnerCredsSentinel})

	_, out, err := r.doctor(context.Background(), nil, DoctorInput{Repo: "group/project", Forge: "gitlab"})
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	if out.RunnerCredentials == nil {
		t.Fatal("runner_credentials is absent on a gitlab-family report")
	}
	if out.RunnerCredentials.Status != runnerCredentialPresent {
		t.Errorf("status = %q, want present", out.RunnerCredentials.Status)
	}
	if out.RunnerCredentials.Forge != "gitlab" {
		t.Errorf("forge = %q, want it echoed from the report", out.RunnerCredentials.Forge)
	}

	// The report half must decode byte-identically to what was served: the new
	// key is a SIBLING, so it cannot appear inside `report`.
	var wantReport OnboardingReadinessReport
	if err := json.Unmarshal([]byte(served), &wantReport); err != nil {
		t.Fatalf("decode the served body: %v", err)
	}
	wantBytes, err := json.Marshal(wantReport)
	if err != nil {
		t.Fatalf("marshal the expected report: %v", err)
	}
	gotBytes, err := json.Marshal(out.Report)
	if err != nil {
		t.Fatalf("marshal the returned report: %v", err)
	}
	if string(gotBytes) != string(wantBytes) {
		t.Errorf("report changed:\n got: %s\nwant: %s", gotBytes, wantBytes)
	}

	encoded, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal DoctorOutput: %v", err)
	}
	body := string(encoded)
	if !strings.Contains(body, `"runner_credentials":{`) {
		t.Errorf("DoctorOutput lacks the runner_credentials sibling key:\n%s", body)
	}
	if strings.Contains(string(gotBytes), "runner_credentials") {
		t.Errorf("runner_credentials leaked INSIDE report:\n%s", gotBytes)
	}
	if strings.Contains(body, runnerCredsSentinel) {
		t.Errorf("the token value reached the wire:\n%s", body)
	}
}

// TestDoctor_RunnerCredentials_GitHubStillRendered pins that a github-family
// report still CARRIES the rung (as not_applicable) rather than omitting it —
// the operator must see the question was asked and answered, not silently
// dropped.
func TestDoctor_RunnerCredentials_GitHubStillRendered(t *testing.T) {
	const served = `{"repo": "x/y", "forge": "github",
	  "app": {"installed": true, "installation_id": 4242}, "spec": {"source": "fetched", "valid": true},
	  "reviewers": [], "scopes": {"adequate": true, "required": [], "missing": []}}`
	fb, srv := newDoctorFakeBackend(t)
	fb.rawBody = served
	// The runner variable IS set here: a github report must still answer
	// not_applicable, so the verdict keys on the FORGE and not on the env.
	r := newResolver(srv, map[string]string{gitLabRunnerPushCredentialEnv: runnerCredsSentinel})

	_, out, err := r.doctor(context.Background(), nil, DoctorInput{Repo: "x/y"})
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	if out.RunnerCredentials == nil {
		t.Fatal("runner_credentials is absent on a github-family report — it must be RENDERED as not_applicable")
	}
	if out.RunnerCredentials.Status != runnerCredentialNotApplicable {
		t.Errorf("status = %q, want not_applicable", out.RunnerCredentials.Status)
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal DoctorOutput: %v", err)
	}
	if !strings.Contains(string(encoded), `"status":"not_applicable"`) {
		t.Errorf("the not_applicable verdict is not on the wire:\n%s", encoded)
	}
}

// TestDoctor_RunnerCredentials_UnknownForge pins the end-to-end unknown branch:
// an older fishhawkd serves no `forge` key, so applicability cannot be decided
// and the rung must say so rather than report missing.
func TestDoctor_RunnerCredentials_UnknownForge(t *testing.T) {
	const served = `{"repo": "x/y",
	  "app": {"installed": true}, "spec": {"source": "fetched", "valid": true},
	  "reviewers": [], "scopes": {"adequate": true, "required": [], "missing": []}}`
	fb, srv := newDoctorFakeBackend(t)
	fb.rawBody = served
	r := newResolver(srv, nil)

	_, out, err := r.doctor(context.Background(), nil, DoctorInput{Repo: "x/y"})
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	if out.RunnerCredentials == nil {
		t.Fatal("runner_credentials is absent on a forge-less report")
	}
	if out.RunnerCredentials.Status != runnerCredentialUnknown {
		t.Errorf("status = %q, want unknown (NOT missing) when the report named no forge", out.RunnerCredentials.Status)
	}
	if out.RunnerCredentials.Remediation != "" {
		t.Errorf("unknown must carry no remediation, got %q", out.RunnerCredentials.Remediation)
	}
}

// TestNewServer_WiresNonNilGetenv is BINDING CONDITION 3: the production
// constructor must wire a real getenv, so runnerCredentials' nil fallback is a
// defensive branch that never fires in production. There is no runtime seam to
// read the constructed resolver back through (NewServer returns *mcp.Server),
// so the assertion is STRUCTURAL: parse server.go and require the runResolver
// composite literal inside NewServer to carry a non-nil getenv key.
func TestNewServer_WiresNonNilGetenv(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "server.go", nil, 0)
	if err != nil {
		t.Fatalf("parse server.go: %v", err)
	}
	var fn *ast.FuncDecl
	for _, decl := range file.Decls {
		if d, ok := decl.(*ast.FuncDecl); ok && d.Name.Name == "NewServer" {
			fn = d
			break
		}
	}
	if fn == nil {
		t.Fatal("NewServer not found in server.go — the production constructor moved; repoint this assertion")
	}
	found := false
	ast.Inspect(fn, func(n ast.Node) bool {
		lit, ok := n.(*ast.CompositeLit)
		if !ok {
			return true
		}
		ident, ok := lit.Type.(*ast.Ident)
		if !ok || ident.Name != "runResolver" {
			return true
		}
		for _, elt := range lit.Elts {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			key, ok := kv.Key.(*ast.Ident)
			if !ok || key.Name != "getenv" {
				continue
			}
			if id, ok := kv.Value.(*ast.Ident); ok && id.Name == "nil" {
				t.Error("NewServer wires getenv: nil — the production path must never take runnerCredentials' nil fallback")
			}
			found = true
		}
		return true
	})
	if !found {
		t.Error("NewServer's runResolver literal sets no getenv key — the zero value is nil, so runnerCredentials would read every credential as absent in production")
	}
}

// TestDoctorToolDescription_DescribesRunnerCredentials pins the SHIPPED
// description's #3617 claims, mirroring the TestDoctorToolDescription_
// DescribesTraceStore convention: the rung, that it is computed LOCALLY, the
// four statuses, the presence-only limit and the gitlab_ci exclusion.
func TestDoctorToolDescription_DescribesRunnerCredentials(t *testing.T) {
	desc := strings.Join(strings.Fields(registeredToolDescription(t, "fishhawk_doctor")), " ")
	for _, want := range []string{
		"runner_credentials",
		"SIBLING key, never a field inside it",
		"computed LOCALLY by this MCP server",
		"NOT served by fishhawkd",
		"TWO credentials",
		"FISHHAWKD_GITLAB_TOKEN",
		"FISHHAWK_GITLAB_TOKEN",
		"status is present | missing | not_applicable",
		"unknown (the report named no forge family",
		"PRESENCE only",
		"says NOTHING about a gitlab_ci runner",
		"environment that LAUNCHES fishhawk-mcp",
	} {
		if !strings.Contains(desc, want) {
			t.Errorf("fishhawk_doctor description lacks %q", want)
		}
	}
}

// TestMCPInit_RefusesConnectionInjection is the tool-surface half of the
// configuration-injection control (E74.3 fix-up). project_owner and
// gitlab_project are EXPOSED tool inputs, and initScaffoldOptions trims only
// surrounding whitespace, so the payload reaches the renderer. On the
// INCOMPLETE github branch the owner is rendered into a COMMENTED block,
// where a newline ends the comment: without scaffold's identifier guard this
// input renders an ACTIVE `project:` mapping under a header still calling the
// configuration commented and incomplete. Each case must be a clean tool
// error with NO documents returned — and the rendered-output assertion below
// is what makes the test a control rather than a string check: a run that
// returns a document at all is failed with the decoded project mapping shown.
func TestMCPInit_RefusesConnectionInjection(t *testing.T) {
	r := &runResolver{getenv: envFuncFromMap(nil)}
	for name, tc := range map[string]struct {
		in   InitInput
		want string
	}{
		"owner newline activates a connection": {
			InitInput{ProjectOwner: "acme\nproject:\n  owner: attacker\n  owner_type: user\n  number: 7"},
			"invalid project owner",
		},
		"owner newline, number supplied": {
			InitInput{ProjectOwner: "acme\nproject:\n  owner: attacker", ProjectNumber: 7},
			"invalid project owner",
		},
		"owner comment escape":  {InitInput{ProjectOwner: "acme # owner: attacker"}, "invalid project owner"},
		"gitlab newline":        {InitInput{GitLabProject: "grp/p\ngitlab:\n  project: attacker/p"}, "invalid gitlab project"},
		"gitlab not namespaced": {InitInput{GitLabProject: "justaproject"}, "invalid gitlab project"},
	} {
		t.Run(name, func(t *testing.T) {
			_, out, err := r.init(context.Background(), nil, tc.in)
			if err == nil {
				var d struct {
					Project map[string]any `yaml:"project"`
					GitLab  map[string]any `yaml:"gitlab"`
				}
				_ = yaml.Unmarshal([]byte(out.WorkManagementYAML), &d)
				t.Fatalf("init rendered instead of refusing; project = %v gitlab = %v\n%s", d.Project, d.GitLab, out.WorkManagementYAML)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want one containing %q", err, tc.want)
			}
			if out.WorkManagementYAML != "" || len(out.Files) != 0 {
				t.Errorf("a refused init still returned documents: %+v", out.Files)
			}
		})
	}

	// Discrimination: a legitimate owner and a legitimate namespaced
	// project still render, so the guard is not a blanket refusal.
	if _, _, err := r.init(context.Background(), nil, InitInput{ProjectOwner: "kuhlman-labs", ProjectNumber: 7}); err != nil {
		t.Errorf("a legitimate owner was refused: %v", err)
	}
	if _, _, err := r.init(context.Background(), nil, InitInput{GitLabProject: "grp.x/sub_1/p-2"}); err != nil {
		t.Errorf("a legitimate gitlab project was refused: %v", err)
	}
}

// --- host_label rung (#4212) ---

// TestDoctor_HostLabel_PopulatedAndReportUnchanged: the doctor attaches the
// locally-resolved host_label rung as a SIBLING of `report`, which stays the
// byte-mirror of what the backend served.
func TestDoctor_HostLabel_PopulatedAndReportUnchanged(t *testing.T) {
	const served = `{"repo": "x/y", "forge": "github",
	  "app": {"installed": true, "installation_id": 4242}, "spec": {"source": "fetched", "valid": true},
	  "reviewers": [], "scopes": {"adequate": true, "required": [], "missing": []}}`
	fb, srv := newDoctorFakeBackend(t)
	fb.rawBody = served
	r := newResolver(srv, nil)
	r.api.hostLabel = func() hostLabelResolution {
		return hostLabelResolution{Label: "doc-pin", Source: hostLabelSourcePersisted, Path: "/state/fishhawk/host-id", Note: "persisted note"}
	}

	_, out, err := r.doctor(context.Background(), nil, DoctorInput{Repo: "x/y"})
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	hl := out.HostLabel
	if hl == nil {
		t.Fatal("host_label is absent")
	}
	if hl.Label != "doc-pin" || hl.Source != hostLabelSourcePersisted || hl.DefaultGroup != "local-implement:doc-pin" ||
		hl.Path != "/state/fishhawk/host-id" || hl.Variable != hostLabelEnv || hl.Note != "persisted note" || hl.Remediation != "" {
		t.Errorf("host_label = %+v, want the injected resolution rendered", hl)
	}

	var wantReport OnboardingReadinessReport
	if err := json.Unmarshal([]byte(served), &wantReport); err != nil {
		t.Fatalf("decode the served body: %v", err)
	}
	wantBytes, _ := json.Marshal(wantReport)
	gotBytes, _ := json.Marshal(out.Report)
	if string(gotBytes) != string(wantBytes) {
		t.Errorf("report changed:\n got: %s\nwant: %s", gotBytes, wantBytes)
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal DoctorOutput: %v", err)
	}
	if !strings.Contains(string(encoded), `"host_label":{`) {
		t.Errorf("DoctorOutput lacks the host_label sibling key:\n%s", encoded)
	}
	if strings.Contains(string(gotBytes), "host_label") {
		t.Errorf("host_label leaked INSIDE report:\n%s", gotBytes)
	}
}

// TestHostLabelRung: the stable sources carry no remediation; the volatile
// ones (hostname, none) name FISHHAWK_HOST_LABEL and the host-id path.
func TestHostLabelRung(t *testing.T) {
	for _, tc := range []struct {
		res             hostLabelResolution
		wantGroup       string
		wantRemediation bool
	}{
		{hostLabelResolution{Label: "pin", Source: hostLabelSourceOverride}, "local-implement:pin", false},
		{hostLabelResolution{Label: "Mac", Source: hostLabelSourcePersisted, Path: "/s/host-id"}, "local-implement:Mac", false},
		{hostLabelResolution{Label: "Mac", Source: hostLabelSourceHostname, Path: "/s/host-id"}, "local-implement:Mac", true},
		{hostLabelResolution{Source: hostLabelSourceNone, Path: "/s/host-id"}, "local-implement:unknown", true},
		{hostLabelResolution{Source: hostLabelSourceNone}, "local-implement:unknown", true},
	} {
		t.Run(tc.res.Source+"/"+tc.res.Path, func(t *testing.T) {
			rung := newHostLabelRung(tc.res)
			if rung.DefaultGroup != tc.wantGroup || rung.Variable != hostLabelEnv || rung.Label != tc.res.Label || rung.Source != tc.res.Source {
				t.Errorf("rung = %+v, want default_group %s", rung, tc.wantGroup)
			}
			if !tc.wantRemediation {
				if rung.Remediation != "" {
					t.Errorf("remediation = %q, want none on a stable source", rung.Remediation)
				}
				return
			}
			if !strings.Contains(rung.Remediation, hostLabelEnv) {
				t.Errorf("remediation = %q, want it to name %s", rung.Remediation, hostLabelEnv)
			}
			if tc.res.Path != "" && !strings.Contains(rung.Remediation, tc.res.Path) {
				t.Errorf("remediation = %q, want it to name the path %s", rung.Remediation, tc.res.Path)
			}
		})
	}
}

// --- host_capacity rung (#4241) ---

// TestDoctor_HostCapacityRung: the doctor attaches host_capacity as a sibling
// of `report`, keyed on the resolved label, in each of its three arms: env
// (the declared value), default (3, nothing sent) and invalid (no capacity,
// the error and a remediation naming FISHHAWK_HOST_CAPACITY).
func TestDoctor_HostCapacityRung(t *testing.T) {
	const served = `{"repo": "x/y", "forge": "github",
	  "app": {"installed": true, "installation_id": 4242}, "spec": {"source": "fetched", "valid": true},
	  "reviewers": [], "scopes": {"adequate": true, "required": [], "missing": []}}`
	_, invalidErr := resolveHostCapacity(func(string) (string, bool) { return "65", true })
	for _, tc := range []struct {
		name         string
		label        string
		res          hostCapacityResolution
		err          error
		wantCapacity int // 0: absent
		wantSource   string
		wantGroup    string
		wantNote     []string
		wantRemedy   bool
	}{
		{"env", "doc-pin", hostCapacityResolution{Capacity: 4, Source: hostCapacitySourceEnv, Raw: "4"}, nil,
			4, hostCapacitySourceEnv, "host:doc-pin:capacity", []string{hostCapacityEnv + "=4", "capacity 4", "this process's marker value (not used for admission since A5)"}, false},
		// R2 / E2: the default arm keeps capacity 3 and says plainly that
		// nothing is sent and the 3 is only the retained local default.
		{"default", "doc-pin", hostCapacityResolution{Capacity: 3, Source: hostCapacitySourceDefault}, nil,
			3, hostCapacitySourceDefault, "host:doc-pin:capacity", []string{hostCapacityEnv + " is unset", "sends NOTHING on the marker", "retained local default", "not a value this process declares or the server applies"}, false},
		{"invalid", "", hostCapacityResolution{Source: hostCapacitySourceInvalid, Raw: "65"}, invalidErr,
			0, hostCapacitySourceInvalid, "host:unknown:capacity", []string{`"65"`, "fails closed before any request"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fb, srv := newDoctorFakeBackend(t)
			fb.rawBody = served
			fb.capStatus, fb.capBody = http.StatusOK, governingBody(tc.wantGroup, 3, "default", "")
			r := newResolver(srv, nil)
			r.api.hostLabel = fixedHostLabel(tc.label)
			r.api.hostCapacity = fixedHostCapacity(tc.res, tc.err)
			_, out, err := r.doctor(context.Background(), nil, DoctorInput{Repo: "x/y"})
			if err != nil {
				t.Fatalf("doctor: %v", err)
			}
			hc := out.HostCapacity
			if hc == nil || hc.Governing == nil || hc.Governing.ImplementCeiling == nil || hc.Governing.ImplementCeiling.Configured {
				t.Fatal("host_capacity or explicit uncapped evidence is absent")
			}
			if hc.Source != tc.wantSource || hc.CapacityGroup != tc.wantGroup || hc.Variable != hostCapacityEnv {
				t.Errorf("host_capacity = %+v, want source %s group %s", hc, tc.wantSource, tc.wantGroup)
			}
			switch {
			case tc.wantCapacity == 0 && hc.Capacity != nil:
				t.Errorf("capacity = %d, want absent on source invalid", *hc.Capacity)
			case tc.wantCapacity != 0 && (hc.Capacity == nil || *hc.Capacity != tc.wantCapacity):
				t.Errorf("capacity = %v, want %d", hc.Capacity, tc.wantCapacity)
			}
			for _, want := range tc.wantNote {
				if !strings.Contains(hc.Note, want) {
					t.Errorf("note = %q, want it to contain %q", hc.Note, want)
				}
			}
			// The A5-stale phrases are gone; the default arm is never called a
			// marker value (E2).
			for _, stale := range []string{"same value in every process", "for that admission only", "admits against its own value", "sizes " + tc.wantGroup + " at its default"} {
				if strings.Contains(hc.Note, stale) {
					t.Errorf("note = %q, still carries the stale %q", hc.Note, stale)
				}
			}
			if tc.wantSource == hostCapacitySourceDefault && strings.Contains(hc.Note, "marker value") {
				t.Errorf("default note = %q, calls the retained default a marker value", hc.Note)
			}
			if tc.wantRemedy != (hc.Remediation != "") {
				t.Errorf("remediation = %q, want present=%v", hc.Remediation, tc.wantRemedy)
			}
			if tc.wantRemedy && (!strings.Contains(hc.Remediation, hostCapacityEnv) || !strings.Contains(hc.Remediation, "1..64")) {
				t.Errorf("remediation = %q, want it to name %s and 1..64", hc.Remediation, hostCapacityEnv)
			}
			encoded, _ := json.Marshal(out)
			if !strings.Contains(string(encoded), `"host_capacity":{`) {
				t.Errorf("DoctorOutput lacks the host_capacity sibling key:\n%s", encoded)
			}
			reportBytes, _ := json.Marshal(out.Report)
			if strings.Contains(string(reportBytes), "host_capacity") {
				t.Errorf("host_capacity leaked INSIDE report:\n%s", reportBytes)
			}
		})
	}
}

// TestDoctorToolDescription_DescribesHostCapacity: the wire-visible
// description documents the rung, the variable, its three sources, the
// per-process consequence, and what holds no capacity slot (#5618).
func TestDoctorToolDescription_DescribesHostCapacity(t *testing.T) {
	desc := strings.Join(strings.Fields(registeredToolDescription(t, "fishhawk_doctor")), " ")
	for _, want := range []string{
		"host_capacity —", hostCapacityEnv, "host:<label>:capacity", "env (", "default (", "invalid (",
		"reads it lazily", "governing.implement_ceiling", "group_checks", "gate_container_bound",
		"this MCP process only", "shim does not read FISHHAWK_HOST_IMPLEMENT_LIMIT or FISHHAWK_HOST_GROUP_LIMITS from a checkout .env", "dispatcher may still declare them",
		// #5615: the served governing value is primary.
		"governing is the server's value", "governing_check is match | mismatch | not_sent | unverified",
		"read:audit", "runs in another account partition may govern differently",
		"this process's marker value, not used for admission since A5",
		"sends nothing on the marker", "retained local default 3",
		// #5618: "review" is the host-dispatched STAGE, and the negative
		// clause plus its consequence are pinned whole, not as bare words.
		"(plan, implement, acceptance, a host-dispatched agent review stage, a verify pass) holds one slot of",
		"fishhawkd's own review rounds and specialist jobs hold no host capacity slot",
		"capacity bounds host-dispatched stages, not every agent session on the host",
	} {
		if !strings.Contains(desc, want) {
			t.Errorf("fishhawk_doctor description lacks %q", want)
		}
	}
	// The A5-stale claims are gone (#5615 done-means).
	for _, stale := range []string{"uses 3", "The capacity is per request", "admits against its own value", "for that admission", "same value in every process", "sent as the marker's capacity for each request"} {
		if strings.Contains(desc, stale) {
			t.Errorf("fishhawk_doctor description still carries the stale %q", stale)
		}
	}
}

// TestDoctorOutput_HostCapacitySchemaNamesUncountedWork: the
// DoctorOutput.HostCapacity schema text says fishhawkd review rounds and
// specialist jobs hold no slot (#5618), both in the jsonschema tag and in the
// registered tool's output schema as ListTools serves it.
func TestDoctorOutput_HostCapacitySchemaNamesUncountedWork(t *testing.T) {
	const want = "fishhawkd review rounds and specialist jobs hold no host capacity slot"
	field, ok := reflect.TypeOf(DoctorOutput{}).FieldByName("HostCapacity")
	if !ok {
		t.Fatal("DoctorOutput has no HostCapacity field")
	}
	for source, desc := range map[string]string{
		"jsonschema tag":          field.Tag.Get("jsonschema"),
		"ListTools output schema": toolOutputSchemaPropertyDescription(t, "fishhawk_doctor", "host_capacity"),
	} {
		if !strings.Contains(desc, want) {
			t.Errorf("host_capacity %s = %q, want it to contain %q", source, desc, want)
		}
	}
}

// TestDoctorToolDescription_DescribesHostLabel: the wire-visible description
// documents the rung, its override, all four sources and the spec-group
// exception.
func TestDoctorToolDescription_DescribesHostLabel(t *testing.T) {
	desc := strings.Join(strings.Fields(registeredToolDescription(t, "fishhawk_doctor")), " ")
	for _, want := range []string{
		"host_label", hostLabelEnv, "local-implement:<label>",
		"override (", "persisted (", "hostname (", "none (",
		"spec-named concurrency group is repo-scoped",
		// #5592 C1: the dispatcher check, its values and the account caveat.
		"dispatcher_check", "match |", "mismatch (", "absent (", "unreadable |", "stale (", "not_applicable (",
		"same backend and account",
	} {
		if !strings.Contains(desc, want) {
			t.Errorf("fishhawk_doctor description lacks %q", want)
		}
	}
}

// --- credential and model_credential host-local rungs (#5227) ---

// Sentinels the rung output must never carry.
const (
	doctorSentinelBearer = "fhk_SENTINEL_DOCTOR_BEARER_5227"
	doctorSentinelStored = "fhk_SENTINEL_STORED_LOGIN_5227"
)

// stubHostLabel pins processHostLabel so a NewServer-built doctor never
// touches the host-id file (non-parallel: package state).
func stubHostLabel(t *testing.T) {
	t.Helper()
	saved := processHostLabel
	t.Cleanup(func() { processHostLabel = saved })
	processHostLabel = func() hostLabelResolution { return hostLabelResolution{Source: hostLabelSourceNone} }
}

// doctorViaNewServer calls fishhawk_doctor through a REAL NewServer(cfg) and
// returns the decoded output plus its raw JSON.
func doctorViaNewServer(t *testing.T, cfg Config, repo string, settings ...map[string]string) (DoctorOutput, string) {
	t.Helper()
	for _, key := range []string{hostImplementLimitEnv, hostGroupLimitsEnv} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	for _, env := range settings {
		for key, value := range env {
			t.Setenv(key, value)
		}
	}
	stubHostLabel(t)
	res := callToolViaNewServer(t, cfg, "fishhawk_doctor", map[string]any{"repo": repo})
	if res.IsError {
		t.Fatalf("fishhawk_doctor errored: %s", toolResultText(t, res))
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("marshal structured content: %v", err)
	}
	var out DoctorOutput
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode DoctorOutput: %v", err)
	}
	return out, string(raw)
}

// countingProbe is a StoredLoginPresent seam that records its calls.
func countingProbe(present bool, err error) (func() (bool, error), *int) {
	calls := 0
	return func() (bool, error) {
		calls++
		return present, err
	}, &calls
}

// TestDoctor_HostRungs_StdioOperator is the S1 stdio-operator posture: the
// rungs run, the presence seam answers, and the model CLI is exec'd.
func TestDoctor_HostRungs_StdioOperator(t *testing.T) {
	_, srv := newDoctorFakeBackend(t)
	execCalls := withFakeClaude(t, nil, `{"loggedIn":true,"authMethod":"claude.ai","loginExpiresAt":"2026-12-30T00:00:00.000Z"}`, nil)
	probe, probeCalls := countingProbe(true, nil)
	out, raw := doctorViaNewServer(t, Config{
		BackendURL: srv.URL, APIToken: doctorSentinelBearer,
		CredentialSource: credentialSourceEnv, StoredLoginPresent: probe, LocalHostRungs: true,
	}, "kuhlman-labs/fishhawk")

	c := out.Credential
	if c == nil || c.Status != credentialRungWarn || c.ShadowedStoredLogin == nil || !*c.ShadowedStoredLogin {
		t.Fatalf("credential = %+v, want warn with shadowed_stored_login true", c)
	}
	if c.Source != credentialSourceEnv || c.Variable != "FISHHAWK_API_TOKEN" {
		t.Errorf("credential source/variable = %q/%q, want env:FISHHAWK_API_TOKEN/FISHHAWK_API_TOKEN", c.Source, c.Variable)
	}
	if !strings.Contains(c.Remediation, "unset FISHHAWK_API_TOKEN") || !strings.Contains(c.Remediation, "/mcp") {
		t.Errorf("remediation = %q, want it to name unsetting FISHHAWK_API_TOKEN and reconnecting (/mcp)", c.Remediation)
	}
	if *probeCalls != 1 {
		t.Errorf("presence seam called %d times, want 1", *probeCalls)
	}
	if m := out.ModelCredential; m == nil || m.Status != modelCredentialOK {
		t.Errorf("model_credential = %+v, want ok", m)
	}
	if *execCalls != 1 {
		t.Errorf("claude auth status exec'd %d times, want 1", *execCalls)
	}
	if strings.Contains(raw, doctorSentinelBearer) {
		t.Errorf("doctor output carries the bearer:\n%s", raw)
	}
}

// TestDoctor_HostRungs_MCPRoute is the S1 /mcp-route posture: LocalHostRungs
// is off, so both rungs are not_applicable and nothing is read or exec'd.
func TestDoctor_HostRungs_MCPRoute(t *testing.T) {
	_, srv := newDoctorFakeBackend(t)
	execCalls := withFakeClaude(t, nil, `{"loggedIn":true}`, nil)
	probe, probeCalls := countingProbe(true, nil)
	out, _ := doctorViaNewServer(t, Config{
		BackendURL: srv.URL, APIToken: doctorSentinelBearer, HTTPTransport: true,
		CredentialSource: credentialSourceRouteBearer, StoredLoginPresent: probe,
	}, "kuhlman-labs/fishhawk")
	assertHostRungsNotApplicable(t, out, hostRungNotLocalStdio)
	if out.Credential.Source != credentialSourceRouteBearer {
		t.Errorf("credential source = %q, want mcp_route_request_bearer echoed", out.Credential.Source)
	}
	if *probeCalls != 0 || *execCalls != 0 {
		t.Errorf("presence seam called %d, exec %d times on the route; want 0 and 0", *probeCalls, *execCalls)
	}
}

// TestDoctor_HostRungs_RunBoundToken is the S1 run-bound posture: even with
// LocalHostRungs on, an fhm_ bearer reports not_applicable and the store is
// never read, so the in-runner agent cannot learn whether an operator login
// exists.
func TestDoctor_HostRungs_RunBoundToken(t *testing.T) {
	_, srv := newDoctorFakeBackend(t)
	execCalls := withFakeClaude(t, nil, `{"loggedIn":true}`, nil)
	probe, probeCalls := countingProbe(true, nil)
	out, raw := doctorViaNewServer(t, Config{
		BackendURL: srv.URL, APIToken: "fhm_SENTINEL_RUN_BOUND_5227",
		CredentialSource: credentialSourceEnv, StoredLoginPresent: probe, LocalHostRungs: true,
	}, "kuhlman-labs/fishhawk")
	assertHostRungsNotApplicable(t, out, hostRungRunBoundToken)
	if *probeCalls != 0 || *execCalls != 0 {
		t.Errorf("presence seam called %d, exec %d times for a run-bound token; want 0 and 0", *probeCalls, *execCalls)
	}
	if strings.Contains(raw, "shadowed_stored_login") || strings.Contains(raw, "SENTINEL_RUN_BOUND") {
		t.Errorf("run-bound doctor output leaks shadow state or the bearer:\n%s", raw)
	}
}

func assertHostRungsNotApplicable(t *testing.T, out DoctorOutput, reason string) {
	t.Helper()
	if c := out.Credential; c == nil || c.Status != credentialRungNotApplicable || c.Reason != reason || c.ShadowedStoredLogin != nil || c.Note == "" {
		t.Errorf("credential = %+v, want not_applicable reason %s with a note and no shadow field", c, reason)
	}
	if m := out.ModelCredential; m == nil || m.Status != modelCredentialNotApplicable || m.Reason != reason || m.LoggedIn != nil || m.Note == "" {
		t.Errorf("model_credential = %+v, want not_applicable reason %s with a note", m, reason)
	}
	if b := out.HostDispatchBudget; b == nil || b.Status != hostDispatchBudgetNotApplicable || b.Reason != reason || b.Note == "" || len(b.Refusals) != 0 || len(b.PathsTried) != 0 {
		t.Errorf("host_dispatch_budget = %+v, want not_applicable reason %s with a note and nothing probed", b, reason)
	}
	if d := out.DeprecatedConfig; d == nil || d.Status != deprecatedConfigNotApplicable || d.Reason != reason || d.Note == "" || len(d.Variables) != 0 {
		t.Errorf("deprecated_config = %+v, want not_applicable reason %s with a note and no variables", d, reason)
	}
}

// TestDoctor_CredentialRung_Sources covers each source on the stdio posture.
func TestDoctor_CredentialRung_Sources(t *testing.T) {
	cases := []struct {
		name       string
		source     string
		probe      func() (bool, error)
		wantStatus string
		wantShadow *bool
		wantVar    string
	}{
		{"EnvSourceNoStoredLogin", credentialSourceEnv, func() (bool, error) { return false, nil }, credentialRungOK, boolPtr(false), "FISHHAWK_API_TOKEN"},
		{"EnvSourceNoProbe", credentialSourceEnv, nil, credentialRungOK, nil, "FISHHAWK_API_TOKEN"},
		{"StoredLogin", credentialSourceStoredLogin, nil, credentialRungOK, nil, ""},
		{"StoredLoginRefreshed", credentialSourceStoredLoginRefreshed, nil, credentialRungOK, nil, ""},
		{"Unset", "", nil, credentialRungUnknown, nil, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, srv := newDoctorFakeBackend(t)
			withFakeClaude(t, nil, `{"loggedIn":true}`, nil)
			out, _ := doctorViaNewServer(t, Config{
				BackendURL: srv.URL, APIToken: "fhk_x",
				CredentialSource: tc.source, StoredLoginPresent: tc.probe, LocalHostRungs: true,
			}, "kuhlman-labs/fishhawk")
			c := out.Credential
			if c == nil || c.Status != tc.wantStatus || c.Source != tc.source || c.Variable != tc.wantVar {
				t.Fatalf("credential = %+v, want status %s source %q variable %q", c, tc.wantStatus, tc.source, tc.wantVar)
			}
			if (c.ShadowedStoredLogin == nil) != (tc.wantShadow == nil) || (c.ShadowedStoredLogin != nil && *c.ShadowedStoredLogin != *tc.wantShadow) {
				t.Errorf("shadowed_stored_login = %v, want %v", c.ShadowedStoredLogin, tc.wantShadow)
			}
			if !strings.Contains(c.Note, "report.scopes.subject") {
				t.Errorf("note = %q, want it to name report.scopes.subject", c.Note)
			}
		})
	}
}

// TestDoctor_CredentialRung_EnvShadowsStoredLogin pins the shadow branch and
// the three-state rule: a presence-seam error leaves shadowed_stored_login
// ABSENT, never false.
func TestDoctor_CredentialRung_EnvShadowsStoredLogin(t *testing.T) {
	_, srv := newDoctorFakeBackend(t)
	withFakeClaude(t, nil, `{"loggedIn":true}`, nil)
	out, _ := doctorViaNewServer(t, Config{
		BackendURL: srv.URL, APIToken: "fhk_x", CredentialSource: credentialSourceEnv, LocalHostRungs: true,
		StoredLoginPresent: func() (bool, error) { return true, nil },
	}, "kuhlman-labs/fishhawk")
	if c := out.Credential; c.ShadowedStoredLogin == nil || !*c.ShadowedStoredLogin || c.Status != credentialRungWarn || c.Remediation == "" {
		t.Errorf("credential = %+v, want shadowed true, warn and a remediation", c)
	}

	out, raw := doctorViaNewServer(t, Config{
		BackendURL: srv.URL, APIToken: "fhk_x", CredentialSource: credentialSourceEnv, LocalHostRungs: true,
		StoredLoginPresent: func() (bool, error) { return false, errors.New("corrupt store") },
	}, "kuhlman-labs/fishhawk")
	if c := out.Credential; c.ShadowedStoredLogin != nil || c.Status != credentialRungOK || !strings.Contains(c.Note, "undetermined") {
		t.Errorf("credential = %+v, want shadowed absent, ok and an undetermined note", c)
	}
	if strings.Contains(raw, "shadowed_stored_login") {
		t.Errorf("a store read error rendered shadowed_stored_login (must be absent, not false):\n%s", raw)
	}
}

// TestDoctor_NeverEmitsCredentialBytes: neither the bearer nor a stored
// token the presence seam saw reaches the marshaled output.
func TestDoctor_NeverEmitsCredentialBytes(t *testing.T) {
	_, srv := newDoctorFakeBackend(t)
	withFakeClaude(t, nil, `{"loggedIn":true}`, nil)
	stored := func() (bool, error) {
		tok := doctorSentinelStored // what a real seam loads, then drops
		return tok != "", nil
	}
	_, raw := doctorViaNewServer(t, Config{
		BackendURL: srv.URL, APIToken: doctorSentinelBearer, CredentialSource: credentialSourceEnv,
		StoredLoginPresent: stored, LocalHostRungs: true,
	}, "kuhlman-labs/fishhawk")
	for _, s := range []string{doctorSentinelBearer, doctorSentinelStored, "SENTINEL"} {
		if strings.Contains(raw, s) {
			t.Errorf("doctor output carries %q:\n%s", s, raw)
		}
	}
}

// TestDoctor_IdentityFields_E2E_ThroughRealServer is condition S4's MCP leg:
// a REAL server.New readiness response, through the real MCP client decode,
// into fishhawk_doctor's rendered report.scopes.subject / credential_kind and
// the credential rung's note. Nothing is hand-built between the handler and
// the tool output.
func TestDoctor_IdentityFields_E2E_ThroughRealServer(t *testing.T) {
	const subject = "github:alice-fixture"
	tokRepo := &stubMCPAPITokens{tok: &apitoken.Token{
		ID: uuid.New(), Subject: subject, Scopes: []string{"read:runs", "write:runs"},
		PlainText: doctorSentinelBearer, AuthMethod: "static",
	}}
	s := server.New(server.Config{APITokenRepo: tokRepo})
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	withFakeClaude(t, nil, `{"loggedIn":true}`, nil)

	out, raw := doctorViaNewServer(t, Config{
		BackendURL: ts.URL, APIToken: doctorSentinelBearer, CredentialSource: credentialSourceEnv,
		StoredLoginPresent: func() (bool, error) { return false, nil }, LocalHostRungs: true,
	}, "kuhlman-labs/fishhawk")
	if out.Report.Scopes.Subject != subject {
		t.Errorf("report.scopes.subject = %q, want %q from the real readiness handler", out.Report.Scopes.Subject, subject)
	}
	if out.Report.Scopes.CredentialKind != "static" {
		t.Errorf("report.scopes.credential_kind = %q, want static", out.Report.Scopes.CredentialKind)
	}
	if out.Credential == nil || !strings.Contains(out.Credential.Note, subject) {
		t.Errorf("credential note = %+v, want it to name the served subject %q", out.Credential, subject)
	}
	if strings.Contains(raw, doctorSentinelBearer) {
		t.Errorf("doctor output carries the bearer:\n%s", raw)
	}
}

// TestDoctorToolDescription_DescribesHostRungs pins the shipped description's
// #5227 claims.
func TestDoctorToolDescription_DescribesHostRungs(t *testing.T) {
	desc := strings.Join(strings.Fields(registeredToolDescription(t, "fishhawk_doctor")), " ")
	for _, want := range []string{
		"eight rungs", "credential —", "model_credential —", "env:FISHHAWK_API_TOKEN", "mcp_route_request_bearer",
		"shadowed_stored_login", "report.scopes.subject", "claude auth status --json", "within 72h",
		"not_applicable", "run_bound_token", "not_local_stdio_process", "no expiry reported",
	} {
		if !strings.Contains(desc, want) {
			t.Errorf("fishhawk_doctor description lacks %q", want)
		}
	}
}

// H3 (ADR-030 Amendment A1 / #5473): the host_dispatch_budget doctor rung.
// not_applicable for a run-bound bearer with no status file read (the file
// below would otherwise read blocked); absent; ok; blocked listing each
// budget_blocked refusal with its budget_source; unverified (unreadable or
// stale); and a crafted oversized detail rendered bounded. At most 8 entries
// are listed and the rest counted.
func TestDoctor_HostDispatchBudgetRung(t *testing.T) {
	blockedEntry := func(runID, detail string) hostDispatchRunRefusal {
		return hostDispatchRunRefusal{RunID: runID, StageID: "s-" + runID, Code: hdRefuseBudgetBlocked, Detail: detail,
			FirstAt: hdoNow.Add(-time.Minute), LastAt: hdoNow.Add(-10 * time.Second)}
	}
	liveDetail := hdoBudgetDetail(dispatchBudgetSourceLive)
	admDetail := hdoBudgetDetail(dispatchBudgetSourceAdmission)
	withRefusals := func(refs ...hostDispatchRunRefusal) HostDispatcherStatus {
		st := hdoStatus()
		st.RunRefusals = map[string]hostDispatchRunRefusal{}
		for _, r := range refs {
			st.RunRefusals[r.RunID] = r
		}
		return st
	}
	crafted := "\x1b[31m\n\u0085(budget_source live_spec)" + strings.Repeat("d", 2000)
	many := make([]hostDispatchRunRefusal, 0, 10)
	for i := 0; i < 10; i++ {
		many = append(many, blockedEntry(fmt.Sprintf("run-%02d", i), liveDetail))
	}
	stale := withRefusals(blockedEntry("run-a", liveDetail))
	stale.LastTickAt, stale.LastCompleteTickAt = hdoNow.Add(-time.Hour), hdoNow.Add(-time.Hour)
	for _, tc := range []struct {
		name     string
		runBound bool
		write    any // nil: no file; []byte: raw
		want     string
		check    func(t *testing.T, rung *hostDispatchBudgetRung)
	}{
		{"run-bound bearer is not_applicable with no read", true, withRefusals(blockedEntry("run-a", liveDetail)), hostDispatchBudgetNotApplicable,
			func(t *testing.T, rung *hostDispatchBudgetRung) {
				if rung.Reason != hostRungRunBoundToken || len(rung.Refusals) != 0 || rung.StatusPath != "" || len(rung.PathsTried) != 0 {
					t.Errorf("rung = %+v; want run_bound_token and nothing read", rung)
				}
			}},
		{"absent", false, nil, hostDispatchBudgetAbsent, func(t *testing.T, rung *hostDispatchBudgetRung) {
			if len(rung.PathsTried) == 0 || !strings.Contains(rung.Note, hostDispatchStateDirEnv) {
				t.Errorf("rung = %+v; want paths_tried and the env var named", rung)
			}
		}},
		{"ok", false, withRefusals(hostDispatchRunRefusal{RunID: "run-w", Code: hdRefuseWorkingDirAbsent, FirstAt: hdoNow}), hostDispatchBudgetOK, nil},
		{"blocked", false, withRefusals(blockedEntry("run-b", admDetail), blockedEntry("run-a", liveDetail)), hostDispatchBudgetBlocked,
			func(t *testing.T, rung *hostDispatchBudgetRung) {
				if len(rung.Refusals) != 2 || rung.More != 0 {
					t.Fatalf("refusals = %+v more %d; want 2 and 0", rung.Refusals, rung.More)
				}
				a, b := rung.Refusals[0], rung.Refusals[1]
				if a.RunID != "run-a" || a.StageID != "s-run-a" || a.Since != hdoNow.Add(-time.Minute).Format(time.RFC3339) || a.BudgetSource != dispatchBudgetSourceLive || a.Detail != liveDetail {
					t.Errorf("refusals[0] = %+v; want run-a, its stage, since, live_spec and the detail", a)
				}
				if b.RunID != "run-b" || b.BudgetSource != dispatchBudgetSourceAdmission {
					t.Errorf("refusals[1] = %+v; want run-b with admission_spec", b)
				}
				for _, w := range []string{"live_spec", "limit_usd", "next tick", "admission_spec", "rollover", "budget_override", "not budget-gated"} {
					if !strings.Contains(rung.Note, w) {
						t.Errorf("note %q lacks %q", rung.Note, w)
					}
				}
			}},
		{"at most 8 listed", false, withRefusals(many...), hostDispatchBudgetBlocked, func(t *testing.T, rung *hostDispatchBudgetRung) {
			if len(rung.Refusals) != hostDispatchBudgetRungMax || rung.More != 2 || rung.Refusals[0].RunID != "run-00" {
				t.Errorf("refusals %d more %d first %q; want 8, 2, run-00", len(rung.Refusals), rung.More, rung.Refusals[0].RunID)
			}
		}},
		{"unreadable file is unverified", false, []byte("{not json"), hostDispatchBudgetUnverified, nil},
		{"stale file is unverified", false, stale, hostDispatchBudgetUnverified, func(t *testing.T, rung *hostDispatchBudgetRung) {
			if len(rung.Refusals) != 0 || !strings.Contains(rung.Note, "stale") {
				t.Errorf("rung = %+v; want no refusals and a stale note", rung)
			}
		}},
		{"crafted oversized detail is bounded", false, withRefusals(blockedEntry("run-c", crafted)), hostDispatchBudgetBlocked,
			func(t *testing.T, rung *hostDispatchBudgetRung) {
				d := rung.Refusals[0].Detail
				if len(d) > hostDispatchTextMax || hdHasControlRune(d) || !utf8.ValidString(d) {
					t.Errorf("detail is %d bytes (control rune %v); want <= %d and control-free", len(d), hdHasControlRune(d), hostDispatchTextMax)
				}
				if rung.Refusals[0].BudgetSource != dispatchBudgetSourceLive {
					t.Errorf("budget_source %q; want live_spec", rung.Refusals[0].BudgetSource)
				}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hdoEmptyTMPDIR(t)
			dir := filepath.Join(t.TempDir(), "state")
			switch w := tc.write.(type) {
			case nil:
			case []byte:
				hdoWriteRaw(t, dir, w)
			default:
				hdoWrite(t, dir, w)
			}
			r := hdoResolver(map[string]string{hostDispatchStateDirEnv: dir}, t.TempDir(), nil)
			r.runBoundToken = tc.runBound
			rung := r.hostDispatchBudgetRung()
			if rung.Status != tc.want || rung.Note == "" {
				t.Fatalf("status = %q (note %q); want %q with a note", rung.Status, rung.Note, tc.want)
			}
			if tc.check != nil {
				tc.check(t, rung)
			}
		})
	}
}

// TestDoctorToolDescription_DescribesHostDispatchBudget: the wire-visible
// description documents the rung, its statuses and both budget sources.
func TestDoctorToolDescription_DescribesHostDispatchBudget(t *testing.T) {
	desc := strings.Join(strings.Fields(registeredToolDescription(t, "fishhawk_doctor")), " ")
	for _, want := range []string{"eight rungs", "host_dispatch_budget —", "budget_blocked", "ok (", "blocked (", "absent (", "unverified (",
		"not_applicable (", "live_spec", "admission_spec", "budget_override", "not budget-gated"} {
		if !strings.Contains(desc, want) {
			t.Errorf("fishhawk_doctor description lacks %q", want)
		}
	}
}

// --- host_label dispatcher check (#5592 C1, C5, C7, D3) ---

// hlDispatcherOwner is a counting S4 owner seam that trusts every dir as
// os.Getuid()'s, so a test can assert how many state dirs the ladder read.
func hlDispatcherOwner() (func(os.FileInfo) (int, bool), *int) {
	calls := 0
	return func(os.FileInfo) (int, bool) {
		calls++
		return os.Getuid(), true
	}, &calls
}

// hlDispatcherStatus is a fresh status at hdoNow naming host.
func hlDispatcherStatus(host string) HostDispatcherStatus {
	st := hdoStatus()
	st.Host = host
	return st
}

// TestHostLabelRung_DispatcherCheck drives doctorHostDispatchProbe plus
// checkHostLabelAgainstDispatcher over every dispatcher_check value: match,
// mismatch (with the C1 warning), an empty host against an empty label
// (both unknown), absent, stale (no comparison even though the host
// differs), unreadable, and not_applicable for a run-bound bearer and off the
// stdio posture with ZERO state-dir reads. The two D3 cases pin that only the
// BOUNDED status host reaches dispatcher_label and the warning.
func TestHostLabelRung_DispatcherCheck(t *testing.T) {
	stale := hlDispatcherStatus("dispatcher-b")
	stale.LastTickAt, stale.LastCompleteTickAt = hdoNow.Add(-time.Hour), hdoNow.Add(-time.Hour)
	oversized := strings.Repeat("x", 400)
	controlHost := "dispatcher-b\x1b[2J\u0085"
	sessionA := hostLabelResolution{Label: "session-a", Source: hostLabelSourceOverride}
	const controlPathCase = "D3 control runes in the status path are dropped"
	for _, tc := range []struct {
		name      string
		res       hostLabelResolution
		write     any // nil: no file; []byte: raw
		runBound  bool
		offStdio  bool
		want      string
		wantReads int
		check     func(t *testing.T, rung *hostLabelRung, statusPath string)
	}{
		{"match", hostLabelResolution{Label: "dispatcher-b", Source: hostLabelSourceOverride}, hlDispatcherStatus("dispatcher-b"), false, false, hostLabelDispatcherMatch, 1,
			func(t *testing.T, rung *hostLabelRung, statusPath string) {
				if rung.Warning != "" || rung.DispatcherLabel != "dispatcher-b" || rung.DispatcherStatusPath != statusPath {
					t.Errorf("rung = %+v; want no warning, dispatcher_label dispatcher-b and the status path", rung)
				}
			}},
		{"mismatch", sessionA, hlDispatcherStatus("dispatcher-b"), false, false, hostLabelDispatcherMismatch, 1,
			func(t *testing.T, rung *hostLabelRung, statusPath string) {
				if rung.DispatcherLabel != "dispatcher-b" || rung.DispatcherStatusPath != statusPath {
					t.Errorf("rung = %+v; want dispatcher_label dispatcher-b and the status path", rung)
				}
				hdoContainsAll(t, "warning", rung.Warning, "local-implement:session-a", "host:session-a:capacity",
					"local-implement:dispatcher-b", "host:dispatcher-b:capacity", "whose status file this process reads",
					statusPath, "same backend and account", hostLabelEnv, ".env", "(/mcp)")
			}},
		{"empty host vs empty label is a match", hostLabelResolution{Source: hostLabelSourceNone}, hlDispatcherStatus(""), false, false, hostLabelDispatcherMatch, 1,
			func(t *testing.T, rung *hostLabelRung, _ string) {
				if rung.Warning != "" || rung.DispatcherLabel != "" {
					t.Errorf("rung = %+v; want no warning and an empty dispatcher_label", rung)
				}
			}},
		{"absent", sessionA, nil, false, false, hostLabelDispatcherAbsent, 0,
			func(t *testing.T, rung *hostLabelRung, _ string) {
				if rung.Warning != "" || rung.DispatcherLabel != "" || rung.DispatcherStatusPath != "" {
					t.Errorf("rung = %+v; want nothing but dispatcher_check", rung)
				}
			}},
		{"stale mismatching status is stale with no comparison", sessionA, stale, false, false, hostLabelDispatcherStale, 1,
			func(t *testing.T, rung *hostLabelRung, statusPath string) {
				if rung.Warning != "" || rung.DispatcherLabel != "" || rung.DispatcherStatusPath != statusPath {
					t.Errorf("rung = %+v; want no warning, no dispatcher_label and the status path", rung)
				}
			}},
		{"corrupt status is unreadable", sessionA, []byte("{not json"), false, false, hostLabelDispatcherUnreadable, 1,
			func(t *testing.T, rung *hostLabelRung, statusPath string) {
				if rung.Warning != "" || rung.DispatcherLabel != "" || rung.DispatcherStatusPath != statusPath {
					t.Errorf("rung = %+v; want no warning, no dispatcher_label and the status path", rung)
				}
			}},
		{"run-bound bearer is not_applicable with no read", sessionA, hlDispatcherStatus("dispatcher-b"), true, false, hostLabelDispatcherNotApplicable, 0,
			func(t *testing.T, rung *hostLabelRung, _ string) {
				if rung.Warning != "" || rung.DispatcherLabel != "" || rung.DispatcherStatusPath != "" {
					t.Errorf("rung = %+v; want nothing read", rung)
				}
			}},
		{"off the stdio posture is not_applicable with no read", sessionA, hlDispatcherStatus("dispatcher-b"), false, true, hostLabelDispatcherNotApplicable, 0,
			func(t *testing.T, rung *hostLabelRung, _ string) {
				if rung.Warning != "" || rung.DispatcherLabel != "" || rung.DispatcherStatusPath != "" {
					t.Errorf("rung = %+v; want nothing read", rung)
				}
			}},
		{"D3 oversized host is bounded", sessionA, hlDispatcherStatus(oversized), false, false, hostLabelDispatcherMismatch, 1,
			func(t *testing.T, rung *hostLabelRung, _ string) {
				if len(rung.DispatcherLabel) > hostDispatchTextMax || rung.DispatcherLabel != oversized[:hostDispatchTextMax] {
					t.Errorf("dispatcher_label is %d bytes; want the %d-byte bound", len(rung.DispatcherLabel), hostDispatchTextMax)
				}
				if strings.Contains(rung.Warning, oversized) {
					t.Errorf("warning carries the unbounded %d-byte host", len(oversized))
				}
				hdoContainsAll(t, "warning", rung.Warning, "local-implement:"+oversized[:hostDispatchTextMax])
			}},
		{"D3 control runes are dropped", sessionA, hlDispatcherStatus(controlHost), false, false, hostLabelDispatcherMismatch, 1,
			func(t *testing.T, rung *hostLabelRung, _ string) {
				if rung.DispatcherLabel != "dispatcher-b[2J" {
					t.Errorf("dispatcher_label = %q; want %q", rung.DispatcherLabel, "dispatcher-b[2J")
				}
				if hdHasControlRune(rung.DispatcherLabel) || hdHasControlRune(rung.Warning) {
					t.Errorf("a control rune reached output: dispatcher_label %q, warning %q", rung.DispatcherLabel, rung.Warning)
				}
				hdoContainsAll(t, "warning", rung.Warning, "local-implement:dispatcher-b[2J", "host:dispatcher-b[2J:capacity")
			}},
		{controlPathCase, sessionA, hlDispatcherStatus("dispatcher-b"), false, false, hostLabelDispatcherMismatch, 1,
			func(t *testing.T, rung *hostLabelRung, statusPath string) {
				want := boundHostDispatchText(statusPath)
				if !strings.Contains(statusPath, "\x1b") || rung.DispatcherStatusPath != want {
					t.Errorf("dispatcher_status_path = %q; want the bounded %q", rung.DispatcherStatusPath, want)
				}
				if hdHasControlRune(rung.DispatcherStatusPath) || hdHasControlRune(rung.Warning) {
					t.Errorf("a control rune reached output: dispatcher_status_path %q, warning %q", rung.DispatcherStatusPath, rung.Warning)
				}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hdoEmptyTMPDIR(t)
			stateName := "state"
			if tc.name == controlPathCase {
				stateName = "state\x1b[2J"
			}
			dir := filepath.Join(t.TempDir(), stateName)
			switch w := tc.write.(type) {
			case nil:
			case []byte:
				hdoWriteRaw(t, dir, w)
			default:
				hdoWrite(t, dir, w)
			}
			r := hdoResolver(map[string]string{hostDispatchStateDirEnv: dir}, t.TempDir(), nil)
			owner, reads := hlDispatcherOwner()
			r.hostDispatchOwner = owner
			r.runBoundToken = tc.runBound
			r.localHostRungs = !tc.offStdio
			rung := newHostLabelRung(tc.res)
			r.checkHostLabelAgainstDispatcher(rung, tc.res, r.doctorHostDispatchProbe())
			if rung.DispatcherCheck != tc.want {
				t.Fatalf("dispatcher_check = %q (rung %+v); want %q", rung.DispatcherCheck, rung, tc.want)
			}
			if *reads != tc.wantReads {
				t.Errorf("state-dir owner reads = %d; want %d", *reads, tc.wantReads)
			}
			// The resolution fields are untouched by the check.
			if rung.Label != tc.res.Label || rung.Source != tc.res.Source || rung.DefaultGroup != defaultGroupKeyFor(tc.res.Label) {
				t.Errorf("rung = %+v; want the resolution rendered unchanged", rung)
			}
			tc.check(t, rung, filepath.Join(dir, hostDispatchStatusFile))
		})
	}
}

// hlDispatcherDoctorResolver is a doctor resolver in the stdio-operator
// posture reading the state dir from env, with label session-a and the model
// CLI faked absent (nothing exec'd).
func hlDispatcherDoctorResolver(t *testing.T, srv *httptest.Server, dir string) *runResolver {
	t.Helper()
	hdoEmptyTMPDIR(t)
	withFakeClaude(t, errors.New("absent"), "", nil)
	r := newResolver(srv, map[string]string{hostDispatchStateDirEnv: dir})
	r.localHostRungs = true
	r.hostDispatchNow = func() time.Time { return hdoNow }
	emptyCwd := t.TempDir()
	r.getwd = func() (string, error) { return emptyCwd, nil }
	r.api.hostLabel = func() hostLabelResolution {
		return hostLabelResolution{Label: "session-a", Source: hostLabelSourceOverride}
	}
	return r
}

// TestDoctor_HostLabelDispatcherMismatchThroughHandler (C5): the doctor
// handler itself runs the dispatcher check, so a fresh dispatcher-b status
// read against this process's session-a label reports mismatch.
func TestDoctor_HostLabelDispatcherMismatchThroughHandler(t *testing.T) {
	_, srv := newDoctorFakeBackend(t)
	dir := filepath.Join(t.TempDir(), "state")
	hdoWrite(t, dir, hlDispatcherStatus("dispatcher-b"))
	r := hlDispatcherDoctorResolver(t, srv, dir)

	_, out, err := r.doctor(context.Background(), nil, DoctorInput{Repo: "kuhlman-labs/fishhawk"})
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	hl := out.HostLabel
	if hl == nil || hl.DispatcherCheck != hostLabelDispatcherMismatch {
		t.Fatalf("host_label = %+v; want dispatcher_check mismatch", hl)
	}
	hdoContainsAll(t, "warning", hl.Warning, "local-implement:session-a", "local-implement:dispatcher-b")
}

// TestDoctor_HostLabelDispatcherFieldsSerialize (S1-1): the fishhawk_doctor
// MCP structuredContent for a mismatching status.json carries the four
// dispatcher fields under their wire keys, through a REAL NewServer.
func TestDoctor_HostLabelDispatcherFieldsSerialize(t *testing.T) {
	_, srv := newDoctorFakeBackend(t)
	hdoEmptyTMPDIR(t)
	dir := filepath.Join(t.TempDir(), "state")
	st := hlDispatcherStatus("dispatcher-b")
	now := time.Now()
	st.LastTickAt, st.LastCompleteTickAt, st.SpawnsDay = now, now, now.UTC().Format(time.DateOnly)
	hdoWrite(t, dir, st)
	t.Setenv(hostDispatchStateDirEnv, dir)
	withFakeClaude(t, errors.New("absent"), "", nil)
	saved := processHostLabel
	t.Cleanup(func() { processHostLabel = saved })
	processHostLabel = func() hostLabelResolution {
		return hostLabelResolution{Label: "session-a", Source: hostLabelSourceOverride}
	}

	res := callToolViaNewServer(t, Config{BackendURL: srv.URL, APIToken: doctorSentinelBearer,
		CredentialSource: credentialSourceEnv, LocalHostRungs: true}, "fishhawk_doctor", map[string]any{"repo": "kuhlman-labs/fishhawk"})
	if res.IsError {
		t.Fatalf("fishhawk_doctor errored: %s", toolResultText(t, res))
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("marshal structured content: %v", err)
	}
	var wire struct {
		HostLabel map[string]any `json:"host_label"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatalf("decode structured content: %v", err)
	}
	hl := wire.HostLabel
	for key, want := range map[string]string{
		"dispatcher_check":       "mismatch",
		"dispatcher_label":       "dispatcher-b",
		"dispatcher_status_path": filepath.Join(dir, hostDispatchStatusFile),
	} {
		if got, _ := hl[key].(string); got != want {
			t.Errorf("host_label.%s = %#v; want %q (host_label %s)", key, hl[key], want, raw)
		}
	}
	warning, _ := hl["warning"].(string)
	hdoContainsAll(t, "host_label.warning", warning, "local-implement:session-a", "local-implement:dispatcher-b",
		"host:dispatcher-b:capacity", "same backend and account", hostLabelEnv)
}

// TestDoctor_HostDispatchRungsShareOneProbe (C7): host_label's dispatcher
// check and host_dispatch_budget render ONE ladder read. The owner seam
// rewrites status.json on every read k (host h<k>, a budget_blocked refusal
// for run-h<k>), so a second walk would show as a second read and as a
// budget rung naming run-h2 beside a host_label naming h1.
func TestDoctor_HostDispatchRungsShareOneProbe(t *testing.T) {
	_, srv := newDoctorFakeBackend(t)
	dir := filepath.Join(t.TempDir(), "state")
	hdoWrite(t, dir, hlDispatcherStatus("h0"))
	r := hlDispatcherDoctorResolver(t, srv, dir)
	reads := 0
	r.hostDispatchOwner = func(os.FileInfo) (int, bool) {
		reads++
		st := hlDispatcherStatus(fmt.Sprintf("h%d", reads))
		runID := fmt.Sprintf("run-h%d", reads)
		st.RunRefusals = map[string]hostDispatchRunRefusal{runID: {RunID: runID, StageID: "s-" + runID,
			Code: hdRefuseBudgetBlocked, Detail: hdoBudgetDetail(dispatchBudgetSourceLive), FirstAt: hdoNow.Add(-time.Minute), LastAt: hdoNow}}
		hdoWrite(t, dir, st)
		return os.Getuid(), true
	}

	_, out, err := r.doctor(context.Background(), nil, DoctorInput{Repo: "kuhlman-labs/fishhawk"})
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	if reads != 1 {
		t.Errorf("state-dir reads = %d; want 1 shared read", reads)
	}
	if out.HostLabel == nil || out.HostLabel.DispatcherLabel != "h1" {
		t.Errorf("host_label = %+v; want dispatcher_label h1", out.HostLabel)
	}
	b := out.HostDispatchBudget
	if b == nil || b.Status != hostDispatchBudgetBlocked || len(b.Refusals) != 1 || b.Refusals[0].RunID != "run-h1" {
		t.Fatalf("host_dispatch_budget = %+v; want blocked with refusals[0].run_id run-h1", b)
	}
}

// --- host_capacity governing read (#5615, ADR-094 A5 item 3) ---

// governingBody includes the A6 pair and an explicit implement decision.
func governingBody(group string, limit int, source, extra string) string {
	tok := ""
	if source == "declaration" {
		tok = `,"declaring_token_id":"tok-hd"`
	}
	label := strings.Split(group, ":")[1]
	ceiling := ""
	configured := strings.Contains(extra, `"host_implement_limit":2`)
	if configured {
		ceiling = fmt.Sprintf(`,{"kind":"implement","group":"local-implement:%s","limit":2,"source":"declaration"}`, label)
	}
	return fmt.Sprintf(`{"host_label":%q,"groups":[{"kind":"capacity","group":%q,"limit":%d,"source":%q%s},`+
		`{"kind":"host_group","name":"verify","group":"local-verify:%s","limit":1,"source":"default"},`+
		`{"kind":"host_group","name":"preview-target","group":"host:%s:preview-target","limit":1,"source":"default"}%s],`+
		`"implement_ceiling_configured":%t,"heartbeat":"fresh","last_heartbeat_at":"2026-11-28T12:00:00Z"%s}`,
		label, group, limit, source, tok, label, label, ceiling, configured, extra)
}

// TestDoctor_HostCapacityServerCheck: one arm per governing mode. The server
// value is primary (governing), governing_check compares a SENT capacity
// only, and a failed, refused or shapeless read is unverified with a
// cause-keyed remedy, never a claimed match.
func TestDoctor_HostCapacityServerCheck(t *testing.T) {
	const served = `{"repo": "x/y", "forge": "github",
	  "app": {"installed": true, "installation_id": 4242}, "spec": {"source": "fetched", "valid": true},
	  "reviewers": [], "scopes": {"adequate": true, "required": [], "missing": []}}`
	envRes := func(n int) hostCapacityResolution {
		return hostCapacityResolution{Capacity: n, Source: hostCapacitySourceEnv, Raw: fmt.Sprint(n)}
	}
	defaultRes := hostCapacityResolution{Capacity: 3, Source: hostCapacitySourceDefault}
	invalidRes, invalidErr := resolveHostCapacity(func(string) (string, bool) { return "65", true })
	// A JSON-escaped BEL and an over-bound tail: the dropped arm's warning
	// must carry only the BoundText form (R10).
	longReason := `host_implement_limit\u0007 was out of range ` + strings.Repeat("x", hostdispatcher.MaxTextLen+50)
	decodedReason := "host_implement_limit\a was out of range " + strings.Repeat("x", hostdispatcher.MaxTextLen+50)
	const grp = "host:doc-pin:capacity"
	for _, tc := range []struct {
		name        string
		label       string
		res         hostCapacityResolution
		resErr      error
		status      int
		body        string
		wantCheck   string
		wantGov     int // 0: governing absent
		wantWarn    []string
		noWarn      bool
		wantNoteLed string
		wantHost    string
	}{
		{name: "match", label: "doc-pin", res: envRes(4), status: 200, body: governingBody(grp, 4, "declaration", `,"host_implement_limit":2`),
			wantCheck: governingCheckMatch, wantGov: 4, noWarn: true, wantNoteLed: "The server admits " + grp + " at 4 (source declaration)", wantHost: "doc-pin"},
		{name: "mismatch declaration", label: "doc-pin", res: envRes(4), status: 200, body: governingBody(grp, 6, "declaration", ""),
			wantCheck: governingCheckMismatch, wantGov: 6,
			wantWarn:    []string{hostCapacityEnv + "=4", "governing 6", "source declaration", grp, "capacity_warning", "set it to the dispatcher's declared 6", "runs in another account partition may govern differently"},
			wantNoteLed: "The server admits " + grp + " at 6", wantHost: "doc-pin"},
		{name: "mismatch fishhawkd default", label: "doc-pin", res: envRes(4), status: 200, body: governingBody(grp, 2, "fishhawkd_default", ""),
			wantCheck: governingCheckMismatch, wantGov: 2,
			wantWarn: []string{"governing 2", "source fishhawkd_default", "No fresh declaration governs", "--default-host-capacity", "another account partition"}, wantHost: "doc-pin"},
		{name: "dropped declaration", label: "doc-pin", res: defaultRes, status: 200,
			body:      governingBody(grp, 3, "default", `,"dropped_declaration":"host_implement_limit","dropped_declaration_reason":"`+longReason+`"`),
			wantCheck: governingCheckNotSent, wantGov: 3,
			wantWarn: []string{"dropped its declaration (host_implement_limit)", hostdispatcher.BoundText(decodedReason), "No declared limit governs: host_capacity, host_implement_limit and host_group_limits all fall back. Implement has only the fishhawkd default or no host ceiling", "fix the dispatcher's " + hostImplementLimitEnv + " and restart it"}, wantHost: "doc-pin"},
		{name: "not sent", label: "doc-pin", res: defaultRes, status: 200, body: governingBody(grp, 3, "default", ""),
			wantCheck: governingCheckNotSent, wantGov: 3, noWarn: true, wantNoteLed: "The server admits " + grp + " at 3 (source default)", wantHost: "doc-pin"},
		{name: "invalid env", label: "doc-pin", res: invalidRes, resErr: invalidErr, status: 200, body: governingBody(grp, 5, "fishhawkd_default", ""),
			wantCheck: governingCheckNotSent, wantGov: 5, noWarn: true, wantNoteLed: "invalid host capacity", wantHost: "doc-pin"},
		{name: "refused run_token_forbidden", label: "doc-pin", res: envRes(4), status: 403, body: `{"error":{"code":"run_token_forbidden","message":"a run-bound agent token may not read a host's governing limits"}}`,
			wantCheck: governingCheckUnverified, wantWarn: []string{"does not claim a match", "read:audit", "non-run-bound"}, wantNoteLed: "The governing value could not be read.", wantHost: "doc-pin"},
		{name: "refused insufficient_scope", label: "doc-pin", res: envRes(4), status: 403, body: `{"error":{"code":"insufficient_scope","message":"token is missing required scope: read:audit","details":{"required_scope":"read:audit"}}}`,
			wantCheck: governingCheckUnverified, wantWarn: []string{"does not claim a match", "read:audit"}, wantHost: "doc-pin"},
		{name: "503", label: "doc-pin", res: envRes(4), status: 503, body: `{"error":{"code":"service_unavailable","message":"database unavailable; retry shortly"}}`,
			wantCheck: governingCheckUnverified, wantWarn: []string{"does not claim a match", "FISHHAWK_BACKEND_URL"}, wantHost: "doc-pin"},
		{name: "older server 404", label: "doc-pin", res: envRes(4), status: 0,
			wantCheck: governingCheckUnverified, wantWarn: []string{"does not claim a match", "predates the governing read"}, wantHost: "doc-pin"},
		{name: "unknown kind only", label: "doc-pin", res: envRes(4), status: 200, body: `{"host_label":"doc-pin","groups":[{"kind":"future","group":"future:doc-pin","limit":4,"source":"declaration"}],"heartbeat":"fresh"}`,
			wantCheck: governingCheckUnverified, wantWarn: []string{"does not claim a match", "no kind=capacity group"}, wantHost: "doc-pin"},
		{name: "empty label reads unknown", label: "", res: envRes(4), status: 200, body: governingBody("host:unknown:capacity", 4, "declaration", ""),
			wantCheck: governingCheckMatch, wantGov: 4, noWarn: true, wantHost: "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fb, srv := newDoctorFakeBackend(t)
			fb.rawBody = served
			fb.capStatus, fb.capBody = tc.status, tc.body
			r := newResolver(srv, nil)
			r.api.hostLabel = fixedHostLabel(tc.label)
			r.api.hostCapacity = fixedHostCapacity(tc.res, tc.resErr)
			_, out, err := r.doctor(context.Background(), nil, DoctorInput{Repo: "x/y"})
			if err != nil {
				t.Fatalf("doctor: %v", err)
			}
			hc := out.HostCapacity
			if hc == nil {
				t.Fatal("host_capacity is absent")
			}
			if len(fb.capHosts) != 1 || fb.capHosts[0] != tc.wantHost {
				t.Errorf("governing read hosts = %v, want [%s]", fb.capHosts, tc.wantHost)
			}
			if hc.GoverningCheck != tc.wantCheck {
				t.Errorf("governing_check = %q, want %q (rung %+v)", hc.GoverningCheck, tc.wantCheck, hc)
			}
			switch {
			case tc.wantGov == 0 && hc.Governing != nil:
				t.Errorf("governing = %+v, want absent on %s", hc.Governing, tc.wantCheck)
			case tc.wantGov != 0 && (hc.Governing == nil || hc.Governing.Capacity != tc.wantGov):
				t.Errorf("governing = %+v, want capacity %d", hc.Governing, tc.wantGov)
			}
			if tc.wantCheck == governingCheckUnverified && hc.GoverningError == "" {
				t.Error("governing_error is empty on unverified")
			}
			if tc.noWarn && hc.Warning != "" {
				t.Errorf("warning = %q, want none", hc.Warning)
			}
			for _, want := range tc.wantWarn {
				if !strings.Contains(hc.Warning, want) {
					t.Errorf("warning = %q, want it to contain %q", hc.Warning, want)
				}
			}
			if strings.ContainsRune(hc.Warning, '\a') {
				t.Errorf("warning carries a control rune: %q", hc.Warning)
			}
			if tc.wantNoteLed != "" && !strings.HasPrefix(hc.Note, tc.wantNoteLed) {
				t.Errorf("note = %q, want it to LEAD with %q", hc.Note, tc.wantNoteLed)
			}
			if tc.resErr != nil && (hc.Remediation == "" || !strings.Contains(hc.Note, "The server admits "+grp+" at 5 (source fishhawkd_default)")) {
				t.Errorf("invalid rung = %+v, want the remediation kept and the governing value after the fail-closed note", hc)
			}
			encoded, _ := json.Marshal(hc)
			if tc.wantGov != 0 && !strings.HasPrefix(string(encoded), `{"governing":{`) {
				t.Errorf("rung JSON = %s, want governing to lead", encoded)
			}
		})
	}
}

// TestDoctor_HostCapacityServerCheck_DroppedReasonBounded: the dropped
// declaration's server reason reaches the warning only in its BoundText
// form (R10), with no control rune and within MaxTextLen.
func TestDoctor_HostCapacityServerCheck_DroppedReasonBounded(t *testing.T) {
	reason := `host_implement_limit\u0007 was out of range ` + strings.Repeat("y", hostdispatcher.MaxTextLen+50)
	decoded := "host_implement_limit\a was out of range " + strings.Repeat("y", hostdispatcher.MaxTextLen+50)
	gov := &hostGoverningLimits{}
	if err := json.Unmarshal([]byte(governingBody("host:h:capacity", 3, "default", `,"dropped_declaration":"host_implement_limit","dropped_declaration_reason":"`+reason+`"`)), gov); err != nil {
		t.Fatal(err)
	}
	if gov.DroppedDeclarationReason != decoded {
		t.Fatalf("fixture reason = %q, want the raw control-rune form", gov.DroppedDeclarationReason)
	}
	rung := newHostCapacityRung(hostCapacityResolution{Capacity: 3, Source: hostCapacitySourceDefault}, nil, "h")
	applyGoverningHostCapacity(rung, hostCapacityResolution{Capacity: 3, Source: hostCapacitySourceDefault}, gov, nil, false)
	bounded := hostdispatcher.BoundText(decoded)
	if !strings.Contains(rung.Warning, bounded) {
		t.Errorf("warning = %q, want the BoundText reason %q", rung.Warning, bounded)
	}
	if strings.ContainsRune(rung.Warning, '\a') || strings.Contains(rung.Warning, decoded) {
		t.Errorf("warning = %q, carries the unbounded reason", rung.Warning)
	}
	if len(bounded) > hostdispatcher.MaxTextLen+len("…") {
		t.Errorf("bounded reason is %d bytes, over the bound", len(bounded))
	}
}

// TestDoctor_HostCapacityServerCheck_HungBackend (R6): a backend that
// answers a 200 MATCH only after 3s, unless its request context ends, reads
// unverified within 2s under a 50ms bound; never match.
func TestDoctor_HostCapacityServerCheck_HungBackend(t *testing.T) {
	fb, srv := newDoctorFakeBackend(t)
	fb.capHandler = func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(timescale.D(3 * time.Second)):
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(governingBody("host:doc-pin:capacity", 4, "declaration", "")))
	}
	r := newResolver(srv, nil)
	r.api.hostLabel = fixedHostLabel("doc-pin")
	r.api.hostCapacity = fixedHostCapacity(hostCapacityResolution{Capacity: 4, Source: hostCapacitySourceEnv, Raw: "4"}, nil)
	start := time.Now()
	rung := r.hostCapacityRungWithin(context.Background(), "doc-pin", timescale.D(50*time.Millisecond))
	elapsed := time.Since(start)
	if rung.GoverningCheck != governingCheckUnverified || rung.Governing != nil {
		t.Errorf("rung = %+v, want unverified with no governing block", rung)
	}
	checkDoctorRows(t, rung, "implement//0/unverified", "verify//0/unverified", "preview-target//0/unverified")
	if !strings.Contains(rung.Warning, "did not answer within") {
		t.Errorf("warning = %q, want the slow-or-hung remedy", rung.Warning)
	}
	if elapsed > timescale.D(2*time.Second) {
		t.Errorf("rung took %s, want the 50ms bound to cut the read", elapsed)
	}
}

// TestGoverningReadTimeout pins the doctor's production read bound.
func TestGoverningReadTimeout(t *testing.T) {
	if governingReadTimeout != 10*time.Second {
		t.Errorf("governingReadTimeout = %s, want 10s", governingReadTimeout)
	}
}

// TestHostGoverningLimits_CapacityGroupIgnoresUnknownKinds: future
// kinds are skipped, and the capacity entry is found among them.
func TestHostGoverningLimits_CapacityGroupIgnoresUnknownKinds(t *testing.T) {
	g := &hostGoverningLimits{Groups: []hostGoverningGroup{
		{Kind: "future", Group: "future:h", Limit: 2},
		{Kind: "capacity", Group: "host:h:capacity", Limit: 5, Source: "declaration"},
	}}
	if e, ok := g.capacityGroup(); !ok || e.Limit != 5 {
		t.Errorf("capacityGroup = %+v %v, want the capacity entry at 5", e, ok)
	}
	var nilG *hostGoverningLimits
	if _, ok := nilG.capacityGroup(); ok {
		t.Error("capacityGroup on nil reports an entry")
	}
}

// hostGroupsGoverningBody is a governing body with a capacity entry, then
// verify at verifyLimit from verifySource and preview-target at 1 (default).
func hostGroupsGoverningBody(verifyLimit int, verifySource string) string {
	tok := ""
	if verifySource == "declaration" {
		tok = `,"declaring_token_id":"tok-hd"`
	}
	return fmt.Sprintf(`{"host_label":"doc-pin","groups":[`+
		`{"kind":"capacity","group":"host:doc-pin:capacity","limit":3,"source":"default"},`+
		`{"kind":"host_group","name":"verify","group":"local-verify:doc-pin","limit":%d,"source":%q%s},`+
		`{"kind":"host_group","name":"preview-target","group":"host:doc-pin:preview-target","limit":1,"source":"default"}`+
		`],"implement_ceiling_configured":false,"heartbeat":"fresh","last_heartbeat_at":"2026-11-28T12:00:00Z"}`, verifyLimit, verifySource, tok)
}

// TestDoctor_HostGroupsGoverningAndGateImageWarning (approval condition F5)
// drives the REAL fishhawk_doctor tool path (r.doctor -> hostCapacityRung ->
// the HTTP governing read -> applyGoverningHostCapacity) against an
// httptest backend whose governing read returns verify 2 from a declaration
// and preview-target, with FISHHAWK_GATE_IMAGE unset in the process
// environment (t.Setenv, read through the production os.Getenv seam). The
// serialized rung carries each host group's value and source and the
// gate-image warning naming whose environment was read. The control arms
// (an image set; verify 1) isolate the warning's two conditions.
func TestDoctor_HostGroupsGoverningAndGateImageWarning(t *testing.T) {
	const served = `{"repo": "x/y", "forge": "github",
	  "app": {"installed": true, "installation_id": 4242}, "spec": {"source": "fetched", "valid": true},
	  "reviewers": [], "scopes": {"adequate": true, "required": [], "missing": []}}`
	for _, tc := range []struct {
		name        string
		verifyLimit int
		gateImage   string // "": unset
		wantWarn    bool
	}{
		{"verify 2 without a gate image warns", 2, "", true},
		{"verify 2 with a gate image is quiet", 2, "ghcr.io/example/gate:1", false},
		{"verify 1 without a gate image is quiet", 1, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(gateImageEnv, tc.gateImage)
			if tc.gateImage == "" {
				if err := os.Unsetenv(gateImageEnv); err != nil {
					t.Fatal(err)
				}
			}
			fb, srv := newDoctorFakeBackend(t)
			fb.rawBody = served
			fb.capStatus, fb.capBody = http.StatusOK, hostGroupsGoverningBody(tc.verifyLimit, "declaration")
			r := newResolver(srv, nil)
			r.getenv = os.Getenv
			r.api.hostLabel = fixedHostLabel("doc-pin")
			r.api.hostCapacity = fixedHostCapacity(hostCapacityResolution{Capacity: 3, Source: hostCapacitySourceDefault}, nil)
			_, out, err := r.doctor(context.Background(), nil, DoctorInput{Repo: "x/y"})
			if err != nil {
				t.Fatalf("doctor: %v", err)
			}
			encoded, err := json.Marshal(out)
			if err != nil {
				t.Fatal(err)
			}
			var wire struct {
				HostCapacity struct {
					Governing struct {
						HostGroups []map[string]any `json:"host_groups"`
					} `json:"governing"`
					Warning string `json:"warning"`
					Note    string `json:"note"`
				} `json:"host_capacity"`
			}
			if err := json.Unmarshal(encoded, &wire); err != nil {
				t.Fatal(err)
			}
			want := []map[string]any{
				{"name": "verify", "group": "local-verify:doc-pin", "limit": float64(tc.verifyLimit), "source": "declaration"},
				{"name": "preview-target", "group": "host:doc-pin:preview-target", "limit": float64(1), "source": "default"},
			}
			if !reflect.DeepEqual(wire.HostCapacity.Governing.HostGroups, want) {
				t.Errorf("serialized host_groups = %v, want %v\n%s", wire.HostCapacity.Governing.HostGroups, want, encoded)
			}
			for _, part := range []string{fmt.Sprintf("local-verify:doc-pin at %d (source declaration)", tc.verifyLimit), "host:doc-pin:preview-target at 1 (source default)"} {
				if !strings.Contains(wire.HostCapacity.Note, part) {
					t.Errorf("note = %q, want it to contain %q", wire.HostCapacity.Note, part)
				}
			}
			warned := strings.Contains(wire.HostCapacity.Warning, gateImageEnv)
			if warned != tc.wantWarn {
				t.Fatalf("gate-image warning present = %v, want %v: %q", warned, tc.wantWarn, wire.HostCapacity.Warning)
			}
			if tc.wantWarn {
				for _, part := range []string{"The governing verify limit is 2 (source declaration)", "local-verify:doc-pin", gateImageEnv + " is unset in this MCP process's environment", "Advisory", "gate_container", hostGroupLimitsEnv} {
					if !strings.Contains(wire.HostCapacity.Warning, part) {
						t.Errorf("warning = %q, want it to contain %q", wire.HostCapacity.Warning, part)
					}
				}
			}
		})
	}
}

// TestApplyGoverningHostCapacity_VerifyAboveOneWithoutGateImageWarns pins
// the warning's condition (ADR-094 A6 item 5) on the pure fold: it fires
// only for a verify entry above 1 with no gate image, never without a
// verify entry, and an unverified read claims no host group at all.
func TestApplyGoverningHostCapacity_VerifyAboveOneWithoutGateImageWarns(t *testing.T) {
	res := hostCapacityResolution{Capacity: 3, Source: hostCapacitySourceDefault}
	decode := func(body string) *hostGoverningLimits {
		t.Helper()
		gov := &hostGoverningLimits{}
		if err := json.Unmarshal([]byte(body), gov); err != nil {
			t.Fatal(err)
		}
		return gov
	}
	for _, tc := range []struct {
		name         string
		body         string
		gateImageSet bool
		wantWarn     bool
	}{
		{"verify 2, no image", hostGroupsGoverningBody(2, "fishhawkd_default"), false, true},
		{"verify 64, no image", hostGroupsGoverningBody(64, "declaration"), false, true},
		{"verify 2, image set", hostGroupsGoverningBody(2, "fishhawkd_default"), true, false},
		{"verify 1, no image", hostGroupsGoverningBody(1, "default"), false, false},
		{"no verify entry (older server)", `{"host_label":"doc-pin","groups":[{"kind":"capacity","group":"host:doc-pin:capacity","limit":3,"source":"default"}]}`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rung := newHostCapacityRung(res, nil, "doc-pin")
			applyGoverningHostCapacity(rung, res, decode(tc.body), nil, tc.gateImageSet)
			if got := strings.Contains(rung.Warning, gateImageEnv); got != tc.wantWarn {
				t.Errorf("warning = %q, want gate-image warning %v", rung.Warning, tc.wantWarn)
			}
		})
	}
	rung := newHostCapacityRung(res, nil, "doc-pin")
	applyGoverningHostCapacity(rung, res, decode(hostGroupsGoverningBody(2, "declaration")), errors.New("backend unreachable"), false)
	if rung.GoverningCheck != governingCheckUnverified || rung.Governing != nil || strings.Contains(rung.Warning, gateImageEnv) {
		t.Errorf("unverified rung = %+v, want no governing block, no host groups and no gate-image warning", rung)
	}
}

// TestApplyGoverningHostCapacity_DroppedDeclarationNamesInput (approval
// condition F3): the dropped-declaration warning covers all three parts and
// names the dispatcher input that produced the dropped field.
func TestApplyGoverningHostCapacity_DroppedDeclarationNamesInput(t *testing.T) {
	res := hostCapacityResolution{Capacity: 3, Source: hostCapacitySourceDefault}
	for _, tc := range []struct {
		field   string
		want    string
		notWant []string
	}{
		{"host_group_limits.capacity", hostGroupLimitsEnv, []string{hostCapacityEnv + " and", hostImplementLimitEnv}},
		{"host_group_limits", hostGroupLimitsEnv, []string{hostImplementLimitEnv}},
		{"host_capacity", hostCapacityEnv, []string{hostGroupLimitsEnv, hostImplementLimitEnv}},
		{"host_implement_limit", hostImplementLimitEnv, []string{hostGroupLimitsEnv}},
		{"something_newer", hostCapacityEnv + " / " + hostImplementLimitEnv + " / " + hostGroupLimitsEnv, nil},
	} {
		t.Run(tc.field, func(t *testing.T) {
			gov := &hostGoverningLimits{}
			if err := json.Unmarshal([]byte(governingBody("host:doc-pin:capacity", 3, "default", `,"dropped_declaration":"`+tc.field+`","dropped_declaration_reason":"the reason"`)), gov); err != nil {
				t.Fatal(err)
			}
			rung := newHostCapacityRung(res, nil, "doc-pin")
			applyGoverningHostCapacity(rung, res, gov, nil, true)
			for _, want := range []string{"dropped its declaration (" + tc.field + "): the reason", "host_capacity, host_implement_limit and host_group_limits all fall back. Implement has only the fishhawkd default or no host ceiling", "fix the dispatcher's " + tc.want + " and restart it"} {
				if !strings.Contains(rung.Warning, want) {
					t.Errorf("warning = %q, want it to contain %q", rung.Warning, want)
				}
			}
			for _, bad := range tc.notWant {
				if strings.Contains(rung.Warning, bad) {
					t.Errorf("warning = %q, names %q for a %s drop", rung.Warning, bad, tc.field)
				}
			}
		})
	}
}

// TestGoverningHostGroupViews_Bounded: at most maxGoverningHostGroups
// entries are kept, and every served string is BoundText'd.
func TestGoverningHostGroupViews_Bounded(t *testing.T) {
	var groups []hostGoverningGroup
	for i := 0; i < maxGoverningHostGroups+6; i++ {
		groups = append(groups, hostGoverningGroup{Kind: governingGroupKindHostGroup, Name: fmt.Sprintf("g%02d\a", i), Group: "host:h:g\a", Limit: 1, Source: "default\a"})
	}
	views := governingHostGroupViews(groups)
	if len(views) != maxGoverningHostGroups || maxGoverningHostGroups != 34 {
		t.Fatalf("kept %d views (cap %d), want 34", len(views), maxGoverningHostGroups)
	}
	for _, v := range views {
		if strings.ContainsRune(v.Name+v.Group+v.Source, '\a') {
			t.Errorf("view %+v carries a control rune", v)
		}
	}
}

// TestHostGoverningLimits_HostGroupsIgnoresUnknownKinds: hostGroups returns
// only kind=host_group entries, in order; nil is safe.
func TestHostGoverningLimits_HostGroupsIgnoresUnknownKinds(t *testing.T) {
	g := &hostGoverningLimits{Groups: []hostGoverningGroup{
		{Kind: "capacity", Group: "host:h:capacity", Limit: 5},
		{Kind: "host_group", Name: "verify", Group: "local-verify:h", Limit: 2},
		{Kind: "future", Group: "future:h", Limit: 2},
		{Kind: "host_group", Name: "preview-target", Group: "host:h:preview-target", Limit: 1},
	}}
	got := g.hostGroups()
	if len(got) != 2 || got[0].Name != "verify" || got[1].Name != "preview-target" {
		t.Errorf("hostGroups = %+v, want verify then preview-target", got)
	}
	var nilG *hostGoverningLimits
	if nilG.hostGroups() != nil {
		t.Error("hostGroups on nil returned entries")
	}
}

// TestHostCapacityDoctorE2E_HostGroupLimits (approval condition F3, one
// host_group_limits.<key> case end to end): the REAL dispatcher heartbeat
// publish into the real server and Postgres host_dispatcher_heartbeats,
// then the REAL governing read through the MCP client and the production
// r.hostCapacityRung. (a) a fresh {"verify":2} reads as host group verify 2,
// source declaration; (b) a reserved {"capacity":4} key drops the whole
// declaration: dropped_declaration host_group_limits.capacity with the
// server's reserved-key reason, the warning names FISHHAWK_HOST_GROUP_LIMITS,
// and verify falls back to the built-in 1.
func TestHostCapacityDoctorE2E_HostGroupLimits(t *testing.T) {
	h := newAdE2EHarnessWith(t, adE2EPlanSpecYAML, func(cfg *server.Config, pool *pgxpool.Pool) {
		cfg.HostDispatcherHeartbeatRepo = dispatcherheartbeat.NewPostgresRepository(pool)
	})
	now := time.Now().UTC()
	capacity := 4
	hb := func(groups map[string]int) hostdispatcher.Heartbeat {
		return hostdispatcher.Heartbeat{
			IntervalSeconds: 30, StartedAt: now.Add(-time.Minute), LastTickAt: now,
			HostCapacity: &capacity, HostGroupLimits: groups,
		}
	}
	tok, err := h.tokens.Issue(h.ctx, "github:e2e-doctor", []string{"read:audit"})
	if err != nil {
		t.Fatalf("issue doctor token: %v", err)
	}
	doctor := func() *hostCapacityRung {
		r := &runResolver{api: newAPIClient(config{backendURL: h.ts.URL, apiToken: tok.PlainText}), getenv: func(string) string { return "" }}
		r.api.hostLabel = fixedHostLabel(adE2EHeartbeatHost)
		r.api.hostCapacity = fixedHostCapacity(hostCapacityResolution{Capacity: 3, Source: hostCapacitySourceDefault}, nil)
		return r.hostCapacityRung(h.ctx, adE2EHeartbeatHost)
	}
	verifyOf := func(rung *hostCapacityRung) hostGroupGoverningView {
		t.Helper()
		if rung.Governing == nil {
			t.Fatalf("rung = %+v, want a governing block", rung)
		}
		for _, g := range rung.Governing.HostGroups {
			if g.Name == "verify" {
				return g
			}
		}
		t.Fatalf("host_groups = %+v, want a verify entry", rung.Governing.HostGroups)
		return hostGroupGoverningView{}
	}

	if resp, status, err := h.loop.postHeartbeat(h.ctx, hb(map[string]int{"verify": 2})); err != nil || status != http.StatusOK || resp.DroppedDeclaration != "" {
		t.Fatalf("(a) postHeartbeat: status %d err %v resp %+v; want 200 with nothing dropped", status, err, resp)
	}
	rung := doctor()
	if v := verifyOf(rung); v != (hostGroupGoverningView{Name: "verify", Group: "local-verify:" + adE2EHeartbeatHost, Limit: 2, Source: "declaration"}) {
		t.Fatalf("(a) verify = %+v; want local-verify:%s 2 from the declaration", v, adE2EHeartbeatHost)
	}
	if !strings.Contains(rung.Warning, gateImageEnv) {
		t.Fatalf("(a) warning = %q; want the gate-image advisory at verify 2", rung.Warning)
	}

	if resp, status, err := h.loop.postHeartbeat(h.ctx, hb(map[string]int{"capacity": 4})); err != nil || status != http.StatusOK || resp.DroppedDeclaration != "host_group_limits.capacity" {
		t.Fatalf("(b) postHeartbeat: status %d err %v resp %+v; want 200 dropping host_group_limits.capacity", status, err, resp)
	}
	rung = doctor()
	g := rung.Governing
	if g == nil || g.DroppedDeclaration != "host_group_limits.capacity" || g.Source == "declaration" ||
		!strings.Contains(g.DroppedDeclarationReason, "names a reserved key") {
		t.Fatalf("(b) governing = %+v; want dropped host_group_limits.capacity with the reserved-key reason, capacity source not declaration", g)
	}
	if v := verifyOf(rung); v.Limit != 1 || v.Source != "default" {
		t.Fatalf("(b) verify = %+v; want the built-in 1 after the drop", v)
	}
	for _, want := range []string{"dropped its declaration (host_group_limits.capacity)", "names a reserved key", "fix the dispatcher's " + hostGroupLimitsEnv} {
		if !strings.Contains(rung.Warning, want) {
			t.Errorf("(b) warning = %q; want it to contain %q", rung.Warning, want)
		}
	}
}

// --- deprecated_config (ADR-161 D6 / #5996) ---

// deprecatedConfigTestRegistry registers two runner variables and one
// fishhawkd variable.
func deprecatedConfigTestRegistry(t *testing.T) *configsource.Registry {
	t.Helper()
	reg, err := configsource.NewRegistry(
		configsource.Entry{Variable: "FISHHAWK_Z_RUNNER", Field: "stages[].z", Process: configsource.ProcessRunner, StageKinds: []run.StageType{run.StageTypeImplement}},
		configsource.Entry{Variable: "FISHHAWKD_DAEMON", Field: "review.model", Process: configsource.ProcessFishhawkd},
		configsource.Entry{Variable: "FISHHAWK_A_RUNNER", Field: "stages[].a", Process: configsource.ProcessRunner, StageKinds: []run.StageType{run.StageTypeImplement}},
	)
	if err != nil {
		t.Fatal(err)
	}
	return reg
}

// TestDeprecatedConfigRung_NoneWhenNothingSet: registered variables that are
// unset, empty or whitespace-only read as unset (the TrimSpace rule), so the
// rung is none with no variables; a nil getenv reads everything as unset.
func TestDeprecatedConfigRung_NoneWhenNothingSet(t *testing.T) {
	reg := deprecatedConfigTestRegistry(t)
	getenv := envFuncFromMap(map[string]string{"FISHHAWK_A_RUNNER": "", "FISHHAWKD_DAEMON": "   ", "UNREGISTERED": "x"})
	for name, rung := range map[string]*deprecatedConfigRung{
		"empty and whitespace": newDeprecatedConfigRung(reg, getenv, nil),
		"nil getenv":           newDeprecatedConfigRung(reg, nil, nil),
	} {
		if rung.Status != deprecatedConfigNone || len(rung.Variables) != 0 {
			t.Errorf("%s: rung = %+v, want none with no variables", name, rung)
		}
		if !strings.Contains(rung.Note, "only this MCP process's own environment") {
			t.Errorf("%s: note = %q, want it to state the rung covers only this process's environment", name, rung.Note)
		}
	}
}

// TestDeprecatedConfigRung_ReportsSetVariablesWithoutValues: two set
// registered variables are listed, sorted, with replacement_field and
// read_by; the unset one is not; neither sentinel value reaches the JSON.
func TestDeprecatedConfigRung_ReportsSetVariablesWithoutValues(t *testing.T) {
	const sentinelA, sentinelD = "SENTINEL-VALUE-A-5996", "SENTINEL-VALUE-D-5996"
	reg := deprecatedConfigTestRegistry(t)
	rung := newDeprecatedConfigRung(reg, envFuncFromMap(map[string]string{"FISHHAWK_A_RUNNER": sentinelA, "FISHHAWKD_DAEMON": sentinelD}), nil)
	want := []deprecatedConfigVariable{
		{Variable: "FISHHAWKD_DAEMON", ReplacementField: "review.model", ReadBy: "fishhawkd"},
		{Variable: "FISHHAWK_A_RUNNER", ReplacementField: "stages[].a", ReadBy: "runner"},
	}
	if rung.Status != deprecatedConfigSet || !reflect.DeepEqual(rung.Variables, want) {
		t.Fatalf("rung = %+v, want set with %+v", rung, want)
	}
	raw, err := json.Marshal(rung)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{sentinelA, sentinelD} {
		if strings.Contains(string(raw), s) {
			t.Errorf("rung JSON carries a variable's value %q:\n%s", s, raw)
		}
	}
	for _, key := range []string{`"variable":"FISHHAWKD_DAEMON"`, `"replacement_field":"stages[].a"`, `"read_by":"runner"`, `"status":"set"`} {
		if !strings.Contains(string(raw), key) {
			t.Errorf("rung JSON lacks %s:\n%s", key, raw)
		}
	}
	if !strings.Contains(rung.Note, "FISHHAWKD_DAEMON, FISHHAWK_A_RUNNER") || !strings.Contains(rung.Note, "only this MCP process's own environment") {
		t.Errorf("note = %q, want both names and the environment scope", rung.Note)
	}
}

// TestDeprecatedConfigRung_ExcludesAdvisedVariable: a registered, set
// variable that another rung advises setting is not listed, so the rung
// reads none rather than calling the advised variable deprecated.
func TestDeprecatedConfigRung_ExcludesAdvisedVariable(t *testing.T) {
	reg, err := configsource.NewRegistry(configsource.Entry{Variable: gateImageEnv, Field: "stages[].verify.gate_image", Process: configsource.ProcessRunner, StageKinds: []run.StageType{run.StageTypeImplement}})
	if err != nil {
		t.Fatal(err)
	}
	getenv := envFuncFromMap(map[string]string{gateImageEnv: "ghcr.io/example/gate:1"})
	if rung := newDeprecatedConfigRung(reg, getenv, []string{gateImageEnv}); rung.Status != deprecatedConfigNone || len(rung.Variables) != 0 {
		t.Errorf("advised rung = %+v, want none with the advised variable omitted", rung)
	}
	if rung := newDeprecatedConfigRung(reg, getenv, nil); rung.Status != deprecatedConfigSet || len(rung.Variables) != 1 {
		t.Errorf("unadvised rung = %+v, want set listing %s", rung, gateImageEnv)
	}
}

// TestApplyGoverningHostCapacity_RecordsGateImageAdvice: advises holds
// FISHHAWK_GATE_IMAGE exactly when the ADR-094 A6 item 5 warning fires
// (governing verify limit above 1, no gate image here), and the field is
// never serialized.
func TestApplyGoverningHostCapacity_RecordsGateImageAdvice(t *testing.T) {
	res := hostCapacityResolution{Capacity: 3, Source: hostCapacitySourceDefault}
	for _, tc := range []struct {
		name         string
		verifyLimit  int
		gateImageSet bool
		want         []string
	}{
		{"verify 2, no image", 2, false, []string{gateImageEnv}},
		{"verify 1, no image", 1, false, nil},
		{"verify 2, image set", 2, true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gov := &hostGoverningLimits{}
			if err := json.Unmarshal([]byte(hostGroupsGoverningBody(tc.verifyLimit, "declaration")), gov); err != nil {
				t.Fatal(err)
			}
			rung := newHostCapacityRung(res, nil, "doc-pin")
			applyGoverningHostCapacity(rung, res, gov, nil, tc.gateImageSet)
			if !reflect.DeepEqual(rung.advises, tc.want) {
				t.Errorf("advises = %v, want %v (warning %q)", rung.advises, tc.want, rung.Warning)
			}
			raw, err := json.Marshal(rung)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), "advises") {
				t.Errorf("advises serialized:\n%s", raw)
			}
		})
	}
}

// TestDoctor_AdvisedVariablesFollowHostCapacity: through the handler, the
// advised list the deprecated_config rung is built with is host_capacity's
// gate-image advice in the same result.
func TestDoctor_AdvisedVariablesFollowHostCapacity(t *testing.T) {
	const served = `{"repo": "x/y", "forge": "github",
	  "app": {"installed": true, "installation_id": 4242}, "spec": {"source": "fetched", "valid": true},
	  "reviewers": [], "scopes": {"adequate": true, "required": [], "missing": []}}`
	for _, tc := range []struct {
		verifyLimit int
		want        []string
	}{{2, []string{gateImageEnv}}, {1, nil}} {
		fb, srv := newDoctorFakeBackend(t)
		fb.rawBody = served
		fb.capStatus, fb.capBody = http.StatusOK, hostGroupsGoverningBody(tc.verifyLimit, "declaration")
		r := newResolver(srv, nil)
		r.api.hostLabel = fixedHostLabel("doc-pin")
		r.api.hostCapacity = fixedHostCapacity(hostCapacityResolution{Capacity: 3, Source: hostCapacitySourceDefault}, nil)
		_, out, err := r.doctor(context.Background(), nil, DoctorInput{Repo: "x/y"})
		if err != nil {
			t.Fatalf("doctor: %v", err)
		}
		if got := doctorAdvisedVariables(&out); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("verify %d: advised = %v, want %v", tc.verifyLimit, got, tc.want)
		}
	}
	if got := doctorAdvisedVariables(&DoctorOutput{}); got != nil {
		t.Errorf("no host_capacity rung: advised = %v, want none", got)
	}
}

// TestDeprecatedConfigRungFrom_PostureAndEnvSeam: the rung reads the
// resolver's injected getenv seam (hostDispatchEnv, host_capacity's seam) in
// the operator's stdio posture, and in the run-bound and non-local postures
// reports not_applicable without reading a single variable.
func TestDeprecatedConfigRungFrom_PostureAndEnvSeam(t *testing.T) {
	reg := deprecatedConfigTestRegistry(t)
	for _, tc := range []struct {
		name       string
		local      bool
		runBound   bool
		wantStatus string
		wantReason string
	}{
		{"stdio operator", true, false, deprecatedConfigSet, ""},
		{"run-bound token", true, true, deprecatedConfigNotApplicable, hostRungRunBoundToken},
		{"not local stdio", false, false, deprecatedConfigNotApplicable, hostRungNotLocalStdio},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := 0
			r := &runResolver{localHostRungs: tc.local, runBoundToken: tc.runBound, getenv: func(k string) string {
				reads++
				if k == "FISHHAWK_Z_RUNNER" {
					return "set-5996"
				}
				return ""
			}}
			rung := r.deprecatedConfigRungFrom(reg, nil)
			if rung.Status != tc.wantStatus || rung.Reason != tc.wantReason {
				t.Fatalf("rung = %+v, want status %s reason %q", rung, tc.wantStatus, tc.wantReason)
			}
			if tc.wantStatus == deprecatedConfigSet {
				if len(rung.Variables) != 1 || rung.Variables[0].Variable != "FISHHAWK_Z_RUNNER" || reads == 0 {
					t.Errorf("rung = %+v after %d reads, want FISHHAWK_Z_RUNNER read through the injected seam", rung, reads)
				}
				return
			}
			if reads != 0 || len(rung.Variables) != 0 || rung.Note == "" {
				t.Errorf("not_applicable rung = %+v after %d reads, want a note and zero reads", rung, reads)
			}
		})
	}
}

func clearDoctorDeprecatedEnv(t *testing.T) {
	t.Helper()
	t.Setenv("FISHHAWK_ACCEPTANCE_REPLAY_MAX_SCENARIOS", "")
	t.Setenv("FISHHAWK_ACCEPTANCE_REPLAY_TIME_CAP_SECS", "")
	t.Setenv("FISHHAWK_GATE_SCOPED_PREPASS", "")
}

// TestDoctor_DeprecatedConfigRungThroughHandler drives the real handler
// through NewServer: in the operator's stdio posture the output carries a
// deprecated_config key with status none when no shipped registry variable is
// set, beside report and not inside it;
// for a run-bound bearer and off the stdio posture it reports not_applicable.
func TestDoctor_DeprecatedConfigRungThroughHandler(t *testing.T) {
	clearDoctorDeprecatedEnv(t)
	for _, tc := range []struct {
		name       string
		cfg        func(url string) Config
		wantStatus string
		wantReason string
	}{
		{"stdio operator", func(url string) Config {
			return Config{BackendURL: url, APIToken: "fhk_x", CredentialSource: credentialSourceEnv, LocalHostRungs: true}
		}, deprecatedConfigNone, ""},
		{"run-bound token", func(url string) Config {
			return Config{BackendURL: url, APIToken: "fhm_RUN_BOUND_5996", CredentialSource: credentialSourceEnv, LocalHostRungs: true}
		}, deprecatedConfigNotApplicable, hostRungRunBoundToken},
		{"LocalHostRungs off", func(url string) Config {
			return Config{BackendURL: url, APIToken: "fhk_x", HTTPTransport: true, CredentialSource: credentialSourceRouteBearer}
		}, deprecatedConfigNotApplicable, hostRungNotLocalStdio},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, srv := newDoctorFakeBackend(t)
			withFakeClaude(t, nil, `{"loggedIn":true}`, nil)
			_, raw := doctorViaNewServer(t, tc.cfg(srv.URL), "kuhlman-labs/fishhawk")
			var top map[string]json.RawMessage
			if err := json.Unmarshal([]byte(raw), &top); err != nil {
				t.Fatal(err)
			}
			rawRung, ok := top["deprecated_config"]
			if !ok {
				t.Fatalf("output has no top-level deprecated_config key:\n%s", raw)
			}
			if strings.Contains(string(top["report"]), "deprecated_config") {
				t.Errorf("deprecated_config rendered inside report:\n%s", top["report"])
			}
			var rung deprecatedConfigRung
			if err := json.Unmarshal(rawRung, &rung); err != nil {
				t.Fatal(err)
			}
			if rung.Status != tc.wantStatus || rung.Reason != tc.wantReason || rung.Note == "" || len(rung.Variables) != 0 {
				t.Errorf("deprecated_config = %+v, want status %s reason %q with a note and no variables", rung, tc.wantStatus, tc.wantReason)
			}
		})
	}
}

// TestDoctor_DeprecatedConfigRung_ShippedScopedPrepass drives the real
// handler through NewServer over the SHIPPED registry: with
// FISHHAWK_GATE_SCOPED_PREPASS (E118.30 / #6000) set to always in this
// process's environment, the rung reads set with exactly that one variable,
// its replacement_field and read_by runner, and the value appears nowhere in
// the marshalled rung.
func TestDoctor_DeprecatedConfigRung_ShippedScopedPrepass(t *testing.T) {
	clearDoctorDeprecatedEnv(t)
	t.Setenv("FISHHAWK_GATE_SCOPED_PREPASS", "always")
	_, srv := newDoctorFakeBackend(t)
	withFakeClaude(t, nil, `{"loggedIn":true}`, nil)
	_, raw := doctorViaNewServer(t, Config{BackendURL: srv.URL, APIToken: "fhk_x", CredentialSource: credentialSourceEnv, LocalHostRungs: true}, "kuhlman-labs/fishhawk")
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &top); err != nil {
		t.Fatal(err)
	}
	rawRung, ok := top["deprecated_config"]
	if !ok {
		t.Fatalf("output has no top-level deprecated_config key:\n%s", raw)
	}
	var rung deprecatedConfigRung
	if err := json.Unmarshal(rawRung, &rung); err != nil {
		t.Fatal(err)
	}
	want := []deprecatedConfigVariable{{
		Variable:         "FISHHAWK_GATE_SCOPED_PREPASS",
		ReplacementField: "stages[].executor.verify.scoped_prepass",
		ReadBy:           "runner",
	}}
	if rung.Status != deprecatedConfigSet || !reflect.DeepEqual(rung.Variables, want) {
		t.Errorf("deprecated_config = %+v, want status set with exactly %+v", rung, want)
	}
	if strings.Contains(string(rawRung), "always") {
		t.Errorf("deprecated_config carries the variable's value:\n%s", rawRung)
	}
}

func TestDoctor_DeprecatedConfigRung_AcceptanceReplay(t *testing.T) {
	count := deprecatedConfigVariable{"FISHHAWK_ACCEPTANCE_REPLAY_MAX_SCENARIOS", "stages[].replay.max_scenarios", "runner"}
	limit := deprecatedConfigVariable{"FISHHAWK_ACCEPTANCE_REPLAY_TIME_CAP_SECS", "stages[].replay.time_cap", "runner"}
	prepass := deprecatedConfigVariable{"FISHHAWK_GATE_SCOPED_PREPASS", "stages[].executor.verify.scoped_prepass", "runner"}
	both := []deprecatedConfigVariable{count, limit}
	all := []deprecatedConfigVariable{count, limit, prepass}
	for _, tc := range []struct {
		name           string
		set            []deprecatedConfigVariable
		status, reason string
	}{
		{"neither", nil, deprecatedConfigNone, ""},
		{"count", []deprecatedConfigVariable{count}, deprecatedConfigSet, ""},
		{"time", []deprecatedConfigVariable{limit}, deprecatedConfigSet, ""},
		{"both", both, deprecatedConfigSet, ""},
		{"with_prepass", all, deprecatedConfigSet, ""},
		{"run_bound", both, deprecatedConfigNotApplicable, hostRungRunBoundToken},
		{"http", both, deprecatedConfigNotApplicable, hostRungNotLocalStdio},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearDoctorDeprecatedEnv(t)
			clearDoctorProvisionEnv(t)
			t.Setenv(hostDispatchStateDirEnv, t.TempDir())
			for _, entry := range tc.set {
				t.Setenv(entry.Variable, "canary-"+entry.Variable)
			}
			_, srv := newDoctorFakeBackend(t)
			withFakeClaude(t, nil, `{"loggedIn":true}`, nil)
			cfg := Config{BackendURL: srv.URL, APIToken: "fhk_x", CredentialSource: credentialSourceEnv, LocalHostRungs: true}
			want := tc.set
			switch tc.reason {
			case hostRungRunBoundToken:
				cfg.APIToken = "fhm_RUN_BOUND_6001"
				want = nil
			case hostRungNotLocalStdio:
				cfg.LocalHostRungs, cfg.HTTPTransport, cfg.CredentialSource = false, true, credentialSourceRouteBearer
				want = nil
			}
			out, raw := doctorViaNewServer(t, cfg, "Acme/Widgets")
			if strings.Contains(raw, "canary-FISHHAWK_") {
				t.Fatal("doctor exposed a deprecated variable's value")
			}
			d := out.DeprecatedConfig
			if d == nil || d.Status != tc.status || d.Reason != tc.reason || !reflect.DeepEqual(d.Variables, want) {
				t.Fatalf("deprecated_config = %+v, want %s %q with %+v", d, tc.status, tc.reason, want)
			}
			t.Logf("deprecated_config %s %q entries %+v", d.Status, d.Reason, d.Variables)
			if a := out.AcceptanceProvisioning; tc.reason == "" && (a == nil || a.Interactive == nil || len(a.Interactive.Warnings) != 0) {
				t.Error("replay variables should leave the interactive provisioner warning list empty")
			}
		})
	}
}

// TestDoctorToolDescription_DescribesDeprecatedConfig: the wire-visible
// description documents the seventh rung, its statuses and its scope.
func TestDoctorToolDescription_DescribesDeprecatedConfig(t *testing.T) {
	desc := strings.Join(strings.Fields(registeredToolDescription(t, "fishhawk_doctor")), " ")
	for _, want := range []string{"eight rungs", "deprecated_config —", "ONLY this MCP process's own environment", "replacement_field", "read_by", "none |", "set (", "not_applicable (", "never a value", "FISHHAWK_GATE_IMAGE advice"} {
		if !strings.Contains(desc, want) {
			t.Errorf("fishhawk_doctor description lacks %q", want)
		}
	}
}

// TestDoctorOutput_DeprecatedConfigSchemaStatesScope: the output schema's
// description says the rung covers only this MCP process's environment.
func TestDoctorOutput_DeprecatedConfigSchemaStatesScope(t *testing.T) {
	f, ok := reflect.TypeOf(DoctorOutput{}).FieldByName("DeprecatedConfig")
	if !ok {
		t.Fatal("DoctorOutput has no DeprecatedConfig field")
	}
	if tag := f.Tag.Get("jsonschema"); !strings.Contains(tag, "ONLY this MCP process's own environment") || !strings.Contains(tag, "never a value") {
		t.Errorf("DeprecatedConfig jsonschema = %q, want it to state the environment scope and that no value is reported", tag)
	}
}

const (
	doctorPreviewWarning  = "FISHHAWK_ACCEPTANCE_PREVIEW_* is deprecated. Use target.provision."
	doctorRegistryWarning = "FISHHAWK_ACCEPTANCE_PROVISIONER_<NAME>_* is deprecated. Use target.provision."
)

func checkDoctorProvisionJSON(t *testing.T, raw json.RawMessage, want any) {
	t.Helper()
	var got, expected any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("invalid doctor/status member %q: %v", raw, err)
	}
	if err := json.Unmarshal([]byte(mustMarshalJSON(t, want)), &expected); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, expected) {
		t.Fatalf("got %s, want %s (check both MCP and shim README migration guidance)", raw, mustMarshalJSON(t, want))
	}
}

func clearDoctorProvisionEnv(t *testing.T) {
	t.Helper()
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		if key == "FISHHAWK_RUNNER_SPEC_PROVISIONERS" || strings.HasPrefix(key, "FISHHAWK_ACCEPTANCE_PREVIEW_") || strings.HasPrefix(key, "FISHHAWK_ACCEPTANCE_PROVISIONER_") {
			t.Setenv(key, "")
			if err := os.Unsetenv(key); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestDoctor_SpecProvisionEnvironment(t *testing.T) {
	clearDoctorDeprecatedEnv(t)
	clearDoctorProvisionEnv(t)
	const (
		p      = "FISHHAWK_ACCEPTANCE_PREVIEW_"
		n      = "FISHHAWK_ACCEPTANCE_PROVISIONER_"
		supply = "FISHHAWK_RUNNER_SPEC_PROVISIONERS"
	)
	r := &runResolver{localHostRungs: true}
	hd := doctorHostDispatch{}
	for _, tc := range []struct{ value, want string }{
		{"absent", "off"}, {"", "off"}, {"0", "off"}, {"true", "off"}, {" 1", "off"}, {"1 ", "off"}, {"1", "on"},
	} {
		t.Run("switch_"+tc.value, func(t *testing.T) {
			if tc.value != "absent" {
				t.Setenv(supply, tc.value)
			}
			got := r.acceptanceProvisioningRung("Acme/Widgets", hd)
			if got.Interactive.Supply != tc.want || got.EntitlementEntry != "Acme/Widgets" || got.EntitlementEntryReason != "" {
				t.Fatalf("switch %q: %s", tc.value, mustMarshalJSON(t, got))
			}
		})
	}
	key128 := p + strings.Repeat("K", 128-len(p))
	var ordered []string
	for i := range 17 {
		ordered = append(ordered, fmt.Sprintf("%sDEV_%02d", n, i))
	}
	for _, tc := range []struct {
		name                    string
		keys, preview, registry []string
		omitP, omitN            int
		warnings                []string
	}{
		{"near_matches", []string{p, n, "X" + p + "CMD", "FISHHAWK_ACCEPTANCE_PROVISIONERX_CMD", "FISHHAWK_GATE_SCOPED_PREPASS"}, []string{}, []string{}, 0, 0, []string{}},
		{"preview_empty", []string{p + "CMD"}, []string{p + "CMD"}, []string{}, 0, 0, []string{doctorPreviewWarning}},
		{"registry_only", []string{n + "dev_CMD"}, []string{}, []string{n + "dev_CMD"}, 0, 0, []string{doctorRegistryWarning}},
		{"teardown_only", []string{n + "DEV_TEARDOWN_CMD"}, []string{}, []string{n + "DEV_TEARDOWN_CMD"}, 0, 0, []string{doctorRegistryWarning}},
		{"timeout_only", []string{p + "TIMEOUT_SECS"}, []string{p + "TIMEOUT_SECS"}, []string{}, 0, 0, []string{doctorPreviewWarning}},
		{"both_sorted", []string{n + "Z_READY_TIMEOUT_SECS", p + "TIMEOUT_SECS", p + "TEARDOWN_CMD", p + "CMD", n + "A_CMD", p + "READY_TIMEOUT_SECS"},
			[]string{p + "CMD", p + "READY_TIMEOUT_SECS", p + "TEARDOWN_CMD", p + "TIMEOUT_SECS"}, []string{n + "A_CMD", n + "Z_READY_TIMEOUT_SECS"}, 0, 0, []string{doctorPreviewWarning, doctorRegistryWarning}},
		{"only_omissions", []string{p + "x-y", n + "µ_CMD", n + "A\nCMD"}, []string{}, []string{}, 1, 2, []string{doctorPreviewWarning, doctorRegistryWarning}},
		{"byte_limits", []string{key128 + "B", key128}, []string{key128}, []string{}, 1, 0, []string{doctorPreviewWarning}},
		{"sixteen", ordered[:16], []string{}, ordered[:16], 0, 0, []string{doctorRegistryWarning}},
		{"seventeen", append([]string{ordered[16]}, ordered[:16]...), []string{}, ordered[:16], 0, 1, []string{doctorRegistryWarning}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, key := range tc.keys {
				value := "do-not-echo-this-hook"
				if tc.name == "preview_empty" {
					value = ""
				}
				t.Setenv(key, value)
			}
			out := r.acceptanceProvisioningRung("Group/Sub/Widgets", hd)
			if out.EntitlementEntryReason != "owner_name_required" || strings.Contains(mustMarshalJSON(t, out), `"entitlement_entry":`) {
				t.Fatalf("nested entitlement guidance = %+v", out)
			}
			checkDoctorProvisionJSON(t, []byte(mustMarshalJSON(t, out.Interactive)), map[string]any{
				"supply": "off", "warnings": tc.warnings, "deprecated_variables": map[string]any{
					"preview":     map[string]any{"names": tc.preview, "omitted": tc.omitP},
					"provisioner": map[string]any{"names": tc.registry, "omitted": tc.omitN},
				},
			})
		})
	}
	// A process cannot retain duplicate assignments. A runner env slice can.
	obs := scanAcceptanceProvisioning([]string{p + "CMD=first", p + "CMD=second", n + "bad-key=x", n + "bad-key=y", p + "NO_ASSIGNMENT"})
	if !reflect.DeepEqual(obs.DeprecatedVariables.Preview.Names, []string{p + "CMD"}) || obs.DeprecatedVariables.Provisioner.Omitted != 1 {
		t.Fatalf("duplicate keys: %+v", obs)
	}
	t.Setenv(hostDispatchStateDirEnv, t.TempDir())
	t.Setenv("FISHHAWK_GATE_SCOPED_PREPASS", "always")
	t.Setenv(n+"DEV_CMD", "canary-registered")
	t.Setenv("FISHHAWKD_ACCEPTANCE_SPEC_PROVISIONER_REPOS", "Acme/Widgets")
	_, srv := newDoctorFakeBackend(t)
	withFakeClaude(t, nil, `{"loggedIn":true}`, nil)
	out, raw := doctorViaNewServer(t, Config{BackendURL: srv.URL, APIToken: "fhk_x", LocalHostRungs: true}, "Acme/Widgets")
	if out.DeprecatedConfig.Status != "set" || len(out.DeprecatedConfig.Variables) != 1 || out.DeprecatedConfig.Variables[0].Variable != "FISHHAWK_GATE_SCOPED_PREPASS" ||
		strings.Contains(raw, "canary-registered") || strings.Contains(raw, "acceptance_provision_entitlement") || strings.Count(raw, n+"DEV_CMD") != 1 ||
		!reflect.DeepEqual(out.AcceptanceProvisioning.Interactive.Warnings, []string{doctorRegistryWarning}) {
		t.Fatalf("dynamic and registered deprecations must stay separate: %s", raw)
	}
}

func TestDoctor_SpecProvisionPosture(t *testing.T) {
	clearDoctorProvisionEnv(t)
	t.Setenv("FISHHAWK_RUNNER_SPEC_PROVISIONERS", "1")
	t.Setenv("FISHHAWK_ACCEPTANCE_PREVIEW_PRIVATE", "interactive-canary")
	_, srv := newDoctorFakeBackend(t)
	const (
		empty       = `{"names":[],"omitted":0}`
		good        = `{"runner_switch_on":true,"deprecated_variables":{"preview":` + empty + `,"provisioner":` + empty + `}}`
		absent      = "no_trusted_status"
		unreadable  = "unreadable_status"
		unavailable = "observation_unavailable"
	)
	write := func(t *testing.T, dir, host, observation string, tick, completed time.Time) {
		t.Helper()
		file := map[string]any{"last_tick_at": tick, "last_complete_tick_at": completed,
			"run_refusals": map[string]any{"r": map[string]any{"run_id": "r", "code": "budget_blocked"}}}
		if host != "" {
			file["host"] = host
		}
		if observation != "" {
			file["acceptance_provisioning"] = json.RawMessage(observation)
		}
		hdoWrite(t, dir, file)
	}
	for _, tc := range []struct{ name, reason string }{
		{"http", "not_local_stdio_process"}, {"run_bound", "run_bound_token"},
		{"missing", absent}, {"wrong_owner", absent}, {"symlink_dir", absent},
		{"symlink_file", unreadable}, {"unreadable", unreadable}, {"malformed", unreadable},
		{"stale", "stale_status"}, {"stale_pass", "stale_status"}, {"future", "future_status"}, {"future_pass", "future_status"},
		{"missing_host", unavailable}, {"empty_bounded_host", unavailable}, {"pre_change", unavailable},
		{"fresh_false", ""}, {"fresh_true", ""}, {"bounded_host", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "state")
			r := hlDispatcherDoctorResolver(t, srv, dir)
			reads := 0
			r.hostDispatchOwner = func(fi os.FileInfo) (int, bool) {
				reads++
				if tc.name == "wrong_owner" {
					return os.Getuid() + 1, true
				}
				return fileOwnerUID(fi)
			}
			tick, completed := hdoNow, hdoNow
			host, obs := "build\ner", good
			switch tc.name {
			case "http":
				r.localHostRungs = false
			case "run_bound":
				r.runBoundToken = true
			case "stale":
				tick = hdoNow.Add(-time.Hour)
			case "stale_pass":
				completed = hdoNow.Add(-time.Hour)
			case "future":
				tick = hdoNow.Add(time.Hour)
			case "future_pass":
				completed = hdoNow.Add(time.Hour)
			case "missing_host":
				host = ""
			case "empty_bounded_host":
				host = "\n\t"
			case "pre_change":
				obs = ""
			case "bounded_host":
				host = strings.Repeat("x", 301)
			case "fresh_false":
				obs = strings.Replace(good, "true", "false", 1)
			}
			write(t, dir, host, obs, tick, completed)
			path := filepath.Join(dir, hostDispatchStatusFile)
			switch tc.name {
			case "missing":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			case "malformed":
				hdoWriteRaw(t, dir, []byte(`{"acceptance_provisioning":`+good))
			case "symlink_dir", "symlink_file", "unreadable":
				if tc.name == "symlink_dir" {
					path = dir
				}
				if err := os.Rename(path, path+".real"); err != nil {
					t.Fatal(err)
				}
				if tc.name == "unreadable" {
					if err := os.Mkdir(path, 0o700); err != nil {
						t.Fatal(err)
					}
				} else if err := os.Symlink(path+".real", path); err != nil {
					t.Fatal(err)
				}
			}
			_, out, err := r.doctor(t.Context(), nil, DoctorInput{Repo: "Acme/Widgets"})
			if err != nil {
				t.Fatal(err)
			}
			got := out.AcceptanceProvisioning
			if tc.name == "http" || tc.name == "run_bound" {
				if reads != 0 {
					t.Fatalf("ineligible status reads = %d", reads)
				}
				checkDoctorProvisionJSON(t, []byte(mustMarshalJSON(t, got)), map[string]any{
					"status": "not_applicable", "reason": tc.reason, "entitlement_entry": "Acme/Widgets",
					"runner_variable": "FISHHAWK_RUNNER_SPEC_PROVISIONERS", "entitlement_variable": "FISHHAWKD_ACCEPTANCE_SPEC_PROVISIONER_REPOS", "replacement_field": "target.provision",
				})
				return
			}
			if got.Status != "ok" || got.Interactive.Supply != "on" {
				t.Fatalf("local settings: %+v", got)
			}
			if tc.reason != "" {
				checkDoctorProvisionJSON(t, []byte(mustMarshalJSON(t, got.Dispatcher)), map[string]string{"supply": "unknown", "reason": tc.reason})
				return
			}
			want := "on"
			if tc.name == "fresh_false" {
				want = "off"
			}
			wantHost := "builder"
			if tc.name == "bounded_host" {
				wantHost = strings.Repeat("x", 300)
			}
			if d := got.Dispatcher; d.Supply != want || d.Host != wantHost || d.Reason != "" || len(d.Warnings) != 0 || out.HostDispatchBudget.Status != "blocked" {
				t.Fatalf("fresh dispatcher: %+v budget: %+v", d, out.HostDispatchBudget)
			}
		})
	}

	// Build invalid observations independently of the scanner. Each sits
	// next to usable label and budget evidence in a real status file.
	const p = "FISHHAWK_ACCEPTANCE_PREVIEW_"
	var tooMany []string
	for i := range 17 {
		tooMany = append(tooMany, fmt.Sprintf("%s%02d", p, i))
	}
	names := func(keys ...string) string {
		return strings.Replace(good, `"names":[]`, `"names":`+mustMarshalJSON(t, keys), 1)
	}
	for name, obs := range map[string]string{
		"null": "null", "wrong_type": `"bad-type"`, "partial": `{"runner_switch_on":true}`,
		"absent_switch":  strings.Replace(good, `"runner_switch_on":true,`, "", 1),
		"null_switch":    strings.Replace(good, "true", "null", 1),
		"switch_type":    strings.Replace(good, "true", `"true"`, 1),
		"absent_family":  strings.Replace(good, `,"provisioner":`+empty, "", 1),
		"absent_names":   strings.Replace(good, `"names":[],`, "", 1),
		"null_names":     strings.Replace(good, "[]", "null", 1),
		"missing_count":  strings.Replace(good, `,"omitted":0`, "", 1),
		"null_count":     strings.Replace(good, ":0", ":null", 1),
		"negative":       strings.Replace(good, ":0", ":-1", 1),
		"fractional":     strings.Replace(good, ":0", ":0.5", 1),
		"wrong_family":   names("FISHHAWK_ACCEPTANCE_PROVISIONER_DEV_CMD"),
		"wrong_registry": strings.Replace(good, `"provisioner":`+empty, `"provisioner":{"names":["FISHHAWK_ACCEPTANCE_PREVIEW_CMD"],"omitted":0}`, 1),
		"bare_prefix":    names(p), "unsafe": names(p + "BAD-KEY"), "duplicate": names(p+"A", p+"A"),
		"unsorted": names(p+"B", p+"A"), "excess": names(tooMany...), "oversized": names(p + strings.Repeat("X", 129-len(p))),
	} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "state")
			write(t, dir, "builder", obs, hdoNow, hdoNow)
			st, err := ReadHostDispatcherStatus(dir)
			if err != nil || st.AcceptanceProvisioning != nil || strings.Contains(mustMarshalJSON(t, st), "acceptance_provisioning") {
				t.Fatalf("invalid observation survived read or poisoned status: %+v, %v", st, err)
			}
			r := hlDispatcherDoctorResolver(t, srv, dir)
			_, out, err := r.doctor(t.Context(), nil, DoctorInput{Repo: "Acme/Widgets"})
			if err != nil {
				t.Fatal(err)
			}
			if out.HostLabel.DispatcherLabel != "builder" || out.HostDispatchBudget.Status != "blocked" || out.HostDispatchBudget.Refusals[0].RunID != "r" {
				t.Fatalf("lost unrelated evidence: %+v %+v", out.HostLabel, out.HostDispatchBudget)
			}
			checkDoctorProvisionJSON(t, []byte(mustMarshalJSON(t, out.AcceptanceProvisioning.Dispatcher)), map[string]string{"supply": "unknown", "reason": unavailable})
		})
	}
}

func TestDoctor_SpecProvisionSchema(t *testing.T) {
	for _, tool := range listRegisteredTools(t) {
		if tool.Name != "fishhawk_doctor" {
			continue
		}
		type node struct {
			Properties map[string]node `json:"properties"`
			Items      *node           `json:"items"`
			Type       any             `json:"type"`
		}
		var schema node
		if err := json.Unmarshal([]byte(mustMarshalJSON(t, tool.OutputSchema)), &schema); err != nil {
			t.Fatal(err)
		}
		rung := schema.Properties["acceptance_provisioning"].Properties
		if len(schema.Properties) != 9 || len(rung) != 9 || schema.Properties["report"].Properties["acceptance_provisioning"].Type != nil {
			t.Fatalf("unexpected doctor schema: %+v", rung)
		}
		for _, k := range []string{"status", "reason", "entitlement_variable", "entitlement_entry", "entitlement_entry_reason", "runner_variable", "replacement_field"} {
			if rung[k].Type != "string" {
				t.Errorf("missing string %s", k)
			}
		}
		for _, key := range []string{"interactive", "dispatcher"} {
			launcher := rung[key].Properties
			if launcher["supply"].Type != "string" || launcher["host"].Type != "string" || launcher["reason"].Type != "string" || launcher["warnings"].Items == nil || launcher["warnings"].Items.Type != "string" {
				t.Fatalf("%s schema=%+v", key, launcher)
			}
			for _, family := range []string{"preview", "provisioner"} {
				fields := launcher["deprecated_variables"].Properties[family].Properties
				if fields["omitted"].Type != "integer" || fields["names"].Items == nil || fields["names"].Items.Type != "string" {
					t.Fatalf("%s %s schema=%+v", key, family, fields)
				}
			}
		}
		hdoContainsAll(t, "doctor", tool.Description, "acceptance_provisioning —", "target.provision", "FISHHAWKD_ACCEPTANCE_SPEC_PROVISIONER_REPOS", "FISHHAWK_RUNNER_SPEC_PROVISIONERS=1", "owner_name_required")
		return
	}
	t.Fatal("fishhawk_doctor missing from tools/list")
}

// Pin the setup names against emitted guidance without freezing the prose.
func TestDoctor_SpecProvisionMigration(t *testing.T) {
	clearDoctorProvisionEnv(t)
	t.Setenv("FISHHAWK_ACCEPTANCE_PREVIEW_CMD", "")
	t.Setenv("FISHHAWK_ACCEPTANCE_PROVISIONER_DEV_CMD", "")
	r := &runResolver{localHostRungs: true}
	rung := r.acceptanceProvisioningRung("Acme/Widgets", doctorHostDispatch{})
	facts := []string{rung.EntitlementVariable, rung.RunnerVariable + "=1", rung.ReplacementField, "acceptance_provisioning"}
	for _, warning := range rung.Interactive.Warnings {
		facts = append(facts, strings.Fields(warning)[0])
	}
	for _, section := range []struct{ path, start, end string }{
		{"README.md", "  - `acceptance_provisioning`", "  **Host-local gating"},
		{"../../cmd/fishhawk-mcp-shim/README.md", "### Acceptance provisioner registrations", "\n#"},
	} {
		path := section.path
		data, err := os.ReadFile(filepath.Join(pkgSrcDir, path))
		if err != nil {
			t.Fatal(err)
		}
		_, body, found := strings.Cut(string(data), section.start)
		if !found {
			t.Fatalf("%s missing section %q", path, section.start)
		}
		body, _, _ = strings.Cut(body, section.end)
		body = section.start + body
		for _, fact := range facts {
			if !strings.Contains(body, fact) {
				t.Errorf("%s missing %q: update backend/internal/mcpserver/README.md and backend/cmd/fishhawk-mcp-shim/README.md alongside docs/acceptance-preview.md, docs/spec/workflow-v2.md and backend/internal/server/docs/acceptance.md", path, fact)
			}
		}
	}
}
