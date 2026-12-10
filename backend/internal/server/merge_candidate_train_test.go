package server

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// --- ADR-150 D3 (#5647) slice A: the train candidate trigger domain ---
//
// Every refusal below is asserted by COMMITTED state (trigger rows read back
// from the audit fake, the implement stage's state after the call), never only
// by the refusal, and bad state is seeded BY CONSTRUCTION through appendRow.

const (
	mcvCandidateID      = "cand-5647-a"
	mcvOtherCandidateID = "cand-5647-b"
	mcvDiffBase         = "3333333333333333333333333333333333333333"
)

// trainParams is a fully populated train start for head.
func trainParams(head, candidateID string) mergeCandidateVerifyParams {
	return mergeCandidateVerifyParams{Branch: mcvBranch, BaseRef: mcvBaseRef, HeadSHA: head,
		Cause: mergeCandidateCauseTrainCandidate, CandidateID: candidateID, DiffBaseSHA: mcvDiffBase}
}

// trainTrigger is a fully populated train trigger for head.
func trainTrigger(head, candidateID string) mergeCandidateVerifyTrigger {
	return mergeCandidateVerifyTrigger{Branch: mcvBranch, BaseRef: mcvBaseRef, ExpectedHeadSHA: head,
		Cause: mergeCandidateCauseTrainCandidate, VerifyCommand: mcvCommand,
		PriorState: string(run.StageStateAwaitingApproval), CandidateID: candidateID, DiffBaseSHA: mcvDiffBase}
}

func (f *mcvFixture) begin(p mergeCandidateVerifyParams) (*mergeCandidateVerifyStart, *mergeCandidateVerifyRefusal) {
	return f.s.startMergeCandidateVerifyPass(context.Background(), f.runID, p, mcvOperator())
}

func decodeTrigger(t *testing.T, raw []byte) mergeCandidateVerifyTrigger {
	t.Helper()
	var tr mergeCandidateVerifyTrigger
	if err := json.Unmarshal(raw, &tr); err != nil {
		t.Fatalf("decode trigger: %v", err)
	}
	return tr
}

// TestMergeCandidateTrainTrigger_PopulatedRequiresBothAnchors is control 1:
// populated()'s train clause. Every malformed row keeps valid depth-1 fields
// and a valid cause, so with the clause deleted populated() is true and the
// row is SERVED.
func TestMergeCandidateTrainTrigger_PopulatedRequiresBothAnchors(t *testing.T) {
	t.Run("full train row is served", func(t *testing.T) {
		f := newMCVFixture(t, mcvUndelegatedSpecYAML)
		id := f.impl.ID
		f.appendRow(&id, CategoryStageMergeCandidateVerifyTriggered, trainTrigger(mcvHead, mcvCandidateID))
		got := f.s.resolveMergeCandidateVerifyTrigger(context.Background(), f.runID, f.impl.ID)
		if got == nil || got.CandidateID != mcvCandidateID || got.DiffBaseSHA != mcvDiffBase || !got.isTrain() {
			t.Fatalf("resolved = %+v, want the full train trigger served", got)
		}
	})
	t.Run("full train row with a sha256 diff base is served", func(t *testing.T) {
		f := newMCVFixture(t, mcvUndelegatedSpecYAML)
		id := f.impl.ID
		tr := trainTrigger(mcvHead, mcvCandidateID)
		tr.DiffBaseSHA = strings.Repeat("ab", 32)
		f.appendRow(&id, CategoryStageMergeCandidateVerifyTriggered, tr)
		if got := f.s.resolveMergeCandidateVerifyTrigger(context.Background(), f.runID, f.impl.ID); got == nil {
			t.Fatal("resolved = nil, want a 64-hex diff base served")
		}
	})
	for name, mutate := range map[string]func(*mergeCandidateVerifyTrigger){
		"missing candidate_id":        func(tr *mergeCandidateVerifyTrigger) { tr.CandidateID = "" },
		"missing diff_base_sha":       func(tr *mergeCandidateVerifyTrigger) { tr.DiffBaseSHA = "" },
		"train cause without anchors": func(tr *mergeCandidateVerifyTrigger) { tr.CandidateID, tr.DiffBaseSHA = "", "" },
		"anchors under base_advance":  func(tr *mergeCandidateVerifyTrigger) { tr.Cause = mergeCandidateCauseBaseAdvance },
		"candidate_id under fan_in":   func(tr *mergeCandidateVerifyTrigger) { tr.Cause, tr.DiffBaseSHA = mergeCandidateCauseFanIn, "" },
		"abbreviated diff base":       func(tr *mergeCandidateVerifyTrigger) { tr.DiffBaseSHA = mcvDiffBase[:12] },
		"uppercase diff base":         func(tr *mergeCandidateVerifyTrigger) { tr.DiffBaseSHA = strings.ToUpper("abcdef" + mcvDiffBase[6:]) },
		"ref-name diff base":          func(tr *mergeCandidateVerifyTrigger) { tr.DiffBaseSHA = "origin/main" },
		"diff_base under conflict_resol.": func(tr *mergeCandidateVerifyTrigger) {
			tr.Cause, tr.CandidateID = mergeCandidateCauseConflictResolution, ""
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMCVFixture(t, mcvUndelegatedSpecYAML)
			id := f.impl.ID
			tr := trainTrigger(mcvHead, mcvCandidateID)
			mutate(&tr)
			f.appendRow(&id, CategoryStageMergeCandidateVerifyTriggered, tr)
			if got := f.s.resolveMergeCandidateVerifyTrigger(context.Background(), f.runID, f.impl.ID); got != nil {
				t.Fatalf("resolved = %+v, want nil: a half-populated train trigger is no pass", got)
			}
		})
	}
}

// TestStartMergeCandidateVerifyPass_TrainParamsMustBeConsistent is control 2:
// begin refuses params that break the consistency rule, writing NOTHING. With
// the check deleted the append lands and a trigger row is counted.
func TestStartMergeCandidateVerifyPass_TrainParamsMustBeConsistent(t *testing.T) {
	for name, mutate := range map[string]func(*mergeCandidateVerifyParams){
		"train missing candidate_id":  func(p *mergeCandidateVerifyParams) { p.CandidateID = "" },
		"train missing diff_base_sha": func(p *mergeCandidateVerifyParams) { p.DiffBaseSHA = "" },
		"train abbreviated diff base": func(p *mergeCandidateVerifyParams) { p.DiffBaseSHA = mcvDiffBase[:7] },
		"anchors under base_advance":  func(p *mergeCandidateVerifyParams) { p.Cause = mergeCandidateCauseFanIn },
	} {
		t.Run(name, func(t *testing.T) {
			f := newMCVFixture(t, mcvUndelegatedSpecYAML)
			p := trainParams(mcvHead, mcvCandidateID)
			mutate(&p)
			start, refusal := f.begin(p)
			if start != nil || refusal == nil || !strings.Contains(refusal.Reason, "inconsistent") {
				t.Fatalf("start=%+v refusal=%+v, want the consistency refusal", start, refusal)
			}
			if n := len(mcvTriggerRows(f.au)); n != 0 {
				t.Errorf("trigger rows = %d, want 0 (an inconsistent start writes nothing)", n)
			}
			if f.impl.State != run.StageStateAwaitingApproval {
				t.Errorf("implement state = %q, want untouched", f.impl.State)
			}
		})
	}
	t.Run("full train start appends the anchored trigger", func(t *testing.T) {
		f := newMCVFixture(t, mcvUndelegatedSpecYAML)
		start, refusal := f.begin(trainParams(mcvHead, mcvCandidateID))
		if refusal != nil || !start.Triggered || start.State != mergeCandidateStateInFlight {
			t.Fatalf("start=%+v refusal=%+v, want a triggered train pass", start, refusal)
		}
		rows := mcvTriggerRows(f.au)
		if len(rows) != 1 {
			t.Fatalf("trigger rows = %d, want 1", len(rows))
		}
		tr := decodeTrigger(t, rows[0].Payload)
		if !tr.populated() || tr.CandidateID != mcvCandidateID || tr.DiffBaseSHA != mcvDiffBase ||
			tr.Cause != mergeCandidateCauseTrainCandidate || tr.ExpectedHeadSHA != mcvHead {
			t.Errorf("train trigger = %+v, want both anchors copied from the params", tr)
		}
		if f.impl.State != run.StageStatePending {
			t.Errorf("implement state = %q, want pending (re-opened)", f.impl.State)
		}
	})
}

// seedCapabilityAbsentVerdict seeds, BY CONSTRUCTION, a train trigger and the
// capability_absent settle row that consumed it.
func (f *mcvFixture) seedTrainVerdict(head, candidateID, reason, capability string) {
	id := f.impl.ID
	f.appendRow(&id, CategoryStageMergeCandidateVerifyTriggered, trainTrigger(head, candidateID))
	f.appendRow(&id, CategoryMergeCandidateVerified, mergeCandidateVerifiedPayload{
		HeadSHA: head, Cause: mergeCandidateCauseTrainCandidate, VerifyCommand: mcvCommand,
		Result: mergeCandidateResultNotExecuted, Reason: reason, TriggerSequence: 1, OutputUntrusted: true,
		CandidateID: candidateID, DiffBaseSHA: mcvDiffBase, RunnerTrainCapability: capability,
	})
}

// TestStartMergeCandidateVerifyPass_TrainCapabilityAbsentNotRetriggered is
// control 3 (ADR-150 D3): a candidate settled capability_absent is never
// re-triggered. The contrast rows show the fall-through the check blocks:
// without it, the not_executed verdict re-triggers exactly as head_moved does.
func TestStartMergeCandidateVerifyPass_TrainCapabilityAbsentNotRetriggered(t *testing.T) {
	t.Run("capability_absent same candidate is refused", func(t *testing.T) {
		f := newMCVFixture(t, mcvUndelegatedSpecYAML)
		f.seedTrainVerdict(mcvHead, mcvCandidateID, "capability_absent: runner lacks the token", mergeCandidateTrainCapabilityAbsent)
		before := len(mcvTriggerRows(f.au))
		start, refusal := f.begin(trainParams(mcvHead, mcvCandidateID))
		if start != nil || refusal == nil || !refusal.CapabilityAbsent || refusal.Transient ||
			!strings.HasPrefix(refusal.Reason, mergeCandidateReasonCapabilityAbsent+":") {
			t.Fatalf("start=%+v refusal=%+v, want a non-transient CapabilityAbsent refusal led by capability_absent", start, refusal)
		}
		if n := len(mcvTriggerRows(f.au)); n != before {
			t.Errorf("trigger rows = %d, want %d (the candidate is not re-triggered)", n, before)
		}
		if f.impl.State != run.StageStateAwaitingApproval {
			t.Errorf("implement state = %q, want awaiting_approval (not re-opened)", f.impl.State)
		}
	})
	contrast := map[string]struct {
		candidate, reason, capability string
	}{
		"head_moved re-triggers":                         {mcvCandidateID, "head_moved: x", ""},
		"capability_absent for another candidate":        {mcvOtherCandidateID, "capability_absent: x", mergeCandidateTrainCapabilityAbsent},
		"capability present not_executed re-triggers":    {mcvCandidateID, "diff_base_fetch_failed: x", mergeCandidateTrainCapabilityPresent},
		"capability_absent reason without the typed key": {mcvCandidateID, "capability_absent: x", ""},
	}
	for name, c := range contrast {
		t.Run(name, func(t *testing.T) {
			f := newMCVFixture(t, mcvUndelegatedSpecYAML)
			f.seedTrainVerdict(mcvHead, c.candidate, c.reason, c.capability)
			before := len(mcvTriggerRows(f.au))
			start, refusal := f.begin(trainParams(mcvHead, mcvCandidateID))
			if refusal != nil || start == nil || !start.Triggered {
				t.Fatalf("start=%+v refusal=%+v, want a fresh train trigger", start, refusal)
			}
			if n := len(mcvTriggerRows(f.au)); n != before+1 {
				t.Errorf("trigger rows = %d, want %d", n, before+1)
			}
		})
	}
	t.Run("depth-1 start beside a capability_absent train verdict re-triggers", func(t *testing.T) {
		f := newMCVFixture(t, mcvUndelegatedSpecYAML)
		f.seedTrainVerdict(mcvHead, mcvCandidateID, "capability_absent: x", mergeCandidateTrainCapabilityAbsent)
		start, refusal := f.start(t, mcvHead, mergeCandidateCauseBaseAdvance, mcvOperator())
		if refusal != nil || !start.Triggered {
			t.Fatalf("start=%+v refusal=%+v, want the depth-1 pass triggered (the rule is train-only)", start, refusal)
		}
	})
	// Isolates the train-only clause: a row seeded BY CONSTRUCTION with the
	// absent stamp but NO candidate_id matches a depth-1 start's empty
	// candidate, so only the train-only clause keeps the depth-1 start live.
	t.Run("depth-1 start beside a candidate-less capability_absent row re-triggers", func(t *testing.T) {
		f := newMCVFixture(t, mcvUndelegatedSpecYAML)
		f.seedTrigger(mcvHead)
		id := f.impl.ID
		f.appendRow(&id, CategoryMergeCandidateVerified, mergeCandidateVerifiedPayload{
			HeadSHA: mcvHead, Cause: mergeCandidateCauseBaseAdvance, VerifyCommand: mcvCommand,
			Result: mergeCandidateResultNotExecuted, Reason: "capability_absent: x", TriggerSequence: 1,
			OutputUntrusted: true, RunnerTrainCapability: mergeCandidateTrainCapabilityAbsent,
		})
		start, refusal := f.start(t, mcvHead, mergeCandidateCauseBaseAdvance, mcvOperator())
		if refusal != nil || !start.Triggered {
			t.Fatalf("start=%+v refusal=%+v, want the depth-1 pass triggered (the rule is train-only)", start, refusal)
		}
	})
}

// TestStartMergeCandidateVerifyPass_TrainNeverReanchorsPendingPass is control
// 4: the PENDING REPLACEMENT arm never appends across a train pass, in either
// direction. The stage is pending with no Orchestrator, so the fence is
// skipped and only the exclusion stands between the start and a replacement.
func TestStartMergeCandidateVerifyPass_TrainNeverReanchorsPendingPass(t *testing.T) {
	cases := map[string]struct {
		seed  func(f *mcvFixture)
		start mergeCandidateVerifyParams
	}{
		"live depth-1 pending pass, train start": {
			seed:  func(f *mcvFixture) { f.seedTrigger(mcvHead) },
			start: trainParams(mcvOtherHead, mcvCandidateID),
		},
		"live train pending pass, depth-1 start": {
			seed: func(f *mcvFixture) {
				id := f.impl.ID
				f.appendRow(&id, CategoryStageMergeCandidateVerifyTriggered, trainTrigger(mcvHead, mcvCandidateID))
			},
			start: mergeCandidateVerifyParams{Branch: mcvBranch, BaseRef: mcvBaseRef, HeadSHA: mcvOtherHead,
				Cause: mergeCandidateCauseBaseAdvance},
		},
		"live train pending pass, train start for another head": {
			seed: func(f *mcvFixture) {
				id := f.impl.ID
				f.appendRow(&id, CategoryStageMergeCandidateVerifyTriggered, trainTrigger(mcvHead, mcvCandidateID))
			},
			start: trainParams(mcvOtherHead, mcvOtherCandidateID),
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newMCVFixture(t, mcvUndelegatedSpecYAML)
			f.s.cfg.Orchestrator = nil
			c.seed(f)
			f.impl.State = run.StageStatePending
			before := len(mcvTriggerRows(f.au))
			start, refusal := f.begin(c.start)
			if start != nil || refusal == nil || !strings.Contains(refusal.Reason, `in state "pending"`) {
				t.Fatalf("start=%+v refusal=%+v, want the prior-state refusal (no re-anchor across a train pass)", start, refusal)
			}
			if n := len(mcvTriggerRows(f.au)); n != before {
				t.Errorf("trigger rows = %d, want %d (no replacement trigger)", n, before)
			}
		})
	}
	t.Run("depth-1 replacement still lands (contrast)", func(t *testing.T) {
		f := newMCVFixture(t, mcvUndelegatedSpecYAML)
		f.s.cfg.Orchestrator = nil
		f.seedTrigger(mcvHead)
		f.impl.State = run.StageStatePending
		start, refusal := f.start(t, mcvOtherHead, mergeCandidateCauseBaseAdvance, mcvOperator())
		if refusal != nil || !start.Triggered || len(mcvTriggerRows(f.au)) != 2 {
			t.Fatalf("start=%+v refusal=%+v rows=%d, want today's depth-1 replacement", start, refusal, len(mcvTriggerRows(f.au)))
		}
	})
}

// TestStartMergeCandidateVerifyPass_TrainNeverConvertsQueuedFixup (approval
// condition 2): a train start never converts a queued D6 fix-up in place, the
// SUPERSEDED-FIX-UP arm of begin. The fixture is the arm's own "converts"
// shape, so with the train exclusion deleted the conversion trigger lands.
func TestStartMergeCandidateVerifyPass_TrainNeverConvertsQueuedFixup(t *testing.T) {
	sd := seedMCVRebase(t, upToDateRebaseStub())
	impl, tSeq, fSeq := seedQueuedD6Fixup(t, sd, run.StageStatePending)
	seedMarkerAndVoid(t, sd, impl, tSeq, fSeq)
	before := len(auditEntries(sd.au, CategoryStageMergeCandidateVerifyTriggered))
	start, refusal := sd.s.startMergeCandidateVerifyPass(context.Background(), sd.runID, mergeCandidateVerifyParams{
		Branch: rebaseBranchName, BaseRef: rebaseBaseRef, HeadSHA: rebaseNewHeadSHA,
		Cause: mergeCandidateCauseTrainCandidate, CandidateID: mcvCandidateID, DiffBaseSHA: mcvDiffBase,
	}, mergeCandidateSystemActor())
	if start != nil || refusal == nil || !strings.Contains(refusal.Reason, `in state "pending"`) {
		t.Fatalf("start=%+v refusal=%+v, want the prior-state refusal (no in-place conversion)", start, refusal)
	}
	if n := len(auditEntries(sd.au, CategoryStageMergeCandidateVerifyTriggered)); n != before {
		t.Errorf("trigger rows = %d, want %d: a train start converted the queued fix-up", n, before)
	}
	if impl.State != run.StageStatePending {
		t.Errorf("implement state = %q, want pending (unchanged)", impl.State)
	}
}

// TestStartMergeCandidateVerifyPass_TrainInFlightIsCandidateAware (approval
// condition 2): a live train pass answers in_flight only to a start naming the
// same candidate_id. The different-candidate start shares the head, so with
// the candidate comparison deleted it would answer in_flight.
func TestStartMergeCandidateVerifyPass_TrainInFlightIsCandidateAware(t *testing.T) {
	t.Run("same candidate answers in_flight", func(t *testing.T) {
		f := newMCVFixture(t, mcvUndelegatedSpecYAML)
		id := f.impl.ID
		f.appendRow(&id, CategoryStageMergeCandidateVerifyTriggered, trainTrigger(mcvHead, mcvCandidateID))
		start, refusal := f.begin(trainParams(mcvHead, mcvCandidateID))
		if refusal != nil || start.State != mergeCandidateStateInFlight || start.Triggered {
			t.Fatalf("start=%+v refusal=%+v, want the live pass returned untriggered", start, refusal)
		}
	})
	t.Run("different candidate does not answer in_flight", func(t *testing.T) {
		f := newMCVFixture(t, mcvUndelegatedSpecYAML)
		id := f.impl.ID
		f.appendRow(&id, CategoryStageMergeCandidateVerifyTriggered, trainTrigger(mcvHead, mcvCandidateID))
		f.impl.State = run.StageStatePending
		before := len(mcvTriggerRows(f.au))
		start, refusal := f.begin(trainParams(mcvHead, mcvOtherCandidateID))
		if start != nil && start.State == mergeCandidateStateInFlight {
			t.Fatalf("start = %+v: another candidate's live pass answered in_flight", start)
		}
		if refusal == nil {
			t.Fatalf("refusal = nil, want the prior-state refusal (the stage holds another candidate's pass)")
		}
		if n := len(mcvTriggerRows(f.au)); n != before {
			t.Errorf("trigger rows = %d, want %d", n, before)
		}
	})
	// #5648 R5: the train pass never satisfies the depth-1 in_flight
	// idempotence match; the depth-1 start supersedes the UNDISPATCHED train
	// pass and appends its own fresh trigger.
	t.Run("depth-1 start against a live train pass at the head is not in_flight", func(t *testing.T) {
		f := newMCVFixture(t, mcvUndelegatedSpecYAML)
		id := f.impl.ID
		f.appendRow(&id, CategoryStageMergeCandidateVerifyTriggered, trainTrigger(mcvHead, mcvCandidateID))
		f.impl.State = run.StageStatePending
		train, err := f.s.liveMergeCandidateTrigger(context.Background(), f.runID, f.impl.ID)
		if err != nil || train == nil || train.payload.CandidateID != mcvCandidateID {
			t.Fatalf("seeded train trigger = %+v err = %v", train, err)
		}
		start, refusal := f.start(t, mcvHead, mergeCandidateCauseBaseAdvance, mcvOperator())
		if refusal != nil || start == nil || start.State != mergeCandidateStateInFlight || !start.Triggered {
			t.Fatalf("start=%+v refusal=%+v, want a fresh depth-1 trigger (Triggered), never the train pass's untriggered in_flight", start, refusal)
		}
		if start.SupersededFixupSequence != 0 {
			t.Errorf("start carries sequence %d, want none (the depth-1 answer names no train trigger)", start.SupersededFixupSequence)
		}
		triggers := mcvTriggerRows(f.au)
		if len(triggers) != 2 {
			t.Fatalf("trigger rows = %d, want 2 (the train trigger and a NEW depth-1 trigger)", len(triggers))
		}
		if d1 := decodeTrigger(t, triggers[1].Payload); d1.CandidateID != "" || d1.DiffBaseSHA != "" || d1.Cause != mergeCandidateCauseBaseAdvance {
			t.Errorf("new trigger = %+v, want a depth-1 trigger with no candidate_id", d1)
		}
		live, err := f.s.liveMergeCandidateTrigger(context.Background(), f.runID, f.impl.ID)
		if err != nil || live == nil || live.sequence == train.sequence || live.payload.CandidateID != "" {
			t.Errorf("live trigger = %+v err = %v, want the depth-1 trigger, distinct from the train trigger (sequence %d)", live, err, train.sequence)
		}
		rows := mcvVerifiedRows(f.au)
		if len(rows) != 1 {
			t.Fatalf("verified rows = %d, want 1 (the train trigger's settle)", len(rows))
		}
		var p mergeCandidateVerifiedPayload
		if err := json.Unmarshal(rows[0].Payload, &p); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if p.Result != mergeCandidateResultNotExecuted || p.CandidateID != mcvCandidateID || p.TriggerSequence != train.sequence ||
			!strings.HasPrefix(p.Reason, mergeCandidateReasonSupersededByHeadOfLine+":") {
			t.Errorf("settle row = %+v, want the train trigger settled not_executed %s", p, mergeCandidateReasonSupersededByHeadOfLine)
		}
	})
}

// TestStartMergeCandidateVerifyPass_DepthOneTriggerBytesUnchanged pins the
// depth-1 trigger encoding byte-for-byte against today's literal: the train
// fields are omitempty, so no depth-1 trigger gains a key.
func TestStartMergeCandidateVerifyPass_DepthOneTriggerBytesUnchanged(t *testing.T) {
	f := newMCVFixture(t, mcvUndelegatedSpecYAML)
	if _, refusal := f.start(t, mcvHead, mergeCandidateCauseBaseAdvance, mcvOperator()); refusal != nil {
		t.Fatalf("refusal = %+v", refusal)
	}
	rows := mcvTriggerRows(f.au)
	if len(rows) != 1 {
		t.Fatalf("trigger rows = %d, want 1", len(rows))
	}
	want := `{"branch":"fishhawk/run-mcv","base_ref":"main","expected_head_sha":"1111111111111111111111111111111111111111","cause":"base_advance","verify_command":"scripts/test verify","prior_state":"awaiting_approval"}`
	if got := string(rows[0].Payload); got != want {
		t.Errorf("depth-1 trigger bytes =\n  %s\nwant\n  %s", got, want)
	}
}

func trainPayloadKeys(t *testing.T, raw []byte) []string {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// TestRecordMergeCandidateVerified_TrainRowCarriesAnchorsAndCapability is
// control 5: the record copies the consumed trigger's anchors and stamps the
// backend-observed capability, and a depth-1 row with empty evidence keeps
// exactly today's key set.
func TestRecordMergeCandidateVerified_TrainRowCarriesAnchorsAndCapability(t *testing.T) {
	t.Run("train row", func(t *testing.T) {
		f := newMCVFixture(t, mcvUndelegatedSpecYAML)
		id := f.impl.ID
		f.appendRow(&id, CategoryStageMergeCandidateVerifyTriggered, trainTrigger(mcvHead, mcvCandidateID))
		rec, err := f.s.recordMergeCandidateVerifiedEvidence(context.Background(), f.runID, f.impl.ID,
			mergeCandidateResultPassed, "", mergeCandidateOutputEvidence{Tail: "ok", TrainCapability: mergeCandidateTrainCapabilityPresent},
			audit.ActorAgent, "runner")
		if err != nil {
			t.Fatal(err)
		}
		if rec.TrainCapability != mergeCandidateTrainCapabilityPresent || !rec.Trigger.isTrain() {
			t.Errorf("record = %+v, want TrainCapability present on a train trigger", rec)
		}
		rows := auditEntries(f.au, CategoryMergeCandidateVerified)
		if len(rows) != 1 {
			t.Fatalf("verified rows = %d, want 1", len(rows))
		}
		p := decodeVerified(t, rows[0].Payload)
		if p.CandidateID != mcvCandidateID || p.DiffBaseSHA != mcvDiffBase ||
			p.RunnerTrainCapability != mergeCandidateTrainCapabilityPresent || p.HeadSHA != mcvHead {
			t.Errorf("train row = %+v, want both anchors and runner_train_capability present", p)
		}
		dup, err := f.s.recordMergeCandidateVerifiedEvidence(context.Background(), f.runID, f.impl.ID,
			mergeCandidateResultPassed, "", mergeCandidateOutputEvidence{}, audit.ActorAgent, "runner")
		if err != nil || !dup.Duplicate || dup.TrainCapability != mergeCandidateTrainCapabilityPresent {
			t.Errorf("replay = %+v err %v, want a duplicate reporting the recorded capability", dup, err)
		}
	})
	t.Run("depth-1 row keeps today's key set", func(t *testing.T) {
		f := newMCVFixture(t, mcvUndelegatedSpecYAML)
		f.seedTrigger(mcvHead)
		if _, err := f.s.recordMergeCandidateVerifiedEvidence(context.Background(), f.runID, f.impl.ID,
			mergeCandidateResultPassed, "", mergeCandidateOutputEvidence{Tail: "ok"}, audit.ActorAgent, "runner"); err != nil {
			t.Fatal(err)
		}
		rows := auditEntries(f.au, CategoryMergeCandidateVerified)
		want := []string{"cause", "gate_shape", "gate_shape_source", "head_sha", "output_tail", "output_untrusted",
			"result", "trigger_sequence", "verify_command"}
		if got := trainPayloadKeys(t, rows[0].Payload); !reflect.DeepEqual(got, want) {
			t.Errorf("depth-1 row keys = %v, want %v", got, want)
		}
	})
}

// TestSettleMergeCandidatePassNotExecutedWith_StampsCapability: the settle
// variant records its evidence (the capability_absent stamp the train refusal
// needs), while the existing pinned settle records none.
func TestSettleMergeCandidatePassNotExecutedWith_StampsCapability(t *testing.T) {
	t.Run("with evidence", func(t *testing.T) {
		f := newMCVFixture(t, mcvUndelegatedSpecYAML)
		id := f.impl.ID
		f.appendRow(&id, CategoryStageMergeCandidateVerifyTriggered, trainTrigger(mcvHead, mcvCandidateID))
		f.impl.State = run.StageStateFailed
		restoreCalled := false
		step, err := f.s.settleMergeCandidatePassNotExecutedWith(context.Background(), f.runID, f.impl.ID, 0,
			mergeCandidateReasonCapabilityAbsent+": x",
			mergeCandidateOutputEvidence{TrainCapability: mergeCandidateTrainCapabilityAbsent},
			func() error { restoreCalled = true; return nil })
		if step != mergeCandidateSettled || err != nil || !restoreCalled {
			t.Fatalf("step=%v err=%v beforeRestore=%v, want settled", step, err, restoreCalled)
		}
		rows := auditEntries(f.au, CategoryMergeCandidateVerified)
		if len(rows) != 1 {
			t.Fatalf("verified rows = %d, want 1", len(rows))
		}
		p := decodeVerified(t, rows[0].Payload)
		if p.Result != mergeCandidateResultNotExecuted || p.RunnerTrainCapability != mergeCandidateTrainCapabilityAbsent ||
			p.CandidateID != mcvCandidateID || !strings.HasPrefix(p.Reason, mergeCandidateReasonCapabilityAbsent) {
			t.Errorf("settle row = %+v, want not_executed capability_absent with runner_train_capability absent", p)
		}
		if f.impl.State != run.StageStateAwaitingApproval {
			t.Errorf("implement state = %q, want restored to awaiting_approval", f.impl.State)
		}
		// The settled candidate is now refused a re-start (control 3 end to end).
		_, refusal := f.begin(trainParams(mcvHead, mcvCandidateID))
		if refusal == nil || !refusal.CapabilityAbsent {
			t.Errorf("re-start refusal = %+v, want CapabilityAbsent", refusal)
		}
	})
	t.Run("pinned settle records no capability", func(t *testing.T) {
		f := newMCVFixture(t, mcvUndelegatedSpecYAML)
		f.seedTrigger(mcvHead)
		f.impl.State = run.StageStateFailed
		if step, err := f.s.settleMergeCandidatePassNotExecutedPinned(context.Background(), f.runID, f.impl.ID, 0,
			"head_moved: x", nil); step != mergeCandidateSettled || err != nil {
			t.Fatalf("step=%v err=%v", step, err)
		}
		p := decodeVerified(t, auditEntries(f.au, CategoryMergeCandidateVerified)[0].Payload)
		if p.RunnerTrainCapability != "" || p.CandidateID != "" || p.DiffBaseSHA != "" {
			t.Errorf("depth-1 settle row = %+v, want no train keys", p)
		}
	})
}

// --- #5648 slice 0a: depth-1 reader and trigger fences ---
//
// Every fixture seeds a depth-1 row and a TRAIN row (candidate_id set) BY
// CONSTRUCTION through appendRow, and asserts the reader's answer equals the
// no-train-row answer. mcvOtherHead plays the candidate commit C(k).

// seedTrainRow appends a train merge_candidate_verified row on the implement
// stage for head (C, or H itself for the head-blind readers).
func (f *mcvFixture) seedTrainRow(head, result, reason string) {
	id := f.impl.ID
	f.appendRow(&id, CategoryMergeCandidateVerified, mergeCandidateVerifiedPayload{
		HeadSHA: head, Cause: mergeCandidateCauseTrainCandidate, VerifyCommand: mcvCommand,
		Result: result, Reason: reason, OutputUntrusted: true,
		CandidateID: mcvCandidateID, DiffBaseSHA: mcvDiffBase,
	})
}

// seedDepthOneRow appends a depth-1 merge_candidate_verified row at head.
func (f *mcvFixture) seedDepthOneRow(head, result, reason string) {
	id := f.impl.ID
	f.appendRow(&id, CategoryMergeCandidateVerified, mergeCandidateVerifiedPayload{
		HeadSHA: head, Cause: mergeCandidateCauseBaseAdvance, VerifyCommand: mcvCommand,
		Result: result, Reason: reason, OutputUntrusted: true,
	})
}

// TestTrainRowsFencedFromDepthOneReaders pins mergeCandidateTrainRow at every
// depth-1 reader slice 0a owns. Each subtest names the mechanism that makes
// the exclusion observable; the counterfactual for each is deleting that
// reader's mergeCandidateTrainRow clause.
func TestTrainRowsFencedFromDepthOneReaders(t *testing.T) {
	ctx := context.Background()

	// Vouch reference: a NEWER passed train row at C would become the
	// verified reference (the #4368 bypass). merge_candidate_vouch_reference_test.go
	// drives the same fixture through classifyVouchedHead.
	t.Run("newestVerifiedHeadExcept", func(t *testing.T) {
		f := newMCVFixture(t, mcvUndelegatedSpecYAML)
		f.seedDepthOneRow(mcvHead, mergeCandidateResultPassed, "")
		f.seedTrainRow(mcvOtherHead, mergeCandidateResultPassed, "")
		got, err := f.s.newestVerifiedHead(ctx, f.runID, "")
		if err != nil || got != mcvHead {
			t.Fatalf("reference = %q (err %v), want the depth-1 head %s, never the candidate %s", got, err, mcvHead, mcvOtherHead)
		}
	})

	// Gate view: the shadow pairing keys on the head alone, so a NEWER
	// failed train row at H itself would mark the transfer false.
	t.Run("gateview transfer scan", func(t *testing.T) {
		f := newMCVFixture(t, mcvUndelegatedSpecYAML)
		would := true
		f.appendRow(nil, CategoryMergeCandidateVerdictTransferShadow, mergeCandidateTransferPayload{
			FromHead: mcvOtherHead, ToHead: mcvHead, Cause: mergeCandidateCauseBaseAdvance, WouldTransfer: &would,
		})
		f.seedDepthOneRow(mcvHead, mergeCandidateResultPassed, "")
		f.seedTrainRow(mcvHead, mergeCandidateResultFailed, "")
		block := f.s.gateViewMergeCandidateVerdictFor(ctx, f.runRow(t), &gateViewResponse{})
		if block == nil || len(block.Shadow) != 1 {
			t.Fatalf("block = %+v, want one shadow entry", block)
		}
		if block.Shadow[0].PassResult != mergeCandidateResultPassed || block.Shadow[0].FalseTransfer || len(block.FalseTransfers) != 0 {
			t.Errorf("shadow = %+v false_transfers = %v, want pass_result passed and no false transfer (the train row is not the head's pass)",
				block.Shadow[0], block.FalseTransfers)
		}
	})

	// Operator re-run's verdict scan: a NEWER train row at H itself would be
	// returned as the head's newest verdict.
	t.Run("merge_candidate_rerun newestRecordedVerdict", func(t *testing.T) {
		f := newMCVFixture(t, mcvUndelegatedSpecYAML)
		f.seedDepthOneRow(mcvHead, mergeCandidateResultFailed, "")
		f.seedTrainRow(mcvHead, mergeCandidateResultPassed, "")
		e, p, err := f.s.newestRecordedVerdict(ctx, f.runID, mcvHead)
		if err != nil || e == nil {
			t.Fatalf("entry = %v err = %v, want the depth-1 failed row", e, err)
		}
		if p.Result != mergeCandidateResultFailed || p.CandidateID != "" {
			t.Errorf("verdict = %+v, want the depth-1 failed row, never the train row", p)
		}
	})

	// Eject route scan, head-blind: a NEWER failed train row at H after the
	// D6 route would become "the failed verdict" with no route after it.
	t.Run("eject scan, train row at H after the route", func(t *testing.T) {
		f := newMCVFixture(t, mcvUndelegatedSpecYAML)
		id := f.impl.ID
		f.seedDepthOneRow(mcvHead, mergeCandidateResultFailed, "")
		f.appendRow(&id, CategoryStageFixupTriggered, fixupTriggerAnchors{Delegated: mergeCandidateDelegatedRule,
			PriorState: string(run.StageStateAwaitingApproval)})
		f.seedTrainRow(mcvHead, mergeCandidateResultFailed, "")
		if !f.s.mergeQueueVerifyFailedRouted(ctx, f.runID, mcvHead) {
			t.Fatal("routed = false, want true: the depth-1 red's D6 route stands")
		}
	})

	// Eject route scan, window: a train row at C between the depth-1 red and
	// its route would close the route window on the same stage.
	t.Run("eject scan, train row at C inside the route window", func(t *testing.T) {
		f := newMCVFixture(t, mcvUndelegatedSpecYAML)
		id := f.impl.ID
		f.seedDepthOneRow(mcvHead, mergeCandidateResultFailed, "")
		f.seedTrainRow(mcvOtherHead, mergeCandidateResultFailed, "")
		f.appendRow(&id, CategoryStageFixupTriggered, fixupTriggerAnchors{Delegated: mergeCandidateDelegatedRule,
			PriorState: string(run.StageStateAwaitingApproval)})
		if !f.s.mergeQueueVerifyFailedRouted(ctx, f.runID, mcvHead) {
			t.Fatal("routed = false, want true: a train row never closes the depth-1 route window")
		}
	})

	// Restart re-dispatch count: a train runner_failed row at H itself would
	// make two, so the at-most-once bound would refuse.
	t.Run("resume-verifying mergeQueueRedispatchEligible", func(t *testing.T) {
		f := newMCVFixture(t, mcvUndelegatedSpecYAML)
		reason := mergeCandidateRunnerFailedReasonPrefix + " the runner exited"
		f.seedDepthOneRow(mcvHead, mergeCandidateResultNotExecuted, reason)
		f.seedTrainRow(mcvHead, mergeCandidateResultNotExecuted, reason)
		now := time.Now()
		e := mergequeue.Entry{ID: uuid.New(), RunID: f.runID, Repo: "x/y", BaseRef: mcvBaseRef,
			AnchoredHeadSHA: mcvHead, MergeIntentAt: &now, State: mergequeue.StateLive, Phase: mergequeue.PhaseVerifying}
		verdict := &mergeCandidateVerifiedPayload{HeadSHA: mcvHead, Result: mergeCandidateResultNotExecuted, Reason: reason}
		ok, why, err := f.s.mergeQueueRedispatchEligible(ctx, e, verdict)
		if err != nil {
			t.Fatalf("err = %v", err)
		}
		if !ok || strings.Contains(why, "runner_failed not_executed verdicts") {
			t.Errorf("eligible = %v why = %q, want eligible: the train row is never counted", ok, why)
		}
	})
}

// TestDetectStaleMergeCandidatePass_IgnoresTrainTrigger (#5648 R9): a live
// train trigger expecting the candidate commit C sits on the pending
// implement stage while the run head is H. Mechanism: without the fence its
// expected head C differs from the producer head H, so detect reports it
// stale and a producer would settle a train pass as a depth-1 supersession.
func TestDetectStaleMergeCandidatePass_IgnoresTrainTrigger(t *testing.T) {
	f := newMCVFixture(t, mcvUndelegatedSpecYAML)
	id := f.impl.ID
	f.appendRow(&id, CategoryStageMergeCandidateVerifyTriggered, trainTrigger(mcvOtherHead, mcvCandidateID))
	f.impl.State = run.StageStatePending
	stale, err := f.s.detectStaleMergeCandidatePass(context.Background(), f.runID, uuid.Nil, mcvHead)
	if err != nil || stale != nil {
		t.Fatalf("stale = %+v err = %v, want nil: a train trigger is no stale depth-1 pass", stale, err)
	}
	// Negative control: a depth-1 trigger in the same shape IS stale.
	g := newMCVFixture(t, mcvUndelegatedSpecYAML)
	g.seedTrigger(mcvOtherHead)
	g.impl.State = run.StageStatePending
	if st, err := g.s.detectStaleMergeCandidatePass(context.Background(), g.runID, uuid.Nil, mcvHead); err != nil || st == nil {
		t.Fatalf("depth-1 control: stale = %+v err = %v, want stale", st, err)
	}
}

// mcvVerifiedRows counts the run's merge_candidate_verified rows.
func mcvVerifiedRows(au *auditFake) []audit.ChainAppendParams {
	au.mu.Lock()
	defer au.mu.Unlock()
	var out []audit.ChainAppendParams
	for _, a := range au.appended {
		if a.Category == CategoryMergeCandidateVerified {
			out = append(out, a)
		}
	}
	return out
}

// TestSettleTrainTriggerSuperseded_RestoresGate pins the additive helper and
// its K4 precondition. Each refusal is asserted by COMMITTED state (no
// merge_candidate_verified row, the stage still pending) and by its own
// sentinel; the fenced arm settles the train trigger not_executed with the
// given reason and restores the stage to its review gate.
func TestSettleTrainTriggerSuperseded_RestoresGate(t *testing.T) {
	ctx := context.Background()
	const reason = "superseded_by_head_of_line: the run's entry was admitted as its base's live head"
	setup := func(t *testing.T, tr mergeCandidateVerifyTrigger) (*mcvFixture, *liveTrigger) {
		f := newMCVFixture(t, mcvUndelegatedSpecYAML)
		id := f.impl.ID
		f.appendRow(&id, CategoryStageMergeCandidateVerifyTriggered, tr)
		f.impl.State = run.StageStatePending
		live, err := f.s.liveMergeCandidateTrigger(ctx, f.runID, f.impl.ID)
		if err != nil || live == nil {
			t.Fatalf("live trigger = %+v err = %v", live, err)
		}
		return f, live
	}

	// K4: with the fence check deleted the unfenced call settles the trigger
	// (a verified row appears and the stage is restored).
	t.Run("an unfenced call refuses and writes nothing", func(t *testing.T) {
		f, live := setup(t, trainTrigger(mcvOtherHead, mcvCandidateID))
		_, err := f.s.settleTrainTriggerSuperseded(ctx, f.runID, f.impl, live, reason)
		if !errors.Is(err, errTrainSupersedeUnfenced) {
			t.Fatalf("err = %v, want errTrainSupersedeUnfenced", err)
		}
		if n := len(mcvVerifiedRows(f.au)); n != 0 {
			t.Errorf("verified rows = %d, want 0 (an unfenced call writes nothing)", n)
		}
		if f.impl.State != run.StageStatePending {
			t.Errorf("implement state = %q, want pending (untouched)", f.impl.State)
		}
	})

	t.Run("a depth-1 trigger under the fence refuses and writes nothing", func(t *testing.T) {
		f := newMCVFixture(t, mcvUndelegatedSpecYAML)
		f.seedTrigger(mcvOtherHead)
		f.impl.State = run.StageStatePending
		live, err := f.s.liveMergeCandidateTrigger(ctx, f.runID, f.impl.ID)
		if err != nil || live == nil {
			t.Fatalf("live = %+v err = %v", live, err)
		}
		fctx, unlock, ok := f.s.tryHoldStageAdmission(ctx, f.impl.ID, time.Second)
		if !ok {
			t.Fatal("fence not acquired")
		}
		defer unlock()
		if _, err := f.s.settleTrainTriggerSuperseded(fctx, f.runID, f.impl, live, reason); !errors.Is(err, errTrainSupersedeNotTrain) {
			t.Fatalf("err = %v, want errTrainSupersedeNotTrain", err)
		}
		if n := len(mcvVerifiedRows(f.au)); n != 0 {
			t.Errorf("verified rows = %d, want 0", n)
		}
	})

	t.Run("fenced: settled not_executed and restored to the gate", func(t *testing.T) {
		f, live := setup(t, trainTrigger(mcvOtherHead, mcvCandidateID))
		fctx, unlock, ok := f.s.tryHoldStageAdmission(ctx, f.impl.ID, time.Second)
		if !ok {
			t.Fatal("fence not acquired")
		}
		step, err := f.s.settleTrainTriggerSuperseded(fctx, f.runID, f.impl, live, reason)
		unlock()
		if err != nil || step != mergeCandidateSettled {
			t.Fatalf("step = %s err = %v, want settled", mergeCandidateSettleStepName(step), err)
		}
		rows := mcvVerifiedRows(f.au)
		if len(rows) != 1 {
			t.Fatalf("verified rows = %d, want 1", len(rows))
		}
		var p mergeCandidateVerifiedPayload
		if err := json.Unmarshal(rows[0].Payload, &p); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if p.Result != mergeCandidateResultNotExecuted || p.Reason != reason || p.CandidateID != mcvCandidateID {
			t.Errorf("row = %+v, want not_executed with the given reason on the train candidate", p)
		}
		if f.impl.State != run.StageStateAwaitingApproval {
			t.Errorf("implement state = %q, want awaiting_approval (restored to its gate)", f.impl.State)
		}
		if again, _ := f.s.liveMergeCandidateTrigger(ctx, f.runID, f.impl.ID); again != nil {
			t.Errorf("live trigger after the settle = %+v, want consumed", again)
		}
	})
}

// TestMergeCandidatePassFor_IgnoresTrainTrigger (#5648): a pending implement
// stage whose live trigger is a train trigger is no depth-1 pass, so the run
// list's merge_candidate_pass block is absent. Mechanism: without the fence
// the live trigger is found and the block is built.
func TestMergeCandidatePassFor_IgnoresTrainTrigger(t *testing.T) {
	f := newMCVFixture(t, mcvUndelegatedSpecYAML)
	id := f.impl.ID
	f.appendRow(&id, CategoryStageMergeCandidateVerifyTriggered, trainTrigger(mcvOtherHead, mcvCandidateID))
	f.impl.State = run.StageStatePending
	pass, err := f.s.mergeCandidatePassFor(context.Background(), f.runID)
	if err != nil || pass != nil {
		t.Fatalf("pass = %+v err = %v, want no block for a train pass", pass, err)
	}
	// Negative control: a depth-1 trigger yields the block.
	g := newMCVFixture(t, mcvUndelegatedSpecYAML)
	g.seedTrigger(mcvOtherHead)
	g.impl.State = run.StageStatePending
	if p, err := g.s.mergeCandidatePassFor(context.Background(), g.runID); err != nil || p == nil {
		t.Fatalf("depth-1 control: pass = %+v err = %v, want the block", p, err)
	}
}

// wstSeedTrainTrigger seeds, BY CONSTRUCTION, a live train trigger on the
// watch fixture's implement stage.
func wstSeedTrainTrigger(t *testing.T, f *wstFixture, runID uuid.UUID, impl *run.Stage) {
	t.Helper()
	raw, err := json.Marshal(trainTrigger(mcvOtherHead, mcvCandidateID))
	if err != nil {
		t.Fatal(err)
	}
	if f.aud.rows == nil {
		f.aud.rows = map[uuid.UUID]map[string][]*audit.Entry{}
	}
	if f.aud.rows[runID] == nil {
		f.aud.rows[runID] = map[string][]*audit.Entry{}
	}
	id := impl.ID
	f.aud.rows[runID][CategoryStageMergeCandidateVerifyTriggered] = []*audit.Entry{
		{ID: uuid.New(), RunID: &runID, StageID: &id, Sequence: 1, Category: CategoryStageMergeCandidateVerifyTriggered, Payload: raw},
	}
}

// TestQueuePhase_IgnoresTrainPassStage (#5648): a LIVE verifying entry whose
// newest implement stage carries a live TRAIN trigger has no depth-1 pass
// stage. The watch overlay omits the phase (phase_unavailable,
// run_stages/not_derived), never verifying; the merge-queue read keeps the
// recorded phase with NO verify_* field (#5683's documented difference where
// watch omits). Mechanism: without the fence the running stage derives
// verifying (and the pending one verify_not_dispatched) with
// verify_stage_id set on both surfaces.
func TestQueuePhase_IgnoresTrainPassStage(t *testing.T) {
	for _, st := range []run.StageState{run.StageStateRunning, run.StageStatePending} {
		t.Run(string(st), func(t *testing.T) {
			f := newWatchStatusFixture(t)
			r, impl, _ := headOfLineWireLive(f, st, mergequeue.PhaseVerifying)
			wstSeedTrainTrigger(t, f, r.ID, impl)

			resp, rawQ := headOfLineWireQueueRead(t, f, wstIdentity(""))
			for _, e := range []struct {
				where  string
				phase  string
				fields headOfLineWireFields
			}{{"entries[0]", resp.Bases[0].Entries[0].Phase, resp.Bases[0].Entries[0].headOfLineWireFields},
				{"head_of_line", resp.Bases[0].HeadOfLine.Phase, resp.Bases[0].HeadOfLine.headOfLineWireFields}} {
				if e.phase != string(mergequeue.PhaseVerifying) || e.fields != (headOfLineWireFields{}) {
					t.Errorf("queue read %s = %q %+v, want the recorded phase and no verify_* field:\n%s", e.where, e.phase, e.fields, rawQ)
				}
			}

			raw, m := f.body(wstIdentity(""))
			q, _ := m["merge_queue"].([]any)
			if len(q) != 1 {
				t.Fatalf("watch merge_queue = %v:\n%s", q, raw)
			}
			entries, _ := q[0].(map[string]any)["entries"].([]any)
			if len(entries) != 1 {
				t.Fatalf("watch entries = %v", entries)
			}
			we := entries[0].(map[string]any)
			if _, has := we["phase"]; has || we["phase_unavailable"] != true {
				t.Errorf("watch entry = %v, want the phase omitted with phase_unavailable (a train pass is no depth-1 pass)", we)
			}
			if we["pass_stage_id"] == impl.ID.String() {
				t.Errorf("watch entry = %v, want the train pass stage never named as the entry's pass stage", we)
			}
		})
	}
}

// TestHeadOfLineAdmitPromote_SkipsTrainTrigger (#5648): a LIVE entry's run
// whose queued implement stage carries a live TRAIN trigger is never
// promoted: no head_of_line row, FIFO position 2, order_key NULL (the a3
// held-entry shape). Mechanism: without the fence the entry is LIVE and the
// stage is queued in local-verify:h1, so the promote writes a row and keys
// the stage to position 1.
func TestHeadOfLineAdmitPromote_SkipsTrainTrigger(t *testing.T) {
	f := newHeadOfLineAdmitPG(t, 0)
	f.verifyHolder()
	w1 := f.pass(false)
	f.queued(w1, hostBody("h1"))
	p := f.impl()
	tr := trainTrigger(mcvOtherHead, mcvCandidateID)
	tr.Branch, tr.BaseRef, tr.PriorState = "fishhawk-queue/main/"+mcvCandidateID, "main", ""
	f.appendStageAudit(p, CategoryStageMergeCandidateVerifyTriggered, tr)
	f.q.set(p.RunID, mergequeue.StateLive)
	if pos := f.position(p); pos != 2 {
		t.Fatalf("train pass position = %d, want 2 (FIFO, never promoted)", pos)
	}
	if rows := f.headOfLineRows(); len(rows) != 0 {
		t.Fatalf("head_of_line rows = %+v, want none for a train pass", rows)
	}
	f.assertUnkeyed(p.ID)
}
