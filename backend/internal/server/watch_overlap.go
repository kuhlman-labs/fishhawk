package server

// watch_overlap.go is the watch clearance's shared vocabulary and its
// cross-campaign overlap pairs (E5717.1 / #6036, phase 1 of the #5717 split,
// slice 0). Advisory checks share the decision core with the dormant acts.
//
//   - The closed vocabularies (pair class, evidence, notice and row outcome,
//     reason, trigger, initiated_by, the fixed hold and release reasons, the
//     grant-less release authority kind) are the wire values every later
//     slice and the watch_clearance_answered row use.
//   - The shared types (watchClearancePair(s), watchClearanceHoldMarker,
//     watchClearanceDecision, watchClearanceCommitResult) live here so every
//     slice consumes them from one place (W1).
//   - watchClearanceCampaignKey groups runs by the nearest campaign (or the
//     lineage root) through resolveCampaignAncestry DIRECTLY, never through
//     watchHoldLineage, so a hotfix peer in the subject's own campaign is a
//     same-campaign peer, not an unknown one (L2).
//   - Server.watchClearancePairs classifies every OTHER live run of the
//     subject's repository and tenant outside its campaign as a code,
//     docs_only or unknown pair. A failed read is ALWAYS an unknown entry,
//     never "no overlap". An untenanted peer of a tenanted subject is only
//     counted; its id and paths never leave the function (S4).
//   - clearanceEpisodeReleasable says whether a seat may release an episode as
//     a clearance (V6).

import (
	"context"
	"errors"
	"sort"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// Pair classes (closed). docs_only uses the merge guard's
// mergeOverlapPathsDocsOnly predicate, read only.
const (
	watchClearancePairCode     = "code"
	watchClearancePairDocsOnly = "docs_only"
	watchClearancePairUnknown  = "unknown"
)

// Evidence (closed). Each names why an answer is not a plain clearance or
// hold; every value that comes from a failed or truncated read makes the
// answer unknown, never a clearance.
const (
	watchClearanceEvidenceCheckTimeout       = "check_timeout"
	watchClearanceEvidenceHoldStateUnknown   = "hold_state_unknown"
	watchClearanceEvidencePlanAbsent         = "plan_absent"
	watchClearanceEvidenceScopeReadFailed    = "scope_read_failed"
	watchClearanceEvidenceScopeUnresolved    = "scope_unresolved"
	watchClearanceEvidenceScanTruncated      = "scan_truncated"
	watchClearanceEvidenceRunListFailed      = "run_list_failed"
	watchClearanceEvidenceLineageUnresolved  = "lineage_unresolved"
	watchClearanceEvidenceLineageUnavailable = "lineage_unavailable"
	watchClearanceEvidenceAdmissionRefused   = "admission_refused"
	watchClearanceEvidenceUntenantedPeer     = "untenanted_peer_present"
	watchClearanceEvidenceTargetStateUnknown = "target_state_unknown"
	watchClearanceEvidencePeerHoldUnreadable = "peer_hold_unreadable"
	watchClearanceEvidenceClearanceCapacity  = "clearance_capacity"
	watchClearanceEvidenceLockUnavailable    = "clearance_lock_unavailable"
	watchClearanceEvidenceLockLapsed         = "clearance_lock_lapsed"
	watchClearanceEvidenceCommitFailed       = "commit_failed"
)

// Notice outcomes (closed, exactly five). The watch_clearance_answered row's
// outcome adds watchClearanceOutcomeHoldSet and watchClearanceOutcomeHoldReleased.
const (
	watchClearanceOutcomeClearance       = "clearance"
	watchClearanceOutcomeUnknown         = "unknown"
	watchClearanceOutcomeHoldRecommended = "hold_recommended"
	watchClearanceOutcomeHoldWithheld    = "hold_withheld"
	watchClearanceOutcomeStale           = "clearance_stale"
)

// Row-only outcomes: a committed hold or release.
const (
	watchClearanceOutcomeHoldSet      = "hold_set"
	watchClearanceOutcomeHoldReleased = "hold_released"
)

// Reasons (closed).
const (
	watchClearanceReasonNoCodeOverlap             = "no_code_overlap"
	watchClearanceReasonTargetsStale              = "targets_stale"
	watchClearanceReasonAutomaticHoldsUnavailable = "automatic_holds_unavailable"
	watchClearanceReasonSatisfiedHoldNewOverlap   = "satisfied_hold_new_overlap"
	watchClearanceReasonReciprocalHold            = "reciprocal_hold_present"
	watchClearanceReasonHumanCleared              = "human_cleared_overlap"
	watchClearanceReasonTargetOverflow            = "target_overflow"
	watchClearanceReasonNoGrant                   = "no_grant"
	watchClearanceReasonUntenantedPeerOnly        = "untenanted_peer_only"
	watchClearanceReasonSeatRetired               = "seat_retired"
	watchClearanceReasonHotfixLineage             = "hotfix_lineage"
	watchClearanceReasonSeatUnverifiable          = "seat_unverifiable"
	watchClearanceReasonAlreadyHeld               = "already_held"
	watchClearanceReasonCommitRefused             = "commit_refused"
)

// Triggers (closed): what asked for the clearance.
const (
	watchClearanceTriggerPlanSubmitted    = "plan_submitted"
	watchClearanceTriggerAmendmentPending = "scope_amendment_pending"
)

// Decision actions (closed).
const (
	watchClearanceActionHold    = "hold"
	watchClearanceActionRelease = "release"
	watchClearanceActionNone    = "none"
)

// watchClearanceInitiatedBy is the initiated_by value of a clearance-set
// hold. The hold verb cannot stamp it (its body decoder disallows unknown
// fields), so only the server-side clearance writes it.
const watchClearanceInitiatedBy = "clearance_trigger"

// The fixed hold and release reasons (U6). They carry no run id, path or
// digest, so the hold's run-anchored notice names nothing of a peer.
const (
	watchClearanceHoldReason    = "watch clearance: overlapping live work; see operator lane"
	watchClearanceReleaseReason = "watch clearance: overlap resolved"
)

// watchClearanceAuthorityNoGrant is the authority kind a clearance release by
// a seat without hold_dispatch stamps on the cleared row (L6). Defence in
// depth: seat grants are immutable (migration 0123 watch_seats_refuse_update),
// so a seat that set a clearance hold still holds the grant when it releases.
const watchClearanceAuthorityNoGrant = "clearance_release_no_grant"

// errWatchClearanceNoGrant: the seat does not hold hold_dispatch, so a
// clearance hold cannot be set; nothing is recorded.
var errWatchClearanceNoGrant = errors.New("watch clearance: the seat does not hold the hold_dispatch grant")

// watchClearancePair is one classified pair of the subject and a peer. RunID
// is uuid.Nil for a scan-level unknown entry (a failed or truncated run list,
// an unresolved subject lineage, an unreadable untenanted peer). Paths are the
// shared paths, sorted, for code and docs_only pairs; an unknown pair carries
// Evidence instead. Paths are authored by other runs' plans: they never leave
// the server on a seat-readable surface (the clearance row carries counts).
type watchClearancePair struct {
	RunID    uuid.UUID `json:"run_id,omitzero"`
	Class    string    `json:"class"`
	Paths    []string  `json:"paths,omitempty"`
	Evidence []string  `json:"evidence,omitempty"`
}

// watchClearancePairs is the subject's classified pairs. Pairs holds tenanted
// (or both-untenanted) peers and scan-level unknown entries, ordered code,
// docs_only, unknown, then run id. UntenantedPeers counts the untenanted peers
// of a TENANTED subject that share a code path; they are never listed.
// Evidence is the sorted, deduplicated union of every unknown entry's evidence
// plus untenanted_peer_present when UntenantedPeers > 0.
type watchClearancePairs struct {
	Pairs           []watchClearancePair `json:"pairs"`
	UntenantedPeers int                  `json:"untenanted_peers"`
	Evidence        []string             `json:"evidence"`
}

// Unknown reports whether any pair is unknown.
func (p watchClearancePairs) Unknown() bool {
	for _, pair := range p.Pairs {
		if pair.Class == watchClearancePairUnknown {
			return true
		}
	}
	return false
}

// OfClass returns the pairs of one class, in order.
func (p watchClearancePairs) OfClass(class string) []watchClearancePair {
	var out []watchClearancePair
	for _, pair := range p.Pairs {
		if pair.Class == class {
			out = append(out, pair)
		}
	}
	return out
}

// watchClearanceHoldMarker marks a hold set by the clearance trigger. It is
// embedded (flattened, every field omitempty) in runDispatchHoldAuditPayload,
// so a hold set through the verb carries none of these keys.
type watchClearanceHoldMarker struct {
	InitiatedBy string `json:"initiated_by,omitempty"`
	Trigger     string `json:"trigger,omitempty"`
	ClearanceID string `json:"clearance_id,omitempty"`
}

// watchClearanceDecision is the pre-lock decision (slice 3) the locked commit
// (slice 4) acts on. Action is hold, release or none; Outcome, Reason and
// Evidence are the answer when nothing commits. Targets are the mapped
// until_merged targets (decomposition parents, deduplicated); StaleTargets
// have merged or cannot merge; ExcludedTargets were refused for another
// reason. Overflow counts targets beyond the until_merged cap. Setter is the
// stamped setter admitWatchSet returned (nil without one). Reciprocity is the
// run set checked for a reciprocal hold (peers, their ancestors, mapped
// targets). EpisodeSetSequence and EpisodeClearanceID name the subject's
// active clearance episode a release ends. OverlapKey is a row diagnostic only.
type watchClearanceDecision struct {
	Action             string              `json:"action"`
	Outcome            string              `json:"outcome"`
	Reason             string              `json:"reason,omitempty"`
	Evidence           []string            `json:"evidence,omitempty"`
	Targets            []uuid.UUID         `json:"targets,omitempty"`
	StaleTargets       []uuid.UUID         `json:"stale_targets,omitempty"`
	ExcludedTargets    []uuid.UUID         `json:"excluded_targets,omitempty"`
	Overflow           int                 `json:"overflow,omitempty"`
	UntenantedPeers    int                 `json:"untenanted_peers,omitempty"`
	Setter             *dispatchHoldSetter `json:"setter,omitempty"`
	Reciprocity        []uuid.UUID         `json:"reciprocity,omitempty"`
	EpisodeSetSequence int64               `json:"episode_set_sequence,omitempty"`
	EpisodeClearanceID string              `json:"episode_clearance_id,omitempty"`
	OverlapKey         string              `json:"overlap_key,omitempty"`
}

// watchClearanceCommitResult is the locked commit's answer. Outcome is
// hold_set or hold_released ONLY after a successful COMMIT; otherwise one of
// the notice outcomes. HoldSequence is the committed set or clear row's
// sequence (0 when nothing committed). ClearanceID is the id minted for a set
// or the released episode's.
type watchClearanceCommitResult struct {
	Outcome      string   `json:"outcome"`
	Reason       string   `json:"reason,omitempty"`
	Evidence     []string `json:"evidence,omitempty"`
	ClearanceID  string   `json:"clearance_id,omitempty"`
	HoldSequence int64    `json:"hold_sequence,omitempty"`
}

// clearanceEpisodeReleasable reports whether seat may release the episode set
// by setter with marker as a clearance (V6): the seat's own generation set it
// (watchOwnsEpisode), the clearance trigger initiated it, and its
// clearance_id parses as a non-nil uuid. A manual watch set carries no marker
// and is never releasable here. The caller reads the episode from the
// subject's OWN chain and the verb cannot stamp initiated_by, so a releasable
// episode's clearance_id belongs to that subject.
func clearanceEpisodeReleasable(seat watchseat.Seat, setter dispatchHoldSetter, marker watchClearanceHoldMarker) bool {
	if watchOwnsEpisode(seat, setter) != nil {
		return false
	}
	if marker.InitiatedBy != watchClearanceInitiatedBy {
		return false
	}
	id, err := uuid.Parse(marker.ClearanceID)
	return err == nil && id != uuid.Nil
}

// watchClearanceSubset reports whether every member of sub is in set. An
// empty sub is a subset of anything.
func watchClearanceSubset(sub, set []string) bool {
	have := make(map[string]struct{}, len(set))
	for _, v := range set {
		have[v] = struct{}{}
	}
	for _, v := range sub {
		if _, ok := have[v]; !ok {
			return false
		}
	}
	return true
}

// watchClearanceCampaignKey is the grouping key that decides "same campaign"
// for the clearance (R6b, L2). It calls resolveCampaignAncestry DIRECTLY: the
// nearest campaign item's campaign gives 'campaign:<id>' (a hotfix item
// included, so a hotfix peer in the subject's own campaign is same-campaign);
// no item gives 'lineage:<root>' through watchHoldLineageRoot. A nil
// CampaignRepo or RunRepo, a read error or an unresolved walk is evidence
// lineage_unresolved and an empty key.
func (s *Server) watchClearanceCampaignKey(ctx context.Context, runRow *run.Run) (key, evidence string) {
	if s.cfg.CampaignRepo == nil || s.cfg.RunRepo == nil {
		return "", watchClearanceEvidenceLineageUnresolved
	}
	anc, err := s.resolveCampaignAncestry(ctx, runRow)
	if err != nil || anc.unresolved != "" {
		return "", watchClearanceEvidenceLineageUnresolved
	}
	if len(anc.items) > 0 && anc.items[0] != nil {
		return holdDelayKeyForCampaign(anc.items[0].CampaignID), ""
	}
	root, why, err := s.watchHoldLineageRoot(ctx, runRow)
	if err != nil || why != "" {
		return "", watchClearanceEvidenceLineageUnresolved
	}
	return holdDelayKeyForLineage(root), ""
}

// watchClearancePairs classifies subject's overlap with every candidate from
// overlapCandidates (its exclusions unchanged), given subject's strict
// effective scope subjectPaths. A pending run can start between list reads.
// Classify each id once, preserving the original page truncation signal:
//   - an unresolved subject key is one scan-level unknown entry
//     (lineage_unresolved) and nothing is scanned: same-campaign peers could
//     not be told apart;
//   - a ListRuns error is a scan-level unknown entry (run_list_failed) and
//     nothing is scanned; a full page adds a scan-level unknown entry
//     (scan_truncated) and the listed candidates are still classified;
//   - a peer whose key is unresolved is unknown (lineage_unresolved); a peer
//     with the subject's key is dropped as same-campaign;
//   - a peer whose strict scope carries evidence is unknown with it;
//   - a peer sharing paths is docs_only when every shared path is
//     documentation (mergeOverlapPathsDocsOnly), else code; a peer sharing
//     nothing is dropped.
//
// An untenanted peer of a tenanted subject (overlapSameTenant admits it) is
// only counted: a code overlap adds one to UntenantedPeers, an unknown one
// adds a scan-level unknown entry with no run id. Its id and paths never
// leave the function (S4).
func (s *Server) watchClearancePairs(ctx context.Context, subject *run.Run, subjectPaths map[string]struct{}) watchClearancePairs {
	var out watchClearancePairs
	unknown := func(id uuid.UUID, evidence string) {
		out.Pairs = append(out.Pairs, watchClearancePair{RunID: id, Class: watchClearancePairUnknown, Evidence: []string{evidence}})
	}
	subjectKey, ev := s.watchClearanceCampaignKey(ctx, subject)
	if ev != "" {
		unknown(uuid.Nil, ev)
		return out.finish()
	}
	cands, truncated, err := s.overlapCandidates(ctx, subject)
	if err != nil {
		unknown(uuid.Nil, watchClearanceEvidenceRunListFailed)
		return out.finish()
	}
	if truncated {
		unknown(uuid.Nil, watchClearanceEvidenceScanTruncated)
	}
	for _, listed := range watchClearanceStatusDistinct(cands) {
		// overlapCandidates filters accounts, allowing a null peer. Confirm
		// that exact partition and id before reading even a docs-only scope.
		reads := watchClearanceRunReads{Repository: s.cfg.RunRepo, subject: listed}
		peer, err := reads.GetRun(ctx, listed.ID)
		if err != nil || peer.Repo != subject.Repo {
			unknown(uuid.Nil, watchClearanceEvidenceTargetStateUnknown)
			continue
		}
		countOnly := subject.AccountID != "" && peer.AccountID == ""
		id := peer.ID
		if countOnly {
			id = uuid.Nil
		}
		peerKey, ev := s.watchClearanceCampaignKey(ctx, peer)
		if ev != "" {
			unknown(id, ev)
			continue
		}
		if peerKey == subjectKey {
			continue
		}
		peerPaths, ev := s.clearanceResolveScope(ctx, peer)
		if ev != "" {
			unknown(id, ev)
			continue
		}
		var shared []string
		for path := range peerPaths {
			if _, ok := subjectPaths[path]; ok {
				shared = append(shared, path)
			}
		}
		if len(shared) == 0 {
			continue
		}
		sort.Strings(shared)
		class := watchClearancePairCode
		if mergeOverlapPathsDocsOnly(shared) {
			class = watchClearancePairDocsOnly
		}
		if countOnly {
			if class == watchClearancePairCode {
				out.UntenantedPeers++
			}
			continue
		}
		out.Pairs = append(out.Pairs, watchClearancePair{RunID: peer.ID, Class: class, Paths: shared})
	}
	return out.finish()
}

// finish orders the pairs and derives Evidence.
func (p watchClearancePairs) finish() watchClearancePairs {
	rank := map[string]int{watchClearancePairCode: 0, watchClearancePairDocsOnly: 1, watchClearancePairUnknown: 2}
	sort.SliceStable(p.Pairs, func(i, j int) bool {
		if ri, rj := rank[p.Pairs[i].Class], rank[p.Pairs[j].Class]; ri != rj {
			return ri < rj
		}
		return p.Pairs[i].RunID.String() < p.Pairs[j].RunID.String()
	})
	seen := map[string]struct{}{}
	for _, pair := range p.Pairs {
		for _, ev := range pair.Evidence {
			seen[ev] = struct{}{}
		}
	}
	if p.UntenantedPeers > 0 {
		seen[watchClearanceEvidenceUntenantedPeer] = struct{}{}
	}
	p.Evidence = make([]string, 0, len(seen))
	for ev := range seen {
		p.Evidence = append(p.Evidence, ev)
	}
	sort.Strings(p.Evidence)
	if p.Pairs == nil {
		p.Pairs = []watchClearancePair{}
	}
	return p
}
