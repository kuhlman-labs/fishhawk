package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kuhlman-labs/fishhawk/runner/internal/agent"
	"github.com/kuhlman-labs/fishhawk/runner/internal/gitops"
	"github.com/kuhlman-labs/fishhawk/runner/internal/upload"
)

// writeTargetMismatch answers like the backend's refusePullRequestTarget. The
// runner has no case for this code: it is the generic non-400 client error.
func writeTargetMismatch(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusConflict)
	_, _ = w.Write([]byte(`{"error":{"code":"pull_request_target_mismatch","message":"nothing was recorded: the pull request link names github.com/x/other, but this run belongs to github.com/x/y","details":{}}}`))
}

// targetMismatchErr is what the real upload client returns for that answer.
func targetMismatchErr(t *testing.T, outcome string) error {
	t.Helper()
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		writeTargetMismatch(w)
	}))
	t.Cleanup(srv.Close)
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	args := upload.ShipPullRequestArgs{RunID: verifiedTreeRunID, StageID: verifiedTreeStageID, PrivateKey: priv, Outcome: outcome}
	if outcome == "" {
		args.Body = []byte(`{"pr_number":42}`)
	} else {
		args.Branch, args.HeadSHA, args.BaseSHA = "b", "h", "s"
	}
	_, err = upload.New(srv.URL).ShipPullRequest(context.Background(), args)
	if err == nil || !strings.Contains(err.Error(), "pull_request_target_mismatch") {
		t.Fatalf("client error = %v, want one naming the code", err)
	}
	if calls != 1 {
		t.Fatalf("requests = %d, want 1: a 409 is not retried in place", calls)
	}
	return err
}

// TestPullRequestTargetMismatch_RetryResumesWithoutAgent: the agent's work is
// pushed and the pull request open when the backend refuses the link. The stage
// fails category C with its checkpoint, a repeated refusal keeps both, and the
// retry that is accepted lands without a second agent run or commit.
func TestPullRequestTargetMismatch_RetryResumesWithoutAgent(t *testing.T) {
	repo, branch, headSHA := checkpointResumeRepo(t)
	implementEnv(t, "test-owner/test-repo", "main")
	invoker := &fakeInvoker{canned: agent.Result{OK: true}}
	withFakeInvoker(t, invoker)
	backend, srv := newCheckpointBackend(t)
	refusals := 2
	backend.onSuccessShip = func(w http.ResponseWriter, _ []byte) bool {
		if refusals == 0 {
			return false
		}
		refusals--
		writeTargetMismatch(w)
		return true
	}
	withObligationClient(t)
	fp := &fakePusher{result: &gitops.CommitAndPushResult{HeadSHA: headSHA, BaseSHA: "base-sha", TreeSHA: "tree-sha"}}
	fpr := &fakePROpener{}
	withFakeGitOps(t, fp, fpr)
	args := obligationRunArgs(srv.URL, repo)

	for pass := 1; pass <= 2; pass++ {
		var log strings.Builder
		if code := run(args, &log); code != exitFailure {
			t.Fatalf("pass %d: run = %d, want exitFailure\n%s", pass, code, log.String())
		}
		backend.mu.Lock()
		reports := append([]upload.ShipPullRequestArgs(nil), backend.failedReports...)
		backend.mu.Unlock()
		if len(reports) != pass {
			t.Fatalf("pass %d: %d failure report(s)\n%s", pass, len(reports), log.String())
		}
		if got := reports[pass-1]; got.Category != "C" || got.Branch != branch || got.HeadSHA != headSHA {
			t.Fatalf("pass %d: report = %q %s@%s, want C with the pushed commit", pass, got.Category, got.Branch, got.HeadSHA)
		}
		if !backend.retryAdmitted() {
			t.Fatalf("pass %d: the stage is not retryable", pass)
		}
	}
	var log strings.Builder
	if code := run(args, &log); code != exitOK {
		t.Fatalf("accepted retry: run = %d\n%s", code, log.String())
	}
	if invoker.callIdx != 1 || fp.calls != 1 {
		t.Errorf("agent runs = %d, commits = %d, want 1 and 1 across all passes", invoker.callIdx, fp.calls)
	}
	if fpr.gotArgs == nil || fpr.gotArgs.Head != branch {
		t.Errorf("the retry must use the pushed branch, got %+v", fpr.gotArgs)
	}
}

// TestPullRequestTargetMismatch_FixupReport: a fix-up report carries no link, so
// the backend never answers it with this code. If it did, the pass would report
// category C after its push, never B, and open no pull request.
func TestPullRequestTargetMismatch_FixupReport(t *testing.T) {
	implementEnv(t, "kuhlman-labs/fishhawk", "main")
	withFakeInvoker(t, &fakeInvoker{canned: agent.Result{OK: true}})
	fu := newFakeUploader(t)
	fu.promptResp = fixupLandingPrompt()
	fu.prErrSeq = []error{targetMismatchErr(t, "fixup_pushed"), nil}
	withFakeUploader(t, fu)
	fp, fpr := &fakePusher{}, &fakePROpener{}
	withFakeGitOps(t, fp, fpr)
	withFakeFixupRemoteBranchTip(t, "head-sha-abc", nil)

	var stderr strings.Builder
	if got := runFixupLanding(t, &stderr); got != exitFailure {
		t.Fatalf("run = %d, want exitFailure:\n%s", got, stderr.String())
	}
	if len(fu.gotPRCalls) != 2 || fu.gotPRCalls[0].Outcome != "fixup_pushed" || len(fu.gotPRCalls[0].Body) != 0 {
		t.Fatalf("reports = %+v, want the link-free push report, then a failed one", fu.gotPRCalls)
	}
	if got := fu.gotPRCalls[1]; got.Outcome != "failed" || got.Category != "C" {
		t.Errorf("second report = {%q, %q}, want {failed, C}", got.Outcome, got.Category)
	}
	if fp.calls != 1 || fpr.gotArgs != nil {
		t.Errorf("commits = %d, opened = %+v, want one push and no new pull request", fp.calls, fpr.gotArgs)
	}
}

// TestPullRequestTargetMismatch_SliceReport is the same for a slice: it opens no
// pull request and reports no link. If the code came back anyway, its failure
// report keeps the push checkpoint, so a retry repeats no agent work.
func TestPullRequestTargetMismatch_SliceReport(t *testing.T) {
	repo, _, branch, headSHA, treeSHA := pushResumeRepo(t)
	cfg := childResumeCfg(repo)
	pinBothCheckpointRefs(t, repo, cfg, headSHA)
	withFakePusher(t)
	fpr := withFakePROpenerOnly(t)
	fu := newFakeUploader(t)
	fu.prErrSeq = []error{targetMismatchErr(t, "pushed"), nil}
	issued, err := fu.IssueKey(context.Background(), verifiedTreeRunID, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	var logSink strings.Builder
	if code := openHeldCommitPR(context.Background(), cfg, headSHA, branch, "base-sha", resumeKindPush, treeSHA, "", "", &logSink, fu, issued); code != exitFailure {
		t.Fatalf("exit = %d, want exitFailure\n%s", code, logSink.String())
	}
	if len(fu.gotPRCalls) != 2 || fu.gotPRCalls[0].Outcome != "pushed" || len(fu.gotPRCalls[0].Body) != 0 {
		t.Fatalf("reports = %+v, want the link-free push report, then a failed one", fu.gotPRCalls)
	}
	got := fu.gotPRCalls[1]
	if got.Outcome != "failed" || got.Category != "C" || got.ResumeKind != resumeKindPush ||
		got.Branch != branch || got.HeadSHA != headSHA || got.TreeSHA != treeSHA {
		t.Errorf("failure report = %+v, want category C with the push checkpoint", got)
	}
	if fpr.gotArgs != nil {
		t.Errorf("a slice must never open a pull request, got %+v", fpr.gotArgs)
	}
}

// TestPullRequestTargetMismatch_SliceFirstPush covers the slice's ordinary pass,
// where the same answer meets the push the agent's own run just made. The report
// arms no checkpoint here, so the control is the backend, which never sends this
// code to a slice (TestShipPullRequest_LinkFreeReportsSkipTargetCheck).
func TestPullRequestTargetMismatch_SliceFirstPush(t *testing.T) {
	implementEnv(t, "kuhlman-labs/fishhawk", "main")
	withFakeInvoker(t, &fakeInvoker{canned: agent.Result{OK: true}})
	withFakeRemoteBranchExists(t, false)
	fu := newFakeUploader(t)
	fu.promptResp = &upload.FetchedPrompt{
		StageID: verifiedTreeStageID, StageType: "implement", Prompt: "implement", PromptHash: "h",
		DecomposedFromRunID: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee", SupportsPushResume: true,
	}
	fu.prErrSeq = []error{targetMismatchErr(t, "pushed"), nil}
	withFakeUploader(t, fu)
	withFakeGitOps(t, &fakePusher{}, &fakePROpener{})
	var stderr strings.Builder
	if got := run([]string{
		"--run-id", verifiedTreeRunID, "--backend-url", "https://api.fishhawk.test",
		"--workflow", "feature_change", "--stage", "implement", "--stage-id", verifiedTreeStageID,
		"--fetch-prompt", "--upload-trace",
	}, &stderr); got != exitFailure {
		t.Fatalf("run = %d, want exitFailure:\n%s", got, stderr.String())
	}
	rep := lastFailureReport(fu)
	if rep == nil || rep.Category != "C" {
		t.Fatalf("failure report = %+v, want category C:\n%s", rep, stderr.String())
	}
}
