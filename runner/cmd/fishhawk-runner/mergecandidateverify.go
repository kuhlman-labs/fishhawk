package main

// Merge-candidate verify pass (ADR-090 D3 / #4018).
//
// When the backend authorizes a verify-only pass for a head it did not see
// gated on the committed tree (a performed base merge, a conflict-resolution
// push, a fan-in integration), the implement stage is re-opened and the prompt
// response carries merge_candidate_verify plus the run branch, the expected
// head and the cause. The runner then runs ONLY the declared verify command, in
// its FULL form, in the existing ADR-063 isolated committed-tree gate, against
// the run-branch tip fetched fresh from the remote — and reports exactly one
// merge_candidate_verified outcome. No agent, no commit, no push.
//
// The pass is routed in run() BEFORE the lineage-worktree block and before
// pinBase, so #3973's declared-base seeding and cfg.pinnedBaseSHA are never
// reached from it, and CommitAndPush is never called.
//
// A TRAIN candidate pass (ADR-150 D3, #5647; cause train_candidate) also
// carries the candidate identity and the diff base C(k-1). The runner accepts
// it only fully populated (train_request_incomplete otherwise), ensures the
// diff base is present (fetching it by SHA) and a proper ancestor of the tip,
// injects FISHHAWK_DIFF_BASE=<diff_base_sha> into the gate AFTER the
// default-deny env sanitization, and ships both anchors on every report.
//
// PATCH-COVERAGE ATTEST (#5825, ADR-157 D2(b)). Every EXECUTED pass, depth-1
// and train, carries its own fresh FISHHAWK_VERIFY_ABSORB_NONCE, so
// `scripts/test verify` prints one nonce-bound patch-coverage attest line. A
// passed or failed result records the attested outcome (patchCoverageFromVerify
// in the full form; anything but exactly one well-formed right-nonce line is
// skipped). The outcome ships as patch_coverage_outcome only when the prompt
// advertised supports_patch_coverage_outcome; a not_executed result never
// carries one.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/kuhlman-labs/fishhawk/runner/internal/agent"
	"github.com/kuhlman-labs/fishhawk/runner/internal/gitops"
	"github.com/kuhlman-labs/fishhawk/runner/internal/upload"
)

// mergeCandidateVerifyRequest is the runner's view of the backend's verify-only
// instruction. It exists only in the fully-populated form:
// mergeCandidateVerifyFromPrompt returns nil for anything less.
//
// CandidateID and DiffBaseSHA are the train anchors (ADR-150 D3, #5647).
// TrainIncomplete marks a pass served EITHER train anchor, or the
// train_candidate cause, without BOTH: it is reported not_executed
// (train_request_incomplete) and the verify command never runs.
type mergeCandidateVerifyRequest struct {
	Branch          string
	ExpectedHeadSHA string
	Cause           string
	CandidateID     string
	DiffBaseSHA     string
	TrainIncomplete bool
	// ReportPatchCoverage (#5825) is the backend half of the patch-coverage
	// outcome handshake, read from the prompt's
	// supports_patch_coverage_outcome. Without it the report never carries
	// patch_coverage_outcome: /pull-request decodes with
	// DisallowUnknownFields, so an older backend would 400 the key and the
	// pass would go unreported.
	ReportPatchCoverage bool
}

// mergeCandidateCauseTrainCandidate is the train pass cause. It mirrors the
// backend's mergeCandidateCauseTrainCandidate
// (backend/internal/server/merge_candidate_verify.go).
const mergeCandidateCauseTrainCandidate = "train_candidate"

// isTrain reports whether the request is a train candidate pass: the
// train_candidate cause, or any train anchor served.
func (r mergeCandidateVerifyRequest) isTrain() bool {
	return r.Cause == mergeCandidateCauseTrainCandidate || r.CandidateID != "" || r.DiffBaseSHA != "" || r.TrainIncomplete
}

// mergeCandidateVerifyFromPrompt reads the instruction off a fetched prompt,
// returning nil when there is no pass to run. A HALF-populated instruction is
// treated as NO pass: a runner handed an empty branch or expected head would
// report a verdict about nothing, and the backend would bind it to a head it
// never verified.
func mergeCandidateVerifyFromPrompt(got *upload.FetchedPrompt) *mergeCandidateVerifyRequest {
	if got == nil || !got.MergeCandidateVerify {
		return nil
	}
	if got.MergeCandidateVerifyBranch == "" ||
		got.MergeCandidateVerifyExpectedHeadSHA == "" ||
		got.MergeCandidateVerifyCause == "" {
		return nil
	}
	req := &mergeCandidateVerifyRequest{
		Branch:              got.MergeCandidateVerifyBranch,
		ExpectedHeadSHA:     got.MergeCandidateVerifyExpectedHeadSHA,
		Cause:               got.MergeCandidateVerifyCause,
		ReportPatchCoverage: got.SupportsPatchCoverageOutcome,
	}
	// TRAIN ANCHORS (ADR-150 D3, #5647). A train pass is run only FULLY
	// populated: the train_candidate cause, or either anchor served, without
	// BOTH anchors is TrainIncomplete, so the pass reports not_executed
	// (train_request_incomplete) and never measures against a guessed base.
	if got.MergeCandidateVerifyCause == mergeCandidateCauseTrainCandidate ||
		got.MergeCandidateVerifyCandidateID != "" || got.MergeCandidateVerifyDiffBaseSHA != "" {
		req.CandidateID = got.MergeCandidateVerifyCandidateID
		req.DiffBaseSHA = got.MergeCandidateVerifyDiffBaseSHA
		req.TrainIncomplete = req.CandidateID == "" || req.DiffBaseSHA == ""
	}
	return req
}

// Result values the pass reports. They mirror the backend's closed set
// (backend/internal/server/merge_candidate_verify.go).
const (
	mergeCandidatePassed      = "passed"
	mergeCandidateFailed      = "failed"
	mergeCandidateNotExecuted = "not_executed"
)

// not_executed reasons. A not_executed result never binds a verdict to the
// head: the backend leaves it re-triggerable.
const (
	mcReasonNoVerifyCommand   = "no_verify_command"
	mcReasonTreeUnavailable   = "tree_unavailable"
	mcReasonBranchFetchFailed = "branch_fetch_failed"
	mcReasonHeadMoved         = "head_moved"
	mcReasonGateSkipped       = "verify_gate_skipped"
	mcReasonGateRefused       = "verify_gate_refused"
	mcReasonGateUnavailable   = "verify_gate_unavailable"
	mcReasonGateTimedOut      = "verify_gate_timed_out"
	mcReasonLockContended     = "verify_lock_contended"
	// mcReasonTempFail: the verify command exited 75 (EX_TEMPFAIL, the #4022
	// exit-code contract) — an infrastructure failure, not a verdict.
	mcReasonTempFail = "verify_infra_tempfail"
	// mcReasonGateLaunchFailed: container path — the runtime exited
	// 125/126/127 before the launch marker (#5408, ADR-102 A1), so the verify
	// command never started.
	mcReasonGateLaunchFailed = "verify_gate_launch_failed"
	// mcReasonGateOOMKilled: container path, memory-bounded runner only —
	// the container runtime attested that the kernel's OOM killer killed a
	// process in the gate (or its Postgres service) container (gateOOMKilled,
	// ADR-102 A2, #5807), so the gate reached no verdict. The shipped reason
	// is this token, ": " and mergeCandidateOOMKilledDetail (naming
	// FISHHAWK_GATE_MEMORY=<value>).
	mcReasonGateOOMKilled = "verify_gate_oom_killed"
	// Train pass refusals (ADR-150 D3, #5647): an incomplete train request,
	// a diff base that could not be made present, and a diff base that is not
	// a proper ancestor of the candidate tip. None runs the verify command.
	mcReasonTrainRequestIncomplete = "train_request_incomplete"
	mcReasonDiffBaseFetchFailed    = "diff_base_fetch_failed"
	mcReasonDiffBaseNotAncestor    = "diff_base_not_ancestor"
)

// mergeCandidateDiffBaseEnv is the gate env key a train pass injects
// (ADR-150 D3). It is on no gate allow-list, so the default-deny gate env
// drops any ambient value and only this explicit injection reaches the gate.
const mergeCandidateDiffBaseEnv = "FISHHAWK_DIFF_BASE"

// mergeCandidateDefaultVerifyTimeout is the fallback when neither the operator
// flag nor the spec resolved a verify timeout — the same 10m every other
// committed-tree gate site falls back to.
const mergeCandidateDefaultVerifyTimeout = 10 * time.Minute

// mergeCandidateReportTimeout bounds the detached terminal report so it
// outlives a cancellation of the pass: an unreported pass strands the stage in
// `running`.
var mergeCandidateReportTimeout = 2 * time.Minute

// fetchMergeCandidateTip fetches the run branch's live tip WITHOUT moving any
// working tree or checkout. It fetches through a transient private ref
// (refs/fishhawk/fetch/*, dropped before it returns) and publishes the tip to
// refs/remotes/<remote>/<branch>, so a concurrent fetch of that shared ref
// cannot fail the pass with a compare-and-swap error (#4835). A package var for
// the same reason fetchConflictBranchTip is: tests must never fetch against the
// runner's own source repository, and they wrap it to record what was fetched.
var fetchMergeCandidateTip = gitops.FetchBaseTip

// mergeCandidateVerifyFn is the committed-tree verify seam. Production is
// runVerifyCommittedTreeEnv — the ADR-063 isolated gate — byte-identically;
// tests wrap it to count invocations and to record the scope set it was
// handed. extra is appended AFTER the gate's env sanitization: a train pass
// passes FISHHAWK_DIFF_BASE=<diff_base_sha> (#5647), a depth-1 pass none.
var mergeCandidateVerifyFn = runVerifyCommittedTreeEnv

// ensureMergeCandidateDiffBase makes a train pass's diff base present in the
// dispatch checkout, fetching it by SHA when absent (ADR-150 D3, #5647). A
// package var so tests count calls and never fetch from the runner's own repo.
var ensureMergeCandidateDiffBase = gitops.EnsureCommit

// mergeCandidateIsAncestor is the train pass ancestry seam: production
// gitIsAncestor (`git merge-base --is-ancestor`).
var mergeCandidateIsAncestor = gitIsAncestor

// Size evictions only. Age cleanup and files removed by peers earn no credit.
type verifyOutputPruned struct {
	files int
	bytes int64
}

// Linux and Darwin install the directory-relative implementation at init.
var (
	verifyOutputBase string
	saveVerifyOutput = verifyOutputUnavailable
)

func verifyOutputUnavailable(_, _ string) (path string, pruned verifyOutputPruned, writeErr, cleanupErr error) {
	return "", pruned, errors.New("verify output store unavailable"), nil
}

func shouldSaveVerifyOutput(result string, event agent.Event, disp gateDisposition) bool {
	return result == mergeCandidateFailed && verifyOutputExecuted(event, disp)
}

// A failed host start also returns gateExecuted. Only a confirmed process
// exit authorizes touching the store, including retention cleanup.
func verifyOutputExecuted(event agent.Event, disp gateDisposition) bool {
	var status struct {
		ExitCode *int `json:"exit_code"`
	}
	return disp == gateExecuted && json.Unmarshal(event.Payload, &status) == nil &&
		status.ExitCode != nil && *status.ExitCode >= 0
}

func logVerifyOutputError(sink io.Writer, kind, head string, err error) {
	detail, _ := redactString(err.Error())
	detail, _ = capSignalLine(detail)
	logEvent(sink, kind, map[string]string{"head_sha": head, "error": detail})
}

// mergeCandidateOutcome is the pass's report: the result, a reason for a
// non-pass, the redacted, bounded output tail and — for a non-passed result —
// the redacted failure-signal excerpt and its parsed failing-name summary
// (#4250). PatchCoverage (#5825) is the pass's patch-coverage attestation:
// set on a passed or failed result only, the zero value on not_executed.
type mergeCandidateOutcome struct {
	HeadSHA        string
	Result         string
	Reason         string
	OutputTail     string
	Failures       string
	FailureSummary *upload.MergeCandidateFailureSummary
	PatchCoverage  patchCoverageAttestation
}

// runMergeCandidateVerifyStage is the runner's whole merge-candidate verify
// stage. It reports EXACTLY ONE merge_candidate_verified outcome on every path
// and returns the process exit code: exitOK after a delivered report (the
// verdict, red or green, is the backend's to act on), exitFailure when the
// report itself could not be delivered.
func runMergeCandidateVerifyStage(ctx context.Context, cfg config, req mergeCandidateVerifyRequest,
	client uploadClient, issued *upload.IssuedKey, logSink io.Writer) int {
	logEvent(logSink, "merge_candidate_verify_started", map[string]string{
		"branch": req.Branch, "expected_head_sha": req.ExpectedHeadSHA, "cause": req.Cause,
		"candidate_id": req.CandidateID, "diff_base_sha": req.DiffBaseSHA,
	})

	res := mergeCandidateVerify(ctx, cfg, req, client, issued, logSink)
	// The failing-row excerpt is logged BEFORE the report is shipped (#5529),
	// so the row reaches the runner log even when the report fails to deliver.
	// res.Failures is already redacted and bounded, and empty on a passed pass.
	if res.Failures != "" {
		logEvent(logSink, "merge_candidate_verify_failure_signal", map[string]string{"head_sha": res.HeadSHA, "failures": res.Failures})
	}

	// #5825: the executed pass's attested patch-coverage outcome, ONLY to a
	// backend that advertised supports_patch_coverage_outcome and ONLY on an
	// executed (passed / failed) result, which alone carries an attestation.
	var patchCoverageOutcome string
	if req.ReportPatchCoverage && res.PatchCoverage.Outcome != "" {
		patchCoverageOutcome = res.PatchCoverage.wireOutcome()
	}

	reportCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), mergeCandidateReportTimeout)
	defer cancel()
	if _, err := client.ShipPullRequest(reportCtx, upload.ShipPullRequestArgs{
		RunID:                        cfg.runID,
		StageID:                      cfg.stageID,
		PrivateKey:                   issued.PrivateKey,
		Outcome:                      upload.OutcomeMergeCandidateVerified,
		Branch:                       req.Branch,
		HeadSHA:                      res.HeadSHA,
		MergeCandidateResult:         res.Result,
		MergeCandidateReason:         res.Reason,
		MergeCandidateOutputTail:     res.OutputTail,
		MergeCandidateFailures:       res.Failures,
		MergeCandidateFailureSummary: res.FailureSummary,
		// ADR-150 D3 (#5647): a train pass ships BOTH anchors on EVERY report
		// (passed, failed, not_executed); a depth-1 pass ships neither.
		MergeCandidateCandidateID: req.CandidateID,
		MergeCandidateDiffBaseSHA: req.DiffBaseSHA,
		PatchCoverageOutcome:      patchCoverageOutcome,
	}); err != nil {
		logEvent(logSink, "merge_candidate_verify_report_failed", map[string]string{"error": err.Error()})
		return exitFailure
	}
	logEvent(logSink, "merge_candidate_verify_reported", map[string]string{
		"branch": req.Branch, "head_sha": res.HeadSHA, "result": res.Result, "reason": res.Reason,
		"candidate_id": req.CandidateID, "diff_base_sha": req.DiffBaseSHA,
		// The recorded attestation, shipped or not; the reason never ships.
		"patch_coverage_outcome": res.PatchCoverage.Outcome, "patch_coverage_reason": res.PatchCoverage.Reason,
	})
	return exitOK
}

// mergeCandidateVerify performs the pass and returns its outcome. It never
// writes to any working tree, branch or remote: the only Git side effects are the
// remote-tracking-ref refresh of the run-branch fetch and the transient private
// ref that fetch creates and drops before returning.
func mergeCandidateVerify(ctx context.Context, cfg config, req mergeCandidateVerifyRequest,
	client uploadClient, issued *upload.IssuedKey, logSink io.Writer) mergeCandidateOutcome {
	notExecuted := func(reason string) mergeCandidateOutcome {
		return mergeCandidateOutcome{HeadSHA: req.ExpectedHeadSHA, Result: mergeCandidateNotExecuted, Reason: reason}
	}

	if strings.TrimSpace(cfg.verifyCmd) == "" {
		return notExecuted(mcReasonNoVerifyCommand)
	}

	dispatchDir := cfg.workingDir
	if dispatchDir == "" {
		dispatchDir = "."
	}
	if !isGitWorkTree(ctx, dispatchDir) {
		return notExecuted(mcReasonTreeUnavailable + ": dispatch checkout " + dispatchDir + " is empty or not a git work tree")
	}

	// A mint failure degrades to ambient auth (#1951); it is never a refusal.
	token := mintBaseAuthToken(ctx, cfg, client, issued, logSink)
	tip, err := fetchMergeCandidateTip(ctx, dispatchDir, gitops.DefaultRemote, req.Branch, token)
	if err != nil {
		// A fetch error can echo a token-in-URL remote; redact before it is
		// shipped as the reason (#3338).
		detail, _ := redactString(mcReasonBranchFetchFailed + ": fetch run-branch tip of " + req.Branch + ": " + err.Error())
		return notExecuted(detail)
	}
	// EXPECTED-HEAD CHECK. A verdict binds to EXACTLY one SHA (D2); verifying a
	// tip the trigger did not name would bind the result to the wrong head.
	if tip != req.ExpectedHeadSHA {
		return notExecuted(fmt.Sprintf("%s: remote tip of %s is %s, the pass was anchored to %s",
			mcReasonHeadMoved, req.Branch, tip, req.ExpectedHeadSHA))
	}

	// TRAIN PASS (ADR-150 D3, #5647). An incomplete request never runs verify;
	// the diff base must be present and a PROPER ancestor of the verified tip,
	// so it resolves inside the gate clone (it is reachable from the published
	// candidate tracking ref) and the gate never measures against a base the
	// candidate does not contain. Each refusal is not_executed, never a verdict.
	var extraEnv []string
	if req.isTrain() {
		if req.TrainIncomplete {
			return notExecuted(fmt.Sprintf("%s: a train_candidate pass needs both candidate_id (%q) and diff_base_sha (%q); the verify command was not run",
				mcReasonTrainRequestIncomplete, req.CandidateID, req.DiffBaseSHA))
		}
		if err := ensureMergeCandidateDiffBase(ctx, dispatchDir, gitops.DefaultRemote, req.DiffBaseSHA, token); err != nil {
			detail, _ := redactString(mcReasonDiffBaseFetchFailed + ": diff base " + req.DiffBaseSHA + " of candidate " + req.CandidateID + ": " + err.Error())
			return notExecuted(detail)
		}
		if req.DiffBaseSHA == tip {
			return notExecuted(fmt.Sprintf("%s: diff base %s is the candidate tip itself, not a proper ancestor", mcReasonDiffBaseNotAncestor, req.DiffBaseSHA))
		}
		ok, err := mergeCandidateIsAncestor(ctx, dispatchDir, req.DiffBaseSHA, tip)
		if err != nil || !ok {
			detail := fmt.Sprintf("%s: diff base %s is not an ancestor of candidate tip %s", mcReasonDiffBaseNotAncestor, req.DiffBaseSHA, tip)
			if err != nil {
				detail, _ = redactString(detail + ": " + err.Error())
			}
			return notExecuted(detail)
		}
		extraEnv = []string{mergeCandidateDiffBaseEnv + "=" + req.DiffBaseSHA}
	}

	timeout := cfg.verifyTimeout
	if timeout == 0 {
		timeout = mergeCandidateDefaultVerifyTimeout
	}
	// PATCH-COVERAGE NONCE (#5825). Every executed pass, depth-1 and train,
	// carries its own fresh nonce, appended after sanitization like the diff
	// base (an ambient value is on gateEnvDeny and never reaches the gate).
	// An empty nonce (crypto/rand failed) injects nothing and records skipped.
	nonce := newVerifyAbsorbNonce()
	extraEnv = append(extraEnv, patchCovNonceEnv(nonce)...)

	// FULL form: a nil scope set leaves FISHHAWK_VERIFY_PACKAGES absent. The
	// merge candidate is the combined tree, so no package narrowing applies.
	// A train pass adds the one FISHHAWK_DIFF_BASE entry, after sanitization.
	event, out, outcome, disp := mergeCandidateVerifyFn(ctx, cfg.verifyCmd, dispatchDir, tip, timeout, nil, extraEnv...)

	result, reason := classifyMergeCandidateVerify(outcome, disp, out)
	ev := mergeCandidateEvidence(out, result)
	res := mergeCandidateOutcome{HeadSHA: tip, Result: result, Reason: reason,
		OutputTail: ev.tail, FailureSummary: ev.summary}
	// Only an executed verdict (passed / failed) is attested: a not_executed
	// gate never judged the tree, so it records nothing. The pass is always
	// the full form and never absorbed.
	if result == mergeCandidatePassed || result == mergeCandidateFailed {
		res.PatchCoverage = patchCoverageFromVerify(verifyFormFull, nonce, out, false)
	}
	var path string
	if shouldSaveVerifyOutput(result, event, disp) {
		var writeErr, cleanupErr error
		var pruned verifyOutputPruned
		path, pruned, writeErr, cleanupErr = saveVerifyOutput(verifyOutputBase, ev.redacted)
		if pruned.files > 0 {
			logEvent(logSink, "merge_candidate_verify_output_size_pruned", map[string]string{
				"head_sha": tip, "files_deleted": fmt.Sprint(pruned.files), "bytes_freed": fmt.Sprint(pruned.bytes),
			})
		}
		if cleanupErr != nil {
			logVerifyOutputError(logSink, "merge_candidate_verify_output_cleanup_failed", tip, cleanupErr)
		}
		if writeErr != nil {
			logVerifyOutputError(logSink, "merge_candidate_verify_output_write_failed", tip, writeErr)
			res.Failures = ev.failures("")
			return res // Preserve the gate verdict on a local write error.
		}
		logEvent(logSink, "merge_candidate_verify_output_saved", map[string]string{"head_sha": tip, "path": path})
	}
	if result != mergeCandidatePassed {
		res.Failures = ev.failures(path)
	}
	return res
}

// classifyMergeCandidateVerify maps the gate's (outcome, disposition) to the
// pass's result. A gate that never reached a verdict about the TREE — infra
// skip, isolation refusal, an unavailable host, a container launch failure
// (the runtime exited 125/126/127 before the launch marker, #5408 / ADR-102
// A1 — verify_gate_launch_failed), a runtime-attested OOM kill of the
// memory-bounded gate container (ADR-102 A2, #5807 — verify_gate_oom_killed),
// the runner's own deadline, an exit-75 temporary failure, or verify-lock
// contention — is not_executed,
// NEVER failed: a failed result is head-bound and routes a fix-up, which would
// hand the fix agent a tree that was never judged. The pass does not re-run a
// temporary failure itself: a not_executed result leaves the head
// re-triggerable on the backend.
//
// Lock contention is read ONLY from the exit-code disposition
// (gateLockRefused, exit 73, #4022): the #3948 text classifier is deleted, so
// refusal TEXT on any other exit is an ordinary verify_failed. The output
// parameter is unused and kept for the call sites' shape.
//
// The OOM arm is FIRST (A2.2): an OOM-attested gate that exited 75 or 73 is
// already gateOOMKilled (verifyExitDisposition remaps only gateExecuted), so
// the precedence over the exit-code arms is structural; first placement keeps
// it explicit. The disposition comes from the runtime's own inspect, never
// from the output, so a tree cannot print its way to not_executed.
func classifyMergeCandidateVerify(outcome string, disp gateDisposition, _ string) (string, string) {
	switch {
	case disp == gateOOMKilled:
		return mergeCandidateNotExecuted, mcReasonGateOOMKilled + ": " + mergeCandidateOOMKilledDetail()
	case disp == gateRefused:
		return mergeCandidateNotExecuted, mcReasonGateRefused
	case disp == gateUnavailable:
		return mergeCandidateNotExecuted, mcReasonGateUnavailable
	case disp == gateLaunchFailed:
		return mergeCandidateNotExecuted, mcReasonGateLaunchFailed
	case disp == gateTimedOut:
		return mergeCandidateNotExecuted, mcReasonGateTimedOut
	case disp == gateTempFail:
		return mergeCandidateNotExecuted, mcReasonTempFail
	case disp == gateLockRefused:
		return mergeCandidateNotExecuted, mcReasonLockContended
	case outcome == "skipped":
		return mergeCandidateNotExecuted, mcReasonGateSkipped
	case outcome == "passed":
		return mergeCandidatePassed, ""
	default:
		return mergeCandidateFailed, "verify_failed"
	}
}

// mergeCandidateOutputEvidence is what mergeCandidateEvidence derives from one
// verify output.
type mergeCandidateOutputEvidence struct {
	tail     string
	redacted string
	summary  *upload.MergeCandidateFailureSummary
}

// mergeCandidateEvidence redacts the WHOLE verify output ONCE and derives
// everything the report ships from that one redacted copy:
//
//   - tail: its last upload.MaxMergeCandidateOutputTailBytes bytes;
//   - failures (#4250): failureSignalExcerpt over the WHOLE redacted output,
//     sharing upload.MaxMergeCandidateFailuresBytes with the saved path.
//     Early failures can survive even after scrolling out of the tail.
//     Its signal set includes a shell / Python harness's column-0 `FAIL: `
//     row (#5529), so a harness-only red pass is no longer empty;
//   - summary (#4250 approval condition C2): parseVerifyFailures over the same
//     whole redacted output, nil when it names nothing.
//
// failures and summary are computed for a NON-passed result only: a passed
// pass ships neither, so its body is unchanged. Redacting before every cut
// matters: a secret split by a cut, or by the excerpt's line selection, would
// no longer match its pattern and its surviving half would ship. The
// committed-gate output is truncated but not redacted on the ordinary ship
// path, so the pass redacts it explicitly.
func mergeCandidateEvidence(out, result string) mergeCandidateOutputEvidence {
	redacted, _ := redactString(out)
	ev := mergeCandidateOutputEvidence{redacted: redacted, tail: mergeCandidateTailOf(redacted)}
	if result == mergeCandidatePassed {
		return ev
	}
	if f := parseVerifyFailures(redacted); len(f.pkgs) > 0 || len(f.tests) > 0 || len(f.buildFailed) > 0 {
		ev.summary = &upload.MergeCandidateFailureSummary{
			Packages: f.pkgs, Tests: f.tests, BuildFailed: f.buildFailed, Lossy: f.lossy,
		}
	}
	return ev
}

// Select once the save result is known. The first line survives even when
// there are no failure signals, including a silent nonzero exit.
func (ev mergeCandidateOutputEvidence) failures(path string) string {
	if path != "" {
		path += "\n"
	}
	return path + failureSignalExcerpt(ev.redacted, upload.MaxMergeCandidateFailuresBytes-len(path))
}

// mergeCandidateTailOf keeps the last upload.MaxMergeCandidateOutputTailBytes
// bytes of an ALREADY-redacted output, re-validated as UTF-8 after the cut.
func mergeCandidateTailOf(redacted string) string {
	if len(redacted) <= upload.MaxMergeCandidateOutputTailBytes {
		return redacted
	}
	return strings.ToValidUTF8(redacted[len(redacted)-upload.MaxMergeCandidateOutputTailBytes:], "")
}
