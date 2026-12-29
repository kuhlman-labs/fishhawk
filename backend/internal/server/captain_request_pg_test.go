package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/auth"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captain"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captainrequest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/firstofficer"
	"github.com/kuhlman-labs/fishhawk/backend/internal/hostdispatcher"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// These tests drive the REAL captain-request handlers over pgtest: the
// production captainrequest.Desk, audit chain, captain_requests projection
// and captain record. Most inject the caller identity into the request
// context (the shape bearerAuth / the session middleware leave behind) and
// call the handler directly. TestCaptainRequestRoutes_HandlerChain drives
// s.Handler() instead, with a real session, CSRF, minted bearers and the
// watch-seat and host-dispatcher fences, so the mux patterns and the
// middleware are exercised too.

const (
	crRepo   = "acme/app"
	crHidden = "acme/hidden"
)

var crAllScopes = []string{"read:audit", "write:stages", "write:approvals"}

type crPG struct {
	pool    *pgxpool.Pool
	audit   audit.Repository
	desk    *captainrequest.Desk
	srv     *Server
	account uuid.UUID
}

// newCRPG builds the fixture. limits zero selects the defaults. vis nil is
// the MIRROR-LESS posture: requestRepoFilter is nil for every caller. Each
// opt edits the Config, over the fixture's pool, before New.
func newCRPG(t *testing.T, limits captainrequest.Limits, vis RepoVisibility, opts ...func(*Config, *pgxpool.Pool)) *crPG {
	t.Helper()
	return newCRPGWithNow(t, limits, vis, nil, opts...)
}

func newCRPGWithNow(t *testing.T, limits captainrequest.Limits, vis RepoVisibility, now func() time.Time, opts ...func(*Config, *pgxpool.Pool)) *crPG {
	t.Helper()
	pool := pgtest.NewPool(t)
	ar := audit.NewPostgresRepository(pool)
	desk := captainrequest.NewDesk(pool, captainrequest.Options{Limits: limits, Now: now})
	acct := uuid.New()
	if _, err := pool.Exec(context.Background(), `INSERT INTO accounts (id, account_key) VALUES ($1, $2)`, acct, "acct-"+acct.String()[:8]); err != nil {
		t.Fatalf("seed account: %v", err)
	}
	cfg := Config{
		Addr: "127.0.0.1:0", RunRepo: run.NewPostgresRepository(pool), AuditRepo: ar,
		CaptainStore: captain.NewStore(pool), CaptainRequestDesk: desk,
	}
	if vis != nil {
		cfg.RepoVisibility = vis
	}
	for _, o := range opts {
		o(&cfg, pool)
	}
	return &crPG{pool: pool, audit: ar, desk: desk, srv: New(cfg), account: acct}
}

func (f *crPG) newAccount(t *testing.T) uuid.UUID {
	t.Helper()
	a := uuid.New()
	if _, err := f.pool.Exec(context.Background(), `INSERT INTO accounts (id, account_key) VALUES ($1, $2)`, a, "acct-"+a.String()[:8]); err != nil {
		t.Fatalf("seed account: %v", err)
	}
	return a
}

// Identities, all in f.account unless built otherwise.
func (f *crPG) bearer(subject string, scopes ...string) Identity {
	return Identity{Subject: subject, TokenID: "tok-" + subject, AuthMethod: "static", Scopes: scopes, AccountID: f.account.String()}
}

func (f *crPG) session(subject string) Identity {
	return Identity{Subject: subject, SessionID: "sess-" + subject, AccountID: f.account.String()}
}

func (f *crPG) alice() Identity { return f.bearer("github:alice", crAllScopes...) }

// handler returns the route's handler by name.
func (f *crPG) handler(route string) http.HandlerFunc {
	switch route {
	case "raise":
		return f.srv.handleRaiseCaptainRequest
	case "list":
		return f.srv.handleListCaptainRequests
	case "read":
		return f.srv.handleGetCaptainRequest
	case "answer":
		return f.srv.handleAnswerCaptainRequest
	case "withdraw":
		return f.srv.handleWithdrawCaptainRequest
	case "dismiss":
		return f.srv.handleDismissCaptainRequest
	}
	panic(route)
}

var crMethod = map[string]string{"raise": "POST", "list": "GET", "read": "GET", "answer": "POST", "withdraw": "POST", "dismiss": "POST"}

// do calls route as who. idStr is the {id} path value ("" for raise / list);
// query is appended to the target.
func (f *crPG) do(t *testing.T, route, idStr, query, body string, who Identity, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	target := "/v0/captain-requests"
	if idStr != "" {
		target += "/" + idStr
		if route != "read" {
			target += "/" + route
		}
	}
	if query != "" {
		target += "?" + query
	}
	req := httptest.NewRequest(crMethod[route], target, strings.NewReader(body))
	if idStr != "" {
		req.SetPathValue("id", idStr)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	if who.Subject != "" {
		req = withIdentity(req, who)
	}
	w := httptest.NewRecorder()
	f.handler(route)(w, req)
	return w
}

func crDecision(repo, question string) string {
	return `{"kind":"decision","repository":"` + repo + `","question":"` + question +
		`","options":[{"label":"Ship it","recommended":true},{"label":"Hold"}]}`
}

// raise raises a decision as who and returns its ID.
func (f *crPG) raise(t *testing.T, who Identity, repo, question string) string {
	t.Helper()
	w := f.do(t, "raise", "", "", crDecision(repo, question), who, nil)
	if w.Code != http.StatusCreated {
		t.Fatalf("raise = %d %s", w.Code, w.Body.String())
	}
	return crRequestID(t, w.Body.Bytes())
}

// crRequestID reads the id from either response shape.
func crRequestID(t *testing.T, body []byte) string {
	t.Helper()
	var v struct {
		SentSequence *int64 `json:"sent_sequence"`
		ID           string `json:"id"`
		Request      struct {
			ID string `json:"id"`
		} `json:"request"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatalf("decode: %v (%s)", err, body)
	}
	if v.SentSequence != nil || (v.ID == "") == (v.Request.ID == "") {
		t.Fatalf("expected one request variant, got %s", body)
	}
	if v.ID != "" {
		return v.ID
	}
	return v.Request.ID
}

func crCode(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var env errorEnvelope
	_ = json.Unmarshal(w.Body.Bytes(), &env)
	return env.Error.Code
}

func (f *crPG) total(t *testing.T) int {
	t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM audit_entries`).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	return n
}

func (f *crPG) count(t *testing.T, category string) int {
	t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM audit_entries WHERE category = $1`, category).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	return n
}

// chainState reads the request from the CHAIN (Desk.Get folds the chain).
func (f *crPG) chainState(t *testing.T, repo, idStr string) captainrequest.State {
	t.Helper()
	id, err := captainrequest.ParseID(idStr)
	if err != nil {
		t.Fatalf("parse id: %v", err)
	}
	r, err := f.desk.Get(context.Background(), &f.account, repo, id)
	if err != nil {
		t.Fatalf("desk get: %v", err)
	}
	return r.State
}

type crRefusal struct{ kind, subject, refusedActor, code, verb string }

func (f *crPG) refusals(t *testing.T) []crRefusal {
	t.Helper()
	rows, err := f.pool.Query(context.Background(),
		`SELECT actor_kind, actor_subject, payload FROM audit_entries WHERE category = $1 ORDER BY sequence`, CategoryCaptainRequestRefused)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer rows.Close()
	var out []crRefusal
	for rows.Next() {
		var kind, subject *string
		var payload []byte
		if err := rows.Scan(&kind, &subject, &payload); err != nil {
			t.Fatalf("scan: %v", err)
		}
		var p map[string]string
		_ = json.Unmarshal(payload, &p)
		r := crRefusal{refusedActor: p["refused_actor"], code: p["code"], verb: p["verb"]}
		if kind != nil {
			r.kind = *kind
		}
		if subject != nil {
			r.subject = *subject
		}
		out = append(out, r)
	}
	return out
}

func (f *crPG) seatCaptain(t *testing.T, repo, subject string) {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"repo": repo, "subject": subject, "identity_verified": captain.IdentityVerified(subject)})
	kind := audit.ActorUser
	if _, err := f.audit.AppendGlobalChained(context.Background(), audit.GlobalChainAppendParams{
		Timestamp: time.Now().UTC(), Category: captain.CategoryAssigned, ActorKind: &kind, ActorSubject: &subject,
		Payload: raw, AccountID: &f.account,
	}); err != nil {
		t.Fatalf("seat captain: %v", err)
	}
}

var crAnswerBody = `{"choice":"A"}`
var crCloseBody = `{"reason":"moot","note":"no longer needed"}`

func crBodyFor(route, repo string) string {
	switch route {
	case "raise":
		return crDecision(repo, "Refused?")
	case "answer":
		return crAnswerBody
	case "withdraw", "dismiss":
		return crCloseBody
	}
	return ""
}

// (1) TestCaptainRequestRoutes_IdentityRefusedOnEveryRoute: every route x
// {run-bound, first-officer seat, watch seat, host dispatcher} is 403
// captain_request_identity_refused with the refused_actor, ONE committed
// captain_request_refused row with actor kind agent (approval condition D2)
// and the target still open. The run-bound identity holds every scope, so
// without the guard scope admits it.
func TestCaptainRequestRoutes_IdentityRefusedOnEveryRoute(t *testing.T) {
	f := newCRPG(t, captainrequest.Limits{}, nil)
	target := f.raise(t, f.alice(), crRepo, "Target?")
	idents := []struct {
		actor string
		who   Identity
	}{
		{refusedActorRunToken, f.bearer("mcp:run:"+uuid.NewString(), crAllScopes...)},
		{refusedActorFirstOfficerSeat, f.bearer(firstofficer.SubjectPrefix+"run/"+uuid.NewString(), crAllScopes...)},
		{refusedActorWatchSeat, f.bearer(watchseat.SubjectPrefix+crRepo, crAllScopes...)},
		{refusedActorHostDispatcher, f.bearer(hostdispatcher.SubjectPrefix+"host-1", crAllScopes...)},
	}
	routes := []string{"raise", "list", "read", "answer", "withdraw", "dismiss"}
	want := 0
	for _, id := range idents {
		for _, route := range routes {
			idStr, query := "", ""
			if route != "raise" && route != "list" {
				idStr, query = target, "repository="+crRepo
			}
			before := f.count(t, CategoryCaptainRequestRefused)
			w := f.do(t, route, idStr, query, crBodyFor(route, crRepo), id.who, nil)
			if w.Code != http.StatusForbidden || crCode(t, w) != codeCaptainRequestIdentityRefused {
				t.Fatalf("%s as %s = %d %s, want 403 %s", route, id.actor, w.Code, w.Body.String(), codeCaptainRequestIdentityRefused)
			}
			if !strings.Contains(w.Body.String(), `"refused_actor":"`+id.actor+`"`) {
				t.Errorf("%s as %s: body %s lacks refused_actor", route, id.actor, w.Body.String())
			}
			// Count only the refusal category: the seat and watch fences' own
			// 403 hook appends first_officer_action_refused asynchronously.
			if got := f.count(t, CategoryCaptainRequestRefused) - before; got != 1 {
				t.Errorf("%s as %s appended %d captain_request_refused rows, want exactly 1", route, id.actor, got)
			}
			if n := f.count(t, captainrequest.CategoryRaised); n != 1 {
				t.Errorf("%s as %s: raised entries = %d, want only the target", route, id.actor, n)
			}
			want++
			rows := f.refusals(t)
			last := rows[len(rows)-1]
			if last.kind != string(audit.ActorAgent) || last.subject != id.who.Subject || last.refusedActor != id.actor ||
				last.code != codeCaptainRequestIdentityRefused || last.verb != route {
				t.Errorf("%s as %s: refusal row = %+v, want actor_kind agent", route, id.actor, last)
			}
		}
	}
	if n := len(f.refusals(t)); n != want {
		t.Errorf("refusal rows = %d, want %d", n, want)
	}
	if st := f.chainState(t, crRepo, target); st != captainrequest.StateOpen {
		t.Errorf("target state = %s, want open", st)
	}
}

// (2) K5: an operator agent raises, lists, reads and withdraws its own request.
func TestCaptainRequestRoutes_OperatorAgentAdmission(t *testing.T) {
	f := newCRPG(t, captainrequest.Limits{}, nil)
	agent := f.bearer(operatorAgentSubject, crAllScopes...)
	id := f.raise(t, agent, crRepo, "Agent asks?")
	if w := f.do(t, "list", "", "", "", agent, nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"id":"`+id+`"`) {
		t.Errorf("agent list = %d %s", w.Code, w.Body.String())
	}
	if w := f.do(t, "read", id, "repository="+crRepo, "", agent, nil); w.Code != http.StatusOK {
		t.Errorf("agent read = %d %s", w.Code, w.Body.String())
	}
	if w := f.do(t, "withdraw", id, "repository="+crRepo, crCloseBody, agent, nil); w.Code != http.StatusOK {
		t.Errorf("agent withdraw = %d %s", w.Code, w.Body.String())
	}
	if st := f.chainState(t, crRepo, id); st != captainrequest.StateWithdrawn {
		t.Errorf("state = %s, want withdrawn", st)
	}
}

// (9) An operator agent holding write:approvals is refused on answer and
// dismiss with one agent-kind refusal row each; the CHAIN still shows open.
func TestCaptainRequestAnswer_AgentRefused(t *testing.T) {
	f := newCRPG(t, captainrequest.Limits{}, nil)
	id := f.raise(t, f.alice(), crRepo, "Human target?")
	agent := f.bearer(operatorAgentSubject, crAllScopes...)
	for _, route := range []string{"answer", "dismiss"} {
		w := f.do(t, route, id, "repository="+crRepo, crBodyFor(route, crRepo), agent, nil)
		if w.Code != http.StatusForbidden || crCode(t, w) != codeCaptainRequestRequiresHuman {
			t.Fatalf("agent %s = %d %s", route, w.Code, w.Body.String())
		}
	}
	rows := f.refusals(t)
	if len(rows) != 2 {
		t.Fatalf("refusal rows = %+v, want 2", rows)
	}
	for _, r := range rows {
		if r.kind != string(audit.ActorAgent) || r.refusedActor != refusedActorAgentToken || r.code != codeCaptainRequestRequiresHuman {
			t.Errorf("refusal row = %+v", r)
		}
	}
	if st := f.chainState(t, crRepo, id); st != captainrequest.StateOpen {
		t.Errorf("state = %s, want open", st)
	}
}

// (3) K4: an accountless session gets 403 account_unresolved on every
// mutation route with nothing appended. A cookie session bypasses the scope
// check and the repository is visible (mirror-less), so enforceAccount is
// the only rung that refuses it.
func TestCaptainRequestRoutes_AccountlessSessionRefused(t *testing.T) {
	f := newCRPG(t, captainrequest.Limits{}, nil)
	f.account = uuid.Nil
	untenanted := Identity{Subject: "github:alice", TokenID: "tok-a", AuthMethod: "static", Scopes: crAllScopes}
	id := f.raise(t, untenanted, crRepo, "Untenanted?")
	sess := Identity{Subject: "github:bob", SessionID: "sess-bob"}
	for _, route := range []string{"raise", "answer", "withdraw", "dismiss"} {
		idStr, query := "", ""
		if route != "raise" {
			idStr, query = id, "repository="+crRepo
		}
		before := f.total(t)
		w := f.do(t, route, idStr, query, crBodyFor(route, crRepo), sess, nil)
		if w.Code != http.StatusForbidden || crCode(t, w) != "account_unresolved" {
			t.Errorf("%s = %d %s, want 403 account_unresolved", route, w.Code, w.Body.String())
		}
		if d := f.total(t) - before; d != 0 {
			t.Errorf("%s appended %d entries, want 0", route, d)
		}
	}
}

// (4) raise outcomes.
func TestCaptainRequestRaise_Outcomes(t *testing.T) {
	f := newCRPG(t, captainrequest.Limits{Cap: 2}, nil)
	merged := captainrequest.DefaultLimits()
	merged.Cap = 2
	f.desk = captainrequest.NewDesk(f.pool, captainrequest.Options{Limits: merged})
	f.srv.cfg.CaptainRequestDesk = f.desk
	alice := f.alice()
	w := f.do(t, "raise", "", "", crDecision(crRepo, "First?"), alice, nil)
	if w.Code != http.StatusCreated {
		t.Fatalf("raise = %d %s", w.Code, w.Body.String())
	}
	if w := f.do(t, "raise", "", "", crDecision(crRepo, "First?"), alice, nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"collapsed":true`) {
		t.Errorf("re-raise = %d %s, want 200 collapsed", w.Code, w.Body.String())
	}
	// seat_label changes no outcome: a second distinct request is admitted.
	withLabel := `{"kind":"decision","repository":"acme/app","question":"Second?","seat_label":"Ops desk two","options":[{"label":"Ship it","recommended":true},{"label":"Hold"}]}`
	if w := f.do(t, "raise", "", "", withLabel, alice, nil); w.Code != http.StatusCreated {
		t.Errorf("seat_label raise = %d %s", w.Code, w.Body.String())
	}
	before := f.total(t)
	if w := f.do(t, "raise", "", "", crDecision(crRepo, "Third?"), alice, nil); w.Code != http.StatusConflict || crCode(t, w) != captainrequest.CodeCapReached {
		t.Errorf("third raise = %d %s, want 409 cap", w.Code, w.Body.String())
	}
	if w := f.do(t, "raise", "", "", crDecision(crRepo, "Scope?"), f.bearer("github:carol", "read:audit"), nil); w.Code != http.StatusForbidden || crCode(t, w) != "insufficient_scope" {
		t.Errorf("no write:stages = %d %s", w.Code, w.Body.String())
	}
	if w := f.do(t, "raise", "", "", crDecision(crRepo, "Anon?"), Identity{}, nil); w.Code != http.StatusUnauthorized {
		t.Errorf("anonymous = %d %s", w.Code, w.Body.String())
	}
	// References: another account's run, and another repository's run.
	other := f.newAccount(t)
	otherRun, otherRepoRun := uuid.New(), uuid.New()
	for _, seed := range []struct {
		id   uuid.UUID
		repo string
		acct uuid.UUID
	}{{otherRun, crRepo, other}, {otherRepoRun, "acme/other", f.account}} {
		if _, err := f.pool.Exec(context.Background(), `INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind, account_id)
			VALUES ($1, $2, 'feature_change', 'sha', 'cli', 'running', 'local', $3)`, seed.id, seed.repo, seed.acct); err != nil {
			t.Fatalf("seed run: %v", err)
		}
	}
	bob := f.bearer("github:bob", crAllScopes...)
	for name, ref := range map[string]uuid.UUID{"other account": otherRun, "other repository": otherRepoRun} {
		for _, field := range []string{
			`"blocks":[{"kind":"run","ref":"` + ref.String() + `"}]`,
			`"retire_when":[{"predicate":"run_terminal","ref":"` + ref.String() + `"}]`,
		} {
			body := `{"kind":"decision","repository":"acme/app","question":"Ref?","options":[{"label":"Ship it","recommended":true},{"label":"Hold"}],` + field + `}`
			before := f.total(t)
			w := f.do(t, "raise", "", "", body, bob, nil)
			if w.Code != http.StatusUnprocessableEntity || crCode(t, w) != captainrequest.CodeReferenceNotFound {
				t.Errorf("%s %s = %d %s, want 422 reference_not_found", name, field, w.Code, w.Body.String())
			}
			if f.total(t) != before {
				t.Errorf("%s: refused raise appended", name)
			}
		}
	}
	if f.count(t, captainrequest.CategoryRaised) != 2 || f.total(t) != before {
		t.Errorf("raised = %d, want 2", f.count(t, captainrequest.CategoryRaised))
	}
}

// (4) invisible repository on raise: a session whose mirror denies the
// repository (a SEPARATELY configured server, approval condition D9) is 403
// repo_forbidden with nothing appended.
func TestCaptainRequestRaise_InvisibleRepositoryForbidden(t *testing.T) {
	f := newCRPG(t, captainrequest.Limits{}, fakeErrOnRepoVisibility{allowed: crRepo})
	w := f.do(t, "raise", "", "", crDecision(crHidden, "Hidden?"), f.session("github:alice"), nil)
	if w.Code != http.StatusForbidden || crCode(t, w) != "repo_forbidden" || f.total(t) != 0 {
		t.Errorf("hidden raise = %d %s total %d", w.Code, w.Body.String(), f.total(t))
	}
}

// (5) uniform 404 on read, answer, withdraw and dismiss: unknown, malformed,
// other qualifier and another account's bearer, plus a session whose mirror
// excludes the repository on a SEPARATELY configured server (approval
// condition D9). Byte-identical bodies, nothing appended, still open.
func TestCaptainRequestIDRoutes_UniformNotFound(t *testing.T) {
	f := newCRPG(t, captainrequest.Limits{}, nil)
	id := f.raise(t, f.alice(), crRepo, "Uniform?")
	ref := f.do(t, "read", "D999", "repository="+crRepo, "", f.alice(), nil)
	if ref.Code != http.StatusNotFound {
		t.Fatalf("reference 404 = %d %s", ref.Code, ref.Body.String())
	}
	other := f.newAccount(t)
	bobB := Identity{Subject: "github:bob", TokenID: "tok-b", AuthMethod: "static", Scopes: crAllScopes, AccountID: other.String()}
	for _, route := range []string{"read", "answer", "withdraw", "dismiss"} {
		for name, c := range map[string]struct {
			id, query string
			who       Identity
		}{
			"unknown":         {"D999", "repository=" + crRepo, f.alice()},
			"malformed":       {"Dx", "repository=" + crRepo, f.alice()},
			"other qualifier": {id, "repository=acme/other", f.alice()},
			"account B":       {id, "repository=" + crRepo, bobB},
		} {
			before := f.total(t)
			w := f.do(t, route, c.id, c.query, crBodyFor(route, crRepo), c.who, nil)
			if w.Code != http.StatusNotFound || !bytes.Equal(w.Body.Bytes(), ref.Body.Bytes()) {
				t.Errorf("%s %s = %d %s, want the reference 404 %s", route, name, w.Code, w.Body.String(), ref.Body.String())
			}
			if f.total(t) != before {
				t.Errorf("%s %s appended", route, name)
			}
		}
		if w := f.do(t, route, id, "", crBodyFor(route, crRepo), f.alice(), nil); w.Code != http.StatusBadRequest {
			t.Errorf("%s without qualifier = %d", route, w.Code)
		}
	}
	if st := f.chainState(t, crRepo, id); st != captainrequest.StateOpen {
		t.Errorf("state = %s", st)
	}

	// The filtered session: the hidden repository holds a request, so
	// without the visibility check read answers 200 and mutations commit.
	g := newCRPG(t, captainrequest.Limits{}, fakeErrOnRepoVisibility{allowed: crRepo})
	hidden := g.raise(t, g.alice(), crHidden, "Hidden?")
	for _, route := range []string{"read", "answer", "withdraw", "dismiss"} {
		before := g.total(t)
		w := g.do(t, route, hidden, "repository="+crHidden, crBodyFor(route, crHidden), g.session("github:alice"), nil)
		if w.Code != http.StatusNotFound || !bytes.Equal(w.Body.Bytes(), ref.Body.Bytes()) {
			t.Errorf("filtered session %s = %d %s", route, w.Code, w.Body.String())
		}
		if g.total(t) != before {
			t.Errorf("filtered session %s appended", route)
		}
	}
	if st := g.chainState(t, crHidden, hidden); st != captainrequest.StateOpen {
		t.Errorf("hidden state = %s", st)
	}
}

// (6) admitted reads append nothing.
func TestCaptainRequestReads_AppendNothing(t *testing.T) {
	f := newCRPG(t, captainrequest.Limits{}, nil)
	id := f.raise(t, f.alice(), crRepo, "Reads?")
	before := f.total(t)
	for _, c := range []struct{ route, id, q string }{{"list", "", ""}, {"read", id, "repository=" + crRepo}, {"read", id, "repository=" + crRepo + "&wait=1"}} {
		if w := f.do(t, c.route, c.id, c.q, "", f.alice(), nil); w.Code != http.StatusOK {
			t.Errorf("%s = %d %s", c.route, w.Code, w.Body.String())
		}
	}
	if f.total(t) != before {
		t.Errorf("reads appended %d entries", f.total(t)-before)
	}
}

func crListIDs(t *testing.T, body []byte) ([]string, string) {
	t.Helper()
	var v struct {
		Items      []json.RawMessage `json:"items"`
		NextCursor string            `json:"next_cursor"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	var ids []string
	for _, it := range v.Items {
		ids = append(ids, crRequestID(t, it))
	}
	return ids, v.NextCursor
}

// (7) tenant-scoped list, filters, order and pagination.
func TestCaptainRequestList_TenantScopedFiltersOrder(t *testing.T) {
	f := newCRPG(t, captainrequest.Limits{}, nil)
	a1 := f.raise(t, f.alice(), crRepo, "A one?")
	a2 := f.raise(t, f.bearer("github:bob", crAllScopes...), crRepo, "A two?")
	actionBody := `{"kind":"action","repository":"acme/app","step":"Rotate the key","command":"make rotate"}`
	w := f.do(t, "raise", "", "", actionBody, f.alice(), nil)
	if w.Code != http.StatusCreated {
		t.Fatalf("action raise = %d %s", w.Code, w.Body.String())
	}
	a3 := crRequestID(t, w.Body.Bytes())

	other := f.newAccount(t)
	bobB := Identity{Subject: "github:bob", TokenID: "tok-b", AuthMethod: "static", Scopes: crAllScopes, AccountID: other.String()}
	for _, q := range []string{"", "repository=" + crRepo, "state=all"} {
		w := f.do(t, "list", "", q, "", bobB, nil)
		if ids, _ := crListIDs(t, w.Body.Bytes()); w.Code != http.StatusOK || len(ids) != 0 {
			t.Errorf("account B list %q = %d %v, want none of A's", q, w.Code, ids)
		}
	}
	if ids, _ := crListIDs(t, f.do(t, "list", "", "raised_by=github:bob", "", f.alice(), nil).Body.Bytes()); len(ids) != 1 || ids[0] != a2 {
		t.Errorf("raised_by = %v, want [%s]", ids, a2)
	}
	if ids, _ := crListIDs(t, f.do(t, "list", "", "kind=action", "", f.alice(), nil).Body.Bytes()); len(ids) != 1 || ids[0] != a3 {
		t.Errorf("kind = %v, want [%s]", ids, a3)
	}
	// D5 order with no open blocks: raised_at ascending. Walk with limit=2.
	first := f.do(t, "list", "", "limit=2", "", f.alice(), nil)
	ids, cur := crListIDs(t, first.Body.Bytes())
	if len(ids) != 2 || ids[0] != a1 || ids[1] != a2 || cur == "" {
		t.Fatalf("page 1 = %v cursor %q", ids, cur)
	}
	ids, cur = crListIDs(t, f.do(t, "list", "", "limit=2&cursor="+cur, "", f.alice(), nil).Body.Bytes())
	if len(ids) != 1 || ids[0] != a3 || cur != "" {
		t.Errorf("page 2 = %v cursor %q", ids, cur)
	}
	if w := f.do(t, "list", "", "limit=201", "", f.alice(), nil); w.Code != http.StatusBadRequest {
		t.Errorf("limit 201 = %d", w.Code)
	}
	if w := f.do(t, "list", "", "state=bogus", "", f.alice(), nil); w.Code != http.StatusBadRequest {
		t.Errorf("state bogus = %d", w.Code)
	}
	f.do(t, "withdraw", a1, "repository="+crRepo, crCloseBody, f.alice(), nil)
	if ids, _ := crListIDs(t, f.do(t, "list", "", "state=closed", "", f.alice(), nil).Body.Bytes()); len(ids) != 1 || ids[0] != a1 {
		t.Errorf("state=closed = %v", ids)
	}
}

// (7) hidden repositories cannot shape the list: ListScanMax 3, five open in
// a repository the session's mirror denies (a SEPARATELY configured server,
// approval condition D9) and one visible: exactly one item; an unfiltered
// human bearer over the same data is 422 list_too_broad (positive control).
func TestCaptainRequestList_HiddenRepositoriesCannotShape(t *testing.T) {
	l := captainrequest.DefaultLimits()
	l.ListScanMax = 3
	f := newCRPG(t, l, fakeErrOnRepoVisibility{allowed: crRepo})
	for i, who := range []string{"a", "b", "c", "d", "e"} {
		f.raise(t, f.bearer("github:"+who, crAllScopes...), crHidden, "Hidden "+string(rune('A'+i))+"?")
	}
	vis := f.raise(t, f.alice(), crRepo, "Visible?")
	for _, q := range []string{"", "state=all"} {
		w := f.do(t, "list", "", q, "", f.session("github:alice"), nil)
		if ids, _ := crListIDs(t, w.Body.Bytes()); w.Code != http.StatusOK || len(ids) != 1 || ids[0] != vis {
			t.Errorf("session list %q = %d %s, want only %s", q, w.Code, w.Body.String(), vis)
		}
	}
	if w := f.do(t, "list", "", "", "", f.alice(), nil); w.Code != http.StatusUnprocessableEntity || crCode(t, w) != captainrequest.CodeListTooBroad {
		t.Errorf("unfiltered bearer = %d %s, want 422 list_too_broad", w.Code, w.Body.String())
	}
}

// (8) wait returns on answer; clamped to WaitMax; negative is 400.
func TestCaptainRequestGet_WaitReturnsOnAnswer(t *testing.T) {
	l := captainrequest.DefaultLimits()
	l.WaitMax = 2 * time.Second
	f := newCRPG(t, l, nil)
	f.seatCaptain(t, crRepo, "github:alice")
	id := f.raise(t, f.bearer("github:bob", crAllScopes...), crRepo, "Wait?")
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- f.do(t, "read", id, "repository="+crRepo+"&wait=5", "", f.alice(), nil) }()
	time.Sleep(300 * time.Millisecond)
	if w := f.do(t, "answer", id, "repository="+crRepo, crAnswerBody, f.alice(), nil); w.Code != http.StatusOK {
		t.Fatalf("answer = %d %s", w.Code, w.Body.String())
	}
	w := <-done
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"state":"answered"`) {
		t.Errorf("wait read = %d %s, want answered", w.Code, w.Body.String())
	}
	open := f.raise(t, f.bearer("github:bob", crAllScopes...), crRepo, "Clamp?")
	start := time.Now()
	if w := f.do(t, "read", open, "repository="+crRepo+"&wait=1000", "", f.alice(), nil); w.Code != http.StatusOK {
		t.Errorf("clamped = %d", w.Code)
	}
	if el := time.Since(start); el < 2*time.Second || el > 4*time.Second {
		t.Errorf("clamped wait took %v, want ~WaitMax 2s", el)
	}
	if w := f.do(t, "read", open, "repository="+crRepo+"&wait=-1", "", f.alice(), nil); w.Code != http.StatusBadRequest {
		t.Errorf("wait=-1 = %d", w.Code)
	}
}

type crAnswered struct {
	kind, subject string
	p             captainrequest.AnsweredPayload
}

func (f *crPG) terminalEntries(t *testing.T, category string) []crAnswered {
	t.Helper()
	rows, err := f.pool.Query(context.Background(), `SELECT actor_kind, actor_subject, payload FROM audit_entries WHERE category = $1 ORDER BY sequence`, category)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer rows.Close()
	var out []crAnswered
	for rows.Next() {
		var kind, subject *string
		var payload []byte
		if err := rows.Scan(&kind, &subject, &payload); err != nil {
			t.Fatal(err)
		}
		var a crAnswered
		_ = json.Unmarshal(payload, &a.p)
		a.kind, a.subject = *kind, *subject
		out = append(out, a)
	}
	return out
}

// (10) answer recorded fields on the committed chain entry, the D3 bearer
// echo, and the refusals that append nothing.
func TestCaptainRequestAnswer_RecordedFields(t *testing.T) {
	f := newCRPG(t, captainrequest.Limits{}, nil)
	f.seatCaptain(t, crRepo, "github:alice")
	bob := f.bearer("github:bob", crAllScopes...)
	hdr := func(v string) map[string]string { return map[string]string{captainRequestConfirmationHeader: v} }
	cases := []struct {
		name                                        string
		who                                         Identity
		header                                      map[string]string
		cred                                        string
		confirmed, nonSession, notSitting, byRaiser bool
	}{
		{"session web_ui (seated captain)", f.session("github:alice"), hdr("web_ui"), "session", true, false, false, false},
		{"bearer no header (seated captain)", f.alice(), nil, "static", false, true, false, false},
		{"bearer cli (another human)", f.bearer("github:carol", crAllScopes...), hdr("cli_terminal_prompt"), "static", true, true, true, false},
		{"raiser answers", bob, nil, "static", false, true, true, true},
	}
	for i, c := range cases {
		id := f.raise(t, bob, crRepo, "Fields "+string(rune('A'+i))+"?")
		w := f.do(t, "answer", id, "repository="+crRepo, crAnswerBody, c.who, c.header)
		if w.Code != http.StatusOK {
			t.Fatalf("%s = %d %s", c.name, w.Code, w.Body.String())
		}
		entries := f.terminalEntries(t, captainrequest.CategoryAnswered)
		e := entries[len(entries)-1].p
		if e.CredentialKind != c.cred || e.Confirmed != c.confirmed || e.Flags.NonSessionCredential != c.nonSession ||
			e.Flags.NotSittingCaptain != c.notSitting || e.Flags.AnsweredByRaiser != c.byRaiser {
			t.Errorf("%s: committed %+v", c.name, e)
		}
		if c.cred != "session" {
			var v captainRequestAgentResponse
			_ = json.Unmarshal(w.Body.Bytes(), &v)
			if v.CredentialKind != c.cred || v.Confirmed == nil || *v.Confirmed != c.confirmed || v.Flags == nil ||
				v.Flags.NotSittingCaptain != c.notSitting || v.Flags.AnsweredByRaiser != c.byRaiser || v.Flags.NonSessionCredential != c.nonSession {
				t.Errorf("%s: bearer echo %s lacks the D3 fields", c.name, w.Body.String())
			}
		}
	}
	// Vacant seat sets not_sitting_captain.
	g := newCRPG(t, captainrequest.Limits{}, nil)
	gid := g.raise(t, g.bearer("github:bob", crAllScopes...), crRepo, "Vacant?")
	if w := g.do(t, "answer", gid, "repository="+crRepo, crAnswerBody, g.alice(), nil); w.Code != http.StatusOK {
		t.Fatalf("vacant answer = %d", w.Code)
	}
	if e := g.terminalEntries(t, captainrequest.CategoryAnswered); len(e) != 1 || !e[0].p.Flags.NotSittingCaptain {
		t.Errorf("vacant seat entry = %+v", e)
	}

	id := f.raise(t, bob, crRepo, "Refusals?")
	before := f.total(t)
	for name, c := range map[string]struct {
		who    Identity
		header map[string]string
		body   string
		code   int
	}{
		"web_ui on bearer":   {f.alice(), hdr("web_ui"), crAnswerBody, 400},
		"cli on session":     {f.session("github:alice"), hdr("cli_terminal_prompt"), crAnswerBody, 400},
		"unknown header":     {f.alice(), hdr("yes"), crAnswerBody, 400},
		"unknown member":     {f.alice(), nil, `{"choice":"A","extra":"x"}`, 422},
		"case variant":       {f.alice(), nil, `{"Choice":"A"}`, 422},
		"duplicate":          {f.alice(), nil, `{"choice":"A","choice":"B"}`, 422},
		"invalid utf8":       {f.alice(), nil, "{\"choice\":\"\xff\"}", 422},
		"trailing":           {f.alice(), nil, `{"choice":"A"} {}`, 422},
		"null":               {f.alice(), nil, `{"choice":null}`, 422},
		"other without text": {f.alice(), nil, `{"choice":"other"}`, 422},
	} {
		w := f.do(t, "answer", id, "repository="+crRepo, c.body, c.who, c.header)
		if w.Code != c.code {
			t.Errorf("%s = %d %s, want %d", name, w.Code, w.Body.String(), c.code)
		}
		if strings.Contains(w.Body.String(), "extra") {
			t.Errorf("%s: body names the undeclared member: %s", name, w.Body.String())
		}
	}
	if f.total(t) != before {
		t.Errorf("refusals appended %d entries", f.total(t)-before)
	}
	if w := f.do(t, "answer", id, "repository="+crRepo, crAnswerBody, f.alice(), nil); w.Code != http.StatusOK {
		t.Fatalf("answer = %d", w.Code)
	}
	n := f.count(t, captainrequest.CategoryAnswered)
	if w := f.do(t, "answer", id, "repository="+crRepo, crAnswerBody, f.alice(), nil); w.Code != http.StatusConflict {
		t.Errorf("second answer = %d", w.Code)
	}
	if f.count(t, captainrequest.CategoryAnswered) != n {
		t.Errorf("second answer appended")
	}
}

// (11) incomplete action form: declined without reason is 422, still open.
func TestCaptainRequestAnswer_IncompleteFormRefused(t *testing.T) {
	f := newCRPG(t, captainrequest.Limits{}, nil)
	w := f.do(t, "raise", "", "", `{"kind":"action","repository":"acme/app","step":"Rotate the key","command":"make rotate"}`, f.alice(), nil)
	id := crRequestID(t, w.Body.Bytes())
	if w := f.do(t, "answer", id, "repository="+crRepo, `{"choice":"declined"}`, f.alice(), nil); w.Code != http.StatusUnprocessableEntity {
		t.Errorf("declined without reason = %d %s", w.Code, w.Body.String())
	}
	if st := f.chainState(t, crRepo, id); st != captainrequest.StateOpen {
		t.Errorf("state = %s", st)
	}
}

// (12) dismiss recorded fields, session and bearer, with the D3 bearer echo.
func TestCaptainRequestDismiss_RecordedFields(t *testing.T) {
	f := newCRPG(t, captainrequest.Limits{}, nil)
	f.seatCaptain(t, crRepo, "github:alice")
	bob := f.bearer("github:bob", crAllScopes...)
	s1 := f.raise(t, bob, crRepo, "Dismiss one?")
	if w := f.do(t, "dismiss", s1, "repository="+crRepo, crCloseBody, f.session("github:alice"), map[string]string{captainRequestConfirmationHeader: "web_ui"}); w.Code != http.StatusOK ||
		!strings.Contains(w.Body.String(), `"credential_kind":"session"`) {
		t.Fatalf("session dismiss = %d %s", w.Code, w.Body.String())
	}
	b1 := f.raise(t, bob, crRepo, "Dismiss two?")
	w := f.do(t, "dismiss", b1, "repository="+crRepo, crCloseBody, f.bearer("github:carol", crAllScopes...), nil)
	if w.Code != http.StatusOK {
		t.Fatalf("bearer dismiss = %d %s", w.Code, w.Body.String())
	}
	var v captainRequestAgentResponse
	_ = json.Unmarshal(w.Body.Bytes(), &v)
	if v.CredentialKind != "static" || v.Confirmed == nil || *v.Confirmed || v.Flags == nil || !v.Flags.NotSittingCaptain || !v.Flags.NonSessionCredential || v.Request.State != captainrequest.StateDismissed {
		t.Errorf("bearer dismiss echo = %s", w.Body.String())
	}
	rows, _ := f.pool.Query(context.Background(), `SELECT actor_kind, actor_subject, payload FROM audit_entries WHERE category = $1 ORDER BY sequence`, captainrequest.CategoryDismissed)
	defer rows.Close()
	var got []captainrequest.DismissedPayload
	var subjects []string
	for rows.Next() {
		var kind, subject string
		var raw []byte
		_ = rows.Scan(&kind, &subject, &raw)
		var p captainrequest.DismissedPayload
		_ = json.Unmarshal(raw, &p)
		got = append(got, p)
		subjects = append(subjects, kind+"|"+subject)
	}
	if len(got) != 2 || got[0].Route != captainrequest.RouteDismiss || got[0].Reason != captainrequest.CloseMoot || got[0].Note != "no longer needed" ||
		got[0].CredentialKind != "session" || !got[0].Confirmed || got[0].Flags.NotSittingCaptain ||
		got[1].CredentialKind != "static" || got[1].Confirmed || !got[1].Flags.NotSittingCaptain ||
		subjects[0] != "user|github:alice" || subjects[1] != "user|github:carol" {
		t.Errorf("dismissed entries = %+v %v", got, subjects)
	}
}

// (13) withdraw is raiser-only and needs write:stages.
func TestCaptainRequestWithdraw_RaiserOnly(t *testing.T) {
	f := newCRPG(t, captainrequest.Limits{}, nil)
	id := f.raise(t, f.alice(), crRepo, "Mine?")
	if w := f.do(t, "withdraw", id, "repository="+crRepo, crCloseBody, f.bearer("github:bob", crAllScopes...), nil); w.Code != http.StatusForbidden || crCode(t, w) != captainrequest.CodeNotRaiser {
		t.Errorf("other human = %d %s", w.Code, w.Body.String())
	}
	if w := f.do(t, "withdraw", id, "repository="+crRepo, crCloseBody, f.bearer("github:alice", "read:audit"), nil); w.Code != http.StatusForbidden || crCode(t, w) != "insufficient_scope" {
		t.Errorf("raiser without write:stages = %d %s", w.Code, w.Body.String())
	}
	if st := f.chainState(t, crRepo, id); st != captainrequest.StateOpen {
		t.Errorf("state = %s", st)
	}
	if w := f.do(t, "withdraw", id, "repository="+crRepo, crCloseBody, f.alice(), nil); w.Code != http.StatusOK {
		t.Errorf("raiser = %d", w.Code)
	}
}

// D4: an oversized body on every mutating route is 413 with nothing
// appended.
func TestCaptainRequestMutations_OversizedBodyRefused(t *testing.T) {
	f := newCRPG(t, captainrequest.Limits{}, nil)
	id := f.raise(t, f.alice(), crRepo, "Big?")
	for _, c := range []struct {
		route string
		size  int
	}{{"raise", captainRequestRaiseBodyMax + 1}, {"answer", captainRequestReplyBodyMax + 1}, {"withdraw", captainRequestReplyBodyMax + 1}, {"dismiss", captainRequestReplyBodyMax + 1}} {
		idStr, q := id, "repository="+crRepo
		if c.route == "raise" {
			idStr, q = "", ""
		}
		body := `{"note":"` + strings.Repeat("x", c.size) + `"}`
		before := f.total(t)
		w := f.do(t, c.route, idStr, q, body, f.alice(), nil)
		if w.Code != http.StatusRequestEntityTooLarge || crCode(t, w) != codeCaptainRequestBodyTooLarge {
			t.Errorf("%s = %d %s, want 413", c.route, w.Code, w.Body.String())
		}
		if f.total(t) != before {
			t.Errorf("%s appended", c.route)
		}
	}
}

// (15) TestCaptainRequestAuditFeed_AgentBearerNoRawText is the K3 binding
// test: for every caller holding read:audit, the generic GET /v0/audit feed
// stacks no withhold on #5936's containment, so an agent reader sees
// enveloped entries (callers without read:audit see none:
// TestCaptainRequestAuditFeed_NoReadAuditSeesNone). It runs on the MIRROR-LESS server
// (nil repo filter, approval condition D9): with a filter, auditEntryVisible
// would drop the run-less entry for a filtered caller and mask the
// containment. A human bearer's read is the positive control.
func TestCaptainRequestAuditFeed_AgentBearerNoRawText(t *testing.T) {
	f := newCRPG(t, captainrequest.Limits{}, nil)
	const probe = "PROBE-K3-7f3a"
	body := `{"kind":"decision","repository":"acme/app","question":"Which ` + probe + `?","detail":"detail ` + probe + `","options":[{"label":"Ship it","recommended":true},{"label":"Hold"}]}`
	if w := f.do(t, "raise", "", "", body, f.alice(), nil); w.Code != http.StatusCreated {
		t.Fatalf("raise = %d %s", w.Code, w.Body.String())
	}
	feed := func(who Identity, query string) *httptest.ResponseRecorder {
		req := withIdentity(httptest.NewRequest("GET", "/v0/audit?"+query, nil), who)
		w := httptest.NewRecorder()
		f.srv.handleListGlobalAudit(w, req)
		return w
	}
	runBound := f.bearer("mcp:run:"+uuid.NewString(), "read:audit")
	for _, q := range []string{"", "category=" + captainrequest.CategoryRaised} {
		w := feed(runBound, q)
		if w.Code != http.StatusOK {
			t.Fatalf("run-bound feed %q = %d %s", q, w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), captainrequest.CategoryRaised) {
			t.Fatalf("run-bound feed %q carries no raised entry (fixture masked): %s", q, w.Body.String())
		}
		var v any
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		crWalkLeaves(v, func(path, leaf string) {
			if !strings.Contains(leaf, probe) {
				return
			}
			rest := leaf
			for {
				i := strings.Index(rest, probe)
				if i < 0 {
					break
				}
				begin := strings.LastIndex(rest[:i], crEnvBegin)
				end := strings.Index(rest[i:], crEnvEnd)
				if begin < 0 || end < 0 {
					t.Errorf("run-bound feed %q: probe outside a CAPTAIN REQUEST span at %s", q, path)
					return
				}
				rest = rest[i+end:]
			}
			if !strings.HasSuffix(path, ".captain_request") {
				t.Errorf("run-bound feed %q: probe carried by structured member %s", q, path)
			}
		})
	}
	human := feed(f.alice(), "category="+captainrequest.CategoryRaised)
	if human.Code != http.StatusOK || !strings.Contains(human.Body.String(), `"reference":"acme/app D1"`) {
		t.Errorf("human feed = %d %s, want the raised entry with reference acme/app D1", human.Code, human.Body.String())
	}
}

// crWalkLeaves calls fn on every JSON string leaf with its path.
func crWalkLeaves(v any, fn func(path, leaf string)) {
	var walk func(p string, v any)
	walk = func(p string, v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, c := range x {
				walk(p+"."+k, c)
			}
		case []any:
			for _, c := range x {
				walk(p+"[]", c)
			}
		case string:
			fn(p, x)
		}
	}
	walk("$", v)
}

// crFeed reads GET /v0/audit as who (anonymous when who has no subject) and
// returns the categories of the captain-request entries it carries. It
// matches by the captain_request_ prefix, NOT isCaptainRequestAuditCategory,
// so a mutation of the predicate cannot also blind the test.
func (f *crPG) crFeed(t *testing.T, who Identity, query string) []string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v0/audit?"+query, nil)
	if who.Subject != "" {
		req = withIdentity(req, who)
	}
	w := httptest.NewRecorder()
	f.srv.handleListGlobalAudit(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("feed %q = %d %s, want 200", query, w.Code, w.Body.String())
	}
	var v struct {
		Items []struct {
			Category string `json:"category"`
		} `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatalf("decode feed: %v", err)
	}
	var got []string
	for _, it := range v.Items {
		if strings.HasPrefix(it.Category, "captain_request_") {
			got = append(got, it.Category)
		}
	}
	return got
}

// TestCaptainRequestAuditFeed_NoReadAuditSeesNone (Captain ruling
// 2026-12-24, option A): with one captain_request_raised and one
// captain_request_refused entry stored, an ANONYMOUS caller and an
// authenticated bearer WITHOUT read:audit each get 200 and no
// captain-request entry, unfiltered and with category= naming each of the
// two. A run-bound bearer WITH read:audit over the same data is the
// positive control: it sees both. The anonymous caller is untenanted, so
// the feed is not account-filtered for it and only the scope check stands
// between it and the rows. Mirror-less server (nil repo filter): no
// visibility rung masks the withhold.
//
// COUNTERFACTUAL (run by hand; restored byte-identically): removing
// `|| isCaptainRequestAuditCategory(e.Category)` from
// withholdRestrictedAuditWithoutScope (reads.go) turned the anonymous and
// no-read:audit arms RED (both entries served on every query). Since run-less
// rows are closed by default (isRunlessClosedEntry), the feed arms need BOTH
// clauses removed; the run-anchored entries below pin the category clause.
func TestCaptainRequestAuditFeed_NoReadAuditSeesNone(t *testing.T) {
	f := newCRPG(t, captainrequest.Limits{}, nil)
	f.raise(t, f.alice(), crRepo, "Feed?")
	if w := f.do(t, "list", "", "", "", f.bearer("mcp:run:"+uuid.NewString(), "read:audit"), nil); w.Code != http.StatusForbidden {
		t.Fatalf("run-bound list = %d %s, want 403 (seeds the refusal row)", w.Code, w.Body.String())
	}
	if f.count(t, captainrequest.CategoryRaised) != 1 || f.count(t, CategoryCaptainRequestRefused) != 1 {
		t.Fatalf("fixture: raised %d refused %d, want 1 each", f.count(t, captainrequest.CategoryRaised), f.count(t, CategoryCaptainRequestRefused))
	}
	anchor := uuid.New()
	for _, c := range []string{captainrequest.CategoryRaised, CategoryCaptainRequestRefused} {
		if got := withholdRestrictedAuditWithoutScope([]*audit.Entry{{Category: c, RunID: &anchor}}, Identity{}); len(got) != 0 {
			t.Errorf("a run-anchored %s entry reaches a caller lacking read:audit", c)
		}
	}
	queries := []string{"", "category=" + captainrequest.CategoryRaised, "category=" + CategoryCaptainRequestRefused}
	for name, who := range map[string]Identity{
		"anonymous":             {},
		"bearer, no read:audit": f.bearer("github:carol", "write:stages", "write:approvals"),
	} {
		for _, q := range queries {
			if got := f.crFeed(t, who, q); len(got) != 0 {
				t.Errorf("%s feed %q carries captain-request entries %v, want none", name, q, got)
			}
		}
	}
	// Positive control: the same data, a run-bound bearer holding read:audit.
	withScope := f.bearer("mcp:run:"+uuid.NewString(), "read:audit")
	for q, want := range map[string][]string{
		queries[0]: {captainrequest.CategoryRaised, CategoryCaptainRequestRefused},
		queries[1]: {captainrequest.CategoryRaised},
		queries[2]: {CategoryCaptainRequestRefused},
	} {
		got := f.crFeed(t, withScope, q)
		for _, c := range want {
			if !slices.Contains(got, c) {
				t.Errorf("read:audit run-bound feed %q = %v, want %s (positive control)", q, got, c)
			}
		}
	}
}

// TestCaptainRequestRoutes_Unavailable503: every fail-closed 503 answers its
// own code and appends nothing. (a) A nil and an erroring CaptainStore on
// answer and dismiss: 503 captain_unavailable, the request still open, so an
// answer never commits with an unread not-sitting-captain flag. (b) A failing
// repository filter on list and on read: 503 service_unavailable. (c) A nil
// Desk on all six routes: 503 captain_requests_unconfigured.
func TestCaptainRequestRoutes_Unavailable503(t *testing.T) {
	f := newCRPG(t, captainrequest.Limits{}, nil)
	id := f.raise(t, f.alice(), crRepo, "Unavailable?")
	q := "repository=" + crRepo
	closed, err := pgxpool.NewWithConfig(context.Background(), f.pool.Config())
	if err != nil {
		t.Fatalf("second pool: %v", err)
	}
	closed.Close()
	for name, store := range map[string]*captain.Store{"nil store": nil, "erroring store": captain.NewStore(closed)} {
		f.srv.cfg.CaptainStore = store
		for _, route := range []string{"answer", "dismiss"} {
			before := f.total(t)
			w := f.do(t, route, id, q, crBodyFor(route, crRepo), f.alice(), nil)
			if w.Code != http.StatusServiceUnavailable || crCode(t, w) != codeCaptainUnavailable {
				t.Errorf("%s %s = %d %s, want 503 %s", name, route, w.Code, w.Body.String(), codeCaptainUnavailable)
			}
			if d := f.total(t) - before; d != 0 {
				t.Errorf("%s %s appended %d entries, want 0", name, route, d)
			}
		}
	}
	if st := f.chainState(t, crRepo, id); st != captainrequest.StateOpen {
		t.Errorf("state = %s, want open", st)
	}
	f.srv.cfg.CaptainStore = captain.NewStore(f.pool)

	// (b) The session's filter errors on acme/hidden, which holds a request.
	g := newCRPG(t, captainrequest.Limits{}, fakeErrOnRepoVisibility{allowed: crRepo, failing: crHidden})
	hidden := g.raise(t, g.alice(), crHidden, "Faulty mirror?")
	sess := g.session("github:alice")
	for _, c := range []struct{ route, id, q string }{{"list", "", ""}, {"read", hidden, "repository=" + crHidden}} {
		before := g.total(t)
		w := g.do(t, c.route, c.id, c.q, "", sess, nil)
		if w.Code != http.StatusServiceUnavailable || crCode(t, w) != "service_unavailable" {
			t.Errorf("faulty filter %s = %d %s, want 503 service_unavailable", c.route, w.Code, w.Body.String())
		}
		if g.total(t) != before {
			t.Errorf("faulty filter %s appended", c.route)
		}
	}

	// (c) No Desk.
	f.srv.cfg.CaptainRequestDesk = nil
	for _, route := range []string{"raise", "list", "read", "answer", "withdraw", "dismiss"} {
		idStr, query := id, q
		if route == "raise" || route == "list" {
			idStr, query = "", ""
		}
		before := f.total(t)
		w := f.do(t, route, idStr, query, crBodyFor(route, crRepo), f.alice(), nil)
		if w.Code != http.StatusServiceUnavailable || crCode(t, w) != codeCaptainRequestsUnconfigured {
			t.Errorf("nil desk %s = %d %s, want 503 %s", route, w.Code, w.Body.String(), codeCaptainRequestsUnconfigured)
		}
		if f.total(t) != before {
			t.Errorf("nil desk %s appended", route)
		}
	}
}

// TestCaptainRequestGet_WaitEndsOnCancelledContext: a read waiting on an
// open request returns 200 with the request still open as soon as the
// request context is cancelled, not at the wait deadline.
func TestCaptainRequestGet_WaitEndsOnCancelledContext(t *testing.T) {
	f := newCRPG(t, captainrequest.Limits{}, nil)
	id := f.raise(t, f.alice(), crRepo, "Cancelled?")
	req := httptest.NewRequest(http.MethodGet, "/v0/captain-requests/"+id+"?repository="+crRepo+"&wait=30", nil)
	req.SetPathValue("id", id)
	req = withIdentity(req, f.alice())
	ctx, cancel := context.WithCancel(req.Context())
	defer cancel()
	req = req.WithContext(ctx)
	time.AfterFunc(300*time.Millisecond, cancel)
	start := time.Now()
	w := httptest.NewRecorder()
	f.srv.handleGetCaptainRequest(w, req)
	if el := time.Since(start); el > 5*time.Second {
		t.Errorf("cancelled wait took %v, want it to end on cancellation", el)
	}
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"state":"open"`) {
		t.Errorf("cancelled wait = %d %s, want 200 open", w.Code, w.Body.String())
	}
}

// TestCaptainRequestRoutes_HandlerChain drives s.Handler(), so bearerAuth,
// the session cookie, the CSRF middleware, the host-dispatcher and
// watch-seat fences and the registered mux patterns ({id}) are production
// code. (a) A session raise and a session answer without the CSRF token are
// 403 csrf_required and append nothing; the same requests WITH it are 201
// and 200 (positive controls). (b) A minted bearer reads the {id} route:
// 200 with the request's id, so the registered {id} name matches
// r.PathValue("id"). (c) A minted watch-seat token with a bound seat and a
// minted host-dispatcher token are refused by their fences (403) and the
// request stays open with no raise appended.
func TestCaptainRequestRoutes_HandlerChain(t *testing.T) {
	ctx := context.Background()
	seats := watchseat.NewMemoryRepository()
	var tokens apitoken.Repository
	var authRepo auth.Repository
	f := newCRPG(t, captainrequest.Limits{}, nil, func(c *Config, pool *pgxpool.Pool) {
		tokens, authRepo = apitoken.NewPostgresRepository(pool), auth.NewPostgresRepository(pool)
		c.APITokenRepo, c.AuthRepo, c.WatchSeatRepo = tokens, authRepo, seats
	})
	_, sess, err := authRepo.SignIn(ctx, "github", auth.GitHubProfile{ID: 4343, Login: "alice", Name: "Alice"}, f.account)
	if err != nil {
		t.Fatalf("SignIn: %v", err)
	}
	csrfTok, err := generateCSRFToken()
	if err != nil {
		t.Fatalf("csrf token: %v", err)
	}
	serve := func(method, path, body, bearer string, session, csrf bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		if session {
			req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sess.PlainText})
		}
		if csrf {
			req.AddCookie(&http.Cookie{Name: CSRFCookieName, Value: csrfTok})
			req.Header.Set(CSRFHeaderName, csrfTok)
		}
		w := httptest.NewRecorder()
		f.srv.Handler().ServeHTTP(w, req)
		return w
	}

	// (a) CSRF on a session raise and a session answer.
	raise := crDecision(crRepo, "Chain?")
	before := f.total(t)
	if w := serve(http.MethodPost, "/v0/captain-requests", raise, "", true, false); w.Code != http.StatusForbidden || crCode(t, w) != "csrf_required" {
		t.Errorf("session raise without CSRF = %d %s, want 403 csrf_required", w.Code, w.Body.String())
	}
	if f.total(t) != before {
		t.Errorf("CSRF-refused raise appended %d entries", f.total(t)-before)
	}
	w := serve(http.MethodPost, "/v0/captain-requests", raise, "", true, true)
	if w.Code != http.StatusCreated {
		t.Fatalf("session raise with CSRF = %d %s, want 201 (positive control)", w.Code, w.Body.String())
	}
	id := crRequestID(t, w.Body.Bytes())
	idPath := "/v0/captain-requests/" + id
	q := "?repository=" + crRepo
	before = f.total(t)
	if w := serve(http.MethodPost, idPath+"/answer"+q, crAnswerBody, "", true, false); w.Code != http.StatusForbidden || crCode(t, w) != "csrf_required" {
		t.Errorf("session answer without CSRF = %d %s, want 403 csrf_required", w.Code, w.Body.String())
	}
	if f.total(t) != before {
		t.Errorf("CSRF-refused answer appended %d entries", f.total(t)-before)
	}
	if st := f.chainState(t, crRepo, id); st != captainrequest.StateOpen {
		t.Fatalf("state after the CSRF refusal = %s, want open", st)
	}

	// (b) A minted bearer reads the {id} route through the mux.
	reader, err := tokens.IssueForAccount(ctx, "github:carol", crAllScopes, f.account.String())
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	if w := serve(http.MethodGet, idPath+q, "", reader.PlainText, false, false); w.Code != http.StatusOK || crRequestID(t, w.Body.Bytes()) != id {
		t.Errorf("minted bearer read = %d %s, want 200 with id %s", w.Code, w.Body.String(), id)
	}

	// (c) The watch-seat and host-dispatcher fences.
	watchSubj, err := watchseat.SubjectFor(crRepo)
	if err != nil {
		t.Fatal(err)
	}
	watchTok, err := tokens.IssueForAccount(ctx, watchSubj, watchseat.Scopes(), f.account.String())
	if err != nil {
		t.Fatalf("issue watch: %v", err)
	}
	// The seat is live only under the captain that attached it.
	f.seatCaptain(t, crRepo, "github:alice")
	snap, err := captain.NewStore(f.pool).Read(ctx, &f.account, crRepo)
	if err != nil || snap.State.Current == nil {
		t.Fatalf("captain read: %v %+v", err, snap)
	}
	if _, err := seats.Attach(ctx, watchseat.AttachParams{
		AccountID: f.account.String(), Repository: crRepo, TokenID: watchTok.ID.String(),
		AttachedBy: "github:alice", CaptainSubject: "github:alice", CaptainSequence: snap.State.Current.AssignedSequence,
		Unproven: true, ProofBasis: watchseat.ProofBasisInterimCaptainCredential,
	}); err != nil {
		t.Fatalf("attach seat: %v", err)
	}
	dispSubj, err := hostdispatcher.SubjectFor("host-1")
	if err != nil {
		t.Fatal(err)
	}
	dispTok, err := tokens.IssueForAccount(ctx, dispSubj, hostdispatcher.Scopes(), f.account.String())
	if err != nil {
		t.Fatalf("issue dispatcher: %v", err)
	}
	for name, c := range map[string]struct{ tok, code string }{
		"watch seat":      {watchTok.PlainText, "watch_route_forbidden"},
		"host dispatcher": {dispTok.PlainText, "host_dispatcher_route_forbidden"},
	} {
		for _, r := range []struct{ method, path, body string }{
			{http.MethodPost, "/v0/captain-requests", crDecision(crRepo, "Fenced?")},
			{http.MethodGet, "/v0/captain-requests" + q, ""},
			{http.MethodGet, idPath + q, ""},
			{http.MethodPost, idPath + "/answer" + q, crAnswerBody},
		} {
			if w := serve(r.method, r.path, r.body, c.tok, false, false); w.Code != http.StatusForbidden || crCode(t, w) != c.code {
				t.Errorf("%s %s %s = %d %s, want 403 %s", name, r.method, r.path, w.Code, w.Body.String(), c.code)
			}
		}
	}
	if n := f.count(t, captainrequest.CategoryRaised); n != 1 {
		t.Errorf("raised entries = %d, want only the session's", n)
	}
	if st := f.chainState(t, crRepo, id); st != captainrequest.StateOpen {
		t.Errorf("state = %s, want open", st)
	}
	// Positive control for (a): the session answer WITH the CSRF token.
	if w := serve(http.MethodPost, idPath+"/answer"+q, crAnswerBody, "", true, true); w.Code != http.StatusOK {
		t.Errorf("session answer with CSRF = %d %s, want 200 (positive control)", w.Code, w.Body.String())
	}
}

// crSeedOpenRun seeds a running run of crRepo in f.account and returns its
// id, an OPEN run block for a request that names it.
func (f *crPG) crSeedOpenRun(t *testing.T) string {
	t.Helper()
	return f.crRun(t, crRepo, "running")
}

func (f *crPG) crRun(t *testing.T, repo, state string) string {
	t.Helper()
	id := uuid.New()
	if _, err := f.pool.Exec(context.Background(), `INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind, account_id)
		VALUES ($1, $2, 'feature_change', 'sha', 'cli', $4, 'local', $3)`, id, repo, f.account, state); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	return id.String()
}

// TestCaptainRequestList_OpenBlocksOrderAndDefault: requests carrying 0, 1
// and 2 open run blocks, raised in that order, list in the D5 order 2, 1, 0
// (open blocks descending), which differs from the raise order, so deleting
// the SortListed call turns this red. After a withdraw, a list with no state
// (default open) omits the closed request.
func TestCaptainRequestList_OpenBlocksOrderAndDefault(t *testing.T) {
	f := newCRPG(t, captainrequest.Limits{}, nil)
	r1, r2, r3 := f.crSeedOpenRun(t), f.crSeedOpenRun(t), f.crSeedOpenRun(t)
	raiseBlocked := func(question string, runs ...string) string {
		blocks := make([]map[string]string, 0, len(runs))
		for _, r := range runs {
			blocks = append(blocks, map[string]string{"kind": "run", "ref": r})
		}
		body, _ := json.Marshal(map[string]any{
			"kind": "decision", "repository": crRepo, "question": question,
			"options": []map[string]any{{"label": "Ship it", "recommended": true}, {"label": "Hold"}},
			"blocks":  blocks,
		})
		w := f.do(t, "raise", "", "", string(body), f.alice(), nil)
		if w.Code != http.StatusCreated {
			t.Fatalf("raise %q = %d %s", question, w.Code, w.Body.String())
		}
		return crRequestID(t, w.Body.Bytes())
	}
	none := raiseBlocked("No blocks?")
	one := raiseBlocked("One block?", r1)
	two := raiseBlocked("Two blocks?", r2, r3)
	list := func(q string) ([]string, []int) {
		w := f.do(t, "list", "", q, "", f.alice(), nil)
		if w.Code != http.StatusOK {
			t.Fatalf("list %q = %d %s", q, w.Code, w.Body.String())
		}
		var v struct {
			Items []struct {
				OpenBlocks *int `json:"open_blocks"`
			} `json:"items"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &v)
		ids, _ := crListIDs(t, w.Body.Bytes())
		var blocks []int
		for _, it := range v.Items {
			n := -1
			if it.OpenBlocks != nil {
				n = *it.OpenBlocks
			}
			blocks = append(blocks, n)
		}
		return ids, blocks
	}
	ids, blocks := list("")
	if !slices.Equal(ids, []string{two, one, none}) || !slices.Equal(blocks, []int{2, 1, 0}) {
		t.Errorf("list = %v open_blocks %v, want [%s %s %s] open_blocks [2 1 0]", ids, blocks, two, one, none)
	}
	if w := f.do(t, "withdraw", one, "repository="+crRepo, crCloseBody, f.alice(), nil); w.Code != http.StatusOK {
		t.Fatalf("withdraw = %d %s", w.Code, w.Body.String())
	}
	if ids, _ := list(""); !slices.Equal(ids, []string{two, none}) {
		t.Errorf("default list after withdraw = %v, want [%s %s] (closed omitted)", ids, two, none)
	}
}

// A fixed instant far from wall time makes a second clock observable.
var crInstant = time.Date(2024, 1, 15, 12, 0, 0, 0, time.UTC)

func crEscalation(anchor crewmessage.Anchor) crewmessage.Message {
	return crewmessage.Message{
		SchemaVersion: crewmessage.SchemaVersion, Type: crewmessage.TypeEscalation,
		SenderRole: crewmessage.RolePlanner, RecipientRole: crewmessage.RoleCaptain, Anchor: anchor,
		Payload:  crewmessage.Payload{Summary: "CREW-SUMMARY", RecommendedDefault: "CREW-DEFAULT", Tradeoffs: "CREW-TRADEOFFS"},
		Evidence: []crewmessage.EvidenceReference{{Kind: crewmessage.EvidenceURL, Ref: "https://example.org/CREW-EVIDENCE"}},
	}
}

func (f *crPG) crSend(t *testing.T, msg crewmessage.Message, root *int64) int64 {
	t.Helper()
	row, err := crewmessage.NewMailbox(f.pool, 0).Send(t.Context(), crewmessage.SendParams{
		RawMessage: []byte(crJSON(t, msg)), AccountID: &f.account, ThreadRootSequence: root,
		Actor: crewmessage.Actor{Kind: audit.ActorAgent, Subject: operatorAgentSubject},
	})
	if err != nil {
		t.Fatal(err)
	}
	return row.SentSequence
}

// Use the chain appenders for exact times and deliberately unrelated rulings.
func (f *crPG) crAppend(t *testing.T, runID, category string, at time.Time, body any) int64 {
	t.Helper()
	payload := json.RawMessage(crJSON(t, body))
	k, subject := audit.ActorUser, "github:alice"
	var e *audit.Entry
	var err error
	if runID == "" {
		e, err = f.audit.AppendGlobalChained(t.Context(), audit.GlobalChainAppendParams{
			AccountID: &f.account, Category: category, Timestamp: at, Payload: payload, ActorKind: &k, ActorSubject: &subject,
		})
	} else {
		e, err = f.audit.AppendChained(t.Context(), audit.ChainAppendParams{
			RunID: uuid.MustParse(runID), Category: category, Timestamp: at, Payload: payload, ActorKind: &k, ActorSubject: &subject,
		})
	}
	if err != nil {
		t.Fatal(err)
	}
	return e.Sequence
}

func (f *crPG) crRoot(t *testing.T, anchor crewmessage.Anchor, at time.Time) int64 {
	t.Helper()
	return f.crAppend(t, anchor.RunID, crewmessage.CategorySent, at, map[string]any{"message": crEscalation(anchor)})
}

func (f *crPG) crRule(t *testing.T, runID string, seq int64, word string, at time.Time) {
	t.Helper()
	f.crAppend(t, runID, crewmessage.CategoryDisposed, at, map[string]any{
		"disposition": word, "sent_sequence": seq, "thread_root_sequence": seq, "reason": "CREW-REASON",
	})
}

func crRef(seq int64) string { return fmt.Sprintf("crew-%d", seq) }

// Validate the closed reference shape before using its identity.
func crItemID(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if _, ok := fields["sent_sequence"]; !ok {
		return crRequestID(t, raw)
	}
	var ref escalationReference
	var anchor map[string]string
	if len(fields) != 4 || fields["age_seconds"] == nil || json.Unmarshal(raw, &ref) != nil || ref.SentSequence <= 0 || ref.SenderRole != "planner" ||
		json.Unmarshal(fields["anchor"], &anchor) != nil || len(anchor) != 1 || (ref.Anchor.RunID == "" && ref.Anchor.Repository == "" && ref.Anchor.IssueRef == "") {
		t.Fatalf("unexpected reference: %s", raw)
	}
	return crRef(ref.SentSequence)
}

// Compare every one-item page, including its metadata, with the unpaged result.
func (f *crPG) crWalk(t *testing.T, q string, closed int, truncated bool, want ...string) []json.RawMessage {
	t.Helper()
	get := func(query string) crListPage {
		t.Helper()
		return crCheckPage(t, f.do(t, "list", "", query, "", f.session("github:alice"), nil), closed, truncated)
	}
	full := get(q)
	var ids []string
	for _, item := range full.Items {
		ids = append(ids, crItemID(t, item))
	}
	if full.Next != "" || !slices.Equal(ids, want) {
		t.Fatalf("%q: got %v, want %v", q, ids, want)
	}
	cursor := ""
	for i, item := range full.Items {
		page := get(q + "&limit=1&cursor=" + url.QueryEscape(cursor))
		if len(page.Items) != 1 || !bytes.Equal(page.Items[0], item) || (page.Next == "") != (i == len(full.Items)-1) {
			t.Fatalf("%q page %d: %+v, want %s", q, i, page, item)
		}
		cursor = page.Next
	}
	return full.Items
}

func (f *crPG) crHeads(t *testing.T) map[string]any {
	t.Helper()
	var out map[string]any
	if err := f.pool.QueryRow(t.Context(), `SELECT jsonb_build_object(
 'heads',(SELECT jsonb_agg(h ORDER BY run_id) FROM (SELECT run_id,max(sequence) FROM audit_entries GROUP BY run_id) h),
 'crew',(SELECT jsonb_agg(c ORDER BY sent_sequence) FROM crew_messages c),
 'requests',(SELECT jsonb_agg(c ORDER BY raised_sequence) FROM captain_requests c))`).Scan(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestCaptainRequestList_MixedPages(t *testing.T) {
	now := crInstant
	f := newCRPGWithNow(t, captainrequest.Limits{}, nil, func() time.Time { return now })
	repo := crewmessage.Anchor{Repository: crRepo}
	issue := crewmessage.Anchor{IssueRef: crRepo + "#17"}
	live, done := f.crSeedOpenRun(t), f.crRun(t, crRepo, "succeeded")
	tied := f.crSend(t, crEscalation(repo), nil)
	if err := f.pool.QueryRow(t.Context(), `SELECT ts FROM audit_entries WHERE sequence=$1`, tied).Scan(&now); err != nil {
		t.Fatal(err)
	}
	decision := f.raise(t, f.alice(), crRepo, "Release?")
	closed := f.raise(t, f.alice(), crRepo, "Defer?")
	if w := f.do(t, "withdraw", closed, "repository="+crRepo, crCloseBody, f.alice(), nil); w.Code != 200 {
		t.Fatal(w.Body)
	}
	now = now.Add(2500 * time.Millisecond)
	running := f.crRoot(t, crewmessage.Anchor{RunID: live}, now.Add(time.Second))
	ended := f.crRoot(t, crewmessage.Anchor{RunID: done}, now.Add(-time.Hour))
	old := f.crRoot(t, repo, now.Add(-10*24*time.Hour))
	recent := f.crRoot(t, issue, now.Add(-5*time.Second))
	f.crRule(t, live, running, "expired", now.Add(2*time.Second))
	f.crRule(t, done, ended, "expired", now)
	f.crRule(t, "", old, "expired", now.Add(-8*24*time.Hour))
	f.crRule(t, "", recent, "expired", now)
	for _, word := range []string{"accepted", "rejected"} {
		f.crRule(t, "", f.crRoot(t, repo, now), word, now)
	}
	foreign := crewmessage.Anchor{Repository: crHidden}
	extra := f.crRoot(t, foreign, now)
	f.crRule(t, "", f.crRoot(t, foreign, now.Add(-12*24*time.Hour)), "expired", now.Add(-9*24*time.Hour))
	before := f.crHeads(t)
	q := "repository=" + crRepo
	open := f.crWalk(t, q, 2, false, crRef(running), crRef(recent), decision, crRef(tied))
	f.crWalk(t, q+"&state=closed", 2, false, crRef(old), crRef(ended), closed)
	f.crWalk(t, q+"&state=all", 2, false, crRef(running), crRef(old), crRef(ended), crRef(recent), decision, closed, crRef(tied))
	f.crWalk(t, "", 3, false, crRef(running), crRef(recent), decision, crRef(tied), crRef(extra))
	for i, age := range map[int]int64{0: 0, 1: 5, 3: 2} {
		var e escalationReference
		if json.Unmarshal(open[i], &e) != nil || e.AgeSeconds != age {
			t.Fatalf("want age %d: %s", age, open[i])
		}
	}
	for _, filter := range []string{"kind=decision", "raised_by=github:alice"} {
		f.crWalk(t, filter, 0, false, decision)
	}
	f.crWalk(t, "kind=action", 0, false)
	for _, state := range captainrequest.AllStates[1:] {
		var want []string
		if state == captainrequest.StateWithdrawn {
			want = []string{closed}
		}
		f.crWalk(t, "state="+string(state), 0, false, want...)
	}
	if !reflect.DeepEqual(before, f.crHeads(t)) {
		t.Fatal("list changed audit heads or projections")
	}
}

func TestCaptainRequestList_ChainAuthority(t *testing.T) {
	f := newCRPGWithNow(t, captainrequest.Limits{}, nil, func() time.Time { return crInstant })
	runA, runB := f.crSeedOpenRun(t), f.crSeedOpenRun(t)
	send := func(run string) int64 {
		anchor := crewmessage.Anchor{RunID: run}
		if run == "" {
			anchor.Repository = crRepo
		}
		return f.crSend(t, crEscalation(anchor), nil)
	}
	a, b, c, d := send(runA), send(runA), send(""), send("")
	if _, err := f.pool.Exec(t.Context(), `DELETE FROM crew_messages WHERE sent_sequence=$1`, a); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(t.Context(), `UPDATE crew_messages SET state='accepted' WHERE sent_sequence=$1`, b); err != nil {
		t.Fatal(err)
	}
	f.crRule(t, runB, a, "accepted", crInstant)
	f.crRule(t, "", b, "rejected", crInstant)
	f.crRule(t, runA, c, "accepted", crInstant)
	other := *f
	other.account = f.newAccount(t)
	other.crRule(t, "", d, "rejected", crInstant)
	f.crWalk(t, "state=all", 0, false, crRef(a), crRef(b), crRef(c), crRef(d))
	f.crRule(t, runA, a, "accepted", crInstant)
	f.crRule(t, runA, b, "rejected", crInstant)
	f.crRule(t, "", c, "rejected", crInstant)
	f.crRule(t, "", d, "accepted", crInstant)
	f.crWalk(t, "state=all", 0, false)
}

func TestCaptainRequestList_SeparateLimits(t *testing.T) {
	limits := captainrequest.DefaultLimits()
	limits.ListScanMax, limits.EscalationListMax = 3, 2
	f := newCRPGWithNow(t, limits, nil, func() time.Time { return crInstant })
	var baseline []string
	for _, question := range []string{"First?", "Second?", "Third?"} {
		baseline = append(baseline, f.raise(t, f.alice(), crRepo, question))
	}
	f.crWalk(t, "", 0, false, baseline...)
	repo, other := crewmessage.Anchor{Repository: crRepo}, crewmessage.Anchor{Repository: crHidden}
	first := f.crRoot(t, repo, crInstant.Add(-2*time.Hour))
	second := f.crRoot(t, repo, crInstant.Add(-time.Hour))
	with := func(a, b int64) []string { return append([]string{crRef(a), crRef(b)}, baseline...) }
	f.crWalk(t, "", 0, false, with(first, second)...)
	var old []int64
	for i := range 3 {
		seq := f.crRoot(t, other, crInstant.Add(time.Duration(i-15)*24*time.Hour))
		f.crRule(t, "", seq, "expired", crInstant.Add(-8*24*time.Hour))
		old = append(old, seq)
	}
	// Count-only history does not compete for open slots.
	f.crWalk(t, "", 3, false, with(first, second)...)
	// The newest root has a live run block and outranks both earlier sends.
	live := f.crRoot(t, crewmessage.Anchor{RunID: f.crRun(t, crHidden, "running")}, crInstant.Add(time.Hour))
	f.crWalk(t, "", 3, true, with(live, first)...)
	f.crWalk(t, "state=closed", 3, true, crRef(old[0]), crRef(old[1]))
	f.crWalk(t, "state=all", 3, true, with(live, old[0])...)
	f.crWalk(t, "repository="+crRepo, 0, false, with(first, second)...)
	f.crWalk(t, "kind=decision", 0, false, baseline...)
	f.raise(t, f.alice(), crRepo, "Fourth?")
	for _, q := range []string{"", "kind=decision"} {
		w := f.do(t, "list", "", q, "", f.alice(), nil)
		var env errorEnvelope
		if w.Code != 422 || json.Unmarshal(w.Body.Bytes(), &env) != nil || env.Error.Code != "captain_request_list_too_broad" ||
			!reflect.DeepEqual(env.Error.Details["narrow_by"], []any{"state", "kind", "repository", "raised_by"}) {
			t.Errorf("four requests %q: want 422 and narrowing filters, got %d %s", q, w.Code, w.Body)
		}
	}
}

func TestCaptainRequestList_SingleClock(t *testing.T) {
	limits := captainrequest.DefaultLimits()
	expiry := crInstant.Add(-limits.StaleAge)
	now, calls, step := expiry, 0, false
	f := newCRPGWithNow(t, limits, nil, func() time.Time {
		calls++
		if step && calls > 1 {
			return now.Add(2 * time.Second)
		}
		return now
	})
	id := f.raise(t, f.alice(), crRepo, "Choose a date?")
	old := f.crRoot(t, crewmessage.Anchor{Repository: crRepo}, crInstant.Add(-20*24*time.Hour))
	f.crRule(t, "", old, "expired", expiry)
	recent := f.crRoot(t, crewmessage.Anchor{IssueRef: crRepo + "#17"}, crInstant.Add(-3500*time.Millisecond))
	for _, who := range []Identity{f.session("github:alice"), f.alice()} {
		for _, q := range []string{"", "state=all"} {
			read := func(seconds int, stepped bool) string {
				t.Helper()
				now, calls, step = crInstant.Add(time.Duration(seconds)*time.Second), 0, stepped
				w := f.do(t, "list", "", q, "", who, nil)
				if calls != 1 {
					t.Errorf("list clock sampled %d times, want once", calls)
				}
				stale := seconds > 0
				count := 0
				ages := map[int64]int64{recent: int64(3 + seconds), old: int64(20*86400 + seconds)}
				if stale {
					count = 1
					if q == "" {
						delete(ages, old)
					}
				}
				p := crCheckPage(t, w, count, false)
				requests := 0
				for _, item := range p.Items {
					var row struct {
						Seq     int64                     `json:"sent_sequence"`
						Age     int64                     `json:"age_seconds"`
						Stale   *bool                     `json:"stale"`
						Request *captainrequest.AgentView `json:"request"`
					}
					if err := json.Unmarshal(item, &row); err != nil {
						t.Fatal(err)
					}
					if row.Seq != 0 {
						if age, ok := ages[row.Seq]; !ok || row.Age != age {
							t.Errorf("sequence %d: age %d, expected %v", row.Seq, row.Age, ages)
						}
						delete(ages, row.Seq)
						continue
					}
					requests++
					if crRequestID(t, item) != id {
						t.Fatal(string(item))
					}
					if who.SessionID != "" {
						if row.Stale == nil || *row.Stale != stale {
							t.Errorf("session stale should be %t at +%ds: %s", stale, seconds, item)
						}
					} else {
						view := row.Request
						if view == nil || view.Stale != stale || view.Rendered.Text == "" || view.Rendered.Markdown == "" ||
							strings.Contains(view.Rendered.Text, "stale") != stale || strings.Contains(view.Rendered.Markdown, "stale") != stale {
							t.Errorf("D6 stale should be %t in both forms at +%ds: %s", stale, seconds, item)
						}
					}
				}
				if len(ages) != 0 || requests != 1 {
					t.Errorf("missing ages %v, requests %d: %s", ages, requests, w.Body)
				}
				return w.Body.String()
			}
			fixed := read(0, false)
			if read(0, true) != fixed {
				t.Error("stepping clock changed list bytes at T")
			}
			if read(2, false) == fixed {
				t.Error("T+2s did not change response")
			}
		}
	}
}

func TestCaptainRequestList_HiddenEscalations(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		t.Run(fmt.Sprintf("mixed=%t", mixed), func(t *testing.T) {
			limits := captainrequest.DefaultLimits()
			limits.ListScanMax, limits.EscalationListMax = 2, 2
			mirror := newFakeRepoVisibility(map[string]bool{crRepo: true})
			f := newCRPGWithNow(t, limits, mirror, func() time.Time { return crInstant })
			session := f.session("github:alice")
			if mixed {
				for _, question := range []string{"Ship?", "Wait?"} {
					f.raise(t, f.alice(), crRepo, question)
					f.crRoot(t, crewmessage.Anchor{Repository: crRepo}, crInstant)
				}
			}
			read := func() map[string]string {
				t.Helper()
				pages := map[string]string{}
				for _, state := range []string{"", "state=closed", "state=all"} {
					cursor := ""
					for i := 0; i < 4; i++ {
						query := state + "&limit=1&cursor=" + url.QueryEscape(cursor)
						w := f.do(t, "list", "", query, "", session, nil)
						page := crCheckPage(t, w, 0, false)
						pages[query] = w.Body.String()
						cursor = page.Next
						if cursor == "" {
							break
						}
					}
					if cursor != "" {
						t.Fatal("unexpected fifth page")
					}
				}
				return pages
			}
			before := read()
			old := crInstant.Add(-10 * 24 * time.Hour)
			for _, anchor := range []crewmessage.Anchor{{Repository: crHidden}, {IssueRef: crHidden + "#23"}, {RunID: f.crRun(t, crHidden, "failed")}} {
				f.crRule(t, anchor.RunID, f.crRoot(t, anchor, old), "expired", old)
			}
			if !reflect.DeepEqual(read(), before) {
				t.Fatal("hidden history changed page bytes")
			}
			for _, anchor := range []crewmessage.Anchor{{Repository: crHidden}, {IssueRef: crHidden + "#23"}, {RunID: f.crRun(t, crHidden, "running")}, {DecisionRecordID: uuid.NewString()}, {IssueRef: "23"}} {
				f.crRoot(t, anchor, old)
			}
			if !reflect.DeepEqual(read(), before) {
				t.Fatal("hidden or unsupported entries changed page bytes")
			}
			mirror.visible[crHidden] = true
			for _, q := range []string{"", "state=closed", "state=all"} {
				p := crCheckPage(t, f.do(t, "list", "", q, "", session, nil), 3, true)
				if len(p.Items) < 2 || !strings.HasPrefix(crItemID(t, p.Items[0]), "crew-") {
					t.Fatalf("grant did not expose roots: %+v", p)
				}
			}
		})
	}
}

func crListFailure(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if w.Code != status || crCode(t, w) != code {
		t.Fatalf("want %d %s, got %d %s", status, code, w.Code, w.Body)
	}
	for _, key := range []string{"items", "next_cursor", "closed_escalation_count", "escalations_truncated", "escalation_completeness_notice", "sent_sequence", "CREW-", "PRIVATE-", "runs.state", "r.state", "mirror down", crHidden} {
		if strings.Contains(w.Body.String(), key) {
			t.Errorf("leaked %q: %s", key, w.Body)
		}
	}
}

func TestCaptainRequestList_EscalationFaults(t *testing.T) {
	f := newCRPG(t, captainrequest.Limits{}, fakeErrOnRepoVisibility{allowed: crRepo, failing: crHidden})
	id := f.raise(t, f.alice(), crRepo, "PRIVATE-request?")
	f.crRoot(t, crewmessage.Anchor{Repository: crHidden}, crInstant)
	session := f.session("github:alice")
	crListFailure(t, f.do(t, "list", "", "", "", session, nil), 503, "service_unavailable")
	// The block-free request needs no run lookup. Break only the crew read.
	if _, err := f.pool.Exec(t.Context(), `ALTER TABLE runs RENAME COLUMN state TO missing_state`); err != nil {
		t.Fatal(err)
	}
	crListFailure(t, f.do(t, "list", "", "", "", f.alice(), nil), 500, "internal_error")
	f.crWalk(t, "kind=decision", 0, false, id)
	f.crWalk(t, "raised_by=github:alice", 0, false, id)
	f.crWalk(t, "state=done", 0, false)
}

func TestCaptainRequestList_Guards(t *testing.T) {
	f := newCRPG(t, captainrequest.Limits{}, fakeErrOnRepoVisibility{allowed: crRepo})
	f.crRoot(t, crewmessage.Anchor{Repository: crRepo}, crInstant)
	for _, tc := range []struct {
		who    Identity
		query  string
		status int
		code   string
	}{
		{Identity{}, "", 401, "authentication_required"},
		{f.bearer("mcp:run:"+uuid.NewString(), "read:audit"), "", 403, "captain_request_identity_refused"},
		{f.bearer("github:bob", "write:stages"), "", 403, "insufficient_scope"},
		{f.session("github:alice"), "repository=" + crHidden, 403, "repo_forbidden"},
	} {
		crListFailure(t, f.do(t, "list", "", tc.query, "", tc.who, nil), tc.status, tc.code)
	}
	f.srv.cfg.CaptainRequestDesk = nil
	crListFailure(t, f.do(t, "list", "", "", "", f.alice(), nil), 503, "captain_requests_unconfigured")
}
