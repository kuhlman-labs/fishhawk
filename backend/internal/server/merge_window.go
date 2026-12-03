package server

// ADR-156 operator merge window, server side (#5753, slice 2): the window
// capability New() resolves once (X8b, approval condition C3), the gated
// merge-candidate trigger append (W2, X3), the W1 window-refusal settle and
// return to place, the host-dispatch slot-grant checks (X1, C1), the lifecycle
// tick (X7, X8a, W10) and the global-chain audit writers. The store half is
// backend/internal/mergequeue/store_window.go; the contract is
// mergequeue/README.md § "Operator merge window" and docs/merge-queue.md.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/decisionindex"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pglock"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// The four run-less global-chain categories an operator merge window writes
// (audit/categories.go; withheld from run-bound and watch-seat readers by the
// interim server/reads.go deny-list entry, X8d).
const (
	CategoryMergeWindowOpened      = "merge_window_opened"
	CategoryMergeWindowInEffect    = "merge_window_in_effect"
	CategoryMergeWindowWaitOverdue = "merge_window_wait_overdue"
	CategoryMergeWindowClosed      = "merge_window_closed"
)

// Merge-window refusal reasons: the pass-start barrier (a Transient begin
// refusal and the host-dispatch 409 reason) and a window read that failed
// (fail closed).
const (
	mergeWindowReasonBarrier    = "merge_window_barrier"
	mergeWindowReasonUnreadable = "merge_window_unreadable"
)

// mergeWindowCapability is the ADR-156 capability New() resolves once: the
// queue store's window record and its atomic pass start. It is set only when
// the audit repository is the postgres repository on the store's own pool, so
// every Record callback's in-transaction append lands on the database the
// store write commits to (X8b).
type mergeWindowCapability struct {
	store   mergequeue.MergeWindowStore
	starter mergequeue.MergeWindowPassStarter
}

// resolveMergeWindowCapability answers the capability for cfg. A queue store
// without the window capability (every fake) answers nil, nil: no window
// table exists behind it. A store WITH it whose audit repository cannot append
// in its transactions answers an error naming the mismatch and the remedy
// (approval condition C3): New() records it, Start() returns it before
// listening, so fishhawkd refuses to boot, and every server-side window guard
// fails closed meanwhile. There is no degraded mode.
func resolveMergeWindowCapability(cfg Config) (*mergeWindowCapability, error) {
	if cfg.MergeQueue == nil {
		return nil, nil
	}
	ws, ok := cfg.MergeQueue.(mergequeue.MergeWindowStore)
	if !ok {
		return nil, nil
	}
	starter, ok := cfg.MergeQueue.(mergequeue.MergeWindowPassStarter)
	if !ok {
		return nil, fmt.Errorf("merge window wiring: the merge-queue store %T implements the merge-window record but not its atomic pass start (mergequeue.MergeWindowPassStarter); wire mergequeue.NewPostgresStore", cfg.MergeQueue)
	}
	// Production wraps the postgres audit repository in the decision-index
	// decorator (cmd/fishhawkd newAuditRepository); its embedded
	// FullRepository is the repository that owns the pool.
	inner := cfg.AuditRepo
	if ix, ok := inner.(*decisionindex.IndexingRepository); ok && ix != nil {
		inner = ix.FullRepository
	}
	auditPool, isPG := audit.PostgresPool(inner)
	sharedPool := isPG && auditPool == ws.Pool()
	if !sharedPool { // ADR-156 X8b in-tx trigger append needs the queue pool
		got := "no audit repository"
		switch {
		case cfg.AuditRepo != nil && !isPG:
			got = fmt.Sprintf("a non-postgres audit repository (%T)", cfg.AuditRepo)
		case isPG:
			got = "a postgres audit repository on a different connection pool"
		}
		return nil, fmt.Errorf("merge window wiring: the merge-queue store keeps operator merge windows (ADR-156), whose pass-start and lifecycle records append audit rows inside the store's own transaction, but the server has %s; wire Config.AuditRepo as audit.NewPostgresRepository (optionally wrapped by decisionindex.NewIndexingRepository) on the SAME pgxpool as mergequeue.NewPostgresStore", got)
	}
	return &mergeWindowCapability{store: ws, starter: starter}, nil
}

// MergeWindowWiringError is the boot refusal New() recorded for a merge-queue
// store with the window capability whose audit repository cannot append in
// its transactions (approval condition C3), or nil. Start() returns it before
// listening.
func (s *Server) MergeWindowWiringError() error { return s.mergeWindowWiringErr }

// mergeWindowUnavailable is the fail-closed error every window guard answers
// while the wiring refusal stands.
func (s *Server) mergeWindowUnavailable() error {
	if s.mergeWindowWiringErr != nil {
		return s.mergeWindowWiringErr
	}
	return nil
}

// --- test seams (nil in production; tests set and reset them with
// t.Cleanup and never run in parallel) ---

// mergeWindowInEffectReadFault fails mergeWindowInEffectFor when it answers
// an error (approval condition C6: the slice-2 seam slice 3's
// TestMergeWindowInEffect_ReadErrorHoldsNonTransient drives).
var mergeWindowInEffectReadFault func(ctx context.Context) error

// mergeWindowTriggerRecordFault fails the in-transaction trigger Record when
// it answers an error, so the pass start rolls back whole (W2).
var mergeWindowTriggerRecordFault func(ctx context.Context) error

// hostDispatchAfterWindowPrecheck runs between the slot-grant pre-check and
// the CAS / slot admission (X1), under the held stage-admission fence.
var hostDispatchAfterWindowPrecheck func(ctx context.Context)

// mergeWindowReadPR reads a window's named pull request for the lifecycle
// tick. A package var only as a test seam; production reads cfg.GitHub with
// the installation resolved at open.
var mergeWindowReadPR = func(ctx context.Context, s *Server, w mergequeue.MergeWindow) (*forge.PullRequest, error) {
	if s.cfg.GitHub == nil {
		return nil, errors.New("no GitHub forge client is wired")
	}
	if w.Installation.IsZero() {
		return nil, errors.New("the window has no forge installation recorded")
	}
	repo, err := parseRepoOwnerName(w.Repo)
	if err != nil {
		return nil, err
	}
	return s.cfg.GitHub.GetPullRequest(ctx, w.Installation, repo, int(w.PRNumber))
}

// --- helpers for the resume and merge-on-pass paths (slice 3) ---

// mergeWindowInEffectFor answers base's window IN EFFECT (read under the base
// lock), or nil. nil-safe for a server with no window store; fail closed (an
// error) while the wiring refusal stands.
func (s *Server) mergeWindowInEffectFor(ctx context.Context, base mergequeue.Base) (*mergequeue.MergeWindow, error) {
	if mergeWindowInEffectReadFault != nil {
		if err := mergeWindowInEffectReadFault(ctx); err != nil {
			return nil, err
		}
	}
	if err := s.mergeWindowUnavailable(); err != nil {
		return nil, err
	}
	if s.mergeWindows == nil {
		return nil, nil
	}
	return s.mergeWindows.store.MergeWindowInEffect(ctx, base)
}

// mergeWindowStandsFor answers base's STANDING window (waiting or in effect,
// read under the base lock), or nil; nil-safe and fail closed as
// mergeWindowInEffectFor.
func (s *Server) mergeWindowStandsFor(ctx context.Context, base mergequeue.Base) (*mergequeue.MergeWindow, error) {
	if err := s.mergeWindowUnavailable(); err != nil {
		return nil, err
	}
	if s.mergeWindows == nil {
		return nil, nil
	}
	return s.mergeWindows.store.MergeWindowStands(ctx, base)
}

// --- the gated pass start (W2, X3) ---

// appendMergeCandidateTriggerGated is the ONE trigger-append path of every
// pass-start site (begin's pending replacement and fresh append, and the
// superseded fix-up conversion). A fan_in trigger, and a server whose queue
// store keeps no windows, take the legacy appendMergeCandidateTrigger
// unchanged. Every other cause starts its pass ATOMICALLY: the store refuses a
// standing window (a *mergequeue.MergeWindowBarrierError, nothing written),
// else appends the trigger through Record and stamps the entry verifying
// (StartEntryPass) or the candidate's pass_started_at (StartCandidatePass) in
// ONE transaction. The caller maps the barrier error through
// mergeWindowBarrierRefusal to a Transient refusal.
func (s *Server) appendMergeCandidateTriggerGated(ctx context.Context, runID, stageID uuid.UUID,
	trigger mergeCandidateVerifyTrigger, actor mergeCandidateActor, p mergeCandidateVerifyParams) error {
	if p.Cause == mergeCandidateCauseFanIn {
		return s.appendMergeCandidateTrigger(ctx, runID, stageID, trigger, actor)
	}
	if err := s.mergeWindowUnavailable(); err != nil {
		return err
	}
	if s.mergeWindows == nil {
		return s.appendMergeCandidateTrigger(ctx, runID, stageID, trigger, actor)
	}
	record := func(ctx context.Context, tx pgx.Tx) error {
		if mergeWindowTriggerRecordFault != nil {
			if err := mergeWindowTriggerRecordFault(ctx); err != nil {
				return err
			}
		}
		return appendMergeCandidateTriggerTx(ctx, tx, runID, stageID, trigger, actor)
	}
	if p.isTrain() {
		cid, err := uuid.Parse(p.CandidateID)
		if err != nil {
			return fmt.Errorf("the train candidate id %q is not a uuid: %w", p.CandidateID, err)
		}
		_, err = s.mergeWindows.starter.StartCandidatePass(ctx, mergequeue.StartCandidatePassRequest{CandidateID: cid, Record: record})
		return err
	}
	runRow, err := s.cfg.RunRepo.GetRun(ctx, runID)
	if err != nil {
		return fmt.Errorf("the run could not be read to resolve its base: %w", err)
	}
	_, err = s.mergeWindows.starter.StartEntryPass(ctx, mergequeue.StartEntryPassRequest{
		RunID:  runID,
		Base:   mergequeue.Base{AccountID: runRow.AccountID, Repo: runRow.Repo, BaseRef: p.BaseRef},
		Record: record,
	})
	return err
}

// appendMergeCandidateTriggerTx is appendMergeCandidateTrigger inside tx (the
// store's pass-start transaction), the mergeQueueBootAdmit Record precedent.
func appendMergeCandidateTriggerTx(ctx context.Context, tx pgx.Tx, runID, stageID uuid.UUID,
	trigger mergeCandidateVerifyTrigger, actor mergeCandidateActor) error {
	payload, err := json.Marshal(trigger)
	if err != nil {
		return err
	}
	kind, subject := actor.Kind, actor.Subject
	_, err = audit.AppendChainedTx(ctx, tx, audit.ChainAppendParams{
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

// mergeWindowBarrierRefusal maps a pass-start barrier error to the TRANSIENT
// refusal every site answers (X3): the queue admission then returns the entry
// to held at its place instead of ejecting it pass_not_startable, and the
// holds-the-line caller returns it with the entry's phase untouched (nothing
// committed). Any other error answers nil.
func mergeWindowBarrierRefusal(err error) *mergeCandidateVerifyRefusal {
	if err == nil || !errors.Is(err, mergequeue.ErrMergeWindowBarrier) {
		return nil
	}
	var be *mergequeue.MergeWindowBarrierError
	if errors.As(err, &be) {
		return &mergeCandidateVerifyRefusal{Transient: true, Reason: fmt.Sprintf(
			"%s: operator merge window %s (pull request #%d) stands on %s %s, so no merge-candidate verify pass was started and nothing was written; the entry keeps its place and its pass starts after the window closes",
			mergeWindowReasonBarrier, be.Window.ID, be.Window.PRNumber, be.Window.Repo, be.Window.BaseRef)}
	}
	return &mergeCandidateVerifyRefusal{Transient: true, Reason: mergeWindowReasonBarrier +
		": an operator merge window stands on the base, so no merge-candidate verify pass was started and nothing was written"}
}

// --- W1: the window-refusal settle's return to place ---

// mergeCandidateQueueReturnToPrePass is the W1 return to place a not_executed
// row carrying merge_window_id routes to instead of
// mergeCandidateQueueOnVerdict: a candidate trigger clears the candidate's
// pass start (never invalidating it); an entry trigger returns the run's live
// VERIFYING entry to held at its original place (ReturnEntryToPrePass, the
// Unadmit transition), so the next admission after the window closes
// re-admits it first. An entry in any other phase, or none, changes nothing.
func (s *Server) mergeCandidateQueueReturnToPrePass(ctx context.Context, runID uuid.UUID, trigger mergeCandidateVerifyTrigger) error {
	if s.mergeWindows == nil {
		return nil
	}
	if trigger.isTrain() {
		cid, err := uuid.Parse(trigger.CandidateID)
		if err != nil {
			return fmt.Errorf("the train candidate id %q is not a uuid: %w", trigger.CandidateID, err)
		}
		_, err = s.mergeWindows.starter.ReturnCandidateToPrePass(ctx, cid)
		return err
	}
	st, found, err := s.cfg.MergeQueue.ActiveForRun(ctx, runID)
	if err != nil {
		return err
	}
	if !found || st.Entry.State != mergequeue.StateLive || st.Entry.Phase != mergequeue.PhaseVerifying {
		return nil
	}
	if _, err := s.mergeWindows.starter.ReturnEntryToPrePass(ctx, st.Entry.ID, st.Entry.AdmissionEpoch); err != nil {
		return err
	}
	s.writeMergeCandidateQueueAudit(ctx, CategoryMergeCandidateQueueHeld, st.Entry,
		map[string]any{"reason": mergeWindowReasonBarrier, "returned_to_place": true})
	return nil
}

// --- X1 / C1: the host-dispatch slot-grant checks ---

// mergeWindowPassTarget is a host-dispatch window check's resolved pass: the
// stage's live trigger and its base, resolved once under the held
// stage-admission fence and reused by the post-CAS re-check.
type mergeWindowPassTarget struct {
	trigger *liveTrigger
	base    mergequeue.Base
}

// resolveMergeWindowPassTarget answers the stage's live non-fan_in
// merge-candidate trigger and its base, or nil when the window check does not
// apply (not an implement stage, no window store, no live trigger, a fan_in
// pass). A chain read error is returned.
func (s *Server) resolveMergeWindowPassTarget(ctx context.Context, runRow *run.Run, stage *run.Stage) (*mergeWindowPassTarget, error) {
	if stage.Type != run.StageTypeImplement || s.cfg.AuditRepo == nil {
		return nil, nil
	}
	if s.mergeWindows == nil && s.mergeWindowWiringErr == nil {
		return nil, nil
	}
	live, err := s.liveMergeCandidateTrigger(ctx, runRow.ID, stage.ID)
	if err != nil {
		return nil, err
	}
	if live == nil || live.payload.Cause == mergeCandidateCauseFanIn {
		return nil, nil
	}
	return &mergeWindowPassTarget{trigger: live,
		base: mergequeue.Base{AccountID: runRow.AccountID, Repo: runRow.Repo, BaseRef: live.payload.BaseRef}}, nil
}

// refuseMergeWindowPass is the slot-grant PRE-CHECK (ADR-156 D3): on an
// admissible arm, before the CAS / slot admission, an implement stage whose
// live non-fan_in pass targets a base with a standing window is settled
// not_executed with the window's id (W1: the entry returns to held at its
// place) and refused 409 dispatch_not_admissible, reason merge_window_barrier,
// so no slot is taken. A read error answers 500 dependency_check_failed with
// nothing written. It answers the resolved target for the post-CAS re-check.
// With no live pass, an INCOMPLETE window refusal is completed and refused
// the same way (refuseIncompleteMergeWindowRefusal).
func (s *Server) refuseMergeWindowPass(w http.ResponseWriter, r *http.Request, runRow *run.Run,
	stage *run.Stage, postUnlock *[]func()) (bool, *mergeWindowPassTarget) {
	ctx := s.mergeWindowFenceContext(r, stage)
	target, err := s.resolveMergeWindowPassTarget(ctx, runRow, stage)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "dependency_check_failed",
			"could not read the stage's merge-candidate chain to check its verify pass against an operator merge window",
			map[string]any{"run_id": runRow.ID.String(), "stage_id": stage.ID.String(), "error": err.Error()})
		return true, nil
	}
	if target == nil {
		return s.refuseIncompleteMergeWindowRefusal(w, r, runRow, stage, false, postUnlock), nil
	}
	win, err := s.mergeWindowStandsFor(ctx, target.base)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "dependency_check_failed",
			"could not read the base's operator merge window; no slot was taken",
			map[string]any{"run_id": runRow.ID.String(), "stage_id": stage.ID.String(),
				"reason": mergeWindowReasonUnreadable, "error": err.Error()})
		return true, nil
	}
	if win == nil {
		return false, target
	}
	s.undoMergeWindowPass(w, r, runRow, stage, target, win, false, postUnlock)
	return true, nil
}

// refuseMergeWindowPassAfterGrant is the slot-grant POST-CAS RE-CHECK (X1):
// after the CAS or slot admission committed, it re-reads the base's window
// under the base advisory lock (MergeWindowStands), reusing the pre-check's
// target. A window that committed before this lock (before the CAS, or
// between the CAS and here) undoes the grant through the same settle as the
// pre-check (the not_executed row with merge_window_id, FailStage C, which
// releases the slot, then the restore) and answers 409 with
// granted_then_undone. A read error takes the same undo with reason
// merge_window_unreadable (fail closed) and answers 500. A window opened
// after this re-check finds the entry verifying with a granted slot: a
// pre-open pass that take-effect blocker (a) waits for. With no resolved
// target (no live pass), an INCOMPLETE window refusal is completed and
// refused with granted_then_undone (refuseIncompleteMergeWindowRefusal).
func (s *Server) refuseMergeWindowPassAfterGrant(w http.ResponseWriter, r *http.Request, runRow *run.Run,
	stage *run.Stage, target *mergeWindowPassTarget, postUnlock *[]func()) bool {
	if target == nil { // no live pass: refuse only an incomplete window refusal (fix-up F1)
		return s.refuseIncompleteMergeWindowRefusal(w, r, runRow, stage, true, postUnlock)
	}
	ctx := s.mergeWindowFenceContext(r, stage)
	win, err := s.mergeWindowStandsFor(ctx, target.base)
	if err != nil {
		step, serr := s.settleMergeWindowPass(ctx, runRow.ID, stage, target, nil, mergeWindowReasonUnreadable)
		s.queueMergeWindowAdvance(r, runRow.ID, step, postUnlock)
		details := map[string]any{"run_id": runRow.ID.String(), "stage_id": stage.ID.String(),
			"reason": mergeWindowReasonUnreadable, "granted_then_undone": true,
			"settle_step": mergeCandidateSettleStepName(step), "error": err.Error()}
		if serr != nil {
			details["settle_error"] = serr.Error()
		}
		s.writeError(w, r, http.StatusInternalServerError, "dependency_check_failed",
			"could not re-read the base's operator merge window after the slot grant; the grant was undone (fail closed)", details)
		return true
	}
	if win == nil {
		return false
	}
	s.undoMergeWindowPass(w, r, runRow, stage, target, win, true, postUnlock)
	return true
}

// refuseMergeWindowPassDispatched is the idempotent dispatched arm's window
// check (approval condition C1): a crash after the CAS and before the
// re-check or its undo leaves a dispatched stage whose retry would answer 200
// and spawn under the window. When the stage's live non-fan_in pass targets a
// base with a standing window, it takes the post-CAS undo and refusal, so no
// runner is spawned: a pre-open pass whose runner never started is returned
// to its place, not run (the accepted consequence). A dispatched stage whose
// window refusal's undo did not finish (no live trigger left) is completed
// and refused the same way, whether or not the window still stands.
func (s *Server) refuseMergeWindowPassDispatched(w http.ResponseWriter, r *http.Request, runRow *run.Run,
	stage *run.Stage, postUnlock *[]func()) bool {
	ctx := s.mergeWindowFenceContext(r, stage)
	target, err := s.resolveMergeWindowPassTarget(ctx, runRow, stage)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "dependency_check_failed",
			"could not read the stage's merge-candidate chain to check its verify pass against an operator merge window",
			map[string]any{"run_id": runRow.ID.String(), "stage_id": stage.ID.String(), "error": err.Error()})
		return true
	}
	return s.refuseMergeWindowPassAfterGrant(w, r, runRow, stage, target, postUnlock)
}

// mergeWindowFenceContext marks ctx as holding the stage's admission fence
// (the handler holds the raw lock), so nested fence takes stay re-entrant.
func (s *Server) mergeWindowFenceContext(r *http.Request, stage *run.Stage) context.Context {
	ctx := r.Context()
	if s.cfg.Orchestrator != nil {
		ctx = withStageAdmissionHeld(ctx, stage.ID)
	}
	return ctx
}

// settleMergeWindowPass settles the target's pinned trigger not_executed,
// carrying the window id when one stands (W1), then fails the stage C (the
// derived-holder rule releases any slot) and restores it to its pre-pass gate.
func (s *Server) settleMergeWindowPass(ctx context.Context, runID uuid.UUID, stage *run.Stage,
	target *mergeWindowPassTarget, win *mergequeue.MergeWindow, reason string) (mergeCandidateSettleStep, error) {
	ev := mergeCandidateOutputEvidence{}
	if win != nil {
		id := win.ID
		ev.MergeWindowID = &id
		reason = fmt.Sprintf("%s: operator merge window %s (pull request #%d) stands on %s %s",
			mergeWindowReasonBarrier, win.ID, win.PRNumber, win.Repo, win.BaseRef)
	}
	return s.settleMergeCandidatePassNotExecutedWith(ctx, runID, stage.ID, target.trigger.sequence, reason, ev, func() error {
		_, err := run.FailStage(ctx, s.cfg.RunRepo, stage.ID, run.FailureC, reason)
		return err
	})
}

// queueMergeWindowAdvance queues Orchestrator.Advance after the fence is
// released, for a settle that reached the restore (the supersede precedent).
func (s *Server) queueMergeWindowAdvance(r *http.Request, runID uuid.UUID, step mergeCandidateSettleStep, postUnlock *[]func()) {
	if !mergeCandidateSupersedeAdvances(step) || s.cfg.Orchestrator == nil {
		return
	}
	actx := context.WithoutCancel(r.Context())
	*postUnlock = append(*postUnlock, func() {
		if aerr := mergeCandidateSupersedeAdvance(actx, s, runID); aerr != nil {
			s.cfg.Logger.LogAttrs(actx, slog.LevelWarn,
				"host-dispatch: orchestrator advance after a merge-window refusal failed",
				slog.String("run_id", runID.String()), slog.String("error", aerr.Error()))
		}
	})
}

// undoMergeWindowPass settles the pass under win and answers the 409.
func (s *Server) undoMergeWindowPass(w http.ResponseWriter, r *http.Request, runRow *run.Run, stage *run.Stage,
	target *mergeWindowPassTarget, win *mergequeue.MergeWindow, granted bool, postUnlock *[]func()) {
	ctx := s.mergeWindowFenceContext(r, stage)
	step, serr := s.settleMergeWindowPass(ctx, runRow.ID, stage, target, win, mergeWindowReasonBarrier)
	s.queueMergeWindowAdvance(r, runRow.ID, step, postUnlock)
	details := map[string]any{
		"stage_id":         stage.ID.String(),
		"reason":           mergeWindowReasonBarrier,
		"window_id":        win.ID.String(),
		"pr_number":        win.PRNumber,
		"trigger_sequence": target.trigger.sequence,
		"settled":          step == mergeCandidateSettled,
	}
	if granted {
		details["granted_then_undone"] = true
	}
	if step != mergeCandidateSettled {
		details["settle_step"] = mergeCandidateSettleStepName(step)
	}
	if serr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "host-dispatch: settling a merge-window-refused pass did not finish",
			slog.String("run_id", runRow.ID.String()), slog.String("stage_id", stage.ID.String()),
			slog.String("settle_step", mergeCandidateSettleStepName(step)), slog.String("error", serr.Error()))
	}
	s.notifyStatusUpdate(ctx, runRow.ID, "merge_window_barrier")
	s.writeError(w, r, http.StatusConflict, "dispatch_not_admissible",
		"an operator merge window stands on the pass's base, so the merge-candidate verify pass was returned to its place instead of spawning; it starts after the window closes",
		details)
}

// --- an INCOMPLETE window refusal (#5753 fix-up F1/F2) ---
//
// The W1 settle is RECORD-FIRST: its not_executed verdict (carrying
// merge_window_id) consumes the trigger BEFORE FailStage C and the restore.
// An error or a crash between those writes leaves the implement stage in its
// pass state with no live trigger, so the live-trigger checks above see no
// pass. The verdict itself is the enforcement evidence: until a new trigger
// or another re-open owns the stage, a pass a window refused never starts.

// mergeWindowRefusal is a stage's newest merge_candidate_verified row when it
// is a not_executed window refusal that consumed the stage's newest trigger.
type mergeWindowRefusal struct {
	trigger    mergeCandidateVerifyTrigger
	triggerSeq int64
	windowID   uuid.UUID
	reason     string
}

// mergeWindowRefusalReopenCategories are the stage-bound rows that, sequenced
// after the refusal verdict, mean a later re-open owns the stage, so the
// refusal no longer describes it (the queuedFixupDisqualifyingCategories
// precedent). A later merge-candidate trigger is excluded by the verdict
// having consumed the newest one.
var mergeWindowRefusalReopenCategories = []string{
	CategoryStageFixupTriggered, CategoryStageConflictResolutionTriggered,
	CategoryStageRetried, CategoryStageOverrideRetried,
}

// errMergeWindowRefusalStageMoved: the implement stage is neither in the
// refused pass's state nor restored to its gate, so completing the undo would
// clobber a state another writer owns. Nothing was changed.
var errMergeWindowRefusalStageMoved = errors.New("the implement stage is neither in the refused pass's state nor at its pre-pass gate")

// newestMergeWindowRefusal answers the stage's window refusal, or nil when
// the newest verdict is not one, a trigger is live, or a later re-open owns
// the stage. A read error, and an undecodable newest verdict or trigger, is
// returned (fail closed).
func (s *Server) newestMergeWindowRefusal(ctx context.Context, runID, stageID uuid.UUID) (*mergeWindowRefusal, error) {
	triggers, err := s.stageEntriesStrict(ctx, runID, stageID, CategoryStageMergeCandidateVerifyTriggered)
	if err != nil || len(triggers) == 0 {
		return nil, err
	}
	verified, err := s.stageEntriesStrict(ctx, runID, stageID, CategoryMergeCandidateVerified)
	if err != nil || len(verified) == 0 {
		return nil, err
	}
	newestT, newestV := triggers[len(triggers)-1], verified[len(verified)-1]
	if newestV.Sequence < newestT.Sequence {
		return nil, nil // the newest trigger is live
	}
	var v mergeCandidateVerifiedPayload
	if err := json.Unmarshal(newestV.Payload, &v); err != nil {
		return nil, fmt.Errorf("decode the newest merge_candidate_verified row: %w", err)
	}
	if v.Result != mergeCandidateResultNotExecuted || v.MergeWindowID == nil {
		return nil, nil
	}
	var t mergeCandidateVerifyTrigger
	if err := json.Unmarshal(newestT.Payload, &t); err != nil || !t.populated() {
		return nil, errMergeCandidateTriggerPayload
	}
	for _, category := range mergeWindowRefusalReopenCategories {
		later, err := s.stageEntryAfter(ctx, runID, category, stageID, newestV.Sequence)
		if err != nil || later {
			return nil, err
		}
	}
	reason := v.Reason
	if !strings.HasPrefix(reason, mergeWindowReasonBarrier) {
		reason = mergeWindowReasonBarrier + ": " + reason
	}
	return &mergeWindowRefusal{trigger: t, triggerSeq: newestT.Sequence, windowID: *v.MergeWindowID, reason: reason}, nil
}

// mergeWindowRefusalUnfinished reports whether st is still in the refused
// pass's state: re-opened (pending, awaiting_host_dispatch), marked for spawn
// (dispatched), or failed and not restored. A failed stage qualifies WHATEVER
// its failure_reason (#5753 fix-up H1): the settle's own FailStage C and a
// failure another writer recorded after the verdict (the dispatched-stale
// reap of a stage whose spawn the 409 stopped) look alike here. Every caller
// holds the verdict EVIDENCE (newestMergeWindowRefusal: the newest
// merge_candidate_verified is not_executed carrying merge_window_id, with no
// later trigger and no later re-open row), and that evidence, not the reason
// prefix, is what says the refusal did not finish.
func mergeWindowRefusalUnfinished(st *run.Stage) bool {
	switch st.State {
	case run.StageStatePending, run.StageStateAwaitingHostDispatch, run.StageStateDispatched, run.StageStateFailed:
		return true
	}
	return false
}

// incompleteMergeWindowRefusal answers the stage's window refusal, or nil. It
// applies to an implement stage on a server whose queue store keeps windows.
// Its callers reach only a stage in the refused pass's state: the
// host-dispatch arms (pending, awaiting_host_dispatch, dispatched) and
// begin's heal (mergeWindowRefusalUnfinished), so a refusal found here is one
// whose undo did not finish.
func (s *Server) incompleteMergeWindowRefusal(ctx context.Context, runRow *run.Run, stage *run.Stage) (*mergeWindowRefusal, error) {
	if stage.Type != run.StageTypeImplement || s.cfg.AuditRepo == nil {
		return nil, nil
	}
	if s.mergeWindows == nil && s.mergeWindowWiringErr == nil {
		return nil, nil
	}
	return s.newestMergeWindowRefusal(ctx, runRow.ID, stage.ID)
}

// completeMergeWindowRefusal finishes ref's undo IDEMPOTENTLY from whatever
// step it reached: the stage half (restoreMergeWindowRefusedStage), then the
// W1 return to place. The return runs only once the stage is restored, so a
// failure leaves the entry verifying for the restart resume to retry. The
// step names the first step that did not land.
func (s *Server) completeMergeWindowRefusal(ctx context.Context, runID, stageID uuid.UUID, ref *mergeWindowRefusal) (mergeCandidateSettleStep, error) {
	if step, err := s.restoreMergeWindowRefusedStage(ctx, stageID, ref); err != nil {
		return step, err
	}
	if err := s.mergeCandidateQueueReturnToPrePass(ctx, runID, ref.trigger); err != nil {
		return mergeCandidateSettled, fmt.Errorf("the stage is restored but returning the pass to its place failed: %w", err)
	}
	return mergeCandidateSettled, nil
}

// restoreMergeWindowRefusedStage is the stage half of ref's undo, idempotent
// from the step it reached: FailStage C unless already failed, then
// RestoreFixupStage to the trigger's prior_state (re-parking its review
// stage). A stage already at its prior state changes nothing.
func (s *Server) restoreMergeWindowRefusedStage(ctx context.Context, stageID uuid.UUID, ref *mergeWindowRefusal) (mergeCandidateSettleStep, error) {
	var reviewStageID *uuid.UUID
	if ref.trigger.ReparkedReviewStageID != "" {
		rid, err := uuid.Parse(ref.trigger.ReparkedReviewStageID)
		if err != nil {
			return mergeCandidateSettleNoLiveTrigger, fmt.Errorf("the refused trigger's re-parked review stage id %q is not a uuid: %w", ref.trigger.ReparkedReviewStageID, err)
		}
		reviewStageID = &rid
	}
	cur, err := s.cfg.RunRepo.GetStage(ctx, stageID)
	if err != nil {
		return mergeCandidateSettleBeforeRestoreFailed, err
	}
	prior := run.StageState(ref.trigger.PriorState)
	if cur.State != prior {
		if !mergeWindowRefusalUnfinished(cur) {
			return mergeCandidateSettleBeforeRestoreFailed, fmt.Errorf("%w (state %s)", errMergeWindowRefusalStageMoved, cur.State)
		}
		if cur.State != run.StageStateFailed {
			if _, err := run.FailStage(ctx, s.cfg.RunRepo, stageID, run.FailureC, ref.reason); err != nil {
				return mergeCandidateSettleBeforeRestoreFailed, err
			}
		}
		if _, err := run.RestoreFixupStage(ctx, s.cfg.RunRepo, stageID, prior, reviewStageID); err != nil {
			return mergeCandidateSettleRestoreFailed, err
		}
	}
	return mergeCandidateSettled, nil
}

// healMergeWindowRefusalForBegin is begin's no-live-pass arm (fix-up F2): a
// crash after the W1 return to place but before the settle's FailStage C or
// restore leaves the entry held at its place with the implement stage still
// in the refused pass's state (or failed by another writer after the verdict,
// such as the dispatched-stale reap: fix-up H1 keys on the verdict evidence,
// not the failure reason), which begin's prior-state refusal would eject
// pass_not_startable at the first admission after close. A stage with no
// unfinished refusal is answered unchanged WITHOUT taking its fence, so the
// arms after this one (the superseded-fix-up and pending-replacement arms)
// keep their own bounded fence and refusal. Otherwise, under the stage's
// admission fence (bounded, stageAdmissionTryWait) it re-reads the refusal,
// completes the stage half of the undo (restoreMergeWindowRefusedStage) and
// answers the re-read stage; the entry's phase stays the caller's (no return
// to place). A busy fence, a read error or an undo error answers a transient
// refusal, so the entry stays held and the next pump retries.
func (s *Server) healMergeWindowRefusalForBegin(ctx context.Context, runRow *run.Run, impl *run.Stage) (*run.Stage, *mergeCandidateVerifyRefusal) {
	if !mergeWindowRefusalUnfinished(impl) {
		return impl, nil
	}
	transient := func(what string, err error) *mergeCandidateVerifyRefusal {
		return &mergeCandidateVerifyRefusal{Transient: true, Reason: fmt.Sprintf(
			"%s (%v), so the implement stage %s, whose pass an operator merge window refused, was not restored to its gate; nothing new was started and the next pump retries",
			what, err, impl.ID)}
	}
	ref, err := s.incompleteMergeWindowRefusal(ctx, runRow, impl)
	if err != nil {
		return nil, transient("the merge-candidate chain could not be read", err)
	}
	if ref == nil {
		return impl, nil
	}
	fctx, unlock, acquired := s.tryHoldStageAdmission(ctx, impl.ID, stageAdmissionTryWait)
	if !acquired {
		return nil, transient("the stage's admission fence is busy", errors.New("not acquired"))
	}
	defer unlock()
	// Re-read under the fence: a writer that held it may have finished or
	// superseded the refusal.
	if ref, err = s.incompleteMergeWindowRefusal(fctx, runRow, impl); err != nil {
		return nil, transient("the merge-candidate chain could not be read", err)
	}
	if ref == nil {
		return s.rereadHealedStage(fctx, impl, transient)
	}
	if _, err := s.restoreMergeWindowRefusedStage(fctx, impl.ID, ref); err != nil && !errors.Is(err, errMergeWindowRefusalStageMoved) {
		return nil, transient("completing the refusal's stage undo failed", err)
	}
	return s.rereadHealedStage(fctx, impl, transient)
}

// rereadHealedStage answers the implement stage as it stands after the heal's
// fenced section, or the heal's transient refusal on a read error.
func (s *Server) rereadHealedStage(ctx context.Context, impl *run.Stage,
	transient func(string, error) *mergeCandidateVerifyRefusal) (*run.Stage, *mergeCandidateVerifyRefusal) {
	cur, err := s.cfg.RunRepo.GetStage(ctx, impl.ID)
	if err != nil {
		return nil, transient("the implement stage could not be re-read", err)
	}
	return cur, nil
}

// refuseIncompleteMergeWindowRefusal is every host-dispatch window check's
// no-live-pass arm (fix-up F1): an implement stage whose window refusal did
// not finish its undo is completed (completeMergeWindowRefusal) and refused
// 409 dispatch_not_admissible, reason merge_window_barrier, so no runner is
// spawned whether or not the window still stands. A read error answers 500
// dependency_check_failed (fail closed). granted marks a dispatched stage.
func (s *Server) refuseIncompleteMergeWindowRefusal(w http.ResponseWriter, r *http.Request, runRow *run.Run,
	stage *run.Stage, granted bool, postUnlock *[]func()) bool {
	ctx := s.mergeWindowFenceContext(r, stage)
	ref, err := s.incompleteMergeWindowRefusal(ctx, runRow, stage)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "dependency_check_failed",
			"could not read the stage's merge-candidate chain to check for an unfinished operator merge-window refusal; nothing was spawned",
			map[string]any{"run_id": runRow.ID.String(), "stage_id": stage.ID.String(), "error": err.Error()})
		return true
	}
	if ref == nil {
		return false
	}
	step, serr := s.completeMergeWindowRefusal(ctx, runRow.ID, stage.ID, ref)
	s.queueMergeWindowAdvance(r, runRow.ID, step, postUnlock)
	details := map[string]any{
		"stage_id":           stage.ID.String(),
		"reason":             mergeWindowReasonBarrier,
		"window_id":          ref.windowID.String(),
		"trigger_sequence":   ref.triggerSeq,
		"incomplete_refusal": true,
		// The restore can land (step settled) while the W1 return to place
		// failed (serr non-nil): that undo is not settled (fix-up G5).
		"settled": serr == nil && step == mergeCandidateSettled,
	}
	if granted {
		details["granted_then_undone"] = true
	}
	if step != mergeCandidateSettled {
		details["settle_step"] = mergeCandidateSettleStepName(step)
	}
	if serr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "host-dispatch: completing an unfinished merge-window refusal did not finish; a retry or the restart resume completes it",
			slog.String("run_id", runRow.ID.String()), slog.String("stage_id", stage.ID.String()),
			slog.String("settle_step", mergeCandidateSettleStepName(step)), slog.String("error", serr.Error()))
	}
	s.notifyStatusUpdate(ctx, runRow.ID, "merge_window_barrier")
	s.writeError(w, r, http.StatusConflict, "dispatch_not_admissible",
		"an operator merge window refused this merge-candidate verify pass and its undo had not finished; the undo was completed instead of spawning, and the pass starts again only from a new admission",
		details)
	return true
}

// resumeMergeWindowRefusal is the restart resume's return_to_place action
// (X2, fix-up F2): a crash between the W1 verdict and its return to place
// also precedes the settle's FailStage and restore, so the implement stage is
// still in its pass state. It completes the undo under the stage's admission
// fence (completeMergeWindowRefusal), so the first admission after close
// finds the stage at its gate and starts a new pass. A stage another writer
// moved, or no refusal on the stage's chain, takes the plain return to place.
func (s *Server) resumeMergeWindowRefusal(ctx context.Context, runID uuid.UUID) error {
	impl := s.findImplementStage(ctx, runID)
	if impl == nil {
		return s.mergeCandidateQueueReturnToPrePass(ctx, runID, mergeCandidateVerifyTrigger{})
	}
	fctx, unlock, acquired := s.tryHoldStageAdmission(ctx, impl.ID, stageAdmissionTryWait)
	if !acquired {
		return fmt.Errorf("the implement stage %s's admission fence is busy; nothing was changed and the next pump retries", impl.ID)
	}
	defer unlock()
	ref, err := s.newestMergeWindowRefusal(fctx, runID, impl.ID)
	if err != nil {
		return err
	}
	if ref == nil {
		return s.mergeCandidateQueueReturnToPrePass(fctx, runID, mergeCandidateVerifyTrigger{})
	}
	if _, err := s.completeMergeWindowRefusal(fctx, runID, impl.ID, ref); err != nil {
		if errors.Is(err, errMergeWindowRefusalStageMoved) {
			s.cfg.Logger.LogAttrs(fctx, slog.LevelWarn, "merge queue resume: the merge-window-refused stage moved; returning the entry to its place without restoring it",
				slog.String("run_id", runID.String()), slog.String("error", err.Error()))
			return s.mergeCandidateQueueReturnToPrePass(fctx, runID, ref.trigger)
		}
		return err
	}
	return nil
}

// --- the lifecycle tick (X7, X8a, W10) ---

// tickMergeWindows evaluates every standing window once. FIRST the two
// bounds, which read only stored timestamps on the database clock, so they
// are evaluated on every tick before, and independent of, any forge read (a
// failing forge never extends the open bound nor suppresses the overdue
// record). Then, per standing window, one read of the named pull request: an
// error keeps the window and stores only a sanitised detail (X8a); a good
// read clears it; merged or closed closes the window; otherwise it tries to
// take effect. Every close pumps the base detached, so admission resumes onto
// the current tip.
func (s *Server) tickMergeWindows(ctx context.Context) {
	if s.mergeWindows == nil {
		if s.mergeWindowWiringErr != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelError, "merge window tick: refused; the window wiring is invalid",
				slog.String("error", s.mergeWindowWiringErr.Error()))
		}
		return
	}
	store := s.mergeWindows.store
	if _, err := store.PageWaitOverdue(ctx, s.mergeWindowSystemRecord(CategoryMergeWindowWaitOverdue, nil)); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "merge window tick: evaluating the wait bound failed; the next tick retries",
			slog.String("error", err.Error()))
	}
	expired, err := store.ExpireOpenBound(ctx, s.mergeWindowSystemRecord(CategoryMergeWindowClosed, nil))
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "merge window tick: evaluating the open bound failed; the next tick retries",
			slog.String("error", err.Error()))
	}
	for _, w := range expired {
		s.pumpMergeCandidateQueueDetached(pglock.Detach(ctx), w.Base())
	}
	windows, err := store.StandingMergeWindows(ctx)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "merge window tick: listing standing windows failed; the next tick retries",
			slog.String("error", err.Error()))
		return
	}
	for _, w := range windows {
		s.tickMergeWindow(ctx, w)
	}
}

// tickMergeWindow is one standing window's forge read and close or
// take-effect.
func (s *Server) tickMergeWindow(ctx context.Context, w mergequeue.MergeWindow) {
	store := s.mergeWindows.store
	pr, err := mergeWindowReadPR(ctx, s, w)
	if err == nil && pr == nil {
		err = errors.New("the forge returned no pull request")
	}
	if err != nil {
		detail := sanitizeForgeReadDetail("forge_read_failed", err.Error())
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "merge window tick: reading the named pull request failed; the window stands",
			slog.String("window_id", w.ID.String()), slog.Int64("pr_number", w.PRNumber), slog.String("error", detail))
		if rerr := store.RecordWindowForgeError(ctx, w.ID, detail); rerr != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "merge window tick: recording the forge read error failed",
				slog.String("window_id", w.ID.String()), slog.String("error", rerr.Error()))
		}
	} else {
		if w.LastForgeError != "" {
			if cerr := store.ClearWindowForgeError(ctx, w.ID); cerr != nil {
				s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "merge window tick: clearing the forge read error failed",
					slog.String("window_id", w.ID.String()), slog.String("error", cerr.Error()))
			}
		}
		reason, sha := "", ""
		switch {
		case pr.Merged:
			reason, sha = mergequeue.WindowClosePRMerged, pr.MergeCommitSHA
		case pr.State == "closed":
			reason = mergequeue.WindowClosePRClosed
		}
		if reason != "" {
			extra := map[string]any{}
			if pr.Merged && pr.MergedBy != "" {
				extra["merged_by"] = sanitizeForgeReadDetail("", pr.MergedBy)
			}
			if _, closed, cerr := store.CloseMergeWindow(ctx, w.ID, reason, sha,
				s.mergeWindowSystemRecord(CategoryMergeWindowClosed, extra)); cerr != nil {
				s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "merge window tick: closing the window failed; the next tick retries",
					slog.String("window_id", w.ID.String()), slog.String("reason", reason), slog.String("error", cerr.Error()))
			} else if closed {
				s.pumpMergeCandidateQueueDetached(pglock.Detach(ctx), w.Base())
			}
			return
		}
	}
	_, _ = s.mergeWindowTryTakeEffect(ctx, w.ID) // logged inside; the next tick retries
}

// mergeWindowTryTakeEffect stamps a waiting window in effect when no D4
// blocker stands, recording merge_window_in_effect in the same transaction.
func (s *Server) mergeWindowTryTakeEffect(ctx context.Context, id uuid.UUID) (mergequeue.TakeEffectResult, error) {
	if s.mergeWindows == nil {
		return mergequeue.TakeEffectResult{}, s.mergeWindowUnavailable()
	}
	res, err := s.mergeWindows.store.TryTakeEffect(ctx, id, s.mergeWindowSystemRecord(CategoryMergeWindowInEffect, nil))
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "merge window: take-effect failed; the next tick retries",
			slog.String("window_id", id.String()), slog.String("error", err.Error()))
	}
	return res, err
}

// mergeWindowTakeEffectAfterPump hands a landing turn over at once: after a
// base pump, a waiting window on the base tries to take effect.
func (s *Server) mergeWindowTakeEffectAfterPump(ctx context.Context, base mergequeue.Base) {
	if s.mergeWindows == nil {
		return
	}
	w, err := s.mergeWindows.store.MergeWindowForBase(ctx, base)
	if err != nil || w == nil || w.EffectiveAt != nil {
		return
	}
	_, _ = s.mergeWindowTryTakeEffect(ctx, w.ID)
}

// --- audit writers (run-less, global chain, inside the store transaction) ---

// mergeWindowAuditPayload is the payload every merge_window_* row carries.
func mergeWindowAuditPayload(w mergequeue.MergeWindow, extra map[string]any) map[string]any {
	p := map[string]any{
		"window_id":          w.ID.String(),
		"repo":               w.Repo,
		"base_ref":           w.BaseRef,
		"pr_number":          w.PRNumber,
		"pr_url":             w.PRURL,
		"opened_by":          w.OpenedBy,
		"opened_at":          w.OpenedAt.UTC().Format(time.RFC3339Nano),
		"wait_bound_seconds": int64(w.WaitBound / time.Second),
		"open_bound_seconds": int64(w.OpenBound / time.Second),
	}
	if w.EffectiveAt != nil {
		p["effective_at"] = w.EffectiveAt.UTC().Format(time.RFC3339Nano)
	}
	if w.WaitPagedAt != nil {
		p["wait_paged_at"] = w.WaitPagedAt.UTC().Format(time.RFC3339Nano)
	}
	if w.ClosedAt != nil {
		p["closed_at"] = w.ClosedAt.UTC().Format(time.RFC3339Nano)
		p["reason"] = w.CloseReason
		if w.ClosedBy != "" {
			p["closed_by"] = w.ClosedBy
		}
		if w.MergeCommitSHA != "" {
			p["merge_commit_sha"] = w.MergeCommitSHA
		}
	}
	for k, v := range extra {
		if _, reserved := p[k]; !reserved { // the window's own fields are never overridden by caller extras
			p[k] = v
		}
	}
	return p
}

// mergeWindowRecord answers the WindowRecordFunc appending category on the
// window's account chain (audit.AppendGlobalChainedTx) inside the store's
// transaction, so the row commits with the transition it records.
func mergeWindowRecord(category string, kind audit.ActorKind, subject string, extra map[string]any) mergequeue.WindowRecordFunc {
	return func(ctx context.Context, tx pgx.Tx, w mergequeue.MergeWindow) error {
		raw, err := json.Marshal(mergeWindowAuditPayload(w, extra))
		if err != nil {
			return err
		}
		var account *uuid.UUID
		if w.AccountID != "" {
			id, perr := uuid.Parse(w.AccountID)
			if perr != nil {
				return fmt.Errorf("merge window %s: account id %q is not a uuid: %w", w.ID, w.AccountID, perr)
			}
			account = &id
		}
		k, sub := kind, subject
		_, err = audit.AppendGlobalChainedTx(ctx, tx, audit.GlobalChainAppendParams{
			Timestamp:    time.Now().UTC(),
			Category:     category,
			ActorKind:    &k,
			ActorSubject: &sub,
			Payload:      raw,
			AccountID:    account,
		})
		return err
	}
}

// mergeWindowSystemRecord is a system-actor writer (in effect, overdue, and
// every close but release).
func (*Server) mergeWindowSystemRecord(category string, extra map[string]any) mergequeue.WindowRecordFunc {
	return mergeWindowRecord(category, audit.ActorSystem, mergeCandidateSystemSubject, extra)
}

// mergeWindowOpenedRecord and mergeWindowReleasedRecord are the operator-actor
// writers the REST verbs pass (slice 4): the actor is the authenticated
// operator for opened and for closed-by-release.
func (*Server) mergeWindowOpenedRecord(kind audit.ActorKind, subject string, extra map[string]any) mergequeue.WindowRecordFunc {
	return mergeWindowRecord(CategoryMergeWindowOpened, kind, subject, extra)
}

func (*Server) mergeWindowReleasedRecord(kind audit.ActorKind, subject string, extra map[string]any) mergequeue.WindowRecordFunc {
	return mergeWindowRecord(CategoryMergeWindowClosed, kind, subject, extra)
}
