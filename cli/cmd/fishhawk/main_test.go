package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/cli/internal/cmdinfo"
	"github.com/kuhlman-labs/fishhawk/cli/internal/docgen"
	"github.com/kuhlman-labs/fishhawk/cli/internal/httpclient"
	"github.com/kuhlman-labs/fishhawk/cli/internal/version"
	"github.com/kuhlman-labs/fishhawk/credstore"
)

func TestRun_Help(t *testing.T) {
	server := overviewServer(t, nil)
	loads := countOverviewLoads(t)
	var help string
	for _, args := range [][]string{{"help"}, {"-h"}, {"--help"}, {"-help"}, {"--short", "--help"}, {"--repo", app, "-h"}, {"--short", "--json", "-h"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			out := invokeOverview(t, 0, args...)
			requireText(t, out, "Usage: fishhawk [options]", "fishhawk <command> [args]", "Commands:", "run start", "-repo", "-short", "-watch", "-json", "-token", "-timeout", "default 10s")
			if help == "" {
				help = out
			}
			if help != out || strings.Count(out, "Usage:") != 1 || *loads != 0 {
				t.Fatal("root help changed or accessed credentials")
			}
			server.check(t, 0, "")
		})
	}
}

func TestRun_Help_ListsReportIssue(t *testing.T) {
	// #1006: the report-issue verb must be discoverable in the usage
	// listing alongside diagnose.
	var stdout strings.Builder
	if got := run([]string{"help"}, &stdout, io.Discard); got != exitOK {
		t.Fatalf("status = %d, want exitOK", got)
	}
	for _, want := range []string{"diagnose", "report-issue"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("usage missing %q verb:\n%s", want, stdout.String())
		}
	}
}

// TestRun_Help_ListsMigrateSpec pins the E52.8 / #2220 codemod into the
// usage listing and the dispatch table, matching the ListsReportIssue
// (#1006) / ListsExport (#1607) convention. A subcommand registered in
// one but not the other is the silent-omission failure these guard.
func TestRun_Help_ListsMigrateSpec(t *testing.T) {
	var stdout strings.Builder
	if got := run([]string{"help"}, &stdout, io.Discard); got != exitOK {
		t.Fatalf("status = %d, want exitOK", got)
	}
	if !strings.Contains(stdout.String(), "migrate-spec") {
		t.Errorf("usage missing 'migrate-spec' verb:\n%s", stdout.String())
	}
}

func TestRun_Dispatch_MigrateSpec(t *testing.T) {
	// Dispatch reaches the subcommand rather than falling through to the
	// unknown-subcommand path: a missing default spec file is the
	// subcommand's own I/O error (exit 2), not "unknown subcommand".
	var stdout, stderr strings.Builder
	got := run([]string{"migrate-spec", filepath.Join(t.TempDir(), "absent.yaml")}, &stdout, &stderr)
	if got != exitUsage {
		t.Fatalf("status = %d, want exitUsage", got)
	}
	if strings.Contains(stderr.String(), "unknown subcommand") {
		t.Errorf("migrate-spec is not wired into the dispatch table:\n%s", stderr.String())
	}
	if !strings.Contains(stderr.String(), "fishhawk migrate-spec:") {
		t.Errorf("expected the subcommand's own error, got:\n%s", stderr.String())
	}
}

func TestRun_Help_ListsDeployVerbs(t *testing.T) {
	// E23.8 / #1388: the deploy verbs must be discoverable in the
	// printUsage listing.
	var stdout strings.Builder
	if got := run([]string{"help"}, &stdout, io.Discard); got != exitOK {
		t.Fatalf("status = %d, want exitOK", got)
	}
	for _, want := range []string{
		"deploy status", "deploy approve", "deploy reject", "deploy rollback",
	} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("usage missing %q verb:\n%s", want, stdout.String())
		}
	}
}

func TestRun_Help_ListsExport(t *testing.T) {
	// E9.4 / #1607: the export verb must be discoverable in the usage
	// listing, matching the TestRun_Help_ListsReportIssue (#1006) and
	// TestRun_Help_ListsDeployVerbs (#1388) convention. Guards against a
	// silent dispatch omission.
	var stdout strings.Builder
	if got := run([]string{"help"}, &stdout, io.Discard); got != exitOK {
		t.Fatalf("status = %d, want exitOK", got)
	}
	if !strings.Contains(stdout.String(), "export") {
		t.Errorf("usage missing 'export' verb:\n%s", stdout.String())
	}
}

func TestRun_Help_ListsInit(t *testing.T) {
	// E29.3 / #1504: the init verb must be discoverable in the usage
	// listing, matching the TestRun_Help_ListsReportIssue (#1006) and
	// TestRun_Help_ListsDeployVerbs (#1388) convention.
	var stdout strings.Builder
	if got := run([]string{"help"}, &stdout, io.Discard); got != exitOK {
		t.Fatalf("status = %d, want exitOK", got)
	}
	if !strings.Contains(stdout.String(), "init") {
		t.Errorf("usage missing 'init' verb:\n%s", stdout.String())
	}
}

func TestRun_Version(t *testing.T) {
	server := overviewServer(t, nil)
	loads := countOverviewLoads(t)
	if invokeOverview(t, 0, "--version") != version.String()+"\n" {
		t.Error("--version mismatch")
	}
	defer func() {
		server.check(t, 0, "")
		if *loads != 0 {
			t.Error("version loaded credentials")
		}
	}()

	var stdout strings.Builder
	got := run([]string{"version"}, &stdout, io.Discard)
	if got != exitOK {
		t.Errorf("status = %d, want exitOK", got)
	}
	if strings.TrimSpace(stdout.String()) == "" {
		t.Error("version output empty")
	}
	if gotOut := strings.TrimSpace(stdout.String()); gotOut != version.String() {
		t.Errorf("version output = %q, want version.String() = %q", gotOut, version.String())
	}
	// A test binary carries no VCS settings and a "(devel)" main module
	// version, so the build-info fallback leaves it as the bare "dev" with
	// no SHA parenthetical (verified on go1.25.6).
	if strings.Contains(stdout.String(), "(") {
		t.Errorf("unstamped test binary should print bare version, got %q", stdout.String())
	}
}

func TestRun_Version_StampedSHA(t *testing.T) {
	origSHA := version.GitSHA
	version.GitSHA = "abc1234-dirty"
	t.Cleanup(func() { version.GitSHA = origSHA })

	var stdout strings.Builder
	got := run([]string{"version"}, &stdout, io.Discard)
	if got != exitOK {
		t.Errorf("status = %d, want exitOK", got)
	}
	want := version.Version + " (abc1234-dirty)"
	if strings.TrimSpace(stdout.String()) != want {
		t.Errorf("version output = %q, want %q", strings.TrimSpace(stdout.String()), want)
	}
}

func TestRun_NoArgs(t *testing.T) {
	a, _ := emptyOverview(t)
	srv := serveOverview(t, a, wirePage(t, "work_list"))
	out := invokeOverview(t, 0)
	srv.check(t, 1, "Bearer synthetic")
	for _, part := range []string{"NEEDS YOU", "NOT MOVING", "MOVING  3 total", "1 starting", "1 build", "1 deploy", "WAITING  2 waiting", "1 not started", "SHIPPED  2"} {
		_, rest, found := strings.Cut(out, part)
		if !found {
			t.Fatalf("missing or out of order %q in %q", part, out)
		}
		out = rest
	}
}

func TestRun_UnknownCommand(t *testing.T) {
	var stderr strings.Builder
	got := run([]string{"nope"}, io.Discard, &stderr)
	if got != exitUsage {
		t.Errorf("status = %d, want exitUsage", got)
	}
	if !strings.Contains(stderr.String(), "unknown subcommand") {
		t.Errorf("missing 'unknown subcommand': %s", stderr.String())
	}
}

func TestRun_NoSubcommand(t *testing.T) {
	var stderr strings.Builder
	got := run([]string{"run"}, io.Discard, &stderr)
	if got != exitUsage {
		t.Errorf("status = %d, want exitUsage", got)
	}
}

// fakeBackend replicates the bits of the API the CLI calls. Each
// handler stores the last request so tests can assert wiring.
type fakeBackend struct {
	mu sync.Mutex

	startedRun  *httpclient.CreateRunInput
	cancelledID string
	listQuery   string

	// E18.1 / #332 — captures the last plan-approve request.
	stagesForRun map[uuid.UUID][]httpclient.Stage
	approvedID   string
	approvalBody httpclient.SubmitApprovalInput

	// E18.3 / #334 — captures the last retry request.
	retriedID string

	// E18.4 / #335 — captures the last audit-list request.
	auditQuery  string
	auditRunID  string
	auditResp   httpclient.ListRunAuditResult
	auditStatus int

	startResp Run
	getResp   Run
	listResp  ListResp

	// approvalResp returned by POST /v0/stages/{id}/approvals
	approvalResp httpclient.Stage
	// approvalRawResp, when set, is written verbatim on the approvals
	// 200 — serves the #986 duplicate-labeled shape with the literal
	// duplicate_submission/prior_decision/prior_submitted_at keys.
	approvalRawResp string
	// reviseRawResp is written verbatim on the revise 200 (#3442) — serves
	// the real wire shape with the optional revision_base key; empty →
	// a plain pending Stage for the resolved plan stage.
	reviseRawResp string
	// retryResp returned by POST /v0/stages/{id}/retry
	retryResp httpclient.Stage
	// retryErrCode lets a test request a 4xx response with a typed
	// API code; empty + retryStatus<400 → happy path.
	retryErrCode string

	startStatus    int
	getStatus      int
	listStatus     int
	stagesStatus   int
	approvalStatus int
	retryStatus    int
}

// Local copies — main.go doesn't import these from the httpclient
// package because they're test-only response shapes.
type Run = httpclient.Run
type ListResp = httpclient.ListRunsResult

func newFakeBackend(t *testing.T) (*fakeBackend, *httptest.Server) {
	t.Helper()
	fb := &fakeBackend{
		startStatus:    http.StatusCreated,
		getStatus:      http.StatusOK,
		listStatus:     http.StatusOK,
		stagesStatus:   http.StatusOK,
		approvalStatus: http.StatusOK,
		retryStatus:    http.StatusOK,
		auditStatus:    http.StatusOK,
		stagesForRun:   map[uuid.UUID][]httpclient.Stage{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v0/runs", func(w http.ResponseWriter, r *http.Request) {
		var in httpclient.CreateRunInput
		_ = json.NewDecoder(r.Body).Decode(&in)
		fb.mu.Lock()
		fb.startedRun = &in
		fb.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(fb.startStatus)
		_ = json.NewEncoder(w).Encode(fb.startResp)
	})
	mux.HandleFunc("GET /v0/runs/{run_id}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(fb.getStatus)
		_ = json.NewEncoder(w).Encode(fb.getResp)
	})
	mux.HandleFunc("GET /v0/runs", func(w http.ResponseWriter, r *http.Request) {
		fb.mu.Lock()
		fb.listQuery = r.URL.RawQuery
		fb.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(fb.listStatus)
		_ = json.NewEncoder(w).Encode(fb.listResp)
	})
	mux.HandleFunc("POST /v0/runs/{run_id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		fb.mu.Lock()
		fb.cancelledID = r.PathValue("run_id")
		fb.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(httpclient.Run{ID: uuid.MustParse(r.PathValue("run_id")), State: "cancelled"})
	})
	mux.HandleFunc("GET /v0/runs/{run_id}/stages", func(w http.ResponseWriter, r *http.Request) {
		id, err := uuid.Parse(r.PathValue("run_id"))
		w.Header().Set("Content-Type", "application/json")
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "validation_failed"}})
			return
		}
		w.WriteHeader(fb.stagesStatus)
		fb.mu.Lock()
		items := fb.stagesForRun[id]
		fb.mu.Unlock()
		_ = json.NewEncoder(w).Encode(httpclient.ListStagesResult{Items: items})
	})
	mux.HandleFunc("GET /v0/runs/{run_id}/audit", func(w http.ResponseWriter, r *http.Request) {
		fb.mu.Lock()
		fb.auditRunID = r.PathValue("run_id")
		fb.auditQuery = r.URL.RawQuery
		fb.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(fb.auditStatus)
		if fb.auditStatus >= 400 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{
					"code":    "internal_error",
					"message": "boom",
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(fb.auditResp)
	})
	mux.HandleFunc("POST /v0/stages/{stage_id}/retry", func(w http.ResponseWriter, r *http.Request) {
		fb.mu.Lock()
		fb.retriedID = r.PathValue("stage_id")
		fb.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(fb.retryStatus)
		if fb.retryStatus >= 400 {
			code := fb.retryErrCode
			if code == "" {
				code = "internal_error"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{
					"code":    code,
					"message": "retry rejected",
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(fb.retryResp)
	})
	mux.HandleFunc("POST /v0/stages/{stage_id}/revise", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fb.mu.Lock()
		raw := fb.reviseRawResp
		fb.mu.Unlock()
		if raw != "" {
			_, _ = w.Write([]byte(raw))
			return
		}
		_, _ = fmt.Fprintf(w, `{"id":%q,"run_id":%q,"sequence":1,"type":"plan","state":"pending","executor":{"kind":"agent","ref":"claude-code"}}`,
			r.PathValue("stage_id"), uuid.Nil)
	})
	mux.HandleFunc("POST /v0/stages/{stage_id}/approvals", func(w http.ResponseWriter, r *http.Request) {
		var in httpclient.SubmitApprovalInput
		_ = json.NewDecoder(r.Body).Decode(&in)
		fb.mu.Lock()
		fb.approvedID = r.PathValue("stage_id")
		fb.approvalBody = in
		fb.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(fb.approvalStatus)
		if fb.approvalStatus >= 400 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{
					"code":    "invalid_state_transition",
					"message": "stage is not awaiting_approval",
				},
			})
			return
		}
		if fb.approvalRawResp != "" {
			_, _ = w.Write([]byte(fb.approvalRawResp))
			return
		}
		_ = json.NewEncoder(w).Encode(fb.approvalResp)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return fb, srv
}

// withBackend sets FISHHAWK_BACKEND_URL so the subcommands pick up
// the fake server's URL via envOr.
func withBackend(t *testing.T, srv *httptest.Server) {
	t.Setenv("FISHHAWK_BACKEND_URL", srv.URL)
	t.Setenv("FISHHAWK_TOKEN", "")
}

func TestRunStart_HappyPath(t *testing.T) {
	fb, srv := newFakeBackend(t)
	withBackend(t, srv)
	id := uuid.New()
	fb.startResp = httpclient.Run{
		ID: id, Repo: "x/y", WorkflowID: "w", WorkflowSHA: "abc",
		TriggerSource: "cli", State: "pending",
		CreatedAt: time.Now().UTC(),
	}

	var stdout strings.Builder
	got := run([]string{
		"run", "start",
		"--repo", "x/y", "--workflow", "w", "--workflow-sha", "abc",
	}, &stdout, io.Discard)
	if got != exitOK {
		t.Fatalf("status = %d, want exitOK", got)
	}
	if fb.startedRun.Repo != "x/y" {
		t.Errorf("Repo = %q", fb.startedRun.Repo)
	}
	if fb.startedRun.TriggerSource != "cli" {
		t.Errorf("TriggerSource = %q", fb.startedRun.TriggerSource)
	}
	if !strings.Contains(stdout.String(), id.String()) {
		t.Errorf("stdout missing run ID: %s", stdout.String())
	}
}

func TestRunStart_TriggerRefForwarded(t *testing.T) {
	fb, srv := newFakeBackend(t)
	withBackend(t, srv)
	fb.startResp = httpclient.Run{ID: uuid.New(), State: "pending"}

	if rc := run([]string{
		"run", "start",
		"--repo", "x/y", "--workflow", "w", "--workflow-sha", "abc",
		"--trigger-ref", "issue:1247",
	}, io.Discard, io.Discard); rc != exitOK {
		t.Fatalf("status = %d", rc)
	}
	if fb.startedRun.TriggerRef == nil || *fb.startedRun.TriggerRef != "issue:1247" {
		t.Errorf("TriggerRef = %v, want issue:1247", fb.startedRun.TriggerRef)
	}
}

func TestRunStart_RunnerKindForwarded(t *testing.T) {
	// E22.7 / #410: --runner-kind local should land in the wire
	// body. Empty (omitted) leaves the field unset → backend
	// applies its github_actions default.
	fb, srv := newFakeBackend(t)
	withBackend(t, srv)
	fb.startResp = httpclient.Run{ID: uuid.New(), State: "pending", RunnerKind: "local"}

	if rc := run([]string{
		"run", "start",
		"--repo", "x/y", "--workflow", "w", "--workflow-sha", "abc",
		"--runner-kind", "local",
	}, io.Discard, io.Discard); rc != exitOK {
		t.Fatalf("status = %d", rc)
	}
	if fb.startedRun.RunnerKind != "local" {
		t.Errorf("RunnerKind = %q, want local", fb.startedRun.RunnerKind)
	}
}

func TestRunStart_RunnerKindOmitted_DefaultsAtBackend(t *testing.T) {
	// When --runner-kind isn't set the field is empty; the
	// httpclient's `omitempty` tag drops it from the wire JSON
	// entirely so the backend applies its default. This test
	// asserts the CLI layer doesn't fill in a default itself.
	fb, srv := newFakeBackend(t)
	withBackend(t, srv)
	fb.startResp = httpclient.Run{ID: uuid.New(), State: "pending"}

	if rc := run([]string{
		"run", "start",
		"--repo", "x/y", "--workflow", "w", "--workflow-sha", "abc",
	}, io.Discard, io.Discard); rc != exitOK {
		t.Fatalf("status = %d", rc)
	}
	if fb.startedRun.RunnerKind != "" {
		t.Errorf("RunnerKind = %q, want empty (backend defaults)", fb.startedRun.RunnerKind)
	}
}

func TestRunStart_RunnerKindShownInTextOutput(t *testing.T) {
	// printRun surfaces runner_kind so operators see the tag on
	// the response. Empty omits the line (legacy parity).
	fb, srv := newFakeBackend(t)
	withBackend(t, srv)
	fb.startResp = httpclient.Run{ID: uuid.New(), State: "pending", RunnerKind: "local"}

	var stdout strings.Builder
	if rc := run([]string{
		"run", "start",
		"--repo", "x/y", "--workflow", "w", "--workflow-sha", "abc",
		"--runner-kind", "local",
	}, &stdout, io.Discard); rc != exitOK {
		t.Fatalf("status = %d", rc)
	}
	if !strings.Contains(stdout.String(), "runner_kind:    local") {
		t.Errorf("text output missing runner_kind line:\n%s", stdout.String())
	}
}

func TestRunStart_UpstreamRunIDForwarded(t *testing.T) {
	// A valid UUID passed as --upstream-run-id must land in the
	// server-decoded CreateRunInput, crossing the flag ->
	// CreateRunInput -> marshaled wire body -> server decode seam.
	fb, srv := newFakeBackend(t)
	withBackend(t, srv)
	upstreamID := uuid.New().String()
	fb.startResp = httpclient.Run{ID: uuid.New(), State: "pending"}

	if rc := run([]string{
		"run", "start",
		"--repo", "x/y", "--workflow", "w", "--workflow-sha", "abc",
		"--upstream-run-id", upstreamID,
	}, io.Discard, io.Discard); rc != exitOK {
		t.Fatalf("status = %d", rc)
	}
	if fb.startedRun == nil {
		t.Fatal("backend not called")
	}
	if fb.startedRun.UpstreamRunID == nil || *fb.startedRun.UpstreamRunID != upstreamID {
		got := "<nil>"
		if fb.startedRun.UpstreamRunID != nil {
			got = *fb.startedRun.UpstreamRunID
		}
		t.Errorf("UpstreamRunID = %q, want %q", got, upstreamID)
	}
}

func TestRunStart_UpstreamRunIDInvalid_Usage(t *testing.T) {
	// A malformed --upstream-run-id must return exitUsage and never
	// call the backend.
	fb, srv := newFakeBackend(t)
	withBackend(t, srv)

	var stderr strings.Builder
	if rc := run([]string{
		"run", "start",
		"--repo", "x/y", "--workflow", "w", "--workflow-sha", "abc",
		"--upstream-run-id", "not-a-uuid",
	}, io.Discard, &stderr); rc != exitUsage {
		t.Fatalf("status = %d, want exitUsage", rc)
	}
	if fb.startedRun != nil {
		t.Error("backend was called despite invalid upstream-run-id")
	}
	if !strings.Contains(stderr.String(), "not a valid UUID") {
		t.Errorf("expected 'not a valid UUID' in stderr: %s", stderr.String())
	}
}

func TestRunStart_UpstreamRunIDOmitted_Unset(t *testing.T) {
	// When --upstream-run-id is not set the field must be nil in the
	// decoded CreateRunInput, confirming omitempty drops it from the
	// wire JSON so the backend default applies.
	fb, srv := newFakeBackend(t)
	withBackend(t, srv)
	fb.startResp = httpclient.Run{ID: uuid.New(), State: "pending"}

	if rc := run([]string{
		"run", "start",
		"--repo", "x/y", "--workflow", "w", "--workflow-sha", "abc",
	}, io.Discard, io.Discard); rc != exitOK {
		t.Fatalf("status = %d", rc)
	}
	if fb.startedRun == nil {
		t.Fatal("backend not called")
	}
	if fb.startedRun.UpstreamRunID != nil {
		t.Errorf("UpstreamRunID = %v, want nil (omitted)", fb.startedRun.UpstreamRunID)
	}
}

func TestRunStart_MissingRequiredFlags(t *testing.T) {
	_, srv := newFakeBackend(t)
	withBackend(t, srv)
	var stderr strings.Builder
	got := run([]string{
		"run", "start", "--repo", "x/y",
	}, io.Discard, &stderr)
	if got != exitUsage {
		t.Errorf("status = %d, want exitUsage", got)
	}
	if !strings.Contains(stderr.String(), "required") {
		t.Errorf("missing 'required' in stderr: %s", stderr.String())
	}
}

func TestRunStart_BackendError(t *testing.T) {
	fb, srv := newFakeBackend(t)
	withBackend(t, srv)
	fb.startStatus = http.StatusBadRequest
	var stderr strings.Builder
	got := run([]string{
		"run", "start",
		"--repo", "x/y", "--workflow", "w", "--workflow-sha", "abc",
	}, io.Discard, &stderr)
	if got != exitFailure {
		t.Errorf("status = %d, want exitFailure", got)
	}
}

func TestRunStatus_HappyPath(t *testing.T) {
	fb, srv := newFakeBackend(t)
	withBackend(t, srv)
	id := uuid.New()
	fb.getResp = httpclient.Run{ID: id, State: "running"}

	var stdout strings.Builder
	got := run([]string{"run", "status", id.String()}, &stdout, io.Discard)
	if got != exitOK {
		t.Fatalf("status = %d", got)
	}
	if !strings.Contains(stdout.String(), "running") {
		t.Errorf("missing state: %s", stdout.String())
	}
}

func TestRunStatus_BadUUID(t *testing.T) {
	_, srv := newFakeBackend(t)
	withBackend(t, srv)
	got := run([]string{"run", "status", "not-a-uuid"}, io.Discard, io.Discard)
	if got != exitUsage {
		t.Errorf("status = %d, want exitUsage", got)
	}
}

func TestRunStatus_MissingArg(t *testing.T) {
	_, srv := newFakeBackend(t)
	withBackend(t, srv)
	got := run([]string{"run", "status"}, io.Discard, io.Discard)
	if got != exitUsage {
		t.Errorf("status = %d, want exitUsage", got)
	}
}

func TestRunStatus_JSONOutput(t *testing.T) {
	fb, srv := newFakeBackend(t)
	withBackend(t, srv)
	id := uuid.New()
	fb.getResp = httpclient.Run{
		ID:           id,
		Repo:         "x/y",
		State:        "running",
		RetryAttempt: 2,
	}

	var stdout strings.Builder
	got := run([]string{"run", "status", "--output", "json", id.String()}, &stdout, io.Discard)
	if got != exitOK {
		t.Fatalf("status = %d, want exitOK", got)
	}
	var decoded httpclient.Run
	if err := json.Unmarshal([]byte(stdout.String()), &decoded); err != nil {
		t.Fatalf("unmarshal stdout: %v\nstdout: %q", err, stdout.String())
	}
	if decoded.ID != id {
		t.Errorf("ID = %s, want %s", decoded.ID, id)
	}
	if decoded.State != "running" {
		t.Errorf("State = %q, want running", decoded.State)
	}
	if decoded.RetryAttempt != 2 {
		t.Errorf("RetryAttempt = %d, want 2", decoded.RetryAttempt)
	}
}

func TestRunStatus_BadOutputValue(t *testing.T) {
	var hits atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v0/runs/{run_id}", func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(httpclient.Run{})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	t.Setenv("FISHHAWK_BACKEND_URL", srv.URL)
	t.Setenv("FISHHAWK_TOKEN", "")

	var stderr strings.Builder
	got := run([]string{"run", "status", "--output", "xml", uuid.New().String()}, io.Discard, &stderr)
	if got != exitUsage {
		t.Errorf("status = %d, want exitUsage", got)
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("backend hit %d times; want 0 (bad --output must short-circuit before the network call)", n)
	}
	if !strings.Contains(stderr.String(), "invalid --output") {
		t.Errorf("stderr missing 'invalid --output': %s", stderr.String())
	}
}

func TestRunList_HappyPath(t *testing.T) {
	fb, srv := newFakeBackend(t)
	withBackend(t, srv)
	fb.listResp = httpclient.ListRunsResult{
		Items: []httpclient.Run{
			{ID: uuid.New(), Repo: "x/y", WorkflowID: "w", State: "pending", CreatedAt: time.Now().UTC()},
			{ID: uuid.New(), Repo: "a/b", WorkflowID: "w", State: "running", CreatedAt: time.Now().UTC()},
		},
		NextCursor: "abc",
	}
	var stdout strings.Builder
	got := run([]string{"run", "list", "--repo", "x/y"}, &stdout, io.Discard)
	if got != exitOK {
		t.Fatalf("status = %d", got)
	}
	out := stdout.String()
	if !strings.Contains(out, "x/y") || !strings.Contains(out, "a/b") {
		t.Errorf("missing items in output:\n%s", out)
	}
	if !strings.Contains(out, "More:") {
		t.Errorf("missing pagination hint:\n%s", out)
	}
	if !strings.Contains(fb.listQuery, "repo=x%2Fy") {
		t.Errorf("query missing repo filter: %s", fb.listQuery)
	}
}

func TestRunList_Empty(t *testing.T) {
	fb, srv := newFakeBackend(t)
	withBackend(t, srv)
	fb.listResp = httpclient.ListRunsResult{}
	var stdout strings.Builder
	if rc := run([]string{"run", "list"}, &stdout, io.Discard); rc != exitOK {
		t.Fatalf("status = %d", rc)
	}
	if !strings.Contains(stdout.String(), "(no runs)") {
		t.Errorf("expected (no runs) on empty list: %s", stdout.String())
	}
}

func TestRunCancel_HappyPath(t *testing.T) {
	fb, srv := newFakeBackend(t)
	withBackend(t, srv)
	id := uuid.New()

	var stdout strings.Builder
	got := run([]string{"run", "cancel", id.String()}, &stdout, io.Discard)
	if got != exitOK {
		t.Fatalf("status = %d", got)
	}
	if fb.cancelledID != id.String() {
		t.Errorf("cancelledID = %q, want %q", fb.cancelledID, id)
	}
	if !strings.Contains(stdout.String(), "cancelled") {
		t.Errorf("missing state in output: %s", stdout.String())
	}
}

func TestRunCancel_BadUUID(t *testing.T) {
	_, srv := newFakeBackend(t)
	withBackend(t, srv)
	got := run([]string{"run", "cancel", "not-a-uuid"}, io.Discard, io.Discard)
	if got != exitUsage {
		t.Errorf("status = %d, want exitUsage", got)
	}
}

func TestRunOpen_PrintURL(t *testing.T) {
	id := uuid.New()
	t.Setenv("FISHHAWK_BACKEND_URL", "https://app.fishhawk.test")
	var stdout strings.Builder
	got := run([]string{"run", "open", "--print-url", id.String()}, &stdout, io.Discard)
	if got != exitOK {
		t.Fatalf("status = %d", got)
	}
	want := fmt.Sprintf("https://app.fishhawk.test/runs/%s", id)
	if !strings.Contains(stdout.String(), want) {
		t.Errorf("output = %q, want contains %q", stdout.String(), want)
	}
}

func TestRunOpen_BrowserStub(t *testing.T) {
	// Substitute openBrowser so the test doesn't actually launch
	// a browser. Verify the URL we'd open is the canonical UI URL
	// and the success path returns exitOK.
	id := uuid.New()
	t.Setenv("FISHHAWK_BACKEND_URL", "https://app.fishhawk.test")
	called := ""
	orig := openBrowser
	openBrowser = func(url string) error {
		called = url
		return nil
	}
	t.Cleanup(func() { openBrowser = orig })

	var stdout strings.Builder
	got := run([]string{"run", "open", id.String()}, &stdout, io.Discard)
	if got != exitOK {
		t.Fatalf("status = %d", got)
	}
	if !strings.Contains(called, id.String()) {
		t.Errorf("openBrowser was called with %q, want URL containing %s", called, id)
	}
}

func TestRunOpen_BadUUID(t *testing.T) {
	got := run([]string{"run", "open", "not-a-uuid"}, io.Discard, io.Discard)
	if got != exitUsage {
		t.Errorf("status = %d, want exitUsage", got)
	}
}

func TestRunOpen_BrowserFailure(t *testing.T) {
	id := uuid.New()
	t.Setenv("FISHHAWK_BACKEND_URL", "https://app.fishhawk.test")
	orig := openBrowser
	openBrowser = func(url string) error { return fmt.Errorf("no browser available") }
	t.Cleanup(func() { openBrowser = orig })

	var stderr strings.Builder
	got := run([]string{"run", "open", id.String()}, io.Discard, &stderr)
	if got != exitFailure {
		t.Errorf("status = %d, want exitFailure", got)
	}
	if !strings.Contains(stderr.String(), "no browser") {
		t.Errorf("stderr missing browser error: %s", stderr.String())
	}
}

func TestRun_UnknownRunSubcommand(t *testing.T) {
	var stderr strings.Builder
	got := run([]string{"run", "frobnicate"}, io.Discard, &stderr)
	if got != exitUsage {
		t.Errorf("status = %d, want exitUsage", got)
	}
}

// TestRun_AutoDecideRemoved asserts the interim `auto-decide` subcommand
// (#1233) stays gone (#1554): the no-subcommand usage string no longer
// advertises it, and invoking it is rejected as an unknown subcommand
// rather than dispatched.
func TestRun_AutoDecideRemoved(t *testing.T) {
	var stderr strings.Builder
	if got := run([]string{"run"}, io.Discard, &stderr); got != exitUsage {
		t.Fatalf("status = %d, want exitUsage", got)
	}
	if strings.Contains(stderr.String(), "auto-decide") {
		t.Errorf("run usage still advertises auto-decide: %s", stderr.String())
	}

	stderr.Reset()
	if got := run([]string{"run", "auto-decide"}, io.Discard, &stderr); got != exitUsage {
		t.Fatalf("status = %d, want exitUsage", got)
	}
	if !strings.Contains(stderr.String(), "unknown subcommand") {
		t.Errorf("expected unknown subcommand error, got: %s", stderr.String())
	}
}

// --- audit list (E18.4 / #335) ---

func auditEntryFixture(seq int64, runID uuid.UUID, category, actor string, payload map[string]any) httpclient.AuditEntry {
	body, _ := json.Marshal(payload)
	var actorPtr *string
	if actor != "" {
		s := actor
		actorPtr = &s
	}
	return httpclient.AuditEntry{
		ID: uuid.New(), Sequence: seq, RunID: runID,
		Timestamp:    time.Date(2026, 5, 14, 12, 0, int(seq), 0, time.UTC),
		Category:     category,
		ActorSubject: actorPtr,
		Payload:      body,
		EntryHash:    fmt.Sprintf("hash-%d", seq),
	}
}

func TestAuditList_HappyPath_TextOutput(t *testing.T) {
	fb, srv := newFakeBackend(t)
	withBackend(t, srv)
	runID := uuid.New()
	fb.auditResp = httpclient.ListRunAuditResult{
		Items: []httpclient.AuditEntry{
			auditEntryFixture(1, runID, "run_dispatched", "", map[string]any{"kind": "issue"}),
			auditEntryFixture(2, runID, "plan_generated", "system", map[string]any{"summary": "add a feature"}),
			auditEntryFixture(3, runID, "approval_submitted", "alice", map[string]any{"decision": "approve"}),
		},
	}

	var stdout strings.Builder
	got := run([]string{"audit", "list", runID.String()}, &stdout, io.Discard)
	if got != exitOK {
		t.Fatalf("status = %d, want exitOK", got)
	}
	if fb.auditRunID != runID.String() {
		t.Errorf("audit ran against %s, want %s", fb.auditRunID, runID)
	}
	out := stdout.String()
	for _, want := range []string{"SEQ", "CATEGORY", "ACTOR", "WHEN", "SUMMARY",
		"run_dispatched", "plan_generated", "approval_submitted",
		"system", "alice", "approve", "add a feature"} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout missing %q\n---\n%s", want, out)
		}
	}
}

func TestAuditList_FiltersForwarded(t *testing.T) {
	fb, srv := newFakeBackend(t)
	withBackend(t, srv)
	runID := uuid.New()
	stageID := uuid.New()
	fb.auditResp = httpclient.ListRunAuditResult{Items: nil}

	got := run([]string{
		"audit", "list",
		"--category", "approval_submitted",
		"--stage", stageID.String(),
		"--limit", "25",
		"--cursor", "abc",
		runID.String(),
	}, io.Discard, io.Discard)
	if got != exitOK {
		t.Fatalf("status = %d, want exitOK", got)
	}
	q := fb.auditQuery
	for _, want := range []string{
		"category=approval_submitted",
		"stage_id=" + stageID.String(),
		"limit=25",
		"cursor=abc",
	} {
		if !strings.Contains(q, want) {
			t.Errorf("query missing %q: %s", want, q)
		}
	}
}

func TestAuditList_EmptyPage(t *testing.T) {
	fb, srv := newFakeBackend(t)
	withBackend(t, srv)
	fb.auditResp = httpclient.ListRunAuditResult{Items: nil}

	var stdout strings.Builder
	got := run([]string{"audit", "list", uuid.New().String()}, &stdout, io.Discard)
	if got != exitOK {
		t.Fatalf("status = %d", got)
	}
	if !strings.Contains(stdout.String(), "(no audit entries)") {
		t.Errorf("stdout missing empty-page placeholder: %s", stdout.String())
	}
}

func TestAuditList_NextCursorRendered(t *testing.T) {
	fb, srv := newFakeBackend(t)
	withBackend(t, srv)
	runID := uuid.New()
	fb.auditResp = httpclient.ListRunAuditResult{
		Items:      []httpclient.AuditEntry{auditEntryFixture(1, runID, "run_dispatched", "", nil)},
		NextCursor: "tok-42",
	}

	var stdout strings.Builder
	got := run([]string{"audit", "list", runID.String()}, &stdout, io.Discard)
	if got != exitOK {
		t.Fatalf("status = %d", got)
	}
	if !strings.Contains(stdout.String(), "--cursor tok-42") {
		t.Errorf("stdout missing cursor hint: %s", stdout.String())
	}
}

func TestAuditList_JSONOutputIsNDJSON(t *testing.T) {
	fb, srv := newFakeBackend(t)
	withBackend(t, srv)
	runID := uuid.New()
	fb.auditResp = httpclient.ListRunAuditResult{
		Items: []httpclient.AuditEntry{
			auditEntryFixture(1, runID, "run_dispatched", "system", map[string]any{"kind": "issue"}),
			auditEntryFixture(2, runID, "plan_generated", "system", map[string]any{"summary": "x"}),
		},
	}

	var stdout strings.Builder
	got := run([]string{"audit", "list", "--output", "json", runID.String()}, &stdout, io.Discard)
	if got != exitOK {
		t.Fatalf("status = %d", got)
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 NDJSON lines; got %d\n%s", len(lines), stdout.String())
	}
	// Each line must round-trip through the AuditEntry shape.
	for i, line := range lines {
		var e httpclient.AuditEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("line %d not valid AuditEntry json: %v\n%s", i, err, line)
		}
		if e.RunID != runID {
			t.Errorf("line %d run_id = %s, want %s", i, e.RunID, runID)
		}
	}
}

func TestAuditList_BadUUID(t *testing.T) {
	_, srv := newFakeBackend(t)
	withBackend(t, srv)
	var stderr strings.Builder
	got := run([]string{"audit", "list", "not-a-uuid"}, io.Discard, &stderr)
	if got != exitUsage {
		t.Errorf("status = %d, want exitUsage", got)
	}
	if !strings.Contains(stderr.String(), "not a UUID") {
		t.Errorf("stderr missing 'not a UUID': %s", stderr.String())
	}
}

func TestAuditList_BadStageUUID(t *testing.T) {
	// --stage parses locally; surface a clean error without hitting
	// the backend.
	fb, srv := newFakeBackend(t)
	withBackend(t, srv)
	var stderr strings.Builder
	got := run([]string{
		"audit", "list",
		"--stage", "nope",
		uuid.New().String(),
	}, io.Discard, &stderr)
	if got != exitUsage {
		t.Errorf("status = %d, want exitUsage", got)
	}
	if !strings.Contains(stderr.String(), "--stage") {
		t.Errorf("stderr missing --stage diagnostic: %s", stderr.String())
	}
	if fb.auditRunID != "" {
		t.Errorf("backend hit despite local --stage validation failure")
	}
}

func TestAuditList_MissingArg(t *testing.T) {
	_, srv := newFakeBackend(t)
	withBackend(t, srv)
	var stderr strings.Builder
	got := run([]string{"audit", "list"}, io.Discard, &stderr)
	if got != exitUsage {
		t.Errorf("status = %d, want exitUsage", got)
	}
	if !strings.Contains(stderr.String(), "<run-id> required") {
		t.Errorf("stderr missing diagnostic: %s", stderr.String())
	}
}

func TestAuditList_ServerError(t *testing.T) {
	fb, srv := newFakeBackend(t)
	withBackend(t, srv)
	fb.auditStatus = http.StatusInternalServerError

	var stderr strings.Builder
	got := run([]string{"audit", "list", uuid.New().String()}, io.Discard, &stderr)
	if got != exitFailure {
		t.Errorf("status = %d, want exitFailure", got)
	}
	if !strings.Contains(stderr.String(), "internal_error") {
		t.Errorf("stderr missing api code: %s", stderr.String())
	}
}

func TestAuditList_BadOutputValue(t *testing.T) {
	_, srv := newFakeBackend(t)
	withBackend(t, srv)
	var stderr strings.Builder
	got := run([]string{"audit", "list", "--output", "xml", uuid.New().String()}, io.Discard, &stderr)
	if got != exitUsage {
		t.Errorf("status = %d, want exitUsage", got)
	}
	if !strings.Contains(stderr.String(), "invalid --output") {
		t.Errorf("stderr missing diagnostic: %s", stderr.String())
	}
}

func TestAudit_UnknownSubcommand(t *testing.T) {
	var stderr strings.Builder
	got := run([]string{"audit", "frobnicate"}, io.Discard, &stderr)
	if got != exitUsage {
		t.Errorf("status = %d, want exitUsage", got)
	}
	if !strings.Contains(stderr.String(), "unknown subcommand") {
		t.Errorf("stderr missing diagnostic: %s", stderr.String())
	}
}

func TestAudit_NoSubcommand(t *testing.T) {
	var stderr strings.Builder
	got := run([]string{"audit"}, io.Discard, &stderr)
	if got != exitUsage {
		t.Errorf("status = %d, want exitUsage", got)
	}
	if !strings.Contains(stderr.String(), "subcommand required") {
		t.Errorf("stderr missing diagnostic: %s", stderr.String())
	}
}

// --- run retry (E18.3 / #334) ---

func TestRunRetry_HappyPath(t *testing.T) {
	fb, srv := newFakeBackend(t)
	withBackend(t, srv)
	stageID := uuid.New()
	runID := uuid.New()
	// Category-A retry path: state flips to dispatched once the
	// orchestrator hands off workflow_dispatch.
	fb.retryResp = httpclient.Stage{
		ID: stageID, RunID: runID, Sequence: 2, Type: "implement",
		State:    "dispatched",
		Executor: httpclient.StageExecutor{Kind: "agent", Ref: "claude-code"},
	}

	var stdout strings.Builder
	got := run([]string{"run", "retry", stageID.String()}, &stdout, io.Discard)
	if got != exitOK {
		t.Fatalf("status = %d, want exitOK", got)
	}
	if fb.retriedID != stageID.String() {
		t.Errorf("retried stage_id = %s, want %s", fb.retriedID, stageID)
	}
	out := stdout.String()
	if !strings.Contains(out, stageID.String()) {
		t.Errorf("stdout missing stage id: %s", out)
	}
	if !strings.Contains(out, "dispatched") {
		t.Errorf("stdout missing post-retry state: %s", out)
	}
}

func TestRunRetry_NotApplicable_409(t *testing.T) {
	// retry_not_applicable (e.g. category B or gate-rejected D).
	// The CLI surfaces the API error code verbatim so operators
	// can switch on it.
	fb, srv := newFakeBackend(t)
	withBackend(t, srv)
	fb.retryStatus = http.StatusUnprocessableEntity
	fb.retryErrCode = "retry_not_applicable"

	var stderr strings.Builder
	got := run([]string{"run", "retry", uuid.New().String()}, io.Discard, &stderr)
	if got != exitFailure {
		t.Errorf("status = %d, want exitFailure", got)
	}
	if !strings.Contains(stderr.String(), "retry_not_applicable") {
		t.Errorf("stderr missing api code: %s", stderr.String())
	}
}

func TestRunRetry_StageNotFound_404(t *testing.T) {
	fb, srv := newFakeBackend(t)
	withBackend(t, srv)
	fb.retryStatus = http.StatusNotFound
	fb.retryErrCode = "stage_not_found"

	var stderr strings.Builder
	got := run([]string{"run", "retry", uuid.New().String()}, io.Discard, &stderr)
	if got != exitFailure {
		t.Errorf("status = %d, want exitFailure", got)
	}
	if !strings.Contains(stderr.String(), "stage_not_found") {
		t.Errorf("stderr missing api code: %s", stderr.String())
	}
}

func TestRunRetry_BadUUID(t *testing.T) {
	_, srv := newFakeBackend(t)
	withBackend(t, srv)
	var stderr strings.Builder
	got := run([]string{"run", "retry", "not-a-uuid"}, io.Discard, &stderr)
	if got != exitUsage {
		t.Errorf("status = %d, want exitUsage", got)
	}
	if !strings.Contains(stderr.String(), "not a UUID") {
		t.Errorf("stderr missing 'not a UUID': %s", stderr.String())
	}
}

func TestRunRetry_MissingArg(t *testing.T) {
	_, srv := newFakeBackend(t)
	withBackend(t, srv)
	var stderr strings.Builder
	got := run([]string{"run", "retry"}, io.Discard, &stderr)
	if got != exitUsage {
		t.Errorf("status = %d, want exitUsage", got)
	}
	if !strings.Contains(stderr.String(), "<stage-id> required") {
		t.Errorf("stderr missing diagnostic: %s", stderr.String())
	}
}

func TestRunRetry_JSONOutput(t *testing.T) {
	fb, srv := newFakeBackend(t)
	withBackend(t, srv)
	stageID := uuid.New()
	runID := uuid.New()
	fb.retryResp = httpclient.Stage{
		ID: stageID, RunID: runID, Sequence: 2, Type: "implement",
		State:    "dispatched",
		Executor: httpclient.StageExecutor{Kind: "agent", Ref: "claude-code"},
	}

	var stdout strings.Builder
	got := run([]string{"run", "retry", "--output", "json", stageID.String()}, &stdout, io.Discard)
	if got != exitOK {
		t.Fatalf("status = %d", got)
	}
	var decoded httpclient.Stage
	if err := json.NewDecoder(strings.NewReader(stdout.String())).Decode(&decoded); err != nil {
		t.Fatalf("decode json: %v\nstdout: %s", err, stdout.String())
	}
	if decoded.ID != stageID {
		t.Errorf("ID = %s, want %s", decoded.ID, stageID)
	}
	if decoded.State != "dispatched" {
		t.Errorf("State = %q", decoded.State)
	}
}

func TestRunRetry_BadOutputValue(t *testing.T) {
	_, srv := newFakeBackend(t)
	withBackend(t, srv)
	var stderr strings.Builder
	got := run([]string{"run", "retry", "--output", "xml", uuid.New().String()}, io.Discard, &stderr)
	if got != exitUsage {
		t.Errorf("status = %d, want exitUsage", got)
	}
	if !strings.Contains(stderr.String(), "invalid --output") {
		t.Errorf("stderr missing 'invalid --output': %s", stderr.String())
	}
}

// --- plan approve (E18.1 / #332) ---

// planApproveStages builds a stage list with a plan stage in the
// given state plus an implement stage at sequence 2 for shape.
func planApproveStages(runID uuid.UUID, planState string) []httpclient.Stage {
	return []httpclient.Stage{
		{ID: uuid.New(), RunID: runID, Sequence: 1, Type: "plan", State: planState,
			Executor: httpclient.StageExecutor{Kind: "agent", Ref: "claude-code"}},
		{ID: uuid.New(), RunID: runID, Sequence: 2, Type: "implement", State: "pending",
			Executor: httpclient.StageExecutor{Kind: "agent", Ref: "claude-code"}},
	}
}

func TestPlanApprove_HappyPath(t *testing.T) {
	fb, srv := newFakeBackend(t)
	withBackend(t, srv)
	runID := uuid.New()
	stages := planApproveStages(runID, "awaiting_approval")
	planStageID := stages[0].ID
	fb.stagesForRun[runID] = stages
	fb.approvalResp = httpclient.Stage{
		ID: planStageID, RunID: runID, Sequence: 1, Type: "plan",
		State:    "succeeded",
		Executor: httpclient.StageExecutor{Kind: "agent", Ref: "claude-code"},
	}

	var stdout strings.Builder
	got := run([]string{"plan", "approve", "--reason", "looks good", runID.String()}, &stdout, io.Discard)
	if got != exitOK {
		t.Fatalf("status = %d, want exitOK", got)
	}
	if fb.approvedID != planStageID.String() {
		t.Errorf("approved stage_id = %s, want %s", fb.approvedID, planStageID)
	}
	if fb.approvalBody.Decision != httpclient.ApprovalApprove {
		t.Errorf("decision = %q, want approve", fb.approvalBody.Decision)
	}
	if fb.approvalBody.Comment != "looks good" {
		t.Errorf("comment = %q, want 'looks good'", fb.approvalBody.Comment)
	}
	out := stdout.String()
	if !strings.Contains(out, planStageID.String()) {
		t.Errorf("stdout missing stage id: %s", out)
	}
	if !strings.Contains(out, "succeeded") {
		t.Errorf("stdout missing post-approval state: %s", out)
	}
}

func TestPlanApprove_NoAwaitingPlanStage(t *testing.T) {
	// Plan stage already settled — the operator missed the window
	// or someone else approved. Surface a clear, actionable message
	// pointing back at run status.
	fb, srv := newFakeBackend(t)
	withBackend(t, srv)
	runID := uuid.New()
	fb.stagesForRun[runID] = planApproveStages(runID, "succeeded")

	var stderr strings.Builder
	got := run([]string{"plan", "approve", runID.String()}, io.Discard, &stderr)
	if got != exitFailure {
		t.Errorf("status = %d, want exitFailure", got)
	}
	if !strings.Contains(stderr.String(), "no plan stage awaiting approval") {
		t.Errorf("stderr missing diagnostic: %s", stderr.String())
	}
	// Approval endpoint must not be reached.
	if fb.approvedID != "" {
		t.Errorf("approval endpoint reached with no awaiting plan stage; stage_id=%s", fb.approvedID)
	}
}

func TestPlanApprove_BadUUID(t *testing.T) {
	_, srv := newFakeBackend(t)
	withBackend(t, srv)
	var stderr strings.Builder
	got := run([]string{"plan", "approve", "not-a-uuid"}, io.Discard, &stderr)
	if got != exitUsage {
		t.Errorf("status = %d, want exitUsage", got)
	}
	if !strings.Contains(stderr.String(), "not a UUID") {
		t.Errorf("stderr missing 'not a UUID': %s", stderr.String())
	}
}

func TestPlanApprove_MissingArg(t *testing.T) {
	_, srv := newFakeBackend(t)
	withBackend(t, srv)
	var stderr strings.Builder
	got := run([]string{"plan", "approve"}, io.Discard, &stderr)
	if got != exitUsage {
		t.Errorf("status = %d, want exitUsage", got)
	}
	if !strings.Contains(stderr.String(), "<run-id> required") {
		t.Errorf("stderr missing diagnostic: %s", stderr.String())
	}
}

func TestPlanDecision_NamesThePlan(t *testing.T) {
	fb, srv := newFakeBackend(t)
	withBackend(t, srv)
	runID, planID := uuid.New(), uuid.NewString()
	fb.stagesForRun[runID] = planApproveStages(runID, "awaiting_approval")
	for _, verb := range []string{"approve", "reject"} {
		if got := run([]string{"plan", verb, "--plan-artifact-id", planID, runID.String()}, io.Discard, io.Discard); got != exitOK {
			t.Fatalf("%s: status = %d, want exitOK", verb, got)
		}
		if fb.approvalBody.PlanArtifactID != planID {
			t.Errorf("%s: plan_artifact_id = %q, want %s", verb, fb.approvalBody.PlanArtifactID, planID)
		}
		// Without the flag the field stays empty: the CLI never looks it up.
		if got := run([]string{"plan", verb, runID.String()}, io.Discard, io.Discard); got != exitOK || fb.approvalBody.PlanArtifactID != "" {
			t.Errorf("%s without the flag: status %d, id %q", verb, got, fb.approvalBody.PlanArtifactID)
		}
	}
	if got := run([]string{"plan", "approve", "--plan-artifact-id", "nope", runID.String()}, io.Discard, io.Discard); got != exitUsage {
		t.Errorf("bad id: status = %d, want exitUsage", got)
	}

	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(map[string]any{"items": planApproveStages(runID, "awaiting_approval")})
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"code":"validation_failed","message":"bad","details":{"error":"json: unknown field \"plan_artifact_id\""}}}`)
	}))
	defer old.Close()
	withBackend(t, old)
	var stderr strings.Builder
	if got := run([]string{"plan", "approve", "--plan-artifact-id", planID, runID.String()}, io.Discard, &stderr); got == exitOK {
		t.Error("an older server accepted the id")
	}
	if !strings.Contains(stderr.String(), "older than --plan-artifact-id") {
		t.Errorf("stderr = %s, want the older-server hint", stderr.String())
	}
}

func TestPlanApprove_ServerRejection(t *testing.T) {
	// Server returns 409 invalid_state_transition (e.g. someone else
	// just approved). The CLI surfaces the API error and exits non-zero.
	fb, srv := newFakeBackend(t)
	withBackend(t, srv)
	runID := uuid.New()
	fb.stagesForRun[runID] = planApproveStages(runID, "awaiting_approval")
	fb.approvalStatus = http.StatusConflict

	var stderr strings.Builder
	got := run([]string{"plan", "approve", runID.String()}, io.Discard, &stderr)
	if got != exitFailure {
		t.Errorf("status = %d, want exitFailure", got)
	}
	if !strings.Contains(stderr.String(), "invalid_state_transition") {
		t.Errorf("stderr missing api error code: %s", stderr.String())
	}
}

func TestPlanApprove_JSONOutput(t *testing.T) {
	fb, srv := newFakeBackend(t)
	withBackend(t, srv)
	runID := uuid.New()
	stages := planApproveStages(runID, "awaiting_approval")
	planStageID := stages[0].ID
	fb.stagesForRun[runID] = stages
	fb.approvalResp = httpclient.Stage{
		ID: planStageID, RunID: runID, Sequence: 1, Type: "plan", State: "succeeded",
		Executor: httpclient.StageExecutor{Kind: "agent", Ref: "claude-code"},
	}

	var stdout strings.Builder
	got := run([]string{"plan", "approve", "--output", "json", runID.String()}, &stdout, io.Discard)
	if got != exitOK {
		t.Fatalf("status = %d", got)
	}
	var decoded httpclient.Stage
	if err := json.NewDecoder(strings.NewReader(stdout.String())).Decode(&decoded); err != nil {
		t.Fatalf("decode json: %v\nstdout: %s", err, stdout.String())
	}
	if decoded.ID != planStageID {
		t.Errorf("ID = %s, want %s", decoded.ID, planStageID)
	}
	if decoded.State != "succeeded" {
		t.Errorf("State = %q, want succeeded", decoded.State)
	}
}

func TestPlanApprove_Duplicate_TextNoticeOnStderr(t *testing.T) {
	// #986: a duplicate-labeled 200 prints an explicit stderr notice
	// before the normal stage echo — a no-op must never render as a
	// normal result. Exit stays 0 (the HTTP request succeeded).
	fb, srv := newFakeBackend(t)
	withBackend(t, srv)
	runID := uuid.New()
	stages := planApproveStages(runID, "awaiting_approval")
	planStageID := stages[0].ID
	fb.stagesForRun[runID] = stages
	fb.approvalRawResp = fmt.Sprintf(
		`{"id":%q,"run_id":%q,"sequence":1,"type":"plan","state":"awaiting_approval","executor":{"kind":"agent","ref":"claude-code"},"duplicate_submission":true,"prior_decision":"approve","prior_submitted_at":"2026-06-10T12:00:00Z"}`,
		planStageID, runID)

	var stdout, stderr strings.Builder
	got := run([]string{"plan", "approve", runID.String()}, &stdout, &stderr)
	if got != exitOK {
		t.Fatalf("status = %d, want exitOK (duplicate keeps exit 0)", got)
	}
	if !strings.Contains(stderr.String(), "duplicate submission — prior approve decision (2026-06-10T12:00:00Z) stands; stage state unchanged") {
		t.Errorf("stderr missing duplicate notice: %s", stderr.String())
	}
	// The normal stage echo still follows on stdout.
	if !strings.Contains(stdout.String(), planStageID.String()) {
		t.Errorf("stdout missing stage echo: %s", stdout.String())
	}
}

func TestPlanApprove_Duplicate_JSONCarriesLabeledFields(t *testing.T) {
	// #986: --output json includes the duplicate fields so scripts can
	// branch on approval EFFECT rather than exit code.
	fb, srv := newFakeBackend(t)
	withBackend(t, srv)
	runID := uuid.New()
	stages := planApproveStages(runID, "awaiting_approval")
	planStageID := stages[0].ID
	fb.stagesForRun[runID] = stages
	fb.approvalRawResp = fmt.Sprintf(
		`{"id":%q,"run_id":%q,"sequence":1,"type":"plan","state":"awaiting_approval","executor":{"kind":"agent","ref":"claude-code"},"duplicate_submission":true,"prior_decision":"reject","prior_submitted_at":"2026-06-10T12:00:00Z"}`,
		planStageID, runID)

	var stdout strings.Builder
	got := run([]string{"plan", "approve", "--output", "json", runID.String()}, &stdout, io.Discard)
	if got != exitOK {
		t.Fatalf("status = %d", got)
	}
	var decoded httpclient.ApprovalResult
	if err := json.NewDecoder(strings.NewReader(stdout.String())).Decode(&decoded); err != nil {
		t.Fatalf("decode json: %v\nstdout: %s", err, stdout.String())
	}
	if !decoded.DuplicateSubmission || decoded.PriorDecision != "reject" || decoded.PriorSubmittedAt == "" {
		t.Errorf("duplicate fields = (%v, %q, %q), want (true, reject, set)",
			decoded.DuplicateSubmission, decoded.PriorDecision, decoded.PriorSubmittedAt)
	}
}

func TestPlanApprove_FirstSubmission_JSONOmitsDuplicateKeys(t *testing.T) {
	// Additive-only contract: a first-submission 200 re-encodes
	// without the #986 keys, so existing json consumers see today's
	// shape unchanged.
	fb, srv := newFakeBackend(t)
	withBackend(t, srv)
	runID := uuid.New()
	stages := planApproveStages(runID, "awaiting_approval")
	fb.stagesForRun[runID] = stages
	fb.approvalResp = httpclient.Stage{
		ID: stages[0].ID, RunID: runID, Sequence: 1, Type: "plan", State: "succeeded",
		Executor: httpclient.StageExecutor{Kind: "agent", Ref: "claude-code"},
	}

	var stdout, stderr strings.Builder
	got := run([]string{"plan", "approve", "--output", "json", runID.String()}, &stdout, &stderr)
	if got != exitOK {
		t.Fatalf("status = %d", got)
	}
	for _, k := range []string{"duplicate_submission", "prior_decision", "prior_submitted_at"} {
		if strings.Contains(stdout.String(), k) {
			t.Errorf("first-submission json must omit %q: %s", k, stdout.String())
		}
	}
	if strings.Contains(stderr.String(), "duplicate submission") {
		t.Errorf("unexpected duplicate notice on a first submission: %s", stderr.String())
	}
}

func TestPlanApprove_BadOutputValue(t *testing.T) {
	_, srv := newFakeBackend(t)
	withBackend(t, srv)
	var stderr strings.Builder
	got := run([]string{"plan", "approve", "--output", "xml", uuid.New().String()}, io.Discard, &stderr)
	if got != exitUsage {
		t.Errorf("status = %d, want exitUsage", got)
	}
	if !strings.Contains(stderr.String(), "invalid --output") {
		t.Errorf("stderr missing diagnostic: %s", stderr.String())
	}
}

// --- plan reject (E18.2 / #333) ---

func TestPlanReject_HappyPath(t *testing.T) {
	fb, srv := newFakeBackend(t)
	withBackend(t, srv)
	runID := uuid.New()
	stages := planApproveStages(runID, "awaiting_approval")
	planStageID := stages[0].ID
	fb.stagesForRun[runID] = stages
	cat := "D"
	reason := "scope too wide"
	fb.approvalResp = httpclient.Stage{
		ID: planStageID, RunID: runID, Sequence: 1, Type: "plan", State: "failed",
		FailureCategory: &cat,
		FailureReason:   &reason,
		Executor:        httpclient.StageExecutor{Kind: "agent", Ref: "claude-code"},
	}

	var stdout, stderr strings.Builder
	got := run([]string{"plan", "reject", "--reason", "scope too wide", runID.String()}, &stdout, &stderr)
	if got != exitOK {
		t.Fatalf("status = %d, want exitOK; stderr=%s", got, stderr.String())
	}
	if fb.approvedID != planStageID.String() {
		t.Errorf("approved stage_id = %s, want %s", fb.approvedID, planStageID)
	}
	if fb.approvalBody.Decision != httpclient.ApprovalReject {
		t.Errorf("decision = %q, want reject", fb.approvalBody.Decision)
	}
	if fb.approvalBody.Comment != "scope too wide" {
		t.Errorf("comment = %q", fb.approvalBody.Comment)
	}
	out := stdout.String()
	// Output should reflect the failed-D state and the rejection
	// reason, otherwise the user runs an extra `run status` to
	// understand what happened.
	if !strings.Contains(out, "failed") {
		t.Errorf("stdout missing 'failed' state: %s", out)
	}
	if !strings.Contains(out, "D") {
		t.Errorf("stdout missing failure category 'D': %s", out)
	}
	// --reason was provided so no warning should fire.
	if strings.Contains(stderr.String(), "warning") {
		t.Errorf("unexpected warning when --reason set: %s", stderr.String())
	}
}

func TestPlanReject_NoReasonWarns(t *testing.T) {
	// Reject without --reason is wire-legal but produces an empty
	// audit comment. The CLI emits a soft warning to stderr and
	// proceeds — exit code stays exitOK.
	fb, srv := newFakeBackend(t)
	withBackend(t, srv)
	runID := uuid.New()
	stages := planApproveStages(runID, "awaiting_approval")
	planStageID := stages[0].ID
	fb.stagesForRun[runID] = stages
	fb.approvalResp = httpclient.Stage{
		ID: planStageID, RunID: runID, Sequence: 1, Type: "plan", State: "failed",
		Executor: httpclient.StageExecutor{Kind: "agent", Ref: "claude-code"},
	}

	var stdout, stderr strings.Builder
	got := run([]string{"plan", "reject", runID.String()}, &stdout, &stderr)
	if got != exitOK {
		t.Fatalf("status = %d, want exitOK", got)
	}
	if !strings.Contains(stderr.String(), "--reason not provided") {
		t.Errorf("stderr missing soft warning: %s", stderr.String())
	}
	if fb.approvalBody.Comment != "" {
		t.Errorf("comment = %q, want empty", fb.approvalBody.Comment)
	}
}

func TestPlanReject_NoAwaitingPlanStage(t *testing.T) {
	fb, srv := newFakeBackend(t)
	withBackend(t, srv)
	runID := uuid.New()
	fb.stagesForRun[runID] = planApproveStages(runID, "succeeded")

	var stderr strings.Builder
	got := run([]string{"plan", "reject", "--reason", "x", runID.String()}, io.Discard, &stderr)
	if got != exitFailure {
		t.Errorf("status = %d, want exitFailure", got)
	}
	if !strings.Contains(stderr.String(), "no plan stage awaiting approval") {
		t.Errorf("stderr missing diagnostic: %s", stderr.String())
	}
	if fb.approvedID != "" {
		t.Errorf("approval endpoint reached with no awaiting plan stage; stage_id=%s", fb.approvedID)
	}
}

func TestPlanReject_BadUUID(t *testing.T) {
	_, srv := newFakeBackend(t)
	withBackend(t, srv)
	var stderr strings.Builder
	got := run([]string{"plan", "reject", "--reason", "x", "not-a-uuid"}, io.Discard, &stderr)
	if got != exitUsage {
		t.Errorf("status = %d, want exitUsage", got)
	}
	if !strings.Contains(stderr.String(), "not a UUID") {
		t.Errorf("stderr missing 'not a UUID': %s", stderr.String())
	}
}

// TestIntermixedFlagOrder verifies that flags may appear after the positional
// run-id argument. Go's stdlib flag package stops at the first non-flag arg,
// so parseIntermixed is needed to resume parsing after each positional.
func TestIntermixedFlagOrder(t *testing.T) {
	type checkFn func(*testing.T, *fakeBackend, uuid.UUID, string)

	tests := []struct {
		name     string
		wantCode int
		setup    func(*fakeBackend, uuid.UUID)
		args     func(string) []string
		check    checkFn
	}{
		{
			// Reported failure: arg before flag in plan approve.
			name:     "plan approve arg-then-flag",
			wantCode: exitOK,
			setup: func(fb *fakeBackend, runID uuid.UUID) {
				stages := planApproveStages(runID, "awaiting_approval")
				fb.stagesForRun[runID] = stages
				fb.approvalResp = httpclient.Stage{
					ID: stages[0].ID, RunID: runID, Sequence: 1, Type: "plan",
					State:    "succeeded",
					Executor: httpclient.StageExecutor{Kind: "agent", Ref: "claude-code"},
				}
			},
			args: func(id string) []string {
				return []string{"plan", "approve", id, "--reason", "lgtm"}
			},
			check: func(t *testing.T, fb *fakeBackend, _ uuid.UUID, _ string) {
				t.Helper()
				if fb.approvedID == "" {
					t.Error("approval endpoint not reached")
				}
				if fb.approvalBody.Comment != "lgtm" {
					t.Errorf("comment = %q, want lgtm", fb.approvalBody.Comment)
				}
			},
		},
		{
			// Regression guard: flag before arg must still work.
			name:     "plan approve flag-then-arg",
			wantCode: exitOK,
			setup: func(fb *fakeBackend, runID uuid.UUID) {
				stages := planApproveStages(runID, "awaiting_approval")
				fb.stagesForRun[runID] = stages
				fb.approvalResp = httpclient.Stage{
					ID: stages[0].ID, RunID: runID, Sequence: 1, Type: "plan",
					State:    "succeeded",
					Executor: httpclient.StageExecutor{Kind: "agent", Ref: "claude-code"},
				}
			},
			args: func(id string) []string {
				return []string{"plan", "approve", "--reason", "lgtm", id}
			},
			check: func(t *testing.T, fb *fakeBackend, _ uuid.UUID, _ string) {
				t.Helper()
				if fb.approvedID == "" {
					t.Error("approval endpoint not reached")
				}
				if fb.approvalBody.Comment != "lgtm" {
					t.Errorf("comment = %q, want lgtm", fb.approvalBody.Comment)
				}
			},
		},
		{
			// plan reject with arg before flag.
			name:     "plan reject arg-then-flag",
			wantCode: exitOK,
			setup: func(fb *fakeBackend, runID uuid.UUID) {
				stages := planApproveStages(runID, "awaiting_approval")
				fb.stagesForRun[runID] = stages
				cat := "D"
				reason := "too wide"
				fb.approvalResp = httpclient.Stage{
					ID: stages[0].ID, RunID: runID, Sequence: 1, Type: "plan",
					State: "failed", FailureCategory: &cat, FailureReason: &reason,
					Executor: httpclient.StageExecutor{Kind: "agent", Ref: "claude-code"},
				}
			},
			args: func(id string) []string {
				return []string{"plan", "reject", id, "--reason", "too wide"}
			},
			check: func(t *testing.T, fb *fakeBackend, _ uuid.UUID, _ string) {
				t.Helper()
				if fb.approvedID == "" {
					t.Error("approval endpoint not reached")
				}
				if fb.approvalBody.Decision != httpclient.ApprovalReject {
					t.Errorf("decision = %q, want reject", fb.approvalBody.Decision)
				}
				if fb.approvalBody.Comment != "too wide" {
					t.Errorf("comment = %q, want 'too wide'", fb.approvalBody.Comment)
				}
			},
		},
		{
			// run status with arg before flag.
			name:     "run status arg-then-flag",
			wantCode: exitOK,
			setup: func(fb *fakeBackend, runID uuid.UUID) {
				fb.getResp = httpclient.Run{ID: runID, State: "running"}
			},
			args: func(id string) []string {
				return []string{"run", "status", id, "--output", "json"}
			},
			check: func(t *testing.T, _ *fakeBackend, runID uuid.UUID, out string) {
				t.Helper()
				if !strings.Contains(out, runID.String()) {
					t.Errorf("stdout missing run-id %s:\n%s", runID, out)
				}
			},
		},
		{
			// Missing run-id must still return exitUsage.
			name:     "plan approve missing run-id",
			wantCode: exitUsage,
			setup:    nil,
			args: func(_ string) []string {
				return []string{"plan", "approve", "--reason", "x"}
			},
			check: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fb, srv := newFakeBackend(t)
			withBackend(t, srv)
			runID := uuid.New()
			if tc.setup != nil {
				tc.setup(fb, runID)
			}
			var stdout strings.Builder
			got := run(tc.args(runID.String()), &stdout, io.Discard)
			if got != tc.wantCode {
				t.Errorf("exit code = %d, want %d", got, tc.wantCode)
			}
			if tc.check != nil {
				tc.check(t, fb, runID, stdout.String())
			}
		})
	}
}

func TestPlan_UnknownSubcommand(t *testing.T) {
	var stderr strings.Builder
	got := run([]string{"plan", "frobnicate"}, io.Discard, &stderr)
	if got != exitUsage {
		t.Errorf("status = %d, want exitUsage", got)
	}
	if !strings.Contains(stderr.String(), "unknown subcommand") {
		t.Errorf("stderr missing diagnostic: %s", stderr.String())
	}
}

func TestPlan_NoSubcommand(t *testing.T) {
	var stderr strings.Builder
	got := run([]string{"plan"}, io.Discard, &stderr)
	if got != exitUsage {
		t.Errorf("status = %d, want exitUsage", got)
	}
	if !strings.Contains(stderr.String(), "subcommand required") {
		t.Errorf("stderr missing diagnostic: %s", stderr.String())
	}
}

func TestEnvOr(t *testing.T) {
	t.Setenv("X_TEST_KEY", "")
	if got := envOr("X_TEST_KEY", "fallback"); got != "fallback" {
		t.Errorf("got %q, want fallback", got)
	}
	t.Setenv("X_TEST_KEY", "explicit")
	if got := envOr("X_TEST_KEY", "fallback"); got != "explicit" {
		t.Errorf("got %q, want explicit", got)
	}
}

// --- E12.4 / #2264: cmdinfo bound to the executable surface ---

// flagLineRE matches a flag DEFINITION line in flag.PrintDefaults output.
// PrintDefaults writes each flag as exactly "  -name…" (two spaces, dash)
// and each usage continuation as "    \t…" (four spaces, tab). Anchoring
// on the two-space-then-dash prefix therefore harvests flag names from the
// flag package's own flag.VisitAll walk while being immune to a usage
// string that begins with a newline (its content lands at column 0, which
// the two-space anchor cannot match) — the fragility fs.VisitAll would
// otherwise avoid, closed here by TestHarvestRobustToNewlineLeadingUsage.
var flagLineRE = regexp.MustCompile(`(?m)^  -([A-Za-z0-9][A-Za-z0-9._-]*)`)

// harvestFlags drives a command in-process with -h and returns the set of
// flag names the flag package rendered — the LIVE registered flag set of
// that command.
func harvestFlags(t *testing.T, cmdKey string) map[string]bool {
	t.Helper()
	var buf strings.Builder
	args := append(strings.Fields(cmdKey), "-h")
	run(args, &buf, &buf)
	out := map[string]bool{}
	for _, m := range flagLineRE.FindAllStringSubmatch(buf.String(), -1) {
		out[m[1]] = true
	}
	return out
}

func flagSet(names []string) map[string]bool {
	m := map[string]bool{}
	for _, n := range names {
		m[n] = true
	}
	return m
}

func commonPlus(extra ...string) []string {
	return append([]string{"backend-url", "token", "timeout"}, extra...)
}

// TestCLIFlagsMatchExecutableSurface asserts SET EQUALITY, in BOTH
// directions, between each cmdinfo command's declared flags and the flags
// the binary actually registers for that command. A flag added to a
// command without updating cmdinfo, or a cmdinfo flag that no longer
// exists, reddens this.
func TestCLIFlagsMatchExecutableSurface(t *testing.T) {
	help := invokeOverview(t, 0, "-h")
	requireText(t, help, cmdinfo.Root().Synopsis, "per-request timeout (default 10s)")
	for _, c := range append([]cmdinfo.Command{cmdinfo.Root()}, cmdinfo.Commands()...) {
		c := c
		t.Run(c.Key, func(t *testing.T) {
			got := harvestFlags(t, c.Key)
			want := flagSet(c.Flags)
			for f := range want {
				if !got[f] {
					t.Errorf("%s: cmdinfo lists --%s but the binary does not register it", c.Key, f)
				}
			}
			for f := range got {
				if !want[f] {
					t.Errorf("%s: the binary registers --%s but cmdinfo omits it", c.Key, f)
				}
			}
		})
	}
}

// TestZeroFlagCommandsInterceptHelp pins that the ONE command whose cmdinfo
// entry declares an EMPTY flag set — `token list` — nonetheless registers a
// flag.FlagSet and Parses it BEFORE doing any work, so the `-h` drive in
// harvestFlags (TestCLIFlagsMatchExecutableSurface) is intercepted by the
// flag package (ErrHelp -> exitUsage, usage printed) and never falls through
// to the command body. Without a FlagSet, `token list -h` would execute the
// real credential-store listing during `go test` and the empty harvest would
// be a vacuous fall-through, not a truthful reading of an empty flag set.
//
// `validate` was the second such command until E52.22 / #2351 gave it
// `--emit-resolved`; its `-h` interception is retained below as its own
// regression subtest, because harvestFlags depends on that interception for
// EVERY command, not only the zero-flag ones.
func TestZeroFlagCommandsInterceptHelp(t *testing.T) {
	t.Run("token list", func(t *testing.T) {
		var stdout, stderr strings.Builder
		got := run([]string{"token", "list", "-h"}, &stdout, &stderr)
		if got != exitUsage {
			t.Fatalf("token list -h = %d, want exitUsage (the FlagSet must intercept -h before credstore.List)", got)
		}
		// The credential-store body writes its listing / placeholder to
		// stdout; the -h interception must never reach it.
		if strings.Contains(stdout.String(), "stored credentials") {
			t.Errorf("token list -h reached the credential-store body:\nstdout=%q", stdout.String())
		}
		if !strings.Contains(stderr.String(), "token list") {
			t.Errorf("token list -h printed no flag usage to stderr: %q", stderr.String())
		}
	})
	// `validate` is no longer a zero-flag command (it registers
	// --emit-resolved). This subtest is retained as the usage-banner
	// regression pin for the `-h` interception harvestFlags relies on.
	t.Run("validate -h prints the usage banner", func(t *testing.T) {
		var stdout, stderr strings.Builder
		got := run([]string{"validate", "-h"}, &stdout, &stderr)
		if got != exitUsage {
			t.Fatalf("validate -h = %d, want exitUsage", got)
		}
		// The custom Usage banner proves -h hit the FlagSet, not the
		// path-argument fall-through (which would ReadFile the literal
		// "-h" and report a file error instead).
		if !strings.Contains(stderr.String(), "Usage: fishhawk validate") {
			t.Errorf("validate -h did not print the FlagSet usage banner: %q", stderr.String())
		}
		if strings.Contains(stderr.String(), "-h:") {
			t.Errorf("validate -h fell through to the path-argument body: %q", stderr.String())
		}
	})
}

// usageOverrideFuncs parses every non-test .go file in the package and
// returns, for each function that installs an `fs.Usage = func` override,
// the NUMBER of override assignments it holds. It maps a site to its
// ENCLOSING function rather than counting sites globally, so a moved
// override (one pinned command's override relocated onto a different,
// unpinned command — the count is unchanged) is visible as a set
// difference, not swallowed by an equal total.
func usageOverrideFuncs(t *testing.T) map[string]int {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package dir: %v", err)
	}
	fset := token.NewFileSet()
	out := map[string]int{}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				as, ok := n.(*ast.AssignStmt)
				if !ok {
					return true
				}
				for i, lhs := range as.Lhs {
					sel, ok := lhs.(*ast.SelectorExpr)
					if !ok || sel.Sel.Name != "Usage" {
						continue
					}
					if i >= len(as.Rhs) {
						continue
					}
					if _, ok := as.Rhs[i].(*ast.FuncLit); !ok {
						continue
					}
					out[fn.Name.Name]++
				}
				return true
			})
		}
	}
	return out
}

// TestCustomUsageCommandsArePinned attributes each `fs.Usage = func`
// override site to its ENCLOSING function via go/ast and asserts the SET of
// override functions equals the set the pinned table expects — not merely
// that the counts agree. Set equality closes the vacuity hole a bare count
// leaves open: replacing one pinned command's override with an override on
// a different, unpinned command keeps the count at 4 and the old test
// green, letting that command's custom usage drop fs.PrintDefaults and
// harvest empty against an empty cmdinfo entry. Per-command the harvest
// must still equal the pinned flag set, so a dropped fs.PrintDefaults
// reddens.
func TestCustomUsageCommandsArePinned(t *testing.T) {
	pinned := map[string][]string{
		"validate":     {"emit-resolved"},
		"migrate-spec": {"out", "in-place", "report-only"},
		"token login":  commonPlus("provider", "client-id", "adr-ratify", "oauth", "oauth-client-id"),
		"init":         commonPlus("preset", "shape", "working-dir", "budget-usd", "single-reviewer", "human-gates", "force", "repo", "project-number", "project-owner", "gitlab-project", "skip-mcp-register"),
	}
	// Each pinned command names the function that installs its override.
	// The ATTRIBUTED set of override functions must equal this value set.
	pinnedFunc := map[string]string{
		"validate":     "runValidate",
		"migrate-spec": "runMigrateSpec",
		"token login":  "tokenLogin",
		"init":         "runInit",
	}
	wantFuncs := map[string]bool{}
	for key := range pinned {
		fn, ok := pinnedFunc[key]
		if !ok {
			t.Fatalf("pinned command %q has no expected override function in pinnedFunc", key)
		}
		wantFuncs[fn] = true
	}

	overrides := usageOverrideFuncs(t)
	for fn, n := range overrides {
		if !wantFuncs[fn] {
			t.Errorf("function %s installs an fs.Usage override but is not pinned — add its command to the pinned table (a custom usage that omits fs.PrintDefaults produces a vacuous empty harvest)", fn)
		}
		if n > 1 {
			t.Errorf("function %s installs %d fs.Usage overrides; expected exactly 1", fn, n)
		}
	}
	for fn := range wantFuncs {
		if _, ok := overrides[fn]; !ok {
			t.Errorf("pinned override function %s installs no fs.Usage override in the package source — did the override move or get removed?", fn)
		}
	}

	for key, flags := range pinned {
		got := harvestFlags(t, key)
		want := flagSet(flags)
		for f := range want {
			if !got[f] {
				t.Errorf("%s: pinned flag --%s missing from harvest (custom usage dropped PrintDefaults?)", key, f)
			}
		}
		for f := range got {
			if !want[f] {
				t.Errorf("%s: harvest has --%s not in the pinned table", key, f)
			}
		}
	}
}

// TestInventoryCoversDispatch reads the SHARED production dispatch map and
// cross-checks its keys against the cmdinfo inventory: every group name and
// every standalone (spaceless) command key must be dispatched, and every
// dispatch key must have cmdinfo coverage.
func TestInventoryCoversDispatch(t *testing.T) {
	expected := map[string]bool{}
	for _, g := range cmdinfo.Groups() {
		expected[g.Name] = true
	}
	for _, c := range cmdinfo.Commands() {
		if !strings.Contains(c.Key, " ") {
			expected[c.Key] = true
		}
	}
	for k := range dispatch {
		if !expected[k] {
			t.Errorf("dispatch routes %q but cmdinfo has no group or command for it", k)
		}
	}
	for k := range expected {
		if _, ok := dispatch[k]; !ok {
			t.Errorf("cmdinfo implies top-level command %q but the dispatch map omits it", k)
		}
	}
}

// TestGroupLeafCasesMatchInventory binds each group dispatcher's ACTUAL leaf
// `case "sub":` set to the cmdinfo Groups() inventory, in BOTH directions, by
// parsing the package source. TestInventoryCoversDispatch only checks the
// TOP-LEVEL dispatch keys, and TestCLIFlagsMatchExecutableSurface harvests
// flags but passes VACUOUSLY for a grouped cmdinfo command that has zero flags
// and does not exist in any switch (empty harvest == empty declared set). This
// closes both gaps: an executable subcommand omitted from cmdinfo (dispatcher
// -> cmdinfo), and a cmdinfo subcommand with no real `case` (cmdinfo ->
// dispatcher).
func TestGroupLeafCasesMatchInventory(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package dir: %v", err)
	}
	fset := token.NewFileSet()
	funcCases := map[string]map[string]bool{}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			if cases := subSwitchCases(fn); cases != nil {
				funcCases[fn.Name.Name] = cases
			}
		}
	}

	for _, g := range cmdinfo.Groups() {
		fnName := "run" + upperFirstASCII(g.Name)
		got, ok := funcCases[fnName]
		if !ok {
			t.Errorf("group %q: no dispatcher %s with a `switch sub` was found in the package source", g.Name, fnName)
			continue
		}
		want := map[string]bool{}
		for _, sub := range g.Subcommands {
			want[sub] = true
		}
		for sub := range want {
			if !got[sub] {
				t.Errorf("%s: cmdinfo group %q lists subcommand %q but the dispatcher has no `case %q`", fnName, g.Name, sub, sub)
			}
		}
		for sub := range got {
			if !want[sub] {
				t.Errorf("%s: the dispatcher handles `case %q` but cmdinfo group %q omits it", fnName, sub, g.Name)
			}
		}
	}
}

// subSwitchCases returns the string case values of the first `switch sub`
// statement in fn — the subcommand dispatch — or nil if fn has none.
func subSwitchCases(fn *ast.FuncDecl) map[string]bool {
	var out map[string]bool
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if out != nil {
			return false
		}
		sw, ok := n.(*ast.SwitchStmt)
		if !ok {
			return true
		}
		id, ok := sw.Tag.(*ast.Ident)
		if !ok || id.Name != "sub" {
			return true
		}
		cases := map[string]bool{}
		for _, item := range sw.Body.List {
			cc, ok := item.(*ast.CaseClause)
			if !ok {
				continue
			}
			for _, expr := range cc.List { // a nil List is the default clause
				lit, ok := expr.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				if v, err := strconv.Unquote(lit.Value); err == nil {
					cases[v] = true
				}
			}
		}
		out = cases
		return false
	})
	return out
}

// upperFirstASCII capitalizes the first byte, deriving the group dispatcher
// name (run -> runRun, runner -> runRunner) from the group name.
func upperFirstASCII(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// TestHarvestRobustToNewlineLeadingUsage proves the flag-name harvest is
// immune to a usage string beginning with a newline — the exact fragility
// direct fs.VisitAll would avoid. The two-space-anchored regex captures
// both flags and adds no phantom.
func TestHarvestRobustToNewlineLeadingUsage(t *testing.T) {
	fs := flag.NewFlagSet("x", flag.ContinueOnError)
	var buf strings.Builder
	fs.SetOutput(&buf)
	fs.String("alpha", "", "\nusage that begins with a newline")
	fs.Bool("beta", false, "ordinary usage")
	fs.PrintDefaults()

	got := map[string]bool{}
	for _, m := range flagLineRE.FindAllStringSubmatch(buf.String(), -1) {
		got[m[1]] = true
	}
	if !got["alpha"] || !got["beta"] {
		t.Errorf("harvest missed a flag: %v", got)
	}
	if len(got) != 2 {
		t.Errorf("harvest produced phantom flags: %v", got)
	}
}

// --- plan revise: the revision-base elision notice (#3442) ---------------

// reviseElidedRawResp is the revise 200 body for a >60 KB prior plan: the
// Stage fields at the top level plus a digest-mode revision_base.
func reviseElidedRawResp(planStageID, runID uuid.UUID, mode string) string {
	return fmt.Sprintf(
		`{"id":%q,"run_id":%q,"sequence":1,"type":"plan","state":"pending","executor":{"kind":"agent","ref":"claude-code"},`+
			`"revision_base":{"original_bytes":63761,"cap_bytes":60000,"elided":true,"mode":%q,"rendered_bytes":41000,"elided_bytes":22761,`+
			`"elisions":[{"field":"summary","bytes_shown":2000,"bytes_dropped":3073}],"unrendered_keys":["generated_by"]}}`,
		planStageID, runID, mode)
}

func TestPlanRevise_ElidedBase_TextNoticeOnStderr(t *testing.T) {
	// #3442: an elided revision_base prints a stderr notice BEFORE the
	// normal stage echo; exit stays 0 (the revise succeeded).
	fb, srv := newFakeBackend(t)
	withBackend(t, srv)
	runID := uuid.New()
	stages := planApproveStages(runID, "awaiting_approval")
	planStageID := stages[0].ID
	fb.stagesForRun[runID] = stages
	fb.reviseRawResp = reviseElidedRawResp(planStageID, runID, "digest")

	var stdout, stderr strings.Builder
	got := run([]string{"plan", "revise", "--constraint", "keep it additive", runID.String()}, &stdout, &stderr)
	if got != exitOK {
		t.Fatalf("status = %d, want exitOK (an elided base keeps exit 0): %s", got, stderr.String())
	}
	if !strings.Contains(stderr.String(), "plan revise: notice — the prior plan is 63761 bytes, over the 60000-byte revision-base cap; the re-plan agent receives a step-complete digest (41000 rendered / 22761 elided bytes), not the whole plan") {
		t.Errorf("stderr missing the elision notice: %s", stderr.String())
	}
	if !strings.Contains(stdout.String(), planStageID.String()) {
		t.Errorf("stdout missing stage echo: %s", stdout.String())
	}
}

func TestPlanRevise_CutModeBase_NoticeSaysCutNotDigest(t *testing.T) {
	// Approval condition 1 (#3442): the cut fallback gets its own sentence
	// and never claims a step-complete digest.
	fb, srv := newFakeBackend(t)
	withBackend(t, srv)
	runID := uuid.New()
	stages := planApproveStages(runID, "awaiting_approval")
	fb.stagesForRun[runID] = stages
	fb.reviseRawResp = reviseElidedRawResp(stages[0].ID, runID, "cut")

	var stderr strings.Builder
	if got := run([]string{"plan", "revise", "--constraint", "keep it additive", runID.String()}, io.Discard, &stderr); got != exitOK {
		t.Fatalf("status = %d, want exitOK: %s", got, stderr.String())
	}
	if !strings.Contains(stderr.String(), "byte-cut prefix") || !strings.Contains(stderr.String(), "NOT a digest") {
		t.Errorf("cut-mode notice lacks the cut wording: %s", stderr.String())
	}
	if strings.Contains(stderr.String(), "step-complete digest") {
		t.Errorf("cut-mode notice claims a step-complete digest: %s", stderr.String())
	}
}

func TestPlanRevise_JSONCarriesRevisionBase(t *testing.T) {
	// #3442: --output json encodes the whole ReviseResult so revision_base
	// rides along for scripts.
	fb, srv := newFakeBackend(t)
	withBackend(t, srv)
	runID := uuid.New()
	stages := planApproveStages(runID, "awaiting_approval")
	planStageID := stages[0].ID
	fb.stagesForRun[runID] = stages
	fb.reviseRawResp = reviseElidedRawResp(planStageID, runID, "digest")

	var stdout, stderr strings.Builder
	if got := run([]string{"plan", "revise", "--output", "json", "--constraint", "keep it additive", runID.String()}, &stdout, &stderr); got != exitOK {
		t.Fatalf("status = %d: %s", got, stderr.String())
	}
	if !strings.Contains(stdout.String(), `"revision_base"`) || !strings.Contains(stdout.String(), `"elided":true`) {
		t.Errorf("json output missing revision_base: %s", stdout.String())
	}
	var decoded httpclient.ReviseResult
	if err := json.NewDecoder(strings.NewReader(stdout.String())).Decode(&decoded); err != nil {
		t.Fatalf("decode json: %v\nstdout: %s", err, stdout.String())
	}
	if decoded.ID != planStageID || decoded.RevisionBase == nil || !decoded.RevisionBase.Elided || decoded.RevisionBase.Mode != "digest" {
		t.Errorf("decoded = (%s, %+v), want (%s, elided digest)", decoded.ID, decoded.RevisionBase, planStageID)
	}
}

func TestPlanRevise_WholeBase_NoNotice(t *testing.T) {
	// Control: a whole (not elided) base, and a legacy Stage-only body,
	// print NO notice.
	for _, tc := range []struct{ name, raw string }{
		{"whole base", ""},
		{"legacy stage-only body", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fb, srv := newFakeBackend(t)
			withBackend(t, srv)
			runID := uuid.New()
			stages := planApproveStages(runID, "awaiting_approval")
			fb.stagesForRun[runID] = stages
			if tc.name == "whole base" {
				fb.reviseRawResp = fmt.Sprintf(
					`{"id":%q,"run_id":%q,"sequence":1,"type":"plan","state":"pending","executor":{"kind":"agent","ref":"claude-code"},`+
						`"revision_base":{"original_bytes":18000,"cap_bytes":60000,"elided":false,"mode":"whole","rendered_bytes":18000,"elided_bytes":0}}`,
					stages[0].ID, runID)
			}
			var stdout, stderr strings.Builder
			if got := run([]string{"plan", "revise", "--constraint", "keep it additive", runID.String()}, &stdout, &stderr); got != exitOK {
				t.Fatalf("status = %d: %s", got, stderr.String())
			}
			if stderr.String() != "" {
				t.Errorf("stderr = %q, want empty for a non-elided base", stderr.String())
			}
			if !strings.Contains(stdout.String(), stages[0].ID.String()) {
				t.Errorf("stdout missing stage echo: %s", stdout.String())
			}
		})
	}
}

func TestRun_Help_ListsInbox(t *testing.T) {
	var top strings.Builder
	if run([]string{"help"}, &top, io.Discard) != exitOK {
		t.Fatal("top-level help failed")
	}
	for _, tc := range []struct {
		key   string
		parts []string
	}{
		{"inbox", []string{"change between pages", "Repeat entries are shown once", "-state"}},
		{"inbox answer", []string{"<ID> <choice>", "letter", "other --text", "done", "declined --reason", "-yes"}},
		{"inbox dismiss", []string{"<ID>", "default note", "dismissal reason", "override", "-note", "-yes"}},
	} {
		t.Run(tc.key, func(t *testing.T) {
			if !strings.Contains(top.String(), "\n  "+tc.key+"  ") {
				t.Errorf("missing %q from help", tc.key)
			}
			r := newInboxRun(t)
			t.Setenv("FISHHAWK_TOKEN", "")
			args := strings.Fields(tc.key)[1:]
			r.check(t, 0, "open", "", append(args, "--help")...)
			inboxContains(t, r.diag.String(), tc.parts...)
			if r.loads != 0 || r.refreshes != 0 {
				t.Error("help accessed credentials")
			}
		})
	}
}

// The two pages share no cursor or arrival order.
type sample = map[string]any

const (
	app        = "acme/app"
	childRun   = "11111111-1111-4111-8111-111111111111"
	parentRun  = "22222222-2222-4222-8222-222222222222"
	campaignID = "33333333-3333-4333-8333-333333333333"
	recorded   = "2026-01-02T11:00:00Z"
)

var checked = time.Date(2026, 1, 2, 11, 8, 0, 0, time.UTC)

func wirePage(t *testing.T, name string) sample {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(pkgSrcDir, "../../../testdata/wire", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return decoded(t, string(data))
}

func decoded(t *testing.T, text string) sample {
	t.Helper()
	var v sample
	if err := json.Unmarshal([]byte(text), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func encoded(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(data)
}

func emptyOverview(t *testing.T) (sample, sample) {
	a := wirePage(t, "attention_list_mixed")
	a["items"] = []any{}
	a["scanned_runs"] = 0
	w := sample{"items": []any{}, "shipped": []any{}, "checked_at": recorded, "truncated": false, "degraded": []any{}}
	return a, w
}

func decision(id string) sample {
	return sample{"id": id, "kind": "plan_gate", "priority": 1, "run_id": id, "repo": app, "title": "Visible run", "context": sample{}, "detail_path": "/runs/" + id, "since": recorded}
}

func progressItem(id, state string) sample {
	return sample{"run_id": id, "repo": app, "title": "Visible work", "step": "build", "steps_done": 0, "steps_total": 2, "state": state, "started_at": recorded, "issue_ref": "issue:42"}
}

func escalation(anchor sample) sample {
	return sample{"id": "crew_escalation:2", "kind": "crew_escalation", "priority": 11, "repo": "", "title": "Crew escalation 2", "context": sample{"crew_escalation": sample{"sent_sequence": 2, "sender_role": "planner", "age_seconds": 90, "anchor": anchor}}}
}

func captainItem(t *testing.T, index int) (sample, sample, sample) {
	if index == 1 {
		items := wirePage(t, "attention_list_mixed")["items"].([]any)
		row := items[len(items)-2].(sample)
		entry := row["context"].(sample)["captain_request"].(sample)
		return row, entry, entry
	}
	list := decoded(t, string(loadInbox(t).Responses["list"]))
	entry := list["items"].([]any)[index].(sample)
	plain := entry["request"].(sample)
	row := sample{"id": "captain_request:" + plain["id"].(string), "repo": app, "title": "Hidden request", "kind": "captain_request", "priority": 11, "since": "2025-11-01T00:00:00Z", "context": sample{"captain_request": entry}}
	return row, entry, plain
}

func requireText(t *testing.T, text string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in %.1600s", want, text)
		}
	}
}

func excludeText(t *testing.T, text string, unwanted ...string) {
	t.Helper()
	for _, bad := range unwanted {
		if strings.Contains(text, bad) {
			t.Errorf("unexpected %q in %.1600s", bad, text)
		}
	}
}

type overviewRecorder struct {
	mu   sync.Mutex
	auth map[string][]string
	url  string
}

const (
	attentionPath = "/v0/attention"
	workPath      = "/v0/work"
	// Allow for the CLI suite's 5x CI margin, still below credential refresh.
	overviewBound = 20 * time.Second
)

func overviewServer(t *testing.T, handle func(http.ResponseWriter, *http.Request, int)) *overviewRecorder {
	t.Helper()
	rec := &overviewRecorder{auth: map[string][]string{}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		rec.mu.Lock()
		n := len(rec.auth[path])
		rec.auth[path] = append(rec.auth[path], r.Header.Get("Authorization"))
		rec.mu.Unlock()
		if path == "/token" {
			if r.Method != "POST" {
				t.Error("expected refresh POST")
			}
		} else {
			want := map[string]string{attentionPath: "limit=500", workPath: "limit=200"}[path]
			if want == "" || r.Method != "GET" || r.URL.RawQuery != want {
				t.Errorf("unexpected request %s %s", r.Method, r.RequestURI)
			}
		}
		if handle == nil {
			t.Error("unexpected network request")
			return
		}
		handle(w, r, n)
	}))
	t.Cleanup(server.Close)
	rec.url = server.URL
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("FISHHAWK_BACKEND_URL", rec.url)
	t.Setenv("FISHHAWK_TOKEN", "synthetic")
	return rec
}

func serveOverview(t *testing.T, a, w sample) *overviewRecorder {
	pages := map[string]string{attentionPath: encoded(a), workPath: encoded(w)}
	return overviewServer(t, func(out http.ResponseWriter, r *http.Request, _ int) { io.WriteString(out, pages[r.URL.Path]) })
}

func (r *overviewRecorder) check(t *testing.T, n int, auth string) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, path := range []string{attentionPath, workPath} {
		if len(r.auth[path]) != n {
			t.Errorf("%s calls=%d want %d", path, len(r.auth[path]), n)
		}
		for _, got := range r.auth[path] {
			if got != auth {
				t.Error("wrong credential on", path)
			}
		}
	}
}

func countOverviewLoads(t *testing.T) *int {
	t.Setenv("FISHHAWK_TOKEN", "")
	loads := 0
	withFakeCredLoad(t, func(string) (credstore.Credential, error) {
		loads++
		return credstore.Credential{Token: "stored"}, nil
	})
	return &loads
}

func invokeOverview(t *testing.T, want int, args ...string) string {
	t.Helper()
	var out, diag strings.Builder
	code := run(args, &out, &diag)
	if code != want || diag.Len() != 0 || !strings.HasSuffix(out.String(), "\n") {
		t.Fatalf("want %d, got %d stderr=%q stdout=%.1400s", want, code, diag.String(), out.String())
	}
	return out.String()
}

func TestOverviewEndToEnd(t *testing.T) {
	old := overviewNow
	overviewNow = func() time.Time { return checked }
	t.Cleanup(func() { overviewNow = old })
	t.Run("mixed", func(t *testing.T) {
		a, w := wirePage(t, "attention_list_mixed"), wirePage(t, "work_list")
		d, _, _ := captainItem(t, 0)
		action, _, _ := captainItem(t, 2)
		a["items"] = append(a["items"].([]any), d, action)
		srv := serveOverview(t, a, w)
		long := invokeOverview(t, 0)
		short := invokeOverview(t, 0, "--short")
		raw := invokeOverview(t, 0, "--json")
		srv.check(t, 3, "Bearer synthetic")
		if !strings.HasPrefix(long, short) || strings.Count(short, "\n") != 1 || strings.Count(raw, "\n") != 1 {
			t.Fatal("bad framing")
		}
		requireText(t, short, "15 things need you. One more piece of work to check.", "Checked "+checked.Local().Format("15:04")+".")
		requireText(t, long, "DECISION acme/app D7, waiting 8 min", "ACTION acme/app A3", "fishhawk inbox", "the planner has questions", "crew escalation", "Add an export button")
		dec := json.NewDecoder(strings.NewReader(raw))
		var obj sample
		if dec.Decode(&obj) != nil || dec.Decode(&sample{}) != io.EOF || len(obj) != 13 {
			t.Fatalf("expected one object with documented keys, got %d", len(obj))
		}
		for _, key := range []string{"repo", "checked_at", "last_complete_at", "summary", "complete", "gaps", "needs_you", "to_check", "not_moving", "moving", "waiting", "shipped_24h", "next"} {
			if _, ok := obj[key]; !ok {
				t.Error("missing", key)
			}
		}
		if obj["summary"] != strings.TrimSpace(short) || obj["repo"] != nil || obj["checked_at"] != checked.Format(time.RFC3339) || obj["last_complete_at"] != obj["checked_at"] || obj["complete"] != true ||
			len(obj["gaps"].([]any)) != 0 || len(obj["to_check"].([]any)) != 1 || len(obj["not_moving"].([]any)) != 3 || obj["moving"].(sample)["total"] != float64(3) || obj["waiting"].(sample)["not_started"] != float64(1) || obj["shipped_24h"] != float64(2) {
			t.Fatal(obj)
		}
		needs := obj["needs_you"].([]any)
		if len(needs) != 15 {
			t.Fatalf("got %d decisions", len(needs))
		}
		for i, raw := range a["items"].([]any) {
			item := raw.(sample)
			got := needs[i].(sample)
			if got["id"] != strings.TrimPrefix(item["id"].(string), "captain_request:") || got["label"] == "" {
				t.Errorf("row %d out of order: %+v", i, got)
			}
		}
		if obj["next"] != "fishhawk run status "+needs[0].(sample)["run_id"].(string) {
			t.Fatal(obj["next"])
		}
		excludeText(t, raw+long+short, "Release the migration?", "Which auth backend", "recommended_default", "rendered")
	})
	t.Run("omitted", func(t *testing.T) {
		srv := serveOverview(t, wirePage(t, "attention_list"), wirePage(t, "work_list"))
		for range 2 {
			out := invokeOverview(t, 3)
			requireText(t, out, "does not show the captain's inbox", "read:audit", "Add the attention queue", "Tidy the docs")
		}
		srv.check(t, 2, "Bearer synthetic")
	})
	t.Run("split", func(t *testing.T) {
		a, w := emptyOverview(t)
		a["items"] = []any{decision(childRun)}
		w["items"] = []any{progressItem(parentRun, "needs_person")}
		srv := serveOverview(t, a, w)
		for _, mode := range []string{"", "--json", "--short"} {
			out := invokeOverview(t, 0, strings.Fields("--repo acme/app "+mode)...)
			requireText(t, out, "One thing needs you. One more piece of work to check.")
			switch mode {
			case "":
				requireText(t, out, "11111111…1111", "22222222…2222")
			case "--json":
				requireText(t, out, childRun, parentRun)
			}
		}
		srv.check(t, 3, "Bearer synthetic")
	})
	t.Run("args", func(t *testing.T) {
		srv := overviewServer(t, nil)
		loads := countOverviewLoads(t)
		for _, tc := range []struct {
			args []string
			want string
		}{
			{[]string{""}, "Usage:"}, {[]string{"--short", "extra"}, "unexpected argument"}, {[]string{"nope"}, "unknown subcommand"}, {[]string{"run"}, "subcommand required"},
			{[]string{"--wrong"}, "flag provided but not defined"}, {[]string{"--repo"}, "flag needs an argument"}, {[]string{"--timeout=bad"}, "invalid value"}, {[]string{"--timeout=0"}, "positive"}, {[]string{"--timeout=-1s"}, "positive"},
			{[]string{"--repo="}, "owner/name"}, {[]string{"--repo", "bad"}, "owner/name"}, {[]string{"--repo", "--help"}, "owner/name"}, {[]string{"--json", "--short"}, "choose either"},
		} {
			t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
				var out, diag strings.Builder
				if code := run(tc.args, &out, &diag); code != 2 || out.Len() != 0 || *loads != 0 {
					t.Fatalf("args=%q code=%d out=%q loads=%d", tc.args, code, out.String(), *loads)
				}
				requireText(t, diag.String(), tc.want)
				srv.check(t, 0, "")
			})
		}
	})
	t.Run("reads", testOverviewReads)
	t.Run("concurrency", testOverviewConcurrency)
	t.Run("credentials", testOverviewCredentials)
}

func testOverviewReads(t *testing.T) {
	for _, source := range []string{"attention", "work"} {
		for _, failure := range []string{"transport", "timeout", "500", "503", "body", "json", "null", "object"} {
			for _, known := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/known=%v", source, failure, known), func(t *testing.T) {
					a, w := emptyOverview(t)
					if known {
						a["items"] = []any{decision(childRun)}
						w["items"] = []any{progressItem(parentRun, "needs_person")}
					}
					srv := overviewServer(t, func(out http.ResponseWriter, r *http.Request, _ int) {
						if r.URL.Path != "/v0/"+source {
							// On a reused connection net/http can retry the aborted GET.
							out.Header().Set("Connection", "close")
							if source == "attention" {
								io.WriteString(out, encoded(w))
							} else {
								io.WriteString(out, encoded(a))
							}
							return
						}
						switch failure {
						case "transport":
							panic(http.ErrAbortHandler)
						case "timeout":
							<-r.Context().Done()
						case "500", "503":
							status, _ := strconv.Atoi(failure)
							http.Error(out, "PRIVATE", status)
						case "body":
							out.Header().Set("Content-Length", "100")
							io.WriteString(out, "PRIVATE")
						case "json":
							io.WriteString(out, "{PRIVATE")
						case "null":
							io.WriteString(out, "null")
						case "object":
							io.WriteString(out, "{}")
						}
					})
					raw := invokeOverview(t, 3, "--json", "--timeout=500ms")
					srv.check(t, 1, "Bearer synthetic")
					obj := decoded(t, raw)
					gaps := obj["gaps"].([]any)
					reason := "read_failed"
					switch failure {
					case "transport":
						reason = "unreachable"
					case "timeout":
						reason = "timeout"
					case "object":
						reason = "invalid_items"
					}
					if obj["complete"] != false || obj["last_complete_at"] != nil || len(gaps) == 0 || gaps[0].(sample)["source"] != source || gaps[0].(sample)["reason"] != reason {
						t.Fatal(raw)
					}
					summary := obj["summary"].(string)
					excludeText(t, raw, "PRIVATE", "synthetic", "Nothing needs you.")
					requireText(t, strings.ToLower(summary), map[string]string{"attention": "decisions", "work": "work"}[source])
					requireText(t, summary, gaps[0].(sample)["remedy"].(string))
					if failure == "timeout" {
						requireText(t, summary, "timed out", "--timeout")
					}
					if source == "work" && (obj["moving"] != nil || obj["shipped_24h"] != nil) {
						t.Error("invented work totals")
					}
					if !known {
						requireText(t, summary, "Can't tell whether anything needs you.")
					} else if source == "attention" {
						requireText(t, summary, "One piece of work may need you.")
						requireText(t, raw, "Visible work")
						excludeText(t, raw, "Visible run")
					} else {
						requireText(t, summary, "One thing needs you.")
						requireText(t, raw, "Visible run")
						excludeText(t, raw, "Visible work")
					}
				})
			}
		}
	}
}

func testOverviewConcurrency(t *testing.T) {
	t.Setenv("FISHHAWK_TOKEN", "synthetic")
	fs, o := overviewFlags(io.Discard)
	if fs.Lookup("timeout").DefValue != "10s" || newClient(o.commonFlags).HTTP.Timeout != 10*time.Second || newClient(bindCommonFlags(flag.NewFlagSet("named", flag.ContinueOnError))).HTTP.Timeout != 60*time.Second {
		t.Error("check defaults in cli/README.md and generated CLI reference")
	}
	if fs.Parse([]string{"--timeout=123ms"}) != nil || newClient(o.commonFlags).HTTP.Timeout != 123*time.Millisecond {
		t.Error("timeout override ignored")
	}
	for _, slow := range []string{attentionPath, workPath} {
		t.Run(slow, func(t *testing.T) {
			a, w := emptyOverview(t)
			a["items"] = []any{decision(childRun)}
			w["items"] = []any{progressItem(parentRun, "needs_person")}
			both := make(chan struct{})
			var arrived atomic.Int32
			srv := overviewServer(t, func(out http.ResponseWriter, r *http.Request, _ int) {
				if arrived.Add(1) == 2 {
					close(both)
				}
				select {
				case <-both:
				case <-r.Context().Done():
					t.Error("timed out before sibling arrived")
					return
				}
				if r.URL.Path == slow {
					<-r.Context().Done()
					return
				}
				if slow == workPath {
					io.WriteString(out, encoded(a))
				} else {
					io.WriteString(out, encoded(w))
				}
			})
			start := time.Now()
			out := invokeOverview(t, 3, "--timeout=1500ms")
			if time.Since(start) > 2800*time.Millisecond {
				t.Error("serialized waits")
			}
			srv.check(t, 1, "Bearer synthetic")
			requireText(t, out, "timed out", map[string]string{attentionPath: "Visible work", workPath: "Visible run"}[slow])
		})
	}
}

func testOverviewCredentials(t *testing.T) {
	for _, kind := range []string{"unreachable", "401", "403", "expired", "failed_refresh", "rotate", "explicit", "anonymous"} {
		t.Run(kind, func(t *testing.T) {
			a, w := emptyOverview(t)
			srv := overviewServer(t, func(out http.ResponseWriter, r *http.Request, _ int) {
				switch kind {
				case "unreachable":
					panic(http.ErrAbortHandler)
				case "401", "403":
					code, _ := strconv.Atoi(kind)
					http.Error(out, `{"error":{"code":"insufficient_scope","message":"PRIVATE"}}`, code)
				default:
					if r.URL.Path == attentionPath {
						io.WriteString(out, encoded(a))
					} else {
						io.WriteString(out, encoded(w))
					}
				}
			})
			t.Setenv("FISHHAWK_TOKEN", "")
			loads, refreshes := 0, 0
			withFakeCredLoad(t, func(string) (credstore.Credential, error) {
				loads++
				if kind == "anonymous" {
					return credstore.Credential{}, credstore.ErrNotFound
				}
				if kind == "expired" {
					past := time.Now().Add(-time.Hour)
					return credstore.Credential{Token: "PRIVATE", ExpiresAt: &past}, nil
				}
				return cliExpiringRefreshable(srv.url + "/token"), nil
			})
			withFakeCredRefresh(t, func(string) (credstore.Credential, error) {
				refreshes++
				if kind == "failed_refresh" {
					return credstore.Credential{}, errors.New("PRIVATE")
				}
				return credstore.Credential{Token: "ROTATED"}, nil
			})
			status, calls, auth, wantLoads, wantRefresh := 3, 1, "Bearer ROTATED", 1, 1
			var args []string
			switch kind {
			case "expired":
				calls, wantRefresh = 0, 0
			case "failed_refresh":
				calls = 0
			case "anonymous":
				status, auth, wantRefresh = 0, "", 0
			case "explicit":
				status, auth, wantLoads, wantRefresh = 0, "Bearer FLAG", 0, 0
				t.Setenv("FISHHAWK_TOKEN", "ENV")
				args = []string{"--token", "FLAG"}
			case "rotate":
				status = 0
			}
			out := invokeOverview(t, status, args...)
			srv.check(t, calls, auth)
			if loads != wantLoads || refreshes != wantRefresh {
				t.Fatalf("loads=%d refreshes=%d", loads, refreshes)
			}
			excludeText(t, out, "PRIVATE", "ROTATED", "fho_stale", "fhr_seed", "FLAG", "ENV")
			if status == 3 {
				requireText(t, out, "Can't tell whether anything needs you —")
				switch kind {
				case "unreachable":
					requireText(t, out, "Fishhawk is unreachable for decisions and work, so check FISHHAWK_BACKEND_URL or start fishhawkd.")
				case "403":
					requireText(t, out, "credential with read:audit")
				default:
					requireText(t, out, "rejected the sign-in", "fishhawk token login")
				}
			}
		})
	}
}

func TestOverviewExitCodeReference(t *testing.T) {
	readme, err := os.ReadFile(filepath.Join(pkgSrcDir, "../../README.md"))
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"cli/README.md": string(readme), "generated CLI reference": docgen.RenderCLI()} {
		t.Run(name, func(t *testing.T) {
			_, section, found := strings.Cut(text, "## Overview\n")
			root, _, ok := strings.Cut(section, "\n##")
			if !found || !ok {
				t.Fatal("missing root section")
			}
			_, codes, ok := strings.Cut(root, "Root exit codes\n")
			if !ok {
				t.Fatal("missing root exit guidance")
			}
			rootCodes, watch, ok := strings.Cut(codes, "For `fishhawk run watch` only, ")
			if !ok {
				t.Fatal("missing run watch contrast")
			}
			for _, tc := range []struct {
				code    int
				meaning string
			}{
				{exitOK, "complete"}, {exitFailure, "output failure"}, {exitUsage, "usage error"}, {exitOverviewIncomplete, "incomplete answer"},
			} {
				re := regexp.MustCompile(fmt.Sprintf("(?m)^- `%d` %s(,|$)", tc.code, tc.meaning))
				if !re.MatchString(rootCodes) {
					t.Errorf("update cli/README.md and generated CLI reference for %d %s", tc.code, tc.meaning)
				}
			}
			requireText(t, watch, fmt.Sprintf("`%d` means `amendment_pending`", exitWatchAmendmentPending), fmt.Sprintf("`%d` means timeout.", exitWatchTimeout))
			requireText(t, root, "Row `title`", "not checked by Fishhawk", "10s", "60s", "read:audit", "fishhawk help")
		})
	}
}
