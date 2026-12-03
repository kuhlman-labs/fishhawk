package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pglock"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// Inline merge_run base ownership (ADR-152 D1-D2, #4832; docs/merge.md §
// "Base ownership"). Inside the run's merge-intent lock the inline path reads
// who owns the PR's base BEFORE any write (inlineBasePreCheck): an owned base
// enqueues the level run at the tail with merge intent (enqueueOnOwnedBase)
// instead of merging; a free base continues to the base-bound claim, which is
// the atomic backstop (claimInlineMergeDispatch).

// mergeCodeQueueOwnsBase is the 409 for an inline merge another run's queue
// entry, landing reservation or merge dispatch owns the base of.
const mergeCodeQueueOwnsBase = "merge_queue_owns_base"

// mergeCodeOccupancyUncertain is the 409 for a claim the run's own UNCERTAIN
// occupancy refuses (mergequeue.ErrOccupancyBaseMismatch): an earlier
// dispatch of this run has an unknown outcome on another base (or the claim
// is base-less), and that occupancy never moves.
const mergeCodeOccupancyUncertain = "merge_occupancy_uncertain"

// mergeBaseEndSourceInlineMerge is the merge_base_occupancy_ended source of an
// inline merge_run ending: a synchronous pinned merge, or an observed merge.
const mergeBaseEndSourceInlineMerge = "merge_run"

// testHookInlineAfterBasePreCheck is a TEST-ONLY seam, nil in production: it
// runs inside the merge-intent lock right after a pre-check that found the
// base free, before every write. Tests set it and reset it with t.Cleanup; a
// test that sets it must not run in parallel.
var testHookInlineAfterBasePreCheck func(runID uuid.UUID)

// inlinePreCheckBase is the base the pre-check reads: the gate's base, or ""
// for an ungated admit whose repo parses (read across every base, refusing
// only). applies=false skips the pre-check: the merged-PR admit (nothing is
// dispatched) and an ungated admit whose repo does not parse.
func inlinePreCheckBase(runRow *run.Run, gate mergeCandidateGateResult) (base string, applies bool) {
	if gate.prBaseRef != "" {
		return gate.prBaseRef, true
	}
	if gate.prMerged {
		return "", false
	}
	if _, err := parseRepoOwnerName(runRow.Repo); err != nil {
		return "", false
	}
	return "", true
}

// inlineBasePreCheck is the inline merge_run's READ-ONLY base pre-check. It
// returns handled=true when it wrote the response: 503 merge_queue_unreadable
// on a read error (nothing recorded, no forge call, P5), 409
// merge_queue_owns_base with base_unknown on an owned unresolved base, or the
// owned-base enqueue. A store without the capability skips it.
func (s *Server) inlineBasePreCheck(w http.ResponseWriter, r *http.Request, runRow *run.Run, prURL, verdict, subject string,
	gate mergeCandidateGateResult, preCommit func() bool) bool {
	bo, ok := s.cfg.MergeQueue.(mergequeue.BaseOwnershipStore)
	if !ok {
		return false
	}
	base, applies := inlinePreCheckBase(runRow, gate)
	if !applies {
		return false
	}
	runID := runRow.ID
	snap, err := bo.BaseOwnership(r.Context(), mergequeue.OwnershipRequest{RunID: runID, BaseRef: base})
	if err != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn, "merge: base ownership unreadable; refusing (fail closed)",
			slog.String("run_id", runID.String()), slog.String("base_ref", base), slog.String("error", err.Error()))
		s.writeError(w, r, http.StatusServiceUnavailable, "merge_queue_unreadable",
			"the merge queue could not be read, so whether another run owns this pull request's base is unknown (ADR-152 D1); nothing was recorded and nothing merged. Re-invoke the merge to retry.",
			map[string]any{"run_id": runID.String(), "pr_url": prURL, "retryable": true})
		return true
	}
	if !snap.Owned() {
		if testHookInlineAfterBasePreCheck != nil {
			testHookInlineAfterBasePreCheck(runID)
		}
		return false
	}
	if base == "" {
		s.writeMergeQueueOwnsBase(w, r, runID, prURL, snap,
			"the merge-candidate gate could not resolve this pull request's base, and another run owns a base of "+snap.Repo+
				" (ADR-152 D1), so the inline merge is refused. Nothing was recorded and nothing merged; re-invoke once fishhawk_get_merge_queue shows the line empty.",
			map[string]any{"base_unknown": true})
		return true
	}
	s.enqueueOnOwnedBase(w, r, runRow, prURL, verdict, subject, gate, snap, preCommit)
	return true
}

// enqueueOnOwnedBase joins an owned base's line at the tail with merge intent,
// under the merge-intent lock the inline path already holds (no nested lock).
// The entry is anchored at gate.HeadSHA, the head the gate admitted. An
// approval-only ineligibility enqueues YIELDED, as the enqueue arm does; any
// other ineligibility answers 409 merge_queue_owns_base with the reasons and
// records nothing. Only merge_queue_entered (and merge_overlap_overridden via
// preCommit) is recorded: no verdict, no merge_queue_authorized, no claim, no
// republish and no forge call.
func (s *Server) enqueueOnOwnedBase(w http.ResponseWriter, r *http.Request, runRow *run.Run, prURL, verdict, subject string,
	gate mergeCandidateGateResult, snap mergequeue.OwnershipSnapshot, preCommit func() bool) {
	ctx := r.Context()
	qgate := gate
	qgate.Code, qgate.prHeadSHA, qgate.prBaseRef = mergeCodeQueueOwnsBase, gate.HeadSHA, snap.BaseRef
	elig := s.mergeQueueEligibility(ctx, runRow, qgate.prHeadSHA)
	var yield *mergeQueueYield
	if !elig.Eligible {
		y, ok := s.mergeRunApprovalYield(elig)
		if !ok {
			s.writeMergeQueueOwnsBase(w, r, runRow.ID, prURL, snap,
				fmt.Sprintf("another run owns the base %s (ADR-152 D1), and this run is not merge-queue eligible (%s), so it was neither merged nor queued. Nothing was recorded; resolve the reasons, then re-invoke the merge.",
					snap.BaseRef, strings.Join(elig.codes(), ", ")),
				map[string]any{"merge_queue_ineligible": elig.codes()})
			return
		}
		yield = &y
	}
	res, handled := s.recordMergeQueueIntent(w, r, runRow, prURL, verdict, subject, qgate, yield, preCommit)
	if res == nil {
		if !handled {
			s.writeError(w, r, http.StatusServiceUnavailable, "merge_queue_unreadable",
				"another run owns this pull request's base, but the run's queue entry could not be read, so the run was NOT queued; nothing was recorded and nothing merged. Re-invoke the merge to retry.",
				map[string]any{"run_id": runRow.ID.String(), "pr_url": prURL, "retryable": true})
		}
		return
	}
	s.pumpMergeCandidateQueueDetached(pglock.Detach(ctx), res.status.Entry.Base())
	if res.marked {
		s.reprobeMergeQueueYieldDetached(ctx, runRow.ID, true)
	}
	s.writeMergeRunQueued(w, r, runRow.ID, prURL, qgate, res, &snap)
}

// baseOwnedWhy names why admission waits on an owned base, in Owned()'s order.
func baseOwnedWhy(snap mergequeue.OwnershipSnapshot, holder string) string {
	switch {
	case snap.MergeWindowInEffect != nil:
		return "until operator merge window " + snap.MergeWindowInEffect.String() + " on the base closes (ADR-156 D5)"
	case len(snap.OtherLive) > 0:
		return "behind the live holder, " + holder
	case len(snap.OtherReservations) > 0:
		return "until an unresolved landing reservation on the base resolves"
	case len(snap.OtherOccupancies) > 0:
		return "until another run's merge dispatch on this base is observed merged or closed"
	}
	return "behind the held line"
}

// baseOwnedMessage is the 202 message of a base_owned enqueue (non-yielded).
func (s *Server) baseOwnedMessage(st mergequeue.Status, why string) string {
	tail := "Admission is automatic; the queue advances the branch, re-anchors and starts its pass. Watch it with fishhawk_get_merge_queue or fishhawk_get_run_status, then re-invoke the merge once the pass is green. Nothing merged yet; no merge verdict was recorded."
	if s.headPinnedMerger() != nil {
		tail = "Admission is automatic; your merge intent persists until the entry settles, and the queue merges the run pinned to the verified head on its green pass (ADR-093 D3), so you do not re-invoke the merge. Watch it with fishhawk_get_merge_queue or fishhawk_get_run_status. Nothing merged yet; no merge verdict was recorded."
	}
	return fmt.Sprintf("the base %s is owned (ADR-152 D1 as amended by A2: by another run, or by this run's own queue entry carrying no merge intent), so this level run was queued at position %d with your merge intent instead of merging inline; admission waits %s. %s",
		st.Entry.BaseRef, st.Position, why, tail)
}

// writeMergeQueueOwnsBase renders 409 merge_queue_owns_base. The owners'
// run ids are shown only to a caller that may read cross-run detail
// (overlapDetailsVisible, read:audit); any other caller gets counts,
// details_withheld and required_scope.
func (s *Server) writeMergeQueueOwnsBase(w http.ResponseWriter, r *http.Request, runID uuid.UUID, prURL string,
	snap mergequeue.OwnershipSnapshot, msg string, extra map[string]any) {
	d := map[string]any{
		"run_id": runID.String(), "pr_url": prURL, "base_ref": snap.BaseRef, "next_step": "fishhawk_get_merge_queue",
		"live_count": len(snap.OtherLive), "held_count": len(snap.OtherHeld),
		"occupancy_count": len(snap.OtherOccupancies), "reservation_count": len(snap.OtherReservations),
	}
	if overlapDetailsVisible(IdentityFrom(r.Context())) {
		d["live_run_ids"], d["held_run_ids"] = uuidStrings(snap.OtherLive), uuidStrings(snap.OtherHeld)
		d["occupying_run_ids"], d["reservation_run_ids"] = uuidStrings(snap.OtherOccupancies), uuidStrings(snap.OtherReservations)
	} else {
		d["details_withheld"], d["required_scope"] = true, scopeGateViewRead
	}
	for k, v := range extra {
		d[k] = v
	}
	s.cfg.Logger.LogAttrs(r.Context(), slog.LevelInfo, "merge: another run owns the base; inline merge refused",
		slog.String("run_id", runID.String()), slog.String("base_ref", snap.BaseRef))
	s.writeError(w, r, http.StatusConflict, mergeCodeQueueOwnsBase, msg, d)
}

func uuidStrings(ids []uuid.UUID) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, id.String())
	}
	return out
}

// inlineBaseClaim is claimInlineMergeDispatch's claim: through the base-bound
// capability, bound to the pre-check's base and refusing an owned base
// (*mergequeue.BaseOwnedError, nothing written); else the legacy claim.
func (s *Server) inlineBaseClaim(ctx context.Context, runRow *run.Run, gate mergeCandidateGateResult, head string) (mergequeue.DispatchClaim, error) {
	bo, ok := s.cfg.MergeQueue.(mergequeue.BaseOwnershipStore)
	if !ok {
		return s.cfg.MergeQueue.ClaimMergeDispatch(ctx, runRow.ID, mergequeue.DispatchPathInline, head)
	}
	base, applies := inlinePreCheckBase(runRow, gate)
	return bo.ClaimMergeDispatchAt(ctx, mergequeue.ClaimRequest{RunID: runRow.ID, Path: mergequeue.DispatchPathInline,
		HeadSHA: head, BaseRef: base, RequireBaseFree: applies})
}

// writeInlineBackstopRefusal renders the base-bound claim's refusal: another
// run took the base between the pre-check and the claim. The republish
// follows the claim, so nothing was written to the forge.
func (s *Server) writeInlineBackstopRefusal(w http.ResponseWriter, r *http.Request, runID uuid.UUID, prURL string,
	verdictSequence int64, owned *mergequeue.BaseOwnedError) {
	extra := map[string]any{"backstop": true, "retryable": true, "verdict_sequence": verdictSequence}
	next := "Re-invoke the merge: it then joins the line behind that run."
	if owned.Snapshot.BaseRef == "" {
		extra["base_unknown"] = true
		next = "The merge-candidate gate could not resolve this pull request's base, so a re-invoke does not join a line: it is refused while any base of " +
			owned.Snapshot.Repo + " is owned. Re-invoke once fishhawk_get_merge_queue shows the line empty."
	}
	s.writeMergeQueueOwnsBase(w, r, runID, prURL, owned.Snapshot,
		"another run took this pull request's base between the ownership pre-check and the merge-dispatch claim (ADR-152 D1 backstop), so nothing was claimed and nothing was written to the forge. "+next,
		extra)
}

// writeOccupancyBaseMismatch renders 409 merge_occupancy_uncertain: the
// claim was refused (nothing claimed, nothing written to the forge) because
// the run's own uncertain occupancy stands on another base. A re-invoke is
// refused the same way until the run's pull request is observed merged or
// closed, so it is NOT retryable; the message names the occupied base and
// the remedy. The base is the caller's own run's, so nothing is withheld.
func (s *Server) writeOccupancyBaseMismatch(w http.ResponseWriter, r *http.Request, runID uuid.UUID, prURL string,
	verdictSequence int64, err error) {
	d := map[string]any{"run_id": runID.String(), "pr_url": prURL, "verdict_sequence": verdictSequence,
		"retryable": false, "next_step": "fishhawk_get_run_status"}
	at := "a base the server could not read back"
	var mm *mergequeue.OccupancyBaseMismatchError
	if errors.As(err, &mm) {
		if mm.Occupied != nil {
			d["occupied_repo"], d["occupied_base_ref"] = mm.Occupied.Repo, mm.Occupied.BaseRef
			at = mm.Occupied.Repo + " " + mm.Occupied.BaseRef
		}
		d["claim_base_ref"] = mm.ClaimBaseRef
	}
	s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn, "merge: the run's uncertain base occupancy refused the claim; nothing dispatched",
		slog.String("run_id", runID.String()), slog.String("error", err.Error()))
	s.writeError(w, r, http.StatusConflict, mergeCodeOccupancyUncertain,
		"an earlier merge dispatch of this run has an UNCERTAIN outcome, so the run's base occupancy stands on "+at+
			" (ADR-152 D2) and never moves to another base, so this merge was not claimed and nothing was written to the forge. A re-invoke is refused the same way: the occupancy ends only when the run's pull request is observed merged or closed (the webhook or the pump self-heal). Merge or close the pull request, or point it back at "+at+", then re-invoke.",
		d)
}

// releaseInlineClaimAfterRefusal releases the claim an inline merge_run took
// before a resumable readiness refusal, and ends its first-dispatch occupancy
// (released, only if certain). Both run on context.WithoutCancel bounded by
// mergeDispatchRecordTimeout, so a cancelled request still releases (P5). A
// failed release falls back to MarkMergeDispatchFailed. No
// merge_dispatch_settled row is written: nothing was dispatched.
func (s *Server) releaseInlineClaimAfterRefusal(ctx context.Context, claim mergequeue.DispatchClaim, cause error) {
	wctx, cancel := context.WithTimeout(pglock.Detach(ctx), mergeDispatchRecordTimeout)
	defer cancel()
	ledger := mergeQueueDispatchLedger{s.cfg.MergeQueue}
	if err := ledger.ReleaseMergeDispatch(wctx, claim); err != nil {
		s.cfg.Logger.LogAttrs(wctx, slog.LevelWarn,
			"merge: releasing the inline claim after a readiness refusal did not land; marking it dispatch_failed instead",
			slog.String("run_id", claim.RunID.String()), slog.String("error", err.Error()))
		if merr := ledger.MarkMergeDispatchFailed(wctx, claim.RunID, cause.Error()); merr != nil {
			s.cfg.Logger.LogAttrs(wctx, slog.LevelError,
				"merge: marking the inline claim dispatch_failed did not land; the claim stands as dispatched",
				slog.String("run_id", claim.RunID.String()), slog.String("error", merr.Error()))
		}
		return
	}
	s.endMergeBaseOccupancy(wctx, claim.RunID, mergequeue.EndReasonReleased, mergeBaseEndSourceTypedRelease, true)
}

// endInlineOccupancyOnMerged ends the run's occupancy in-lock on an observed
// or synchronous merge (pr_merged); a run with no occupancy is a no-op. The
// ender runs detached from the lock fn (context.WithoutCancel, bounded).
func (s *Server) endInlineOccupancyOnMerged(ctx context.Context, runID uuid.UUID) {
	s.endMergeBaseOccupancy(pglock.Detach(ctx), runID, mergequeue.EndReasonPRMerged, mergeBaseEndSourceInlineMerge, false)
}

// isBaseOwnedRefusal reports err as the backstop's *BaseOwnedError.
func isBaseOwnedRefusal(err error) (*mergequeue.BaseOwnedError, bool) {
	var owned *mergequeue.BaseOwnedError
	return owned, errors.As(err, &owned)
}
