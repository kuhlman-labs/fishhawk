package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gopkg.in/yaml.v3"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captain"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// Watch seat lifecycle tests (ADR-151 D1/D2, E116.2 / #5711): attach, read
// and retire, and the captain-event hook, over the in-memory fakes and the
// captain-reader seam of watch_seat_identity_test.go.

const watchAttachBody = `{"repository":"` + watchTestRepo + `","grant":[]}`

// captainBearer mints the sitting captain's own human api token.
func (f *watchFixture) captainBearer(acct string, scopes ...string) string {
	f.t.Helper()
	if len(scopes) == 0 {
		scopes = []string{"write:approvals", "write:runs", "read:runs"}
	}
	b, _ := f.mintWatch(watchTestCaptain, acct, scopes...)
	return b
}

// direct serves a handler with id on the context, bypassing bearerAuth (the
// cookie-session arms).
func (f *watchFixture) direct(h http.HandlerFunc, method, target, body string, id Identity) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	w := httptest.NewRecorder()
	h(w, withIdentity(req, id))
	return w
}

func watchErrCode(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &env)
	return env.Error.Code
}

func requireWatchStatus(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if w.Code != status || (code != "" && watchErrCode(t, w) != code) {
		t.Fatalf("got %d %s, want %d %s", w.Code, w.Body.String(), status, code)
	}
}

// allTokens returns every token row for subject, revoked included.
func (f *watchFixture) allTokens(subject string) []*apitoken.Token {
	f.tokens.mu.Lock()
	defer f.tokens.mu.Unlock()
	var out []*apitoken.Token
	for _, tok := range f.tokens.rows {
		if tok.Subject == subject {
			cp := *tok
			out = append(out, &cp)
		}
	}
	return out
}

// requireRevokedBearerRefused: a revoked watch token authenticates as
// nothing and degrades to ANONYMOUS, so it is refused exactly where an
// anonymous caller is. It probes GET /v0/watch-seats, which requires a token
// (401 authentication_required); a route open to anonymous, such as an
// untenanted GET /v0/runs/{run_id}, would still answer it as anonymous, so
// that route proves nothing about revocation. An anonymous refusal is not a
// watch refusal and writes no watch_action_refused row.
func requireRevokedBearerRefused(t *testing.T, f *watchFixture, bearer string) {
	t.Helper()
	before := len(f.refusals())
	w := f.do("GET", "/v0/watch-seats?repository="+watchTestRepo, bearer, "")
	if w.Code != http.StatusUnauthorized || watchErrCode(t, w) != "authentication_required" {
		t.Fatalf("revoked watch bearer got %d %s, want 401 authentication_required (anonymous)", w.Code, w.Body.String())
	}
	if len(f.refusals()) != before {
		t.Fatalf("a revoked watch bearer was still treated as a watch identity (a refusal row was written)")
	}
}

func sessionOf(subject, acct string) Identity {
	return Identity{Subject: subject, UserID: uuid.NewString(), SessionID: uuid.NewString(), AccountID: acct}
}

func TestWatchSeat_AttachSuccess(t *testing.T) {
	f := newWatchFixture(t)
	acct := testOperatorAccountID
	w := f.do("POST", "/v0/watch-seats", f.captainBearer(acct),
		`{"repository":"`+watchTestRepo+`","grant":["all_stop","hold_dispatch"]}`)
	requireWatchStatus(t, w, http.StatusCreated, "")
	var resp watchSeatAttachResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(resp.Token, "fh") || resp.Seat.SeatSubject != "watch/"+watchTestRepo || resp.Seat.Generation != 1 ||
		!resp.Seat.Unproven || resp.Seat.ProofBasis != watchseat.ProofBasisInterimCaptainCredential ||
		strings.Join(resp.Seat.Grant, ",") != "all_stop,hold_dispatch" || resp.Seat.DelayThresholdMinutes == nil ||
		*resp.Seat.DelayThresholdMinutes != watchseat.DefaultDelayThresholdMinutes || resp.Seat.SpendCapUSD != nil {
		t.Fatalf("attach response = %s", w.Body.String())
	}
	if strings.Count(w.Body.String(), resp.Token) != 1 {
		t.Errorf("the token must be returned exactly once")
	}
	seat := f.seat(resp.Seat.SeatID)
	if !seat.Live() || seat.AccountID != acct || seat.CaptainSubject != watchTestCaptain || seat.CaptainSequence != 7 ||
		seat.AttachedBy != watchTestCaptain || seat.TokenID != resp.Seat.TokenID {
		t.Fatalf("stored seat = %+v", seat)
	}
	tok, err := f.tokens.GetByID(context.Background(), uuid.MustParse(seat.TokenID))
	if err != nil || tok.Subject != "watch/"+watchTestRepo || tok.AccountID != acct ||
		strings.Join(tok.Scopes, ",") != strings.Join(watchseat.Scopes(), ",") {
		t.Fatalf("minted token = %+v, %v", tok, err)
	}
	rows := f.aud.globalOf(auditWatchSeatAttached)
	if len(rows) != 1 {
		t.Fatalf("watch_seat_attached rows = %d, want 1", len(rows))
	}
	var p map[string]any
	_ = json.Unmarshal(rows[0].Payload, &p)
	if p["seat_id"] != seat.ID || p["token_id"] != seat.TokenID || p["captain_sequence"] != float64(7) ||
		p["unproven"] != true || p["delay_threshold_minutes"] != float64(240) || strings.Contains(string(rows[0].Payload), resp.Token) {
		t.Errorf("watch_seat_attached payload = %s", rows[0].Payload)
	}
	// The minted bearer is a working watch identity: GET its own seat.
	g := f.do("GET", "/v0/watch-seats?repository="+watchTestRepo, resp.Token, "")
	requireWatchStatus(t, g, http.StatusOK, "")
	if strings.Contains(g.Body.String(), resp.Token) || !strings.Contains(g.Body.String(), `"attached":true`) {
		t.Errorf("GET by the watch = %s", g.Body.String())
	}
}

func TestWatchSeat_AttachRefusals(t *testing.T) {
	acct := testOperatorAccountID
	body := func(extra string) string {
		return `{"repository":"` + watchTestRepo + `"` + extra + `}`
	}
	cases := []struct {
		name   string
		setup  func(f *watchFixture)
		bearer func(f *watchFixture) string
		body   string
		status int
		code   string
		reads  bool // whether the captain reader may be called
	}{
		{name: "insufficient scope", bearer: func(f *watchFixture) string { return f.captainBearer(acct, "read:runs") },
			body: watchAttachBody, status: 403, code: "insufficient_scope"},
		{name: "agent subject", bearer: func(f *watchFixture) string {
			b, _ := f.mintWatch("operator-agent/drive", acct, "write:approvals")
			return b
		}, body: watchAttachBody, status: 403, code: "watch_attach_requires_human"},
		{name: "unknown grant", body: body(`,"grant":["teleport"]`), status: 400, code: "validation_failed"},
		{name: "duplicate grant", body: body(`,"grant":["all_stop","all_stop"]`), status: 400, code: "validation_failed"},
		{name: "missing grant", body: body(``), status: 400, code: "validation_failed"},
		{name: "bad repository", body: `{"repository":"a/../b","grant":[]}`, status: 400, code: "validation_failed"},
		{name: "unknown field", body: body(`,"grant":[],"scopes":["write:runs"]`), status: 400, code: "validation_failed"},
		{name: "dependency unmet", body: body(`,"grant":["maintenance_window"]`), status: 400, code: "watch_grant_dependency_unmet"},
		{name: "spend cap missing", body: body(`,"grant":["verification_jobs"]`), status: 400, code: "validation_failed"},
		{name: "spend cap without grant", body: body(`,"grant":[],"spend_cap_usd":3`), status: 400, code: "validation_failed"},
		{name: "threshold without hold_dispatch", body: body(`,"grant":["all_stop"],"delay_threshold_minutes":60`), status: 400, code: "validation_failed"},
		{name: "threshold out of range", body: body(`,"grant":["hold_dispatch"],"delay_threshold_minutes":5`), status: 400, code: "validation_failed"},
		{name: "captain vacant", setup: func(f *watchFixture) { f.captain = nil }, body: watchAttachBody,
			status: 403, code: "watch_attach_requires_captain", reads: true},
		{name: "not the captain", setup: func(f *watchFixture) { f.captain = &captain.Record{Subject: "github:other", AssignedSequence: 7} },
			body: watchAttachBody, status: 403, code: "watch_attach_not_captain", reads: true},
		{name: "captain unreadable", setup: func(f *watchFixture) { f.capErr = errors.New("db down") }, body: watchAttachBody,
			status: 503, code: "watch_attach_captain_unverifiable", reads: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newWatchFixture(t)
			if tc.setup != nil {
				tc.setup(f)
			}
			bearer := f.captainBearer(acct)
			if tc.bearer != nil {
				bearer = tc.bearer(f)
			}
			w := f.do("POST", "/v0/watch-seats", bearer, tc.body)
			requireWatchStatus(t, w, tc.status, tc.code)
			if len(f.seats.Seats()) != 0 || len(f.allTokens("watch/"+watchTestRepo)) != 0 {
				t.Errorf("a refused attach stored a seat or minted a token")
			}
			if !tc.reads && f.capReads != 0 {
				t.Errorf("captain reader called %d times before the refusal", f.capReads)
			}
		})
	}
	t.Run("dependency unmet names both grants", func(t *testing.T) {
		f := newWatchFixture(t)
		w := f.do("POST", "/v0/watch-seats", f.captainBearer(acct), body(`,"grant":["maintenance_window"]`))
		if !strings.Contains(w.Body.String(), `"grant":"maintenance_window"`) || !strings.Contains(w.Body.String(), `"requires":"all_stop"`) {
			t.Errorf("dependency refusal = %s", w.Body.String())
		}
	})
	t.Run("cookie session of the sitting captain", func(t *testing.T) {
		f := newWatchFixture(t)
		w := f.direct(f.s.handleAttachWatchSeat, "POST", "/v0/watch-seats", watchAttachBody, sessionOf(watchTestCaptain, acct))
		requireWatchStatus(t, w, 403, "watch_attach_session_not_enabled")
		if len(f.seats.Seats()) != 0 || f.capReads != 0 {
			t.Errorf("a session attach reached the captain reader or the store")
		}
	})
	t.Run("session with no account", func(t *testing.T) {
		f := newWatchFixture(t)
		w := f.direct(f.s.handleAttachWatchSeat, "POST", "/v0/watch-seats", watchAttachBody, sessionOf(watchTestCaptain, ""))
		requireWatchStatus(t, w, 403, "account_unresolved")
	})
	t.Run("live seat exists", func(t *testing.T) {
		f := newWatchFixture(t)
		_, live := f.attach(acct)
		w := f.do("POST", "/v0/watch-seats", f.captainBearer(acct), watchAttachBody)
		requireWatchStatus(t, w, 409, "watch_seat_exists")
		if len(f.seats.Seats()) != 1 || !f.seat(live.ID).Live() || len(f.allTokens("watch/"+watchTestRepo)) != 1 {
			t.Errorf("a refused re-attach changed the seat or minted a token")
		}
	})
	t.Run("unconfigured", func(t *testing.T) {
		f := newWatchFixture(t)
		f.s.watchCaptainRead = nil
		w := f.do("POST", "/v0/watch-seats", f.captainBearer(acct), watchAttachBody)
		requireWatchStatus(t, w, 503, "watch_seats_unconfigured")
	})
}

// watchAttachErrRepo fails Attach with err; ErrSeatExists stands in for the
// loser of a concurrent attach (the real unique-index race is in
// watch_seat_pg_test.go).
type watchAttachErrRepo struct {
	*watchseat.MemoryRepository
	err error
}

func (r watchAttachErrRepo) Attach(context.Context, watchseat.AttachParams) (watchseat.Seat, error) {
	return watchseat.Seat{}, r.err
}

func TestWatchSeat_AttachWithdrawsOnFailure(t *testing.T) {
	acct := testOperatorAccountID
	subject := "watch/" + watchTestRepo
	for _, tc := range []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"concurrent attach won", watchseat.ErrSeatExists, 409, "watch_seat_exists"},
		{"store error", errors.New("insert failed"), 500, "internal_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWatchFixture(t)
			f.build(Config{WatchSeatRepo: watchAttachErrRepo{f.seats, tc.err}})
			w := f.do("POST", "/v0/watch-seats", f.captainBearer(acct), watchAttachBody)
			requireWatchStatus(t, w, tc.status, tc.code)
			toks := f.allTokens(subject)
			if len(toks) != 1 || toks[0].RevokedAt == nil {
				t.Fatalf("minted tokens = %+v, want exactly one, revoked", toks)
			}
			if !strings.Contains(w.Body.String(), "was revoked") {
				t.Errorf("refusal does not state the revoke persisted: %s", w.Body.String())
			}
		})
	}
	t.Run("revoke failure is stated", func(t *testing.T) {
		f := newWatchFixture(t)
		f.build(Config{WatchSeatRepo: watchAttachErrRepo{f.seats, watchseat.ErrSeatExists}})
		bearer := f.captainBearer(acct)
		f.tokens.revokeErr = errors.New("revoke down")
		w := f.do("POST", "/v0/watch-seats", bearer, watchAttachBody)
		requireWatchStatus(t, w, 409, "watch_seat_exists")
		if !strings.Contains(w.Body.String(), "may still be active") || !strings.Contains(w.Body.String(), `"token_revoked":false`) {
			t.Errorf("refusal = %s, want the unpersisted revoke stated", w.Body.String())
		}
		// The remedy must be one that works: DELETE /v0/tokens revokes only
		// the caller's own subject, never watch/<repository>.
		if !strings.Contains(w.Body.String(), "UPDATE api_tokens SET revoked_at = now() WHERE id = '") ||
			strings.Contains(w.Body.String(), "DELETE /v0/tokens") {
			t.Errorf("refusal = %s, want the operator revoke statement as the remedy", w.Body.String())
		}
	})
	t.Run("audit append failure withdraws the seat", func(t *testing.T) {
		f := newWatchFixture(t)
		bearer := f.captainBearer(acct)
		f.aud.globalErr = errors.New("chain down")
		w := f.do("POST", "/v0/watch-seats", bearer, watchAttachBody)
		requireWatchStatus(t, w, 500, "internal_error")
		seats := f.seats.Seats()
		if len(seats) != 1 || seats[0].Live() || seats[0].RetiredReason != watchseat.ReasonAttachWithdrawn {
			t.Fatalf("seats = %+v, want one retired attach_withdrawn", seats)
		}
		if !f.tokenRevoked(seats[0].TokenID) {
			t.Errorf("the withdrawn seat's token is still active")
		}
		// 5xx details are redacted, so the message carries the statement.
		if !strings.Contains(w.Body.String(), "the seat was withdrawn") {
			t.Errorf("refusal = %s, want the withdrawal stated", w.Body.String())
		}
	})
	t.Run("a failed withdrawal is not reported as withdrawn", func(t *testing.T) {
		f := newWatchFixture(t)
		bearer := f.captainBearer(acct)
		f.aud.globalErr = errors.New("chain down")
		f.seats.RetireErr = errors.New("retire down")
		w := f.do("POST", "/v0/watch-seats", bearer, watchAttachBody)
		requireWatchStatus(t, w, 500, "internal_error")
		seats := f.seats.Seats()
		if len(seats) != 1 || !seats[0].Live() {
			t.Fatalf("seats = %+v, want the one seat still live (its retire failed)", seats)
		}
		body := w.Body.String()
		if strings.Contains(body, "the seat was withdrawn") || !strings.Contains(body, "may still be live") ||
			!strings.Contains(body, "POST /v0/watch-seats/retire") || !strings.Contains(body, "this request's token was revoked") {
			t.Errorf("refusal = %s, want the failed withdrawal stated with the retire route", body)
		}
		// The revoke runs even when the retire failed.
		if !f.tokenRevoked(seats[0].TokenID) {
			t.Errorf("the un-withdrawn seat's token is still active: %s", body)
		}
		// A 4xx withdrawal carries the flag in its details.
		g := newWatchFixture(t)
		gb := g.captainBearer(acct)
		g.watchCaptainSeq(watchCaptainOK, func() (*captain.Record, error) {
			return &captain.Record{Subject: watchTestCaptain, AssignedSequence: 9}, nil
		})
		g.seats.RetireErr = errors.New("retire down")
		w = g.do("POST", "/v0/watch-seats", gb, watchAttachBody)
		requireWatchStatus(t, w, 409, "watch_attach_captain_changed")
		if !strings.Contains(w.Body.String(), `"seat_withdrawn":false`) || !strings.Contains(w.Body.String(), "may still be live") {
			t.Errorf("409 refusal = %s, want seat_withdrawn false", w.Body.String())
		}
	})
}

// watchCaptainSeq answers the captain reader's calls in order (the last
// answer repeats), so a test can fail one specific read.
func (f *watchFixture) watchCaptainSeq(answers ...func() (*captain.Record, error)) {
	calls := 0
	f.s.watchCaptainRead = func(context.Context, *uuid.UUID, string) (*captain.Record, error) {
		i := calls
		if i >= len(answers) {
			i = len(answers) - 1
		}
		calls++
		return answers[i]()
	}
}

func watchCaptainOK() (*captain.Record, error) {
	return &captain.Record{Subject: watchTestCaptain, AssignedSequence: 7}, nil
}

func watchCaptainDown() (*captain.Record, error) { return nil, errors.New("captain store down") }

// TestWatchSeat_FailClosedArms drives each read and write failure of the
// lifecycle routes. A read failure over a HEALTHY live seat answers 503 and
// leaves the seat live and its token active: without the captain-read arm in
// watchLiveSeat, a transient fault would read as a vacant captain and retire
// the seat.
func TestWatchSeat_FailClosedArms(t *testing.T) {
	acct := testOperatorAccountID
	subject := "watch/" + watchTestRepo
	getPath := "/v0/watch-seats?repository=" + watchTestRepo
	retireBody := `{"repository":"` + watchTestRepo + `","reason":"stop"}`
	requireUntouched := func(t *testing.T, f *watchFixture, seat watchseat.Seat) {
		t.Helper()
		if !f.seat(seat.ID).Live() || f.tokenRevoked(seat.TokenID) {
			t.Fatalf("a failed read changed the healthy seat: %+v (token revoked %v)", f.seat(seat.ID), f.tokenRevoked(seat.TokenID))
		}
		if n := len(f.allTokens(subject)); n != 1 || len(f.seats.Seats()) != 1 {
			t.Fatalf("a failed read minted a token or stored a seat: %d tokens, %d seats", n, len(f.seats.Seats()))
		}
	}
	t.Run("GET: seat read fails", func(t *testing.T) {
		f := newWatchFixture(t)
		_, seat := f.attach(acct)
		f.seats.GetLiveErr = errors.New("seat store down")
		requireWatchStatus(t, f.do("GET", getPath, f.captainBearer(acct), ""), 503, "watch_seat_unverifiable")
		f.seats.GetLiveErr = nil
		requireUntouched(t, f, seat)
	})
	t.Run("GET: captain read fails over a live seat", func(t *testing.T) {
		f := newWatchFixture(t)
		_, seat := f.attach(acct)
		bearer := f.captainBearer(acct)
		f.capErr = errors.New("captain store down")
		requireWatchStatus(t, f.do("GET", getPath, bearer, ""), 503, "watch_seat_unverifiable")
		requireUntouched(t, f, seat)
	})
	t.Run("attach: seat read fails", func(t *testing.T) {
		f := newWatchFixture(t)
		_, seat := f.attach(acct)
		bearer := f.captainBearer(acct)
		f.seats.GetLiveErr = errors.New("seat store down")
		requireWatchStatus(t, f.do("POST", "/v0/watch-seats", bearer, watchAttachBody), 503, "watch_seat_unverifiable")
		f.seats.GetLiveErr = nil
		requireUntouched(t, f, seat)
	})
	t.Run("attach: live-seat captain read fails", func(t *testing.T) {
		f := newWatchFixture(t)
		_, seat := f.attach(acct)
		bearer := f.captainBearer(acct)
		// The attach's own captain check passes; the live-seat staleness read fails.
		f.watchCaptainSeq(watchCaptainOK, watchCaptainDown)
		requireWatchStatus(t, f.do("POST", "/v0/watch-seats", bearer, watchAttachBody), 503, "watch_seat_unverifiable")
		requireUntouched(t, f, seat)
	})
	t.Run("stale seat whose retire fails", func(t *testing.T) {
		for _, route := range []string{"GET", "POST"} {
			f := newWatchFixture(t)
			_, seat := f.attach(acct)
			bearer := f.captainBearer(acct)
			f.captain = &captain.Record{Subject: watchTestCaptain, AssignedSequence: 20}
			f.seats.RetireErr = errors.New("retire down")
			var w *httptest.ResponseRecorder
			if route == "GET" {
				w = f.do("GET", getPath, bearer, "")
			} else {
				w = f.do("POST", "/v0/watch-seats", bearer, watchAttachBody)
			}
			requireWatchStatus(t, w, 503, "watch_seat_unverifiable")
			if strings.Contains(w.Body.String(), `"attached":false`) || !f.seat(seat.ID).Live() {
				t.Fatalf("%s reported a stale seat whose retire failed as not live: %s", route, w.Body.String())
			}
			if len(f.seats.Seats()) != 1 || len(f.allTokens(subject)) != 1 {
				t.Fatalf("%s attached over a stale seat whose retire failed", route)
			}
		}
	})
	t.Run("attach: captain re-read fails after the insert", func(t *testing.T) {
		f := newWatchFixture(t)
		bearer := f.captainBearer(acct)
		// Captain check, live-seat step (no seat: not read), then the re-read.
		f.watchCaptainSeq(watchCaptainOK, watchCaptainDown)
		w := f.do("POST", "/v0/watch-seats", bearer, watchAttachBody)
		requireWatchStatus(t, w, 503, "watch_attach_captain_unverifiable")
		seats := f.seats.Seats()
		if len(seats) != 1 || seats[0].Live() || seats[0].RetiredReason != watchseat.ReasonAttachWithdrawn || !f.tokenRevoked(seats[0].TokenID) {
			t.Fatalf("seats = %+v, want the seat withdrawn with its token revoked", seats)
		}
		if !strings.Contains(w.Body.String(), "the seat was withdrawn") || len(f.aud.globalOf(auditWatchSeatAttached)) != 0 {
			t.Errorf("refusal = %s, want the withdrawal stated and no watch_seat_attached", w.Body.String())
		}
	})
	t.Run("attach: token issue fails", func(t *testing.T) {
		f := newWatchFixture(t)
		bearer := f.captainBearer(acct)
		f.tokens.issueErr = errors.New("disk full")
		requireWatchStatus(t, f.do("POST", "/v0/watch-seats", bearer, watchAttachBody), 500, "internal_error")
		if len(f.seats.Seats()) != 0 || len(f.allTokens(subject)) != 0 {
			t.Fatal("a failed token issue stored a seat or a token")
		}
	})
	t.Run("retire: seat read fails", func(t *testing.T) {
		f := newWatchFixture(t)
		_, seat := f.attach(acct)
		b, _ := f.mintWatch("github:crew", acct, "write:runs")
		f.seats.GetLiveErr = errors.New("seat store down")
		requireWatchStatus(t, f.do("POST", "/v0/watch-seats/retire", b, retireBody), 503, "watch_seat_unverifiable")
		f.seats.GetLiveErr = nil
		requireUntouched(t, f, seat)
	})
	t.Run("retire: retire fails", func(t *testing.T) {
		f := newWatchFixture(t)
		_, seat := f.attach(acct)
		b, _ := f.mintWatch("github:crew", acct, "write:runs")
		f.seats.RetireErr = errors.New("retire down")
		w := f.do("POST", "/v0/watch-seats/retire", b, retireBody)
		requireWatchStatus(t, w, 500, "internal_error")
		if !f.seat(seat.ID).Live() || !strings.Contains(w.Body.String(), "the seat's token was revoked") {
			t.Fatalf("retire failure = %s (seat live %v)", w.Body.String(), f.seat(seat.ID).Live())
		}
	})
}

func TestWatchSeat_CaptainChangeInterleavings(t *testing.T) {
	acct := testOperatorAccountID
	t.Run("attach straddling a captain change", func(t *testing.T) {
		f := newWatchFixture(t)
		bearer := f.captainBearer(acct)
		calls := 0
		f.s.watchCaptainRead = func(context.Context, *uuid.UUID, string) (*captain.Record, error) {
			calls++
			if calls == 1 {
				return &captain.Record{Subject: watchTestCaptain, AssignedSequence: 7}, nil
			}
			// The captain relinquished and reclaimed between the first read and
			// the insert: same subject, new assigned sequence.
			return &captain.Record{Subject: watchTestCaptain, AssignedSequence: 9}, nil
		}
		w := f.do("POST", "/v0/watch-seats", bearer, watchAttachBody)
		requireWatchStatus(t, w, 409, "watch_attach_captain_changed")
		seats := f.seats.Seats()
		if len(seats) != 1 || seats[0].Live() || seats[0].RetiredReason != watchseat.ReasonAttachWithdrawn {
			t.Fatalf("seats = %+v, want the straddling seat withdrawn", seats)
		}
		if !f.tokenRevoked(seats[0].TokenID) {
			t.Errorf("the straddling seat's token is still active")
		}
		if len(f.aud.globalOf(auditWatchSeatAttached)) != 0 {
			t.Errorf("a withdrawn attach wrote watch_seat_attached")
		}
		if !strings.Contains(w.Body.String(), `"seat_withdrawn":true`) || !strings.Contains(w.Body.String(), `"token_revoked":true`) {
			t.Errorf("refusal = %s, want seat_withdrawn and token_revoked true", w.Body.String())
		}
	})
	t.Run("delayed hook after the new captain attaches", func(t *testing.T) {
		f := newWatchFixture(t)
		// The new captain claimed at sequence 12 and attached under it.
		f.captain = &captain.Record{Subject: "github:new", AssignedSequence: 12}
		_, seat := f.attach(acct)
		f.s.retireWatchSeatOnCaptainChange(context.Background(), acct, watchTestRepo, captain.CategoryClaimed, 12)
		if !f.seat(seat.ID).Live() || f.tokenRevoked(seat.TokenID) {
			t.Fatalf("a delayed hook for the event the seat was attached under retired it")
		}
		// Only the three seat-changing captain categories retire. captain_changed
		// is a valid retire reason but no captain event, so it isolates the
		// hook's own category filter from the store's reason validation.
		for _, cat := range []string{captain.CategoryHandoverOffered, watchseat.ReasonCaptainChanged} {
			f.s.retireWatchSeatOnCaptainChange(context.Background(), acct, watchTestRepo, cat, 99)
			if !f.seat(seat.ID).Live() {
				t.Fatalf("%s retired the seat", cat)
			}
		}
		// A later event does.
		f.s.retireWatchSeatOnCaptainChange(context.Background(), acct, watchTestRepo, captain.CategoryRelinquished, 13)
		got := f.seat(seat.ID)
		if got.Live() || got.RetiredReason != watchseat.ReasonCaptainRelinquished || !f.tokenRevoked(seat.TokenID) {
			t.Fatalf("seat after a later relinquish = %+v (token revoked %v)", got, f.tokenRevoked(seat.TokenID))
		}
		rows := f.aud.globalOf(auditWatchSeatRetired)
		if len(rows) != 1 || !strings.Contains(string(rows[0].Payload), `"captain_event_sequence":13`) ||
			!strings.Contains(string(rows[0].Payload), `"token_revoked":true`) {
			t.Errorf("watch_seat_retired rows = %d %s", len(rows), rowsPayload(rows))
		}
	})
	t.Run("stale seat retired before attach", func(t *testing.T) {
		f := newWatchFixture(t)
		_, old := f.attach(acct)
		f.captain = &captain.Record{Subject: watchTestCaptain, AssignedSequence: 20}
		w := f.do("POST", "/v0/watch-seats", f.captainBearer(acct), watchAttachBody)
		requireWatchStatus(t, w, 201, "")
		if got := f.seat(old.ID); got.Live() || got.RetiredReason != watchseat.ReasonCaptainChanged || !f.tokenRevoked(old.TokenID) {
			t.Fatalf("stale seat = %+v, want retired captain_changed with its token revoked", got)
		}
		if !strings.Contains(w.Body.String(), `"generation":2`) {
			t.Errorf("re-attach = %s, want generation 2", w.Body.String())
		}
	})
	t.Run("stale seat retired before GET answers", func(t *testing.T) {
		f := newWatchFixture(t)
		_, old := f.attach(acct)
		f.captain = nil
		w := f.do("GET", "/v0/watch-seats?repository="+watchTestRepo, f.captainBearer(acct), "")
		requireWatchStatus(t, w, 200, "")
		if !strings.Contains(w.Body.String(), `"attached":false`) {
			t.Errorf("GET = %s, want attached false", w.Body.String())
		}
		if got := f.seat(old.ID); got.Live() || got.RetiredReason != watchseat.ReasonCaptainChanged {
			t.Fatalf("stale seat = %+v, want retired captain_changed", got)
		}
	})
}

func rowsPayload(rows any) string {
	b, _ := json.Marshal(rows)
	return string(b)
}

func TestWatchSeat_GetSeat(t *testing.T) {
	acct := testOperatorAccountID
	f := newWatchFixture(t)
	reader := f.captainBearer(acct, "read:runs")
	w := f.do("GET", "/v0/watch-seats?repository="+watchTestRepo, reader, "")
	requireWatchStatus(t, w, 200, "")
	if !strings.Contains(w.Body.String(), `"attached":false`) || strings.Contains(w.Body.String(), `"seat"`) {
		t.Errorf("unattached GET = %s", w.Body.String())
	}
	_, seat := f.attach(acct, watchseat.GrantAllStop)
	w = f.do("GET", "/v0/watch-seats?repository="+watchTestRepo, reader, "")
	var got watchSeatGetResponse
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if !got.Attached || got.Seat == nil || got.Seat.SeatID != seat.ID || strings.Join(got.Seat.Grant, ",") != "all_stop" ||
		!got.Seat.Unproven || got.Seat.Generation != 1 {
		t.Errorf("attached GET = %s", w.Body.String())
	}
	// Another account's reader does not see it.
	other := f.captainBearer("00000000-0000-0000-0000-0000000000b2", "read:runs")
	w = f.do("GET", "/v0/watch-seats?repository="+watchTestRepo, other, "")
	if !strings.Contains(w.Body.String(), `"attached":false`) {
		t.Errorf("foreign-account GET = %s, want attached false", w.Body.String())
	}
	requireWatchStatus(t, f.do("GET", "/v0/watch-seats", reader, ""), 400, "validation_failed")
	requireWatchStatus(t, f.do("GET", "/v0/watch-seats?repository="+watchTestRepo, f.captainBearer(acct, "write:runs"), ""), 403, "insufficient_scope")
}

// TestWatchSeat_GetRefusesRunBound: a run-bound agent token holding
// read:runs is refused before any read, so it neither sees the seat's grant
// and token id (withheld from its audit reads) nor triggers a stale-seat
// retirement.
func TestWatchSeat_GetRefusesRunBound(t *testing.T) {
	acct := testOperatorAccountID
	f := newWatchFixture(t)
	_, seat := f.attach(acct)
	f.captain = nil // stale: any read would retire it
	reads := f.capReads
	w := f.direct(f.s.handleGetWatchSeat, "GET", "/v0/watch-seats?repository="+watchTestRepo, "",
		Identity{Subject: "mcp:run:" + uuid.NewString(), TokenID: uuid.NewString(), Scopes: []string{"read:runs"}, AccountID: acct})
	requireWatchStatus(t, w, 403, "run_token_forbidden")
	if strings.Contains(w.Body.String(), seat.TokenID) || f.capReads != reads || !f.seat(seat.ID).Live() {
		t.Fatalf("run-bound GET = %s; captain reads %d→%d, seat live %v", w.Body.String(), reads, f.capReads, f.seat(seat.ID).Live())
	}
}

// TestWatchSeat_GetAppliesRepoVisibility: a filtered cookie session with no
// forge read on the repository is refused, as GET /v0/captain refuses it.
func TestWatchSeat_GetAppliesRepoVisibility(t *testing.T) {
	f := newWatchFixture(t)
	f.attach(testOperatorAccountID)
	for _, tc := range []struct {
		visible bool
		status  int
		code    string
	}{{false, 403, "repo_forbidden"}, {true, 200, ""}} {
		s := New(Config{Addr: "127.0.0.1:0", APITokenRepo: f.tokens, AuditRepo: f.aud, WatchSeatRepo: f.seats,
			AccountRoles:   fakeAccountRoles{role: account.RoleMember},
			RepoVisibility: newFakeRepoVisibility(map[string]bool{watchTestRepo: tc.visible})})
		s.watchCaptainRead = f.s.watchCaptainRead
		w := f.direct(s.handleGetWatchSeat, "GET", "/v0/watch-seats?repository="+watchTestRepo, "", memberIdentity())
		requireWatchStatus(t, w, tc.status, tc.code)
	}
}

func TestWatchSeat_Retire(t *testing.T) {
	acct := testOperatorAccountID
	retireBody := `{"repository":"` + watchTestRepo + `","reason":"end of watch"}`
	check := func(t *testing.T, f *watchFixture, seat watchseat.Seat, by string) {
		t.Helper()
		got := f.seat(seat.ID)
		if got.Live() || got.RetiredReason != watchseat.ReasonRetiredByHuman || got.RetiredBy != by || got.RetireNote != "end of watch" {
			t.Fatalf("retired seat = %+v", got)
		}
		if !f.tokenRevoked(seat.TokenID) {
			t.Fatalf("retired seat's token is still active")
		}
	}
	t.Run("non-captain human bearer", func(t *testing.T) {
		f := newWatchFixture(t)
		watchBearer, seat := f.attach(acct)
		b, _ := f.mintWatch("github:crew", acct, "write:runs")
		w := f.do("POST", "/v0/watch-seats/retire", b, retireBody)
		requireWatchStatus(t, w, 200, "")
		if !strings.Contains(w.Body.String(), `"token_revoked":true`) {
			t.Errorf("retire = %s", w.Body.String())
		}
		check(t, f, seat, "github:crew")
		requireRevokedBearerRefused(t, f, watchBearer)
	})
	t.Run("cookie session", func(t *testing.T) {
		f := newWatchFixture(t)
		_, seat := f.attach(acct)
		f.s.cfg.AccountRoles = fakeAccountRoles{role: account.RoleMember}
		w := f.direct(f.s.handleRetireWatchSeat, "POST", "/v0/watch-seats/retire", retireBody, sessionOf("github:member", acct))
		requireWatchStatus(t, w, 200, "")
		check(t, f, seat, "github:member")
	})
	t.Run("session with no account", func(t *testing.T) {
		f := newWatchFixture(t)
		_, seat := f.attach(acct)
		w := f.direct(f.s.handleRetireWatchSeat, "POST", "/v0/watch-seats/retire", retireBody, sessionOf("github:member", ""))
		requireWatchStatus(t, w, 403, "account_unresolved")
		if !f.seat(seat.ID).Live() {
			t.Errorf("a refused retire retired the seat")
		}
	})
	t.Run("agent", func(t *testing.T) {
		f := newWatchFixture(t)
		_, seat := f.attach(acct)
		b, _ := f.mintWatch("operator-agent/drive", acct, "write:runs")
		requireWatchStatus(t, f.do("POST", "/v0/watch-seats/retire", b, retireBody), 403, "watch_retire_requires_human")
		if !f.seat(seat.ID).Live() || f.tokenRevoked(seat.TokenID) {
			t.Errorf("an agent retire changed the seat")
		}
	})
	t.Run("no live seat", func(t *testing.T) {
		f := newWatchFixture(t)
		b, _ := f.mintWatch("github:crew", acct, "write:runs")
		requireWatchStatus(t, f.do("POST", "/v0/watch-seats/retire", b, retireBody), 404, "watch_seat_not_attached")
	})
	t.Run("reason required", func(t *testing.T) {
		f := newWatchFixture(t)
		b, _ := f.mintWatch("github:crew", acct, "write:runs")
		requireWatchStatus(t, f.do("POST", "/v0/watch-seats/retire", b, `{"repository":"`+watchTestRepo+`","reason":"  "}`), 400, "validation_failed")
		requireWatchStatus(t, f.do("POST", "/v0/watch-seats/retire", b,
			`{"repository":"`+watchTestRepo+`","reason":"`+strings.Repeat("x", 1001)+`"}`), 400, "validation_failed")
	})
	t.Run("the watch cannot retire itself", func(t *testing.T) {
		f := newWatchFixture(t)
		watchBearer, seat := f.attach(acct)
		before := len(f.refusals())
		requireWatchRefusal(t, f, before, f.do("POST", "/v0/watch-seats/retire", watchBearer, retireBody), 403, "watch_route_forbidden")
		if !f.seat(seat.ID).Live() {
			t.Errorf("the fence let the watch reach retire")
		}
	})
}

func TestWatchSeat_ReattachAfterRetire(t *testing.T) {
	acct := testOperatorAccountID
	f := newWatchFixture(t)
	captainB := f.captainBearer(acct)
	w := f.do("POST", "/v0/watch-seats", captainB, watchAttachBody)
	requireWatchStatus(t, w, 201, "")
	var first watchSeatAttachResponse
	_ = json.Unmarshal(w.Body.Bytes(), &first)
	requireWatchStatus(t, f.do("POST", "/v0/watch-seats/retire", captainB, `{"repository":"`+watchTestRepo+`","reason":"rotate"}`), 200, "")
	w = f.do("POST", "/v0/watch-seats", captainB, watchAttachBody)
	requireWatchStatus(t, w, 201, "")
	var second watchSeatAttachResponse
	_ = json.Unmarshal(w.Body.Bytes(), &second)
	if second.Seat.Generation != 2 || second.Token == first.Token {
		t.Fatalf("re-attach = %+v", second.Seat)
	}
	runID := f.seedRun(watchTestRepo, acct)
	requireRevokedBearerRefused(t, f, first.Token)
	requireWatchStatus(t, f.do("GET", "/v0/runs/"+runID.String(), second.Token, ""), 200, "")
	if f.tokenRevoked(second.Seat.TokenID) {
		t.Errorf("retiring generation 1 revoked generation 2's token")
	}
}

// TestWatchSeat_LiveRoutesRegistered pins that every LIVE watch allow-list
// entry except the /mcp transport is a registered mux route, so the
// allow-list cannot name a route the server does not serve.
func TestWatchSeat_LiveRoutesRegistered(t *testing.T) {
	src, err := os.ReadFile("handlers.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range watchseat.Routes() {
		if r.Status != watchseat.StatusLive || r.Binding == watchseat.BindingTransport {
			continue
		}
		if !strings.Contains(string(src), `"`+r.Method+" "+r.Pattern+`"`) {
			t.Errorf("live watch route %s is not registered in handlers.go", r)
		}
	}
}

// TestOpenAPI_WatchSeatRoutesDocumented pins the three lifecycle routes and
// the watch error codes, the crew-message lane's included, in
// docs/api/v0.openapi.yaml.
func TestOpenAPI_WatchSeatRoutesDocumented(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(pkgSrcDir, "..", "..", "..", "docs", "api", "v0.openapi.yaml"))
	if err != nil {
		t.Fatalf("read openapi: %v", err)
	}
	var doc struct {
		Paths map[string]map[string]any `yaml:"paths"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse openapi: %v", err)
	}
	for path, methods := range map[string][]string{"/v0/watch-seats": {"get", "post"}, "/v0/watch-seats/retire": {"post"}} {
		for _, m := range methods {
			if _, ok := doc.Paths[path][m]; !ok {
				t.Errorf("openapi is missing %s %s", strings.ToUpper(m), path)
			}
		}
	}
	for _, code := range []string{
		"watch_seats_unconfigured", "watch_grant_dependency_unmet", "watch_attach_requires_human",
		"watch_attach_session_not_enabled", "watch_attach_captain_unverifiable", "watch_attach_requires_captain",
		"watch_attach_not_captain", "watch_attach_captain_changed", "watch_seat_exists", "watch_retire_requires_human",
		"watch_seat_not_attached", "watch_seat_unverifiable", "watch_seat_invalid", "watch_seat_overscoped",
		"watch_seat_retired", "watch_route_forbidden", "watch_grant_not_held", "watch_verb_unavailable",
		"watch_repository_mismatch", "watch_tool_forbidden",
		// The watch crew-message lane (E116.4 / #5713).
		"watch_type_not_permitted", "watch_recipient_not_permitted", "watch_anchor_out_of_seat",
	} {
		if !strings.Contains(string(raw), code) {
			t.Errorf("openapi does not document %s", code)
		}
	}
}
