package server

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/scopeamendment"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// watchClearanceFixture is the overlap fixture plus a campaign item map.
type watchClearanceFixture struct {
	*overlapFixture
	cmp *watchHoldPolicyCampaignRepo
}

func newWatchClearanceFixture(t *testing.T) *watchClearanceFixture {
	t.Helper()
	f := &watchClearanceFixture{overlapFixture: newOverlapFixture(t), cmp: &watchHoldPolicyCampaignRepo{byRun: map[uuid.UUID][]*campaign.Item{}}}
	f.s.cfg.CampaignRepo = f.cmp
	return f
}

func (f *watchClearanceFixture) link(runID, campaignID uuid.UUID, hotfix bool) {
	it := &campaign.Item{ID: uuid.New(), CampaignID: campaignID, RunID: &runID}
	if hotfix {
		it.Expedite = &campaign.Expedite{Kind: campaign.ExpediteKindHotfix}
	}
	f.cmp.byRun[runID] = append(f.cmp.byRun[runID], it)
}

// pairs resolves subject's strict scope and classifies its pairs.
func (f *watchClearanceFixture) pairs(t *testing.T, subject *run.Run) watchClearancePairs {
	t.Helper()
	set, ev := f.s.clearanceResolveScope(context.Background(), subject)
	if ev != "" {
		t.Fatalf("subject scope evidence = %q", ev)
	}
	return f.s.watchClearancePairs(context.Background(), subject, set)
}

func pairFor(p watchClearancePairs, id uuid.UUID) *watchClearancePair {
	for i := range p.Pairs {
		if p.Pairs[i].RunID == id {
			return &p.Pairs[i]
		}
	}
	return nil
}

func hasEvidence(evidence []string, want string) bool {
	for _, e := range evidence {
		if e == want {
			return true
		}
	}
	return false
}

func TestWatchClearancePairs_CrossCampaignCode(t *testing.T) {
	f := newWatchClearanceFixture(t)
	subject := f.seedPlannedRun(t, run.StateRunning, overlapPlan("shared.go", "a.go"))
	peer := f.seedPlannedRun(t, run.StateRunning, overlapPlan("shared.go", "b.go"))
	f.link(subject.ID, uuid.New(), false)
	f.link(peer.ID, uuid.New(), false)

	got := f.pairs(t, subject)
	p := pairFor(got, peer.ID)
	if p == nil || p.Class != watchClearancePairCode || strings.Join(p.Paths, ",") != "shared.go,shared_test.go" {
		t.Fatalf("pair = %+v, want code [shared.go shared_test.go] (coupled sibling, #6192); pairs %+v", p, got)
	}
	if got.Unknown() || len(got.Evidence) != 0 || len(got.Pairs) != 1 {
		t.Fatalf("pairs = %+v, want exactly one code pair and no evidence", got)
	}
}

func TestWatchClearancePairs_DocsOnly(t *testing.T) {
	f := newWatchClearanceFixture(t)
	subject := f.seedPlannedRun(t, run.StateRunning, overlapPlan("docs/guide.md", "a.go"))
	peer := f.seedPlannedRun(t, run.StateRunning, overlapPlan("docs/guide.md", "b.go"))

	got := f.pairs(t, subject)
	if p := pairFor(got, peer.ID); p == nil || p.Class != watchClearancePairDocsOnly {
		t.Fatalf("pair = %+v, want docs_only", p)
	}
	if len(got.OfClass(watchClearancePairCode)) != 0 {
		t.Fatalf("code pairs = %+v, want none", got.OfClass(watchClearancePairCode))
	}
}

func TestWatchClearancePairs_SameCampaignExcluded(t *testing.T) {
	f := newWatchClearanceFixture(t)
	cid := uuid.New()
	subject := f.seedPlannedRun(t, run.StateRunning, overlapPlan("shared.go"))
	peer := f.seedPlannedRun(t, run.StateRunning, overlapPlan("shared.go"))
	f.link(subject.ID, cid, false)
	f.link(peer.ID, cid, false)

	if got := f.pairs(t, subject); len(got.Pairs) != 0 || len(got.Evidence) != 0 {
		t.Fatalf("pairs = %+v, want none for a same-campaign peer", got)
	}
}

// L2: a hotfix item in the subject's own campaign is a same-campaign peer,
// never unknown (watchHoldLineage would refuse it 409 and make it so).
func TestWatchClearancePairs_HotfixPeerSameCampaignExcluded(t *testing.T) {
	f := newWatchClearanceFixture(t)
	cid := uuid.New()
	subject := f.seedPlannedRun(t, run.StateRunning, overlapPlan("shared.go"))
	peer := f.seedPlannedRun(t, run.StateRunning, overlapPlan("shared.go"))
	f.link(subject.ID, cid, false)
	f.link(peer.ID, cid, true)

	got := f.pairs(t, subject)
	if len(got.Pairs) != 0 || got.Unknown() || len(got.Evidence) != 0 {
		t.Fatalf("pairs = %+v, want the hotfix peer dropped as same-campaign", got)
	}
}

// Every failed or truncated read is an unknown entry, never "no overlap".
func TestWatchClearancePairs_UnknownIsNeverClearance(t *testing.T) {
	t.Run("plan_absent peer", func(t *testing.T) {
		f := newWatchClearanceFixture(t)
		subject := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
		peer := f.seedPlannedRun(t, run.StateRunning, nil)
		got := f.pairs(t, subject)
		p := pairFor(got, peer.ID)
		if p == nil || p.Class != watchClearancePairUnknown || !hasEvidence(p.Evidence, watchClearanceEvidencePlanAbsent) {
			t.Fatalf("pair = %+v, want unknown/plan_absent", p)
		}
		if !got.Unknown() || !hasEvidence(got.Evidence, watchClearanceEvidencePlanAbsent) {
			t.Fatalf("pairs = %+v, want unknown with plan_absent", got)
		}
	})
	t.Run("unreadable peer scope", func(t *testing.T) {
		f := newWatchClearanceFixture(t)
		subject := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
		peer := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
		f.sa.failRun = peer.ID
		p := pairFor(f.pairs(t, subject), peer.ID)
		if p == nil || p.Class != watchClearancePairUnknown || !hasEvidence(p.Evidence, watchClearanceEvidenceScopeReadFailed) {
			t.Fatalf("pair = %+v, want unknown/scope_read_failed", p)
		}
	})
	t.Run("full ListRuns page", func(t *testing.T) {
		f := newWatchClearanceFixture(t)
		subject := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
		for i := 0; i < scopeOverlapListLimit; i++ {
			f.seedPlannedRun(t, run.StatePending, nil)
		}
		got := f.pairs(t, subject)
		if p := pairFor(got, uuid.Nil); p == nil || !hasEvidence(p.Evidence, watchClearanceEvidenceScanTruncated) {
			t.Fatalf("scan-level entry = %+v, want unknown/scan_truncated", p)
		}
		if !hasEvidence(got.Evidence, watchClearanceEvidenceScanTruncated) {
			t.Fatalf("evidence = %v, want scan_truncated", got.Evidence)
		}
	})
	t.Run("ListRuns error", func(t *testing.T) {
		f := newWatchClearanceFixture(t)
		subject := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
		f.rr.listRunsErr = errors.New("db down")
		got := f.pairs(t, subject)
		if p := pairFor(got, uuid.Nil); p == nil || p.Class != watchClearancePairUnknown || !hasEvidence(p.Evidence, watchClearanceEvidenceRunListFailed) {
			t.Fatalf("pairs = %+v, want unknown/run_list_failed", got)
		}
	})
	t.Run("peer lineage unresolved", func(t *testing.T) {
		f := newWatchClearanceFixture(t)
		subject := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
		peer := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
		missing := uuid.New()
		f.rr.mu.Lock()
		peer.ParentRunID = &missing
		f.rr.mu.Unlock()
		p := pairFor(f.pairs(t, subject), peer.ID)
		if p == nil || p.Class != watchClearancePairUnknown || !hasEvidence(p.Evidence, watchClearanceEvidenceLineageUnresolved) {
			t.Fatalf("pair = %+v, want unknown/lineage_unresolved", p)
		}
	})
}

// R6b: the campaign key fails closed to lineage_unresolved.
func TestWatchClearanceCampaignKey_NilCampaignRepo(t *testing.T) {
	ctx := context.Background()
	f := newWatchClearanceFixture(t)
	subject := f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))
	f.seedPlannedRun(t, run.StateRunning, overlapPlan("a.go"))

	if key, ev := f.s.watchClearanceCampaignKey(ctx, subject); key != holdDelayKeyForLineage(subject.ID) || ev != "" {
		t.Fatalf("key, evidence = %q, %q; want the lineage key", key, ev)
	}
	cid := uuid.New()
	f.link(subject.ID, cid, false)
	if key, ev := f.s.watchClearanceCampaignKey(ctx, subject); key != holdDelayKeyForCampaign(cid) || ev != "" {
		t.Fatalf("key, evidence = %q, %q; want the campaign key", key, ev)
	}

	f.cmp.err = errors.New("campaign read failed")
	if key, ev := f.s.watchClearanceCampaignKey(ctx, subject); key != "" || ev != watchClearanceEvidenceLineageUnresolved {
		t.Fatalf("read error: key, evidence = %q, %q; want lineage_unresolved", key, ev)
	}
	f.cmp.err = nil

	f.s.cfg.CampaignRepo = nil
	if key, ev := f.s.watchClearanceCampaignKey(ctx, subject); key != "" || ev != watchClearanceEvidenceLineageUnresolved {
		t.Fatalf("nil repo: key, evidence = %q, %q; want lineage_unresolved", key, ev)
	}
	// The subject's own unresolved key is one scan-level unknown entry and
	// nothing is listed.
	f.rr.listRunsErr = errors.New("ListRuns must not be called")
	got := f.s.watchClearancePairs(ctx, subject, map[string]struct{}{"a.go": {}})
	if len(got.Pairs) != 1 || got.Pairs[0].RunID != uuid.Nil || !hasEvidence(got.Evidence, watchClearanceEvidenceLineageUnresolved) {
		t.Fatalf("pairs = %+v, want one scan-level unknown/lineage_unresolved", got)
	}
}

// S4: an untenanted peer of a tenanted subject is counted, never named.
func TestWatchClearancePairs_UntenantedCountedOnly(t *testing.T) {
	f := newWatchClearanceFixture(t)
	subject := f.seedPlannedRun(t, run.StateRunning, overlapPlan("secret/shared.go", "a.go"))
	subject.AccountID = "acct-a"
	peer := f.seedPlannedRun(t, run.StateRunning, overlapPlan("secret/shared.go"))

	got := f.pairs(t, subject)
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	body := string(raw)
	if got.UntenantedPeers != 1 || !hasEvidence(got.Evidence, watchClearanceEvidenceUntenantedPeer) {
		t.Fatalf("pairs = %s, want untenanted_peers 1 and untenanted_peer_present", body)
	}
	if strings.Contains(body, peer.ID.String()) || strings.Contains(body, "secret/shared.go") {
		t.Fatalf("pairs = %s, leaks the untenanted peer's id or path", body)
	}

	// An untenanted peer whose scope is unreadable is a scan-level unknown
	// entry with no run id.
	f.sa.failRun = peer.ID
	got = f.pairs(t, subject)
	raw, _ = json.Marshal(got)
	if strings.Contains(string(raw), peer.ID.String()) {
		t.Fatalf("pairs = %s, leaks the untenanted peer's id", raw)
	}
	if p := pairFor(got, uuid.Nil); p == nil || !hasEvidence(p.Evidence, watchClearanceEvidenceScopeReadFailed) {
		t.Fatalf("pairs = %s, want a scan-level unknown/scope_read_failed", raw)
	}

	// Both untenanted: the peer is listed as an ordinary pair.
	g := newWatchClearanceFixture(t)
	s2 := g.seedPlannedRun(t, run.StateRunning, overlapPlan("x.go"))
	p2 := g.seedPlannedRun(t, run.StateRunning, overlapPlan("x.go"))
	if got := g.pairs(t, s2); pairFor(got, p2.ID) == nil || got.UntenantedPeers != 0 {
		t.Fatalf("pairs = %+v, want the untenanted peer listed for an untenanted subject", got)
	}
}

// V6, W1.
func TestClearanceEpisodeReleasable(t *testing.T) {
	seat := watchseat.Seat{ID: "seat-1", Generation: 3}
	own := dispatchHoldSetter{Kind: dispatchHoldSetterWatch, SeatID: "seat-1", SeatGeneration: 3}
	marker := watchClearanceHoldMarker{InitiatedBy: watchClearanceInitiatedBy, Trigger: watchClearanceTriggerPlanSubmitted, ClearanceID: uuid.NewString()}
	otherGen := own
	otherGen.SeatGeneration = 2
	operator := dispatchHoldSetter{Kind: dispatchHoldSetterOperator, Subject: "op"}
	bad := marker
	bad.ClearanceID = "not-a-uuid"
	nilID := marker
	nilID.ClearanceID = uuid.Nil.String()
	// noInit isolates the initiated_by check: its clearance_id parses.
	noInit := marker
	noInit.InitiatedBy = ""

	cases := []struct {
		name   string
		setter dispatchHoldSetter
		marker watchClearanceHoldMarker
		want   bool
	}{
		{"manual watch set, no marker", own, watchClearanceHoldMarker{}, false},
		{"valid clearance_id, no initiated_by", own, noInit, false},
		{"other generation", otherGen, marker, false},
		{"operator setter", operator, marker, false},
		{"malformed clearance_id", own, bad, false},
		{"nil clearance_id", own, nilID, false},
		{"own generation clearance marker", own, marker, true},
	}
	for _, tc := range cases {
		if got := clearanceEpisodeReleasable(seat, tc.setter, tc.marker); got != tc.want {
			t.Errorf("%s: releasable = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestWatchClearanceSubset(t *testing.T) {
	cases := []struct {
		sub, set []string
		want     bool
	}{
		{nil, nil, true},
		{nil, []string{"a"}, true},
		{[]string{"a"}, []string{"a", "b"}, true},
		{[]string{"a", "c"}, []string{"a", "b"}, false},
		{[]string{"a"}, nil, false},
	}
	for _, tc := range cases {
		if got := watchClearanceSubset(tc.sub, tc.set); got != tc.want {
			t.Errorf("subset(%v, %v) = %v, want %v", tc.sub, tc.set, got, tc.want)
		}
	}
}

// The marker is flattened with omitempty: a zero marker adds no key, so a
// verb-set row's payload key set is unchanged.
func TestWatchClearanceHoldMarker_ZeroAddsNoKeys(t *testing.T) {
	raw, _ := json.Marshal(struct {
		Reason string `json:"reason"`
		watchClearanceHoldMarker
	}{Reason: "r"})
	if string(raw) != `{"reason":"r"}` {
		t.Fatalf("payload = %s, want no marker keys", raw)
	}
	raw, _ = json.Marshal(watchClearanceHoldMarker{InitiatedBy: watchClearanceInitiatedBy, Trigger: watchClearanceTriggerAmendmentPending, ClearanceID: "c"})
	if string(raw) != `{"initiated_by":"clearance_trigger","trigger":"scope_amendment_pending","clearance_id":"c"}` {
		t.Fatalf("marker = %s", raw)
	}
}

// The closed vocabularies are wire values: pin each one, and that each set
// has no duplicate.
func TestWatchClearanceVocabulary_Closed(t *testing.T) {
	sets := map[string]map[string]string{
		"class": {
			watchClearancePairCode: "code", watchClearancePairDocsOnly: "docs_only", watchClearancePairUnknown: "unknown",
		},
		"evidence": {
			watchClearanceEvidencePlanAbsent: "plan_absent", watchClearanceEvidenceScopeReadFailed: "scope_read_failed",
			watchClearanceEvidenceScopeUnresolved: "scope_unresolved", watchClearanceEvidenceScanTruncated: "scan_truncated",
			watchClearanceEvidenceRunListFailed: "run_list_failed", watchClearanceEvidenceLineageUnresolved: "lineage_unresolved",
			watchClearanceEvidenceLineageUnavailable: "lineage_unavailable", watchClearanceEvidenceAdmissionRefused: "admission_refused",
			watchClearanceEvidenceUntenantedPeer: "untenanted_peer_present", watchClearanceEvidenceTargetStateUnknown: "target_state_unknown",
			watchClearanceEvidencePeerHoldUnreadable: "peer_hold_unreadable", watchClearanceEvidenceClearanceCapacity: "clearance_capacity",
			watchClearanceEvidenceLockUnavailable: "clearance_lock_unavailable", watchClearanceEvidenceLockLapsed: "clearance_lock_lapsed",
			watchClearanceEvidenceCommitFailed: "commit_failed",
			watchClearanceEvidenceCheckTimeout: "check_timeout", watchClearanceEvidenceHoldStateUnknown: "hold_state_unknown",
		},
		"outcome": {
			watchClearanceOutcomeClearance: "clearance", watchClearanceOutcomeUnknown: "unknown",
			watchClearanceOutcomeHoldRecommended: "hold_recommended", watchClearanceOutcomeHoldWithheld: "hold_withheld",
			watchClearanceOutcomeStale: "clearance_stale", watchClearanceOutcomeHoldSet: "hold_set",
			watchClearanceOutcomeHoldReleased: "hold_released",
		},
		"reason": {
			watchClearanceReasonReciprocalHold: "reciprocal_hold_present", watchClearanceReasonHumanCleared: "human_cleared_overlap",
			watchClearanceReasonTargetOverflow: "target_overflow", watchClearanceReasonNoGrant: "no_grant",
			watchClearanceReasonUntenantedPeerOnly: "untenanted_peer_only", watchClearanceReasonSeatRetired: "seat_retired",
			watchClearanceReasonHotfixLineage: "hotfix_lineage", watchClearanceReasonSeatUnverifiable: "seat_unverifiable",
			watchClearanceReasonAlreadyHeld: "already_held", watchClearanceReasonCommitRefused: "commit_refused",
			watchClearanceReasonNoCodeOverlap: "no_code_overlap", watchClearanceReasonTargetsStale: "targets_stale",
			watchClearanceReasonAutomaticHoldsUnavailable: "automatic_holds_unavailable",
			watchClearanceReasonSatisfiedHoldNewOverlap:   "satisfied_hold_new_overlap",
		},
		"trigger": {
			watchClearanceTriggerPlanSubmitted: "plan_submitted", watchClearanceTriggerAmendmentPending: "scope_amendment_pending",
		},
		"action": {
			watchClearanceActionHold: "hold", watchClearanceActionRelease: "release", watchClearanceActionNone: "none",
		},
	}
	wantSizes := map[string]int{"class": 3, "evidence": 17, "outcome": 7, "reason": 14, "trigger": 2, "action": 3}
	if len(watchClearanceEvidenceVocabulary) != len(sets["evidence"]) {
		t.Fatalf("answer evidence vocabulary has %d entries", len(watchClearanceEvidenceVocabulary))
	}
	for ev := range sets["evidence"] {
		if _, ok := watchClearanceEvidenceVocabulary[ev]; !ok {
			t.Errorf("answer drops closed token %q", ev)
		}
	}
	for name, set := range sets {
		if len(set) != wantSizes[name] {
			t.Errorf("%s: %d distinct values, want %d (a duplicate constant collapses the map)", name, len(set), wantSizes[name])
		}
		for got, want := range set {
			if got != want {
				t.Errorf("%s: constant %q, want %q", name, got, want)
			}
		}
	}
	if watchClearanceInitiatedBy != "clearance_trigger" || watchClearanceAuthorityNoGrant != "clearance_release_no_grant" {
		t.Errorf("initiated_by / authority kind drifted")
	}
	for _, r := range []string{watchClearanceHoldReason, watchClearanceReleaseReason} {
		if strings.ContainsAny(r, "/0123456789") {
			t.Errorf("fixed reason %q must carry no id, path or digest (U6)", r)
		}
	}
	if !errors.Is(errWatchClearanceNoGrant, errWatchClearanceNoGrant) || errWatchClearanceNoGrant.Error() == "" {
		t.Error("errWatchClearanceNoGrant must be a sentinel")
	}
}

// #6192 condition 11: the resolver may report a lifetime superset of served
// scope; it is never narrower. A path only an earlier stage's approved
// amendment holds (not served on the peer's current dispatch) is still in the
// peer's resolved scope, so it yields an overlap pair, never a clear.
func TestWatchClearancePairs_SupersetOnlyPathPairs(t *testing.T) {
	f := newWatchClearanceFixture(t)
	subject := f.seedPlannedRun(t, run.StateRunning, overlapPlan("pkg/s/shared.yaml", "pkg/s/a.yaml"))
	peer := f.seedPlannedRun(t, run.StateRunning, overlapPlan("pkg/s/b.yaml"))
	f.seedAmendment(t, peer.ID, scopeamendment.StatusApproved, "pkg/s/shared.yaml")
	f.link(subject.ID, uuid.New(), false)
	f.link(peer.ID, uuid.New(), false)

	got := f.pairs(t, subject)
	if p := pairFor(got, peer.ID); p == nil || p.Class != watchClearancePairCode || strings.Join(p.Paths, ",") != "pkg/s/shared.yaml" {
		t.Fatalf("pair = %+v, want code [pkg/s/shared.yaml] from the peer's other-stage amendment; pairs %+v", p, got)
	}
}

// Only the list moves between states. Both rows point to the same stored run.
type watchClearancePeerPages struct {
	*overlapRunRepo
	peer *run.Run
}

func (r watchClearancePeerPages) ListRuns(ctx context.Context, filter run.ListRunsFilter) ([]*run.Run, error) {
	if filter.State == string(run.StatePending) || filter.State == string(run.StateRunning) {
		row := *r.peer
		row.State = run.State(filter.State)
		return []*run.Run{&row}, nil
	}
	return r.overlapRunRepo.ListRuns(ctx, filter)
}

func TestWatchClearanceDistinctPeers(t *testing.T) {
	for _, tc := range []struct {
		name, subjectAccount, peerAccount string
		unreadable                        bool
		wantOutcome, wantReason           string
		wantCount                         int
	}{
		{"named once", "a", "a", false, "hold_recommended", "no_grant", 0},
		{"anonymous once", "a", "", false, "hold_withheld", "untenanted_peer_only", 1},
		{"shared null partition", "", "", false, "hold_recommended", "no_grant", 0},
		{"anonymous unreadable", "a", "", true, "unknown", "scope_read_failed", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWatchClearanceFixture(t)
			subject := f.seedPlannedRun(t, run.StateRunning, overlapPlan("private/shared.go"))
			peer := f.seedPlannedRun(t, run.StateRunning, overlapPlan("private/shared.go"))
			subject.AccountID, peer.AccountID = tc.subjectAccount, tc.peerAccount
			f.s.cfg.RunRepo = watchClearancePeerPages{f.rr, peer}
			if tc.unreadable {
				f.sa.failRun = peer.ID
			}
			pairs := f.pairs(t, subject)
			d := watchClearanceAdvisory(f.decide(decideSeat(t, watchseat.GrantAllStop), subject, pairs))
			row := watchClearanceAnsweredFrom(subject.ID, "plan_submitted", "", 1, pairs, d, watchClearanceCommitResult{})
			raw, err := json.Marshal(row)
			if err != nil {
				t.Fatal(err)
			}
			if row.Outcome != tc.wantOutcome || row.Reason != tc.wantReason || row.UntenantedPeers != tc.wantCount || strings.Contains(string(raw), "private/") {
				t.Fatalf("verdict %s/%s, count %d, want %s/%s count %d, row %s", row.Outcome, row.Reason, row.UntenantedPeers, tc.wantOutcome, tc.wantReason, tc.wantCount, raw)
			}
			if tc.subjectAccount == tc.peerAccount {
				if len(row.CodeOverlaps) != 1 || row.CodeOverlaps[0] != (watchClearanceOverlapCount{peer.ID, 2}) || !watchClearanceSameIDs(row.LiveTargets, peer.ID) {
					t.Fatalf("want one named peer and target, got %s", raw)
				}
				return
			}
			if strings.Contains(string(raw), peer.ID.String()) || len(row.LiveTargets)+len(row.CodeOverlaps) != 0 {
				t.Fatalf("anonymous peer was named: %s", raw)
			}
			if tc.unreadable && (len(pairs.Pairs) != 1 || pairs.Pairs[0].RunID != uuid.Nil) {
				t.Fatalf("want one anonymous unknown, got %+v", pairs)
			}
		})
	}
}

func TestWatchClearanceDistinctPeers_BadListing(t *testing.T) {
	for _, name := range []string{"repository", "changed account", "changed UUID", "read failure"} {
		t.Run(name, func(t *testing.T) {
			f := newWatchClearanceFixture(t)
			subject := f.seedPlannedRun(t, run.StateRunning, overlapPlan("docs/shared.md"))
			peer := f.seedPlannedRun(t, run.StateRunning, overlapPlan("docs/shared.md"))
			switch name {
			case "repository":
				peer.Repo = "other/repo"
				f.s.cfg.RunRepo = watchClearancePeerPages{f.rr, peer}
			case "changed account", "changed UUID":
				changed := *peer
				if name == "changed account" {
					changed.AccountID = "other"
				} else {
					changed.ID = uuid.New()
				}
				f.s.cfg.RunRepo = &watchClearanceMappingRepo{overlapRunRepo: f.rr, id: peer.ID, on: 1, replacement: &changed}
			case "read failure":
				f.rr.failGetRun = peer.ID
			}
			pairs := f.pairs(t, subject)
			if len(pairs.Pairs) != 1 || !pairs.Unknown() || pairs.Pairs[0].RunID != uuid.Nil || !hasEvidence(pairs.Evidence, "target_state_unknown") {
				t.Fatalf("want one anonymous unknown before classifying docs, got %+v", pairs)
			}
		})
	}
}
