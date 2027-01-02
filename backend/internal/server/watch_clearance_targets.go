package server

// watchClearanceDecide reads through the pool. Advisory events project this
// decision without executing it. The dormant locked commit rechecks
// reciprocity on its own transaction through watchClearanceReciprocal.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// Missing stores and unverified links are unreadable, never empty chains.
var errWatchClearanceReadUnavailable = errors.New("watch clearance: run or chain unavailable")

// watchClearancePRState is a target's PR state as overlapPREvidence reads it.
// It is a variable only so a test can stub the PR evidence apart from the
// until_merged resolver, which reads the same merge rows (W4, rule 7).
var watchClearancePRState = func(ctx context.Context, s *Server, r *run.Run) string {
	return s.overlapPREvidence(ctx, r).state
}

// watchClearanceDecide is the pre-lock decision for subject, given its pairs
// (Server.watchClearancePairs). It reads only through the pool.
//
// Precedence (X4), highest first; the first that applies is the answer:
//
//  1. unknown: an unknown pair, an unreadable target state (a mapping read, a
//     PR evidence read or an until_merged resolver error), or, on the hold
//     path, an unknown admission answer or an unreadable hold chain. Unknown
//     NEVER releases and never holds.
//  2. clearance_stale: every code target is stale (merged or unable to merge)
//     and no untenanted peer is counted. No hold and NO release: the
//     episode's own until_merged condition releases a merged target.
//  3. hold-family (a live code target remains, or only untenanted peers
//     overlap) or release (a clear verdict while the subject's active episode
//     is a releasable clearance episode). The two never co-occur: release
//     needs a clear verdict, hold a live overlap.
//  4. clearance: no live code overlap (docs_only pairs and excluded targets do
//     not hold).
//
// The hold path, in order: more than untilMergedMaxTargets live targets is
// hold_recommended/target_overflow; a seat without hold_dispatch is
// hold_recommended/no_grant and admitWatchSet is NEVER called (X1: such a
// seat has no delay threshold, so admitWatchSet would answer
// seat_unverifiable; on a hotfix or unresolved lineage the recommendation
// still applies and no hold is possible); otherwise admitWatchSet with
// until_merged set, mapped fail closed by watchClearanceAdmissionOutcome;
// then the reciprocity set's chains (unreadable is unknown, a reciprocal
// episode is hold_recommended/reciprocal_hold_present); else action hold
// with the stamped setter. Overflow and no_grant are recommendations because
// no hold is possible, so the hold-feasibility reads after them are skipped.
func (s *Server) watchClearanceDecide(ctx context.Context, seat watchseat.Seat, subject *run.Run, pairs watchClearancePairs) watchClearanceDecision {
	d := watchClearanceDecision{Action: watchClearanceActionNone, UntenantedPeers: pairs.UntenantedPeers}
	evidence := append([]string(nil), pairs.Evidence...)
	answer := func(outcome, reason string, extra ...string) watchClearanceDecision {
		d.Outcome, d.Reason = outcome, reason
		d.Evidence = watchClearanceEvidenceSet(append(evidence, extra...))
		return d
	}
	if pairs.Unknown() {
		return answer(watchClearanceOutcomeUnknown, "")
	}

	// (a) Targets: map each code peer to its top decomposition parent,
	// dedupe, move merged or closed targets to stale, then resolve the rest.
	peerTarget := map[uuid.UUID]uuid.UUID{}
	targetRows := map[uuid.UUID]*run.Run{}
	for _, pair := range pairs.OfClass(watchClearancePairCode) {
		target, err := s.watchClearanceTopParent(ctx, subject, pair.RunID)
		if err != nil {
			return answer(watchClearanceOutcomeUnknown, "", watchClearanceEvidenceTargetStateUnknown)
		}
		peerTarget[pair.RunID] = target.ID
		targetRows[target.ID] = target
	}
	stale := map[uuid.UUID]bool{}
	var refs []untilMergedRef
	for _, id := range watchClearanceSortedKeys(targetRows) {
		switch watchClearancePRState(ctx, s, targetRows[id]) {
		case overlapPRStateMerged, overlapPRStateClosed:
			stale[id] = true
		case overlapPRStateUnknown:
			return answer(watchClearanceOutcomeUnknown, "", watchClearanceEvidenceTargetStateUnknown)
		default:
			refs = append(refs, untilMergedRef{norm: id.String(), runID: id})
		}
	}
	live := map[uuid.UUID]bool{}
	excluded := map[uuid.UUID]bool{}
	if len(refs) > 0 {
		if s.cfg.RunRepo == nil || s.cfg.AuditRepo == nil {
			return answer(watchClearanceOutcomeUnknown, "", watchClearanceEvidenceTargetStateUnknown)
		}
		// Resolve the exact rows whose PR state we checked. Confine the
		// resolver's additional lineage reads to the same partition too.
		cfg := s.cfg
		cfg.RunRepo = watchClearanceRunReads{Repository: cfg.RunRepo, subject: subject, targets: targetRows}
		resolver := &Server{cfg: cfg}
		targets, refusals, err := resolver.resolveUntilMergedTargets(ctx, subject, refs)
		if err != nil {
			return answer(watchClearanceOutcomeUnknown, "", watchClearanceEvidenceTargetStateUnknown)
		}
		refused := map[uuid.UUID]bool{}
		for _, r := range refusals {
			id, err := uuid.Parse(r.Ref)
			if err != nil {
				return answer(watchClearanceOutcomeUnknown, "", watchClearanceEvidenceTargetStateUnknown)
			}
			refused[id] = true
			// W4: merged and unsatisfiable targets are stale FIRST; only the
			// other refusals exclude.
			switch r.Reason {
			case untilMergedRefuseAlreadyMerged, untilMergedRefuseCannotMerge:
				stale[id] = true
			default:
				excluded[id] = true
			}
		}
		for _, t := range targets {
			id, err := uuid.Parse(t.RunID)
			if err != nil {
				return answer(watchClearanceOutcomeUnknown, "", watchClearanceEvidenceTargetStateUnknown)
			}
			if !refused[id] && !stale[id] {
				live[id] = true
			}
		}
	}
	d.StaleTargets = watchClearanceSortedSet(stale)
	d.ExcludedTargets = watchClearanceSortedSet(excluded)
	liveTargets := watchClearanceSortedSet(live)

	// (b) No live target. A counted untenanted peer is checked first: with
	// one, the stale targets are not all of the overlap (precedence 2).
	if len(liveTargets) == 0 {
		switch {
		case pairs.UntenantedPeers > 0:
			return answer(watchClearanceOutcomeHoldWithheld, watchClearanceReasonUntenantedPeerOnly)
		case len(d.StaleTargets) > 0:
			return answer(watchClearanceOutcomeStale, "")
		}
		// (e) A clear verdict releases the subject's own clearance episode.
		chain, err := s.watchClearanceReadChain(ctx, subject.ID)
		if err != nil {
			return answer(watchClearanceOutcomeUnknown, "", watchClearanceEvidencePeerHoldUnreadable)
		}
		if ep := chain.active(s.nowFunc()); ep != nil {
			var marker watchClearanceHoldMarker
			_ = decodeHoldPayload(ep, &marker)
			if clearanceEpisodeReleasable(seat, setterOf(ep), marker) {
				d.Action = watchClearanceActionRelease
				d.EpisodeSetSequence = ep.Sequence
				d.EpisodeClearanceID = marker.ClearanceID
			}
		}
		return answer(watchClearanceOutcomeClearance, "")
	}

	// (c) The hold path.
	if len(liveTargets) > untilMergedMaxTargets {
		d.Overflow = len(liveTargets) - untilMergedMaxTargets
		liveTargets = liveTargets[:untilMergedMaxTargets]
	}
	d.Targets = liveTargets
	d.OverlapKey = watchClearanceOverlapKey(d.Targets)
	if d.Overflow > 0 {
		return answer(watchClearanceOutcomeHoldRecommended, watchClearanceReasonTargetOverflow)
	}
	// X1: the grant is checked FIRST; a grant-less seat never reaches
	// admitWatchSet.
	if !seat.Holds(watchseat.GrantHoldDispatch) {
		return answer(watchClearanceOutcomeHoldRecommended, watchClearanceReasonNoGrant)
	}
	act := dispatchHoldAct{Action: runDispatchHoldActionSet, Reason: watchClearanceHoldReason}
	for _, id := range d.Targets {
		act.UntilMerged = append(act.UntilMerged, untilMergedRef{norm: id.String(), runID: id})
	}
	setter, refusal := s.admitWatchSet(ctx, seat, subject, act)
	if refusal != nil {
		outcome, reason, ev := watchClearanceAdmissionOutcome(refusal)
		if ev != "" {
			return answer(outcome, reason, ev)
		}
		return answer(outcome, reason)
	}
	d.Setter = &setter

	// (d) Reciprocity (V5).
	self, err := s.watchClearanceSelfIDs(ctx, subject)
	if err != nil {
		return answer(watchClearanceOutcomeUnknown, "", watchClearanceEvidencePeerHoldUnreadable)
	}
	livePeers := map[uuid.UUID]bool{}
	for peer, target := range peerTarget {
		if live[target] {
			livePeers[peer] = true
		}
	}
	set, err := s.watchClearanceReciprocitySet(ctx, subject, watchClearanceSortedSet(livePeers), d.Targets)
	if err != nil {
		return answer(watchClearanceOutcomeUnknown, "", watchClearanceEvidencePeerHoldUnreadable)
	}
	d.Reciprocity = set
	now := s.nowFunc()
	for _, id := range set {
		chain, err := s.watchClearanceReadChain(ctx, id)
		if err != nil {
			return answer(watchClearanceOutcomeUnknown, "", watchClearanceEvidencePeerHoldUnreadable)
		}
		if watchClearanceReciprocal(chain, self, now) {
			return answer(watchClearanceOutcomeHoldRecommended, watchClearanceReasonReciprocalHold)
		}
	}
	d.Action = watchClearanceActionHold
	return answer(watchClearanceOutcomeHoldRecommended, "")
}

// watchClearanceAdmissionOutcome maps an admitWatchSet refusal fail closed
// (V2, L2): a hotfix lineage or an unverifiable seat withholds the hold; an
// unresolved or unavailable lineage is unknown; every other code, including
// a missing release condition or evidence and any code added later, is
// unknown/admission_refused. Nothing maps to a clearance.
func watchClearanceAdmissionOutcome(refusal *watchHoldRefusal) (outcome, reason, evidence string) {
	code := ""
	if refusal != nil {
		code = refusal.Code
	}
	switch code {
	case watchHoldCodeHotfixItem:
		return watchClearanceOutcomeHoldWithheld, watchClearanceReasonHotfixLineage, ""
	case watchHoldCodeSeatUnverifiable:
		return watchClearanceOutcomeHoldWithheld, watchClearanceReasonSeatUnverifiable, ""
	case watchHoldCodeLineageUnresolved:
		return watchClearanceOutcomeUnknown, "", watchClearanceEvidenceLineageUnresolved
	case watchHoldCodeLineageUnavailable:
		return watchClearanceOutcomeUnknown, "", watchClearanceEvidenceLineageUnavailable
	default:
		return watchClearanceOutcomeUnknown, "", watchClearanceEvidenceAdmissionRefused
	}
}

// watchClearanceReciprocal reports whether chain's episode active at now is
// held until_merged on a run in self (the subject or one of its ancestors):
// a hold on the subject would then wait on a run that waits on the subject.
// It is pure, so the locked commit applies it to chains read on its own
// transaction. A malformed set payload names nothing.
func watchClearanceReciprocal(chain runDispatchChain, self map[uuid.UUID]struct{}, now time.Time) bool {
	ep := chain.active(now)
	if ep == nil {
		return false
	}
	var p runDispatchHoldAuditPayload
	if !decodeHoldPayload(ep, &p) {
		return false
	}
	for _, t := range p.UntilMerged {
		id, err := uuid.Parse(t.RunID)
		if err != nil {
			continue
		}
		if _, ok := self[id]; ok {
			return true
		}
	}
	return false
}

// watchClearanceRunReads checks every requested id against its origin before
// a PR, hold or next link can be read. Only the merge resolver gets a map of
// already admitted target rows, keyed by the exact ids used for its refs.
type watchClearanceRunReads struct {
	run.Repository
	subject *run.Run
	targets map[uuid.UUID]*run.Run
}

func (r watchClearanceRunReads) GetRun(ctx context.Context, id uuid.UUID) (*run.Run, error) {
	if target := r.targets[id]; target != nil {
		return target, nil
	}
	if r.Repository == nil || id == uuid.Nil {
		return nil, errWatchClearanceReadUnavailable
	}
	row, err := r.Repository.GetRun(ctx, id)
	if err != nil {
		return nil, err
	}
	if row == nil || row.ID != id || !untilMergedSameScope(r.subject, row) {
		return nil, errWatchClearanceReadUnavailable
	}
	return row, nil
}

// watchClearanceSelfIDs is the subject and its ancestors (runParentID links,
// at most retryPlanChainDepth hops): the ids a reciprocal until_merged names.
// A missing or out-of-partition link makes reciprocity unknown.
func (s *Server) watchClearanceSelfIDs(ctx context.Context, subject *run.Run) (map[uuid.UUID]struct{}, error) {
	out := map[uuid.UUID]struct{}{subject.ID: {}}
	reads := watchClearanceRunReads{Repository: s.cfg.RunRepo, subject: subject}
	ancestors, err := reads.watchClearanceAncestors(ctx, subject)
	if err != nil {
		return nil, err
	}
	for _, id := range ancestors {
		out[id] = struct{}{}
	}
	return out, nil
}

// watchClearanceReciprocitySet is the run set whose hold chains are checked
// for a reciprocal hold (V5): each live code peer, each peer's ancestors
// (which include a decomposition child's parents) and each mapped target,
// sorted and deduplicated.
func (s *Server) watchClearanceReciprocitySet(ctx context.Context, subject *run.Run, peers, targets []uuid.UUID) ([]uuid.UUID, error) {
	reads := watchClearanceRunReads{Repository: s.cfg.RunRepo, subject: subject}
	set := map[uuid.UUID]bool{}
	for _, id := range targets {
		set[id] = true
	}
	for _, id := range peers {
		set[id] = true
		peer, err := reads.GetRun(ctx, id)
		if err != nil {
			return nil, err
		}
		ancestors, err := reads.watchClearanceAncestors(ctx, peer)
		if err != nil {
			return nil, err
		}
		for _, a := range ancestors {
			set[a] = true
		}
	}
	return watchClearanceSortedSet(set), nil
}

// watchClearanceAncestors walks r's runParentID links up to
// retryPlanChainDepth hops. Only admitted ancestors can enter the hold set.
func (reads watchClearanceRunReads) watchClearanceAncestors(ctx context.Context, r *run.Run) ([]uuid.UUID, error) {
	var out []uuid.UUID
	cur := r
	for hops := 0; hops < retryPlanChainDepth; hops++ {
		parent := runParentID(cur)
		if parent == nil {
			return out, nil
		}
		next, err := reads.GetRun(ctx, *parent)
		if err != nil {
			return nil, err
		}
		out = append(out, next.ID)
		cur = next
	}
	if runParentID(cur) != nil {
		return nil, errors.New("watch clearance: reciprocity walk exceeds its bound")
	}
	return out, nil
}

// watchClearanceTopParent maps a code peer to the run whose PR carries its
// merge: the peer itself, or its topmost DecomposedFrom parent (R4). A walk
// past retryPlanChainDepth hops, a missing parent or a read error is an
// error: the target cannot be named.
func (s *Server) watchClearanceTopParent(ctx context.Context, subject *run.Run, peerID uuid.UUID) (*run.Run, error) {
	reads := watchClearanceRunReads{Repository: s.cfg.RunRepo, subject: subject}
	cur, err := reads.GetRun(ctx, peerID)
	if err != nil {
		return nil, err
	}
	for hops := 0; cur.DecomposedFrom != nil; hops++ {
		if hops >= retryPlanChainDepth {
			return nil, errors.New("watch clearance: decomposition walk exceeds its bound")
		}
		if cur, err = reads.GetRun(ctx, *cur.DecomposedFrom); err != nil {
			return nil, err
		}
	}
	return cur, nil
}

// watchClearanceReadChain reads runID's hold chain through the pool's audit
// repository; a nil repository is an unreadable chain.
func (s *Server) watchClearanceReadChain(ctx context.Context, runID uuid.UUID) (runDispatchChain, error) {
	if s.cfg.AuditRepo == nil {
		return runDispatchChain{}, errWatchClearanceReadUnavailable
	}
	return readRunDispatchChain(ctx, s.cfg.AuditRepo, runID)
}

// watchClearanceOverlapKey hashes the sorted target ids. It is a row
// diagnostic only: freshness after a human clear is watchResetGuard's (V3),
// so the key ignores the reason, the evidence and every count.
func watchClearanceOverlapKey(targets []uuid.UUID) string {
	if len(targets) == 0 {
		return ""
	}
	ids := make([]string, 0, len(targets))
	for _, id := range targets {
		ids = append(ids, id.String())
	}
	sort.Strings(ids)
	sum := sha256.Sum256([]byte("fishhawk:watch-clearance-overlap:" + strings.Join(ids, "\n")))
	return hex.EncodeToString(sum[:16])
}

// watchClearanceEvidenceSet sorts and deduplicates evidence; nil when empty.
func watchClearanceEvidenceSet(evidence []string) []string {
	seen := map[string]struct{}{}
	var out []string
	for _, ev := range evidence {
		if _, ok := seen[ev]; ok || ev == "" {
			continue
		}
		seen[ev] = struct{}{}
		out = append(out, ev)
	}
	sort.Strings(out)
	return out
}

// watchClearanceSortedSet returns the members of set whose value is true,
// sorted by their string form; nil when none.
func watchClearanceSortedSet(set map[uuid.UUID]bool) []uuid.UUID {
	var out []uuid.UUID
	for id, ok := range set {
		if ok {
			out = append(out, id)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out
}

// watchClearanceSortedKeys returns the keys of m sorted by their string form.
func watchClearanceSortedKeys(m map[uuid.UUID]*run.Run) []uuid.UUID {
	out := make([]uuid.UUID, 0, len(m))
	for id := range m {
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out
}
