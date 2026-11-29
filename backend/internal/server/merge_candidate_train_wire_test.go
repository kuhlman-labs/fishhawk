package server

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/signing"
)

// --- ADR-150 D3 (#5647) slice B: the train candidate pass on the wire ---
//
// The shared goldens testdata/wire/merge_candidate_train_prompt.json and
// merge_candidate_train_report.json carry ONE identity (mcvBranch, mcvHead as
// the candidate commit, mcvCandidateID, mcvDiffBase). The runner's
// TestMergeCandidateVerifyFromPrompt_DecodesTrainGolden and
// TestShipPullRequest_MergeCandidateTrainReportGolden read the SAME files.

// trainWireGolden reads a shared wire golden, trimmed.
func trainWireGolden(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "testdata", "wire", name))
	if err != nil {
		t.Fatalf("read shared golden %s: %v", name, err)
	}
	return bytes.TrimSpace(raw)
}

// newMCVTrainPromptFixture is newMCVStaleRunnerFixture for a TRAIN pass: a
// real train trigger started through beginMergeCandidateVerifyPass, the
// implement stage walked to dispatched, the run on runner kind kind.
func newMCVTrainPromptFixture(t *testing.T, kind string) (*mcvShipFixture, *stubIssueGetter) {
	t.Helper()
	f := newMCVShipFixture(t, mcvUndelegatedSpecYAML)
	if _, refusal := f.begin(trainParams(mcvHead, mcvCandidateID)); refusal != nil {
		t.Fatal(refusal.Reason)
	}
	runRow := f.runRow(t)
	ref := "issue:42"
	f.repo.mu.Lock()
	f.impl.State = run.StageStateDispatched
	runRow.TriggerRef = &ref
	runRow.RunnerKind = kind
	runRow.RunnerKindResolved = true
	f.repo.mu.Unlock()
	ig := &stubIssueGetter{}
	f.s.promptIssueGetterOverride = ig
	return f, ig
}

var trainRunnerKinds = []string{run.RunnerKindLocal, run.RunnerKindGitHubActions}

// servedMergeCandidateKeys returns every merge_candidate_verify* key of a raw
// served prompt.
func servedMergeCandidateKeys(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("decode served prompt: %v", err)
	}
	out := map[string]any{}
	for k, v := range m {
		if strings.HasPrefix(k, "merge_candidate_verify") {
			out[k] = v
		}
	}
	return out
}

// TestMergeCandidateTrainPrompt_ServedFieldsMatchWireGolden is the backend half
// of the prompt crossing: a real train pass fetched through the real signed
// prompt handler by a train-capable runner is served exactly the golden's
// merge_candidate_verify* keys, on both runner kinds.
func TestMergeCandidateTrainPrompt_ServedFieldsMatchWireGolden(t *testing.T) {
	var golden map[string]any
	if err := json.Unmarshal(trainWireGolden(t, "merge_candidate_train_prompt.json"), &golden); err != nil {
		t.Fatal(err)
	}
	for _, kind := range trainRunnerKinds {
		t.Run(kind, func(t *testing.T) {
			f, _ := newMCVTrainPromptFixture(t, kind)
			w := promptRequestWithCapabilities(t, f.s, f.impl.ID, f.priv, trainRunnerCapabilities)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
			}
			if got := servedMergeCandidateKeys(t, w.Body.Bytes()); !reflect.DeepEqual(got, golden) {
				t.Errorf("served merge_candidate_verify* keys = %v\nwant the shared golden %v", got, golden)
			}
		})
	}
}

// TestGetStagePrompt_DepthOneServedKeysUnchanged: a depth-1 pass served to a
// train-capable runner carries no train key in the raw served JSON.
func TestGetStagePrompt_DepthOneServedKeysUnchanged(t *testing.T) {
	f, _ := newMCVStaleRunnerFixture(t)
	w := promptRequestWithCapabilities(t, f.s, f.impl.ID, f.priv, trainRunnerCapabilities)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	raw := w.Body.String()
	for _, key := range []string{"merge_candidate_verify_candidate_id", "merge_candidate_verify_diff_base_sha"} {
		if strings.Contains(raw, key) {
			t.Errorf("depth-1 served prompt carries %q; the depth-1 bytes must be unchanged", key)
		}
	}
	got := servedMergeCandidateKeys(t, w.Body.Bytes())
	want := map[string]any{"merge_candidate_verify": true, "merge_candidate_verify_branch": mcvBranch,
		"merge_candidate_verify_expected_head_sha": mcvHead, "merge_candidate_verify_cause": mergeCandidateCauseBaseAdvance}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("depth-1 served keys = %v, want exactly %v", got, want)
	}
}

// trainCapabilityAbsentRefusal decodes a 409 capability_absent body.
func trainCapabilityAbsentRefusal(t *testing.T, w *httptest.ResponseRecorder) errorBody {
	t.Helper()
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 %s:\n%s", w.Code, mergeCandidateReasonCapabilityAbsent, w.Body.String())
	}
	var env errorEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	if env.Error.Code != mergeCandidateReasonCapabilityAbsent {
		t.Fatalf("code = %q, want %q", env.Error.Code, mergeCandidateReasonCapabilityAbsent)
	}
	d := env.Error.Details
	if d["required_capability"] != capabilityMergeCandidateTrainVerify || d["candidate_id"] != mcvCandidateID ||
		d["expected_head_sha"] != mcvHead || d["diff_base_sha"] != mcvDiffBase {
		t.Errorf("details = %+v", d)
	}
	return env.Error
}

// TestGetStagePrompt_TrainPassCapabilityAbsent is control 11: a train pass
// fetched by a runner lacking the train capability is refused 409
// capability_absent with no prompt, settled not_executed with the typed
// runner_train_capability absent key, the stage restored, and a re-start of
// the same candidate refused CapabilityAbsent. The merge-candidate-verify-only
// row passes the depth-1 #4183 gate, so with the train gate deleted it would
// be SERVED.
func TestGetStagePrompt_TrainPassCapabilityAbsent(t *testing.T) {
	headers := map[string]string{
		"no header":                    "",
		"merge-candidate-verify only":  capableRunnerCapabilities,
		"train token without mcv base": capabilityPushResume + "," + capabilityMergeCandidateTrainVerify,
	}
	for _, kind := range trainRunnerKinds {
		for name, caps := range headers {
			t.Run(kind+"/"+name, func(t *testing.T) {
				f, ig := newMCVTrainPromptFixture(t, kind)
				w := promptRequestWithCapabilities(t, f.s, f.impl.ID, f.priv, caps)
				refusal := trainCapabilityAbsentRefusal(t, w)
				if refusal.Details["settled"] != true {
					t.Errorf("settled = %v, want true", refusal.Details["settled"])
				}
				var stale struct {
					Prompt string `json:"prompt"`
				}
				_ = json.Unmarshal(w.Body.Bytes(), &stale)
				if stale.Prompt != "" {
					t.Errorf("the refused runner decoded a prompt: %q", stale.Prompt)
				}
				rows := mcvVerdictRows(f.au)
				if len(rows) != 1 || rows[0].Result != mergeCandidateResultNotExecuted ||
					!strings.HasPrefix(rows[0].Reason, mergeCandidateReasonCapabilityAbsent+":") ||
					rows[0].RunnerTrainCapability != mergeCandidateTrainCapabilityAbsent ||
					rows[0].CandidateID != mcvCandidateID || rows[0].DiffBaseSHA != mcvDiffBase {
					t.Fatalf("merge_candidate_verified rows = %+v, want one not_executed capability_absent row stamped absent", rows)
				}
				if got := f.stageState(t, f.impl.ID); got != run.StageStateAwaitingApproval {
					t.Errorf("implement state = %q, want awaiting_approval (restored)", got)
				}
				assertNoPreGateWork(t, f, ig)
				before := len(mcvTriggerRows(f.au))
				start, again := f.begin(trainParams(mcvHead, mcvCandidateID))
				if start != nil || again == nil || !again.CapabilityAbsent {
					t.Errorf("re-start = %+v / %+v, want a CapabilityAbsent refusal (never re-triggered)", start, again)
				}
				if n := len(mcvTriggerRows(f.au)); n != before {
					t.Errorf("trigger rows = %d, want %d after the refused re-start", n, before)
				}
			})
		}
	}
}

// TestGetStagePrompt_TrainPassCapabilityAbsentSettleArms pins the refusal's
// record-first arms, mirroring the depth-1 refusal: a failed row append runs
// nothing else, a failed FailStage leaves the stage re-opened, a failed
// restore keeps the failure path in force, and a consumed trigger settles
// nothing. Every arm still answers 409 capability_absent.
func TestGetStagePrompt_TrainPassCapabilityAbsentSettleArms(t *testing.T) {
	t.Run("record fails", func(t *testing.T) {
		f, _ := newMCVTrainPromptFixture(t, run.RunnerKindLocal)
		f.au.appendErrCategory = CategoryMergeCandidateVerified
		refusal := trainCapabilityAbsentRefusal(t, promptRequest(t, f.s, f.runID, f.impl.ID, f.priv, ""))
		f.au.appendErrCategory = ""
		if refusal.Details["settled"] != false || len(mcvVerdictRows(f.au)) != 0 {
			t.Errorf("settled = %v, rows = %d; want false and none", refusal.Details["settled"], len(mcvVerdictRows(f.au)))
		}
		if got := f.stageState(t, f.impl.ID); got != run.StageStateDispatched {
			t.Errorf("implement state = %q, want dispatched", got)
		}
		if live := f.s.resolveMergeCandidateVerifyTrigger(t.Context(), f.runID, f.impl.ID); live == nil || live.CandidateID != mcvCandidateID {
			t.Errorf("live trigger = %+v, want still live", live)
		}
	})
	t.Run("FailStage fails", func(t *testing.T) {
		f, _ := newMCVTrainPromptFixture(t, run.RunnerKindLocal)
		f.repo.refuseTo = run.StageStateFailed
		refusal := trainCapabilityAbsentRefusal(t, promptRequest(t, f.s, f.runID, f.impl.ID, f.priv, ""))
		f.repo.refuseTo = ""
		if refusal.Details["settled"] != false || len(mcvVerdictRows(f.au)) != 1 {
			t.Errorf("settled = %v, rows = %d; want false and the one row", refusal.Details["settled"], len(mcvVerdictRows(f.au)))
		}
		if got := f.stageState(t, f.impl.ID); got == run.StageStateFailed || got == run.StageStateAwaitingApproval {
			t.Errorf("implement state = %q, want neither failed nor restored", got)
		}
	})
	t.Run("restore fails", func(t *testing.T) {
		f, _ := newMCVTrainPromptFixture(t, run.RunnerKindLocal)
		f.repo.refuseTo = run.StageStateAwaitingApproval
		refusal := trainCapabilityAbsentRefusal(t, promptRequest(t, f.s, f.runID, f.impl.ID, f.priv, ""))
		f.repo.refuseTo = ""
		if refusal.Details["settled"] != false {
			t.Errorf("settled = %v, want false", refusal.Details["settled"])
		}
		if got := f.stageState(t, f.impl.ID); got != run.StageStateFailed {
			t.Errorf("implement state = %q, want failed", got)
		}
		if got := f.runRow(t).State; got != run.StateFailed {
			t.Errorf("run state = %q, want failed (Advance keeps the failure path in force)", got)
		}
	})
	t.Run("no live trigger", func(t *testing.T) {
		f := newMCVFixture(t, mcvUndelegatedSpecYAML)
		f.impl.State = run.StageStateDispatched
		if f.s.refuseTrainCandidatePassToIncapableRunner(t.Context(), f.runID, f.impl.ID) {
			t.Error("settled = true, want false with no live trigger")
		}
		if n := len(mcvVerdictRows(f.au)); n != 0 || f.impl.State != run.StageStateDispatched {
			t.Errorf("rows = %d, state = %q; want none and dispatched", n, f.impl.State)
		}
	})
}

// shipPRRequestWithCapabilities is shipPRRequest plus the runner capability
// header carrying caps verbatim ("" sends no header).
func shipPRRequestWithCapabilities(t *testing.T, f *mcvShipFixture, body []byte, caps string) (*httptest.ResponseRecorder, pullRequestMergeCandidateResponse) {
	t.Helper()
	url := fmt.Sprintf("/v0/runs/%s/pull-request?stage_id=%s", f.runID, f.impl.ID)
	req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Fishhawk-Signature", hex.EncodeToString(ed25519.Sign(f.priv, signing.ComputeMessage(body))))
	if caps != "" {
		req.Header.Set(runnerCapabilitiesHeader, caps)
	}
	w := httptest.NewRecorder()
	f.s.Handler().ServeHTTP(w, req)
	var resp pullRequestMergeCandidateResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	return w, resp
}

// startTrainRunning starts a real train pass for mcvHead and moves the
// re-opened implement stage to running.
func (f *mcvShipFixture) startTrainRunning(t *testing.T) {
	t.Helper()
	if _, refusal := f.begin(trainParams(mcvHead, mcvCandidateID)); refusal != nil {
		t.Fatal(refusal.Reason)
	}
	f.repo.mu.Lock()
	f.impl.State = run.StageStateRunning
	f.repo.mu.Unlock()
}

// mcvTrainReportBody is mcvReportBody plus the train anchor keys, each sent
// only when set, as the runner's omitempty tags marshal them.
func mcvTrainReportBody(head, result, reason, tail, candidateID, diffBase string) []byte {
	body := map[string]any{
		"outcome": outcomeMergeCandidateVerified, "branch": mcvBranch, "head_sha": head,
		"merge_candidate_result": result, "merge_candidate_reason": reason,
		"merge_candidate_output_tail": tail,
	}
	if candidateID != "" {
		body["merge_candidate_candidate_id"] = candidateID
	}
	if diffBase != "" {
		body["merge_candidate_diff_base_sha"] = diffBase
	}
	b, _ := json.Marshal(body)
	return b
}

// TestMergeCandidateTrainReport_GoldenRecordsAnchoredVerdict is the backend
// half of the report crossing: the runner's exact train report bytes, shipped
// through the real pull-request handler with the train-capable header, record
// one passed row carrying both anchors and runner_train_capability present.
func TestMergeCandidateTrainReport_GoldenRecordsAnchoredVerdict(t *testing.T) {
	f := newMCVShipFixture(t, mcvUndelegatedSpecYAML)
	f.startTrainRunning(t)
	w, resp := shipPRRequestWithCapabilities(t, f, trainWireGolden(t, "merge_candidate_train_report.json"), trainRunnerCapabilities)
	if w.Code != http.StatusOK || resp.Result != mergeCandidateResultPassed {
		t.Fatalf("status = %d, response = %+v, want 200 passed:\n%s", w.Code, resp, w.Body.String())
	}
	rows := mcvVerdictRows(f.au)
	if len(rows) != 1 || rows[0].Result != mergeCandidateResultPassed || rows[0].HeadSHA != mcvHead ||
		rows[0].CandidateID != mcvCandidateID || rows[0].DiffBaseSHA != mcvDiffBase ||
		rows[0].RunnerTrainCapability != mergeCandidateTrainCapabilityPresent {
		t.Fatalf("merge_candidate_verified rows = %+v, want one passed row with both anchors and capability present", rows)
	}
	if got := f.stageState(t, f.impl.ID); got != run.StageStateAwaitingApproval {
		t.Errorf("implement state = %q, want awaiting_approval (restored)", got)
	}
}

// TestMergeCandidateTrainReport_AnchorRefusals is control 12: every report is
// result passed AT the trigger's expected head, so only the anchor check can
// downgrade it; the READ-BACK row is not_executed and no passed verdict binds.
func TestMergeCandidateTrainReport_AnchorRefusals(t *testing.T) {
	const otherBase = "4444444444444444444444444444444444444444"
	cases := map[string]struct {
		depthOne         bool
		candidate, base  string
		wantReasonPrefix string
	}{
		"missing candidate_id":         {false, "", mcvDiffBase, mergeCandidateReasonTrainAnchorMissing},
		"missing diff_base_sha":        {false, mcvCandidateID, "", mergeCandidateReasonTrainAnchorMissing},
		"missing both":                 {false, "", "", mergeCandidateReasonTrainAnchorMissing},
		"mismatched candidate_id":      {false, mcvOtherCandidateID, mcvDiffBase, mergeCandidateReasonTrainAnchorMismatch},
		"mismatched diff_base_sha":     {false, mcvCandidateID, otherBase, mergeCandidateReasonTrainAnchorMismatch},
		"anchors on a depth-1 pass":    {true, mcvCandidateID, mcvDiffBase, mergeCandidateReasonTrainAnchorMismatch},
		"candidate on a depth-1 pass":  {true, mcvCandidateID, "", mergeCandidateReasonTrainAnchorMismatch},
		"diff base on a depth-1 pass ": {true, "", mcvDiffBase, mergeCandidateReasonTrainAnchorMismatch},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newMCVShipFixture(t, mcvUndelegatedSpecYAML)
			if tc.depthOne {
				f.startRunning(t, mcvHead)
			} else {
				f.startTrainRunning(t)
			}
			w, _ := shipPRRequestWithCapabilities(t, f,
				mcvTrainReportBody(mcvHead, mergeCandidateResultPassed, "", "ok", tc.candidate, tc.base), trainRunnerCapabilities)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
			}
			rows := mcvVerdictRows(f.au)
			if len(rows) != 1 || rows[0].Result != mergeCandidateResultNotExecuted ||
				!strings.HasPrefix(rows[0].Reason, tc.wantReasonPrefix+":") {
				t.Fatalf("rows = %+v, want one not_executed %s row", rows, tc.wantReasonPrefix)
			}
			v, err := f.s.newestMergeCandidateVerdict(t.Context(), f.runID, mcvHead)
			if err != nil || v == nil || v.Result == mergeCandidateResultPassed {
				t.Errorf("newest verdict = %+v, %v; want a non-passed verdict", v, err)
			}
		})
	}
	t.Run("matching anchors bind the verdict", func(t *testing.T) {
		f := newMCVShipFixture(t, mcvUndelegatedSpecYAML)
		f.startTrainRunning(t)
		shipPRRequestWithCapabilities(t, f,
			mcvTrainReportBody(mcvHead, mergeCandidateResultPassed, "", "ok", mcvCandidateID, mcvDiffBase), trainRunnerCapabilities)
		if rows := mcvVerdictRows(f.au); len(rows) != 1 || rows[0].Result != mergeCandidateResultPassed {
			t.Fatalf("rows = %+v, want one passed row", rows)
		}
	})
}

// TestMergeCandidateTrainReport_FailedVerdictRoutesNoFixup is control 13:
// under a fix-up-DELEGATING workflow, a failed depth-1 report routes one fix-up
// (the contrast), while a failed train report routes none.
func TestMergeCandidateTrainReport_FailedVerdictRoutesNoFixup(t *testing.T) {
	t.Run("depth-1 contrast routes one", func(t *testing.T) {
		f := newMCVShipFixture(t, mcvDelegatedV0SpecYAML)
		f.startRunning(t, mcvHead)
		_, resp := shipPRRequestWithCapabilities(t, f, mcvReportBody(mcvHead, mergeCandidateResultFailed, "verify_failed", "red"), trainRunnerCapabilities)
		if n := len(auditEntries(f.au, CategoryStageFixupTriggered)); n != 1 || !resp.FixupRouted {
			t.Fatalf("stage_fixup_triggered rows = %d (routed %v), want 1: the fixture must route a depth-1 red", n, resp.FixupRouted)
		}
	})
	t.Run("train routes none", func(t *testing.T) {
		f := newMCVShipFixture(t, mcvDelegatedV0SpecYAML)
		f.startTrainRunning(t)
		w, resp := shipPRRequestWithCapabilities(t, f,
			mcvTrainReportBody(mcvHead, mergeCandidateResultFailed, "verify_failed", "red", mcvCandidateID, mcvDiffBase), trainRunnerCapabilities)
		if w.Code != http.StatusOK || resp.Result != mergeCandidateResultFailed || resp.FixupRouted {
			t.Fatalf("status = %d, response = %+v, want 200 failed with no routed fix-up", w.Code, resp)
		}
		if n := len(auditEntries(f.au, CategoryStageFixupTriggered)); n != 0 {
			t.Errorf("stage_fixup_triggered rows = %d, want 0 (a train red is held for #5648)", n)
		}
		if got := f.stageState(t, f.impl.ID); got != run.StageStateAwaitingApproval {
			t.Errorf("implement state = %q, want awaiting_approval (restored, not re-opened for a fix-up)", got)
		}
	})
}

// startConflictResolutionTrainPass is startConflictResolutionVerifyPass for a
// TRAIN trigger at crMergeSHA, appended by construction.
func startConflictResolutionTrainPass(sd *crSeed) {
	sd.impl.State = run.StageStateRunning
	raw, _ := json.Marshal(mergeCandidateVerifyTrigger{
		Branch: mcvBranch, BaseRef: rebaseBaseRef, ExpectedHeadSHA: crMergeSHA,
		Cause: mergeCandidateCauseTrainCandidate, VerifyCommand: mcvCommand,
		PriorState: string(run.StageStateSucceeded), CandidateID: mcvCandidateID, DiffBaseSHA: mcvDiffBase,
	})
	stageID := sd.impl.ID
	sd.au.mu.Lock()
	defer sd.au.mu.Unlock()
	sd.au.appended = append(sd.au.appended, audit.ChainAppendParams{
		RunID: sd.runID, StageID: &stageID,
		Category: CategoryStageMergeCandidateVerifyTriggered, Payload: raw,
	})
}

// TestMergeCandidateTrainReport_PassedVerdictPublishesNoCheck is approval
// condition 4: in the fixture where a PASSED depth-1 pass posts exactly one
// fishhawk_audit_complete check at the verified head
// (TestConflictResolutionPushed_VerifyPassedPostsAuditCheckAtMergeHead), a
// PASSED train report posts no check run and routes no fix-up.
func TestMergeCandidateTrainReport_PassedVerdictPublishesNoCheck(t *testing.T) {
	sd := seedConflictResolutionE2E(t)
	sd.au.stampSequence = true
	shipConflictResolutionPushed(t, sd)
	startConflictResolutionTrainPass(sd)
	if heads := checkRunHeads(sd.creator); len(heads) != 0 {
		t.Fatalf("check runs before the train ship = %v, want none", heads)
	}
	_, resp := shipMergeCandidateReport(t, sd,
		mcvTrainReportBody(crMergeSHA, mergeCandidateResultPassed, "", "ok", mcvCandidateID, mcvDiffBase))
	if resp.Result != mergeCandidateResultPassed || resp.FixupRouted {
		t.Fatalf("response = %+v, want a passed train verdict with no routed fix-up", resp)
	}
	if heads := checkRunHeads(sd.creator); len(heads) != 0 {
		t.Errorf("a passed train report posted check runs at %v, want none (#5648 acts on train verdicts)", heads)
	}
	if n := len(auditEntries(sd.au, CategoryStageFixupTriggered)); n != 0 {
		t.Errorf("stage_fixup_triggered rows = %d, want 0", n)
	}
	if got := sd.impl.State; got != run.StageStateSucceeded {
		t.Errorf("implement stage = %s, want succeeded (the trigger's prior state)", got)
	}
}

// verdictRowKeys returns the sorted key set of every merge_candidate_verified row.
func verdictRowKeys(t *testing.T, au *auditFake) [][]string {
	t.Helper()
	var out [][]string
	for _, row := range auditEntries(au, CategoryMergeCandidateVerified) {
		var m map[string]any
		if err := json.Unmarshal(row.Payload, &m); err != nil {
			t.Fatal(err)
		}
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out = append(out, keys)
	}
	return out
}

// TestMergeCandidateReport_CapablePassStampsPresent is control 14: a depth-1
// report shipped with the train-capable header records runner_train_capability
// present; the same report without the header records no such key.
func TestMergeCandidateReport_CapablePassStampsPresent(t *testing.T) {
	for name, tc := range map[string]struct {
		caps      string
		wantStamp string
	}{
		"train-capable header": {trainRunnerCapabilities, mergeCandidateTrainCapabilityPresent},
		"pre-train header":     {reviewObligationRunnerCapabilities, ""},
		"no header":            {"", ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMCVShipFixture(t, mcvUndelegatedSpecYAML)
			f.startRunning(t, mcvHead)
			if w, _ := shipPRRequestWithCapabilities(t, f, mcvReportBody(mcvHead, mergeCandidateResultPassed, "", "ok"), tc.caps); w.Code != http.StatusOK {
				t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
			}
			rows := mcvVerdictRows(f.au)
			if len(rows) != 1 || rows[0].Result != mergeCandidateResultPassed || rows[0].RunnerTrainCapability != tc.wantStamp {
				t.Fatalf("rows = %+v, want one passed row with runner_train_capability %q", rows, tc.wantStamp)
			}
			keys := verdictRowKeys(t, f.au)[0]
			has := false
			for _, k := range keys {
				has = has || k == "runner_train_capability"
				if k == "candidate_id" || k == "diff_base_sha" {
					t.Errorf("depth-1 row carries train anchor key %q", k)
				}
			}
			if has != (tc.wantStamp != "") {
				t.Errorf("row keys = %v, runner_train_capability present = %v, want %v", keys, has, tc.wantStamp != "")
			}
		})
	}
}

// TestPromptRender_TrainPassServesAnchorsUngated: the /prompt-render preview
// echoes the same train keys as the golden, carries no capability gate, and
// never settles the pass (the trigger stays live).
func TestPromptRender_TrainPassServesAnchorsUngated(t *testing.T) {
	var golden map[string]any
	if err := json.Unmarshal(trainWireGolden(t, "merge_candidate_train_prompt.json"), &golden); err != nil {
		t.Fatal(err)
	}
	f, _ := newMCVTrainPromptFixture(t, run.RunnerKindLocal)
	w := promptRenderRequest(t, f.s, f.impl.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if got := servedMergeCandidateKeys(t, w.Body.Bytes()); !reflect.DeepEqual(got, golden) {
		t.Errorf("preview merge_candidate_verify* keys = %v\nwant %v", got, golden)
	}
	if n := len(mcvVerdictRows(f.au)); n != 0 {
		t.Errorf("merge_candidate_verified rows = %d, want 0 (the preview never settles)", n)
	}
	if live := f.s.resolveMergeCandidateVerifyTrigger(t.Context(), f.runID, f.impl.ID); live == nil || live.CandidateID != mcvCandidateID {
		t.Errorf("live trigger = %+v, want still live after the preview", live)
	}
}
