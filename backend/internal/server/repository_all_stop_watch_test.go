package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/allstop"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// The officer of the watch's arm of the all-stop verbs (#6185), on the
// memory seat store and the fake all-stop store with the decision-point
// audience stubbed. The Postgres paths are repository_all_stop_watch_pg_test.go.

// watchAllStopFixture is one server with a watch seat on allStopVerbRepo.
type watchAllStopFixture struct {
	s     *Server
	store *fakeAllStopStore
	aud   *auditFake
	seats *watchseat.MemoryRepository
	seat  watchseat.Seat
	// audienceRuns / audienceErr are the stubbed audience's answer.
	audienceRuns []uuid.UUID
	audienceErr  error
	// audienceCalls counts the stubbed audience.
	audienceCalls int
}

func newWatchAllStopFixture(t *testing.T, grants ...string) *watchAllStopFixture {
	t.Helper()
	if grants == nil {
		grants = []string{watchseat.GrantAllStop}
	}
	f := &watchAllStopFixture{store: newFakeAllStopStore(), aud: &auditFake{}, seats: watchseat.NewMemoryRepository()}
	f.seat = f.seats.Put(watchseat.Seat{Repository: allStopVerbRepo, Generation: 2, Grants: grants,
		TokenID: uuid.NewString(), AttachedAt: time.Now().UTC()})
	f.s = New(Config{Addr: "127.0.0.1:0", AllStopStore: f.store, AuditRepo: f.aud, WatchSeatRepo: f.seats})
	prev := watchAllStopAudience
	watchAllStopAudience = func(context.Context, pgx.Tx, *uuid.UUID, string) (watchAudience, error) {
		f.audienceCalls++
		return watchAudience{Runs: f.audienceRuns}, f.audienceErr
	}
	t.Cleanup(func() { watchAllStopAudience = prev })
	return f
}

func (f *watchAllStopFixture) watchID() Identity {
	return Identity{Subject: f.seat.Subject(), TokenID: f.seat.TokenID, AccountID: f.seat.AccountID,
		Scopes: []string{"read:runs", "write:runs"}}
}

// serve drives one all-stop handler as the watch seat (seat on the context
// unless noSeat) and drains the detached notice deliveries.
func (f *watchAllStopFixture) serve(t *testing.T, method, target, body string, noSeat bool) *httptest.ResponseRecorder {
	t.Helper()
	return f.serveAs(t, method, target, body, f.watchID(), !noSeat)
}

func (f *watchAllStopFixture) serveAs(t *testing.T, method, target, body string, id Identity, withSeat bool) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, target, nil)
	} else {
		req = httptest.NewRequest(method, target, strings.NewReader(body))
	}
	ctx := context.WithValue(req.Context(), ctxKeyIdentity, id)
	if withSeat {
		seat := f.seat
		ctx = withWatchSeat(ctx, &seat)
	}
	req = req.WithContext(ctx)
	w := httptest.NewRecorder()
	switch {
	case method == http.MethodGet:
		f.s.handleGetAllStop(w, req)
	case strings.HasSuffix(target, "/engage"):
		f.s.handleAllStopEngage(w, req)
	default:
		f.s.handleAllStopRelease(w, req)
	}
	f.s.waitWatchActNotices()
	return w
}

// refusalRows returns the codes of every watch_action_refused append the
// counting audit fake received (one per attempt).
func (f *watchAllStopFixture) refusalRows(t *testing.T) []string {
	t.Helper()
	f.aud.mu.Lock()
	defer f.aud.mu.Unlock()
	var codes []string
	for _, p := range f.aud.globalAppended {
		if p.Category != auditWatchActionRefused {
			continue
		}
		var body struct {
			Code string `json:"code"`
		}
		if err := json.Unmarshal(p.Payload, &body); err != nil {
			t.Fatalf("refusal payload: %v", err)
		}
		codes = append(codes, body.Code)
	}
	return codes
}

// engageWatchStop seeds a watch-owned stop of the fixture seat BY
// CONSTRUCTION (the store's Apply and the real Engage verb).
func (f *watchAllStopFixture) engageWatchStop(t *testing.T, generation int) allstop.Stop {
	t.Helper()
	now := time.Now().UTC()
	exp := now.Add(time.Hour)
	applied, err := f.store.Apply(context.Background(), allstop.ApplyParams{
		Repo: allStopVerbRepo, Actor: f.seat.Subject(), ActorKind: audit.ActorAgent, Timestamp: now,
	}, func(st allstop.State) (allstop.Event, error) {
		return allstop.Engage(st, allstop.EngageInput{
			Repo: allStopVerbRepo, Actor: f.seat.Subject(), ActorKind: string(audit.ActorAgent), Agent: true,
			Reason: "watch hold", ExpiresAt: &exp, Now: now,
			Watch: &allstop.WatchOwner{SeatID: f.seat.ID, Generation: generation}, WatchMaxExpiry: 24 * time.Hour,
		})
	})
	if err != nil {
		t.Fatalf("seed watch stop: %v", err)
	}
	for _, st := range applied.State.Engaged {
		if st.StopID == applied.Event.StopID {
			return st
		}
	}
	t.Fatal("seeded watch stop not folded")
	return allstop.Stop{}
}

func watchEngageBody(repo string, expiresAt *time.Time) string {
	if expiresAt == nil {
		return `{"repo":"` + repo + `","reason":"watch hold"}`
	}
	return `{"repo":"` + repo + `","reason":"watch hold","expires_at":"` + expiresAt.UTC().Format(time.RFC3339Nano) + `"}`
}

func inHours(h float64) *time.Time {
	v := time.Now().Add(time.Duration(h * float64(time.Hour)))
	return &v
}

// TestNew_WatchAllStopMaxExpiryDefault lives in server_test.go.

// TestAllStopGuard_WatchArms: a watch subject with no seat on the context
// is all_stop_agent_forbidden; a seat without all_stop is
// watch_grant_not_held; another repository is watch_repository_mismatch on
// GET, engage and release. Each writes exactly one refusal row and nothing
// else.
func TestAllStopGuard_WatchArms(t *testing.T) {
	other := "acme/other"
	cases := []struct {
		name, method, target, body string
		grants                     []string
		noSeat                     bool
		code                       string
	}{
		{"engage seat-less", http.MethodPost, "/v0/all-stop/engage", watchEngageBody(allStopVerbRepo, inHours(1)), nil, true, "all_stop_agent_forbidden"},
		{"release seat-less", http.MethodPost, "/v0/all-stop/release", releaseBody(allStopVerbRepo, uuid.NewString()), nil, true, "all_stop_agent_forbidden"},
		{"get seat-less", http.MethodGet, "/v0/all-stop?repo=" + allStopVerbRepo, "", nil, true, "all_stop_agent_forbidden"},
		{"engage no grant", http.MethodPost, "/v0/all-stop/engage", watchEngageBody(allStopVerbRepo, inHours(1)), []string{watchseat.GrantPromotion}, false, "watch_grant_not_held"},
		{"release no grant", http.MethodPost, "/v0/all-stop/release", releaseBody(allStopVerbRepo, uuid.NewString()), []string{watchseat.GrantPromotion}, false, "watch_grant_not_held"},
		{"get no grant", http.MethodGet, "/v0/all-stop?repo=" + allStopVerbRepo, "", []string{watchseat.GrantPromotion}, false, "watch_grant_not_held"},
		{"engage other repo", http.MethodPost, "/v0/all-stop/engage", watchEngageBody(other, inHours(1)), nil, false, "watch_repository_mismatch"},
		{"release other repo", http.MethodPost, "/v0/all-stop/release", releaseBody(other, uuid.NewString()), nil, false, "watch_repository_mismatch"},
		{"get other repo", http.MethodGet, "/v0/all-stop?repo=" + other, "", nil, false, "watch_repository_mismatch"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newWatchAllStopFixture(t, tc.grants...)
			w := f.serve(t, tc.method, tc.target, tc.body, tc.noSeat)
			if w.Code != http.StatusForbidden || allStopErrCode(t, w) != tc.code {
				t.Fatalf("= %d %s; want 403 %s", w.Code, w.Body.String(), tc.code)
			}
			if got := f.refusalRows(t); len(got) != 1 || got[0] != tc.code {
				t.Fatalf("refusal rows = %v; want exactly [%s]", got, tc.code)
			}
			if n := allStopEntryCount(f.store); n != 0 {
				t.Fatalf("all-stop rows = %d, want 0", n)
			}
			if f.audienceCalls != 0 {
				t.Fatalf("audience read %d times before the refusal", f.audienceCalls)
			}
		})
	}
}

// TestAllStopWatch_RefusalRowAccounting (constraints 1, 2, 5): for EACH wire
// answer a watch request can receive, the watch caller gets the code and
// EXACTLY ONE watch_action_refused append attempt naming it (counting audit
// fake) and ZERO new all-stop rows; for the refusals a human can reach on the
// same shared writer, a human caller gets the same code and ZERO refusal rows.
func TestAllStopWatch_RefusalRowAccounting(t *testing.T) {
	type setup func(t *testing.T, f *watchAllStopFixture) (method, target, body string)
	engage := func(body string) setup {
		return func(*testing.T, *watchAllStopFixture) (string, string, string) {
			return http.MethodPost, "/v0/all-stop/engage", body
		}
	}
	release := func(stopID func(t *testing.T, f *watchAllStopFixture) string) setup {
		return func(t *testing.T, f *watchAllStopFixture) (string, string, string) {
			return http.MethodPost, "/v0/all-stop/release", releaseBody(allStopVerbRepo, stopID(t, f))
		}
	}
	get := func(repo string) setup {
		return func(*testing.T, *watchAllStopFixture) (string, string, string) {
			return http.MethodGet, "/v0/all-stop?repo=" + repo, ""
		}
	}
	ownStop := func(t *testing.T, f *watchAllStopFixture) string {
		return f.engageWatchStop(t, f.seat.Generation).StopID
	}
	humanStop := func(t *testing.T, f *watchAllStopFixture) string {
		return engageAllStopForTest(t, f.store, nil, allStopVerbRepo, "github:h", "human hold").StopID
	}
	past := time.Now().Add(-time.Minute)
	cases := []struct {
		name   string
		setup  setup
		before func(t *testing.T, f *watchAllStopFixture)
		status int
		code   string
		// human: the same request as an untenanted human answers the same
		// code (a shared refusal), checked for zero refusal rows.
		human bool
	}{
		{name: "engage unknown key", setup: engage(`{"repo":"` + allStopVerbRepo + `","reason":"r","extra":1}`), status: 400, code: "validation_failed", human: true},
		{name: "engage trailing data", setup: engage(watchEngageBody(allStopVerbRepo, inHours(1)) + `{}`), status: 400, code: "validation_failed", human: true},
		{name: "engage invalid repo", setup: engage(`{"repo":"nope","reason":"r"}`), status: 400, code: "validation_failed", human: true},
		{name: "release stop_id not a uuid", setup: func(*testing.T, *watchAllStopFixture) (string, string, string) {
			return http.MethodPost, "/v0/all-stop/release", `{"repo":"` + allStopVerbRepo + `","stop_id":"x","acknowledgment":"a"}`
		}, status: 400, code: "validation_failed", human: true},
		{name: "release acknowledgment empty", setup: func(*testing.T, *watchAllStopFixture) (string, string, string) {
			return http.MethodPost, "/v0/all-stop/release", `{"repo":"` + allStopVerbRepo + `","stop_id":"` + uuid.NewString() + `","acknowledgment":" "}`
		}, status: 400, code: "validation_failed", human: true},
		{name: "engage expires_at not future", setup: engage(watchEngageBody(allStopVerbRepo, &past)), status: 400, code: "validation_failed", human: true},
		{name: "engage expiry required", setup: engage(watchEngageBody(allStopVerbRepo, nil)), status: 400, code: "watch_all_stop_expiry_required"},
		{name: "engage expiry too far", setup: engage(watchEngageBody(allStopVerbRepo, inHours(25))), status: 400, code: "watch_all_stop_expiry_too_far"},
		{name: "engage seat retired", setup: engage(watchEngageBody(allStopVerbRepo, inHours(1))), before: func(t *testing.T, f *watchAllStopFixture) {
			watchAllStopBeforeCommit = func(ctx context.Context, seat watchseat.Seat) {
				if _, err := f.seats.Retire(ctx, seat.AccountID, seat.ID, watchseat.RetireParams{Reason: watchseat.ReasonRetiredByHuman, By: "github:captain"}); err != nil {
					t.Errorf("retire: %v", err)
				}
			}
			t.Cleanup(func() { watchAllStopBeforeCommit = nil })
		}, status: 401, code: "watch_seat_retired"},
		{name: "engage seat invalid", setup: engage(watchEngageBody(allStopVerbRepo, inHours(1))), before: func(t *testing.T, f *watchAllStopFixture) {
			bad := f.seat
			bad.Generation = 0
			f.seats.Put(bad)
		}, status: 401, code: "watch_seat_invalid"},
		{name: "release not owned (fast path)", setup: release(humanStop), status: 403, code: "watch_all_stop_not_owned"},
		{name: "release not owned (under the lock)", setup: release(ownStop), before: func(t *testing.T, f *watchAllStopFixture) {
			watchAllStopInSeatTx = func(context.Context, watchseat.Seat) error {
				rewriteSeatGeneration(t, f.store, 99)
				return nil
			}
			t.Cleanup(func() { watchAllStopInSeatTx = nil })
		}, status: 403, code: "watch_all_stop_not_owned"},
		{name: "release not found", setup: release(func(*testing.T, *watchAllStopFixture) string { return uuid.NewString() }), status: 404, code: "all_stop_not_found", human: true},
		{name: "release already released", setup: release(func(t *testing.T, f *watchAllStopFixture) string {
			st := humanStop(t, f)
			releaseAsCaptainForTest(t, f.store, st)
			return st
		}), status: 409, code: "all_stop_already_released", human: true},
		{name: "release lost to a concurrent winner", setup: release(ownStop), before: func(t *testing.T, f *watchAllStopFixture) {
			watchAllStopInSeatTx = func(context.Context, watchseat.Seat) error {
				f.store.mu.Lock()
				id := lastStopID(t, f.store)
				f.store.mu.Unlock()
				releaseAsCaptainForTest(t, f.store, id)
				return nil
			}
			t.Cleanup(func() { watchAllStopInSeatTx = nil })
		}, status: 409, code: "all_stop_already_released"},
		{name: "engage bound invalid", setup: engage(watchEngageBody(allStopVerbRepo, inHours(1))), before: func(_ *testing.T, f *watchAllStopFixture) {
			f.s.cfg.WatchAllStopMaxExpiry = -time.Hour
		}, status: 500, code: "watch_all_stop_bound_invalid"},
		{name: "engage no store", setup: engage(watchEngageBody(allStopVerbRepo, inHours(1))), before: func(_ *testing.T, f *watchAllStopFixture) {
			f.s.cfg.AllStopStore = nil
		}, status: 503, code: allStopUnavailableCode},
		{name: "release admission read error", setup: release(func(*testing.T, *watchAllStopFixture) string { return uuid.NewString() }), before: func(_ *testing.T, f *watchAllStopFixture) {
			f.store.readErr = errors.New("read failed")
		}, status: 503, code: allStopUnavailableCode, human: true},
		{name: "engage audience unverifiable", setup: engage(watchEngageBody(allStopVerbRepo, inHours(1))), before: func(_ *testing.T, f *watchAllStopFixture) {
			f.audienceErr = fmt.Errorf("%w: scope", errWatchAudienceUnverifiable)
		}, status: 503, code: "watch_notice_audience_unverifiable"},
		{name: "release audience unverifiable", setup: release(ownStop), before: func(_ *testing.T, f *watchAllStopFixture) {
			f.audienceErr = fmt.Errorf("%w: scope", errWatchAudienceUnverifiable)
		}, status: 503, code: "watch_notice_audience_unverifiable"},
		{name: "engage seat store missing", setup: engage(watchEngageBody(allStopVerbRepo, inHours(1))), before: func(_ *testing.T, f *watchAllStopFixture) {
			f.s.cfg.WatchSeatRepo = nil
		}, status: 503, code: "watch_seat_unverifiable"},
		{name: "get invalid repo", setup: get("nope"), status: 400, code: "validation_failed", human: true},
		{name: "get no store", setup: get(allStopVerbRepo), before: func(_ *testing.T, f *watchAllStopFixture) {
			f.s.cfg.AllStopStore = nil
		}, status: 503, code: allStopUnavailableCode, human: true},
		{name: "get read error", setup: get(allStopVerbRepo), before: func(_ *testing.T, f *watchAllStopFixture) {
			f.store.readErr = errors.New("read failed")
		}, status: 503, code: allStopUnavailableCode, human: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newWatchAllStopFixture(t)
			method, target, body := tc.setup(t, f)
			if tc.before != nil {
				tc.before(t, f)
			}
			rows := allStopEntryCount(f.store)
			w := f.serve(t, method, target, body, false)
			if w.Code != tc.status || allStopErrCode(t, w) != tc.code {
				t.Fatalf("watch = %d %s; want %d %s", w.Code, w.Body.String(), tc.status, tc.code)
			}
			if got := f.refusalRows(t); len(got) != 1 || got[0] != tc.code {
				t.Fatalf("watch refusal rows = %v; want exactly [%s]", got, tc.code)
			}
			// The fast ownership pre-check refuses before the seat
			// transaction: no audience read (isolates it from the
			// authoritative re-check under the record lock).
			if tc.name == "release not owned (fast path)" && f.audienceCalls != 0 {
				t.Fatalf("fast-path refusal read the audience %d times; want 0", f.audienceCalls)
			}
			if f.s.cfg.AllStopStore != nil && f.store.readErr == nil {
				if n := allStopEntryCount(f.store); n != rows && tc.code != "all_stop_already_released" {
					t.Fatalf("all-stop rows %d -> %d; a refusal recorded an act", rows, n)
				}
			}
			if !tc.human {
				return
			}
			h := newWatchAllStopFixture(t)
			method, target, body = tc.setup(t, h)
			if tc.before != nil {
				tc.before(t, h)
			}
			hw := h.serveAs(t, method, target, body, allStopHuman("github:h2", ""), false)
			if hw.Code != tc.status || allStopErrCode(t, hw) != tc.code {
				t.Fatalf("human = %d %s; want %d %s", hw.Code, hw.Body.String(), tc.status, tc.code)
			}
			if got := h.refusalRows(t); len(got) != 0 {
				t.Fatalf("human refusal rows = %v; want none", got)
			}
		})
	}
}

// rewriteSeatGeneration rewrites every watch engage row of the fake store BY
// CONSTRUCTION so the stop now names another grant generation.
func rewriteSeatGeneration(t *testing.T, store *fakeAllStopStore, gen int) {
	t.Helper()
	store.mu.Lock()
	defer store.mu.Unlock()
	for i, e := range store.entries {
		if e.Category != allstop.CategoryEngaged {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal(e.Payload, &m); err != nil {
			t.Fatalf("payload: %v", err)
		}
		if _, ok := m["seat_generation"]; !ok {
			continue
		}
		m["seat_generation"] = gen
		raw, _ := json.Marshal(m)
		store.entries[i].Payload = raw
	}
}

// lastStopID is the newest engaged stop id in the fake (store.mu held).
func lastStopID(t *testing.T, store *fakeAllStopStore) string {
	t.Helper()
	st := allstop.Derive(allStopVerbRepo, store.entries)
	if len(st.Engaged) == 0 {
		t.Fatal("no engaged stop")
	}
	return st.Engaged[len(st.Engaged)-1].StopID
}

// releaseAsCaptainForTest releases stopID BY CONSTRUCTION as an untenanted
// sitting captain.
func releaseAsCaptainForTest(t *testing.T, store AllStopStore, stopID string) {
	t.Helper()
	_, err := store.Apply(context.Background(), allstop.ApplyParams{
		Repo: allStopVerbRepo, Actor: "github:captain", ActorKind: audit.ActorUser, Timestamp: time.Now().UTC(),
	}, func(st allstop.State) (allstop.Event, error) {
		return allstop.Release(st, allstop.ReleaseInput{
			Repo: allStopVerbRepo, StopID: stopID, Actor: "github:captain", ActorKind: string(audit.ActorUser),
			Authority: allstop.AuthoritySittingCaptain, Acknowledgment: "winner",
		})
	})
	if err != nil {
		t.Fatalf("captain release: %v", err)
	}
}

// TestWatchAllStopRefusalWriter_FallbackAndSkips (constraint 2, 43b78c89):
// every refusal makes exactly ONE append attempt. An undecodable
// (non-writeError) refusal body, a 403 included, gets one attempt with the
// fallback code from the writer; a writeError 403 gets one attempt, made by
// writeError's hook and not repeated by the writer; a writeError envelope cut
// at the capture limit keeps its code; a success makes none. Counterfactual:
// skip every 403 in record -> the raw 403 row makes no attempt; drop the
// envelope check on a 403 -> the writeError 403 makes two.
func TestWatchAllStopRefusalWriter_FallbackAndSkips(t *testing.T) {
	long := strings.Repeat("x", watchAllStopRefusalBodyLimit)
	for _, tc := range []struct {
		name  string
		write func(f *watchAllStopFixture, w http.ResponseWriter, r *http.Request)
		want  []string
	}{
		{"plain-text 500", func(_ *watchAllStopFixture, w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		}, []string{watchAllStopRefusalFallbackCode}},
		{"empty 502", func(_ *watchAllStopFixture, w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
		}, []string{watchAllStopRefusalFallbackCode}},
		{"raw 403 (not writeError) gets the fallback", func(_ *watchAllStopFixture, w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
		}, []string{watchAllStopRefusalFallbackCode}},
		{"writeError 403 is the hook's, once", func(f *watchAllStopFixture, w http.ResponseWriter, r *http.Request) {
			f.s.writeError(w, r, http.StatusForbidden, "watch_repository_mismatch", "m", nil)
		}, []string{"watch_repository_mismatch"}},
		{"writeError 400 cut at the capture limit keeps its code", func(f *watchAllStopFixture, w http.ResponseWriter, r *http.Request) {
			f.s.writeError(w, r, http.StatusBadRequest, "validation_failed", long, nil)
		}, []string{"validation_failed"}},
		{"200", func(_ *watchAllStopFixture, w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{}`)) }, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWatchAllStopFixture(t)
			req := httptest.NewRequest(http.MethodGet, "/v0/all-stop", nil)
			req = req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, f.watchID()))
			ww, rec := f.s.watchAllStopRefusals(httptest.NewRecorder(), req, f.seat)
			tc.write(f, ww, req)
			rec.record()
			got := f.refusalRows(t)
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Fatalf("rows = %v; want %v", got, tc.want)
			}
		})
	}
}

// TestAllStopWatch_RefusalCodeBeyondCaptureLimit (c809d2a5): an engage body
// within the 16 KiB request limit whose unknown field name the decoder echoes
// into a 400 envelope LONGER than the writer's capture (each '<' is escaped
// to \u003c on the wire). The persisted row's code equals the code of the
// complete wire envelope. Counterfactual: decode only a complete captured
// body (json.Unmarshal) -> the row says unclassified_refusal.
func TestAllStopWatch_RefusalCodeBeyondCaptureLimit(t *testing.T) {
	f := newWatchAllStopFixture(t)
	body := `{"` + strings.Repeat("<", 4000) + `":1}`
	if len(body) > allStopBodyLimit {
		t.Fatalf("setup: request body %d bytes exceeds the %d limit", len(body), allStopBodyLimit)
	}
	w := f.serve(t, http.MethodPost, "/v0/all-stop/engage", body, false)
	if w.Body.Len() <= watchAllStopRefusalBodyLimit {
		t.Fatalf("setup: the wire envelope is %d bytes, want more than the %d capture", w.Body.Len(), watchAllStopRefusalBodyLimit)
	}
	wire := allStopErrCode(t, w)
	if w.Code != http.StatusBadRequest || wire != "validation_failed" {
		t.Fatalf("= %d %.200s; want 400 validation_failed", w.Code, w.Body.String())
	}
	if got := f.refusalRows(t); len(got) != 1 || got[0] != wire {
		t.Fatalf("refusal rows = %v; want exactly [%s], the complete envelope's code", got, wire)
	}
}

// TestAllStopEngage_WatchExpiryRefusals: a missing and a too-far expires_at
// are refused 400 with a message and details.setting naming the env var AND
// the flag, one refusal row, and no engaged row, notice or audience read.
func TestAllStopEngage_WatchExpiryRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		exp  *time.Time
		code string
	}{
		"missing":  {nil, "watch_all_stop_expiry_required"},
		"too far":  {inHours(24.5), "watch_all_stop_expiry_too_far"},
		"far more": {inHours(24 * 30), "watch_all_stop_expiry_too_far"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWatchAllStopFixture(t)
			w := f.serve(t, http.MethodPost, "/v0/all-stop/engage", watchEngageBody(allStopVerbRepo, tc.exp), false)
			if w.Code != http.StatusBadRequest || allStopErrCode(t, w) != tc.code {
				t.Fatalf("= %d %s; want 400 %s", w.Code, w.Body.String(), tc.code)
			}
			var env struct {
				Error struct {
					Message string         `json:"message"`
					Details map[string]any `json:"details"`
				} `json:"error"`
			}
			_ = json.Unmarshal(w.Body.Bytes(), &env)
			for _, want := range []string{"FISHHAWKD_WATCH_ALL_STOP_MAX_EXPIRY", "--watch-all-stop-max-expiry"} {
				if !strings.Contains(env.Error.Message, want) {
					t.Fatalf("message %q does not name %s", env.Error.Message, want)
				}
				if s, _ := env.Error.Details["setting"].(string); !strings.Contains(s, want) {
					t.Fatalf("details.setting %q does not name %s", s, want)
				}
			}
			if env.Error.Details["max_expiry"] != "24h0m0s" || env.Error.Details["latest_expires_at"] == nil {
				t.Fatalf("details = %v", env.Error.Details)
			}
			if got := f.refusalRows(t); len(got) != 1 || got[0] != tc.code {
				t.Fatalf("refusal rows = %v", got)
			}
			if allStopEntryCount(f.store) != 0 || f.audienceCalls != 0 {
				t.Fatalf("rows = %d audience calls = %d; want none", allStopEntryCount(f.store), f.audienceCalls)
			}
		})
	}
}

// TestAllStopEngage_WatchExpiryHintIsExactLatest (54c8400b): under a
// sub-second bound (500ms) at a fractional now (12:00:00.100Z), the refusal's
// latest_expires_at parses to EXACTLY now+bound (12:00:00.600Z), the latest
// instant CheckWatchExpiry admits at that now, and one nanosecond later is
// refused. Counterfactual: format the hint with time.RFC3339 -> it reads
// 12:00:00Z, an instant already in the past, and the equality fails.
func TestAllStopEngage_WatchExpiryHintIsExactLatest(t *testing.T) {
	const bound = 500 * time.Millisecond
	f := newWatchAllStopFixture(t)
	f.s.cfg.WatchAllStopMaxExpiry = bound
	now := time.Date(2026, 12, 11, 12, 0, 0, 100_000_000, time.UTC)
	tooFar := now.Add(time.Hour)
	refusal := allstop.CheckWatchExpiry(&tooFar, now, bound)
	if !errors.Is(refusal, allstop.ErrWatchExpiryTooFar) {
		t.Fatalf("setup: CheckWatchExpiry = %v; want ErrWatchExpiryTooFar", refusal)
	}
	w := httptest.NewRecorder()
	req := withIdentity(httptest.NewRequest(http.MethodPost, "/v0/all-stop/engage", nil), f.watchID())
	if !f.s.writeWatchAllStopExpiryRefusal(w, req, refusal, now) {
		t.Fatal("the too-far refusal was not answered")
	}
	var env struct {
		Error struct {
			Details struct {
				Latest string `json:"latest_expires_at"`
			} `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode %s: %v", w.Body.String(), err)
	}
	latest, err := time.Parse(time.RFC3339Nano, env.Error.Details.Latest)
	if err != nil || !latest.Equal(now.Add(bound)) {
		t.Fatalf("latest_expires_at = %q (%v); want exactly %s, the latest instant admitted",
			env.Error.Details.Latest, err, now.Add(bound).Format(time.RFC3339Nano))
	}
	if err := allstop.CheckWatchExpiry(&latest, now, bound); err != nil {
		t.Fatalf("the advertised latest_expires_at is refused: %v", err)
	}
	past := latest.Add(time.Nanosecond)
	if err := allstop.CheckWatchExpiry(&past, now, bound); !errors.Is(err, allstop.ErrWatchExpiryTooFar) {
		t.Fatalf("one nanosecond past the advertised latest = %v; want ErrWatchExpiryTooFar", err)
	}
}

// TestAllStopEngage_WatchExactBoundAdmitted: an expires_at exactly the bound
// ahead as of the request is admitted (refused never clamped: the stop keeps
// the requested expiry), and a configured bound changes the verdict.
func TestAllStopEngage_WatchExactBoundAdmitted(t *testing.T) {
	f := newWatchAllStopFixture(t)
	run1, run2 := uuid.New(), uuid.New()
	f.audienceRuns = []uuid.UUID{run1, run2}
	exp := time.Now().Add(allstop.DefaultWatchMaxExpiry).UTC().Truncate(time.Millisecond)
	w := f.serve(t, http.MethodPost, "/v0/all-stop/engage", watchEngageBody(allStopVerbRepo, &exp), false)
	if w.Code != http.StatusOK {
		t.Fatalf("exact bound = %d %s; want 200", w.Code, w.Body.String())
	}
	engaged := allStopEngagedIn(t, f.store, nil, allStopVerbRepo)
	if len(engaged) != 1 || !engaged[0].ExpiresAt.Equal(exp) || !engaged[0].WatchOwned() ||
		engaged[0].OwnerSeatID != f.seat.ID || engaged[0].OwnerSeatGeneration != f.seat.Generation {
		t.Fatalf("engaged = %+v; want the watch stop at the requested expiry", engaged)
	}
	f.store.mu.Lock()
	payload := string(f.store.entries[0].Payload)
	f.store.mu.Unlock()
	if !strings.Contains(payload, run1.String()) || !strings.Contains(payload, run2.String()) {
		t.Fatalf("engaged row %s does not carry the audience as notice_runs", payload)
	}
	if got := f.refusalRows(t); len(got) != 0 {
		t.Fatalf("a success wrote refusal rows %v", got)
	}

	g := newWatchAllStopFixture(t)
	g.s.cfg.WatchAllStopMaxExpiry = 48 * time.Hour
	w = g.serve(t, http.MethodPost, "/v0/all-stop/engage", watchEngageBody(allStopVerbRepo, inHours(30)), false)
	if w.Code != http.StatusOK {
		t.Fatalf("30h under a 48h bound = %d %s; want 200", w.Code, w.Body.String())
	}
}

// TestAllStopEngage_WatchAudienceDeadline503: the audience's own deadline
// (the real watchAllStopAudienceTx, lowered timeout, a savepoint that blocks
// until its context ends) answers 503 watch_notice_audience_unverifiable,
// one refusal row, nothing appended.
func TestAllStopEngage_WatchAudienceDeadline503(t *testing.T) {
	f := newWatchAllStopFixture(t)
	stubAudienceSeams(t)
	watchAllStopAudienceTimeout = 50 * time.Millisecond
	watchAudienceRowSecurity = func(context.Context, pgx.Tx) (string, error) { return "on", nil }
	watchAudienceBeginSavepoint = func(ctx context.Context, _ pgx.Tx) (pgx.Tx, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	watchAllStopAudience = func(ctx context.Context, _ pgx.Tx, p *uuid.UUID, repo string) (watchAudience, error) {
		return watchAllStopAudienceTx(ctx, &fakeAudienceTx{}, p, repo)
	}
	start := time.Now()
	w := f.serve(t, http.MethodPost, "/v0/all-stop/engage", watchEngageBody(allStopVerbRepo, inHours(1)), false)
	if w.Code != http.StatusServiceUnavailable || allStopErrCode(t, w) != "watch_notice_audience_unverifiable" {
		t.Fatalf("= %d %s; want 503 watch_notice_audience_unverifiable", w.Code, w.Body.String())
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("took %s; the audience deadline did not bound it", time.Since(start))
	}
	if got := f.refusalRows(t); len(got) != 1 || got[0] != "watch_notice_audience_unverifiable" {
		t.Fatalf("refusal rows = %v", got)
	}
	if allStopEntryCount(f.store) != 0 {
		t.Fatal("an unverifiable audience appended a row")
	}
}

// TestAllStopWatch_UnconfirmedText (#6631): the watch arm's failed engage and
// release carry the act's own 503 text too, with one refusal row each.
func TestAllStopWatch_UnconfirmedText(t *testing.T) {
	const cause = "SECRET-dsn-detail"
	for name, tc := range map[string]struct {
		act   allStopAct
		fail  func(*watchAllStopFixture)
		cause string
	}{
		"engage, no store":        {allStopActEngage, func(f *watchAllStopFixture) { f.s.cfg.AllStopStore = nil }, errAllStopStoreMissing.Error()},
		"engage, apply fails":     {allStopActEngage, func(f *watchAllStopFixture) { f.store.applyErr = errors.New(cause) }, cause},
		"release, no store":       {allStopActRelease, func(f *watchAllStopFixture) { f.s.cfg.AllStopStore = nil }, errAllStopStoreMissing.Error()},
		"release, admission read": {allStopActRelease, func(f *watchAllStopFixture) { f.store.readErr = errors.New(cause) }, cause},
		"release, apply fails":    {allStopActRelease, func(f *watchAllStopFixture) { f.store.applyErr = errors.New(cause) }, cause},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWatchAllStopFixture(t)
			stop := f.engageWatchStop(t, f.seat.Generation)
			tc.fail(f)
			body := watchEngageBody(allStopVerbRepo, inHours(1))
			if tc.act == allStopActRelease {
				body = releaseBody(allStopVerbRepo, stop.StopID)
			}
			w := f.serve(t, http.MethodPost, "/v0/all-stop/"+string(tc.act), body, false)
			requireAllStopUnconfirmed(t, w, tc.act, tc.cause)
			if got := f.refusalRows(t); len(got) != 1 || got[0] != allStopUnavailableCode {
				t.Fatalf("refusal rows = %v, want one %s", got, allStopUnavailableCode)
			}
		})
	}
}

// TestAllStopWatch_ReleaseOwnStop: the watch releases the stop its own
// generation engaged: 200, release_basis owner, the release row carries
// notice_runs and the original expiry, the stop clears.
func TestAllStopWatch_ReleaseOwnStop(t *testing.T) {
	f := newWatchAllStopFixture(t)
	stop := f.engageWatchStop(t, f.seat.Generation)
	rcpt := uuid.New()
	f.audienceRuns = []uuid.UUID{rcpt}
	w := f.serve(t, http.MethodPost, "/v0/all-stop/release", releaseBody(allStopVerbRepo, stop.StopID), false)
	if w.Code != http.StatusOK {
		t.Fatalf("= %d %s; want 200", w.Code, w.Body.String())
	}
	var body allStopVerbResponse
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body.ReleaseBasis != string(allstop.BasisOwner) || body.Frozen {
		t.Fatalf("body = %+v; want basis owner, not frozen", body)
	}
	f.store.mu.Lock()
	rel := string(f.store.entries[len(f.store.entries)-1].Payload)
	f.store.mu.Unlock()
	if !strings.Contains(rel, rcpt.String()) || !strings.Contains(rel, `"stop_expires_at"`) {
		t.Fatalf("release row %s lacks notice_runs or stop_expires_at", rel)
	}
	if f.audienceCalls != 1 {
		t.Fatalf("audience calls = %d, want 1", f.audienceCalls)
	}
	// A replacement generation (same subject, same partition) is refused.
	g := newWatchAllStopFixture(t)
	old := g.engageWatchStop(t, g.seat.Generation-1)
	w = g.serve(t, http.MethodPost, "/v0/all-stop/release", releaseBody(allStopVerbRepo, old.StopID), false)
	if w.Code != http.StatusForbidden || allStopErrCode(t, w) != "watch_all_stop_not_owned" {
		t.Fatalf("other generation = %d %s; want 403 watch_all_stop_not_owned", w.Code, w.Body.String())
	}
}

// TestAllStopGet_ReleaseBy: GET carries release_by when frozen, by the
// caller's visibility, and omits it when not frozen.
func TestAllStopGet_ReleaseBy(t *testing.T) {
	f := newWatchAllStopFixture(t)
	get := func(id Identity, withSeat bool) allStopStatusResponse {
		w := f.serveAs(t, http.MethodGet, "/v0/all-stop?repo="+allStopVerbRepo, "", id, withSeat)
		if w.Code != http.StatusOK {
			t.Fatalf("GET = %d %s", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), `"release_by"`) != !strings.Contains(w.Body.String(), `"frozen":true`) {
			t.Fatalf("release_by presence does not track frozen: %s", w.Body.String())
		}
		var out allStopStatusResponse
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return out
	}
	human := allStopHuman("github:h", "")
	if out := get(human, false); out.ReleaseBy != nil {
		t.Fatalf("not frozen carries release_by %+v", out.ReleaseBy)
	}
	engageAllStopForTest(t, f.store, nil, allStopVerbRepo, "github:h", "human")
	if out := get(human, false); out.ReleaseBy == nil || out.ReleaseBy.Rule != allStopReleaseRule ||
		fmt.Sprint(out.ReleaseBy.OwnerSubjects) != "[github:h]" {
		t.Fatalf("human only = %+v", out.ReleaseBy)
	}
	f.engageWatchStop(t, f.seat.Generation)
	if out := get(human, false); out.ReleaseBy.Rule != allStopReleaseRuleWatch ||
		fmt.Sprint(out.ReleaseBy.OwnerSubjects) != "[github:h "+f.seat.Subject()+"]" {
		t.Fatalf("human + watch = %+v", out.ReleaseBy)
	}
	if out := get(f.watchID(), true); out.ReleaseBy.Rule != allStopReleaseRuleWatch {
		t.Fatalf("the watch's own read = %+v", out.ReleaseBy)
	}
	tenant := allStopHuman("github:b", uuid.NewString())
	if out := get(tenant, false); out.ReleaseBy.Rule != allStopReleaseRuleOwnerWithheld || len(out.ReleaseBy.OwnerSubjects) != 0 {
		t.Fatalf("tenanted reader of untenanted stops = %+v", out.ReleaseBy)
	}
}

// TestAllStopReleaseForbidden_ReleaseByUsesTargetVisibility: the
// all_stop_release_forbidden details' release_by is allStopReleaseByFor over
// the TARGET stop under the caller's visibility.
func TestAllStopReleaseForbidden_ReleaseByUsesTargetVisibility(t *testing.T) {
	f := newWatchAllStopFixture(t)
	target := f.engageWatchStop(t, f.seat.Generation)
	for name, tc := range map[string]struct {
		id   Identity
		rule string
	}{
		"untenanted human sees the watch owner": {allStopHuman("github:other", ""), allStopReleaseRuleWatch},
		"tenanted human gets the withheld rule": {allStopHuman("github:b", uuid.NewString()), allStopReleaseRuleOwnerWithheld},
	} {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v0/all-stop/release", nil)
			req = req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, tc.id))
			w := httptest.NewRecorder()
			f.s.writeAllStopVerbError(w, req, allStopVerbRepo, allStopActRelease, allstop.ErrReleaseForbidden, "none", &target)
			var env struct {
				Error struct {
					Details struct {
						ReleaseBy allStopReleaseBy `json:"release_by"`
					} `json:"details"`
				} `json:"error"`
			}
			_ = json.Unmarshal(w.Body.Bytes(), &env)
			if w.Code != http.StatusForbidden || env.Error.Details.ReleaseBy.Rule != tc.rule {
				t.Fatalf("= %d %s; want rule %q", w.Code, w.Body.String(), tc.rule)
			}
		})
	}
}

// TestAllStopRelease_ForbiddenOwnerGatedOnRepoVisibility (93161a7f,
// 2e115229): on the live human release route, a same-account caller that is
// not the engager and holds no captain tier is refused 403
// all_stop_release_forbidden whatever its read authorization (neither the
// mirror nor read:runs decides a mutation), and the stop stays engaged. The
// refusal names the engager only when the caller passes GET /v0/all-stop's own
// authorization (allStopReadAuthz: read:runs AND the mirror). Where GET would
// refuse — the mirror denies (403 repo_forbidden) or faults (503), the role
// lookup faults (503), or a bearer holds write:runs WITHOUT read:runs (403
// insufficient_scope) — release_by is the withheld rule with no
// owner_subjects and the body never names the engager; a cookie session the
// mirror allows and a read:runs+write:runs bearer read the engager. The
// release_by assertion runs BEFORE the GET agreement check, so a
// counterfactual lands on the behavioural assertion: drop the read:runs leg
// from allStopReadAuthz -> the write-only bearer reads github:owner; pass
// idsOnly=false regardless -> the mirror-denied caller reads it.
func TestAllStopRelease_ForbiddenOwnerGatedOnRepoVisibility(t *testing.T) {
	acct := uuid.MustParse(testOperatorAccountID)
	bearer := func(scopes ...string) Identity {
		return Identity{Subject: "github:bob", TokenID: "tok-bob", AccountID: testOperatorAccountID, Scopes: scopes}
	}
	for name, tc := range map[string]struct {
		caller   Identity
		allowed  bool // the mirror's answer for the repository
		err      error
		rolesErr error
		visible  bool // the caller passes GET's authorization
		getCode  string
	}{
		"mirror denies":          {caller: memberIdentity(), getCode: "repo_forbidden"},
		"mirror faults":          {caller: memberIdentity(), err: errors.New("mirror store down"), getCode: "service_unavailable"},
		"role lookup faults":     {caller: memberIdentity(), allowed: true, rolesErr: errors.New("roles store down"), getCode: "service_unavailable"},
		"mirror allows":          {caller: memberIdentity(), allowed: true, visible: true},
		"write:runs-only bearer": {caller: bearer("write:runs"), allowed: true, getCode: "insufficient_scope"},
		"read+write:runs bearer": {caller: bearer("read:runs", "write:runs"), visible: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAllStopPG(t, &fakeIdentityProvider{perm: identity.PermissionRead})
			f.seedAccount(t, acct)
			f.seedRuleIn(t, allStopVerbRepo, &acct, captainApprovalSpec([2]string{"admin", ""}))
			s, fake := f.srv, f.store
			vis := newFakeRepoVisibility(map[string]bool{allStopVerbRepo: tc.allowed})
			vis.err = tc.err
			s.cfg.RepoVisibility = vis
			s.cfg.AccountRoles = nil // no workspace-admin bypass: the mirror decides the read
			if tc.rolesErr != nil {
				// The filter cannot be resolved at all (GET answers 503): the
				// mirror would allow, so only the resolution error withholds.
				s.cfg.AccountRoles = fakeAccountRoles{err: tc.rolesErr}
			}
			stop := engageAllStopForTest(t, fake, &acct, allStopVerbRepo, "github:owner", "maintenance")
			w := serveAllStop(t, s, http.MethodPost, "/v0/all-stop/release", releaseBody(allStopVerbRepo, stop.StopID), tc.caller)
			if w.Code != http.StatusForbidden || allStopErrCode(t, w) != "all_stop_release_forbidden" {
				t.Fatalf("release = %d %s; want 403 all_stop_release_forbidden", w.Code, w.Body.String())
			}
			if got := allStopEngagedIn(t, fake, &acct, allStopVerbRepo); len(got) != 1 {
				t.Fatalf("engaged stops after the refused release = %d, want 1", len(got))
			}
			var env struct {
				Error struct {
					Details struct {
						ReleaseBy allStopReleaseBy `json:"release_by"`
					} `json:"details"`
				} `json:"error"`
			}
			_ = json.Unmarshal(w.Body.Bytes(), &env)
			rb := env.Error.Details.ReleaseBy
			if tc.visible {
				if fmt.Sprint(rb.OwnerSubjects) != "[github:owner]" || rb.Rule != allStopReleaseRule {
					t.Fatalf("visible release_by = %+v; want the human rule naming github:owner", rb)
				}
			} else if rb.Rule != allStopReleaseRuleOwnerWithheld || len(rb.OwnerSubjects) != 0 || strings.Contains(w.Body.String(), "github:owner") {
				t.Fatalf("GET-refused caller's refusal = %s; want the withheld rule and no owner identity", w.Body.String())
			}
			// GET agrees: it answers 200 exactly when the 403 names the owner.
			get := serveAllStop(t, s, http.MethodGet, "/v0/all-stop?repo="+allStopVerbRepo, "", tc.caller)
			if (get.Code == http.StatusOK) != tc.visible || (!tc.visible && allStopErrCode(t, get) != tc.getCode) {
				t.Fatalf("GET = %d %s; want visible = %v (refusal %q)", get.Code, get.Body.String(), tc.visible, tc.getCode)
			}
		})
	}
}

// TestAllStopVerbs_NestedCoordinate (constraint 7 of the plan's round 1): a
// group/sub/project coordinate is admitted on GET, engage and release;
// `group/..` keeps today's answer (the owner/name rule decides); a nested
// coordinate with an empty, '.' or '..' segment is 400 validation_failed
// (watchseat.ValidateRepository decides); a cookie session's GET follows
// the repository visibility mirror.
func TestAllStopVerbs_NestedCoordinate(t *testing.T) {
	for _, repo := range []string{"group/sub/project", "group/.."} {
		t.Run(repo, func(t *testing.T) {
			s, _ := newAllStopVerbServer(t)
			h := allStopHuman("github:h", "")
			w := serveAllStop(t, s, http.MethodPost, "/v0/all-stop/engage", engageBody(repo, "nested"), h)
			if w.Code != http.StatusOK {
				t.Fatalf("engage %s = %d %s", repo, w.Code, w.Body.String())
			}
			var body allStopVerbResponse
			_ = json.Unmarshal(w.Body.Bytes(), &body)
			if w = serveAllStop(t, s, http.MethodGet, "/v0/all-stop?repo="+repo, "", h); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"frozen":true`) {
				t.Fatalf("GET %s = %d %s", repo, w.Code, w.Body.String())
			}
			if w = serveAllStop(t, s, http.MethodPost, "/v0/all-stop/release", releaseBody(repo, body.Stop.StopID), h); w.Code != http.StatusOK {
				t.Fatalf("release %s = %d %s", repo, w.Code, w.Body.String())
			}
		})
	}
	for _, repo := range []string{"a/b/..", "a//b", "a/./b", "a/b/", "nope"} {
		t.Run(repo, func(t *testing.T) {
			s, fake := newAllStopVerbServer(t)
			h := allStopHuman("github:h", "")
			for _, call := range []struct{ method, target, body string }{
				{http.MethodPost, "/v0/all-stop/engage", engageBody(repo, "nested")},
				{http.MethodGet, "/v0/all-stop?repo=" + repo, ""},
				{http.MethodPost, "/v0/all-stop/release", releaseBody(repo, uuid.NewString())},
			} {
				w := serveAllStop(t, s, call.method, call.target, call.body, h)
				if w.Code != http.StatusBadRequest || allStopErrCode(t, w) != "validation_failed" ||
					!strings.Contains(w.Body.String(), "owner/name or group/sub/project") {
					t.Fatalf("%s %s = %d %s; want 400 validation_failed", call.method, repo, w.Code, w.Body.String())
				}
			}
			if allStopEntryCount(fake) != 0 {
				t.Fatal("a refused coordinate wrote a row")
			}
		})
	}
	nested := "group/sub/project"
	for name, allowed := range map[string]bool{"mirror allows": true, "mirror denies": false} {
		t.Run(name, func(t *testing.T) {
			s := visibilityServer(newFakeRepoVisibility(map[string]bool{nested: allowed}), nil)
			s.cfg.AllStopStore = newFakeAllStopStore()
			w := serveAllStop(t, s, http.MethodGet, "/v0/all-stop?repo="+nested, "", memberIdentity())
			switch {
			case allowed && w.Code != http.StatusOK:
				t.Fatalf("allowed = %d %s; want 200", w.Code, w.Body.String())
			case !allowed && (w.Code != http.StatusForbidden || allStopErrCode(t, w) != "repo_forbidden"):
				t.Fatalf("denied = %d %s; want 403 repo_forbidden", w.Code, w.Body.String())
			}
		})
	}
}
