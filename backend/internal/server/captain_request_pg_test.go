package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captain"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captainrequest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/firstofficer"
	"github.com/kuhlman-labs/fishhawk/backend/internal/hostdispatcher"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// These tests drive the REAL captain-request handlers over pgtest: the
// production captainrequest.Desk, audit chain, captain_requests projection
// and captain record. The caller identity is injected into the request
// context (the shape bearerAuth / the session middleware leave behind); the
// CSRF middleware is unchanged by #5934 (no exemption added) and is not
// re-tested here.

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
// the MIRROR-LESS posture: requestRepoFilter is nil for every caller.
func newCRPG(t *testing.T, limits captainrequest.Limits, vis RepoVisibility) *crPG {
	t.Helper()
	pool := pgtest.NewPool(t)
	ar := audit.NewPostgresRepository(pool)
	desk := captainrequest.NewDesk(pool, captainrequest.Options{Limits: limits})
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
		ID      string `json:"id"`
		Request struct {
			ID string `json:"id"`
		} `json:"request"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatalf("decode: %v (%s)", err, body)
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
// test: the generic GET /v0/audit feed keeps ONE captain-request control,
// #5936's containment, for every caller. It runs on the MIRROR-LESS server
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
