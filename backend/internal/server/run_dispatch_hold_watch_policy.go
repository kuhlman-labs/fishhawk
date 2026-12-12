package server

// run_dispatch_hold_watch_policy.go is the WATCH POLICY of the watch-set
// dispatch hold (E116.5 / #5714, ADR-151 D2(a)): pure decisions over the
// shared episode vocabulary (run_dispatch_hold_watch.go). The verb
// (run_dispatch_hold.go) calls them; none of them writes.
//
//   - watchHoldLineage resolves a run's DELAY KEY and refuses a hotfix
//     lineage or an unresolved one. A run whose lineage reaches items of more
//     than one campaign uses the NEAREST campaign item (the first
//     resolveCampaignAncestry returns) as its single key. A run outside every
//     campaign is ADMITTED, keyed on its lineage root ('lineage:<root>'),
//     because D2(a) admits any run of the repository.
//   - admitWatchSet / admitWatchRenew gate a watch act: a release condition,
//     evidence and the lineage, then the setter stamped from the seat.
//   - watchOwnsEpisode: the watch clears and renews only its own seat
//     generation's episodes.
//   - watchResetGuard: after a human clears a watch-protected episode the
//     watch may set ONE new episode, with a reason it has not used for the
//     cleared one.
//   - watchHoldExemptForHotfix: an inherited WATCH hold never parks a run
//     whose own lineage positively resolves to a hotfix item. It is evaluated
//     on the run being dispatched, never on the ancestor that owns the hold.
//   - dispatchHoldClearAuthority: who may clear, renew or time-limit a
//     supersede of a watch-protected episode.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captain"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// Watch policy refusal codes.
const (
	watchHoldCodeLineageUnavailable  = "watch_hold_lineage_unavailable"
	watchHoldCodeLineageUnresolved   = "watch_hold_lineage_unresolved"
	watchHoldCodeHotfixItem          = "watch_hold_hotfix_item"
	watchHoldCodeReleaseRequired     = "watch_hold_release_condition_required"
	watchHoldCodeEvidenceRequired    = "watch_hold_evidence_required"
	watchHoldCodeSeatUnverifiable    = "watch_seat_unverifiable"
	watchHoldCodeNotOwned            = "watch_hold_not_owned"
	watchHoldCodeResetLimit          = "watch_hold_reset_limit"
	watchHoldCodeReasonNotFresh      = "watch_hold_reason_not_fresh"
	dispatchHoldCodeClearForbidden   = "dispatch_hold_clear_forbidden"
	dispatchHoldCodeClearUnevaluable = "dispatch_hold_clear_unevaluable"
)

// Clear authority kinds (dispatchHoldAuthority.Kind).
const (
	dispatchHoldAuthoritySittingCaptain = "sitting_captain"
	dispatchHoldAuthorityApprovalGate   = "approval_gate"
	dispatchHoldAuthorityCaptainTier    = "captain_tier"
)

// dispatchHoldClearScope is the scope a token needs for any clear-authority
// leg; a cookie session needs none. The verb itself needs only write:runs.
const dispatchHoldClearScope = "write:approvals"

// dispatchHoldAct is one parsed verb act, filled by the verb's parser. Zero
// ExpiresInMinutes and EpisodeSequence mean absent.
type dispatchHoldAct struct {
	Action           string
	Reason           string
	ExpiresInMinutes int
	EvidencePaths    []string
	EpisodeSequence  int64
	UntilMerged      []untilMergedRef
}

// watchHoldRefusal is a policy refusal. It is an error so a guard can return
// it unwrapped through an audited append; the verb maps it with errors.As.
type watchHoldRefusal struct {
	Status  int
	Code    string
	Message string
	Details map[string]any
}

func (r *watchHoldRefusal) Error() string { return r.Code + ": " + r.Message }

// asWatchHoldRefusal returns err's *watchHoldRefusal, or nil.
func asWatchHoldRefusal(err error) *watchHoldRefusal {
	var r *watchHoldRefusal
	if errors.As(err, &r) {
		return r
	}
	return nil
}

// watchHoldLineageResult is a resolved watch-hold lineage: the nearest
// campaign (uuid.Nil when none), or the lineage root, and the delay key.
type watchHoldLineageResult struct {
	CampaignID uuid.UUID
	RootRunID  uuid.UUID
	DelayKey   string
}

// watchHoldLineage resolves runRow's delay key through resolveCampaignAncestry.
// No campaign repository is 503 watch_hold_lineage_unavailable (fail closed:
// a hotfix lineage cannot be ruled out), as is a read error. A missing
// parent, a cycle or a depth past the bound is 409
// watch_hold_lineage_unresolved. Any resolved item that is a hotfix is 409
// watch_hold_hotfix_item. Otherwise the NEAREST campaign item's campaign
// (items[0]) keys the bound; with no campaign the topmost ancestor does.
func (s *Server) watchHoldLineage(ctx context.Context, runRow *run.Run) (watchHoldLineageResult, *watchHoldRefusal) {
	unavailable := func(why string, err error) *watchHoldRefusal {
		d := map[string]any{"run_id": runRow.ID.String(), "reason": why, "retryable": true}
		if err != nil {
			d[internalCauseKey] = err.Error()
		}
		return &watchHoldRefusal{Status: http.StatusServiceUnavailable, Code: watchHoldCodeLineageUnavailable,
			Message: "the run's campaign lineage could not be read, so a hotfix lineage cannot be ruled out; nothing was recorded",
			Details: d}
	}
	unresolved := func(why string) *watchHoldRefusal {
		return &watchHoldRefusal{Status: http.StatusConflict, Code: watchHoldCodeLineageUnresolved,
			Message: "the run's lineage could not be resolved (" + why + "), so its delay bound and hotfix status are unknown; a watch hold is refused",
			Details: map[string]any{"run_id": runRow.ID.String(), "unresolved": why}}
	}
	if s.cfg.CampaignRepo == nil || s.cfg.RunRepo == nil {
		return watchHoldLineageResult{}, unavailable("campaign_repository_unconfigured", nil)
	}
	anc, err := s.resolveCampaignAncestry(ctx, runRow)
	if err != nil {
		return watchHoldLineageResult{}, unavailable("read_failed", err)
	}
	if anc.unresolved != "" {
		return watchHoldLineageResult{}, unresolved(anc.unresolved)
	}
	for _, it := range anc.items {
		if it != nil && it.Expedite != nil && it.Expedite.Kind == campaign.ExpediteKindHotfix {
			return watchHoldLineageResult{}, &watchHoldRefusal{Status: http.StatusConflict, Code: watchHoldCodeHotfixItem,
				Message: "the run belongs to a campaign hotfix item's lineage; the watch may not hold a hotfix",
				Details: map[string]any{"run_id": runRow.ID.String(), "campaign_item_id": it.ID.String()}}
		}
	}
	if len(anc.items) > 0 && anc.items[0] != nil {
		cid := anc.items[0].CampaignID
		return watchHoldLineageResult{CampaignID: cid, DelayKey: holdDelayKeyForCampaign(cid)}, nil
	}
	root, why, err := s.watchHoldLineageRoot(ctx, runRow)
	if err != nil {
		return watchHoldLineageResult{}, unavailable("read_failed", err)
	}
	if why != "" {
		return watchHoldLineageResult{}, unresolved(why)
	}
	return watchHoldLineageResult{RootRunID: root, DelayKey: holdDelayKeyForLineage(root)}, nil
}

// watchHoldLineageRoot walks runRow's DecomposedFrom / ParentRunID links to
// the topmost ancestor, under resolveCampaignAncestry's bounds. why names an
// unresolved walk; err is any other read error.
func (s *Server) watchHoldLineageRoot(ctx context.Context, runRow *run.Run) (uuid.UUID, string, error) {
	cur := runRow
	seen := map[uuid.UUID]bool{cur.ID: true}
	for hops := 0; ; hops++ {
		parent := runParentID(cur)
		if parent == nil {
			return cur.ID, "", nil
		}
		if seen[*parent] {
			return uuid.Nil, campaignAncestryCycle, nil
		}
		if hops >= maxCampaignAncestorDepth {
			return uuid.Nil, campaignAncestryDepthExceeded, nil
		}
		next, err := s.cfg.RunRepo.GetRun(ctx, *parent)
		if errors.Is(err, run.ErrNotFound) {
			return uuid.Nil, campaignAncestryMissingParent, nil
		}
		if err != nil {
			return uuid.Nil, "", fmt.Errorf("read ancestor run %s: %w", *parent, err)
		}
		seen[next.ID] = true
		cur = next
	}
}

// admitWatchSet decides a watch seat's set on runRow, in order: a release
// condition (until_merged or an expiry, else 422
// watch_hold_release_condition_required), evidence (until_merged or
// evidence_paths, else 422 watch_hold_evidence_required), the lineage
// (watchHoldLineage), then the setter stamped from the seat. A seat with no
// delay threshold fails closed 503 watch_seat_unverifiable.
func (s *Server) admitWatchSet(ctx context.Context, seat watchseat.Seat, runRow *run.Run, act dispatchHoldAct) (dispatchHoldSetter, *watchHoldRefusal) {
	if len(act.UntilMerged) == 0 && act.ExpiresInMinutes <= 0 {
		return dispatchHoldSetter{}, &watchHoldRefusal{Status: http.StatusUnprocessableEntity, Code: watchHoldCodeReleaseRequired,
			Message: "a watch hold needs a release condition: until_merged or expires_in_minutes",
			Details: map[string]any{"run_id": runRow.ID.String()}}
	}
	if len(act.UntilMerged) == 0 && len(act.EvidencePaths) == 0 {
		return dispatchHoldSetter{}, &watchHoldRefusal{Status: http.StatusUnprocessableEntity, Code: watchHoldCodeEvidenceRequired,
			Message: "a watch hold needs evidence: until_merged targets or evidence_paths",
			Details: map[string]any{"run_id": runRow.ID.String()}}
	}
	lin, refusal := s.watchHoldLineage(ctx, runRow)
	if refusal != nil {
		return dispatchHoldSetter{}, refusal
	}
	if seat.DelayThresholdMinutes == nil {
		return dispatchHoldSetter{}, &watchHoldRefusal{Status: http.StatusServiceUnavailable, Code: watchHoldCodeSeatUnverifiable,
			Message: "the watch seat carries no delay threshold, so the hold's bounded delay cannot be stamped; nothing was recorded",
			Details: map[string]any{"seat_id": seat.ID}}
	}
	setter := dispatchHoldSetter{
		Kind:                  dispatchHoldSetterWatch,
		SeatID:                seat.ID,
		SeatGeneration:        seat.Generation,
		DelayThresholdMinutes: *seat.DelayThresholdMinutes,
		DelayKey:              lin.DelayKey,
	}
	if lin.CampaignID != uuid.Nil {
		setter.CampaignID = lin.CampaignID.String()
	}
	return setter, nil
}

// admitWatchRenew re-runs the lineage check for a watch renewal, so a run
// that joined a hotfix lineage (or lost its lineage) since the set cannot be
// renewed.
func (s *Server) admitWatchRenew(ctx context.Context, runRow *run.Run) *watchHoldRefusal {
	_, refusal := s.watchHoldLineage(ctx, runRow)
	return refusal
}

// watchOwnsEpisode admits a watch clear or renewal only of an episode set by
// this seat's own generation; anything else is 403 watch_hold_not_owned.
func watchOwnsEpisode(seat watchseat.Seat, setter dispatchHoldSetter) *watchHoldRefusal {
	if setter.Kind == dispatchHoldSetterWatch && setter.SeatID == seat.ID && setter.SeatGeneration == seat.Generation {
		return nil
	}
	return &watchHoldRefusal{Status: http.StatusForbidden, Code: watchHoldCodeNotOwned,
		Message: "a watch seat may clear or renew only an episode its own seat generation set",
		Details: map[string]any{"seat_id": seat.ID, "seat_generation": seat.Generation, "setter_kind": setter.Kind}}
}

// watchResetGuard runs inside a watch set's guarded append, over the
// tx-bound reader. After the NEWEST human clear of a watch-protected episode
// on runID, a watch-set row already committed later refuses 409
// watch_hold_reset_limit (one new episode per human clear), and a reason
// equal (trimmed, byte-exact) to that cleared episode's set reason or any of
// its renewal reasons refuses 409 watch_hold_reason_not_fresh. With no such
// human clear it admits.
func watchResetGuard(ctx context.Context, read audit.ChainReader, runID uuid.UUID, reason string) error {
	sets, err := read.ListForRunByCategory(ctx, runID, CategoryRunDispatchHoldSet)
	if err != nil {
		return fmt.Errorf("list %s for run %s: %w", CategoryRunDispatchHoldSet, runID, err)
	}
	clears, err := read.ListForRunByCategory(ctx, runID, CategoryRunDispatchHoldCleared)
	if err != nil {
		return fmt.Errorf("list %s for run %s: %w", CategoryRunDispatchHoldCleared, runID, err)
	}
	var (
		humanClear *audit.Entry
		clearedSet *audit.Entry
	)
	for _, c := range clears {
		if c == nil || !watchHoldHumanClear(c) {
			continue
		}
		set := watchHoldSetClearedBy(c, sets)
		if set == nil || !watchProtectedEpisode(set) {
			continue
		}
		if humanClear == nil || c.Sequence > humanClear.Sequence {
			humanClear, clearedSet = c, set
		}
	}
	if humanClear == nil {
		return nil
	}
	for _, e := range sets {
		if e != nil && e.Sequence > humanClear.Sequence && watchSetEpisode(e) {
			return &watchHoldRefusal{Status: http.StatusConflict, Code: watchHoldCodeResetLimit,
				Message: "a human cleared this run's watch hold and the watch has already set its one new episode since; a further watch hold needs the captain",
				Details: map[string]any{"run_id": runID.String(), "cleared_sequence": humanClear.Sequence, "set_sequence": e.Sequence}}
		}
	}
	used := []string{}
	var sp runDispatchHoldAuditPayload
	if decodeHoldPayload(clearedSet, &sp) {
		used = append(used, sp.Reason)
	}
	renewals, err := read.ListForRunByCategory(ctx, runID, CategoryRunDispatchHoldRenewed)
	if err != nil {
		return fmt.Errorf("list %s for run %s: %w", CategoryRunDispatchHoldRenewed, runID, err)
	}
	for _, r := range renewals {
		if p, ok := decodeHoldRenewed(r); ok && p.RenewsSetSequence == clearedSet.Sequence {
			used = append(used, p.Reason)
		}
	}
	fresh := strings.TrimSpace(reason)
	for _, u := range used {
		if strings.TrimSpace(u) == fresh {
			return &watchHoldRefusal{Status: http.StatusConflict, Code: watchHoldCodeReasonNotFresh,
				Message: "a watch hold set after a human clear needs a reason the cleared episode did not use",
				Details: map[string]any{"run_id": runID.String(), "cleared_set_sequence": clearedSet.Sequence}}
		}
	}
	return nil
}

// watchHoldHumanClear reports whether a cleared row is a human's manual
// clear: actor kind user and no system release token.
func watchHoldHumanClear(c *audit.Entry) bool {
	if c.ActorKind == nil || *c.ActorKind != audit.ActorUser {
		return false
	}
	f, _ := decodeHoldClearFields(c)
	return f.Release == "" || f.Release == dispatchHoldReleaseManual
}

// watchHoldSetClearedBy returns the set row a cleared row ends: the one
// stamped clears_set_sequence, or for a legacy row the latest set below it.
func watchHoldSetClearedBy(c *audit.Entry, sets []*audit.Entry) *audit.Entry {
	var p runDispatchHoldAuditPayload
	_ = decodeHoldPayload(c, &p)
	var found *audit.Entry
	for _, s := range sets {
		if s == nil {
			continue
		}
		if p.ClearsSetSequence > 0 {
			if s.Sequence == p.ClearsSetSequence {
				return s
			}
			continue
		}
		if s.Sequence < c.Sequence && (found == nil || s.Sequence > found.Sequence) {
			found = s
		}
	}
	return found
}

// watchHoldExemptForHotfix reports whether dispatchedRun (the run BEING
// dispatched, never the ancestor that owns a hold) POSITIVELY resolves to a
// hotfix campaign item. An unwired campaign repository, a read error or an
// unresolved lineage keeps the hold (false).
func (s *Server) watchHoldExemptForHotfix(ctx context.Context, dispatchedRun *run.Run) bool {
	if dispatchedRun == nil || s.cfg.CampaignRepo == nil || s.cfg.RunRepo == nil {
		return false
	}
	anc, err := s.resolveCampaignAncestry(ctx, dispatchedRun)
	if err != nil || anc.unresolved != "" {
		return false
	}
	for _, it := range anc.items {
		if it != nil && it.Expedite != nil && it.Expedite.Kind == campaign.ExpediteKindHotfix {
			return true
		}
	}
	return false
}

// clearLegOutcome is one clear-authority leg's result.
type clearLegOutcome int

const (
	clearLegNotMet clearLegOutcome = iota
	clearLegMet
	clearLegTransient
)

// clearLeg records one evaluated leg for the refusal's details.
type clearLeg struct {
	Leg    string `json:"leg"`
	Result string `json:"result"`
	Basis  string `json:"basis,omitempty"`
}

func (o clearLegOutcome) String() string {
	switch o {
	case clearLegMet:
		return "met"
	case clearLegTransient:
		return "unevaluable"
	}
	return "not_met"
}

// dispatchHoldClearAuthority decides whether the HUMAN id may clear, renew,
// or supersede with an expiry or until_merged, a watch-protected episode of
// runRow. ctx must carry id (the captain-tier leg reads it).
//
// An agent subject is refused before any read. CREDENTIAL GATE: every leg
// needs a token holding write:approvals or a cookie session; otherwise 403
// dispatch_hold_clear_forbidden naming required_scope. Legs, in order, the
// first met one admitting:
//
//  1. Sitting captain: the repository's captain record (read in the
//     repository's partition, #6207) names id.Subject, identity-verified,
//     and id presents a forge-verified credential. A nil captain reader marks
//     the leg unavailable (permanent, not met); a partition-resolution
//     failure refuses 503 captain_partition_unavailable outright.
//  2. Each approval gate of runRow's cached workflow: met only when EVERY
//     declared leg passes (members with the forge-verified credential leg,
//     min_permission and member_of, the legacy approvers list, and not:
//     author). A count-only gate is met by any human past the credential
//     gate.
//  3. Captain tier (classifyRepoPredicateNewest): non-trivial satisfied
//     admits; trivial admits unverified unless the spec that tier folded (the
//     repository's newest run's, read once) declares any approvals.members
//     gate. The held run's own spec never decides this exception.
//
// Nothing admitted: 503 dispatch_hold_clear_unevaluable when some leg was
// transient, else 403 dispatch_hold_clear_forbidden with each leg's result.
func (s *Server) dispatchHoldClearAuthority(ctx context.Context, id Identity, runRow *run.Run) (*dispatchHoldAuthority, *watchHoldRefusal) {
	if isAgentSubject(id.Subject) || id.Subject == "" {
		return nil, &watchHoldRefusal{Status: http.StatusForbidden, Code: dispatchHoldCodeClearForbidden,
			Message: "an agent may not clear, renew or time-limit a watch-protected dispatch hold; ask an authorized human",
			Details: map[string]any{"run_id": runRow.ID.String(), "reason": "agent_subject",
				"remedy": "the sitting captain, a human meeting one of the run's approval gates, or a captain-tier human clears it"}}
	}
	session := id.SessionID != "" && id.TokenID == ""
	if !session && !hasScope(id, dispatchHoldClearScope) {
		return nil, &watchHoldRefusal{Status: http.StatusForbidden, Code: dispatchHoldCodeClearForbidden,
			Message: "clearing a watch-protected dispatch hold needs a token holding write:approvals or a browser session",
			Details: map[string]any{"run_id": runRow.ID.String(), "reason": "credential", "required_scope": dispatchHoldClearScope,
				"remedy": "use a write:approvals token or a browser session"}}
	}
	var (
		legs      []clearLeg
		transient bool
	)
	note := func(leg string, o clearLegOutcome, basis string) {
		legs = append(legs, clearLeg{Leg: leg, Result: o.String(), Basis: basis})
		if o == clearLegTransient {
			transient = true
		}
	}
	forgeVerified := identity.ForgeVerifiedCredential(approvalCredentialKind(id))

	// 1. Sitting captain. The record is read in the REPOSITORY's partition
	// (#6207 / Captain ruling D89), visibility-checked against the CALLER's
	// account. A partition-resolution failure never authorizes and is never
	// read as vacant: it refuses 503 captain_partition_unavailable before any
	// other leg (condition C2). A partition another account owns is not met.
	if s.watchCaptainRead == nil {
		note(dispatchHoldAuthoritySittingCaptain, clearLegNotMet, "unavailable:captain_store_unconfigured")
	} else {
		rec, err := s.watchCaptainRead(ctx, parseAccountUUID(id.AccountID), runRow.Repo)
		switch {
		case errors.Is(err, errCaptainPartitionUnavailable):
			return nil, &watchHoldRefusal{Status: http.StatusServiceUnavailable, Code: "captain_partition_unavailable",
				Message: "the repository's captain partition could not be resolved; retry shortly",
				Details: map[string]any{"run_id": runRow.ID.String(), "retryable": true}}
		case errors.Is(err, errCaptainPartitionNotVisible):
			note(dispatchHoldAuthoritySittingCaptain, clearLegNotMet, "captain_partition_not_visible")
		case err != nil:
			note(dispatchHoldAuthoritySittingCaptain, clearLegTransient, "captain_read_failed")
		case rec != nil && rec.Subject == id.Subject && rec.IdentityVerified && forgeVerified:
			return &dispatchHoldAuthority{Kind: dispatchHoldAuthoritySittingCaptain, Basis: "captain_record"}, nil
		default:
			note(dispatchHoldAuthoritySittingCaptain, clearLegNotMet, "")
		}
	}

	// 2. The held run's approval gates.
	gates, specWhy := watchHoldRunApprovalGates(runRow)
	if specWhy != "" {
		note(dispatchHoldAuthorityApprovalGate, clearLegNotMet, specWhy)
	}
	for i, gate := range gates {
		o, basis := s.clearGateOutcome(ctx, id, runRow, gate, forgeVerified)
		if o == clearLegMet {
			return &dispatchHoldAuthority{Kind: dispatchHoldAuthorityApprovalGate, Basis: fmt.Sprintf("gate[%d]:%s", i, basis)}, nil
		}
		note(fmt.Sprintf("%s[%d]", dispatchHoldAuthorityApprovalGate, i), o, basis)
	}

	// 3. Captain tier. The members exception reads the SAME spec the tier
	// folded (the repository's newest run, one read), never the held run's.
	outcome, basis, newest := s.classifyRepoPredicateNewest(ctx, runRow.Repo, id.Subject)
	switch outcome {
	case captain.PredicateNonTrivialSatisfied:
		return &dispatchHoldAuthority{Kind: dispatchHoldAuthorityCaptainTier, Basis: basis}, nil
	case captain.PredicateTrivial:
		if watchHoldNewestDeclaresMembers(newest) {
			note(dispatchHoldAuthorityCaptainTier, clearLegNotMet, "trivial_excluded:members_gate")
		} else {
			return &dispatchHoldAuthority{Kind: dispatchHoldAuthorityCaptainTier, Basis: basis, Unverified: true}, nil
		}
	case captain.PredicateNonTrivialRejected:
		note(dispatchHoldAuthorityCaptainTier, clearLegNotMet, basis)
	default:
		if basis == "undeterminable:list_runs_failed" || basis == "undeterminable:identity_unavailable" {
			note(dispatchHoldAuthorityCaptainTier, clearLegTransient, basis)
		} else {
			note(dispatchHoldAuthorityCaptainTier, clearLegNotMet, basis)
		}
	}

	if transient {
		return nil, &watchHoldRefusal{Status: http.StatusServiceUnavailable, Code: dispatchHoldCodeClearUnevaluable,
			Message: "no clear-authority leg admitted the caller and at least one could not be evaluated; retry",
			Details: map[string]any{"run_id": runRow.ID.String(), "retryable": true, "legs": legs}}
	}
	return nil, &watchHoldRefusal{Status: http.StatusForbidden, Code: dispatchHoldCodeClearForbidden,
		Message: "the caller is not the forge-verified sitting captain, meets none of the run's approval gates, and is not captain tier",
		Details: map[string]any{"run_id": runRow.ID.String(), "reason": "no_authority", "legs": legs,
			"remedy": "ask the sitting captain (on a forge-verified credential), or a human meeting every leg of one of the run's approval gates, to clear it"}}
}

// watchHoldRunApprovalGates returns the approval gates of runRow's cached
// workflow. why is non-empty when the spec cannot be read; the gate leg is
// then not met (a permanent fact of the run row).
func watchHoldRunApprovalGates(runRow *run.Run) ([]spec.Gate, string) {
	if len(strings.TrimSpace(string(runRow.WorkflowSpec))) == 0 {
		return nil, "no_cached_spec"
	}
	parsed, err := spec.ParseBytes(runRow.WorkflowSpec)
	if err != nil {
		return nil, "spec_unparseable"
	}
	wf, ok := parsed.Workflows[runRow.WorkflowID]
	if !ok {
		return nil, "workflow_not_in_spec"
	}
	var out []spec.Gate
	for _, stg := range wf.Stages {
		for _, g := range stg.Gates {
			if g.Type == spec.GateTypeApproval {
				out = append(out, g)
			}
		}
	}
	return out, ""
}

// watchHoldNewestDeclaresMembers parses the spec cached on newest, the run
// classifyRepoPredicateNewest folded, and reports whether it declares any
// approvals.members gate. A trivial outcome implies newest's spec parsed; a
// nil or unparseable one still FAILS CLOSED (reads as declaring members).
func watchHoldNewestDeclaresMembers(newest *run.Run) bool {
	if newest == nil {
		return true
	}
	parsed, err := spec.ParseBytes(newest.WorkflowSpec)
	if err != nil {
		return true
	}
	return watchHoldSpecDeclaresMembers(parsed)
}

// watchHoldSpecDeclaresMembers reports whether any approval gate of any
// workflow in parsed declares an approvals.members list. foldRepoApprovals
// folds members out, so a trivial captain tier must not admit there.
func watchHoldSpecDeclaresMembers(parsed *spec.Spec) bool {
	if parsed == nil {
		return false
	}
	for _, wf := range parsed.Workflows {
		for _, stg := range wf.Stages {
			for _, g := range stg.Gates {
				if g.Type == spec.GateTypeApproval && g.Approvals != nil && len(g.Approvals.Members) > 0 {
					return true
				}
			}
		}
	}
	return false
}

// clearGateOutcome evaluates every declared leg of one approval gate for id.
// Any not-met leg makes the gate not met; else any transient leg makes it
// transient; else it is met.
func (s *Server) clearGateOutcome(ctx context.Context, id Identity, runRow *run.Run, gate spec.Gate, forgeVerified bool) (clearLegOutcome, string) {
	subject := id.Subject
	forgeID := observationForgeID(runRow.InstallationRef)
	var transientLeg string
	if gate.Approvals != nil {
		eff := effectiveApprovals(gate.Approvals, spec.ComposedRequirements{})
		if len(eff.members) > 0 {
			if !identity.SubjectListed(eff.members, subject, forgeID) {
				return clearLegNotMet, "members:unlisted"
			}
			if !forgeVerified {
				return clearLegNotMet, "members:credential_not_forge_verified"
			}
		}
		if eff.minPermission != "" || len(eff.memberOf) > 0 {
			switch o, _, which := s.resolvePredicates(ctx, forgeID, runRow.Repo, subject, eff); o {
			case predicateSatisfied:
			case predicateRejected:
				return clearLegNotMet, which + ":rejected"
			case predicateUnconfigured:
				return clearLegNotMet, which + ":identity_unconfigured"
			default: // predicateUnavailable
				transientLeg = which + ":identity_unavailable"
			}
		}
		if approvalsExcludeAuthor(gate.Approvals) {
			// Mirrors the gate's own author separation of duties, including its
			// fail-open on an unresolved author.
			if author, ok := s.resolveChangeAuthor(ctx, runRow.ID); ok && author == subject {
				return clearLegNotMet, "not:author"
			}
		}
	}
	if gate.Approvers != nil {
		if s.cfg.RoleResolver == nil || runRow.InstallationID == nil {
			return clearLegNotMet, "approvers:unconfigured"
		}
		parsed, err := spec.ParseBytes(runRow.WorkflowSpec)
		if err != nil {
			return clearLegNotMet, "approvers:spec_unparseable"
		}
		allowed, err := s.cfg.RoleResolver.CanApprove(ctx, forge.FromGitHubInstallationID(*runRow.InstallationID), gate.Approvers, parsed.Roles, subject)
		switch {
		case err != nil:
			if transientLeg == "" {
				transientLeg = "approvers:unavailable"
			}
		case !allowed:
			return clearLegNotMet, "approvers:not_listed"
		}
	}
	if transientLeg != "" {
		return clearLegTransient, transientLeg
	}
	return clearLegMet, "all_legs"
}
