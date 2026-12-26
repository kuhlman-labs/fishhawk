package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/concurrency"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// rerunSignalQueue is a test-local mergequeue.Store answering ListForBase from
// a fixed entry list (the occupied-base pre-check) and ActiveForRun with no
// entry (the run read's merge_candidate_queue block); nothing else is reached.
type rerunSignalQueue struct {
	mergequeue.Store
	entries []mergequeue.Entry
}

func (q *rerunSignalQueue) ListForBase(context.Context, mergequeue.Base) ([]mergequeue.Entry, error) {
	return q.entries, nil
}

func (q *rerunSignalQueue) ActiveForRun(context.Context, uuid.UUID) (mergequeue.Status, bool, error) {
	return mergequeue.Status{}, false, nil
}

// getRerunSignal drives the real GET /v0/runs/{run_id} handler and returns the
// decoded merge_candidate_rerun block (nil when the key is ABSENT) and the raw
// body.
func getRerunSignal(t *testing.T, sd *rebaseSeed) (*runMergeCandidateRerunPayload, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v0/runs/"+sd.runID.String(), nil)
	req.SetPathValue("run_id", sd.runID.String())
	w := httptest.NewRecorder()
	sd.s.handleGetRun(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET run status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var envelope struct {
		MergeCandidateRerun *runMergeCandidateRerunPayload `json:"merge_candidate_rerun"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode run response: %v", err)
	}
	return envelope.MergeCandidateRerun, w.Body.String()
}

// TestMergeCandidateRerunSignal (A1) pins the run read's advisory
// merge_candidate_rerun block through GET /v0/runs/{run_id}. Each absent
// subtest seeds ONLY its own disqualifier on a fixture that otherwise
// advertises, and each check's CF (delete it in mergeCandidateRerunSignalFor or
// the shared predicate) makes that subtest's block appear.
func TestMergeCandidateRerunSignal(t *testing.T) {
	for _, name := range []string{"parked_valid", "parked_after_round", "ordinary_parked", "preview_error", "head_written", "queued", "wrong_stage", "no_command", "invalid_spec", "wrong_branch", "child_read_error", "missing_pr", "bad_trigger"} {
		t.Run(name, func(t *testing.T) {
			sd := seedMCVRebase(t, upToDateRebaseStub())
			impl := crImplementStage(t, sd)
			var queued int64
			if name == "queued" {
				_, queued, _ = seedQueuedD6Fixup(t, sd, run.StageStatePending)
				sd.s.cfg.MergeQueue = &rerunSignalQueue{}
			} else {
				parkRebaseParent(t, sd, name != "ordinary_parked")
				if name == "wrong_branch" {
					sd.stub.headRef = "not-consolidated"
				}
				seedRebaseFanIn(sd, impl, rebaseNewHeadSHA, mergeCandidateResultFailed)
			}
			switch name {
			case "parked_after_round":
				seedMCVRow(sd, &impl.ID, "implement_review_started", map[string]any{"head_sha": rebasePriorHeadSHA})
			case "preview_error":
				sd.rr.stageErr = errors.New("preview failed")
			case "head_written":
				seedMCVRow(sd, nil, CategoryBranchRebased, map[string]any{"new_head_sha": rebasePriorHeadSHA})
			case "wrong_stage":
				sd.au.appended[chainLen(sd.au)-1].StageID = &sd.review.ID
			case "no_command":
				sd.rr.getRuns[sd.runID].WorkflowSpec = []byte(mcvNoVerifySpecYAML)
			case "invalid_spec":
				sd.rr.getRuns[sd.runID].WorkflowSpec = []byte("[")
			case "missing_pr":
				sd.review.State = run.StageStateAwaitingApproval
				sd.rr.getRuns[sd.runID].PullRequestURL = nil
			case "bad_trigger":
				sd.au.appended[chainLen(sd.au)-2].Payload = json.RawMessage("{}")
			case "child_read_error":
				sd.rr.listRunsErr = errors.New("child lookup failed")
			}
			// Prime the independent staleness cache so any new HTTP
			// request comes from the run signal itself.
			if _, err := sd.s.mergeCandidateStalenessFor(t.Context(), sd.rr.getRuns[sd.runID]); err != nil && name != "child_read_error" {
				t.Fatal(err)
			}
			sd.stub.hits.Store(0)
			before := chainLen(sd.au)
			got, _ := getRerunSignal(t, sd)
			if sd.stub.hits.Load() != 0 || chainLen(sd.au) != before {
				t.Fatalf("GET added %d forge requests or changed audit", sd.stub.hits.Load())
			}
			if (got != nil) != (name == "parked_valid" || name == "queued") {
				t.Fatalf("unexpected signal %+v"+rebaseDocHint, got)
			}
			if got != nil && (got.HeadSHA != rebaseNewHeadSHA || got.QueuedFixupSequence != queued || (queued > 0 && got.QueuedFixupStageID != impl.ID.String()) ||
				(queued == 0 && (got.Cause != mergeCandidateCauseFanIn || got.FailedSequence != int64(before)))) {
				t.Fatalf("wrong signal: %+v", got)
			}
		})
	}
	t.Run("present at the review gate", func(t *testing.T) {
		sd := seedMCVRebase(t, upToDateRebaseStub())
		_, _, fSeq := seedFailedRebaseHead(t, sd)
		got, _ := getRerunSignal(t, sd)
		if got == nil {
			t.Fatal("merge_candidate_rerun absent, want the gate block")
		}
		if got.HeadSHA != rebaseNewHeadSHA || got.Cause != mergeCandidateCauseBaseAdvance || got.FailedSequence != fSeq {
			t.Errorf("block = %+v, want head %s cause %s failed %d", got, rebaseNewHeadSHA, mergeCandidateCauseBaseAdvance, fSeq)
		}
		if got.QueuedFixupStageID != "" || got.QueuedFixupSequence != 0 {
			t.Errorf("queued_fixup_* = %q/%d at the gate, want omitted", got.QueuedFixupStageID, got.QueuedFixupSequence)
		}
		if !strings.Contains(got.Note, "rerun_failed_verify:true") {
			t.Errorf("note = %q, want the verb named", got.Note)
		}
	})

	for _, state := range []run.StageState{run.StageStateAwaitingHostDispatch, run.StageStatePending} {
		t.Run("present with a queued D6 fix-up at "+string(state), func(t *testing.T) {
			sd := seedMCVRebase(t, upToDateRebaseStub())
			impl, tSeq, fSeq := seedQueuedD6Fixup(t, sd, state)
			got, _ := getRerunSignal(t, sd)
			if got == nil {
				t.Fatal("merge_candidate_rerun absent, want the queued-fix-up block")
			}
			if got.QueuedFixupStageID != impl.ID.String() || got.QueuedFixupSequence != tSeq || got.FailedSequence != fSeq {
				t.Errorf("block = %+v, want queued stage %s seq %d, failed %d", got, impl.ID, tSeq, fSeq)
			}
			if !strings.Contains(got.Note, "IN PLACE") || !strings.Contains(got.Note, "refunds") {
				t.Errorf("note = %q, want the in-place supersession named", got.Note)
			}
		})
	}

	t.Run("present beside an already-up-to-date rebase row", func(t *testing.T) {
		// Negative control for the performed-merge filter: an already-up-to-date
		// branch_rebased writes no head.
		sd := seedMCVRebase(t, upToDateRebaseStub())
		seedFailedRebaseHead(t, sd)
		seedMCVRow(sd, nil, CategoryBranchRebased, map[string]any{"already_up_to_date": true})
		if got, _ := getRerunSignal(t, sd); got == nil {
			t.Fatal("merge_candidate_rerun absent after an already-up-to-date rebase, want present")
		}
	})

	t.Run("present when only this run is on the base", func(t *testing.T) {
		// Negative control for the occupied-base case: the queue routes the
		// cause and its only active entry is this run's own.
		sd := seedMCVRebase(t, upToDateRebaseStub())
		seedQueuedD6Fixup(t, sd, run.StageStateAwaitingHostDispatch)
		sd.s.cfg.MergeQueue = &rerunSignalQueue{entries: []mergequeue.Entry{{RunID: sd.runID, State: mergequeue.StateHeld}}}
		if got, _ := getRerunSignal(t, sd); got == nil {
			t.Fatal("merge_candidate_rerun absent with only this run on the base, want present")
		}
	})

	absent := []struct {
		name string
		seed func(t *testing.T, sd *rebaseSeed)
	}{
		{"no verdict", func(t *testing.T, sd *rebaseSeed) {}},
		{"newest verdict passed", func(t *testing.T, sd *rebaseSeed) {
			impl, tSeq, _ := seedFailedRebaseHead(t, sd)
			seedMCVRow(sd, &impl.ID, CategoryMergeCandidateVerified, mergeCandidateVerifiedPayload{
				HeadSHA: rebaseNewHeadSHA, Cause: mergeCandidateCauseBaseAdvance, VerifyCommand: mcvCommand,
				Result: mergeCandidateResultPassed, TriggerSequence: tSeq})
		}},
		{"verify trigger follows the failed row", func(t *testing.T, sd *rebaseSeed) {
			impl, _, _ := seedFailedRebaseHead(t, sd)
			seedMCVRow(sd, &impl.ID, CategoryStageMergeCandidateVerifyTriggered, mergeCandidateVerifyTrigger{
				Branch: rebaseBranchName, BaseRef: rebaseBaseRef, ExpectedHeadSHA: rebaseNewHeadSHA,
				Cause: mergeCandidateCauseBaseAdvance, VerifyCommand: mcvCommand})
		}},
		{"fixup_pushed follows", headWriter(CategoryFixupPushed)},
		{"conflict_resolution_pushed follows", headWriter(CategoryConflictResolutionPushed)},
		{"child_pushed follows", headWriter("child_pushed")},
		{"operator_commit_vouched follows", headWriter(CategoryOperatorCommitVouched)},
		{"performed branch_rebased follows", func(t *testing.T, sd *rebaseSeed) {
			seedFailedRebaseHead(t, sd)
			seedMCVRow(sd, nil, CategoryBranchRebased, map[string]any{"new_head_sha": "f00d", "already_up_to_date": false})
		}},
		{"terminal run", func(t *testing.T, sd *rebaseSeed) {
			seedFailedRebaseHead(t, sd)
			sd.rr.getRuns[sd.runID].State = run.StateSucceeded
		}},
		{"no implement stage", func(t *testing.T, sd *rebaseSeed) {
			impl, _, _ := seedFailedRebaseHead(t, sd)
			var kept []*run.Stage
			for _, st := range sd.rr.stagesByRunID[sd.runID] {
				if st.ID != impl.ID {
					kept = append(kept, st)
				}
			}
			sd.rr.stagesByRunID[sd.runID] = kept
		}},
		{"implement stage running", func(t *testing.T, sd *rebaseSeed) {
			impl, _, _ := seedFailedRebaseHead(t, sd)
			impl.State = run.StageStateRunning
		}},
		{"queued fix-up with a slot waiter", func(t *testing.T, sd *rebaseSeed) {
			impl, _, _ := seedQueuedD6Fixup(t, sd, run.StageStateAwaitingHostDispatch)
			sd.s.cfg.Concurrency = &rerunStatusStore{status: map[uuid.UUID]concurrency.Status{
				impl.ID: {State: concurrency.SlotQueued, GroupKey: "local-implement:h1", Position: 2, WaiterLive: true}}}
		}},
		{"queued operator-routed fix-up", func(t *testing.T, sd *rebaseSeed) {
			impl, _, _ := seedFailedRebaseHead(t, sd)
			seedMCVRow(sd, &impl.ID, CategoryStageFixupTriggered, map[string]any{
				"prior_state": string(run.StageStateSucceeded), "reparked_review_stage_id": sd.review.ID.String()})
			impl.State = run.StageStateAwaitingHostDispatch
		}},
		{"queued fix-up on an occupied base", func(t *testing.T, sd *rebaseSeed) {
			// Approval condition C3: the verb refuses up front when another
			// run's active entry holds the base, so the block is omitted.
			seedQueuedD6Fixup(t, sd, run.StageStateAwaitingHostDispatch)
			sd.s.cfg.MergeQueue = &rerunSignalQueue{entries: []mergequeue.Entry{{RunID: uuid.New(), State: mergequeue.StateLive}}}
		}},
		{"queued fix-up whose failed pass's trigger is unreadable", func(t *testing.T, sd *rebaseSeed) {
			seedQueuedD6Fixup(t, sd, run.StageStateAwaitingHostDispatch)
			sd.au.mu.Lock()
			for i := range sd.au.appended {
				if sd.au.appended[i].Category == CategoryStageMergeCandidateVerifyTriggered {
					sd.au.appended[i].Payload = []byte(`{"branch":""}`)
				}
			}
			sd.au.mu.Unlock()
		}},
	}
	for _, tc := range absent {
		t.Run("absent: "+tc.name, func(t *testing.T) {
			sd := seedMCVRebase(t, upToDateRebaseStub())
			tc.seed(t, sd)
			got, body := getRerunSignal(t, sd)
			if got != nil || strings.Contains(body, `"merge_candidate_rerun"`) {
				t.Fatalf("merge_candidate_rerun = %+v, want the key absent", got)
			}
		})
	}

	readErrors := []struct {
		category string
		queued   bool
	}{
		// Gate-shaped: ignoring the error would read the category as empty and
		// advertise the gate block.
		{CategoryStageMergeCandidateVerifyTriggered, false},
		{CategoryFixupPushed, false},
		{CategoryBranchRebased, false},
		// Queued-shaped: the shared predicate's own read fails closed.
		{CategoryStageFixupTriggered, true},
	}
	for _, re := range readErrors {
		t.Run("omitted on a "+re.category+" read error", func(t *testing.T) {
			sd := seedMCVRebase(t, upToDateRebaseStub())
			if re.queued {
				seedQueuedD6Fixup(t, sd, run.StageStateAwaitingHostDispatch)
			} else {
				seedFailedRebaseHead(t, sd)
			}
			sd.au.listByCategoryErrCategory = re.category
			got, body := getRerunSignal(t, sd)
			if got != nil || strings.Contains(body, `"merge_candidate_rerun"`) {
				t.Fatalf("merge_candidate_rerun = %+v on a read error, want the key absent", got)
			}
		})
	}
}

// headWriter seeds the gate-shaped failed head followed by one head-writing
// row in category.
func headWriter(category string) func(t *testing.T, sd *rebaseSeed) {
	return func(t *testing.T, sd *rebaseSeed) {
		impl, _, _ := seedFailedRebaseHead(t, sd)
		seedMCVRow(sd, &impl.ID, category, map[string]any{"head_sha": "f00d"})
	}
}

// trainSignalCandidate is a train candidate commit C(k), never the run head.
const trainSignalCandidate = "c5648c5648c5648c5648c5648c5648c5648c5648"

// seedTrainSignalVerdict appends a train merge_candidate_verified row for the
// candidate commit, by construction (candidate_id and diff_base_sha set).
func seedTrainSignalVerdict(sd *rebaseSeed, stageID uuid.UUID, result string) {
	seedMCVRow(sd, &stageID, CategoryMergeCandidateVerified, mergeCandidateVerifiedPayload{
		HeadSHA: trainSignalCandidate, Cause: mergeCandidateCauseTrainCandidate, VerifyCommand: mcvCommand,
		Result: result, OutputUntrusted: true, CandidateID: mcvCandidateID, DiffBaseSHA: mcvDiffBase,
	})
}

// TestMergeCandidateRerunSignal_IgnoresNewerTrainVerdict (#5648 S4): a
// depth-1 failed verdict at the run head H, then a NEWER (a) passed and (b)
// failed train verdict for the candidate commit C. The signal stays the
// depth-1 rerun_failed_verify block for H in both. Mechanism: without the
// selection filter newestEntry picks the train row, so (a) answers no signal
// and (b) advertises C.
func TestMergeCandidateRerunSignal_IgnoresNewerTrainVerdict(t *testing.T) {
	for _, result := range []string{mergeCandidateResultPassed, mergeCandidateResultFailed} {
		t.Run("newer "+result+" train verdict", func(t *testing.T) {
			sd := seedMCVRebase(t, upToDateRebaseStub())
			impl, _, fSeq := seedFailedRebaseHead(t, sd)
			seedTrainSignalVerdict(sd, impl.ID, result)
			got, body := getRerunSignal(t, sd)
			if got == nil {
				t.Fatalf("merge_candidate_rerun absent, want the depth-1 block for %s:\n%s", rebaseNewHeadSHA, body)
			}
			if got.HeadSHA != rebaseNewHeadSHA || got.FailedSequence != fSeq || got.Cause != mergeCandidateCauseBaseAdvance {
				t.Errorf("block = %+v, want head %s failed %d (the train row for %s is never selected)",
					got, rebaseNewHeadSHA, fSeq, trainSignalCandidate)
			}
		})
	}
}

// TestMergeCandidateRerunSignal_IgnoresTrainTrigger (#5648 R9): after the
// depth-1 red, a train pass ran on the implement stage (its trigger, its
// passed train verdict, the stage restored to its gate). The signal stays.
// Mechanism: the train trigger follows the failed verdict, so without the
// trigger-loop fence the loop answers nil (the verdict filter alone does not
// save it).
func TestMergeCandidateRerunSignal_IgnoresTrainTrigger(t *testing.T) {
	sd := seedMCVRebase(t, upToDateRebaseStub())
	impl, _, fSeq := seedFailedRebaseHead(t, sd)
	seedMCVRow(sd, &impl.ID, CategoryStageMergeCandidateVerifyTriggered, mergeCandidateVerifyTrigger{
		Branch: "fishhawk-queue/main/" + mcvCandidateID, BaseRef: rebaseBaseRef, ExpectedHeadSHA: trainSignalCandidate,
		Cause: mergeCandidateCauseTrainCandidate, VerifyCommand: mcvCommand,
		PriorState: string(run.StageStateSucceeded), CandidateID: mcvCandidateID, DiffBaseSHA: mcvDiffBase,
	})
	seedTrainSignalVerdict(sd, impl.ID, mergeCandidateResultPassed)
	got, body := getRerunSignal(t, sd)
	if got == nil || got.HeadSHA != rebaseNewHeadSHA || got.FailedSequence != fSeq {
		t.Fatalf("block = %+v, want the depth-1 block for %s failed %d after a train pass:\n%s", got, rebaseNewHeadSHA, fSeq, body)
	}
}
