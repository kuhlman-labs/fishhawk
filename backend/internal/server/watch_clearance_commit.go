package server

// watch_clearance_commit.go is the watch clearance's LOCKED commit (E5717.1 /
// #6036, phase 1 of the #5717 split, slice 4). It lands DARK: nothing in
// phase 1 calls it; phase 2 wires the trigger and appends the
// watch_clearance_answered row after it returns.
//
// watchClearanceCommitLocked acts on a pre-lock watchClearanceDecision
// (watch_clearance_targets.go). Read inventory (V1):
//
//   - BEFORE the lock, on the pool: admitWatchSet and
//     resolveUntilMergedTargets (inside the decision), evaluateOwnUntilMerged
//     (any due release of the subject's own episode commits first), the
//     subject's chain, the subject's ancestors and the account check of every
//     run whose chain the lock re-reads (Y5);
//   - INSIDE the lock, on the seat's ONE transaction only: the reciprocity
//     chains through watchClearanceTxReader (audit.ListForRunByCategoryTx),
//     then the guarded append, whose guard reads the subject's episode and
//     watchResetGuard on the append's tx-bound reader.
//
// No AuditRepo, RunRepo, WatchSeatRepo or pool call runs inside the lock on
// the Postgres path, and no WithLiveSeat nests (ADR-108 invariant 1). On the
// memory store (nil pgx.Tx) the recheck falls back to AuditRepo (Y1).
//
// The outcome hold_set or hold_released and its hold_sequence come ONLY from
// a nil error out of WithLiveSeatClearance, i.e. a successful COMMIT (V7).
// The post-commit notice and delay calls run after a nil error and after a
// pglock.ErrLockLapsed, whose fn (COMMIT included) succeeded: the row exists,
// only the exclusion may have lapsed, so the answer is
// unknown/clearance_lock_lapsed and the hold's notice and delay still run.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pglock"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// watchClearanceLocker is the seat store's clearance lock (watchseat.Repository
// implements it).
type watchClearanceLocker interface {
	WithLiveSeatClearance(ctx context.Context, accountID, seatID, repository string, fn func(ctx context.Context, tx pgx.Tx, seat watchseat.Seat) error) error
}

// watchClearanceLockerFor returns the locker the commit takes. It is a
// variable only so a test can count or fail the lock; the default is the
// server's WatchSeatRepo (nil without one).
var watchClearanceLockerFor = func(s *Server) watchClearanceLocker {
	if s.cfg.WatchSeatRepo == nil {
		return nil
	}
	return s.cfg.WatchSeatRepo
}

// watchClearancePostCommit runs after a COMMITTED hold set or release, as the
// verb does (run_dispatch_hold.go handleRunDispatchHold): deliver the run's
// hold notices, then fire the delay evaluation for the episode. A notice
// failure is logged; the commit stands and the sweep retries it. It is a
// variable only so a test can count the calls.
var watchClearancePostCommit = func(ctx context.Context, s *Server, subjectID uuid.UUID, episode *audit.Entry) {
	if _, err := s.deliverHoldNotices(ctx, subjectID); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"watch clearance: the hold notice could not be delivered now; the commit stands and the sweep retries it",
			slog.String("run_id", subjectID.String()), slog.String("error", err.Error()))
	}
	s.triggerHoldDelay(ctx, episode)
}

// watchClearanceTxReadLimit bounds one in-lock chain read; a full page is
// unreadable (the chain may be truncated), never a short chain.
const watchClearanceTxReadLimit = 500

var (
	// errWatchClearanceReciprocalInLock: the in-lock recheck found a
	// reciprocal episode the pre-lock decision did not see.
	errWatchClearanceReciprocalInLock = errors.New("watch clearance: a reciprocal hold appeared before the lock")
	// errWatchClearancePeerUnreadable: an in-lock reciprocity chain could not
	// be read (a read error, a full page or a refused run id).
	errWatchClearancePeerUnreadable = errors.New("watch clearance: a reciprocity chain is unreadable under the lock")
	// errWatchClearanceTxReadOutOfSet: watchClearanceTxReader was asked for a
	// run outside the account-checked set built before the lock (Y5).
	errWatchClearanceTxReadOutOfSet = errors.New("watch clearance: run is outside the account-checked read set")
	// errWatchClearanceTxReadTruncated: an in-lock read returned a full page.
	errWatchClearanceTxReadTruncated = errors.New("watch clearance: in-lock chain read hit its row limit")
)

// watchClearanceTxReader is the in-lock audit.ChainReader. On the Postgres
// path (tx non-nil) it reads through audit.ListForRunByCategoryTx on the
// seat's own transaction; on the memory path (nil tx) through fallback, the
// server's AuditRepo (Y1). Either way it REFUSES any run id outside allowed,
// the set whose account the commit checked before the lock (Y5), and treats
// a full page as unreadable.
type watchClearanceTxReader struct {
	tx       pgx.Tx
	fallback audit.ChainReader
	allowed  map[uuid.UUID]struct{}
}

// ListForRunByCategory implements audit.ChainReader.
func (r watchClearanceTxReader) ListForRunByCategory(ctx context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	if _, ok := r.allowed[runID]; !ok {
		return nil, fmt.Errorf("%w: %s", errWatchClearanceTxReadOutOfSet, runID)
	}
	var (
		rows []*audit.Entry
		err  error
	)
	switch {
	case r.tx != nil:
		rows, err = audit.ListForRunByCategoryTx(ctx, r.tx, runID, []string{category}, watchClearanceTxReadLimit)
	case r.fallback != nil:
		rows, err = r.fallback.ListForRunByCategory(ctx, runID, category)
	default:
		return nil, errWatchClearanceReadUnavailable
	}
	if err != nil {
		return nil, err
	}
	if len(rows) >= watchClearanceTxReadLimit {
		return nil, fmt.Errorf("%w: run %s %s", errWatchClearanceTxReadTruncated, runID, category)
	}
	return rows, nil
}

// watchClearanceCommitLocked commits decision's hold or release for subject
// under seat's clearance lock and returns the answer. pairs supplies the
// trigger's evidence paths (the code pairs' shared paths, bounded by
// clearanceBoundEvidencePaths, U2); trigger is the clearance trigger.
//
// A decision whose action is neither hold nor release returns its own
// answer before the locker is touched (L1). An acting decision for a subject
// outside the seat's exact account or repository answers
// unknown/admission_refused before the locker: the seat may act only on its
// own repository's runs (the binding fenceWatchRun gives the verb), and the
// lock is keyed by the seat's repository, so it would not serialize another
// repository's subject. Error mapping (V2, V3, V7):
//
//   - ErrSeatRetired: hold_withheld/seat_retired;
//   - the lock never held (pglock budget refusal or timeout, the wait
//     bound, the caller's cancel, no locker): unknown/clearance_lock_unavailable;
//   - errWatchClearanceNoGrant: hold_recommended/no_grant;
//   - a watchResetGuard refusal: hold_recommended/human_cleared_overlap,
//     never retried (the fixed reason makes any re-set after a human clear
//     final, whatever the overlap key);
//   - errRunDispatchHoldAlreadyHeld: hold_withheld/already_held;
//   - the in-lock reciprocity recheck: hold_recommended/reciprocal_hold_present;
//     an unreadable recheck chain: unknown/peer_hold_unreadable;
//   - any other guard refusal: hold_withheld/commit_refused;
//   - pglock.ErrLockLapsed (fn and its COMMIT succeeded, the unlock failed):
//     unknown/clearance_lock_lapsed; the committed row's notice and delay
//     still run;
//   - anything else, a failed COMMIT included: unknown/commit_failed.
func (s *Server) watchClearanceCommitLocked(ctx context.Context, seat watchseat.Seat, subject *run.Run, pairs watchClearancePairs, decision watchClearanceDecision, trigger string) watchClearanceCommitResult {
	if decision.Action != watchClearanceActionHold && decision.Action != watchClearanceActionRelease {
		return watchClearanceCommitResult{Outcome: decision.Outcome, Reason: decision.Reason, Evidence: decision.Evidence}
	}
	unknown := func(evidence string) watchClearanceCommitResult {
		return watchClearanceCommitResult{Outcome: watchClearanceOutcomeUnknown, Evidence: []string{evidence}}
	}
	if subject == nil || subject.AccountID != seat.AccountID || subject.Repo != seat.Repository {
		return unknown(watchClearanceEvidenceAdmissionRefused)
	}
	locker := watchClearanceLockerFor(s)
	if locker == nil || s.cfg.AuditRepo == nil {
		return unknown(watchClearanceEvidenceLockUnavailable)
	}
	// Pre-lock, on the pool: commit any DUE release of the subject's own
	// episode first, so a due-but-unevaluated episode cannot read as held.
	if _, err := s.evaluateOwnUntilMerged(ctx, subject.ID, true); err != nil {
		return unknown(watchClearanceEvidenceCommitFailed)
	}
	if decision.Action == watchClearanceActionRelease {
		return s.watchClearanceCommitRelease(ctx, locker, seat, subject, decision, trigger)
	}
	return s.watchClearanceCommitHold(ctx, locker, seat, subject, pairs, decision, trigger)
}

// watchClearanceCommitHold is the hold arm of watchClearanceCommitLocked.
func (s *Server) watchClearanceCommitHold(ctx context.Context, locker watchClearanceLocker, seat watchseat.Seat, subject *run.Run, pairs watchClearancePairs, decision watchClearanceDecision, trigger string) watchClearanceCommitResult {
	if decision.Setter == nil || len(decision.Targets) == 0 {
		// A hold decision without its stamped setter or a target is not one
		// admitWatchSet admitted: fail closed.
		return watchClearanceCommitResult{Outcome: watchClearanceOutcomeUnknown, Evidence: []string{watchClearanceEvidenceAdmissionRefused}}
	}
	self, err := s.watchClearanceSelfIDs(ctx, subject)
	if err != nil {
		return watchClearanceCommitResult{Outcome: watchClearanceOutcomeUnknown, Evidence: []string{watchClearanceEvidencePeerHoldUnreadable}}
	}
	recheck, allowed, err := s.watchClearanceRecheckSet(ctx, subject, decision.Reciprocity)
	if err != nil {
		return watchClearanceCommitResult{Outcome: watchClearanceOutcomeUnknown, Evidence: []string{watchClearanceEvidencePeerHoldUnreadable}}
	}

	clearanceID := uuid.NewString()
	evidence, dropped, overflow := clearanceBoundEvidencePaths(watchClearanceCodePaths(pairs))
	payload := runDispatchHoldAuditPayload{Action: runDispatchHoldActionSet, Reason: watchClearanceHoldReason,
		Actor: seat.Subject(), EvidenceDroppedInvalid: dropped, EvidenceOverflow: overflow}
	for _, id := range decision.Targets {
		payload.UntilMerged = append(payload.UntilMerged, untilMergedTarget{Ref: id.String(), RunID: id.String()})
	}
	setter := *decision.Setter
	payload.Setter = &setter
	payload.EvidencePaths = evidence
	payload.watchClearanceHoldMarker = watchClearanceHoldMarker{InitiatedBy: watchClearanceInitiatedBy, Trigger: trigger, ClearanceID: clearanceID}
	actor := seat.Subject()
	kind := actorKindForSubject(actor)
	base := audit.ChainAppendParams{RunID: subject.ID, Timestamp: s.nowFunc().UTC(), ActorKind: &kind, ActorSubject: &actor}
	guard := func(ctx context.Context, read audit.ChainReader) error {
		ep, err := readRunDispatchEpisode(ctx, read, subject.ID, s.nowFunc())
		if err != nil {
			return err
		}
		if ep != nil {
			return errRunDispatchHoldAlreadyHeld
		}
		return watchResetGuard(ctx, read, subject.ID, watchClearanceHoldReason)
	}

	var entry *audit.Entry
	err = locker.WithLiveSeatClearance(ctx, seat.AccountID, seat.ID, seat.Repository, func(ctx context.Context, tx pgx.Tx, live watchseat.Seat) error {
		read := watchClearanceTxReader{tx: tx, allowed: allowed}
		if tx == nil {
			read.fallback = s.cfg.AuditRepo
		}
		now := s.nowFunc()
		for _, id := range recheck {
			chain, err := readRunDispatchChain(ctx, read, id)
			if err != nil {
				return fmt.Errorf("%w: run %s: %w", errWatchClearancePeerUnreadable, id, err)
			}
			if watchClearanceReciprocal(chain, self, now) {
				return errWatchClearanceReciprocalInLock
			}
		}
		var cerr error
		entry, cerr = s.clearanceCommitHoldSet(ctx, tx, live, base, payload, guard)
		return cerr
	})
	if err != nil {
		if errors.Is(err, pglock.ErrLockLapsed) && entry != nil {
			watchClearancePostCommit(ctx, s, subject.ID, entry)
		}
		return s.watchClearanceCommitError(ctx, subject.ID, err)
	}
	if entry == nil {
		return watchClearanceCommitResult{Outcome: watchClearanceOutcomeUnknown, Evidence: []string{watchClearanceEvidenceCommitFailed}}
	}
	watchClearancePostCommit(ctx, s, subject.ID, entry)
	return watchClearanceCommitResult{Outcome: watchClearanceOutcomeHoldSet, ClearanceID: clearanceID, HoldSequence: entry.Sequence}
}

// watchClearanceCommitRelease is the release arm of watchClearanceCommitLocked:
// clearanceCommitHoldRelease of the decision's episode, whose guard re-reads
// the subject's own chain on the append's tx-bound reader.
func (s *Server) watchClearanceCommitRelease(ctx context.Context, locker watchClearanceLocker, seat watchseat.Seat, subject *run.Run, decision watchClearanceDecision, trigger string) watchClearanceCommitResult {
	// The released set row, read on the pool before the lock, is the episode
	// the post-commit delay evaluation keys on (the verb's clear passes the
	// same row).
	chain, err := readRunDispatchChain(ctx, s.cfg.AuditRepo, subject.ID)
	if err != nil {
		return watchClearanceCommitResult{Outcome: watchClearanceOutcomeUnknown, Evidence: []string{watchClearanceEvidencePeerHoldUnreadable}}
	}
	var episode *audit.Entry
	for _, e := range chain.sets {
		if e != nil && e.Sequence == decision.EpisodeSetSequence {
			episode = e
		}
	}
	var entry *audit.Entry
	err = locker.WithLiveSeatClearance(ctx, seat.AccountID, seat.ID, seat.Repository, func(ctx context.Context, tx pgx.Tx, live watchseat.Seat) error {
		var cerr error
		entry, cerr = s.clearanceCommitHoldRelease(ctx, tx, live, subject.ID, decision.EpisodeSetSequence, decision.EpisodeClearanceID, trigger)
		return cerr
	})
	post := func() {
		if episode != nil {
			watchClearancePostCommit(ctx, s, subject.ID, episode)
		} else {
			watchClearancePostCommit(ctx, s, subject.ID, entry)
		}
	}
	if err != nil {
		if errors.Is(err, pglock.ErrLockLapsed) && entry != nil {
			post()
		}
		return s.watchClearanceCommitError(ctx, subject.ID, err)
	}
	if entry == nil {
		return watchClearanceCommitResult{Outcome: watchClearanceOutcomeUnknown, Evidence: []string{watchClearanceEvidenceCommitFailed}}
	}
	post()
	return watchClearanceCommitResult{Outcome: watchClearanceOutcomeHoldReleased, ClearanceID: decision.EpisodeClearanceID, HoldSequence: entry.Sequence}
}

// watchClearanceCommitError maps an error out of WithLiveSeatClearance; see
// watchClearanceCommitLocked. Nothing committed on any of these paths except
// pglock.ErrLockLapsed, which pglock returns only when fn returned nil, so
// the transaction COMMITTED and only the unlock failed.
func (s *Server) watchClearanceCommitError(ctx context.Context, subjectID uuid.UUID, err error) watchClearanceCommitResult {
	out := func(outcome, reason, evidence string) watchClearanceCommitResult {
		r := watchClearanceCommitResult{Outcome: outcome, Reason: reason}
		if evidence != "" {
			r.Evidence = []string{evidence}
		}
		return r
	}
	switch {
	case errors.Is(err, watchseat.ErrSeatRetired):
		return out(watchClearanceOutcomeHoldWithheld, watchClearanceReasonSeatRetired, "")
	case errors.Is(err, watchseat.ErrClearanceLockUnavailable):
		return out(watchClearanceOutcomeUnknown, "", watchClearanceEvidenceLockUnavailable)
	case errors.Is(err, errWatchClearanceNoGrant):
		return out(watchClearanceOutcomeHoldRecommended, watchClearanceReasonNoGrant, "")
	case errors.Is(err, errRunDispatchHoldAlreadyHeld):
		return out(watchClearanceOutcomeHoldWithheld, watchClearanceReasonAlreadyHeld, "")
	case errors.Is(err, errWatchClearanceReciprocalInLock):
		return out(watchClearanceOutcomeHoldRecommended, watchClearanceReasonReciprocalHold, "")
	case errors.Is(err, errWatchClearancePeerUnreadable):
		return out(watchClearanceOutcomeUnknown, "", watchClearanceEvidencePeerHoldUnreadable)
	case errors.Is(err, errRunDispatchHoldEpisodeMoved), errors.Is(err, errWatchClearanceNotReleasable),
		errors.Is(err, watchseat.ErrClearanceRepositoryMismatch):
		return out(watchClearanceOutcomeHoldWithheld, watchClearanceReasonCommitRefused, "")
	case errors.Is(err, pglock.ErrLockLapsed):
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"watch clearance: the locked commit COMMITTED but the clearance lock lapsed before its unlock; the row stands, its exclusion is unproven, reporting unknown",
			slog.String("run_id", subjectID.String()), slog.String("error", err.Error()))
		return out(watchClearanceOutcomeUnknown, "", watchClearanceEvidenceLockLapsed)
	}
	if ref := asWatchHoldRefusal(err); ref != nil {
		switch ref.Code {
		case watchHoldCodeReasonNotFresh, watchHoldCodeResetLimit:
			return out(watchClearanceOutcomeHoldRecommended, watchClearanceReasonHumanCleared, "")
		default:
			return out(watchClearanceOutcomeHoldWithheld, watchClearanceReasonCommitRefused, "")
		}
	}
	s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "watch clearance: the locked commit failed; nothing was recorded",
		slog.String("run_id", subjectID.String()), slog.String("error", err.Error()))
	return out(watchClearanceOutcomeUnknown, "", watchClearanceEvidenceCommitFailed)
}

// watchClearanceRecheckSet builds, BEFORE the lock, the runs whose chains the
// lock re-reads (Y5). Each id in reciprocity is read on the pool: a run that
// no longer exists holds nothing and is skipped; a read error, or a run
// outside the subject's EXACT account, is an error (the chain is unreadable,
// fail closed). allowed is the account-checked set watchClearanceTxReader
// admits; recheck is it in sorted order.
func (s *Server) watchClearanceRecheckSet(ctx context.Context, subject *run.Run, reciprocity []uuid.UUID) (recheck []uuid.UUID, allowed map[uuid.UUID]struct{}, err error) {
	allowed = map[uuid.UUID]struct{}{}
	if len(reciprocity) == 0 {
		return nil, allowed, nil
	}
	if s.cfg.RunRepo == nil {
		return nil, nil, errWatchClearanceReadUnavailable
	}
	for _, id := range reciprocity {
		r, err := s.cfg.RunRepo.GetRun(ctx, id)
		if errors.Is(err, run.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		if r == nil || r.AccountID != subject.AccountID {
			return nil, nil, fmt.Errorf("%w: run %s is not in the subject's account", errWatchClearanceTxReadOutOfSet, id)
		}
		allowed[id] = struct{}{}
		recheck = append(recheck, id)
	}
	sort.Slice(recheck, func(i, j int) bool { return recheck[i].String() < recheck[j].String() })
	return recheck, allowed, nil
}

// watchClearanceCodePaths is the union of the code pairs' shared paths: the
// trigger's raw evidence before clearanceBoundEvidencePaths.
func watchClearanceCodePaths(pairs watchClearancePairs) []string {
	var out []string
	for _, p := range pairs.OfClass(watchClearancePairCode) {
		out = append(out, p.Paths...)
	}
	return out
}
