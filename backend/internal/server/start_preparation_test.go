package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pglock"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
	"github.com/kuhlman-labs/fishhawk/backend/internal/workmgmt"
)

// Count actual forge requests, including any attempted second read.
type startTransport struct {
	http.RoundTripper
	checks, installation, issues atomic.Int32
}

func (c *startTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	switch {
	case r.URL.Path == "/repos/x/y":
		c.checks.Add(1)
	case strings.HasSuffix(r.URL.Path, "/installation"):
		c.installation.Add(1)
	case strings.Contains(r.URL.Path, "/issues/"):
		c.issues.Add(1)
	}
	return c.RoundTripper.RoundTrip(r)
}

func TestStartPreparation(t *testing.T) {
	for _, name := range []string{"inline", "fetched", "gitlab", "no-spec", "uninstalled", "unknown-workflow", "model-warning", "missing-charter", "checks-failure", "base-failure", "explicit-drive", "campaign", "override", "deploy"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			repo := newDriveStageRepo()
			au := newAuditFake()
			sc := &dbcSeam{baseRef: "trunk", commits: dbcHappyCommits()}
			if name == "base-failure" {
				sc.baseRefErr = errors.New("ref unavailable")
			}
			s, log := newDBCServer(t, sc)
			s.cfg.RunRepo, s.cfg.AuditRepo = repo, au
			s.cfg.Orchestrator = &orchestrator.Orchestrator{Runs: repo}
			req := createRunRequest{Repo: "x/y", WorkflowID: "feature_change", TriggerSource: "github_issue", WorkflowSHA: "abc", WorkflowSpec: nonGroomingSpecYAML,
				IssueContext: &issueContextPayload{Number: 7, Labels: []string{"feature"}, Comments: []issueCommentPayload{{Author: "author", Body: "hello", CreatedAt: "today"}}}}
			cfg := ghCfg{}
			if name == "checks-failure" {
				cfg.repoStatus = 403
			}
			if name == "uninstalled" {
				cfg.installStatus = 404
			}
			s.cfg.GitHub = newRequiredChecksGitHub(t, cfg)
			registry := &fakeGitLabInstallations{found: true, inst: account.GitLabInstallation{InstallationRef: "gitlab:7"}}
			var gh *fakeGitHubForRuns
			switch name {
			case "fetched", "campaign":
				gh = newFakeGitHubForRuns(req.WorkflowSpec)
				s.cfg.GitHub = newServerWithGitHub(t, repo, gh.server(t)).cfg.GitHub
				req.WorkflowSpec = ""
			case "gitlab":
				req.Forge = "gitlab"
				req.RunnerKind = "local"
				s.cfg.GitLabInstallations = registry
			case "no-spec":
				req.WorkflowSpec = ""
				s.cfg.GitHub = nil
			case "unknown-workflow":
				req.WorkflowID = "missing"
			case "model-warning":
				req.WorkflowID = "trivial"
				req.WorkflowSpec = modelValiditySpecYAML("test-model")
			case "missing-charter":
				req.WorkflowSpec = groomingSpecYAML
				req.WorkflowID = groomGuardWorkflow
			case "explicit-drive", "deploy":
				req.WorkflowSpec = releaseSpecYAML
				req.WorkflowID = "release"
				if name == "explicit-drive" {
					off := false
					req.Drive = &off
				}
			case "override":
				req.WorkflowSpec = appliesToSpec(labelsGuard)
				req.WorkflowID = "guarded"
				req.AppliesToOverride = true
				req.AppliesToOverrideReason = "allow"
			}
			transport := &startTransport{RoundTripper: http.DefaultTransport}
			if s.cfg.GitHub != nil {
				s.cfg.GitHub.HTTP.Transport = transport
			}
			var loads int
			prev := conventionsLoader
			t.Cleanup(func() { conventionsLoader = prev })
			conventionsLoader = func(context.Context, string) (workmgmt.Conventions, error) {
				loads++
				return workmgmt.Conventions{}, nil
			}
			if name == "campaign" {
				_, err := startCampaignRun(t, s, "feature_change")
				if err != nil || transport.issues.Load() != 1 || transport.checks.Load() != 1 || sc.baseRefCalls != 1 || !bytes.Equal(repo.lastCreateRunParams.WorkflowSpec, []byte(nonGroomingSpecYAML)) {
					t.Fatalf("campaign err=%v issue=%d checks=%d base=%d", err, transport.issues.Load(), transport.checks.Load(), sc.baseRefCalls)
				}
				return
			}
			prepared, f := s.prepareStart(ctx, &req)
			if name == "unknown-workflow" {
				if f == nil || f.status != 400 || f.details["field"] != "workflow_id" || prepared != nil || sc.baseRefCalls != 0 {
					t.Fatalf("unknown workflow: %+v", f)
				}
				return
			}
			if f != nil {
				t.Fatalf("preparation: %+v", f)
			}
			p := prepared.triggerParams(&req, "key")
			row := s.prepareStartRow(ctx, p, run.CreateRunParams{})
			if p.IdempotencyKey == nil || *p.IdempotencyKey != "key" || p.IssueContext == nil || len(p.IssueContext.Comments) != 1 || p.IssueContext.Comments[0].Body != "hello" || strings.Join(p.IssueContext.Labels, ",") != "feature" {
				t.Fatalf("trigger data: %+v", p)
			}
			if row.RequiresCharter == nil || *row.RequiresCharter != (name == "missing-charter") || row.Drive != (name == "deploy") {
				t.Fatalf("charter=%v drive=%v", row.RequiresCharter, row.Drive)
			}
			expected := req.WorkflowSpec
			if name == "fetched" {
				expected = nonGroomingSpecYAML
				gh.mu.Lock()
				calls := gh.specCalls
				gh.mu.Unlock()
				if calls != 1 {
					t.Fatalf("spec fetches=%d", calls)
				}
			}
			if string(row.WorkflowSpec) != expected || p.HaveStageDefs != (name != "no-spec") || row.MaxRetriesSnapshot != p.MaxRetriesSnapshot || p.HaveStageDefs && row.MaxRetriesSnapshot != spec.DefaultMaxRetries {
				t.Fatalf("cached input=%q retries=%d", row.WorkflowSpec, row.MaxRetriesSnapshot)
			}
			if sc.baseRefCalls != 1 || name == "base-failure" && row.DocumentBaseCommit != nil || name != "base-failure" && (sc.commits.callCount() != 1 || row.DocumentBaseCommit == nil || *row.DocumentBaseCommit != dbcHeadLower) {
				t.Fatalf("base reads=%d commit=%v", sc.baseRefCalls, row.DocumentBaseCommit)
			}
			wantID := int64(42)
			if name == "fetched" {
				wantID = 12345
			}
			if checksID := p.InstallationID; checksID != nil && *checksID != wantID {
				t.Fatalf("installation id=%d", *checksID)
			}
			if name == "gitlab" && (registry.projectCalls != 1 || p.InstallationRef == nil || *p.InstallationRef != "gitlab:7") {
				t.Fatalf("GitLab: %+v", p)
			}
			if name == "model-warning" && !strings.Contains(log.String(), "workflow model unverifiable") {
				t.Fatalf("warning missing: %s", log)
			}
			inst, checks := int32(1), int32(1)
			if name == "gitlab" || name == "no-spec" {
				inst = 0
				checks = 0
			}
			if name == "uninstalled" {
				checks = 0
			}
			if transport.installation.Load() != inst || transport.checks.Load() != checks || (p.InstallationID != nil) != (checks == 1) {
				t.Fatalf("installation=%d checks=%d id=%v", transport.installation.Load(), transport.checks.Load(), p.InstallationID)
			}
			empty := checks == 1 && name != "checks-failure" && name != "fetched"
			if (row.RequiredChecksSnapshot != nil) != empty || empty && len(row.RequiredChecksSnapshot.Contexts) != 0 {
				t.Fatalf("checks=%+v want authoritative empty=%t", row.RequiredChecksSnapshot, empty)
			}
			if loads != 0 || len(au.globalAppended)+len(au.appended)+len(repo.runs)+repo.getRunCalls != 0 {
				t.Fatalf("early effect: loads=%d global=%v run=%v rows=%d reads=%d", loads, au.globalAppended, au.appended, len(repo.runs), repo.getRunCalls)
			}
			switch name {
			case "override", "missing-charter", "deploy":
				raw, err := json.Marshal(req)
				if err != nil {
					t.Fatal(err)
				}
				w := httptest.NewRecorder()
				s.handleCreateRun(w, withAuth(httptest.NewRequest("POST", "/v0/runs", bytes.NewReader(raw))))
				if name == "missing-charter" {
					if w.Code != 422 || loads != 1 || countGlobalAudits(au, "run_rejected_missing_charter") != 1 || len(repo.runs) != 0 {
						t.Fatalf("charter: %s loads=%d", w.Body, loads)
					}
				} else if w.Code != 201 || name == "override" && countGlobalAudits(au, "run_admitted_applies_to_override") != 1 || name == "deploy" && repo.getRunCalls == 0 {
					t.Fatalf("expected public effect: %d %s", w.Code, w.Body)
				}
			}
		})
	}
}

func TestStartPreparationErrors(t *testing.T) {
	for _, tc := range []struct {
		name                            string
		status, installCalls, specCalls int
		code, message                   string
	}{
		{"invalid-repo", 400, 0, 0, "validation_failed", "repo must be in owner/name format"},
		{"resolve", 500, 1, 0, "internal_error", "could not resolve installation for repo"},
		{"uninstalled", 422, 1, 0, "repo_not_installed", "GitHub App is not installed on the target repository"},
		{"fetch", 500, 1, 1, "internal_error", "could not fetch workflow spec from repo"},
		{"malformed", 422, 1, 1, "spec_not_found", "fetched workflow spec failed to parse"},
		{"unknown", 422, 1, 1, "spec_not_found", "workflow_id not defined in fetched workflow spec"},
		{"empty-stages", 422, 1, 1, "spec_not_found", "fetched workflow spec failed to parse"},
		{"inline-empty", 400, 1, 0, "validation_failed", "workflow_spec failed to parse"},
		{"inline-resolve", 201, 1, 0, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := createRunRequest{Repo: "x/y", WorkflowID: "feature_change", WorkflowSHA: "abc", TriggerSource: "cli"}
			const empty = "version: \"2\"\nworkflows:\n  feature_change:\n    stages: []\n"
			gh := newFakeGitHubForRuns(nonGroomingSpecYAML)
			switch tc.name {
			case "invalid-repo":
				req.Repo = "invalid"
			case "resolve":
				gh.installationStatus = 403
			case "uninstalled":
				gh.installationStatus = 404
			case "fetch":
				gh.specStatus = 403
			case "malformed":
				gh = newFakeGitHubForRuns("[")
			case "unknown":
				req.WorkflowID = "unknown"
			case "empty-stages":
				gh = newFakeGitHubForRuns(empty)
			case "inline-empty":
				req.WorkflowSpec = empty
			case "inline-resolve":
				req.WorkflowSpec = nonGroomingSpecYAML
				gh.installationStatus = 403
			}
			s := newServerWithGitHub(t, newFakeRepo(), gh.server(t))
			got, failure := s.prepareStart(t.Context(), &req)
			if tc.status == 201 {
				if failure != nil || got.params.InstallationID != nil || !got.params.HaveStageDefs {
					t.Fatalf("inline fallback: %+v %+v", got, failure)
				}
			} else if got != nil || failure == nil || failure.status != tc.status || failure.code != tc.code || failure.message != tc.message {
				t.Fatalf("failure=%+v want %d %s", failure, tc.status, tc.message)
			}
			gh.mu.Lock()
			defer gh.mu.Unlock()
			if gh.installationCalls != tc.installCalls || gh.specCalls != tc.specCalls {
				t.Fatalf("installation=%d fetch=%d", gh.installationCalls, gh.specCalls)
			}
		})
	}
}

func TestStartCampaignChecksCharterBeforeHydration(t *testing.T) {
	s, repo, au := newCharterCampaignServer(t, groomingSpecYAML)
	transport := &startTransport{RoundTripper: http.DefaultTransport}
	s.cfg.GitHub.HTTP.Transport = transport
	stubConventions(t, conventionsWithoutCharter(t), nil)
	if _, err := startCampaignRun(t, s, groomGuardWorkflow); !errors.Is(err, errCharterRequired) || transport.issues.Load() != 0 || transport.checks.Load() != 0 || len(repo.runs) != 0 || countGlobalAudits(au, "run_rejected_missing_charter") != 1 {
		t.Fatalf("campaign refusal=%v issue reads=%d checks=%d rows=%d", err, transport.issues.Load(), transport.checks.Load(), len(repo.runs))
	}
}

// Use separate repository views for the orchestrator and the handler.
// A failed post-initialization refresh must not change the creation snapshot.
type startFinishRepo struct {
	*driveStageRepo
	refreshErr error
	refreshes  int
	inserts    int
}

func (r *startFinishRepo) CreateRun(ctx context.Context, p run.CreateRunParams) (*run.Run, error) {
	r.inserts++
	row, err := r.driveStageRepo.CreateRun(ctx, p)
	if err != nil {
		return nil, err
	}
	snap := *row
	return &snap, nil
}
func (r *startFinishRepo) GetRun(ctx context.Context, id uuid.UUID) (*run.Run, error) {
	r.refreshes++
	if r.refreshErr != nil {
		return nil, r.refreshErr
	}
	return r.driveStageRepo.GetRun(ctx, id)
}

func TestStartCompletion(t *testing.T) {
	for _, name := range []string{"insert-error", "stage-error", "deploy", "advance-error", "review", "refresh-error", "plan-first", "no-stages", "board", "permissions", "permission-error", "campaign"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			repo := &startFinishRepo{driveStageRepo: newDriveStageRepo()}
			au := &startAuditSpy{auditFake: newAuditFake()}
			s := New(Config{RunRepo: repo, AuditRepo: au, Orchestrator: &orchestrator.Orchestrator{Runs: repo.driveStageRepo}})
			fp := &fakeTransitionProvider{}
			registerTransitionProvider(t, fp)
			stubConventions(t, workmgmt.Default(), nil)
			doc, id := nonGroomingSpecYAML, "feature_change"
			fault := errors.New("local fault")
			switch name {
			case "deploy", "advance-error":
				doc, id = releaseSpecYAML, "release"
				if name == "advance-error" {
					repo.transitionErr = fault
				}
			case "review", "refresh-error":
				doc, id = outsideReviewSpec, "outside_review"
				if name == "refresh-error" {
					repo.refreshErr = fault
				}
			case "permissions", "permission-error", "campaign", "board", "stage-error", "insert-error":
				doc = declaredPermissionsV2SpecYAML
				if name == "insert-error" {
					repo.createErr = fault
				}
				if name == "stage-error" {
					repo.createStageErr = fault
				}
				if name == "permission-error" {
					au.appendErrCategory = "stage_permissions_declared"
				}
			case "no-stages":
				doc = ""
			}
			var wf spec.Workflow
			if doc != "" {
				wf = mustParseWorkflow(t, doc, id)
			}
			p := CreateRunForTriggerParams{Repo: "x/y", WorkflowID: id, WorkflowSHA: "abc", TriggerSource: run.TriggerCLI, HaveStageDefs: doc != "", WorkflowDef: wf, WorkflowSpec: []byte(doc)}
			if name == "board" || name == "stage-error" || name == "insert-error" {
				ref := "issue:42"
				p.TriggerRef = &ref
			}
			if name == "campaign" {
				gh := newFakeGitHubForRuns(doc)
				s.cfg.GitHub = newServerWithGitHub(t, repo, gh.server(t)).cfg.GitHub
				row, err := startCampaignRun(t, s, id)
				if err != nil || repo.inserts != 1 || len(repo.stagesFor(row.ID)) != 2 || len(fp.calls()) != 1 || countRunScopedAppends(au.auditFake, row.ID, "stage_permissions_declared") != 1 {
					t.Fatalf("campaign: %v inserts=%d board=%v audits=%v", err, repo.inserts, fp.calls(), au.runCalls)
				}
				return
			}
			params := s.prepareStartRow(ctx, p, run.CreateRunParams{Repo: p.Repo, WorkflowID: id, WorkflowSHA: "abc", TriggerSource: p.TriggerSource, TriggerRef: p.TriggerRef})
			row, err := insertStart(ctx, repo, params)
			if repo.inserts != 1 || len(repo.stagesByRun)+repo.getRunCalls+len(fp.calls())+len(au.runCalls) != 0 {
				t.Fatalf("insert crossed finish boundary: inserts=%d stages=%v reads=%d board=%v audit=%v", repo.inserts, repo.stagesByRun, repo.getRunCalls, fp.calls(), au.runCalls)
			}
			if name == "insert-error" {
				if !errors.Is(err, fault) || row != nil || len(repo.runs) != 0 {
					t.Fatalf("insert: row=%v err=%v", row, err)
				}
			} else {
				if err != nil || len(repo.runs) != 1 {
					t.Fatalf("insert: %v rows=%d", err, len(repo.runs))
				}
				result, finishErr := s.finishStart(ctx, row, p)
				if name == "stage-error" {
					var partial *RunStartIncompleteError
					if !errors.As(finishErr, &partial) || partial.RunID != row.ID || !errors.Is(finishErr, fault) || result != nil {
						t.Fatalf("partial result=%v err=%v", result, finishErr)
					}
				} else {
					if finishErr != nil || result.ID != row.ID {
						t.Fatalf("finish result=%v err=%v", result, finishErr)
					}
					stages := repo.stagesFor(row.ID)
					if len(stages) != len(wf.Stages) {
						t.Fatalf("stages=%d want %d", len(stages), len(wf.Stages))
					}
					for i, stage := range stages {
						if stage.Sequence != i || string(stage.Type) != string(wf.Stages[i].Type) {
							t.Fatalf("stage %d: %+v", i, stage)
						}
					}
					switch name {
					case "deploy", "advance-error":
						want := run.StageStateAwaitingDeployApproval
						if name == "advance-error" {
							want = run.StageStatePending
						}
						if repo.getRunCalls != 1 || stages[0].State != want || hasDeployInitializationEntry(t, au.auditFake) != (name == "deploy") {
							t.Fatalf("advance reads=%d state=%s records=%v", repo.getRunCalls, stages[0].State, au.runCalls)
						}
					case "review", "refresh-error":
						want := run.StateRunning
						if name == "refresh-error" {
							want = run.StatePending
						}
						if repo.refreshes != 1 || result.State != want || repo.runs[row.ID].State != run.StateRunning {
							t.Fatalf("refreshes=%d snapshot=%s stored=%s", repo.refreshes, result.State, repo.runs[row.ID].State)
						}
					default:
						if repo.getRunCalls != 0 {
							t.Fatalf("unexpected advance: reads=%d", repo.getRunCalls)
						}
					}
					if name == "board" {
						if len(fp.calls()) != 1 || fp.calls()[0].Trigger != lifecycleRunStarted || fp.calls()[0].IssueNumber != 42 {
							t.Fatalf("board=%v", fp.calls())
						}
					} else if len(fp.calls()) != 0 {
						t.Fatalf("unexpected board %v", fp.calls())
					}
					if name == "permissions" || name == "permission-error" || name == "board" {
						wantStored := 1
						if name == "permission-error" {
							wantStored = 0
						}
						if strings.Count(strings.Join(au.runCalls, ","), "stage_permissions_declared") != 1 || countRunScopedAppends(au.auditFake, row.ID, "stage_permissions_declared") != wantStored {
							t.Fatalf("permissions=%v stored=%v", au.runCalls, au.appended)
						}
					}
					return
				}
			}
			body := charterRunBody(id, doc)
			body["trigger_ref"] = "issue:42"
			w := createRunViaHandler(t, s, body)
			if w.Code != 500 || decodeEnvelope(t, w).Code != "internal_error" || strings.Contains(w.Body.String(), fault.Error()) || len(fp.calls())+len(au.runCalls)+repo.getRunCalls != 0 {
				t.Fatalf("failure %d %s board=%v audit=%v", w.Code, w.Body, fp.calls(), au.runCalls)
			}
		})
	}
}

// These are deliberately test-only. Production still supplies the pool
// repositories and never enters WithTxAttempt on a start.
type startTx struct {
	tx        pgx.Tx
	calls     []string
	globalErr error
}

func (a *startTx) ListRuns(ctx context.Context, f run.ListRunsFilter) ([]*run.Run, error) {
	a.calls = append(a.calls, "runs")
	return run.ListRunsTx(ctx, a.tx, f)
}
func (a *startTx) ListStagesForRun(ctx context.Context, id uuid.UUID) ([]*run.Stage, error) {
	a.calls = append(a.calls, "stages")
	return run.ListStagesForRunTx(ctx, a.tx, id)
}
func (a *startTx) SumWorkflowCostInRange(ctx context.Context, repo, wf string, from, to time.Time) (float64, error) {
	a.calls = append(a.calls, "cost")
	return run.SumWorkflowCostInRangeTx(ctx, a.tx, repo, wf, from, to)
}
func (a *startTx) CreateRun(ctx context.Context, p run.CreateRunParams) (*run.Run, error) {
	a.calls = append(a.calls, "insert")
	return run.CreateRunTx(ctx, a.tx, p)
}
func (a *startTx) AppendGlobalChained(ctx context.Context, p audit.GlobalChainAppendParams) (*audit.Entry, error) {
	a.calls = append(a.calls, "global")
	if a.globalErr != nil {
		return nil, a.globalErr
	}
	return audit.AppendGlobalChainedTx(ctx, a.tx, p)
}
func (a *startTx) AppendChained(ctx context.Context, p audit.ChainAppendParams) (*audit.Entry, error) {
	a.calls = append(a.calls, "run")
	return audit.AppendChainedTx(ctx, a.tx, p)
}

func TestStartAdmissionTx(t *testing.T) {
	pool := pgtest.NewPool(t)
	accountID := seedPGAccount(t, pool)
	const repo = "x/y"
	const workflow = "feature_change"
	groom := mustParseWorkflow(t, groomingSpecYAML, groomGuardWorkflow)
	budgets := mustParseWorkflow(t, blockingBudgetSpec(5), workflow).Budgets
	parsed, err := spec.ParseBytes([]byte(appliesToSpec(labelsGuard)))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"runs", "stages", "cost", "reviewer-missing", "provider-optional", "provider-required", "diagnostic-error", "charter", "budget", "applies-global", "applies-run", "insert"} {
		t.Run(name, func(t *testing.T) {
			var log bytes.Buffer
			fallback := &startOrderRepo{budgetRunRepo: newBudgetRunRepo()}
			fallbackAudit := &startAuditSpy{auditFake: newAuditFake()}
			logger := slog.New(slog.NewTextHandler(&log, nil))
			s := New(Config{RunRepo: fallback, AuditRepo: fallbackAudit, Logger: logger})
			doc := heterogeneousGatingOptionalFalseSpecYAML
			if name == "provider-optional" {
				doc = heterogeneousGatingOptionalTrueSpecYAML
			}
			if name != "reviewer-missing" {
				def := &fakePlanReviewer{model: "claude-opus-4-8"}
				s.cfg.PlanReviewers = fakeReviewerSet{def: def, providers: map[string]PlanReviewer{"anthropic": def}}
			}
			diagnostics := s.captureReviewerDiagnostics(mustParseWorkflow(t, doc, workflow))
			if len(fallbackAudit.globalCalls) != 0 || log.Len() != 0 {
				t.Fatalf("early diagnostic: %v %s", fallbackAudit.globalCalls, log.String())
			}
			abort := errors.New("roll back start")
			err := pglock.WithTxAttempt(t.Context(), pool, pglock.BudgetFor(pool), pglock.Options{Name: t.Name(), FnTimeout: 3 * time.Second},
				func(context.Context, pgx.Tx) (bool, error) { return true, nil },
				func(ctx context.Context, tx pgx.Tx) error {
					if err := postgres.SetTenant(ctx, tx, accountID.String()); err != nil {
						return err
					}
					db := &startTx{tx: tx}
					a := startAdmission{global: db, logger: logger, accountID: &accountID}
					p := run.CreateRunParams{Repo: repo, WorkflowID: workflow, WorkflowSHA: "abc", TriggerSource: run.TriggerCLI}
					if name == "insert" {
						row, err := insertStart(ctx, db, p)
						if err != nil {
							return err
						}
						got, err := run.GetRunTx(ctx, tx, row.ID)
						if err != nil || got.Repo != repo || got.State != run.StatePending || strings.Join(db.calls, ",") != "insert" {
							t.Fatalf("insert: %v %v %v", got, err, db.calls)
						}
						return abort
					}
					row, err := run.CreateRunTx(ctx, tx, p)
					if err != nil {
						return err
					}
					if _, err := tx.Exec(ctx, "UPDATE runs SET account_id=$1,cost_usd_total=8 WHERE id=$2", accountID, row.ID); err != nil {
						return err
					}
					var category, calls string
					var payload map[string]any
					switch name {
					case "runs", "stages":
						stage, err := run.CreateStageTx(ctx, tx, run.CreateStageParams{RunID: row.ID, Sequence: 0, Type: run.StageTypePlan, ExecutorKind: run.ExecutorAgent, ExecutorRef: "local"})
						if err != nil {
							return err
						}
						if _, err := tx.Exec(ctx, "UPDATE stages SET state='awaiting_approval' WHERE id=$1", stage.ID); err != nil {
							return err
						}
						f := parkedGroomFailure(ctx, db, logger, &accountID, repo, workflow, groom)
						if f == nil || f.status != 409 || f.details["parked_run_id"] != row.ID.String() || f.details["parked_stage_id"] != stage.ID.String() {
							t.Fatalf("uncommitted park missed: %+v", f)
						}
						calls = "runs,stages"
					case "cost", "budget":
						grant, f := a.blockingBudget(ctx, db, time.UTC, repo, workflow, budgets, name == "budget")
						if name == "cost" {
							if f == nil || f.status != 402 || grant != nil {
								t.Fatalf("uncommitted spend missed: %+v %+v", grant, f)
							}
							category = "run_rejected_budget"
						} else {
							if f != nil || grant == nil || grant.Spent != 8 {
								t.Fatalf("grant=%+v failure=%+v", grant, f)
							}
							category = "run_admitted_budget_override"
						}
						calls = "cost,global"
						payload = map[string]any{"spent": float64(8), "limit_usd": float64(5), "period": "weekly"}
					case "charter":
						if reason := a.charter(ctx, repo, workflow, &charterInput{}); reason != reasonCharterAbsent {
							t.Fatalf("reason %q", reason)
						}
						calls = "global"
						category = "run_rejected_missing_charter"
						payload = map[string]any{"reason": reasonCharterAbsent, "required_artifact": "grooming_report"}
					case "applies-global", "applies-run":
						req := &createRunRequest{Repo: repo, WorkflowID: "guarded", TriggerSource: "github_issue", AppliesToOverride: true, AppliesToOverrideReason: " exception "}
						rec, f := a.appliesTo(ctx, req, parsed, parsed.Workflows["guarded"])
						if f != nil || rec == nil || rec.Reason != "exception" || rec.Rejection == "" {
							t.Fatalf("grant=%+v failure=%+v", rec, f)
						}
						category = "run_admitted_applies_to_override"
						calls = "global"
						payload = map[string]any{"reason": rec.Reason, "suppressed_rejection": rec.Rejection, "phase": "start_run", "workflow_id": "guarded"}
						if name == "applies-run" {
							calls += ",run"
							if err := recordAppliesToOverride(ctx, db, row.ID, rec); err != nil {
								return err
							}
							entries, err := audit.ListAllForRunByCategoryTx(ctx, tx, row.ID, category)
							if err != nil || len(entries) != 1 || entries[0].RunID == nil || *entries[0].RunID != row.ID || entries[0].ActorKind == nil || *entries[0].ActorKind != audit.ActorSystem || entries[0].AccountID == nil || *entries[0].AccountID != accountID {
								t.Fatalf("run destination %v err=%v", entries, err)
							}
							var fields map[string]any
							if err := json.Unmarshal(entries[0].Payload, &fields); err != nil || fields["reason"] != rec.Reason || fields["suppressed_rejection"] != rec.Rejection {
								t.Fatalf("run payload=%v err=%v", fields, err)
							}
						}
					default:
						if name == "diagnostic-error" {
							db.globalErr = errors.New("diagnostic fault")
						}
						f := a.admitReviewers(ctx, repo, workflow, diagnostics)
						calls = "global"
						if name == "reviewer-missing" {
							if f == nil || f.status != 400 || f.code != "plan_reviewer_unconfigured" {
								t.Fatalf("missing reviewer decision=%+v", f)
							}
							category = "run_rejected_misconfigured"
							payload = map[string]any{"reason": "plan_reviewer_unconfigured", "configured_agents": float64(2), "stage": "plan"}
						} else {
							optional := name == "provider-optional"
							level := "ERROR"
							if optional {
								level = "INFO"
							}
							if f != nil || !strings.Contains(log.String(), "level="+level) || !strings.Contains(log.String(), "provider=codex") {
								t.Fatalf("provider decision=%+v log=%s", f, log.String())
							}
							if name == "diagnostic-error" {
								if !strings.Contains(log.String(), "diagnostic fault") || !strings.Contains(log.String(), "level=WARN") {
									t.Fatalf("missing warn: %s", log.String())
								}
							} else {
								category = "reviewer_capability_unavailable"
								payload = map[string]any{"provider": "codex", "optional": optional, "stage": "plan", "configured_agents": float64(2)}
							}
						}
					}
					if strings.Join(db.calls, ",") != calls {
						t.Fatalf("transaction calls %v want %s", db.calls, calls)
					}
					var n int
					if err := tx.QueryRow(ctx, "SELECT count(*) FROM audit_entries WHERE run_id IS NULL").Scan(&n); err != nil {
						return err
					}
					if category == "" {
						if n != 0 {
							t.Fatal("unexpected global audit")
						}
						return abort
					}
					var raw []byte
					err = tx.QueryRow(ctx, "SELECT payload FROM audit_entries WHERE run_id IS NULL AND account_id=$1 AND category=$2 AND actor_kind='system'", accountID, category).Scan(&raw)
					if err != nil || n != 1 {
						t.Fatalf("global %q count=%d err=%v", category, n, err)
					}
					var got map[string]any
					if err := json.Unmarshal(raw, &got); err != nil {
						return err
					}
					payload["repo"] = repo
					if _, ok := payload["workflow_id"]; !ok {
						payload["workflow_id"] = workflow
					}
					for k, v := range payload {
						if got[k] != v {
							t.Fatalf("global %s=%v want %v (%s)", k, got[k], v, raw)
						}
					}
					return abort
				})
			if !errors.Is(err, abort) {
				t.Fatalf("transaction: %v", err)
			}
			if len(fallback.calls)+len(fallbackAudit.globalCalls)+len(fallbackAudit.runCalls) != 0 {
				t.Fatalf("pool escape %v %v %v", fallback.calls, fallbackAudit.globalCalls, fallbackAudit.runCalls)
			}
			var n int
			if err := pool.QueryRow(t.Context(), "SELECT (SELECT count(*) FROM runs)+(SELECT count(*) FROM stages)+(SELECT count(*) FROM audit_entries)").Scan(&n); err != nil || n != 0 {
				t.Fatalf("rows after rollback=%d err=%v", n, err)
			}
		})
	}
}

func TestStartPoolPostgresParity(t *testing.T) {
	for _, name := range []string{"unkeyed", "keyed", "replay", "override", "refusal"} {
		t.Run(name, func(t *testing.T) {
			pool := pgtest.NewPool(t)
			ctx := t.Context()
			rr := run.NewPostgresRepository(pool)
			au := audit.NewPostgresRepository(pool)
			accountID := seedPGAccount(t, pool)
			tokens := stubToken("write:runs")
			tokens.tok.AccountID = accountID.String()
			s := New(Config{RunRepo: rr, AuditRepo: au, APITokenRepo: tokens, AccountRoles: fakeAccountRoles{role: account.RoleAdmin}})
			key := " key "
			if name == "unkeyed" {
				key = ""
			}
			body := charterRunBody("feature_change", gatedSpecYAML)
			if name == "override" || name == "refusal" || name == "replay" {
				body = guardedRunBody(labelsGuard)
				if name != "refusal" {
					body["applies_to_override"] = true
					body["applies_to_override_reason"] = "approved"
				}
			}
			post := func(status int) runResponse {
				t.Helper()
				raw, err := json.Marshal(body)
				if err != nil {
					t.Fatal(err)
				}
				req := httptest.NewRequest("POST", "/v0/runs", bytes.NewReader(raw))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", "Bearer "+tokens.tok.PlainText)
				req.Header.Set("Idempotency-Key", key)
				w := httptest.NewRecorder()
				s.Handler().ServeHTTP(w, req)
				if w.Code != status {
					t.Fatalf("router status %d want %d: %s", w.Code, status, w.Body)
				}
				var resp runResponse
				if status == 422 {
					if e := decodeEnvelope(t, w); e.Code != "workflow_not_applicable" || e.Details["criterion"] != "labels" {
						t.Fatal(e)
					}
				} else if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.ID == uuid.Nil {
					t.Fatalf("response=%s err=%v", w.Body, err)
				}
				return resp
			}
			wantRuns := 1
			var first runResponse
			if name == "refusal" {
				post(422)
				wantRuns = 0
			} else {
				first = post(201)
			}
			if name == "unkeyed" {
				if other := post(201); other.ID == first.ID {
					t.Fatal("two unkeyed requests reused an ID")
				}
				wantRuns = 2
			}
			if name == "replay" {
				body["workflow_sha"] = "changed"
				delete(body, "applies_to_override")
				delete(body, "applies_to_override_reason")
				if other := post(200); other.ID != first.ID || other.WorkflowSHA != first.WorkflowSHA {
					t.Fatalf("replay=%+v", other)
				}
			}
			rows, err := rr.ListRuns(ctx, run.ListRunsFilter{Repo: "x/y", Limit: 10})
			if err != nil || len(rows) != wantRuns {
				t.Fatalf("rows=%d err=%v", len(rows), err)
			}
			globals, err := au.ListGlobalByAccount(ctx, &accountID)
			if err != nil {
				t.Fatal(err)
			}
			override := name == "override" || name == "replay"
			if override || name == "refusal" {
				cat := "run_admitted_applies_to_override"
				if name == "refusal" {
					cat = "run_rejected_applies_to"
				}
				if len(globals) != 1 || globals[0].Category != cat || globals[0].PrevHash != nil || globals[0].EntryHash == "" || globals[0].ActorKind == nil || *globals[0].ActorKind != audit.ActorSystem {
					t.Fatalf("global chain=%+v", globals)
				}
			} else if len(globals) != 0 {
				t.Fatalf("unexpected global chain=%v", globals)
			}
			for _, row := range rows {
				got, err := rr.GetRun(ctx, row.ID)
				if err != nil || got.State != run.StatePending || first.State != string(got.State) || got.WorkflowID != first.WorkflowID || got.WorkflowSHA != "abc" || string(got.WorkflowSpec) != body["workflow_spec"] || got.RequiresCharter == nil || *got.RequiresCharter || got.RequiredChecksSnapshot != nil || got.DocumentBaseCommit != nil || got.MaxRetriesSnapshot != spec.DefaultMaxRetries {
					t.Fatalf("row=%+v err=%v", got, err)
				}
				if key != "" && (got.IdempotencyKey == nil || *got.IdempotencyKey != "key" || first.ID != got.ID) || key == "" && got.IdempotencyKey != nil {
					t.Fatalf("key=%v id=%s", got.IdempotencyKey, got.ID)
				}
				stages, err := rr.ListStagesForRun(ctx, row.ID)
				if err != nil || len(stages) != 2 || stages[0].Sequence != 0 || stages[1].Sequence != 1 || stages[0].Type != run.StageTypePlan || stages[1].Type != run.StageTypeImplement || stages[0].State != run.StageStatePending || stages[1].State != run.StageStatePending || stages[1].Gate != nil {
					t.Fatalf("stages=%v err=%v", stages, err)
				}
				if st := stages[0]; !override && (!st.RequiresApproval || st.Gate == nil || st.Gate.Kind != "approval" || st.GateSLA == nil || *st.GateSLA != "4_business_hours") {
					t.Fatalf("approval gate=%+v", st)
				}
				entries, err := au.ListForRun(ctx, row.ID)
				if err != nil {
					t.Fatal(err)
				}
				if override {
					if len(entries) != 1 || entries[0].Category != globals[0].Category || entries[0].PrevHash != nil || entries[0].EntryHash == "" || entries[0].Sequence <= globals[0].Sequence {
						t.Fatalf("run chain=%v", entries)
					}
					for _, entry := range []*audit.Entry{entries[0], globals[0]} {
						var data map[string]any
						if err := json.Unmarshal(entry.Payload, &data); err != nil || data["reason"] != "approved" || data["workflow_id"] != "guarded" || data["repo"] != "x/y" {
							t.Fatalf("payload=%s err=%v", entry.Payload, err)
						}
						if rejection, ok := data["suppressed_rejection"].(string); !ok || rejection == "" {
							t.Fatalf("want nonempty suppressed_rejection for run_id=%v, got %v", entry.RunID, data)
						}
					}
				} else if len(entries) != 0 {
					t.Fatalf("unexpected run audit=%v", entries)
				}
			}
		})
	}
}
