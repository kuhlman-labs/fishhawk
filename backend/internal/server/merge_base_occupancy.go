package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pglock"
)

// Merge-base occupancy, server side (ADR-152 D1-D2, #4832; docs/merge-queue.md
// § "Base occupancy"). The store (mergequeue README § "Base ownership") holds
// the table, the base-bound claim and the one transactional ending; this file
// holds the ONE server ender every ending goes through, the queue's
// base-bound claim, the pump self-heal and the crash-left inline sweep.

// The merge_base_occupancy_ended source set: which server path ended it.
const (
	mergeBaseEndSourceMergeOnPass  = "merge_on_pass"
	mergeBaseEndSourceWebhook      = "webhook"
	mergeBaseEndSourceSelfHeal     = "pump_self_heal"
	mergeBaseEndSourceCrashSweep   = "crash_sweep"
	mergeBaseEndSourceTypedRelease = "typed_release"
)

// endMergeBaseOccupancy is THE single server ender (P5): it runs on
// context.WithoutCancel(ctx) bounded by mergeDispatchRecordTimeout, so a
// cancelled request or an expired lock fn cannot strand an occupancy, and
// calls the store's EndMergeBaseOccupancy with recordMergeBaseOccupancyEndedTx
// as its in-transaction Record. A failure is logged at ERROR and the
// occupancy keeps standing (fail closed: the next ending attempt, the pump
// self-heal or the overdue page covers it). An ended occupancy pumps its
// base detached, so a waiting entry is admitted; that pump starts from
// pglock.Detach, because a caller inside a merge-intent lock fn (the inline
// typed release) hands over a context carrying the lock's nesting marker,
// which context.WithoutCancel alone keeps. A store without the occupancy
// capability is a no-op. ended reports whether a row was deleted.
func (s *Server) endMergeBaseOccupancy(ctx context.Context, runID uuid.UUID, reason mergequeue.EndReason,
	source string, onlyIfCertain bool) (ended bool) {
	o, ended := s.endMergeBaseOccupancyInPump(ctx, runID, reason, source, onlyIfCertain)
	if ended {
		s.pumpMergeCandidateQueueDetached(pglock.Detach(ctx), mergequeue.Base{AccountID: o.AccountID, Repo: o.Repo, BaseRef: o.BaseRef})
	}
	return ended
}

// endMergeBaseOccupancyInPump is endMergeBaseOccupancy without the detached
// pump, for a caller already inside a pump of the base or right before one
// (merge-on-pass, the self-heal, the crash sweep): that pump continues the
// line itself, and a second, detached pump would race it for the admission.
func (s *Server) endMergeBaseOccupancyInPump(ctx context.Context, runID uuid.UUID, reason mergequeue.EndReason,
	source string, onlyIfCertain bool) (mergequeue.Occupancy, bool) {
	occ, ok := s.cfg.MergeQueue.(mergequeue.OccupancyStore)
	if !ok {
		return mergequeue.Occupancy{}, false
	}
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), mergeDispatchRecordTimeout)
	defer cancel()
	out, ended, err := occ.EndMergeBaseOccupancy(wctx, mergequeue.EndRequest{
		RunID: runID, Reason: reason, OnlyIfCertain: onlyIfCertain,
		Record: func(ctx context.Context, tx pgx.Tx, e mergequeue.EndedOccupancy) error {
			return s.recordMergeBaseOccupancyEndedTx(ctx, tx, e, reason, source)
		},
	})
	if err != nil {
		s.cfg.Logger.LogAttrs(wctx, slog.LevelError,
			"merge-base occupancy: ending did not land; the occupancy keeps standing",
			slog.String("run_id", runID.String()), slog.String("reason", string(reason)),
			slog.String("source", source), slog.String("error", err.Error()))
		return mergequeue.Occupancy{}, false
	}
	if !ended {
		return mergequeue.Occupancy{}, false
	}
	o := out.Occupancy
	s.cfg.Logger.LogAttrs(wctx, slog.LevelInfo, "merge-base occupancy: ended",
		slog.String("run_id", runID.String()), slog.String("repo", o.Repo), slog.String("base_ref", o.BaseRef),
		slog.String("reason", string(reason)), slog.String("source", source))
	return o, true
}

// endMergeBaseOccupancyOnPRResolved is the PR-resolution webhook's ending:
// a merged PR ends pr_merged, a closed one pr_closed.
func (s *Server) endMergeBaseOccupancyOnPRResolved(ctx context.Context, runID uuid.UUID, merged bool) {
	reason := mergequeue.EndReasonPRClosed
	if merged {
		reason = mergequeue.EndReasonPRMerged
	}
	s.endMergeBaseOccupancy(ctx, runID, reason, mergeBaseEndSourceWebhook, false)
}

// mergeDispatchBaseLedger is the base-bound claim capability of a
// mergeDispatchLedger (mergeQueueDispatchLedger forwards it to a
// mergequeue.BaseOwnershipStore). claimed=false with a nil error is
// ErrAlreadyDispatched, as for ClaimMergeDispatch.
type mergeDispatchBaseLedger interface {
	ClaimMergeDispatchAt(ctx context.Context, req mergequeue.ClaimRequest) (mergequeue.DispatchClaim, bool, error)
}

// mergeOnPassClaim is merge-on-pass's claim (Q1): through the base-bound
// capability it binds the claim to e's base, occupying it, and claims only
// while e is still the base's live entry at its admission epoch
// (mergequeue.ErrClaimEntryNotLive otherwise, nothing written). A ledger
// without the capability keeps the legacy, base-less claim.
func mergeOnPassClaim(ctx context.Context, ledger mergeDispatchLedger, e mergequeue.Entry, head string) (mergequeue.DispatchClaim, bool, error) {
	if bl, ok := ledger.(mergeDispatchBaseLedger); ok {
		return bl.ClaimMergeDispatchAt(ctx, mergequeue.ClaimRequest{RunID: e.RunID, Path: mergeDispatchPathQueue,
			HeadSHA: head, BaseRef: e.BaseRef, QueueEntry: &mergequeue.QueueEntryRef{ID: e.ID, Epoch: e.AdmissionEpoch}})
	}
	return ledger.ClaimMergeDispatch(ctx, e.RunID, mergeDispatchPathQueue, head)
}

// mergeBasePRReads is one tick's forge PR reads, ONE per occupying run,
// shared by the crash-left sweep and the self-heal (R10). Each read is taken
// inside the run's merge-intent lock (the sweep's or the self-heal's), so a
// read reused later in the tick was never taken while a handler of that run
// was mid-dispatch.
type mergeBasePRReads map[uuid.UUID]mergeBasePRRead

type mergeBasePRRead struct {
	pr  *forge.PullRequest
	err error
}

// read returns the run's PR, reading the forge at most once per tick.
func (s *Server) mergeBaseReadPR(ctx context.Context, reads mergeBasePRReads, runID uuid.UUID) (*forge.PullRequest, error) {
	if r, ok := reads[runID]; ok {
		return r.pr, r.err
	}
	var r mergeBasePRRead
	if s.cfg.GitHub == nil || s.cfg.RunRepo == nil {
		r.err = errors.New("the GitHub client or run repository is not wired")
	} else if runRow, err := s.cfg.RunRepo.GetRun(ctx, runID); err != nil {
		r.err = err
	} else if target, err := mergeQueueResumeForgeTarget(runRow); err != nil {
		r.err = err
	} else {
		r.pr, r.err = s.mergeOnPassReadPR(ctx, target)
	}
	reads[runID] = r
	return r.pr, r.err
}

// mergeBaseResolvedReason is the ending a PR read proves: pr_merged,
// pr_closed, or ok=false (open, or unread: the occupancy keeps standing).
func mergeBaseResolvedReason(pr *forge.PullRequest, err error) (mergequeue.EndReason, bool) {
	switch {
	case err != nil || pr == nil:
		return "", false
	case pr.Merged:
		return mergequeue.EndReasonPRMerged, true
	case pr.State == "closed":
		return mergequeue.EndReasonPRClosed, true
	}
	return "", false
}

// healMergeBaseOccupancies runs at boot and on every pump tick, before the
// bases are pumped: the crash-left inline sweep FIRST, then the self-heal,
// sharing one PR read per occupying run. The sweep goes first so its judgement
// reads the PR inside the claim's lock rather than reusing a read the
// self-heal took earlier in the tick, and so its own merged-or-closed guard is
// the one that sees a resolved crash-left claim.
func (s *Server) healMergeBaseOccupancies(ctx context.Context) {
	occ, ok := s.cfg.MergeQueue.(mergequeue.OccupancyStore)
	if !ok {
		return
	}
	reads := mergeBasePRReads{}
	s.sweepCrashLeftInlineClaims(ctx, occ, reads)
	s.selfHealMergeBaseOccupancies(ctx, occ, reads)
}

// selfHealMergeBaseOccupancies walks every occupied base (an occupied base
// may have no active entry, so ActiveBases alone would miss it) and ends each
// occupancy whose PR reads merged or closed; open or a read error keeps it.
// Each run is judged inside its merge-intent lock, taken with a bounded
// acquire (mergeBaseSweepLockAcquireBound): an in-flight inline or queue
// dispatch finishes first, and the PR is read under the lock, so a PR closed
// and reopened during that dispatch is judged on what it reads after it.
// A lock timeout, a PR read error or a list error is logged at WARN with the
// run and base, and the next tick retries.
func (s *Server) selfHealMergeBaseOccupancies(ctx context.Context, occ mergequeue.OccupancyStore, reads mergeBasePRReads) {
	bases, err := occ.OccupiedBases(ctx)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "merge-base occupancy self-heal: listing occupied bases failed; the next tick retries",
			slog.String("error", err.Error()))
		return
	}
	for _, b := range bases {
		sts, err := occ.OccupanciesForBase(ctx, b)
		if err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "merge-base occupancy self-heal: reading a base's occupancies failed; skipping it",
				slog.String("repo", b.Repo), slog.String("base_ref", b.BaseRef), slog.String("error", err.Error()))
			continue
		}
		for _, st := range sts {
			err := s.withBoundedRunMergeLock(ctx, st.RunID, func(fctx context.Context) error {
				pr, rerr := s.mergeBaseReadPR(fctx, reads, st.RunID)
				if rerr != nil {
					return fmt.Errorf("the run's pull request could not be read: %w", rerr)
				}
				if reason, ok := mergeBaseResolvedReason(pr, nil); ok {
					s.endMergeBaseOccupancyInPump(fctx, st.RunID, reason, mergeBaseEndSourceSelfHeal, false)
				}
				return nil
			})
			if err != nil {
				s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "merge-base occupancy self-heal: the occupancy was kept; the next tick retries",
					slog.String("run_id", st.RunID.String()), slog.String("repo", st.Repo), slog.String("base_ref", st.BaseRef),
					slog.String("error", err.Error()))
			}
		}
	}
}

// mergeBaseSweepLockAcquireBound bounds the sweep's and the self-heal's
// merge-intent lock acquire, so one busy run cannot stall the tick (R10). A
// var only so tests can shorten it (reset with t.Cleanup); never set in
// production.
var mergeBaseSweepLockAcquireBound = 5 * time.Second

// withBoundedRunMergeLock runs fn under the run's merge-intent lock, refusing
// with errMergeLockAcquireTimedOut when the acquire outlasts
// mergeBaseSweepLockAcquireBound (fn then never runs).
func (s *Server) withBoundedRunMergeLock(ctx context.Context, runID uuid.UUID, fn func(context.Context) error) error {
	lctx, started, stop := boundMergeLockAcquire(ctx, mergeBaseSweepLockAcquireBound)
	defer stop()
	return s.withRunMergeLock(lctx, runID, func(fctx context.Context) error {
		if !started() {
			return errMergeLockAcquireTimedOut
		}
		return fn(fctx)
	})
}

// sweepCrashLeftInlineClaims is the crash-left inline sweep (P1, P2, R10).
// It judges ONLY an inline claim still 'dispatched' that has a standing
// occupancy: a claim with no occupancy (a successfully merged inline claim
// included, and every pre-migration shape) is never touched. Age is judged
// on the database clock BEFORE the lock (mergeQueueClaimCrashLeft); an aged
// claim's run merge-intent lock is taken with a bounded acquire, so an
// in-flight handler finishes first, then the claim is re-read and must be
// the same dispatched claim, and the PR is read under that lock (the read the
// self-heal then reuses): merged or closed ends the occupancy and records
// nothing else; otherwise, only while the listed occupancy still stands
// unchanged (the webhook ends an occupancy without the lock and leaves the
// claim dispatched, P1), the strict merge_dispatch_settled {dispatch_failed,
// orphaned_by_restart} row FIRST, then MarkMergeDispatchFailed (which marks
// the occupancy uncertain). A young claim, an unreadable clock, a lock
// timeout, a PR read error, an ended occupancy or an append failure changes
// nothing.
func (s *Server) sweepCrashLeftInlineClaims(ctx context.Context, occ mergequeue.OccupancyStore, reads mergeBasePRReads) {
	claims, err := occ.DispatchedClaims(ctx, mergequeue.DispatchPathInline)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "merge-base crash sweep: listing dispatched inline claims failed; the next tick retries",
			slog.String("error", err.Error()))
		return
	}
	for _, dc := range claims {
		if dc.Occupancy == nil {
			continue // P1: no occupancy, never judged
		}
		if aged, _ := s.mergeQueueClaimCrashLeft(ctx, dc.Claim); !aged {
			continue
		}
		err := s.withBoundedRunMergeLock(ctx, dc.Claim.RunID, func(fctx context.Context) error {
			return s.sweepCrashLeftInlineClaimLocked(fctx, occ, dc, reads)
		})
		if err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "merge-base crash sweep: the claim was left unchanged",
				slog.String("run_id", dc.Claim.RunID.String()), slog.String("error", err.Error()))
		}
	}
}

// sweepCrashLeftInlineClaimLocked is the sweep's locked half; seen is the
// listed claim with its (non-nil) occupancy.
func (s *Server) sweepCrashLeftInlineClaimLocked(ctx context.Context, occ mergequeue.OccupancyStore, seen mergequeue.DispatchedClaim,
	reads mergeBasePRReads) error {
	ledger := s.mergeDispatchLedger()
	cur, found, err := ledger.MergeDispatch(ctx, seen.Claim.RunID)
	if err != nil {
		return err
	}
	if !found || cur.State != mergequeue.DispatchDispatched || cur.Path != mergequeue.DispatchPathInline || !cur.ClaimedAt.Equal(seen.Claim.ClaimedAt) {
		return nil // settled or re-armed meanwhile: the handler owned it
	}
	pr, rerr := s.mergeBaseReadPR(ctx, reads, cur.RunID)
	if rerr != nil {
		return rerr
	}
	if reason, ok := mergeBaseResolvedReason(pr, nil); ok {
		s.endMergeBaseOccupancyInPump(ctx, cur.RunID, reason, mergeBaseEndSourceCrashSweep, false)
		return nil
	}
	stands, err := mergeBaseOccupancyStands(ctx, occ, *seen.Occupancy)
	if err != nil {
		return err
	}
	if !stands {
		return nil // P1: the occupancy ended meanwhile (the webhook ends it without the lock); never touched
	}
	if err := s.appendMergeDispatchSettledStrict(ctx, cur, string(mergeDispatchUncertain), mergeQueueResumeReasonOrphanedByRestart); err != nil {
		return err
	}
	if err := ledger.MarkMergeDispatchFailed(ctx, cur.RunID, mergeQueueResumeReasonOrphanedByRestart); err != nil {
		return err
	}
	s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
		"merge-base crash sweep: a crash-left inline claim is now dispatch_failed; its occupancy stands uncertain until the PR merges or closes, or the operator re-arms",
		slog.String("run_id", cur.RunID.String()), slog.String("head_sha", cur.HeadSHA))
	return nil
}

// mergeBaseOccupancyStands reports whether o, the run's occupancy as listed,
// still stands unchanged (same base and occupied_since).
func mergeBaseOccupancyStands(ctx context.Context, occ mergequeue.OccupancyStore, o mergequeue.Occupancy) (bool, error) {
	sts, err := occ.OccupanciesForBase(ctx, mergequeue.Base{AccountID: o.AccountID, Repo: o.Repo, BaseRef: o.BaseRef})
	if err != nil {
		return false, err
	}
	for _, st := range sts {
		if st.RunID == o.RunID && st.OccupiedSince.Equal(o.OccupiedSince) {
			return true, nil
		}
	}
	return false, nil
}
