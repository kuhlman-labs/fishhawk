package server

import (
	"bufio"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kuhlman-labs/fishhawk/backend/internal/allstop"
	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captain"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mcpserver"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pushnotify"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/signing"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// Cross-boundary handler tests for the officer of the watch's all-stop verbs
// (#6185, slice 6) on REAL Postgres stores: the seat, all-stop, run, audit,
// token, signing and crew-message stores, and the REAL Mailbox.Send (the
// default watchCrewSend), so every recipient-visible observation is read back
// from what a tenant can actually read. The minted journeys use Handler()
// throughout. Store and restricted-role tests can call a handler directly.

const watchAllStopE2ERepo = "acme/watch-e2e"

type watchAllStopE2E struct {
	t      *testing.T
	pool   *pgxpool.Pool
	dbURL  string
	s      *Server
	store  *allstop.Store
	seats  *watchseat.PostgresRepository
	tokens apitoken.Repository
	runs   *audiencePG
}

// newWatchAllStopE2E wires a server on one admin pool with every store the
// acts and the tenant reads touch, the real crew mailbox included.
func newWatchAllStopE2E(t *testing.T) *watchAllStopE2E {
	t.Helper()
	dbURL := pgtest.NewURL(t)
	pool, err := postgres.Connect(context.Background(), dbURL)
	if err != nil {
		t.Fatalf("setup: connect: %v", err)
	}
	t.Cleanup(pool.Close)
	f := &watchAllStopE2E{t: t, pool: pool, dbURL: dbURL, store: allstop.NewStore(pool),
		seats: watchseat.NewPostgresRepository(pool), tokens: apitoken.NewPostgresRepository(pool)}
	f.runs = newAudiencePGOn(t, pool)
	f.runs.repo = watchAllStopE2ERepo
	f.s = New(f.config(pool))
	t.Cleanup(func() { f.drain() })
	return f
}

func (f *watchAllStopE2E) config(pool *pgxpool.Pool) Config {
	return Config{Addr: "127.0.0.1:0", AllStopStore: allstop.NewStore(pool), WatchSeatRepo: watchseat.NewPostgresRepository(pool),
		RunRepo: run.NewPostgresRepository(pool), AuditRepo: audit.NewPostgresRepository(pool),
		AuditSequence: audit.NewSequenceReader(pool), CrewMailbox: crewmessage.NewMailbox(pool, 0),
		SigningRepo: signing.NewPostgresRepository(pool), APITokenRepo: apitoken.NewPostgresRepository(pool),
		CaptainStore: captain.NewStore(pool)}
}

// seatWithToken attaches an untenanted all_stop seat on repo and returns it
// with the plaintext of its minted watch token.
func (f *watchAllStopE2E) seatWithToken(repo string) (watchseat.Seat, string) {
	f.t.Helper()
	return f.seatWithScopes(repo, 1, "read:runs", "write:runs")
}

func (f *watchAllStopE2E) seatWithScopes(repo string, captainSeq int64, scopes ...string) (watchseat.Seat, string) {
	f.t.Helper()
	tok, err := f.tokens.Issue(context.Background(), watchseat.SubjectPrefix+repo, scopes)
	if err != nil {
		f.t.Fatalf("issue: %v", err)
	}
	seat, err := f.seats.Attach(context.Background(), watchseat.AttachParams{Repository: repo,
		Grants: []string{watchseat.GrantAllStop}, TokenID: tok.ID.String(), AttachedBy: "github:captain",
		CaptainSubject: "github:captain", CaptainSequence: captainSeq, ProofBasis: "test"})
	if err != nil {
		f.t.Fatalf("attach: %v", err)
	}
	return seat, tok.PlainText
}

// act drives an all-stop verb handler on srv as the seat (seat and identity
// on the context for isolated store tests) and waits for the
// detached notice delivery.
func (f *watchAllStopE2E) act(srv *Server, seat watchseat.Seat, target, body string) *httptest.ResponseRecorder {
	f.t.Helper()
	req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
	id := Identity{Subject: seat.Subject(), TokenID: seat.TokenID, AccountID: seat.AccountID, Scopes: []string{"read:runs", "write:runs"}}
	req = req.WithContext(withWatchSeat(context.WithValue(req.Context(), ctxKeyIdentity, id), &seat))
	w := httptest.NewRecorder()
	if strings.HasSuffix(target, "/engage") {
		srv.handleAllStopEngage(w, req)
	} else {
		srv.handleAllStopRelease(w, req)
	}
	drainWatchAllStop(srv)
	return w
}

func (f *watchAllStopE2E) engage(seat watchseat.Seat, reason string, hours float64) (allStopVerbResponse, time.Time) {
	f.t.Helper()
	exp := time.Now().Add(time.Duration(hours * float64(time.Hour))).UTC().Truncate(time.Second)
	body := `{"repo":"` + seat.Repository + `","reason":"` + reason + `","expires_at":"` + exp.Format(time.RFC3339) + `"}`
	w := f.act(f.s, seat, "/v0/all-stop/engage", body)
	if w.Code != http.StatusOK {
		f.t.Fatalf("watch engage = %d %s", w.Code, w.Body.String())
	}
	var resp allStopVerbResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		f.t.Fatal(err)
	}
	return resp, exp
}

// humanEngage engages a human stop through the handler as subject in
// account ("" = untenanted).
func (f *watchAllStopE2E) humanEngage(repo, subject, account string) string {
	f.t.Helper()
	w := serveAllStop(f.t, f.s, http.MethodPost, "/v0/all-stop/engage", engageBody(repo, "human hold"), allStopHuman(subject, account))
	if w.Code != http.StatusOK {
		f.t.Fatalf("human engage = %d %s", w.Code, w.Body.String())
	}
	var resp allStopVerbResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	return resp.Stop.StopID
}

func (f *watchAllStopE2E) account() uuid.UUID {
	f.t.Helper()
	return seedPGAccount(f.t, f.pool)
}

func (f *watchAllStopE2E) bearer(subject string, account *uuid.UUID, scopes ...string) string {
	f.t.Helper()
	var (
		tok *apitoken.Token
		err error
	)
	if account == nil {
		tok, err = f.tokens.Issue(context.Background(), subject, scopes)
	} else {
		tok, err = f.tokens.IssueForAccount(context.Background(), subject, scopes, account.String())
	}
	if err != nil {
		f.t.Fatalf("issue %s: %v", subject, err)
	}
	return tok.PlainText
}

// get reads path through the full Handler (bearer auth, the watch fence,
// the route) with bearer.
func (f *watchAllStopE2E) get(path, bearer string) *httptest.ResponseRecorder {
	f.t.Helper()
	return f.do(http.MethodGet, path, bearer, "")
}

func (f *watchAllStopE2E) drain() {
	drainWatchAllStop(f.s)
}

func (f *watchAllStopE2E) do(method, path, bearer, body string) *httptest.ResponseRecorder {
	f.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+bearer)
	w := httptest.NewRecorder()
	f.s.Handler().ServeHTTP(w, req)
	f.drain()
	return w
}

func (f *watchAllStopE2E) count(sql string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		f.t.Fatalf("count: %v", err)
	}
	return n
}

// committedRow reads the newest committed row of category (sequence and
// payload) through the admin pool.
func (f *watchAllStopE2E) committedRow(category string) (int64, map[string]any) {
	f.t.Helper()
	var (
		seq int64
		raw []byte
	)
	if err := f.pool.QueryRow(context.Background(),
		`SELECT sequence, payload FROM audit_entries WHERE category = $1 ORDER BY sequence DESC LIMIT 1`, category).Scan(&seq, &raw); err != nil {
		f.t.Fatalf("read committed %s row: %v", category, err)
	}
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return seq, m
}

// noticeCrewSequence is the crew_sequence of recipient's SENT watch notice
// for the act at actSeq (0 when none was sent).
func (f *watchAllStopE2E) noticeCrewSequence(recipient uuid.UUID, actSeq int64) int64 {
	f.t.Helper()
	var seq int64
	err := f.pool.QueryRow(context.Background(), `SELECT COALESCE(MAX((payload->>'crew_sequence')::bigint), 0) FROM audit_entries
		WHERE run_id = $1 AND category = $2 AND payload->>'phase' = 'sent' AND (payload->>'act_sequence')::bigint = $3`,
		recipient, CategoryWatchActNotice, actSeq).Scan(&seq)
	if err != nil {
		f.t.Fatalf("read notice: %v", err)
	}
	return seq
}

func e2eDecode(t *testing.T, w *httptest.ResponseRecorder, v any) {
	t.Helper()
	if err := json.Unmarshal(w.Body.Bytes(), v); err != nil {
		t.Fatalf("decode %s: %v", w.Body.String(), err)
	}
}

func setAudiencePageLimit(t *testing.T, n int) {
	prev := watchAudiencePageLimit
	watchAudiencePageLimit = n
	t.Cleanup(func() { watchAudiencePageLimit = prev })
}

// TestWatchAllStopE2E_ConfiguredBoundChangesResult: the server's configured
// bound decides the same request: a 30h watch engage is refused 400
// watch_all_stop_expiry_too_far under the default 24h, and admitted under a
// configured 48h.
func TestWatchAllStopE2E_ConfiguredBoundChangesResult(t *testing.T) {
	f := newWatchAllStopE2E(t)
	seat, _ := f.seatWithToken(watchAllStopE2ERepo)
	body := watchEngageBody(watchAllStopE2ERepo, inHours(30))
	w := f.act(f.s, seat, "/v0/all-stop/engage", body)
	if w.Code != http.StatusBadRequest || allStopErrCode(t, w) != "watch_all_stop_expiry_too_far" {
		t.Fatalf("default bound: = %d %s; want 400 watch_all_stop_expiry_too_far", w.Code, w.Body.String())
	}
	cfg := f.config(f.pool)
	cfg.WatchAllStopMaxExpiry = 48 * time.Hour
	w = f.act(New(cfg), seat, "/v0/all-stop/engage", body)
	if w.Code != http.StatusOK {
		t.Fatalf("configured 48h: = %d %s; want 200", w.Code, w.Body.String())
	}
	if n := f.count(`SELECT count(*) FROM audit_entries WHERE category = $1`, allstop.CategoryEngaged); n != 1 {
		t.Fatalf("engaged rows = %d, want 1 (the admitted request only)", n)
	}
}

// Mint through the same captain and token endpoints as the launcher. Seed
// a sitting captain for nested coordinates or an isolated tenant partition.
func (f *watchAllStopE2E) mint(repo string, acct *uuid.UUID) (watchSeatAttachResponse, string) {
	f.t.Helper()
	capToken := f.seatCaptain(repo, acct)
	return f.attach(repo, capToken), capToken
}

func (f *watchAllStopE2E) seatCaptain(repo string, acct *uuid.UUID) string {
	t := f.t
	t.Helper()
	capToken := f.bearer("github:captain", acct, "write:approvals", "write:runs", "read:runs", "read:audit")
	if acct == nil && strings.Count(repo, "/") == 1 {
		withRepoRule(f.s, trivialSpec)
		cp := &captainPG{pool: f.pool}
		cp.seedRunSpec(t, repo, trivialSpec)
		w := f.do("POST", "/v0/captain/claim", capToken, `{"repo":"`+repo+`"}`)
		if w.Code != 200 {
			t.Fatalf("claim: %d %s", w.Code, w.Body)
		}
	} else {
		kind, subject := audit.ActorUser, "github:captain"
		raw, _ := json.Marshal(map[string]any{"repo": repo, "subject": subject, "identity_verified": true})
		if _, err := audit.NewPostgresRepository(f.pool).AppendGlobalChained(t.Context(), audit.GlobalChainAppendParams{
			Timestamp: time.Now().UTC(), Category: captain.CategoryAssigned, ActorKind: &kind, ActorSubject: &subject, Payload: raw, AccountID: acct,
		}); err != nil {
			t.Fatal(err)
		}
	}
	return capToken
}

func (f *watchAllStopE2E) attach(repo, capToken string) watchSeatAttachResponse {
	f.t.Helper()
	w := f.do("POST", "/v0/watch-seats", capToken, `{"repository":"`+repo+`","grant":["all_stop"]}`)
	if w.Code != http.StatusCreated {
		f.t.Fatalf("attach: %d %s", w.Code, w.Body)
	}
	var seat watchSeatAttachResponse
	if err := json.Unmarshal(w.Body.Bytes(), &seat); err != nil || seat.Token == "" || seat.Seat.SeatSubject != "watch/"+repo {
		f.t.Fatalf("mint seat for %s: %v", repo, err)
	}
	return seat
}

func (f *watchAllStopE2E) mcpHTTP() *mcpFixture {
	mf := newMCPFixture(f.t, func(cfg *Config) {
		pg := f.config(f.pool)
		pg.Addr, pg.MCPSelfURL, pg.MCPServerFactory = cfg.Addr, cfg.MCPSelfURL, cfg.MCPServerFactory
		*cfg = pg
	})
	f.s = mf.server
	return mf
}

func (f *watchAllStopE2E) push() (*gatedPushSink, *pushnotify.Dispatcher) {
	sink := &gatedPushSink{name: "webhook"}
	d := realPushRouter(f.t, f.s, audit.NewPostgresRepository(f.pool), sink, pushnotify.Options{})
	f.t.Cleanup(func() {
		f.drain()
		if err := d.Close(context.Background()); err != nil {
			f.t.Error(err)
		}
	})
	return sink, d
}

func (f *watchAllStopE2E) verb(tok, action, body string) allStopVerbResponse {
	f.t.Helper()
	w := f.do("POST", "/v0/all-stop/"+action, tok, body)
	if w.Code != 200 {
		f.t.Fatalf("%s = %d %s", action, w.Code, w.Body)
	}
	var out allStopVerbResponse
	e2eDecode(f.t, w, &out)
	return out
}

func (f *watchAllStopE2E) status(tok, repo string) allStopStatusResponse {
	f.t.Helper()
	w := f.get("/v0/all-stop?repo="+url.QueryEscape(repo), tok)
	if w.Code != 200 {
		f.t.Fatalf("status = %d %s", w.Code, w.Body)
	}
	var out allStopStatusResponse
	e2eDecode(f.t, w, &out)
	return out
}

// Follow the actual claim -> sent -> crew row -> pager -> push claim links.
func (f *watchAllStopE2E) assertPage(tok string, acct *uuid.UUID, eng allStopVerbResponse, kind, outcome string) int64 {
	t := f.t
	t.Helper()
	key := fmt.Sprintf("all-stop:%d:%s", eng.AuditSequence, kind)
	var seq int64
	var raw []byte
	err := f.pool.QueryRow(t.Context(), `SELECT crew.sequence, crew.payload->'message'
		FROM audit_entries c JOIN audit_entries s ON (s.payload->>'claim_sequence')::bigint=c.sequence
		JOIN audit_entries crew ON (s.payload->>'crew_sequence')::bigint=crew.sequence
		WHERE c.category=$1 AND s.category=$1 AND crew.category=$2 AND c.payload->>'phase'='claimed'
		AND s.payload->>'phase'='sent' AND c.payload->>'dedupe_key'=$3 AND s.payload->>'dedupe_key'=$3
		AND c.run_id IS NULL AND s.run_id IS NULL AND crew.run_id IS NULL
		AND c.account_id IS NOT DISTINCT FROM $4::uuid AND s.account_id IS NOT DISTINCT FROM $4::uuid
		AND crew.account_id IS NOT DISTINCT FROM $4::uuid`, allstop.CategoryWatchPage, crewmessage.CategorySent, key, acct).Scan(&seq, &raw)
	if err != nil {
		t.Fatalf("%s missing durable handoff: %v", key, err)
	}
	msg, err := crewmessage.Parse(raw)
	if err != nil || msg.SenderRole != "watch" || msg.RecipientRole != "captain" || msg.Type != "escalation" || msg.Anchor.Repository != eng.Repo ||
		len(msg.Evidence) != 1 || msg.Evidence[0].Kind != "audit_entry" || msg.Evidence[0].Ref != fmt.Sprint(eng.AuditSequence) ||
		!strings.Contains(msg.Payload.Summary, key) || !strings.Contains(msg.Payload.Summary, eng.Stop.StopID) {
		t.Fatalf("wrong captain escalation for %s: %s (%v)", key, raw, err)
	}
	w := f.get(seqPath(seq), tok)
	if w.Code != 200 || !strings.Contains(w.Body.String(), key) {
		t.Fatalf("captain GET %d = %d %s", seq, w.Code, w.Body)
	}
	pg := &escalationPagePG{watchPG: &watchPG{t: t, pool: f.pool}}
	pages, claims := pg.pageRows(seq), pg.claimSequences(seq)
	if len(pages) != 1 || pages[0].Repository != eng.Repo || pages[0].Outcome != outcome ||
		(outcome == "paged" && (pages[0].CaptainSubject != "github:captain" || len(claims) != 1 || !slices.Equal(pages[0].ClaimSequences, claims))) {
		t.Fatalf("page %d = %+v, claims %v, want %s", seq, pages, claims, outcome)
	}
	return seq
}

func (f *watchAllStopE2E) assertAudience(seat watchSeatView, act allStopVerbResponse, category string, exp time.Time, recipients map[uuid.UUID]string) {
	t := f.t
	t.Helper()
	seq, row := f.committedRow(category)
	runs := noticeRunsOf(row)
	listed, _ := row["notice_runs"].([]any)
	if len(listed) != len(recipients) || seq != act.AuditSequence || row["seat_id"] != seat.SeatID || row["seat_generation"] != float64(seat.Generation) || row["stop_id"] != act.Stop.StopID || len(runs) != len(recipients) {
		t.Fatalf("wrong committed %s: %v", category, row)
	}
	rule := allStopReleaseRuleWatch
	if category == allstop.CategoryReleased {
		rule = watchAllStopReleasedRule
		if row["releaser_subject"] != seat.SeatSubject || row["release_basis"] != "owner" || row["identity_verified"] != true || row["acknowledgment"] != act.Acknowledgment || row["stop_expires_at"] != exp.Format(time.RFC3339Nano) {
			t.Fatalf("release: %v", row)
		}
	} else if row["owner_subject"] != seat.SeatSubject || row["expires_at"] != exp.Format(time.RFC3339Nano) {
		t.Fatalf("engage: %v", row)
	}
	for rcpt, tok := range recipients {
		if !runs[rcpt.String()] {
			t.Fatalf("%s audience %v misses %s", category, runs, rcpt)
		}
		var others []uuid.UUID
		for other := range recipients {
			if other != rcpt {
				others = append(others, other)
			}
		}
		f.assertNoticeAs(tok, rcpt, seq, act.Stop.StopID, exp, rule, "watch hold", others...)
	}
}

func TestWatchAllStopE2E_MintedSeatLifecycle(t *testing.T) {
	f := newWatchAllStopE2E(t)
	const repo = watchAllStopE2ERepo
	seat, capToken := f.mint(repo, nil)
	sink, d := f.push()
	a, b := f.account(), f.account()
	ra := f.runs.createRuns(t, 1, &a, run.StateRunning)[0]
	rb := f.runs.createRuns(t, 1, &b, run.StatePending)[0]
	rn := f.runs.createRuns(t, 1, nil, run.StateRunning)[0]
	f.runs.createRuns(t, 1, nil, run.StateSucceeded)
	f.runs.createRunsIn(t, "acme/other", 1, nil, run.StateRunning)
	recipients := map[uuid.UUID]string{ra: f.bearer("github:a", &a, "read:audit"), rb: f.bearer("github:b", &b, "read:audit"), rn: capToken}
	now := time.Date(2040, 1, 1, 1, 0, 0, 0, time.UTC)
	f.s.nowFunc = func() time.Time { return now }
	exp := now.Add(time.Hour)
	eng := f.verb(seat.Token, "engage", watchEngageBody(repo, &exp))
	st := f.status(seat.Token, repo)
	if !eng.Frozen || eng.Repo != repo || !eng.Stop.EngagedAt.Equal(now) || !st.Frozen || len(st.Stops) != 1 || st.Stops[0].StopID != eng.Stop.StopID ||
		st.Stops[0].Expired || st.Stops[0].ExpiresAt == nil || !st.Stops[0].ExpiresAt.Equal(exp) || st.Stops[0].OwnerSubject != seat.Seat.SeatSubject {
		t.Fatalf("engage=%+v status=%+v", eng, st)
	}
	f.assertAudience(seat.Seat, eng, allstop.CategoryEngaged, exp, recipients)
	page := f.assertPage(capToken, nil, eng, "engage", "paged")
	f.runs.setState(t, ra, run.StateSucceeded)
	newRun := f.runs.createRuns(t, 1, &a, run.StateRunning)[0]
	recipients[newRun] = recipients[ra]
	delete(recipients, ra)
	now = now.Add(10 * time.Minute)
	const ack = "acknowledged after checking the queue"
	rel := f.verb(seat.Token, "release", `{"repo":"`+repo+`","stop_id":"`+eng.Stop.StopID+`","acknowledgment":"`+ack+`"}`)
	st = f.status(seat.Token, repo)
	if rel.Frozen || rel.Stop.StopID != eng.Stop.StopID || rel.Stop.ExpiresAt == nil || !rel.Stop.ExpiresAt.Equal(exp) || rel.StopReason != "watch hold" ||
		rel.Acknowledgment != ack || rel.NoticeTo != seat.Seat.SeatSubject || rel.ReleaseBasis != "owner" || rel.IdentityVerified == nil || !*rel.IdentityVerified ||
		rel.CrossPartition == nil || *rel.CrossPartition || st.Frozen || len(st.Stops) != 0 || len(st.Notices) != 1 || !st.Notices[0].ReleasedAt.Equal(now) {
		t.Fatalf("release=%+v status=%+v", rel, st)
	}
	f.assertAudience(seat.Seat, rel, allstop.CategoryReleased, exp, recipients)
	if err := d.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	ev := sink.delivered()
	if len(ev) != 1 || pushnotify.DeliveryID(ev[0]) != "global:"+fmt.Sprint(page) || ev[0].Repo != repo || ev[0].Captain != "github:captain" ||
		f.count("SELECT count(*) FROM audit_entries WHERE category=$1", allstop.CategoryWatchPage) != 2 ||
		f.count("SELECT count(*) FROM audit_entries WHERE category=$1", crewmessage.CategorySent) != 7 {
		t.Fatalf("want one captain engagement and six run notices, pushes=%v", ev)
	}
}

func TestWatchAllStopE2E_MintedMCP(t *testing.T) {
	for _, repo := range []string{watchAllStopE2ERepo, "group/sub/project"} {
		t.Run(repo, func(t *testing.T) {
			f := newWatchAllStopE2E(t)
			mf := f.mcpHTTP()
			seat, _ := f.mint(repo, nil)
			// Both validators must allow the exact coordinate on all actions.
			for _, transport := range []string{"http", "stdio"} {
				t.Run(transport, func(t *testing.T) {
					call := func(args map[string]any) mcpserver.AllStopOutput {
						t.Helper()
						args["repo"] = repo
						var raw []byte
						if transport == "http" {
							failed, data, text := wpgToolResult(t, mf, seat.Token, callToolBody(1, "fishhawk_all_stop", args))
							if failed {
								t.Fatalf("tool %v: %s", args, text)
							}
							raw = data
						} else {
							raw = allStopOverMCP(t, mf.ts, seat.Token, args)
						}
						f.drain()
						var out mcpserver.AllStopOutput
						if err := json.Unmarshal(raw, &out); err != nil || out.Repo != repo || out.Action != args["action"] {
							t.Fatalf("%v result %s: %v", args, raw, err)
						}
						return out
					}
					eng := call(map[string]any{"action": "engage", "reason": "watch hold", "expires_at": inHours(1).UTC().Format(time.RFC3339)})
					if !eng.Frozen || eng.Stop == nil || eng.Stop.StopID == "" || eng.AuditSequence == 0 {
						t.Fatalf("engage: %+v", eng)
					}
					st := call(map[string]any{"action": "status"})
					if !st.Frozen || len(st.Stops) != 1 || st.Stops[0].StopID != eng.Stop.StopID || st.ReleaseBy == nil {
						t.Fatalf("status: %+v", st)
					}
					rel := call(map[string]any{"action": "release", "stop_id": eng.Stop.StopID, "acknowledgment": "reviewed"})
					if rel.Frozen || rel.Stop == nil || rel.Stop.StopID != eng.Stop.StopID || rel.ReleaseBasis != "owner" || rel.Acknowledgment != "reviewed" || rel.AuditSequence <= eng.AuditSequence {
						t.Fatalf("release: %+v", rel)
					}
					if f.status(seat.Token, repo).Frozen {
						t.Fatal("stop still engaged")
					}
				})
			}
			if f.count("SELECT count(*) FROM audit_entries WHERE category='watch_action_refused'") != 0 ||
				f.count("SELECT count(*) FROM audit_entries WHERE category=$1 AND payload->>'phase'='sent'", allstop.CategoryWatchPage) != 2 {
				t.Fatal("want two engagement pages and no refusals")
			}
		})
	}
}

func TestWatchAllStopE2E_MintedLeaseRefusals(t *testing.T) {
	f := newWatchAllStopE2E(t)
	mf := f.mcpHTTP()
	acct := f.account()
	const repo = watchAllStopE2ERepo
	f.runs.createRuns(t, 1, &acct, run.StateRunning)
	seat, capToken := f.mint(repo, &acct)
	eng := f.verb(seat.Token, "engage", watchEngageBody(repo, inHours(1)))
	f.assertPage(capToken, &acct, eng, "engage", "no_channel")
	body := releaseBody(repo, eng.Stop.StopID)
	queue := &mcqFaultStore{activeBases: func() ([]mergequeue.Base, error) { return nil, nil }}
	f.s.cfg.MergeQueue = queue
	for _, tc := range []struct {
		code, hint string
		status     int
	}{
		{"watch_all_stop_release_charter_lease", "ask an authorized human with captain tier", 403},
		{"charter_lease_unverifiable", "check lease status before retrying", 503},
	} {
		f.s.cfg.CharterLeases = leaseReadFunc(func(context.Context, pgx.Tx, *uuid.UUID, string) (bool, error) {
			if tc.status == 403 {
				return true, nil
			}
			return false, fmt.Errorf("private-db lease-secret %s", acct)
		})
		for _, transport := range []string{"REST", "MCP"} {
			before := f.lastSequence()
			var answer string
			if transport == "REST" {
				w := f.do("POST", "/v0/all-stop/release", seat.Token, body)
				if w.Code != tc.status || allStopErrCode(t, w) != tc.code {
					t.Fatalf("release: %d %s", w.Code, w.Body)
				}
				answer = w.Body.String()
			} else {
				failed, data, text := wpgToolResult(t, mf, seat.Token, callToolBody(1, "fishhawk_all_stop", map[string]any{"action": "release", "repo": repo, "stop_id": eng.Stop.StopID, "acknowledgment": "reviewed"}))
				if !failed || !strings.Contains(text, tc.code) || !strings.Contains(text, tc.hint) {
					t.Fatalf("want %s with remedy: %s", tc.code, text)
				}
				answer = text + string(data)
			}
			for _, secret := range []string{acct.String(), "private-db", "lease-secret"} {
				if strings.Contains(answer, secret) {
					t.Fatalf("%s disclosed %s", transport, secret)
				}
			}
			f.assertRefusal(before, tc.code)
			if queue.called("ActiveBases") != 0 || !f.status(seat.Token, repo).Frozen {
				t.Fatalf("%s refusal resumed queue or released stop", tc.code)
			}
		}
	}
	f.s.cfg.CharterLeases = leaseReadFunc(func(context.Context, pgx.Tx, *uuid.UUID, string) (bool, error) { return false, nil })
	if rel := f.verb(seat.Token, "release", body); rel.Frozen || queue.called("ActiveBases") != 1 {
		t.Fatalf("clear lease: %+v", rel)
	}
	older := f.verb(seat.Token, "engage", watchEngageBody(repo, inHours(1)))
	if w := f.do("POST", "/v0/watch-seats/retire", capToken, `{"repository":"`+repo+`","reason":"rotation"}`); w.Code != 200 {
		t.Fatalf("retire: %d %s", w.Code, w.Body)
	}
	replacement := f.attach(repo, capToken)
	before := f.lastSequence()
	w := f.do("POST", "/v0/all-stop/release", replacement.Token, releaseBody(repo, older.Stop.StopID))
	if replacement.Seat.Generation <= seat.Seat.Generation || w.Code != 403 || allStopErrCode(t, w) != "watch_all_stop_not_owned" || !f.status(replacement.Token, repo).Frozen {
		t.Fatalf("replacement release = %d %s", w.Code, w.Body)
	}
	f.assertRefusal(before, "watch_all_stop_not_owned")
}

// Refusals may add only their own global audit row. Include the two
// delivery protocols, crew messages, push claims and pager outcomes in the
// comparison even if an unexpected act would otherwise be hard to see.
func (f *watchAllStopE2E) assertRefusal(before int64, code string) {
	f.t.Helper()
	f.drain()
	if f.count("SELECT count(*) FROM audit_entries WHERE sequence>$1", before) != 1 ||
		f.count("SELECT count(*) FROM audit_entries WHERE sequence>$1 AND run_id IS NULL AND category='watch_action_refused' AND payload->>'code'=$2", before, code) != 1 {
		f.t.Fatalf("want only one global %s refusal after %d", code, before)
	}
}

func (f *watchAllStopE2E) lastSequence() int64 {
	f.t.Helper()
	var seq int64
	if err := f.pool.QueryRow(f.t.Context(), "SELECT COALESCE(MAX(sequence),0) FROM audit_entries").Scan(&seq); err != nil {
		f.t.Fatal(err)
	}
	return seq
}

func TestWatchAllStopE2E_InvalidExpiry(t *testing.T) {
	const repo = watchAllStopE2ERepo
	now := time.Date(2040, 1, 1, 1, 0, 0, 0, time.UTC)
	for _, tc := range []struct{ name, value, code string }{
		{"malformed", "not-a-timestamp", "validation_failed"},
		{"now", now.Format(time.RFC3339), "validation_failed"},
		{"past", now.Add(-time.Second).Format(time.RFC3339), "validation_failed"},
		{"missing", "", "watch_all_stop_expiry_required"},
		{"excess", now.Add(24*time.Hour + time.Second).Format(time.RFC3339), "watch_all_stop_expiry_too_far"},
		{"valid", now.Add(time.Hour).Format(time.RFC3339), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWatchAllStopE2E(t)
			seat, _ := f.mint(repo, nil)
			sink, d := f.push()
			rcpt := f.runs.createRuns(t, 1, nil, run.StateRunning)[0]
			f.s.nowFunc = func() time.Time { return now }
			body := map[string]string{"repo": repo, "reason": "valid reason"}
			if tc.value != "" {
				body["expires_at"] = tc.value
			}
			raw, _ := json.Marshal(body)
			before := f.lastSequence()
			w := f.do("POST", "/v0/all-stop/engage", seat.Token, string(raw))
			f.s.newWatchPageSweep().tick(t.Context())
			if tick := f.s.sweepWatchActNotices(t.Context(), newWatchActSweepState()); tick.ReadError {
				t.Fatal("notice sweep read failed")
			}
			f.drain()
			if err := d.Close(t.Context()); err != nil {
				t.Fatal(err)
			}
			if tc.code == "" {
				var eng allStopVerbResponse
				e2eDecode(t, w, &eng)
				if w.Code != 200 || !eng.Frozen || len(sink.delivered()) != 1 || f.noticeCrewSequence(rcpt, eng.AuditSequence) == 0 {
					t.Fatalf("control: %d %s", w.Code, w.Body)
				}
				return
			}
			if w.Code != 400 || allStopErrCode(t, w) != tc.code || len(sink.delivered()) != 0 {
				t.Fatalf("got %d %s pushes=%d, want 400 %s and no push", w.Code, w.Body, len(sink.delivered()), tc.code)
			}
			if tc.code != "validation_failed" {
				var env struct {
					Error struct{ Details struct{ Setting string } }
				}
				e2eDecode(t, w, &env)
				if env.Error.Details.Setting != "FISHHAWKD_WATCH_ALL_STOP_MAX_EXPIRY (--watch-all-stop-max-expiry)" {
					t.Fatalf("setting = %q", env.Error.Details.Setting)
				}
			}
			f.assertRefusal(before, tc.code)
		})
	}
}

func TestWatchAllStopE2E_ExpiredStopStillBlocks(t *testing.T) {
	f := newWatchAllStopE2E(t)
	const repo = "x/y"
	seat, capToken := f.mint(repo, nil)
	now := time.Date(2040, 2, 3, 4, 0, 0, 0, time.UTC)
	f.s.nowFunc = func() time.Time { return now }
	exp := now.Add(time.Hour)
	eng := f.verb(seat.Token, "engage", watchEngageBody(repo, &exp))
	sweep := f.s.newWatchPageSweep()
	sweep.tick(t.Context())
	f.drain()
	if f.count("SELECT count(*) FROM audit_entries WHERE category=$1", crewmessage.CategorySent) != 1 {
		t.Fatal("want engagement only before expiry")
	}
	now = exp
	for range 2 {
		sweep.tick(t.Context())
		f.drain()
	}
	st := f.status(seat.Token, repo)
	if !st.Frozen || len(st.Stops) != 1 || st.Stops[0].StopID != eng.Stop.StopID || !st.Stops[0].Expired {
		t.Fatalf("at expiry: %+v", st)
	}
	if f.count("SELECT count(*) FROM audit_entries WHERE category=$1", crewmessage.CategorySent) != 2 ||
		f.count("SELECT count(*) FROM audit_entries WHERE category=$1", allstop.CategoryWatchPage) != 4 {
		t.Fatal("want exactly two captain escalations and two claim/outcome pairs")
	}
	for _, kind := range []string{"engage", "expiry"} {
		page := f.assertPage(capToken, nil, eng, kind, "no_channel")
		if kind == "expiry" {
			b := f.account()
			f.assertPageAccounts(b, f.bearer("github:b", &b, "read:audit"), capToken, eng, page)
		}
	}

	// Drive the same admissible host marker against the committed Postgres
	// record both times. Only the watch release changes its admission.
	m := newAllStopMarkerFixture(t)
	m.s.cfg.AllStopStore = f.store
	m.s.nowFunc = f.s.nowFunc
	stage := m.implStage(run.StageStateAwaitingHostDispatch)
	w := postHostDispatch(t, m.s, stage.RunID, stage.ID, withHostDispatchOperator)
	code, details := decodeAllStopError(t, w)
	if w.Code != 409 || code != "repository_all_stop" || !slices.Equal(allStopStopIDs(t, details), []string{eng.Stop.StopID}) || m.stageState(t, stage.ID) != run.StageStateAwaitingHostDispatch {
		t.Fatalf("expired stop did not refuse admission: %d %s", w.Code, w.Body)
	}
	now = exp.Add(time.Minute)
	rel := f.verb(seat.Token, "release", releaseBody(repo, eng.Stop.StopID))
	if !rel.Stop.Expired || rel.Frozen || f.count("SELECT count(*) FROM audit_entries WHERE sequence=$1 AND category=$2 AND ts=$3", rel.AuditSequence, allstop.CategoryReleased, now) != 1 {
		t.Fatalf("release at %s: %+v", now, rel)
	}
	w = postHostDispatch(t, m.s, stage.RunID, stage.ID, withHostDispatchOperator)
	if w.Code != 200 || !decodeHostDispatch(t, w).Transitioned || m.stageState(t, stage.ID) != run.StageStateDispatched {
		t.Fatalf("same marker after release = %d %s", w.Code, w.Body)
	}
}

// #6635 applies to the actual captain escalation, including direct reads.
// A visible same-repository message in B distinguishes omission from a
// broken list or a caller with no read access.
func (f *watchAllStopE2E) assertUntenantedPage(b uuid.UUID, operator string, eng allStopVerbResponse) {
	t := f.t
	t.Helper()
	unbound := f.bearer("github:ops", nil, "read:audit", "read:runs")
	seq := f.assertPage(unbound, nil, eng, "engage", "vacant")
	pageSeq, _ := f.committedRow(allstop.CategoryWatchPage)
	for _, q := range []string{"", "?category=repository_all_stop_watch_page"} {
		items := readAuditItems(t, f.get("/v0/audit"+q, unbound))
		if !slices.ContainsFunc(items, func(e auditEntryResponse) bool {
			return e.Category == allstop.CategoryWatchPage && e.Sequence == pageSeq && e.RunID == nil
		}) {
			t.Fatalf("authorized %q missing page %d", q, pageSeq)
		}
	}
	f.assertPageAccounts(b, operator, unbound, eng, seq)
}

func (f *watchAllStopE2E) assertPageAccounts(b uuid.UUID, operator, unbound string, eng allStopVerbResponse, seq int64) {
	t := f.t
	t.Helper()
	seat, _ := f.mint(eng.Repo, &b)
	w := f.do("POST", "/v0/crew-messages", seat.Token, escalationDoc(repoAnchor(eng.Repo), "B control"))
	if w.Code != 201 {
		t.Fatalf("B control: %d %s", w.Code, w.Body)
	}
	var control crewMessageResponse
	e2eDecode(t, w, &control)
	for _, reader := range []struct {
		name, token string
		visible     bool
	}{
		{"operator B", operator, false}, {"watch B", seat.Token, false}, {"unbound", unbound, true},
	} {
		for _, q := range []string{"repository=" + eng.Repo, "recipient_role=captain"} {
			w := f.get("/v0/crew-messages?"+q, reader.token)
			if reader.name == "watch B" && q == "recipient_role=captain" {
				requireCrewRefusal(t, w, 403, "watch_repository_mismatch")
				continue
			}
			var list crewMessageListResponse
			e2eDecode(t, w, &list)
			var got []int64
			for _, item := range list.Items {
				got = append(got, item.SentSequence)
			}
			if w.Code != 200 || !slices.Contains(got, control.SentSequence) || slices.Contains(got, seq) != reader.visible {
				t.Fatalf("%s %s: %d sequences %v, want control %d and page %d visible=%v", reader.name, q, w.Code, got, control.SentSequence, seq, reader.visible)
			}
		}
		if w := f.get(seqPath(control.SentSequence), reader.token); w.Code != 200 || !strings.Contains(w.Body.String(), "B control") {
			t.Fatalf("%s control: %d %s", reader.name, w.Code, w.Body)
		}
		w := f.get(seqPath(seq), reader.token)
		if !reader.visible {
			requireCrewMissing(t, w, f.get(seqPath(seq+100000), reader.token))
		} else if w.Code != 200 || !strings.Contains(w.Body.String(), eng.Stop.StopID) {
			t.Fatalf("unbound page = %d %s", w.Code, w.Body)
		}
	}
}

// TestWatchAllStopE2E_DecisionPointCommittedReleaseRow (constraint 6): with a
// page limit of 2 and 5 live runs, a hook after the LAST page (from another
// connection) fails a run page 1 already read and inserts a new live run.
// The COMMITTED act row's notice_runs contains the new run, excludes the
// failed one, and equals a post-commit non-terminal query. MECHANISM: no page
// saw the new run (only the in-commit re-scan can add it) and a page did see
// the failed one (only the decision-point filter can drop it).
func TestWatchAllStopE2E_DecisionPointCommittedReleaseRow(t *testing.T) {
	for _, verb := range []string{"engage", "release"} {
		t.Run(verb, func(t *testing.T) {
			f := newWatchAllStopE2E(t)
			setAudiencePageLimit(t, 2)
			seat, _ := f.seatWithToken(watchAllStopE2ERepo)
			live := f.runs.createRuns(t, 5, nil, run.StateRunning)
			var stopID string
			if verb == "release" {
				resp, _ := f.engage(seat, "hold", 2)
				stopID = resp.Stop.StopID
			}
			pageOne := f.runs.newestFirst(t, live)[0]
			var (
				fired   atomic.Bool
				created uuid.UUID
			)
			watchAudienceAfterPage = func(_ context.Context, _ int, last bool) {
				if !last || !fired.CompareAndSwap(false, true) {
					return
				}
				f.runs.setState(t, pageOne, run.StateFailed)
				created = f.runs.createRuns(t, 1, nil, run.StatePending)[0]
			}
			t.Cleanup(func() { watchAudienceAfterPage = nil })
			var w *httptest.ResponseRecorder
			category := allstop.CategoryEngaged
			if verb == "engage" {
				w = f.act(f.s, seat, "/v0/all-stop/engage", watchEngageBody(watchAllStopE2ERepo, inHours(1)))
			} else {
				category = allstop.CategoryReleased
				w = f.act(f.s, seat, "/v0/all-stop/release", releaseBody(watchAllStopE2ERepo, stopID))
			}
			if w.Code != http.StatusOK || !fired.Load() {
				t.Fatalf("%s = %d %s (hook fired %v); want 200 with the hook fired", verb, w.Code, w.Body.String(), fired.Load())
			}
			_, row := f.committedRow(category)
			got := noticeRunsOf(row)
			if !got[created.String()] {
				t.Fatalf("committed notice_runs %v misses the run created after the last page %s", got, created)
			}
			if got[pageOne.String()] {
				t.Fatalf("committed notice_runs %v keeps the run failed after page 1 %s", got, pageOne)
			}
			var ids []uuid.UUID
			for s := range got {
				ids = append(ids, uuid.MustParse(s))
			}
			assertAudienceIs(t, ids, f.runs.boundNonTerminal(t, nil))
		})
	}
}

// ---- probe role (constraint 3) ----

// newE2EProbePool is a NOSUPERUSER NOBYPASSRLS login role granted what the
// handler's statements need (SELECT/INSERT/UPDATE; FOR SHARE needs UPDATE)
// and the sequences, as a pool.
func (f *watchAllStopE2E) newE2EProbePool() *pgxpool.Pool {
	f.t.Helper()
	ctx := context.Background()
	role := "fh_e2e_probe_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	const password = "fishhawk-e2e-probe"
	for _, stmt := range []string{
		fmt.Sprintf("CREATE ROLE %s LOGIN PASSWORD '%s' NOSUPERUSER NOBYPASSRLS", role, password),
		"GRANT USAGE ON SCHEMA public TO " + role,
		"GRANT SELECT, INSERT, UPDATE ON ALL TABLES IN SCHEMA public TO " + role,
		"GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO " + role,
	} {
		if _, err := f.pool.Exec(ctx, stmt); err != nil {
			f.t.Fatalf("setup: %s: %v", strings.Fields(stmt)[0], err)
		}
	}
	f.t.Cleanup(func() {
		cctx, done := context.WithTimeout(context.Background(), 30*time.Second)
		defer done()
		conn, err := pgx.Connect(cctx, f.dbURL)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close(cctx) }()
		_, _ = conn.Exec(cctx, "DROP OWNED BY "+role)
		_, _ = conn.Exec(cctx, "DROP ROLE IF EXISTS "+role)
	})
	u, err := url.Parse(f.dbURL)
	if err != nil {
		f.t.Fatal(err)
	}
	u.User = url.UserPassword(role, password)
	probe, err := pgxpool.New(ctx, u.String())
	if err != nil {
		f.t.Fatalf("setup: connect probe pool: %v", err)
	}
	f.t.Cleanup(probe.Close)
	var super, bypass bool
	if err := probe.QueryRow(ctx, `SELECT rolsuper, rolbypassrls FROM pg_roles WHERE rolname = current_user`).Scan(&super, &bypass); err != nil {
		f.t.Fatal(err)
	}
	if super || bypass {
		f.t.Fatalf("setup: probe rolsuper=%v rolbypassrls=%v, RLS would not engage", super, bypass)
	}
	return probe
}

// countAudienceCalls wraps the verbs' audience seam to count the scans
// started.
func countAudienceCalls(t *testing.T) *atomic.Int32 {
	var n atomic.Int32
	inner := watchAllStopAudience
	watchAllStopAudience = func(ctx context.Context, tx pgx.Tx, partition *uuid.UUID, repo string) (watchAudience, error) {
		n.Add(1)
		return inner(ctx, tx, partition, repo)
	}
	t.Cleanup(func() { watchAllStopAudience = inner })
	return &n
}

// adminReadsProbeApplies serves the all-stop reads from the admin store and
// Apply from the restricted store: the two-pool shape of constraint 3 (b).
type adminReadsProbeApplies struct {
	*allstop.Store
	probe *allstop.Store
}

func (c adminReadsProbeApplies) Apply(ctx context.Context, p allstop.ApplyParams, decide func(allstop.State) (allstop.Event, error)) (*allstop.Applied, error) {
	return c.probe.Apply(ctx, p, decide)
}

func (f *watchAllStopE2E) assertNothingAppended(category string, before int) {
	f.t.Helper()
	if n := f.count(`SELECT count(*) FROM audit_entries WHERE category = $1`, category); n != before {
		f.t.Fatalf("%s rows = %d, want %d (nothing appended)", category, n, before)
	}
	if n := f.count(`SELECT count(*) FROM audit_entries WHERE category = $1`, CategoryWatchActNotice); n != 0 && category == allstop.CategoryEngaged {
		f.t.Fatalf("notice rows = %d, want 0", n)
	}
}

// TestWatchAllStopE2E_ProbeRoleSinglePoolReleaseUnavailable (constraint 3 a):
// the whole server on ONE RLS-restricted pool (production's single-pool
// shape under an enforced role): an untenanted watch release answers 503
// repository_all_stop_unavailable from ReadAdmission, BEFORE the audience
// (no scan started), and nothing is appended; the stop stays engaged.
func TestWatchAllStopE2E_ProbeRoleSinglePoolReleaseUnavailable(t *testing.T) {
	f := newWatchAllStopE2E(t)
	seat, _ := f.seatWithToken(watchAllStopE2ERepo)
	f.runs.createRuns(t, 2, nil, run.StateRunning)
	resp, _ := f.engage(seat, "hold", 2)
	probe := f.newE2EProbePool()
	scans := countAudienceCalls(t)
	w := f.act(New(f.config(probe)), seat, "/v0/all-stop/release", releaseBody(watchAllStopE2ERepo, resp.Stop.StopID))
	if w.Code != http.StatusServiceUnavailable || allStopErrCode(t, w) != "repository_all_stop_unavailable" {
		t.Fatalf("single restricted pool release = %d %s; want 503 repository_all_stop_unavailable", w.Code, w.Body.String())
	}
	if scans.Load() != 0 {
		t.Fatalf("audience scans = %d, want 0 (ReadAdmission refuses first)", scans.Load())
	}
	f.assertNothingAppended(allstop.CategoryReleased, 0)
	st, err := f.store.ReadAdmission(context.Background(), allstop.AdmissionScope{Repo: watchAllStopE2ERepo})
	if err != nil || len(st.Engaged) != 1 {
		t.Fatalf("after refusal: engaged %v err %v; want the stop kept", st.Engaged, err)
	}
}

// TestWatchAllStopE2E_ProbeRoleReleaseReachesAudience (constraint 3 b): the
// admin pool serves ReadAdmission (target resolution SUCCEEDS) while the
// seat transaction and Apply run on the restricted pool: the audience scan
// starts and refuses fail-closed, 503 watch_notice_audience_unverifiable,
// nothing appended, the stop still engaged.
func TestWatchAllStopE2E_ProbeRoleReleaseReachesAudience(t *testing.T) {
	f := newWatchAllStopE2E(t)
	seat, _ := f.seatWithToken(watchAllStopE2ERepo)
	f.runs.createRuns(t, 2, nil, run.StateRunning)
	resp, _ := f.engage(seat, "hold", 2)
	probe := f.newE2EProbePool()
	cfg := f.config(probe)
	cfg.AllStopStore = adminReadsProbeApplies{Store: f.store, probe: allstop.NewStore(probe)}
	scans := countAudienceCalls(t)
	w := f.act(New(cfg), seat, "/v0/all-stop/release", releaseBody(watchAllStopE2ERepo, resp.Stop.StopID))
	if w.Code != http.StatusServiceUnavailable || allStopErrCode(t, w) != "watch_notice_audience_unverifiable" {
		t.Fatalf("two-pool release = %d %s; want 503 watch_notice_audience_unverifiable", w.Code, w.Body.String())
	}
	if scans.Load() != 1 {
		t.Fatalf("audience scans = %d, want 1 (target resolved on the admin pool, scan refused)", scans.Load())
	}
	f.assertNothingAppended(allstop.CategoryReleased, 0)
	st, err := f.store.ReadAdmission(context.Background(), allstop.AdmissionScope{Repo: watchAllStopE2ERepo})
	if err != nil || len(st.Engaged) != 1 {
		t.Fatalf("after refusal: engaged %v err %v; want the stop kept", st.Engaged, err)
	}
}

// TestWatchAllStopE2E_ProbeRoleEngageRefusesNothingCommitted: an untenanted
// watch engage with the whole server on the restricted pool refuses 503
// watch_notice_audience_unverifiable after the scan starts; the admin read
// shows no engaged row and no notice row.
func TestWatchAllStopE2E_ProbeRoleEngageRefusesNothingCommitted(t *testing.T) {
	f := newWatchAllStopE2E(t)
	seat, _ := f.seatWithToken(watchAllStopE2ERepo)
	f.runs.createRuns(t, 2, nil, run.StateRunning)
	probe := f.newE2EProbePool()
	scans := countAudienceCalls(t)
	w := f.act(New(f.config(probe)), seat, "/v0/all-stop/engage", watchEngageBody(watchAllStopE2ERepo, inHours(1)))
	if w.Code != http.StatusServiceUnavailable || allStopErrCode(t, w) != "watch_notice_audience_unverifiable" {
		t.Fatalf("restricted engage = %d %s; want 503 watch_notice_audience_unverifiable", w.Code, w.Body.String())
	}
	if scans.Load() != 1 {
		t.Fatalf("audience scans = %d, want 1", scans.Load())
	}
	f.assertNothingAppended(allstop.CategoryEngaged, 0)
}

// ---- disclosure (constraints 1, 4, 5, 9, 11) ----

// e2eTenantReads is everything tenant B's own credentials can read about the
// repository at one lifecycle point.
type e2eTenantReads struct {
	status      allStopStatusResponse
	runBlock    map[string]json.RawMessage
	globalFeeds []string
	exportJSON  string
	exportCSV   string
	runAudit    string
}

// readAsB reads every surface as reader B: GET /v0/all-stop, B's run, GET
// /v0/audit (plain and category-named), both exports (B's human caller
// holding read:audit-export, the real signing repository wired) and B's
// per-run audit. Each must answer 200: a refusal decides nothing.
func (f *watchAllStopE2E) readAsB(bTok, bExportTok string, runB uuid.UUID) e2eTenantReads {
	f.t.Helper()
	var out e2eTenantReads
	ok := func(w *httptest.ResponseRecorder, what string) string {
		f.t.Helper()
		if w.Code != http.StatusOK {
			f.t.Fatalf("reader B %s = %d %s; want 200 (a refusal decides nothing)", what, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	w := f.get("/v0/all-stop?repo="+url.QueryEscape(watchAllStopE2ERepo), bTok)
	ok(w, "GET /v0/all-stop")
	e2eDecode(f.t, w, &out.status)
	w = f.get("/v0/runs/"+runB.String(), bTok)
	ok(w, "GET /v0/runs/{B}")
	var runResp map[string]json.RawMessage
	e2eDecode(f.t, w, &runResp)
	if raw, has := runResp["all_stop"]; has {
		_ = json.Unmarshal(raw, &out.runBlock)
	}
	for _, q := range []string{"", "?category=" + allstop.CategoryEngaged, "?category=" + allstop.CategoryReleased, "?category=" + allstop.CategoryWatchPage} {
		out.globalFeeds = append(out.globalFeeds, ok(f.get("/v0/audit"+q, bTok), "GET /v0/audit"+q))
	}
	out.exportJSON = ok(f.get("/v0/audit/export", bExportTok), "GET /v0/audit/export")
	out.exportCSV = ok(f.get("/v0/audit/export.csv", bExportTok), "GET /v0/audit/export.csv")
	out.runAudit = ok(f.get("/v0/runs/"+runB.String()+"/audit", bTok), "GET /v0/runs/{B}/audit")
	return out
}

// assertNoForeign fails when any surface names A's run, the stop's reason or
// an untenanted all-stop row.
func (r e2eTenantReads) assertNoForeign(t *testing.T, when string, runA uuid.UUID, reason string) {
	t.Helper()
	surfaces := map[string]string{"export.json": r.exportJSON, "export.csv": r.exportCSV, "run audit": r.runAudit}
	for i, g := range r.globalFeeds {
		surfaces["GET /v0/audit #"+strconv.Itoa(i)] = g
	}
	st, _ := json.Marshal(r.status)
	surfaces["GET /v0/all-stop"] = string(st)
	rb, _ := json.Marshal(r.runBlock)
	surfaces["run all_stop block"] = string(rb)
	for name, body := range surfaces {
		if strings.Contains(body, runA.String()) {
			t.Errorf("%s: reader B's %s names account A's run %s", when, name, runA)
		}
		if strings.Contains(body, reason) {
			t.Errorf("%s: reader B's %s carries the stop's reason", when, name)
		}
		if name == "GET /v0/all-stop" || name == "run all_stop block" {
			continue
		}
		if n := allStopRowsIn(t, name, body); n != 0 {
			t.Errorf("%s: reader B's %s carries %d all-stop act row(s)", when, name, n)
		}
	}
}

// allStopRowsIn counts the audit entries in body whose category is an
// all-stop act or page: a JSON entry's "category" field anywhere in the document, or
// a CSV row's category column. A notice's act_category is not an act row.
func allStopRowsIn(t *testing.T, name, body string) int {
	t.Helper()
	isAct := func(c string) bool {
		return c == allstop.CategoryEngaged || c == allstop.CategoryReleased || c == allstop.CategoryWatchPage
	}
	if strings.HasSuffix(name, ".csv") {
		recs, err := csv.NewReader(strings.NewReader(body)).ReadAll()
		if err != nil || len(recs) == 0 {
			t.Fatalf("%s: parse CSV: %v", name, err)
		}
		col := slices.Index(recs[0], "category")
		if col < 0 {
			t.Fatalf("%s: no category column in %v", name, recs[0])
		}
		n := 0
		for _, rec := range recs[1:] {
			if isAct(rec[col]) {
				n++
			}
		}
		return n
	}
	var doc any
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatalf("%s: parse JSON: %v", name, err)
	}
	n := 0
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			if c, ok := x["category"].(string); ok && isAct(c) {
				n++
			}
			for _, child := range x {
				walk(child)
			}
		case []any:
			for _, child := range x {
				walk(child)
			}
		}
	}
	walk(doc)
	return n
}

// noticeRowHash is the entry_hash of recipient's SENT watch_act_notice row
// for the act at actSeq ("" when there is none): one specific persisted row
// of the recipient's chain.
func (f *watchAllStopE2E) noticeRowHash(recipient uuid.UUID, actSeq int64) string {
	f.t.Helper()
	var hash string
	err := f.pool.QueryRow(context.Background(), `SELECT COALESCE(MAX(entry_hash), '') FROM audit_entries
		WHERE run_id = $1 AND category = $2 AND payload->>'phase' = 'sent' AND (payload->>'act_sequence')::bigint = $3`,
		recipient, CategoryWatchActNotice, actSeq).Scan(&hash)
	if err != nil {
		f.t.Fatalf("read notice row: %v", err)
	}
	return hash
}

// exportCarriesRow reports whether an export body (JSON, or CSV when name
// ends in .csv) carries the row of runID whose entry_hash is hash.
func exportCarriesRow(t *testing.T, name, body string, runID uuid.UUID, hash string) bool {
	t.Helper()
	if hash == "" {
		t.Fatalf("%s: no row hash to look for", name)
	}
	if strings.HasSuffix(name, ".csv") {
		recs, err := csv.NewReader(strings.NewReader(body)).ReadAll()
		if err != nil || len(recs) == 0 {
			t.Fatalf("%s: parse CSV: %v", name, err)
		}
		runCol, hashCol := slices.Index(recs[0], "run_id"), slices.Index(recs[0], "entry_hash")
		if runCol < 0 || hashCol < 0 {
			t.Fatalf("%s: no run_id/entry_hash column in %v", name, recs[0])
		}
		for _, rec := range recs[1:] {
			if rec[runCol] == runID.String() && rec[hashCol] == hash {
				return true
			}
		}
		return false
	}
	var doc any
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatalf("%s: parse JSON: %v", name, err)
	}
	found := false
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			if x["entry_hash"] == hash && x["run_id"] == runID.String() {
				found = true
			}
			for _, child := range x {
				walk(child)
			}
		case []any:
			for _, child := range x {
				walk(child)
			}
		}
	}
	walk(doc)
	return found
}

// assertExportsCarry fails unless both of reader B's exports carry each
// named persisted row of runID (a 200 with no entries, or a CSV with only
// its header, carries none).
func (r e2eTenantReads) assertExportsCarry(t *testing.T, when string, runID uuid.UUID, hashes map[string]string) {
	t.Helper()
	for name, body := range map[string]string{"export.json": r.exportJSON, "export.csv": r.exportCSV} {
		for what, hash := range hashes {
			if !exportCarriesRow(t, name, body, runID, hash) {
				t.Errorf("%s: reader B's %s misses %s (run %s, entry_hash %s): %s", when, name, what, runID, hash, body)
			}
		}
	}
}

// noticeDetailLine returns the value of the "<label>: " line of a crew
// message as GET /v0/crew-messages/{sequence} serves it to the recipient:
// the persisted message's rendered form, whose text lines are quoted "| "
// ("" when absent).
func noticeDetailLine(t *testing.T, body, label string) string {
	t.Helper()
	var msg crewMessageGetResponse
	if err := json.Unmarshal([]byte(body), &msg); err != nil {
		t.Fatalf("decode crew message: %v: %s", err, body)
	}
	for _, line := range strings.Split(msg.Rendered, "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "|"))
		if v, ok := strings.CutPrefix(line, label+": "); ok {
			return v
		}
	}
	return ""
}

// assertNoticeAs reads recipient rcpt's persisted crew message for the act at
// actSeq AS that recipient's account (tok; GET /v0/crew-messages/{sequence})
// and asserts the stop id, the expiry (parsed, equal to the persisted
// instant), the EXACT release rule this act selects (watchAllStopNoticeText:
// allStopReleaseRuleWatch for an engage, watchAllStopReleasedRule for a
// release) and the by-reference pointer, and no foreign run id and no
// reason.
func (f *watchAllStopE2E) assertNoticeAs(tok string, rcpt uuid.UUID, actSeq int64, stopID string, expires time.Time, rule, reason string, foreign ...uuid.UUID) {
	f.t.Helper()
	crewSeq := f.noticeCrewSequence(rcpt, actSeq)
	if crewSeq == 0 {
		f.t.Fatalf("recipient run %s has no SENT notice for act %d: the real Mailbox.Send did not deliver", rcpt, actSeq)
	}
	w := f.get("/v0/crew-messages/"+strconv.FormatInt(crewSeq, 10), tok)
	if w.Code != http.StatusOK {
		f.t.Fatalf("recipient of run %s: GET /v0/crew-messages/%d = %d %s; want 200", rcpt, crewSeq, w.Code, w.Body.String())
	}
	body := w.Body.String()
	if got := noticeDetailLine(f.t, body, "stop_id"); got != stopID {
		f.t.Errorf("run %s notice stop_id = %q, want %q: %s", rcpt, got, stopID, body)
	}
	shown := noticeDetailLine(f.t, body, "expires_at")
	if parsed, err := time.Parse(time.RFC3339Nano, shown); err != nil || !parsed.Equal(expires) {
		f.t.Errorf("run %s notice expires_at = %q (%v), want the persisted instant %s", rcpt, shown, err, expires.Format(time.RFC3339Nano))
	}
	if got := noticeDetailLine(f.t, body, "release_rule"); got != rule {
		f.t.Errorf("run %s notice release_rule = %q, want %q", rcpt, got, rule)
	}
	if got := noticeDetailLine(f.t, body, "reason"); got != "by reference: read audit entry "+strconv.FormatInt(actSeq, 10) {
		f.t.Errorf("run %s notice reason line = %q, want the by-reference pointer to act %d", rcpt, got, actSeq)
	}
	for _, other := range foreign {
		if strings.Contains(body, other.String()) {
			f.t.Errorf("run %s notice names %s", rcpt, other)
		}
	}
	if strings.Contains(body, reason) {
		f.t.Errorf("run %s notice copies the reason: %s", rcpt, body)
	}
	if f.t.Failed() {
		f.t.FailNow()
	}
}

// assertRunBlock checks reader B's own run all_stop block during the engage:
// the one stop by id, its ORIGINAL expiry, no owner on the stop, the
// OwnerWithheld rule and an empty owner list.
func assertRunBlock(t *testing.T, raw map[string]json.RawMessage, stopID string, expires time.Time, seatSubject string) {
	t.Helper()
	enc, _ := json.Marshal(raw)
	var blk allStopBlock
	if err := json.Unmarshal(enc, &blk); err != nil {
		t.Fatalf("decode B's run all_stop block %s: %v", enc, err)
	}
	if len(blk.Stops) != 1 || blk.Stops[0].StopID != stopID {
		t.Fatalf("B's run all_stop block stops = %+v; want exactly stop %s", blk.Stops, stopID)
	}
	st := blk.Stops[0]
	if st.ExpiresAt == nil || !st.ExpiresAt.Equal(expires) {
		t.Fatalf("B's run all_stop block expires_at = %v; want the original expiry %s", st.ExpiresAt, expires.Format(time.RFC3339Nano))
	}
	if st.OwnerSubject != "" || st.OwnerKind != "" || st.Reason != "" {
		t.Fatalf("B's run all_stop block stop = %+v; want no owner and no reason", st)
	}
	if blk.ReleaseBy.Rule != allStopReleaseRuleOwnerWithheld || len(blk.ReleaseBy.OwnerSubjects) != 0 {
		t.Fatalf("B's run all_stop block release_by = %+v; want the OwnerWithheld rule and no owners", blk.ReleaseBy)
	}
	if strings.Contains(string(enc), seatSubject) {
		t.Fatalf("B's run all_stop block names the seat subject: %s", enc)
	}
}

// TestWatchAllStopE2E_UntenantedStopTenantedRecipient: an untenanted watch
// stop binds runs of accounts A and B. Reader B is a NON-releasing tenant
// (B's read:audit token and B's human read:audit-export caller). The stop's
// reason names A's run.
//
//   - During the engage, B sees the redacted status: GET /v0/all-stop and
//     B's run's all_stop block show stop_id and expires_at, no reason, no
//     owner, release_by the OwnerWithheld rule; GET /v0/audit (plain and
//     category-named), both exports and B's per-run audit carry no untenanted
//     all-stop row and no A run id; both exports carry a specific persisted B
//     row (B's SENT engage-notice row, by entry_hash); B's run block carries
//     the original expiry, the OwnerWithheld rule and no owner. Each watch
//     act's notice is delivered by the real Mailbox.Send to BOTH recipients
//     (A's and B's runs), each read back as its own account, with the stop
//     id, the parsed expiry and the exact rule the act selects.
//   - After the release (a watch release, or a captain-tier HUMAN release
//     whose row copies the reason), the block is gone, no surface carries the
//     release row or A's run id, and both exports still carry the specific B
//     rows (the engage notice, plus the release notice after a watch
//     release). The human releaser's own POST response carries stop_reason
//     by design: not a B observation.
func TestWatchAllStopE2E_UntenantedStopTenantedRecipient(t *testing.T) {
	for _, releaser := range []string{"watch", "human"} {
		t.Run(releaser+"_release", func(t *testing.T) {
			f := newWatchAllStopE2E(t)
			seat, _ := f.seatWithToken(watchAllStopE2ERepo)
			a, b := f.account(), f.account()
			runA := f.runs.createRuns(t, 1, &a, run.StateRunning)[0]
			runB := f.runs.createRuns(t, 1, &b, run.StateRunning)[0]
			if _, err := signing.NewPostgresRepository(f.pool).Issue(context.Background(), runB, signing.DefaultTTL); err != nil {
				t.Fatalf("issue B's signing key: %v", err)
			}
			if releaser == "human" {
				withRepoRule(f.s, trivialSpec)
				if _, err := f.pool.Exec(context.Background(), `INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind, workflow_spec)
					VALUES ($1, $2, 'feature_change', 'sha', 'cli', 'succeeded', 'local', $3)`, uuid.New(), watchAllStopE2ERepo, trivialSpec); err != nil {
					t.Fatalf("seed spec run: %v", err)
				}
			}
			bTok := f.bearer("github:bob", &b, "read:runs", "read:audit")
			aTok := f.bearer("github:alice", &a, "read:runs", "read:audit")
			bExportTok := f.bearer("github:bob", &b, "read:audit-export")
			reason := "run " + runA.String() + " is wedged"

			eng, exp := f.engage(seat, reason, 2)
			stopID := eng.Stop.StopID
			engSeq, engRow := f.committedRow(allstop.CategoryEngaged)
			if !noticeRunsOf(engRow)[runA.String()] || !noticeRunsOf(engRow)[runB.String()] {
				t.Fatalf("engaged notice_runs = %v; want both A's and B's runs", engRow["notice_runs"])
			}

			f.assertUntenantedPage(b, bTok, eng)

			// During the engage: reader B, every surface.
			during := f.readAsB(bTok, bExportTok, runB)
			if !during.status.Frozen || len(during.status.Stops) != 1 || during.status.Stops[0].StopID != stopID ||
				during.status.Stops[0].ExpiresAt == nil || during.status.Stops[0].Reason != "" || during.status.Stops[0].OwnerSubject != "" {
				t.Fatalf("during engage, B's GET /v0/all-stop = %+v; want the redacted stop", during.status)
			}
			if during.status.ReleaseBy == nil || during.status.ReleaseBy.Rule != allStopReleaseRuleOwnerWithheld || len(during.status.ReleaseBy.OwnerSubjects) != 0 {
				t.Fatalf("during engage, B's release_by = %+v; want the OwnerWithheld rule and no owners", during.status.ReleaseBy)
			}
			assertRunBlock(t, during.runBlock, stopID, exp, seat.Subject())
			during.assertNoForeign(t, "during engage", runA, "is wedged")
			if !strings.Contains(during.runAudit, `"act_sequence":`+strconv.FormatInt(engSeq, 10)) {
				t.Fatalf("B's per-run audit misses its notice naming act %d: %s", engSeq, during.runAudit)
			}
			engNoticeB := f.noticeRowHash(runB, engSeq)
			during.assertExportsCarry(t, "during engage", runB, map[string]string{"B's engage-notice row": engNoticeB})
			if t.Failed() {
				t.FailNow()
			}
			// The real mailbox delivered the engage to BOTH recipients.
			f.assertNoticeAs(bTok, runB, engSeq, stopID, exp, allStopReleaseRuleWatch, "is wedged", runA)
			f.assertNoticeAs(aTok, runA, engSeq, stopID, exp, allStopReleaseRuleWatch, "is wedged", runB)

			// The release.
			if releaser == "watch" {
				w := f.act(f.s, seat, "/v0/all-stop/release", releaseBody(watchAllStopE2ERepo, stopID))
				if w.Code != http.StatusOK {
					t.Fatalf("watch release = %d %s", w.Code, w.Body.String())
				}
			} else {
				w := serveAllStop(t, f.s, http.MethodPost, "/v0/all-stop/release", releaseBody(watchAllStopE2ERepo, stopID), allStopHuman("github:captain", ""))
				if w.Code != http.StatusOK {
					t.Fatalf("human release = %d %s", w.Code, w.Body.String())
				}
				f.drain()
			}
			relSeq, relRow := f.committedRow(allstop.CategoryReleased)
			if releaser == "human" && !strings.Contains(fmt.Sprint(relRow["stop_reason"]), "is wedged") {
				t.Fatalf("human release row stop_reason = %v; the fixture needs the copied reason", relRow["stop_reason"])
			}

			// After the release: reader B, every surface.
			after := f.readAsB(bTok, bExportTok, runB)
			if after.status.Frozen || len(after.status.Stops) != 0 || after.status.ReleaseBy != nil || after.runBlock != nil {
				t.Fatalf("after release, B still sees the stop: status %+v, run block %v", after.status, after.runBlock)
			}
			after.assertNoForeign(t, "after release", runA, "is wedged")
			wantRows := map[string]string{"B's engage-notice row": engNoticeB}
			if releaser == "watch" {
				wantRows["B's release-notice row"] = f.noticeRowHash(runB, relSeq)
			}
			after.assertExportsCarry(t, "after release", runB, wantRows)
			if t.Failed() {
				t.FailNow()
			}
			if releaser == "watch" {
				// The real mailbox delivered the release to BOTH recipients,
				// with the release rule (not the engage rule) and the ORIGINAL
				// expiry.
				f.assertNoticeAs(bTok, runB, relSeq, stopID, exp, watchAllStopReleasedRule, "is wedged", runA)
				f.assertNoticeAs(aTok, runA, relSeq, stopID, exp, watchAllStopReleasedRule, "is wedged", runB)
			} else {
				for _, rcpt := range []uuid.UUID{runA, runB} {
					if seq := f.noticeCrewSequence(rcpt, relSeq); seq != 0 {
						t.Fatalf("a human release sent run %s a notice (crew %d); a human release owes none", rcpt, seq)
					}
				}
			}
		})
	}
}

// ---- release_by REST to MCP (constraint 8) ----

func allStopOverMCP(t *testing.T, ts *httptest.Server, bearer string, args map[string]any) json.RawMessage {
	t.Helper()
	ctx := t.Context()
	mcpSrv := newSchemaCachedMCPServer(mcpserver.Config{BackendURL: ts.URL, APIToken: bearer})
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	ss, err := mcpSrv.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("mcp server connect: %v", err)
	}
	defer func() { _ = ss.Close() }()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "all-stop-release-by-e2e", Version: "0"}, nil).Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("mcp client connect: %v", err)
	}
	defer func() { _ = cs.Close() }()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "fishhawk_all_stop", Arguments: args})
	if err != nil || res.IsError {
		t.Fatalf("fishhawk_all_stop: err %v result %s", err, toolText(res))
	}
	raw, _ := json.Marshal(res.StructuredContent)
	return raw
}

// releaseByOverMCP reads release_by through the registered fishhawk_all_stop
// status tool, over the SDK's in-memory transport, dialing srv with bearer.
func releaseByOverMCP(t *testing.T, ts *httptest.Server, bearer, repo string) json.RawMessage {
	t.Helper()
	raw := allStopOverMCP(t, ts, bearer, map[string]any{"action": "status", "repo": repo})
	var out struct {
		ReleaseBy json.RawMessage `json:"release_by"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out.ReleaseBy
}

// TestWatchAllStopE2E_ReleaseByRESTAndMCPBothOrders: the MCP status relays
// release_by byte-for-byte as REST serves it, for each order of a human and a
// watch stop: (1) same partition, both visible: the Watch rule and both
// owners in stop order; (2) a tenanted captain reading its own human stop
// beside an untenanted watch stop: the OwnerWithheld rule and only the
// human owner.
func TestWatchAllStopE2E_ReleaseByRESTAndMCPBothOrders(t *testing.T) {
	f := newWatchAllStopE2E(t)
	ts := httptest.NewServer(f.s.Handler())
	t.Cleanup(ts.Close)
	acct := f.account()
	cases := []struct {
		name, repo, human, account string
		watchFirst                 bool
		wantRule                   string
		watchOwnerVisible          bool
	}{
		{"same_partition_human_then_watch", "acme/rb-hw", "github:alice", "", false, allStopReleaseRuleWatch, true},
		{"same_partition_watch_then_human", "acme/rb-wh", "github:alice", "", true, allStopReleaseRuleWatch, true},
		{"tenanted_captain_human_then_watch", "acme/rb-thw", "github:bcap", acct.String(), false, allStopReleaseRuleOwnerWithheld, false},
		{"tenanted_captain_watch_then_human", "acme/rb-twh", "github:bcap", acct.String(), true, allStopReleaseRuleOwnerWithheld, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			seat, _ := f.seatWithToken(c.repo)
			var order []string
			engageWatch := func() {
				w := f.act(f.s, seat, "/v0/all-stop/engage", watchEngageBody(c.repo, inHours(1)))
				if w.Code != http.StatusOK {
					t.Fatalf("watch engage = %d %s", w.Code, w.Body.String())
				}
				if c.watchOwnerVisible {
					order = append(order, seat.Subject())
				}
			}
			if c.watchFirst {
				engageWatch()
			}
			f.humanEngage(c.repo, c.human, c.account)
			order = append(order, c.human)
			if !c.watchFirst {
				engageWatch()
			}
			var reader string
			if c.account == "" {
				reader = f.bearer(c.human, nil, "read:runs")
			} else {
				reader = f.bearer(c.human, &acct, "read:runs")
			}
			w := f.get("/v0/all-stop?repo="+url.QueryEscape(c.repo), reader)
			if w.Code != http.StatusOK {
				t.Fatalf("REST status = %d %s", w.Code, w.Body.String())
			}
			var rest struct {
				ReleaseBy json.RawMessage `json:"release_by"`
			}
			e2eDecode(t, w, &rest)
			var rb allStopReleaseBy
			if err := json.Unmarshal(rest.ReleaseBy, &rb); err != nil {
				t.Fatalf("REST release_by %s: %v", rest.ReleaseBy, err)
			}
			if rb.Rule != c.wantRule || !reflect.DeepEqual(rb.OwnerSubjects, order) {
				t.Fatalf("REST release_by = %+v; want rule %q owners %v (stop order)", rb, c.wantRule, order)
			}
			viaMCP := releaseByOverMCP(t, ts, reader, c.repo)
			var a, b any
			_ = json.Unmarshal(rest.ReleaseBy, &a)
			_ = json.Unmarshal(viaMCP, &b)
			if !reflect.DeepEqual(a, b) {
				t.Fatalf("MCP release_by %s != REST %s", viaMCP, rest.ReleaseBy)
			}
			var mrb allStopReleaseBy
			if err := json.Unmarshal(viaMCP, &mrb); err != nil || !reflect.DeepEqual(mrb.OwnerSubjects, rb.OwnerSubjects) || mrb.Rule != rb.Rule {
				t.Fatalf("MCP release_by %s: order or rule differs from REST %s (err %v)", viaMCP, rest.ReleaseBy, err)
			}
		})
	}
}

func TestWatchAllStopE2E_ActConnection(t *testing.T) {
	for _, stalled := range []bool{true, false} {
		t.Run(fmt.Sprintf("stalledBody=%t", stalled), func(t *testing.T) {
			f := newWatchAllStopE2E(t)
			seat, _ := f.mint(watchAllStopE2ERepo, nil)
			token := seat.Token
			limit := timescale.D(400 * time.Millisecond)
			setVar(t, &watchAllStopActTimeout, limit)
			var entered atomic.Bool
			setVar(t, &watchAllStopInSeatTx, func(ctx context.Context, _ watchseat.Seat) error {
				entered.Store(true)
				<-ctx.Done()
				return ctx.Err()
			})
			ts := httptest.NewServer(f.s.Handler())
			defer ts.Close()
			conn, err := net.DialTimeout("tcp", ts.Listener.Addr().String(), timescale.D(3*time.Second))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			reader := bufio.NewReader(conn)
			exchange := func(method, path, body string, length int, want int, text string) {
				t.Helper()
				if err := conn.SetDeadline(time.Now().Add(6 * limit)); err != nil {
					t.Fatal(err)
				}
				if _, err := fmt.Fprintf(conn, "%s %s HTTP/1.1\r\nHost: localhost\r\nAuthorization: Bearer %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", method, path, token, length, body); err != nil {
					t.Fatal(err)
				}
				resp, err := http.ReadResponse(reader, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				raw, err := io.ReadAll(resp.Body)
				if err != nil || resp.StatusCode != want || !strings.Contains(string(raw), text) {
					t.Fatalf("%s: %d %s err=%v", path, resp.StatusCode, raw, err)
				}
			}
			body := watchEngageBody(watchAllStopE2ERepo, inHours(1))
			start := time.Now()
			if stalled {
				exchange("POST", "/v0/all-stop/engage", "{", len(body), 400, "timeout")
			} else {
				exchange("POST", "/v0/all-stop/engage", body, len(body), 503, allStopUnavailableCode)
				exchange("GET", "/v0/all-stop?repo="+watchAllStopE2ERepo, "", 0, 200, `"frozen":false`)
			}
			if elapsed := time.Since(start); elapsed < limit || elapsed > 5*limit || entered.Load() == stalled ||
				f.count("SELECT count(*) FROM audit_entries WHERE category=$1", allstop.CategoryEngaged) != 0 {
				t.Fatalf("elapsed=%v seat transaction=%v", elapsed, entered.Load())
			}
		})
	}
}

func TestWatchAllStopE2E_ReadOnlySeat(t *testing.T) {
	f := newWatchAllStopE2E(t)
	const repo = "acme/nested/read-only"
	f.seatCaptain(repo, nil)
	seq, _ := f.committedRow(captain.CategoryAssigned)
	seat, token := f.seatWithScopes(repo, seq, "read:runs")
	stop, _ := f.engage(seat, "existing hold", 1)
	for act, body := range map[string]string{
		"engage":  watchEngageBody(seat.Repository, inHours(1)),
		"release": releaseBody(seat.Repository, stop.Stop.StopID),
	} {
		before := f.lastSequence()
		w := f.do("POST", "/v0/all-stop/"+act, token, body)
		if w.Code != 403 || allStopErrCode(t, w) != "insufficient_scope" {
			t.Fatalf("%s: %d %s", act, w.Code, w.Body)
		}
		f.assertRefusal(before, "insufficient_scope")
		if status := f.status(token, seat.Repository); !status.Frozen || len(status.Stops) != 1 || status.Stops[0].StopID != stop.Stop.StopID {
			t.Fatalf("read-only status: %+v", status)
		}
	}
}

// Fail only the caller's first post-commit read. The pump has a different
// account and must still see the committed release of the NULL stop.
type humanCommitReadFault struct {
	AllStopStore
	committed atomic.Bool
}

func (s *humanCommitReadFault) Apply(ctx context.Context, p allstop.ApplyParams, decide func(allstop.State) (allstop.Event, error)) (*allstop.Applied, error) {
	a, err := s.AllStopStore.Apply(ctx, p, decide)
	s.committed.Store(err == nil)
	return a, err
}

func (s *humanCommitReadFault) ReadAdmission(ctx context.Context, scope allstop.AdmissionScope) (allstop.State, error) {
	if scope.AccountID == nil && s.committed.Swap(false) {
		return allstop.State{}, fmt.Errorf("post-commit read failed")
	}
	return s.AllStopStore.ReadAdmission(ctx, scope)
}

func TestAllStopVerbs_HumanAfterCommit(t *testing.T) {
	for _, transport := range []string{"REST", "MCP"} {
		t.Run(transport, func(t *testing.T) {
			f := newWatchAllStopE2E(t)
			mf := f.mcpHTTP()
			token := f.bearer(allStopTestOwner, nil, "read:runs", "write:runs")
			account := f.account()
			const repo = allStopVerbRepo
			fault := func(act allStopAct, body, stop string) {
				t.Helper()
				f.s.cfg.AllStopStore = &humanCommitReadFault{AllStopStore: f.store}
				defer func() { f.drain(); f.s.cfg.AllStopStore = f.store }()
				if transport == "REST" {
					w := f.do("POST", "/v0/all-stop/"+string(act), token, body)
					requireAllStopUnconfirmed(t, w, act, "post-commit read failed")
					return
				}
				args := map[string]any{"action": act, "repo": repo}
				want := "Each needs its own release"
				if act == allStopActEngage {
					args["reason"] = "emergency"
				} else {
					args["stop_id"], args["acknowledgment"] = stop, "reviewed"
					want = "one stop_id never releases another stop"
				}
				failed, _, detail := wpgToolResult(t, mf, token, callToolBody(1, "fishhawk_all_stop", args))
				if !failed || !strings.Contains(detail, allStopUnavailableCode) || !strings.Contains(detail, want) ||
					!strings.Contains(detail, "may already be in force") || !strings.Contains(detail, "Read the status") || !strings.Contains(detail, "do not assume") {
					t.Fatalf("missing %s recovery advice: %s", act, detail)
				}
			}
			body := engageBody(repo, "emergency")
			fault(allStopActEngage, body, "")
			status := f.status(token, repo)
			if !status.Frozen || len(status.Stops) != 1 {
				t.Fatalf("first engage lost: %+v", status)
			}
			first := status.Stops[0].StopID
			second := f.verb(token, "engage", body)
			if second.Stop.StopID == first || len(second.Stops) != 2 || !f.verb(token, "release", releaseBody(repo, first)).Frozen {
				t.Fatal("both stops must be released independently")
			}
			queue := &mcqFaultStore{activeBases: func() ([]mergequeue.Base, error) {
				return []mergequeue.Base{{Repo: repo, BaseRef: "main", AccountID: account.String()}}, nil
			}, admitNext: func(mergequeue.Base) (mergequeue.Admission, error) { return mergequeue.Admission{}, nil }}
			f.s.cfg.MergeQueue = queue
			release := releaseBody(repo, second.Stop.StopID)
			fault(allStopActRelease, release, second.Stop.StopID)
			if f.status(token, repo).Frozen || queue.called("AdmitNext") != 1 {
				t.Fatal("committed last release failed to resume the queue")
			}
			other := f.humanEngage(repo, "github:other", "")
			w := f.do("POST", "/v0/all-stop/release", token, release)
			status = f.status(token, repo)
			if w.Code != 409 || allStopErrCode(t, w) != "all_stop_already_released" || !status.Frozen || len(status.Stops) != 1 || status.Stops[0].StopID != other {
				t.Fatalf("old release retried: %d %s status=%+v", w.Code, w.Body, status)
			}
		})
	}
}
