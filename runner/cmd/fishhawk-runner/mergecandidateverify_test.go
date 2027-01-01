package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/kuhlman-labs/fishhawk/runner/internal/agent"
	"github.com/kuhlman-labs/fishhawk/runner/internal/gateiso"
	"github.com/kuhlman-labs/fishhawk/runner/internal/upload"
)

// --- fixtures ---

// mcvCheckScript is the done-means verify: it fails when two migrations share
// a 4-digit sequence prefix, so each branch adding ONE migration with the same
// number is green alone and only their COMBINATION is red.
const mcvCheckScript = `#!/bin/sh
dups=$(ls migrations/*.sql 2>/dev/null | sed 's#.*/##' | cut -c1-4 | sort | uniq -d)
if [ -n "$dups" ]; then
  echo "duplicate migration sequence: $dups"
  exit 1
fi
echo "migrations ok"
`

const mcvVerifyCmd = "sh check.sh"

// mcvRepo builds the production shape: a bare origin holding `main`, branch
// `a` (adds 0096_a.sql), branch `b` (adds 0096_b.sql) and branch `combined`
// (b with a merged in), and a dispatch clone checked out on `main` — the
// operator's checkout the local runner is dispatched against. It returns the
// dispatch dir and the three branch tips.
func mcvRepo(t *testing.T) (dispatch, tipA, tipB, tipCombined string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	seed := t.TempDir()
	crGit(t, seed, "init", "--initial-branch=main")
	crGit(t, seed, "config", "user.name", "test")
	crGit(t, seed, "config", "user.email", "test@example.com")
	if err := os.MkdirAll(filepath.Join(seed, "migrations"), 0o755); err != nil {
		t.Fatal(err)
	}
	crWrite(t, seed, "check.sh", mcvCheckScript)
	crWrite(t, seed, "migrations/0095_base.sql", "-- base\n")
	crGit(t, seed, "add", "-A")
	crGit(t, seed, "commit", "-m", "initial")

	crGit(t, seed, "checkout", "-b", "a")
	crWrite(t, seed, "migrations/0096_a.sql", "-- a\n")
	crGit(t, seed, "add", "-A")
	crGit(t, seed, "commit", "-m", "a")

	crGit(t, seed, "checkout", "main")
	crGit(t, seed, "checkout", "-b", "b")
	crWrite(t, seed, "migrations/0096_b.sql", "-- b\n")
	crGit(t, seed, "add", "-A")
	crGit(t, seed, "commit", "-m", "b")

	crGit(t, seed, "checkout", "-b", "combined")
	crGit(t, seed, "merge", "--no-edit", "a")
	crGit(t, seed, "checkout", "main")

	bare := filepath.Join(t.TempDir(), "origin.git")
	crGit(t, seed, "clone", "--bare", seed, bare)
	dispatch = filepath.Join(t.TempDir(), "dispatch")
	crGit(t, seed, "clone", bare, dispatch)
	crGit(t, dispatch, "checkout", "main")
	return dispatch,
		crGitOut(t, dispatch, "rev-parse", "refs/remotes/origin/a"),
		crGitOut(t, dispatch, "rev-parse", "refs/remotes/origin/b"),
		crGitOut(t, dispatch, "rev-parse", "refs/remotes/origin/combined")
}

func mcvCfg(dispatch, verifyCmd string) config {
	return config{runID: "run-1", stageID: "stage-1", workingDir: dispatch,
		githubRepo: "acme/widgets", verifyCmd: verifyCmd, verifyTimeout: time.Minute}
}

// mcvVerifyCounter wraps the verify seam, counting invocations and recording
// the scope set each was handed.
type mcvVerifyCounter struct {
	calls  int
	scopes [][]string
}

func withMCVVerifyCounter(t *testing.T) *mcvVerifyCounter {
	t.Helper()
	c := &mcvVerifyCounter{}
	orig := mergeCandidateVerifyFn
	mergeCandidateVerifyFn = func(ctx context.Context, verifyCmd, repoDir, headSHA string, timeout time.Duration, scopePkgs []string, extra ...string) (agent.Event, string, string, gateDisposition) {
		c.calls++
		c.scopes = append(c.scopes, scopePkgs)
		return orig(ctx, verifyCmd, repoDir, headSHA, timeout, scopePkgs, extra...)
	}
	t.Cleanup(func() { mergeCandidateVerifyFn = orig })
	return c
}

// runMCV drives the stage and returns the exit code and the single shipped
// report (failing the test unless EXACTLY one ShipPullRequest call was made).
func runMCV(t *testing.T, cfg config, req mergeCandidateVerifyRequest) (int, upload.ShipPullRequestArgs) {
	t.Helper()
	return runMCVWithState(t, cfg, req, nil)
}

// runMCVWithState is runMCV with st installed as the gate isolation state
// (nil = the unconfigured host exec runMCV uses).
func runMCVWithState(t *testing.T, cfg config, req mergeCandidateVerifyRequest, st *gateIsolationState) (int, upload.ShipPullRequestArgs) {
	t.Helper()
	installGateState(t, st)
	client := &crFakeUpload{}
	code := runMergeCandidateVerifyStage(context.Background(), cfg, req, client,
		&upload.IssuedKey{PrivateKey: make([]byte, 64)}, io.Discard)
	if len(client.ships) != 1 {
		t.Fatalf("ShipPullRequest calls = %d, want exactly 1", len(client.ships))
	}
	return code, client.ships[0]
}

// mcvRepoState is everything the pass must leave byte-identical in the
// operator's checkout: HEAD, every ref, the worktree list and the status.
func mcvRepoState(t *testing.T, dir string) string {
	t.Helper()
	return strings.Join([]string{
		crGitOut(t, dir, "rev-parse", "HEAD"),
		crGitOut(t, dir, "for-each-ref"),
		crGitOut(t, dir, "worktree", "list", "--porcelain"),
		crGitOut(t, dir, "status", "--porcelain"),
	}, "\n--\n")
}

// --- the done-means fixture ---

// TestMergeCandidateVerify_DuplicateSequenceDoneMeans is ADR-090's done-means:
// two branches that each verify green alone combine into a red merge
// candidate, and the pass reports exactly that — passed, passed, failed —
// against the head it was anchored to, in the FULL verify form.
func TestMergeCandidateVerify_DuplicateSequenceDoneMeans(t *testing.T) {
	dispatch, tipA, tipB, tipCombined := mcvRepo(t)
	counter := withMCVVerifyCounter(t)

	cases := []struct {
		branch, tip, want string
	}{
		{"a", tipA, mergeCandidatePassed},
		{"b", tipB, mergeCandidatePassed},
		{"combined", tipCombined, mergeCandidateFailed},
	}
	for _, tc := range cases {
		code, ship := runMCV(t, mcvCfg(dispatch, mcvVerifyCmd),
			mergeCandidateVerifyRequest{Branch: tc.branch, ExpectedHeadSHA: tc.tip, Cause: "base_advance"})
		if code != exitOK {
			t.Errorf("%s: exit = %d, want exitOK after a delivered report", tc.branch, code)
		}
		if ship.Outcome != upload.OutcomeMergeCandidateVerified {
			t.Errorf("%s: outcome = %q, want %q", tc.branch, ship.Outcome, upload.OutcomeMergeCandidateVerified)
		}
		if ship.MergeCandidateResult != tc.want {
			t.Errorf("%s: result = %q (%s), want %q; tail:\n%s", tc.branch, ship.MergeCandidateResult,
				ship.MergeCandidateReason, tc.want, ship.MergeCandidateOutputTail)
		}
		if ship.HeadSHA != tc.tip || ship.Branch != tc.branch {
			t.Errorf("%s: shipped head/branch = %s/%s, want %s/%s", tc.branch, ship.HeadSHA, ship.Branch, tc.tip, tc.branch)
		}
	}
	if counter.calls != 3 {
		t.Errorf("verify invocations = %d, want 3", counter.calls)
	}
	for i, s := range counter.scopes {
		if s != nil {
			t.Errorf("verify %d ran the SCOPED form with %v, want the FULL form (nil scope)", i, s)
		}
	}
	// The red tail names the collision.
	_, ship := runMCV(t, mcvCfg(dispatch, mcvVerifyCmd),
		mergeCandidateVerifyRequest{Branch: "combined", ExpectedHeadSHA: tipCombined, Cause: "base_advance"})
	if !strings.Contains(ship.MergeCandidateOutputTail, "duplicate migration sequence: 0096") {
		t.Errorf("failed tail must carry the verify output naming the collision: %q", ship.MergeCandidateOutputTail)
	}
}

// TestMergeCandidateVerify_FullFormEnv: the verify child sees NO
// FISHHAWK_VERIFY_PACKAGES — the merge candidate is never scope-narrowed.
func TestMergeCandidateVerify_FullFormEnv(t *testing.T) {
	dispatch, tipA, _, _ := mcvRepo(t)
	cmd := `printf 'pkgs=[%s]\n' "${FISHHAWK_VERIFY_PACKAGES-unset}"`
	_, ship := runMCV(t, mcvCfg(dispatch, cmd),
		mergeCandidateVerifyRequest{Branch: "a", ExpectedHeadSHA: tipA, Cause: "base_advance"})
	if ship.MergeCandidateResult != mergeCandidatePassed {
		t.Fatalf("result = %q (%s)", ship.MergeCandidateResult, ship.MergeCandidateReason)
	}
	if !strings.Contains(ship.MergeCandidateOutputTail, "pkgs=[unset]") {
		t.Errorf("verify env carried a package set, want the full form: %q", ship.MergeCandidateOutputTail)
	}
}

// TestMergeCandidateVerify_HeadMovedNeverRunsVerify: a remote tip other than
// the anchored head reports not_executed(head_moved) and the verify seam is
// invoked ZERO times — a verdict must never bind to a head it did not judge.
func TestMergeCandidateVerify_HeadMovedNeverRunsVerify(t *testing.T) {
	dispatch, tipA, tipB, _ := mcvRepo(t)
	counter := withMCVVerifyCounter(t)
	code, ship := runMCV(t, mcvCfg(dispatch, mcvVerifyCmd),
		mergeCandidateVerifyRequest{Branch: "a", ExpectedHeadSHA: tipB, Cause: "base_advance"})
	if code != exitOK {
		t.Errorf("exit = %d, want exitOK", code)
	}
	if counter.calls != 0 {
		t.Errorf("verify invocations = %d, want 0 on a moved head", counter.calls)
	}
	if ship.MergeCandidateResult != mergeCandidateNotExecuted || !strings.HasPrefix(ship.MergeCandidateReason, mcReasonHeadMoved) {
		t.Errorf("result/reason = %q/%q, want not_executed/head_moved", ship.MergeCandidateResult, ship.MergeCandidateReason)
	}
	if !strings.Contains(ship.MergeCandidateReason, tipA) || ship.HeadSHA != tipB {
		t.Errorf("reason %q must name the live tip %s; shipped head %s must be the anchored head %s",
			ship.MergeCandidateReason, tipA, ship.HeadSHA, tipB)
	}
}

// TestMergeCandidateVerify_WritesNothing is the no-commit / no-push / #3973
// non-regression: the pass never reaches a pusher, and the operator's checkout
// (HEAD, every ref, the worktree list, the status) is byte-identical after it.
func TestMergeCandidateVerify_WritesNothing(t *testing.T) {
	dispatch, _, _, tipCombined := mcvRepo(t)
	fp := &fakePusher{}
	origPusher := newPusher
	newPusher = func() pusher { return fp }
	t.Cleanup(func() { newPusher = origPusher })

	before := mcvRepoState(t, dispatch)
	_, ship := runMCV(t, mcvCfg(dispatch, mcvVerifyCmd),
		mergeCandidateVerifyRequest{Branch: "combined", ExpectedHeadSHA: tipCombined, Cause: "base_advance"})
	if ship.MergeCandidateResult != mergeCandidateFailed {
		t.Fatalf("result = %q, want failed (fixture)", ship.MergeCandidateResult)
	}
	if fp.calls != 0 || fp.gotArgs != nil || fp.pushCommittedArgs != nil {
		t.Errorf("the pass reached the pusher (CommitAndPush calls=%d, PushCommittedBranch=%v), want no push", fp.calls, fp.pushCommittedArgs)
	}
	if after := mcvRepoState(t, dispatch); after != before {
		t.Errorf("the operator checkout changed:\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

// TestMergeCandidateVerify_SurvivesTrackingRefRace is the #4835 cross-layer
// regression: the pass is anchored to a run-branch tip the dispatch checkout
// does not have yet, and a concurrent writer moves the shared remote-tracking
// ref between the fetch's read of its old value and its store. The pre-fix
// fetch named that ref and the pass reported not_executed(branch_fetch_failed)
// on `cannot lock ref ... but expected`; the private-ref fetch crosses the
// gitops fetch, this pass and the gateiso clone gate to a real verdict from a
// real `sh check.sh`, bound to the new tip.
func TestMergeCandidateVerify_SurvivesTrackingRefRace(t *testing.T) {
	dispatch, _, tipB, _ := mcvRepo(t)
	bare := crGitOut(t, dispatch, "remote", "get-url", "origin")

	// A second clone pushes a new, passing commit to branch `a`, which the
	// dispatch checkout has not fetched.
	scratch := filepath.Join(t.TempDir(), "scratch")
	crGit(t, filepath.Dir(scratch), "clone", "-q", bare, scratch)
	crGit(t, scratch, "config", "user.name", "test")
	crGit(t, scratch, "config", "user.email", "test@example.com")
	crGit(t, scratch, "config", "commit.gpgsign", "false")
	crGit(t, scratch, "checkout", "-q", "a")
	crWrite(t, scratch, "migrations/0097_a2.sql", "-- a2\n")
	crGit(t, scratch, "add", "-A")
	crGit(t, scratch, "commit", "-q", "-m", "a2")
	crGit(t, scratch, "push", "-q", "origin", "a")
	newTip := crGitOut(t, scratch, "rev-parse", "HEAD")
	if got := crGitOut(t, dispatch, "rev-parse", "refs/remotes/origin/a"); got == newTip {
		t.Fatalf("fixture: dispatch already has the new tip %s", newTip)
	}

	// Inject the race with uploadpack.packObjectsHook, which git honours from
	// GIT_CONFIG_GLOBAL on any version: it runs after the client read the
	// tracking ref's old value and before the client stores refs. The override
	// keeps maintenance.auto=false (the runTestMain pin it replaces, #3503) and
	// carries no signing keys; it is installed after every fixture clone and
	// push, so none of those runs under a hook-only config.
	cfgDir := t.TempDir()
	marker := filepath.Join(cfgDir, "hook-fired")
	hook := filepath.Join(cfgDir, "race-hook.sh")
	crWrite(t, cfgDir, "race-hook.sh", fmt.Sprintf("#!/bin/sh\necho fired >> '%s'\nGIT_DIR='%s' git update-ref refs/remotes/origin/a '%s'\nexec \"$@\"\n",
		marker, filepath.Join(dispatch, ".git"), tipB))
	if err := os.Chmod(hook, 0o755); err != nil {
		t.Fatal(err)
	}
	crWrite(t, cfgDir, "gitconfig", fmt.Sprintf("[maintenance]\n\tauto = false\n[uploadpack]\n\tpackObjectsHook = %s\n", hook))
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(cfgDir, "gitconfig"))

	counter := withMCVVerifyCounter(t)
	code, ship := runMCV(t, mcvCfg(dispatch, mcvVerifyCmd),
		mergeCandidateVerifyRequest{Branch: "a", ExpectedHeadSHA: newTip, Cause: "base_advance"})
	if code != exitOK {
		t.Errorf("exit = %d, want exitOK", code)
	}
	if b, err := os.ReadFile(marker); err != nil || strings.TrimSpace(string(b)) == "" {
		t.Fatalf("race hook never fired (%v): the fixture did not exercise the race", err)
	}
	if ship.MergeCandidateResult != mergeCandidatePassed || ship.MergeCandidateReason != "" {
		t.Fatalf("result/reason = %q/%q, want passed with no reason; tail:\n%s",
			ship.MergeCandidateResult, ship.MergeCandidateReason, ship.MergeCandidateOutputTail)
	}
	if ship.HeadSHA != newTip {
		t.Errorf("shipped head = %s, want the new tip %s", ship.HeadSHA, newTip)
	}
	if counter.calls != 1 {
		t.Errorf("verify invocations = %d, want 1", counter.calls)
	}
	if got := crGitOut(t, dispatch, "rev-parse", "refs/remotes/origin/a"); got != newTip {
		t.Errorf("tracking ref = %s, want the fetched tip %s (not the racer %s)", got, newTip, tipB)
	}
}

// TestMergeCandidateVerify_RedactsAndBoundsTail: a token-shaped secret in the
// verify output never ships, and the tail is bounded to its LAST bytes.
func TestMergeCandidateVerify_RedactsAndBoundsTail(t *testing.T) {
	dispatch, tipA, _, _ := mcvRepo(t)
	secret := "ghp_" + strings.Repeat("A1b2C3d4E5", 4)[:36]
	cmd := `i=0; while [ $i -lt 400 ]; do echo "filler line $i ................"; i=$((i+1)); done; echo "token=` + secret + `"; echo "END-OF-OUTPUT"`
	_, ship := runMCV(t, mcvCfg(dispatch, cmd),
		mergeCandidateVerifyRequest{Branch: "a", ExpectedHeadSHA: tipA, Cause: "base_advance"})
	if strings.Contains(ship.MergeCandidateOutputTail, secret) {
		t.Errorf("the shipped tail carries the secret: %q", ship.MergeCandidateOutputTail)
	}
	if n := len(ship.MergeCandidateOutputTail); n > upload.MaxMergeCandidateOutputTailBytes || n == 0 {
		t.Errorf("tail length = %d, want 1..%d", n, upload.MaxMergeCandidateOutputTailBytes)
	}
	if !strings.Contains(ship.MergeCandidateOutputTail, "END-OF-OUTPUT") {
		t.Errorf("tail must keep the END of the output: %q", ship.MergeCandidateOutputTail)
	}
}

// TestMergeCandidateEvidence_RedactsBeforeTheCut: a secret straddling the
// tail bound is redacted on the whole output first, so no half of it survives
// the cut.
func TestMergeCandidateEvidence_RedactsBeforeTheCut(t *testing.T) {
	secret := "ghp_" + strings.Repeat("Z9y8X7w6V5", 4)[:36]
	pad := strings.Repeat("x", upload.MaxMergeCandidateOutputTailBytes-20)
	got := mergeCandidateEvidence(secret+pad, mergeCandidateFailed).tail
	if strings.Contains(got, secret[18:]) {
		t.Errorf("the surviving half of a cut secret shipped: %q", got[:40])
	}
}

// TestMergeCandidateVerify_NotExecutedArms: every path that never judged the
// tree reports not_executed — never failed — and ships exactly once.
func TestMergeCandidateVerify_NotExecutedArms(t *testing.T) {
	original := saveVerifyOutput
	saveVerifyOutput = func(_, _ string) (string, verifyOutputPruned, error, error) {
		t.Error("not_executed touched the verify output store")
		return "", verifyOutputPruned{}, nil, nil
	}
	t.Cleanup(func() { saveVerifyOutput = original })
	dispatch, tipA, _, _ := mcvRepo(t)

	t.Run("no_verify_command", func(t *testing.T) {
		counter := withMCVVerifyCounter(t)
		_, ship := runMCV(t, mcvCfg(dispatch, ""),
			mergeCandidateVerifyRequest{Branch: "a", ExpectedHeadSHA: tipA, Cause: "base_advance"})
		if ship.MergeCandidateResult != mergeCandidateNotExecuted || ship.MergeCandidateReason != mcReasonNoVerifyCommand {
			t.Errorf("result/reason = %q/%q", ship.MergeCandidateResult, ship.MergeCandidateReason)
		}
		if counter.calls != 0 {
			t.Errorf("verify invocations = %d, want 0", counter.calls)
		}
	})
	t.Run("not_a_work_tree", func(t *testing.T) {
		_, ship := runMCV(t, mcvCfg(t.TempDir(), mcvVerifyCmd),
			mergeCandidateVerifyRequest{Branch: "a", ExpectedHeadSHA: tipA, Cause: "base_advance"})
		if ship.MergeCandidateResult != mergeCandidateNotExecuted || !strings.HasPrefix(ship.MergeCandidateReason, mcReasonTreeUnavailable) {
			t.Errorf("result/reason = %q/%q", ship.MergeCandidateResult, ship.MergeCandidateReason)
		}
	})
	t.Run("fetch_failed_redacted", func(t *testing.T) {
		secret := "ghp_" + strings.Repeat("Q1w2E3r4T5", 4)[:36]
		orig := fetchMergeCandidateTip
		fetchMergeCandidateTip = func(context.Context, string, string, string, string) (string, error) {
			return "", errors.New("fatal: could not read from https://x-access-token:" + secret + "@github.com/acme/widgets")
		}
		t.Cleanup(func() { fetchMergeCandidateTip = orig })
		counter := withMCVVerifyCounter(t)
		_, ship := runMCV(t, mcvCfg(dispatch, mcvVerifyCmd),
			mergeCandidateVerifyRequest{Branch: "a", ExpectedHeadSHA: tipA, Cause: "base_advance"})
		if ship.MergeCandidateResult != mergeCandidateNotExecuted || !strings.HasPrefix(ship.MergeCandidateReason, mcReasonBranchFetchFailed) {
			t.Errorf("result/reason = %q/%q", ship.MergeCandidateResult, ship.MergeCandidateReason)
		}
		if strings.Contains(ship.MergeCandidateReason, secret) {
			t.Errorf("the fetch error's credential shipped: %q", ship.MergeCandidateReason)
		}
		if counter.calls != 0 {
			t.Errorf("verify invocations = %d, want 0", counter.calls)
		}
	})
	for _, tc := range []struct {
		name    string
		outcome string
		disp    gateDisposition
		out     string
		want    string
	}{
		{"refused", "failed", gateRefused, "refused", mcReasonGateRefused},
		{"unavailable", "failed", gateUnavailable, "host", mcReasonGateUnavailable},
		{"timed_out", "failed", gateTimedOut, "killed", mcReasonGateTimedOut},
		{"skipped", "skipped", gateExecuted, "", mcReasonGateSkipped},
		// The exit-code dispositions (#4022) classify with SIGNATURE-FREE output,
		// so only the disposition arm can make them not_executed: without it
		// both fall to the default verify_failed.
		{"temp_fail_exit_75", "failed", gateTempFail, "", mcReasonTempFail},
		{"lock_refused_exit_73", "failed", gateLockRefused, "", mcReasonLockContended},
		// A container launch failure (#5408, ADR-102 A1): only the disposition
		// arm makes it not_executed.
		{"launch_failed", "failed", gateLaunchFailed, "", mcReasonGateLaunchFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orig := mergeCandidateVerifyFn
			mergeCandidateVerifyFn = func(context.Context, string, string, string, time.Duration, []string, ...string) (agent.Event, string, string, gateDisposition) {
				return verifyRunEvent("verify", "h", "t", 1, tc.out, tc.outcome), tc.out, tc.outcome, tc.disp
			}
			t.Cleanup(func() { mergeCandidateVerifyFn = orig })
			_, ship := runMCV(t, mcvCfg(dispatch, mcvVerifyCmd),
				mergeCandidateVerifyRequest{Branch: "a", ExpectedHeadSHA: tipA, Cause: "base_advance"})
			if ship.MergeCandidateResult != mergeCandidateNotExecuted || ship.MergeCandidateReason != tc.want {
				t.Errorf("result/reason = %q/%q, want not_executed/%s", ship.MergeCandidateResult, ship.MergeCandidateReason, tc.want)
			}
		})
	}
	// The #3948 text classifier is deleted (#4022): scripts/test's refusal
	// TEXT from an executed gate that did NOT exit 73 is an ordinary failure,
	// so a regression that re-adds text scraping reddens this.
	t.Run("refusal_text_without_exit_73_is_verify_failed", func(t *testing.T) {
		result, reason := classifyMergeCandidateVerify("failed", gateExecuted,
			"scripts/test: another RUNNER verify still holds the lock at /l after 600s\n")
		if result != mergeCandidateFailed || reason != "verify_failed" {
			t.Errorf("result/reason = %q/%q, want %s/verify_failed", result, reason, mergeCandidateFailed)
		}
	})
}

// TestMergeCandidateVerify_ReportFailureExitsFailure: an undelivered report is
// the one exitFailure path, so the stage is reaped rather than silently "ok".
func TestMergeCandidateVerify_ReportFailureExitsFailure(t *testing.T) {
	dispatch, tipA, _, _ := mcvRepo(t)
	installGateState(t, nil)
	client := &crFakeUpload{err: errors.New("backend down")}
	code := runMergeCandidateVerifyStage(context.Background(), mcvCfg(dispatch, mcvVerifyCmd),
		mergeCandidateVerifyRequest{Branch: "a", ExpectedHeadSHA: tipA, Cause: "base_advance"},
		client, &upload.IssuedKey{PrivateKey: make([]byte, 64)}, io.Discard)
	if code != exitFailure {
		t.Errorf("exit = %d, want exitFailure on an undelivered report", code)
	}
	if len(client.ships) != 1 {
		t.Errorf("ShipPullRequest calls = %d, want 1", len(client.ships))
	}
}

// TestMergeCandidateVerifyFromPrompt: only a fully populated instruction is a
// pass; a half-populated one is NO pass.
func TestMergeCandidateVerifyFromPrompt(t *testing.T) {
	full := func() *upload.FetchedPrompt {
		return &upload.FetchedPrompt{MergeCandidateVerify: true, MergeCandidateVerifyBranch: "b",
			MergeCandidateVerifyExpectedHeadSHA: "abc", MergeCandidateVerifyCause: "fan_in"}
	}
	if got := mergeCandidateVerifyFromPrompt(full()); got == nil ||
		*got != (mergeCandidateVerifyRequest{Branch: "b", ExpectedHeadSHA: "abc", Cause: "fan_in"}) {
		t.Errorf("full instruction = %+v", got)
	}
	for name, mutate := range map[string]func(p *upload.FetchedPrompt){
		"flag_off":    func(p *upload.FetchedPrompt) { p.MergeCandidateVerify = false },
		"no_branch":   func(p *upload.FetchedPrompt) { p.MergeCandidateVerifyBranch = "" },
		"no_head":     func(p *upload.FetchedPrompt) { p.MergeCandidateVerifyExpectedHeadSHA = "" },
		"no_cause":    func(p *upload.FetchedPrompt) { p.MergeCandidateVerifyCause = "" },
		"nil_payload": nil,
	} {
		var p *upload.FetchedPrompt
		if mutate != nil {
			p = full()
			mutate(p)
		}
		if got := mergeCandidateVerifyFromPrompt(p); got != nil {
			t.Errorf("%s: got %+v, want nil", name, got)
		}
	}
}

// TestRun_MergeCandidateVerifyRoutesBeforeLineage drives the real run() with a
// served instruction: the pass reports once, the agent is NEVER invoked,
// nothing is pushed, and the lineage-worktree block is never reached — the
// operator checkout's worktree list and refs are byte-identical (#3973).
func TestRun_MergeCandidateVerifyRoutesBeforeLineage(t *testing.T) {
	dispatch, tipA, _, _ := mcvRepo(t)
	implementEnv(t, "acme/widgets", "main")
	installGateState(t, nil)
	withFakeInvoker(t, &fakeInvoker{
		canned:   agent.Result{OK: true},
		onInvoke: func(int, agent.Invocation) { t.Error("the agent was invoked on a verify-only pass") },
	})
	fu := newFakeUploader(t)
	fu.promptResp = &upload.FetchedPrompt{
		StageID: "stage-mcv", StageType: "implement", Prompt: "implement", PromptHash: "h",
		VerifyCommand:                       mcvVerifyCmd,
		VerifyTimeoutSeconds:                60,
		MergeCandidateVerify:                true,
		MergeCandidateVerifyBranch:          "a",
		MergeCandidateVerifyExpectedHeadSHA: tipA,
		MergeCandidateVerifyCause:           "base_advance",
	}
	withFakeUploader(t, fu)
	fp := &fakePusher{}
	origPusher := newPusher
	newPusher = func() pusher { return fp }
	t.Cleanup(func() { newPusher = origPusher })

	before := mcvRepoState(t, dispatch)
	var stderr strings.Builder
	got := run([]string{
		"--run-id", "11111111-2222-3333-4444-555555555555",
		"--backend-url", "https://api.fishhawk.test",
		"--workflow", "feature_change", "--stage", "implement",
		"--stage-id", "stage-mcv",
		"--working-dir", dispatch,
		"--fetch-prompt", "--upload-trace",
	}, &stderr)
	if got != exitOK {
		t.Fatalf("run = %d, want exitOK:\n%s", got, stderr.String())
	}
	if len(fu.gotPRCalls) != 1 {
		t.Fatalf("ShipPullRequest calls = %d, want 1:\n%s", len(fu.gotPRCalls), stderr.String())
	}
	ship := fu.gotPRCalls[0]
	if ship.Outcome != upload.OutcomeMergeCandidateVerified || ship.MergeCandidateResult != mergeCandidatePassed || ship.HeadSHA != tipA {
		t.Errorf("shipped %s/%s at %s, want merge_candidate_verified/passed at %s",
			ship.Outcome, ship.MergeCandidateResult, ship.HeadSHA, tipA)
	}
	if fp.calls != 0 || fp.pushCommittedArgs != nil {
		t.Error("the verify-only pass reached the pusher")
	}
	if after := mcvRepoState(t, dispatch); after != before {
		t.Errorf("the operator checkout changed (lineage provisioning reached?):\nbefore:\n%s\nafter:\n%s", before, after)
	}
	if lines := logLines(stderr.String(), "merge_candidate_verify_reported"); len(lines) != 1 {
		t.Errorf("merge_candidate_verify_reported lines = %d, want 1", len(lines))
	}
}

// --- #4250: failure evidence from the WHOLE output ---

// withMCVVerifyOutput stubs the verify seam to return out with the given
// gate outcome.
func withMCVVerifyOutput(t *testing.T, out, outcome string) {
	t.Helper()
	orig := mergeCandidateVerifyFn
	mergeCandidateVerifyFn = func(context.Context, string, string, string, time.Duration, []string, ...string) (agent.Event, string, string, gateDisposition) {
		return agent.Event{}, out, outcome, gateExecuted
	}
	t.Cleanup(func() { mergeCandidateVerifyFn = orig })
}

// mcvEarlyFailOutput is shaped like `scripts/test verify`: an EARLY module's
// FAIL block, then ~100 KB of later-module ok lines, then the module summary.
func mcvEarlyFailOutput(assertion string) string {
	var b strings.Builder
	b.WriteString(">>> ./backend\n")
	b.WriteString("--- FAIL: TestEarlyThing (0.01s)\n")
	b.WriteString("    " + assertion + "\n")
	b.WriteString("FAIL\n")
	b.WriteString("FAIL\tgithub.com/x/backend/internal/early\t0.5s\n")
	for b.Len() < 100*1024 {
		b.WriteString("ok  \tgithub.com/x/runner/internal/later\t0.1s\n")
	}
	b.WriteString("scripts/test: 1 of 8 modules failed:\n  - ./backend\n")
	return b.String()
}

// TestMergeCandidateVerify_FailuresNameEarlyFailureUnderLateOkLines is the
// #4250 done-means: an early module's FAIL scrolls out of the 4 KiB tail, and
// the SINGLE shipped report still names the failing test, its assertion line
// and its package in MergeCandidateFailures, and in the parsed summary.
func TestMergeCandidateVerify_FailuresNameEarlyFailureUnderLateOkLines(t *testing.T) {
	dispatch, tipA, _, _ := mcvRepo(t)
	withMCVVerifyOutput(t, mcvEarlyFailOutput("early_test.go:42: want 1, got 2"), "failed")
	_, ship := runMCV(t, mcvCfg(dispatch, mcvVerifyCmd),
		mergeCandidateVerifyRequest{Branch: "a", ExpectedHeadSHA: tipA, Cause: "base_advance"})
	if ship.MergeCandidateResult != mergeCandidateFailed {
		t.Fatalf("result = %q (%s), want failed", ship.MergeCandidateResult, ship.MergeCandidateReason)
	}
	// Precondition: the fixture reproduces the incident.
	if strings.Contains(ship.MergeCandidateOutputTail, "TestEarlyThing") ||
		!strings.HasSuffix(ship.MergeCandidateOutputTail, "  - ./backend\n") {
		t.Fatalf("precondition: the 4 KiB tail must exclude the early FAIL and end with the module summary")
	}
	for _, want := range []string{"--- FAIL: TestEarlyThing", "early_test.go:42: want 1, got 2", "FAIL\tgithub.com/x/backend/internal/early"} {
		if !strings.Contains(ship.MergeCandidateFailures, want) {
			t.Errorf("MergeCandidateFailures missing %q:\n%s", want, ship.MergeCandidateFailures)
		}
	}
	if n := len(ship.MergeCandidateFailures); n > upload.MaxMergeCandidateFailuresBytes {
		t.Errorf("MergeCandidateFailures = %d bytes, over %d", n, upload.MaxMergeCandidateFailuresBytes)
	}
	want := &upload.MergeCandidateFailureSummary{
		Packages: []string{"github.com/x/backend/internal/early"}, Tests: []string{"TestEarlyThing"},
	}
	if !reflect.DeepEqual(ship.MergeCandidateFailureSummary, want) {
		t.Errorf("summary = %+v, want %+v", ship.MergeCandidateFailureSummary, want)
	}
}

// TestMergeCandidateVerify_BuildFailedKeepsCompilerError is approval condition
// C1: a package fails `[build failed]` and its multi-line compiler error sits
// FAR above the FAIL line (parallel builds); the shipped excerpt retains the
// compiler error lines and the summary lists the package as build-failed.
func TestMergeCandidateVerify_BuildFailedKeepsCompilerError(t *testing.T) {
	dispatch, tipA, _, _ := mcvRepo(t)
	compile1 := "internal/early/early.go:12:2: undefined: frobnicate"
	compile2 := "internal/early/early.go:13:9: cannot use x (variable of type int) as string value in return statement"
	out := ">>> ./backend\n" +
		"# github.com/x/backend/internal/early\n" + compile1 + "\n" + compile2 + "\n" +
		strings.Repeat("ok  \tgithub.com/x/backend/internal/other\t0.1s\n", 200) +
		"FAIL\tgithub.com/x/backend/internal/early [build failed]\n" +
		strings.Repeat("ok  \tgithub.com/x/runner/internal/later\t0.1s\n", 200) +
		"scripts/test: 1 of 8 modules failed:\n  - ./backend\n"
	withMCVVerifyOutput(t, out, "failed")
	_, ship := runMCV(t, mcvCfg(dispatch, mcvVerifyCmd),
		mergeCandidateVerifyRequest{Branch: "a", ExpectedHeadSHA: tipA, Cause: "base_advance"})
	for _, want := range []string{compile1, compile2, "FAIL\tgithub.com/x/backend/internal/early [build failed]"} {
		if !strings.Contains(ship.MergeCandidateFailures, want) {
			t.Errorf("MergeCandidateFailures missing %q:\n%s", want, ship.MergeCandidateFailures)
		}
	}
	if s := ship.MergeCandidateFailureSummary; s == nil || !reflect.DeepEqual(s.BuildFailed, []string{"github.com/x/backend/internal/early"}) {
		t.Errorf("summary = %+v, want build_failed naming the package", s)
	}
}

// TestMergeCandidateVerify_FailuresPerMode: a passed pass ships no failure
// evidence even when its output carries a FAIL-shaped line; a failed pass
// without a signal or a confirmed exit ships only its unchanged tail.
func TestMergeCandidateVerify_FailuresPerMode(t *testing.T) {
	dispatch, tipA, _, _ := mcvRepo(t)
	req := mergeCandidateVerifyRequest{Branch: "a", ExpectedHeadSHA: tipA, Cause: "base_advance"}

	t.Run("passed ships none", func(t *testing.T) {
		withMCVVerifyOutput(t, "--- FAIL: TestLooksRed (0.00s)\nFAIL\tm/x\t0.1s\nok\n", "passed")
		_, ship := runMCV(t, mcvCfg(dispatch, mcvVerifyCmd), req)
		if ship.MergeCandidateResult != mergeCandidatePassed {
			t.Fatalf("result = %q", ship.MergeCandidateResult)
		}
		if ship.MergeCandidateFailures != "" || ship.MergeCandidateFailureSummary != nil {
			t.Errorf("a passed pass shipped failure evidence: %q / %+v", ship.MergeCandidateFailures, ship.MergeCandidateFailureSummary)
		}
	})
	t.Run("failed without a signal or confirmed exit ships none", func(t *testing.T) {
		out := "scripts/test: schema-sync drift: backend/internal/spec/schemas/workflow-v2.schema.json differs\n"
		withMCVVerifyOutput(t, out, "failed")
		_, ship := runMCV(t, mcvCfg(dispatch, mcvVerifyCmd), req)
		if ship.MergeCandidateResult != mergeCandidateFailed {
			t.Fatalf("result = %q", ship.MergeCandidateResult)
		}
		if ship.MergeCandidateFailures != "" || ship.MergeCandidateFailureSummary != nil {
			t.Errorf("no-signal failure shipped evidence: %q / %+v", ship.MergeCandidateFailures, ship.MergeCandidateFailureSummary)
		}
		if ship.MergeCandidateOutputTail != out {
			t.Errorf("tail = %q, want the whole short output", ship.MergeCandidateOutputTail)
		}
	})
}

// TestMergeCandidateVerify_FailuresAreRedacted: a token on the assertion line —
// inside the excerpt's context window — never ships in MergeCandidateFailures
// or the summary; only redaction-before-extraction removes it.
func TestMergeCandidateVerify_FailuresAreRedacted(t *testing.T) {
	dispatch, tipA, _, _ := mcvRepo(t)
	secret := "ghp_" + strings.Repeat("M1n2B3v4C5", 4)[:36]
	withMCVVerifyOutput(t, mcvEarlyFailOutput("early_test.go:42: token="+secret+" rejected"), "failed")
	_, ship := runMCV(t, mcvCfg(dispatch, mcvVerifyCmd),
		mergeCandidateVerifyRequest{Branch: "a", ExpectedHeadSHA: tipA, Cause: "base_advance"})
	if !strings.Contains(ship.MergeCandidateFailures, "early_test.go:42: token=") {
		t.Fatalf("precondition: the assertion line must be inside the excerpt:\n%s", ship.MergeCandidateFailures)
	}
	if strings.Contains(ship.MergeCandidateFailures, secret) {
		t.Errorf("the shipped failures excerpt carries the secret")
	}
}

// TestMergeCandidateEvidence_SummaryTestsAreRedacted: a token carried in a
// `t.Run` subtest NAME lands in the summary's Tests list, so the summary must be
// parsed over the REDACTED output, never the raw one.
func TestMergeCandidateEvidence_SummaryTestsAreRedacted(t *testing.T) {
	secret := "ghp_" + strings.Repeat("K1j2H3g4F5", 4)[:36]
	out := "--- FAIL: TestLogin/" + secret + " (0.00s)\n    login_test.go:7: rejected\n" +
		"FAIL\tgithub.com/x/backend/internal/login\t0.1s\n"
	if red, _ := redactString(out); strings.Contains(red, secret) {
		t.Fatalf("precondition: the default redaction patterns must match the fixture token")
	}
	ev := mergeCandidateEvidence(out, mergeCandidateFailed)
	if ev.summary == nil || len(ev.summary.Tests) != 1 || !strings.HasPrefix(ev.summary.Tests[0], "TestLogin/") {
		t.Fatalf("precondition: the summary must name the subtest, got %+v", ev.summary)
	}
	for _, name := range ev.summary.Tests {
		if strings.Contains(name, secret) {
			t.Errorf("summary test name %q carries the raw token", name)
		}
	}
}

// TestMergeCandidateEvidence_SummarySurvivesTheBudget is approval condition
// C2: when the failure blocks overrun the 8 KiB excerpt, a LATER failing
// package is omitted from the excerpt but still named by the summary, which is
// parsed over the WHOLE redacted output.
func TestMergeCandidateEvidence_SummarySurvivesTheBudget(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 200; i++ {
		fmt.Fprintf(&b, "--- FAIL: TestBulk%03d/%s (0.00s)\n    bulk_test.go:%d: want ok\n", i, strings.Repeat("case_", 20), i)
	}
	b.WriteString("FAIL\tgithub.com/x/backend/internal/bulk\t0.5s\n")
	b.WriteString("FAIL\tgithub.com/x/runner/internal/late\t0.2s\n")
	ev := mergeCandidateEvidence(b.String(), mergeCandidateFailed)
	if strings.Contains(ev.failures(""), "internal/late") {
		t.Fatalf("precondition: the late package must be past the excerpt budget")
	}
	if !strings.Contains(ev.failures(""), "omitted over the") {
		t.Errorf("an overrun excerpt must end with the omitted marker")
	}
	if ev.summary == nil || !reflect.DeepEqual(ev.summary.Packages,
		[]string{"github.com/x/backend/internal/bulk", "github.com/x/runner/internal/late"}) || !ev.summary.Lossy {
		t.Errorf("summary = %+v, want both packages named and lossy (200 tests > the 10-entry cap)", ev.summary)
	}
}

// TestMergeCandidateVerify_ContainerWorkTreePreflightIsNotExecuted drives the
// REAL chain — runMergeCandidateVerifyStage → mergeCandidateVerify →
// runVerifyCommittedTree → runBoundedGateArgvDisposed → runGateInContainer —
// against the dispatch clone of a real origin, on the container path with
// both runtime seams scripted (#4392). When git cannot see /work (the run
// df957692 shape: the preflight exits 128 for dubious ownership) the gate
// never runs and the pass reports a re-triggerable not_executed /
// verify_gate_unavailable, never failed / verify_failed. The gate_red arm is
// the control: with a healthy preflight the same fixture's red gate reports
// failed / verify_failed, so the first arm is not vacuous. Dropping
// withGitWorkTreeRequired at runVerifyCommittedTreeEnv's seam call turns the
// preflight_fails arm red (the gate's exit 1 is an executed red).
func TestMergeCandidateVerify_ContainerWorkTreePreflightIsNotExecuted(t *testing.T) {
	dispatch, tipA, _, _ := mcvRepo(t)
	redGate := func(label string, n int) (string, int, bool) {
		if label == "gate_run" {
			return "fatal: /work is not a git work tree\n", 1, false
		}
		return serviceHappyPath(label, n)
	}
	for _, tc := range []struct {
		name       string
		preflight  func(int) (string, int, bool)
		wantResult string
		wantReason string
		wantRuns   int
	}{
		{name: "preflight_fails", preflight: func(int) (string, int, bool) {
			return "fatal: detected dubious ownership in repository at '/work'\n", 128, false
		}, wantResult: mergeCandidateNotExecuted, wantReason: mcReasonGateUnavailable, wantRuns: 0},
		{name: "gate_red", wantResult: mergeCandidateFailed, wantReason: "verify_failed", wantRuns: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := containerState("img:1", "/nonexistent/daemon.sock", io.Discard)
			g := scriptGateExec(t, redGate)
			g.preflight = tc.preflight
			code, ship := runMCVWithState(t, mcvCfg(dispatch, mcvVerifyCmd),
				mergeCandidateVerifyRequest{Branch: "a", ExpectedHeadSHA: tipA, Cause: "base_advance"}, st)
			if code != exitOK {
				t.Errorf("exit = %d, want exitOK", code)
			}
			if ship.MergeCandidateResult != tc.wantResult || ship.MergeCandidateReason != tc.wantReason {
				t.Errorf("result/reason = %q/%q, want %s/%s", ship.MergeCandidateResult, ship.MergeCandidateReason, tc.wantResult, tc.wantReason)
			}
			if g.counts["worktree_preflight"] != 1 || g.counts["gate_run"] != tc.wantRuns {
				t.Errorf("preflight runs = %d, gate runs = %d, want 1 / %d: %q", g.counts["worktree_preflight"], g.counts["gate_run"], tc.wantRuns, g.order)
			}
		})
	}
}

// mcvDockerLaunch125Text is a runtime-authored daemon failure: docker's own
// 125, printed before any gate command started. The merge-candidate launch
// golden (testdata/wire/merge_candidate_launch_failed_report.json) carries it.
const mcvDockerLaunch125Text = "docker: Error response from daemon: failed to create shim task: OCI runtime create failed: unable to start container process: unknown.\n"

// mcvPostLaunchCommandText is what the verify COMMAND printed before exiting
// 125 itself: the post-launch golden
// (testdata/wire/merge_candidate_post_launch_exit125_report.json) carries it.
const mcvPostLaunchCommandText = "verify: the command itself exited 125\n"

// mcvToolchainMismatchText is a FIXED stale-gate-image refusal (#5453): what
// scripts/test lint prints inside the gate container when check-gate-image
// --host exits 3 on an image whose go is older than a go.work directive, after
// which the script exits 75. The shared golden
// testdata/wire/merge_candidate_toolchain_mismatch_report.json carries it as
// the tail; TestMergeCandidateVerify_StaleGateImageRealScript drives the REAL
// script for the same case.
const mcvToolchainMismatchText = "check-gate-image: host go go1.26.0 (GOTOOLCHAIN=local, which never switches) is older than go.work:3 `go 1.27.0`, so `go` refuses the module — deploy/gate-image/Dockerfile:12 GO_VERSION 1.27.4 is the pinned Go: rebuild the gate image or put go1.27.4 first on PATH\n" +
	"check-gate-image: 1 host toolchain violation(s) against coherent pins (exit 3: the host/image toolchain, not the tree)\n" +
	"scripts/test: host_toolchain_mismatch: lint REFUSED — the host golangci-lint/gofmt/go above differ from this checkout's gate-image pins (deploy/gate-image/Dockerfile).\n" +
	"The change was NOT judged (exit 75, EX_TEMPFAIL). Do not edit files or request a scope amendment to \"fix\" it.\n" +
	"scripts/test: gate_image_stale: the gate image fishhawk-gate:stale-test carries the toolchain above, not this checkout's deploy/gate-image/Dockerfile pins.\n" +
	"  docker buildx build --load --build-context frontend=./frontend -t fishhawk-gate:local deploy/gate-image\n"

// mcvWireGolden decodes a shared merge-candidate report golden.
func mcvWireGolden(t *testing.T, name string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", name))
	if err != nil {
		t.Fatalf("read shared golden %s: %v", name, err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("decode shared golden %s: %v", name, err)
	}
	return m
}

// TestMergeCandidateVerify_ContainerLaunchMarker is the RUNNER half of the
// #5408 cross-boundary pair: it drives the REAL merge-candidate pass through
// runVerifyCommittedTree and runGateInContainer on the container path (both
// runtime seams scripted) and pins that a runtime 125/126/127 with NO launch
// marker ships not_executed / verify_gate_launch_failed, while the same codes
// after the marker ship failed / verify_failed with the marker stripped. The
// two 125 arms are asserted equal to the shared goldens the backend's
// TestShipPullRequest_MergeCandidateVerified_ContainerLaunchGoldens posts
// through the real /pull-request handler.
func TestMergeCandidateVerify_ContainerLaunchMarker(t *testing.T) {
	// The fixed wire goldens represent a runner without local storage.
	original := saveVerifyOutput
	saveVerifyOutput = verifyOutputUnavailable
	t.Cleanup(func() { saveVerifyOutput = original })
	dispatch, tipA, _, _ := mcvRepo(t)
	for _, tc := range []struct {
		name       string
		text       string
		code       int
		marker     bool
		wantResult string
		wantReason string
		golden     string
	}{
		{"launch_failed_125", mcvDockerLaunch125Text, 125, false, mergeCandidateNotExecuted, mcReasonGateLaunchFailed, "merge_candidate_launch_failed_report.json"},
		{"launch_failed_126", dockerLaunch127Text, 126, false, mergeCandidateNotExecuted, mcReasonGateLaunchFailed, ""},
		{"launch_failed_127", dockerLaunch127Text, 127, false, mergeCandidateNotExecuted, mcReasonGateLaunchFailed, ""},
		{"post_launch_exit_125", mcvPostLaunchCommandText, 125, true, mergeCandidateFailed, "verify_failed", "merge_candidate_post_launch_exit125_report.json"},
		{"post_launch_exit_126", mcvPostLaunchCommandText, 126, true, mergeCandidateFailed, "verify_failed", ""},
		{"post_launch_exit_127", mcvPostLaunchCommandText, 127, true, mergeCandidateFailed, "verify_failed", ""},
		// #5453: the in-gate script's own exit 75 (a stale gate image) is the
		// change NOT judged — never failed / verify_failed.
		{"post_launch_exit_75_toolchain_mismatch", mcvToolchainMismatchText, verifyExitTempFail, true, mergeCandidateNotExecuted, mcReasonTempFail, "merge_candidate_toolchain_mismatch_report.json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := containerState("img:1", "/nonexistent/daemon.sock", io.Discard)
			scriptLaunchGate(t, tc.text, tc.code, tc.marker, false)
			code, ship := runMCVWithState(t, mcvCfg(dispatch, mcvVerifyCmd),
				mergeCandidateVerifyRequest{Branch: "a", ExpectedHeadSHA: tipA, Cause: "base_advance"}, st)
			if code != exitOK {
				t.Errorf("exit = %d, want exitOK", code)
			}
			if ship.MergeCandidateResult != tc.wantResult || ship.MergeCandidateReason != tc.wantReason {
				t.Fatalf("result/reason = %q/%q, want %s/%s", ship.MergeCandidateResult, ship.MergeCandidateReason, tc.wantResult, tc.wantReason)
			}
			if strings.Contains(ship.MergeCandidateOutputTail, "fishhawk-gate-launched:") {
				t.Errorf("the launch marker leaked into the shipped tail: %q", ship.MergeCandidateOutputTail)
			}
			if tc.golden == "" {
				return
			}
			want := mcvWireGolden(t, tc.golden)
			str := func(k string) string { v, _ := want[k].(string); return v }
			if str("merge_candidate_result") != ship.MergeCandidateResult ||
				str("merge_candidate_reason") != ship.MergeCandidateReason ||
				str("merge_candidate_output_tail") != ship.MergeCandidateOutputTail ||
				str("merge_candidate_failures") != ship.MergeCandidateFailures {
				t.Errorf("shipped fields drifted from %s:\n result=%q reason=%q\n tail=%q\n failures=%q",
					tc.golden, ship.MergeCandidateResult, ship.MergeCandidateReason, ship.MergeCandidateOutputTail, ship.MergeCandidateFailures)
			}
			if str("outcome") != upload.OutcomeMergeCandidateVerified {
				t.Errorf("golden outcome = %q, want %s", str("outcome"), upload.OutcomeMergeCandidateVerified)
			}
			for key, shipped := range map[string]bool{
				"head_sha":                        ship.HeadSHA != "",
				"branch":                          ship.Branch != "",
				"merge_candidate_result":          ship.MergeCandidateResult != "",
				"merge_candidate_reason":          ship.MergeCandidateReason != "",
				"merge_candidate_output_tail":     ship.MergeCandidateOutputTail != "",
				"merge_candidate_failures":        ship.MergeCandidateFailures != "",
				"merge_candidate_failure_summary": ship.MergeCandidateFailureSummary != nil,
			} {
				if _, inGolden := want[key]; inGolden != shipped {
					t.Errorf("golden %s has %s = %t, but the runner shipped it = %t", tc.golden, key, inGolden, shipped)
				}
			}
		})
	}
	// Approval condition L5(b): the launch-failure tail goes through the SAME
	// mergeCandidateEvidence path (redactString, then the
	// MaxMergeCandidateOutputTailBytes bound) as every other tail, so a
	// credential in the runtime's own text never ships.
	t.Run("launch_failed_tail_is_redacted_and_bounded", func(t *testing.T) {
		secret := "ghp_" + strings.Repeat("Z9y8X7w6V5", 4)[:36]
		text := "docker: Error response from daemon: Get \"https://x-access-token:" + secret + "@ghcr.io/v2/\": unauthorized.\n" +
			strings.Repeat("pull chatter\n", upload.MaxMergeCandidateOutputTailBytes/8)
		st := containerState("img:1", "/nonexistent/daemon.sock", io.Discard)
		scriptLaunchGate(t, text, 125, false, false)
		_, ship := runMCVWithState(t, mcvCfg(dispatch, mcvVerifyCmd),
			mergeCandidateVerifyRequest{Branch: "a", ExpectedHeadSHA: tipA, Cause: "base_advance"}, st)
		if ship.MergeCandidateResult != mergeCandidateNotExecuted || ship.MergeCandidateReason != mcReasonGateLaunchFailed {
			t.Fatalf("result/reason = %q/%q", ship.MergeCandidateResult, ship.MergeCandidateReason)
		}
		for name, v := range map[string]string{"tail": ship.MergeCandidateOutputTail, "failures": ship.MergeCandidateFailures} {
			if strings.Contains(v, secret) || strings.Contains(v, secret[18:]) {
				t.Errorf("the runtime text's credential shipped in %s", name)
			}
		}
		if n := len(ship.MergeCandidateOutputTail); n == 0 || n > upload.MaxMergeCandidateOutputTailBytes {
			t.Errorf("tail length = %d, want within (0, %d]", n, upload.MaxMergeCandidateOutputTailBytes)
		}
	})
	t.Run("launch_failed_short_credential_redacted", func(t *testing.T) {
		secret := "ghp_" + strings.Repeat("Q1w2E3r4T5", 4)[:36]
		st := containerState("img:1", "/nonexistent/daemon.sock", io.Discard)
		scriptLaunchGate(t, "docker: Error response from daemon: token "+secret+" rejected\n", 125, false, false)
		_, ship := runMCVWithState(t, mcvCfg(dispatch, mcvVerifyCmd),
			mergeCandidateVerifyRequest{Branch: "a", ExpectedHeadSHA: tipA, Cause: "base_advance"}, st)
		if !strings.HasPrefix(ship.MergeCandidateOutputTail, "gate container: launch failed:") {
			t.Fatalf("tail = %q, want the launch-failed lead", ship.MergeCandidateOutputTail)
		}
		if strings.Contains(ship.MergeCandidateOutputTail, secret) {
			t.Errorf("the runtime text's credential shipped in the tail: %q", ship.MergeCandidateOutputTail)
		}
	})
}

// mcvOOMGateText is what a memory-bounded gate printed before the kernel's
// OOM killer struck: no failure-signal line, so the shipped evidence is the
// tail alone and only the runtime's attestation can make the pass
// not_executed. The shared golden
// testdata/wire/merge_candidate_oom_killed_report.json carries it followed by
// the runner's gateOOMKilledTrailer.
const mcvOOMGateText = "ok  \tgithub.com/acme/widgets/internal/a\t0.512s\n=== RUN   TestBigAllocation\n"

// mcvBoundedState is the mode=container state of a memory-bounded runner
// (FISHHAWK_GATE_MEMORY=512m): only it retains, inspects and can report
// gateOOMKilled.
func mcvBoundedState(t *testing.T) *gateIsolationState {
	t.Helper()
	return containerStateEnv(t, "img:1", "/nonexistent/daemon.sock", io.Discard, map[string]string{gateMemoryEnvVar: "512m"})
}

// TestClassifyMergeCandidateVerify pins the gateOOMKilled arm (ADR-102 A2,
// #5807) of classifyMergeCandidateVerify: an OOM-attested gate is
// not_executed with the verify_gate_oom_killed token naming the runner's
// FISHHAWK_GATE_MEMORY bound — never failed / verify_failed, which would be
// head-bound and route a D6 fix-up — whatever the outcome string or the
// output. The control row is the same failed outcome and FAIL-bearing output
// on an EXECUTED gate: verify_failed.
func TestClassifyMergeCandidateVerify(t *testing.T) {
	installGateState(t, mcvBoundedState(t))
	const failText = "--- FAIL: TestBig (0.10s)\nFAIL\n"
	for _, tc := range []struct {
		name       string
		outcome    string
		disp       gateDisposition
		out        string
		wantResult string
		wantReason string
	}{
		{"oom_killed_failed", "failed", gateOOMKilled, failText, mergeCandidateNotExecuted, mcReasonGateOOMKilled + ": "},
		{"oom_killed_no_output", "failed", gateOOMKilled, "", mergeCandidateNotExecuted, mcReasonGateOOMKilled + ": "},
		// An executed red with the same text is an ordinary verify_failed:
		// classification reads the disposition, never the output.
		{"executed_control", "failed", gateExecuted, failText, mergeCandidateFailed, "verify_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, reason := classifyMergeCandidateVerify(tc.outcome, tc.disp, tc.out)
			if result != tc.wantResult || !strings.HasPrefix(reason, tc.wantReason) {
				t.Fatalf("result/reason = %q/%q, want %s/%s...", result, reason, tc.wantResult, tc.wantReason)
			}
			if tc.disp == gateOOMKilled && !strings.Contains(reason, "FISHHAWK_GATE_MEMORY=512m") {
				t.Errorf("reason %q does not name the runner's bound FISHHAWK_GATE_MEMORY=512m", reason)
			}
		})
	}
}

// TestMergeCandidateVerify_OOMKilled_ReportGolden is the RUNNER half of the
// #5807 merge-candidate pair: it drives the REAL pass through
// runVerifyCommittedTree and runGateInContainer on a memory-bounded container
// runtime (both runtime seams scripted; the scripted `container inspect`
// decides the attestation) and pins that an OOM-attested exit 1, 75 or 73
// ships not_executed / verify_gate_oom_killed (A2.2: the attestation wins
// over the 75 / 73 exit-code arms), while the same exit 1 with inspect
// `false` is an ordinary failed / verify_failed. The exit-1 arm is asserted
// equal to the shared golden testdata/wire/merge_candidate_oom_killed_report.json,
// whose wire bytes TestShipPullRequest_MergeCandidateLaunchGoldensMatchWire
// (runner/internal/upload) pins and the backend posts through the real
// /pull-request handler.
func TestMergeCandidateVerify_OOMKilled_ReportGolden(t *testing.T) {
	dispatch, tipA, _, _ := mcvRepo(t)
	for _, tc := range []struct {
		name       string
		code       int
		gateOOM    string
		wantResult string
		wantReason string
		golden     string
	}{
		{"exit_1_attested", 1, "true", mergeCandidateNotExecuted, mcReasonGateOOMKilled + ": ", "merge_candidate_oom_killed_report.json"},
		{"exit_75_attested", verifyExitTempFail, "true", mergeCandidateNotExecuted, mcReasonGateOOMKilled + ": ", ""},
		{"exit_73_attested", verifyExitLockRefused, "true", mergeCandidateNotExecuted, mcReasonGateOOMKilled + ": ", ""},
		// The control: the same exit and output, the runtime answering
		// `false` (A2.3), is the tree's own red.
		{"exit_1_not_attested", 1, "", mergeCandidateFailed, "verify_failed", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := mcvBoundedState(t)
			g := scriptOOMGate(t, oomGate{text: mcvOOMGateText, code: tc.code, marker: true, gateOOM: tc.gateOOM})
			code, ship := runMCVWithState(t, mcvCfg(dispatch, mcvVerifyCmd),
				mergeCandidateVerifyRequest{Branch: "a", ExpectedHeadSHA: tipA, Cause: "base_advance"}, st)
			if code != exitOK {
				t.Errorf("exit = %d, want exitOK", code)
			}
			if ship.MergeCandidateResult != tc.wantResult || !strings.HasPrefix(ship.MergeCandidateReason, tc.wantReason) {
				t.Fatalf("result/reason = %q/%q, want %s/%s...", ship.MergeCandidateResult, ship.MergeCandidateReason, tc.wantResult, tc.wantReason)
			}
			if g.counts["oom_inspect"] != 1 {
				t.Errorf("oom_inspect calls = %d, want 1: %q", g.counts["oom_inspect"], g.order)
			}
			if tc.gateOOM == "true" {
				if !strings.Contains(ship.MergeCandidateReason, "FISHHAWK_GATE_MEMORY=512m") {
					t.Errorf("reason %q does not name FISHHAWK_GATE_MEMORY=512m", ship.MergeCandidateReason)
				}
				if !strings.Contains(ship.MergeCandidateOutputTail, "gate container OOM-killed, no verdict") {
					t.Errorf("the shipped tail lacks the runner's OOM trailer: %q", ship.MergeCandidateOutputTail)
				}
			}
			if strings.Contains(ship.MergeCandidateOutputTail, "fishhawk-gate-launched:") {
				t.Errorf("the launch marker leaked into the shipped tail: %q", ship.MergeCandidateOutputTail)
			}
			if tc.golden == "" {
				return
			}
			// The gate container's --name is minted per exec, so the trailer's
			// name is normalized to the golden's fixed one; nothing else is.
			name := gateRunName(g.argv["gate_run"])
			if name == "" || !strings.Contains(ship.MergeCandidateOutputTail, name) {
				t.Fatalf("the trailer does not name the gate container %q: %q", name, ship.MergeCandidateOutputTail)
			}
			tail := strings.ReplaceAll(ship.MergeCandidateOutputTail, name, mcvOOMGoldenGateName)
			want := mcvWireGolden(t, tc.golden)
			str := func(k string) string { v, _ := want[k].(string); return v }
			if str("merge_candidate_result") != ship.MergeCandidateResult ||
				str("merge_candidate_reason") != ship.MergeCandidateReason ||
				str("merge_candidate_output_tail") != tail ||
				str("merge_candidate_failures") != ship.MergeCandidateFailures {
				t.Errorf("shipped fields drifted from %s:\n result=%q reason=%q\n tail=%q\n failures=%q",
					tc.golden, ship.MergeCandidateResult, ship.MergeCandidateReason, tail, ship.MergeCandidateFailures)
			}
			if str("outcome") != upload.OutcomeMergeCandidateVerified {
				t.Errorf("golden outcome = %q, want %s", str("outcome"), upload.OutcomeMergeCandidateVerified)
			}
			for key, shipped := range map[string]bool{
				"head_sha":                        ship.HeadSHA != "",
				"branch":                          ship.Branch != "",
				"merge_candidate_result":          ship.MergeCandidateResult != "",
				"merge_candidate_reason":          ship.MergeCandidateReason != "",
				"merge_candidate_output_tail":     ship.MergeCandidateOutputTail != "",
				"merge_candidate_failures":        ship.MergeCandidateFailures != "",
				"merge_candidate_failure_summary": ship.MergeCandidateFailureSummary != nil,
			} {
				if _, inGolden := want[key]; inGolden != shipped {
					t.Errorf("golden %s has %s = %t, but the runner shipped it = %t", tc.golden, key, inGolden, shipped)
				}
			}
		})
	}
}

// mcvOOMGoldenGateName is the fixed gate-container name the OOM golden's
// trailer carries in place of the per-exec minted one.
const mcvOOMGoldenGateName = "fishhawk-gate-000000000000"

// TestMergeCandidateVerify_StaleGateImageRealScript is the RUNNER end of the
// #5453 cross-boundary chain (scripts -> runner gate -> upload wire ->
// backend handler). It drives the REAL merge-candidate pass on the container
// path with an image named fishhawk-gate:stale-test; the scripted runtime
// answers the gate exec by running the REAL `scripts/test lint` of this
// workspace under exactly the FISHHAWK_GATE_CONTAINER, FISHHAWK_GATE_IMAGE_REF
// and GOTOOLCHAIN values the runner put in the recorded argv, with a fake go
// one minor below go.work's directive and golangci-lint/gofmt ON the pins
// (staleGoFixture), and returns the script's real output after the launch
// marker with its real exit code. The pass must ship not_executed /
// verify_infra_tempfail naming the image, the GO_VERSION pin and the rebuild
// command, and the fake golangci-lint `run` (which exits 1) must never run.
// With check (d) disabled the script reaches that run and exits 1, so the
// pass ships failed / verify_failed; with the runner's FISHHAWK_GATE_IMAGE_REF
// pin removed the tail names only the <unnamed> fallback.
func TestMergeCandidateVerify_StaleGateImageRealScript(t *testing.T) {
	root := requireBashForLintHost(t)
	fx, pins, _, _ := staleGoFixture(t, root)
	dispatch, tipA, _, _ := mcvRepo(t)
	st := containerState(lintHostStaleImage, "/nonexistent/daemon.sock", io.Discard)
	var (
		g       *gateExecScript
		runLogs []string
		passed  [][]string
	)
	g = scriptGateExec(t, func(label string, n int) (string, int, bool) {
		if label != "gate_run" {
			return serviceHappyPath(label, n)
		}
		argv := g.argv[label]
		var extra []string
		for _, k := range []string{"FISHHAWK_GATE_CONTAINER", gateiso.GateImageRefEnvKey, "GOTOOLCHAIN"} {
			if v, ok := lastEnvValue(argv, k); ok {
				extra = append(extra, k+"="+v)
			}
		}
		passed = append(passed, extra)
		res := runRealLintLegEnv(t, root, fx, extra)
		runLogs = append(runLogs, res.runLog)
		out := res.out
		if nonce := launchMarkerNonce(argv); nonce != "" {
			out = gateiso.LaunchMarkerLine(nonce) + "\n" + out
		}
		return out, res.code, false
	})
	code, ship := runMCVWithState(t, mcvCfg(dispatch, mcvVerifyCmd),
		mergeCandidateVerifyRequest{Branch: "a", ExpectedHeadSHA: tipA, Cause: "base_advance"}, st)
	if code != exitOK {
		t.Errorf("exit = %d, want exitOK", code)
	}
	if g.counts["gate_run"] == 0 {
		t.Fatalf("the gate never ran: %q", g.order)
	}
	wantEnv := []string{"FISHHAWK_GATE_CONTAINER=1", gateiso.GateImageRefEnvKey + "=" + lintHostStaleImage, "GOTOOLCHAIN=local"}
	if !reflect.DeepEqual(passed[0], wantEnv) {
		t.Errorf("the runner's gate argv carried %q, want %q", passed[0], wantEnv)
	}
	tail := lintHostHygiene(ship.MergeCandidateOutputTail)
	if ship.MergeCandidateResult != mergeCandidateNotExecuted || ship.MergeCandidateReason != mcReasonTempFail {
		t.Fatalf("result/reason = %q/%q, want %s/%s (a stale gate image is never the change's fault); tail:\n%s",
			ship.MergeCandidateResult, ship.MergeCandidateReason, mergeCandidateNotExecuted, mcReasonTempFail, tail)
	}
	for _, want := range []string{
		"gate_image_stale: the gate image " + lintHostStaleImage,
		"GO_VERSION " + pins.goVersion,
		"docker buildx build --load --build-context frontend=./frontend -t fishhawk-gate:local deploy/gate-image",
	} {
		if !strings.Contains(ship.MergeCandidateOutputTail, want) {
			t.Errorf("shipped tail lacks %q; tail:\n%s", want, tail)
		}
	}
	if strings.Contains(ship.MergeCandidateOutputTail, "fishhawk-gate-launched:") {
		t.Errorf("the launch marker leaked into the shipped tail")
	}
	for i, l := range runLogs {
		if l != "" {
			t.Errorf("gate run %d: the fake golangci-lint run executed behind a stale-image go (run log %q)", i+1, l)
		}
	}
}

// TestMergeCandidateVerify_FanInStaysFullForChildCfg (#5498, test 28): the
// parent's fan-in merge-candidate pass is the single FULL verify. Even with a
// child id and an offered slice-gate config on cfg, the verify seam receives a
// nil (full) scope and a ctx carrying NO slice-gate hook, and the verify child
// sees no package set.
func TestMergeCandidateVerify_FanInStaysFullForChildCfg(t *testing.T) {
	dispatch, tipA, _, _ := mcvRepo(t)
	var (
		calls   int
		hooked  bool
		scopes  [][]string
		origMCV = mergeCandidateVerifyFn
	)
	mergeCandidateVerifyFn = func(ctx context.Context, verifyCmd, repoDir, headSHA string, timeout time.Duration, scopePkgs []string, extra ...string) (agent.Event, string, string, gateDisposition) {
		calls++
		scopes = append(scopes, scopePkgs)
		if sliceGateReachFrom(ctx) != nil {
			hooked = true
		}
		return origMCV(ctx, verifyCmd, repoDir, headSHA, timeout, scopePkgs, extra...)
	}
	t.Cleanup(func() { mergeCandidateVerifyFn = origMCV })

	cfg := mcvCfg(dispatch, `printf 'pkgs=[%s]\n' "${FISHHAWK_VERIFY_PACKAGES-unset}"`)
	cfg.decomposedFromRunID = "parent-run"
	cfg.sliceGate = &upload.SliceGateConfig{FullGatePaths: []string{"Makefile"}, InertPaths: []string{"docs/**"}}
	_, ship := runMCV(t, cfg, mergeCandidateVerifyRequest{Branch: "a", ExpectedHeadSHA: tipA, Cause: "base_advance"})
	if ship.MergeCandidateResult != mergeCandidatePassed {
		t.Fatalf("result = %q (%s)", ship.MergeCandidateResult, ship.MergeCandidateReason)
	}
	if calls != 1 {
		t.Fatalf("verify invocations = %d, want 1", calls)
	}
	if scopes[0] != nil {
		t.Errorf("the fan-in pass ran a SCOPED form %v, want the FULL form (nil scope)", scopes[0])
	}
	if hooked {
		t.Errorf("the fan-in pass ctx carried a slice-gate hook; it must never be narrowed")
	}
	if !strings.Contains(ship.MergeCandidateOutputTail, "pkgs=[unset]") {
		t.Errorf("verify env carried a package set, want the full form: %q", ship.MergeCandidateOutputTail)
	}
}

// --- #5529: a harness's column-0 `FAIL: ` row ---

// mcvHarnessFailOutput is the run c43ba881 shape: a shell harness prints its
// failing case EARLY, then more than a 4 KiB tail of passing rows, then its
// Results line. It carries NO go-test signal, so only the harness arm of
// isMergeCandidateSignalLine can find the failing row.
func mcvHarnessFailOutput() string {
	var b strings.Builder
	b.WriteString(">>> scripts/test-dev\n")
	b.WriteString("FAIL: case alpha should hold\n")
	for i := 0; i < 400; i++ {
		fmt.Fprintf(&b, "PASS: case %03d holds\n", i)
	}
	b.WriteString("\nResults: 400 passed, 1 failed\n")
	return b.String()
}

// TestMergeCandidateVerify_FailuresNameHarnessFailRowUnderLongPassRun is the
// #5529 done-means: the 4 KiB tail holds only passing rows and the Results
// line, and the SINGLE shipped report still names the failing harness row in
// MergeCandidateFailures.
func TestMergeCandidateVerify_FailuresNameHarnessFailRowUnderLongPassRun(t *testing.T) {
	dispatch, tipA, _, _ := mcvRepo(t)
	withMCVVerifyOutput(t, mcvHarnessFailOutput(), "failed")
	_, ship := runMCV(t, mcvCfg(dispatch, mcvVerifyCmd),
		mergeCandidateVerifyRequest{Branch: "a", ExpectedHeadSHA: tipA, Cause: "base_advance"})
	if ship.MergeCandidateResult != mergeCandidateFailed {
		t.Fatalf("result = %q (%s), want failed", ship.MergeCandidateResult, ship.MergeCandidateReason)
	}
	// Precondition: the fixture reproduces the incident — the tail lost the row.
	if strings.Contains(ship.MergeCandidateOutputTail, "FAIL: case alpha") ||
		!strings.HasSuffix(ship.MergeCandidateOutputTail, "Results: 400 passed, 1 failed\n") {
		t.Fatalf("precondition: the 4 KiB tail must exclude the FAIL row and end with the Results line:\n%s", ship.MergeCandidateOutputTail)
	}
	if !strings.Contains(ship.MergeCandidateFailures, "FAIL: case alpha should hold") {
		t.Errorf("MergeCandidateFailures missing the harness row:\n%s", ship.MergeCandidateFailures)
	}
	if n := len(ship.MergeCandidateFailures); n > upload.MaxMergeCandidateFailuresBytes {
		t.Errorf("MergeCandidateFailures = %d bytes, over %d", n, upload.MaxMergeCandidateFailuresBytes)
	}
	if ship.MergeCandidateFailureSummary != nil {
		t.Errorf("summary = %+v, want nil (a harness row names no go-test failure)", ship.MergeCandidateFailureSummary)
	}
}

// TestRunMergeCandidateVerifyStage_LogsFailureSignalLines (#5529): a non-passed
// pass writes the redacted excerpt to the runner log as a
// merge_candidate_verify_failure_signal line BEFORE the report ships, so it
// survives a report that fails to deliver; a passed pass logs none.
func TestRunMergeCandidateVerifyStage_LogsFailureSignalLines(t *testing.T) {
	dispatch, tipA, _, _ := mcvRepo(t)
	req := mergeCandidateVerifyRequest{Branch: "a", ExpectedHeadSHA: tipA, Cause: "base_advance"}
	issued := &upload.IssuedKey{PrivateKey: make([]byte, 64)}
	run := func(t *testing.T, client *crFakeUpload) string {
		t.Helper()
		installGateState(t, nil)
		var log bytes.Buffer
		runMergeCandidateVerifyStage(context.Background(), mcvCfg(dispatch, mcvVerifyCmd), req, client, issued, &log)
		return log.String()
	}

	t.Run("failed pass logs the failing row", func(t *testing.T) {
		withMCVVerifyOutput(t, mcvHarnessFailOutput(), "failed")
		lines := logLines(run(t, &crFakeUpload{}), "merge_candidate_verify_failure_signal")
		if len(lines) != 1 {
			t.Fatalf("merge_candidate_verify_failure_signal lines = %d, want 1", len(lines))
		}
		var rec struct {
			HeadSHA  string `json:"head_sha"`
			Failures string `json:"failures"`
		}
		if err := json.Unmarshal([]byte(lines[0]), &rec); err != nil {
			t.Fatalf("log line is not JSON: %v: %s", err, lines[0])
		}
		if !strings.Contains(rec.Failures, "FAIL: case alpha should hold") || rec.HeadSHA != tipA {
			t.Errorf("log line = %+v, want the FAIL row and head %s", rec, tipA)
		}
	})
	t.Run("failed pass still logs when the report fails to deliver", func(t *testing.T) {
		withMCVVerifyOutput(t, mcvHarnessFailOutput(), "failed")
		log := run(t, &crFakeUpload{err: errors.New("backend unreachable")})
		if len(logLines(log, "merge_candidate_verify_report_failed")) != 1 {
			t.Fatalf("precondition: the report must have failed to deliver:\n%s", log)
		}
		if lines := logLines(log, "merge_candidate_verify_failure_signal"); len(lines) != 1 ||
			!strings.Contains(lines[0], "FAIL: case alpha should hold") {
			t.Errorf("the failing row did not reach the log before the failed report: %v", lines)
		}
	})
	t.Run("passed pass logs none", func(t *testing.T) {
		withMCVVerifyOutput(t, "FAIL: case alpha (an expected-failure fixture row)\nok\n", "passed")
		if lines := logLines(run(t, &crFakeUpload{}), "merge_candidate_verify_failure_signal"); len(lines) != 0 {
			t.Errorf("a passed pass logged a failure-signal line: %v", lines)
		}
	})
}

// --- ADR-150 D3 (#5647): the train candidate pass ---

// mcvTrainCandidateID is the shared golden identity's candidate.
const mcvTrainCandidateID = "cand-5647-a"

// mcvTrainCounters wraps the diff-base ensure seam, counting calls.
type mcvTrainCounters struct{ ensures int }

func withMCVTrainCounters(t *testing.T) *mcvTrainCounters {
	t.Helper()
	c := &mcvTrainCounters{}
	orig := ensureMergeCandidateDiffBase
	ensureMergeCandidateDiffBase = func(ctx context.Context, repoDir, remote, sha, token string) error {
		c.ensures++
		return orig(ctx, repoDir, remote, sha, token)
	}
	t.Cleanup(func() { ensureMergeCandidateDiffBase = orig })
	return c
}

// mcvTrainReq is a fully populated train request for the combined branch,
// whose first parent is tipB.
func mcvTrainReq(tip, diffBase string) mergeCandidateVerifyRequest {
	return mergeCandidateVerifyRequest{Branch: "combined", ExpectedHeadSHA: tip, Cause: mergeCandidateCauseTrainCandidate,
		CandidateID: mcvTrainCandidateID, DiffBaseSHA: diffBase}
}

// mcvDiffBaseCmd prints the base the gate sees and resolves it as a commit, so
// an absent injection (the ambient value dropped) prints origin/main and the
// rev-parse of an empty base fails.
const mcvDiffBaseCmd = `echo "base=${FISHHAWK_DIFF_BASE:-origin/main}"; git rev-parse --verify --quiet "$FISHHAWK_DIFF_BASE^{commit}" >/dev/null`

// TestMergeCandidateVerifyFromPrompt_TrainFullyPopulatedOnly is control 9's
// parse half (approval condition 3): a train pass served without BOTH anchors
// (either absent, or both) is TrainIncomplete; both served is a full request;
// a depth-1 pass carries no train field.
func TestMergeCandidateVerifyFromPrompt_TrainFullyPopulatedOnly(t *testing.T) {
	base := func() *upload.FetchedPrompt {
		return &upload.FetchedPrompt{MergeCandidateVerify: true, MergeCandidateVerifyBranch: "combined",
			MergeCandidateVerifyExpectedHeadSHA: "abc", MergeCandidateVerifyCause: mergeCandidateCauseTrainCandidate,
			MergeCandidateVerifyCandidateID: "cand", MergeCandidateVerifyDiffBaseSHA: "def"}
	}
	if got := mergeCandidateVerifyFromPrompt(base()); got == nil || got.TrainIncomplete ||
		got.CandidateID != "cand" || got.DiffBaseSHA != "def" {
		t.Errorf("full train request = %+v", got)
	}
	for name, mutate := range map[string]func(p *upload.FetchedPrompt){
		"candidate_id absent":  func(p *upload.FetchedPrompt) { p.MergeCandidateVerifyCandidateID = "" },
		"diff_base_sha absent": func(p *upload.FetchedPrompt) { p.MergeCandidateVerifyDiffBaseSHA = "" },
		"both absent": func(p *upload.FetchedPrompt) {
			p.MergeCandidateVerifyCandidateID, p.MergeCandidateVerifyDiffBaseSHA = "", ""
		},
		"anchor under a depth-1 cause alone": func(p *upload.FetchedPrompt) {
			p.MergeCandidateVerifyCause, p.MergeCandidateVerifyDiffBaseSHA = "base_advance", ""
		},
	} {
		p := base()
		mutate(p)
		if got := mergeCandidateVerifyFromPrompt(p); got == nil || !got.TrainIncomplete || !got.isTrain() {
			t.Errorf("%s: got %+v, want a TrainIncomplete train request", name, got)
		}
	}
	depth1 := base()
	depth1.MergeCandidateVerifyCause, depth1.MergeCandidateVerifyCandidateID, depth1.MergeCandidateVerifyDiffBaseSHA = "base_advance", "", ""
	if got := mergeCandidateVerifyFromPrompt(depth1); got == nil || got.isTrain() ||
		*got != (mergeCandidateVerifyRequest{Branch: "combined", ExpectedHeadSHA: "abc", Cause: "base_advance"}) {
		t.Errorf("depth-1 request = %+v, want no train field", got)
	}
}

// TestMergeCandidateVerifyFromPrompt_DecodesTrainGolden is the runner half of
// the prompt crossing: the SAME shared golden the backend's
// TestMergeCandidateTrainPrompt_ServedFieldsMatchWireGolden serves decodes into
// the full anchored request.
func TestMergeCandidateVerifyFromPrompt_DecodesTrainGolden(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "testdata", "wire", "merge_candidate_train_prompt.json"))
	if err != nil {
		t.Fatal(err)
	}
	var got upload.FetchedPrompt
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	want := mergeCandidateVerifyRequest{Branch: "fishhawk/run-mcv", ExpectedHeadSHA: "1111111111111111111111111111111111111111",
		Cause: mergeCandidateCauseTrainCandidate, CandidateID: mcvTrainCandidateID,
		DiffBaseSHA: "3333333333333333333333333333333333333333"}
	if req := mergeCandidateVerifyFromPrompt(&got); req == nil || *req != want {
		t.Errorf("golden request = %+v, want %+v", req, want)
	}
}

// TestMergeCandidateVerify_TrainRequestIncomplete is control 9 (approval
// condition 3): each incomplete shape reports not_executed
// train_request_incomplete with ZERO diff-base ensures and ZERO verify calls.
func TestMergeCandidateVerify_TrainRequestIncomplete(t *testing.T) {
	dispatch, _, tipB, tipCombined := mcvRepo(t)
	for name, req := range map[string]mergeCandidateVerifyRequest{
		"candidate_id absent":  {Branch: "combined", ExpectedHeadSHA: tipCombined, Cause: mergeCandidateCauseTrainCandidate, DiffBaseSHA: tipB, TrainIncomplete: true},
		"diff_base_sha absent": {Branch: "combined", ExpectedHeadSHA: tipCombined, Cause: mergeCandidateCauseTrainCandidate, CandidateID: mcvTrainCandidateID, TrainIncomplete: true},
		"both absent":          {Branch: "combined", ExpectedHeadSHA: tipCombined, Cause: mergeCandidateCauseTrainCandidate, TrainIncomplete: true},
	} {
		t.Run(name, func(t *testing.T) {
			verify := withMCVVerifyCounter(t)
			train := withMCVTrainCounters(t)
			_, ship := runMCV(t, mcvCfg(dispatch, "echo ran"), req)
			if ship.MergeCandidateResult != mergeCandidateNotExecuted || !strings.HasPrefix(ship.MergeCandidateReason, mcReasonTrainRequestIncomplete+":") {
				t.Errorf("result/reason = %q/%q, want not_executed/train_request_incomplete", ship.MergeCandidateResult, ship.MergeCandidateReason)
			}
			if verify.calls != 0 || train.ensures != 0 {
				t.Errorf("verify calls = %d, diff-base ensures = %d; want 0 and 0", verify.calls, train.ensures)
			}
		})
	}
}

// TestMergeCandidateVerify_TrainGateSeesDiffBase runs the REAL committed-tree
// gate with an ambient FISHHAWK_DIFF_BASE=origin/main exported: the gate sees
// exactly the injected diff base (tipB, combined's first parent), and it
// resolves as a commit INSIDE the gate clone. With the injection deleted the
// default-deny gate env drops the ambient value, the gate prints
// base=origin/main and the rev-parse of an empty base fails. The github_actions
// subtest dispatches from a SHALLOW file:// --depth 1 clone, the
// actions/checkout shape (approval condition 5).
func TestMergeCandidateVerify_TrainGateSeesDiffBase(t *testing.T) {
	for _, kind := range []string{"local", "github_actions"} {
		t.Run(kind, func(t *testing.T) {
			dispatch, _, tipB, tipCombined := mcvRepo(t)
			t.Setenv("FISHHAWK_DIFF_BASE", "origin/main")
			if kind == "github_actions" {
				t.Setenv("GITHUB_ACTIONS", "true")
				bare := crGitOut(t, dispatch, "remote", "get-url", "origin")
				shallow := filepath.Join(t.TempDir(), "shallow-dispatch")
				crGit(t, dispatch, "clone", "--depth", "1", "file://"+bare, shallow)
				if got := crGitOut(t, shallow, "rev-parse", "--is-shallow-repository"); got != "true" {
					t.Fatalf("dispatch clone is-shallow = %q, want true (git ignores --depth for a plain path)", got)
				}
				dispatch = shallow
			}
			_, ship := runMCV(t, mcvCfg(dispatch, mcvDiffBaseCmd), mcvTrainReq(tipCombined, tipB))
			if ship.MergeCandidateResult != mergeCandidatePassed {
				t.Fatalf("result = %q (%s), want passed; tail:\n%s", ship.MergeCandidateResult, ship.MergeCandidateReason, ship.MergeCandidateOutputTail)
			}
			if !strings.Contains(ship.MergeCandidateOutputTail, "base="+tipB) {
				t.Errorf("gate tail = %q, want the line base=%s", ship.MergeCandidateOutputTail, tipB)
			}
		})
	}
}

// TestMergeCandidateVerify_DepthOneGateEnvUnchanged: a depth-1 pass with the
// same ambient export sees NO FISHHAWK_DIFF_BASE, and ships no anchors.
func TestMergeCandidateVerify_DepthOneGateEnvUnchanged(t *testing.T) {
	dispatch, tipA, _, _ := mcvRepo(t)
	t.Setenv("FISHHAWK_DIFF_BASE", "origin/main")
	_, ship := runMCV(t, mcvCfg(dispatch, `echo "base=${FISHHAWK_DIFF_BASE-unset}"`),
		mergeCandidateVerifyRequest{Branch: "a", ExpectedHeadSHA: tipA, Cause: "base_advance"})
	if ship.MergeCandidateResult != mergeCandidatePassed || !strings.Contains(ship.MergeCandidateOutputTail, "base=unset") {
		t.Errorf("result = %q, tail = %q; want passed with base=unset", ship.MergeCandidateResult, ship.MergeCandidateOutputTail)
	}
	if ship.MergeCandidateCandidateID != "" || ship.MergeCandidateDiffBaseSHA != "" {
		t.Errorf("depth-1 report anchors = %q/%q, want none", ship.MergeCandidateCandidateID, ship.MergeCandidateDiffBaseSHA)
	}
}

// TestMergeCandidateVerify_TrainDiffBaseUnavailable is control 7: a diff base
// present nowhere reports not_executed diff_base_fetch_failed with ZERO verify
// calls. With the error return deleted the ancestry check still blocks the
// gate, so the RED lands on the REASON (diff_base_not_ancestor).
func TestMergeCandidateVerify_TrainDiffBaseUnavailable(t *testing.T) {
	dispatch, _, _, tipCombined := mcvRepo(t)
	verify := withMCVVerifyCounter(t)
	const absent = "0123456789abcdef0123456789abcdef01234567"
	_, ship := runMCV(t, mcvCfg(dispatch, "echo ran"), mcvTrainReq(tipCombined, absent))
	if ship.MergeCandidateResult != mergeCandidateNotExecuted || !strings.HasPrefix(ship.MergeCandidateReason, mcReasonDiffBaseFetchFailed+":") {
		t.Errorf("result/reason = %q/%q, want not_executed/diff_base_fetch_failed", ship.MergeCandidateResult, ship.MergeCandidateReason)
	}
	if verify.calls != 0 {
		t.Errorf("verify calls = %d, want 0", verify.calls)
	}
}

// TestMergeCandidateVerify_TrainDiffBaseNotAncestor is control 8: a diff base
// present but not an ancestor of the tip, the tip itself, or an ancestry
// probe error reports not_executed diff_base_not_ancestor with ZERO verify
// calls.
func TestMergeCandidateVerify_TrainDiffBaseNotAncestor(t *testing.T) {
	dispatch, _, _, tipCombined := mcvRepo(t)
	tree := crGitOut(t, dispatch, "rev-parse", "main^{tree}")
	orphan := crGitOut(t, dispatch, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit-tree", tree, "-m", "orphan")
	cases := map[string]struct {
		base     string
		probeErr bool
	}{
		"present but not an ancestor": {orphan, false},
		"the tip itself":              {tipCombined, false},
		"ancestry probe error":        {orphan, true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if tc.probeErr {
				orig := mergeCandidateIsAncestor
				mergeCandidateIsAncestor = func(context.Context, string, string, string) (bool, error) {
					return true, errors.New("probe exploded")
				}
				t.Cleanup(func() { mergeCandidateIsAncestor = orig })
			}
			verify := withMCVVerifyCounter(t)
			_, ship := runMCV(t, mcvCfg(dispatch, "echo ran"), mcvTrainReq(tipCombined, tc.base))
			if ship.MergeCandidateResult != mergeCandidateNotExecuted || !strings.HasPrefix(ship.MergeCandidateReason, mcReasonDiffBaseNotAncestor+":") {
				t.Errorf("result/reason = %q/%q, want not_executed/diff_base_not_ancestor", ship.MergeCandidateResult, ship.MergeCandidateReason)
			}
			if verify.calls != 0 {
				t.Errorf("verify calls = %d, want 0", verify.calls)
			}
		})
	}
}

// TestMergeCandidateVerify_TrainReportCarriesBothAnchors is control 10: every
// report of a train pass (passed through the real gate, failed through the
// seam, not_executed head_moved) ships both anchors.
func TestMergeCandidateVerify_TrainReportCarriesBothAnchors(t *testing.T) {
	dispatch, tipA, tipB, tipCombined := mcvRepo(t)
	cases := map[string]struct {
		req        mergeCandidateVerifyRequest
		seamFailed bool
		want       string
	}{
		"passed":                  {mcvTrainReq(tipCombined, tipB), false, mergeCandidatePassed},
		"failed":                  {mcvTrainReq(tipCombined, tipB), true, mergeCandidateFailed},
		"not_executed head_moved": {mcvTrainReq(tipA, tipB), false, mergeCandidateNotExecuted},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if tc.seamFailed {
				withMCVVerifyOutput(t, "--- FAIL: TestX\nFAIL\n", "failed")
			}
			_, ship := runMCV(t, mcvCfg(dispatch, "echo ok"), tc.req)
			if ship.MergeCandidateResult != tc.want {
				t.Fatalf("result = %q (%s), want %q", ship.MergeCandidateResult, ship.MergeCandidateReason, tc.want)
			}
			if ship.MergeCandidateCandidateID != mcvTrainCandidateID || ship.MergeCandidateDiffBaseSHA != tipB {
				t.Errorf("report anchors = %q/%q, want %q/%q", ship.MergeCandidateCandidateID, ship.MergeCandidateDiffBaseSHA, mcvTrainCandidateID, tipB)
			}
		})
	}
}

// --- #5825: the nonce-bound patch-coverage attest ---

// mcvForeignNonce is a well-formed 32-hex nonce the pass never injects.
const mcvForeignNonce = "fedcba9876543210fedcba9876543210"

// mcvNonceShape is the newVerifyAbsorbNonce shape: 128 bits as lowercase hex.
var mcvNonceShape = regexp.MustCompile(`^[0-9a-f]{32}$`)

// mcvEnvValues returns every value env carries for key, in order.
func mcvEnvValues(env []string, key string) []string {
	var vs []string
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, key+"="); ok {
			vs = append(vs, v)
		}
	}
	return vs
}

// mcvNonceRecorder records every verify call's extra env.
type mcvNonceRecorder struct{ extras [][]string }

// withMCVNonceVerify stubs the verify seam with an EXECUTED gate returning
// outcome and out, where every @NONCE@ is replaced by the patch-coverage nonce
// the pass injected into THAT call ("" when it injected none). It records each
// call's extra env.
func withMCVNonceVerify(t *testing.T, out, outcome string) *mcvNonceRecorder {
	t.Helper()
	r := &mcvNonceRecorder{}
	orig := mergeCandidateVerifyFn
	mergeCandidateVerifyFn = func(_ context.Context, _, _, _ string, _ time.Duration, _ []string, extra ...string) (agent.Event, string, string, gateDisposition) {
		r.extras = append(r.extras, append([]string(nil), extra...))
		nonce := strings.Join(mcvEnvValues(extra, verifyAbsorbNonceEnvVar), ",")
		return agent.Event{}, strings.ReplaceAll(out, "@NONCE@", nonce), outcome, gateExecuted
	}
	t.Cleanup(func() { mergeCandidateVerifyFn = orig })
	return r
}

// runMCVLog is runMCV that also returns the runner log.
func runMCVLog(t *testing.T, cfg config, req mergeCandidateVerifyRequest) (upload.ShipPullRequestArgs, string) {
	t.Helper()
	installGateState(t, nil)
	client := &crFakeUpload{}
	var log strings.Builder
	if code := runMergeCandidateVerifyStage(context.Background(), cfg, req, client,
		&upload.IssuedKey{PrivateKey: make([]byte, 64)}, &log); code != exitOK {
		t.Fatalf("exit = %d, want exitOK:\n%s", code, log.String())
	}
	if len(client.ships) != 1 {
		t.Fatalf("ShipPullRequest calls = %d, want exactly 1", len(client.ships))
	}
	return client.ships[0], log.String()
}

// TestMergeCandidateVerifyFromPrompt_ReportPatchCoverage: the request carries
// the backend's supports_patch_coverage_outcome, and only that.
func TestMergeCandidateVerifyFromPrompt_ReportPatchCoverage(t *testing.T) {
	for _, supports := range []bool{false, true} {
		got := mergeCandidateVerifyFromPrompt(&upload.FetchedPrompt{MergeCandidateVerify: true,
			MergeCandidateVerifyBranch: "b", MergeCandidateVerifyExpectedHeadSHA: "abc", MergeCandidateVerifyCause: "fan_in",
			SupportsPatchCoverageOutcome: supports})
		want := mergeCandidateVerifyRequest{Branch: "b", ExpectedHeadSHA: "abc", Cause: "fan_in", ReportPatchCoverage: supports}
		if got == nil || *got != want {
			t.Errorf("supports=%t: request = %+v, want %+v", supports, got, want)
		}
	}
}

// TestMergeCandidateVerify_PatchCovNonceInjected is control (l): every
// executed pass, depth-1 and train, hands the gate exactly ONE fresh 32-hex
// FISHHAWK_VERIFY_ABSORB_NONCE, and a train pass keeps its FISHHAWK_DIFF_BASE.
// Two passes never share a nonce.
func TestMergeCandidateVerify_PatchCovNonceInjected(t *testing.T) {
	dispatch, tipA, tipB, tipCombined := mcvRepo(t)
	rec := withMCVNonceVerify(t, "ok\n", "passed")
	reqs := map[string]mergeCandidateVerifyRequest{
		"depth-1 first":  {Branch: "a", ExpectedHeadSHA: tipA, Cause: "base_advance"},
		"depth-1 second": {Branch: "a", ExpectedHeadSHA: tipA, Cause: "base_advance"},
		"train":          mcvTrainReq(tipCombined, tipB),
	}
	seen := map[string]string{}
	for _, name := range []string{"depth-1 first", "depth-1 second", "train"} {
		rec.extras = nil
		_, ship := runMCV(t, mcvCfg(dispatch, "echo ok"), reqs[name])
		if ship.MergeCandidateResult != mergeCandidatePassed || len(rec.extras) != 1 {
			t.Fatalf("%s: result = %q (%s), verify calls = %d; want passed and 1", name, ship.MergeCandidateResult, ship.MergeCandidateReason, len(rec.extras))
		}
		nonces := mcvEnvValues(rec.extras[0], verifyAbsorbNonceEnvVar)
		if len(nonces) != 1 || !mcvNonceShape.MatchString(nonces[0]) {
			t.Fatalf("%s: gate extra env %q, want exactly one 32-hex %s entry", name, rec.extras[0], verifyAbsorbNonceEnvVar)
		}
		if prev, dup := seen[nonces[0]]; dup {
			t.Errorf("%s reused the nonce of %s: %s", name, prev, nonces[0])
		}
		seen[nonces[0]] = name
		bases := mcvEnvValues(rec.extras[0], mergeCandidateDiffBaseEnv)
		if name == "train" && (len(bases) != 1 || bases[0] != tipB) {
			t.Errorf("train gate %s = %q, want exactly [%s]", mergeCandidateDiffBaseEnv, bases, tipB)
		}
		if name != "train" && len(bases) != 0 {
			t.Errorf("%s gate carried %s = %q, want none", name, mergeCandidateDiffBaseEnv, bases)
		}
	}
}

// TestMergeCandidateVerify_PatchCovShipsAttest: with the capability, an
// executed pass ships the outcome its OWN nonce attests, and every
// unattested shape ships skipped; the recorded outcome and reason are on the
// merge_candidate_verify_reported log line.
func TestMergeCandidateVerify_PatchCovShipsAttest(t *testing.T) {
	dispatch, tipA, tipB, tipCombined := mcvRepo(t)
	const line = verifyPatchCovAttestPrefix + " @NONCE@ "
	cases := []struct {
		name, out, outcome string
		train              bool
		wantResult         string
		wantOutcome        string
		wantReason         string
	}{
		{"passed attest", "ok\n" + line + "outcome=passed reason=gate_passed\n", "passed", false, mergeCandidatePassed, "passed", "gate_passed"},
		{"train passed attest", line + "outcome=passed reason=gate_passed\n", "passed", true, mergeCandidatePassed, "passed", "gate_passed"},
		{"failed attest on a red pass", "--- FAIL: TestX\nFAIL\n" + line + "outcome=failed reason=gate_failed\n", "failed", false, mergeCandidateFailed, "failed", "gate_failed"},
		{"tests_failed attest on a red pass", "--- FAIL: TestX\nFAIL\n" + line + "outcome=skipped reason=tests_failed\n", "failed", false, mergeCandidateFailed, "skipped", "tests_failed"},
		{"not_applicable attest", line + "outcome=not_applicable reason=no_changed_go_packages\n", "passed", false, mergeCandidatePassed, "not_applicable", "no_changed_go_packages"},
		{"foreign nonce", verifyPatchCovAttestPrefix + " " + mcvForeignNonce + " outcome=passed reason=gate_passed\n", "passed", false, mergeCandidatePassed, "skipped", patchCovReasonAttestUnparsable},
		{"no attest line", "ok\n", "passed", false, mergeCandidatePassed, "skipped", patchCovReasonAttestUnparsable},
		{"duplicate right-nonce lines", line + "outcome=passed reason=gate_passed\n" + line + "outcome=failed reason=gate_failed\n", "passed", false, mergeCandidatePassed, "skipped", patchCovReasonAttestUnparsable},
		{"malformed attest", line + "outcome=great reason=gate_passed\n", "passed", false, mergeCandidatePassed, "skipped", patchCovReasonAttestUnparsable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withMCVNonceVerify(t, tc.out, tc.outcome)
			req := mergeCandidateVerifyRequest{Branch: "a", ExpectedHeadSHA: tipA, Cause: "base_advance"}
			if tc.train {
				req = mcvTrainReq(tipCombined, tipB)
			}
			req.ReportPatchCoverage = true
			ship, log := runMCVLog(t, mcvCfg(dispatch, "echo ok"), req)
			if ship.MergeCandidateResult != tc.wantResult {
				t.Fatalf("result = %q (%s), want %q", ship.MergeCandidateResult, ship.MergeCandidateReason, tc.wantResult)
			}
			if ship.PatchCoverageOutcome != tc.wantOutcome {
				t.Errorf("shipped patch_coverage_outcome = %q, want %q", ship.PatchCoverageOutcome, tc.wantOutcome)
			}
			lines := logLines(log, "merge_candidate_verify_reported")
			want := fmt.Sprintf(`"patch_coverage_outcome":%q,"patch_coverage_reason":%q`, tc.wantOutcome, tc.wantReason)
			if len(lines) != 1 || !strings.Contains(lines[0], want) {
				t.Errorf("merge_candidate_verify_reported = %q, want one line carrying %s", lines, want)
			}
		})
	}
}

// TestMergeCandidateVerify_PatchCovNotExecutedShipsNothing: a not_executed
// result carries NO patch_coverage_outcome even with the capability. The
// gate-skipped arm runs verify and its output carries a VALID right-nonce
// passed attest, so only the executed-only guard in mergeCandidateVerify keeps
// it off the report; the head-moved arm never runs verify, so only the
// stage's empty-outcome guard keeps a zero-value skipped off it.
func TestMergeCandidateVerify_PatchCovNotExecutedShipsNothing(t *testing.T) {
	dispatch, tipA, tipB, _ := mcvRepo(t)
	attest := verifyPatchCovAttestPrefix + " @NONCE@ outcome=passed reason=gate_passed\n"
	cases := map[string]struct {
		req        mergeCandidateVerifyRequest
		wantReason string
	}{
		"gate skipped": {mergeCandidateVerifyRequest{Branch: "a", ExpectedHeadSHA: tipA, Cause: "base_advance"}, mcReasonGateSkipped},
		"head moved":   {mergeCandidateVerifyRequest{Branch: "a", ExpectedHeadSHA: tipB, Cause: "base_advance"}, mcReasonHeadMoved},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			rec := withMCVNonceVerify(t, attest, "skipped")
			tc.req.ReportPatchCoverage = true
			ship, log := runMCVLog(t, mcvCfg(dispatch, "echo ok"), tc.req)
			if ship.MergeCandidateResult != mergeCandidateNotExecuted || !strings.HasPrefix(ship.MergeCandidateReason, tc.wantReason) {
				t.Fatalf("result/reason = %q/%q, want not_executed/%s", ship.MergeCandidateResult, ship.MergeCandidateReason, tc.wantReason)
			}
			if name == "gate skipped" && len(rec.extras) != 1 {
				t.Fatalf("verify calls = %d, want 1 (the arm must reach the gate)", len(rec.extras))
			}
			if ship.PatchCoverageOutcome != "" {
				t.Errorf("not_executed report shipped patch_coverage_outcome = %q, want none", ship.PatchCoverageOutcome)
			}
			if lines := logLines(log, "merge_candidate_verify_reported"); len(lines) != 1 || strings.Contains(lines[0], "patch_coverage") {
				t.Errorf("merge_candidate_verify_reported = %q, want one line with no patch_coverage field", lines)
			}
		})
	}
}

// TestMergeCandidateVerify_PatchCovWithoutCapabilityShipsNothing is control
// (m): with a valid right-nonce passed attest but no
// supports_patch_coverage_outcome, the report carries no key, so an older
// backend's DisallowUnknownFields decode never sees it.
func TestMergeCandidateVerify_PatchCovWithoutCapabilityShipsNothing(t *testing.T) {
	dispatch, tipA, _, _ := mcvRepo(t)
	withMCVNonceVerify(t, verifyPatchCovAttestPrefix+" @NONCE@ outcome=passed reason=gate_passed\n", "passed")
	ship, _ := runMCVLog(t, mcvCfg(dispatch, "echo ok"),
		mergeCandidateVerifyRequest{Branch: "a", ExpectedHeadSHA: tipA, Cause: "base_advance"})
	if ship.MergeCandidateResult != mergeCandidatePassed {
		t.Fatalf("result = %q (%s), want passed", ship.MergeCandidateResult, ship.MergeCandidateReason)
	}
	if ship.PatchCoverageOutcome != "" {
		t.Errorf("patch_coverage_outcome = %q without the capability, want none", ship.PatchCoverageOutcome)
	}
}

// TestRun_MergeCandidateVerifyShipsPatchCoverage drives the real run() and the
// REAL committed-tree gate with a served supports_patch_coverage_outcome: the
// verify command prints the attest with the nonce it SAW, so the report ships
// passed only when the pass injected the nonce into the gate env. An ambient
// FISHHAWK_VERIFY_ABSORB_NONCE is exported and must never reach the gate (it
// would print a foreign nonce and ship skipped). Without the capability the
// same pass ships no key.
func TestRun_MergeCandidateVerifyShipsPatchCoverage(t *testing.T) {
	for _, supports := range []bool{true, false} {
		t.Run(fmt.Sprintf("supports=%t", supports), func(t *testing.T) {
			dispatch, tipA, _, _ := mcvRepo(t)
			implementEnv(t, "acme/widgets", "main")
			installGateState(t, nil)
			t.Setenv(verifyAbsorbNonceEnvVar, mcvForeignNonce)
			withFakeInvoker(t, &fakeInvoker{
				canned:   agent.Result{OK: true},
				onInvoke: func(int, agent.Invocation) { t.Error("the agent was invoked on a verify-only pass") },
			})
			fu := newFakeUploader(t)
			fu.promptResp = &upload.FetchedPrompt{
				StageID: "stage-mcv", StageType: "implement", Prompt: "implement", PromptHash: "h",
				VerifyCommand:                       `echo "` + verifyPatchCovAttestPrefix + ` ${` + verifyAbsorbNonceEnvVar + `-} outcome=passed reason=gate_passed" >&2`,
				VerifyTimeoutSeconds:                60,
				MergeCandidateVerify:                true,
				MergeCandidateVerifyBranch:          "a",
				MergeCandidateVerifyExpectedHeadSHA: tipA,
				MergeCandidateVerifyCause:           "base_advance",
				SupportsPatchCoverageOutcome:        supports,
			}
			withFakeUploader(t, fu)
			var stderr strings.Builder
			if got := run([]string{
				"--run-id", "11111111-2222-3333-4444-555555555555",
				"--backend-url", "https://api.fishhawk.test",
				"--workflow", "feature_change", "--stage", "implement",
				"--stage-id", "stage-mcv",
				"--working-dir", dispatch,
				"--fetch-prompt", "--upload-trace",
			}, &stderr); got != exitOK {
				t.Fatalf("run = %d, want exitOK:\n%s", got, stderr.String())
			}
			if len(fu.gotPRCalls) != 1 {
				t.Fatalf("ShipPullRequest calls = %d, want 1:\n%s", len(fu.gotPRCalls), stderr.String())
			}
			ship := fu.gotPRCalls[0]
			if ship.MergeCandidateResult != mergeCandidatePassed {
				t.Fatalf("result = %q (%s), want passed; tail:\n%s", ship.MergeCandidateResult, ship.MergeCandidateReason, ship.MergeCandidateOutputTail)
			}
			if strings.Contains(ship.MergeCandidateOutputTail, mcvForeignNonce) {
				t.Errorf("the ambient nonce reached the gate: %q", ship.MergeCandidateOutputTail)
			}
			want := ""
			if supports {
				want = patchCoverageOutcomePassed
			}
			if ship.PatchCoverageOutcome != want {
				t.Errorf("patch_coverage_outcome = %q, want %q; tail:\n%s", ship.PatchCoverageOutcome, want, ship.MergeCandidateOutputTail)
			}
		})
	}
}

func TestMergeCandidateEvidence_PathBudget(t *testing.T) {
	const path = "/var/tmp/fishhawk-verify-output-500/verify-v1-0123456789abcdef0123456789abcdef.log"
	ev := mergeCandidateEvidence(strings.Repeat("FAIL\n", 3000), mergeCandidateFailed)
	got := ev.failures(path)
	if !strings.HasPrefix(got, path+"\nFAIL\n") || len(got) > 8192 || !strings.Contains(got, "over the 8109-byte budget") {
		t.Fatalf("path line or charged excerpt budget changed (update runner README and docs/api/v0.md, v0.openapi.yaml): %d bytes; tail %.120q", len(got), got[max(0, len(got)-120):])
	}
}
