package main

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kuhlman-labs/fishhawk/runner/internal/agent"
	"github.com/kuhlman-labs/fishhawk/runner/internal/gitops"
	"github.com/kuhlman-labs/fishhawk/runner/internal/upload"
)

// barePusher is the real pusher with its pushes sent to a local repository.
type barePusher struct {
	*gitops.Pusher
	url string
}

func (p barePusher) CommitAndPush(ctx context.Context, args gitops.CommitAndPushArgs) (*gitops.CommitAndPushResult, error) {
	args.RemoteURL = p.url
	return p.Pusher.CommitAndPush(ctx, args)
}

func gitOutputIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// TestRun_Fixup_PushFollowsUploadAnswers drives real fix-up passes against a
// real remote. The good rows are the answers that the backend's
// TestShipTrace_GoodFixup_Answers lists; the others must leave the remote alone.
func TestRun_Fixup_PushFollowsUploadAnswers(t *testing.T) {
	const (
		runID   = "11111111-2222-3333-4444-555555555555"
		stageID = "22222222-3333-4444-5555-666666666666"
		branch  = "consolidated"

		pushed   = "fixup_pushed"
		noChange = "fixup_no_changes"
		failed   = "failed"
	)
	refused := traceAnswer{traceStageStateFailed, traceFailureKindRejected}
	running, silent := traceAnswer{state: traceStageStateRunning}, traceAnswer{}
	succeeded, awaiting := traceAnswer{state: "succeeded"}, traceAnswer{state: "awaiting_approval"}
	for _, tc := range []struct {
		name          string
		raw, redacted traceAnswer
		parent        bool // the diff holds only what the pass added
		noBaseRef     bool // no --check-base-ref, so no diff in the bundle
		unchanged     bool // the pass changes nothing
		report        string
	}{
		{name: "ordinary run", raw: running, redacted: running, report: pushed},
		{name: "parent", raw: running, redacted: running, parent: true, report: pushed},
		{name: "no diff captured", raw: succeeded, redacted: succeeded, noBaseRef: true, report: pushed},
		{name: "no diff captured, own approval", raw: awaiting, redacted: awaiting, noBaseRef: true, report: pushed},
		{name: "ordinary run, no changes", raw: running, redacted: running, unchanged: true, report: noChange},
		{name: "parent, no changes", raw: succeeded, redacted: succeeded, parent: true, unchanged: true, report: noChange},
		{name: "parent, no changes, own approval", raw: awaiting, redacted: awaiting, parent: true, unchanged: true, report: noChange},
		{name: "parent, no changes, refused as empty", raw: refused, redacted: refused, parent: true, unchanged: true, report: noChange},
		{name: "ordinary run, no changes, refused", raw: refused, redacted: refused, unchanged: true, report: noChange},

		{name: "refused", raw: refused, redacted: refused},
		{name: "parent refused", raw: refused, redacted: refused, parent: true},
		{name: "raw refused only", raw: refused, redacted: running},
		{name: "redacted refused only", raw: running, redacted: refused},
		{name: "refused after an unclassified failure", raw: traceAnswer{state: traceStageStateFailed}, redacted: refused},
		{name: "refused, no diff captured", raw: refused, redacted: refused, noBaseRef: true},
		{name: "stage already settled", raw: succeeded, redacted: succeeded},
		// The stage may still run, so the backend is told.
		{name: "no answer to the redacted upload", raw: running, redacted: silent, report: failed},
		{name: "no answer to the raw upload", raw: silent, redacted: running, report: failed},
		{name: "no answer at all", raw: silent, redacted: silent, report: failed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			implementEnv(t, "kuhlman-labs/fishhawk", "main")
			repo, _, tip := initConsolidatedRepo(t)
			bare := filepath.Join(t.TempDir(), "remote.git")
			gitOutputIn(t, repo, "clone", "-q", "--bare", repo, bare)
			gitOutputIn(t, repo, "remote", "add", "origin", bare)
			remoteTip := func() string { return gitOutputIn(t, bare, "rev-parse", "refs/heads/"+branch) }

			withFakeInvoker(t, &fakeInvoker{
				canned: agent.Result{OK: true},
				onInvoke: func(_ int, inv agent.Invocation) {
					if !tc.unchanged {
						writeRepoFile(t, inv.WorkingDir, fixupIncrementFile)
					}
				},
			})
			fu := newFakeUploader(t)
			fu.promptResp = &upload.FetchedPrompt{
				StageID: stageID, StageType: "implement", Prompt: "implement", PromptHash: "h",
				Fixup: true, FixupBranch: branch, FixupExpectedHeadSHA: tip, FixupPolicyIncrement: tc.parent,
			}
			fu.traceStateByVariant = map[string]traceAnswer{"raw": tc.raw, "redacted": tc.redacted}
			withFakeUploader(t, fu)
			localHead := fixupLocalHead
			withFakeGitOps(t, &fakePusher{}, &fakePROpener{})
			fixupLocalHead = localHead
			newPusher = func() pusher { return barePusher{&gitops.Pusher{}, bare} }
			fixupRemoteBranchTip = func(context.Context, string, string, string, string) (string, error) { return remoteTip(), nil }
			checkoutFixupBase = func(ctx context.Context, dir, remote, b, _ string, created []string) (string, error) {
				return gitops.CheckoutRemoteBranch(ctx, dir, remote, b, "", created)
			}

			args := []string{
				"--run-id", runID, "--backend-url", "https://api.fishhawk.test",
				"--workflow", "feature_change", "--stage", "implement", "--stage-id", stageID,
				"--working-dir", repo, "--fetch-prompt", "--upload-trace",
			}
			if !tc.noBaseRef {
				args = append(args, "--check-base-ref", "main")
			}
			var stderr strings.Builder
			code := run(args, &stderr)
			log := stderr.String()

			if moved := remoteTip() != tip; moved != (tc.report == pushed) {
				t.Fatalf("remote branch moved = %t:\n%s", moved, log)
			}
			good := tc.report == pushed || tc.report == noChange
			if (code == exitOK) != good {
				t.Fatalf("run = %d:\n%s", code, log)
			}
			var reports []string
			for _, r := range fu.gotPRCalls {
				reports = append(reports, r.Outcome)
			}
			if got := strings.Join(reports, ","); got != tc.report {
				t.Fatalf("/pull-request reports = %q, want %q:\n%s", got, tc.report, log)
			}
			if good {
				return
			}

			// The commit stays, under a ref that the reason names.
			ref, sha, ok := strings.Cut(gitOutputIn(t, repo, "for-each-ref", "--format=%(refname) %(objectname)", "refs/fishhawk/checkpoints/"), " ")
			if !ok || gitOutputIn(t, repo, "diff", "--name-only", tip, sha) != fixupIncrementFile {
				t.Fatalf("no ref keeps the fix-up's commit (%q %q):\n%s", ref, sha, log)
			}
			wantWhy := "the backend answered a trace upload of this fix-up"
			if tc.raw == refused || tc.redacted == refused {
				wantWhy = "the backend refused this fix-up's trace"
			}
			reason := log
			if tc.report == failed {
				reason = fu.gotPRCalls[0].Reason
				if fu.gotPRCalls[0].Category != "C" {
					t.Errorf("category = %q, want C", fu.gotPRCalls[0].Category)
				}
			}
			for _, want := range []string{gitops.ErrPushNotCleared.Error(), wantWhy, ref, sha} {
				if !strings.Contains(reason, want) {
					t.Errorf("reason lacks %q:\n%s", want, reason)
				}
			}
			if strings.Contains(log, "implement_fixup_no_changes") {
				t.Errorf("a fix-up with changes was reported as one without:\n%s", log)
			}
		})
	}
}
