package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pglock"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// ADR-092 (E83.85 / #4200): the merge-candidate held-pass SERIALIZER. With
// Config.MergeQueue wired, a base_advance or conflict_resolution
// merge-candidate verify pass is no longer started the moment its PR's head
// moves. It is ENQUEUED on its (repository, base ref) and the base is PUMPED:
// at most ONE pass is live per base, every other one is held FIFO and consumes
// no runner slot.
//
//   - startMergeCandidateVerifyPass routes a serialized cause through
//     serializeMergeCandidateVerifyPass (enqueue → pump → answer from the
//     run's entry). A fan_in pass is NOT serialized: it gates the consolidated
//     review that precedes approval, so it is not an approval-time pass.
//   - pumpMergeCandidateQueue admits the base's next held entry when nothing is
//     live, re-reads its PR, auto-advances a behind branch through
//     advanceRunBranch under the system actor, re-anchors, and starts the pass
//     for the resulting head (admitMergeCandidateEntry) — unless, in ENFORCE
//     transfer mode, the auto-advance transferred the prior head's passed
//     verdict (E87.2 / #4293), in which case the entry goes straight to phase
//     passed with no pass. Each admitted entry
//     runs detached from its caller's cancellation under its own
//     mergeCandidateQueueHandOffBudget (#4303); AdmitNext stays on the caller
//     ctx, so a cancelled pump claims no new entry.
//   - mergeCandidateQueueOnVerdict (from recordMergeCandidateVerified): a red
//     pass EJECTS and hands the line on, deferring its merge_queue_ejected row
//     to the upload handler so the row records the ADR-090 D6 route (ADR-093
//     D4, merge_queue_eject.go); passed holds it until merge (D4)
//     or a re-open releases it (#4352);
//     not_executed holds it in phase unverified.
//   - mergeCandidateQueueOnPRResolved (from resolveReviewStageOnMerge): merge
//     settles the live entry merged (a held one is dropped
//     pr_merged_externally), close-without-merge drops pr_closed, then pumps.
//   - releaseMergeCandidateQueueForRun / mergeCandidateQueueForRun are the
//     cancel-hook and read-surface seams.
//   - releaseMergeCandidateQueueOnReopen (from fixupStageAs, the
//     conflict-resolution arm and the branch reset, #4352) drops a re-opened
//     run's entry so it stops holding the line; the run re-enters at the TAIL
//     on its next serialized pass (ADR-093 Q2).
//   - ADR-093 slice 2 (E87.5 / #4296): every admission-owned write carries
//     the entry's admission epoch (Unadmit, UnadmitPassed, SetPhase, ReanchorAt, SettleAt,
//     SettlePassed are compare-and-swaps), so a decision made against an earlier admission
//     changes nothing. The pump's live-entry branch runs MERGE-ON-PASS
//     (mergeQueueMergeOnPass, merge_queue_merge.go) for a live, passed,
//     intent-bearing entry and applies its outcome; it continues only after
//     a settle, a live admission, a bounded merge-on-pass readvance, or an
//     ADR-112 R3 yield (#4632: a non-approved fold waits at the head for the
//     approval window, then yields; an admission veto yields at once; #4748:
//     an anchored entry's readvance or transient hold yields at expiry).
//     docs/adr/112 A3 (#4780): merge-on-pass's retryable merge-gate legs
//     (A3.1) never drop an intent-bearing entry: red yields at once, pending
//     checks and a settling review hold on the epoch's merge-gate window
//     (mergeOnPassEnforceGateWait), then yield; intent-bearing admission
//     follows A3.3's four-row table (admitMergeCandidateEntryReclaimed).
//
// Every queue move writes one INTERNAL audit row, best-effort and after the
// store's own transaction committed. The store is the source of truth; a lost
// audit row never unwinds a queue move.

// Queue audit categories (registered in audit/categories.go). INTERNAL: not
// issue-comment surfaces.
const (
	CategoryMergeCandidateQueueHeld       = "merge_candidate_queue_held"
	CategoryMergeCandidateQueueAdmitted   = "merge_candidate_queue_admitted"
	CategoryMergeCandidateQueueReanchored = "merge_candidate_queue_reanchored"
	CategoryMergeCandidateQueueSettled    = "merge_candidate_queue_settled"
)

// mergeCandidateStateHeld is the start answer for a pass HELD behind its
// base's live pass: no trigger, no re-open, no slot. Nothing started also
// covers #4811: an older UNDISPATCHED trigger the run's head has moved past is
// settled superseded (not_executed) first, and an unreadable stage list or
// chain turns the answer into a refusal (answerQueuedWithoutPass).
const mergeCandidateStateHeld = "held"

// mergeCandidateStateNotQueued is the start answer for a serialized pass whose
// run is NOT merge-queue eligible (ADR-093 slice 1, E87.4 / #4295): no entry,
// no trigger, no re-open, no slot. The run takes the line through
// fishhawk_merge_run once it is eligible. As for held (#4811), an older
// undispatched trigger the head has moved past is settled superseded first,
// and an unreadable stage list or chain turns the answer into a refusal.
const mergeCandidateStateNotQueued = "not_queued"

// mergeCandidateNotQueuedNote is the not_queued answer's operator note.
const mergeCandidateNotQueuedNote = "the run is not merge-queue eligible (ADR-093 D1), so no merge-candidate pass was queued or started. Clear the named reasons (approve the pull request, settle the reviews, acceptance and checks, disposition blocking concerns), then invoke fishhawk_merge_run, which enqueues the run once it is eligible."

// mergeCandidateQueueReasonNotMergeEligible drops a HELD entry whose run is
// determined ineligible at admission (ADR-093 slice 1); it re-enters at the
// TAIL on its next fishhawk_merge_run (ADR-093 Q2).
const mergeCandidateQueueReasonNotMergeEligible = "not_merge_eligible"

// Queue eject/drop reasons (mergequeue README § "Reasons"; base_changed is the
// store's own).
const (
	mergeCandidateQueueReasonRunTerminal        = "run_terminal"
	mergeCandidateQueueReasonRunCancelled       = "run_cancelled"
	mergeCandidateQueueReasonPRMergedExternally = "pr_merged_externally"
	mergeCandidateQueueReasonPRClosed           = "pr_closed"
	mergeCandidateQueueReasonVerifyFailed       = "verify_failed"
	mergeCandidateQueueReasonAdvanceConflict    = "advance_conflict"
	mergeCandidateQueueReasonPassNotStartable   = "pass_not_startable"
	// Re-open releases (#4352): the run's head is about to move (agent work)
	// or already moved (a reset), so its entry leaves the line.
	mergeCandidateQueueReasonReopenedForFixup              = "reopened_for_fixup"
	mergeCandidateQueueReasonReopenedForConflictResolution = "reopened_for_conflict_resolution"
	mergeCandidateQueueReasonHeadReset                     = "head_reset"
)

// mergeCandidateQueueMaxAdmissions bounds one pump's admission loop. Each
// iteration either stops the pump or settles one entry terminally, so the
// bound only matters for a pathological queue; the next pump continues.
const mergeCandidateQueueMaxAdmissions = 64

// mergeQueueMaxReadvancesPerPump bounds the merge-on-pass readvances ONE pump
// performs (UnadmitPassed then re-admit onto a moved base or head). A yield also
// returns the entry to held but is NOT counted: AdmitNext skips a yielded
// row, so it cannot come back in the same pump. A base that moves on every
// pass leaves the entry held at its place for the next pump past this bound.
const mergeQueueMaxReadvancesPerPump = 3

// admitOutcome is what one admission left the entry as; the pump decides
// from it whether to continue (ADR-093 slice 2, rejection item 5).
type admitOutcome int

const (
	// admitSettled: the admission settled the entry (ejected/dropped).
	admitSettled admitOutcome = iota
	// admitLive: the entry stays live (verifying or passed).
	admitLive
	// admitReturnedToHeld: a transient failure Unadmitted it (or tried to).
	admitReturnedToHeld
	// admitStale: an admission-epoch CAS conflict (another admission owns
	// the entry now) or a failed queue write: nothing more is decided here.
	admitStale
	// admitYielded: an intent-bearing entry yielded at its admission epoch
	// under docs/adr/112 A3.3's table: the R2 forge veto (ADR-112 R3 row 2,
	// alone or beside red checks) or a retryable merge-gate leg (red checks
	// and/or a settling review, no veto): it is held and marked, AdmitNext
	// skips it, and the pump continues.
	admitYielded
	// admitGateHeld (ADR-093 D8 ruling R7): a RE-CLAIMED admission whose run
	// has a live stage or merge-candidate trigger is left live at its new
	// epoch with no write; the pump stops and its next tick re-checks the
	// gate (mergeQueueGateHolds, approval condition C5).
	admitGateHeld
)

// Merge-on-pass verified sources (merge_queue_verified.source).
const (
	mergeQueueVerifiedSourcePass          = "pass"
	mergeQueueVerifiedSourceTransfer      = "transfer"
	mergeQueueVerifiedSourceAlreadyPassed = "already_passed"
	mergeQueueVerifiedSourceNotRequired   = "not_required"
)

// mergeQueueDispatchLedger adapts mergequeue.Store's D1 dispatch ledger to
// merge-on-pass's mergeDispatchLedger seam: ErrAlreadyDispatched is
// claimed=false with a nil error (the forge is never called).
type mergeQueueDispatchLedger struct{ q mergequeue.Store }

func (l mergeQueueDispatchLedger) ClaimMergeDispatch(ctx context.Context, runID uuid.UUID, path, headSHA string) (mergequeue.DispatchClaim, bool, error) {
	c, err := l.q.ClaimMergeDispatch(ctx, runID, path, headSHA)
	if errors.Is(err, mergequeue.ErrAlreadyDispatched) {
		return c, false, nil
	}
	return c, err == nil, err
}

// ClaimMergeDispatchAt is the base-bound claim (mergeDispatchBaseLedger,
// ADR-152 D1-D2) when the store is a mergequeue.BaseOwnershipStore, else the
// legacy base-less ClaimMergeDispatch. ErrAlreadyDispatched is claimed=false
// with a nil error.
func (l mergeQueueDispatchLedger) ClaimMergeDispatchAt(ctx context.Context, req mergequeue.ClaimRequest) (mergequeue.DispatchClaim, bool, error) {
	bo, ok := l.q.(mergequeue.BaseOwnershipStore)
	if !ok {
		return l.ClaimMergeDispatch(ctx, req.RunID, req.Path, req.HeadSHA)
	}
	c, err := bo.ClaimMergeDispatchAt(ctx, req)
	if errors.Is(err, mergequeue.ErrAlreadyDispatched) {
		return c, false, nil
	}
	return c, err == nil, err
}

func (l mergeQueueDispatchLedger) MarkMergeDispatchFailed(ctx context.Context, runID uuid.UUID, cause string) error {
	return l.q.MarkMergeDispatchFailed(ctx, runID, cause)
}

func (l mergeQueueDispatchLedger) ReleaseMergeDispatch(ctx context.Context, claim mergequeue.DispatchClaim) error {
	return l.q.ReleaseMergeDispatch(ctx, claim)
}

func (l mergeQueueDispatchLedger) MergeDispatch(ctx context.Context, runID uuid.UUID) (mergequeue.DispatchClaim, bool, error) {
	return l.q.MergeDispatch(ctx, runID)
}

// mergeDispatchLedger is the wired D1 ledger, nil when the queue is unwired
// (merge-on-pass then holds: no merge without a claim).
func (s *Server) mergeDispatchLedger() mergeDispatchLedger {
	if s.cfg.MergeQueue == nil {
		return nil
	}
	return mergeQueueDispatchLedger{q: s.cfg.MergeQueue}
}

// mergeQueueAnchorFor is the eligibility intent anchor of an entry: its
// recorded intent sequence and base when it carries merge intent, else the
// zero anchor (no D6 approval transfer).
func mergeQueueAnchorFor(e mergequeue.Entry) mergeQueueIntentAnchor {
	if e.MergeIntentAt == nil {
		return mergeQueueIntentAnchor{}
	}
	return mergeQueueIntentAnchor{Sequence: e.MergeIntentSequence, BaseRef: e.BaseRef}
}

// mergeCandidateQueueSerialized reports whether a cause goes through the
// queue. ADR-092 D1 defines eligibility as "PR at review approval and needs a
// pass": base_advance and conflict_resolution. fan_in precedes approval.
func mergeCandidateQueueSerialized(cause string) bool {
	return cause == mergeCandidateCauseBaseAdvance || cause == mergeCandidateCauseConflictResolution
}

// mergeCandidateAdmitResult is what the pump did for one admitted run: the
// pass start answer, or a refusal (the entry was settled, or returned to
// held), and the admission outcome the pump continues on.
type mergeCandidateAdmitResult struct {
	start   *mergeCandidateVerifyStart
	refusal *mergeCandidateVerifyRefusal
	outcome admitOutcome
}

// serializeMergeCandidateVerifyPass is startMergeCandidateVerifyPass for a
// serialized cause with the queue wired: enqueue (held, or re-anchored in
// place), pump the base, then answer from the run's entry. Held → state held
// with its position (nothing started). Live and admitted by THIS pump → the
// pump's start answer. Live already (the run holds the line, e.g. its
// operator rebased it again) → the pass is started for the new head directly,
// which is where a pending pass's trigger is REPLACED (D2).
//
// #4811: the held and not_queued answers never reach begin's replacement arm,
// so both route through answerQueuedWithoutPass (merge_candidate_supersede.go):
// an older UNDISPATCHED pass whose head the run has since moved past is
// settled not_executed (superseded) under the implement stage's admission
// fence, so the slot waiter cannot dispatch it on the new branch. Nothing is
// started either way; a stage-list or chain read error turns the answer into
// a refusal (the caller holds and re-invokes fishhawk_rebase_run_branch).
func (s *Server) serializeMergeCandidateVerifyPass(ctx context.Context, runID uuid.UUID,
	p mergeCandidateVerifyParams, actor mergeCandidateActor) (*mergeCandidateVerifyStart, *mergeCandidateVerifyRefusal) {
	runRow, err := s.cfg.RunRepo.GetRun(ctx, runID)
	if err != nil {
		return nil, &mergeCandidateVerifyRefusal{Reason: "the run could not be read (" + err.Error() + ")"}
	}
	// D4: nothing required means nothing queued.
	if command, _, _ := s.resolveVerifyConfig(ctx, runRow, run.StageTypeImplement); command == "" {
		return &mergeCandidateVerifyStart{State: mergeCandidateStateNotRequired}, nil
	}

	// ADR-093 slice 1 (E87.4 / #4295): eligibility decides QUEUE ADMISSION. A
	// run with no active entry takes the line only when it is merge-queue
	// eligible (admission variant); otherwise nothing is enqueued or started.
	// An existing active entry keeps today's re-anchor semantics.
	active, err := s.mergeCandidateQueueForRun(ctx, runID)
	if err != nil {
		return nil, &mergeCandidateVerifyRefusal{Reason: "the merge-candidate queue could not be read (" + err.Error() +
			"), so no pass was queued or started; re-invoke fishhawk_rebase_run_branch to retry"}
	}
	if active == nil {
		if elig := s.mergeQueueAdmissionEligibility(ctx, runRow, p.HeadSHA); !elig.Eligible {
			return s.answerQueuedWithoutPass(ctx, runID, p.HeadSHA, &mergeCandidateVerifyStart{State: mergeCandidateStateNotQueued})
		}
	}

	res, err := s.cfg.MergeQueue.Enqueue(ctx, mergequeue.EnqueueRequest{
		RunID: runID, BaseRef: p.BaseRef, HeadSHA: p.HeadSHA,
	})
	if err != nil {
		return nil, &mergeCandidateVerifyRefusal{Reason: "the merge-candidate queue could not be written (" + err.Error() +
			"), so no pass was queued or started; re-invoke fishhawk_rebase_run_branch to retry"}
	}
	if res.Dropped != nil {
		s.writeMergeCandidateQueueAudit(ctx, CategoryMergeCandidateQueueSettled, *res.Dropped, nil)
	}
	switch res.Outcome {
	case mergequeue.EnqueueInserted, mergequeue.EnqueueBaseChanged:
		s.writeMergeCandidateQueueAudit(ctx, CategoryMergeCandidateQueueHeld, res.Entry, nil)
	case mergequeue.EnqueueReanchored:
		if res.AnchorChanged {
			s.writeMergeCandidateQueueAudit(ctx, CategoryMergeCandidateQueueReanchored, res.Entry, nil)
		}
	}
	if res.Dropped != nil {
		// The dropped entry's base may have just lost its live entry.
		s.pumpMergeCandidateQueue(ctx, res.Dropped.Base())
	}

	pumped := s.pumpMergeCandidateQueue(ctx, res.Entry.Base())
	if r, ok := pumped[runID]; ok {
		return r.start, r.refusal
	}
	st, found, err := s.cfg.MergeQueue.ActiveForRun(ctx, runID)
	if err != nil {
		return nil, &mergeCandidateVerifyRefusal{Reason: "the merge-candidate queue entry could not be read back (" + err.Error() +
			"); re-invoke fishhawk_rebase_run_branch to retry"}
	}
	if !found {
		return nil, &mergeCandidateVerifyRefusal{Reason: "the merge-candidate queue entry left the queue before its pass could start; read fishhawk_get_run_status for the reason"}
	}
	if st.Entry.State == mergequeue.StateHeld {
		return s.answerQueuedWithoutPass(ctx, runID, p.HeadSHA, &mergeCandidateVerifyStart{State: mergeCandidateStateHeld, Position: st.Position, LiveRunID: st.LiveRunID})
	}

	// The run already holds the line: start (or replace) its pass for this
	// head and record the phase the answer implies.
	start, refusal := s.beginMergeCandidateVerifyPass(ctx, runID, p, actor)
	if refusal != nil {
		return nil, refusal
	}
	if s.applyMergeCandidateStartToEntry(ctx, st.Entry, start.State, mergeQueueVerifiedSourceAlreadyPassed) == admitLive &&
		st.Entry.MergeIntentAt != nil &&
		(start.State == mergeCandidateStatePassed || start.State == mergeCandidateStateNotRequired) {
		// Merge-on-pass runs from the pump's live-entry branch: pump the
		// base DETACHED so this answer never waits on a forge merge.
		s.pumpMergeCandidateQueueDetached(pglock.Detach(ctx), st.Entry.Base())
	}
	return start, nil
}

// applyMergeCandidateStartToEntry records what a pass start for a LIVE entry
// means for the line, with the admission-epoch CAS: in_flight → verifying;
// passed / not_required → passed (holds the line until merge-on-pass, a
// merge or a re-open release, D4 / #4352), writing merge_queue_verified for
// an intent-bearing entry (source passedSource, or not_required); failed →
// ejected verify_failed and the base is pumped. It reports the admission
// outcome: admitSettled, admitLive, or admitStale on a CAS conflict.
func (s *Server) applyMergeCandidateStartToEntry(ctx context.Context, e mergequeue.Entry, state, passedSource string) admitOutcome {
	switch state {
	case mergeCandidateStateInFlight:
		return s.setMergeCandidateQueuePhaseAt(ctx, e, mergequeue.PhaseVerifying)
	case mergeCandidateStatePassed, mergeCandidateStateNotRequired:
		out := s.setMergeCandidateQueuePhaseAt(ctx, e, mergequeue.PhasePassed)
		if out == admitLive {
			source := passedSource
			if state == mergeCandidateStateNotRequired {
				source = mergeQueueVerifiedSourceNotRequired
			}
			s.writeMergeQueueVerified(ctx, e, e.AnchoredHeadSHA, source)
		}
		return out
	case mergeCandidateStateFailed:
		return s.settleMergeCandidateQueueEntryAt(ctx, e, mergequeue.StateEjected, mergeCandidateQueueReasonVerifyFailed)
	}
	return admitLive
}

// pumpMergeCandidateQueue drives one base: while nothing is live it admits the
// oldest held entry (unless a repository all stop holds the base, ADR-151 D5:
// see pumpMergeCandidateQueueWith) and runs its admission; an admission that settles the
// entry (ejected/dropped) admits the next. A live entry whose run is terminal
// is dropped run_terminal. It returns what happened to each run it admitted.
// Concurrent pumps are safe: AdmitNext is atomic under the per-base advisory
// lock, and the admission work is owned by the pump that admitted the entry.
//
// ctx gates AdmitNext and the live-entry check: a cancelled ctx claims no new
// entry. Once AdmitNext has claimed one, its admission (the admitted row and
// admitMergeCandidateEntry) runs on mergeCandidateAdmissionContext, detached
// from ctx's cancellation and bounded by a FRESH
// mergeCandidateQueueHandOffBudget (#4303). A shutdown signal or a departed
// webhook sender therefore cannot cut the re-anchor, the pass start or the
// recovery Unadmit and strand the entry live in phase admitted until
// mergequeue.AdmissionStaleAfter.
func (s *Server) pumpMergeCandidateQueue(ctx context.Context, base mergequeue.Base) map[uuid.UUID]mergeCandidateAdmitResult {
	return s.pumpMergeCandidateQueueWith(ctx, base, false)
}

// pumpMergeCandidateQueueWith is pumpMergeCandidateQueue; boot makes the
// FIRST admission the boot re-claim (mergeQueueBootAdmit, ADR-093 D8).
//
// The live-entry branch routes by the entry's last recorded step: passed +
// intent → merge-on-pass, then the expired-wait enforcement
// (mergeOnPassEnforceExpiredWait, ADR-112 R3 / #4748: an anchored entry's
// pre-claim readvance or transient hold yields at expiry, judged under the
// run's merge-intent lock), then the merge-gate wait enforcement
// (mergeOnPassEnforceGateWait, docs/adr/112 A3.2: a step-4 await_gate opens
// or continues the epoch's window, or yields under the lock), then the
// outcome is applied, THEN the decision's
// own in-flight mark (if it marked) is cleared (ruling R8c); merging/settling → skipped while
// THIS process has the run's merge in flight, else the restart resume
// (mergeQueueResumeMerge); verifying/unverified → the verifying recovery
// (mergeQueueResumeVerifying); an admitted/advancing entry the R7 gate holds
// → the gate is re-checked (C5); anything else holds the line.
//
// Repository all stop (ADR-151 D5, #5710): before EVERY admission the pump
// re-reads the stop for the base's account and repository
// (mergeQueueAllStopHolds). While a stop binds, or the read fails, it reads
// the live entry lock-free (mergeQueueLiveEntryOnly) instead of AdmitNext or
// the boot re-claim and drives it through the branch above (merge-on-pass
// holds repository_all_stop), skips the C5 gate re-check, and admits no held
// entry. A release pumps the repository's bases again.
func (s *Server) pumpMergeCandidateQueueWith(ctx context.Context, base mergequeue.Base, boot bool) map[uuid.UUID]mergeCandidateAdmitResult {
	out := map[uuid.UUID]mergeCandidateAdmitResult{}
	if s.cfg.MergeQueue == nil {
		return out
	}
	// ADR-156 (#5753): after the loop, a waiting operator merge window on the
	// base tries to take effect, so a landing turn hands over at once.
	defer s.mergeWindowTakeEffectAfterPump(ctx, base)
	readvances := 0
	for i := 0; i < mergeCandidateQueueMaxAdmissions; i++ {
		var adm mergequeue.Admission
		var err error
		// ADR-151 D5 (#5710, V1): the repository all stop is re-read
		// immediately before EVERY fresh admission, the boot re-claim
		// included, so a stop engaged mid-pump (after a live entry settled)
		// refuses the next admission. While a stop binds the base, or the
		// read fails, the live entry is read lock-free INSTEAD of admitting:
		// it is still driven below (drain), and no held row is admitted.
		stopHeld := s.mergeQueueAllStopHolds(ctx, base)
		switch {
		case stopHeld:
			adm, err = s.mergeQueueLiveEntryOnly(ctx, base)
		case boot && i == 0:
			adm, err = s.mergeQueueBootAdmit(ctx, base)
		default:
			adm, err = s.cfg.MergeQueue.AdmitNext(ctx, base)
		}
		if err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"merge-candidate queue: admit failed; the base is left as it is until the next pump",
				slog.String("repo", base.Repo), slog.String("base_ref", base.BaseRef),
				slog.String("error", err.Error()))
			return out
		}
		if len(adm.Occupied) > 0 && !adm.Admitted {
			// R11: an occupied base admits nothing but its occupant's own
			// held entry (ADR-152 D2).
			occupants := make([]string, 0, len(adm.Occupied))
			for _, id := range adm.Occupied {
				occupants = append(occupants, id.String())
			}
			s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
				"merge-candidate queue: the base is occupied by another run's merge dispatch; nothing is admitted until it is observed merged or closed",
				slog.String("repo", base.Repo), slog.String("base_ref", base.BaseRef), slog.Any("occupants", occupants))
		}
		if adm.Entry == nil {
			return out
		}
		if !adm.Admitted {
			// Validate the live entry holding the line.
			if s.mergeCandidateQueueRunTerminal(ctx, adm.Entry.RunID) {
				s.settleMergeCandidateQueueEntry(ctx, *adm.Entry, mergequeue.StateDropped, mergeCandidateQueueReasonRunTerminal)
				continue
			}
			e := *adm.Entry
			if e.State != mergequeue.StateLive {
				return out
			}
			var cont bool
			mctx, cancel := mergeCandidateAdmissionContext(pglock.Detach(ctx))
			switch {
			case e.Phase == mergequeue.PhasePassed && e.MergeIntentAt != nil:
				if s.mergeInFlight.has(e.RunID) {
					// #4876 (ruling R8c kept): THIS process's decision released
					// its claim and returned the entry to passed under the lock;
					// it applies the outcome and clears its mark, so a
					// concurrent same-process pump neither claims nor merges.
					break
				}
				// ADR-093 D3: the live head of line passed and carries the
				// operator's merge intent, so the queue merges it.
				req := mergeOnPassRequest{Entry: e, IntentSequence: e.MergeIntentSequence, Ledger: s.mergeDispatchLedger()}
				decided := s.mergeQueueMergeOnPass(mctx, req)
				o := s.mergeOnPassEnforceExpiredWait(mctx, req, decided) // ADR-112 R3: an expired wait yields on a pre-claim readvance or transient hold
				o = s.mergeOnPassEnforceGateWait(mctx, req, o)           // docs/adr/112 A3.2: a merge-gate leg holds on its window or yields
				cont = s.applyMergeOnPassOutcome(mctx, e, o, &readvances)
				if decided.InFlightMarked {
					// Ruling R8c: after the outcome is applied, and only this
					// decision's own mark (#4298 48a65a85).
					s.mergeInFlight.clear(e.RunID)
				}
			case e.Phase == mergequeue.PhaseMerging || e.Phase == mergequeue.PhaseSettling:
				if s.mergeInFlight.has(e.RunID) {
					// THIS process is mid-merge for the run: its own decision
					// applies the outcome.
					break
				}
				o := s.mergeQueueResumeMerge(mctx, e)
				cont = s.applyMergeOnPassOutcome(mctx, e, o, &readvances)
			case e.Phase == mergequeue.PhaseVerifying || e.Phase == mergequeue.PhaseUnverified:
				cont = s.mergeQueueResumeVerifying(mctx, e)
			case !stopHeld && (e.Phase == mergequeue.PhaseAdmitted || e.Phase == mergequeue.PhaseAdvancing) && s.mergeQueueGateHolds.take(e):
				// C5: a re-claimed admission the R7 gate held re-checks the
				// gate now rather than at AdmissionStaleAfter. Skipped (and
				// the hold mark kept) under a repository all stop: the
				// re-check rebases and begins a new verify pass.
				res := s.admitMergeCandidateEntryReclaimed(mctx, e, true)
				out[e.RunID] = res
				cont = res.outcome == admitSettled || res.outcome == admitLive || res.outcome == admitYielded
			}
			cancel()
			if !cont {
				return out
			}
			continue
		}
		actx, cancel := mergeCandidateAdmissionContext(ctx)
		s.writeMergeCandidateQueueAudit(actx, CategoryMergeCandidateQueueAdmitted, *adm.Entry,
			map[string]any{"readmitted": adm.Readmitted})
		res := s.admitMergeCandidateEntryReclaimed(actx, *adm.Entry, adm.Readmitted)
		cancel()
		out[adm.Entry.RunID] = res
		stop := res.outcome != admitSettled && res.outcome != admitLive && res.outcome != admitYielded // ADR-093 slice 2 / ADR-112 R3: a settle, a live admission or a yield continues the pump
		if stop {
			return out
		}
	}
	return out
}

// mergeQueueAllStopHolds reports whether a repository all stop (ADR-151 D5,
// #5710) holds base's fresh admissions: a stop binds the base's repository
// for the base's account (allstop.Binds through the admission scope), or the
// stop read failed (fail closed). The pump calls it before every admission.
// The read is lock-free: an admission already past this read when an engage
// commits can still complete.
func (s *Server) mergeQueueAllStopHolds(ctx context.Context, base mergequeue.Base) bool {
	stops, err := s.repositoryAllStop(ctx, base.AccountID, base.Repo)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"merge-candidate queue: the repository all stop is unreadable; admitting nothing (fail closed), the live entry is still driven",
			slog.String("repo", base.Repo), slog.String("base_ref", base.BaseRef), slog.String("error", err.Error()))
		return true
	}
	if len(stops) > 0 {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
			"merge-candidate queue: a repository all stop is engaged; admitting nothing, the live entry is still driven",
			slog.String("repo", base.Repo), slog.String("base_ref", base.BaseRef), slog.Int("stops", len(stops)))
		return true
	}
	return false
}

// mergeQueueLiveEntryOnly is the pump's admission read while a repository
// all stop holds the base: the base's live entry, read lock-free through
// Store.ListForBase (the live entry first), as an un-admitted Admission, or
// the zero Admission when nothing is live. It admits nothing and re-claims
// nothing: a stale or pre-boot admission waits for the first pump after the
// release (a bounded delay, not a loss).
func (s *Server) mergeQueueLiveEntryOnly(ctx context.Context, base mergequeue.Base) (mergequeue.Admission, error) {
	entries, err := s.cfg.MergeQueue.ListForBase(ctx, base)
	if err != nil {
		return mergequeue.Admission{}, err
	}
	if len(entries) == 0 || entries[0].State != mergequeue.StateLive {
		return mergequeue.Admission{}, nil
	}
	live := entries[0]
	return mergequeue.Admission{Entry: &live}, nil
}

// applyMergeOnPassOutcome applies one merge-on-pass decision for the live
// entry e and reports whether the pump continues:
//   - merged: the decision settled it inside the lock (D3); otherwise the
//     merge is a fact and it is settled merged here. Continue.
//   - settle: SettlePassed with the epoch the decision read when e is in
//     phase passed (the passed branch, #5154), SettleAt when the D8 resume
//     decided it for a merging or settling entry (resume-branch settles
//     must still land on a merging entry). Continue on a settle; a CAS
//     conflict (another admission owns it, or on the passed branch its
//     phase moved past passed) stops. A forge_merge_refused ejection the
//     decision already settled under the lock (Settled: its released-claim
//     reset missed, ADR-093 D4) is a terminal no-op here and continues.
//   - readvance: UnadmitPassed at the epoch read, returning it to held at
//     its place so its next admission re-advances it. Continue, bounded by
//     mergeQueueMaxReadvancesPerPump; a CAS conflict (another admission owns
//     it, or its phase moved past passed: a concurrent pump stamped merging
//     and may hold the dispatch claim, #4876) stops.
//   - await_approval (ADR-112 R3 row 3): start or continue the persisted
//     approval wait (Store.ApprovalWaitPassed, expiry judged on the database
//     clock; #5154: refused once the phase moved past passed). Before expiry the entry holds the line and the pump stops (it
//     admits nothing else; the next pump re-decides); at expiry it yields as
//     below. A CAS conflict or a failed write stops.
//   - yield (ADR-112 R3 rows 2 and 4, or an expired wait): Store.YieldPassed
//     at the epoch read (held, marked), merge_queue_yielded, then CONTINUE to the
//     next held entry. A yield does not count against the readvance bound:
//     AdmitNext skips a yielded row, so it cannot return in this pump. A CAS
//     conflict stops.
//   - await_gate (docs/adr/112 A3.2): mergeOnPassEnforceGateWait left the
//     epoch's merge-gate window open and unexpired, so the head of line
//     waits for its merge-gate legs (pending checks or a settling review)
//     and the pump stops, never a drop; the next pump re-decides.
//   - expired_yielded (ADR-112 R3, #4748; docs/adr/112 A3.2): the
//     expired-wait or merge-gate wait enforcement already yielded the entry
//     under the merge-intent lock; CONTINUE, not counted against the
//     readvance bound (AdmitNext skips a yielded row).
//   - held: stop; the next pump re-decides.
//
// It runs OUTSIDE the merge-intent lock (the pump's detached context): an
// approval or merge-gate wait is an outcome repeated across pumps, never
// held inside the lock. So the passed-branch settle, the readvance, the
// approval wait and both yields compare-and-swap on phase passed as well as
// the epoch (SettlePassed, UnadmitPassed, ApprovalWaitPassed, YieldPassed;
// #4876, #5154): SetPhase(merging) keeps the epoch, and merging is stamped
// under the lock before every queue claim, so a stale outcome landing after
// another pump claimed the dispatch is refused instead of dropping, ejecting,
// re-opening or returning a claimed entry. A decision that released its own
// claim returns the entry to passed under the lock first
// (mergeOnPassReleasedToPassed). Resume-branch settles stay SettleAt. Not
// every out-of-lock write is phase-guarded: the merge-gate wait's GateWait
// (mergeOnPassEnforceGateWait) is still a live + epoch CAS only, a known
// residual.
func (s *Server) applyMergeOnPassOutcome(ctx context.Context, e mergequeue.Entry, o mergeOnPassOutcome, readvances *int) bool {
	log := func(msg string, attrs ...slog.Attr) {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo, msg, append([]slog.Attr{
			slog.String("run_id", e.RunID.String()), slog.String("outcome", string(o.Kind)),
			slog.String("reason", o.Reason), slog.String("detail", o.Detail)}, attrs...)...)
	}
	switch o.Kind {
	case mergeOnPassMerged:
		if !o.Settled {
			res, err := s.cfg.MergeQueue.Settle(ctx, e.ID, mergequeue.StateMerged, mergeCandidateQueueReasonMergedByQueue)
			if err != nil {
				log("merge queue: the merged entry could not be settled; the next pump re-reads the merged PR",
					slog.String("error", err.Error()))
				return false
			}
			if res.Settled {
				s.writeMergeCandidateQueueAudit(ctx, CategoryMergeCandidateQueueSettled, res.Entry,
					map[string]any{"from_state": string(e.State)})
			}
		}
		return true
	case mergeOnPassSettle:
		var ej *mergeQueueEjection
		if o.ForgeReason != "" {
			// ADR-093 D4: a typed forge refusal names its code and the
			// forge's (sanitised) reason on the ejection row.
			ej = &mergeQueueEjection{ForgeReason: o.ForgeReason, ForgeDetail: o.ForgeDetail}
		}
		// #5154: the passed branch moves only a passed entry; the D8
		// resume's settles (e.Phase merging or settling) stay phase-agnostic.
		settlePassedOnly := e.Phase == mergequeue.PhasePassed
		return s.settleMergeCandidateQueueEntryAtPhaseWith(ctx, e, o.State, o.Reason, ej, settlePassedOnly) == admitSettled
	case mergeOnPassReadvance:
		if *readvances >= mergeQueueMaxReadvancesPerPump {
			log("merge queue: merge-on-pass readvance bound reached; the next pump re-decides")
			return false
		}
		if _, err := s.cfg.MergeQueue.UnadmitPassed(ctx, e.ID, e.AdmissionEpoch); err != nil {
			log("merge queue: merge-on-pass readvance did not return the entry to held; another admission owns it or its phase moved past passed",
				slog.String("error", err.Error()))
			return false
		}
		*readvances++
		log("merge queue: merge-on-pass readvances the entry at its place")
		return true
	case mergeOnPassAwaitApproval:
		res, err := s.cfg.MergeQueue.ApprovalWaitPassed(ctx, e.ID, e.AdmissionEpoch, s.mergeQueueApprovalWait())
		if err != nil {
			log("merge queue: the approval wait could not be recorded; the next pump re-decides",
				slog.String("error", err.Error()))
			return false
		}
		if !res.Expired {
			log("merge queue: the head of line waits for a qualifying forge approval",
				slog.String("next_step", o.Yield.NextStep), slog.Duration("remaining", res.Remaining))
			return false
		}
		return s.yieldMergeQueueEntry(ctx, res.Entry, o.Yield, mergeQueueYieldSiteMergeOnPass, true)
	case mergeOnPassYield:
		return s.yieldMergeQueueEntry(ctx, e, o.Yield, mergeQueueYieldSiteMergeOnPass, true)
	case mergeOnPassAwaitGate:
		log("merge queue: the head of line waits for its merge-gate legs",
			slog.String("yield_reason", o.Yield.Reason), slog.String("next_step", o.Yield.NextStep),
			slog.Duration("remaining", o.GateRemaining))
		return false
	case mergeOnPassExpiredYielded:
		log("merge queue: an expired approval or merge-gate wait yielded the entry; the pump continues",
			slog.String("next_step", o.Yield.NextStep))
		return true
	case mergeOnPassRedecide:
		// ADR-093 D8: the resume returned the entry to passed (no dispatch
		// claim, or an orphaned open-PR claim the resume already released
		// under ADR-109 A2, named by o.Reason); the pump's next iteration runs
		// ordinary merge-on-pass with no claim standing.
		log("merge queue: the resume returned a merging entry to passed; merge-on-pass re-decides")
		return true
	}
	log("merge queue: merge-on-pass holds the entry")
	return false
}

// pumpMergeCandidateQueueDetached pumps base on a detached goroutine bounded
// by mergeCandidateAdmissionContext and tracked by bgMergeQueuePump (so
// Server.Shutdown drains it): the merge_run enqueue arm answers without
// waiting on an admission's auto-advance or pass start (approval condition
// C6). It runs the train cycle after the depth-1 pump (K8: detached).
func (s *Server) pumpMergeCandidateQueueDetached(ctx context.Context, base mergequeue.Base) {
	if s.cfg.MergeQueue == nil {
		return
	}
	pctx, cancel := mergeCandidateAdmissionContext(ctx)
	s.bgMergeQueuePump.Add(1)
	go func() {
		defer s.bgMergeQueuePump.Done()
		defer cancel()
		s.pumpMergeCandidateQueueCycle(pctx, base, true) // K8: detached, so the train cycle runs
	}()
}

// mergeQueueAdmissionYield is docs/adr/112 A3.3's yield for an
// intent-bearing entry determined ineligible at admission whose reasons are
// not undeterminable and carry no non-retryable leg (legs.Other): row 3, the
// R2 veto (ADR-112 R3 row 2), alone or beside red checks, wins (A3.5 tier 1);
// row 4, red checks and/or a settling review with no veto, is the merge-gate
// yield (mergeGateYieldFor). ok=false: no row applies (the entry drops).
func mergeQueueAdmissionYield(legs mergeGateLegs, r mergeQueueEligibilityResult) (mergeQueueYield, bool) {
	if legs.Undeterminable || legs.Other {
		return mergeQueueYield{}, false
	}
	if legs.Veto {
		for _, x := range r.Reasons {
			if x.Code == mergeQueueReasonForgeApprovalVetoed {
				return newMergeQueueYield(mergeCandidateQueueReasonForgeApprovalVetoed, x.Detail, mergeQueueYieldRowVeto), true
			}
		}
	}
	return mergeGateYieldFor(legs, r)
}

// mergeQueueReasonsText renders eligibility reasons as "code: detail; …".
func mergeQueueReasonsText(reasons []mergeQueueIneligibility) string {
	parts := make([]string, 0, len(reasons))
	for _, r := range reasons {
		parts = append(parts, r.Code+": "+r.Detail)
	}
	return strings.Join(parts, "; ")
}

// mergeCandidateAdmissionContext is the context ONE admission runs on:
// detached from ctx's cancellation (WithoutCancel keeps its values and drops
// its deadline) and bounded by a fresh mergeCandidateQueueHandOffBudget. An
// admission nested inside another (a settle's pump) gets its own budget rather
// than inheriting what is left of its parent's.
func mergeCandidateAdmissionContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), mergeCandidateQueueHandOffBudget)
}

// MergeCandidateQueuePumpInterval is the periodic pump's tick: the bound on
// how long a base stays stalled behind a live entry whose run went terminal
// through a path that does not release the queue (a failure, a sweep).
const MergeCandidateQueuePumpInterval = time.Minute

// PumpMergeCandidateQueues pumps every base with a held or live entry once and
// returns how many bases it pumped. Each pump drops a live entry whose run is
// terminal and re-claims a stale admission, so this one sweep is the liveness
// backstop for every hand-off an event hook missed. A list error is logged and
// pumps nothing; the next tick retries.
func (s *Server) PumpMergeCandidateQueues(ctx context.Context) int {
	if s.cfg.MergeQueue == nil {
		return 0
	}
	// ADR-152 D2 (P2): the occupancy self-heal and the crash-left inline
	// sweep run on every tick, before the bases are pumped.
	s.healMergeBaseOccupancies(ctx)
	// ADR-156 X7 (#5753): every standing operator merge window is ticked
	// (bounds first, then its forge read), covering a window-only base.
	s.tickMergeWindows(ctx)
	bases, err := s.cfg.MergeQueue.ActiveBases(ctx)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"merge-candidate queue: listing active bases failed; the next pump tick retries",
			slog.String("error", err.Error()))
		return 0
	}
	for _, b := range bases {
		s.pumpMergeCandidateQueueCycle(ctx, b, true) // K8: the periodic pump runs the train cycle
	}
	// ADR-150 D4 (#5648 S8): a base that left the active set still owes its
	// pending branch deletions.
	s.drainTrainPendingInactive(ctx, bases)
	return len(bases)
}

// StartMergeCandidateQueuePump starts the periodic pump on its own goroutine
// and returns. It joins bgMergeQueuePump BEFORE the goroutine starts, so
// Server.Shutdown drains the loop, bounded by the shutdown context (#4303),
// even when it follows at once: an Add from a zero counter inside the
// goroutine would race Shutdown's Wait (#6017).
func (s *Server) StartMergeCandidateQueuePump(ctx context.Context, interval time.Duration) {
	s.bgMergeQueuePump.Add(1)
	go func() {
		defer s.bgMergeQueuePump.Done()
		s.runMergeCandidateQueuePump(ctx, interval)
	}()
}

// runMergeCandidateQueuePump pumps every active base once at boot and then on
// every interval tick, returning when ctx is cancelled. ctx (fishhawkd's
// signal context) gates only the ticker and NEW admissions: an admission the
// loop already claimed runs detached to completion (pumpMergeCandidateQueue).
// StartMergeCandidateQueuePump owns its bgMergeQueuePump registration.
func (s *Server) runMergeCandidateQueuePump(ctx context.Context, interval time.Duration) {
	// ADR-156 approval condition C3: with the window wiring refused the
	// daemon refuses to boot (Start), so the pump never starts a pass that
	// could not honour a standing window.
	if s.mergeWindowWiringErr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelError, "merge-candidate queue pump refused: the operator merge-window wiring is invalid",
			slog.String("error", s.mergeWindowWiringErr.Error()))
		return
	}
	// ADR-093 D8: the boot pass resumes every live entry from its last
	// recorded step first, re-claiming a dead process's admission.
	s.resumeMergeCandidateQueues(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.PumpMergeCandidateQueues(ctx)
		}
	}
}

// mergeCandidateQueueRunTerminal reports whether the run is terminal. A read
// error is NOT terminal: an uncertain read never drops an entry.
func (s *Server) mergeCandidateQueueRunTerminal(ctx context.Context, runID uuid.UUID) bool {
	r, err := s.cfg.RunRepo.GetRun(ctx, runID)
	if err != nil {
		return errors.Is(err, run.ErrNotFound)
	}
	return r.State.IsTerminal()
}

// admitMergeCandidateEntry runs one admission (ADR-092 D2): re-read the PR,
// drop it when the run is terminal or the PR is merged/closed, auto-advance a
// behind branch under the system actor, re-anchor to the resulting head, then
// act on that head's verify state. When the auto-advance PERFORMED a merge,
// the ADR-096 verdict transfer runs first: enforce may transfer the prior
// head's passed verdict (the head then reads passed and no pass starts),
// shadow classifies async after the pass start. It reports whether the entry was settled
// (so the pump admits the next). A TRANSIENT failure (an unreadable run or PR,
// an undeterminable advance, a failed merge) returns the entry to held at its
// original place and stops the pump; a conflict ejects. ctx is the admission
// context pumpMergeCandidateQueue derived (mergeCandidateAdmissionContext):
// already detached from the pump caller's cancellation, so every step here,
// the recovery Unadmit included, runs to completion or to its own budget.
func (s *Server) admitMergeCandidateEntry(ctx context.Context, e mergequeue.Entry) mergeCandidateAdmitResult {
	return s.admitMergeCandidateEntryReclaimed(ctx, e, false)
}

// admitMergeCandidateEntryReclaimed is admitMergeCandidateEntry; reclaimed
// marks a RE-CLAIMED admission (the boot instant or AdmissionStaleAfter):
// after the run/PR reads and their settles, and BEFORE eligibility, the
// behind-probe or any advance, the ADR-115 D4 / ruling R7 gate runs
// (mergeQueueRunStageLive). Live: an in_flight verify state at the anchored
// head is the entry's own pass (phase verifying, admitLive); otherwise the
// entry is held live at its new epoch with no write (admitGateHeld). Every
// admission stamps phase advancing right before the behind-probe (D8).
func (s *Server) admitMergeCandidateEntryReclaimed(ctx context.Context, e mergequeue.Entry, reclaimed bool) mergeCandidateAdmitResult {
	unadmit := func(why string) mergeCandidateAdmitResult {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"merge-candidate queue: admission failed transiently; entry returned to held at its place",
			slog.String("run_id", e.RunID.String()), slog.String("reason", why))
		outcome := admitReturnedToHeld
		if _, err := s.cfg.MergeQueue.Unadmit(ctx, e.ID, e.AdmissionEpoch); err != nil {
			if errors.Is(err, mergequeue.ErrStateConflict) {
				outcome = admitStale
			}
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"merge-candidate queue: unadmit failed; the stale-admission bound re-runs it",
				slog.String("run_id", e.RunID.String()), slog.String("error", err.Error()))
		}
		return mergeCandidateAdmitResult{outcome: outcome, refusal: &mergeCandidateVerifyRefusal{
			Reason: "the merge-candidate queue admission could not complete (" + why + "); the pass stays held at its place and is re-admitted on the next queue event"}}
	}
	settle := func(state mergequeue.State, reason, why string) mergeCandidateAdmitResult {
		return mergeCandidateAdmitResult{outcome: s.settleMergeCandidateQueueEntryAt(ctx, e, state, reason), refusal: &mergeCandidateVerifyRefusal{
			Reason: "the merge-candidate queue " + string(state) + " this pass (" + reason + "): " + why}}
	}

	runRow, err := s.cfg.RunRepo.GetRun(ctx, e.RunID)
	if err != nil {
		if errors.Is(err, run.ErrNotFound) {
			return settle(mergequeue.StateDropped, mergeCandidateQueueReasonRunTerminal, "the run no longer exists")
		}
		return unadmit("the run could not be read: " + err.Error())
	}
	if runRow.State.IsTerminal() {
		return settle(mergequeue.StateDropped, mergeCandidateQueueReasonRunTerminal, "the run is "+string(runRow.State))
	}
	if runRow.InstallationID == nil || *runRow.InstallationID == 0 {
		return unadmit("the run has no installation to read its pull request")
	}
	scope := forge.FromGitHubInstallationID(*runRow.InstallationID)
	repo, err := parseRepoOwnerName(runRow.Repo)
	if err != nil {
		return unadmit("the run repo is unparseable: " + err.Error())
	}
	prNumber := parsePRNumberFromURL(runRow.PullRequestURL)
	if prNumber <= 0 {
		return unadmit("the run has no tracked pull request")
	}
	pr, err := s.cfg.GitHub.GetPullRequest(ctx, scope, repo, prNumber)
	if err != nil {
		return unadmit("reading the pull request failed: " + err.Error())
	}
	if pr.Merged {
		return settle(mergequeue.StateDropped, mergeCandidateQueueReasonPRMergedExternally, "the pull request was merged outside the queue")
	}
	if pr.State == "closed" {
		return settle(mergequeue.StateDropped, mergeCandidateQueueReasonPRClosed, "the pull request is closed")
	}
	head, branch := pr.HeadSHA, pr.HeadRef
	if head == "" || branch == "" {
		return unadmit("the pull request returned an empty head sha or branch")
	}
	if reclaimed {
		if r, held := s.mergeQueueReclaimGate(ctx, runRow, e); held {
			return r
		}
	}

	// ADR-093 slice 1 (E87.4 / #4295): re-evaluate eligibility on the PR's
	// current head BEFORE the behind probe and auto-advance. docs/adr/112
	// A3.3's table for an intent-bearing entry, FIRST matching row: (1)
	// undeterminable → unadmit (stays held at its place, intent kept); (2) a
	// non-retryable determined reason (legs.Other) → dropped
	// not_merge_eligible, even beside a veto or a retryable leg; (3) the R2
	// veto, alone or beside red checks → the veto yield (ADR-112 R3 row 2);
	// (4) red checks and/or a settling review, no veto → the merge-gate
	// yield (mergeGateYieldFor). A yield lands at the admission epoch (FIFO
	// position and episode state kept), never a drop. An entry without
	// intent keeps the drop.
	if elig := s.mergeQueueAdmissionEligibilityAt(ctx, runRow, head, mergeQueueAnchorFor(e)); !elig.Eligible {
		legs := mergeGateLegsOf(elig)
		if legs.Undeterminable {
			return unadmit("merge-queue eligibility could not be determined: " + mergeQueueReasonsText(elig.Reasons))
		}
		if y, ok := mergeQueueAdmissionYield(legs, elig); ok && e.MergeIntentAt != nil {
			if !s.yieldMergeQueueEntry(ctx, e, y, mergeQueueYieldSiteAdmission, false) { // an admitted/advancing entry: plain Yield
				return mergeCandidateAdmitResult{outcome: admitStale, refusal: &mergeCandidateVerifyRefusal{
					Reason: "the merge-candidate queue could not yield this entry (another admission owns it, or the write failed)"}}
			}
			return mergeCandidateAdmitResult{outcome: admitYielded, refusal: &mergeCandidateVerifyRefusal{
				Reason: "the merge-candidate queue yielded this entry (" + y.Reason + ", next step " + y.NextStep + "): " + y.Detail}}
		}
		return settle(mergequeue.StateDropped, mergeCandidateQueueReasonNotMergeEligible,
			"the run is no longer merge-queue eligible ("+mergeQueueReasonsText(elig.Reasons)+"); fishhawk_merge_run re-enqueues it at the tail once it is")
	}

	// ADR-093 D8: record the advancing step before the behind-probe.
	if _, err := s.cfg.MergeQueue.SetPhase(ctx, e.ID, e.AdmissionEpoch, mergequeue.PhaseAdvancing); err != nil {
		if errors.Is(err, mergequeue.ErrStateConflict) {
			return mergeCandidateAdmitResult{outcome: admitStale, refusal: &mergeCandidateVerifyRefusal{
				Reason: "another merge-candidate queue admission owns this entry now (" + err.Error() + ")"}}
		}
		return unadmit("the advancing step could not be recorded: " + err.Error())
	}
	e.Phase = mergequeue.PhaseAdvancing
	behind, err := s.cfg.GitHub.CompareCommits(ctx, scope, repo, head, e.BaseRef)
	if err != nil {
		return unadmit("the behind-probe failed: " + err.Error())
	}
	// transfer is the ADR-096 clean-advance request, set only when THIS
	// admission performed the auto-advance (E87.2 / #4293).
	var transfer *mergeCandidateTransferRequest
	if len(behind) > 0 {
		adv, ref := s.advanceRunBranch(ctx, runRow, mergeCandidateSystemActor(),
			"merge-candidate queue admission (ADR-092): the branch fell behind "+e.BaseRef+" while held")
		if ref != nil {
			if ref.Kind == rebaseAdvanceRefusalConflict {
				return settle(mergequeue.StateEjected, mergeCandidateQueueReasonAdvanceConflict,
					"advancing the branch onto "+e.BaseRef+" conflicted; resolve it with fishhawk_rebase_run_branch, which re-queues the pass")
			}
			why := ref.Reason
			if ref.Err != nil {
				why = ref.Err.Error()
			}
			return unadmit("the auto-advance was refused (" + ref.Kind + "): " + why)
		}
		if adv.NewHeadSHA == "" {
			return unadmit("the auto-advance merged but its resulting head could not be read back")
		}
		if adv.MergePerformed {
			// Clean only when the new head IS the merge commit AND that merge
			// commit's parents were verified as exactly [prior head, base tip]
			// (ADR-112 R1(a)(ii), adv.CleanVerified): a concurrent push the
			// post-merge re-read observed, or an unverified parent list, is
			// not_clean_advance.
			transfer = &mergeCandidateTransferRequest{Run: runRow, PriorHead: head, NewHead: adv.NewHeadSHA,
				MergePerformed: adv.MergeCommitSHA != "" && adv.NewHeadSHA == adv.MergeCommitSHA && adv.CleanVerified,
				Cause:          mergeCandidateCauseBaseAdvance}
			if e.MergeIntentAt != nil {
				s.writeMergeQueueRow(ctx, CategoryMergeQueueAdvanced, e, map[string]any{
					"prior_head_sha":   head,
					"new_head_sha":     adv.NewHeadSHA,
					"merge_commit_sha": adv.MergeCommitSHA,
					"clean":            transfer.MergePerformed,
					"base_tip_sha":     adv.BaseTipSHA,
					"clean_verified":   adv.CleanVerified,
					"admission_epoch":  e.AdmissionEpoch,
				})
			}
		}
		head = adv.NewHeadSHA
	}
	if transfer != nil {
		// SHADOW classifies ASYNC, after the pass start below, never on this
		// hand-off path (a no-op outside shadow).
		defer s.scheduleMergeCandidateTransferShadow(*transfer)
	}
	if head != e.AnchoredHeadSHA {
		re, err := s.cfg.MergeQueue.ReanchorAt(ctx, e.ID, e.AdmissionEpoch, head, "")
		if errors.Is(err, mergequeue.ErrStateConflict) {
			return mergeCandidateAdmitResult{outcome: admitStale, refusal: &mergeCandidateVerifyRefusal{
				Reason: "another merge-candidate queue admission owns this entry now (" + err.Error() + ")"}}
		}
		if err != nil {
			return unadmit("re-anchoring the entry failed: " + err.Error())
		}
		e = re
		s.writeMergeCandidateQueueAudit(ctx, CategoryMergeCandidateQueueReanchored, e, map[string]any{"at_admission": true})
	}

	if transfer != nil {
		// ENFORCE decides BEFORE the verify-state read: a durable transferred
		// row makes that read answer passed, so the switch below sets phase
		// passed and starts no pass, trigger or slot. The classification gets
		// only a SUB-budget of ctx that leaves mergeCandidateTransferHandOffReserve
		// for the reads, the pass start and Unadmit; a spent sub-budget is
		// undecidable:deadline_exceeded, a refusal, so the pass still starts.
		req := *transfer
		req.Reserve = mergeCandidateTransferHandOffReserve
		s.mergeCandidateTransferEnforce(ctx, req)
	}

	st, err := s.mergeCandidateVerifyState(ctx, runRow, head)
	if err != nil {
		return unadmit("the merge-candidate verify state could not be read: " + err.Error())
	}
	switch st.State {
	case mergeCandidateStateFailed:
		return settle(mergequeue.StateEjected, mergeCandidateQueueReasonVerifyFailed, "the head already has a failed merge-candidate verdict")
	case mergeCandidateStateInFlight, mergeCandidateStatePassed, mergeCandidateStateNotRequired:
		source := mergeQueueVerifiedSourceAlreadyPassed
		if transfer != nil {
			source = mergeQueueVerifiedSourceTransfer
		}
		return mergeCandidateAdmitResult{outcome: s.applyMergeCandidateStartToEntry(ctx, e, st.State, source),
			start: &mergeCandidateVerifyStart{State: st.State, StageID: st.StageID}}
	}

	start, refusal := s.beginMergeCandidateVerifyPass(ctx, e.RunID, mergeCandidateVerifyParams{
		Branch: branch, BaseRef: e.BaseRef, HeadSHA: head, Cause: st.Cause,
	}, mergeCandidateSystemActor())
	if refusal != nil && refusal.Transient {
		// #4391 (approval condition C1): begin's superseded-fix-up arm, or its
		// fenced PENDING REPLACEMENT arm (#4811), could not take the implement
		// stage's admission fence within its bound; the next pump re-admits
		// the entry, which stays held rather than ejected pass_not_startable.
		return unadmit(refusal.Reason)
	}
	if refusal != nil {
		return settle(mergequeue.StateEjected, mergeCandidateQueueReasonPassNotStartable, refusal.Reason)
	}
	return mergeCandidateAdmitResult{start: start,
		outcome: s.applyMergeCandidateStartToEntry(ctx, e, start.State, mergeQueueVerifiedSourceAlreadyPassed)}
}

// mergeCandidateQueueOnVerdict applies a recorded pass result to the run's
// LIVE entry anchored at that head (D4): failed → ejected verify_failed and
// the base is pumped; passed → phase passed (holds the line until merge, or
// until releaseMergeCandidateQueueOnReopen drops it on a re-open, #4352);
// not_executed → phase unverified (still holds the line; the operator's next
// fishhawk_rebase_run_branch re-triggers it). A verdict for a head other than
// the anchored one, or for a run with no live entry, changes nothing.
//
// It returns the entry THIS call ejected (nil otherwise). The red-pass
// ejection DEFERS its merge_queue_ejected row (ADR-093 D4, #4297): the caller
// writes it after routeMergeCandidateFailure, so the row records what ADR-090
// D6 actually did.
func (s *Server) mergeCandidateQueueOnVerdict(ctx context.Context, runID uuid.UUID, headSHA, result string) *mergequeue.Entry {
	if s.cfg.MergeQueue == nil {
		return nil
	}
	st, found, err := s.cfg.MergeQueue.ActiveForRun(ctx, runID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"merge-candidate queue: verdict hook could not read the run's entry",
			slog.String("run_id", runID.String()), slog.String("error", err.Error()))
		return nil
	}
	if !found || st.Entry.State != mergequeue.StateLive || st.Entry.AnchoredHeadSHA != headSHA {
		return nil
	}
	if st.Entry.Phase == mergequeue.PhaseMerging || st.Entry.Phase == mergequeue.PhaseSettling {
		// ADR-093 D8 (approval condition C4): a late or duplicate verdict
		// never resets, unverifies or ejects an entry whose queue claim may
		// still be dispatched; the merge-on-pass decision or the restart
		// resume settles it.
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
			"merge-candidate queue: a verdict reached an entry in its merging step; the entry is left as it is",
			slog.String("run_id", runID.String()), slog.String("phase", string(st.Entry.Phase)),
			slog.String("head_sha", headSHA), slog.String("result", result))
		return nil
	}
	switch result {
	case mergeCandidateResultFailed:
		if ejected, ok := s.settleMergeCandidateQueueEntryWith(ctx, st.Entry, mergequeue.StateEjected, mergeCandidateQueueReasonVerifyFailed,
			&mergeQueueEjection{Deferred: true}); ok {
			return &ejected
		}
	case mergeCandidateResultPassed:
		if s.setMergeCandidateQueuePhaseAt(ctx, st.Entry, mergequeue.PhasePassed) == admitLive {
			if st.Entry.MergeIntentAt != nil {
				s.writeMergeQueueVerified(ctx, st.Entry, headSHA, mergeQueueVerifiedSourcePass)
				// ADR-093 D3: merge-on-pass runs from the pump; pump DETACHED
				// so the verdict upload never waits on a forge merge.
				s.pumpMergeCandidateQueueDetached(pglock.Detach(ctx), st.Entry.Base())
			}
		}
	case mergeCandidateResultNotExecuted:
		s.setMergeCandidateQueuePhase(ctx, st.Entry, mergequeue.PhaseUnverified)
	}
	return nil
}

// mergeCandidateQueueHandOffBudget bounds ONE admission: every entry
// pumpMergeCandidateQueue admits gets a fresh budget, on every trigger path
// (the periodic pump, the webhook PR-resolution hook, the verdict and cancel
// hooks, the re-open release, a rebase's serialize). Separately it bounds the PR-resolution hook's
// own entry read and settle. An admission runs detached from its caller's
// cancellation because one admission's auto-advance alone can spend the
// bounded post-merge re-read and then its own detached
// rebasePostMergeTailBudget tail, while its caller may be a webhook delivery
// (cancelled when the forge stops listening, ~10s) or fishhawkd's signal
// context (cancelled at shutdown, #4303). On a cancelled context the
// re-anchor, the pass start AND the recovery Unadmit would all fail, leaving
// the entry live in phase admitted until mergequeue.AdmissionStaleAfter
// re-claims it. Twice the tail budget leaves the post-advance steps room after
// a full-length tail.
//
// What the caller ctx still gates is only the TOP-LEVEL AdmitNext. An
// admission that settles its entry (eject/drop) pumps the base again on its
// own detached context, so a nested chain's admissions keep running after a
// shutdown signal until Server.Shutdown's drain closes. A chain (one webhook
// hand-off that ejects entry after entry) is therefore no longer bounded as a
// whole: each admission is, and the chain is bounded by the number of held
// entries (and mergeCandidateQueueMaxAdmissions per pump).
const mergeCandidateQueueHandOffBudget = 2 * rebasePostMergeTailBudget

// mergeCandidateQueueOnPRResolved settles the run's active entry when its PR
// reaches a terminal forge state, then pumps the base (D4): merged → a live
// entry is merged (it held the line to here) and a held one is dropped
// pr_merged_externally; closed without merge → dropped pr_closed. A forge-side
// merge is a fact regardless of review bookkeeping, so the caller runs this
// before any review gate decides. The hook's own entry read and settle run
// detached from ctx's cancellation (its values are kept) and bounded by
// mergeCandidateQueueHandOffBudget, so a webhook sender that disconnects
// cannot stop the hand-off; every admission the settle's pump runs carries its
// own fresh budget (mergeCandidateAdmissionContext), so a long chain is not
// cut by this hook's deadline. Idempotent: a redelivery finds no active entry.
func (s *Server) mergeCandidateQueueOnPRResolved(ctx context.Context, runID uuid.UUID, merged bool) {
	if s.cfg.MergeQueue == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), mergeCandidateQueueHandOffBudget)
	defer cancel()
	st, found, err := s.cfg.MergeQueue.ActiveForRun(ctx, runID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"merge-candidate queue: PR-resolution hook could not read the run's entry",
			slog.String("run_id", runID.String()), slog.String("error", err.Error()))
		return
	}
	if !found {
		return
	}
	state, reason := mergequeue.StateDropped, mergeCandidateQueueReasonPRClosed
	if merged {
		state, reason = mergequeue.StateMerged, "pr_merged"
		if st.Entry.State == mergequeue.StateHeld {
			state, reason = mergequeue.StateDropped, mergeCandidateQueueReasonPRMergedExternally
		}
	}
	s.settleMergeCandidateQueueEntry(ctx, st.Entry, state, reason)
}

// releaseMergeCandidateQueueForRun drops the run's active entry with reason
// and pumps its base, so a run that ends (cancelled, failed) never holds the
// line. Best-effort; a run with no active entry is a no-op.
func (s *Server) releaseMergeCandidateQueueForRun(ctx context.Context, runID uuid.UUID, reason string) {
	if s.cfg.MergeQueue == nil {
		return
	}
	st, found, err := s.cfg.MergeQueue.ActiveForRun(ctx, runID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"merge-candidate queue: release could not read the run's entry",
			slog.String("run_id", runID.String()), slog.String("error", err.Error()))
		return
	}
	if !found {
		return
	}
	s.settleMergeCandidateQueueEntry(ctx, st.Entry, mergequeue.StateDropped, reason)
}

// releaseMergeCandidateQueueOnReopen drops the run's active entry with reason
// when the run is re-opened (#4352), pumping the base when the entry was live
// so the next held entry is admitted at once. A re-opened run's entry leaves
// the line because the head will move: a fix-up or conflict-resolution agent
// pushes new work, a reset already rewound it. The pass the entry anchored, or
// its passed verdict, is therefore not the one that merges, and holding the
// line LIVE through a long agent pass head-of-line blocks every ready entry
// behind it. The run re-enters at the TAIL on its next serialized pass (a
// rebase or base advance), as ADR-093 Q2 rules.
//
// heldToo decides a HELD entry. An agent re-open (heldToo true) drops it too:
// admitting it mid-pass would auto-advance the branch under the running agent
// and then eject it pass_not_startable. A head reset (heldToo false) keeps it,
// because admission re-reads the PR and re-anchors to its current head anyway
// (ADR-092 D2). No verdict is touched: a head whose fix-up delivered nothing
// still reads passed. Best-effort: an unreadable entry WARN-logs and changes
// nothing (an uncertain read never drops an entry); no active entry is a no-op.
func (s *Server) releaseMergeCandidateQueueOnReopen(ctx context.Context, runID uuid.UUID, reason string, heldToo bool) {
	if s.cfg.MergeQueue == nil {
		return
	}
	st, found, err := s.cfg.MergeQueue.ActiveForRun(ctx, runID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"merge-candidate queue: re-open release could not read the run's entry; the entry is left as it is",
			slog.String("run_id", runID.String()), slog.String("reason", reason),
			slog.String("error", err.Error()))
		return
	}
	if !found {
		return
	}
	if st.Entry.State != mergequeue.StateLive && !heldToo {
		return
	}
	s.settleMergeCandidateQueueEntry(ctx, st.Entry, mergequeue.StateDropped, reason)
}

// mergeCandidateQueueForRun is the read-surface seam: the run's active entry
// with its held position and the base's live run, or (nil, nil) when the
// queue is unwired or the run has no active entry.
func (s *Server) mergeCandidateQueueForRun(ctx context.Context, runID uuid.UUID) (*mergequeue.Status, error) {
	if s.cfg.MergeQueue == nil {
		return nil, nil
	}
	st, found, err := s.cfg.MergeQueue.ActiveForRun(ctx, runID)
	if err != nil || !found {
		return nil, err
	}
	return &st, nil
}

// settleMergeCandidateQueueEntry settles e terminally, writes the settled row
// (and, for an ejection, the ONE merge_queue_ejected row with the default
// detail, ADR-093 D4) when THIS call settled it, and pumps the base when the
// entry was live (the line is free) — a settled HELD entry frees nothing.
func (s *Server) settleMergeCandidateQueueEntry(ctx context.Context, e mergequeue.Entry, state mergequeue.State, reason string) {
	s.settleMergeCandidateQueueEntryWith(ctx, e, state, reason, nil)
}

// setMergeCandidateQueuePhase records a live entry's phase at the admission
// epoch e was read at, best-effort.
func (s *Server) setMergeCandidateQueuePhase(ctx context.Context, e mergequeue.Entry, phase mergequeue.Phase) {
	s.setMergeCandidateQueuePhaseAt(ctx, e, phase)
}

// setMergeCandidateQueuePhaseAt is setMergeCandidateQueuePhase reporting the
// admission outcome: admitLive when the phase is recorded, admitStale when
// the SetPhase CAS refused (the entry is no longer live at e's epoch) or the
// write failed.
func (s *Server) setMergeCandidateQueuePhaseAt(ctx context.Context, e mergequeue.Entry, phase mergequeue.Phase) admitOutcome {
	if _, err := s.cfg.MergeQueue.SetPhase(ctx, e.ID, e.AdmissionEpoch, phase); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"merge-candidate queue: set phase failed",
			slog.String("run_id", e.RunID.String()), slog.String("phase", string(phase)),
			slog.Int64("admission_epoch", e.AdmissionEpoch), slog.String("error", err.Error()))
		return admitStale
	}
	return admitLive
}

// settleMergeCandidateQueueEntryAt is settleMergeCandidateQueueEntry for an
// admission-owned decision: SettleAt at e's admission epoch (merge-on-pass
// settles go through settleMergeCandidateQueueEntryAtPhaseWith, #5154). admitSettled when the entry is terminal after the call (this call
// settled it, or it already was); admitStale on a CAS conflict or a failed
// write, with nothing written. An ejection this call settled writes the ONE
// merge_queue_ejected row with the default detail
// (settleMergeCandidateQueueEntryAtWith).
func (s *Server) settleMergeCandidateQueueEntryAt(ctx context.Context, e mergequeue.Entry, state mergequeue.State, reason string) admitOutcome {
	return s.settleMergeCandidateQueueEntryAtWith(ctx, e, state, reason, nil)
}

// writeMergeQueueVerified appends merge_queue_verified for an intent-bearing
// entry whose head reads passed (source pass, transfer, already_passed or
// not_required); an entry without merge intent writes nothing.
func (s *Server) writeMergeQueueVerified(ctx context.Context, e mergequeue.Entry, head, source string) {
	if e.MergeIntentAt == nil {
		return
	}
	s.writeMergeQueueRow(ctx, CategoryMergeQueueVerified, e, map[string]any{"head_sha": head, "source": source})
}

// writeMergeQueueRow appends one merge-on-pass pump row (merge_queue_advanced
// or merge_queue_verified) under the system actor, best-effort.
func (s *Server) writeMergeQueueRow(ctx context.Context, category string, e mergequeue.Entry, fields map[string]any) {
	if s.cfg.AuditRepo == nil {
		return
	}
	fields["entry_id"] = e.ID.String()
	fields["base_ref"] = e.BaseRef
	payload, _ := json.Marshal(fields)
	kind, subject := audit.ActorSystem, mergeCandidateSystemSubject
	if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:        e.RunID,
		Timestamp:    time.Now().UTC(),
		Category:     category,
		ActorKind:    &kind,
		ActorSubject: &subject,
		Payload:      payload,
	}); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"merge queue: append pump row failed",
			slog.String("run_id", e.RunID.String()), slog.String("category", category),
			slog.String("error", err.Error()))
	}
}

// writeMergeCandidateQueueAudit appends one queue row under the system actor.
// Best-effort: the store already committed the move.
func (s *Server) writeMergeCandidateQueueAudit(ctx context.Context, category string, e mergequeue.Entry, extra map[string]any) {
	if s.cfg.AuditRepo == nil {
		return
	}
	fields := map[string]any{
		"entry_id":          e.ID.String(),
		"repo":              e.Repo,
		"base_ref":          e.BaseRef,
		"state":             string(e.State),
		"anchored_head_sha": e.AnchoredHeadSHA,
	}
	if e.Phase != "" {
		fields["phase"] = string(e.Phase)
	}
	if e.EjectReason != "" {
		fields["reason"] = e.EjectReason
	}
	for k, v := range extra {
		fields[k] = v
	}
	payload, _ := json.Marshal(fields)
	kind, subject := audit.ActorSystem, mergeCandidateSystemSubject
	if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:        e.RunID,
		Timestamp:    time.Now().UTC(),
		Category:     category,
		ActorKind:    &kind,
		ActorSubject: &subject,
		Payload:      payload,
	}); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"merge-candidate queue: append audit row failed",
			slog.String("run_id", e.RunID.String()), slog.String("category", category),
			slog.String("error", err.Error()))
	}
}

// mergeQueueReclaimGate is the ADR-115 D4 / ruling R7 gate on a RE-CLAIMED
// admission. held=false lets the admission continue. When the run is live:
// an in_flight verify state at the anchored head is the entry's own pass, so
// the entry records phase verifying (admitLive); otherwise it stays live at
// its new epoch with no write (admitGateHeld) and is marked for the pump's
// gate re-check (C5).
func (s *Server) mergeQueueReclaimGate(ctx context.Context, runRow *run.Run, e mergequeue.Entry) (mergeCandidateAdmitResult, bool) {
	live, why := s.mergeQueueRunStageLive(ctx, e.RunID)
	if !live {
		return mergeCandidateAdmitResult{}, false
	}
	if st, err := s.mergeCandidateVerifyState(ctx, runRow, e.AnchoredHeadSHA); err == nil && st.State == mergeCandidateStateInFlight {
		return mergeCandidateAdmitResult{outcome: s.applyMergeCandidateStartToEntry(ctx, e, mergeCandidateStateInFlight, ""),
			start: &mergeCandidateVerifyStart{State: st.State, StageID: st.StageID}}, true
	}
	s.mergeQueueGateHolds.hold(e)
	s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
		"merge-candidate queue: a re-claimed admission holds while the run is live; the next pump re-checks",
		slog.String("run_id", e.RunID.String()), slog.String("why", why))
	return mergeCandidateAdmitResult{outcome: admitGateHeld, refusal: &mergeCandidateVerifyRefusal{
		Reason: "the merge-candidate queue re-claimed this entry but its run is live (" + why + "); the next pump re-checks"}}, true
}
