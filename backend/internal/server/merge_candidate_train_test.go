package server

import (
	"context"
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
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
	t.Run("depth-1 start against a live train pass at the head is not in_flight", func(t *testing.T) {
		f := newMCVFixture(t, mcvUndelegatedSpecYAML)
		id := f.impl.ID
		f.appendRow(&id, CategoryStageMergeCandidateVerifyTriggered, trainTrigger(mcvHead, mcvCandidateID))
		f.impl.State = run.StageStatePending
		start, _ := f.start(t, mcvHead, mergeCandidateCauseBaseAdvance, mcvOperator())
		if start != nil && start.State == mergeCandidateStateInFlight {
			t.Fatalf("start = %+v: a train pass answered a depth-1 start as in_flight", start)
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
