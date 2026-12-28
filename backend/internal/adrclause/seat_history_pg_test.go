package adrclause

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	accountdb "github.com/kuhlman-labs/fishhawk/backend/internal/account/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/auth"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captain"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/repodoc"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/server"
)

const orchardWorkflow = `version: "1.0"
workflows:
  feature_change:
    stages:
      - id: review
        type: acceptance
        executor:
          human: true
        gates:
          - type: approval
            approvals:
              count: 1
              not: [author, agent]
`

type orchardPermissions struct {
	identity.NoOpIdentityProvider
	checked []string
}

// PermissionIdentity names the current holder of each login that claims.
func (p *orchardPermissions) PermissionIdentity(_ context.Context, repo, subject string) (identity.ForgeUser, identity.Permission, error) {
	p.checked = append(p.checked, repo+"/"+subject)
	id := map[string]int64{"github:alice": 71, "github:carol": 73}[subject]
	return identity.ForgeUser{Provider: "github", Subject: subject, Host: "forge.example", UserID: id}, identity.PermissionWrite, nil
}

func (p *orchardPermissions) VerifyDeviceIdentity(context.Context, string) (identity.ForgeUser, error) {
	return identity.ForgeUser{}, errors.New("not used")
}

type orchardToken struct{}

func (orchardToken) Token(context.Context, int64) (string, error) { return "installation", nil }

// orchardAPI answers the forge's REST requests in memory.
type orchardAPI struct{ http.Handler }

func (a orchardAPI) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	a.ServeHTTP(w, r)
	return w.Result(), nil
}

// orchardRepository serves rule as the workflow file of the default branch.
func orchardRepository(t *testing.T, rule *string) *githubclient.Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v3/repos/"+orchard+"/installation", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"id":1}`)
	})
	mux.HandleFunc("GET /api/v3/repos/"+orchard+"/contents/"+githubclient.WorkflowSpecPath, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("ref") {
			t.Errorf("the rule was read at %s, not at the default branch", r.URL)
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"type": "file", "encoding": "base64", "sha": "rule",
			"content": base64.StdEncoding.EncodeToString([]byte(*rule))})
	})
	client := githubclient.New(orchardToken{})
	client.BaseURL = "https://forge.example/api/v3"
	client.AppJWT = func() (string, error) { return "app", nil }
	client.HTTP = &http.Client{Transport: orchardAPI{mux}}
	return client
}

// Keep the configured forge authority on every request. The private TLS
// client trusts httptest's certificate and dials only its bound listener.
func orchardOAuth(t *testing.T) (*auth.GitHubOAuth, func()) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"access_token":%q}`, "orchard-"+r.FormValue("code"))
	})
	mux.HandleFunc("GET /user", func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") {
		case "Bearer orchard-a":
			fmt.Fprint(w, `{"id":71,"login":"alice"}`)
		case "Bearer orchard-b":
			fmt.Fprint(w, `{"id":72,"login":"bob"}`)
		case "Bearer orchard-c":
			fmt.Fprint(w, `{"id":73,"login":"carol"}`)
		case "Bearer orchard-reuse":
			fmt.Fprint(w, `{"id":91,"login":"alice"}`)
		case "Bearer orchard-rename":
			fmt.Fprint(w, `{"id":71,"login":"april"}`)
		case "Bearer orchard-legacy-b":
			http.Redirect(w, r, "/indirect-b", http.StatusFound)
		case "Bearer orchard-legacy":
			http.Redirect(w, r, "/indirect", http.StatusFound)
		default:
			http.Error(w, "unexpected profile", http.StatusForbidden)
		}
	})
	mux.HandleFunc("GET /indirect", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"id":71,"login":"alice"}`)
	})
	mux.HandleFunc("GET /indirect-b", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"id":72,"login":"bob"}`)
	})
	fake := httptest.NewTLSServer(mux)
	addr := fake.Listener.Addr().String()
	tr := fake.Client().Transport.(*http.Transport).Clone()
	tr.TLSClientConfig.ServerName = "example.com"
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	const base = "https://forge.example"
	client := auth.NewGitHubOAuth("orchard", "fixture-secret", "https://app.example/v0/auth/github/callback",
		auth.OAuthURLs{AuthorizeURL: base + "/authorize", TokenURL: base + "/token", UserURL: base + "/user"},
		auth.WithOAuthTransport(tr))
	return client, func() { tr.CloseIdleConnections(); fake.Close() }
}

type orchardBrowser struct {
	session, csrf, bearer string
}

type orchardServer struct {
	pool        *pgxpool.Pool
	handler     http.Handler
	observer    pgx.Tx
	permissions *orchardPermissions
	rule        *string
}

func (s orchardServer) tenant(t *testing.T, key string, trivial bool, members ...string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	if _, err := s.pool.Exec(t.Context(), `INSERT INTO accounts (id,provider,account_key) VALUES ($1,'github',$2)`, id, key); err != nil {
		t.Fatal(err)
	}
	for _, login := range members {
		if _, err := s.pool.Exec(t.Context(), `INSERT INTO account_members(id,account_id,provider,member_ref,origin,role)
			VALUES (gen_random_uuid(),$1,'github',$2,'invited','member')`, id, login); err != nil {
			t.Fatal(err)
		}
	}
	*s.rule = orchardWorkflow + "              min_permission: write\n"
	if trivial {
		*s.rule = orchardWorkflow + "              members: [alice]\n"
	}
	// The run links the workspace to the repository and caches no rule.
	if _, err := s.pool.Exec(t.Context(), `INSERT INTO runs
		(id,account_id,repo,workflow_id,workflow_sha,trigger_source,state,runner_kind)
		VALUES (gen_random_uuid(),$1,$2,'feature_change','sha','cli','succeeded','local')`, id, orchard); err != nil {
		t.Fatal(err)
	}
	return id
}

func (s orchardServer) login(t *testing.T, code string, accountID uuid.UUID, login string, id int64) orchardBrowser {
	t.Helper()
	start := httptest.NewRecorder()
	s.handler.ServeHTTP(start, httptest.NewRequest("GET", "/v0/auth/github/login", nil))
	loc, err := url.Parse(start.Header().Get("Location"))
	if err != nil || start.Code != 302 || loc.Host != "forge.example" || loc.Query().Get("state") == "" {
		t.Fatal("missing forge redirect or state")
	}
	req := httptest.NewRequest("GET", "/v0/auth/github/callback?code="+code+"&state="+url.QueryEscape(loc.Query().Get("state")), nil)
	for _, cookie := range start.Result().Cookies() {
		req.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	s.handler.ServeHTTP(w, req)
	var client orchardBrowser
	for _, c := range w.Result().Cookies() {
		switch c.Name {
		case auth.SessionCookieName:
			client.session = c.Value
		case server.CSRFCookieName:
			client.csrf = c.Value
		}
	}
	if w.Code != 302 || w.Header().Get("Location") != "/app" || client.session == "" || client.csrf == "" {
		t.Fatalf("%s callback failed (%d)", code, w.Code)
	}
	user, sess, err := auth.NewPostgresRepository(s.pool).Authenticate(t.Context(), client.session)
	if err != nil || sess.AccountID != accountID.String() || user.GitHubLogin != login || user.GitHubUserID != id {
		t.Fatalf("%s: wrong account or user, err=%v", code, err)
	}
	want := identity.ForgeUser{Provider: "github", Host: "forge.example", Subject: "github:" + login, UserID: id}
	if code == "legacy" || code == "legacy-b" {
		want = identity.ForgeUser{}
	}
	if got := sess.VerifiedForgeUser(user); got != want {
		t.Fatalf("%s session observation %+v, want %+v", code, got, want)
	}
	return client
}

type orchardResponse struct {
	History []struct {
		Hash    string `json:"entry_hash"`
		Payload json.RawMessage
	}
	Event struct {
		Hash string `json:"entry_hash"`
	}
	Captain *struct {
		Subject string
		Hash    string `json:"assigned_entry_hash"`
	}
	Pending *struct {
		Hash string `json:"offer_entry_hash"`
	} `json:"pending_offer"`
}

func (s orchardServer) request(t *testing.T, client orchardBrowser, verb string) orchardResponse {
	t.Helper()
	body := `{"repo":"` + orchard + `"}`
	if verb == "offer" {
		body = `{"repo":"` + orchard + `","successor":"github:bob"}`
	}
	req := httptest.NewRequest("POST", "/v0/captain/"+verb, strings.NewReader(body))
	if verb == "get" {
		req = httptest.NewRequest("GET", "/v0/captain?repo="+url.QueryEscape(orchard), nil)
	}
	req.Header.Set("Content-Type", "application/json")
	if client.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+client.bearer)
	} else {
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: client.session})
		req.AddCookie(&http.Cookie{Name: server.CSRFCookieName, Value: client.csrf})
		req.Header.Set(server.CSRFHeaderName, client.csrf)
	}
	w := httptest.NewRecorder()
	s.handler.ServeHTTP(w, req)
	var out orchardResponse
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil {
		t.Fatalf("Captain %s = %d %s", verb, w.Code, w.Body)
	}
	return out
}

// Cross an actual tick in the same clock domain as the writer and observer.
func orchardTick() time.Time {
	start := time.Now().UTC()
	for {
		runtime.Gosched()
		if at := time.Now().UTC(); at.After(start) {
			return at
		}
	}
}

type orchardWorkspace struct {
	id    uuid.UUID
	start time.Time
	seatPartition
}

func (s orchardServer) observe(t *testing.T, id uuid.UUID) *orchardWorkspace {
	t.Helper()
	var count int
	if err := s.observer.QueryRow(t.Context(), `SELECT count(*) FROM audit_entries WHERE run_id IS NULL AND account_id=$1`, id).Scan(&count); err != nil || count != 0 {
		t.Fatalf("expected empty genesis, rows=%d err=%v", count, err)
	}
	return &orchardWorkspace{id: id, start: orchardTick(), seatPartition: seatPartition{Observations: make(map[int64]captain.HistoryObservation)}}
}

type orchardEvent struct {
	row           captain.HistoryRow
	subject       string
	inside, after time.Time
	payload       []byte
}

// The observer is a separate read-committed, read-only transaction held
// since genesis. The intervening act is recorded before the independent
// read, and the visibility sample immediately after it.
func (s orchardServer) write(t *testing.T, ws *orchardWorkspace, client orchardBrowser, verb, subject, userID string) orchardEvent {
	t.Helper()
	post := s.request(t, client, verb)
	e := orchardEvent{inside: orchardTick(), subject: subject}
	var category string
	err := s.observer.QueryRow(t.Context(), `SELECT account_id,sequence,entry_hash,category,payload FROM audit_entries
		WHERE run_id IS NULL AND account_id=$1 ORDER BY sequence DESC LIMIT 1`, ws.id).
		Scan(&e.row.AccountID, &e.row.Sequence, &e.row.EntryHash, &category, &e.payload)
	seen := time.Now().UTC()
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]any
	if err := json.Unmarshal(e.payload, &payload); err != nil {
		t.Fatal(err)
	}
	kinds := map[string]string{"claim": captain.CategoryClaimed, "offer": captain.CategoryHandoverOffered,
		"withdraw": captain.CategoryHandoverWithdrawn, "accept": captain.CategoryAssigned, "relinquish": captain.CategoryRelinquished}
	if e.row.AccountID != ws.id || e.row.EntryHash != post.Event.Hash || category != kinds[verb] ||
		payload["subject"] != subject || payload["repo"] != orchard {
		t.Fatalf("%s response %s, observed %+v %s %s", verb, post.Event.Hash, e.row, category, e.payload)
	}
	stamp, _ := payload["seat_precommit_at"].(string)
	lower, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil || !ws.start.Before(lower) || !lower.Before(e.inside) || !e.inside.Before(seen) {
		t.Fatalf("%s bounds [%s,%s] do not bracket %s", verb, stamp, seen, e.inside)
	}
	got, present := payload["verified_forge_identity"]
	want := map[string]any{"provider": "github", "host": "forge.example", "user_id": userID}
	if present != (userID != "") || (present && !reflect.DeepEqual(got, want)) {
		t.Fatalf("%s identity %v, want ID %q", verb, got, userID)
	}
	ws.Observations[e.row.Sequence] = captain.HistoryObservation{
		Row: e.row, SeenAt: seen, Writer: declarationClock(), Observer: declarationClock(),
		Coverage: captain.HistoryCoverage{Authenticated: true, Continuous: true, Start: captain.HistoryHead{AccountID: ws.id, Snapshot: ws.start}},
	}
	if verb == "claim" || verb == "accept" {
		ws.Marks = append(ws.Marks, captain.HistoryMark{HistoryWindow: captain.HistoryWindow{From: ws.start},
			Repository: captain.HistoryRepository(exampleRepository()), Assignment: e.row, Status: captain.MarkInapplicable})
		if post.Captain == nil || post.Captain.Hash != e.row.EntryHash || post.Captain.Subject != subject || post.Pending != nil {
			t.Fatalf("%s did not install %s at %s", verb, subject, e.row.EntryHash)
		}
	}
	if verb == "offer" && (post.Pending == nil || post.Pending.Hash != e.row.EntryHash) {
		t.Fatal("offer not pending")
	}
	if verb == "relinquish" && post.Captain != nil {
		t.Fatal("loss did not vacate seat")
	}
	e.after = orchardTick()
	return e
}

func newOrchardServer(t *testing.T) (orchardServer, func()) {
	t.Helper()
	pool := pgtest.NewPool(t)
	oauth, stop := orchardOAuth(t)
	permissions, rule := &orchardPermissions{}, new(string)
	h := server.New(server.Config{
		Addr: "127.0.0.1:0", AuthRepo: auth.NewPostgresRepository(pool), AuthRedirectAfterLogin: "/app",
		AuthMembership: auth.NewMembershipResolver(auth.NewAccountMembershipStore(accountdb.New(pool)), nil),
		AccountRoles:   account.NewStore(accountdb.New(pool)), APITokenRepo: apitoken.NewPostgresRepository(pool),
		GitHub: orchardRepository(t, rule), GitHubOAuth: oauth, IdentityProvider: permissions, RunRepo: run.NewPostgresRepository(pool),
		CaptainStore: captain.NewStore(pool), AuditRepo: audit.NewPostgresRepository(pool),
	}).Handler()
	observer, err := pool.BeginTx(t.Context(), pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly})
	if err != nil {
		stop()
		t.Fatal(err)
	}
	return orchardServer{pool, h, observer, permissions, rule}, func() {
		stop()
		_ = observer.Rollback(t.Context())
		pool.Close()
	}
}

type orchardHistory struct {
	cut      time.Time
	timeline seatTimeline
	rows     map[uuid.UUID][]*audit.Entry
}

// Record the one production partition read under an independently sampled
// pin. Only the captured data survives teardown for repeat evaluations.
type orchardCapture struct {
	captain.HistoryReader
	reads []uuid.UUID
	rows  []*audit.Entry
}

func (c *orchardCapture) ListGlobalByAccount(ctx context.Context, id *uuid.UUID) ([]*audit.Entry, error) {
	c.reads = append(c.reads, *id)
	rows, err := c.HistoryReader.ListGlobalByAccount(ctx, id)
	c.rows = rows
	return rows, err
}

func (s orchardServer) freeze(t *testing.T, owners []interval, workspaces ...*orchardWorkspace) orchardHistory {
	t.Helper()
	h := orchardHistory{rows: make(map[uuid.UUID][]*audit.Entry), timeline: seatTimeline{
		Owners: owners, Times: make(map[time.Time]actTiming), Partitions: make(map[uuid.UUID]seatPartition),
		Names: []captain.HistoryName{{HistoryWindow: captain.HistoryWindow{From: owners[0].From},
			Repository: captain.HistoryRepository(exampleRepository()), Name: orchard}},
	}}
	heads := make(map[uuid.UUID]captain.HistoryHead)
	for _, ws := range workspaces {
		var head captain.HistoryHead
		if err := s.observer.QueryRow(t.Context(), `SELECT account_id,sequence,entry_hash FROM audit_entries
			WHERE run_id IS NULL AND account_id=$1 ORDER BY sequence DESC LIMIT 1`, ws.id).
			Scan(&head.AccountID, &head.Sequence, &head.EntryHash); err != nil {
			t.Fatal(err)
		}
		heads[ws.id] = head
	}
	h.cut = orchardTick()
	for _, ws := range workspaces {
		head := heads[ws.id]
		head.Snapshot = h.cut
		part := ws.seatPartition
		part.Pin = declarationPin(head)
		h.timeline.Partitions[ws.id] = part
		reader := &orchardCapture{HistoryReader: audit.NewPostgresRepository(s.pool)}
		checked, err := captain.LoadHistory(t.Context(), reader, &ws.id, h.cut, part.Pin)
		if err != nil || checked.Head() != head || !slices.Equal(reader.reads, []uuid.UUID{ws.id}) {
			t.Fatalf("load %v: reads %v, err %v", head, reader.reads, err)
		}
		var count int
		if err := s.observer.QueryRow(t.Context(), `SELECT count(*) FROM audit_entries WHERE account_id=$1 AND run_id IS NULL`, ws.id).Scan(&count); err != nil ||
			count != len(reader.rows) || count != len(ws.Observations) {
			t.Fatalf("account %s: stored %d, loaded %d, observed %d, err %v", ws.id, count, len(reader.rows), len(ws.Observations), err)
		}
		for _, e := range reader.rows {
			if ws.Observations[e.Sequence].Row.EntryHash != e.EntryHash {
				t.Fatalf("changed observed row %d", e.Sequence)
			}
		}
		h.rows[ws.id] = reader.rows
	}
	return h
}

func orchardOwner(ws *orchardWorkspace) interval {
	return interval{Repo: exampleRepository(), Workspace: ws.id.String(), From: ws.start, Verified: true}
}

type orchardSuccession struct {
	orchardHistory
	claim, offer, accept, loss, transfer orchardEvent
	renamed                              time.Time
}

func recordSuccession(t *testing.T, mode string) orchardSuccession {
	t.Helper()
	s, closeServer := newOrchardServer(t)
	defer closeServer()
	trivial := mode == "trivial-origin"
	id := s.tenant(t, "orchard", trivial, "alice", "bob", "april")
	ws := s.observe(t, id)
	var next *orchardWorkspace
	if mode == "matching-offer" {
		next = s.observe(t, s.tenant(t, "grove", false, "carol"))
	}
	a := s.login(t, "a", id, "alice", 71)
	bCode, bID := "b", "72"
	if mode == "unverified-seat" {
		bCode, bID = "legacy-b", ""
	}
	b := s.login(t, bCode, id, "bob", 72)
	const alice, bob = "github:alice", "github:bob"
	var out orchardSuccession
	out.claim = s.write(t, ws, a, "claim", alice, "71")
	var claim struct {
		Verified *bool `json:"claim_verified"`
	}
	var calls []string
	if !trivial {
		calls = []string{orchard + "/" + alice}
	}
	if json.Unmarshal(out.claim.payload, &claim) != nil || claim.Verified == nil || *claim.Verified == trivial || !slices.Equal(s.permissions.checked, calls) {
		t.Fatalf("permission checks %v, claim %s", s.permissions.checked, out.claim.payload)
	}
	s.write(t, ws, a, "offer", alice, "71")
	s.write(t, ws, a, "withdraw", alice, "")
	by, uid := a, "71"
	switch mode {
	case "bearer-offer":
		tok, err := apitoken.NewPostgresRepository(s.pool).IssueForAccount(t.Context(), alice, []string{"write:approvals"}, id.String())
		if err != nil {
			t.Fatal(err)
		}
		by, uid = orchardBrowser{bearer: tok.PlainText}, ""
	case "reused-login-offer":
		by, uid = s.login(t, "reuse", id, "alice", 91), "91"
	}
	out.offer = s.write(t, ws, by, "offer", alice, uid)
	if mode == "matching-offer" {
		// Observe a rename and reuse after the signed-in offer, while
		// the original assignment still governs.
		s.login(t, "rename", id, "april", 71)
		s.login(t, "reuse", id, "alice", 91)
		out.renamed = orchardTick()
	}
	out.accept = s.write(t, ws, b, "accept", bob, bID)
	var assignment struct {
		Offer    string `json:"offer_entry_hash"`
		Previous string `json:"previous_captain"`
	}
	get := s.request(t, b, "get")
	live, err := captain.NewStore(s.pool).Read(t.Context(), &id, orchard)
	if json.Unmarshal(out.accept.payload, &assignment) != nil || assignment.Offer != out.offer.row.EntryHash || assignment.Previous != alice ||
		get.Captain == nil || get.Captain.Subject != bob || get.Captain.Hash != out.accept.row.EntryHash || get.Pending != nil ||
		err != nil || live.State.Current == nil || live.State.Current.Subject != bob || live.State.Current.AssignedEntryHash != out.accept.row.EntryHash || live.State.PendingOffer != nil {
		t.Fatalf("%s handover did not install Bob: %+v, err=%v", mode, assignment, err)
	}
	owners := []interval{orchardOwner(ws)}
	workspaces := []*orchardWorkspace{ws}
	if mode == "matching-offer" {
		out.loss = s.write(t, ws, b, "relinquish", bob, "")
		other := next.id
		moved := orchardTick()
		owners[0].Until = moved
		second := orchardOwner(next)
		second.From = moved
		owners = append(owners, second)
		workspaces = append(workspaces, next)
		c := s.login(t, "c", other, "carol", 73)
		out.transfer = s.write(t, next, c, "claim", "github:carol", "73")
	}
	out.orchardHistory = s.freeze(t, owners, workspaces...)
	if !out.renamed.IsZero() {
		out.recordTimes(out.renamed)
	}
	for _, e := range []orchardEvent{out.claim, out.offer, out.accept, out.loss, out.transfer} {
		if e.row.Sequence != 0 {
			out.recordTimes(e.inside, e.after)
		}
	}
	return out
}

// Expected assignments come from committed writes, independently of the
// author of the act. A vacant or unproved seat must expose no assignment.
type orchardAct struct {
	act
	owner      uuid.UUID
	assignment captain.HistoryRow
	holder     string
	gap        captain.SeatGap
}

func orchardDecision(id, action, digest, next string, author int64, at time.Time, seat orchardEvent) orchardAct {
	c := comment{Issue: toolsIssue, ID: id, Body: "Captain decision " + action + " " + digest + " " + next,
		Author: forgeUser{"github", "forge.example", author, true}, At: at}
	return orchardAct{act: act{Current: c, Attested: c, Action: action, Digest: digest, Replacement: next,
		Explicit: true, TimeProven: true, Applicable: true}, owner: seat.row.AccountID, assignment: seat.row, holder: seat.subject}
}

func orchardApproval(id string, author int64, at time.Time, seat orchardEvent) orchardAct {
	return orchardDecision(id, "approve", toolsDigest, "", author, at, seat)
}

func (a orchardAct) withoutSeat(gap captain.SeatGap) orchardAct {
	a.assignment, a.holder, a.gap = captain.HistoryRow{}, "", gap
	return a
}

type orchardOutcome struct {
	manual bool
	live   map[string]UseClass
	gaps   []Reason
}

func orchardGrant() orchardOutcome { return orchardOutcome{manual: true, live: exactTools()} }

func orchardMissing(a orchardAct) orchardOutcome {
	return orchardOutcome{gaps: append(orchardSeatGaps(a), missingExact())}
}

func orchardSeatGaps(a orchardAct) []Reason {
	var gaps []Reason
	for _, code := range []string{"seat_interval", "seat_mark", "seat_subject", "holder_provider", "holder_host", "holder_id", "holder_verification"} {
		gaps = append(gaps, Reason{code, a.Current.ID})
	}
	if a.owner == uuid.Nil {
		gaps = append(gaps, Reason{"ownership", a.Current.ID})
	} else {
		gaps = append(gaps, Reason{"wrong_workspace", a.Current.ID})
	}
	if a.gap == captain.SeatOfferUnproven {
		gaps = append(gaps, Reason{"seat_offer_unproven", a.Current.ID})
	}
	return gaps
}

func (p *declarationProvider) checkOrchard(t *testing.T, acts []orchardAct, got map[string]Authority, want orchardOutcome) {
	t.Helper()
	if p.requests != 1 || len(p.results) != len(acts) {
		t.Fatalf("snapshot requests=%d resolutions=%d, want 1 and %d", p.requests, len(p.results), len(acts))
	}
	var reads []uuid.UUID
	for i, a := range acts {
		r := p.results[i]
		if a.owner != uuid.Nil && !slices.Contains(reads, a.owner) {
			reads = append(reads, a.owner)
		}
		if (a.owner == uuid.Nil && r.owner != (interval{})) || (a.owner != uuid.Nil && (!r.owner.Verified || r.owner.Workspace != a.owner.String())) {
			t.Errorf("comment %s: owner %+v, want %s", a.Current.ID, r.owner, a.owner)
		}
		if a.gap != "" {
			expectSeatGap(t, r, a.gap)
			continue
		}
		holderID := map[string]int64{"github:alice": 71, "github:bob": 72, "github:carol": 73}[a.holder]
		if r.assignment != a.assignment || r.gap != "" || !r.seat.covers(p.Repo, a.Current.At) || !r.seat.Unmarked ||
			r.seat.Workspace != a.owner.String() || r.seat.Subject != a.holder ||
			r.seat.Holder != (forgeUser{"github", "forge.example", holderID, true}) {
			t.Errorf("comment %s: got %+v, want assignment %+v", a.Current.ID, r, a.assignment)
		}
	}
	p.expectReads(t, reads...)
	checkProof(t, got["ADR-004"], want.manual, want.live, want.gaps...)
}

// A support act proves the unrelated declarations at an unaffected instant.
// Every tools decision is independent of those three statements.
func (h orchardHistory) check(t *testing.T, support *orchardAct, want orchardOutcome, decisions ...orchardAct) Result {
	t.Helper()
	repo := exampleRepository()
	snap := evidenceSnapshot{Repo: repo, At: h.cut, Authenticated: true, Independent: true,
		Catalog: approvedExample(t).Catalog, Designation: designation{repo, true, batchIssue},
		Issues: map[string]issueEvidence{batchIssue: {repo, true}}}
	for _, statement := range exampleStatements() {
		snap.Issues[statement.Issue] = issueEvidence{repo, true}
	}
	alternate(snap.Catalog, "a")
	alternate(snap.Catalog, "b")
	acts := slices.Clone(decisions)
	if support != nil {
		for _, id := range []string{"ADR-001", "ADR-002", "ADR-003"} {
			statement := exampleStatements()[id]
			a := *support
			a.Digest = putStatement(snap.Catalog, statement)
			a.Current.Issue, a.Current.ID, a.Current.Body = statement.Issue, id, "Approve "+a.Digest
			a.Attested = a.Current
			acts = append(acts, a)
		}
	}
	for _, a := range acts {
		snap.Acts = append(snap.Acts, a.act)
	}
	input := func() string {
		raw, err := json.Marshal([]any{snap, h.timeline, h.rows})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	before := input()
	original := slices.Clone(snap.Acts)
	q := Query{Index: exampleRequest(), Repository: exampleRepository(), Snapshot: h.cut, Paths: []string{db, "tools/report"}, ArtifactRevision: artifact}
	archive := loadExample(t)
	var first Result
	for pass := range 2 {
		p := &declarationProvider{evidenceSnapshot: snap, timeline: h.timeline, rows: h.rows}
		direct := VerifyAuthority(t.Context(), q.Repository, q.Snapshot, p, archive)
		p.checkOrchard(t, acts, direct, want)
		p = &declarationProvider{evidenceSnapshot: snap, timeline: h.timeline, rows: h.rows}
		r := Check(t.Context(), repodoc.Resolver{Fetcher: &recordingFetcher{files: readExample(t)}}, q, p)
		p.checkOrchard(t, acts, r.Authority, want)
		if !reflect.DeepEqual(direct, r.Authority) || input() != before || !slices.Equal(snap.Acts, original) {
			t.Fatal("consumers disagreed or changed pinned evidence")
		}
		view := r.Paths["tools/report"]
		clause := view.Clauses["ADR-004.inspect"]
		proof := direct["ADR-004"]
		state, credit := Withheld, Unmapped
		if want.manual {
			state, credit = Governing, Positive
		}
		if clause == nil || clause.Citation == nil || clause.State != state || view.Accounts["ADR-004"] != credit ||
			!maps.Equal(clause.Incomplete, proof.Incomplete) || !maps.Equal(clause.Conflict, proof.Conflict) {
			t.Fatalf("inspect conclusion %+v with %s, proof %+v", clause, view.Accounts["ADR-004"], proof)
		}
		if support != nil {
			src := r.Paths[db]
			if src.Complete != want.manual {
				t.Errorf("src coverage=%t, want %t", src.Complete, want.manual)
			}
			for _, id := range []string{store, keep, pack} {
				if c := src.Clauses[id]; c == nil || c.State != Governing || c.Citation == nil {
					t.Errorf("lost independent clause %s: %+v", id, c)
				}
			}
		}
		if pass == 0 {
			first = r
		} else if !reflect.DeepEqual(first.Authority, r.Authority) || !reflect.DeepEqual(first.Paths, r.Paths) || !reflect.DeepEqual(first.Markers, r.Markers) {
			t.Fatal("offline replay changed conclusions")
		}
	}
	return first
}

func (h orchardHistory) recordTimes(instants ...time.Time) {
	for _, at := range instants {
		h.timeline.Times[at] = actTiming{Clock: declarationClock(), Precision: time.Nanosecond}
	}
}

// Place one approval during both the verified and the otherwise identical
// proofless claim. Freeze separate cuts on either side of a later sign-in.
func recordOrchard(t *testing.T) (orchardSuccession, orchardHistory, orchardHistory) {
	t.Helper()
	s, closeServer := newOrchardServer(t)
	defer closeServer()
	id := s.tenant(t, "orchard", false, "alice")
	ws := s.observe(t, id)
	old := s.login(t, "legacy", id, "alice", 71)
	claim := s.write(t, ws, old, "claim", "github:alice", "")
	var fields struct {
		Verified bool `json:"claim_verified"`
	}
	if json.Unmarshal(claim.payload, &fields) != nil || !fields.Verified {
		t.Fatal("legacy session did not pass the predicate")
	}
	h := recordSuccession(t, "matching-offer")
	freeze := func() orchardHistory {
		history := s.freeze(t, []interval{orchardOwner(ws)}, ws)
		history.recordTimes(h.claim.after)
		return history
	}
	checkClaim := func(client orchardBrowser) {
		t.Helper()
		items := s.request(t, client, "get").History
		var committed bytes.Buffer
		if err := json.Compact(&committed, claim.payload); err != nil {
			t.Fatal(err)
		}
		if len(items) != 1 || items[0].Hash != claim.row.EntryHash || !bytes.Equal(items[0].Payload, committed.Bytes()) {
			t.Fatalf("GET history differs from committed claim %s: %+v", claim.row.EntryHash, items)
		}
	}
	checkClaim(old)
	before := freeze()
	fresh := s.login(t, "a", id, "alice", 71)
	repo := auth.NewPostgresRepository(s.pool)
	oldUser, oldSession, err := repo.Authenticate(t.Context(), old.session)
	if err != nil {
		t.Fatal(err)
	}
	newUser, newSession, err := repo.Authenticate(t.Context(), fresh.session)
	if err != nil || oldUser.ID != newUser.ID || oldSession.ID == newSession.ID ||
		oldSession.VerifiedForgeUser(oldUser) != (identity.ForgeUser{}) || !newSession.VerifiedForgeUser(newUser).Valid() {
		t.Fatalf("expected distinct sessions with only the new one verified: %v", err)
	}
	checkClaim(fresh)
	return h, before, freeze()
}

func (h orchardHistory) changeEvidence(id uuid.UUID, change func(*seatPartition)) orchardHistory {
	h.timeline.Partitions = maps.Clone(h.timeline.Partitions)
	p := h.timeline.Partitions[id]
	p.Marks = slices.Clone(p.Marks)
	p.Observations = maps.Clone(p.Observations)
	change(&p)
	h.timeline.Partitions[id] = p
	return h
}

func TestDeclarationCaptainHistory_Postgres(t *testing.T) {
	h, legacyBefore, legacyAfter := recordOrchard(t)
	a := orchardApproval("approval-a", 71, h.claim.after, h.claim)
	before := orchardApproval("before-assignment", 71, h.offer.after, h.claim)
	b := orchardApproval("approval-b", 72, h.accept.after, h.accept)
	c := orchardApproval("approval-c", 73, h.transfer.after, h.transfer)
	old := a.withoutSeat(captain.SeatIdentityUnproven)
	old.owner = uuid.MustParse(legacyBefore.timeline.Owners[0].Workspace)
	t.Run("approval", func(t *testing.T) {
		h.check(t, nil, orchardGrant(), a)
		h.check(t, &a, orchardGrant(), a)
	})
	t.Run("succession", func(t *testing.T) {
		t.Run("before", func(t *testing.T) { h.check(t, &a, orchardGrant(), before) })
		t.Run("after", func(t *testing.T) { h.check(t, &a, orchardGrant(), b) })
		t.Run("combined", func(t *testing.T) { h.check(t, &a, orchardGrant(), before, b) })
	})
	t.Run("matching-offer", func(t *testing.T) {
		h.check(t, &a, orchardGrant(), b)
	})
	for _, mode := range []string{"bearer-offer", "reused-login-offer", "trivial-origin"} {
		t.Run(mode, func(t *testing.T) {
			history := recordSuccession(t, mode)
			prior := orchardApproval("prior", 71, history.offer.after, history.claim)
			var support *orchardAct
			if mode == "trivial-origin" {
				prior = prior.withoutSeat(captain.SeatIdentityUnproven)
				history.check(t, nil, orchardMissing(prior), prior)
			} else {
				support = &prior
				history.check(t, support, orchardGrant(), prior)
			}
			for _, who := range []struct {
				name string
				id   int64
			}{{"successor", 72}, {"outgoing", 71}} {
				t.Run(who.name, func(t *testing.T) {
					act := orchardApproval(who.name, who.id, history.accept.after, history.accept).withoutSeat(captain.SeatOfferUnproven)
					history.check(t, support, orchardMissing(act), act)
				})
			}
		})
	}
	t.Run("no-proof", func(t *testing.T) {
		legacyBefore.check(t, nil, orchardMissing(old), old)
	})
	t.Run("wrong-partition", func(t *testing.T) {
		wrong := h.orchardHistory
		wrong.timeline.Owners = []interval{{Repo: exampleRepository(), Workspace: h.transfer.row.AccountID.String(), From: h.timeline.Owners[0].From, Verified: true}}
		decision := a.withoutSeat(captain.SeatVacant)
		decision.owner = h.transfer.row.AccountID
		wrong.check(t, &c, orchardMissing(decision), decision)
	})
	t.Run("inside", func(t *testing.T) {
		for _, user := range []int64{71, 72} {
			t.Run(fmt.Sprint(user), func(t *testing.T) {
				act := orchardApproval("inside", user, h.accept.inside, h.accept).withoutSeat(captain.SeatOrderUnknown)
				h.check(t, &a, orchardMissing(act), act)
			})
		}
	})
	for _, name := range []string{"missing-observation", "unknown-order"} {
		t.Run(name, func(t *testing.T) {
			history := h.changeEvidence(b.owner, func(p *seatPartition) {
				seq := h.accept.row.Sequence
				if name == "missing-observation" {
					delete(p.Observations, seq)
					return
				}
				o := p.Observations[seq]
				o.Observer.Known = false
				p.Observations[seq] = o
			})
			// An unbounded acceptance also affects earlier acts in
			// this partition. The next owner remains independent.
			outgoing := orchardApproval("outgoing", 71, h.accept.after, h.accept)
			for _, act := range []orchardAct{a, outgoing, b} {
				t.Run(act.Current.ID, func(t *testing.T) {
					decision := act.withoutSeat(captain.SeatOrderUnknown)
					history.check(t, &c, orchardMissing(decision), decision)
				})
			}
		})
	}
	for _, tc := range []struct {
		name   string
		status captain.MarkStatus
	}{
		{"unknown-mark", ""}, {"marked", captain.MarkUnproven},
	} {
		t.Run(tc.name, func(t *testing.T) {
			history := h.changeEvidence(b.owner, func(p *seatPartition) {
				p.Marks[1].Status = tc.status
			})
			decision := b.withoutSeat(captain.SeatMarkUnproven)
			history.check(t, &a, orchardMissing(decision), decision)
		})
	}
	t.Run("no-collector", func(t *testing.T) {
		history := h.orchardHistory
		history.timeline = seatTimeline{}
		decision := b.withoutSeat(captain.SeatOrderUnknown)
		decision.owner = uuid.Nil
		history.check(t, nil, orchardMissing(decision), decision)
	})
	t.Run("no-collector-with-act-time", func(t *testing.T) {
		history := h.changeEvidence(b.owner, func(p *seatPartition) {
			p.Observations, p.Marks = nil, nil
		})
		decision := b.withoutSeat(captain.SeatOrderUnknown)
		history.check(t, &c, orchardMissing(decision), decision)
	})
	t.Run("other-author", func(t *testing.T) {
		decision := old
		decision.Current.Author.ID = 72
		decision.Attested = decision.Current
		legacyAfter.check(t, nil, orchardMissing(decision), decision)
	})
	t.Run("fresh-login", func(t *testing.T) {
		if !legacyBefore.cut.Before(legacyAfter.cut) || !reflect.DeepEqual(legacyBefore.rows, legacyAfter.rows) ||
			!bytes.Equal(legacyBefore.rows[old.owner][0].Payload, legacyAfter.rows[old.owner][0].Payload) {
			t.Fatal("fresh sign-in changed the legacy row, payload or chain hash")
		}
		first := legacyBefore.check(t, nil, orchardMissing(old), old)
		second := legacyAfter.check(t, nil, orchardMissing(old), old)
		if !reflect.DeepEqual(first.Authority, second.Authority) || !reflect.DeepEqual(first.Paths, second.Paths) {
			t.Fatal("fresh sign-in changed historical declaration result")
		}
	})

	t.Run("loss", func(t *testing.T) {
		decision := orchardApproval("vacancy", 72, h.loss.after, h.accept).withoutSeat(captain.SeatVacant)
		h.check(t, &a, orchardMissing(decision), decision)
	})
	x, y := alternate(Catalog{}, "a"), alternate(Catalog{}, "b")
	competing := orchardDecision("other", "approve", x, "", 71, h.offer.after, h.claim)
	absent := orchardOutcome{gaps: []Reason{missingExact()}}
	t.Run("ownership-change", func(t *testing.T) {
		t.Run("withdrawal", func(t *testing.T) {
			withdraw := orchardDecision("new-owner", "withdraw", toolsDigest, "", 73, h.transfer.after, h.transfer)
			h.check(t, &a, absent, a, withdraw)
		})
		replace := orchardDecision("new-owner", "replace", x, toolsDigest, 73, h.transfer.after, h.transfer)
		t.Run("replacement", func(t *testing.T) { h.check(t, &a, orchardGrant(), competing, replace) })
		t.Run("fresh-claim", func(t *testing.T) { h.check(t, &a, orchardGrant(), c) })
	})
	for _, name := range []string{"wrong-host-same-id", "unverified-author", "product-only"} {
		t.Run(name, func(t *testing.T) {
			decision := a
			var code string
			switch name {
			case "wrong-host-same-id":
				decision.Current.Author.Host = "mirror.example"
				code = "actor_host"
			case "unverified-author":
				decision.Current.Author.Verified = false
				code = "actor_verification"
			case "product-only":
				decision.Action = "product"
				decision.Current.Body = "Product approval " + toolsDigest
				code = "invalid_action"
			}
			decision.Attested = decision.Current
			h.check(t, &a, orchardOutcome{gaps: []Reason{missingExact(), {code, decision.Current.ID}}}, decision)
		})
	}
	t.Run("reused-login-author", func(t *testing.T) {
		outsider := orchardApproval("reused", 91, h.renamed, h.claim)
		h.check(t, &a, absent, outsider)
	})
	t.Run("renamed-same-id", func(t *testing.T) {
		renamed := orchardApproval("renamed", 71, h.renamed, h.claim)
		h.check(t, &a, orchardGrant(), renamed)
	})
	t.Run("outsider-during-other-tenure", func(t *testing.T) {
		t.Run("before", func(t *testing.T) {
			h.check(t, &a, absent, orchardApproval("early-b", 72, h.offer.after, h.claim))
		})
		t.Run("after", func(t *testing.T) {
			h.check(t, &a, absent, orchardApproval("late-a", 71, h.accept.after, h.accept))
		})
	})
	withdraw := orchardDecision("withdraw", "withdraw", toolsDigest, "", 72, h.accept.after, h.accept)
	replace := orchardDecision("replace", "replace", x, toolsDigest, 72, h.accept.after, h.accept)
	t.Run("withdrawal", func(t *testing.T) {
		h.check(t, &a, absent, a, withdraw)
	})
	t.Run("replacement", func(t *testing.T) {
		h.check(t, &a, orchardGrant(), competing, replace)
	})
	onlyCompetitor := orchardOutcome{live: map[string]UseClass{x: Competitor}, gaps: []Reason{missingExact()}}
	for _, mode := range []string{"wrong-issue", "wrong-displaced-digest"} {
		t.Run(mode, func(t *testing.T) {
			for _, change := range []orchardAct{withdraw, replace} {
				t.Run(change.Action, func(t *testing.T) {
					if mode == "wrong-issue" {
						change.Current.Issue = batchIssue
					} else {
						change.Current.Body = strings.Replace(change.Current.Body, change.Digest, y, 1)
						change.Digest = y
					}
					change.Attested = change.Current
					if change.Action == "withdraw" {
						h.check(t, &a, orchardGrant(), a, change)
					} else {
						h.check(t, &a, onlyCompetitor, competing, change)
					}
				})
			}
		})
	}
	t.Run("edit", func(t *testing.T) {
		for _, author := range []int64{71, 72} {
			written := orchardApproval("edited", author, h.claim.after, h.claim)
			first, last := orchardGrant(), absent
			if author == 72 {
				first, last = last, first
			}
			t.Run(fmt.Sprintf("%d-written", author), func(t *testing.T) {
				h.check(t, &a, first, written)
			})
			edited := written
			edited.Current.Edited, edited.EditsVerified = true, true
			edited.Current.At = h.offer.after
			edited.Attested = edited.Current
			t.Run(fmt.Sprintf("%d-before", author), func(t *testing.T) {
				h.check(t, &a, first, edited)
			})
			// Same current version and attestation, varying only the edit
			// instant across the observed change of holder.
			edited.Current.At, edited.Attested.At = h.accept.after, h.accept.after
			edited.assignment, edited.holder = h.accept.row, h.accept.subject
			t.Run(fmt.Sprintf("%d-after", author), func(t *testing.T) {
				h.check(t, &a, last, edited)
			})
		}
	})
	t.Run("unknown-edit-authorship", func(t *testing.T) {
		edited := b
		edited.Current.Edited, edited.Attested.Edited = true, true
		h.check(t, &a, orchardOutcome{gaps: []Reason{missingExact(), {"edit_authorship", edited.Current.ID}}}, edited)
	})
	testOrchardGaps(t, x)
	t.Run("conflict", func(t *testing.T) {
		h.check(t, &a, orchardOutcome{live: map[string]UseClass{x: Competitor, toolsDigest: Exact}}, competing, b)
	})
}

// Only the accepting browser lacks evidence. Leave the proven grantor,
// offer, independent clocks, marks and the acting comment author intact.
func testOrchardGaps(t *testing.T, competitor string) {
	t.Helper()
	h := recordSuccession(t, "unverified-seat")
	a := orchardApproval("approval-a", 71, h.claim.after, h.claim)
	b := orchardApproval("approval-b", 72, h.accept.after, h.accept).withoutSeat(captain.SeatIdentityUnproven)
	t.Run("unverified-seat", func(t *testing.T) {
		t.Run("successor", func(t *testing.T) { h.check(t, &a, orchardMissing(b), b) })
		outgoing := orchardApproval("outgoing", 71, h.accept.after, h.accept).withoutSeat(captain.SeatIdentityUnproven)
		t.Run("outgoing", func(t *testing.T) { h.check(t, &a, orchardMissing(outgoing), outgoing) })
	})
	t.Run("approval-gap", func(t *testing.T) {
		h.check(t, &a, orchardMissing(b), b)
	})
	t.Run("withdrawal-gap", func(t *testing.T) {
		w := orchardDecision("withdraw", "withdraw", toolsDigest, "", 72, h.accept.after, h.accept).withoutSeat(captain.SeatIdentityUnproven)
		h.check(t, &a, orchardOutcome{live: exactTools(), gaps: orchardSeatGaps(w)}, a, w)
	})
	t.Run("replacement-gap", func(t *testing.T) {
		prior := orchardDecision("other", "approve", competitor, "", 71, h.offer.after, h.claim)
		r := orchardDecision("replace", "replace", competitor, toolsDigest, 72, h.accept.after, h.accept).withoutSeat(captain.SeatIdentityUnproven)
		want := orchardMissing(r)
		want.live = map[string]UseClass{competitor: Competitor}
		h.check(t, &a, want, prior, r)
	})
	t.Run("edit-gap", func(t *testing.T) {
		edited := b
		edited.Current.Edited, edited.Attested.Edited, edited.EditsVerified = true, true, true
		h.check(t, &a, orchardMissing(edited), edited)
	})
}
