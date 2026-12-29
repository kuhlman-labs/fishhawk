package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	"github.com/kuhlman-labs/fishhawk/backend/internal/allstop"
	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captain"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// Watch seat identity and REST fence tests (ADR-151 D1/D2, E116.2 / #5711).
// In-memory fakes plus the captain-reader seam; every refusal asserts status,
// error code AND its watch_action_refused row.

const (
	watchTestRepo    = "kuhlman-labs/fishhawk"
	watchTestCaptain = "github:captain"
)

type watchFixture struct {
	t        *testing.T
	s        *Server
	tokens   *fakeTokenRepo
	runs     *fakeRepo
	aud      *foAuditFake
	seats    *watchseat.MemoryRepository
	mcp      *countingMCPFactory
	captain  *captain.Record
	capErr   error
	capReads int
}

func newWatchFixture(t *testing.T) *watchFixture {
	t.Helper()
	f := &watchFixture{t: t, tokens: newFakeTokenRepo(), runs: newFakeRepo(), aud: &foAuditFake{},
		seats: watchseat.NewMemoryRepository(), mcp: &countingMCPFactory{},
		captain: &captain.Record{Subject: watchTestCaptain, AssignedSequence: 7}}
	f.build(Config{})
	return f
}

// build (re)creates the server; zero fields of over take the fixture's fakes.
func (f *watchFixture) build(over Config) {
	cfg := Config{Addr: "127.0.0.1:8080", APITokenRepo: f.tokens, RunRepo: watchRunRepo{f.runs}, AuditRepo: f.aud,
		WatchSeatRepo: f.seats, MCPServerFactory: f.mcp.factory, AccountRoles: fakeAccountRoles{role: account.RoleAdmin}}
	if over.WatchSeatRepo != nil {
		cfg.WatchSeatRepo = over.WatchSeatRepo
	}
	// The watch reads' sources (#5845): zero keeps them unwired.
	cfg.CampaignRepo = over.CampaignRepo
	cfg.AuditFeed = over.AuditFeed
	cfg.HostDispatcherHeartbeatRepo = over.HostDispatcherHeartbeatRepo
	f.s = New(cfg)
	f.s.watchCaptainRead = func(context.Context, *uuid.UUID, string) (*captain.Record, error) {
		f.capReads++
		if f.capErr != nil {
			// As newWatchCaptainReader: an unreadable record is (nil, err).
			return nil, f.capErr
		}
		return f.captain, nil
	}
}

// watchRunRepo answers an empty stage list, so GET /v0/runs/{id}/stages is a
// real 200 positive control.
type watchRunRepo struct{ *fakeRepo }

func (watchRunRepo) ListStagesForRun(context.Context, uuid.UUID) ([]*run.Stage, error) {
	return nil, nil
}

// mintWatch issues a token DIRECTLY in the token store (any subject/scopes).
func (f *watchFixture) mintWatch(subject, acct string, scopes ...string) (string, uuid.UUID) {
	f.t.Helper()
	var tok *apitoken.Token
	var err error
	if acct == "" {
		tok, err = f.tokens.Issue(context.Background(), subject, scopes)
	} else {
		tok, err = f.tokens.IssueForAccount(context.Background(), subject, scopes, acct)
	}
	if err != nil {
		f.t.Fatalf("issue: %v", err)
	}
	return tok.PlainText, tok.ID
}

// attach mints a profile watch token and binds a live seat to it under the
// fixture's sitting captain.
func (f *watchFixture) attach(acct string, grants ...string) (string, watchseat.Seat) {
	f.t.Helper()
	subj, _ := watchseat.SubjectFor(watchTestRepo)
	bearer, tid := f.mintWatch(subj, acct, watchseat.Scopes()...)
	return bearer, f.bind(acct, tid, grants...)
}

func (f *watchFixture) bind(acct string, tid uuid.UUID, grants ...string) watchseat.Seat {
	f.t.Helper()
	p := watchseat.AttachParams{AccountID: acct, Repository: watchTestRepo, Grants: grants, TokenID: tid.String(),
		AttachedBy: watchTestCaptain, CaptainSubject: f.captain.Subject, CaptainSequence: f.captain.AssignedSequence,
		Unproven: true, ProofBasis: watchseat.ProofBasisInterimCaptainCredential}
	if watchseat.Holds(grants, watchseat.GrantHoldDispatch) {
		d := watchseat.DefaultDelayThresholdMinutes
		p.DelayThresholdMinutes = &d
	}
	if watchseat.Holds(grants, watchseat.GrantVerificationJobs) {
		c := 5.0
		p.SpendCapUSD = &c
	}
	seat, err := f.seats.Attach(context.Background(), p)
	if err != nil {
		f.t.Fatalf("attach: %v", err)
	}
	return seat
}

func (f *watchFixture) seedRun(repo, acct string) uuid.UUID {
	id := uuid.New()
	f.runs.mu.Lock()
	f.runs.runs[id] = &run.Run{ID: id, Repo: repo, WorkflowID: "feature_change", State: run.StateRunning, AccountID: acct,
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
	f.runs.mu.Unlock()
	return id
}

func (f *watchFixture) do(method, path, bearer, body string) *httptest.ResponseRecorder {
	f.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	w := httptest.NewRecorder()
	f.s.Handler().ServeHTTP(w, req)
	return w
}

// refusals returns the payloads of the watch_action_refused rows.
func (f *watchFixture) refusals() []map[string]any {
	var out []map[string]any
	for _, p := range f.aud.globalOf(auditWatchActionRefused) {
		var m map[string]any
		_ = json.Unmarshal(p.Payload, &m)
		out = append(out, m)
	}
	return out
}

func (f *watchFixture) seat(id string) watchseat.Seat {
	f.t.Helper()
	for _, s := range f.seats.Seats() {
		if s.ID == id {
			return s
		}
	}
	f.t.Fatalf("seat %s not stored", id)
	return watchseat.Seat{}
}

func (f *watchFixture) tokenRevoked(id string) bool {
	f.t.Helper()
	tok, err := f.tokens.GetByID(context.Background(), uuid.MustParse(id))
	if err != nil {
		f.t.Fatalf("token %s: %v", id, err)
	}
	return tok.RevokedAt != nil
}

// requireWatchRefusal asserts the status, the error code, and exactly ONE new
// watch_action_refused row carrying that code (since before rows).
func requireWatchRefusal(t *testing.T, f *watchFixture, before int, w *httptest.ResponseRecorder, status int, code string) map[string]any {
	t.Helper()
	if w.Code != status {
		t.Fatalf("status = %d, want %d: %s", w.Code, status, w.Body.String())
	}
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &env)
	if env.Error.Code != code {
		t.Fatalf("error code = %q, want %q: %s", env.Error.Code, code, w.Body.String())
	}
	rows := f.refusals()
	if len(rows) != before+1 {
		t.Fatalf("watch_action_refused rows = %d, want %d (one per refusal)", len(rows), before+1)
	}
	if rows[before]["code"] != code {
		t.Fatalf("refusal row code = %v, want %s (%v)", rows[before]["code"], code, rows[before])
	}
	return rows[before]
}

func TestWatchSeat_PositiveControls(t *testing.T) {
	f := newWatchFixture(t)
	acct := uuid.NewString()
	bearer, seat := f.attach(acct)
	runID := f.seedRun(watchTestRepo, acct)
	for _, path := range []string{"/v0/runs/" + runID.String(), "/v0/runs/" + runID.String() + "/stages", "/v0/runs/" + runID.String() + "/audit"} {
		if w := f.do(http.MethodGet, path, bearer, ""); w.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200: %s", path, w.Code, w.Body.String())
		}
	}
	if n := len(f.refusals()); n != 0 {
		t.Fatalf("positive controls wrote %d refusal rows", n)
	}
	// The identity carries the seat's account and the clamped profile, and the
	// seat rides the context.
	var got Identity
	var gotSeat watchseat.Seat
	h := f.s.bearerAuth(f.tokens, nil, nil)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got = IdentityFrom(r.Context())
		gotSeat, _ = watchSeatFrom(r.Context())
	}))
	req := httptest.NewRequest(http.MethodGet, "/v0/runs/"+runID.String(), nil)
	req.Header.Set("Authorization", "Bearer "+bearer)
	h.ServeHTTP(httptest.NewRecorder(), req)
	if got.AccountID != acct || gotSeat.ID != seat.ID || strings.Join(got.Scopes, ",") != "read:runs,read:audit,write:messages,write:runs" {
		t.Fatalf("identity = %+v seat = %s, want account %s seat %s", got, gotSeat.ID, acct, seat.ID)
	}
}

// watchSeatStub overrides GetByToken to return a constructed seat, so a test
// can isolate a check the partitioned memory lookup would otherwise mask.
type watchSeatStub struct {
	watchseat.Repository
	seat watchseat.Seat
}

func (s watchSeatStub) GetByToken(context.Context, string, string) (watchseat.Seat, error) {
	return s.seat, nil
}

func TestWatchSeat_IdentityRefusals(t *testing.T) {
	subj, _ := watchseat.SubjectFor(watchTestRepo)

	t.Run("malformed subject", func(t *testing.T) {
		f := newWatchFixture(t)
		bearer, _ := f.mintWatch("watch/owner", "", watchseat.Scopes()...)
		requireWatchRefusal(t, f, 0, f.do(http.MethodGet, "/v0/runs/"+uuid.NewString(), bearer, ""), http.StatusUnauthorized, "watch_seat_invalid")
	})
	t.Run("subject names another repository than the seat", func(t *testing.T) {
		f := newWatchFixture(t)
		bearer, tid := f.mintWatch("watch/other/repo", "", watchseat.Scopes()...)
		f.bind("", tid)
		row := requireWatchRefusal(t, f, 0, f.do(http.MethodGet, "/v0/runs/"+uuid.NewString(), bearer, ""), http.StatusUnauthorized, "watch_seat_invalid")
		if row["seat_id"] == nil {
			t.Fatalf("row lacks the seat: %v", row)
		}
	})
	t.Run("token account differs from the seat's", func(t *testing.T) {
		f := newWatchFixture(t)
		bearer, tid := f.mintWatch(subj, uuid.NewString(), watchseat.Scopes()...)
		seat := watchseat.Seat{ID: uuid.NewString(), AccountID: uuid.NewString(), Repository: watchTestRepo, Generation: 1,
			TokenID: tid.String(), CaptainSubject: watchTestCaptain, CaptainSequence: 7}
		f.build(Config{WatchSeatRepo: watchSeatStub{Repository: f.seats, seat: seat}})
		requireWatchRefusal(t, f, 0, f.do(http.MethodGet, "/v0/runs/"+uuid.NewString(), bearer, ""), http.StatusUnauthorized, "watch_seat_invalid")
	})
	t.Run("overscoped", func(t *testing.T) {
		f := newWatchFixture(t)
		bearer, tid := f.mintWatch(subj, "", "read:runs", "read:audit", "write:approvals")
		f.bind("", tid)
		runID := f.seedRun(watchTestRepo, "")
		w := f.do(http.MethodGet, "/v0/runs/"+runID.String(), bearer, "")
		requireWatchRefusal(t, f, 0, w, http.StatusUnauthorized, "watch_seat_overscoped")
		// The message names the profile watchseat.Scopes() derives, never a
		// stale literal.
		if want := "(read:runs, read:audit, write:messages, write:runs)"; !strings.Contains(w.Body.String(), want) {
			t.Fatalf("overscoped message = %s, want the profile %s", w.Body.String(), want)
		}
	})
	t.Run("not attached", func(t *testing.T) {
		f := newWatchFixture(t)
		bearer, _ := f.mintWatch(subj, "", watchseat.Scopes()...)
		runID := f.seedRun(watchTestRepo, "")
		requireWatchRefusal(t, f, 0, f.do(http.MethodGet, "/v0/runs/"+runID.String(), bearer, ""), http.StatusUnauthorized, "watch_seat_not_attached")
	})
	t.Run("retired", func(t *testing.T) {
		f := newWatchFixture(t)
		bearer, seat := f.attach("")
		if _, err := f.seats.Retire(context.Background(), "", seat.ID, watchseat.RetireParams{Reason: watchseat.ReasonRetiredByHuman, By: "github:octo"}); err != nil {
			t.Fatal(err)
		}
		runID := f.seedRun(watchTestRepo, "")
		requireWatchRefusal(t, f, 0, f.do(http.MethodGet, "/v0/runs/"+runID.String(), bearer, ""), http.StatusUnauthorized, "watch_seat_retired")
	})
	t.Run("unconfigured", func(t *testing.T) {
		f := newWatchFixture(t)
		bearer, _ := f.attach("")
		f.s.cfg.WatchSeatRepo = nil
		row := requireWatchRefusal(t, f, 0, f.do(http.MethodGet, "/v0/runs/"+uuid.NewString(), bearer, ""), http.StatusServiceUnavailable, "watch_seat_unverifiable")
		if row["seat_subject"] != subj {
			t.Fatalf("row = %v", row)
		}
	})
	t.Run("seat read error revokes nothing", func(t *testing.T) {
		f := newWatchFixture(t)
		bearer, seat := f.attach("")
		f.seats.GetByTokenErr = errors.New("db down")
		requireWatchRefusal(t, f, 0, f.do(http.MethodGet, "/v0/runs/"+uuid.NewString(), bearer, ""), http.StatusServiceUnavailable, "watch_seat_unverifiable")
		if f.tokenRevoked(seat.TokenID) {
			t.Fatal("a seat read error revoked the token")
		}
	})
	t.Run("captain unreadable", func(t *testing.T) {
		f := newWatchFixture(t)
		bearer, seat := f.attach("")
		f.capErr = errors.New("captain chain down")
		requireWatchRefusal(t, f, 0, f.do(http.MethodGet, "/v0/runs/"+uuid.NewString(), bearer, ""), http.StatusServiceUnavailable, "watch_seat_unverifiable")
		if !f.seat(seat.ID).Live() || f.tokenRevoked(seat.TokenID) {
			t.Fatal("an unreadable captain record retired the seat")
		}
	})
}

// A captain change the eager hook missed retires the seat lazily: the store
// row, the token's RevokedAt and the watch_seat_retired row are READ after the
// call.
func TestWatchSeat_LazyCaptainChangeRetires(t *testing.T) {
	for name, mutate := range map[string]func(f *watchFixture){
		"vacant":   func(f *watchFixture) { f.captain = nil },
		"reseated": func(f *watchFixture) { f.captain = &captain.Record{Subject: watchTestCaptain, AssignedSequence: 8} },
		"other":    func(f *watchFixture) { f.captain = &captain.Record{Subject: "github:other", AssignedSequence: 7} },
	} {
		t.Run(name, func(t *testing.T) {
			f := newWatchFixture(t)
			acct := uuid.NewString()
			bearer, seat := f.attach(acct)
			runID := f.seedRun(watchTestRepo, acct)
			mutate(f)
			requireWatchRefusal(t, f, 0, f.do(http.MethodGet, "/v0/runs/"+runID.String(), bearer, ""), http.StatusUnauthorized, "watch_seat_retired")
			got := f.seat(seat.ID)
			if got.Live() || got.RetiredReason != watchseat.ReasonCaptainChanged {
				t.Fatalf("seat = live %v reason %q, want retired captain_changed", got.Live(), got.RetiredReason)
			}
			if !f.tokenRevoked(seat.TokenID) {
				t.Fatal("the seat's token is still live")
			}
			rows := f.aud.globalOf(auditWatchSeatRetired)
			if len(rows) != 1 {
				t.Fatalf("watch_seat_retired rows = %d, want 1", len(rows))
			}
			var p map[string]any
			_ = json.Unmarshal(rows[0].Payload, &p)
			if p["reason"] != watchseat.ReasonCaptainChanged || p["token_revoked"] != true || p["token_id"] != seat.TokenID {
				t.Fatalf("retired payload = %v", p)
			}
			if rows[0].AccountID == nil || rows[0].AccountID.String() != acct {
				t.Fatalf("retired row account = %v, want %s", rows[0].AccountID, acct)
			}
		})
	}
}

// C3: every retirement revokes exactly the retired row's token_id. Same
// repository string in two account partitions and the untenanted partition;
// generation N+1's token survives generation N's retirement.
func TestWatchSeat_RetireRevokesOnlyOwnToken(t *testing.T) {
	f := newWatchFixture(t)
	acctA, acctB := uuid.NewString(), uuid.NewString()
	_, seatA := f.attach(acctA)
	_, seatB := f.attach(acctB)
	_, seatU := f.attach("")
	out := f.s.retireWatchSeat(context.Background(), seatA, watchseat.ReasonRetiredByHuman, "github:octo", "done", nil)
	if !out.Retired || !out.TokenRevoked {
		t.Fatalf("outcome = %+v", out)
	}
	if !f.tokenRevoked(seatA.TokenID) || f.tokenRevoked(seatB.TokenID) || f.tokenRevoked(seatU.TokenID) {
		t.Fatalf("revoked A=%v B=%v U=%v, want only A", f.tokenRevoked(seatA.TokenID), f.tokenRevoked(seatB.TokenID), f.tokenRevoked(seatU.TokenID))
	}
	_, seatA2 := f.attach(acctA)
	if seatA2.Generation != 2 {
		t.Fatalf("re-attach generation = %d", seatA2.Generation)
	}
	// Retiring generation 1 again (already retired) never touches generation 2.
	again := f.s.retireWatchSeat(context.Background(), seatA, watchseat.ReasonRetiredByHuman, "github:octo", "", nil)
	if !again.AlreadyRetired || f.tokenRevoked(seatA2.TokenID) {
		t.Fatalf("re-retire gen 1: %+v; gen 2 revoked = %v", again, f.tokenRevoked(seatA2.TokenID))
	}
	if n := len(f.aud.globalOf(auditWatchSeatRetired)); n != 1 {
		t.Fatalf("watch_seat_retired rows = %d, want 1 (the already-retired call appends none)", n)
	}
}

// A revoke failure is stated, not hidden.
func TestWatchSeat_RetireStatesRevokeFailure(t *testing.T) {
	f := newWatchFixture(t)
	_, seat := f.attach("")
	f.tokens.revokeErr = errors.New("revoke down")
	out := f.s.retireWatchSeat(context.Background(), seat, watchseat.ReasonRetiredByHuman, "github:octo", "", nil)
	if !out.Retired || out.TokenRevoked || out.RevokeErr == nil {
		t.Fatalf("outcome = %+v", out)
	}
	var p map[string]any
	_ = json.Unmarshal(f.aud.globalOf(auditWatchSeatRetired)[0].Payload, &p)
	if p["token_revoked"] != false {
		t.Fatalf("payload = %v, want token_revoked false", p)
	}
}

// A watch subject produced by any branch other than the api-token store (no
// resolved seat) resets to anonymous.
func TestWatchSeat_NonTokenStoreSubjectResetsToAnonymous(t *testing.T) {
	f := newWatchFixture(t)
	req := httptest.NewRequest(http.MethodGet, "/v0/runs/"+uuid.NewString(), nil)
	id, ok := f.s.fenceWatchSeat(httptest.NewRecorder(), req, Identity{Subject: "watch/" + watchTestRepo, Scopes: watchseat.Scopes()}, nil)
	if !ok || id.Subject != "anonymous" || len(id.Scopes) != 0 {
		t.Fatalf("identity = %+v ok=%v, want anonymous", id, ok)
	}
	human := Identity{Subject: "github:octo", Scopes: []string{"write:runs"}}
	if got, ok := f.s.fenceWatchSeat(httptest.NewRecorder(), req, human, nil); !ok || got.Subject != human.Subject {
		t.Fatalf("a non-watch identity was touched: %+v", got)
	}
}

// watchWithheldRoute is one REST request a watch seat must never reach.
type watchWithheldRoute struct {
	name, method, path, body string
}

func watchWithheldRoutes(runID, stageID uuid.UUID) []watchWithheldRoute {
	r, st := runID.String(), stageID.String()
	return []watchWithheldRoute{
		{"approve", "POST", "/v0/stages/" + st + "/approvals", `{"decision":"approve"}`},
		{"reject", "POST", "/v0/stages/" + st + "/approvals", `{"decision":"reject","reason":"no"}`},
		{"merge", "POST", "/v0/runs/" + r + "/merge", `{}`},
		{"waive", "POST", "/v0/concerns/" + uuid.NewString() + "/waive", `{"reason":"x"}`},
		{"amendment decision", "POST", "/v0/runs/" + r + "/scope-amendments/" + uuid.NewString() + "/decision", `{"decision":"approved"}`},
		{"start", "POST", "/v0/runs", `{"repo":"kuhlman-labs/fishhawk"}`},
		{"cancel", "POST", "/v0/runs/" + r + "/cancel", ``},
		{"retry", "POST", "/v0/stages/" + st + "/retry", ``},
		{"reap", "POST", "/v0/runs/" + r + "/stages/" + st + "/reap-failure", `{}`},
		{"dispatch", "POST", "/v0/runs/" + r + "/stages/" + st + "/dispatch", `{}`},
		{"host-dispatch marker", "POST", "/v0/runs/" + r + "/stages/" + st + "/host-dispatch", `{}`},
		{"file an issue", "POST", "/v0/work-items", `{"title":"x"}`},
		{"mint a token", "POST", "/v0/tokens", `{"scopes":["read:runs"]}`},
		// The crew-message lane is live for send, list and read-one only
		// (E116.4 / #5713); its three decision verbs stay withheld.
		{"crew respond", "POST", "/v0/crew-messages/1/respond", `{"response":"x"}`},
		{"crew escalation decision", "POST", "/v0/crew-messages/1/escalation-decision", `{"decision":"approve"}`},
		{"crew convert to concern", "POST", "/v0/crew-messages/1/convert-to-concern", `{}`},
		// Read-only routes the read:runs profile satisfies but the list omits:
		// the counterfactual vehicle for the allow-list (without the fence
		// they answer 200).
		{"list tokens", "GET", "/v0/tokens", ``},
		{"list runs", "GET", "/v0/runs", ``},
	}
}

// watchCLIRoutes are the exact REST requests the CLI's write commands send
// (method + path + body shape copied from cli/internal/httpclient and
// cli/cmd/fishhawk), plus the reads outside the allow-list it dials. The CLI
// module cannot import the backend server, so this arm drives its request
// shapes through the real handler with a watch bearer.
func watchCLIRoutes(runID, stageID uuid.UUID) []watchWithheldRoute {
	r, st := runID.String(), stageID.String()
	return []watchWithheldRoute{
		{"cli run start", "POST", "/v0/runs", `{"repo":"kuhlman-labs/fishhawk","issue_number":1,"workflow_id":"feature_change"}`},
		{"cli run cancel", "POST", "/v0/runs/" + r + "/cancel", ``},
		{"cli plan approve", "POST", "/v0/stages/" + st + "/approvals", `{"decision":"approve"}`},
		{"cli plan reject", "POST", "/v0/stages/" + st + "/approvals", `{"decision":"reject","reason":"replan"}`},
		{"cli plan revise", "POST", "/v0/stages/" + st + "/revise", `{"reason":"x"}`},
		{"cli stage retry", "POST", "/v0/stages/" + st + "/retry", ``},
		{"cli pr open", "POST", "/v0/runs/" + r + "/pull-request?stage_id=" + st, `{}`},
		{"cli scope amendment", "POST", "/v0/runs/" + r + "/scope-amendments", `{"paths":[{"path":"a.go","operation":"modify"}],"reason":"x"}`},
		{"cli deploy rollback", "POST", "/v0/runs/" + r + "/deployment/rollback", ``},
		{"cli release notes", "POST", "/v0/releases/notes", `{}`},
		{"cli release cut", "POST", "/v0/releases/cut", `{}`},
		{"cli release publish", "POST", "/v0/releases/publish", `{}`},
		{"cli campaign start", "POST", "/v0/campaigns", `{}`},
		{"cli campaign resume", "POST", "/v0/campaigns/" + uuid.NewString() + "/resume", ``},
		{"cli file-issue", "POST", "/v0/work-items", `{"title":"x","body":"y"}`},
		{"cli status comment", "POST", "/v0/runs/" + r + "/status-comment", `{}`},
		{"cli report-issue", "POST", "/v0/runs/" + r + "/product-reports", `{}`},
		{"cli token mint", "POST", "/v0/tokens", `{"scopes":["read:runs"]}`},
		{"cli run list", "GET", "/v0/runs", ``},
		{"cli stage get", "GET", "/v0/stages/" + st, ``},
		{"cli stage detail", "GET", "/v0/runs/" + r + "/stages/" + st, ``},
		{"cli artifacts", "GET", "/v0/stages/" + st + "/artifacts", ``},
		{"cli audit export", "GET", "/v0/audit/export", ``},
		{"cli diagnose", "GET", "/v0/runs/" + r + "/diagnostics", ``},
	}
}

func TestWatchSeat_WithheldRoutesForbidden(t *testing.T) {
	for arm, routes := range map[string]func(uuid.UUID, uuid.UUID) []watchWithheldRoute{"rest": watchWithheldRoutes, "cli": watchCLIRoutes} {
		t.Run(arm, func(t *testing.T) {
			f := newWatchFixture(t)
			bearer, _ := f.attach("", watchseat.GrantNames()...)
			runID := f.seedRun(watchTestRepo, "")
			tokensBefore := len(f.tokens.rows)
			for _, rt := range routes(runID, uuid.New()) {
				before := len(f.refusals())
				w := f.do(rt.method, rt.path, bearer, rt.body)
				row := requireWatchRefusal(t, f, before, w, http.StatusForbidden, "watch_route_forbidden")
				if row["method"] != rt.method || row["repository"] != watchTestRepo {
					t.Fatalf("%s: row = %v", rt.name, row)
				}
			}
			// No handler ran: no run created or transitioned, no token minted,
			// nothing appended to a run chain.
			if f.runs.lastCreateRunParams.Repo != "" || len(f.runs.runs) != 1 || f.runs.runs[runID].State != run.StateRunning {
				t.Fatal("a withheld run handler ran")
			}
			if len(f.tokens.rows) != tokensBefore || len(f.aud.chained) != 0 {
				t.Fatalf("a withheld handler wrote: tokens %d→%d, chained %d", tokensBefore, len(f.tokens.rows), len(f.aud.chained))
			}
		})
	}
}

func TestWatchSeat_GrantAndPendingFence(t *testing.T) {
	f := newWatchFixture(t)
	runID := f.seedRun(watchTestRepo, "")
	path := "/v0/runs/" + runID.String() + "/dispatch-hold"

	stop, _ := f.attach("", watchseat.GrantAllStop)
	row := requireWatchRefusal(t, f, 0, f.do(http.MethodPost, path, stop, `{}`), http.StatusForbidden, "watch_grant_not_held")
	if row["grant"] != watchseat.GrantHoldDispatch {
		t.Fatalf("row = %v", row)
	}

	// A held grant on a still-pending entry: the verification_jobs verb
	// stays withheld after hold_dispatch (#5714) and promotion (#6019)
	// flipped live.
	g := newWatchFixture(t)
	jobs, _ := g.attach("", watchseat.GrantVerificationJobs)
	row = requireWatchRefusal(t, g, 0, g.do(http.MethodPost, "/v0/specialist-jobs", jobs, `{}`), http.StatusForbidden, "watch_verb_unavailable")
	if row["grant"] != watchseat.GrantVerificationJobs {
		t.Fatalf("row = %v", row)
	}
}

// TestWatchSeat_PromotionRoutesLive (#6019, F2): a seat holding promotion
// passes the fence on both promote routes and reaches each handler (here the
// handler's own unconfigured-store answer, never watch_verb_unavailable and
// with no refusal row); a seat without the grant is refused
// watch_grant_not_held by the fence with one row naming the grant.
// Counterfactual: leaving either route StatusPending answers
// watch_verb_unavailable.
func TestWatchSeat_PromotionRoutesLive(t *testing.T) {
	f := newWatchFixture(t)
	runID := f.seedRun(watchTestRepo, "")
	routes := []struct{ path, handlerCode string }{
		{"/v0/runs/" + runID.String() + "/merge-queue/promote", mqPromoteCodeUnconfigured},
		{"/v0/stages/" + uuid.NewString() + "/concurrency/promote", promoteCodeUnconfigured},
	}
	promote, _ := f.attach("", watchseat.GrantPromotion)
	for _, rt := range routes {
		w := f.do(http.MethodPost, rt.path, promote, `{"reason":"watch promotes"}`)
		var env struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &env)
		if env.Error.Code != rt.handlerCode || w.Code != http.StatusServiceUnavailable {
			t.Fatalf("POST %s with promotion = %d %s; want the handler's 503 %s (the fence admitted it)", rt.path, w.Code, w.Body.String(), rt.handlerCode)
		}
	}
	if n := len(f.refusals()); n != 0 {
		t.Fatalf("an admitted promote wrote %d refusal rows", n)
	}
	g := newWatchFixture(t)
	hold, _ := g.attach("", watchseat.GrantHoldDispatch)
	for i, rt := range routes {
		row := requireWatchRefusal(t, g, i, g.do(http.MethodPost, rt.path, hold, `{"reason":"watch promotes"}`), http.StatusForbidden, "watch_grant_not_held")
		if row["grant"] != watchseat.GrantPromotion {
			t.Fatalf("POST %s: row = %v, want grant promotion", rt.path, row)
		}
	}
}

// watchRegisteredWriteRoutes parses every non-GET route handlers.go
// registers ("METHOD /pattern" literals; every write route is one).
func watchRegisteredWriteRoutes(t *testing.T) []string {
	t.Helper()
	src, err := os.ReadFile("handlers.go")
	if err != nil {
		t.Fatalf("read handlers.go: %v", err)
	}
	re := regexp.MustCompile(`mux\.Handle(?:Func)?\("((?:POST|PUT|PATCH|DELETE) /[^"]*)"`)
	var out []string
	for _, m := range re.FindAllStringSubmatch(string(src), -1) {
		out = append(out, m[1])
	}
	if len(out) < 100 {
		t.Fatalf("parsed %d write routes from handlers.go; the registration shape changed", len(out))
	}
	return out
}

// TestWatchSeat_WriteRoutesFencedExceptWatchVerbs (Q8, #5714; #6019):
// write:runs is in the watch profile, so the route fence is the only thing
// between a watch bearer and every write:runs handler. Over the REGISTERED
// route table (handlers.go), a seat holding every grant and the full profile
// is admitted by the fence on exactly seven write routes: POST /mcp (the
// transport, fenced per tool), POST /v0/crew-messages (write:messages, bound
// by its handler) and the five write:runs watch verbs: POST
// /v0/runs/{run_id}/dispatch-hold, POST /v0/runs/{run_id}/merge-queue/promote
// POST /v0/stages/{stage_id}/concurrency/promote, POST /v0/all-stop/engage
// and POST /v0/all-stop/release (the last three handler-bound). Every other write route is refused 403 before its
// handler with one watch_action_refused row: watch_route_forbidden, or
// watch_verb_unavailable for a still-pending grant entry.
func TestWatchSeat_WriteRoutesFencedExceptWatchVerbs(t *testing.T) {
	f := newWatchFixture(t)
	acct := uuid.NewString()
	_, seat := f.attach(acct, watchseat.GrantNames()...)
	id := Identity{Subject: seat.Subject(), TokenID: seat.TokenID, AccountID: acct, Scopes: watchseat.Scopes()}
	runID := f.seedRun(watchTestRepo, acct)
	params := regexp.MustCompile(`\{[^}]+\}`)
	admitted := map[string]bool{}
	for _, route := range watchRegisteredWriteRoutes(t) {
		method, pattern, _ := strings.Cut(route, " ")
		path := params.ReplaceAllStringFunc(pattern, func(p string) string {
			if strings.HasSuffix(p, "...}") {
				return "a/b"
			}
			return runID.String()
		})
		before := len(f.refusals())
		w := httptest.NewRecorder()
		if _, ok := f.s.fenceWatchSeat(w, httptest.NewRequest(method, path, nil), id, &seat); ok {
			admitted[route] = true
			if n := len(f.refusals()); n != before {
				t.Fatalf("%s admitted but wrote %d refusal rows", route, n-before)
			}
			continue
		}
		var env struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &env)
		if w.Code != http.StatusForbidden || (env.Error.Code != "watch_route_forbidden" && env.Error.Code != "watch_verb_unavailable") {
			t.Errorf("%s: %d %s; want 403 watch_route_forbidden or watch_verb_unavailable", route, w.Code, w.Body.String())
		}
		if n := len(f.refusals()); n != before+1 {
			t.Errorf("%s: %d refusal rows, want one", route, n-before)
		}
	}
	want := map[string]bool{
		"POST /v0/all-stop/engage":                       true,
		"POST /v0/all-stop/release":                      true,
		"POST /mcp":                                      true,
		"POST /v0/crew-messages":                         true,
		"POST /v0/runs/{run_id}/dispatch-hold":           true,
		"POST /v0/runs/{run_id}/merge-queue/promote":     true,
		"POST /v0/stages/{stage_id}/concurrency/promote": true,
	}
	for route := range admitted {
		if !want[route] {
			t.Errorf("the fence admits %s for a watch bearer; the only write:runs routes a watch seat reaches are the dispatch hold, two promotions and two all-stop verbs", route)
		}
	}
	for route := range want {
		if !admitted[route] {
			t.Errorf("the fence refuses %s; want it admitted (positive control)", route)
		}
	}
}

func TestWatchSeat_RepositoryBinding(t *testing.T) {
	f := newWatchFixture(t)
	acct := uuid.NewString()
	bearer, _ := f.attach(acct)
	other := f.seedRun("kuhlman-labs/other", acct)
	w := f.do(http.MethodGet, "/v0/runs/"+other.String(), bearer, "")
	requireWatchRefusal(t, f, 0, w, http.StatusForbidden, "watch_repository_mismatch")
	if strings.Contains(w.Body.String(), "kuhlman-labs/other") {
		t.Fatal("the refusal leaked the other run's body")
	}
	foreign := f.seedRun(watchTestRepo, uuid.NewString())
	requireWatchRefusal(t, f, 1, f.do(http.MethodGet, "/v0/runs/"+foreign.String(), bearer, ""), http.StatusNotFound, "run_not_found")
	requireWatchRefusal(t, f, 2, f.do(http.MethodGet, "/v0/runs/"+uuid.NewString()+"/audit", bearer, ""), http.StatusNotFound, "run_not_found")
	requireWatchRefusal(t, f, 3, f.do(http.MethodGet, "/v0/runs/not-a-uuid", bearer, ""), http.StatusNotFound, "run_not_found")
	f.runs.getErr = errors.New("db down")
	requireWatchRefusal(t, f, 4, f.do(http.MethodGet, "/v0/runs/"+other.String(), bearer, ""), http.StatusServiceUnavailable, "watch_seat_unverifiable")
	f.runs.getErr = nil

	// repository_query binding on GET /v0/watch-seats.
	for i, q := range []string{"?repository=kuhlman-labs/other", "", "?repository=" + watchTestRepo + "&repository=kuhlman-labs/other"} {
		requireWatchRefusal(t, f, 5+i, f.do(http.MethodGet, "/v0/watch-seats"+q, bearer, ""), http.StatusForbidden, "watch_repository_mismatch")
	}
	// The matching query passes the fence (the route itself is slice 2's).
	before := len(f.refusals())
	if w := f.do(http.MethodGet, "/v0/watch-seats?repository="+watchTestRepo, bearer, ""); w.Code == http.StatusForbidden && strings.Contains(w.Body.String(), "watch_") {
		t.Fatalf("matching repository refused by the fence: %s", w.Body.String())
	}
	if len(f.refusals()) != before {
		t.Fatal("matching repository wrote a refusal row")
	}
}

// writeError's 403 hook records a handler-level 403 served to a watch
// identity once, and records nothing for a non-watch identity.
func TestWatchSeat_HandlerLevel403RecordedOnce(t *testing.T) {
	f := newWatchFixture(t)
	acct := uuid.NewString()
	_, seat := f.attach(acct)
	ctx := withWatchSeat(context.WithValue(context.Background(), ctxKeyIdentity,
		Identity{Subject: seat.Subject(), AccountID: acct, TokenID: seat.TokenID}), &seat)
	req := httptest.NewRequest(http.MethodGet, "/v0/runs/x/audit", nil).WithContext(ctx)
	f.s.writeError(httptest.NewRecorder(), req, http.StatusForbidden, "repo_forbidden", "no", map[string]any{"required_scope": "read:audit"})
	rows := f.refusals()
	if len(rows) != 1 || rows[0]["code"] != "repo_forbidden" || rows[0]["seat_id"] != seat.ID || rows[0]["required_scope"] != "read:audit" {
		t.Fatalf("rows = %v", rows)
	}
	human := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(context.WithValue(context.Background(), ctxKeyIdentity, Identity{Subject: "github:octo"}))
	f.s.writeError(httptest.NewRecorder(), human, http.StatusForbidden, "x", "no", nil)
	if n := len(f.refusals()); n != 1 {
		t.Fatalf("a non-watch 403 wrote a watch row (%d)", n)
	}
	if got := f.aud.globalOf(auditWatchActionRefused)[0]; got.ActorKind == nil || *got.ActorKind != audit.ActorAgent {
		t.Fatalf("refusal actor = %v, want agent", got.ActorKind)
	}
}

// C6 guard: a run-bound (mcp:run:) audit read omits watch_action_refused,
// watch_seat_attached and watch_seat_retired (its note is a human's free
// text); a watch read omits them and the cross-run scope-overlap rows; a
// human read keeps everything. Both audit list reads (reads.go) filter
// through withholdScopeOverlapFromRunBound.
func TestWatchSeat_RunBoundAuditReadWithholdsWatchRows(t *testing.T) {
	entries := []*audit.Entry{
		{ID: uuid.New(), Category: auditWatchActionRefused},
		{ID: uuid.New(), Category: "watch_seat_attached"},
		{ID: uuid.New(), Category: auditWatchSeatRetired},
		{ID: uuid.New(), Category: planScopeOverlapCategory},
		{ID: uuid.New(), Category: "stage_started"},
	}
	cats := func(es []*audit.Entry) string {
		var out []string
		for _, e := range es {
			out = append(out, e.Category)
		}
		return strings.Join(out, ",")
	}
	for _, subject := range []string{"mcp:run:" + uuid.NewString(), "watch/" + watchTestRepo} {
		if got := cats(withholdScopeOverlapFromRunBound(entries, subject)); got != "stage_started" {
			t.Errorf("%s read kept %q, want only stage_started", subject, got)
		}
	}
	if kept := withholdScopeOverlapFromRunBound(entries, "github:octo"); len(kept) != len(entries) {
		t.Fatalf("a human read kept %d of %d", len(kept), len(entries))
	}
}

// watchRunAuditFake serves a run feed holding a cross-run scope-overlap row.
type watchRunAuditFake struct {
	*foAuditFake
	entries []*audit.Entry
}

func (a watchRunAuditFake) ListForRun(context.Context, uuid.UUID) ([]*audit.Entry, error) {
	return a.entries, nil
}

// TestWatchSeat_QueryWideningRefused: the fence binds a live run read to the
// run, so the query values that widen it past the run (include= on the run
// read, chain=true on the audit feed) are refused watch_route_forbidden with
// one row naming the parameter, and the plain read passes. The watch's run
// audit read withholds the cross-run scope-overlap row end to end.
func TestWatchSeat_QueryWideningRefused(t *testing.T) {
	f := newWatchFixture(t)
	bearer, _ := f.attach("", watchseat.GrantAllStop)
	runID := f.seedRun(watchTestRepo, "")
	f.s.cfg.AuditRepo = watchRunAuditFake{f.aud, []*audit.Entry{
		{ID: uuid.New(), RunID: &runID, Sequence: 1, Category: "stage_started", Payload: []byte(`{}`)},
		{ID: uuid.New(), RunID: &runID, Sequence: 2, Category: planScopeOverlapCategory, Payload: []byte(`{}`)},
	}}
	r := "/v0/runs/" + runID.String()
	for i, tc := range []struct{ path, query string }{
		{r + "?include=campaign_link", "include"},
		{r + "?include=dispatch_budget", "include"},
		{r + "?include=", "include"},
		{r + "/audit?chain=true", "chain=true"},
		{r + "/audit?chain=false&chain=true", "chain=true"},
	} {
		row := requireWatchRefusal(t, f, i, f.do(http.MethodGet, tc.path, bearer, ""), http.StatusForbidden, "watch_route_forbidden")
		if row["query"] != tc.query || row["repository"] != watchTestRepo {
			t.Fatalf("%s: row = %v, want query %q", tc.path, row, tc.query)
		}
	}
	before := len(f.refusals())
	requireWatchStatus(t, f.do(http.MethodGet, r, bearer, ""), http.StatusOK, "")
	w := f.do(http.MethodGet, r+"/audit?chain=false", bearer, "")
	requireWatchStatus(t, w, http.StatusOK, "")
	if !strings.Contains(w.Body.String(), `"stage_started"`) || strings.Contains(w.Body.String(), planScopeOverlapCategory) {
		t.Fatalf("watch run audit read = %s, want stage_started without %s", w.Body.String(), planScopeOverlapCategory)
	}
	if len(f.refusals()) != before {
		t.Fatal("a plain run read wrote a refusal row")
	}
}

// TestFenceWatchSeat_CrewMessageRoutes drives fenceWatchSeat directly over
// the crew-message lane (E116.4 / #5713): the send and the read-one pass the
// fence to their handler-side bindings; the list passes only with exactly
// ?repository=<seat repository>, and another repository, none or two values
// are refused watch_repository_mismatch with one row each; the withheld
// decision verbs are refused watch_route_forbidden.
func TestFenceWatchSeat_CrewMessageRoutes(t *testing.T) {
	f := newWatchFixture(t)
	acct := uuid.NewString()
	_, seat := f.attach(acct)
	id := Identity{Subject: seat.Subject(), TokenID: seat.TokenID, AccountID: acct, Scopes: watchseat.Scopes()}
	fence := func(method, target string) (*httptest.ResponseRecorder, bool) {
		w := httptest.NewRecorder()
		_, ok := f.s.fenceWatchSeat(w, httptest.NewRequest(method, target, nil), id, &seat)
		return w, ok
	}
	for _, target := range []string{
		"POST /v0/crew-messages",
		"GET /v0/crew-messages?repository=" + watchTestRepo,
		"GET /v0/crew-messages/42",
	} {
		method, path, _ := strings.Cut(target, " ")
		if w, ok := fence(method, path); !ok {
			t.Fatalf("%s refused by the fence: %d %s", target, w.Code, w.Body.String())
		}
	}
	if n := len(f.refusals()); n != 0 {
		t.Fatalf("admitted crew routes wrote %d refusal rows", n)
	}
	for _, q := range []string{"?repository=other/repo", "", "?repository=" + watchTestRepo + "&repository=other/repo", "?run_id=" + uuid.NewString()} {
		before := len(f.refusals())
		w, ok := fence(http.MethodGet, "/v0/crew-messages"+q)
		if ok {
			t.Fatalf("GET /v0/crew-messages%s admitted; want watch_repository_mismatch", q)
		}
		requireWatchRefusal(t, f, before, w, http.StatusForbidden, "watch_repository_mismatch")
	}
	for _, path := range []string{"/v0/crew-messages/42/respond", "/v0/crew-messages/42/escalation-decision", "/v0/crew-messages/42/convert-to-concern"} {
		before := len(f.refusals())
		w, ok := fence(http.MethodPost, path)
		if ok {
			t.Fatalf("POST %s admitted; want watch_route_forbidden", path)
		}
		requireWatchRefusal(t, f, before, w, http.StatusForbidden, "watch_route_forbidden")
	}
}

// TestFenceWatchSeat_RepositoryPathBinding drives fenceWatchSeat directly over
// the watch's own D3 reads (#5845): both pass the fence when the path's
// owner/name is byte-exactly the seat's repository; another owner, another
// name or a case variant is refused 403 watch_repository_mismatch with
// exactly one watch_action_refused row each, on both routes. An escaped
// slash never matches a route (watch_route_forbidden), and include= is the
// fence's query widening (watch_route_forbidden).
func TestFenceWatchSeat_RepositoryPathBinding(t *testing.T) {
	f := newWatchFixture(t)
	acct := uuid.NewString()
	_, seat := f.attach(acct)
	id := Identity{Subject: seat.Subject(), TokenID: seat.TokenID, AccountID: acct, Scopes: watchseat.Scopes()}
	fence := func(target string) (*httptest.ResponseRecorder, bool) {
		w := httptest.NewRecorder()
		_, ok := f.s.fenceWatchSeat(w, httptest.NewRequest(http.MethodGet, target, nil), id, &seat)
		return w, ok
	}
	for _, target := range []string{
		"/v0/repos/" + watchTestRepo + "/watch-status",
		"/v0/repos/" + watchTestRepo + "/watch-events?cursor=x&limit=5",
	} {
		if w, ok := fence(target); !ok {
			t.Fatalf("GET %s refused by the fence: %d %s", target, w.Code, w.Body.String())
		}
	}
	if n := len(f.refusals()); n != 0 {
		t.Fatalf("the seat's own repository reads wrote %d refusal rows", n)
	}
	for _, suffix := range []string{"watch-status", "watch-events"} {
		for _, repo := range []string{"other-owner/fishhawk", "kuhlman-labs/other", "Kuhlman-Labs/fishhawk"} {
			target := "/v0/repos/" + repo + "/" + suffix
			before := len(f.refusals())
			w, ok := fence(target)
			if ok {
				t.Fatalf("GET %s admitted; want watch_repository_mismatch", target)
			}
			row := requireWatchRefusal(t, f, before, w, http.StatusForbidden, "watch_repository_mismatch")
			if row["method"] != http.MethodGet || row["path"] != target || row["repository"] != watchTestRepo {
				t.Fatalf("GET %s: row = %v", target, row)
			}
		}
		for _, target := range []string{
			"/v0/repos/kuhlman-labs%2Ffishhawk/x/" + suffix,
			"/v0/repos/" + watchTestRepo + "/" + suffix + "?include=x",
		} {
			before := len(f.refusals())
			w, ok := fence(target)
			if ok {
				t.Fatalf("GET %s admitted; want watch_route_forbidden", target)
			}
			requireWatchRefusal(t, f, before, w, http.StatusForbidden, "watch_route_forbidden")
		}
	}
}

// TestWatchSeat_PreProfileTokenReadsButCannotSend: a seat attached before
// E116.4 holds a read:runs + read:audit token. It is inside the widened
// profile, so it still authenticates and reads, but its crew-message send
// answers 403 insufficient_scope (one refusal row) until the captain retires
// the seat and attaches again.
func TestWatchSeat_PreProfileTokenReadsButCannotSend(t *testing.T) {
	f := newWatchFixture(t)
	subj, _ := watchseat.SubjectFor(watchTestRepo)
	bearer, tid := f.mintWatch(subj, "", watchseat.ScopeReadRuns, watchseat.ScopeReadAudit)
	f.bind("", tid)
	runID := f.seedRun(watchTestRepo, "")
	requireWatchStatus(t, f.do(http.MethodGet, "/v0/runs/"+runID.String(), bearer, ""), http.StatusOK, "")
	if n := len(f.refusals()); n != 0 {
		t.Fatalf("a pre-profile read wrote %d refusal rows", n)
	}
	db := &countingCrewDB{}
	f.s.cfg.CrewMailbox = crewmessage.NewMailbox(db, 0)
	body := `{"schema_version":"1","type":"notice","sender_role":"watch","recipient_role":"captain","anchor":{"repository":"` + watchTestRepo + `"},"payload":{"text":"x"}}`
	requireWatchRefusal(t, f, 0, f.do(http.MethodPost, "/v0/crew-messages", bearer, body), http.StatusForbidden, "insufficient_scope")
	if n := db.count(); n != 0 {
		t.Fatalf("a send without write:messages reached the mailbox (%d DB calls)", n)
	}
}

// A handler also checks the grant. Observe the boundary immediately after
// bearerAuth so that second check cannot mask an open route fence.
func TestWatchSeat_AllStopGrantAndRepository(t *testing.T) {
	for _, tc := range []struct {
		name, repo string
		granted    bool
	}{
		{"missing_grant", watchTestRepo, false},
		{"other_repository", "kuhlman-labs/other", true},
		{"nested_repository", "group/sub/project", true},
		{"own_repository", watchTestRepo, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWatchFixture(t)
			var grants []string
			if tc.granted {
				grants = []string{watchseat.GrantAllStop}
			}
			bearer, seat := f.attach("", grants...)
			// Give the seat an otherwise releasable target even at the
			// mismatched coordinate. No missing row can explain a refusal.
			fixture := newWatchAllStopFixture(t)
			f.s.cfg.AllStopStore = fixture.store
			now := time.Now().UTC()
			exp := now.Add(time.Hour)
			a, err := fixture.store.Apply(t.Context(), allstop.ApplyParams{Repo: tc.repo, Actor: seat.Subject(), ActorKind: audit.ActorAgent, Timestamp: now}, func(st allstop.State) (allstop.Event, error) {
				return allstop.Engage(st, allstop.EngageInput{Repo: tc.repo, Actor: seat.Subject(), ActorKind: string(audit.ActorAgent), Agent: true,
					Watch: &allstop.WatchOwner{SeatID: seat.ID, Generation: seat.Generation}, Reason: "seed", Now: now, ExpiresAt: &exp, WatchMaxExpiry: 24 * time.Hour})
			})
			if err != nil {
				t.Fatal(err)
			}
			entered := 0
			routes := f.s.routeHandler()
			h := f.s.bearerAuth(f.tokens, nil, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				entered++
				routes.ServeHTTP(w, r)
			}))
			for i, call := range []struct{ method, path, body string }{
				{"GET", "/v0/all-stop?repo=" + tc.repo, ""},
				{"POST", "/v0/all-stop/engage", watchEngageBody(tc.repo, &exp)},
				{"POST", "/v0/all-stop/release", releaseBody(tc.repo, a.Event.StopID)},
			} {
				req := httptest.NewRequest(call.method, call.path, strings.NewReader(call.body))
				req.Header.Set("Authorization", "Bearer "+bearer)
				req.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				h.ServeHTTP(w, req)
				drainWatchAllStop(f.s)
				switch {
				case !tc.granted:
					row := requireWatchRefusal(t, f, i, w, 403, "watch_grant_not_held")
					if entered != 0 || row["grant"] != "all_stop" {
						t.Fatalf("%s handler entries=%d, refusal=%v", call.path, entered, row)
					}
				case tc.repo != seat.Repository:
					requireWatchRefusal(t, f, i, w, 403, "watch_repository_mismatch")
				default:
					if w.Code != 200 || entered != i+1 || len(f.refusals()) != 0 {
						t.Fatalf("%s: %d %s", call.path, w.Code, w.Body)
					}
				}
			}
			if !tc.granted || tc.repo != seat.Repository {
				if len(fixture.store.entries) != 1 || fixture.audienceCalls != 0 || fixture.store.admissionReads != 0 {
					t.Fatalf("refused request reached store: acts=%d scans=%d reads=%d", len(fixture.store.entries), fixture.audienceCalls, fixture.store.admissionReads)
				}
			} else if len(fixture.store.entries) != 3 || fixture.audienceCalls != 2 {
				t.Fatal("granted writes did not commit")
			}
		})
	}
}
