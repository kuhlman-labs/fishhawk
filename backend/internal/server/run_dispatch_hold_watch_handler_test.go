package server

// Handler tests for watch-set dispatch holds (#5714 slice 4, H1-H16): the
// verb driven with a resolved watch seat on ctx (memory stores), plus the
// run-bound exposure of the new hold fields and categories. Every test reads
// COMMITTED chain state after the call, and seeds prior state BY
// CONSTRUCTION (never through the verb under test).

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// watchHoldHandlerAudit is a holdAudit whose reads (the guard's included)
// carry each appended row's actor kind and subject, which the shared
// auditFake drops: the reset guard keys on a HUMAN clear (ActorUser), as the
// Postgres repository records it.
type watchHoldHandlerAudit struct{ *holdAudit }

type watchHoldHandlerActorReader struct {
	inner audit.ChainReader
	h     *holdAudit
}

func (r watchHoldHandlerActorReader) ListForRunByCategory(ctx context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	out, err := r.inner.ListForRunByCategory(ctx, runID, category)
	if err != nil {
		return nil, err
	}
	r.h.mu.Lock()
	defer r.h.mu.Unlock()
	for _, e := range out {
		if e != nil && e.Sequence > 0 && int(e.Sequence) <= len(r.h.appended) {
			ap := r.h.appended[e.Sequence-1]
			e.ActorKind, e.ActorSubject = ap.ActorKind, ap.ActorSubject
		}
	}
	return out, nil
}

func (a *watchHoldHandlerAudit) ListForRunByCategory(ctx context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	return watchHoldHandlerActorReader{inner: a.holdAudit, h: a.holdAudit}.ListForRunByCategory(ctx, runID, category)
}

func (a *watchHoldHandlerAudit) AppendChainedGuarded(ctx context.Context, p audit.ChainAppendParams, guard audit.AppendGuard) (*audit.Entry, error) {
	if guard == nil {
		return a.holdAudit.AppendChainedGuarded(ctx, p, nil)
	}
	return a.holdAudit.AppendChainedGuarded(ctx, p, func(ctx context.Context, read audit.ChainReader) error {
		return guard(ctx, watchHoldHandlerActorReader{inner: read, h: a.holdAudit})
	})
}

// watchHoldHandlerFixture is a Server over memory run, campaign, audit and
// watch seat stores holding one live hold_dispatch seat.
type watchHoldHandlerFixture struct {
	s     *Server
	rr    *orchestratorRepo
	aud   *holdAudit
	cmp   *watchHoldPolicyCampaignRepo
	seats *watchseat.MemoryRepository
	seat  watchseat.Seat
}

func newWatchHoldHandlerFixture(t *testing.T, generation int) *watchHoldHandlerFixture {
	return newWatchHoldHandlerFixtureIDP(t, generation, nil)
}

func newWatchHoldHandlerFixtureIDP(t *testing.T, generation int, idp identity.IdentityProvider) *watchHoldHandlerFixture {
	t.Helper()
	f := &watchHoldHandlerFixture{
		rr: newOrchestratorRepo(), aud: newHoldAudit(), seats: watchseat.NewMemoryRepository(),
		cmp: &watchHoldPolicyCampaignRepo{byRun: map[uuid.UUID][]*campaign.Item{}},
	}
	d := 60
	f.seat = f.seats.Put(watchseat.Seat{
		AccountID: uuid.NewString(), Repository: "o/r", Generation: generation,
		Grants: []string{watchseat.GrantHoldDispatch}, DelayThresholdMinutes: &d,
		TokenID: uuid.NewString(), AttachedAt: time.Now().UTC(),
	})
	cfg := Config{Addr: "127.0.0.1:0", RunRepo: f.rr, AuditRepo: &watchHoldHandlerAudit{f.aud}, CampaignRepo: f.cmp, WatchSeatRepo: f.seats}
	if idp != nil {
		cfg.IdentityProvider = idp
		if fake, ok := idp.(*fakeIdentityProvider); ok {
			cfg.IdentityProvider = &repoRuleIDP{fakeIdentityProvider: fake}
		}
	}
	f.s = New(cfg)
	return f
}

// asWatch puts the fixture's seat and its bearer identity on the request.
func (f *watchHoldHandlerFixture) asWatch(req *http.Request) *http.Request {
	ctx := context.WithValue(req.Context(), ctxKeyIdentity, Identity{
		Subject: f.seat.Subject(), TokenID: f.seat.TokenID, Scopes: []string{"write:runs"},
	})
	return req.WithContext(withWatchSeat(ctx, &f.seat))
}

func watchHoldHandlerAs(id Identity) func(*http.Request) *http.Request {
	return func(req *http.Request) *http.Request {
		return req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, id))
	}
}

func (f *watchHoldHandlerFixture) post(t *testing.T, runID uuid.UUID, body string, withID func(*http.Request) *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v0/runs/"+runID.String()+"/dispatch-hold", strings.NewReader(body))
	req.SetPathValue("run_id", runID.String())
	req = withID(req)
	w := httptest.NewRecorder()
	f.s.handleRunDispatchHold(w, req)
	f.s.bgHoldNotices.Wait()
	return w
}

func (f *watchHoldHandlerFixture) link(runID, campaignID uuid.UUID, hotfix bool) {
	it := &campaign.Item{ID: uuid.New(), CampaignID: campaignID, RunID: &runID}
	if hotfix {
		it.Expedite = &campaign.Expedite{Kind: campaign.ExpediteKindHotfix}
	}
	f.cmp.byRun[runID] = append(f.cmp.byRun[runID], it)
}

func (f *watchHoldHandlerFixture) childOf(parent uuid.UUID) *run.Run {
	r := f.rr.seedRun()
	f.rr.mu.Lock()
	r.DecomposedFrom = &parent
	f.rr.mu.Unlock()
	return r
}

// watchHoldHandlerSeed appends one row BY CONSTRUCTION with actor kind and
// returns its sequence.
func watchHoldHandlerSeed(t *testing.T, aud *holdAudit, runID uuid.UUID, category string, kind audit.ActorKind, subject string, payload any) int64 {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := aud.auditFake.AppendChained(context.Background(), audit.ChainAppendParams{
		RunID: runID, Timestamp: time.Now().UTC(), Category: category, ActorKind: &kind, ActorSubject: &subject, Payload: raw,
	}); err != nil {
		t.Fatalf("seed %s: %v", category, err)
	}
	aud.mu.Lock()
	defer aud.mu.Unlock()
	return int64(len(aud.appended))
}

// watchHoldHandlerSeedWatchSet seeds a watch-set episode of generation gen
// with a one-hour expiry.
func (f *watchHoldHandlerFixture) seedWatchSet(t *testing.T, runID uuid.UUID, gen int, reason string) int64 {
	t.Helper()
	p := runDispatchHoldAuditPayload{Action: runDispatchHoldActionSet, Reason: reason, Actor: f.seat.Subject()}
	p.Setter = &dispatchHoldSetter{Kind: dispatchHoldSetterWatch, SeatID: f.seat.ID, SeatGeneration: gen, DelayThresholdMinutes: 60, DelayKey: "lineage:" + runID.String()}
	exp := time.Now().UTC().Add(time.Hour)
	p.ExpiresAt = &exp
	p.EvidencePaths = []string{"p/evidence.go"}
	return watchHoldHandlerSeed(t, f.aud, runID, CategoryRunDispatchHoldSet, audit.ActorAgent, f.seat.Subject(), p)
}

func watchHoldHandlerWant(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	got, _ := decodeCampaignErrorDetails(t, w)
	if w.Code != status || got != code {
		t.Fatalf("= %d %s; want %d %s", w.Code, w.Body.String(), status, code)
	}
}

func watchHoldHandlerCount(f *watchHoldHandlerFixture, runID uuid.UUID, category string) int {
	return len(f.aud.untilMergedRowsOf(runID, category))
}

const watchHoldHandlerValidSet = `{"action":"set","reason":"watch: conflicting wave","expires_in_minutes":30,"evidence_paths":["p/a.go"]}`

// H1 / H2: a watch set needs a release condition and evidence; the refused
// act commits no set row. A valid set on the same fixture commits one, so the
// refusal is the branch's alone.
func TestWatchHold_SetRequiresReleaseConditionAndEvidence(t *testing.T) {
	for _, tc := range []struct{ name, body, code string }{
		{"H1 no release condition", `{"action":"set","reason":"r","evidence_paths":["p/a.go"]}`, watchHoldCodeReleaseRequired},
		{"H2 no evidence", `{"action":"set","reason":"r","expires_in_minutes":30}`, watchHoldCodeEvidenceRequired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWatchHoldHandlerFixture(t, 1)
			r := f.rr.seedRun()
			watchHoldHandlerWant(t, f.post(t, r.ID, tc.body, f.asWatch), http.StatusUnprocessableEntity, tc.code)
			if n := watchHoldHandlerCount(f, r.ID, CategoryRunDispatchHoldSet); n != 0 {
				t.Fatalf("set rows = %d; want 0", n)
			}
			if w := f.post(t, r.ID, watchHoldHandlerValidSet, f.asWatch); w.Code != http.StatusOK {
				t.Fatalf("control set = %d %s", w.Code, w.Body.String())
			}
			if n := watchHoldHandlerCount(f, r.ID, CategoryRunDispatchHoldSet); n != 1 {
				t.Fatalf("control set rows = %d; want 1", n)
			}
		})
	}
}

// H3: a watch set on a hotfix item's run, or on a decomposed child of one, is
// refused 409 watch_hold_hotfix_item with nothing recorded.
func TestWatchHold_HotfixItemRefused(t *testing.T) {
	f := newWatchHoldHandlerFixture(t, 1)
	hot := f.rr.seedRun()
	f.link(hot.ID, uuid.New(), true)
	child := f.childOf(hot.ID)
	for _, r := range []*run.Run{hot, child} {
		watchHoldHandlerWant(t, f.post(t, r.ID, watchHoldHandlerValidSet, f.asWatch), http.StatusConflict, watchHoldCodeHotfixItem)
		if n := watchHoldHandlerCount(f, r.ID, CategoryRunDispatchHoldSet); n != 0 {
			t.Fatalf("set rows on %s = %d; want 0", r.ID, n)
		}
	}
}

// H4: a renewal re-checks the lineage: a run that joined a hotfix item since
// the set cannot be renewed, and no renewed row commits.
func TestWatchHold_RenewOnHotfixLineageRefused(t *testing.T) {
	f := newWatchHoldHandlerFixture(t, 1)
	r := f.rr.seedRun()
	w := f.post(t, r.ID, watchHoldHandlerValidSet, f.asWatch)
	if w.Code != http.StatusOK {
		t.Fatalf("set = %d %s", w.Code, w.Body.String())
	}
	seq := decodeHoldResponse(t, w).AuditSequence
	f.link(r.ID, uuid.New(), true)
	renew := fmt.Sprintf(`{"action":"renew","reason":"still conflicting","expires_in_minutes":60,"episode_sequence":%d}`, seq)
	watchHoldHandlerWant(t, f.post(t, r.ID, renew, f.asWatch), http.StatusConflict, watchHoldCodeHotfixItem)
	if n := watchHoldHandlerCount(f, r.ID, CategoryRunDispatchHoldRenewed); n != 0 {
		t.Fatalf("renewed rows = %d; want 0", n)
	}
}

// H5: with no campaign repository wired the lineage cannot rule out a
// hotfix: 503 watch_hold_lineage_unavailable (not 409), nothing recorded.
func TestWatchHold_UnwiredCampaignRepoRefuses(t *testing.T) {
	f := newWatchHoldHandlerFixture(t, 1)
	f.s = New(Config{Addr: "127.0.0.1:0", RunRepo: f.rr, AuditRepo: &watchHoldHandlerAudit{f.aud}, WatchSeatRepo: f.seats})
	r := f.rr.seedRun()
	watchHoldHandlerWant(t, f.post(t, r.ID, watchHoldHandlerValidSet, f.asWatch), http.StatusServiceUnavailable, watchHoldCodeLineageUnavailable)
	if n := watchHoldHandlerCount(f, r.ID, CategoryRunDispatchHoldSet); n != 0 {
		t.Fatalf("set rows = %d; want 0", n)
	}
}

// H6 / H14: a run outside any campaign is ADMITTED, keyed on its lineage
// root; a campaign run is keyed on its campaign. The committed setter
// carries the seat id and the seat's generation (3 by construction).
func TestWatchHold_SetRecordsSetterLineageKeyAndGeneration(t *testing.T) {
	f := newWatchHoldHandlerFixture(t, 3)
	root := f.rr.seedRun()
	child := f.childOf(root.ID)
	cmpRun := f.rr.seedRun()
	cid := uuid.New()
	f.link(cmpRun.ID, cid, false)
	for _, tc := range []struct {
		r        *run.Run
		delayKey string
		campaign string
	}{
		{child, "lineage:" + root.ID.String(), ""},
		{cmpRun, "campaign:" + cid.String(), cid.String()},
	} {
		w := f.post(t, tc.r.ID, watchHoldHandlerValidSet, f.asWatch)
		if w.Code != http.StatusOK || !decodeHoldResponse(t, w).Changed {
			t.Fatalf("set = %d %s; want 200 changed", w.Code, w.Body.String())
		}
		rows := f.aud.untilMergedRowsOf(tc.r.ID, CategoryRunDispatchHoldSet)
		if len(rows) != 1 {
			t.Fatalf("set rows = %d; want 1", len(rows))
		}
		var p runDispatchHoldAuditPayload
		if err := json.Unmarshal(rows[0].Payload, &p); err != nil {
			t.Fatal(err)
		}
		s := p.Setter
		if s == nil || s.Kind != dispatchHoldSetterWatch || s.SeatID != f.seat.ID || s.SeatGeneration != 3 ||
			s.DelayThresholdMinutes != 60 || s.DelayKey != tc.delayKey || s.CampaignID != tc.campaign {
			t.Fatalf("setter = %+v; want watch seat %s gen 3, delay_key %s, campaign %q", s, f.seat.ID, tc.delayKey, tc.campaign)
		}
	}
}

// H7 (the issue's counterfactual): an operator-agent clear of a watch-set
// episode is refused 403 with no cleared row and one clear_refused row.
func TestWatchHold_OperatorAgentClearOfWatchEpisodeRefused(t *testing.T) {
	f := newWatchHoldHandlerFixture(t, 1)
	r := f.rr.seedRun()
	seq := f.seedWatchSet(t, r.ID, 1, "watch: conflicting wave")
	w := f.post(t, r.ID, `{"action":"clear","reason":"unblock"}`, holdSupersedeOperatorAgent)
	watchHoldHandlerWant(t, w, http.StatusForbidden, dispatchHoldCodeClearForbidden)
	if n := watchHoldHandlerCount(f, r.ID, CategoryRunDispatchHoldCleared); n != 0 {
		t.Fatalf("cleared rows = %d; want 0", n)
	}
	refused := f.aud.untilMergedRowsOf(r.ID, CategoryRunDispatchHoldClearRefused)
	var rp dispatchHoldClearRefusedPayload
	if len(refused) != 1 || json.Unmarshal(refused[0].Payload, &rp) != nil || rp.SetSequence != seq || rp.SetterKind != dispatchHoldSetterWatch {
		t.Fatalf("clear_refused rows = %+v; want one for set %d (setter watch)", refused, seq)
	}
}

// H8: the watch clears only its own seat generation's episodes: an operator
// episode and a generation-1 watch episode are both refused to a
// generation-2 seat, with no cleared row.
func TestWatchHold_WatchClearOfForeignEpisodeRefused(t *testing.T) {
	t.Run("operator episode", func(t *testing.T) {
		f := newWatchHoldHandlerFixture(t, 1)
		r := f.rr.seedRun()
		op := runDispatchHoldAuditPayload{Action: runDispatchHoldActionSet, Reason: "operator hold", Actor: "github:ops"}
		op.Setter = &dispatchHoldSetter{Kind: dispatchHoldSetterHuman, Subject: "github:ops"}
		seq := watchHoldHandlerSeed(t, f.aud, r.ID, CategoryRunDispatchHoldSet, audit.ActorUser, "github:ops", op)
		w := f.post(t, r.ID, fmt.Sprintf(`{"action":"clear","reason":"mine now","episode_sequence":%d}`, seq), f.asWatch)
		watchHoldHandlerWant(t, w, http.StatusForbidden, watchHoldCodeNotOwned)
		if n := watchHoldHandlerCount(f, r.ID, CategoryRunDispatchHoldCleared); n != 0 {
			t.Fatalf("cleared rows = %d; want 0", n)
		}
	})
	t.Run("earlier generation", func(t *testing.T) {
		f := newWatchHoldHandlerFixture(t, 2)
		r := f.rr.seedRun()
		seq := f.seedWatchSet(t, r.ID, 1, "gen 1 hold")
		w := f.post(t, r.ID, fmt.Sprintf(`{"action":"clear","reason":"done","episode_sequence":%d}`, seq), f.asWatch)
		watchHoldHandlerWant(t, w, http.StatusForbidden, watchHoldCodeNotOwned)
		if n := watchHoldHandlerCount(f, r.ID, CategoryRunDispatchHoldCleared); n != 0 {
			t.Fatalf("cleared rows = %d; want 0", n)
		}
	})
	t.Run("own generation clears", func(t *testing.T) {
		f := newWatchHoldHandlerFixture(t, 1)
		r := f.rr.seedRun()
		seq := f.seedWatchSet(t, r.ID, 1, "gen 1 hold")
		w := f.post(t, r.ID, fmt.Sprintf(`{"action":"clear","reason":"done","episode_sequence":%d}`, seq), f.asWatch)
		if w.Code != http.StatusOK || !decodeHoldResponse(t, w).Changed {
			t.Fatalf("own clear = %d %s; want 200 changed", w.Code, w.Body.String())
		}
	})
}

// watchHoldHandlerGateRun stamps r with the policy fixture's repository,
// workflow and spec, and puts the same spec on the default branch.
func (f *watchHoldHandlerFixture) gateRun(r *run.Run, spec []byte) {
	f.rr.mu.Lock()
	r.Repo, r.WorkflowID, r.WorkflowSpec = watchHoldPolicyRepo, "feature_change", spec
	f.rr.mu.Unlock()
	withRepoRule(f.s, spec)
}

// H9 / H10: a human clears a watch-set episode only by meeting a gate (H9) or,
// with no approval gate on the held workflow, the captain tier (H10). A human
// who meets neither is refused with a clear_refused row and no cleared row.
func TestWatchHold_HumanClearAuthority(t *testing.T) {
	gate := watchHoldPolicySpec([]string{"count: 1\nmin_permission: write"}, nil)
	gateless := watchHoldPolicySpec(nil, []string{"count: 1\nmin_permission: write"})
	for _, tc := range []struct {
		name     string
		spec     []byte
		perm     identity.Permission
		wantKind string // "" = refused
	}{
		{"H9 gate predicate met", gate, identity.PermissionAdmin, dispatchHoldAuthorityApprovalGate},
		{"H9 gate predicate not met", gate, identity.PermissionRead, ""},
		{"H10 gateless captain tier met", gateless, identity.PermissionAdmin, dispatchHoldAuthorityCaptainTier},
		{"H10 gateless captain tier not met", gateless, identity.PermissionRead, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWatchHoldHandlerFixtureIDP(t, 1, &fakeIdentityProvider{perm: tc.perm})
			r := f.rr.seedRun()
			f.gateRun(r, tc.spec)
			seq := f.seedWatchSet(t, r.ID, 1, "watch: conflicting wave")
			w := f.post(t, r.ID, `{"action":"clear","reason":"reviewed"}`, watchHoldHandlerAs(watchHoldSession("github:bob")))
			clears := f.aud.untilMergedRowsOf(r.ID, CategoryRunDispatchHoldCleared)
			if tc.wantKind == "" {
				watchHoldHandlerWant(t, w, http.StatusForbidden, dispatchHoldCodeClearForbidden)
				if len(clears) != 0 {
					t.Fatalf("cleared rows = %d; want 0", len(clears))
				}
				if n := watchHoldHandlerCount(f, r.ID, CategoryRunDispatchHoldClearRefused); n != 1 {
					t.Fatalf("clear_refused rows = %d; want 1", n)
				}
				return
			}
			if w.Code != http.StatusOK {
				t.Fatalf("clear = %d %s; want 200", w.Code, w.Body.String())
			}
			var p runDispatchHoldAuditPayload
			if len(clears) != 1 || json.Unmarshal(clears[0].Payload, &p) != nil || p.ClearsSetSequence != seq ||
				p.Authority == nil || p.Authority.Kind != tc.wantKind {
				t.Fatalf("cleared rows = %+v; want one clearing %d with authority %s", clears, seq, tc.wantKind)
			}
		})
	}
}

// H11 / H12: after a human clear of a watch episode the watch may set ONE
// new episode, with a reason the cleared episode did not use; a second
// watch episode since that clear is refused 409 watch_hold_reset_limit.
func TestWatchHold_ResetAfterHumanClear(t *testing.T) {
	setup := func(t *testing.T) (*watchHoldHandlerFixture, *run.Run) {
		f := newWatchHoldHandlerFixture(t, 1)
		r := f.rr.seedRun()
		s1 := f.seedWatchSet(t, r.ID, 1, "watch: first reason")
		clear := runDispatchHoldAuditPayload{Action: runDispatchHoldActionClear, Reason: "human cleared", Actor: "github:captain", ClearsSetSequence: s1}
		clear.Release = dispatchHoldReleaseManual
		watchHoldHandlerSeed(t, f.aud, r.ID, CategoryRunDispatchHoldCleared, audit.ActorUser, "github:captain", clear)
		return f, r
	}
	t.Run("H12 reused reason refused", func(t *testing.T) {
		f, r := setup(t)
		body := `{"action":"set","reason":"watch: first reason","expires_in_minutes":30,"evidence_paths":["p/a.go"]}`
		watchHoldHandlerWant(t, f.post(t, r.ID, body, f.asWatch), http.StatusConflict, watchHoldCodeReasonNotFresh)
		if n := watchHoldHandlerCount(f, r.ID, CategoryRunDispatchHoldSet); n != 1 {
			t.Fatalf("set rows = %d; want only S1", n)
		}
	})
	t.Run("H11 second episode refused", func(t *testing.T) {
		f, r := setup(t)
		if w := f.post(t, r.ID, watchHoldHandlerValidSet, f.asWatch); w.Code != http.StatusOK || !decodeHoldResponse(t, w).Changed {
			t.Fatalf("first reset set = %d %s; want 200 changed", w.Code, w.Body.String())
		}
		s2 := f.aud.untilMergedRowsOf(r.ID, CategoryRunDispatchHoldSet)
		if len(s2) != 2 {
			t.Fatalf("set rows = %d; want 2", len(s2))
		}
		// End S2 by a system expiry release so the next set is not a no-op.
		rel := runDispatchHoldAuditPayload{Action: runDispatchHoldActionClear, Reason: "expired", Actor: runDispatchHoldSystemActor, ClearsSetSequence: 3}
		rel.Release = dispatchHoldReleaseExpired
		watchHoldHandlerSeed(t, f.aud, r.ID, CategoryRunDispatchHoldCleared, audit.ActorSystem, runDispatchHoldSystemActor, rel)
		body := `{"action":"set","reason":"watch: third reason","expires_in_minutes":30,"evidence_paths":["p/a.go"]}`
		watchHoldHandlerWant(t, f.post(t, r.ID, body, f.asWatch), http.StatusConflict, watchHoldCodeResetLimit)
		if n := watchHoldHandlerCount(f, r.ID, CategoryRunDispatchHoldSet); n != 2 {
			t.Fatalf("set rows = %d; want 2", n)
		}
	})
}

// H13: a watch clear or renew must name its episode (400, nothing recorded).
func TestWatchHold_ClearAndRenewRequireEpisodeSequence(t *testing.T) {
	for _, body := range []string{
		`{"action":"clear","reason":"done"}`,
		`{"action":"renew","reason":"more","expires_in_minutes":60}`,
	} {
		f := newWatchHoldHandlerFixture(t, 1)
		r := f.rr.seedRun()
		f.seedWatchSet(t, r.ID, 1, "watch: hold")
		w := f.post(t, r.ID, body, f.asWatch)
		code, details := decodeCampaignErrorDetails(t, w)
		if w.Code != http.StatusBadRequest || code != "validation_failed" || details["field"] != "episode_sequence" {
			t.Fatalf("%s = %d %s; want 400 on episode_sequence", body, w.Code, w.Body.String())
		}
		if n := watchHoldHandlerCount(f, r.ID, CategoryRunDispatchHoldCleared) + watchHoldHandlerCount(f, r.ID, CategoryRunDispatchHoldRenewed); n != 0 {
			t.Fatalf("%s committed %d rows; want 0", body, n)
		}
	}
}

// watchHoldHandlerGetAs reads GET /v0/runs/{id} as id.
func watchHoldHandlerGetAs(t *testing.T, s *Server, runID uuid.UUID, id Identity) (runResponse, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v0/runs/"+runID.String(), nil)
	req.SetPathValue("run_id", runID.String())
	req = withIdentity(req, id)
	w := httptest.NewRecorder()
	// An operator read can retry an owed notice on the shared server.
	t.Cleanup(s.waitHoldNotices)
	s.handleGetRun(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET = %d %s", w.Code, w.Body.String())
	}
	var resp runResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	return resp, w.Body.String()
}

// H15: a run-bound mcp:run: caller sees no setter, evidence_paths or
// expires_at on an OWN or an INHERITED watch hold; the own hold's reason
// stays (Q3), and an operator sees all three.
func TestGetRun_RunBoundWatchHoldFieldsRedacted(t *testing.T) {
	f := newWatchHoldHandlerFixture(t, 1)
	parent := f.rr.seedRun()
	child := f.childOf(parent.ID)
	own := f.rr.seedRun()
	f.seedWatchSet(t, parent.ID, 1, "parent watch reason")
	f.seedWatchSet(t, own.ID, 1, "own watch reason")
	for _, tc := range []struct {
		name   string
		runID  uuid.UUID
		reason string
	}{
		{"own", own.ID, "own watch reason"},
		{"inherited", child.ID, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runBound := Identity{Subject: "mcp:run:" + tc.runID.String(), TokenID: "tok-run", Scopes: []string{"read:runs"}}
			resp, body := watchHoldHandlerGetAs(t, f.s, tc.runID, runBound)
			h := resp.DispatchHold
			if h == nil || h.Setter != nil || h.EvidencePaths != nil || h.ExpiresAt != nil || h.Reason != tc.reason {
				t.Fatalf("run-bound dispatch_hold = %+v; want held with setter, evidence_paths and expires_at withheld, reason %q", h, tc.reason)
			}
			for _, leak := range []string{`"setter"`, "p/evidence.go", `"expires_at"`, f.seat.ID} {
				if strings.Contains(body, leak) {
					t.Fatalf("run-bound body carries %q: %s", leak, body)
				}
			}
			op := Identity{Subject: "github:ops", TokenID: "tok-op", Scopes: []string{"read:runs"}}
			resp, _ = watchHoldHandlerGetAs(t, f.s, tc.runID, op)
			if h := resp.DispatchHold; h == nil || h.Setter == nil || len(h.EvidencePaths) != 1 || h.ExpiresAt == nil {
				t.Fatalf("operator dispatch_hold = %+v; want setter, evidence_paths and expires_at", h)
			}
		})
	}
}

// H16: a run-bound subject's audit reads (per-run, global, category-named
// included) omit run_dispatch_hold_renewed, _notice and _delay_escalated;
// run_dispatch_hold_cleared and _clear_refused stay visible to it, and an
// operator sees every one.
func TestAuditReads_RunBoundWithholdsHoldRenewedNoticeAndDelay(t *testing.T) {
	f := newRunHoldFixture(t)
	held := f.rr.seedRun()
	setSeq := f.aud.untilMergedSeedPayload(t, held.ID, CategoryRunDispatchHoldSet,
		runDispatchHoldAuditPayload{Action: runDispatchHoldActionSet, Reason: "r", Actor: "watch/o/r"})
	f.aud.untilMergedSeedPayload(t, held.ID, CategoryRunDispatchHoldRenewed,
		dispatchHoldRenewedPayload{RenewsSetSequence: setSeq, Reason: "r2", ExpiresAt: time.Now().UTC().Add(time.Hour), Actor: "watch/o/r"})
	f.aud.untilMergedSeedPayload(t, held.ID, CategoryRunDispatchHoldNotice,
		dispatchHoldNoticePayload{Phase: "claimed", ActSequence: setSeq, Act: "set", Recipient: "operator", Attempt: 1})
	f.aud.untilMergedSeedPayload(t, held.ID, CategoryRunDispatchHoldDelayEscalated,
		dispatchHoldDelayPayload{Phase: "claimed", DelayKey: "lineage:" + held.ID.String(), Multiple: 1, HeldRuns: []string{uuid.NewString()}})
	f.aud.untilMergedSeedPayload(t, held.ID, CategoryRunDispatchHoldClearRefused,
		dispatchHoldClearRefusedPayload{SetSequence: setSeq, SetterKind: dispatchHoldSetterWatch, Actor: "operator-agent/ops", Code: dispatchHoldCodeClearForbidden, Action: "clear"})
	f.aud.untilMergedSeedPayload(t, held.ID, CategoryRunDispatchHoldCleared,
		runDispatchHoldAuditPayload{Action: runDispatchHoldActionClear, Reason: "c", Actor: "watch/o/r", ClearsSetSequence: setSeq})

	read := func(t *testing.T, id Identity, global bool, category string) map[string]bool {
		t.Helper()
		path := "/v0/runs/" + held.ID.String() + "/audit"
		if global {
			path = "/v0/audit"
		}
		req := httptest.NewRequest(http.MethodGet, path, nil)
		q := req.URL.Query()
		if category != "" {
			q.Set("category", category)
		}
		if global {
			q.Set("run_id", held.ID.String())
		}
		req.URL.RawQuery = q.Encode()
		req.SetPathValue("run_id", held.ID.String())
		req = withIdentity(req, id)
		w := httptest.NewRecorder()
		if global {
			f.s.handleListGlobalAudit(w, req)
		} else {
			f.s.handleListRunAudit(w, req)
		}
		if w.Code != http.StatusOK {
			t.Fatalf("%s = %d %s", path, w.Code, w.Body.String())
		}
		var body struct {
			Items []struct {
				Category string `json:"category"`
			} `json:"items"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		out := map[string]bool{}
		for _, it := range body.Items {
			out[it.Category] = true
		}
		return out
	}
	withheld := []string{CategoryRunDispatchHoldRenewed, CategoryRunDispatchHoldNotice, CategoryRunDispatchHoldDelayEscalated}
	visible := []string{CategoryRunDispatchHoldCleared, CategoryRunDispatchHoldClearRefused}
	runBound := Identity{Subject: "mcp:run:" + held.ID.String(), TokenID: "tok-run", Scopes: []string{"read:audit"}}
	op := Identity{Subject: "github:ops", TokenID: "tok-op", Scopes: []string{"read:audit"}}
	for _, global := range []bool{false, true} {
		got := read(t, runBound, global, "")
		for _, c := range withheld {
			if got[c] {
				t.Errorf("global=%v: run-bound read sees %s; want withheld", global, c)
			}
			if named := read(t, runBound, global, c); named[c] {
				t.Errorf("global=%v: run-bound category-named read sees %s; want withheld", global, c)
			}
		}
		for _, c := range visible {
			if !got[c] {
				t.Errorf("global=%v: run-bound read lacks %s; want it visible", global, c)
			}
		}
		opGot := read(t, op, global, "")
		for _, c := range append(withheld, visible...) {
			if !opGot[c] {
				t.Errorf("global=%v: operator read lacks %s", global, c)
			}
		}
	}
}
