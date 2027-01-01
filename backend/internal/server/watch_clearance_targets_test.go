package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// decideSeat attaches a seat through the memory store's normal Attach
// validation: a hold_dispatch grant carries a delay threshold, any other
// grant set carries none (X1).
func decideSeat(t *testing.T, grants ...string) watchseat.Seat {
	t.Helper()
	p := watchseat.AttachParams{Repository: "x/y", Grants: grants, TokenID: uuid.NewString(),
		AttachedBy: "github:op", CaptainSubject: "github:cap", ProofBasis: "test"}
	if watchseat.Holds(grants, watchseat.GrantHoldDispatch) {
		d := 45
		p.DelayThresholdMinutes = &d
	}
	seat, err := watchseat.NewMemoryRepository().Attach(context.Background(), p)
	if err != nil {
		t.Fatalf("attach seat: %v", err)
	}
	return seat
}

func grantedSeat(t *testing.T) watchseat.Seat {
	return decideSeat(t, watchseat.GrantHoldDispatch)
}

// codePairs is a finished pair set with one code pair per id.
func codePairs(ids ...uuid.UUID) watchClearancePairs {
	var p watchClearancePairs
	for _, id := range ids {
		p.Pairs = append(p.Pairs, watchClearancePair{RunID: id, Class: watchClearancePairCode, Paths: []string{"shared.go"}})
	}
	return p.finish()
}

// seedHoldRow seeds one hold row (set or cleared) for runID.
func (f *watchClearanceFixture) seedHoldRow(t *testing.T, runID uuid.UUID, category string, seq int64, payload map[string]any) {
	t.Helper()
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	rid := runID
	f.oa.mu.Lock()
	f.oa.seeded = append(f.oa.seeded, &audit.Entry{ID: uuid.New(), RunID: &rid, Category: category, Sequence: seq, Timestamp: time.Now().UTC(), Payload: b})
	f.oa.mu.Unlock()
}

// seedUntilMergedHold seeds an active hold on runID until names merges.
func (f *watchClearanceFixture) seedUntilMergedHold(t *testing.T, runID uuid.UUID, seq int64, names uuid.UUID) {
	t.Helper()
	f.seedHoldRow(t, runID, CategoryRunDispatchHoldSet, seq, map[string]any{
		"action": "set", "reason": "peer hold", "actor": "github:op",
		"until_merged": []map[string]any{{"ref": names.String(), "run_id": names.String()}},
	})
}

// seedClearanceEpisode seeds an active clearance-set episode of seat on
// runID; marker=false seeds a manual watch set instead.
func (f *watchClearanceFixture) seedClearanceEpisode(t *testing.T, runID uuid.UUID, seq int64, seat watchseat.Seat, marker bool) string {
	t.Helper()
	cid := uuid.NewString()
	p := map[string]any{
		"action": "set", "reason": watchClearanceHoldReason, "actor": "watch",
		"setter": map[string]any{"kind": dispatchHoldSetterWatch, "seat_id": seat.ID, "seat_generation": seat.Generation},
	}
	if marker {
		p["initiated_by"] = watchClearanceInitiatedBy
		p["trigger"] = watchClearanceTriggerPlanSubmitted
		p["clearance_id"] = cid
	}
	f.seedHoldRow(t, runID, CategoryRunDispatchHoldSet, seq, p)
	return cid
}

func (f *watchClearanceFixture) seedAuditRow(runID uuid.UUID, category string) {
	f.overlapClassSeedAudit(runID, category, 1, time.Now().UTC())
}

// stubPRState pins watchClearancePRState for the test.
func stubPRState(t *testing.T, state string) {
	t.Helper()
	prev := watchClearancePRState
	watchClearancePRState = func(context.Context, *Server, *run.Run) string { return state }
	t.Cleanup(func() { watchClearancePRState = prev })
}

func (f *watchClearanceFixture) decide(seat watchseat.Seat, subject *run.Run, pairs watchClearancePairs) watchClearanceDecision {
	return f.s.watchClearanceDecide(context.Background(), seat, subject, pairs)
}

func wantDecision(t *testing.T, d watchClearanceDecision, action, outcome, reason string, evidence ...string) {
	t.Helper()
	if d.Action != action || d.Outcome != outcome || d.Reason != reason {
		t.Fatalf("decision = %s/%s/%q, want %s/%s/%q (%+v)", d.Action, d.Outcome, d.Reason, action, outcome, reason, d)
	}
	for _, ev := range evidence {
		if !hasEvidence(d.Evidence, ev) {
			t.Fatalf("decision evidence = %v, want %q", d.Evidence, ev)
		}
	}
}

func watchClearanceSameIDs(got []uuid.UUID, want ...uuid.UUID) bool {
	if len(got) != len(want) {
		return false
	}
	have := map[uuid.UUID]bool{}
	for _, id := range got {
		have[id] = true
	}
	for _, id := range want {
		if !have[id] {
			return false
		}
	}
	return true
}

// R4: decomposition children map to their parent, deduplicated.
func TestWatchClearanceDecide_DecomposedPeerMapsToParent(t *testing.T) {
	f := newWatchClearanceFixture(t)
	subject := f.rr.seedRun()
	parent := f.rr.seedRun()
	c1, c2 := f.rr.seedRun(), f.rr.seedRun()
	c1.DecomposedFrom, c2.DecomposedFrom = &parent.ID, &parent.ID

	d := f.decide(grantedSeat(t), subject, codePairs(c1.ID, c2.ID))
	wantDecision(t, d, watchClearanceActionHold, watchClearanceOutcomeHoldRecommended, "")
	if !watchClearanceSameIDs(d.Targets, parent.ID) {
		t.Fatalf("targets = %v, want only the parent %s", d.Targets, parent.ID)
	}
	if !watchClearanceSameIDs(d.Reciprocity, parent.ID, c1.ID, c2.ID) {
		t.Fatalf("reciprocity = %v, want parent and both children", d.Reciprocity)
	}
	if d.Setter == nil || d.Setter.Kind != dispatchHoldSetterWatch || d.OverlapKey == "" {
		t.Fatalf("setter %+v / overlap key %q not stamped", d.Setter, d.OverlapKey)
	}
}

// A valid same-partition lineage refusal excludes. A foreign row is unknown.
func TestWatchClearanceDecide_ResolverRefusalExcluded(t *testing.T) {
	f := newWatchClearanceFixture(t)
	subject, peer := f.rr.seedRun(), f.rr.seedRun()
	subject.ParentRunID = &peer.ID
	d := f.decide(grantedSeat(t), subject, codePairs(peer.ID))
	wantDecision(t, d, watchClearanceActionNone, watchClearanceOutcomeClearance, "")
	if !watchClearanceSameIDs(d.ExcludedTargets, peer.ID) || len(d.StaleTargets) != 0 || len(d.Targets) != 0 {
		t.Fatalf("excluded %v stale %v targets %v, want only excluded [%s]", d.ExcludedTargets, d.StaleTargets, d.Targets, peer.ID)
	}
}

// W4: the PR evidence reads open (stubbed, so it does not pre-empt) while
// the target has merged, so the resolver answers already_merged: stale.
func TestWatchClearanceDecide_AllMergedPeer(t *testing.T) {
	f := newWatchClearanceFixture(t)
	stubPRState(t, overlapPRStateOpen)
	subject, peer := f.rr.seedRun(), f.rr.seedRun()
	f.seedAuditRow(peer.ID, CategoryPRMerged)
	d := f.decide(grantedSeat(t), subject, codePairs(peer.ID))
	wantDecision(t, d, watchClearanceActionNone, watchClearanceOutcomeStale, "")
	if !watchClearanceSameIDs(d.StaleTargets, peer.ID) || len(d.ExcludedTargets) != 0 || len(d.Targets) != 0 {
		t.Fatalf("stale %v excluded %v targets %v, want only stale [%s]", d.StaleTargets, d.ExcludedTargets, d.Targets, peer.ID)
	}
}

// W4: cannot_merge (a cancelled target whose PR evidence reads open) is stale.
func TestWatchClearanceDecide_CannotMergeTarget(t *testing.T) {
	f := newWatchClearanceFixture(t)
	subject, peer := f.rr.seedRun(), f.rr.seedRun()
	url := "https://github.com/x/y/pull/7"
	peer.PullRequestURL, peer.State = &url, run.StateCancelled
	d := f.decide(grantedSeat(t), subject, codePairs(peer.ID))
	wantDecision(t, d, watchClearanceActionNone, watchClearanceOutcomeStale, "")
	if !watchClearanceSameIDs(d.StaleTargets, peer.ID) || len(d.ExcludedTargets) != 0 {
		t.Fatalf("stale %v excluded %v, want only stale [%s]", d.StaleTargets, d.ExcludedTargets, peer.ID)
	}
}

// overlapPREvidence moves a merged or closed target to stale before the
// resolver; a stale target with an untenanted peer counted is not all-stale.
func TestWatchClearanceDecide_PREvidenceStale(t *testing.T) {
	for _, category := range []string{CategoryPRMerged, CategoryPRClosedWithoutMerge} {
		t.Run(category, func(t *testing.T) {
			f := newWatchClearanceFixture(t)
			subject, peer := f.rr.seedRun(), f.rr.seedRun()
			f.seedAuditRow(peer.ID, category)
			d := f.decide(grantedSeat(t), subject, codePairs(peer.ID))
			wantDecision(t, d, watchClearanceActionNone, watchClearanceOutcomeStale, "")
			if !watchClearanceSameIDs(d.StaleTargets, peer.ID) {
				t.Fatalf("stale = %v, want [%s]", d.StaleTargets, peer.ID)
			}

			pairs := codePairs(peer.ID)
			pairs.UntenantedPeers = 1
			pairs = pairs.finish()
			d = f.decide(grantedSeat(t), subject, pairs)
			wantDecision(t, d, watchClearanceActionNone, watchClearanceOutcomeHoldWithheld, watchClearanceReasonUntenantedPeerOnly, watchClearanceEvidenceUntenantedPeer)
		})
	}
}

// More than untilMergedMaxTargets live targets: a recommendation with the
// overflow count; no hold is possible.
func TestWatchClearanceDecide_MoreThanTenPeers(t *testing.T) {
	f := newWatchClearanceFixture(t)
	subject := f.rr.seedRun()
	var ids []uuid.UUID
	for i := 0; i < untilMergedMaxTargets+1; i++ {
		ids = append(ids, f.rr.seedRun().ID)
	}
	d := f.decide(grantedSeat(t), subject, codePairs(ids...))
	wantDecision(t, d, watchClearanceActionNone, watchClearanceOutcomeHoldRecommended, watchClearanceReasonTargetOverflow)
	if d.Overflow != 1 || len(d.Targets) != untilMergedMaxTargets || d.Setter != nil {
		t.Fatalf("overflow %d targets %d setter %+v, want 1, %d, nil", d.Overflow, len(d.Targets), d.Setter, untilMergedMaxTargets)
	}
}

// Only untenanted peers overlap: withheld, and nothing names a peer.
func TestWatchClearanceDecide_UntenantedOnly(t *testing.T) {
	f := newWatchClearanceFixture(t)
	subject := f.rr.seedRun()
	d := f.decide(grantedSeat(t), subject, watchClearancePairs{UntenantedPeers: 2}.finish())
	wantDecision(t, d, watchClearanceActionNone, watchClearanceOutcomeHoldWithheld, watchClearanceReasonUntenantedPeerOnly, watchClearanceEvidenceUntenantedPeer)
	if d.UntenantedPeers != 2 || len(d.Targets)+len(d.StaleTargets)+len(d.ExcludedTargets)+len(d.Reciprocity) != 0 {
		t.Fatalf("decision names runs or loses the count: %+v", d)
	}
}

// Every unreadable target state is unknown/target_state_unknown, never a
// clearance or a stale answer.
func TestWatchClearanceDecide_TargetStateUnknown(t *testing.T) {
	for name, setup := range map[string]func(t *testing.T, f *watchClearanceFixture, peer *run.Run){
		"peer read fails": func(_ *testing.T, f *watchClearanceFixture, peer *run.Run) { f.rr.failGetRun = peer.ID },
		"parent missing": func(_ *testing.T, f *watchClearanceFixture, peer *run.Run) {
			missing := uuid.New()
			peer.DecomposedFrom = &missing
		},
		"decomposition walk past its bound": func(_ *testing.T, f *watchClearanceFixture, peer *run.Run) {
			cur := peer
			for i := 0; i <= retryPlanChainDepth; i++ {
				next := f.rr.seedRun()
				cur.DecomposedFrom = &next.ID
				cur = next
			}
		},
		"PR evidence unreadable": func(_ *testing.T, f *watchClearanceFixture, peer *run.Run) {
			f.overlapClassFailCategory(peer.ID, CategoryPRMerged)
		},
		"resolver error": func(t *testing.T, f *watchClearanceFixture, peer *run.Run) {
			stubPRState(t, overlapPRStateOpen)
			f.overlapClassFailCategory(peer.ID, CategoryPRMerged)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWatchClearanceFixture(t)
			subject, peer := f.rr.seedRun(), f.rr.seedRun()
			setup(t, f, peer)
			d := f.decide(grantedSeat(t), subject, codePairs(peer.ID))
			wantDecision(t, d, watchClearanceActionNone, watchClearanceOutcomeUnknown, "", watchClearanceEvidenceTargetStateUnknown)
		})
	}
}

// watchClearanceLateFailRepo fails GetRun for failID after allow reads, so a
// read the admission already made succeeds and the reciprocity walk's fails.
type watchClearanceLateFailRepo struct {
	*overlapRunRepo
	failID uuid.UUID
	allow  int
}

func (r *watchClearanceLateFailRepo) GetRun(ctx context.Context, id uuid.UUID) (*run.Run, error) {
	if id == r.failID {
		if r.allow <= 0 {
			return nil, errors.New("injected late get run failure")
		}
		r.allow--
	}
	return r.overlapRunRepo.GetRun(ctx, id)
}

// An unreadable hold chain or lineage link in the reciprocity check is
// unknown, never a hold.
func TestWatchClearanceDecide_PeerHoldUnreadable(t *testing.T) {
	for name, setup := range map[string]func(f *watchClearanceFixture, subject, peer *run.Run){
		"peer chain": func(f *watchClearanceFixture, _, peer *run.Run) {
			f.overlapClassFailCategory(peer.ID, CategoryRunDispatchHoldSet)
		},
		"peer ancestor read": func(f *watchClearanceFixture, _, peer *run.Run) {
			a := f.rr.seedRun()
			peer.ParentRunID = &a.ID
			// The resolver's lineage walk reads the ancestor once first.
			f.s.cfg.RunRepo = &watchClearanceLateFailRepo{overlapRunRepo: f.rr, failID: a.ID, allow: 1}
		},
		"subject ancestor read": func(f *watchClearanceFixture, subject, _ *run.Run) {
			a := f.rr.seedRun()
			subject.ParentRunID = &a.ID
			// The resolver's lineage walk reads the ancestor once and
			// admitWatchSet's twice first.
			f.s.cfg.RunRepo = &watchClearanceLateFailRepo{overlapRunRepo: f.rr, failID: a.ID, allow: 3}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWatchClearanceFixture(t)
			subject, peer := f.rr.seedRun(), f.rr.seedRun()
			setup(f, subject, peer)
			d := f.decide(grantedSeat(t), subject, codePairs(peer.ID))
			wantDecision(t, d, watchClearanceActionNone, watchClearanceOutcomeUnknown, "", watchClearanceEvidencePeerHoldUnreadable)
		})
	}
}

// X1: a seat attached through normal validation without hold_dispatch has
// no delay threshold; it reaches hold_recommended/no_grant, never the
// seat_unverifiable admitWatchSet would answer, also on a hotfix or an
// unresolved lineage (the recommendation applies; no hold is possible).
func TestWatchClearanceDecide_NoGrantRoutesToRecommend(t *testing.T) {
	seat := decideSeat(t, watchseat.GrantAllStop)
	if seat.DelayThresholdMinutes != nil || seat.Holds(watchseat.GrantHoldDispatch) {
		t.Fatalf("fixture seat = %+v, want no grant and no threshold", seat)
	}
	for name, setup := range map[string]func(f *watchClearanceFixture, subject *run.Run){
		"plain":  func(*watchClearanceFixture, *run.Run) {},
		"hotfix": func(f *watchClearanceFixture, subject *run.Run) { f.link(subject.ID, uuid.New(), true) },
		"lineage": func(_ *watchClearanceFixture, subject *run.Run) {
			missing := uuid.New()
			subject.ParentRunID = &missing
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWatchClearanceFixture(t)
			subject, peer := f.rr.seedRun(), f.rr.seedRun()
			setup(f, subject)
			d := f.decide(seat, subject, codePairs(peer.ID))
			wantDecision(t, d, watchClearanceActionNone, watchClearanceOutcomeHoldRecommended, watchClearanceReasonNoGrant)
			if d.Setter != nil || !watchClearanceSameIDs(d.Targets, peer.ID) {
				t.Fatalf("setter %+v targets %v, want no setter and the target", d.Setter, d.Targets)
			}
		})
	}
}

// V2, L2: the fail-closed admission table, one row per code.
func TestWatchClearanceAdmissionOutcome(t *testing.T) {
	for code, want := range map[string][3]string{
		watchHoldCodeHotfixItem:         {watchClearanceOutcomeHoldWithheld, watchClearanceReasonHotfixLineage, ""},
		watchHoldCodeSeatUnverifiable:   {watchClearanceOutcomeHoldWithheld, watchClearanceReasonSeatUnverifiable, ""},
		watchHoldCodeLineageUnresolved:  {watchClearanceOutcomeUnknown, "", watchClearanceEvidenceLineageUnresolved},
		watchHoldCodeLineageUnavailable: {watchClearanceOutcomeUnknown, "", watchClearanceEvidenceLineageUnavailable},
		watchHoldCodeReleaseRequired:    {watchClearanceOutcomeUnknown, "", watchClearanceEvidenceAdmissionRefused},
		watchHoldCodeEvidenceRequired:   {watchClearanceOutcomeUnknown, "", watchClearanceEvidenceAdmissionRefused},
		"watch_hold_some_future_code":   {watchClearanceOutcomeUnknown, "", watchClearanceEvidenceAdmissionRefused},
	} {
		o, r, e := watchClearanceAdmissionOutcome(&watchHoldRefusal{Status: http.StatusConflict, Code: code})
		if [3]string{o, r, e} != want {
			t.Errorf("%s: got %s/%q/%q, want %v", code, o, r, e, want)
		}
	}
}

// The admission table driven through decide on the memory store: a seat
// holding the grant with no delay threshold (hand-built: Attach refuses it),
// a hotfix subject and an unresolved subject lineage commit nothing.
func TestWatchClearanceDecide_AdmissionRefusals(t *testing.T) {
	noThreshold := grantedSeat(t)
	noThreshold.DelayThresholdMinutes = nil
	for name, c := range map[string]struct {
		seat     watchseat.Seat
		setup    func(f *watchClearanceFixture, subject *run.Run)
		outcome  string
		reason   string
		evidence string
	}{
		"nil delay threshold": {noThreshold, func(*watchClearanceFixture, *run.Run) {}, watchClearanceOutcomeHoldWithheld, watchClearanceReasonSeatUnverifiable, ""},
		"hotfix subject": {grantedSeat(t), func(f *watchClearanceFixture, subject *run.Run) { f.link(subject.ID, uuid.New(), true) },
			watchClearanceOutcomeHoldWithheld, watchClearanceReasonHotfixLineage, ""},
		"unresolved lineage": {grantedSeat(t), func(_ *watchClearanceFixture, subject *run.Run) {
			missing := uuid.New()
			subject.ParentRunID = &missing
		},
			watchClearanceOutcomeUnknown, "", watchClearanceEvidenceLineageUnresolved},
		"unavailable lineage": {grantedSeat(t), func(f *watchClearanceFixture, _ *run.Run) { f.s.cfg.CampaignRepo = nil },
			watchClearanceOutcomeUnknown, "", watchClearanceEvidenceLineageUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWatchClearanceFixture(t)
			subject, peer := f.rr.seedRun(), f.rr.seedRun()
			c.setup(f, subject)
			d := f.decide(c.seat, subject, codePairs(peer.ID))
			if c.evidence != "" {
				wantDecision(t, d, watchClearanceActionNone, c.outcome, c.reason, c.evidence)
			} else {
				wantDecision(t, d, watchClearanceActionNone, c.outcome, c.reason)
			}
			if c.outcome == watchClearanceOutcomeHoldWithheld && !watchClearanceSameIDs(d.Targets, peer.ID) {
				t.Fatalf("%s lost live target %s: %v", c.reason, peer.ID, d.Targets)
			}
			if d.Setter != nil {
				t.Fatalf("setter stamped on a refused admission: %+v", d.Setter)
			}
		})
	}
}

// R3, V5: an active episode held until the subject (or an ancestor of it)
// merges, on any run of the reciprocity set, is reciprocal.
func TestWatchClearanceDecide_ReciprocalPredicate(t *testing.T) {
	for name, setup := range map[string]func(f *watchClearanceFixture, subject, peer *run.Run) (holder, names uuid.UUID){
		"on the peer": func(_ *watchClearanceFixture, subject, peer *run.Run) (uuid.UUID, uuid.UUID) {
			return peer.ID, subject.ID
		},
		"on the peer's ancestor": func(f *watchClearanceFixture, subject, peer *run.Run) (uuid.UUID, uuid.UUID) {
			a := f.rr.seedRun()
			peer.ParentRunID = &a.ID
			return a.ID, subject.ID
		},
		"on the mapped parent target": func(f *watchClearanceFixture, subject, peer *run.Run) (uuid.UUID, uuid.UUID) {
			p := f.rr.seedRun()
			peer.DecomposedFrom = &p.ID
			return p.ID, subject.ID
		},
		"on a peer that is a decomposition child of the target": func(f *watchClearanceFixture, subject, peer *run.Run) (uuid.UUID, uuid.UUID) {
			p := f.rr.seedRun()
			peer.DecomposedFrom = &p.ID
			return peer.ID, subject.ID
		},
		"naming the subject's ancestor": func(f *watchClearanceFixture, subject, peer *run.Run) (uuid.UUID, uuid.UUID) {
			a := f.rr.seedRun()
			subject.ParentRunID = &a.ID
			return peer.ID, a.ID
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWatchClearanceFixture(t)
			subject, peer := f.rr.seedRun(), f.rr.seedRun()
			holder, names := setup(f, subject, peer)
			f.seedUntilMergedHold(t, holder, 5, names)
			d := f.decide(grantedSeat(t), subject, codePairs(peer.ID))
			wantDecision(t, d, watchClearanceActionNone, watchClearanceOutcomeHoldRecommended, watchClearanceReasonReciprocalHold)
		})
	}

	// Not reciprocal: an episode naming an unrelated run, and a cleared one.
	f := newWatchClearanceFixture(t)
	subject, peer, other := f.rr.seedRun(), f.rr.seedRun(), f.rr.seedRun()
	f.seedUntilMergedHold(t, peer.ID, 5, other.ID)
	d := f.decide(grantedSeat(t), subject, codePairs(peer.ID))
	wantDecision(t, d, watchClearanceActionHold, watchClearanceOutcomeHoldRecommended, "")

	f = newWatchClearanceFixture(t)
	subject, peer = f.rr.seedRun(), f.rr.seedRun()
	f.seedUntilMergedHold(t, peer.ID, 5, subject.ID)
	f.seedHoldRow(t, peer.ID, CategoryRunDispatchHoldCleared, 6, map[string]any{"action": "clear", "reason": "done", "actor": "github:op", "clears_set_sequence": 5})
	d = f.decide(grantedSeat(t), subject, codePairs(peer.ID))
	wantDecision(t, d, watchClearanceActionHold, watchClearanceOutcomeHoldRecommended, "")
}

// The pure predicate the locked commit re-applies on its own transaction.
func TestWatchClearanceReciprocal(t *testing.T) {
	subject := uuid.New()
	set := func(seq int64, names string) *audit.Entry {
		b, _ := json.Marshal(map[string]any{"action": "set", "reason": "r", "until_merged": []map[string]any{{"ref": names, "run_id": names}}})
		return &audit.Entry{Sequence: seq, Payload: b, Category: CategoryRunDispatchHoldSet}
	}
	self := map[uuid.UUID]struct{}{subject: {}}
	now := time.Now()
	if !watchClearanceReciprocal(runDispatchChain{sets: []*audit.Entry{set(1, subject.String())}}, self, now) {
		t.Error("active episode naming the subject: not reciprocal")
	}
	if watchClearanceReciprocal(runDispatchChain{sets: []*audit.Entry{set(1, uuid.NewString())}}, self, now) {
		t.Error("episode naming another run: reciprocal")
	}
	if watchClearanceReciprocal(runDispatchChain{sets: []*audit.Entry{{Sequence: 1, Payload: []byte("{")}}}, self, now) {
		t.Error("malformed set payload: reciprocal")
	}
	if watchClearanceReciprocal(runDispatchChain{}, self, now) {
		t.Error("no episode: reciprocal")
	}
}

// X4: unknown beats clearance_stale, hold and release.
func TestWatchClearanceDecide_UnknownPrecedence(t *testing.T) {
	unknownEntry := watchClearancePair{Class: watchClearancePairUnknown, Evidence: []string{watchClearanceEvidenceScanTruncated}}
	seat := grantedSeat(t)
	for name, setup := range map[string]func(f *watchClearanceFixture, subject *run.Run) watchClearancePairs{
		"unknown pair alone": func(*watchClearanceFixture, *run.Run) watchClearancePairs {
			return watchClearancePairs{Pairs: []watchClearancePair{unknownEntry}}.finish()
		},
		"unknown plus all-stale targets": func(f *watchClearanceFixture, _ *run.Run) watchClearancePairs {
			peer := f.rr.seedRun()
			f.seedAuditRow(peer.ID, CategoryPRMerged)
			p := codePairs(peer.ID)
			p.Pairs = append(p.Pairs, unknownEntry)
			return p.finish()
		},
		"unknown plus a confirmed code overlap": func(f *watchClearanceFixture, _ *run.Run) watchClearancePairs {
			p := codePairs(f.rr.seedRun().ID)
			p.Pairs = append(p.Pairs, unknownEntry)
			return p.finish()
		},
		"unknown while a releasable episode is active": func(f *watchClearanceFixture, subject *run.Run) watchClearancePairs {
			f.seedClearanceEpisode(t, subject.ID, 3, seat, true)
			return watchClearancePairs{Pairs: []watchClearancePair{unknownEntry}}.finish()
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWatchClearanceFixture(t)
			subject := f.rr.seedRun()
			d := f.decide(seat, subject, setup(f, subject))
			wantDecision(t, d, watchClearanceActionNone, watchClearanceOutcomeUnknown, "", watchClearanceEvidenceScanTruncated)
			if d.EpisodeSetSequence != 0 || d.Setter != nil {
				t.Fatalf("unknown decision carries an act: %+v", d)
			}
		})
	}
}

// R5: a clear verdict releases the subject's own clearance episode, and only
// that; clearance_stale never releases (X4).
func TestWatchClearanceDecide_Release(t *testing.T) {
	seat := grantedSeat(t)
	t.Run("clearance releases a clearance episode", func(t *testing.T) {
		f := newWatchClearanceFixture(t)
		subject := f.rr.seedRun()
		cid := f.seedClearanceEpisode(t, subject.ID, 4, seat, true)
		d := f.decide(seat, subject, watchClearancePairs{}.finish())
		wantDecision(t, d, watchClearanceActionRelease, watchClearanceOutcomeClearance, "")
		if d.EpisodeSetSequence != 4 || d.EpisodeClearanceID != cid {
			t.Fatalf("episode %d/%q, want 4/%q", d.EpisodeSetSequence, d.EpisodeClearanceID, cid)
		}
	})
	t.Run("docs_only overlap still releases", func(t *testing.T) {
		f := newWatchClearanceFixture(t)
		subject := f.rr.seedRun()
		f.seedClearanceEpisode(t, subject.ID, 4, seat, true)
		pairs := watchClearancePairs{Pairs: []watchClearancePair{{RunID: uuid.New(), Class: watchClearancePairDocsOnly, Paths: []string{"docs/a.md"}}}}.finish()
		wantDecision(t, f.decide(seat, subject, pairs), watchClearanceActionRelease, watchClearanceOutcomeClearance, "")
	})
	t.Run("manual watch set is not released", func(t *testing.T) {
		f := newWatchClearanceFixture(t)
		subject := f.rr.seedRun()
		f.seedClearanceEpisode(t, subject.ID, 4, seat, false)
		wantDecision(t, f.decide(seat, subject, watchClearancePairs{}.finish()), watchClearanceActionNone, watchClearanceOutcomeClearance, "")
	})
	t.Run("stale verdict does not release", func(t *testing.T) {
		f := newWatchClearanceFixture(t)
		subject, peer := f.rr.seedRun(), f.rr.seedRun()
		f.seedClearanceEpisode(t, subject.ID, 4, seat, true)
		f.seedAuditRow(peer.ID, CategoryPRMerged)
		wantDecision(t, f.decide(seat, subject, codePairs(peer.ID)), watchClearanceActionNone, watchClearanceOutcomeStale, "")
	})
	t.Run("unreadable subject chain is unknown", func(t *testing.T) {
		f := newWatchClearanceFixture(t)
		subject := f.rr.seedRun()
		f.overlapClassFailCategory(subject.ID, CategoryRunDispatchHoldSet)
		wantDecision(t, f.decide(seat, subject, watchClearancePairs{}.finish()), watchClearanceActionNone, watchClearanceOutcomeUnknown, "", watchClearanceEvidencePeerHoldUnreadable)
	})
	t.Run("nil audit repository is unknown", func(t *testing.T) {
		f := newWatchClearanceFixture(t)
		subject := f.rr.seedRun()
		f.s.cfg.AuditRepo = nil
		wantDecision(t, f.decide(seat, subject, watchClearancePairs{}.finish()), watchClearanceActionNone, watchClearanceOutcomeUnknown, "", watchClearanceEvidencePeerHoldUnreadable)
	})
}

// The overlap key is a function of the target set only.
func TestWatchClearanceDecide_OverlapKeyIgnoresReasonAndCounts(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	if watchClearanceOverlapKey([]uuid.UUID{a, b}) != watchClearanceOverlapKey([]uuid.UUID{b, a}) {
		t.Error("key depends on target order")
	}
	if watchClearanceOverlapKey([]uuid.UUID{a}) == watchClearanceOverlapKey([]uuid.UUID{a, b}) {
		t.Error("key ignores the target set")
	}
	if watchClearanceOverlapKey(nil) != "" {
		t.Error("no targets: key not empty")
	}

	f := newWatchClearanceFixture(t)
	subject, peer := f.rr.seedRun(), f.rr.seedRun()
	pairs := codePairs(peer.ID)
	held := f.decide(grantedSeat(t), subject, pairs)
	pairs.Pairs[0].Paths = []string{"a.go", "b.go", "c.go"}
	pairs.UntenantedPeers = 3
	recommended := f.decide(decideSeat(t, watchseat.GrantAllStop), subject, pairs.finish())
	if held.Reason == recommended.Reason || held.OverlapKey == "" || held.OverlapKey != recommended.OverlapKey {
		t.Fatalf("keys %q (%q) vs %q (%q): want equal across reason and counts", held.OverlapKey, held.Reason, recommended.OverlapKey, recommended.Reason)
	}
}

// Return a different row on a chosen lookup, even though the list and
// previous reads were valid. All other lookups reach the real fixture.
type watchClearanceMappingRepo struct {
	*overlapRunRepo
	id          uuid.UUID
	on          int
	replacement *run.Run
	calls       int
	lookups     []uuid.UUID
}

func (r *watchClearanceMappingRepo) GetRun(ctx context.Context, id uuid.UUID) (*run.Run, error) {
	r.lookups = append(r.lookups, id)
	if id == r.id {
		r.calls++
		if r.calls == r.on {
			return r.replacement, nil
		}
	}
	return r.overlapRunRepo.GetRun(ctx, id)
}

type watchClearanceBoundaryAudit struct {
	*overlapClassAuditFake
	reads, holds []uuid.UUID
}

func (a *watchClearanceBoundaryAudit) ListForRunByCategory(ctx context.Context, id uuid.UUID, category string) ([]*audit.Entry, error) {
	a.reads = append(a.reads, id)
	if category == CategoryRunDispatchHoldSet {
		a.holds = append(a.holds, id)
	}
	return a.overlapClassAuditFake.ListForRunByCategory(ctx, id, category)
}

func TestWatchClearanceTargetBoundary(t *testing.T) {
	// Without admission, a foreign mapping reaches the PR chain even when
	// the resolver would later refuse it or the PR is already merged.
	for _, tc := range []struct {
		name, account, targetAccount string
	}{
		{"foreign account", "a", "b"},
		{"null target", "a", ""},
		{"null subject", "", "a"},
		{"repository", "", ""},
		{"wrong UUID", "", ""},
		{"nil row", "", ""},
		{"zero UUID", "", ""},
		{"foreign intermediate", "a", "b"},
		{"foreign stale", "a", "b"},
		{"foreign excluded", "a", "b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWatchClearanceFixture(t)
			subject, peer, parent := f.rr.seedRun(), f.rr.seedRun(), f.rr.seedRun()
			subject.AccountID, peer.AccountID, parent.AccountID = tc.account, tc.account, tc.targetAccount
			peer.DecomposedFrom = &parent.ID
			switch tc.name {
			case "repository":
				parent.Repo = "other/repo"
			case "wrong UUID":
				wrong := f.rr.seedRun()
				f.s.cfg.RunRepo = &watchClearanceMappingRepo{overlapRunRepo: f.rr, id: parent.ID, on: 1, replacement: wrong}
			case "nil row":
				f.s.cfg.RunRepo = &watchClearanceMappingRepo{overlapRunRepo: f.rr, id: parent.ID, on: 1}
			case "zero UUID":
				parent.ID = uuid.Nil
				f.s.cfg.RunRepo = &watchClearanceMappingRepo{overlapRunRepo: f.rr, id: uuid.Nil, on: 1, replacement: parent}
			case "foreign intermediate":
				root := f.rr.seedRun()
				root.AccountID = tc.account
				parent.DecomposedFrom = &root.ID
			case "foreign stale":
				f.seedAuditRow(parent.ID, CategoryPRMerged)
			case "foreign excluded":
				subject.ParentRunID = &parent.ID
			}
			spy := &watchClearanceBoundaryAudit{overlapClassAuditFake: f.oa}
			f.s.cfg.AuditRepo = spy
			pairs := codePairs(peer.ID)
			d := f.decide(grantedSeat(t), subject, pairs)
			if len(spy.reads) != 0 {
				t.Fatalf("PR or hold read before admission: %v", spy.reads)
			}
			wantDecision(t, d, "none", "unknown", "", "target_state_unknown")
			row := watchClearanceAnsweredFrom(subject.ID, "plan_submitted", "", 1, pairs, watchClearanceAdvisory(d), watchClearanceCommitResult{})
			if len(row.LiveTargets)+len(row.StaleTargets)+len(row.ExcludedTargets) != 0 || len(row.CodeOverlaps) != 1 || row.CodeOverlaps[0].RunID != peer.ID {
				t.Fatalf("unsafe target mapping %+v", row)
			}
		})
	}

	t.Run("foreign peer on first mapping", func(t *testing.T) {
		f := newWatchClearanceFixture(t)
		subject, peer := f.rr.seedRun(), f.rr.seedRun()
		peer.Repo = "other/repo"
		spy := &watchClearanceBoundaryAudit{overlapClassAuditFake: f.oa}
		f.s.cfg.AuditRepo = spy
		d := f.decide(grantedSeat(t), subject, codePairs(peer.ID))
		if len(spy.reads) != 0 || len(d.ExcludedTargets) != 0 {
			t.Fatalf("foreign peer read or excluded: %v, %+v", spy.reads, d)
		}
		wantDecision(t, d, "none", "unknown", "", "target_state_unknown")
	})

	t.Run("missing run store", func(t *testing.T) {
		f := newWatchClearanceFixture(t)
		subject, peer := f.rr.seedRun(), f.rr.seedRun()
		f.s.cfg.RunRepo = nil
		spy := &watchClearanceBoundaryAudit{overlapClassAuditFake: f.oa}
		f.s.cfg.AuditRepo = spy
		d := f.decide(grantedSeat(t), subject, codePairs(peer.ID))
		if len(spy.reads) != 0 {
			t.Fatalf("read PR evidence without a run store: %v", spy.reads)
		}
		wantDecision(t, d, "none", "unknown", "", "target_state_unknown")
	})

	t.Run("reciprocity hop limit", func(t *testing.T) {
		f := newWatchClearanceFixture(t)
		subject, peer := f.rr.seedRun(), f.rr.seedRun()
		repo := &watchClearanceMappingRepo{overlapRunRepo: f.rr}
		cur := peer
		var want []uuid.UUID
		for range retryPlanChainDepth {
			next := f.rr.seedRun()
			cur.ParentRunID = &next.ID
			want = append(want, next.ID)
			cur = next
		}
		extra := f.rr.seedRun()
		cur.ParentRunID = &extra.ID
		reads := watchClearanceRunReads{Repository: repo, subject: subject}
		ids, err := reads.watchClearanceAncestors(t.Context(), peer)
		if err == nil || len(ids) != 0 || !slices.Equal(repo.lookups, want) {
			t.Fatalf("incomplete walk returned %v, err %v, read %v, want only %v", ids, err, repo.lookups, want)
		}
	})

	t.Run("resolver pins checked target", func(t *testing.T) {
		f := newWatchClearanceFixture(t)
		subject, peer := f.rr.seedRun(), f.rr.seedRun()
		changed := *peer
		changed.Repo = "other/repo"
		repo := &watchClearanceMappingRepo{overlapRunRepo: f.rr, id: peer.ID, on: 2, replacement: &changed}
		f.s.cfg.RunRepo = repo
		d := f.decide(decideSeat(t, watchseat.GrantAllStop), subject, codePairs(peer.ID))
		if repo.calls != 1 || !watchClearanceSameIDs(d.Targets, peer.ID) {
			t.Fatalf("resolver looked up target %d times, live %v", repo.calls, d.Targets)
		}
		wantDecision(t, d, "none", "hold_recommended", "no_grant")
	})

	t.Run("resolver foreign ancestor", func(t *testing.T) {
		f := newWatchClearanceFixture(t)
		subject, peer, ancestor := f.rr.seedRun(), f.rr.seedRun(), f.rr.seedRun()
		peer.ParentRunID = &ancestor.ID
		ancestor.Repo = "other/repo"
		d := f.decide(decideSeat(t, watchseat.GrantAllStop), subject, codePairs(peer.ID))
		wantDecision(t, d, "none", "unknown", "", "target_state_unknown")
	})

	for _, name := range []string{"peer reread", "peer ancestor", "subject ancestor", "missing ancestor", "depth"} {
		t.Run(name, func(t *testing.T) {
			f := newWatchClearanceFixture(t)
			subject, peer := f.rr.seedRun(), f.rr.seedRun()
			// A valid local peer is read once before reciprocity. Its
			// ordinary parent is read by the merge resolver first.
			id, on := peer.ID, 2
			switch name {
			case "peer ancestor":
				ancestor := f.rr.seedRun()
				peer.ParentRunID = &ancestor.ID
				id = ancestor.ID
			case "subject ancestor":
				ancestor := f.rr.seedRun()
				subject.ParentRunID = &ancestor.ID
				id, on = ancestor.ID, 4 // resolver, campaign and lineage root first
			case "missing ancestor":
				id = uuid.New()
				peer.ParentRunID = &id
			case "depth":
				cur := peer
				for i := 0; i <= retryPlanChainDepth; i++ {
					next := f.rr.seedRun()
					cur.ParentRunID = &next.ID
					cur = next
				}
			}
			if name != "missing ancestor" && name != "depth" {
				foreign := &run.Run{ID: id, Repo: subject.Repo, AccountID: "elsewhere"}
				f.s.cfg.RunRepo = &watchClearanceMappingRepo{overlapRunRepo: f.rr, id: id, on: on, replacement: foreign}
			}
			spy := &watchClearanceBoundaryAudit{overlapClassAuditFake: f.oa}
			f.s.cfg.AuditRepo = spy
			d := f.decide(grantedSeat(t), subject, codePairs(peer.ID))
			if len(spy.holds) != 0 || len(d.Reciprocity) != 0 {
				t.Fatalf("unverified reciprocal hold reads %v, set %v", spy.holds, d.Reciprocity)
			}
			wantDecision(t, d, "none", "unknown", "", "peer_hold_unreadable")
		})
	}

	t.Run("two peers one live parent", func(t *testing.T) {
		f := newWatchClearanceFixture(t)
		subject, parent, one, two := f.rr.seedRun(), f.rr.seedRun(), f.rr.seedRun(), f.rr.seedRun()
		one.DecomposedFrom, two.DecomposedFrom = &parent.ID, &parent.ID
		pairs := codePairs(one.ID, two.ID)
		d := watchClearanceAdvisory(f.decide(grantedSeat(t), subject, pairs))
		row := watchClearanceAnsweredFrom(subject.ID, "plan_submitted", "", 1, pairs, d, watchClearanceCommitResult{})
		if len(row.CodeOverlaps) != 2 || !watchClearanceSameIDs(row.LiveTargets, parent.ID) || row.Reason != "automatic_holds_unavailable" {
			t.Fatalf("expected two peers and one recommended parent: %+v", row)
		}
	})
}
