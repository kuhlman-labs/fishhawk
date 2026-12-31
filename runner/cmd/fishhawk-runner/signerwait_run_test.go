package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/kuhlman-labs/fishhawk/runner/internal/agent"
	"github.com/kuhlman-labs/fishhawk/runner/internal/gitops"
	"github.com/kuhlman-labs/fishhawk/runner/internal/upload"
)

type signerRun struct {
	repo, bare, dir string
	fu              *fakeUploader
	agent           *fakeInvoker
	mc              *manualClock
	args            []string
	log             strings.Builder
	probes, reads   int
	onSleep         func(time.Duration)
	onProbe         func(int) signerResult
}

func newSignerRun(t *testing.T) *signerRun {
	t.Helper()
	r := &signerRun{fu: newFakeUploader(t), mc: newManualClock()}
	r.repo, r.bare, _ = verifiedTreeRepo(t)
	r.dir = installTestSigner(t, r.repo, `
echo call >> "$dir/calls"
if test -n "${UNLISTED_SIGNER_TEST-}${GH_TOKEN-}"; then echo leaked >> "$dir/leaks"; fi
if test ! -e "$dir/unlocked"; then
  echo private-signer-diagnostic >&2
  exit 1
fi
exec ssh-keygen "$@"`)
	signerScript(t, r.repo+"/.git/hooks/pre-commit", fmt.Sprintf("echo hook >> '%s/hooks'\ntest ! -e '%s/reject'", r.dir, r.dir))
	r.agent = &fakeInvoker{canned: agent.Result{OK: true, Events: []agent.Event{{Kind: "invocation_start"}}},
		onInvoke: func(_ int, inv agent.Invocation) { mustWrite(t, inv.WorkingDir+"/a.txt", "agent change\n") }}
	withFakeInvoker(t, r.agent)
	implementEnv(t, "test-owner/test-repo", "main")
	r.fu.promptResp = &upload.FetchedPrompt{StageID: verifyFixStageID, StageType: "implement", Prompt: "implement", PromptHash: "h",
		VerifyCommand: fmt.Sprintf("git rev-parse 'HEAD^{tree}' >> '%s/gates'", r.dir),
		ScopeFiles:    []upload.ScopeFile{{Path: "a.txt", Operation: "modify"}}, SupportsPushResume: true}
	r.fu.credentialNow = r.mc.now
	r.fu.mcpTokenTTL = time.Hour
	r.fu.runState = func(_ context.Context, id string) (string, error) {
		if id != verifyFixRunID {
			t.Fatalf("state read for %s", id)
		}
		r.reads++
		return "running", nil
	}
	withFakeUploader(t, r.fu)
	withFakePROpenerOnly(t)
	r.args = verifyFixRunArgs(r.repo, r.dir+"/trace.jsonl.gz")
	withPRDescriptionPath(t, verifyFixRunID, verifyFixStageID)
	orig := newSignerWait
	newSignerWait = func(tee *progressTee, client uploadClient) *signerWait {
		s := orig(tee, client)
		tee.now = r.mc.now
		if tee.tokens != nil {
			tee.tokens.now = r.mc.now
		}
		s.sleep = func(ctx context.Context, d time.Duration) bool {
			r.mc.advance(d)
			elapsed := r.mc.now().Sub(s.start)
			if elapsed > 2*time.Hour {
				t.Fatal("signer wait overran cutoff")
			}
			if r.onSleep != nil {
				r.onSleep(elapsed)
			}
			return ctx.Err() == nil
		}
		s.probe = func(ctx context.Context, cfg config, budget time.Duration) signerResult {
			r.probes++
			if r.onProbe != nil {
				return r.onProbe(r.probes)
			}
			return probeSigner(ctx, cfg, budget)
		}
		return s
	}
	t.Cleanup(func() { newSignerWait = orig })
	return r
}

func (r *signerRun) run(t *testing.T, want int) {
	t.Helper()
	if got := run(r.args, &r.log); got != want {
		t.Fatalf("exit %d want %d\n%s", got, want, r.log.String())
	}
}

// A long verify followed by a failed gate-end report leaves a stale acknowledgement.
func (r *signerRun) expireProgress() {
	verifying := false
	r.fu.progressHook = func(a upload.ReportStageProgressArgs) {
		if verifying && !a.GateVerifying {
			r.mc.advance(41 * time.Minute)
			r.fu.progressErr = fmt.Errorf("offline")
		}
		verifying = a.GateVerifying
	}
}

func (r *signerRun) count(t *testing.T, file string) int {
	t.Helper()
	b, err := os.ReadFile(r.dir + "/" + file)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return bytes.Count(b, []byte("\n"))
}

func (r *signerRun) unpublished(t *testing.T, hooks int) {
	t.Helper()
	if r.count(t, "hooks") != hooks {
		t.Fatalf("real commits attempted %d want %d", r.count(t, "hooks"), hooks)
	}
	if got := tgit(t, r.bare, "for-each-ref", "--format=%(refname)"); got != "refs/heads/main" {
		t.Fatalf("origin changed: %s", got)
	}
	if got := tgit(t, r.repo, "for-each-ref", "--format=%(refname)", "refs/heads"); got != "refs/heads/main" && hooks == 0 {
		t.Fatalf("local branch created: %s", got)
	}
	tgit(t, r.repo, "rev-parse", "--verify", checkpointVerifyRef(verifyFixRunID, verifyFixStageID))
	for _, a := range r.fu.gotPRCalls {
		if a.Outcome != "failed" || a.ResumeKind != "" || a.HeadSHA != "" {
			t.Fatalf("published success or checkpoint: %s %s %s", a.Outcome, a.ResumeKind, a.HeadSHA)
		}
	}
}

func TestRun_SignerRecovery(t *testing.T) {
	r := newSignerRun(t)
	// The host signing choice lives in the fixture global config. Accidentally
	// applying the gate's /dev/null config pins here would disable it.
	t.Setenv("GIT_CONFIG_GLOBAL", r.dir+"/global")
	tgit(t, r.repo, "config", "--global", "maintenance.auto", "false")
	tgit(t, r.repo, "config", "--global", "commit.gpgsign", "true")
	tgit(t, r.repo, "config", "--unset", "commit.gpgsign")
	// A signer named by the repository is reported once, by setting only.
	tgit(t, r.repo, "config", "gpg.ssh.program", r.dir+"/planted-program")
	t.Setenv("UNLISTED_SIGNER_TEST", "canary")
	t.Setenv("GH_TOKEN", "synthetic")
	t.Setenv("GOBIN", r.dir)
	t.Setenv("CC", "fixture-cc")
	t.Setenv("CXX", "fixture-cxx")
	t.Setenv("CGO_CFLAGS", "-DFIXTURE")
	t.Setenv("GOFLAGS", "-trimpath")
	t.Setenv("GOPROXY", "https://fixture:secret@proxy.invalid/modules,direct")
	signerScript(t, r.dir+"/tool", `printf '%s|%s|%s|%s|%s\n' "$CC" "$CXX" "$CGO_CFLAGS" "$GOFLAGS" "$GOPROXY"`)
	signerScript(t, r.repo+"/.git/hooks/pre-commit", fmt.Sprintf(`
dir=%q
echo hook >> "$dir/hooks"
if test -n "${UNLISTED_SIGNER_TEST-}${GH_TOKEN-}" || git config --get-regexp '^http.*extraheader$' >/dev/null; then
 echo leaked >> "$dir/leaks"
fi
"$GOBIN/tool" >> "$dir/tools"`, r.dir))
	installGitRecorder(t, r.dir, `
case " $* " in
 *" config --type=bool "*|*" commit-tree -S "*|*" mktree "*|*" status --porcelain "*)
  if test -n "${CC-}${CXX-}${CGO_CFLAGS-}${GOBIN-}${GOFLAGS-}${GOPROXY-}"; then echo tools >> "$dir/leaks"; fi
  echo "$*" >> "$dir/commands" ;;
 *" commit --signoff "*|*" commit --no-verify "*|*" reset --soft "*|*" checkout -"*|*" push "*)
  echo "$*" >> "$dir/commands" ;;
esac`)
	r.onSleep = func(d time.Duration) {
		if d >= 2*time.Minute {
			mustWrite(t, r.dir+"/unlocked", "")
		}
	}
	var mintedWhileLocked bool
	r.fu.instTokenHook = func() {
		if r.probes > 0 && r.count(t, "calls") < 4 {
			mintedWhileLocked = true
		}
	}
	r.run(t, exitOK)
	if n := r.count(t, "hooks"); n != 1 {
		t.Fatalf("pre-commit calls = %d, want 1", n)
	}
	const ignored = "Repository setting gpg.ssh.program ignored. Name the signing program in your global Git config."
	if log := r.log.String(); strings.Count(log, ignored) != 1 || strings.Contains(log, "planted-program") {
		t.Fatalf("ignored signer setting not reported once by name: %s", log)
	}
	remote := tgit(t, r.bare, "rev-list", "--all", "^main")
	if len(strings.Fields(remote)) != 1 || tgit(t, r.bare, "rev-parse", remote+"^{tree}") != strings.TrimSpace(signerFile(t, r.dir+"/gates")) ||
		!strings.Contains(tgit(t, r.bare, "log", "-1", "--format=%B", remote), "Signed-off-by: "+gitops.DefaultAuthorName) {
		t.Fatal("remote is not the single signed-off verified change")
	}
	allowed := r.dir + "/allowed"
	mustWrite(t, allowed, gitops.DefaultAuthorEmail+" "+signerFile(t, r.dir+"/key.pub"))
	if !strings.Contains(tgit(t, r.bare, "cat-file", "commit", remote), "gpgsig -----BEGIN SSH SIGNATURE-----") {
		t.Fatal("published commit missing SSH signature")
	}
	tgit(t, r.bare, "-c", "gpg.ssh.program=ssh-keygen", "-c", "gpg.ssh.allowedSignersFile="+allowed, "verify-commit", remote)
	if r.count(t, "leaks") != 0 {
		t.Fatal("signer or hook saw a secret, or other Git children received hook tools")
	}
	if got := signerFile(t, r.dir+"/tools"); got != "fixture-cc|fixture-cxx|-DFIXTURE|-trimpath|https://proxy.invalid/modules,direct\n" {
		t.Fatalf("hook tool output = %q", got)
	}
	commands := signerFile(t, r.dir+"/commands")
	for _, op := range []string{"config --type=bool", "commit-tree -S", "mktree", "status --porcelain", "commit --signoff", "commit --no-verify", "reset --soft", "checkout -", "push "} {
		assertRecordedGitPolicy(t, commands, op, op == "commit --signoff" || op == "push ", op == "commit --signoff" || op == "config --type=bool" || op == "commit-tree -S")
	}
	if mintedWhileLocked || r.agent.callIdx != 1 || r.count(t, "gates") != 1 || r.count(t, "hooks") != 1 || r.count(t, "calls") != 5 || len(r.fu.gotPRCalls) != 1 || r.fu.gotPRArgs.Outcome != "" {
		t.Fatalf("minted locked %v, agents %d gates %d hooks %d signatures %d reports %d\n%s", mintedWhileLocked, r.agent.callIdx, r.count(t, "gates"), r.count(t, "hooks"), r.count(t, "calls"), len(r.fu.gotPRCalls), r.log.String())
	}
	var warned, waiting, cleared bool
	for _, a := range r.fu.progressArgs() {
		if a.GateVerifying && a.LastEvent == signerWarning {
			warned = true
		}
		if warned && a.LastEvent == signerWaiting {
			waiting = true
		}
		if waiting && strings.Contains(a.LastEvent, "Signer ready") {
			cleared = true
		}
	}
	if !cleared || strings.Contains(r.log.String(), "private-signer-diagnostic") {
		t.Fatalf("missing progress or leaked diagnostics:\n%s", r.log.String())
	}
}

func TestRun_SignerFastPaths(t *testing.T) {
	for _, tc := range []struct {
		mode                     string
		want, checks, signatures int
	}{
		{"unsigned", exitOK, 2, 0},
		{"no PR", exitOK, 0, 0},
		{"no gate", exitOK, 0, 1},
		{"empty", exitOK, 0, 0},
		{"red", exitFailure, 1, 1},
		{"healthy", exitOK, 2, 3},
		{"stale progress", exitOK, 2, 3},
		{"trace rejected", exitFailure, 1, 1},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			r := newSignerRun(t)
			mustWrite(t, r.dir+"/unlocked", "")
			switch tc.mode {
			case "unsigned":
				tgit(t, r.repo, "config", "commit.gpgsign", "false")
			case "stale progress":
				r.expireProgress()
			case "no PR":
				r.args = append(r.args, "--no-pr")
			case "no gate":
				r.fu.promptResp.VerifyCommand = ""
			case "empty":
				r.agent.onInvoke = nil
			case "red":
				r.fu.promptResp.VerifyCommand = "exit 1"
			case "trace rejected":
				r.fu.traceStageState, r.fu.traceFailureKind = "failed", "trace_rejected"
			}
			r.run(t, tc.want)
			if tc.mode == "stale progress" && (r.fu.gotIssueCount != 2 || strings.Contains(r.log.String(), "Signer wait ended")) {
				t.Fatalf("healthy signer entered wait: key issues %d, reads %d (runner/cmd/fishhawk-runner/README.md)", r.fu.gotIssueCount, r.reads)
			}
			if r.probes != tc.checks || r.count(t, "calls") != tc.signatures || r.reads != 0 {
				t.Fatalf("checks %d signatures %d reads %d", r.probes, r.count(t, "calls"), r.reads)
			}
		})
	}
}

func TestRun_SignerRoutes(t *testing.T) {
	for _, mode := range []string{"single shot", "fix loop", "child", "fixup", "apply", "fallback", "second ship", "review rejected"} {
		t.Run(mode, func(t *testing.T) {
			r := newSignerRun(t)
			p := r.fu.promptResp
			agents, gates, probes, pushes := 1, 1, 3, 1
			fp := &fakePusher{}
			apply, reset, gate := applyFixupPatch, resetFixupWorktree, fixupVerifyGate
			withFakeGitOps(t, fp, &fakePROpener{})
			applyFixupPatch, resetFixupWorktree, fixupVerifyGate = apply, reset, gate
			switch mode {
			case "fix loop":
				p.VerifyMaxIterations = 1
				agents, gates = 2, 2
				p.VerifyCommand += "; grep -q fixed a.txt"
				r.agent.onInvoke = func(i int, inv agent.Invocation) {
					mustWrite(t, inv.WorkingDir+"/a.txt", []string{"broken", "fixed"}[i])
				}
			case "child":
				p.DecomposedFromRunID = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
			case "fixup", "apply", "fallback":
				p.Fixup, p.FixupBranch = true, "fishhawk/run-11111111/stage-22222222"
				checkoutFixupBase = func(_ context.Context, dir, _, _, _ string, _ []string) (string, error) { return gitHead(t, dir), nil }
				if mode != "fixup" {
					p.FixupApplyPatches = []upload.FixupApplyPatch{{Patch: tgit(t, r.repo, "diff") + "\n"}}
					if mode == "apply" {
						agents = 0
					} else {
						gates = 2
						p.VerifyCommand += "; test $(wc -l < '" + r.dir + "/gates') -gt 1"
					}
				}
			case "second ship":
				fp.errSeq = []error{gitops.ErrBaseRebaseConflict, nil}
				agents, probes, pushes = 2, 4, 2
			case "review rejected":
				r.fu.traceStageState, r.fu.traceFailureKind = "failed", "implement_review_rejected"
				r.fu.runState = func(context.Context, string) (string, error) { r.reads++; return "failed", nil }
			}
			r.onSleep = func(time.Duration) { mustWrite(t, r.dir+"/unlocked", "") }
			r.run(t, exitOK)
			if r.probes != probes || r.agent.callIdx != agents || r.count(t, "gates") != gates || fp.calls != pushes || r.reads < 4+2*(pushes-1) ||
				strings.Count(r.log.String(), signerWarning) != 1 {
				t.Fatalf("checks %d agents %d gates %d pushes %d state reads %d\n%s", r.probes, r.agent.callIdx, r.count(t, "gates"), fp.calls, r.reads, r.log.String())
			}
		})
	}
}

func TestRun_SignerExpiry(t *testing.T) {
	for _, mode := range []string{"refused", "hang", "short hang", "stale hang", "timeout then refusal", "hook rejection", "unknown"} {
		t.Run(mode, func(t *testing.T) {
			r := newSignerRun(t)
			hooks := 1
			reason := "gitops: commit:"
			switch mode {
			case "hang", "short hang", "stale hang":
				switch mode {
				case "short hang":
					r.fu.progressErr = fmt.Errorf("offline")
				case "stale hang":
					r.expireProgress()
				}
				r.onProbe = func(int) signerResult { r.mc.advance(15 * time.Second); return signerTimedOut }
				hooks, reason = 0, "commit signer didn't answer. Nothing was committed. Unlock or restart the signer. "+signerProgramHint
				// An accidental commit would succeed; no actual wedged real commit.
				mustWrite(t, r.dir+"/unlocked", "")
			case "timeout then refusal":
				r.onProbe = func(i int) signerResult {
					if i == 2 {
						return signerTimedOut
					}
					return signerUnavailable
				}
			case "hook rejection":
				mustWrite(t, r.dir+"/reject", "")
				r.onSleep = func(time.Duration) { mustWrite(t, r.dir+"/unlocked", "") }
			case "unknown":
				r.fu.runState = func(context.Context, string) (string, error) { return "unrecognized", nil }
				r.onSleep = func(time.Duration) { mustWrite(t, r.dir+"/unlocked", "") }
				hooks, reason = 0, "run state unknown"
			}
			r.run(t, exitFailure)
			r.unpublished(t, hooks)
			if len(r.fu.gotPRCalls) != 1 || r.fu.gotPRArgs.Category != "C" || !strings.Contains(r.fu.gotPRArgs.Reason, reason) {
				t.Fatalf("wanted one C report containing %q\n%s", reason, r.log.String())
			}
			if mode == "hang" && r.probes != 24 {
				t.Fatalf("hung probes %d, want pre-gate plus 23", r.probes)
			}
			if (mode == "short hang" || mode == "stale hang") && r.probes != 2 {
				t.Fatalf("hung probes without a current progress window %d (runner/cmd/fishhawk-runner/README.md)", r.probes)
			}
		})
	}
}

func TestRun_SignerCancelled(t *testing.T) {
	for _, mode := range []string{"mid wait", "after mint", "sleep", "blocked read", "final context"} {
		t.Run(mode, func(t *testing.T) {
			r := newSignerRun(t)
			cancel := withCancelableRunnerContext(t)
			spy := &fakePusher{}
			if mode == "final context" {
				orig := newPusher
				newPusher = func() pusher { return spy }
				t.Cleanup(func() { newPusher = orig })
			}
			var minted bool
			r.fu.instTokenHook = func() {
				if r.probes >= 2 {
					minted = true
				}
			}
			var elapsed time.Duration
			r.onSleep = func(d time.Duration) {
				elapsed = d
				if elapsed >= time.Minute {
					mustWrite(t, r.dir+"/unlocked", "")
				}
				if mode == "sleep" {
					cancel()
				}
			}
			r.fu.runState = func(ctx context.Context, _ string) (string, error) {
				r.reads++
				switch {
				case mode == "mid wait" && r.reads == 2, mode == "after mint" && minted:
					return "cancelled", nil
				case mode == "blocked read":
					cancel()
					<-ctx.Done()
					return "", ctx.Err()
				case mode == "final context" && minted:
					cancel()
				}
				return "running", nil
			}
			r.run(t, 130)
			r.unpublished(t, 0)
			if mode == "mid wait" && (elapsed != 30*time.Second || r.probes != 2) {
				t.Fatalf("expected cancellation before recovery at the 30s poll, got %v and %d probes", elapsed, r.probes)
			}
			if spy.calls != 0 || len(r.fu.gotPRCalls) != 0 || !strings.Contains(r.log.String(), "runner_cancelled") || minted != (mode == "after mint" || mode == "final context") {
				t.Fatalf("pusher calls %d minted %t\n%s", spy.calls, minted, r.log.String())
			}
		})
	}
}

func TestRun_SignerCredentials(t *testing.T) {
	for _, mode := range []string{"success", "failure"} {
		t.Run(mode, func(t *testing.T) {
			r := newSignerRun(t)
			r.fu.freshKeyPerIssue = true
			var issuesBeforeMint int
			r.fu.instTokenHook = func() {
				if r.probes >= 2 && issuesBeforeMint == 0 {
					if _, err := os.Stat(r.dir + "/unlocked"); err != nil {
						t.Fatal("mint while locked")
					}
					issuesBeforeMint = r.fu.gotIssueCount
				}
			}
			r.onSleep = func(d time.Duration) {
				if d >= 65*time.Minute {
					mustWrite(t, r.dir+"/unlocked", "")
				}
			}
			want := exitOK
			if mode == "failure" {
				mustWrite(t, r.dir+"/reject", "")
				want = exitFailure
			}
			r.run(t, want)
			// stage key, pre-trace, two wait renewals, bearer key, handoff
			if issuesBeforeMint != 6 || r.fu.mcpTokenCalls != 2 || !bytes.Equal(r.fu.latestPriv, r.fu.gotPRArgs.PrivateKey) ||
				(mode == "failure" && r.fu.gotPRArgs.Outcome != "failed") {
				t.Fatalf("issues before mint %d bearer mints %d\n%s", issuesBeforeMint, r.fu.mcpTokenCalls, r.log.String())
			}
		})
	}
}

func TestRun_SignerTreeChanged(t *testing.T) {
	r := newSignerRun(t)
	r.fu.promptResp.VerifyCommand += "; grep -q 'agent change' a.txt"
	r.onSleep = func(time.Duration) {
		mustWrite(t, r.dir+"/unlocked", "")
		mustWrite(t, r.agent.gotInv.WorkingDir+"/a.txt", "changed during wait\n")
	}
	r.run(t, exitFailure)
	r.unpublished(t, 1)
	if r.count(t, "gates") != 2 || !strings.Contains(r.log.String(), "verified_tree_mismatch") || !strings.Contains(r.fu.gotPRArgs.Reason, "strict re-verify") {
		t.Fatalf("missing strict re-verification\n%s", r.log.String())
	}
}
