package auditcheckpublisher_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/auditcheckpublisher"
	"github.com/kuhlman-labs/fishhawk/backend/internal/auditcomplete"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/stagecheck"
)

func TestPublish_Pass_PostsCompletedSuccess(t *testing.T) {
	runID := uuid.New()
	implID := uuid.New()
	implRow := &run.Stage{ID: implID, Type: run.StageTypeImplement, RunID: runID}
	repoRuns := &fakeRuns{
		runs: map[uuid.UUID]*run.Run{runID: {
			ID: runID, Repo: "x/y", InstallationID: int64Ptr(42),
		}},
		stages: map[uuid.UUID][]*run.Stage{runID: {implRow}},
	}
	repoArts := &fakeArtifacts{byStage: map[uuid.UUID][]*artifact.Artifact{
		implID: {prArtifact(implID, "abc123")},
	}}
	gh := &fakeGitHub{}

	pub := auditcheckpublisher.New(auditcheckpublisher.Deps{
		GitHub:      gh,
		Runs:        repoRuns,
		Artifacts:   repoArts,
		ExternalURL: "https://app.fishhawk.example.com",
	})
	if pub == nil {
		t.Fatal("expected publisher; got nil")
	}

	ok, err := pub.Publish(context.Background(), runID, stagecheck.StatePass, nil)
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if !ok {
		t.Fatal("expected published=true")
	}
	if got := gh.calls; len(got) != 1 {
		t.Fatalf("expected 1 call, got %d", len(got))
	}
	c := gh.calls[0]
	if c.repo.Owner != "x" || c.repo.Name != "y" {
		t.Errorf("repo = %+v", c.repo)
	}
	if c.scope != forge.FromGitHubInstallationID(42) {
		t.Errorf("scope = %v, want scope for installation 42", c.scope)
	}
	if c.params.Name != auditcheckpublisher.CheckName {
		t.Errorf("name = %q", c.params.Name)
	}
	if c.params.HeadSHA != "abc123" {
		t.Errorf("head_sha = %q", c.params.HeadSHA)
	}
	if c.params.Status != forge.CheckRunStatusCompleted {
		t.Errorf("status = %q", c.params.Status)
	}
	if c.params.Conclusion != forge.CheckRunConclusionSuccess {
		t.Errorf("conclusion = %q", c.params.Conclusion)
	}
	if c.params.DetailsURL != "https://app.fishhawk.example.com/runs/"+runID.String() {
		t.Errorf("details_url = %q", c.params.DetailsURL)
	}
}

func TestPublish_Fail_RendersMissingSummary(t *testing.T) {
	runID, gh, pub := happyDeps(t)
	missing := []auditcomplete.MissingItem{
		{Kind: auditcomplete.MissingTrace, Detail: "implement stage missing redacted bundle"},
		{Kind: auditcomplete.MissingPullRequest, Detail: "implement stage has no pull_request artifact"},
	}
	if _, err := pub.Publish(context.Background(), runID, stagecheck.StateFail, missing); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if len(gh.calls) != 1 {
		t.Fatalf("expected 1 call")
	}
	p := gh.calls[0].params
	if p.Status != forge.CheckRunStatusCompleted {
		t.Errorf("status = %q want completed", p.Status)
	}
	if p.Conclusion != forge.CheckRunConclusionFailure {
		t.Errorf("conclusion = %q want failure", p.Conclusion)
	}
	if !strings.Contains(p.OutputSummary, "trace_missing") || !strings.Contains(p.OutputSummary, "pr_missing") {
		t.Errorf("summary should list each missing kind: %q", p.OutputSummary)
	}
}

func TestPublish_Pending_PostsInProgress(t *testing.T) {
	runID, gh, pub := happyDeps(t)
	if _, err := pub.Publish(context.Background(), runID, stagecheck.StatePending, nil); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	p := gh.calls[0].params
	if p.Status != forge.CheckRunStatusInProgress {
		t.Errorf("status = %q want in_progress", p.Status)
	}
	if p.Conclusion != "" {
		t.Errorf("conclusion = %q want empty", p.Conclusion)
	}
}

func TestPublish_DedupsRepeatedState(t *testing.T) {
	runID, gh, pub := happyDeps(t)

	// First call: publishes.
	first, err := pub.Publish(context.Background(), runID, stagecheck.StatePass, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !first {
		t.Errorf("first call should publish")
	}

	// Second call same state: skipped.
	second, err := pub.Publish(context.Background(), runID, stagecheck.StatePass, nil)
	if err != nil {
		t.Fatal(err)
	}
	if second {
		t.Errorf("second identical call should be skipped")
	}

	// Third call different state: publishes again.
	third, err := pub.Publish(context.Background(), runID, stagecheck.StateFail, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !third {
		t.Errorf("third differing call should publish")
	}

	if len(gh.calls) != 2 {
		t.Errorf("expected 2 calls (pass + fail), got %d", len(gh.calls))
	}
}

func TestPublish_NoImplementStage_Skips(t *testing.T) {
	runID := uuid.New()
	repoRuns := &fakeRuns{
		runs: map[uuid.UUID]*run.Run{runID: {
			ID: runID, Repo: "x/y", InstallationID: int64Ptr(42),
		}},
		stages: map[uuid.UUID][]*run.Stage{runID: {
			// Only a plan stage; no implement.
			{ID: uuid.New(), Type: run.StageTypePlan, RunID: runID},
		}},
	}
	gh := &fakeGitHub{}
	pub := auditcheckpublisher.New(auditcheckpublisher.Deps{
		GitHub: gh, Runs: repoRuns, Artifacts: &fakeArtifacts{},
		ExternalURL: "https://app.fishhawk.example.com",
	})

	ok, err := pub.Publish(context.Background(), runID, stagecheck.StatePass, nil)
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if ok {
		t.Errorf("should skip when no implement stage; got ok=true")
	}
	if len(gh.calls) != 0 {
		t.Errorf("expected 0 calls; got %d", len(gh.calls))
	}
}

func TestPublish_NoPRArtifact_Skips(t *testing.T) {
	runID := uuid.New()
	implID := uuid.New()
	repoRuns := &fakeRuns{
		runs: map[uuid.UUID]*run.Run{runID: {
			ID: runID, Repo: "x/y", InstallationID: int64Ptr(42),
		}},
		stages: map[uuid.UUID][]*run.Stage{runID: {
			{ID: implID, Type: run.StageTypeImplement, RunID: runID},
		}},
	}
	gh := &fakeGitHub{}
	pub := auditcheckpublisher.New(auditcheckpublisher.Deps{
		GitHub: gh, Runs: repoRuns,
		Artifacts:   &fakeArtifacts{}, // no PR artifact
		ExternalURL: "https://app.fishhawk.example.com",
	})

	ok, err := pub.Publish(context.Background(), runID, stagecheck.StatePass, nil)
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if ok {
		t.Errorf("should skip when no PR artifact; got ok=true")
	}
}

func TestPublish_NoInstallationID_Skips(t *testing.T) {
	runID := uuid.New()
	implID := uuid.New()
	repoRuns := &fakeRuns{
		runs: map[uuid.UUID]*run.Run{runID: {
			ID: runID, Repo: "x/y", InstallationID: nil, // CLI run
		}},
		stages: map[uuid.UUID][]*run.Stage{runID: {
			{ID: implID, Type: run.StageTypeImplement, RunID: runID},
		}},
	}
	gh := &fakeGitHub{}
	pub := auditcheckpublisher.New(auditcheckpublisher.Deps{
		GitHub: gh, Runs: repoRuns,
		Artifacts: &fakeArtifacts{byStage: map[uuid.UUID][]*artifact.Artifact{
			implID: {prArtifact(implID, "abc")},
		}},
		ExternalURL: "https://app.fishhawk.example.com",
	})
	ok, err := pub.Publish(context.Background(), runID, stagecheck.StatePass, nil)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Errorf("should skip when no installation ID")
	}
}

// --- runner_kind status routing (#1861 / E45.8) ---

// TestPublish_GitHubActions_UsesGitHubCheckRun pins the GitHub branch of the
// runner_kind guard: a github_actions run publishes through the GitHub forge
// against forge.FromGitHubInstallationID(installation_id) and never touches
// the GitLab forge.
func TestPublish_GitHubActions_UsesGitHubCheckRun(t *testing.T) {
	runID := uuid.New()
	implID := uuid.New()
	repoRuns := &fakeRuns{
		runs: map[uuid.UUID]*run.Run{runID: {
			ID: runID, Repo: "x/y", InstallationID: int64Ptr(42),
			RunnerKind: run.RunnerKindGitHubActions,
		}},
		stages: map[uuid.UUID][]*run.Stage{runID: {
			{ID: implID, Type: run.StageTypeImplement, RunID: runID},
		}},
	}
	repoArts := &fakeArtifacts{byStage: map[uuid.UUID][]*artifact.Artifact{
		implID: {prArtifact(implID, "abc123")},
	}}
	gh := &fakeGitHub{}
	gl := &fakeGitLab{}
	pub := auditcheckpublisher.New(auditcheckpublisher.Deps{
		GitHub: gh, GitLab: gl, Runs: repoRuns, Artifacts: repoArts,
		ExternalURL: "https://app.fishhawk.example.com",
	})

	ok, err := pub.Publish(context.Background(), runID, stagecheck.StatePass, nil)
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if !ok {
		t.Fatal("expected published=true")
	}
	if len(gh.calls) != 1 {
		t.Fatalf("expected 1 GitHub call, got %d", len(gh.calls))
	}
	if len(gl.calls) != 0 {
		t.Fatalf("expected 0 GitLab calls for a github_actions run, got %d", len(gl.calls))
	}
	if gh.calls[0].scope != forge.FromGitHubInstallationID(42) {
		t.Errorf("scope = %v, want installation-42 scope", gh.calls[0].scope)
	}
	if gh.calls[0].params.HeadSHA != "abc123" {
		t.Errorf("head_sha = %q", gh.calls[0].params.HeadSHA)
	}
}

// TestPublish_GitLabCI_PublishesGitLabCommitStatus pins the GitLab branch: a
// gitlab_ci run (carrying NO GitHub installation id) publishes the commit
// status through the GitLab forge — not the GitHub client — against the
// findHeadSHA-resolved SHA and the repo's resolved "gitlab:<id>" scope.
func TestPublish_GitLabCI_PublishesGitLabCommitStatus(t *testing.T) {
	runID := uuid.New()
	implID := uuid.New()
	repoRuns := &fakeRuns{
		runs: map[uuid.UUID]*run.Run{runID: {
			ID: runID, Repo: "grp/proj", InstallationID: nil, // no GitHub installation
			RunnerKind: run.RunnerKindGitLabCI,
		}},
		stages: map[uuid.UUID][]*run.Stage{runID: {
			{ID: implID, Type: run.StageTypeImplement, RunID: runID},
		}},
	}
	repoArts := &fakeArtifacts{byStage: map[uuid.UUID][]*artifact.Artifact{
		implID: {prArtifact(implID, "gl9sha")},
	}}
	gh := &fakeGitHub{}
	gl := &fakeGitLab{scope: forge.FromRef("gitlab:77")}
	pub := auditcheckpublisher.New(auditcheckpublisher.Deps{
		GitHub: gh, GitLab: gl, Runs: repoRuns, Artifacts: repoArts,
		ExternalURL: "https://app.fishhawk.example.com",
	})

	ok, err := pub.Publish(context.Background(), runID, stagecheck.StatePass, nil)
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if !ok {
		t.Fatal("expected published=true")
	}
	// The GitLab forge was called, NOT the GitHub client.
	if len(gh.calls) != 0 {
		t.Fatalf("expected 0 GitHub calls for a gitlab_ci run, got %d", len(gh.calls))
	}
	if len(gl.calls) != 1 {
		t.Fatalf("expected 1 GitLab call, got %d", len(gl.calls))
	}
	c := gl.calls[0]
	if c.params.HeadSHA != "gl9sha" {
		t.Errorf("head_sha = %q, want the findHeadSHA-resolved %q", c.params.HeadSHA, "gl9sha")
	}
	if c.scope != forge.FromRef("gitlab:77") {
		t.Errorf("scope = %v, want the resolved gitlab:77 scope", c.scope)
	}
	if c.repo.Owner != "grp" || c.repo.Name != "proj" {
		t.Errorf("repo = %+v", c.repo)
	}
	if c.params.Name != auditcheckpublisher.CheckName {
		t.Errorf("name = %q", c.params.Name)
	}
}

// TestPublish_DispatcherMintedGitLabRun_RoutesToGitLabForge is the
// commit-status report-back evidence for E45.22 / #2043 (C3 half one). The
// #1861 routing above was pinned against a hand-shaped gitlab_ci row; this
// pins it against the row shape the NEW webhook GitLab dispatch path actually
// mints — runner_kind gitlab_ci, a "gitlab:<project_id>" installation_ref, a
// NIL GitHub installation id, and runner_kind_resolved still false (the
// ADR-045 hint is not a lock). That shape is itself pinned by
// TestHandle_GitLabTrigger_CreatesGitLabCIRun in backend/internal/webhook.
//
// The claim is falsifiable: if this row could be made to route to the GitHub
// client, the done-means clause "commit status reports back to GitLab" would
// be wrong. It routes to the GitLab forge and makes zero GitHub calls.
func TestPublish_DispatcherMintedGitLabRun_RoutesToGitLabForge(t *testing.T) {
	runID := uuid.New()
	implID := uuid.New()
	gitlabRef := "gitlab:4242"
	repoRuns := &fakeRuns{
		runs: map[uuid.UUID]*run.Run{runID: {
			ID:   runID,
			Repo: "acme/widgets",
			// Exactly what handleGitLabCreateRun stamps.
			RunnerKind:         run.RunnerKindGitLabCI,
			RunnerKindResolved: false,
			InstallationRef:    &gitlabRef,
			InstallationID:     nil,
		}},
		stages: map[uuid.UUID][]*run.Stage{runID: {
			{ID: implID, Type: run.StageTypeImplement, RunID: runID},
		}},
	}
	repoArts := &fakeArtifacts{byStage: map[uuid.UUID][]*artifact.Artifact{
		implID: {prArtifact(implID, "c0ffee01")},
	}}
	gh := &fakeGitHub{}
	gl := &fakeGitLab{scope: forge.FromRef("gitlab:4242")}
	pub := auditcheckpublisher.New(auditcheckpublisher.Deps{
		GitHub: gh, GitLab: gl, Runs: repoRuns, Artifacts: repoArts,
		ExternalURL: "https://app.fishhawk.example.com",
	})

	ok, err := pub.Publish(context.Background(), runID, stagecheck.StatePass, nil)
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if !ok {
		t.Fatal("expected published=true")
	}
	if len(gh.calls) != 0 {
		t.Fatalf("a dispatcher-minted gitlab_ci run must never reach the GitHub client, got %d calls", len(gh.calls))
	}
	if len(gl.calls) != 1 {
		t.Fatalf("expected 1 GitLab commit-status call, got %d", len(gl.calls))
	}
	if got := gl.calls[0].params.HeadSHA; got != "c0ffee01" {
		t.Errorf("head_sha = %q, want c0ffee01", got)
	}
	if got := gl.calls[0].scope; got != forge.FromRef("gitlab:4242") {
		t.Errorf("scope = %v, want the run's gitlab:4242 credential scope", got)
	}
}

// TestPublish_CrossForge_NoDedupSuppression proves the dedup cache is keyed
// per-forge (#1861): a github_actions run publishing a Check Run for a given
// owner/name@sha and state must NOT dedup-suppress a gitlab_ci run publishing a
// commit status for the SAME owner/name@sha and state — the two forges are
// independent surfaces, and GitLab has no status until its own run publishes.
// Before the per-forge key this shared (repo, head_sha, state) tuple made the
// GitLab publish a false dedup hit, silently skipping the GitLab status.
func TestPublish_CrossForge_NoDedupSuppression(t *testing.T) {
	ghRunID, glRunID := uuid.New(), uuid.New()
	ghImplID, glImplID := uuid.New(), uuid.New()
	const sharedSHA = "shared9sha" // same head commit on both forges

	repoRuns := &fakeRuns{
		runs: map[uuid.UUID]*run.Run{
			ghRunID: {
				ID: ghRunID, Repo: "grp/proj", InstallationID: int64Ptr(42),
				RunnerKind: run.RunnerKindGitHubActions,
			},
			glRunID: {
				ID: glRunID, Repo: "grp/proj", InstallationID: nil,
				RunnerKind: run.RunnerKindGitLabCI,
			},
		},
		stages: map[uuid.UUID][]*run.Stage{
			ghRunID: {{ID: ghImplID, Type: run.StageTypeImplement, RunID: ghRunID}},
			glRunID: {{ID: glImplID, Type: run.StageTypeImplement, RunID: glRunID}},
		},
	}
	repoArts := &fakeArtifacts{byStage: map[uuid.UUID][]*artifact.Artifact{
		ghImplID: {prArtifact(ghImplID, sharedSHA)},
		glImplID: {prArtifact(glImplID, sharedSHA)},
	}}
	gh := &fakeGitHub{}
	gl := &fakeGitLab{scope: forge.FromRef("gitlab:77")}
	pub := auditcheckpublisher.New(auditcheckpublisher.Deps{
		GitHub: gh, GitLab: gl, Runs: repoRuns, Artifacts: repoArts,
		ExternalURL: "https://app.fishhawk.example.com",
	})

	// GitHub run publishes first, filling the dedup cache for grp/proj@sha.
	ghOK, err := pub.Publish(context.Background(), ghRunID, stagecheck.StatePass, nil)
	if err != nil {
		t.Fatalf("GitHub Publish: %v", err)
	}
	if !ghOK {
		t.Fatal("GitHub run should publish")
	}

	// GitLab run, same repo/sha/state, must STILL publish — a different forge.
	glOK, err := pub.Publish(context.Background(), glRunID, stagecheck.StatePass, nil)
	if err != nil {
		t.Fatalf("GitLab Publish: %v", err)
	}
	if !glOK {
		t.Fatal("GitLab run must publish despite the GitHub run's identical (repo, sha, state) — cross-forge dedup suppression")
	}
	if len(gh.calls) != 1 {
		t.Errorf("GitHub calls = %d, want 1", len(gh.calls))
	}
	if len(gl.calls) != 1 {
		t.Errorf("GitLab calls = %d, want 1 (the GitLab status was suppressed if this is 0)", len(gl.calls))
	}
}

// TestPublish_GitLabCI_Unconfigured_Skips proves the unwired-GitLab
// best-effort skip: a gitlab_ci run whose GitLab forge is neither injected
// nor registered publishes nothing and returns (false, nil) — the
// installation_id guard being GitHub-only must NOT make it fall through to
// the GitHub path.
func TestPublish_GitLabCI_Unconfigured_Skips(t *testing.T) {
	runID := uuid.New()
	implID := uuid.New()
	repoRuns := &fakeRuns{
		runs: map[uuid.UUID]*run.Run{runID: {
			ID: runID, Repo: "grp/proj", InstallationID: nil,
			RunnerKind: run.RunnerKindGitLabCI,
		}},
		stages: map[uuid.UUID][]*run.Stage{runID: {
			{ID: implID, Type: run.StageTypeImplement, RunID: runID},
		}},
	}
	repoArts := &fakeArtifacts{byStage: map[uuid.UUID][]*artifact.Artifact{
		implID: {prArtifact(implID, "gl9sha")},
	}}
	gh := &fakeGitHub{}
	// No Deps.GitLab, and the global registry has no "gitlab" forge in this
	// test binary → resolveGitLab returns nil → skip.
	pub := auditcheckpublisher.New(auditcheckpublisher.Deps{
		GitHub: gh, Runs: repoRuns, Artifacts: repoArts,
		ExternalURL: "https://app.fishhawk.example.com",
	})

	ok, err := pub.Publish(context.Background(), runID, stagecheck.StatePass, nil)
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if ok {
		t.Error("should skip when the GitLab forge is unconfigured; got ok=true")
	}
	if len(gh.calls) != 0 {
		t.Errorf("a gitlab_ci run must never hit the GitHub client, got %d calls", len(gh.calls))
	}
}

// TestPublish_GitLabCI_ResolveScopeError_Propagates proves the defensive
// branch: a ResolveRepoScope failure surfaces as a Publish error and no
// commit status is written.
func TestPublish_GitLabCI_ResolveScopeError_Propagates(t *testing.T) {
	runID := uuid.New()
	implID := uuid.New()
	repoRuns := &fakeRuns{
		runs: map[uuid.UUID]*run.Run{runID: {
			ID: runID, Repo: "grp/proj", InstallationID: nil,
			RunnerKind: run.RunnerKindGitLabCI,
		}},
		stages: map[uuid.UUID][]*run.Stage{runID: {
			{ID: implID, Type: run.StageTypeImplement, RunID: runID},
		}},
	}
	repoArts := &fakeArtifacts{byStage: map[uuid.UUID][]*artifact.Artifact{
		implID: {prArtifact(implID, "gl9sha")},
	}}
	gh := &fakeGitHub{}
	gl := &fakeGitLab{resolveErr: errors.New("not installed")}
	pub := auditcheckpublisher.New(auditcheckpublisher.Deps{
		GitHub: gh, GitLab: gl, Runs: repoRuns, Artifacts: repoArts,
		ExternalURL: "https://app.fishhawk.example.com",
	})

	_, err := pub.Publish(context.Background(), runID, stagecheck.StatePass, nil)
	if err == nil {
		t.Fatal("expected a Publish error from the scope-resolution failure")
	}
	if !strings.Contains(err.Error(), "resolve gitlab scope") {
		t.Errorf("err should wrap the scope-resolution failure: %v", err)
	}
	if len(gl.calls) != 0 {
		t.Errorf("no commit status should be written on a scope error, got %d", len(gl.calls))
	}
}

// TestPublish_GitLabCI_NoHead_Skips proves the empty-head skip is
// forge-agnostic: a gitlab_ci run with no implement-stage PR artifact yet
// resolves no head, so it skips at findHeadSHA before resolving the GitLab
// scope or writing any status.
func TestPublish_GitLabCI_NoHead_Skips(t *testing.T) {
	runID := uuid.New()
	implID := uuid.New()
	repoRuns := &fakeRuns{
		runs: map[uuid.UUID]*run.Run{runID: {
			ID: runID, Repo: "grp/proj", InstallationID: nil,
			RunnerKind: run.RunnerKindGitLabCI,
		}},
		stages: map[uuid.UUID][]*run.Stage{runID: {
			{ID: implID, Type: run.StageTypeImplement, RunID: runID},
		}},
	}
	gh := &fakeGitHub{}
	gl := &fakeGitLab{scope: forge.FromRef("gitlab:77")}
	pub := auditcheckpublisher.New(auditcheckpublisher.Deps{
		GitHub: gh, GitLab: gl, Runs: repoRuns,
		Artifacts:   &fakeArtifacts{}, // no PR artifact
		ExternalURL: "https://app.fishhawk.example.com",
	})

	ok, err := pub.Publish(context.Background(), runID, stagecheck.StatePass, nil)
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if ok {
		t.Error("should skip when no head resolves; got ok=true")
	}
	if len(gl.calls) != 0 {
		t.Errorf("expected 0 GitLab calls, got %d", len(gl.calls))
	}
}

func TestPublish_GitHubError_Returned(t *testing.T) {
	runID, gh, pub := happyDeps(t)
	gh.err = errors.New("403 forbidden")

	_, err := pub.Publish(context.Background(), runID, stagecheck.StatePass, nil)
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "403") {
		t.Errorf("err should wrap GitHub error: %v", err)
	}
	// Cache MUST NOT record a published state on failure — the
	// next compute should retry.
	if _, err := pub.Publish(context.Background(), runID, stagecheck.StatePass, nil); err == nil {
		t.Errorf("expected retry after failure to also call GitHub")
	}
	if len(gh.calls) != 2 {
		t.Errorf("expected 2 attempts (both errored); got %d", len(gh.calls))
	}
}

// --- Retry chain (#281 / E16.5) ---

// TestCheckRunPublisher_RetryHeadSHA_PublishesIndependently asserts
// that publishing audit-complete state for a parent run + a retry
// run on the same PR (distinct head_shas, as the runner commits
// fresh each attempt) results in two independent CreateCheckRun
// calls — one against each head_sha. Branch protection re-evaluates
// against whatever sha is currently the PR's HEAD; if the publisher
// ever conflated the two head_shas, GitHub would receive the wrong
// (or no) signal for the retry's commit and the PR would stay
// merge-blocked even after the retry succeeded.
func TestCheckRunPublisher_RetryHeadSHA_PublishesIndependently(t *testing.T) {
	parentID := uuid.New()
	retryID := uuid.New()
	parentImplID := uuid.New()
	retryImplID := uuid.New()
	const parentSHA = "p1p1p1p1p1p1p1p1p1p1p1p1p1p1p1p1p1p1p1p1"
	const retrySHA = "r2r2r2r2r2r2r2r2r2r2r2r2r2r2r2r2r2r2r2r2"

	repoRuns := &fakeRuns{
		runs: map[uuid.UUID]*run.Run{
			parentID: {ID: parentID, Repo: "x/y", InstallationID: int64Ptr(42)},
			retryID:  {ID: retryID, Repo: "x/y", InstallationID: int64Ptr(42), ParentRunID: &parentID, RetryAttempt: 1},
		},
		stages: map[uuid.UUID][]*run.Stage{
			parentID: {{ID: parentImplID, Type: run.StageTypeImplement, RunID: parentID}},
			retryID:  {{ID: retryImplID, Type: run.StageTypeImplement, RunID: retryID}},
		},
	}
	repoArts := &fakeArtifacts{byStage: map[uuid.UUID][]*artifact.Artifact{
		parentImplID: {prArtifact(parentImplID, parentSHA)},
		retryImplID:  {prArtifact(retryImplID, retrySHA)},
	}}
	gh := &fakeGitHub{}
	pub := auditcheckpublisher.New(auditcheckpublisher.Deps{
		GitHub: gh, Runs: repoRuns, Artifacts: repoArts,
		ExternalURL: "https://app.fishhawk.example.com",
	})

	if _, err := pub.Publish(context.Background(), parentID, stagecheck.StatePass, nil); err != nil {
		t.Fatalf("Publish(parent): %v", err)
	}
	if _, err := pub.Publish(context.Background(), retryID, stagecheck.StatePass, nil); err != nil {
		t.Fatalf("Publish(retry): %v", err)
	}
	if len(gh.calls) != 2 {
		t.Fatalf("expected 2 CreateCheckRun calls, got %d", len(gh.calls))
	}
	// Each call carries its own head_sha — the publisher is keyed
	// off the implement-stage artifact, not the run's lineage, so
	// the retry's call must name retrySHA and the parent's must
	// name parentSHA.
	if gh.calls[0].params.HeadSHA != parentSHA {
		t.Errorf("first call head_sha = %q, want %q", gh.calls[0].params.HeadSHA, parentSHA)
	}
	if gh.calls[1].params.HeadSHA != retrySHA {
		t.Errorf("second call head_sha = %q, want %q", gh.calls[1].params.HeadSHA, retrySHA)
	}
	// Details URLs route to the correct run page on each call too —
	// reviewers clicking through from GitHub get the right run.
	if !strings.Contains(gh.calls[0].params.DetailsURL, parentID.String()) {
		t.Errorf("parent details_url should reference parent run id: %q", gh.calls[0].params.DetailsURL)
	}
	if !strings.Contains(gh.calls[1].params.DetailsURL, retryID.String()) {
		t.Errorf("retry details_url should reference retry run id: %q", gh.calls[1].params.DetailsURL)
	}
}

// TestCheckRunPublisher_DoesNotRepublishParentOnRetry covers the
// case where a retry exists and the publisher is later invoked
// again on the *parent* run — e.g. an audit-log read triggers a
// re-compute on the parent for some reason. The publisher must
// still post against the parent's own head_sha rather than trying
// to be clever about "latest on PR." If it tried to publish the
// retry's sha for the parent's run id, the details_url would point
// at the wrong run page and reviewers chasing the GitHub link
// would see mismatched audit context.
func TestCheckRunPublisher_DoesNotRepublishParentOnRetry(t *testing.T) {
	parentID := uuid.New()
	retryID := uuid.New()
	parentImplID := uuid.New()
	retryImplID := uuid.New()
	const parentSHA = "p1p1p1p1p1p1p1p1p1p1p1p1p1p1p1p1p1p1p1p1"
	const retrySHA = "r2r2r2r2r2r2r2r2r2r2r2r2r2r2r2r2r2r2r2r2"

	repoRuns := &fakeRuns{
		runs: map[uuid.UUID]*run.Run{
			parentID: {ID: parentID, Repo: "x/y", InstallationID: int64Ptr(42)},
			retryID:  {ID: retryID, Repo: "x/y", InstallationID: int64Ptr(42), ParentRunID: &parentID, RetryAttempt: 1},
		},
		stages: map[uuid.UUID][]*run.Stage{
			parentID: {{ID: parentImplID, Type: run.StageTypeImplement, RunID: parentID}},
			retryID:  {{ID: retryImplID, Type: run.StageTypeImplement, RunID: retryID}},
		},
	}
	repoArts := &fakeArtifacts{byStage: map[uuid.UUID][]*artifact.Artifact{
		parentImplID: {prArtifact(parentImplID, parentSHA)},
		retryImplID:  {prArtifact(retryImplID, retrySHA)},
	}}
	gh := &fakeGitHub{}
	pub := auditcheckpublisher.New(auditcheckpublisher.Deps{
		GitHub: gh, Runs: repoRuns, Artifacts: repoArts,
		ExternalURL: "https://app.fishhawk.example.com",
	})

	// Publish retry first — simulates the most-recent retry
	// finishing and being audit-complete.
	if _, err := pub.Publish(context.Background(), retryID, stagecheck.StatePass, nil); err != nil {
		t.Fatalf("Publish(retry): %v", err)
	}
	// Now publish parent — a second audit read on the older run
	// must still route through parent's own head_sha.
	if _, err := pub.Publish(context.Background(), parentID, stagecheck.StatePass, nil); err != nil {
		t.Fatalf("Publish(parent): %v", err)
	}
	if len(gh.calls) != 2 {
		t.Fatalf("expected 2 CreateCheckRun calls; got %d", len(gh.calls))
	}
	// First call (retry) used retrySHA; second call (parent) must
	// use parentSHA — the publisher reads the artifact for the run
	// being published, not whichever was most recently published.
	if gh.calls[0].params.HeadSHA != retrySHA {
		t.Errorf("first call (retry) head_sha = %q, want %q", gh.calls[0].params.HeadSHA, retrySHA)
	}
	if gh.calls[1].params.HeadSHA != parentSHA {
		t.Errorf("second call (parent) head_sha = %q, want %q", gh.calls[1].params.HeadSHA, parentSHA)
	}
}

func TestNew_NilDepsReturnsNilPublisher(t *testing.T) {
	cases := []struct {
		name string
		d    auditcheckpublisher.Deps
	}{
		{"no github", auditcheckpublisher.Deps{Runs: &fakeRuns{}, Artifacts: &fakeArtifacts{}, ExternalURL: "x"}},
		{"no runs", auditcheckpublisher.Deps{GitHub: &fakeGitHub{}, Artifacts: &fakeArtifacts{}, ExternalURL: "x"}},
		{"no artifacts", auditcheckpublisher.Deps{GitHub: &fakeGitHub{}, Runs: &fakeRuns{}, ExternalURL: "x"}},
		{"no external url", auditcheckpublisher.Deps{GitHub: &fakeGitHub{}, Runs: &fakeRuns{}, Artifacts: &fakeArtifacts{}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if pub := auditcheckpublisher.New(tc.d); pub != nil {
				t.Errorf("expected nil; got %+v", pub)
			}
		})
	}
}

func TestPublish_NilReceiver_NoOp(t *testing.T) {
	var pub *auditcheckpublisher.Publisher
	ok, err := pub.Publish(context.Background(), uuid.New(), stagecheck.StatePass, nil)
	if err != nil {
		t.Errorf("nil receiver should return nil error; got %v", err)
	}
	if ok {
		t.Errorf("nil receiver should return ok=false")
	}
}

// --- Persistent-failure episodes (#993) ---

// TestPublish_OnDegraded_FiresOnceAtThreshold pins the once-per-episode
// contract: the callback fires exactly when the consecutive-failure
// streak reaches DefaultDegradedThreshold and stays silent on attempts
// past it.
func TestPublish_OnDegraded_FiresOnceAtThreshold(t *testing.T) {
	rec := &episodeCalls{}
	runID, gh, pub := callbackDeps(t, rec)
	gh.err = errors.New("401 Bad credentials")

	for i := 1; i <= auditcheckpublisher.DefaultDegradedThreshold+3; i++ {
		if _, err := pub.Publish(context.Background(), runID, stagecheck.StatePass, nil); err == nil {
			t.Fatalf("attempt %d: expected error", i)
		}
		want := 0
		if i >= auditcheckpublisher.DefaultDegradedThreshold {
			want = 1
		}
		if got := len(rec.degradedCalls()); got != want {
			t.Fatalf("after attempt %d: degraded calls = %d, want %d", i, got, want)
		}
	}
	d := rec.degradedCalls()[0]
	if d.runID != runID {
		t.Errorf("degraded run_id = %s, want %s", d.runID, runID)
	}
	if d.headSHA != "abc123" {
		t.Errorf("degraded head_sha = %q, want abc123", d.headSHA)
	}
	if d.attempts != auditcheckpublisher.DefaultDegradedThreshold {
		t.Errorf("degraded attempts = %d, want %d", d.attempts, auditcheckpublisher.DefaultDegradedThreshold)
	}
	if d.lastErr == nil || !strings.Contains(d.lastErr.Error(), "401") {
		t.Errorf("degraded last_err should wrap the GitHub error: %v", d.lastErr)
	}
	if got := len(rec.recoveredCalls()); got != 0 {
		t.Errorf("recovered calls = %d, want 0 (never succeeded)", got)
	}
}

// TestPublish_SuccessMidStreak_ResetsCount: a success before the
// threshold clears the streak, so no degraded callback ever fires
// even though the total failure count crosses the threshold.
func TestPublish_SuccessMidStreak_ResetsCount(t *testing.T) {
	rec := &episodeCalls{}
	runID, gh, pub := callbackDeps(t, rec)

	gh.err = errors.New("boom")
	for i := 0; i < auditcheckpublisher.DefaultDegradedThreshold-1; i++ {
		_, _ = pub.Publish(context.Background(), runID, stagecheck.StatePass, nil)
	}
	gh.err = nil
	if ok, err := pub.Publish(context.Background(), runID, stagecheck.StatePass, nil); err != nil || !ok {
		t.Fatalf("mid-streak success: ok=%v err=%v", ok, err)
	}
	// Fail again with a DIFFERENT state (same state would dedup-skip
	// against the just-recorded success and never reach GitHub).
	gh.err = errors.New("boom")
	for i := 0; i < auditcheckpublisher.DefaultDegradedThreshold-1; i++ {
		_, _ = pub.Publish(context.Background(), runID, stagecheck.StateFail, nil)
	}
	if got := len(rec.degradedCalls()); got != 0 {
		t.Fatalf("degraded calls = %d, want 0 (success reset the streak)", got)
	}
}

// TestPublish_RecoveryAfterDegradation: success after degradation
// invokes OnRecovered carrying the streak it cleared, and a fresh
// failure streak afterwards starts a NEW episode that degrades again.
func TestPublish_RecoveryAfterDegradation(t *testing.T) {
	rec := &episodeCalls{}
	runID, gh, pub := callbackDeps(t, rec)

	gh.err = errors.New("boom")
	for i := 0; i < auditcheckpublisher.DefaultDegradedThreshold; i++ {
		_, _ = pub.Publish(context.Background(), runID, stagecheck.StatePass, nil)
	}
	if got := len(rec.degradedCalls()); got != 1 {
		t.Fatalf("degraded calls = %d, want 1", got)
	}

	gh.err = nil
	if ok, err := pub.Publish(context.Background(), runID, stagecheck.StatePass, nil); err != nil || !ok {
		t.Fatalf("recovery publish: ok=%v err=%v", ok, err)
	}
	recovered := rec.recoveredCalls()
	if len(recovered) != 1 {
		t.Fatalf("recovered calls = %d, want 1", len(recovered))
	}
	if recovered[0].runID != runID || recovered[0].headSHA != "abc123" {
		t.Errorf("recovered call = %+v", recovered[0])
	}
	if recovered[0].attempts != auditcheckpublisher.DefaultDegradedThreshold {
		t.Errorf("recovered attempts = %d, want %d", recovered[0].attempts, auditcheckpublisher.DefaultDegradedThreshold)
	}

	// A fresh streak (different state so the dedup cache doesn't
	// short-circuit) is a new episode and degrades independently.
	gh.err = errors.New("boom again")
	for i := 0; i < auditcheckpublisher.DefaultDegradedThreshold; i++ {
		_, _ = pub.Publish(context.Background(), runID, stagecheck.StateFail, nil)
	}
	if got := len(rec.degradedCalls()); got != 2 {
		t.Fatalf("degraded calls after second streak = %d, want 2", got)
	}
}

// TestPublish_CleanSuccess_InvokesOnRecoveredWithZeroAttempts pins the
// always-invoke contract OnRecovered's doc promises: the durable
// open-episode decision belongs to the callee, so even a success with
// no in-process streak (e.g. right after a daemon restart) reports.
func TestPublish_CleanSuccess_InvokesOnRecoveredWithZeroAttempts(t *testing.T) {
	rec := &episodeCalls{}
	runID, _, pub := callbackDeps(t, rec)

	if ok, err := pub.Publish(context.Background(), runID, stagecheck.StatePass, nil); err != nil || !ok {
		t.Fatalf("publish: ok=%v err=%v", ok, err)
	}
	recovered := rec.recoveredCalls()
	if len(recovered) != 1 {
		t.Fatalf("recovered calls = %d, want 1", len(recovered))
	}
	if recovered[0].attempts != 0 {
		t.Errorf("attempts = %d, want 0", recovered[0].attempts)
	}
}

// TestPublish_SkipAndReadErrorPaths_DontCount: only the CreateCheckRun
// attempt proper advances the streak — skip paths (no PR artifact) and
// GetRun read errors stay invisible no matter how often they repeat.
func TestPublish_SkipAndReadErrorPaths_DontCount(t *testing.T) {
	rec := &episodeCalls{}
	runID := uuid.New()
	implID := uuid.New()
	repoRuns := &fakeRuns{
		runs: map[uuid.UUID]*run.Run{runID: {
			ID: runID, Repo: "x/y", InstallationID: int64Ptr(42),
		}},
		stages: map[uuid.UUID][]*run.Stage{runID: {
			{ID: implID, Type: run.StageTypeImplement, RunID: runID},
		}},
	}
	repoArts := &fakeArtifacts{byStage: map[uuid.UUID][]*artifact.Artifact{}}
	gh := &fakeGitHub{err: errors.New("boom")}
	pub := auditcheckpublisher.New(auditcheckpublisher.Deps{
		GitHub: gh, Runs: repoRuns, Artifacts: repoArts,
		ExternalURL: "https://app.fishhawk.example.com",
		OnDegraded:  rec.onDegraded,
		OnRecovered: rec.onRecovered,
	})

	// Skip path: no PR artifact yet — repeat well past the threshold.
	for i := 0; i < auditcheckpublisher.DefaultDegradedThreshold+2; i++ {
		if ok, err := pub.Publish(context.Background(), runID, stagecheck.StatePass, nil); ok || err != nil {
			t.Fatalf("skip publish: ok=%v err=%v", ok, err)
		}
	}
	// Read-error path: GetRun failing is not a publish attempt.
	repoRuns.getErr = errors.New("db down")
	for i := 0; i < auditcheckpublisher.DefaultDegradedThreshold+2; i++ {
		if _, err := pub.Publish(context.Background(), runID, stagecheck.StatePass, nil); err == nil {
			t.Fatal("expected GetRun error")
		}
	}
	repoRuns.getErr = nil
	if got := len(rec.degradedCalls()); got != 0 {
		t.Fatalf("degraded calls = %d, want 0 (no CreateCheckRun attempted)", got)
	}

	// Once the artifact lands, the streak starts from zero and fires
	// exactly at the threshold.
	repoArts.byStage[implID] = []*artifact.Artifact{prArtifact(implID, "abc123")}
	for i := 0; i < auditcheckpublisher.DefaultDegradedThreshold; i++ {
		_, _ = pub.Publish(context.Background(), runID, stagecheck.StatePass, nil)
	}
	if got := len(rec.degradedCalls()); got != 1 {
		t.Fatalf("degraded calls = %d, want 1", got)
	}
	if got := rec.degradedCalls()[0].attempts; got != auditcheckpublisher.DefaultDegradedThreshold {
		t.Errorf("attempts = %d, want %d (skips must not have counted)", got, auditcheckpublisher.DefaultDegradedThreshold)
	}
}

// TestPublish_EpisodesKeyedPerRun: two runs sharing repo AND head_sha
// (the #993 amendment case) have independent failure episodes — run
// A's sub-threshold streak never bleeds into run B's count, and the
// degraded callback names the run that actually crossed.
func TestPublish_EpisodesKeyedPerRun(t *testing.T) {
	rec := &episodeCalls{}
	runA, runB := uuid.New(), uuid.New()
	implA, implB := uuid.New(), uuid.New()
	const sharedSHA = "feedfeedfeedfeedfeedfeedfeedfeedfeedfeed"
	repoRuns := &fakeRuns{
		runs: map[uuid.UUID]*run.Run{
			runA: {ID: runA, Repo: "x/y", InstallationID: int64Ptr(42)},
			runB: {ID: runB, Repo: "x/y", InstallationID: int64Ptr(42)},
		},
		stages: map[uuid.UUID][]*run.Stage{
			runA: {{ID: implA, Type: run.StageTypeImplement, RunID: runA}},
			runB: {{ID: implB, Type: run.StageTypeImplement, RunID: runB}},
		},
	}
	repoArts := &fakeArtifacts{byStage: map[uuid.UUID][]*artifact.Artifact{
		implA: {prArtifact(implA, sharedSHA)},
		implB: {prArtifact(implB, sharedSHA)},
	}}
	gh := &fakeGitHub{err: errors.New("boom")}
	pub := auditcheckpublisher.New(auditcheckpublisher.Deps{
		GitHub: gh, Runs: repoRuns, Artifacts: repoArts,
		ExternalURL: "https://app.fishhawk.example.com",
		OnDegraded:  rec.onDegraded,
		OnRecovered: rec.onRecovered,
	})

	// Run A: one short of the threshold. Run B: one short, too. A
	// shared (repo, head_sha) key would have crossed long ago.
	for i := 0; i < auditcheckpublisher.DefaultDegradedThreshold-1; i++ {
		_, _ = pub.Publish(context.Background(), runA, stagecheck.StatePass, nil)
		_, _ = pub.Publish(context.Background(), runB, stagecheck.StatePass, nil)
	}
	if got := len(rec.degradedCalls()); got != 0 {
		t.Fatalf("degraded calls = %d, want 0 (episodes must be per-run)", got)
	}

	// Run B alone crosses; the callback must name run B.
	_, _ = pub.Publish(context.Background(), runB, stagecheck.StatePass, nil)
	degraded := rec.degradedCalls()
	if len(degraded) != 1 {
		t.Fatalf("degraded calls = %d, want 1", len(degraded))
	}
	if degraded[0].runID != runB {
		t.Errorf("degraded run_id = %s, want run B %s", degraded[0].runID, runB)
	}
	if degraded[0].headSHA != sharedSHA {
		t.Errorf("degraded head_sha = %q", degraded[0].headSHA)
	}
}

// TestPublish_DedupHit_ClosesOpenEpisode: run A publishes successfully
// first and records the (repo, head_sha) dedup cache; run B — same
// repo AND head, with an open degraded episode — then publishes the
// same state. The dedup no-op must still clear B's episode and fire
// OnRecovered with B's streak length, otherwise B's degraded entry
// would never get its paired recovered entry.
func TestPublish_DedupHit_ClosesOpenEpisode(t *testing.T) {
	rec := &episodeCalls{}
	runA, runB := uuid.New(), uuid.New()
	implA, implB := uuid.New(), uuid.New()
	const sharedSHA = "feedfeedfeedfeedfeedfeedfeedfeedfeedfeed"
	repoRuns := &fakeRuns{
		runs: map[uuid.UUID]*run.Run{
			runA: {ID: runA, Repo: "x/y", InstallationID: int64Ptr(42)},
			runB: {ID: runB, Repo: "x/y", InstallationID: int64Ptr(42)},
		},
		stages: map[uuid.UUID][]*run.Stage{
			runA: {{ID: implA, Type: run.StageTypeImplement, RunID: runA}},
			runB: {{ID: implB, Type: run.StageTypeImplement, RunID: runB}},
		},
	}
	repoArts := &fakeArtifacts{byStage: map[uuid.UUID][]*artifact.Artifact{
		implA: {prArtifact(implA, sharedSHA)},
		implB: {prArtifact(implB, sharedSHA)},
	}}
	gh := &fakeGitHub{err: errors.New("boom")}
	pub := auditcheckpublisher.New(auditcheckpublisher.Deps{
		GitHub: gh, Runs: repoRuns, Artifacts: repoArts,
		ExternalURL: "https://app.fishhawk.example.com",
		OnDegraded:  rec.onDegraded,
		OnRecovered: rec.onRecovered,
	})

	// Run B degrades against the shared head.
	for i := 0; i < auditcheckpublisher.DefaultDegradedThreshold; i++ {
		_, _ = pub.Publish(context.Background(), runB, stagecheck.StatePass, nil)
	}
	if got := len(rec.degradedCalls()); got != 1 {
		t.Fatalf("degraded calls = %d, want 1", got)
	}

	// GitHub recovers; run A publishes clean first, filling the
	// (repo, head_sha) dedup cache before B ever publishes itself.
	gh.err = nil
	if ok, err := pub.Publish(context.Background(), runA, stagecheck.StatePass, nil); err != nil || !ok {
		t.Fatalf("run A publish: ok=%v err=%v", ok, err)
	}
	ghCalls := len(gh.calls)

	// Run B's next publish is a dedup no-op — no GitHub call — but it
	// must still close B's open episode.
	published, err := pub.Publish(context.Background(), runB, stagecheck.StatePass, nil)
	if err != nil || published {
		t.Fatalf("run B dedup publish: published=%v err=%v", published, err)
	}
	if got := len(gh.calls); got != ghCalls {
		t.Fatalf("dedup hit hit GitHub: calls = %d, want %d", got, ghCalls)
	}
	recovered := rec.recoveredCalls()
	if len(recovered) != 2 {
		t.Fatalf("recovered calls = %d, want 2 (run A clean + run B dedup)", len(recovered))
	}
	last := recovered[len(recovered)-1]
	if last.runID != runB {
		t.Errorf("recovered run_id = %s, want run B %s", last.runID, runB)
	}
	if last.attempts != auditcheckpublisher.DefaultDegradedThreshold {
		t.Errorf("recovered attempts = %d, want %d (B's cleared streak)", last.attempts, auditcheckpublisher.DefaultDegradedThreshold)
	}

	// The episode is gone: a further dedup hit reports a zero streak.
	_, _ = pub.Publish(context.Background(), runB, stagecheck.StatePass, nil)
	recovered = rec.recoveredCalls()
	if got := recovered[len(recovered)-1].attempts; got != 0 {
		t.Errorf("post-close recovered attempts = %d, want 0 (episode not cleared)", got)
	}
}

// TestPublish_NilCallbacks_Safe: a publisher without the optional
// callbacks survives a full degrade → recover cycle untouched.
func TestPublish_NilCallbacks_Safe(t *testing.T) {
	runID, gh, pub := happyDeps(t)
	gh.err = errors.New("boom")
	for i := 0; i < auditcheckpublisher.DefaultDegradedThreshold+1; i++ {
		if _, err := pub.Publish(context.Background(), runID, stagecheck.StatePass, nil); err == nil {
			t.Fatal("expected error")
		}
	}
	gh.err = nil
	if ok, err := pub.Publish(context.Background(), runID, stagecheck.StatePass, nil); err != nil || !ok {
		t.Fatalf("recovery publish: ok=%v err=%v", ok, err)
	}
}

// TestPublish_Concurrent_CallbacksOutsideMutex drives concurrent
// Publish calls under -race with a degraded callback that RE-ENTERS
// the publisher. If the implementation invoked callbacks while
// holding p.mu, the nested Publish would deadlock on the
// non-reentrant mutex and the test would time out.
func TestPublish_Concurrent_CallbacksOutsideMutex(t *testing.T) {
	rec := &episodeCalls{}
	runID, gh, pub := callbackDeps(t, rec)
	gh.err = errors.New("boom")
	var reentered sync.WaitGroup
	reentered.Add(1)
	rec.onDegradedHook = func() {
		// Re-enter the publisher from inside the callback: this
		// acquires p.mu and deadlocks if the callback runs locked.
		_, _ = pub.Publish(context.Background(), runID, stagecheck.StateFail, nil)
		reentered.Done()
	}

	const goroutines = 8
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < auditcheckpublisher.DefaultDegradedThreshold; i++ {
				_, _ = pub.Publish(context.Background(), runID, stagecheck.StatePass, nil)
			}
		}()
	}
	wg.Wait()
	reentered.Wait()
	if got := len(rec.degradedCalls()); got != 1 {
		t.Fatalf("degraded calls = %d, want exactly 1 across all goroutines", got)
	}
}

// --- helpers ---

func happyDeps(t *testing.T) (uuid.UUID, *fakeGitHub, *auditcheckpublisher.Publisher) {
	t.Helper()
	runID := uuid.New()
	implID := uuid.New()
	repoRuns := &fakeRuns{
		runs: map[uuid.UUID]*run.Run{runID: {
			ID: runID, Repo: "x/y", InstallationID: int64Ptr(42),
		}},
		stages: map[uuid.UUID][]*run.Stage{runID: {
			{ID: implID, Type: run.StageTypeImplement, RunID: runID},
		}},
	}
	repoArts := &fakeArtifacts{byStage: map[uuid.UUID][]*artifact.Artifact{
		implID: {prArtifact(implID, "abc123")},
	}}
	gh := &fakeGitHub{}
	pub := auditcheckpublisher.New(auditcheckpublisher.Deps{
		GitHub: gh, Runs: repoRuns, Artifacts: repoArts,
		ExternalURL: "https://app.fishhawk.example.com",
	})
	if pub == nil {
		t.Fatal("publisher nil")
	}
	return runID, gh, pub
}

// callbackDeps is happyDeps with the #993 episode callbacks wired to
// a recorder.
func callbackDeps(t *testing.T, rec *episodeCalls) (uuid.UUID, *fakeGitHub, *auditcheckpublisher.Publisher) {
	t.Helper()
	runID := uuid.New()
	implID := uuid.New()
	repoRuns := &fakeRuns{
		runs: map[uuid.UUID]*run.Run{runID: {
			ID: runID, Repo: "x/y", InstallationID: int64Ptr(42),
		}},
		stages: map[uuid.UUID][]*run.Stage{runID: {
			{ID: implID, Type: run.StageTypeImplement, RunID: runID},
		}},
	}
	repoArts := &fakeArtifacts{byStage: map[uuid.UUID][]*artifact.Artifact{
		implID: {prArtifact(implID, "abc123")},
	}}
	gh := &fakeGitHub{}
	pub := auditcheckpublisher.New(auditcheckpublisher.Deps{
		GitHub: gh, Runs: repoRuns, Artifacts: repoArts,
		ExternalURL: "https://app.fishhawk.example.com",
		OnDegraded:  rec.onDegraded,
		OnRecovered: rec.onRecovered,
	})
	if pub == nil {
		t.Fatal("publisher nil")
	}
	return runID, gh, pub
}

// episodeCalls records OnDegraded / OnRecovered invocations.
// onDegradedHook, when set, runs inside the callback (used to prove
// callbacks execute outside the publisher's mutex).
type episodeCalls struct {
	mu             sync.Mutex
	degraded       []episodeCall
	recovered      []episodeCall
	onDegradedHook func()
}

type episodeCall struct {
	runID    uuid.UUID
	headSHA  string
	attempts int
	lastErr  error
}

func (r *episodeCalls) onDegraded(_ context.Context, runID uuid.UUID, headSHA string, attempts int, lastErr error) {
	r.mu.Lock()
	r.degraded = append(r.degraded, episodeCall{runID: runID, headSHA: headSHA, attempts: attempts, lastErr: lastErr})
	hook := r.onDegradedHook
	r.mu.Unlock()
	if hook != nil {
		hook()
	}
}

func (r *episodeCalls) onRecovered(_ context.Context, runID uuid.UUID, headSHA string, attempts int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.recovered = append(r.recovered, episodeCall{runID: runID, headSHA: headSHA, attempts: attempts})
}

func (r *episodeCalls) degradedCalls() []episodeCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]episodeCall{}, r.degraded...)
}

func (r *episodeCalls) recoveredCalls() []episodeCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]episodeCall{}, r.recovered...)
}

// Keep state constant so only the recorded target can cause a new post.
func TestPublish_PrefersFixupPushedHeadOverArtifact(t *testing.T) {
	runID := uuid.New()
	implID := uuid.New()
	repoRuns := &fakeRuns{
		runs: map[uuid.UUID]*run.Run{runID: {
			ID: runID, Repo: "x/y", InstallationID: int64Ptr(42),
		}},
		stages: map[uuid.UUID][]*run.Stage{runID: {
			{ID: implID, Type: run.StageTypeImplement, RunID: runID},
		}},
	}
	repoArts := &fakeArtifacts{byStage: map[uuid.UUID][]*artifact.Artifact{
		implID: {prArtifact(implID, "H")},
	}}
	for name, throughS2 := range map[string]bool{"F_to_P": false, "F_to_S2_to_P": true} {
		t.Run(name, func(t *testing.T) {
			aud := &fakeAuditReader{byCat: map[string][]*audit.Entry{
				"pull_request_opened": {headEntry("pull_request_opened", "H", 1)},
			}}
			gh := &fakeGitHub{}
			pub := auditcheckpublisher.New(auditcheckpublisher.Deps{
				GitHub: gh, Runs: repoRuns, Artifacts: repoArts, Audit: aud,
				ExternalURL: "https://app.fishhawk.example.com",
			})
			publish := func(category, want string, seq int64, wantPublished bool) {
				t.Helper()
				if category != "" {
					aud.byCat[category] = append(aud.byCat[category], headEntry(category, want, seq))
				}
				count := len(gh.calls)
				if wantPublished {
					count++
				}
				published, err := pub.Publish(context.Background(), runID, stagecheck.StatePass, nil)
				if err != nil || published != wantPublished || len(gh.calls) != count {
					t.Fatalf("%s: published=%v err=%v calls=%d, want published=%v calls=%d", want, published, err, len(gh.calls), wantPublished, count)
				}
				if got := gh.calls[count-1].params.HeadSHA; got != want {
					t.Errorf("posted at %q, want %q", got, want)
				}
			}
			publish("acceptance_scenarios_pushed", "S1", 2, true)
			publish("fixup_pushed", "F", 3, true)
			publish("", "F", 0, false)
			if throughS2 {
				publish("acceptance_scenarios_pushed", "S2", 4, true)
			}
			publish("pull_request_opened", "P", 5, true)
		})
	}
}

// TestPublish_NoAuditHead_FallsBackToArtifact proves the fallback branch: an
// Audit dep that records no head_sha degrades to the PR-open artifact head.
func TestPublish_NoAuditHead_FallsBackToArtifact(t *testing.T) {
	runID := uuid.New()
	implID := uuid.New()
	repoRuns := &fakeRuns{
		runs: map[uuid.UUID]*run.Run{runID: {
			ID: runID, Repo: "x/y", InstallationID: int64Ptr(42),
		}},
		stages: map[uuid.UUID][]*run.Stage{runID: {
			{ID: implID, Type: run.StageTypeImplement, RunID: runID},
		}},
	}
	repoArts := &fakeArtifacts{byStage: map[uuid.UUID][]*artifact.Artifact{
		implID: {prArtifact(implID, "abc123")},
	}}
	aud := &fakeAuditReader{byCat: map[string][]*audit.Entry{}} // no head entries
	gh := &fakeGitHub{}
	pub := auditcheckpublisher.New(auditcheckpublisher.Deps{
		GitHub: gh, Runs: repoRuns, Artifacts: repoArts, Audit: aud,
		ExternalURL: "https://app.fishhawk.example.com",
	})
	if pub == nil {
		t.Fatal("publisher nil")
	}
	if _, err := pub.Publish(context.Background(), runID, stagecheck.StatePass, nil); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if len(gh.calls) != 1 {
		t.Fatalf("expected 1 call, got %d", len(gh.calls))
	}
	if got := gh.calls[0].params.HeadSHA; got != "abc123" {
		t.Errorf("head_sha = %q; want artifact fallback %q", got, "abc123")
	}
}

// TestPublish_AuditReadError_Propagates proves the defensive branch: a read
// error resolving the audit head surfaces as a Publish error (never a silent
// publish to a stale head).
func TestPublish_AuditReadError_Propagates(t *testing.T) {
	runID := uuid.New()
	implID := uuid.New()
	repoRuns := &fakeRuns{
		runs: map[uuid.UUID]*run.Run{runID: {
			ID: runID, Repo: "x/y", InstallationID: int64Ptr(42),
		}},
		stages: map[uuid.UUID][]*run.Stage{runID: {
			{ID: implID, Type: run.StageTypeImplement, RunID: runID},
		}},
	}
	repoArts := &fakeArtifacts{byStage: map[uuid.UUID][]*artifact.Artifact{
		implID: {prArtifact(implID, "abc123")},
	}}
	aud := &fakeAuditReader{err: errors.New("boom")}
	gh := &fakeGitHub{}
	pub := auditcheckpublisher.New(auditcheckpublisher.Deps{
		GitHub: gh, Runs: repoRuns, Artifacts: repoArts, Audit: aud,
		ExternalURL: "https://app.fishhawk.example.com",
	})
	if pub == nil {
		t.Fatal("publisher nil")
	}
	if _, err := pub.Publish(context.Background(), runID, stagecheck.StatePass, nil); err == nil {
		t.Fatal("expected a Publish error from the audit read failure")
	}
	if len(gh.calls) != 0 {
		t.Errorf("expected no GitHub call on a head-resolution error, got %d", len(gh.calls))
	}
}

// headEntry builds a head-report audit entry carrying a head_sha payload.
func headEntry(category, headSHA string, seq int64) *audit.Entry {
	payload, _ := json.Marshal(map[string]any{"head_sha": headSHA})
	return &audit.Entry{Category: category, Sequence: seq, Payload: payload}
}

// fakeAuditReader is a minimal auditcheckpublisher.AuditReader for the #1682
// head-resolution tests.
type fakeAuditReader struct {
	byCat map[string][]*audit.Entry
	err   error
}

func (f *fakeAuditReader) ListForRunByCategory(_ context.Context, _ uuid.UUID, category string) ([]*audit.Entry, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.byCat[category], nil
}

func int64Ptr(v int64) *int64 { return &v }

func prArtifact(stageID uuid.UUID, headSHA string) *artifact.Artifact {
	body, _ := json.Marshal(map[string]any{
		"pr_number": 1, "pr_url": "https://github.com/x/y/pull/1",
		"branch": "feat", "head_sha": headSHA, "base_sha": "0",
		"title": "t", "files_changed_count": 1,
	})
	return &artifact.Artifact{
		ID:        uuid.New(),
		StageID:   stageID,
		Kind:      artifact.KindPullRequest,
		Content:   body,
		CreatedAt: time.Now().UTC(),
	}
}

// --- fakes ---

type checkRunCall struct {
	scope  forge.CredentialScope
	repo   forge.RepoRef
	params forge.CreateCheckRunParams
}

type fakeGitHub struct {
	mu    sync.Mutex
	calls []checkRunCall
	err   error
}

func (f *fakeGitHub) CreateCheckRun(_ context.Context, scope forge.CredentialScope, repo forge.RepoRef, p forge.CreateCheckRunParams) (*forge.CreateCheckRunResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, checkRunCall{scope: scope, repo: repo, params: p})
	if f.err != nil {
		return nil, f.err
	}
	return &forge.CreateCheckRunResult{ID: 1}, nil
}

// fakeGitLab is a minimal auditcheckpublisher.GitLabStatusForge for the
// gitlab_ci routing tests (#1861). ResolveRepoScope returns `scope` (or
// `resolveErr`); CreateCheckRun records the (scope, repo, params) triple the
// publisher routed to GitLab.
type fakeGitLab struct {
	mu         sync.Mutex
	scope      forge.CredentialScope
	resolveErr error
	calls      []checkRunCall
	err        error
}

func (f *fakeGitLab) ResolveRepoScope(_ context.Context, _ forge.RepoRef) (forge.CredentialScope, error) {
	if f.resolveErr != nil {
		return forge.CredentialScope{}, f.resolveErr
	}
	return f.scope, nil
}

func (f *fakeGitLab) CreateCheckRun(_ context.Context, scope forge.CredentialScope, repo forge.RepoRef, p forge.CreateCheckRunParams) (*forge.CreateCheckRunResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, checkRunCall{scope: scope, repo: repo, params: p})
	if f.err != nil {
		return nil, f.err
	}
	return &forge.CreateCheckRunResult{ID: 1}, nil
}

type fakeRuns struct {
	run.Repository
	runs    map[uuid.UUID]*run.Run
	stages  map[uuid.UUID][]*run.Stage
	getErr  error
	listErr error
}

func (f *fakeRuns) GetRun(_ context.Context, id uuid.UUID) (*run.Run, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	r, ok := f.runs[id]
	if !ok {
		return nil, run.ErrNotFound
	}
	return r, nil
}

func (f *fakeRuns) ListStagesForRun(_ context.Context, runID uuid.UUID) ([]*run.Stage, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.stages[runID], nil
}

type fakeArtifacts struct {
	artifact.Repository
	byStage map[uuid.UUID][]*artifact.Artifact
}

func (f *fakeArtifacts) ListForStage(_ context.Context, stageID uuid.UUID) ([]*artifact.Artifact, error) {
	return f.byStage[stageID], nil
}

// --- #3092: decomposition resolutions in the published summary ---

// newResolutionPublisher builds the minimal pass-publishing fixture the three
// resolution tests below share.
func newResolutionPublisher(t *testing.T) (uuid.UUID, *fakeGitHub, *auditcheckpublisher.Publisher) {
	t.Helper()
	runID := uuid.New()
	implID := uuid.New()
	implRow := &run.Stage{ID: implID, Type: run.StageTypeImplement, RunID: runID}
	repoRuns := &fakeRuns{
		runs: map[uuid.UUID]*run.Run{runID: {
			ID: runID, Repo: "x/y", InstallationID: int64Ptr(42),
		}},
		stages: map[uuid.UUID][]*run.Stage{runID: {implRow}},
	}
	repoArts := &fakeArtifacts{byStage: map[uuid.UUID][]*artifact.Artifact{
		implID: {prArtifact(implID, "abc123")},
	}}
	gh := &fakeGitHub{}
	pub := auditcheckpublisher.New(auditcheckpublisher.Deps{
		GitHub:      gh,
		Runs:        repoRuns,
		Artifacts:   repoArts,
		ExternalURL: "https://app.fishhawk.example.com",
	})
	if pub == nil {
		t.Fatal("expected publisher; got nil")
	}
	return runID, gh, pub
}

// A pass carrying a Resolution NAMES the satisfying child run ids in the Check
// Run summary, so an auditor can follow the resolution chain from the forge.
func TestPublishResult_PassSummaryNamesResolvingChildRuns(t *testing.T) {
	runID, gh, pub := newResolutionPublisher(t)
	childA, childB := uuid.New().String(), uuid.New().String()
	res := []auditcomplete.Resolution{{
		Kind:        auditcomplete.ResolvedTraceFromChildren,
		StageID:     uuid.New(),
		ChildRunIDs: []string{childA, childB},
		Detail:      "resolved",
	}}
	if _, err := pub.PublishResult(context.Background(), runID, stagecheck.StatePass, nil, res); err != nil {
		t.Fatalf("PublishResult: %v", err)
	}
	if len(gh.calls) != 1 {
		t.Fatalf("expected 1 call, got %d", len(gh.calls))
	}
	summary := gh.calls[0].params.OutputSummary
	for _, id := range []string{childA, childB} {
		if !strings.Contains(summary, id) {
			t.Errorf("pass summary must name child run %s; got:\n%s", id, summary)
		}
	}
}

// A pass with NO resolutions keeps the pre-#3092 summary byte-identical.
func TestPublishResult_PassSummaryUnchangedWithoutResolutions(t *testing.T) {
	runID, gh, pub := newResolutionPublisher(t)
	if _, err := pub.PublishResult(context.Background(), runID, stagecheck.StatePass, nil, nil); err != nil {
		t.Fatalf("PublishResult: %v", err)
	}
	const want = "Audit chain is intact: plan, traces (raw + redacted), and pull request all present, audit chain verifies."
	if got := gh.calls[0].params.OutputSummary; got != want {
		t.Fatalf("no-resolution pass summary must be byte-identical to the pre-#3092 text.\n got: %q\nwant: %q", got, want)
	}
}

// A children_pending item renders through the existing failure-summary loop.
func TestPublishResult_ChildrenPendingRendersInSummary(t *testing.T) {
	runID, gh, pub := newResolutionPublisher(t)
	missing := []auditcomplete.MissingItem{{
		Kind:   auditcomplete.MissingChildrenPending,
		Detail: "decomposition child run abcd1234 implement stage ef567890 is still running",
	}}
	if _, err := pub.PublishResult(context.Background(), runID, stagecheck.StateFail, missing, nil); err != nil {
		t.Fatalf("PublishResult: %v", err)
	}
	summary := gh.calls[0].params.OutputSummary
	if !strings.Contains(summary, string(auditcomplete.MissingChildrenPending)) ||
		!strings.Contains(summary, "abcd1234") {
		t.Fatalf("failure summary must render the children_pending kind and detail; got:\n%s", summary)
	}
}

// --- E64.14 / #3109: head-override publish (operator-vouch path) ---

// TestPublishResultAtHeadOverridesResolvedHead proves the override branch: with
// a DIFFERENT head-report entry recorded, a non-empty override publishes the
// Check Run AT the override sha, not the audit-recorded head. The override sha
// is seeded BY CONSTRUCTION as a value distinct from every head-report entry so
// the RED under a deleted override branch lands on the head assertion, not on
// fixture setup.
func TestPublishResultAtHeadOverridesResolvedHead(t *testing.T) {
	runID := uuid.New()
	implID := uuid.New()
	repoRuns := &fakeRuns{
		runs: map[uuid.UUID]*run.Run{runID: {
			ID: runID, Repo: "x/y", InstallationID: int64Ptr(42),
		}},
		stages: map[uuid.UUID][]*run.Stage{runID: {
			{ID: implID, Type: run.StageTypeImplement, RunID: runID},
		}},
	}
	repoArts := &fakeArtifacts{byStage: map[uuid.UUID][]*artifact.Artifact{
		implID: {prArtifact(implID, "auditrecordedhead")},
	}}
	aud := &fakeAuditReader{byCat: map[string][]*audit.Entry{
		"pull_request_opened": {headEntry("pull_request_opened", "auditrecordedhead", 1)},
	}}
	gh := &fakeGitHub{}
	pub := auditcheckpublisher.New(auditcheckpublisher.Deps{
		GitHub: gh, Runs: repoRuns, Artifacts: repoArts, Audit: aud,
		ExternalURL: "https://app.fishhawk.example.com",
	})
	if pub == nil {
		t.Fatal("publisher nil")
	}

	const override = "operatorvouchedsha"
	published, err := pub.PublishResultAtHead(context.Background(), runID, stagecheck.StatePass, nil, nil, override)
	if err != nil {
		t.Fatalf("PublishResultAtHead: %v", err)
	}
	if !published {
		t.Fatal("expected published=true")
	}
	if len(gh.calls) != 1 {
		t.Fatalf("expected 1 call, got %d", len(gh.calls))
	}
	if got := gh.calls[0].params.HeadSHA; got != override {
		t.Errorf("head_sha = %q; want the override %q (not the audit-recorded head)", got, override)
	}
}

// TestPublishResultAtHeadEmptyOverrideUnchanged proves the delegation is
// byte-identical: an empty override resolves the head exactly as the pre-#3109
// PublishResult did (the newest audit-recorded head), so every current caller
// is unaffected.
func TestPublishResultAtHeadEmptyOverrideUnchanged(t *testing.T) {
	runID := uuid.New()
	implID := uuid.New()
	repoRuns := &fakeRuns{
		runs: map[uuid.UUID]*run.Run{runID: {
			ID: runID, Repo: "x/y", InstallationID: int64Ptr(42),
		}},
		stages: map[uuid.UUID][]*run.Stage{runID: {
			{ID: implID, Type: run.StageTypeImplement, RunID: runID},
		}},
	}
	repoArts := &fakeArtifacts{byStage: map[uuid.UUID][]*artifact.Artifact{
		implID: {prArtifact(implID, "stalehead")},
	}}
	aud := &fakeAuditReader{byCat: map[string][]*audit.Entry{
		"fixup_pushed": {headEntry("fixup_pushed", "freshhead", 5)},
	}}
	gh := &fakeGitHub{}
	pub := auditcheckpublisher.New(auditcheckpublisher.Deps{
		GitHub: gh, Runs: repoRuns, Artifacts: repoArts, Audit: aud,
		ExternalURL: "https://app.fishhawk.example.com",
	})
	if pub == nil {
		t.Fatal("publisher nil")
	}
	if _, err := pub.PublishResultAtHead(context.Background(), runID, stagecheck.StatePass, nil, nil, ""); err != nil {
		t.Fatalf("PublishResultAtHead: %v", err)
	}
	if len(gh.calls) != 1 {
		t.Fatalf("expected 1 call, got %d", len(gh.calls))
	}
	if got := gh.calls[0].params.HeadSHA; got != "freshhead" {
		t.Errorf("head_sha = %q; want the resolved fixup_pushed head %q (empty override must not change resolution)", got, "freshhead")
	}
}

// TestPublishResultAtHeadOverrideDedupsAtOverride proves the dedup cache keys on
// the RESOLVED (overridden) head: a second publish at the same override + state
// is a no-op, and the episode/dedup machinery follows the override with no
// special-casing.
func TestPublishResultAtHeadOverrideDedupsAtOverride(t *testing.T) {
	runID := uuid.New()
	implID := uuid.New()
	repoRuns := &fakeRuns{
		runs: map[uuid.UUID]*run.Run{runID: {
			ID: runID, Repo: "x/y", InstallationID: int64Ptr(42),
		}},
		stages: map[uuid.UUID][]*run.Stage{runID: {
			{ID: implID, Type: run.StageTypeImplement, RunID: runID},
		}},
	}
	repoArts := &fakeArtifacts{byStage: map[uuid.UUID][]*artifact.Artifact{
		implID: {prArtifact(implID, "auditrecordedhead")},
	}}
	gh := &fakeGitHub{}
	pub := auditcheckpublisher.New(auditcheckpublisher.Deps{
		GitHub: gh, Runs: repoRuns, Artifacts: repoArts,
		ExternalURL: "https://app.fishhawk.example.com",
	})
	if pub == nil {
		t.Fatal("publisher nil")
	}
	const override = "operatorvouchedsha"
	first, err := pub.PublishResultAtHead(context.Background(), runID, stagecheck.StatePass, nil, nil, override)
	if err != nil || !first {
		t.Fatalf("first PublishResultAtHead = (%v, %v), want (true, nil)", first, err)
	}
	second, err := pub.PublishResultAtHead(context.Background(), runID, stagecheck.StatePass, nil, nil, override)
	if err != nil {
		t.Fatalf("second PublishResultAtHead: %v", err)
	}
	if second {
		t.Error("second identical override publish should dedup to a no-op")
	}
	if len(gh.calls) != 1 {
		t.Errorf("expected 1 forge call (dedup on the overridden head), got %d", len(gh.calls))
	}
}

// --- E64.43 / #3160: the run-less not-applicable publish ---

// notApplicablePublisher builds a Publisher whose GitHub fake is
// returned for assertion. Unlike happyDeps it seeds NO run and NO
// artifact: the run-less path must never touch either.
func notApplicablePublisher(t *testing.T) (*fakeGitHub, *auditcheckpublisher.Publisher) {
	t.Helper()
	gh := &fakeGitHub{}
	pub := auditcheckpublisher.New(auditcheckpublisher.Deps{
		GitHub:      gh,
		Runs:        &fakeRuns{},
		Artifacts:   &fakeArtifacts{},
		ExternalURL: "https://app.fishhawk.example.com",
	})
	if pub == nil {
		t.Fatal("publisher nil")
	}
	return gh, pub
}

func naRepo() forge.RepoRef { return forge.RepoRef{Owner: "x", Name: "y"} }

func naScope() forge.CredentialScope { return forge.FromGitHubInstallationID(42) }

func TestPublishNotApplicable_PublishesNeutralCompleted(t *testing.T) {
	gh, pub := notApplicablePublisher(t)

	published, err := pub.PublishNotApplicable(context.Background(), naRepo(), naScope(), "deadbeef")
	if err != nil {
		t.Fatalf("PublishNotApplicable: %v", err)
	}
	if !published {
		t.Fatal("published = false, want true")
	}
	if len(gh.calls) != 1 {
		t.Fatalf("CreateCheckRun calls = %d, want 1", len(gh.calls))
	}
	p := gh.calls[0].params
	if p.Name != auditcheckpublisher.CheckName {
		t.Errorf("name = %q, want %q", p.Name, auditcheckpublisher.CheckName)
	}
	if p.HeadSHA != "deadbeef" {
		t.Errorf("head_sha = %q, want deadbeef", p.HeadSHA)
	}
	if p.Status != forge.CheckRunStatusCompleted {
		t.Errorf("status = %q, want completed", p.Status)
	}
	if p.Conclusion != forge.CheckRunConclusionNeutral {
		t.Errorf("conclusion = %q, want neutral", p.Conclusion)
	}
	if p.DetailsURL != "https://app.fishhawk.example.com" {
		t.Errorf("details_url = %q, want the external-URL root", p.DetailsURL)
	}
	if p.OutputTitle != "Not a Fishhawk-managed change" {
		t.Errorf("output_title = %q", p.OutputTitle)
	}
	if !strings.Contains(p.OutputSummary, "No Fishhawk run is associated with this pull request") {
		t.Errorf("summary lacks the not-applicable wording: %q", p.OutputSummary)
	}
	// The summary must never read as an audit PASS.
	if strings.Contains(p.OutputSummary, "audit chain verifies") {
		t.Errorf("summary contains the PASS phrase %q: %q", "audit chain verifies", p.OutputSummary)
	}
	if gh.calls[0].repo != naRepo() {
		t.Errorf("repo = %+v, want %+v", gh.calls[0].repo, naRepo())
	}
	if gh.calls[0].scope != naScope() {
		t.Errorf("scope = %+v, want %+v", gh.calls[0].scope, naScope())
	}
}

func TestPublishNotApplicable_NilReceiver(t *testing.T) {
	var pub *auditcheckpublisher.Publisher
	published, err := pub.PublishNotApplicable(context.Background(), naRepo(), naScope(), "deadbeef")
	if published || err != nil {
		t.Fatalf("nil receiver = (%v, %v), want (false, nil)", published, err)
	}
}

func TestPublishNotApplicable_GuardModes(t *testing.T) {
	cases := []struct {
		name    string
		repo    forge.RepoRef
		scope   forge.CredentialScope
		headSHA string
	}{
		{"empty owner", forge.RepoRef{Owner: "", Name: "y"}, naScope(), "deadbeef"},
		{"empty name", forge.RepoRef{Owner: "x", Name: ""}, naScope(), "deadbeef"},
		{"empty head sha", naRepo(), naScope(), ""},
		{"whitespace head sha", naRepo(), naScope(), "   \t\n "},
		{"zero credential scope", naRepo(), forge.CredentialScope{}, "deadbeef"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gh, pub := notApplicablePublisher(t)
			published, err := pub.PublishNotApplicable(context.Background(), tc.repo, tc.scope, tc.headSHA)
			if published || err != nil {
				t.Errorf("= (%v, %v), want (false, nil)", published, err)
			}
			if len(gh.calls) != 0 {
				t.Errorf("CreateCheckRun calls = %d, want 0", len(gh.calls))
			}
		})
	}
}

func TestPublishNotApplicable_DedupSuppressesSecondPublishAtSameHead(t *testing.T) {
	gh, pub := notApplicablePublisher(t)
	ctx := context.Background()

	first, err := pub.PublishNotApplicable(ctx, naRepo(), naScope(), "deadbeef")
	if err != nil || !first {
		t.Fatalf("first publish = (%v, %v), want (true, nil)", first, err)
	}
	second, err := pub.PublishNotApplicable(ctx, naRepo(), naScope(), "deadbeef")
	if err != nil {
		t.Fatalf("second publish err = %v", err)
	}
	if second {
		t.Error("second publish at the same head returned true, want dedup-suppressed")
	}
	if len(gh.calls) != 1 {
		t.Fatalf("CreateCheckRun calls = %d, want 1 (deduped)", len(gh.calls))
	}
}

// TestPublishNotApplicable_SentinelDoesNotSuppressRealState pins the
// load-bearing invariant that the package-local not-applicable sentinel
// shares the dedup cache with real states at the same (forge, repo,
// head_sha) key WITHOUT either suppressing the other. Asserted in BOTH
// orders — the test that fails if the sentinel is ever collapsed into an
// existing stagecheck enum member.
func TestPublishNotApplicable_SentinelDoesNotSuppressRealState(t *testing.T) {
	const head = "abc123"

	t.Run("not_applicable then real pass", func(t *testing.T) {
		runID, gh, pub := happyDeps(t) // seeds run x/y with head abc123
		ctx := context.Background()

		if ok, err := pub.PublishNotApplicable(ctx, naRepo(), naScope(), head); err != nil || !ok {
			t.Fatalf("not-applicable publish = (%v, %v), want (true, nil)", ok, err)
		}
		published, err := pub.Publish(ctx, runID, stagecheck.StatePass, nil)
		if err != nil {
			t.Fatalf("pass publish: %v", err)
		}
		if !published {
			t.Fatal("a real StatePass at the same head was SUPPRESSED by the not-applicable sentinel")
		}
		if len(gh.calls) != 2 {
			t.Fatalf("CreateCheckRun calls = %d, want 2", len(gh.calls))
		}
		if gh.calls[1].params.Conclusion != forge.CheckRunConclusionSuccess {
			t.Errorf("second conclusion = %q, want success", gh.calls[1].params.Conclusion)
		}
	})

	t.Run("real pass then not_applicable", func(t *testing.T) {
		runID, gh, pub := happyDeps(t)
		ctx := context.Background()

		if ok, err := pub.Publish(ctx, runID, stagecheck.StatePass, nil); err != nil || !ok {
			t.Fatalf("pass publish = (%v, %v), want (true, nil)", ok, err)
		}
		published, err := pub.PublishNotApplicable(ctx, naRepo(), naScope(), head)
		if err != nil {
			t.Fatalf("not-applicable publish: %v", err)
		}
		if !published {
			t.Fatal("a not-applicable publish at the same head was SUPPRESSED by the real pass")
		}
		if len(gh.calls) != 2 {
			t.Fatalf("CreateCheckRun calls = %d, want 2", len(gh.calls))
		}
		if gh.calls[1].params.Conclusion != forge.CheckRunConclusionNeutral {
			t.Errorf("second conclusion = %q, want neutral", gh.calls[1].params.Conclusion)
		}
	})
}

// TestPublishNotApplicable_CreateCheckRunError asserts the error is
// RETURNED and that the run-less path opens NO degraded episode — the
// deliberate omission from the method's contract is observable, not just
// claimed. The episode side is proved absent by wiring OnDegraded and
// driving DefaultDegradedThreshold+1 consecutive failures: the real
// Publish path would have fired it; this one must not.
func TestPublishNotApplicable_CreateCheckRunError(t *testing.T) {
	rec := &episodeCalls{}
	gh := &fakeGitHub{err: errors.New("boom")}
	pub := auditcheckpublisher.New(auditcheckpublisher.Deps{
		GitHub:      gh,
		Runs:        &fakeRuns{},
		Artifacts:   &fakeArtifacts{},
		ExternalURL: "https://app.fishhawk.example.com",
		OnDegraded:  rec.onDegraded,
		OnRecovered: rec.onRecovered,
	})
	if pub == nil {
		t.Fatal("publisher nil")
	}
	ctx := context.Background()

	for i := 0; i < auditcheckpublisher.DefaultDegradedThreshold+1; i++ {
		published, err := pub.PublishNotApplicable(ctx, naRepo(), naScope(), "deadbeef")
		if published {
			t.Fatalf("attempt %d: published = true on a failing forge", i)
		}
		if err == nil {
			t.Fatalf("attempt %d: err = nil, want the CreateCheckRun failure", i)
		}
		if !strings.Contains(err.Error(), "boom") {
			t.Errorf("attempt %d: err = %v, want it to wrap the forge error", i, err)
		}
	}
	if got := rec.degradedCalls(); len(got) != 0 {
		t.Errorf("OnDegraded fired %d time(s) from the run-less path; want 0 (no episode is opened)", len(got))
	}
	if got := rec.recoveredCalls(); len(got) != 0 {
		t.Errorf("OnRecovered fired %d time(s); want 0", len(got))
	}
}

// TestPublishNotApplicable_SuccessOpensNoEpisode is the positive
// counterpart: recordPublished on the run-less path calls clearEpisode
// with uuid.Nil, and that lookup must not surface as a recovered signal.
func TestPublishNotApplicable_SuccessOpensNoEpisode(t *testing.T) {
	rec := &episodeCalls{}
	gh := &fakeGitHub{}
	pub := auditcheckpublisher.New(auditcheckpublisher.Deps{
		GitHub:      gh,
		Runs:        &fakeRuns{},
		Artifacts:   &fakeArtifacts{},
		ExternalURL: "https://app.fishhawk.example.com",
		OnDegraded:  rec.onDegraded,
		OnRecovered: rec.onRecovered,
	})
	if pub == nil {
		t.Fatal("publisher nil")
	}
	if ok, err := pub.PublishNotApplicable(context.Background(), naRepo(), naScope(), "deadbeef"); err != nil || !ok {
		t.Fatalf("publish = (%v, %v), want (true, nil)", ok, err)
	}
	if got := rec.recoveredCalls(); len(got) != 0 {
		t.Errorf("OnRecovered fired %d time(s) from the run-less path; want 0", len(got))
	}
	if got := rec.degradedCalls(); len(got) != 0 {
		t.Errorf("OnDegraded fired %d time(s); want 0", len(got))
	}
}

// --- E64.59 / #3190: the missing list rides in output.text ---------------------

// TestBuildParams_PendingCarriesMissingTextInOutputText pins the field #3190
// observed as NULL on the stranded check. Counterfactual: deleting
// params.OutputText in buildParams' pending branch makes this RED.
func TestBuildParams_PendingCarriesMissingTextInOutputText(t *testing.T) {
	runID, gh, pub := happyDeps(t)
	missing := []auditcomplete.MissingItem{{
		Kind:   auditcomplete.MissingStageNotTerminal,
		Detail: "acceptance stage 88538e1a was re-opened by a fix-up push and has not been re-run",
	}}
	if _, err := pub.Publish(context.Background(), runID, stagecheck.StatePending, missing); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	p := gh.calls[0].params
	if p.Status != forge.CheckRunStatusInProgress {
		t.Fatalf("status = %q want in_progress", p.Status)
	}
	if !strings.Contains(p.OutputText, "stage_not_terminal") ||
		!strings.Contains(p.OutputText, "88538e1a") ||
		!strings.Contains(p.OutputText, "re-opened by a fix-up push") {
		t.Errorf("output.text = %q, want the missing kind AND its detail rendered", p.OutputText)
	}
	// GitHub requires a title alongside a summary whenever `output` is sent.
	if p.OutputTitle == "" {
		t.Error("pending output must carry a title")
	}
	if p.OutputSummary == "" {
		t.Error("the one-line summary must keep its shape; the DETAIL rides in output.text")
	}
}

// TestBuildParams_FailCarriesMissingTextInOutputText is the fail-branch twin:
// the same rendering must reach a FAILING check, not only a pending one.
func TestBuildParams_FailCarriesMissingTextInOutputText(t *testing.T) {
	runID, gh, pub := happyDeps(t)
	missing := []auditcomplete.MissingItem{
		{Kind: auditcomplete.MissingTrace, Detail: "implement stage missing redacted bundle"},
	}
	if _, err := pub.Publish(context.Background(), runID, stagecheck.StateFail, missing); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	p := gh.calls[0].params
	if !strings.Contains(p.OutputText, "trace_missing") ||
		!strings.Contains(p.OutputText, "missing redacted bundle") {
		t.Errorf("output.text = %q, want the missing kind AND its detail rendered", p.OutputText)
	}
}

// TestBuildParams_NoMissing_OmitsOutputText pins the empty-list branch: a check
// with nothing to report must omit output.text entirely rather than publishing
// a bare lead line. This is also the no-`output`-regression guard for the pass
// branch, which never carried text and still must not.
func TestBuildParams_NoMissing_OmitsOutputText(t *testing.T) {
	runID, gh, pub := happyDeps(t)
	if _, err := pub.Publish(context.Background(), runID, stagecheck.StatePending, nil); err != nil {
		t.Fatalf("Publish(pending): %v", err)
	}
	if got := gh.calls[0].params.OutputText; got != "" {
		t.Errorf("pending output.text with no missing items = %q, want empty", got)
	}
	if _, err := pub.Publish(context.Background(), runID, stagecheck.StatePass, nil); err != nil {
		t.Fatalf("Publish(pass): %v", err)
	}
	if got := gh.calls[1].params.OutputText; got != "" {
		t.Errorf("pass output.text = %q, want empty", got)
	}
}

// --- E64.59 / #3190: Force publishes past the state-equality dedup ------------

// TestPublishWithOptions_ForcePublishesOverIdenticalState is THE dedup
// counterfactual. The publisher's cache keys on the last published STATE, so a
// stranded run — which recomputes to the same `pending` the fix-up synchronize
// already published — is suppressed and the enriched text never lands. Force
// posts anyway, carrying the NEW text.
//
// Counterfactual: deleting the `!opts.Force &&` guard on the shouldPublish
// consult makes this RED (one call, not two).
func TestPublishWithOptions_ForcePublishesOverIdenticalState(t *testing.T) {
	runID, gh, pub := happyDeps(t)
	ctx := context.Background()

	// The fix-up synchronize: pending with no detail. Warms the dedup cache.
	if _, err := pub.Publish(ctx, runID, stagecheck.StatePending, nil); err != nil {
		t.Fatalf("first publish: %v", err)
	}
	// Prove the strand exists: an UNFORCED republish of the same state is
	// suppressed. Without this the forced assertion below could not
	// discriminate.
	republished, err := pub.PublishResultAtHead(ctx, runID, stagecheck.StatePending, nil, nil, "")
	if err != nil {
		t.Fatalf("unforced republish: %v", err)
	}
	if republished {
		t.Fatal("an unforced republish of an identical state must be dedup-suppressed (fixture cannot discriminate)")
	}
	if len(gh.calls) != 1 {
		t.Fatalf("calls after the unforced republish = %d, want 1", len(gh.calls))
	}

	missing := []auditcomplete.MissingItem{{
		Kind:   auditcomplete.MissingStageNotTerminal,
		Detail: "acceptance stage 88538e1a was re-opened by a fix-up push",
	}}
	forced, err := pub.PublishWithOptions(ctx, runID, stagecheck.StatePending, missing, nil,
		auditcheckpublisher.PublishOptions{Force: true})
	if err != nil {
		t.Fatalf("forced republish: %v", err)
	}
	if !forced {
		t.Fatal("a forced republish must publish past the state-equality dedup")
	}
	if len(gh.calls) != 2 {
		t.Fatalf("calls after the forced republish = %d, want 2", len(gh.calls))
	}
	if !strings.Contains(gh.calls[1].params.OutputText, "re-opened by a fix-up push") {
		t.Errorf("forced republish output.text = %q, want the NEW detail", gh.calls[1].params.OutputText)
	}

	// The cache stays accurate: a later UNFORCED call still dedups.
	after, err := pub.Publish(ctx, runID, stagecheck.StatePending, missing)
	if err != nil {
		t.Fatalf("post-force unforced publish: %v", err)
	}
	if after {
		t.Error("a forced publish must still recordPublished, so a later unforced call dedups")
	}
}

// TestPublishWithOptions_ForceOverColdCachePublishes is a REGRESSION PIN of the
// daemon-restart path, NOT a counterfactual vehicle — and it is declared as such
// rather than listed among the counterfactuals and hoped about.
//
// Under the plain deletion of the Force short-circuit it is GREEN BY
// CONSTRUCTION: a cache MISS publishes either way, so removing the control
// changes nothing here. Its DISCRIMINATING mutation is different — make Force
// short-circuit to `return false` on a cache miss (i.e. let Force SUPPRESS a
// publish that would otherwise land) — and that mutation was run and observed
// RED.
//
// What it protects: after a daemon restart the dedup cache is empty, so a
// forced republish of a stranded run must still post. Force may only ever ADD a
// publish.
func TestPublishWithOptions_ForceOverColdCachePublishes(t *testing.T) {
	runID, gh, pub := happyDeps(t)
	missing := []auditcomplete.MissingItem{{
		Kind:   auditcomplete.MissingStageNotTerminal,
		Detail: "acceptance stage 88538e1a was re-opened by a fix-up push",
	}}
	forced, err := pub.PublishWithOptions(context.Background(), runID, stagecheck.StatePending, missing, nil,
		auditcheckpublisher.PublishOptions{Force: true})
	if err != nil {
		t.Fatalf("forced publish on a cold cache: %v", err)
	}
	if !forced {
		t.Fatal("a forced publish over an ABSENT dedup entry must still land")
	}
	if len(gh.calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(gh.calls))
	}
	if !strings.Contains(gh.calls[0].params.OutputText, "re-opened by a fix-up push") {
		t.Errorf("output.text = %q, want the detail", gh.calls[0].params.OutputText)
	}
}

// TestPublishResultAtHead_UnforcedByDefault pins that the pre-#3190 entry point
// reaches PublishWithOptions with Force UNSET — the invariant that keeps every
// existing caller (including the merge reconciler's 60s heal sweep) byte-
// identical.
func TestPublishResultAtHead_UnforcedByDefault(t *testing.T) {
	runID, gh, pub := happyDeps(t)
	ctx := context.Background()
	if _, err := pub.PublishResultAtHead(ctx, runID, stagecheck.StatePending, nil, nil, ""); err != nil {
		t.Fatalf("first: %v", err)
	}
	again, err := pub.PublishResultAtHead(ctx, runID, stagecheck.StatePending, nil, nil, "")
	if err != nil {
		t.Fatalf("second: %v", err)
	}
	if again || len(gh.calls) != 1 {
		t.Fatalf("PublishResultAtHead must not force: published=%v calls=%d, want false/1", again, len(gh.calls))
	}
}

// --- #4801: a held pending check names its cause in the title and summary ---

// TestBuildParams_PendingHeldTitleNamesCause pins the "Held: <headline>" title
// and summary lead on a pending check whose missing list names a cause, and
// that an EMPTY pending list keeps the CheckName title and the generic summary.
// It reads the params the fake forge RECORDED.
func TestBuildParams_PendingHeldTitleNamesCause(t *testing.T) {
	const generic = "Audit chain is still being assembled. Fishhawk will update this check when the run terminates."
	headline := "acceptance stage 88538e1a pending — re-opened by a fix-up push, not re-dispatched"
	publish := func(t *testing.T, st stagecheck.State, missing []auditcomplete.MissingItem) forge.CreateCheckRunParams {
		t.Helper()
		runID, gh, pub := happyDeps(t)
		if _, err := pub.Publish(context.Background(), runID, st, missing); err != nil {
			t.Fatalf("Publish: %v", err)
		}
		if len(gh.calls) != 1 {
			t.Fatalf("calls = %d, want 1", len(gh.calls))
		}
		return gh.calls[0].params
	}
	cause := []auditcomplete.MissingItem{{Kind: auditcomplete.MissingStageNotTerminal, Detail: "d", Headline: headline}}

	held := publish(t, stagecheck.StatePending, cause)
	if want := "Held: " + headline; held.OutputTitle != want {
		t.Errorf("title = %q, want %q", held.OutputTitle, want)
	}
	if want := "Held: " + headline + ". " + generic; held.OutputSummary != want {
		t.Errorf("summary = %q, want %q", held.OutputSummary, want)
	}

	empty := publish(t, stagecheck.StatePending, nil)
	if empty.OutputTitle != auditcheckpublisher.CheckName || empty.OutputSummary != generic {
		t.Errorf("empty pending = (%q, %q), want (%q, the generic summary)", empty.OutputTitle, empty.OutputSummary, auditcheckpublisher.CheckName)
	}

	// Pass and fail are unchanged: no "Held:" anywhere.
	for _, st := range []stagecheck.State{stagecheck.StatePass, stagecheck.StateFail} {
		p := publish(t, st, cause)
		if strings.Contains(p.OutputTitle, "Held:") || strings.Contains(p.OutputSummary, "Held:") {
			t.Errorf("%s: title %q summary %q carry the pending Held: lead", st, p.OutputTitle, p.OutputSummary)
		}
	}
}
