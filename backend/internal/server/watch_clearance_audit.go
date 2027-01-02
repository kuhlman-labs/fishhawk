package server

// watch_clearance_audit.go projects advisory decisions and owns the single
// watch_clearance_answered row builder. The advisory path supplies an empty
// commit result. Only the dormant act path can report a committed hold.
//
// The row is seat-readable and withheld from run-bound readers
// (withholdDispatchHoldDetailFromRunBound in reads.go, V9). It is
// seat-readable because it carries only exact-account run ids, closed tokens
// and counts (ADR-151 D4): an overlap is {run_id, path_count}, never the
// shared paths, which other runs' agents authored (S8/U5, R6j). The scan
// supplies only a count for an untenanted peer of a tenanted subject (S4).

import (
	"slices"
	"sort"

	"github.com/google/uuid"
)

// CategoryWatchClearanceAnswered is the clearance's answer row on the
// subject's chain: what the clearance decided for one trigger and, when it
// acted, the committed hold or release. INTERNAL (no Notifier method, no
// activityCategories entry); WITHHELD from run-bound readers, readable by the
// watch seat and operators.
const CategoryWatchClearanceAnswered = "watch_clearance_answered"

// watchClearanceOverlapCount is one overlapping peer as the row carries it:
// the peer's run id and HOW MANY paths it shares, never which.
type watchClearanceOverlapCount struct {
	RunID     uuid.UUID `json:"run_id"`
	PathCount int       `json:"path_count"`
}

// watchClearanceAnsweredPayload is the watch_clearance_answered payload.
// Outcome is a notice outcome or, after a successful COMMIT, hold_set or
// hold_released. Evidence holds only closed evidence tokens. The slices are
// always present (an empty list, never null) so a reader can tell "none"
// from an older row shape.
type watchClearanceAnsweredPayload struct {
	RunID            uuid.UUID                    `json:"run_id"`
	Trigger          string                       `json:"trigger"`
	AmendmentID      string                       `json:"amendment_id,omitempty"`
	Outcome          string                       `json:"outcome"`
	Reason           string                       `json:"reason,omitempty"`
	Evidence         []string                     `json:"evidence"`
	CodeOverlaps     []watchClearanceOverlapCount `json:"code_overlaps"`
	DocsOnlyOverlaps []watchClearanceOverlapCount `json:"docs_only_overlaps"`
	LiveTargets      []uuid.UUID                  `json:"live_targets"`
	ExcludedTargets  []uuid.UUID                  `json:"excluded_targets"`
	StaleTargets     []uuid.UUID                  `json:"stale_targets"`
	UntenantedPeers  int                          `json:"untenanted_peers"`
	Overflow         int                          `json:"overflow"`
	ClearanceID      string                       `json:"clearance_id,omitempty"`
	HoldSequence     int64                        `json:"hold_sequence,omitempty"`
	OverlapKey       string                       `json:"overlap_key,omitempty"`
	SeatGeneration   int                          `json:"seat_generation"`
}

// watchClearanceEvidenceVocabulary is the closed evidence set the row admits.
var watchClearanceEvidenceVocabulary = map[string]struct{}{
	watchClearanceEvidenceCheckTimeout:       {},
	watchClearanceEvidenceHoldStateUnknown:   {},
	watchClearanceEvidencePlanAbsent:         {},
	watchClearanceEvidenceScopeReadFailed:    {},
	watchClearanceEvidenceScopeUnresolved:    {},
	watchClearanceEvidenceScanTruncated:      {},
	watchClearanceEvidenceRunListFailed:      {},
	watchClearanceEvidenceLineageUnresolved:  {},
	watchClearanceEvidenceLineageUnavailable: {},
	watchClearanceEvidenceAdmissionRefused:   {},
	watchClearanceEvidenceUntenantedPeer:     {},
	watchClearanceEvidenceTargetStateUnknown: {},
	watchClearanceEvidencePeerHoldUnreadable: {},
	watchClearanceEvidenceClearanceCapacity:  {},
	watchClearanceEvidenceLockUnavailable:    {},
	watchClearanceEvidenceLockLapsed:         {},
	watchClearanceEvidenceCommitFailed:       {},
}

// watchClearanceAdvisory projects a pre-lock decision before the locked hold
// fold. Copy only diagnostics. Neither a proposed act nor its authority,
// episode, reciprocity set or digest belongs in an advisory answer. Only the
// fold may introduce already_held or satisfied_hold_new_overlap.
func watchClearanceAdvisory(d watchClearanceDecision) watchClearanceDecision {
	out := watchClearanceDecision{
		Action:          watchClearanceActionNone,
		Outcome:         d.Outcome,
		Evidence:        watchClearanceClosedEvidence(d.Evidence),
		Targets:         d.Targets,
		StaleTargets:    d.StaleTargets,
		ExcludedTargets: d.ExcludedTargets,
		UntenantedPeers: d.UntenantedPeers,
		Overflow:        d.Overflow,
	}
	nonActing := d.Action == watchClearanceActionNone
	switch {
	case d.Outcome == watchClearanceOutcomeUnknown:
		out.Reason = watchClearanceUnknownReason(out.Evidence)
	case d.Outcome == watchClearanceOutcomeClearance && d.Reason == "" && (nonActing || d.Action == watchClearanceActionRelease):
		out.Reason = watchClearanceReasonNoCodeOverlap
	case d.Outcome == watchClearanceOutcomeStale && d.Reason == "" && nonActing:
		out.Reason = watchClearanceReasonTargetsStale
	case d.Outcome == watchClearanceOutcomeHoldWithheld && nonActing:
		switch d.Reason {
		case watchClearanceReasonUntenantedPeerOnly, watchClearanceReasonHotfixLineage, watchClearanceReasonSeatUnverifiable:
			out.Reason = d.Reason
		}
	case d.Outcome == watchClearanceOutcomeHoldRecommended && d.Action == watchClearanceActionHold && d.Reason == "":
		out.Reason = watchClearanceReasonAutomaticHoldsUnavailable
	case d.Outcome == watchClearanceOutcomeHoldRecommended && nonActing:
		switch d.Reason {
		case watchClearanceReasonNoGrant, watchClearanceReasonTargetOverflow, watchClearanceReasonReciprocalHold:
			out.Reason = d.Reason
		}
	}
	if out.Reason == "" {
		out.Outcome, out.Reason = watchClearanceOutcomeUnknown, watchClearanceEvidenceScopeUnresolved
	}
	return out
}

// Evidence is closed, sorted and unique. A count-only peer is a fact about
// the scan, never the reason a check failed.
func watchClearanceUnknownReason(evidence []string) string {
	for _, priority := range []string{watchClearanceEvidenceCheckTimeout, watchClearanceEvidenceHoldStateUnknown} {
		if slices.Contains(evidence, priority) {
			return priority
		}
	}
	for _, ev := range evidence {
		if ev != watchClearanceEvidenceUntenantedPeer {
			return ev
		}
	}
	return ""
}

// watchClearanceAnsweredFrom builds the row for subjectID from the pairs, the
// pre-lock decision and the commit result. It is the ONLY builder, and it
// enforces the row's two rules:
//   - no path string: a code or docs_only pair becomes {run_id, path_count};
//     Evidence keeps only closed evidence tokens, so a value outside the
//     vocabulary (a path, a free-text error) is dropped, not copied;
//   - no cross-partition id: a tenanted subject sees only a count of
//     untenanted peers. Two untenanted runs share a partition.
//
// The outcome, reason and clearance fields come from result when it carries
// an outcome (the commit ran, or short-circuited with the decision's answer),
// else from the decision. hold_set and hold_released therefore reach the row
// only from a commit result, which carries them only after a successful
// COMMIT (V7).
func watchClearanceAnsweredFrom(subjectID uuid.UUID, trigger, amendmentID string, seatGeneration int,
	pairs watchClearancePairs, decision watchClearanceDecision, result watchClearanceCommitResult,
) watchClearanceAnsweredPayload {
	out := watchClearanceAnsweredPayload{
		RunID:            subjectID,
		Trigger:          trigger,
		AmendmentID:      amendmentID,
		Outcome:          decision.Outcome,
		Reason:           decision.Reason,
		CodeOverlaps:     watchClearanceOverlapCounts(pairs.OfClass(watchClearancePairCode)),
		DocsOnlyOverlaps: watchClearanceOverlapCounts(pairs.OfClass(watchClearancePairDocsOnly)),
		LiveTargets:      watchClearanceSortedIDs(decision.Targets),
		ExcludedTargets:  watchClearanceSortedIDs(decision.ExcludedTargets),
		StaleTargets:     watchClearanceSortedIDs(decision.StaleTargets),
		UntenantedPeers:  max(pairs.UntenantedPeers, decision.UntenantedPeers),
		Overflow:         decision.Overflow,
		OverlapKey:       decision.OverlapKey,
		SeatGeneration:   seatGeneration,
	}
	if result.Outcome != "" {
		out.Outcome, out.Reason = result.Outcome, result.Reason
		out.ClearanceID, out.HoldSequence = result.ClearanceID, result.HoldSequence
	}
	out.Evidence = watchClearanceClosedEvidence(pairs.Evidence, decision.Evidence, result.Evidence)
	return out
}

// watchClearanceOverlapCounts maps pairs to {run_id, path_count}, dropping
// the paths.
func watchClearanceOverlapCounts(pairs []watchClearancePair) []watchClearanceOverlapCount {
	out := make([]watchClearanceOverlapCount, 0, len(pairs))
	for _, p := range pairs {
		out = append(out, watchClearanceOverlapCount{RunID: p.RunID, PathCount: len(p.Paths)})
	}
	return out
}

// watchClearanceSortedIDs returns a sorted, deduplicated copy of ids (never
// nil).
func watchClearanceSortedIDs(ids []uuid.UUID) []uuid.UUID {
	seen := make(map[uuid.UUID]struct{}, len(ids))
	out := make([]uuid.UUID, 0, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out
}

// watchClearanceClosedEvidence is the sorted, deduplicated union of the
// lists, keeping only tokens in watchClearanceEvidenceVocabulary (never nil).
func watchClearanceClosedEvidence(lists ...[]string) []string {
	seen := map[string]struct{}{}
	out := []string{}
	for _, list := range lists {
		for _, ev := range list {
			if _, ok := watchClearanceEvidenceVocabulary[ev]; !ok {
				continue
			}
			if _, ok := seen[ev]; ok {
				continue
			}
			seen[ev] = struct{}{}
			out = append(out, ev)
		}
	}
	sort.Strings(out)
	return out
}
