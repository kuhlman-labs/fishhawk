package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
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
			// A train row is read only on its own three-part key (#5648); the
			// depth-1 reader is fenced from it.
			v, err := f.s.newestMergeCandidateVerdict(t.Context(), f.runID, mcvHead)
			if !tc.depthOne {
				if err != nil || v != nil {
					t.Errorf("depth-1 newest verdict = %+v, %v; want none (train rows are fenced)", v, err)
				}
				v, err = f.s.newestTrainCandidateVerdict(t.Context(), f.runID, mcvHead, mcvCandidateID, mcvDiffBase)
			}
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

// --- #5648 slice 0b: the verify path -----------------------------------------

// trainTriggerRowsFor counts the trigger rows naming candidateID.
func trainTriggerRowsFor(t *testing.T, au *auditFake, candidateID string) int {
	t.Helper()
	n := 0
	for _, row := range mcvTriggerRows(au) {
		if decodeTrigger(t, row.Payload).CandidateID == candidateID {
			n++
		}
	}
	return n
}

// notExecutedRows counts the not_executed verdict rows.
func notExecutedRows(au *auditFake) int {
	n := 0
	for _, p := range mcvVerdictRows(au) {
		if p.Result == mergeCandidateResultNotExecuted {
			n++
		}
	}
	return n
}

// TestBeginMergeCandidateVerifyPass_ConcurrentTrainStartsOneTrigger is S2's
// server half: two concurrent train starts for one candidate. The seam parks
// the FIRST start after its live-trigger read until the second has also read
// (or 500 ms elapse). With the fence the second start cannot read inside the
// first's interval, so exactly one trigger, one re-open and no not_executed
// row land. Without it both read no live trigger, both append, and the
// loser's re-open refusal settles the winner's trigger reopen_failed.
func TestBeginMergeCandidateVerifyPass_ConcurrentTrainStartsOneTrigger(t *testing.T) {
	f := newMCVFixture(t, mcvUndelegatedSpecYAML)
	var mu sync.Mutex
	reads := 0
	second := make(chan struct{})
	trainStartAfterLiveRead = func() {
		mu.Lock()
		reads++
		n := reads
		mu.Unlock()
		if n == 1 {
			select {
			case <-second:
			case <-time.After(500 * time.Millisecond):
			}
			return
		}
		if n == 2 {
			close(second)
		}
	}
	t.Cleanup(func() { trainStartAfterLiveRead = nil })
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = f.s.beginMergeCandidateVerifyPass(context.Background(), f.runID, trainParams(mcvHead, mcvCandidateID), mcvOperator())
		}()
		time.Sleep(20 * time.Millisecond)
	}
	wg.Wait()
	if n := trainTriggerRowsFor(t, f.au, mcvCandidateID); n != 1 {
		t.Errorf("train trigger rows for the candidate = %d, want exactly 1", n)
	}
	if n := notExecutedRows(f.au); n != 0 {
		t.Errorf("not_executed rows = %d, want 0 (no reopen_failed settle consumed the winner's trigger)", n)
	}
	if live, err := f.s.liveMergeCandidateTrigger(context.Background(), f.runID, f.impl.ID); err != nil || live == nil || live.payload.CandidateID != mcvCandidateID {
		t.Errorf("live trigger = %+v err = %v, want the candidate's pass live", live, err)
	}
	if got := f.stageState(t); got != run.StageStatePending {
		t.Errorf("implement state = %q, want pending (re-opened once)", got)
	}
}

// stageState reads the implement stage's state under the repo lock.
func (f *mcvFixture) stageState(t *testing.T) run.StageState {
	t.Helper()
	f.repo.mu.Lock()
	defer f.repo.mu.Unlock()
	return f.impl.State
}

// TestBeginMergeCandidateVerifyPass_TrainStartFenceBusyTransient: a train
// start whose implement stage fence is held answers Transient and writes
// nothing. Mutation: fall through on a busy fence -> a trigger row appears.
func TestBeginMergeCandidateVerifyPass_TrainStartFenceBusyTransient(t *testing.T) {
	f := newMCVFixture(t, mcvUndelegatedSpecYAML)
	_, unlock, ok := f.s.tryHoldStageAdmission(context.Background(), f.impl.ID, time.Second)
	if !ok {
		t.Fatal("fence not acquired")
	}
	defer unlock()
	start, refusal := f.begin(trainParams(mcvHead, mcvCandidateID))
	if start != nil || refusal == nil || !refusal.Transient || !strings.Contains(refusal.Reason, "admission fence is busy") {
		t.Fatalf("start=%+v refusal=%+v, want the Transient busy-fence refusal", start, refusal)
	}
	if n := len(mcvTriggerRows(f.au)); n != 0 {
		t.Errorf("trigger rows = %d, want 0 (nothing written)", n)
	}
	if got := f.stageState(t); got != run.StageStateAwaitingApproval {
		t.Errorf("implement state = %q, want awaiting_approval (untouched)", got)
	}
}

// TestBeginMergeCandidateVerifyPass_TrainVerdictKeyedOnCandidate: a train
// start reuses only a verdict on its own three-part key (ADR-150 D3).
func TestBeginMergeCandidateVerifyPass_TrainVerdictKeyedOnCandidate(t *testing.T) {
	const otherBase = "4444444444444444444444444444444444444444"
	passed := func(candidate, diffBase string) mergeCandidateVerifiedPayload {
		return mergeCandidateVerifiedPayload{HeadSHA: mcvHead, Cause: mergeCandidateCauseTrainCandidate,
			VerifyCommand: mcvCommand, Result: mergeCandidateResultPassed, OutputUntrusted: true,
			CandidateID: candidate, DiffBaseSHA: diffBase}
	}
	t.Run("another candidate or diff base is never reused", func(t *testing.T) {
		f := newMCVFixture(t, mcvUndelegatedSpecYAML)
		id := f.impl.ID
		f.appendRow(&id, CategoryMergeCandidateVerified, passed(mcvCandidateID, mcvDiffBase))
		f.appendRow(&id, CategoryMergeCandidateVerified, passed(mcvOtherCandidateID, otherBase))
		start, refusal := f.begin(trainParams(mcvHead, mcvOtherCandidateID))
		if refusal != nil || start == nil || start.State != mergeCandidateStateInFlight || !start.Triggered {
			t.Fatalf("start=%+v refusal=%+v, want a fresh pass (no verdict on the key (C, B, original diff base))", start, refusal)
		}
	})
	t.Run("the identical key is reused", func(t *testing.T) {
		f := newMCVFixture(t, mcvUndelegatedSpecYAML)
		id := f.impl.ID
		f.appendRow(&id, CategoryMergeCandidateVerified, passed(mcvCandidateID, mcvDiffBase))
		start, refusal := f.begin(trainParams(mcvHead, mcvCandidateID))
		if refusal != nil || start == nil || start.State != mergeCandidateStatePassed || start.Triggered {
			t.Fatalf("start=%+v refusal=%+v, want the recorded passed verdict", start, refusal)
		}
	})
	t.Run("a depth-1 start never reads a train verdict", func(t *testing.T) {
		f := newMCVFixture(t, mcvUndelegatedSpecYAML)
		id := f.impl.ID
		f.appendRow(&id, CategoryMergeCandidateVerified, passed(mcvCandidateID, mcvDiffBase))
		start, refusal := f.start(t, mcvHead, mergeCandidateCauseBaseAdvance, mcvOperator())
		if refusal != nil || start == nil || !start.Triggered {
			t.Fatalf("start=%+v refusal=%+v, want a fresh depth-1 pass (the train row is fenced)", start, refusal)
		}
	})
	t.Run("a live pass for another diff base is not in_flight", func(t *testing.T) {
		f := newMCVFixture(t, mcvUndelegatedSpecYAML)
		id := f.impl.ID
		tr := trainTrigger(mcvHead, mcvCandidateID)
		tr.DiffBaseSHA = otherBase
		f.appendRow(&id, CategoryStageMergeCandidateVerifyTriggered, tr)
		f.impl.State = run.StageStatePending
		start, refusal := f.begin(trainParams(mcvHead, mcvCandidateID))
		if start != nil && start.State == mergeCandidateStateInFlight {
			t.Fatalf("start = %+v: a live pass on another diff base answered in_flight", start)
		}
		if refusal == nil {
			t.Fatal("refusal = nil, want the prior-state refusal")
		}
	})
}

// seedPendingTrainPass seeds a live train trigger on a re-opened stage in state.
func (f *mcvFixture) seedPendingTrainPass(state run.StageState) {
	id := f.impl.ID
	f.appendRow(&id, CategoryStageMergeCandidateVerifyTriggered, trainTrigger(mcvOtherHead, mcvCandidateID))
	f.repo.mu.Lock()
	f.impl.State = state
	f.repo.mu.Unlock()
}

// TestBeginMergeCandidateVerifyPass_SupersedesUndispatchedTrainTrigger is R5:
// a depth-1 start against an UNDISPATCHED train pass settles it
// superseded_by_head_of_line and appends the depth-1 trigger. Mutation:
// delete the arm -> the non-transient "in state pending" refusal.
func TestBeginMergeCandidateVerifyPass_SupersedesUndispatchedTrainTrigger(t *testing.T) {
	for _, state := range []run.StageState{run.StageStatePending, run.StageStateAwaitingHostDispatch} {
		t.Run(string(state), func(t *testing.T) {
			f := newMCVFixture(t, mcvUndelegatedSpecYAML)
			f.seedPendingTrainPass(state)
			start, refusal := f.start(t, mcvHead, mergeCandidateCauseBaseAdvance, mcvOperator())
			if refusal != nil || start == nil || !start.Triggered {
				t.Fatalf("start=%+v refusal=%+v, want the depth-1 trigger appended", start, refusal)
			}
			rows := mcvVerdictRows(f.au)
			if len(rows) != 1 || rows[0].Result != mergeCandidateResultNotExecuted || rows[0].CandidateID != mcvCandidateID ||
				!strings.HasPrefix(rows[0].Reason, mergeCandidateReasonSupersededByHeadOfLine+":") {
				t.Fatalf("verdict rows = %+v, want the train trigger settled %s", rows, mergeCandidateReasonSupersededByHeadOfLine)
			}
			live, err := f.s.liveMergeCandidateTrigger(context.Background(), f.runID, f.impl.ID)
			if err != nil || live == nil || live.payload.isTrain() || live.payload.ExpectedHeadSHA != mcvHead {
				t.Errorf("live trigger = %+v err = %v, want the depth-1 trigger for the head", live, err)
			}
		})
	}
	t.Run("busy fence is Transient and writes nothing", func(t *testing.T) {
		f := newMCVFixture(t, mcvUndelegatedSpecYAML)
		f.seedPendingTrainPass(run.StageStatePending)
		_, unlock, ok := f.s.tryHoldStageAdmission(context.Background(), f.impl.ID, time.Second)
		if !ok {
			t.Fatal("fence not acquired")
		}
		defer unlock()
		before := len(mcvTriggerRows(f.au))
		start, refusal := f.start(t, mcvHead, mergeCandidateCauseBaseAdvance, mcvOperator())
		if start != nil || refusal == nil || !refusal.Transient {
			t.Fatalf("start=%+v refusal=%+v, want Transient", start, refusal)
		}
		if n := len(mcvTriggerRows(f.au)); n != before || len(mcvVerdictRows(f.au)) != 0 {
			t.Errorf("trigger rows = %d (want %d), verdict rows = %d (want 0)", n, before, len(mcvVerdictRows(f.au)))
		}
	})
	// An unfinished settle (the not_executed record append fails) is a
	// Transient refusal naming the step and its error, and starts no depth-1
	// pass. Mutation: ignore the settle step -> a depth-1 trigger appended.
	t.Run("unfinished settle is Transient and starts no depth-1 pass", func(t *testing.T) {
		f := newMCVFixture(t, mcvUndelegatedSpecYAML)
		f.seedPendingTrainPass(run.StageStatePending)
		f.au.appendErrCategory = CategoryMergeCandidateVerified
		before := len(mcvTriggerRows(f.au))
		start, refusal := f.start(t, mcvHead, mergeCandidateCauseBaseAdvance, mcvOperator())
		if start != nil || refusal == nil || !refusal.Transient {
			t.Fatalf("start=%+v refusal=%+v, want Transient", start, refusal)
		}
		for _, want := range []string{mcvCandidateID, "record_failed: ", "no depth-1 pass was started for " + mcvHead} {
			if !strings.Contains(refusal.Reason, want) {
				t.Errorf("refusal reason = %q, want it to carry %q", refusal.Reason, want)
			}
		}
		if n := len(mcvTriggerRows(f.au)); n != before || len(mcvVerdictRows(f.au)) != 0 {
			t.Errorf("trigger rows = %d (want %d), verdict rows = %d (want 0)", n, before, len(mcvVerdictRows(f.au)))
		}
		if got := f.stageState(t); got != run.StageStatePending {
			t.Errorf("implement state = %q, want pending (untouched)", got)
		}
	})
}

// TestBeginMergeCandidateVerifyPass_TransientOnRunningTrainTrigger is R5's
// other arm: a dispatched or running train pass makes a depth-1 start
// Transient (the admission un-admits to held), never pass_not_startable.
// Mutation: delete the arm -> Transient false.
func TestBeginMergeCandidateVerifyPass_TransientOnRunningTrainTrigger(t *testing.T) {
	for _, state := range []run.StageState{run.StageStateDispatched, run.StageStateRunning} {
		t.Run(string(state), func(t *testing.T) {
			f := newMCVFixture(t, mcvUndelegatedSpecYAML)
			f.seedPendingTrainPass(state)
			before := len(mcvTriggerRows(f.au))
			start, refusal := f.start(t, mcvHead, mergeCandidateCauseBaseAdvance, mcvOperator())
			if start != nil || refusal == nil || !refusal.Transient {
				t.Fatalf("start=%+v refusal=%+v, want a Transient refusal", start, refusal)
			}
			if n := len(mcvTriggerRows(f.au)); n != before || len(mcvVerdictRows(f.au)) != 0 {
				t.Errorf("rows written: triggers %d (want %d), verdicts %d (want 0)", n, before, len(mcvVerdictRows(f.au)))
			}
			if got := f.stageState(t); got != state {
				t.Errorf("implement state = %q, want %q (untouched)", got, state)
			}
		})
	}
}

// trainCapSpy is a TrainStore spy for the R2 guard: only the three methods
// the guard and the record call are implemented.
type trainCapSpy struct {
	mergequeue.Store
	mergequeue.TrainStore
	trainFound bool
	stored     *mergequeue.CapabilityReading
	recorded   []mergequeue.TrainCapability
	reads      int
	trainErr   error // returned by Train
	recordErr  error // returned by RecordCapabilityOutcome (after recording)
}

func (s *trainCapSpy) Train(context.Context, mergequeue.Base) (mergequeue.Train, bool, error) {
	s.reads++
	return mergequeue.Train{}, s.trainFound, s.trainErr
}

func (s *trainCapSpy) CapabilityOutcome(context.Context, string, string) (mergequeue.CapabilityReading, bool, error) {
	s.reads++
	if s.stored == nil {
		return mergequeue.CapabilityReading{}, false, nil
	}
	return *s.stored, true, nil
}

func (s *trainCapSpy) RecordCapabilityOutcome(_ context.Context, _ mergequeue.Base, o mergequeue.TrainCapability) (bool, error) {
	s.recorded = append(s.recorded, o)
	return s.recordErr == nil, s.recordErr
}

// trainCapGetRunErrRepo fails GetRun while every other method reads through.
type trainCapGetRunErrRepo struct{ run.Repository }

func (trainCapGetRunErrRepo) GetRun(context.Context, uuid.UUID) (*run.Run, error) {
	return nil, errors.New("injected run read failure")
}

// TestMergeCandidateTrain_DepthOneCapabilityWritesNoTrainRow is R2: a depth-1
// repository's capability-advertising pass records nothing (no
// merge_queue_trains row); the guard's three arms each admit the record.
// Mutation: drop the guard -> one record on the depth-1 arm.
func TestMergeCandidateTrain_DepthOneCapabilityWritesNoTrainRow(t *testing.T) {
	depthOne := trainTrigger(mcvHead, "")
	depthOne.Cause, depthOne.DiffBaseSHA = mergeCandidateCauseBaseAdvance, ""
	t.Run("depth-1 spec, no train row, no stored absent: nothing recorded", func(t *testing.T) {
		f := newMCVFixture(t, mcvUndelegatedSpecYAML)
		spy := &trainCapSpy{stored: &mergequeue.CapabilityReading{Outcome: mergequeue.CapabilityPresent}}
		f.s.cfg.MergeQueue = spy
		f.s.recordTrainCapabilityOutcome(context.Background(), f.runID, depthOne, mergeCandidateResultPassed, "", mergeCandidateTrainCapabilityPresent)
		if len(spy.recorded) != 0 {
			t.Fatalf("recorded = %v, want none (a depth-1 repository creates no train row)", spy.recorded)
		}
	})
	t.Run("an existing train row admits the record", func(t *testing.T) {
		f := newMCVFixture(t, mcvUndelegatedSpecYAML)
		spy := &trainCapSpy{trainFound: true}
		f.s.cfg.MergeQueue = spy
		f.s.recordTrainCapabilityOutcome(context.Background(), f.runID, depthOne, mergeCandidateResultPassed, "", mergeCandidateTrainCapabilityPresent)
		if !reflect.DeepEqual(spy.recorded, []mergequeue.TrainCapability{mergequeue.CapabilityPresent}) {
			t.Fatalf("recorded = %v, want [present]", spy.recorded)
		}
	})
	t.Run("a stored absent outcome admits a present record", func(t *testing.T) {
		f := newMCVFixture(t, mcvUndelegatedSpecYAML)
		spy := &trainCapSpy{stored: &mergequeue.CapabilityReading{Outcome: mergequeue.CapabilityAbsent}}
		f.s.cfg.MergeQueue = spy
		f.s.recordTrainCapabilityOutcome(context.Background(), f.runID, depthOne, mergeCandidateResultFailed, "", mergeCandidateTrainCapabilityPresent)
		if !reflect.DeepEqual(spy.recorded, []mergequeue.TrainCapability{mergequeue.CapabilityPresent}) {
			t.Fatalf("recorded = %v, want [present]", spy.recorded)
		}
	})
	// Best effort: a run read, train read or record error is WARN-logged and
	// swallowed. Mutation: drop a branch's return -> a nil dereference, or
	// a record after a failed read.
	t.Run("read and record errors are logged and swallowed", func(t *testing.T) {
		for name, c := range map[string]struct {
			runErr    bool
			spy       *trainCapSpy
			wantLog   string
			wantCount int
		}{
			"run read fails":     {runErr: true, spy: &trainCapSpy{trainFound: true}, wantLog: "reading the run failed"},
			"train read fails":   {spy: &trainCapSpy{trainErr: errors.New("injected train read failure")}, wantLog: "reading the train state failed"},
			"record write fails": {spy: &trainCapSpy{trainFound: true, recordErr: errors.New("injected record failure")}, wantLog: "recording the capability outcome failed", wantCount: 1},
		} {
			t.Run(name, func(t *testing.T) {
				f := newMCVFixture(t, mcvUndelegatedSpecYAML)
				f.s.cfg.MergeQueue = c.spy
				if c.runErr {
					f.s.cfg.RunRepo = trainCapGetRunErrRepo{f.repo}
				}
				logs := f.captureLogs()
				f.s.recordTrainCapabilityOutcome(context.Background(), f.runID, depthOne, mergeCandidateResultPassed, "", mergeCandidateTrainCapabilityPresent)
				if len(c.spy.recorded) != c.wantCount {
					t.Errorf("recorded = %v, want %d record(s)", c.spy.recorded, c.wantCount)
				}
				if !strings.Contains(logs.String(), "level=WARN") || !strings.Contains(logs.String(), c.wantLog) ||
					!strings.Contains(logs.String(), "the capability outcome was not recorded") {
					t.Errorf("log = %q, want a WARN naming %q", logs.String(), c.wantLog)
				}
			})
		}
	})
	t.Run("a declared depth above 1 admits the record without a store read", func(t *testing.T) {
		spy := &trainCapSpy{}
		ok, err := trainCapabilityRecordMatters(context.Background(), spy, &run.Run{WorkflowSpec: []byte(depthSpec3)},
			mergequeue.Base{Repo: "x/y", BaseRef: mcvBaseRef})
		if err != nil || !ok || spy.reads != 0 {
			t.Fatalf("matters = %v err = %v reads = %d, want true from the spec alone", ok, err, spy.reads)
		}
	})
}

// TestMergeCandidateTrain_CapabilityAbsentStoredClampsDepth is R2's absent
// half: a train pass refused to an incapable runner, or a train not_executed
// naming the capability, records absent (so ADR-150 D1 clamps the base); a
// not_executed pass advertising present records nothing (it proves nothing).
// Mutation: delete the record call -> nothing recorded.
func TestMergeCandidateTrain_CapabilityAbsentStoredClampsDepth(t *testing.T) {
	train := trainTrigger(mcvHead, mcvCandidateID)
	cases := map[string]struct {
		result, reason, capability string
		want                       []mergequeue.TrainCapability
	}{
		"refused row stamped absent": {mergeCandidateResultNotExecuted, "capability_absent: x", mergeCandidateTrainCapabilityAbsent,
			[]mergequeue.TrainCapability{mergequeue.CapabilityAbsent}},
		"runner_capability_missing reason": {mergeCandidateResultNotExecuted, mergeCandidateReasonRunnerCapabilityMissing + ": x", "",
			[]mergequeue.TrainCapability{mergequeue.CapabilityAbsent}},
		"executed pass advertising present": {mergeCandidateResultPassed, "", mergeCandidateTrainCapabilityPresent,
			[]mergequeue.TrainCapability{mergequeue.CapabilityPresent}},
		"not_executed advertising present records nothing": {mergeCandidateResultNotExecuted, "head_moved: x", mergeCandidateTrainCapabilityPresent, nil},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newMCVFixture(t, mcvUndelegatedSpecYAML)
			spy := &trainCapSpy{trainFound: true}
			f.s.cfg.MergeQueue = spy
			f.s.recordTrainCapabilityOutcome(context.Background(), f.runID, train, c.result, c.reason, c.capability)
			if !reflect.DeepEqual(spy.recorded, c.want) {
				t.Fatalf("recorded = %v, want %v", spy.recorded, c.want)
			}
		})
	}
	t.Run("through the report handler", func(t *testing.T) {
		f := newMCVShipFixture(t, mcvUndelegatedSpecYAML)
		f.startTrainRunning(t)
		spy := &trainCapSpy{trainFound: true}
		f.s.cfg.MergeQueue = spy
		launched := 0
		prev := trainVerdictPumpLaunch
		trainVerdictPumpLaunch = func(*Server, context.Context, mergequeue.Base) { launched++ }
		t.Cleanup(func() { trainVerdictPumpLaunch = prev })
		w, _ := shipPRRequestWithCapabilities(t, f,
			mcvTrainReportBody(mcvHead, mergeCandidateResultPassed, "", "ok", mcvCandidateID, mcvDiffBase), trainRunnerCapabilities)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
		}
		if !reflect.DeepEqual(spy.recorded, []mergequeue.TrainCapability{mergequeue.CapabilityPresent}) || launched != 1 {
			t.Fatalf("recorded = %v launched = %d, want [present] and one pump launch", spy.recorded, launched)
		}
	})
}

// activeForRunSpy counts the queue verdict hook's entry reads; it answers a
// LIVE entry anchored at the train trigger's expected head, so the hook would
// act on it if it ran.
type activeForRunSpy struct {
	mergequeue.Store
	mu    sync.Mutex
	calls int
}

func (s *activeForRunSpy) ActiveForRun(_ context.Context, runID uuid.UUID) (mergequeue.Status, bool, error) {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
	return mergequeue.Status{}, false, nil
}

// TestMergeCandidateTrainWire_VerdictHookSkipped: a train verdict never
// reaches mergeCandidateQueueOnVerdict (it keys only on the live entry's
// anchored head, so a train red would eject the live entry). Mutation: delete
// the skip -> the hook reads the run's entry.
func TestMergeCandidateTrainWire_VerdictHookSkipped(t *testing.T) {
	for _, result := range []string{mergeCandidateResultPassed, mergeCandidateResultFailed, mergeCandidateResultNotExecuted} {
		t.Run(result, func(t *testing.T) {
			f := newMCVShipFixture(t, mcvUndelegatedSpecYAML)
			f.startTrainRunning(t)
			spy := &activeForRunSpy{}
			f.s.cfg.MergeQueue = spy
			prev := trainVerdictPumpLaunch
			trainVerdictPumpLaunch = func(*Server, context.Context, mergequeue.Base) {}
			t.Cleanup(func() { trainVerdictPumpLaunch = prev })
			w, _ := shipPRRequestWithCapabilities(t, f,
				mcvTrainReportBody(mcvHead, result, "verify_failed", "out", mcvCandidateID, mcvDiffBase), trainRunnerCapabilities)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
			}
			if spy.calls != 0 {
				t.Errorf("verdict hook entry reads = %d, want 0 (a train verdict never reaches the queue verdict hook)", spy.calls)
			}
			if n := len(auditEntries(f.au, CategoryMergeQueueEjected)); n != 0 {
				t.Errorf("merge_queue_ejected rows = %d, want 0", n)
			}
		})
	}
	t.Run("depth-1 contrast reaches the hook", func(t *testing.T) {
		f := newMCVShipFixture(t, mcvUndelegatedSpecYAML)
		f.startRunning(t, mcvHead)
		spy := &activeForRunSpy{}
		f.s.cfg.MergeQueue = spy
		shipPRRequestWithCapabilities(t, f, mcvReportBody(mcvHead, mergeCandidateResultFailed, "verify_failed", "red"), "")
		if spy.calls != 1 {
			t.Fatalf("verdict hook entry reads = %d, want 1 (the fixture reaches the hook for a depth-1 verdict)", spy.calls)
		}
	})
}

// TestMergeCandidateTrainWire_PumpLaunchedAfterStageRestore is S3's handler
// half: the train pump is launched only after the implement stage is back at
// its gate, never while it is running (FixupStage refuses a running stage).
// Mutation: move the launch above settleMergeCandidateVerifyStage.
func TestMergeCandidateTrainWire_PumpLaunchedAfterStageRestore(t *testing.T) {
	f := newMCVShipFixture(t, mcvUndelegatedSpecYAML)
	f.startTrainRunning(t)
	var seen []run.StageState
	var bases []mergequeue.Base
	prev := trainVerdictPumpLaunch
	trainVerdictPumpLaunch = func(_ *Server, _ context.Context, b mergequeue.Base) {
		seen = append(seen, f.stageState(t, f.impl.ID))
		bases = append(bases, b)
	}
	t.Cleanup(func() { trainVerdictPumpLaunch = prev })
	w, _ := shipPRRequestWithCapabilities(t, f,
		mcvTrainReportBody(mcvHead, mergeCandidateResultFailed, "verify_failed", "red", mcvCandidateID, mcvDiffBase), trainRunnerCapabilities)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d:\n%s", w.Code, w.Body.String())
	}
	if len(seen) != 1 || seen[0] != run.StageStateAwaitingApproval {
		t.Fatalf("stage state at pump launch = %v, want exactly [awaiting_approval] (restored before the launch)", seen)
	}
	if bases[0].BaseRef != mcvBaseRef || bases[0].Repo != "x/y" {
		t.Errorf("pumped base = %+v, want the run's repo on the trigger's base ref", bases[0])
	}
	t.Run("a depth-1 verdict launches no train pump", func(t *testing.T) {
		g := newMCVShipFixture(t, mcvUndelegatedSpecYAML)
		g.startRunning(t, mcvHead)
		n := len(seen)
		shipPRRequestWithCapabilities(t, g, mcvReportBody(mcvHead, mergeCandidateResultPassed, "", "ok"), "")
		if len(seen) != n {
			t.Errorf("pump launches = %d, want %d", len(seen), n)
		}
	})
}
