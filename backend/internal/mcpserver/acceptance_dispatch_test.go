package mcpserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
)

const specDispatchRepo = "Acme/Widgets"

// Shared by the interactive dispatch suites. The stage and checkout helpers
// live with the resolver and checkout tests. queuedSpawnLog records detached
// launches without opening a log file or running a host runner.
func seedSpecDispatch(t *testing.T, verdict string) (*fakeBackend, *httptest.Server, RunStageInput, *int64) {
	t.Helper()
	fb, srv := newFakeBackend(t)
	runID, stageID := uuid.New(), uuid.NewString()
	fb.getRunByID[runID] = Run{ID: runID.String(), Repo: specDispatchRepo, RunnerKind: "local", State: "running"}
	st := specProvisionStage(verdict)
	st.ID, st.RunID, st.State, st.Sequence = stageID, runID.String(), "awaiting_host_dispatch", 2
	seedStages(fb, runID, Stage{ID: uuid.NewString(), RunID: runID.String(), Type: "implement", State: "succeeded", Sequence: 1}, st)
	host, hits := countingHealthz(t, probeExpectedSHA)
	fb.admissionNeedsTarget = true
	fb.admissionExpectedHeadSHA = probeExpectedSHA
	fb.admissionTargetHosts = []string{host}
	return fb, srv, RunStageInput{RunID: runID.String(), StageID: stageID, Stage: "acceptance", Workflow: "feature_change"}, hits
}

func TestSpecProvisionDirectorySelection(t *testing.T) {
	t.Setenv(specProvisionersEnv, "1")
	dir := specProvisionCheckout(t, specDispatchRepo)
	other := specProvisionCheckout(t, specDispatchRepo)
	link := filepath.Join(dir, "escape")
	if err := os.Symlink(other, link); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{
		"explicit", "inherited", "conflict", "relative", "outside", "symlink", "inherited_outside",
		"unreadable", "ordinary", "stdio_unreadable", "http", "child", "redacted_child",
		"nonlocal", "wrong_id", "wrong_kind", "ambiguous", "explicit_id", "terminal", "in_flight",
		"no_verdict", "stage_read_error", "drive", "drive_earlier", "drive_park", "drive_derived",
		"drive_unreadable", "drive_rebound", "drive_stage_error", "drive_nonlocal", "drive_terminal",
		"off", "denied",
	} {
		t.Run(name, func(t *testing.T) {
			fb, srv, in, _ := seedSpecDispatch(t, "enabled")
			r := newResolver(srv, nil)
			r.httpTransport, r.allowedRoots = true, []string{dir}
			cwd := 0
			r.getwd = func() (string, error) { cwd++; return dir, nil }
			id := uuid.MustParse(in.RunID)
			run := fb.getRunByID[id]
			stages := fb.stagesByRun[id]
			drive := strings.HasPrefix(name, "drive")
			var wantSource, wantCode, wantError string
			switch name {
			case "explicit":
				in.WorkingDir, wantSource = dir, "explicit"
			case "inherited":
				run.WorkingDir, wantSource = dir, "inherited"
			case "conflict":
				r.allowedRoots = append(r.allowedRoots, other)
				in.WorkingDir, run.WorkingDir, wantError = other, dir, "conflict"
			case "relative":
				in.WorkingDir, wantError = "relative", "absolute"
			case "outside":
				in.WorkingDir, wantError = other, "path_outside_allowed_roots"
			case "symlink":
				in.WorkingDir, wantError = link, "path_outside_allowed_roots"
			case "inherited_outside":
				run.WorkingDir, wantError = other, "path_outside_allowed_roots"
			case "unreadable":
				fb.getStatus, wantError = 500, "cannot read run"
			case "ordinary", "stdio_unreadable":
				r.httpTransport, wantSource = false, "implicit"
				if name == "stdio_unreadable" {
					fb.getStatus = 500
				}
			case "child", "redacted_child":
				r.httpTransport, wantCode = false, specProvisionCheckoutMismatch
				if name == "child" {
					parent := uuid.NewString()
					run.DecomposedFrom = &parent
				} else {
					run.DecomposedFromRedacted = true
				}
			case "http", "drive":
				wantCode = specProvisionCheckoutMismatch
			case "nonlocal":
				run.RunnerKind = "github_actions"
			case "wrong_id":
				in.StageID = uuid.NewString()
			case "wrong_kind":
				in.Stage, in.StageID = "implement", stages[0].ID
			case "ambiguous", "explicit_id":
				extra := stages[1]
				extra.ID = uuid.NewString()
				fb.stagesByRun[id] = append(stages, extra)
				if name == "ambiguous" {
					in.StageID = ""
				} else {
					wantCode = specProvisionCheckoutMismatch
				}
			case "terminal":
				run.State = "failed"
			case "in_flight":
				stages[1].State = "dispatched"
			case "no_verdict":
				stages[1].AcceptanceProvisionEntitlement = ""
			case "stage_read_error", "drive_stage_error":
				fb.stagesStatus = 500
			case "drive_earlier":
				stages[0].State = "pending"
			case "drive_park", "drive_derived":
				review := Stage{ID: uuid.NewString(), Type: "review", State: "awaiting_approval", Sequence: 1}
				fb.stagesByRun[id] = append(stages, review)
				if name == "drive_derived" {
					fb.getRunExtraByID[id] = map[string]any{"derived_status": derivedAcceptancePending}
					wantCode = specProvisionCheckoutMismatch
				}
			case "off":
				t.Setenv(specProvisionersEnv, "0")
				wantCode = specProvisionCapabilityMissing
			case "denied":
				stages[1].AcceptanceProvisionEntitlement = "not_enabled"
				wantCode = specProvisionNotEnabled
			}
			fb.getRunByID[id] = run
			d, err := r.resolveDispatchDir(t.Context(), id, in.WorkingDir)
			if cwd != 0 {
				t.Fatal("resolved cwd before admission")
			}
			if wantSource != "" {
				if err != nil || d.source != wantSource || d.provided() != (wantSource != "implicit") || (d.provided() && d.path != dir) {
					t.Fatalf("directory = %+v, %v", d, err)
				}
				if got, err := d.ordinaryPath(r); err != nil || got != dir {
					t.Fatalf("ordinary path %q, %v", got, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), wantError) {
				t.Fatalf("want original directory refusal %q, got %v", wantError, err)
			}
			switch name {
			case "drive_unreadable":
				fb.getStatus = 500
			case "drive_rebound":
				run.WorkingDir = dir
			case "drive_nonlocal":
				run.RunnerKind = "gitlab_ci"
			case "drive_terminal":
				run.State = "failed"
			}
			fb.getRunByID[id] = run
			_, got := r.unboundSpecRefusal(t.Context(), id, in.Stage, in.StageID, d, drive)
			if (got == nil) != (wantCode == "") || got != nil && got.Code != wantCode {
				t.Fatalf("specialized refusal = %+v, want %q", got, wantCode)
			}
			if len(fb.admissionCalledByID)+len(fb.hostDispatchCalledByID) != 0 {
				t.Fatal("directory selection committed a POST")
			}
		})
	}
}

// The allowed root must survive replacement of the checkout by a symlink.
// A separate TempDir for the redirect target then lies outside that root.
func queuedSpecCheckout(t *testing.T, r *runResolver, dir string) string {
	t.Helper()
	root := t.TempDir()
	checkout := filepath.Join(root, "checkout")
	if err := os.Rename(dir, checkout); err != nil {
		t.Fatal(err)
	}
	r.httpTransport, r.allowedRoots = true, []string{root}
	return checkout
}

func forbidCheckoutGit(t *testing.T) {
	t.Helper()
	old := checkoutGit
	t.Cleanup(func() { checkoutGit = old })
	checkoutGit = func(context.Context, string, ...string) (string, error) {
		t.Error("unexpected checkout Git call")
		return "", os.ErrPermission
	}
}

func TestQueuedSpecTargetFacts(t *testing.T) {
	dir := specProvisionCheckout(t, specDispatchRepo)
	st := specProvisionStage("enabled")
	st.ID = uuid.NewString()
	id := uuid.New()
	fb, srv := newFakeBackend(t)
	seedStages(fb, id, st)
	r := newResolver(srv, nil)
	env := []string{specProvisionersEnv + "=1"}
	if err := r.recheckQueuedSpec(id, Stage{Type: "plan"}, "", "", nil, nil); err != nil {
		t.Fatalf("ordinary queue unexpectedly requires provisioning: %v", err)
	}
	adm := &AcceptanceAdmissionResult{NeedsTarget: true, TargetHosts: []string{" "}, ExpectedHeadSHA: probeExpectedSHA}
	facts := queuedTargetFacts(adm)
	adm.TargetHosts[0] = "now-valid"
	adm.NeedsTarget = false
	err := r.recheckQueuedSpec(id, st, specDispatchRepo, dir, facts, env)
	if err == nil || !strings.HasPrefix(err.Error(), "acceptance_target_unverifiable:") {
		t.Fatalf("lost original host refusal: %v", err)
	}
	if err := r.recheckQueuedSpec(id, st, specDispatchRepo, dir, nil, env); err != nil {
		t.Fatal(err)
	}
}

// Fail only the POST, after all guards have run. A later stage read still
// reaches the fixture. A connection error must never become a launch grant.
func failSpecAdmission(r *runResolver, after func()) {
	r.api.http.Transport = crTransport(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/acceptance-admission") {
			after()
			return nil, syscall.ECONNREFUSED
		}
		return http.DefaultTransport.RoundTrip(req)
	})
}

// Failure or omission on the extra read leaves the old resolver in charge.
// A verdict for another ID cannot select the spec path for this launch.
func TestAcceptanceDispatchRefresh(t *testing.T) {
	for _, name := range []string{"absent", "failed", "another_id", "wrong_kind", "known", "transport", "same_id", "lost_pending", "lost_dispatched"} {
		t.Run(name, func(t *testing.T) {
			fb, srv, in, _ := seedSpecDispatch(t, "")
			id, sid := uuid.MustParse(in.RunID), uuid.MustParse(in.StageID)
			selected := fb.stagesByRun[id][1]
			selected.AcceptanceProvisioner = "sandbox"
			selected.Executor = StageExecutor{Kind: "agent", Ref: "codex"}
			fresh := &fb.stagesByRun[id][1]
			fresh.AcceptanceProvisionEntitlement = "not_enabled"
			expected, reads := "", 1
			switch name {
			case "absent":
				fresh.AcceptanceProvisionEntitlement = ""
			case "failed":
				fb.stagesStatus = 500
			case "another_id":
				fresh.ID = uuid.NewString()
			case "wrong_kind":
				fresh.Type = "implement"
			case "known":
				selected.AcceptanceProvisionEntitlement = "enabled"
				expected, reads = "enabled", 0
			case "lost_pending", "lost_dispatched":
				selected.AcceptanceProvisionEntitlement = "enabled"
				fresh.AcceptanceProvisionEntitlement = ""
				fresh.State = strings.TrimPrefix(name, "lost_")
				fb.admissionStatus = http.StatusInternalServerError
				expected = "enabled"
			case "transport":
				selected.AcceptanceProvisionEntitlement = "enabled"
				fb.admissionStatus = http.StatusInternalServerError
				expected = "not_enabled"
			case "same_id":
				expected = "not_enabled"
			}
			r := newResolver(srv, nil)
			r.api.http.Transport = crTransport(func(req *http.Request) (*http.Response, error) {
				if strings.HasSuffix(req.URL.Path, "/stages") {
					if end, ok := req.Context().Deadline(); !ok || time.Until(end) > 5*time.Second {
						t.Error("fresh read exceeds the five-second bound")
					}
				}
				return http.DefaultTransport.RoundTrip(req)
			})
			got, adm, warning, err := r.admitAcceptance(t.Context(), id, sid, selected)
			transport := name == "transport" || strings.HasPrefix(name, "lost_")
			if err != nil || (adm == nil) != transport || (warning != "") != transport || got.AcceptanceProvisionEntitlement != expected ||
				got.Executor != selected.Executor || got.AcceptanceProvisioner != selected.AcceptanceProvisioner ||
				fb.stagesCalledByID[id] != reads || fb.admissionCalledByID[sid] != 1 {
				t.Fatalf("verdict %q, stage reads %d, admission %v, warning %q, err %v", got.AcceptanceProvisionEntitlement, fb.stagesCalledByID[id], adm, warning, err)
			}
		})
	}
}
