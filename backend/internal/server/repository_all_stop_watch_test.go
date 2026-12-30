package server

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/allstop"
	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captain"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// The officer of the watch's arm of the all-stop verbs (#6185), on the
// memory seat store and the fake all-stop store with the decision-point
// audience stubbed. Lease ordering uses the independent watchLeasePG
// fixture below. The general act tests live in repository_all_stop_watch_pg_test.go.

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
	t.Cleanup(func() {
		drainWatchAllStop(f.s)
		watchAllStopAudience = prev
	})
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
	f.s.routeHandler().ServeHTTP(w, req)
	drainWatchAllStop(f.s)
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

// Both fixtures inspect committed effects only after all local sinks finish.
func drainWatchAllStop(s *Server) {
	s.waitWatchActNotices()
	s.waitHoldNotices()
	s.bgMergeQueuePump.Wait()
}

func TestWatchAllStop_Drain(t *testing.T) {
	for _, hold := range []bool{false, true} {
		t.Run(fmt.Sprintf("hold=%t", hold), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newWatchAllStopFixture(t)
				group := &f.s.bgWatchActNotices
				if hold {
					group = &f.s.bgHoldNotices
				}
				release, inspected := make(chan struct{}), make(chan struct{})
				group.Go(func() { <-release })
				go func() {
					f.serve(t, http.MethodGet, "/v0/all-stop?repo="+allStopVerbRepo, "", false)
					close(inspected)
				}()
				synctest.Wait()
				select {
				case <-inspected:
					t.Error("inspection reached before worker finished")
				default:
				}
				close(release)
				<-inspected
			})
		})
	}
}

type leaseReadFunc func(context.Context, pgx.Tx, *uuid.UUID, string) (bool, error)

func (fn leaseReadFunc) Active(ctx context.Context, tx pgx.Tx, part *uuid.UUID, repo string) (bool, error) {
	return fn(ctx, tx, part, repo)
}

// watchLeasePG owns an isolated publication table. Reserve a backend before
// starting any seat transaction so observations cannot use its connection.
type watchLeasePG struct {
	t        *testing.T
	ctx      context.Context
	pool     *pgxpool.Pool
	observer *pgxpool.Conn
	a, b     uuid.UUID
	s        *Server
	handler  http.Handler
	store    *allstop.Store
	seats    *watchseat.PostgresRepository
	queue    *mcqFaultStore
	mu       sync.Mutex
	sent     []string
}

func newWatchLeasePG(t *testing.T) *watchLeasePG {
	t.Helper()
	pool := pgtest.NewPool(t)
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(45*time.Second))
	t.Cleanup(cancel)
	obs, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(obs.Release)
	f := &watchLeasePG{t: t, ctx: ctx, pool: pool, observer: obs, a: uuid.New(), b: uuid.New(),
		store: allstop.NewStore(pool), seats: watchseat.NewPostgresRepository(pool)}
	if _, err := pool.Exec(ctx, `CREATE TABLE test_leases (account_id uuid, repo text NOT NULL, active boolean NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO accounts (id, account_key) VALUES ($1,'A'), ($2,'B')`, f.a, f.b); err != nil {
		t.Fatal(err)
	}
	f.queue = &mcqFaultStore{activeBases: func() ([]mergequeue.Base, error) {
		return []mergequeue.Base{{Repo: allStopVerbRepo, BaseRef: "main", AccountID: f.a.String()}}, nil
	}, admitNext: func(mergequeue.Base) (mergequeue.Admission, error) { return mergequeue.Admission{}, nil }}
	f.s = New(Config{Addr: "127.0.0.1:0", AllStopStore: f.store, WatchSeatRepo: f.seats, MergeQueue: f.queue,
		RunRepo: run.NewPostgresRepository(pool), AuditRepo: audit.NewPostgresRepository(pool),
		AuditSequence: audit.NewSequenceReader(pool), CaptainStore: captain.NewStore(pool), CharterLeases: leaseReadFunc(f.active)})
	f.handler = f.s.routeHandler()
	setVar(t, &watchCrewSendReady, func(*Server) bool { return true })
	setVar(t, &watchCrewSend, func(_ *Server, _ context.Context, p crewmessage.SendParams) (int64, error) {
		if _, err := crewmessage.Parse(p.RawMessage); err != nil {
			return 0, err
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.sent = append(f.sent, string(p.RawMessage))
		return int64(len(f.sent)), nil
	})
	t.Cleanup(func() { drainWatchAllStop(f.s) })
	return f
}

func (f *watchLeasePG) attach(part *uuid.UUID, repo string) watchseat.Seat {
	f.t.Helper()
	tokens := apitoken.NewPostgresRepository(f.pool)
	scopes := []string{"read:runs", "write:runs"}
	var token *apitoken.Token
	var err error
	account := ""
	if part == nil {
		token, err = tokens.Issue(f.ctx, watchseat.SubjectPrefix+repo, scopes)
	} else {
		account = part.String()
		token, err = tokens.IssueForAccount(f.ctx, watchseat.SubjectPrefix+repo, scopes, account)
	}
	if err != nil {
		f.t.Fatal(err)
	}
	seat, err := f.seats.Attach(f.ctx, watchseat.AttachParams{AccountID: account, Repository: repo, Grants: []string{watchseat.GrantAllStop},
		TokenID: token.ID.String(), AttachedBy: "github:captain", CaptainSubject: "github:captain", CaptainSequence: 1, ProofBasis: "test"})
	if err != nil {
		f.t.Fatal(err)
	}
	newAudiencePGOn(f.t, f.pool).createRunsIn(f.t, repo, 1, part, run.StateRunning)
	return seat
}

// Seed the fold directly, without going through the handler or dispatching
// any notices. Every act under test has a live recipient.
func (f *watchLeasePG) seed(seat watchseat.Seat) string {
	f.t.Helper()
	part := parseAccountUUID(seat.AccountID)
	now := f.s.nowFunc().UTC()
	exp := now.Add(time.Hour)
	applied, err := f.store.Apply(f.ctx, allstop.ApplyParams{
		Repo: seat.Repository, Actor: seat.Subject(), ActorKind: audit.ActorAgent, Partition: part, Timestamp: now,
	}, func(st allstop.State) (allstop.Event, error) {
		return allstop.Engage(st, allstop.EngageInput{Repo: seat.Repository, Partition: part, Actor: seat.Subject(), Agent: true,
			ActorKind: string(audit.ActorAgent), Reason: "watch hold", ExpiresAt: &exp, Now: now, WatchMaxExpiry: 24 * time.Hour,
			Watch: &allstop.WatchOwner{SeatID: seat.ID, Generation: seat.Generation}})
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return applied.Event.StopID
}

func (f *watchLeasePG) serve(ctx context.Context, seat watchseat.Seat, act allStopAct, body string) *httptest.ResponseRecorder {
	w := f.requestAct(ctx, seat, act, body)
	drainWatchAllStop(f.s)
	return w
}

// Concurrent requests must join before draining background delivery.
func (f *watchLeasePG) requestAct(ctx context.Context, seat watchseat.Seat, act allStopAct, body string) *httptest.ResponseRecorder {
	method, path := http.MethodPost, "/v0/all-stop/"+string(act)
	if act == allStopActStatus {
		method, path = http.MethodGet, "/v0/all-stop?repo="+seat.Repository
	}
	id := Identity{Subject: seat.Subject(), TokenID: seat.TokenID, AccountID: seat.AccountID, Scopes: []string{"read:runs", "write:runs"}}
	ctx = withWatchSeat(context.WithValue(ctx, ctxKeyIdentity, id), &seat)
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body)))
	return w
}

func (f *watchLeasePG) release(seat watchseat.Seat, stop string) *httptest.ResponseRecorder {
	return f.serve(f.ctx, seat, allStopActRelease, releaseBody(seat.Repository, stop))
}

func (f *watchLeasePG) active(ctx context.Context, tx pgx.Tx, part *uuid.UUID, repo string) (bool, error) {
	query := f.pool.QueryRow
	if tx != nil {
		query = tx.QueryRow
	}
	var found bool
	err := query(ctx, `SELECT EXISTS(SELECT FROM test_leases WHERE active AND repo=$1
		AND ($2::uuid IS NULL OR account_id IS NULL OR account_id=$2))`, repo, part).Scan(&found)
	return found, err
}

func (f *watchLeasePG) count(sql string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.observer.QueryRow(f.ctx, sql, args...).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func (f *watchLeasePG) check(seat watchseat.Seat, stop string, w *httptest.ResponseRecorder, status int, code string) {
	f.t.Helper()
	t := f.t
	if w.Code != status || (code != "" && allStopErrCode(t, w) != code) {
		t.Errorf("got %d %s, want %d %s", w.Code, w.Body, status, code)
	}
	for _, marker := range []string{f.a.String(), f.b.String(), "lease-secret", "hidden-source", "private-db"} {
		if strings.Contains(w.Body.String(), marker) {
			t.Errorf("leaked %q in %s", marker, w.Body)
		}
	}
	state, err := f.store.Read(f.ctx, parseAccountUUID(seat.AccountID), seat.Repository)
	if err != nil {
		t.Fatal(err)
	}
	acts := func(cat string) int {
		return f.count(`SELECT count(*) FROM audit_entries WHERE category=$1 AND payload->>'stop_id'=$2`, cat, stop)
	}
	refusals := f.count(`SELECT count(*) FROM audit_entries WHERE category='watch_action_refused'`)
	if status == http.StatusOK {
		if refusals != 0 || len(state.Engaged) != 0 || len(state.Released) != 1 || acts(allstop.CategoryReleased) != 1 ||
			f.queue.called("ActiveBases") != 1 || f.queue.called("AdmitNext") != 1 || len(f.sent) != 1 {
			t.Fatalf("release: refused=%d engaged=%d released=%d pump=%d admits=%d sent=%d", refusals, len(state.Engaged), len(state.Released), f.queue.called("ActiveBases"), f.queue.called("AdmitNext"), len(f.sent))
		}
		return
	}
	if refusals != 1 || f.count(`SELECT count(*) FROM audit_entries WHERE category='watch_action_refused' AND run_id IS NULL AND payload->>'code'=$1`, code) != 1 {
		t.Errorf("want one global refusal %s, got %d total refusals", code, refusals)
	}
	wantEngaged := 1
	if stop == "" {
		wantEngaged = 0
	}
	engages := f.count(`SELECT count(*) FROM audit_entries WHERE category=$1`, allstop.CategoryEngaged)
	effects := f.count(`SELECT count(*) FROM audit_entries WHERE category=ANY($1)`,
		[]string{allstop.CategoryReleased, allstop.CategoryWatchPage, CategoryWatchActNotice, "crew_message_sent"})
	if len(state.Engaged) != wantEngaged || (wantEngaged == 1 && state.Engaged[0].StopID != stop) || len(state.Released) != 0 ||
		engages != wantEngaged || effects != 0 ||
		f.queue.called("ActiveBases") != 0 || f.queue.called("AdmitNext") != 0 || len(f.sent) != 0 {
		t.Errorf("refused act changed state: engaged=%d released=%d pump=%d sent=%d engage rows=%d other effects=%d",
			len(state.Engaged), len(state.Released), f.queue.called("ActiveBases"), len(f.sent), engages, effects)
	}
}

const (
	leaseForbidden   = "watch_all_stop_release_charter_lease"
	leaseUnavailable = "charter_lease_unverifiable"
)

func TestWatchAllStopPG_CharterLease(t *testing.T) {
	for _, tc := range []struct {
		name, locked string
		status       int
		code         string
	}{
		{"locked active", "active", 403, leaseForbidden},
		{"locked error", "error", 503, leaseUnavailable},
		{"clear", "", 200, ""},
		{"nil reader", "", 200, ""},
		{"not owner", "", 403, "watch_all_stop_not_owned"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWatchLeasePG(t)
			seat := f.attach(&f.a, allStopVerbRepo)
			owner := seat
			if tc.name == "not owner" {
				owner.Generation++
			}
			stop := f.seed(owner)
			var calls []string
			if tc.name == "nil reader" {
				f.s.cfg.CharterLeases = nil
			} else {
				f.s.cfg.CharterLeases = leaseReadFunc(func(_ context.Context, tx pgx.Tx, _ *uuid.UUID, _ string) (bool, error) {
					answer := tc.locked
					if tx != nil {
						calls = append(calls, "locked")
					} else {
						calls = append(calls, "fast")
					}
					if answer == "error" {
						return false, errors.New("private-db lease-secret")
					}
					return answer == "active", nil
				})
			}
			setVar(t, &watchAllStopAudience, func(ctx context.Context, tx pgx.Tx, part *uuid.UUID, repo string) (watchAudience, error) {
				calls = append(calls, "audience")
				return watchAllStopAudienceTx(ctx, tx, part, repo)
			})
			f.check(seat, stop, f.release(seat, stop), tc.status, tc.code)
			want := "locked audience"
			switch {
			case tc.name == "not owner":
				want = ""
			case tc.name == "nil reader":
				want = "audience"
			case tc.locked != "":
				want = "locked"
			}
			if strings.Join(calls, " ") != want {
				t.Fatalf("read order %v, want %s", calls, want)
			}
		})
	}
}

func TestWatchAllStopPG_LeaseScope(t *testing.T) {
	public := map[int]string{}
	for _, tc := range []struct {
		stop, lease             string
		inactive, other, hidden bool
		want                    int
	}{
		{"A", "A", false, false, false, 403},
		{"A", "NULL", false, false, false, 403},
		{"A", "B", false, false, false, 200},
		{"A", "A", true, false, false, 200},
		{"A", "A", false, true, false, 200},
		{"NULL", "A", false, false, false, 403},
		{"NULL", "B", false, false, false, 403},
		{"NULL", "NULL", false, false, false, 403},
		{"NULL", "none", false, false, false, 200},
		{"A", "NULL", false, false, true, 503},
		{"NULL", "A", false, false, true, 503},
	} {

		name := fmt.Sprintf("stop=%s/lease=%s/inactive=%t/other=%t/hidden=%t", tc.stop, tc.lease, tc.inactive, tc.other, tc.hidden)
		t.Run(name, func(t *testing.T) {
			f := newWatchLeasePG(t)
			parts := map[string]*uuid.UUID{"A": &f.a, "B": &f.b, "NULL": nil}
			part := parts[tc.stop]
			seat := f.attach(part, allStopVerbRepo)
			stop := f.seed(seat)
			repo := seat.Repository
			if tc.other {
				repo = strings.ToUpper(repo)
			}
			if tc.lease != "none" {
				if _, err := f.pool.Exec(f.ctx, "INSERT INTO test_leases VALUES ($1,$2,$3)", parts[tc.lease], repo, !tc.inactive); err != nil {
					t.Fatal(err)
				}
			}
			var fast, deciding int
			f.s.cfg.CharterLeases = leaseReadFunc(func(ctx context.Context, tx pgx.Tx, p *uuid.UUID, r string) (bool, error) {
				if tx == nil {
					fast++
				} else {
					deciding++
				}
				if r != seat.Repository || (part == nil) != (p == nil) || (part != nil && p != nil && *p != *part) {
					t.Errorf("lease query on %v %q, want %v %q", p, r, part, seat.Repository)
				}

				if tc.hidden {
					return false, fmt.Errorf("hidden-source %v lease-secret", parts[tc.lease])
				}
				return f.active(ctx, tx, p, r)
			})
			w := f.release(seat, stop)
			f.check(seat, stop, w, tc.want, map[int]string{403: leaseForbidden, 503: leaseUnavailable}[tc.want])
			if fast != 0 || deciding != 1 {
				t.Errorf("fast=%d deciding=%d, want 0 and 1", fast, deciding)
			}
			if tc.want != 200 {
				// No request ID middleware here: compare the whole public answer.
				if prev := public[tc.want]; prev != "" && prev != w.Body.String() {
					t.Errorf("source-dependent refusal: %s vs %s", prev, w.Body)
				}
				public[tc.want] = w.Body.String()
			}
		})
	}

	t.Run("captain and non-release bypass", func(t *testing.T) {
		f := newWatchLeasePG(t)
		seat := f.attach(nil, allStopVerbRepo)
		f.s.cfg.CharterLeases = leaseReadFunc(func(context.Context, pgx.Tx, *uuid.UUID, string) (bool, error) {
			t.Error("unexpected lease read")
			return true, nil
		})
		cp := captainPG{pool: f.pool, audit: f.s.cfg.AuditRepo, srv: f.s}
		cp.seedCaptain(t, seat.Repository, "github:cap")
		eng := f.serve(f.ctx, seat, allStopActEngage, watchEngageBody(seat.Repository, inHours(1)))
		var act allStopVerbResponse
		if eng.Code != 200 || json.Unmarshal(eng.Body.Bytes(), &act) != nil {
			t.Fatal(eng.Body)
		}
		if w := f.serve(f.ctx, seat, allStopActStatus, ""); w.Code != 200 {
			t.Fatal(w.Body)
		}
		w := serveAllStop(t, f.s, http.MethodPost, "/v0/all-stop/release", releaseBody(seat.Repository, act.Stop.StopID), allStopHuman("github:cap", ""))
		drainWatchAllStop(f.s)
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &act) != nil || act.ReleaseBasis != "captain" || act.Frozen ||
			f.count("SELECT count(*) FROM audit_entries WHERE category=$1", allstop.CategoryReleased) != 1 {
			t.Fatal(w.Body)
		}
		w = serveAllStop(t, f.s, http.MethodPost, "/v0/all-stop/engage", engageBody(seat.Repository, "human hold"), allStopHuman("github:cap", ""))
		drainWatchAllStop(f.s)
		if w.Code != 200 {
			t.Fatal(w.Body)
		}
	})
}

// Keep the real store and seat transaction. Change just the input at the
// boundary under test or pause before outer commit.
type leaseSeatRepo struct {
	watchseat.Repository
	around func(context.Context, pgx.Tx, watchseat.Seat, func(context.Context, pgx.Tx, watchseat.Seat) error) error
}

func (r leaseSeatRepo) WithLiveSeat(ctx context.Context, account, id string, fn func(context.Context, pgx.Tx, watchseat.Seat) error) error {
	return r.Repository.WithLiveSeat(ctx, account, id, func(c context.Context, tx pgx.Tx, s watchseat.Seat) error {
		return r.around(c, tx, s, fn)
	})
}

type leaseApplyStore struct {
	AllStopStore
	before func(context.Context, *allstop.ApplyParams)
}

func (s leaseApplyStore) Apply(ctx context.Context, p allstop.ApplyParams, decide func(allstop.State) (allstop.Event, error)) (*allstop.Applied, error) {
	s.before(ctx, &p)
	return s.AllStopStore.Apply(ctx, p, decide)
}

func TestAllStopWatch_LeaseMissingTx(t *testing.T) {
	for _, missing := range []string{"seat", "savepoint"} {
		t.Run(missing, func(t *testing.T) {
			f := newWatchLeasePG(t)
			seat := f.attach(&f.a, allStopVerbRepo)
			stop := f.seed(seat)
			var reads, applies int
			f.s.cfg.CharterLeases = leaseReadFunc(func(context.Context, pgx.Tx, *uuid.UUID, string) (bool, error) {
				reads++
				return false, nil
			})
			f.s.cfg.WatchSeatRepo = leaseSeatRepo{f.seats, func(ctx context.Context, tx pgx.Tx, s watchseat.Seat, fn func(context.Context, pgx.Tx, watchseat.Seat) error) error {
				if missing == "seat" {
					tx = nil
				}
				return fn(ctx, tx, s)
			}}
			f.s.cfg.AllStopStore = leaseApplyStore{f.store, func(_ context.Context, p *allstop.ApplyParams) {
				applies++
				if missing == "savepoint" {
					next := p.InLock
					p.InLock = func(ctx context.Context, _ pgx.Tx) error { return next(ctx, nil) }
				}
			}}
			f.check(seat, stop, f.release(seat, stop), 503, leaseUnavailable)
			want := 1
			if missing == "seat" {
				want = 0
			}
			if applies != want || reads != 0 {
				t.Fatalf("Apply=%d reads=%d, want %d and 0", applies, reads, want)
			}
			if err := checkLockedCharterLease(f.ctx, f.s.cfg.CharterLeases, nil, &f.a, seat.Repository); !errors.Is(err, errCharterLeaseUnverifiable) || reads != 0 {
				t.Fatalf("nil deciding tx: %v reads=%d", err, reads)
			}
		})
	}
}

type leaseIsolationFault struct{ pgx.Tx }
type leaseBrokenRow struct{}

func (leaseBrokenRow) Scan(dest ...any) error {
	// Leave a plausible value behind, so the isolation level comparison
	// cannot mask a dropped Scan error check.
	if level, ok := dest[0].(*string); ok {
		*level = string(pgx.ReadCommitted)
	}
	return errors.New("private-db")
}

func (tx leaseIsolationFault) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if sql == "SHOW transaction_isolation" {
		return leaseBrokenRow{}
	}
	return tx.Tx.QueryRow(ctx, sql, args...)
}

func (f *watchLeasePG) seatPool(level pgx.TxIsoLevel, tracer pgx.QueryTracer) {
	cfg := f.pool.Config()
	cfg.MaxConns = 2
	cfg.ConnConfig.Tracer = tracer
	cfg.ConnConfig.RuntimeParams["default_transaction_isolation"] = string(level)
	pool, err := pgxpool.NewWithConfig(f.ctx, cfg)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { drainWatchAllStop(f.s); pool.Close() })
	f.seats = watchseat.NewPostgresRepository(pool)
	f.s.cfg.WatchSeatRepo = f.seats
}

func TestWatchAllStopPG_LeaseIsolation(t *testing.T) {
	t.Run("stale stop snapshot without lease reader", func(t *testing.T) {
		f := newWatchLeasePG(t)
		seat := f.attach(&f.a, allStopVerbRepo)
		stop := f.seed(seat)
		f.seatPool(pgx.RepeatableRead, nil)
		f.s.cfg.CharterLeases = nil
		f.check(seat, stop, f.release(seat, stop), 503, leaseUnavailable)
	})
	t.Run("pinned snapshot before NULL publication", func(t *testing.T) {
		f := newWatchLeasePG(t)
		f.seatPool(pgx.RepeatableRead, nil)
		f.interleave(nil, &f.a, allStopVerbRepo, true, false, true)
	})
	for _, tc := range []struct {
		level pgx.TxIsoLevel
		fault bool
	}{
		{pgx.ReadCommitted, false}, {pgx.RepeatableRead, false}, {pgx.Serializable, false}, {pgx.ReadCommitted, true},
	} {
		t.Run(fmt.Sprintf("%s/fault=%t", tc.level, tc.fault), func(t *testing.T) {
			f := newWatchLeasePG(t)
			seat := f.attach(&f.a, allStopVerbRepo)
			stop := f.seed(seat)
			f.seatPool(tc.level, nil)
			if tc.fault {
				f.s.cfg.AllStopStore = leaseApplyStore{f.store, func(_ context.Context, p *allstop.ApplyParams) {
					next := p.InLock
					p.InLock = func(ctx context.Context, sp pgx.Tx) error { return next(ctx, leaseIsolationFault{sp}) }
				}}
			}
			var fast, locked int
			f.s.cfg.CharterLeases = leaseReadFunc(func(ctx context.Context, tx pgx.Tx, p *uuid.UUID, r string) (bool, error) {
				if tx == nil {
					fast++
				} else {
					locked++
				}
				return f.active(ctx, tx, p, r)
			})
			w := f.release(seat, stop)
			want := 0
			if tc.level == pgx.ReadCommitted && !tc.fault {
				f.check(seat, stop, w, 200, "")
				want = 1
			} else {
				f.check(seat, stop, w, 503, leaseUnavailable)
			}
			if fast != 0 || locked != want {
				t.Errorf("reads fast=%d locked=%d, want 0 and %d", fast, locked, want)
			}
		})
	}
}

func charterName(kind, table, name string) bool {
	if kind == "category" && name == "run_rejected_missing_charter" || kind == "column" && table == "runs" && name == "requires_charter" {
		return false
	}
	return strings.Contains(strings.ToLower(name), "charter")
}

// Before ADR-101 adds storage, require a reader everywhere and remove the
// nil fallback. Deliberately independent of migration numbers.
func TestCharterLeaseReader_Tripwire(t *testing.T) {
	pool := pgtest.NewPool(t)
	ctx := t.Context()
	find := func(categories []string) []string {
		var matches []string
		for _, cat := range categories {
			if charterName("category", "", cat) {
				matches = append(matches, cat)
			}
		}
		rows, err := pool.Query(ctx, `WITH relations AS (
			SELECT oid,relname FROM pg_class WHERE relnamespace='public'::regnamespace AND relkind IN ('r','p','v','m','f')
		)
		SELECT 'relation','',relname FROM relations
		UNION ALL SELECT 'column',relname,attname FROM relations JOIN pg_attribute ON attrelid=relations.oid
		WHERE attnum>0 AND NOT attisdropped ORDER BY 1,2,3`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var kind, table, name string
			if err := rows.Scan(&kind, &table, &name); err != nil {
				t.Fatal(err)
			}
			if charterName(kind, table, name) {
				matches = append(matches, name)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return matches
	}
	if got := find(audit.KnownCategoryList()); len(got) != 0 {
		t.Fatalf("possible charter storage %v: require CharterLeases on every replica and update the daemon, allstop and self-hosted contracts", got)
	}
	if _, err := pool.Exec(ctx, `CREATE TABLE charter_leases (id int);
		CREATE VIEW repo_charter_grant AS SELECT id FROM charter_leases;
		CREATE TABLE lease_probe (active_charter_id int, requires_charter bool)`); err != nil {
		t.Fatal(err)
	}
	got := find([]string{"charter_issued", "repo_CHARTER_grant", "run_rejected_missing_charter", "run_rejected_missing_charter_v2"})
	if strings.Join(got, " ") != "charter_issued repo_CHARTER_grant run_rejected_missing_charter_v2 active_charter_id requires_charter charter_leases repo_charter_grant" {
		t.Fatalf("tripwire did not detect the seeded category, column, table and view: %v", got)
	}
	if charterName("column", "runs", "requires_charter") || !charterName("column", "runs", "requires_charter_v2") {
		t.Fatal("expected only runs.requires_charter to be exempt")
	}
}

// Reproduce captainLockKey and allStopLockKey independently. The high and
// low halves of these bigint keys identify the exact wait in pg_locks.
func leaseOrderKey(repo string) int64 {
	sum := sha256.Sum256([]byte("fishhawk:allstop-order:" + repo))
	return int64(binary.BigEndian.Uint64(sum[:8])) //nolint:gosec // signed advisory key
}

func leaseLockKey(namespace string, part *uuid.UUID, repo string) int64 {
	h := sha256.New()
	h.Write([]byte("fishhawk:" + namespace + ":"))
	if part == nil {
		h.Write([]byte("untenanted"))
	} else {
		h.Write(part[:])
	}
	h.Write([]byte{0})
	h.Write([]byte(repo))
	return int64(binary.BigEndian.Uint64(h.Sum(nil)[:8])) //nolint:gosec // signed advisory key
}

const leaseLocksSQL = ` FROM pg_locks WHERE locktype='advisory' AND objsubid=1
	AND database=(SELECT oid FROM pg_database WHERE datname=current_database()) AND pid=$1
	AND classid::bigint=(($2::bigint >> 32) & 4294967295) AND objid::bigint=($2::bigint & 4294967295)`

func (f *watchLeasePG) lockMode(pid uint32, key int64, mode string) bool {
	return f.count("SELECT count(*)"+leaseLocksSQL+" AND granted AND mode=$3", pid, key, mode) == 1
}

func (f *watchLeasePG) waitBlocked(waiter, holder uint32, key int64) {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(f.ctx, timescale.D(3*time.Second))
	defer cancel()
	for {
		var waiting bool
		if key != leaseOrderKey(allStopVerbRepo) {
			// Only the ordering key may queue. Observe the actual record
			// attempt on this backend and its absence from pg_locks.
			err := f.observer.QueryRow(ctx, "SELECT NOT EXISTS(SELECT 1"+leaseLocksSQL+
				") AND EXISTS(SELECT FROM pg_stat_activity WHERE pid=$1 AND state='idle in transaction' AND query LIKE 'SELECT 1 WHERE pg_try_advisory_xact_lock%')", waiter, key).Scan(&waiting)
			if err != nil {
				f.t.Fatalf("no nonqueued record retry from PID %d on %d: %v", waiter, key, err)
			}
			if waiting && f.lockMode(holder, key, "ExclusiveLock") {
				return
			}
			time.Sleep(10 * time.Millisecond)
			continue
		}
		err := f.observer.QueryRow(ctx, "SELECT EXISTS(SELECT 1"+leaseLocksSQL+
			" AND NOT granted AND $3::int=ANY(pg_blocking_pids(pid)))", waiter, key, holder).Scan(&waiting)
		if waiting {
			return
		}
		if err != nil || ctx.Err() != nil {
			f.t.Fatalf("no record wait: PID %d behind %d on %d: %v", waiter, holder, key, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (f *watchLeasePG) beginActivation(part *uuid.UUID, repo string) pgx.Tx {
	f.t.Helper()
	tx, err := f.pool.Begin(f.ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	if _, err = tx.Exec(f.ctx, "SELECT pg_advisory_xact_lock($1)", leaseLockKey("captain", part, repo)); err != nil {
		f.t.Fatal(err)
	}
	return tx
}

func publishLease(ctx context.Context, tx pgx.Tx, part *uuid.UUID, repo string) error {
	if err := allstop.LockRecord(ctx, tx, part, repo); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, "INSERT INTO test_leases VALUES ($1,$2,true)", part, repo)
	return err
}

func TestWatchAllStopPG_LeaseActivationWins(t *testing.T) {
	for _, pair := range []struct {
		lease, stop string
		independent bool
	}{
		{"A", "A", false}, {"NULL", "A", false}, {"A", "NULL", false}, {"NULL", "NULL", false},
		{"B", "NULL", false}, {"NULL", "B", false}, {"B", "A", true}, {"other repo", "A", true},
	} {
		for _, first := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s_to_%s/activation_first=%t", pair.lease, pair.stop, first), func(t *testing.T) {
				f := newWatchLeasePG(t)
				part := map[string]*uuid.UUID{"A": &f.a, "B": &f.b, "NULL": nil, "other repo": &f.a}
				repo := allStopVerbRepo
				if pair.lease == "other repo" {
					repo = "acme/other"
				}
				f.interleave(part[pair.lease], part[pair.stop], repo, first, pair.independent, false)
			})
		}
	}
	t.Run("pre-BEGIN publication", func(t *testing.T) {
		f := newWatchLeasePG(t)
		seat := f.attach(&f.a, allStopVerbRepo)
		stop := f.seed(seat)
		called := false
		setVar(t, &watchAllStopBeforeCommit, func(ctx context.Context, _ watchseat.Seat) {
			tx := f.beginActivation(nil, seat.Repository)
			if err := publishLease(ctx, tx, nil, seat.Repository); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			called = true
		})
		f.check(seat, stop, f.release(seat, stop), 403, leaseForbidden)
		if !called {
			t.Fatal("missing publication between ownership check and BEGIN")
		}
	})
	t.Run("nil reader still ordered", func(t *testing.T) {
		f := newWatchLeasePG(t)
		seat := f.attach(&f.a, allStopVerbRepo)
		stop := f.seed(seat)
		f.s.cfg.CharterLeases = nil
		checked := false
		f.s.cfg.AllStopStore = leaseApplyStore{f.store, func(_ context.Context, p *allstop.ApplyParams) {
			if !p.OrderWithCharter {
				t.Error("release did not select charter order")
			}
			next := p.InLock
			p.InLock = func(ctx context.Context, sp pgx.Tx) error {
				pid := sp.Conn().PgConn().PID()
				if !f.lockMode(pid, leaseOrderKey(seat.Repository), "ShareLock") ||
					!f.lockMode(pid, leaseLockKey("allstop", &f.a, seat.Repository), "ExclusiveLock") {
					t.Error("missing shared ordering or exclusive tenant lock")
				}
				checked = true
				return next(ctx, sp)
			}
		}}
		f.check(seat, stop, f.release(seat, stop), 200, "")
		if !checked {
			t.Fatal("missing locked callback")
		}
	})
}

// Hold release after the seat read (publication first), or just after the
// clear deciding read and again after savepoint release (release first).
func (f *watchLeasePG) interleave(lease, part *uuid.UUID, repo string, first, independent, repeatable bool) {
	t := f.t
	seat := f.attach(part, allStopVerbRepo)
	stop := f.seed(seat)

	ctx, cancel := context.WithTimeout(f.ctx, timescale.D(10*time.Second))
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	paused, resume := make(chan struct{}), make(chan struct{})
	applied, commit := make(chan struct{}), make(chan struct{})
	pause := func(at, proceed chan struct{}) error {
		close(at)
		select {
		case <-proceed:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	var pid uint32
	var xid string
	var sp pgx.Tx
	var fast, locked int
	f.s.cfg.WatchSeatRepo = leaseSeatRepo{f.seats, func(c context.Context, tx pgx.Tx, s watchseat.Seat, fn func(context.Context, pgx.Tx, watchseat.Seat) error) error {
		pid = tx.Conn().PgConn().PID()
		if err := tx.QueryRow(c, "SELECT pg_current_xact_id()::text").Scan(&xid); err != nil {
			return err
		}
		if err := fn(c, tx, s); err != nil {
			return err
		}
		if !first {
			return pause(applied, commit)
		}
		return nil
	}}
	if first {
		setVar(t, &watchAllStopInSeatTx, func(context.Context, watchseat.Seat) error { return pause(paused, resume) })
	}
	f.s.cfg.AllStopStore = leaseApplyStore{f.store, func(c context.Context, p *allstop.ApplyParams) {
		if p.Tx == nil || p.Tx.Conn().PgConn().PID() != pid {
			t.Error("Apply left the seat transaction")
		}
		next := p.InLock
		p.InLock = func(c context.Context, tx pgx.Tx) error { sp = tx; return next(c, tx) }
	}}
	f.s.cfg.CharterLeases = leaseReadFunc(func(c context.Context, tx pgx.Tx, p *uuid.UUID, r string) (bool, error) {
		if tx == nil {
			fast++
			return f.active(c, nil, p, r)
		}
		locked++
		var got, level string
		if err := tx.QueryRow(c, "SELECT pg_current_xact_id()::text,current_setting('transaction_isolation')").Scan(&got, &level); err != nil {
			return false, err
		}
		if tx != sp || tx.Conn().PgConn().PID() != pid || got != xid || level != "read committed" {
			t.Error("deciding read outside the READ COMMITTED seat savepoint")
		}
		active, err := f.active(c, tx, p, r)
		if !first && err == nil && !active {
			err = pause(paused, resume)
		}
		return active, err
	})
	done := make(chan *httptest.ResponseRecorder, 1)
	wg.Go(func() { done <- f.serve(ctx, seat, allStopActRelease, releaseBody(seat.Repository, stop)) })
	await := func(at chan struct{}) {
		t.Helper()
		select {
		case <-at:
		case w := <-done:
			t.Fatalf("release missed ordering barrier: %d %s", w.Code, w.Body)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	await(paused)
	if fast != 0 {
		t.Fatalf("fast reads before publication=%d", fast)
	}
	writer := f.beginActivation(lease, repo)
	writerPID := writer.Conn().PgConn().PID()
	key := leaseLockKey("allstop", part, seat.Repository)
	if lease == nil || part == nil {
		key = leaseOrderKey(seat.Repository)
	}
	published := make(chan error, 1)
	if first {
		if err := publishLease(ctx, writer, lease, repo); err != nil {
			t.Fatal(err)
		}
		close(resume)
		if !independent {
			f.waitBlocked(pid, writerPID, key)
			if err := writer.Commit(ctx); err != nil {
				t.Fatal(err)
			}
		}
	} else {
		wg.Go(func() {
			err := publishLease(ctx, writer, lease, repo)
			if err == nil {
				err = writer.Commit(ctx)
			}
			published <- err
		})
		if independent {
			if err := <-published; err != nil {
				t.Fatal(err)
			}
		} else {
			f.waitBlocked(writerPID, pid, key)
		}
		close(resume)
		await(applied)
		if !independent {
			f.waitBlocked(writerPID, pid, key)
			if f.count("SELECT count(*) FROM test_leases") != 0 {
				t.Fatal("published before outer commit")
			}
		}
		close(commit)
	}
	w := <-done
	if first && independent {
		if err := writer.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if !first && !independent {
		if err := <-published; err != nil {
			t.Fatal(err)
		}
		// Inspect durable state from the independent observer.
		if f.count("SELECT count(*) FROM audit_entries WHERE category=$1", allstop.CategoryReleased) != 1 {
			t.Error("publication without committed release")
		}
	}
	if f.count("SELECT count(*) FROM test_leases WHERE active") != 1 {
		t.Fatal("missing publication")
	}
	switch {
	case repeatable:
		f.check(seat, stop, w, 503, leaseUnavailable)
	case first && !independent:
		f.check(seat, stop, w, 403, leaseForbidden)
	default:
		f.check(seat, stop, w, 200, "")
	}
	if repeatable && locked != 0 || !repeatable && locked != 1 {
		t.Errorf("deciding calls=%d", locked)
	}
}

func TestWatchAllStopPG_ActClock(t *testing.T) {
	f := newWatchLeasePG(t)
	seat := f.attach(&f.a, allStopVerbRepo)
	now := time.Date(2095, 2, 4, 11, 45, 0, 123000000, time.UTC)
	f.s.nowFunc = func() time.Time { return now }
	exp := now.Add(time.Hour)
	tooFar := now.Add(25 * time.Hour)
	w := f.serve(f.ctx, seat, allStopActEngage, watchEngageBody(seat.Repository, &tooFar))
	code, details := decodeAllStopError(t, w)
	if w.Code != 400 || code != "watch_all_stop_expiry_too_far" || details["latest_expires_at"] != now.Add(24*time.Hour).Format(time.RFC3339Nano) {
		t.Fatal(w.Body)
	}
	stamp := func(seq int64) {
		t.Helper()
		var got time.Time
		if err := f.observer.QueryRow(f.ctx, "SELECT ts FROM audit_entries WHERE sequence=$1", seq).Scan(&got); err != nil || !got.Equal(now) {
			t.Fatalf("persisted stamp=%v want %v err=%v", got, now, err)
		}
	}
	w = f.serve(f.ctx, seat, allStopActEngage, watchEngageBody(seat.Repository, &exp))
	var eng, rel allStopVerbResponse
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &eng) != nil || !eng.Frozen || !eng.Stop.EngagedAt.Equal(now) || eng.Stop.Expired ||
		eng.Stop.ExpiresAt == nil || !eng.Stop.ExpiresAt.Equal(exp) {
		t.Fatalf("engage: %s", w.Body)
	}
	stamp(eng.AuditSequence)
	now = exp
	w = f.serve(f.ctx, seat, allStopActStatus, "")
	var status allStopStatusResponse
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &status) != nil || !status.Frozen || len(status.Stops) != 1 || !status.Stops[0].Expired {
		t.Fatalf("at expiry: %s", w.Body)
	}
	now = exp.Add(time.Hour)
	w = f.release(seat, eng.Stop.StopID)
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &rel) != nil || rel.Frozen || !rel.Stop.Expired || rel.Stop.ExpiresAt == nil || !rel.Stop.ExpiresAt.Equal(exp) {
		t.Fatalf("release: %s", w.Body)
	}
	stamp(rel.AuditSequence)
	if len(f.sent) != 2 {
		t.Fatalf("got %d notices, want 2", len(f.sent))
	}
	for _, msg := range f.sent {
		if !strings.Contains(msg, "expires_at: "+exp.Format(time.RFC3339Nano)) {
			t.Fatalf("missing original expiry: %s", msg)
		}
	}
}

// Lose only the commit acknowledgment after Postgres has made the change
// durable. A successful response and its inline callbacks are unavailable.
type leaseLostReply struct{ watchseat.Repository }

func (r leaseLostReply) WithLiveSeat(ctx context.Context, acct, id string, fn func(context.Context, pgx.Tx, watchseat.Seat) error) error {
	if err := r.Repository.WithLiveSeat(ctx, acct, id, fn); err != nil {
		return err
	}
	return context.DeadlineExceeded
}

func TestWatchAllStopPG_LostReply(t *testing.T) {
	f := newWatchLeasePG(t)
	seat := f.attach(&f.a, allStopVerbRepo)
	f.s.cfg.WatchSeatRepo = leaseLostReply{f.seats}
	w := f.serve(f.ctx, seat, allStopActEngage, watchEngageBody(seat.Repository, inHours(1)))
	requireAllStopUnconfirmed(t, w, allStopActEngage, "deadline exceeded")
	w = f.serve(f.ctx, seat, allStopActStatus, "")
	var status allStopStatusResponse
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &status) != nil || !status.Frozen || len(status.Stops) != 1 || status.Stops[0].OwnerSubject != seat.Subject() {
		t.Fatalf("lost engage: %s", w.Body)
	}
	w = f.release(seat, status.Stops[0].StopID)
	requireAllStopUnconfirmed(t, w, allStopActRelease, "deadline exceeded")
	w = f.serve(f.ctx, seat, allStopActStatus, "")
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &status) != nil || status.Frozen || len(status.Stops) != 0 || f.queue.called("ActiveBases") != 0 {
		t.Fatalf("lost release: %s", w.Body)
	}
	if f.s.PumpMergeCandidateQueues(f.ctx) != 1 || f.queue.called("AdmitNext") != 1 {
		t.Fatal("periodic pump failed to resume admission after the lost release reply")
	}
}

// Capture the read deadline before the body and observe the actual BEGIN,
// record acquisition, audience scan and outer COMMIT on the seat backend.
type leaseDeadlineTrace struct {
	*httptest.ResponseRecorder
	read    time.Time
	queries []leaseStatement
}

type leaseStatement struct {
	sql      string
	key      any
	deadline time.Time
}

func (tr *leaseDeadlineTrace) SetReadDeadline(d time.Time) error { tr.read = d; return nil }
func (tr *leaseDeadlineTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	deadline, _ := ctx.Deadline()
	stmt := leaseStatement{sql: strings.ToLower(d.SQL), deadline: deadline}
	if len(d.Args) == 1 && strings.Contains(stmt.sql, "advisory_xact_lock") {
		stmt.key = d.Args[0]
	}
	tr.queries = append(tr.queries, stmt)
	return ctx
}
func (*leaseDeadlineTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestWatchAllStop_ActDeadline(t *testing.T) {
	client, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "mcpserver", "client.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`\bhttp:\s*&http\.Client\{Timeout: 30 \* time.Second\}`).Match(client) ||
		watchAllStopActTimeout != 23*time.Second || watchAllStopAudienceTimeout != 10*time.Second ||
		watchAudienceCleanupTimeout != 5*time.Second || watchAllStopHold != 12*time.Second ||
		watchAllStopActTimeout+watchAudienceCleanupTimeout+watchAllStopRefusalTimeout >= 30*time.Second ||
		watchAllStopActTimeout+2*watchAllStopPostCommitTimeout+watchAllStopRefusalTimeout >= 30*time.Second {
		t.Fatal("reconcile watch act, scan, cleanup and MCP HTTP limits in server, allstop and fishhawkd READMEs, API and self-hosted docs")
	}
	t.Run("only watch mutations", func(t *testing.T) {
		for _, tc := range []struct{ subject, method, path string }{
			{"github:cap", http.MethodPost, "/v0/all-stop/engage"},
			{"github:cap", http.MethodPost, "/v0/all-stop/release"},
			{"watch/acme/frozen", http.MethodGet, "/v0/all-stop"},
			{"watch/acme/frozen", http.MethodPost, "/v0/crew-messages"},
		} {
			req := httptest.NewRequestWithContext(context.WithValue(t.Context(), ctxKeyIdentity, Identity{Subject: tc.subject}), tc.method, tc.path, nil)
			tr := &leaseDeadlineTrace{ResponseRecorder: httptest.NewRecorder()}
			watchAllStopDeadline(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				if r.Context() != req.Context() || !tr.read.IsZero() {
					t.Errorf("unexpected deadline on %s %s", tc.subject, tc.path)
				}
			})).ServeHTTP(tr, req)
		}
	})
	for _, act := range []allStopAct{allStopActEngage, allStopActRelease} {
		for _, early := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/earlier=%t", act, early), func(t *testing.T) {
				f := newWatchLeasePG(t)
				seat := f.attach(&f.a, allStopVerbRepo)
				body := watchEngageBody(seat.Repository, inHours(1))
				if act == allStopActRelease {
					body = releaseBody(seat.Repository, f.seed(seat))
				}
				tr := &leaseDeadlineTrace{ResponseRecorder: httptest.NewRecorder()}
				f.seatPool(pgx.ReadCommitted, tr)
				ctx := f.ctx
				if early {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, timescale.D(4*time.Second))
					defer cancel()
					// Keep the earlier-deadline case discriminating at high scales.
					setVar(t, &watchAllStopActTimeout, timescale.D(23*time.Second))
				}
				var reads int
				f.s.cfg.CharterLeases = leaseReadFunc(func(c context.Context, tx pgx.Tx, part *uuid.UUID, r string) (bool, error) {
					reads++
					if d, _ := c.Deadline(); d.IsZero() || !d.Equal(tr.read) {
						t.Errorf("lease deadline=%v, entry=%v", d, tr.read)
					}
					return f.active(c, tx, part, r)
				})
				id := allStopHuman(seat.Subject(), seat.AccountID)
				id.TokenID = seat.TokenID
				req := httptest.NewRequestWithContext(withWatchSeat(context.WithValue(ctx, ctxKeyIdentity, id), &seat), http.MethodPost, "/v0/all-stop/"+string(act), strings.NewReader(body))
				start := time.Now()
				f.handler.ServeHTTP(tr, req)
				drainWatchAllStop(f.s)
				if tr.Code != 200 || (act == allStopActRelease && reads != 1) || (act == allStopActEngage && reads != 0) {
					t.Fatalf("reads=%d: %d %s", reads, tr.Code, tr.Body)
				}
				if outer, _ := ctx.Deadline(); early {
					if !tr.read.Equal(outer) {
						t.Fatalf("lost earlier caller deadline %v, got %v", outer, tr.read)
					}
				} else if tr.read.Before(start.Add(23*time.Second)) || tr.read.After(time.Now().Add(23*time.Second)) {
					t.Fatalf("wrong entry deadline %v", tr.read)
				}
				seen := map[string]bool{}
				var recordDeadline time.Time
				for _, stmt := range tr.queries {
					q, d := stmt.sql, stmt.deadline
					switch {
					case q == "begin" || q == "commit" || q == "show transaction_isolation":
						seen[q] = true
						if !d.Equal(tr.read) {
							t.Errorf("%s deadline %v, want %v", q, d, tr.read)
						}
					case stmt.key == leaseLockKey("watch-seat", &f.a, seat.Repository):
						seen["seat"] = true
						if d != tr.read {
							t.Errorf("seat deadline %v, want %v", d, tr.read)
						}
					case stmt.key == leaseLockKey("allstop", &f.a, seat.Repository), stmt.key == leaseOrderKey(seat.Repository):
						if stmt.key == leaseOrderKey(seat.Repository) {
							seen["ordering"] = true
						} else {
							seen["record"] = true
						}
						if !recordDeadline.IsZero() && d != recordDeadline {
							t.Error("record acquisition budget renewed")
						}
						recordDeadline = d
						if d.IsZero() || d.After(tr.read) || d.After(time.Now().Add(15*time.Second)) {
							t.Errorf("wrong record deadline %v", d)
						}
					case strings.Contains(q, "from runs"):
						seen["scan"] = true
						if d.IsZero() || d.After(tr.read) || d.After(time.Now().Add(10*time.Second)) {
							t.Errorf("wrong scan deadline %v", d)
						}
					}
				}
				if !seen["begin"] || !seen["seat"] || !seen["commit"] || seen["ordering"] != (act == allStopActRelease) || !seen["record"] || !seen["scan"] || seen["show transaction_isolation"] != (act == allStopActRelease) {
					t.Fatalf("missing statement: %v", seen)
				}
			})
		}
		t.Run(string(act)+"/post-lock timeout", func(t *testing.T) { testWatchActLockCleanup(t, act) })
	}
	t.Run("precheck timeout", func(t *testing.T) {
		f := newWatchLeasePG(t)
		seat := f.attach(&f.a, allStopVerbRepo)
		stop := f.seed(seat)
		setVar(t, &watchAllStopActTimeout, timescale.D(400*time.Millisecond))
		setVar(t, &watchAllStopBeforeCommit, func(ctx context.Context, _ watchseat.Seat) {
			select {
			case <-ctx.Done():
			case <-time.After(timescale.D(2 * time.Second)):
			}
		})
		f.check(seat, stop, f.release(seat, stop), 503, allStopUnavailableCode)
	})
}

func testWatchActLockCleanup(t *testing.T, act allStopAct) {
	f := newWatchLeasePG(t)
	seat := f.attach(&f.a, allStopVerbRepo)
	stop, body := "", watchEngageBody(seat.Repository, inHours(1))
	if act == allStopActRelease {
		stop = f.seed(seat)
		body = releaseBody(seat.Repository, stop)
	}
	// Reserve distinct backends for gate and row probes before the act.
	rowConn, err := f.pool.Acquire(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rowConn.Release()
	setVar(t, &watchAllStopActTimeout, timescale.D(time.Second))
	var pid uint32
	var gate int64
	record := leaseLockKey("allstop", &f.a, seat.Repository)
	ordering := leaseOrderKey(seat.Repository)
	probe := func(free bool) {
		t.Helper()
		keys := []int64{gate, record}
		if act == allStopActRelease {
			keys = append(keys, ordering)
		}
		for _, key := range keys {
			var got bool
			err := f.observer.QueryRow(f.ctx, "SELECT pg_try_advisory_xact_lock($1)", key).Scan(&got)
			if err != nil || got != free {
				t.Errorf("key %d available=%t, want %t, err=%v", key, got, free, err)
			}
		}
		tx, err := rowConn.Begin(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(f.ctx) }()
		if err := postgres.SetTenant(f.ctx, tx, seat.AccountID); err != nil {
			t.Fatal(err)
		}
		var id string
		err = tx.QueryRow(f.ctx, "SELECT id::text FROM watch_seats WHERE id=$1 FOR UPDATE NOWAIT", seat.ID).Scan(&id)
		var pgErr *pgconn.PgError
		if free {
			if err != nil || id != seat.ID {
				t.Errorf("seat row after timeout: id=%q err=%v", id, err)
			}
		} else if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
			t.Errorf("seat row not locked: %q %v", id, err)
		}
	}
	f.s.cfg.WatchSeatRepo = leaseSeatRepo{f.seats, func(c context.Context, tx pgx.Tx, s watchseat.Seat, fn func(context.Context, pgx.Tx, watchseat.Seat) error) error {
		pid = tx.Conn().PgConn().PID()
		err := f.observer.QueryRow(f.ctx, `SELECT (classid::bigint << 32) | objid::bigint FROM pg_locks
			WHERE database=(SELECT oid FROM pg_database WHERE datname=current_database()) AND pid=$1
			AND locktype='advisory' AND objsubid=1 AND mode='ShareLock' AND granted`, pid).Scan(&gate)
		if err != nil {
			return err
		}
		return fn(c, tx, s)
	}}
	stalled := false
	setVar(t, &watchAllStopAudience, func(c context.Context, tx pgx.Tx, p *uuid.UUID, r string) (watchAudience, error) {
		probe(false)
		stalled = true
		select {
		case <-c.Done():
			return watchAudience{}, errWatchAudienceUnverifiable
		case <-time.After(timescale.D(3 * time.Second)):
			return watchAllStopAudienceTx(c, tx, p, r)
		}
	})
	w := f.serve(f.ctx, seat, act, body)
	f.check(seat, stop, w, 503, "watch_notice_audience_unverifiable")
	if !stalled {
		t.Fatal("post-lock barrier not reached")
	}
	// An expired pgx context can close the connection asynchronously.
	until := time.Now().Add(timescale.D(3 * time.Second))
	for f.lockMode(pid, gate, "ShareLock") {
		if time.Now().After(until) {
			t.Fatal("seat gate still held by original backend after timeout")
		}
		time.Sleep(10 * time.Millisecond)
	}
	probe(true)
	if live, err := f.seats.GetLive(f.ctx, seat.AccountID, seat.Repository); err != nil || live.ID != seat.ID {
		t.Fatalf("seat lost after timeout: %v %v", live, err)
	}
}

// Stall the actual outer COMMIT, after Apply has returned and released its
// savepoint. A timer stopped at Apply's return would let the write through.
type watchCommitPause struct {
	entered chan uint32
}

func (p watchCommitPause) TraceQueryStart(ctx context.Context, conn *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if d.SQL == "commit" {
		p.entered <- conn.PgConn().PID()
		select {
		case <-ctx.Done():
		case <-time.After(timescale.D(3 * time.Second)):
		}
	}
	return ctx
}

func (watchCommitPause) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestWatchAllStopPG_HoldThroughCommit(t *testing.T) {
	for _, tenant := range []bool{false, true} {
		t.Run(fmt.Sprintf("tenant=%t", tenant), func(t *testing.T) {
			f := newWatchLeasePG(t)
			var part *uuid.UUID
			if tenant {
				part = &f.a
			}
			seat := f.attach(part, allStopVerbRepo)
			stop := f.seed(seat)
			pause := watchCommitPause{make(chan uint32, 1)}
			f.seatPool(pgx.ReadCommitted, pause)
			setVar(t, &watchAllStopHold, timescale.D(800*time.Millisecond))
			ctx, cancel := context.WithTimeout(f.ctx, timescale.D(5*time.Second))
			var wg sync.WaitGroup
			defer func() { cancel(); wg.Wait() }()
			done := make(chan *httptest.ResponseRecorder, 1)
			wg.Go(func() { done <- f.requestAct(ctx, seat, allStopActRelease, releaseBody(seat.Repository, stop)) })
			var w *httptest.ResponseRecorder
			select {
			case pid := <-pause.entered:
				key := leaseLockKey("allstop", part, seat.Repository)
				if !f.lockMode(pid, key, "ExclusiveLock") {
					t.Fatal("missing record at outer commit")
				}
				wg.Go(func() { w = f.humanAct(ctx, seat.AccountID, seat.Repository, allStopActEngage, "") })
				f.exclusiveWaiter(pid, key)
				wg.Wait()
				f.checkAccountAct(part, w, allStopTestOwner, "")
			case <-ctx.Done():
				t.Fatal("missed outer commit")
			}
			if w := <-done; w.Code != 503 || allStopErrCode(t, w) != allStopUnavailableCode ||
				f.count("SELECT count(*) FROM audit_entries WHERE category=$1", allstop.CategoryReleased) != 0 {
				t.Fatalf("hold limit did not interrupt outer commit: %d %s", w.Code, w.Body)
			}
			var engaged allStopVerbResponse
			if err := json.Unmarshal(w.Body.Bytes(), &engaged); err != nil {
				t.Fatal(err)
			}
			f.checkAccountAct(part, f.humanAct(ctx, seat.AccountID, seat.Repository, allStopActRelease, engaged.Stop.StopID), allStopTestOwner, engaged.Stop.StopID)
		})
	}
}

type watchAfterCommit struct {
	watchseat.Repository
	expire func()
}

func (r watchAfterCommit) WithLiveSeat(ctx context.Context, acct, id string, fn func(context.Context, pgx.Tx, watchseat.Seat) error) error {
	err := r.Repository.WithLiveSeat(ctx, acct, id, fn)
	r.expire()
	return err
}

type watchStatusRead struct {
	AllStopStore
	caller  context.Context
	account uuid.UUID
	fail    bool
	bounded bool
}

func (s *watchStatusRead) ReadAdmission(ctx context.Context, scope allstop.AdmissionScope) (allstop.State, error) {
	if s.caller.Err() != nil && allstop.SamePartition(scope.AccountID, &s.account) {
		end, ok := ctx.Deadline()
		s.bounded = ok && ctx.Err() == nil && time.Until(end) <= watchAllStopPostCommitTimeout
		if s.fail {
			return allstop.State{}, errors.New("status unavailable")
		}
	}
	return s.AllStopStore.ReadAdmission(ctx, scope)
}

func TestWatchAllStopPG_AfterCommit(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("readFailure=%t", fail), func(t *testing.T) {
			f := newWatchLeasePG(t)
			seat := f.attach(&f.a, allStopVerbRepo)
			stop := f.seed(seat)
			if fail {
				engageAllStopForTest(t, f.store, nil, seat.Repository, allStopTestOwner, "still frozen")
			}
			ctx, cancel := context.WithTimeout(f.ctx, timescale.D(400*time.Millisecond))
			defer cancel()
			f.s.cfg.WatchSeatRepo = watchAfterCommit{f.seats, func() { <-ctx.Done() }}
			// The detached pump also reads admission. Keep its scope distinct.
			f.queue.activeBases = func() ([]mergequeue.Base, error) {
				return []mergequeue.Base{{Repo: seat.Repository, BaseRef: "main", AccountID: f.b.String()}}, nil
			}
			read := &watchStatusRead{AllStopStore: f.store, caller: ctx, account: f.a, fail: fail}
			f.s.cfg.AllStopStore = read
			w := f.serve(ctx, seat, allStopActRelease, releaseBody(seat.Repository, stop))
			call := f.queue.onlyCall(t, "ActiveBases", uuid.Nil)
			if !call.hasDeadline || !call.deadline.After(call.at) || call.deadline.Sub(call.at) > watchAllStopPostCommitTimeout {
				t.Errorf("queue resume did not get its own short deadline: %+v", call)
			}
			if !read.bounded {
				t.Error("status read did not get its own short deadline")
			}
			if f.count("SELECT count(*) FROM audit_entries WHERE category=$1", allstop.CategoryReleased) != 1 {
				t.Fatalf("missing committed release: %s", w.Body)
			}
			if n := f.count("SELECT count(*) FROM audit_entries WHERE category='watch_action_refused'"); n != 0 {
				t.Errorf("committed release recorded %d refusals", n)
			}
			if fail {
				if w.Code != 503 || strings.Contains(w.Body.String(), `"frozen":false`) {
					t.Fatalf("unconfirmed status: %d %s", w.Code, w.Body)
				}
			} else if w.Code != 200 || f.queue.called("AdmitNext") != 1 {
				t.Fatalf("post-commit response %d %s", w.Code, w.Body)
			}
		})
	}
}
