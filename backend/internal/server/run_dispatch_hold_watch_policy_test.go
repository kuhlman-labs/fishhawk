package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captain"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

const watchHoldPolicyRepo = "acme/hold-policy"

// watchHoldPolicySpec renders a version 1.0 spec. main holds one approval
// gate per entry for the held run's workflow (feature_change), each entry the
// approvals block's lines; other does the same for a second workflow, which
// only the captain-tier fold reads. An empty list renders a gateless stage.
func watchHoldPolicySpec(main, other []string) []byte {
	var b strings.Builder
	b.WriteString("version: \"1.0\"\nworkflows:\n")
	wf := func(name string, gates []string) {
		fmt.Fprintf(&b, "  %s:\n    stages:\n", name)
		if len(gates) == 0 {
			b.WriteString("      - id: impl\n        type: implement\n        executor:\n          agent: claude-code\n        produces:\n          - artifact: pull_request\n")
			return
		}
		for i, g := range gates {
			fmt.Fprintf(&b, "      - id: gate%d\n        type: acceptance\n        executor:\n          human: true\n        gates:\n          - type: approval\n            approvals:\n", i)
			for _, line := range strings.Split(g, "\n") {
				fmt.Fprintf(&b, "              %s\n", line)
			}
		}
	}
	wf("feature_change", main)
	if other != nil {
		wf("other_change", other)
	}
	return []byte(b.String())
}

// watchHoldPolicyFixture is a Server over a held run whose spec is given.
type watchHoldPolicyFixture struct {
	s            *Server
	held         *run.Run
	runs         *captainRunRepo
	aud          *holdAudit
	idp          *fakeIdentityProvider
	captainCalls int
}

func newWatchHoldPolicyFixture(t *testing.T, specBytes []byte, idp *fakeIdentityProvider) *watchHoldPolicyFixture {
	t.Helper()
	f := &watchHoldPolicyFixture{aud: newHoldAudit(), idp: idp}
	f.held = &run.Run{ID: uuid.New(), Repo: watchHoldPolicyRepo, WorkflowID: "feature_change", WorkflowSpec: specBytes}
	f.runs = &captainRunRepo{rows: []*run.Run{f.held}}
	cfg := Config{Addr: "127.0.0.1:0", RunRepo: f.runs, AuditRepo: f.aud}
	if idp != nil {
		cfg.IdentityProvider = &repoRuleIDP{fakeIdentityProvider: idp}
	}
	f.s = withRepoRule(New(cfg), specBytes)
	return f
}

// withCaptain wires a captain reader naming subject (verified), counting
// calls. An empty subject reads no captain.
func (f *watchHoldPolicyFixture) withCaptain(subject string, err error) {
	f.s.watchCaptainRead = func(context.Context, *uuid.UUID, string) (*captain.Record, error) {
		f.captainCalls++
		if err != nil {
			return nil, err
		}
		if subject == "" {
			return nil, nil
		}
		return &captain.Record{Subject: subject, IdentityVerified: true}, nil
	}
}

func (f *watchHoldPolicyFixture) authorize(id Identity) (*dispatchHoldAuthority, *watchHoldRefusal) {
	ctx := context.WithValue(context.Background(), ctxKeyIdentity, id)
	return f.s.dispatchHoldClearAuthority(ctx, id, f.held)
}

func watchHoldSession(subject string) Identity {
	return Identity{Subject: subject, SessionID: "sess-" + subject, sessionForgeUserID: repoRuleUserID}
}

func watchHoldStaticToken(subject string, scopes ...string) Identity {
	return Identity{Subject: subject, TokenID: "tok-" + subject, Scopes: scopes, AuthMethod: identity.CredentialStatic}
}

// watchHoldWantAdmitted fails unless the authority admitted kind.
func watchHoldWantAdmitted(t *testing.T, auth *dispatchHoldAuthority, ref *watchHoldRefusal, kind string) {
	t.Helper()
	if ref != nil {
		t.Fatalf("refused %d %s (%v); want admitted as %s", ref.Status, ref.Code, ref.Details, kind)
	}
	if auth == nil || auth.Kind != kind {
		t.Fatalf("authority = %+v, want kind %s", auth, kind)
	}
}

// watchHoldWantRefused fails unless the authority refused status/code.
func watchHoldWantRefused(t *testing.T, auth *dispatchHoldAuthority, ref *watchHoldRefusal, status int, code string) {
	t.Helper()
	if ref == nil {
		t.Fatalf("admitted %+v; want %d %s", auth, status, code)
	}
	if ref.Status != status || ref.Code != code {
		t.Fatalf("refused %d %s (%v); want %d %s", ref.Status, ref.Code, ref.Details, status, code)
	}
}

// watchHoldLegBasis returns the recorded basis of leg in a refusal.
func watchHoldLegBasis(ref *watchHoldRefusal, leg string) (string, bool) {
	legs, _ := ref.Details["legs"].([]clearLeg)
	for _, l := range legs {
		if l.Leg == leg {
			return l.Basis, true
		}
	}
	return "", false
}

// P1: the sitting-captain leg is evaluated first and admits even when every
// gate leg and the captain tier are transient.
func TestWatchHoldPolicy_SittingCaptainFirst(t *testing.T) {
	f := newWatchHoldPolicyFixture(t, watchHoldPolicySpec([]string{"count: 1\nmin_permission: write"}, nil),
		&fakeIdentityProvider{permErr: identity.ErrRateLimited})
	f.withCaptain("github:alice", nil)
	auth, ref := f.authorize(watchHoldSession("github:alice"))
	watchHoldWantAdmitted(t, auth, ref, dispatchHoldAuthoritySittingCaptain)
	// Control: the same fixture for a non-captain is unevaluable, so the
	// admission above is the captain leg's alone.
	_, ref = f.authorize(watchHoldSession("github:bob"))
	watchHoldWantRefused(t, nil, ref, http.StatusServiceUnavailable, dispatchHoldCodeClearUnevaluable)
}

// P2: a gate declaring members AND min_permission is met only when both pass.
func TestWatchHoldPolicy_MixedGateNeedsEveryLeg(t *testing.T) {
	f := newWatchHoldPolicyFixture(t, watchHoldPolicySpec([]string{"count: 1\nmembers: [github:alice]\nmin_permission: write"}, nil),
		&fakeIdentityProvider{perm: identity.PermissionRead})
	f.withCaptain("github:bob", nil)
	auth, ref := f.authorize(watchHoldSession("github:alice"))
	watchHoldWantRefused(t, auth, ref, http.StatusForbidden, dispatchHoldCodeClearForbidden)
	if basis, _ := watchHoldLegBasis(ref, "approval_gate[0]"); basis != "min_permission:rejected" {
		t.Errorf("gate[0] basis = %q, want min_permission:rejected", basis)
	}
}

// P3: a trivial captain tier on a repository with a members gate admits no
// one; only the sitting captain clears.
func TestWatchHoldPolicy_MembersOnlyGateAdmitsOnlySittingCaptain(t *testing.T) {
	f := newWatchHoldPolicyFixture(t, watchHoldPolicySpec([]string{"count: 1\nmembers: [github:carol]"}, nil), nil)
	f.withCaptain("github:alice", nil)
	auth, ref := f.authorize(watchHoldSession("github:bob"))
	watchHoldWantRefused(t, auth, ref, http.StatusForbidden, dispatchHoldCodeClearForbidden)
	if basis, _ := watchHoldLegBasis(ref, dispatchHoldAuthorityCaptainTier); basis != "trivial_excluded:members_gate" {
		t.Errorf("captain tier basis = %q, want trivial_excluded:members_gate", basis)
	}
	auth, ref = f.authorize(watchHoldSession("github:alice"))
	watchHoldWantAdmitted(t, auth, ref, dispatchHoldAuthoritySittingCaptain)
}

// P3b (#5714 concern 43365c35): the trivial captain tier's members exception
// reads the SAME rule the tier folded, the default branch's, never a run's.
// The held run and the default branch disagree on members here, and the
// decision follows the default branch each way.
func TestWatchHoldPolicy_MembersExceptionReadsTheTierFoldsSpec(t *testing.T) {
	membersOnly := watchHoldPolicySpec([]string{"count: 1\nmembers: [github:carol]"}, nil)
	cases := []struct {
		name      string
		heldSpec  []byte
		rule      []byte
		wantAdmit bool
	}{
		// The held run's own gate is one bob fails and declares no members.
		{name: "default branch members-only, held min_permission", heldSpec: watchHoldPolicySpec([]string{"count: 1\nmin_permission: admin"}, nil), rule: membersOnly},
		{name: "default branch members-only, held no cached spec", heldSpec: nil, rule: membersOnly},
		{name: "default branch members-only, held spec unparseable", heldSpec: []byte("version: ["), rule: membersOnly},
		// The held run's own gate lists only carol; the repository's current
		// policy declares no members, so the trivial tier admits.
		{name: "default branch no members, held members-only", heldSpec: membersOnly, rule: watchHoldPolicySpec(nil, []string{"count: 1"}), wantAdmit: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newWatchHoldPolicyFixture(t, tc.heldSpec, &fakeIdentityProvider{perm: identity.PermissionRead})
			withRepoRule(f.s, tc.rule)
			auth, ref := f.authorize(watchHoldSession("github:bob"))
			if tc.wantAdmit {
				watchHoldWantAdmitted(t, auth, ref, dispatchHoldAuthorityCaptainTier)
				if !auth.Unverified {
					t.Error("a trivial captain-tier admission is not marked unverified")
				}
				return
			}
			watchHoldWantRefused(t, auth, ref, http.StatusForbidden, dispatchHoldCodeClearForbidden)
			if basis, _ := watchHoldLegBasis(ref, dispatchHoldAuthorityCaptainTier); basis != "trivial_excluded:members_gate" {
				t.Errorf("captain tier basis = %q, want trivial_excluded:members_gate", basis)
			}
		})
	}
}

// P4: one row per classifyRepoRule outcome. The held workflow declares
// no approval gate, so the captain tier is the only leg that can admit.
func TestWatchHoldPolicy_TierOutcomes(t *testing.T) {
	gated := watchHoldPolicySpec(nil, []string{"count: 1\nmin_permission: write"})
	trivial := watchHoldPolicySpec(nil, []string{"count: 1"})
	cases := []struct {
		name       string
		specBytes  []byte
		runs       func(held *run.Run) run.Repository
		idp        *fakeIdentityProvider
		ruleErr    error
		wantStatus int // 0: admitted
		unverified bool
	}{
		{name: "non-trivial satisfied", specBytes: gated, idp: &fakeIdentityProvider{perm: identity.PermissionAdmin}},
		{name: "trivial", specBytes: trivial, unverified: true},
		{name: "non-trivial rejected", specBytes: gated, idp: &fakeIdentityProvider{perm: identity.PermissionRead}, wantStatus: http.StatusForbidden},
		{name: "identity unavailable", specBytes: gated, idp: &fakeIdentityProvider{permErr: identity.ErrRateLimited}, wantStatus: http.StatusServiceUnavailable},
		{name: "identity unconfigured", specBytes: gated, wantStatus: http.StatusForbidden},
		{name: "list runs failed", specBytes: trivial, runs: func(*run.Run) run.Repository { return &captainRunRepo{err: errors.New("db down")} }, wantStatus: http.StatusServiceUnavailable},
		{name: "no run", specBytes: trivial, runs: func(*run.Run) run.Repository { return &captainRunRepo{} }, wantStatus: http.StatusForbidden},
		{name: "no run repository", specBytes: trivial, runs: func(*run.Run) run.Repository { return nil }, wantStatus: http.StatusForbidden},
		{name: "no rule on the default branch", specBytes: nil, wantStatus: http.StatusForbidden},
		{name: "default branch unreadable", specBytes: trivial, ruleErr: errors.New("forge down"), wantStatus: http.StatusServiceUnavailable},
		{name: "spec unparseable", specBytes: []byte("version: ["), wantStatus: http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newWatchHoldPolicyFixture(t, tc.specBytes, tc.idp)
			if tc.runs != nil {
				f.s.cfg.RunRepo = tc.runs(f.held)
			}
			if tc.ruleErr != nil {
				f.s.readRepoRule = func(context.Context, string) ([]byte, string, error) { return nil, "", tc.ruleErr }
			}
			auth, ref := f.authorize(watchHoldSession("github:bob"))
			switch tc.wantStatus {
			case 0:
				watchHoldWantAdmitted(t, auth, ref, dispatchHoldAuthorityCaptainTier)
				if auth.Unverified != tc.unverified {
					t.Errorf("unverified = %v, want %v", auth.Unverified, tc.unverified)
				}
			case http.StatusForbidden:
				watchHoldWantRefused(t, auth, ref, http.StatusForbidden, dispatchHoldCodeClearForbidden)
				if ref.Details["remedy"] == nil {
					t.Error("a permanent refusal carries no remedy")
				}
			default:
				watchHoldWantRefused(t, auth, ref, http.StatusServiceUnavailable, dispatchHoldCodeClearUnevaluable)
			}
		})
	}
}

// P5: a met gate admits even when an earlier gate's leg is unevaluable.
func TestWatchHoldPolicy_MetGateAdmitsDespiteUnevaluableLeg(t *testing.T) {
	f := newWatchHoldPolicyFixture(t, watchHoldPolicySpec([]string{"count: 1\nmin_permission: write", "count: 1"}, nil),
		&fakeIdentityProvider{permErr: identity.ErrRateLimited})
	auth, ref := f.authorize(watchHoldSession("github:bob"))
	watchHoldWantAdmitted(t, auth, ref, dispatchHoldAuthorityApprovalGate)
	if auth.Basis != "gate[1]:all_legs" {
		t.Errorf("basis = %q, want gate[1]:all_legs", auth.Basis)
	}
}

// P6: a count-only gate admits any human past the credential gate; an agent
// is refused before any read.
func TestWatchHoldPolicy_CountOnlyGateAdmitsAnyHuman(t *testing.T) {
	idp := &fakeIdentityProvider{perm: identity.PermissionAdmin}
	f := newWatchHoldPolicyFixture(t, watchHoldPolicySpec([]string{"count: 1"}, []string{"count: 1\nmin_permission: write"}), idp)
	f.withCaptain("github:alice", nil)
	auth, ref := f.authorize(watchHoldSession("github:bob"))
	watchHoldWantAdmitted(t, auth, ref, dispatchHoldAuthorityApprovalGate)

	f.captainCalls, idp.permCalls, f.runs.filters = 0, 0, nil
	agent := Identity{Subject: "mcp:run:" + uuid.NewString(), TokenID: "t", Scopes: []string{"write:approvals", "write:runs"}}
	auth, ref = f.authorize(agent)
	watchHoldWantRefused(t, auth, ref, http.StatusForbidden, dispatchHoldCodeClearForbidden)
	if ref.Details["reason"] != "agent_subject" {
		t.Errorf("reason = %v, want agent_subject", ref.Details["reason"])
	}
	if f.captainCalls != 0 || idp.permCalls != 0 || len(f.runs.filters) != 0 {
		t.Errorf("agent refusal read: captain=%d forge=%d runs=%d, want all 0", f.captainCalls, idp.permCalls, len(f.runs.filters))
	}
}

// P7: a legacy approvers gate is a leg of its own: unevaluable here (no role
// resolver), it is not met, never read as a count-only gate.
func TestWatchHoldPolicy_LegacyApproversLeg(t *testing.T) {
	f := newWatchHoldPolicyFixture(t, []byte(dashSpec), nil)
	auth, ref := f.authorize(watchHoldSession("github:bob"))
	watchHoldWantRefused(t, auth, ref, http.StatusForbidden, dispatchHoldCodeClearForbidden)
	if basis, _ := watchHoldLegBasis(ref, "approval_gate[0]"); basis != "approvers:unconfigured" {
		t.Errorf("gate[0] basis = %q, want approvers:unconfigured", basis)
	}
}

// watchHoldPolicyCampaignRepo serves ListCampaignItemsForRun from a map.
type watchHoldPolicyCampaignRepo struct {
	campaign.BaseFake
	byRun map[uuid.UUID][]*campaign.Item
	err   error
}

func (r *watchHoldPolicyCampaignRepo) ListCampaignItemsForRun(_ context.Context, runID uuid.UUID) ([]*campaign.Item, error) {
	if r.err != nil {
		return nil, r.err
	}
	return r.byRun[runID], nil
}

// watchHoldLineageFixture is a Server over an orchestratorRepo and a
// campaign item map.
type watchHoldLineageFixture struct {
	s   *Server
	rr  *orchestratorRepo
	cmp *watchHoldPolicyCampaignRepo
}

func newWatchHoldLineageFixture() *watchHoldLineageFixture {
	f := &watchHoldLineageFixture{rr: newOrchestratorRepo(), cmp: &watchHoldPolicyCampaignRepo{byRun: map[uuid.UUID][]*campaign.Item{}}}
	f.s = New(Config{Addr: "127.0.0.1:0", RunRepo: f.rr, CampaignRepo: f.cmp, AuditRepo: newHoldAudit()})
	return f
}

func (f *watchHoldLineageFixture) child(parent uuid.UUID) *run.Run {
	r := f.rr.seedRun()
	f.rr.mu.Lock()
	r.DecomposedFrom = &parent
	f.rr.mu.Unlock()
	return r
}

func (f *watchHoldLineageFixture) link(runID, campaignID uuid.UUID, hotfix bool) {
	it := &campaign.Item{ID: uuid.New(), CampaignID: campaignID, RunID: &runID}
	if hotfix {
		it.Expedite = &campaign.Expedite{Kind: campaign.ExpediteKindHotfix}
	}
	f.cmp.byRun[runID] = append(f.cmp.byRun[runID], it)
}

// P8: every lineage outcome, including the non-campaign lineage key and the
// nearest-campaign rule (Q6).
func TestWatchHoldPolicy_LineageOutcomes(t *testing.T) {
	ctx := context.Background()
	f := newWatchHoldLineageFixture()

	hot := f.rr.seedRun()
	f.link(hot.ID, uuid.New(), true)
	hotChild := f.child(hot.ID)
	orphan := f.child(uuid.New())
	for name, r := range map[string]*run.Run{"hotfix item": hot, "decomposed child of a hotfix run": hotChild} {
		if _, ref := f.s.watchHoldLineage(ctx, r); ref == nil || ref.Status != http.StatusConflict || ref.Code != watchHoldCodeHotfixItem {
			t.Errorf("%s: refusal = %+v, want 409 %s", name, ref, watchHoldCodeHotfixItem)
		}
	}
	if _, ref := f.s.watchHoldLineage(ctx, orphan); ref == nil || ref.Status != http.StatusConflict || ref.Code != watchHoldCodeLineageUnresolved {
		t.Errorf("missing parent: refusal = %+v, want 409 %s", ref, watchHoldCodeLineageUnresolved)
	}

	cmpA := uuid.New()
	inCampaign := f.rr.seedRun()
	f.link(inCampaign.ID, cmpA, false)
	got, ref := f.s.watchHoldLineage(ctx, f.child(inCampaign.ID))
	if ref != nil || got.DelayKey != "campaign:"+cmpA.String() || got.CampaignID != cmpA {
		t.Errorf("campaign child: %+v, %+v; want campaign:%s", got, ref, cmpA)
	}

	// Q6: the child is an item of campaign B and its parent of campaign A; the
	// NEAREST item (the child's) keys the bound.
	cmpB := uuid.New()
	nested := f.child(inCampaign.ID)
	f.link(nested.ID, cmpB, false)
	got, ref = f.s.watchHoldLineage(ctx, nested)
	if ref != nil || got.DelayKey != "campaign:"+cmpB.String() {
		t.Errorf("multi-campaign lineage: %+v, %+v; want the nearest campaign:%s", got, ref, cmpB)
	}

	root := f.rr.seedRun()
	grandchild := f.child(f.child(root.ID).ID)
	got, ref = f.s.watchHoldLineage(ctx, grandchild)
	if ref != nil || got.DelayKey != "lineage:"+root.ID.String() || got.RootRunID != root.ID || got.CampaignID != uuid.Nil {
		t.Errorf("non-campaign run: %+v, %+v; want admitted with lineage:%s", got, ref, root.ID)
	}

	f.cmp.err = errors.New("db down")
	if _, ref := f.s.watchHoldLineage(ctx, root); ref == nil || ref.Status != http.StatusServiceUnavailable || ref.Code != watchHoldCodeLineageUnavailable {
		t.Errorf("read error: refusal = %+v, want 503 %s", ref, watchHoldCodeLineageUnavailable)
	}
	f.s.cfg.CampaignRepo = nil
	if _, ref := f.s.watchHoldLineage(ctx, root); ref == nil || ref.Status != http.StatusServiceUnavailable || ref.Code != watchHoldCodeLineageUnavailable {
		t.Errorf("nil campaign repository: refusal = %+v, want 503 %s", ref, watchHoldCodeLineageUnavailable)
	}
}

// admitWatchSet: release condition, then evidence, then lineage, then the
// setter stamped from the seat; admitWatchRenew re-checks the lineage.
func TestWatchHoldPolicy_AdmitWatchSet(t *testing.T) {
	ctx := context.Background()
	f := newWatchHoldLineageFixture()
	threshold := 45
	seat := watchseat.Seat{ID: uuid.NewString(), Generation: 3, DelayThresholdMinutes: &threshold}
	cmp := uuid.New()
	r := f.rr.seedRun()
	f.link(r.ID, cmp, false)
	refs := []untilMergedRef{{}}

	for name, c := range map[string]struct {
		act  dispatchHoldAct
		code string
	}{
		"no release condition": {dispatchHoldAct{EvidencePaths: []string{"a.go"}}, watchHoldCodeReleaseRequired},
		"no evidence":          {dispatchHoldAct{ExpiresInMinutes: 30}, watchHoldCodeEvidenceRequired},
	} {
		if _, ref := f.s.admitWatchSet(ctx, seat, r, c.act); ref == nil || ref.Status != http.StatusUnprocessableEntity || ref.Code != c.code {
			t.Errorf("%s: refusal = %+v, want 422 %s", name, ref, c.code)
		}
	}
	setter, ref := f.s.admitWatchSet(ctx, seat, r, dispatchHoldAct{ExpiresInMinutes: 30, EvidencePaths: []string{"a.go"}})
	want := dispatchHoldSetter{Kind: dispatchHoldSetterWatch, SeatID: seat.ID, SeatGeneration: 3, DelayThresholdMinutes: 45,
		CampaignID: cmp.String(), DelayKey: "campaign:" + cmp.String()}
	if ref != nil || setter != want {
		t.Errorf("admitWatchSet = %+v, %+v; want %+v", setter, ref, want)
	}
	if _, ref := f.s.admitWatchSet(ctx, seat, r, dispatchHoldAct{UntilMerged: refs}); ref != nil {
		t.Errorf("until_merged alone (release and evidence): refused %+v", ref)
	}
	noThreshold := seat
	noThreshold.DelayThresholdMinutes = nil
	if _, ref := f.s.admitWatchSet(ctx, noThreshold, r, dispatchHoldAct{UntilMerged: refs}); ref == nil || ref.Status != http.StatusServiceUnavailable || ref.Code != watchHoldCodeSeatUnverifiable {
		t.Errorf("no threshold: refusal = %+v, want 503 %s", ref, watchHoldCodeSeatUnverifiable)
	}

	if ref := f.s.admitWatchRenew(ctx, r); ref != nil {
		t.Errorf("admitWatchRenew(non-hotfix) = %+v, want admitted", ref)
	}
	f.link(r.ID, uuid.New(), true)
	if ref := f.s.admitWatchRenew(ctx, r); ref == nil || ref.Code != watchHoldCodeHotfixItem {
		t.Errorf("admitWatchRenew(hotfix) = %+v, want %s", ref, watchHoldCodeHotfixItem)
	}
	if _, ref := f.s.admitWatchSet(ctx, seat, r, dispatchHoldAct{UntilMerged: refs}); ref == nil || ref.Code != watchHoldCodeHotfixItem {
		t.Errorf("admitWatchSet(hotfix) = %+v, want %s", ref, watchHoldCodeHotfixItem)
	}
}

// P9: the watch owns only its own seat generation's watch episodes.
func TestWatchHoldPolicy_OwnershipByGeneration(t *testing.T) {
	seat := watchseat.Seat{ID: "seat-1", Generation: 2}
	if ref := watchOwnsEpisode(seat, dispatchHoldSetter{Kind: dispatchHoldSetterWatch, SeatID: "seat-1", SeatGeneration: 2}); ref != nil {
		t.Errorf("own generation refused: %+v", ref)
	}
	for name, setter := range map[string]dispatchHoldSetter{
		"older generation": {Kind: dispatchHoldSetterWatch, SeatID: "seat-1", SeatGeneration: 1},
		"other seat":       {Kind: dispatchHoldSetterWatch, SeatID: "seat-2", SeatGeneration: 2},
		"operator episode": {Kind: dispatchHoldSetterOperator, Subject: "github:op"},
	} {
		if ref := watchOwnsEpisode(seat, setter); ref == nil || ref.Status != http.StatusForbidden || ref.Code != watchHoldCodeNotOwned {
			t.Errorf("%s: refusal = %+v, want 403 %s", name, ref, watchHoldCodeNotOwned)
		}
	}
}

// watchHoldPolicyChain is a seeded audit.ChainReader for one run.
type watchHoldPolicyChain map[string][]*audit.Entry

func (c watchHoldPolicyChain) ListForRunByCategory(_ context.Context, _ uuid.UUID, category string) ([]*audit.Entry, error) {
	return c[category], nil
}

func watchHoldPolicyRow(t *testing.T, seq int64, category string, kind audit.ActorKind, payload any) *audit.Entry {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	k := kind
	return &audit.Entry{Sequence: seq, Category: category, ActorKind: &k, Timestamp: time.Now().UTC(), Payload: raw}
}

// P10: after a human clear of a watch episode, ONE new watch episode is
// admitted, with a reason fresh against the cleared set and its renewals.
func TestWatchHoldPolicy_ResetGuard(t *testing.T) {
	ctx := context.Background()
	runID := uuid.New()
	watchSet := func(seq int64, reason string) *audit.Entry {
		return watchHoldPolicyRow(t, seq, CategoryRunDispatchHoldSet, audit.ActorAgent, map[string]any{
			"action": "set", "reason": reason, "actor": "watch/acme/x",
			"setter": dispatchHoldSetter{Kind: dispatchHoldSetterWatch, SeatID: "s", SeatGeneration: 1},
		})
	}
	clear := func(seq, clears int64, kind audit.ActorKind) *audit.Entry {
		return watchHoldPolicyRow(t, seq, CategoryRunDispatchHoldCleared, kind, map[string]any{
			"action": "clear", "reason": "done", "actor": "github:alice", "clears_set_sequence": clears})
	}
	chain := watchHoldPolicyChain{
		CategoryRunDispatchHoldSet: {watchSet(1, "flaky gate")},
		CategoryRunDispatchHoldRenewed: {watchHoldPolicyRow(t, 2, CategoryRunDispatchHoldRenewed, audit.ActorAgent,
			dispatchHoldRenewedPayload{RenewsSetSequence: 1, Reason: "still flaky", ExpiresAt: time.Now().Add(time.Hour), Actor: "watch/acme/x"})},
	}
	if err := watchResetGuard(ctx, chain, runID, "flaky gate"); err != nil {
		t.Fatalf("no human clear yet: %v, want admitted", err)
	}
	chain[CategoryRunDispatchHoldCleared] = []*audit.Entry{clear(3, 1, audit.ActorUser)}
	if err := watchResetGuard(ctx, chain, runID, "a new cause"); err != nil {
		t.Errorf("fresh reason after the human clear: %v, want admitted", err)
	}
	for _, reused := range []string{"flaky gate", "still flaky", "  flaky gate  "} {
		if ref := asWatchHoldRefusal(watchResetGuard(ctx, chain, runID, reused)); ref == nil || ref.Code != watchHoldCodeReasonNotFresh {
			t.Errorf("reason %q: refusal = %+v, want %s", reused, ref, watchHoldCodeReasonNotFresh)
		}
	}
	chain[CategoryRunDispatchHoldSet] = append(chain[CategoryRunDispatchHoldSet], watchSet(4, "a new cause"))
	if ref := asWatchHoldRefusal(watchResetGuard(ctx, chain, runID, "a third cause")); ref == nil || ref.Status != http.StatusConflict || ref.Code != watchHoldCodeResetLimit {
		t.Errorf("second episode after the human clear: refusal = %+v, want 409 %s", ref, watchHoldCodeResetLimit)
	}

	// An agent's clear, and a human clear of an operator episode, set no limit.
	agentChain := watchHoldPolicyChain{
		CategoryRunDispatchHoldSet:     {watchSet(1, "flaky gate"), watchSet(3, "again")},
		CategoryRunDispatchHoldCleared: {clear(2, 1, audit.ActorAgent)},
	}
	if err := watchResetGuard(ctx, agentChain, runID, "flaky gate"); err != nil {
		t.Errorf("after an agent clear: %v, want admitted", err)
	}
	opChain := watchHoldPolicyChain{
		CategoryRunDispatchHoldSet: {watchHoldPolicyRow(t, 1, CategoryRunDispatchHoldSet, audit.ActorUser,
			map[string]any{"action": "set", "reason": "op", "actor": "github:op"}), watchSet(3, "w")},
		CategoryRunDispatchHoldCleared: {clear(2, 1, audit.ActorUser)},
	}
	if err := watchResetGuard(ctx, opChain, runID, "op"); err != nil {
		t.Errorf("after a human clear of an operator episode: %v, want admitted", err)
	}
}

// P11: a gate declaring not:[author] refuses the change author.
func TestWatchHoldPolicy_NotAuthorLegRefusesAuthor(t *testing.T) {
	f := newWatchHoldPolicyFixture(t, watchHoldPolicySpec([]string{"count: 1\nnot: [author]"}, []string{"count: 1\nmin_permission: admin"}),
		&fakeIdentityProvider{perm: identity.PermissionWrite})
	user := audit.ActorUser
	alice := "github:alice"
	rid := f.held.ID
	f.aud.mu.Lock()
	f.aud.seeded = append(f.aud.seeded, &audit.Entry{RunID: &rid, Timestamp: time.Now().UTC(),
		Category: CategoryOperatorCommitVouched, ActorKind: &user, ActorSubject: &alice, Payload: json.RawMessage(`{}`)})
	f.aud.mu.Unlock()
	auth, ref := f.authorize(watchHoldSession("github:alice"))
	watchHoldWantRefused(t, auth, ref, http.StatusForbidden, dispatchHoldCodeClearForbidden)
	if basis, _ := watchHoldLegBasis(ref, "approval_gate[0]"); basis != "not:author" {
		t.Errorf("gate[0] basis = %q, want not:author", basis)
	}
	auth, ref = f.authorize(watchHoldSession("github:bob"))
	watchHoldWantAdmitted(t, auth, ref, dispatchHoldAuthorityApprovalGate)
}

func TestWatchHoldPolicy_AuthorReadError(t *testing.T) {
	f := newWatchHoldPolicyFixture(t, watchHoldPolicySpec([]string{
		"count: 1\nnot: [author]",
		"count: 1\nnot: [author]\nmin_permission: write",
	}, nil), &fakeIdentityProvider{permErr: identity.ErrRateLimited})
	f.s.cfg.AuditRepo = &unreadableAuthorAudit{Repository: f.aud}
	gates, why := watchHoldRunApprovalGates(f.held)
	if len(gates) != 2 {
		t.Fatalf("got %d gates, want 2: %s", len(gates), why)
	}
	// Swallowing the read error would admit the first gate. The second
	// already has a transient permission check, which must keep precedence.
	for i, want := range []string{"not:author_unavailable", "min_permission:identity_unavailable"} {
		outcome, leg := f.s.clearGateOutcome(t.Context(), watchHoldSession("github:alice"), f.held, gates[i], true)
		if outcome != clearLegTransient || leg != want {
			t.Errorf("gate %d = (%v, %q), want transient %q", i, outcome, leg, want)
		}
	}
}

// P12: every leg needs write:approvals or a session; write:runs alone is
// refused even for the sitting captain meeting a count-only gate.
func TestWatchHoldPolicy_GateAndCaptainLegsNeedWriteApprovals(t *testing.T) {
	f := newWatchHoldPolicyFixture(t, watchHoldPolicySpec([]string{"count: 1"}, nil), nil)
	f.withCaptain("github:alice", nil)
	auth, ref := f.authorize(watchHoldStaticToken("github:alice", "write:runs"))
	watchHoldWantRefused(t, auth, ref, http.StatusForbidden, dispatchHoldCodeClearForbidden)
	if ref.Details["required_scope"] != "write:approvals" {
		t.Errorf("required_scope = %v, want write:approvals", ref.Details["required_scope"])
	}
	auth, ref = f.authorize(watchHoldSession("github:alice"))
	watchHoldWantAdmitted(t, auth, ref, dispatchHoldAuthoritySittingCaptain)
	auth, ref = f.authorize(watchHoldStaticToken("github:alice", "write:runs", "write:approvals"))
	watchHoldWantAdmitted(t, auth, ref, dispatchHoldAuthorityApprovalGate)
}

// P13: the sitting-captain leg needs a forge-verified credential.
func TestWatchHoldPolicy_CaptainLegNeedsForgeVerifiedCredential(t *testing.T) {
	f := newWatchHoldPolicyFixture(t, watchHoldPolicySpec([]string{"count: 1\nmembers: [github:carol]"}, nil), nil)
	f.withCaptain("github:alice", nil)
	auth, ref := f.authorize(watchHoldStaticToken("github:alice", "write:approvals"))
	watchHoldWantRefused(t, auth, ref, http.StatusForbidden, dispatchHoldCodeClearForbidden)
	auth, ref = f.authorize(watchHoldSession("github:alice"))
	watchHoldWantAdmitted(t, auth, ref, dispatchHoldAuthoritySittingCaptain)
}

// P14: a nil captain reader is never called; the leg reads unavailable and a
// refusal is 403, not 503.
func TestWatchHoldPolicy_NilCaptainReaderMarksLegUnavailable(t *testing.T) {
	f := newWatchHoldPolicyFixture(t, watchHoldPolicySpec([]string{"count: 1\nmembers: [github:carol]"}, nil), nil)
	f.s.watchCaptainRead = nil
	auth, ref := f.authorize(watchHoldSession("github:carol"))
	watchHoldWantAdmitted(t, auth, ref, dispatchHoldAuthorityApprovalGate)
	auth, ref = f.authorize(watchHoldSession("github:bob"))
	watchHoldWantRefused(t, auth, ref, http.StatusForbidden, dispatchHoldCodeClearForbidden)
	if basis, _ := watchHoldLegBasis(ref, dispatchHoldAuthoritySittingCaptain); basis != "unavailable:captain_store_unconfigured" {
		t.Errorf("captain leg basis = %q, want unavailable:captain_store_unconfigured", basis)
	}
	// A captain read ERROR is transient.
	f.withCaptain("", errors.New("store down"))
	_, ref = f.authorize(watchHoldSession("github:bob"))
	watchHoldWantRefused(t, nil, ref, http.StatusServiceUnavailable, dispatchHoldCodeClearUnevaluable)
}

// P15: the hotfix exemption is evaluated on the run being dispatched.
func TestWatchHoldPolicy_HotfixExemptEvaluatesDispatchedRun(t *testing.T) {
	ctx := context.Background()
	f := newWatchHoldLineageFixture()
	parent := f.rr.seedRun()
	child := f.child(parent.ID)
	f.link(child.ID, uuid.New(), true)
	if !f.s.watchHoldExemptForHotfix(ctx, child) {
		t.Error("hotfix-linked child: exempt = false, want true")
	}
	if f.s.watchHoldExemptForHotfix(ctx, parent) {
		t.Error("non-hotfix parent: exempt = true, want false")
	}
	if f.s.watchHoldExemptForHotfix(ctx, f.child(uuid.New())) {
		t.Error("unresolved lineage: exempt = true, want false (keeps the hold)")
	}
	f.cmp.err = errors.New("db down")
	if f.s.watchHoldExemptForHotfix(ctx, child) {
		t.Error("read error: exempt = true, want false (keeps the hold)")
	}
	f.s.cfg.CampaignRepo = nil
	if f.s.watchHoldExemptForHotfix(ctx, child) {
		t.Error("unwired campaign repository: exempt = true, want false (keeps the hold)")
	}
}
