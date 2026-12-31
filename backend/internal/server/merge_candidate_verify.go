package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/auditcomplete"
	"github.com/kuhlman-labs/fishhawk/backend/internal/delegation"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
)

// ADR-090 (E83.33 / #4018): Fishhawk verifies the MERGE CANDIDATE, not the
// branch. This file is the backend core every producer and consumer shares:
//
//   - startMergeCandidateVerifyPass records the durable trigger and re-opens
//     the implement stage for a runner VERIFY-ONLY pass (D3), with its own
//     per-head idempotency and never touching the fix-up budget;
//   - resolveMergeCandidateVerifyTrigger serves the LIVE trigger to the
//     runner, consumed by a later merge_candidate_verified row;
//   - recordMergeCandidateVerified writes the head-bound result;
//   - maybeRecoverMergeCandidateVerifyFailure keeps a crashed pass from
//     wedging its head as permanently in flight;
//   - refuseMergeCandidatePassToIncapableRunner settles a pass a stale
//     runner fetched without the merge-candidate-verify capability (#4183);
//   - mergeCandidateVerifyState is the ONE predicate the merge gate, the
//     rebase producer and the decomposed-parent hold read (D2, D4); ADR-142
//     amends D2 so an acceptance scenario-corpus commit keeps a recorded
//     requirement and needs exact-head evidence (scenarioCommitObligation);
//   - routeMergeCandidateFailure applies D6 to a red result;
//   - voidFailedMergeCandidateVerdict voids a failed head's verdict for the
//     operator's verify-only re-run (#4391), making it re-triggerable; the
//     in-place conversion of a queued D6 fix-up lives in
//     merge_candidate_rerun.go;
//   - merge_candidate_supersede.go settles a STALE undispatched pass (its
//     trigger's head superseded by a later recorded head write) as
//     not_executed, pinned to the exact trigger it checked (#4811), for the
//     queue's held / not_queued answers and the host-dispatch marker.

// CategoryStageMergeCandidateVerifyTriggered is the durable trigger that
// re-opens the implement stage for a verify-only merge-candidate pass (ADR-090
// D3). It is BOTH the runner's instruction (served on the prompt response) and
// the per-head in-flight marker. It is a distinct category from
// stage_fixup_triggered and stage_conflict_resolution_triggered, so the pass
// can neither read nor spend either budget. INTERNAL: not an issue-comment
// surface.
const CategoryStageMergeCandidateVerifyTriggered = "stage_merge_candidate_verify_triggered"

// CategoryMergeCandidateVerified records the result of one pass, bound to
// EXACTLY one head SHA (D2). A same-stage entry at or after a trigger CONSUMES
// it, whatever the result. INTERNAL: not an issue-comment surface.
const CategoryMergeCandidateVerified = "merge_candidate_verified"

// Merge-candidate pass causes: which Fishhawk write produced the head (D2).
// base_advance also covers an operator-vouched head that brought in base
// commits (ADR-090 D8 Amendment 1, #4368).
//
// train_candidate (ADR-150 D3, #5647) is a speculative merge-train candidate
// pass: its head is the candidate commit C(k), never the run head H(k), and
// its trigger carries the candidate_id and diff_base_sha (= C(k-1)) anchors.
// classifyMergeCandidateHead never assigns it, and mergeCandidateQueueSerialized
// does not route it, so a candidate pass never takes the ADR-092 held-pass
// queue or its D2 re-anchor.
const (
	mergeCandidateCauseBaseAdvance        = "base_advance"
	mergeCandidateCauseConflictResolution = "conflict_resolution"
	mergeCandidateCauseFanIn              = "fan_in"
	mergeCandidateCauseTrainCandidate     = "train_candidate"
)

// Values of a merge_candidate_verified row's runner_train_capability key
// (ADR-150 D3, #5647). present: the report request advertised the
// merge-candidate-train-verify capability (a SELF-ASSERTED observation, not
// proof). absent: a train pass was refused to a runner that did not.
const (
	mergeCandidateTrainCapabilityPresent = "present"
	mergeCandidateTrainCapabilityAbsent  = "absent"
)

// mergeCandidateReasonCapabilityAbsent leads the not_executed reason of a train
// pass refused to a runner lacking the train capability, and the refusal of a
// re-start of that candidate (ADR-150 D3: the candidate is never re-triggered).
const mergeCandidateReasonCapabilityAbsent = "capability_absent"

// mergeCandidateReasonSupersededByHeadOfLine leads the not_executed reason of
// an undispatched train pass a depth-1 start superseded (ADR-150 D3, #5648 R5).
const mergeCandidateReasonSupersededByHeadOfLine = "superseded_by_head_of_line"

// Recorded pass results (D3). not_executed means the pass did not reach a
// verdict (head moved, infrastructure, a crashed runner); the head may be
// re-triggered.
const (
	mergeCandidateResultPassed      = "passed"
	mergeCandidateResultFailed      = "failed"
	mergeCandidateResultNotExecuted = "not_executed"
)

// Verify states mergeCandidateVerifyState reports for a head. Each is spelled
// as an alias of the auditcomplete seam (ADR-090 Amendment A2, #5409), so the
// merge gate and the fishhawk_audit_complete merge-candidate rule share one
// spelling and a rename on either side is a compile error.
const (
	mergeCandidateStateNotRequired = string(auditcomplete.MergeCandidateNotRequired)
	mergeCandidateStateUnverified  = string(auditcomplete.MergeCandidateUnverified)
	mergeCandidateStateInFlight    = string(auditcomplete.MergeCandidateInFlight)
	mergeCandidateStatePassed      = string(auditcomplete.MergeCandidatePassed)
	mergeCandidateStateFailed      = string(auditcomplete.MergeCandidateFailed)
)

// mergeCandidateOutputTailMax bounds the stored output tail. The runner
// already redacts and bounds it; the server re-bounds so a misbehaving
// reporter cannot grow the audit chain.
const mergeCandidateOutputTailMax = 4096

// mergeCandidateFailuresMax bounds the stored failure-signal excerpt (#4250),
// keeping its HEAD (the earliest failures first). The runner already redacts
// and bounds it to the same 8 KiB; the server re-bounds so a misbehaving
// reporter cannot grow the audit chain.
const mergeCandidateFailuresMax = 8192

// The stored failure summary's bounds (#4250): entries per list and bytes per
// entry. They MIRROR the runner parser's caps (verifyFailureParseMaxEntries /
// verifyFailureParseMaxEntryBytes), so a well-behaved report is stored as
// shipped; the server re-bounds so a misbehaving reporter cannot grow the
// chain, and sets lossy when it cut anything.
const (
	mergeCandidateSummaryMaxEntries    = 10
	mergeCandidateSummaryMaxEntryBytes = 200
)

// mergeCandidateSystemSubject is the in-process identity a non-request write
// (the fan-in hold's trigger) and the D6 routed fix-up act under.
const mergeCandidateSystemSubject = "system:merge-candidate-verify"

// mergeCandidateDelegatedRule labels the routed fix-up's stage_fixup_triggered
// row. It is deliberately NOT the knob's convergent_concerns condition: D6
// routes on the delegation being DECLARED, and that condition was never
// evaluated for this route.
const mergeCandidateDelegatedRule = "merge_candidate_verify_failed"

// mergeCandidateFixupRoute is named by every D6 refusal, so an operator reading
// any arm learns the same next step.
const mergeCandidateFixupRoute = "Route a fix-up with fishhawk_fixup_stage on the implement stage, then re-verify the new head."

var (
	errMergeCandidateInvalidResult  = errors.New("merge_candidate_result must be one of passed, failed, not_executed")
	errMergeCandidateNoLiveTrigger  = errors.New("no live merge-candidate verify trigger for this stage")
	errMergeCandidateTriggerPayload = errors.New("the live merge-candidate verify trigger payload is malformed or half-populated")
	// errMergeCandidateTriggerReplaced is the pinned record's refusal (#4811
	// R1): the stage's newest trigger is no longer the one the caller checked,
	// so nothing is written and the replacement stays live.
	errMergeCandidateTriggerReplaced = errors.New("the stage's newest merge-candidate verify trigger is no longer the one checked; a replacement is live")
)

// mergeCandidateChainReadError marks a chain READ failure inside a PINNED
// record (#4811, approval condition D3), so a settle can tell an unreadable
// chain from a failed append. Error and Unwrap are the underlying error's.
type mergeCandidateChainReadError struct{ err error }

func (e *mergeCandidateChainReadError) Error() string { return e.err.Error() }
func (e *mergeCandidateChainReadError) Unwrap() error { return e.err }

// mergeCandidateVerifyTrigger is the stage_merge_candidate_verify_triggered
// payload: everything the runner needs (branch, base ref, expected head, the
// declared command) plus the pre-pass gate state the failure recovery
// restores. PriorState and ReparkedReviewStageID mirror the conflict-
// resolution trigger's restore anchors so run.RestoreFixupStage applies.
type mergeCandidateVerifyTrigger struct {
	Branch                string `json:"branch"`
	BaseRef               string `json:"base_ref"`
	ExpectedHeadSHA       string `json:"expected_head_sha"`
	Cause                 string `json:"cause"`
	VerifyCommand         string `json:"verify_command"`
	PriorState            string `json:"prior_state,omitempty"`
	ReparkedReviewStageID string `json:"reparked_review_stage_id,omitempty"`
	// SupersedesFixupTriggerSequence is set ONLY by beginSupersededFixupPass
	// (E86.54 / #4391): the stage_fixup_triggered sequence of the queued D6
	// fix-up this pass converted in place. It is what confirms a
	// stage_fixup_superseded marker (confirmedFixupSupersessions); every other
	// producer's trigger omits it.
	SupersedesFixupTriggerSequence int64 `json:"supersedes_fixup_trigger_sequence,omitempty"`
	// CandidateID and DiffBaseSHA are the train anchors (ADR-150 D3, #5647):
	// the merge-train candidate identity and the diff base C(k-1) the gate
	// measures against. Set ONLY on a train_candidate trigger, so a depth-1
	// trigger's encoding is byte-identical to today's. The pair's consistency
	// with the cause is part of populated() (mergeCandidateTrainAnchorsConsistent).
	CandidateID string `json:"candidate_id,omitempty"`
	DiffBaseSHA string `json:"diff_base_sha,omitempty"`
}

// populated reports whether the trigger carries every anchor the runner needs.
// A half-populated trigger is treated as NO pass: a runner handed an empty
// expected head or command would report a verdict about nothing. A train
// trigger also needs both train anchors, and a depth-1 trigger must carry
// neither (mergeCandidateTrainAnchorsConsistent). The run package mirrors this
// predicate exactly (run.infraParkMergeCandidateTriggerPopulated).
func (t *mergeCandidateVerifyTrigger) populated() bool {
	return t != nil && t.Branch != "" && t.BaseRef != "" && t.ExpectedHeadSHA != "" &&
		validMergeCandidateCause(t.Cause) && t.VerifyCommand != "" &&
		mergeCandidateTrainAnchorsConsistent(t.Cause, t.CandidateID, t.DiffBaseSHA)
}

// isTrain reports whether the trigger is a train candidate pass (ADR-150 D3).
func (t *mergeCandidateVerifyTrigger) isTrain() bool {
	return t != nil && t.Cause == mergeCandidateCauseTrainCandidate
}

// mergeCandidateTrainAnchorsConsistent is the train consistency rule (ADR-150
// D3, #5647) shared by populated() and beginMergeCandidateVerifyPass: a
// train_candidate cause requires a non-empty candidate id AND a full lowercase
// hex object id diff base (mergeCandidateObjectID); every other cause must
// carry neither anchor. Any other combination is half-populated.
func mergeCandidateTrainAnchorsConsistent(cause, candidateID, diffBaseSHA string) bool {
	if cause == mergeCandidateCauseTrainCandidate {
		return candidateID != "" && mergeCandidateObjectID(diffBaseSHA)
	}
	return candidateID == "" && diffBaseSHA == ""
}

// mergeCandidateObjectID reports whether s is a full lowercase hexadecimal git
// object id: 40 characters (SHA-1) or 64 (SHA-256), what `git rev-parse`
// emits. An abbreviated id, an uppercase id or a ref name is refused, so a
// train diff base always names one fixed commit.
func mergeCandidateObjectID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

func validMergeCandidateCause(c string) bool {
	switch c {
	case mergeCandidateCauseBaseAdvance, mergeCandidateCauseConflictResolution, mergeCandidateCauseFanIn,
		mergeCandidateCauseTrainCandidate:
		return true
	}
	return false
}

func validMergeCandidateResult(r string) bool {
	switch r {
	case mergeCandidateResultPassed, mergeCandidateResultFailed, mergeCandidateResultNotExecuted:
		return true
	}
	return false
}

// mergeCandidateVerifiedPayload is the merge_candidate_verified row. The
// output tail, the failure-signal excerpt (failures) and the failing-name
// summary (failure_summary, #4250) are runner-redacted and server-bounded, and
// they are UNTRUSTED: output_untrusted is always true so every reader frames
// them as data. failures and failure_summary are absent on a passed pass and
// on a report from a runner that predates them.
type mergeCandidateVerifiedPayload struct {
	HeadSHA         string                        `json:"head_sha"`
	Cause           string                        `json:"cause"`
	VerifyCommand   string                        `json:"verify_command"`
	Result          string                        `json:"result"`
	Reason          string                        `json:"reason,omitempty"`
	TriggerSequence int64                         `json:"trigger_sequence"`
	OutputTail      string                        `json:"output_tail,omitempty"`
	Failures        string                        `json:"failures,omitempty"`
	FailureSummary  *mergeCandidateFailureSummary `json:"failure_summary,omitempty"`
	OutputUntrusted bool                          `json:"output_untrusted"`
	// VoidsSequence is set ONLY on an operator re-run's void row (#4391): the
	// chain sequence of the failed merge_candidate_verified row it voids. The
	// void row is itself a not_executed verdict, so every ADR-090 reader
	// already treats the head as re-triggerable without consulting it.
	VoidsSequence int64 `json:"voids_sequence,omitempty"`
	// NotStarted is set ONLY by the server, on a not_executed row for a pass that
	// lost the race to a later stage and never started. Such a row uses up no
	// retry, so it is decided by this field: the reason text may be a runner's.
	NotStarted bool `json:"not_started,omitempty"`
	// GateShape and GateShapeSource (#5498) name the form of an EXECUTED
	// pass. Stamped ONLY on passed and failed rows (mergeCandidateGateShape):
	// "full" with source "contracted", because the runner's merge-candidate
	// report carries no form field and its pass always verifies with a nil
	// (full) package scope, so the row names ADR-090 D3's CONTRACTED form
	// rather than a runner observation. Absent on not_executed rows and on an
	// operator re-run's void row. A runner-reported form (a future source
	// "runner_reported") is a follow-up.
	GateShape       string `json:"gate_shape,omitempty"`
	GateShapeSource string `json:"gate_shape_source,omitempty"`
	// CandidateID and DiffBaseSHA (ADR-150 D3, #5647) are copied from the
	// consumed trigger, so ONLY a train row carries them.
	CandidateID string `json:"candidate_id,omitempty"`
	DiffBaseSHA string `json:"diff_base_sha,omitempty"`
	// RunnerTrainCapability (#5647) is mergeCandidateTrainCapabilityPresent
	// or ...Absent, from mergeCandidateOutputEvidence.TrainCapability; absent
	// from the row when the producer observed nothing. present is the runner's
	// SELF-ASSERTED advertisement, not proof of capability.
	RunnerTrainCapability string `json:"runner_train_capability,omitempty"`
	// PatchCoverageOutcome (#5825, ADR-157 D2(b)) is the pass's
	// nonce-attested patch-coverage outcome, normalized onto the closed set
	// (normalizePatchCoverageOutcome). Stamped ONLY on passed and failed rows
	// (mergeCandidatePatchCoverage), like gate_shape; absent on not_executed
	// rows, on an operator re-run's void row, and when the runner sent none.
	// PRODUCER-ATTESTED by the head tree's own scripts/test, not observed.
	PatchCoverageOutcome string `json:"patch_coverage_outcome,omitempty"`
	// MergeWindowID (ADR-156 W1, #5753) is set ONLY on a not_executed row a
	// slot-grant window refusal settled: the operator merge window that
	// stood. recordMergeCandidateVerifiedEvidenceAt routes such a row to the
	// return to place instead of mergeCandidateQueueOnVerdict, and the restart
	// resume finishes that return if a crash split it (X2).
	MergeWindowID *uuid.UUID `json:"merge_window_id,omitempty"`

	// Source, TransferredFrom, RootHead and Sequence are READ-side
	// annotations newestMergeCandidateVerdict sets; they are never stored on
	// this row. Sequence is the chain sequence of the winning row (the
	// merge_candidate_verified row, or the enforce-mode
	// merge_candidate_verdict_transferred row, #4749).
	Source          string `json:"-"`
	TransferredFrom string `json:"-"`
	RootHead        string `json:"-"`
	Sequence        int64  `json:"-"`
}

// mergeCandidateOutputEvidence is the untrusted verify-output evidence one
// merge_candidate_verified row records: the tail, and (#4250) the
// failure-signal excerpt and the failing-name summary.
//
// TrainCapability (ADR-150 D3, #5647) is NOT runner output: the backend
// derives it (present when the report request advertised the train
// capability, absent when a train pass was refused to a runner lacking it)
// and records it as the row's runner_train_capability. Empty records nothing.
//
// PatchCoverageOutcome (#5825) is the runner-reported, nonce-attested
// patch-coverage outcome; the row records it only for an executed result.
type mergeCandidateOutputEvidence struct {
	Tail                 string
	Failures             string
	Summary              *mergeCandidateFailureSummary
	TrainCapability      string
	PatchCoverageOutcome string
	// MergeWindowID (ADR-156 W1, #5753) is the operator merge window a
	// slot-grant refusal settled the pass under; recorded as the row's
	// merge_window_id. nil records nothing.
	MergeWindowID *uuid.UUID
	// NotStarted: see mergeCandidateVerifiedPayload. No runner report sets it.
	NotStarted bool
}

// mergeCandidateActor is the audit actor a trigger records. Request-bound
// producers pass the operator; non-request producers pass the system kind.
type mergeCandidateActor struct {
	Kind    audit.ActorKind
	Subject string
}

// mergeCandidateSystemActor is the actor for a non-request producer.
func mergeCandidateSystemActor() mergeCandidateActor {
	return mergeCandidateActor{Kind: audit.ActorSystem, Subject: mergeCandidateSystemSubject}
}

// mergeCandidateVerifyParams anchors a pass to one head. CandidateID and
// DiffBaseSHA are the train anchors (ADR-150 D3, #5647): set exactly when
// Cause is train_candidate (mergeCandidateTrainAnchorsConsistent).
type mergeCandidateVerifyParams struct {
	Branch      string
	BaseRef     string
	HeadSHA     string
	Cause       string
	CandidateID string
	DiffBaseSHA string
}

// isTrain reports whether the params start a train candidate pass.
func (p mergeCandidateVerifyParams) isTrain() bool {
	return p.Cause == mergeCandidateCauseTrainCandidate
}

// mergeCandidateVerifyStart is a successful start answer. State is in_flight
// when a pass is live for the head (Triggered says whether THIS call appended
// it), passed/failed when a verdict is already recorded for the head (nothing
// started), or not_required when no verify command is declared (D4).
//
// With the ADR-092 queue wired, State may also be held: the pass waits behind
// its base's live pass (Position is its 1-based place, LiveRunID the run
// holding the line) and nothing was started.
type mergeCandidateVerifyStart struct {
	State     string
	StageID   uuid.UUID
	Triggered bool
	Position  int
	LiveRunID *uuid.UUID
	// SupersededFixupSequence is set ONLY by begin's SUPERSEDED-FIX-UP arm
	// (#4391): the queued D6 fix-up trigger this start converted in place.
	SupersededFixupSequence int64
}

// mergeCandidateVerifyRefusal is the negative answer: no pass could be
// started, and why. Reason is always populated.
type mergeCandidateVerifyRefusal struct {
	Reason string
	// Public is optional server-authored guidance. Reason may contain
	// private store or forge diagnostics and is never its fallback.
	Public string
	// Transient marks a refusal the next start may not repeat (#4391, approval
	// condition C1: begin's SUPERSEDED-FIX-UP arm could not acquire the stage
	// admission fence within its bound). The queue admission returns such an
	// entry to held at its place instead of ejecting it.
	Transient bool
	// CapabilityAbsent marks the train no-re-trigger refusal (ADR-150 D3,
	// #5647): the candidate's newest verdict is a capability_absent settle, so
	// it is never re-triggered. It is never Transient.
	CapabilityAbsent bool
}

func publicVerifyRefusal(text string) *mergeCandidateVerifyRefusal {
	return &mergeCandidateVerifyRefusal{Reason: text, Public: text}
}

func busyVerifyFence(reason string) *mergeCandidateVerifyRefusal {
	return &mergeCandidateVerifyRefusal{Transient: true, Reason: reason, Public: reason}
}

// The barrier describes only the trigger transaction. A preceding operator
// void may already have committed, so never claim nothing was written.
func verifyWindowRefusal(err error) *mergeCandidateVerifyRefusal {
	refusal := mergeWindowBarrierRefusal(err)
	if refusal != nil {
		refusal.Public = mergeWindowReasonBarrier + ": wait for the merge window to close"
		var barrier *mergequeue.MergeWindowBarrierError
		if errors.As(err, &barrier) {
			refusal.Public = fmt.Sprintf("%s: wait for operator merge window %s (pull request #%d) to close", mergeWindowReasonBarrier, barrier.Window.ID, barrier.Window.PRNumber)
		}
	}
	return refusal
}

// startMergeCandidateVerifyPass authorizes a verify-only pass for one head
// (ADR-090 D3), mirroring startConflictResolutionPass with three differences:
// it is context-based with an EXPLICIT actor (the fan-in hold has no request),
// its idempotency is PER HEAD rather than a ceiling, and it short-circuits to
// not_required when the workflow declares no verify command (D4).
//
// ORDERING IS APPEND-THEN-REOPEN for the reason the conflict pass documents: a
// failed append must leave the implement stage untouched, because a re-opened
// stage with no trigger is dispatched as an ORDINARY implement re-run. A failed
// re-open after a successful append is settled by a not_executed row so the
// head is not wedged as in flight with nothing running.
//
// The re-open hands run.FixupStage the pass's OWN counts (0 prior, max 1,
// ceiling 1), so the fix-up counter is never read or spent.
//
// The re-open also sets TolerateUndispatchedAcceptance (#4785): a pass
// re-opens implement while a never-dispatched (`pending`) acceptance stage
// waits ahead of review — the decomposed-parent acceptance hold, where the
// orchestrator keeps acceptance pending until the consolidated head's fan-in
// verify settles. It is not cause-restricted: mergeCandidateVerifyState can
// report another cause (e.g. base_advance) for the consolidated head, and a
// cause-restricted tolerance would wedge the hold. No review is re-parked
// there. Only the proven direct first-round path may also pass a host
// park (#5920). Its preview rechecks the ordered layout and supplies the
// same restoration anchors and options as the subsequent mutation.
//
// ADR-092 (#4200): with Config.MergeQueue (and a forge) wired, a serialized
// cause (base_advance, conflict_resolution) is routed through the held-pass
// queue (serializeMergeCandidateVerifyPass, merge_candidate_queue.go) instead
// of starting at once; fan_in and an unwired queue take the direct start
// below unchanged.
//
// #4811: a held or not_queued queue answer starts nothing, but it first
// settles an older UNDISPATCHED pass whose head the run has since moved past
// (answerQueuedWithoutPass, merge_candidate_supersede.go), so the slot waiter
// cannot dispatch it stale; an unreadable stage list or chain turns that
// answer into a refusal. Begin's PENDING REPLACEMENT arm still re-targets a
// pending pass when the run holds the line, now under the implement stage's
// admission fence.
func (s *Server) startMergeCandidateVerifyPass(ctx context.Context, runID uuid.UUID,
	p mergeCandidateVerifyParams, actor mergeCandidateActor) (*mergeCandidateVerifyStart, *mergeCandidateVerifyRefusal) {
	if s.mergeCandidateQueueRoutes(p, actor) {
		return s.serializeMergeCandidateVerifyPass(ctx, runID, p, actor)
	}
	return s.beginMergeCandidateVerifyPass(ctx, runID, p, actor)
}

// trainStartAfterLiveRead is a TEST-ONLY seam (#5648 S2): when set, a train
// start calls it right after its live-trigger read, so a test can interleave
// two concurrent starts inside the authorization interval. Nil in production.
var trainStartAfterLiveRead func()

type mergeCandidatePreparation struct {
	ctx     context.Context
	release func()
	run     *run.Run
	stages  []*run.Stage
	impl    *run.Stage
}

// prepareMergeCandidateVerify holds implement, then (for a first-round
// exception) acceptance. The caller must release before dispatch or Advance.
// The returned context carries BOTH markers through nested starts. Reload
// under the fences so a moved stage cannot inherit a different stage's lock.
func (s *Server) prepareMergeCandidateVerify(ctx context.Context, runID, implID uuid.UUID, acc *run.Stage) (*mergeCandidatePreparation, *mergeCandidateVerifyRefusal) {
	held, unlockImpl, ok := s.tryHoldStageAdmission(ctx, implID, stageAdmissionTryWait)
	if !ok {
		return nil, busyVerifyFence("implement admission fence is busy, retry the start")
	}
	release := unlockImpl
	if acc != nil {
		var unlockAcc func()
		held, unlockAcc, ok = s.tryHoldStageAdmission(held, acc.ID, stageAdmissionTryWait)
		if !ok {
			unlockImpl()
			return nil, busyVerifyFence("acceptance admission fence is busy, retry the start")
		}
		release = func() { unlockAcc(); unlockImpl() }
	}
	refuse := func(reason string) (*mergeCandidatePreparation, *mergeCandidateVerifyRefusal) {
		release()
		return nil, &mergeCandidateVerifyRefusal{Reason: reason}
	}
	r, err := s.cfg.RunRepo.GetRun(held, runID)
	if err != nil {
		s.cfg.Logger.WarnContext(ctx, "refresh run for verify", "run_id", runID, "error", err)
		return refuse("refresh run for verify failed")
	}
	rows, err := s.cfg.RunRepo.ListStagesForRun(held, runID)
	if err != nil {
		s.cfg.Logger.WarnContext(ctx, "refresh stages for verify", "run_id", runID, "error", err)
		return refuse("refresh stages for verify failed")
	}
	impl := consolidatedImplementStage(rows)
	if impl == nil || impl.ID != implID || impl.RunID != runID {
		return refuse("implement stage changed during verify admission")
	}
	if acc != nil {
		_, fresh := run.FirstFanInStages(rows)
		if fresh == nil || fresh.ID != acc.ID {
			return refuse("first fan-in layout changed during verify admission")
		}
	}
	return &mergeCandidatePreparation{held, release, r, rows, impl}, nil
}

// mergeCandidateReasonLaterStageAtWork leads the not_executed reason of a pass
// that never started because a later stage went to work after its trigger. The
// text is for people; the row's not_started field is what decides.
const mergeCandidateReasonLaterStageAtWork = "later_stage_at_work"

// laterStageNextStep ends the text for a person who takes over a fix-up that was
// refused for a stage at work. The refusal before it names the stage.
const laterStageNextStep = ". Then route the fix-up with fishhawk_fixup_stage."

// laterStageAtWork reports that an implement stage was not reopened because a
// stage after it is at work (ADR-115 D1). That is a reason to wait, never a
// failure: a caller that acts by itself changes and spends nothing and tries
// again.
func laterStageAtWork(err error) bool {
	return errors.As(err, new(run.LaterStageAtWorkError))
}

// heldByStageOrder reports that a retry was refused by the order of the stages, in
// either direction: a later stage is at work, or the retry would resume child runs
// behind an unfinished implement stage. Nothing has failed; the caller waits.
func heldByStageOrder(err error) bool {
	var ahead run.ImplementNotFinishedError
	return laterStageAtWork(err) || errors.As(err, &ahead)
}

// previewMergeCandidateVerify is the forge-free structural check shared by
// begin, the operator preflight and run advice. Only the original start can
// rely on #4785 alone. Early retries must prove the exception instead.
func (s *Server) previewMergeCandidateVerify(ctx context.Context, implID uuid.UUID, first, toleratePending bool) (*run.FixupDecision, run.FixupOptions, error) {
	opts := run.FixupOptions{PriorPassCount: 0, MaxPasses: 1, HardCeiling: 1, TolerateUndispatchedAcceptance: toleratePending, AdmitFirstFanIn: first}
	preview, err := run.PreviewFixupStage(ctx, s.cfg.RunRepo, implID, opts)
	return preview, opts, err
}

type fanInTipChanged string

func (e fanInTipChanged) Error() string { return string(e) }

// A first-round D5 pass executes directly as fan_in, even when the head
// classifies as base_advance. Bind the admission to the same live tip as D5.
func (s *Server) validateFirstFanInTip(ctx context.Context, r *run.Run, p mergeCandidateVerifyParams) error {
	if p.Branch != orchestrator.ConsolidatedBranch(r.ID) || p.Cause != mergeCandidateCauseFanIn {
		return errors.New("first fan-in requires the consolidated branch and fan_in cause")
	}
	base, head, reason, err := s.firstFanInTip(ctx, r)
	if err != nil {
		return err
	}
	if reason != "" {
		return fmt.Errorf("first fan-in compare unavailable: %s", reason)
	}
	if p.BaseRef != base || p.HeadSHA != head {
		return fanInTipChanged(fmt.Sprintf("first fan-in base or tip changed (now %s at %s), retry on the current consolidated head", base, head))
	}
	return nil
}

// beginMergeCandidateVerifyPass is the direct start: the trigger append and
// the implement-stage re-open (or, for a pending pass, the trigger
// REPLACEMENT). The queue's admission calls it for the admitted head.
func (s *Server) beginMergeCandidateVerifyPass(ctx context.Context, runID uuid.UUID,
	p mergeCandidateVerifyParams, actor mergeCandidateActor) (*mergeCandidateVerifyStart, *mergeCandidateVerifyRefusal) {
	if s.cfg.RunRepo == nil || s.cfg.AuditRepo == nil {
		return nil, &mergeCandidateVerifyRefusal{Reason: "no run/audit repository is wired, so no merge-candidate verify pass can be authorized"}
	}
	if p.Branch == "" || p.BaseRef == "" || p.HeadSHA == "" || !validMergeCandidateCause(p.Cause) {
		return nil, &mergeCandidateVerifyRefusal{Reason: "the run branch, base ref, head sha or cause could not be resolved, so no merge-candidate verify pass can be anchored"}
	}
	// ADR-150 D3 (#5647): the train anchors must agree with the cause, by the
	// same rule populated() applies, so begin never appends a trigger the
	// resolver would refuse to serve.
	if !mergeCandidateTrainAnchorsConsistent(p.Cause, p.CandidateID, p.DiffBaseSHA) {
		return nil, &mergeCandidateVerifyRefusal{Reason: fmt.Sprintf(
			"the merge-candidate verify params are inconsistent (cause %q, candidate_id %q, diff_base_sha %q): a train_candidate pass needs a candidate id and a full lowercase object-id diff base, and any other cause must carry neither; nothing was written",
			p.Cause, p.CandidateID, p.DiffBaseSHA)}
	}
	if actor.Subject == "" {
		return nil, &mergeCandidateVerifyRefusal{Reason: "no actor was supplied for the merge-candidate verify trigger"}
	}
	runRow, err := s.cfg.RunRepo.GetRun(ctx, runID)
	if err != nil {
		return nil, &mergeCandidateVerifyRefusal{Reason: "the run could not be read (" + err.Error() + ")"}
	}

	// Preserve the ordinary D4 short circuit without any stage reads.
	var command string
	if p.Cause != mergeCandidateCauseFanIn {
		command, _, _ = s.resolveVerifyConfig(ctx, runRow, run.StageTypeImplement)
		if command == "" {
			return &mergeCandidateVerifyStart{State: mergeCandidateStateNotRequired}, nil
		}
	}

	// D5 takes both admission locks before the live-trigger and verdict
	// reads. Keep #4785's pending-only tolerance for ordinary starts.
	stages, err := s.cfg.RunRepo.ListStagesForRun(ctx, runID)
	if err != nil {
		return nil, &mergeCandidateVerifyRefusal{Reason: "list stages for verify: " + err.Error()}
	}
	impl := consolidatedImplementStage(stages)
	first := false
	if candidate, acc := run.FirstFanInStages(stages); candidate != nil && p.Cause == mergeCandidateCauseFanIn {
		prepared, refusal := s.prepareMergeCandidateVerify(ctx, runID, candidate.ID, acc)
		if refusal != nil {
			return nil, refusal
		}
		defer prepared.release()
		ctx, runRow, impl = prepared.ctx, prepared.run, prepared.impl
		stages = prepared.stages
		first, err = orchestrator.FirstConsolidatedReviewPending(ctx, s.cfg.RunRepo, s.cfg.AuditRepo, runRow, stages)
		if err != nil {
			return nil, &mergeCandidateVerifyRefusal{Reason: "check first fan-in: " + err.Error()}
		}
	}
	if p.Cause == mergeCandidateCauseFanIn {
		decl, err := firstFanInSpec(runRow)
		if first && err != nil {
			return nil, &mergeCandidateVerifyRefusal{Reason: err.Error()}
		}
		command = fanInCommand(decl)
		if command == "" {
			return &mergeCandidateVerifyStart{State: mergeCandidateStateNotRequired}, nil
		}
	}
	if impl == nil {
		return nil, &mergeCandidateVerifyRefusal{Reason: "the run has no implement stage to re-open, so no merge-candidate verify pass can be started"}
	}
	if first {
		if err := s.validateFirstFanInTip(ctx, runRow, p); err != nil {
			if changed, ok := err.(fanInTipChanged); ok {
				return nil, publicVerifyRefusal(string(changed))
			}
			return nil, &mergeCandidateVerifyRefusal{Reason: err.Error()}
		}
		state, err := s.firstFanInVerifyState(ctx, runRow, impl.ID, p.HeadSHA, command, nil)
		if err != nil {
			return nil, &mergeCandidateVerifyRefusal{Reason: "read first fan-in state: " + err.Error()}
		}
		if state.State == mergeCandidateStateNotRequired {
			return &mergeCandidateVerifyStart{State: state.State}, nil
		}
	}

	// TRAIN START FENCE (ADR-150 D3, #5648 S2). A train start takes the
	// implement stage's admission fence FIRST and holds it across the whole
	// authorization interval — the live-trigger read, the verdict read, the
	// append (which runs inside StartCandidatePass's base-locked transaction)
	// and the FixupStage re-open, plus any reopen_failed settle — by
	// re-entering begin on the marked context, exactly as the pending-
	// replacement arm does. Without it two concurrent starts for one candidate
	// both read no live trigger, both append, and the loser's re-open refusal
	// settles the winner's trigger reopen_failed. A busy fence is a Transient
	// refusal with nothing written; the next pump retries. With no
	// Orchestrator there is no fence (holdStageAdmission takes nothing) and
	// the train pump starts no pass.
	if p.isTrain() && s.cfg.Orchestrator != nil && !stageAdmissionHeldBy(ctx, impl.ID) {
		fctx, unlock, acquired := s.tryHoldStageAdmission(ctx, impl.ID, stageAdmissionTryWait)
		if !acquired {
			return nil, busyVerifyFence(fmt.Sprintf(
				"the implement stage %s's admission fence is busy (a host dispatch, a stale-pass settle or another start holds it), so train candidate %s was not started at %s; nothing was written; the next queue pump retries",
				impl.ID, p.CandidateID, p.HeadSHA))
		}
		defer unlock()
		return s.beginMergeCandidateVerifyPass(fctx, runID, p, actor)
	}

	// PER-HEAD IDEMPOTENCE. A live pass for this head is returned as-is; a
	// recorded passed/failed verdict starts nothing; not_executed (or nothing)
	// falls through to a fresh trigger (a train start within K1's retry
	// bound, below). The live match is also CANDIDATE-aware
	// (ADR-150 D3, #5647): a live train pass answers in_flight only to a start
	// naming the same candidate_id (a depth-1 pass and a depth-1 start both
	// name none) and the same diff base (#5648: the ADR-150 D3 three-part key
	// (C(k), candidate_id, diff_base_sha)).
	live, err := s.liveMergeCandidateTrigger(ctx, runID, impl.ID)
	if err != nil {
		return nil, &mergeCandidateVerifyRefusal{Reason: "the merge-candidate verify chain could not be read (" + err.Error() + "); refusing to authorize a pass on an uncertain state"}
	}
	if p.isTrain() && trainStartAfterLiveRead != nil {
		trainStartAfterLiveRead()
	}
	if live != nil && live.payload.ExpectedHeadSHA == p.HeadSHA && live.payload.CandidateID == p.CandidateID &&
		live.payload.DiffBaseSHA == p.DiffBaseSHA {
		return &mergeCandidateVerifyStart{State: mergeCandidateStateInFlight, StageID: impl.ID}, nil
	}
	// A depth-1 start reads the newest DEPTH-1 verdict for the head (train
	// rows are fenced out); a train start reads only rows on its own
	// three-part key, so a verdict for another candidate or diff base is
	// never reused (#5648).
	var verdict *mergeCandidateVerifiedPayload
	if p.isTrain() {
		verdict, err = s.newestTrainCandidateVerdict(ctx, runID, p.HeadSHA, p.CandidateID, p.DiffBaseSHA)
	} else {
		verdict, err = s.newestMergeCandidateVerdict(ctx, runID, p.HeadSHA)
	}
	if err != nil {
		return nil, &mergeCandidateVerifyRefusal{Reason: "the merge-candidate verify chain could not be read (" + err.Error() + "); refusing to authorize a pass on an uncertain state"}
	}
	if verdict != nil && (verdict.Result == mergeCandidateResultPassed || verdict.Result == mergeCandidateResultFailed) {
		return &mergeCandidateVerifyStart{State: verdict.Result, StageID: impl.ID}, nil
	}
	// NOT RE-TRIGGERED (ADR-150 D3, #5647). A candidate whose pass was settled
	// capability_absent (refused to a runner lacking the train capability) is
	// never re-triggered: ADR-150 D1 clamps the base to depth 1 instead. Every
	// other not_executed train verdict falls through to the K1 retry-bound
	// check below and then a fresh trigger, as ADR-090 D3 re-triggers a
	// not_executed pass.
	if p.isTrain() && verdict != nil && verdict.Result == mergeCandidateResultNotExecuted &&
		verdict.RunnerTrainCapability == mergeCandidateTrainCapabilityAbsent && verdict.CandidateID == p.CandidateID {
		return nil, &mergeCandidateVerifyRefusal{CapabilityAbsent: true, Reason: fmt.Sprintf(
			"%s: train candidate %s at %s was already settled not_executed because the runner did not advertise the merge-candidate-train-verify capability; the candidate is not re-triggered and ADR-150 D1 clamps the base to depth 1 (rebuild bin/fishhawk-runner or bump the runner action pin); nothing was written",
			mergeCandidateReasonCapabilityAbsent, p.CandidateID, p.HeadSHA)}
	}
	// K1 RETRY BOUND, FENCED (ADR-150 D3, #5648). The pump's parked() check
	// reads the chain before it takes the fence, so a concurrent pump can
	// spend the one retry in between. Re-read the candidate's own chain here,
	// under the fence, and refuse — writing nothing — once the bound is spent.
	if p.isTrain() {
		rows, rerr := s.trainRowsForCandidate(ctx, runID, p.CandidateID)
		if rerr != nil {
			return nil, &mergeCandidateVerifyRefusal{Reason: "the merge-candidate verify chain could not be read (" + rerr.Error() + "); refusing to authorize a pass on an uncertain state"}
		}
		if rows.retryBoundReached() { // parked() without its in-flight clause: no third pass either way
			return nil, &mergeCandidateVerifyRefusal{Reason: fmt.Sprintf(
				"train candidate %s at %s was already not executed twice (last: %s); its pass is parked for an operator re-trigger and is not re-triggered; nothing was written",
				p.CandidateID, p.HeadSHA, rows.newest().Reason)}
		}
	}

	// LIVE TRAIN TRIGGER, DEPTH-1 START (ADR-150 D3, #5648 R5). The run's
	// implement stage carries a speculative train pass while a depth-1 start
	// (admission, resume, merge-on-pass re-verify) needs the stage. Its
	// caller ran the admission's advance and head re-anchor BEFORE calling
	// begin, so this arm only decides the stage. Under the implement stage's
	// admission fence: an UNDISPATCHED train pass is settled not_executed
	// superseded_by_head_of_line and the stage restored to its gate, then
	// begin is re-entered so the depth-1 trigger is appended; a dispatched or
	// running train pass, a busy fence or an unfinished settle is a Transient
	// refusal, so the admission un-admits to held at its place. It never
	// answers pass_not_startable. With no Orchestrator there is no fence and
	// no train pass is ever started, so the arm is skipped.
	if live != nil && live.payload.isTrain() && !p.isTrain() && s.cfg.Orchestrator != nil {
		switch impl.State {
		case run.StageStatePending, run.StageStateAwaitingHostDispatch:
			if !stageAdmissionHeldBy(ctx, impl.ID) {
				fctx, unlock, acquired := s.tryHoldStageAdmission(ctx, impl.ID, stageAdmissionTryWait)
				if !acquired {
					return nil, busyVerifyFence(fmt.Sprintf(
						"the implement stage %s's admission fence is busy, so its undispatched train candidate pass %s was not superseded and no depth-1 pass was started for %s; nothing was written",
						impl.ID, live.payload.CandidateID, p.HeadSHA))
				}
				defer unlock()
				return s.beginMergeCandidateVerifyPass(fctx, runID, p, actor)
			}
			reason := fmt.Sprintf("%s: a depth-1 merge-candidate pass (cause %s) for head %s needs the implement stage, so the undispatched train candidate pass %s was superseded; no verify ran",
				mergeCandidateReasonSupersededByHeadOfLine, p.Cause, p.HeadSHA, live.payload.CandidateID)
			step, serr := s.settleTrainTriggerSuperseded(ctx, runID, impl, live, reason)
			if serr != nil || step != mergeCandidateSettled {
				detail := mergeCandidateSettleStepName(step)
				if serr != nil {
					detail += ": " + serr.Error()
				}
				return nil, &mergeCandidateVerifyRefusal{Transient: true, Reason: fmt.Sprintf(
					"superseding the undispatched train candidate pass %s did not finish (%s), so no depth-1 pass was started for %s",
					live.payload.CandidateID, detail, p.HeadSHA)}
			}
			return s.beginMergeCandidateVerifyPass(ctx, runID, p, actor)
		case run.StageStateDispatched, run.StageStateRunning:
			return nil, &mergeCandidateVerifyRefusal{Transient: true, Reason: fmt.Sprintf(
				"the implement stage %s is %s with train candidate pass %s, so no depth-1 pass was started for %s; nothing was written; the entry waits at its place until that pass reports",
				impl.ID, impl.State, live.payload.CandidateID, p.HeadSHA)}
		}
	}

	// PENDING REPLACEMENT (ADR-092 D2). A live pass for an OLDER head whose
	// stage is re-opened but not yet dispatched is superseded in place: the
	// newest trigger is the live one, so appending a replacement for this
	// head (carrying the old trigger's restore anchors) re-targets the pass
	// without a second re-open and keeps the stage's place in its
	// local-verify group. A dispatched or running pass keeps the refusal
	// below: its runner already holds the old trigger.
	//
	// ADR-150 D3 (#5647): the D2 re-anchor never applies to a candidate pass,
	// so a replacement is never appended across a train pass in either
	// direction (a live train trigger, or a train start); the start falls
	// through to the prior-state refusal.
	if live != nil && !live.payload.isTrain() && !p.isTrain() &&
		(impl.State == run.StageStatePending || impl.State == run.StageStateAwaitingHostDispatch) {
		// R1 FENCE (#4811). The supersede settle (merge_candidate_supersede.go)
		// holds this stage's admission fence across detect, record, FailStage
		// and restore, so the replacement takes the same fence: in-process, no
		// replacement lands inside the settle record's read-to-append window.
		// Every read is redone under the fence by re-entering begin on the
		// marked context (depth 1). LOCK ORDER: as holdStageAdmission's — the
		// acquisition is bounded by stageAdmissionTryWait, and a miss is a
		// Transient refusal the queue admission un-admits back to held
		// (approval condition D1), the beginSupersededFixupPass precedent.
		if !stageAdmissionHeldBy(ctx, impl.ID) && s.cfg.Orchestrator != nil {
			fctx, unlock, acquired := s.tryHoldStageAdmission(ctx, impl.ID, stageAdmissionTryWait)
			if !acquired {
				return nil, busyVerifyFence(fmt.Sprintf(
					"the implement stage %s's admission fence is busy (a host dispatch or a stale-pass settle holds it), so the pending pass was not re-targeted and still targets %s; nothing was written; re-invoke fishhawk_rebase_run_branch",
					impl.ID, live.payload.ExpectedHeadSHA))
			}
			defer unlock()
			return s.beginMergeCandidateVerifyPass(fctx, runID, p, actor)
		}
		replacement := mergeCandidateVerifyTrigger{
			Branch:                p.Branch,
			BaseRef:               p.BaseRef,
			ExpectedHeadSHA:       p.HeadSHA,
			Cause:                 p.Cause,
			VerifyCommand:         command,
			PriorState:            live.payload.PriorState,
			ReparkedReviewStageID: live.payload.ReparkedReviewStageID,
		}
		if err := s.appendMergeCandidateTriggerGated(ctx, runID, impl.ID, replacement, actor, p); err != nil {
			if refusal := verifyWindowRefusal(err); refusal != nil { // ADR-156 D3 pending-replacement barrier
				return nil, refusal
			}
			return nil, &mergeCandidateVerifyRefusal{Reason: "recording the replacement merge-candidate verify trigger failed (" + err.Error() + "), so the pending pass still targets " + live.payload.ExpectedHeadSHA}
		}
		s.notifyStatusUpdate(ctx, runID, "merge_candidate_verify_start")
		return &mergeCandidateVerifyStart{State: mergeCandidateStateInFlight, StageID: impl.ID, Triggered: true}, nil
	}

	// UNFINISHED WINDOW REFUSAL (ADR-156 W1, #5753 fix-up F2). No live pass,
	// and the stage is still in the state of a pass an operator merge window
	// refused whose settle stopped after its verdict: complete the stage undo
	// first, so the admission re-opens it from its gate instead of ejecting
	// the entry pass_not_startable.
	if live == nil {
		healed, refusal := s.healMergeWindowRefusalForBegin(ctx, runRow, impl)
		if refusal != nil {
			return nil, refusal
		}
		impl = healed
	}

	// SUPERSEDED-FIX-UP (#4391). No live pass, and the stage is pending or
	// awaiting_host_dispatch behind a queued D6 fix-up the operator's
	// rerun_failed_verify superseded (a stage_fixup_superseded marker names
	// it): convert it in place with a trigger carrying the fix-up's restore
	// anchors, keeping the stage's place. Every producer reaches here (the
	// rerun itself, a plain rebase re-invoke, the fan-in hold, the queue
	// admission), so a marker+void state converts on the next start for this
	// head. Not handled falls through to the prior-state refusal unchanged.
	// A train start never converts a queued fix-up (ADR-150 D3, #5647): the
	// candidate commit is not the run head the fix-up was routed for.
	if live == nil && !p.isTrain() && (impl.State == run.StageStatePending || impl.State == run.StageStateAwaitingHostDispatch) {
		if start, refusal, handled := s.beginSupersededFixupPass(ctx, runID, impl, p, command, actor); handled {
			return start, refusal
		}
	}

	priorState := impl.State
	if priorState != run.StageStateSucceeded && priorState != run.StageStateAwaitingApproval {
		return nil, publicVerifyRefusal(fmt.Sprintf(
			"the implement stage is in state %q; only a stage parked at its review gate (succeeded or awaiting_approval) can be re-opened for a merge-candidate verify pass", priorState))
	}
	// Both rebase and D5 reach this point holding implement then
	// acceptance admission. A first review may have started during the
	// forge reads. Serialize the final proof, preview, trigger and reopen
	// with its recheck and start append. No admission locks below here.
	var unlockReview func()
	if first {
		reviewDispatchMu.Lock()
		unlockReview = sync.OnceFunc(reviewDispatchMu.Unlock)
		defer unlockReview()
		pending, err := orchestrator.FirstConsolidatedReviewPending(ctx, s.cfg.RunRepo, s.cfg.AuditRepo, runRow, stages)
		if err != nil {
			return nil, &mergeCandidateVerifyRefusal{Reason: "recheck first fan-in: " + err.Error()}
		}
		if !pending {
			return nil, publicVerifyRefusal("first consolidated review already started during verify admission")
		}
	}
	// Preview fresh depth-one passes before writing a durable instruction.
	// Keep trains on their existing candidate transaction and gate anchors.
	opts := run.FixupOptions{MaxPasses: 1, HardCeiling: 1, TolerateUndispatchedAcceptance: true}
	reviewStageID := ""
	if !p.isTrain() {
		var preview *run.FixupDecision
		preview, opts, err = s.previewMergeCandidateVerify(ctx, impl.ID, first, true)
		if err != nil {
			// Preserve ADR-156 refusal precedence. A standing window
			// keeps the entry in place even if reopening would also
			// fail. Successful previews still use the atomic barrier.
			if p.Cause != mergeCandidateCauseFanIn {
				base := mergequeue.Base{AccountID: runRow.AccountID, Repo: runRow.Repo, BaseRef: p.BaseRef}
				window, werr := s.mergeWindowStandsFor(ctx, base)
				if werr != nil {
					return nil, &mergeCandidateVerifyRefusal{Transient: true, Reason: "check standing merge window before verify: " + werr.Error()}
				}
				if window != nil {
					return nil, verifyWindowRefusal(&mergequeue.MergeWindowBarrierError{Window: *window})
				}
			}
			return nil, &mergeCandidateVerifyRefusal{Transient: laterStageAtWork(err), Public: "the implement stage could not be re-opened for merge-candidate verify", Reason: "cannot re-open implement for merge-candidate verify: " + err.Error()}
		}
		priorState = preview.PriorState
		if preview.ReparkedReview != nil {
			reviewStageID = preview.ReparkedReview.ID.String()
		}
	} else if priorState == run.StageStateSucceeded {
		if err := run.RefuseReopenBeforeWork(stages, impl); err != nil {
			return nil, &mergeCandidateVerifyRefusal{Transient: true, Public: "the implement stage could not be re-opened for merge-candidate verify", Reason: err.Error()}
		}
		if review := s.openReviewStageFor(ctx, runID); review != nil {
			reviewStageID = review.ID.String()
		}
	}

	trigger := mergeCandidateVerifyTrigger{
		Branch:                p.Branch,
		BaseRef:               p.BaseRef,
		ExpectedHeadSHA:       p.HeadSHA,
		Cause:                 p.Cause,
		VerifyCommand:         command,
		PriorState:            string(priorState),
		ReparkedReviewStageID: reviewStageID,
		CandidateID:           p.CandidateID,
		DiffBaseSHA:           p.DiffBaseSHA,
	}
	if err := s.appendMergeCandidateTriggerGated(ctx, runID, impl.ID, trigger, actor, p); err != nil {
		if refusal := verifyWindowRefusal(err); refusal != nil { // ADR-156 D3 fresh-append barrier
			return nil, refusal
		}
		return nil, &mergeCandidateVerifyRefusal{Reason: "recording the merge-candidate verify trigger failed (" + err.Error() + "), so no pass was authorized and the implement stage was not re-opened"}
	}

	if _, err := run.FixupStage(ctx, s.cfg.RunRepo, impl.ID, opts); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"merge-candidate verify: re-opening the implement stage failed; settling the trigger as not_executed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", impl.ID.String()),
			slog.String("error", err.Error()))
		// Consume the trigger so the head is re-triggerable rather than read
		// as in flight with nothing running. Best-effort: a failed append
		// leaves the live trigger, which the next start for this head answers
		// as in_flight and the reap path recovers (D8).
		reason, ev := "reopen_failed: ", mergeCandidateOutputEvidence{NotStarted: laterStageAtWork(err)}
		if ev.NotStarted {
			reason = mergeCandidateReasonLaterStageAtWork + ": "
		}
		if _, rerr := s.recordMergeCandidateVerifiedEvidence(ctx, runID, impl.ID, mergeCandidateResultNotExecuted,
			reason+err.Error(), ev, audit.ActorSystem, mergeCandidateSystemSubject); rerr != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"merge-candidate verify: settling the un-reopened trigger failed",
				slog.String("run_id", runID.String()),
				slog.String("error", rerr.Error()))
		}
		return nil, &mergeCandidateVerifyRefusal{Transient: laterStageAtWork(err), Public: "the implement stage could not be re-opened for merge-candidate verify", Reason: "re-opening the implement stage for the merge-candidate verify pass failed (" + err.Error() + ")"}
	}

	if first {
		unlockReview()
	}
	s.notifyStatusUpdate(ctx, runID, "merge_candidate_verify_start")
	return &mergeCandidateVerifyStart{State: mergeCandidateStateInFlight, StageID: impl.ID, Triggered: true}, nil
}

// appendMergeCandidateTrigger appends the durable trigger. NOT best-effort: the
// entry is the runner's instruction, so the caller refuses on an error.
func (s *Server) appendMergeCandidateTrigger(ctx context.Context, runID, stageID uuid.UUID,
	trigger mergeCandidateVerifyTrigger, actor mergeCandidateActor) error {
	payload, err := json.Marshal(trigger)
	if err != nil {
		return err
	}
	kind, subject := actor.Kind, actor.Subject
	_, err = s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:        runID,
		StageID:      &stageID,
		Timestamp:    time.Now().UTC(),
		Category:     CategoryStageMergeCandidateVerifyTriggered,
		ActorKind:    &kind,
		ActorSubject: &subject,
		Payload:      payload,
	})
	return err
}

// liveTrigger is a decoded live trigger plus its chain sequence.
type liveTrigger struct {
	payload  mergeCandidateVerifyTrigger
	sequence int64
}

// stageEntries lists a category's entries for one stage, returning the read
// error rather than reading it as "none".
func (s *Server) stageEntriesStrict(ctx context.Context, runID, stageID uuid.UUID, category string) ([]*audit.Entry, error) {
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, category)
	if err != nil {
		return nil, err
	}
	var out []*audit.Entry
	for _, e := range entries {
		if e.StageID != nil && *e.StageID == stageID {
			out = append(out, e)
		}
	}
	return out, nil
}

// liveMergeCandidateTrigger returns the stage's newest trigger when no
// same-stage merge_candidate_verified row has consumed it, or nil. A read
// error is returned; a malformed or half-populated newest trigger is an error
// too, so no caller serves or skips a pass it cannot justify.
func (s *Server) liveMergeCandidateTrigger(ctx context.Context, runID, stageID uuid.UUID) (*liveTrigger, error) {
	triggers, err := s.stageEntriesStrict(ctx, runID, stageID, CategoryStageMergeCandidateVerifyTriggered)
	if err != nil {
		return nil, err
	}
	if len(triggers) == 0 {
		return nil, nil
	}
	newest := triggers[len(triggers)-1]
	verified, err := s.stageEntriesStrict(ctx, runID, stageID, CategoryMergeCandidateVerified)
	if err != nil {
		return nil, err
	}
	if len(verified) > 0 && verified[len(verified)-1].Sequence >= newest.Sequence {
		return nil, nil
	}
	var payload mergeCandidateVerifyTrigger
	if err := json.Unmarshal(newest.Payload, &payload); err != nil || !payload.populated() {
		return nil, errMergeCandidateTriggerPayload
	}
	return &liveTrigger{payload: payload, sequence: newest.Sequence}, nil
}

// resolveMergeCandidateVerifyTrigger returns the LIVE trigger to serve to the
// runner for a stage, or nil. Fails closed (nil) on a read error and on a
// malformed or half-populated payload — the shape of
// resolveConflictResolutionTrigger: serving a pass the backend cannot justify
// is worse than serving none.
func (s *Server) resolveMergeCandidateVerifyTrigger(ctx context.Context, runID, stageID uuid.UUID) *mergeCandidateVerifyTrigger {
	if s.cfg.AuditRepo == nil {
		return nil
	}
	live, err := s.liveMergeCandidateTrigger(ctx, runID, stageID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"merge-candidate verify: trigger unresolvable — serving no pass",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
		return nil
	}
	if live == nil {
		return nil
	}
	return &live.payload
}

// mergeCandidateVerifiedRecord is what recordMergeCandidateVerified reports:
// the trigger the result settled, the result in force, and whether this call
// was an idempotent replay that appended nothing. Ejected is the run's queue
// entry this call's red verdict ejected (nil otherwise): its
// merge_queue_ejected row is DEFERRED to the caller, which writes it after
// routeMergeCandidateFailure (ADR-093 D4, #4297). TrainCapability is the
// row's runner_train_capability (ADR-150 D3, #5647; "" when not recorded),
// the observation the ADR-150 D1 clamp lift reads (#5648).
type mergeCandidateVerifiedRecord struct {
	Trigger         mergeCandidateVerifyTrigger
	Result          string
	Duplicate       bool
	Ejected         *mergequeue.Entry
	TrainCapability string
}

// recordMergeCandidateVerified appends the merge_candidate_verified row for the
// stage's live trigger, consuming it, recording only an output tail. It is
// recordMergeCandidateVerifiedEvidence with no failure evidence — the shape
// every non-report producer (a crashed pass, an incapable runner) writes.
func (s *Server) recordMergeCandidateVerified(ctx context.Context, runID, stageID uuid.UUID,
	result, reason, outputTail string, actorKind audit.ActorKind, actorSubject string) (*mergeCandidateVerifiedRecord, error) {
	return s.recordMergeCandidateVerifiedEvidence(ctx, runID, stageID, result, reason,
		mergeCandidateOutputEvidence{Tail: outputTail}, actorKind, actorSubject)
}

// recordMergeCandidateVerifiedEvidence appends the merge_candidate_verified
// row for the stage's live trigger, consuming it. It refuses an out-of-set
// result and a stage with no live trigger, and it is idempotent per (stage,
// trigger sequence): a runner retry after a 5xx finds the trigger already
// consumed by a row naming the same trigger sequence and appends nothing. Every
// piece of the untrusted evidence is re-bounded before it is stored.
func (s *Server) recordMergeCandidateVerifiedEvidence(ctx context.Context, runID, stageID uuid.UUID,
	result, reason string, ev mergeCandidateOutputEvidence, actorKind audit.ActorKind, actorSubject string) (*mergeCandidateVerifiedRecord, error) {
	return s.recordMergeCandidateVerifiedEvidenceAt(ctx, runID, stageID, 0, result, reason, ev, actorKind, actorSubject)
}

// recordMergeCandidateVerifiedEvidenceAt is recordMergeCandidateVerifiedEvidence
// with an optional PIN (#4811 R1): a non-zero pin is the chain sequence of the
// trigger the caller checked, and the record refuses with
// errMergeCandidateTriggerReplaced — writing nothing — when the stage's newest
// trigger is not that one. It is the ONLY pin check. With a pin, a chain read
// failure is wrapped as mergeCandidateChainReadError. Pin 0 is the unpinned
// record, byte-identical for every existing caller.
func (s *Server) recordMergeCandidateVerifiedEvidenceAt(ctx context.Context, runID, stageID uuid.UUID, pin int64,
	result, reason string, ev mergeCandidateOutputEvidence, actorKind audit.ActorKind, actorSubject string) (*mergeCandidateVerifiedRecord, error) {
	readErr := func(err error) error {
		if pin != 0 {
			return &mergeCandidateChainReadError{err: err}
		}
		return err
	}
	if !validMergeCandidateResult(result) {
		return nil, errMergeCandidateInvalidResult
	}
	if s.cfg.AuditRepo == nil {
		return nil, errors.New("no audit repository is wired")
	}
	triggers, err := s.stageEntriesStrict(ctx, runID, stageID, CategoryStageMergeCandidateVerifyTriggered)
	if err != nil {
		return nil, readErr(err)
	}
	if len(triggers) == 0 {
		return nil, errMergeCandidateNoLiveTrigger
	}
	newest := triggers[len(triggers)-1]
	if pin != 0 && newest.Sequence != pin {
		return nil, errMergeCandidateTriggerReplaced
	}
	var trigger mergeCandidateVerifyTrigger
	if err := json.Unmarshal(newest.Payload, &trigger); err != nil || !trigger.populated() {
		return nil, errMergeCandidateTriggerPayload
	}
	verified, err := s.stageEntriesStrict(ctx, runID, stageID, CategoryMergeCandidateVerified)
	if err != nil {
		return nil, readErr(err)
	}
	if len(verified) > 0 && verified[len(verified)-1].Sequence >= newest.Sequence {
		var prior mergeCandidateVerifiedPayload
		if err := json.Unmarshal(verified[len(verified)-1].Payload, &prior); err == nil &&
			prior.TriggerSequence == newest.Sequence {
			return &mergeCandidateVerifiedRecord{Trigger: trigger, Result: prior.Result, Duplicate: true,
				TrainCapability: prior.RunnerTrainCapability}, nil
		}
		return nil, errMergeCandidateNoLiveTrigger
	}

	gateShape, gateShapeSource := mergeCandidateGateShape(result)
	payload, err := json.Marshal(mergeCandidateVerifiedPayload{
		HeadSHA:         trigger.ExpectedHeadSHA,
		Cause:           trigger.Cause,
		VerifyCommand:   trigger.VerifyCommand,
		Result:          result,
		Reason:          reason,
		TriggerSequence: newest.Sequence,
		OutputTail:      boundMergeCandidateTail(ev.Tail),
		Failures:        boundMergeCandidateFailures(ev.Failures),
		FailureSummary:  boundMergeCandidateFailureSummary(ev.Summary),
		OutputUntrusted: true,
		GateShape:       gateShape,
		GateShapeSource: gateShapeSource,
		// ADR-150 D3 (#5647): only a train trigger carries the anchors, so
		// only a train row does; the capability is the backend's observation.
		CandidateID:           trigger.CandidateID,
		DiffBaseSHA:           trigger.DiffBaseSHA,
		RunnerTrainCapability: ev.TrainCapability,
		PatchCoverageOutcome:  mergeCandidatePatchCoverage(result, ev.PatchCoverageOutcome),
		MergeWindowID:         ev.MergeWindowID,
		NotStarted:            ev.NotStarted,
	})
	if err != nil {
		return nil, err
	}
	kind := actorKind
	subject := actorSubject
	if subject == "" {
		subject = "anonymous"
	}
	if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:        runID,
		StageID:      &stageID,
		Timestamp:    time.Now().UTC(),
		Category:     CategoryMergeCandidateVerified,
		ActorKind:    &kind,
		ActorSubject: &subject,
		Payload:      payload,
	}); err != nil {
		return nil, err
	}
	s.notifyStatusUpdate(ctx, runID, "merge_candidate_verify_settle")
	// E87.2 / #4293 (approval condition C2): a red pass for a head a shadow
	// decision would have transferred to is a FALSE TRANSFER, recorded as an
	// advisory row. The shadow writer runs the same check, so either arrival
	// order is caught.
	if result == mergeCandidateResultFailed {
		s.detectMergeCandidateFalseTransfers(ctx, runID, trigger.ExpectedHeadSHA)
	}
	// ADR-092 D4: the verdict moves the run's live queue entry (ejects a red
	// pass and hands the line on). A duplicate replay returned above, so a
	// runner retry never re-applies it.
	//
	// ADR-156 W1 (#5753): a not_executed row a merge-window refusal settled
	// returns the entry (or candidate) to its pre-pass place instead; it
	// never marks the entry unverified.
	if result == mergeCandidateResultNotExecuted && ev.MergeWindowID != nil { // ADR-156 W1 window-refusal routing
		if rerr := s.mergeCandidateQueueReturnToPrePass(ctx, runID, trigger); rerr != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"merge-candidate queue: returning a merge-window-refused pass to its place failed; the restart resume finishes it",
				slog.String("run_id", runID.String()), slog.String("window_id", ev.MergeWindowID.String()),
				slog.String("error", rerr.Error()))
		}
		return &mergeCandidateVerifiedRecord{Trigger: trigger, Result: result, TrainCapability: ev.TrainCapability}, nil
	}
	if ev.NotStarted && trigger.isTrain() {
		// Nothing runs for the candidate, so an operator merge window must not wait
		// for it. The caller holds the stage admission fence; the pump finishes a
		// step that fails here (returnUnstartedTrainPass).
		if rerr := s.mergeCandidateQueueReturnToPrePass(ctx, runID, trigger); rerr != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"merge-candidate queue: returning a train pass that never started to its place failed; the next pump retries",
				slog.String("run_id", runID.String()), slog.String("error", rerr.Error()))
		}
	}
	// ADR-150 D1 (#5648 R2): a capability observation is stored only when it
	// can change the base's depth answer.
	s.recordTrainCapabilityOutcome(ctx, runID, trigger, result, reason, ev.TrainCapability)
	// TRAIN VERDICT (ADR-150 D3/D6, #5648): the queue verdict hook keys on the
	// live entry's anchored head, so a train verdict — whose head is the
	// candidate commit C(k) — never reaches it. The train pump reads the
	// verdict by candidate_id and D6 acts on it there; the report handler
	// launches that pump after it restores the stage (S3).
	if trigger.isTrain() {
		return &mergeCandidateVerifiedRecord{Trigger: trigger, Result: result, TrainCapability: ev.TrainCapability}, nil
	}
	ejected := s.mergeCandidateQueueOnVerdict(ctx, runID, trigger.ExpectedHeadSHA, result)
	return &mergeCandidateVerifiedRecord{Trigger: trigger, Result: result, Ejected: ejected,
		TrainCapability: ev.TrainCapability}, nil
}

// trainCapabilityOutcomeFor maps a recorded row to the ADR-150 D1 capability
// outcome it evidences, or "" for none: present on an EXECUTED pass (passed
// or failed) whose report advertised the train capability; absent on a train
// pass refused to a runner lacking it (the row's runner_train_capability is
// absent, or a train not_executed reason is capability_absent or
// runner_capability_missing).
func trainCapabilityOutcomeFor(trigger mergeCandidateVerifyTrigger, result, reason, capability string) mergequeue.TrainCapability {
	switch {
	case capability == mergeCandidateTrainCapabilityPresent &&
		(result == mergeCandidateResultPassed || result == mergeCandidateResultFailed):
		return mergequeue.CapabilityPresent
	case capability == mergeCandidateTrainCapabilityAbsent:
		return mergequeue.CapabilityAbsent
	case trigger.isTrain() && result == mergeCandidateResultNotExecuted &&
		(strings.HasPrefix(reason, mergeCandidateReasonCapabilityAbsent) ||
			strings.HasPrefix(reason, mergeCandidateReasonRunnerCapabilityMissing)):
		return mergequeue.CapabilityAbsent
	}
	return ""
}

// recordTrainCapabilityOutcome stores a recorded row's capability outcome
// (trainCapabilityOutcomeFor) through TrainStore.RecordCapabilityOutcome
// (#5648 R2), GUARDED so a depth-1 repository's capability-advertising pass
// never creates a merge_queue_trains row: the record is written only when it
// can change D1's answer — the run's spec declares merge_queue.depth above
// 1, the base already has a train row, or the repository has a stored absent
// outcome a present one would clear. Otherwise nothing further is read and
// nothing is written. Best effort: every error is logged and swallowed.
func (s *Server) recordTrainCapabilityOutcome(ctx context.Context, runID uuid.UUID,
	trigger mergeCandidateVerifyTrigger, result, reason, capability string) {
	outcome := trainCapabilityOutcomeFor(trigger, result, reason, capability)
	if outcome == "" || s.cfg.RunRepo == nil {
		return
	}
	ts, ok := s.cfg.MergeQueue.(mergequeue.TrainStore)
	if !ok {
		return
	}
	warn := func(msg string, err error) {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "merge train: "+msg+"; the capability outcome was not recorded",
			slog.String("run_id", runID.String()), slog.String("outcome", string(outcome)),
			slog.String("error", err.Error()))
	}
	runRow, err := s.cfg.RunRepo.GetRun(ctx, runID)
	if err != nil {
		warn("reading the run failed", err)
		return
	}
	base := mergequeue.Base{AccountID: runRow.AccountID, Repo: runRow.Repo, BaseRef: trigger.BaseRef}
	matters, err := trainCapabilityRecordMatters(ctx, ts, runRow, base)
	if err != nil {
		warn("reading the train state failed", err)
		return
	}
	if !matters {
		return
	}
	if _, err := ts.RecordCapabilityOutcome(ctx, base, outcome); err != nil {
		warn("recording the capability outcome failed", err)
	}
}

// trainCapabilityRecordMatters is recordTrainCapabilityOutcome's guard (R2).
func trainCapabilityRecordMatters(ctx context.Context, ts mergequeue.TrainStore, runRow *run.Run, base mergequeue.Base) (bool, error) {
	if len(runRow.WorkflowSpec) > 0 {
		if parsed, err := spec.ParseBytes(runRow.WorkflowSpec); err == nil && parsed.DeclaredMergeQueueDepth() > 1 {
			return true, nil
		}
	}
	if _, found, err := ts.Train(ctx, base); err != nil || found {
		return found, err
	}
	reading, found, err := ts.CapabilityOutcome(ctx, base.AccountID, base.Repo)
	if err != nil {
		return false, err
	}
	return found && reading.Outcome == mergequeue.CapabilityAbsent, nil
}

// Gate-shape values a merge_candidate_verified row records (#5498).
const (
	mergeCandidateGateShapeFull             = "full"
	mergeCandidateGateShapeSourceContracted = "contracted"
)

// mergeCandidateGateShape is the (gate_shape, gate_shape_source) a recorded
// row carries: ("full", "contracted") for an executed pass (passed or
// failed), ("", "") — both keys omitted — for every other result. The fan-in
// merge-candidate pass is the single full verify a decomposed parent's merge
// rests on (ADR-090 D3/D5), and the slice gate never narrows it.
func mergeCandidateGateShape(result string) (shape, source string) {
	switch result {
	case mergeCandidateResultPassed, mergeCandidateResultFailed:
		return mergeCandidateGateShapeFull, mergeCandidateGateShapeSourceContracted
	}
	return "", ""
}

// mergeCandidatePatchCoverage is the patch_coverage_outcome a recorded row
// carries (#5825): the normalized reported outcome for an executed pass
// (passed or failed, mirroring mergeCandidateGateShape) and "" — the key
// omitted — for every other result. A not_executed row bound no verdict, so
// an outcome the runner sent with it (or with a report the backend demoted to
// not_executed) is not recorded.
func mergeCandidatePatchCoverage(result, reported string) string {
	switch result {
	case mergeCandidateResultPassed, mergeCandidateResultFailed:
		return normalizePatchCoverageOutcome(reported)
	}
	return ""
}

// boundMergeCandidateTail keeps the LAST mergeCandidateOutputTailMax bytes of
// the tail (the end of verify output names the failure), re-validated as
// UTF-8 after the cut.
func boundMergeCandidateTail(tail string) string {
	if len(tail) <= mergeCandidateOutputTailMax {
		return tail
	}
	return strings.ToValidUTF8(tail[len(tail)-mergeCandidateOutputTailMax:], "")
}

// boundMergeCandidateFailures keeps the FIRST mergeCandidateFailuresMax bytes
// of the failure-signal excerpt (its earliest failures), re-validated as
// UTF-8 after the cut.
func boundMergeCandidateFailures(failures string) string {
	if len(failures) <= mergeCandidateFailuresMax {
		return failures
	}
	return strings.ToValidUTF8(failures[:mergeCandidateFailuresMax], "")
}

// boundMergeCandidateFailureSummary re-bounds a reported failure summary: each
// list keeps its first mergeCandidateSummaryMaxEntries entries, each cut to
// mergeCandidateSummaryMaxEntryBytes (valid UTF-8), and lossy is set when
// anything was dropped or cut. A nil or all-empty summary stores nothing.
func boundMergeCandidateFailureSummary(in *mergeCandidateFailureSummary) *mergeCandidateFailureSummary {
	if in == nil || (len(in.Packages) == 0 && len(in.Tests) == 0 && len(in.BuildFailed) == 0) {
		return nil
	}
	out := &mergeCandidateFailureSummary{Lossy: in.Lossy}
	bound := func(list []string) []string {
		if len(list) > mergeCandidateSummaryMaxEntries {
			list = list[:mergeCandidateSummaryMaxEntries]
			out.Lossy = true
		}
		kept := make([]string, 0, len(list))
		for _, v := range list {
			if len(v) > mergeCandidateSummaryMaxEntryBytes {
				v = strings.ToValidUTF8(v[:mergeCandidateSummaryMaxEntryBytes], "")
				out.Lossy = true
			}
			kept = append(kept, v)
		}
		if len(kept) == 0 {
			return nil
		}
		return kept
	}
	out.Packages = bound(in.Packages)
	out.Tests = bound(in.Tests)
	out.BuildFailed = bound(in.BuildFailed)
	return out
}

// maybeRecoverMergeCandidateVerifyFailure handles a runner `failed` report for
// a stage carrying a live merge-candidate trigger: it writes
// merge_candidate_verified{not_executed, reason} FIRST (consuming the trigger,
// so the head is re-triggerable rather than permanently in flight) and then
// restores the pre-pass gate via run.RestoreFixupStage. Returns true so the
// caller skips the ordinary failure path. Keyed on a live trigger for that
// stage, so a decomposition child's pull_request_failed (#4079), which never
// carries one, takes today's path unchanged.
func (s *Server) maybeRecoverMergeCandidateVerifyFailure(ctx context.Context, runID, stageID uuid.UUID, reason string) bool {
	if s.cfg.RunRepo == nil || s.cfg.AuditRepo == nil {
		return false
	}
	stage, err := s.cfg.RunRepo.GetStage(ctx, stageID)
	if err != nil || stage.Type != run.StageTypeImplement {
		return false
	}
	step, err := s.settleMergeCandidatePassNotExecuted(ctx, runID, stageID, "runner_failed: "+reason, nil)
	switch step {
	case mergeCandidateSettleRecordFailed:
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"merge-candidate verify recovery: consumption row not persisted — leaving failure path in force",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
		return false
	case mergeCandidateSettleRestoreFailed:
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"merge-candidate verify recovery: restore failed — leaving failure path in force",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
		return false
	case mergeCandidateSettled:
		s.notifyStatusUpdate(ctx, runID, "merge_candidate_verify_recovered")
		return true
	}
	return false
}

// mergeCandidateSettleStep is how far settleMergeCandidatePassNotExecuted got.
// Every step short of mergeCandidateSettled names the FIRST step that did not
// land; everything before it did.
type mergeCandidateSettleStep int

const (
	// mergeCandidateSettleNoLiveTrigger: no live, restorable trigger (none,
	// unreadable, or an unparseable re-parked review anchor). Nothing written.
	mergeCandidateSettleNoLiveTrigger mergeCandidateSettleStep = iota
	// mergeCandidateSettleRecordFailed: the not_executed row did not land.
	// Nothing written; the trigger is still live.
	mergeCandidateSettleRecordFailed
	// mergeCandidateSettleBeforeRestoreFailed: the row landed (the trigger is
	// consumed) but the caller's beforeRestore step failed, so nothing was
	// restored.
	mergeCandidateSettleBeforeRestoreFailed
	// mergeCandidateSettleRestoreFailed: the row landed and beforeRestore
	// succeeded, but run.RestoreFixupStage failed.
	mergeCandidateSettleRestoreFailed
	// mergeCandidateSettled: the row landed and the pre-pass gate is restored.
	mergeCandidateSettled
	// mergeCandidateSettleTriggerReplaced (PINNED settle only, #4811 R1): the
	// pinned trigger is no longer the stage's newest. Nothing written, no
	// FailStage, no restore; the replacement stays live.
	mergeCandidateSettleTriggerReplaced
	// mergeCandidateSettleReadFailed (PINNED settle only, approval condition
	// D3): the settle's own chain read failed, so it is told apart from
	// no_live_trigger. Nothing written.
	mergeCandidateSettleReadFailed
)

// settleMergeCandidatePassNotExecuted settles the stage's live merge-candidate
// pass as not_executed WITHOUT a runner verdict, RECORD-FIRST (ADR-090 D8):
//
//  1. resolve the live trigger and its restore anchors;
//  2. append merge_candidate_verified{not_executed, reason}, consuming the
//     trigger so the head is re-triggerable rather than permanently in flight;
//  3. only on a successful append, run beforeRestore (nil = none) — the
//     capability refusal fails the stage here so step 4 has a failed stage
//     to restore;
//  4. run.RestoreFixupStage back to the trigger's PriorState, re-parking the
//     review stage the pass re-parked.
//
// The append is FIRST because it is the only step whose failure must leave
// the stage untouched: a transient audit error never turns a healthy pre-pass
// stage into a terminal failure, and a live trigger on an un-failed stage is
// what the D8 reap path recovers. It returns the step reached and that step's
// error. It does not log or notify; callers do, so each keeps its own lines.
func (s *Server) settleMergeCandidatePassNotExecuted(ctx context.Context, runID, stageID uuid.UUID,
	reason string, beforeRestore func() error) (mergeCandidateSettleStep, error) {
	return s.settleMergeCandidatePassNotExecutedPinned(ctx, runID, stageID, 0, reason, beforeRestore)
}

// settleMergeCandidatePassNotExecutedPinned is settleMergeCandidatePassNotExecuted
// with an optional PIN (#4811 R1): a non-zero pin is the sequence of the
// trigger the caller checked. With a pin it resolves the live trigger
// STRICTLY (a read error answers mergeCandidateSettleReadFailed, never
// no_live_trigger; a malformed newest trigger is no live trigger, R6) and
// records through recordMergeCandidateVerifiedEvidenceAt, so a replaced
// trigger answers mergeCandidateSettleTriggerReplaced with NOTHING written and
// no beforeRestore or restore run. Pin 0 is the unpinned settle, unchanged.
func (s *Server) settleMergeCandidatePassNotExecutedPinned(ctx context.Context, runID, stageID uuid.UUID, pin int64,
	reason string, beforeRestore func() error) (mergeCandidateSettleStep, error) {
	return s.settleMergeCandidatePassNotExecutedWith(ctx, runID, stageID, pin, reason,
		mergeCandidateOutputEvidence{}, beforeRestore)
}

// settleMergeCandidatePassNotExecutedWith is settleMergeCandidatePassNotExecutedPinned
// recording ev on the not_executed row (ADR-150 D3, #5647): the train
// capability refusal passes TrainCapability absent, so the row carries the
// typed runner_train_capability key the no-re-trigger rule reads. Every other
// caller reaches it with empty evidence, byte-identical to before.
func (s *Server) settleMergeCandidatePassNotExecutedWith(ctx context.Context, runID, stageID uuid.UUID, pin int64,
	reason string, ev mergeCandidateOutputEvidence, beforeRestore func() error) (mergeCandidateSettleStep, error) {
	var trigger *mergeCandidateVerifyTrigger
	if pin == 0 {
		trigger = s.resolveMergeCandidateVerifyTrigger(ctx, runID, stageID)
	} else {
		live, err := s.liveMergeCandidateTrigger(ctx, runID, stageID)
		if err != nil && !errors.Is(err, errMergeCandidateTriggerPayload) {
			return mergeCandidateSettleReadFailed, err
		}
		if live != nil {
			trigger = &live.payload
		}
	}
	if trigger == nil {
		return mergeCandidateSettleNoLiveTrigger, nil
	}
	var reviewStageID *uuid.UUID
	if trigger.ReparkedReviewStageID != "" {
		rid, perr := uuid.Parse(trigger.ReparkedReviewStageID)
		if perr != nil {
			return mergeCandidateSettleNoLiveTrigger, nil
		}
		reviewStageID = &rid
	}
	if _, err := s.recordMergeCandidateVerifiedEvidenceAt(ctx, runID, stageID, pin, mergeCandidateResultNotExecuted,
		reason, ev, audit.ActorSystem, mergeCandidateSystemSubject); err != nil {
		var rerr *mergeCandidateChainReadError
		switch {
		case errors.Is(err, errMergeCandidateTriggerReplaced):
			return mergeCandidateSettleTriggerReplaced, nil
		case errors.As(err, &rerr):
			return mergeCandidateSettleReadFailed, err
		}
		return mergeCandidateSettleRecordFailed, err
	}
	if beforeRestore != nil {
		if err := beforeRestore(); err != nil {
			return mergeCandidateSettleBeforeRestoreFailed, err
		}
	}
	if _, err := run.RestoreFixupStage(ctx, s.cfg.RunRepo, stageID,
		run.StageState(trigger.PriorState), reviewStageID); err != nil {
		return mergeCandidateSettleRestoreFailed, err
	}
	return mergeCandidateSettled, nil
}

// mergeCandidateReasonRunnerCapabilityMissing leads the not_executed reason
// (and the stage's failure reason) when the prompt endpoint refuses a
// merge-candidate pass to a runner that does not advertise
// capabilityMergeCandidateVerify (#4183). It is also the 409 error code.
const mergeCandidateReasonRunnerCapabilityMissing = "runner_capability_missing"

// mergeCandidateCapabilityMissingDetail is the human half of the refusal: what
// happened and the remedy.
const mergeCandidateCapabilityMissingDetail = "the requesting runner does not advertise the " +
	capabilityMergeCandidateVerify + " capability, so it was refused the merge-candidate verify pass; " +
	"rebuild bin/fishhawk-runner, then re-trigger the pass with fishhawk_rebase_run_branch"

// refuseMergeCandidatePassToIncapableRunner settles a live merge-candidate pass
// a stale runner fetched (#4183). A runner that predates ADR-090 ignores the
// merge_candidate_verify_* prompt fields and would run a plain implement agent
// pass on the re-opened stage, so the prompt endpoint builds no prompt and
// calls this instead. RECORD-FIRST, via settleMergeCandidatePassNotExecuted:
// merge_candidate_verified{not_executed, runner_capability_missing: ...}, then
// FailStage C, then RestoreFixupStage to the pre-pass gate.
//
// It reports whether the pass was settled. Every arm leaves the caller
// answering 409, so the runner exits before any agent spawn:
//
//   - no live trigger (consumed concurrently): nothing to settle;
//   - the append fails: NOTHING else runs — no FailStage, no Advance — so the
//     stage is left as it was and the trigger stays live for the D8 reap path;
//   - FailStage fails after the append: the trigger is consumed but the stage
//     is left re-opened; logged, nothing else runs;
//   - the restore fails after FailStage: the failure path stays in force via
//     Orchestrator.Advance, mirroring failPullRequestStage for the same pass.
//
// A successful settlement never calls Advance, so it cannot self-loop.
func (s *Server) refuseMergeCandidatePassToIncapableRunner(ctx context.Context, runID, stageID uuid.UUID) bool {
	reason := mergeCandidateReasonRunnerCapabilityMissing + ": " + mergeCandidateCapabilityMissingDetail
	step, err := s.settleMergeCandidatePassNotExecuted(ctx, runID, stageID, reason, func() error {
		_, ferr := run.FailStage(ctx, s.cfg.RunRepo, stageID, run.FailureC, reason)
		return ferr
	})
	attrs := []slog.Attr{
		slog.String("run_id", runID.String()),
		slog.String("stage_id", stageID.String()),
	}
	if err != nil {
		attrs = append(attrs, slog.String("error", err.Error()))
	}
	switch step {
	case mergeCandidateSettled:
		s.notifyStatusUpdate(ctx, runID, "merge_candidate_verify_runner_refused")
		return true
	case mergeCandidateSettleNoLiveTrigger:
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"merge-candidate verify: stale runner refused, but no live trigger remained to settle", attrs...)
	case mergeCandidateSettleRecordFailed:
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"merge-candidate verify: stale runner refused; not_executed row not persisted — stage left as it was, trigger still live for the reap path", attrs...)
	case mergeCandidateSettleBeforeRestoreFailed:
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"merge-candidate verify: stale runner refused; trigger consumed but failing the stage failed — stage left re-opened", attrs...)
	case mergeCandidateSettleRestoreFailed:
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"merge-candidate verify: stale runner refused; restore failed after the stage was failed — leaving failure path in force", attrs...)
		if s.cfg.Orchestrator != nil {
			if _, aerr := s.cfg.Orchestrator.Advance(ctx, runID); aerr != nil {
				s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
					"merge-candidate verify: orchestrator advance after a failed restore failed",
					slog.String("run_id", runID.String()),
					slog.String("error", aerr.Error()))
			}
		}
	}
	return false
}

// mergeCandidateState is mergeCandidateVerifyState's answer. Cause is set for a
// classified head; StageID names the implement stage carrying a live trigger
// when State is in_flight.
//
// Source (E87.2 / #4293) says how a passed state was reached: recorded (a
// runner pass for exactly this head) or transferred (an enforce-mode
// merge_candidate_verdict_transferred row), in which case TransferredFrom and
// RootHead name the prior head and the chain's recorded root.
// VerdictSequence (#4749) is the chain sequence of the verdict row behind a
// passed or failed state: the merge_candidate_verified row (recorded) or the
// merge_candidate_verdict_transferred row (transferred); 0 otherwise.
type mergeCandidateState struct {
	State           string
	Cause           string
	StageID         uuid.UUID
	Source          string
	TransferredFrom string
	RootHead        string
	VerdictSequence int64
}

// Verdict sources mergeCandidateState.Source reports.
const (
	mergeCandidateSourceRecorded    = "recorded"
	mergeCandidateSourceTransferred = "transferred"
)

// mergeCandidateRunnerGatedCategories carry head_sha reports of heads the
// runner already gated on the committed tree (implement PR open, fix-up push,
// decomposition child push): they need nothing more (D2).
var mergeCandidateRunnerGatedCategories = []string{"pull_request_opened", "fixup_pushed", "child_pushed"}

// mergeCandidateVerifyState is the single predicate the merge gate, the rebase
// producer and the decomposed-parent hold read (ADR-090 D2/D4/D8). It returns
// not_required when no verify command is declared. Otherwise it classifies
// headSHA by the Fishhawk write that produced it, in precedence order:
//
//  1. branch_rebased with a performed merge whose new_head_sha or
//     merge_commit_sha is the head → base_advance;
//  2. conflict_resolution_pushed at the head → conflict_resolution;
//  3. a runner-gated head report at the head → not_required;
//  4. an operator-vouched head → base_advance when it brings in base commits
//     the newest verified head lacks (or that cannot be ruled out on a
//     probeable run), else not_required (D8 as amended, #4368;
//     classifyVouchedHead in merge_candidate_vouch.go);
//  5. a decomposed parent (fan-in integration rows on its chain) → fan_in;
//  6. anything else → not_required.
//
// Between rules 4 and 5, rule 4a (ADR-142, scenarioCommitObligation) gives an
// acceptance scenario-corpus commit the cause ADR-142 assigns: a recorded
// ADR-090 D2 requirement the commit does not discharge, the isolated
// vouched-terminal ladder, or the conservative base_advance for an unresolved
// chain on a probeable run; an empty answer falls through to rules 5 and 6.
//
// The rebase verb attributes its own merge commit with an
// operator_commit_vouched row, which is why 1 and 2 precede 4: a vouch must
// not exempt a base-advance head. Rule 4 precedes 4a, so an operator vouch of
// exact live head keeps its D8 Amendment 1 answer. A classified head is passed
// or failed only by a verdict for EXACTLY that SHA (ADR-142 D5: no result at a
// predecessor or an intermediate scenario commit is inherited); otherwise
// in_flight while a live trigger names it, else unverified. Every audit read
// error is returned, never read as "no requirement".
func (s *Server) mergeCandidateVerifyState(ctx context.Context, runRow *run.Run, headSHA string) (mergeCandidateState, error) {
	command, _, _ := s.resolveVerifyConfig(ctx, runRow, run.StageTypeImplement)
	return s.mergeCandidateVerifyStateForCommand(ctx, runRow, headSHA, command)
}

// mergeCandidateVerifyStateForCommand shares the classification and verdict
// decision with D5 using the validated verify declaration.
func (s *Server) mergeCandidateVerifyStateForCommand(ctx context.Context, runRow *run.Run, headSHA, command string) (mergeCandidateState, error) {
	if command == "" {
		return mergeCandidateState{State: mergeCandidateStateNotRequired}, nil
	}
	if s.cfg.AuditRepo == nil {
		return mergeCandidateState{}, errors.New("no audit repository is wired, so the merge-candidate verify state cannot be read")
	}
	if headSHA == "" {
		return mergeCandidateState{}, errors.New("the live head sha is empty, so the merge-candidate verify state cannot be decided")
	}
	cause, err := s.classifyMergeCandidateHead(ctx, runRow, headSHA)
	if err != nil {
		return mergeCandidateState{}, err
	}
	if cause == "" {
		return mergeCandidateState{State: mergeCandidateStateNotRequired}, nil
	}

	return s.mergeCandidateVerdictState(ctx, runRow.ID, headSHA, cause)
}

func (s *Server) mergeCandidateVerdictState(ctx context.Context, runID uuid.UUID, headSHA, cause string) (mergeCandidateState, error) {
	verdict, err := s.newestMergeCandidateVerdict(ctx, runID, headSHA)
	if err != nil {
		return mergeCandidateState{}, err
	}
	if verdict != nil && (verdict.Result == mergeCandidateResultPassed || verdict.Result == mergeCandidateResultFailed) {
		return mergeCandidateState{State: verdict.Result, Cause: cause, Source: verdict.Source,
			TransferredFrom: verdict.TransferredFrom, RootHead: verdict.RootHead, VerdictSequence: verdict.Sequence}, nil
	}
	stageID, live, err := s.liveMergeCandidateTriggerForHead(ctx, runID, headSHA)
	if err != nil {
		return mergeCandidateState{}, err
	}
	if live {
		return mergeCandidateState{State: mergeCandidateStateInFlight, Cause: cause, StageID: stageID}, nil
	}
	return mergeCandidateState{State: mergeCandidateStateUnverified, Cause: cause}, nil
}

// classifyMergeCandidateHead returns the cause for a head that needs a
// merge-candidate verify, or "" when it needs none.
func (s *Server) classifyMergeCandidateHead(ctx context.Context, runRow *run.Run, headSHA string) (string, error) {
	runID := runRow.ID
	rebased, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryBranchRebased)
	if err != nil {
		return "", err
	}
	for _, e := range rebased {
		var p struct {
			NewHeadSHA      string `json:"new_head_sha"`
			MergeCommitSHA  string `json:"merge_commit_sha"`
			AlreadyUpToDate bool   `json:"already_up_to_date"`
		}
		if json.Unmarshal(e.Payload, &p) != nil || p.AlreadyUpToDate {
			continue
		}
		if p.NewHeadSHA == headSHA || p.MergeCommitSHA == headSHA {
			return mergeCandidateCauseBaseAdvance, nil
		}
	}

	if hit, err := s.chainReportsHead(ctx, runID, CategoryConflictResolutionPushed, "head_sha", headSHA); err != nil {
		return "", err
	} else if hit {
		return mergeCandidateCauseConflictResolution, nil
	}

	for _, category := range mergeCandidateRunnerGatedCategories {
		hit, err := s.chainReportsHead(ctx, runID, category, "head_sha", headSHA)
		if err != nil {
			return "", err
		}
		if hit {
			return "", nil
		}
	}

	// Rule 4 (ADR-090 D8 Amendment 1, #4368): a vouch exempts the head only
	// when the probe proves it brings in no base commit the newest verified
	// head lacks.
	if hit, err := s.chainReportsHead(ctx, runID, CategoryOperatorCommitVouched, "vouched_sha", headSHA); err != nil {
		return "", err
	} else if hit {
		return s.classifyVouchedHead(ctx, runRow, headSHA)
	}

	// Rule 4a (ADR-142): an acceptance scenario-corpus commit. An empty cause
	// falls through, so a standalone run reads not_required and a decomposed
	// parent keeps rule 5's fan_in.
	cause, err := s.scenarioCommitObligation(ctx, runRow, headSHA)
	if err != nil {
		return "", err
	}
	if cause != "" {
		return cause, nil
	}

	for _, category := range []string{auditcomplete.CategoryIntegrationCommitRecorded, auditcomplete.CategorySlicesIntegrated} {
		entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, category)
		if err != nil {
			return "", err
		}
		if len(entries) > 0 {
			return mergeCandidateCauseFanIn, nil
		}
	}
	return "", nil
}

// scenarioCommitEdge is one acceptance scenario-corpus report as the
// classifier reads it: the runner-reported predecessor (base_sha) of the
// reported head, and the row's chain sequence. The fields are runner-reported,
// not forge attestation; a base can add or confirm a requirement, never clear
// a recorded one (ADR-142 D1).
type scenarioCommitEdge struct {
	base string
	seq  int64
}

// scenarioCommitEdges reads every acceptance_scenarios_pushed row on the run's
// chain, keyed by its reported head_sha. It decodes permissively, as
// chainReportsHead does: an undecodable row or an empty head is skipped, and a
// non-string base_sha reads empty. When two rows report one head, the edge
// keeps the higher sequence. A read error is returned.
func (s *Server) scenarioCommitEdges(ctx context.Context, runID uuid.UUID) (map[string]scenarioCommitEdge, error) {
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryAcceptanceScenariosPushed)
	if err != nil {
		return nil, err
	}
	edges := make(map[string]scenarioCommitEdge, len(entries))
	for _, e := range entries {
		var p map[string]any
		if json.Unmarshal(e.Payload, &p) != nil {
			continue
		}
		head, _ := p["head_sha"].(string)
		if head == "" {
			continue
		}
		base, _ := p["base_sha"].(string)
		if prev, seen := edges[head]; seen && prev.seq > e.Sequence {
			continue
		}
		edges[head] = scenarioCommitEdge{base: base, seq: e.Sequence}
	}
	return edges, nil
}

// reportedScenarioTerminal follows reported base_sha edges from headSHA until
// it reaches a SHA that no scenario row reports, returning (that sha, true).
// An empty base, a self-reference or a cycle cannot be tied to anything and
// answers ("", false): ADR-142 D3's unresolved chain.
func reportedScenarioTerminal(edges map[string]scenarioCommitEdge, headSHA string) (string, bool) {
	seen := map[string]bool{}
	sha := headSHA
	for {
		edge, reported := edges[sha]
		if !reported {
			return sha, true
		}
		seen[sha] = true
		if edge.base == "" || seen[edge.base] {
			return "", false
		}
		sha = edge.base
	}
}

// scenarioHeadWrite is one recorded write that can produce or attribute a run
// head, as ADR-142 D1 orders them: a no-op rebase (noOp), an ADR-090 D2
// producer (cause), or a runner-gated report (head, no cause).
type scenarioHeadWrite struct {
	seq   int64
	noOp  bool
	cause string
	head  string
}

// newestScenarioHeadWrite picks the newest non-no-op write strictly before
// beforeSeq (the scenario commit's own row). No-ops are skipped BEFORE any
// selection, so no number of them can mask an earlier performed write. The
// order is chain sequence only, never a timestamp.
func newestScenarioHeadWrite(writes []scenarioHeadWrite, beforeSeq int64) (scenarioHeadWrite, bool) {
	var newest scenarioHeadWrite
	found := false
	for _, w := range writes {
		if w.noOp {
			continue
		}
		if w.seq >= beforeSeq {
			continue
		}
		if !found || w.seq > newest.seq {
			newest, found = w, true
		}
	}
	return newest, found
}

// scenarioHeadWrites builds one candidate per recorded head write on the
// run's chain. A branch_rebased row is a no-op ONLY when it decodes and its
// already_up_to_date is true; an undecodable row, a non-bool flag (which
// fails the decode) and a row without the field are performed base advances,
// because a malformed or missing flag does not prove no write occurred
// (ADR-142 D1; this posture is scoped to the scenario classifier). A
// conflict-resolution push and a fan-in integration count by presence. A
// runner-gated row carries its head; an undecodable or empty one is skipped.
// A branch_reset row is not a head write here: it discharges nothing. Every
// read error is returned.
func (s *Server) scenarioHeadWrites(ctx context.Context, runID uuid.UUID) ([]scenarioHeadWrite, error) {
	var writes []scenarioHeadWrite
	rebased, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryBranchRebased)
	if err != nil {
		return nil, err
	}
	for _, e := range rebased {
		var p struct {
			AlreadyUpToDate bool `json:"already_up_to_date"`
		}
		if json.Unmarshal(e.Payload, &p) == nil && p.AlreadyUpToDate {
			writes = append(writes, scenarioHeadWrite{seq: e.Sequence, noOp: true})
			continue
		}
		writes = append(writes, scenarioHeadWrite{seq: e.Sequence, cause: mergeCandidateCauseBaseAdvance})
	}
	producers := []struct{ category, cause string }{
		{CategoryConflictResolutionPushed, mergeCandidateCauseConflictResolution},
		{auditcomplete.CategoryIntegrationCommitRecorded, mergeCandidateCauseFanIn},
		{auditcomplete.CategorySlicesIntegrated, mergeCandidateCauseFanIn},
	}
	for _, pr := range producers {
		entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, pr.category)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			writes = append(writes, scenarioHeadWrite{seq: e.Sequence, cause: pr.cause})
		}
	}
	for _, category := range mergeCandidateRunnerGatedCategories {
		entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, category)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			var p struct {
				HeadSHA string `json:"head_sha"`
			}
			if json.Unmarshal(e.Payload, &p) != nil || p.HeadSHA == "" {
				continue
			}
			writes = append(writes, scenarioHeadWrite{seq: e.Sequence, head: p.HeadSHA})
		}
	}
	return writes, nil
}

// scenarioCommitObligation is classifyMergeCandidateHead's rule 4a (ADR-142):
// the verification cause for an acceptance scenario-corpus commit headSHA, or
// "" when ADR-142 leaves the head to the later rules. In order:
//
//	(a) no scenario row reports headSHA → "" (every other head keeps today's
//	    path);
//	(b) the newest non-no-op recorded head write before headSHA's row is an
//	    ADR-090 D2 producer → its cause (D1), consulting no reported base and
//	    no probe, so neither a base nor inability to probe can clear it;
//	(c) the reported chain resolves to that newest write's runner-gated head →
//	    "" (D2's existing classification); a chain resolving to an
//	    operator-vouched terminal takes the terminal's isolated ladder
//	    (classifyScenarioTerminalVouch), read only for a RESOLVED terminal;
//	(d) anything else is uncertain (D3): base_advance on a probeable run, the
//	    ADR-090 D7 residual with a WARN where the deployment cannot probe.
//
// base_advance in (d) is a conservative requirement, not evidence that a base
// merge occurred. Every audit and forge read error is returned (D4). It
// performs NO writes.
func (s *Server) scenarioCommitObligation(ctx context.Context, runRow *run.Run, headSHA string) (string, error) {
	runID := runRow.ID
	edges, err := s.scenarioCommitEdges(ctx, runID)
	if err != nil {
		return "", err
	}
	own, reported := edges[headSHA]
	if !reported {
		return "", nil
	}

	writes, err := s.scenarioHeadWrites(ctx, runID)
	if err != nil {
		return "", err
	}
	newest, _ := newestScenarioHeadWrite(writes, own.seq)
	if newest.cause != "" {
		return newest.cause, nil
	}

	terminal, ok := reportedScenarioTerminal(edges, headSHA)
	if ok && terminal == newest.head {
		return "", nil
	}
	if ok {
		vouchedTerminal, err := s.chainReportsHead(ctx, runID, CategoryOperatorCommitVouched, "vouched_sha", terminal)
		if err != nil {
			return "", err
		}
		if vouchedTerminal {
			return s.classifyScenarioTerminalVouch(ctx, runRow, terminal, edges)
		}
	}

	if why := s.mergeCandidateCannotProbeReason(runRow); why != "" {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"merge-candidate verify: a scenario commit's reported chain is unresolved and the deployment cannot probe; keeping the inability-to-probe residual (ADR-090 D7, ADR-142 D3)",
			slog.String("run_id", runID.String()),
			slog.String("head_sha", headSHA),
			slog.String("why", why))
		return "", nil
	}
	return mergeCandidateCauseBaseAdvance, nil // ADR-142 D3: conservative requirement
}

// classifyScenarioTerminalVouch runs Amendment 1's probe and determinability
// ladder on a scenario chain's operator-vouched terminal with ADR-142 D2's
// isolated reference: the newest verified head by chain sequence excluding the
// terminal and every head any scenario-corpus row reports. The exclusion is by
// SHA, so no result at the current head, an intermediate or a forked scenario
// commit can serve as the reference and remove the cause (D5). Rule 4's direct
// live-head vouch keeps newestVerifiedHead unchanged.
func (s *Server) classifyScenarioTerminalVouch(ctx context.Context, runRow *run.Run, terminal string, edges map[string]scenarioCommitEdge) (string, error) {
	return s.vouchedHeadProbe(ctx, runRow, terminal, func(ctx context.Context) (string, error) {
		return s.newestVerifiedHeadExcept(ctx, runRow.ID, func(sha string) bool {
			_, scenarioHead := edges[sha]
			return scenarioHead || sha == terminal
		})
	})
}

// chainReportsHead reports whether any of the run's entries in category carry
// headSHA in the named string payload field.
func (s *Server) chainReportsHead(ctx context.Context, runID uuid.UUID, category, field, headSHA string) (bool, error) {
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, category)
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		var p map[string]any
		if json.Unmarshal(e.Payload, &p) != nil {
			continue
		}
		if v, ok := p[field].(string); ok && v == headSHA {
			return true, nil
		}
	}
	return false, nil
}

// newestMergeCandidateVerdict returns the newest verdict for EXACTLY headSHA
// (any stage), or nil: a merge_candidate_verified row (Source recorded) or —
// ONLY in enforce mode (E87.2 / #4293, approval condition C1) — a
// merge_candidate_verdict_transferred row whose to_head is the head, read as
// a passed verdict with Source transferred. Newest is by chain sequence across
// both categories. In off and shadow a transferred row is IGNORED, so
// switching enforce → off/shadow revokes every transfer already written (the
// rollback contract); the merge gate, the queue, the fan-in hold and the
// rebase up-to-date arm all read through here. A read error on EITHER
// category is returned (fail closed).
func (s *Server) newestMergeCandidateVerdict(ctx context.Context, runID uuid.UUID, headSHA string) (*mergeCandidateVerifiedPayload, error) {
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryMergeCandidateVerified)
	if err != nil {
		return nil, err
	}
	var newest *mergeCandidateVerifiedPayload
	var newestSeq int64
	for _, e := range entries {
		var p mergeCandidateVerifiedPayload
		// ADR-150 D3 (#5648): a train row (candidate_id set) is a verdict
		// about a speculative candidate commit, never a depth-1 answer.
		if json.Unmarshal(e.Payload, &p) != nil || p.HeadSHA != headSHA || p.CandidateID != "" {
			continue
		}
		p.Source, p.Sequence = mergeCandidateSourceRecorded, e.Sequence
		newest, newestSeq = &p, e.Sequence
	}
	if s.mergeCandidateTransferMode() != MergeCandidateTransferEnforce {
		return newest, nil
	}
	transfers, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryMergeCandidateVerdictTransferred)
	if err != nil {
		return nil, err
	}
	for _, e := range transfers {
		var t mergeCandidateTransferPayload
		if json.Unmarshal(e.Payload, &t) != nil || t.ToHead != headSHA || t.FromHead == "" {
			continue
		}
		if newest != nil && e.Sequence < newestSeq {
			continue
		}
		root := t.RootHead
		if root == "" {
			root = t.FromHead
		}
		newest = &mergeCandidateVerifiedPayload{
			HeadSHA: headSHA, Cause: mergeCandidateCauseBaseAdvance, Result: mergeCandidateResultPassed,
			Source: mergeCandidateSourceTransferred, TransferredFrom: t.FromHead, RootHead: root,
			Sequence: e.Sequence,
		}
		newestSeq = e.Sequence
	}
	return newest, nil
}

// newestTrainCandidateVerdict is the newest recorded TRAIN verdict on the
// ADR-150 D3 three-part key: head C(k), candidate_id and diff_base_sha
// (C(k-1)) all equal (#5648). A train start reuses only such a row; a depth-1
// row, another candidate's row and a row measured against another diff base
// are never read. Transfers never apply. A read error is returned.
func (s *Server) newestTrainCandidateVerdict(ctx context.Context, runID uuid.UUID, headSHA, candidateID, diffBaseSHA string) (*mergeCandidateVerifiedPayload, error) {
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryMergeCandidateVerified)
	if err != nil {
		return nil, err
	}
	var newest *mergeCandidateVerifiedPayload
	for _, e := range entries {
		var p mergeCandidateVerifiedPayload
		if json.Unmarshal(e.Payload, &p) != nil || p.HeadSHA != headSHA || p.CandidateID == "" ||
			p.CandidateID != candidateID || p.DiffBaseSHA != diffBaseSHA {
			continue
		}
		p.Source, p.Sequence = mergeCandidateSourceRecorded, e.Sequence
		newest = &p
	}
	return newest, nil
}

// liveMergeCandidateTriggerForHead reports whether a live (unconsumed) trigger
// names headSHA, and the stage it re-opened.
func (s *Server) liveMergeCandidateTriggerForHead(ctx context.Context, runID uuid.UUID, headSHA string) (uuid.UUID, bool, error) {
	triggers, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryStageMergeCandidateVerifyTriggered)
	if err != nil {
		return uuid.Nil, false, err
	}
	seen := map[uuid.UUID]bool{}
	for i := len(triggers) - 1; i >= 0; i-- {
		e := triggers[i]
		if e.StageID == nil || seen[*e.StageID] {
			continue
		}
		seen[*e.StageID] = true
		live, err := s.liveMergeCandidateTrigger(ctx, runID, *e.StageID)
		if err != nil {
			return uuid.Nil, false, err
		}
		if live != nil && live.payload.ExpectedHeadSHA == headSHA {
			return *e.StageID, true, nil
		}
	}
	return uuid.Nil, false, nil
}

// routeMergeCandidateFailure applies ADR-090 D6 to a `failed` pass. When the
// run's effective delegation declares fix-up routing (v2 actions.fixup or
// v0/v1 may_route_fixup, after the escalation clamp the evaluator applies), it
// routes ONE bounded fix-up through fixupStageAs under an in-process system
// identity carrying write:fixups, with the existing budget/ceiling arithmetic.
// The routed concern carries ONLY trusted fields — head SHA, cause and the
// declared command — never the untrusted verify output. Not delegated, an
// unevaluable delegation, or a refused route returns routed=false with a
// refusal naming fishhawk_fixup_stage.
func (s *Server) routeMergeCandidateFailure(ctx context.Context, runRow *run.Run, stageID uuid.UUID,
	trigger *mergeCandidateVerifyTrigger) (bool, string) {
	if runRow == nil || trigger == nil || !trigger.populated() {
		return false, "no complete merge-candidate verify trigger accompanies the failed result, so no fix-up was routed. " + mergeCandidateFixupRoute
	}
	return s.routeMergeCandidateFailureNote(ctx, runRow, stageID, mergeCandidateConcernNote(trigger))
}

// trainAheadEntry is one train entry ahead of the failed candidate. It is
// carried for the COUNT only: trainCandidateConcernNote never renders any of
// its fields (#5648 K3, ADR-106 — another run's identity never reaches this
// run's fix-up).
type trainAheadEntry struct {
	RunID    uuid.UUID
	PRNumber int
	HeadSHA  string
}

// trainRedContext is the trusted context of a failed train candidate pass
// (ADR-150 D6, #5648 R4): the run's own head H(k), the candidate's 1-based
// position, and the entries ahead of it.
type trainRedContext struct {
	HeadSHA  string
	Position int
	Ahead    []trainAheadEntry
}

// routeTrainCandidateFailure applies ADR-090 D6 to a failed TRAIN candidate
// pass the D6 path ejected (ADR-150 D6, #5648 R4). It shares
// routeMergeCandidateFailure's delegation and budget body, but the routed
// concern is trainCandidateConcernNote: the failure is on the combined tree,
// which the agent's own verify gate on the run branch may not reproduce. A
// refusal names the train candidate id and keeps the fishhawk_fixup_stage
// remedy. The D6 path writes the run's merge_candidate_queue_settled row
// carrying the candidate_id BEFORE calling this, so the fix-up's evidence
// binds to exactly that candidate (resolveMergeCandidateFixupEvidence).
func (s *Server) routeTrainCandidateFailure(ctx context.Context, runRow *run.Run, stageID uuid.UUID,
	trigger *mergeCandidateVerifyTrigger, red trainRedContext) (bool, string) {
	if runRow == nil || trigger == nil || !trigger.populated() || !trigger.isTrain() || red.HeadSHA == "" {
		return false, "no complete merge-train candidate trigger accompanies the failed result, so no fix-up was routed. " + mergeCandidateFixupRoute
	}
	routed, refusal := s.routeMergeCandidateFailureNote(ctx, runRow, stageID, trainCandidateConcernNote(trigger, red))
	if !routed {
		refusal = fmt.Sprintf("merge-train candidate %s failed: %s", trigger.CandidateID, refusal)
	}
	return routed, refusal
}

// routeMergeCandidateFailureNote is the shared D6 route body: delegation,
// budget and the fixupStageAs call, with note as the routed concern.
func (s *Server) routeMergeCandidateFailureNote(ctx context.Context, runRow *run.Run, stageID uuid.UUID, note string) (bool, string) {
	res, _, ok := s.evaluateRunDelegation(ctx, runRow, nil)
	if !ok {
		return false, "the run's fix-up delegation could not be evaluated, so no fix-up was routed. " + mergeCandidateFixupRoute
	}
	if _, delegated := res.Decision(delegation.ActionRouteFixup); !delegated {
		return false, "the workflow does not delegate fix-up routing, so no fix-up was routed (ADR-090 D6). " + mergeCandidateFixupRoute
	}

	priorPasses, err := s.countFixupPasses(ctx, runRow.ID, stageID)
	if err != nil {
		return false, "the fix-up budget could not be read (" + err.Error() + "), so no fix-up was routed. " + mergeCandidateFixupRoute
	}
	refunded, _, err := s.fixupRefundedPasses(ctx, runRow.ID, stageID)
	if err != nil {
		return false, "the fix-up refund ledger could not be read (" + err.Error() + "), so no fix-up was routed. " + mergeCandidateFixupRoute
	}
	if refunded > priorPasses {
		refunded = priorPasses
	}
	ceilingCredits := refunded
	if ceilingCredits > maxCeilingRefundCredits {
		ceilingCredits = maxCeilingRefundCredits
	}

	selected := []planreview.Concern{{
		Severity: planreview.SeverityHigh,
		Category: "merge_candidate",
		Note:     note,
	}}
	id := Identity{Subject: mergeCandidateSystemSubject, Scopes: []string{"write:fixups"}}
	if _, _, err := s.fixupStageAs(ctx, id, fixupActionParams{
		StageID: stageID,
		Options: run.FixupOptions{
			PriorPassCount:        priorPasses,
			MaxPasses:             defaultMaxFixupPasses + refunded,
			HardCeiling:           defaultFixupCeiling,
			CeilingRefundedPasses: ceilingCredits,
		},
		Selected:       selected,
		PriorPasses:    priorPasses,
		RefundedPasses: refunded,
		DelegatedRule:  mergeCandidateDelegatedRule,
	}); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"merge-candidate verify: delegated fix-up route refused",
			slog.String("run_id", runRow.ID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
		return false, "the delegated fix-up route was refused (" + err.Error() + "). " + mergeCandidateFixupRoute
	}
	return true, ""
}

// mergeCandidateRerunReasonPrefix leads the reason of an operator re-run's
// void row (#4391), ahead of the operator's own attestation.
const mergeCandidateRerunReasonPrefix = "operator_rerun: "

// mergeCandidateRerunHint names the verify-only re-run of a FAILED head
// (#4391). The merge gate's merge_candidate_verify_failed arm carries it so an
// operator who judges the failure infrastructure rather than the change learns
// the agent-free route alongside the fix-up route.
const mergeCandidateRerunHint = "If the failure was infrastructure rather than the change, re-run ONLY the verify with fishhawk_rebase_run_branch rerun_failed_verify:true and a reason: it voids the failed verdict and starts a fresh verify-only pass for the same head, with no agent. It also supersedes a queued, never-dispatched merge-candidate fix-up in place and refunds its pass."

// errMergeCandidateVoidNotFailed is voidFailedMergeCandidateVerdict's refusal
// when the head's newest recorded verdict is not a failed one.
var errMergeCandidateVoidNotFailed = errors.New("the head's newest recorded merge-candidate verdict is not failed, so there is nothing to void")

// voidFailedMergeCandidateVerdict voids the newest recorded verdict for
// EXACTLY headSHA when, and only when, it is `failed` (#4391): it appends ONE
// merge_candidate_verified row on the failed row's stage, under actor,
// carrying the failed row's head, cause, command and trigger_sequence with
// result not_executed, reason "operator_rerun: <reason>" and voids_sequence =
// the failed row's chain sequence. ADR-090 reads not_executed as
// re-triggerable, so the merge gate, the fan-in hold, the queue admission and
// the gate view all see the head as unverified with no reader change.
//
// Copying trigger_sequence is what keeps a late runner replay of the ORIGINAL
// failed report from re-binding: recordMergeCandidateVerifiedEvidence finds
// the trigger consumed by a row naming the same trigger sequence and answers
// Duplicate, appending nothing.
//
// It deliberately calls neither mergeCandidateQueueOnVerdict (the failed
// verdict already ejected the run's queue entry) nor
// detectMergeCandidateFalseTransfers (a void is not a red pass). Any read or
// append error is returned with nothing written.
func (s *Server) voidFailedMergeCandidateVerdict(ctx context.Context, runID uuid.UUID, headSHA string,
	actor mergeCandidateActor, reason string) error {
	if s.cfg.AuditRepo == nil {
		return errors.New("no audit repository is wired")
	}
	if actor.Subject == "" {
		return errors.New("no actor was supplied for the void row")
	}
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryMergeCandidateVerified)
	if err != nil {
		return err
	}
	var failed *audit.Entry
	var payload mergeCandidateVerifiedPayload
	for _, e := range entries {
		var p mergeCandidateVerifiedPayload
		if json.Unmarshal(e.Payload, &p) != nil || p.HeadSHA != headSHA {
			continue
		}
		failed, payload = e, p
	}
	if failed == nil || payload.Result != mergeCandidateResultFailed {
		return errMergeCandidateVoidNotFailed
	}
	if failed.StageID == nil {
		return errors.New("the failed merge-candidate verdict carries no stage, so it cannot be voided on its stage")
	}
	return s.appendVerifyVoid(ctx, runID, failed, payload, actor, reason)
}

// checkedVerifyVoid re-reads the effective depth-one failure immediately
// before appending. A changed decision requires a fresh operator request.
// The original #4391 entry point retains its own row selection.
func (s *Server) checkedVerifyVoid(ctx context.Context, runID, stageID uuid.UUID, head string, sequence int64, actor mergeCandidateActor, reason string) error {
	if s.cfg.AuditRepo == nil || stageID == uuid.Nil || head == "" || sequence <= 0 || actor.Subject == "" || strings.TrimSpace(reason) == "" {
		return errors.New("missing checked verify void anchor, actor or reason")
	}
	effective, err := s.newestMergeCandidateVerdict(ctx, runID, head)
	if err != nil {
		return err
	}
	if effective == nil || effective.Result != mergeCandidateResultFailed || effective.Sequence != sequence {
		return errMergeCandidateVoidNotFailed
	}
	row, p, err := s.newestRecordedVerdict(ctx, runID, head)
	if err != nil {
		return err
	}
	if row == nil || row.StageID == nil || *row.StageID != stageID || row.Sequence != sequence ||
		p.Result != mergeCandidateResultFailed || p.Cause == mergeCandidateCauseTrainCandidate || p.DiffBaseSHA != "" {
		return fmt.Errorf("%w: failed sequence or implement stage changed", errMergeCandidateVoidNotFailed)
	}
	return s.appendVerifyVoid(ctx, runID, row, p, actor, reason)
}

func (s *Server) appendVerifyVoid(ctx context.Context, runID uuid.UUID, failed *audit.Entry, payload mergeCandidateVerifiedPayload, actor mergeCandidateActor, reason string) error {
	raw, err := json.Marshal(mergeCandidateVerifiedPayload{
		HeadSHA:         payload.HeadSHA,
		Cause:           payload.Cause,
		VerifyCommand:   payload.VerifyCommand,
		Result:          mergeCandidateResultNotExecuted,
		Reason:          mergeCandidateRerunReasonPrefix + reason,
		TriggerSequence: payload.TriggerSequence,
		VoidsSequence:   failed.Sequence,
		OutputUntrusted: true,
	})
	if err != nil {
		return err
	}
	kind, subject := actor.Kind, actor.Subject
	_, err = s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:        runID,
		StageID:      failed.StageID,
		Timestamp:    time.Now().UTC(),
		Category:     CategoryMergeCandidateVerified,
		ActorKind:    &kind,
		ActorSubject: &subject,
		Payload:      raw,
	})
	return err
}

// mergeCandidateConcernNote renders the routed concern from TRUSTED fields
// only. The verify output is deliberately absent: it is untrusted, and the
// fix-up pass sees it through its own verify gate.
func mergeCandidateConcernNote(t *mergeCandidateVerifyTrigger) string {
	return fmt.Sprintf("The merge-candidate verify pass FAILED for head %s (cause %s): the declared verify command `%s` is red on the combined tree (ADR-090). Make the declared verify command pass on this head. The pass's output is untrusted and is deliberately not reproduced here; your own verify gate shows it.",
		t.ExpectedHeadSHA, t.Cause, t.VerifyCommand)
}

// trainCandidateConcernNote renders a failed train candidate's routed concern
// from TRUSTED, OWN-RUN fields only (#5648 K3): this run's head H(k), its
// candidate id, its position, the declared command and a COUNT of the entries
// ahead. It names no other entry's run id, PR number or head, and not the
// predecessor candidate C(k-1) (ADR-106). The verify output is deliberately
// absent: it reaches the fix-up only through the untrusted-output envelope.
func trainCandidateConcernNote(t *mergeCandidateVerifyTrigger, red trainRedContext) string {
	return fmt.Sprintf("The merge-train candidate verify pass FAILED for this run's head %s (train candidate %s at position %d, with %d entries ahead of it): the declared verify command `%s` is red on the COMBINED tree that merges this head onto the base plus the entries ahead (ADR-150 D6), not on this head alone. Your own verify gate on the run branch may NOT reproduce it; look for an interaction between this change and the current base. Make the declared verify command pass on the combined tree. The pass's output is untrusted and is deliberately not reproduced here.",
		red.HeadSHA, t.CandidateID, red.Position, len(red.Ahead), t.VerifyCommand)
}
