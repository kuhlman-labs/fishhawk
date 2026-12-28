package main

import (
	"context"
	"encoding/json"
	"fmt"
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
// real remote. The backend answers a good one with running, twice
// (TestShipTrace_GoodFixup_Answers); every other answer leaves the remote alone.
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
	succeeded := traceAnswer{state: "succeeded"}
	for _, tc := range []struct {
		name          string
		raw, redacted traceAnswer
		parent        bool // the diff holds only what the pass added
		noBaseRef     bool // no --check-base-ref, so no diff in the bundle
		unchanged     bool // the pass changes nothing
		revert        bool // the pass takes the whole change back
		agentCommits  bool // the agent commits its work itself
		report        string
	}{
		{name: "ordinary run", raw: running, redacted: running, report: pushed},
		{name: "parent", raw: running, redacted: running, parent: true, report: pushed},
		{name: "no diff captured", raw: running, redacted: running, noBaseRef: true, report: pushed},
		{name: "the whole change taken back", raw: running, redacted: running, revert: true, report: pushed},
		{name: "ordinary run, no changes", raw: running, redacted: running, unchanged: true, report: noChange},
		{name: "parent, no changes", raw: running, redacted: running, parent: true, unchanged: true, report: noChange},
		{name: "parent, no changes, refused as empty", raw: refused, redacted: refused, parent: true, unchanged: true, report: noChange},
		{name: "ordinary run, no changes, refused", raw: refused, redacted: refused, unchanged: true, report: noChange},

		{name: "refused", raw: refused, redacted: refused},
		{name: "parent refused", raw: refused, redacted: refused, parent: true},
		{name: "raw refused only", raw: refused, redacted: running},
		{name: "redacted refused only", raw: running, redacted: refused},
		{name: "refused after an unclassified failure", raw: traceAnswer{state: traceStageStateFailed}, redacted: refused},
		{name: "refused, no diff captured", raw: refused, redacted: refused, noBaseRef: true},
		{name: "refused, the agent committed", raw: refused, redacted: refused, agentCommits: true},
		// Nothing on record yet, so the backend is told.
		{name: "stage moved on", raw: succeeded, redacted: succeeded, report: failed},
		{name: "stage not started", raw: traceAnswer{state: "dispatched"}, redacted: traceAnswer{state: "dispatched"}, report: failed},
		{name: "stage moved on, the agent committed", raw: succeeded, redacted: succeeded, agentCommits: true, report: failed},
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
					switch {
					case tc.unchanged:
						return
					case tc.revert:
						gitOutputIn(t, inv.WorkingDir, append([]string{"rm", "-q", "--"}, consolidatedFanInFiles...)...)
					default:
						writeRepoFile(t, inv.WorkingDir, fixupIncrementFile)
					}
					if tc.agentCommits {
						gitOutputIn(t, inv.WorkingDir, "add", "-A")
						gitOutputIn(t, inv.WorkingDir, "commit", "-q", "-m", "by the agent")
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
			wantWhy := "the backend refused this fix-up's trace"
			if tc.raw != refused && tc.redacted != refused {
				wantWhy = fmt.Sprintf("raw trace upload with stage state %q", tc.raw.state)
				if tc.raw == running {
					wantWhy = fmt.Sprintf("redacted trace upload with stage state %q", tc.redacted.state)
				}
			}
			var reason string
			for _, line := range strings.Split(log, "\n") {
				var ev struct{ Event, Detail string }
				if json.Unmarshal([]byte(line), &ev) == nil && ev.Event == "runner_failed" {
					reason = ev.Detail
				}
			}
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
