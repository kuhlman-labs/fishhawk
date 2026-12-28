package server

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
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
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/signing"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// Cross-boundary handler tests for the officer of the watch's all-stop verbs
// (#6185, slice 6) on REAL Postgres stores: the seat, all-stop, run, audit,
// token, signing and crew-message stores, and the REAL Mailbox.Send (the
// default watchCrewSend), so every recipient-visible observation is read back
// from what a tenant can actually read. The verbs are PENDING on the watch
// allow-list, so the acts run with the seat on the request context (the
// handler-level behaviour #6186 enables) while every READ by a tenant goes
// through Handler() with a real bearer token.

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
	return f.seatWithCaptainSeq(repo, 1)
}

// seatWithLiveCaptain seats github:captain on repo first, so bearer auth's
// seat check (the attaching captain still sits) admits the minted token.
func (f *watchAllStopE2E) seatWithLiveCaptain(repo string) (watchseat.Seat, string) {
	f.t.Helper()
	cp := &captainPG{pool: f.pool, audit: audit.NewPostgresRepository(f.pool)}
	e := cp.seedEntry(f.t, captain.CategoryAssigned, map[string]any{
		"repo": repo, "subject": "github:captain", "identity_verified": captain.IdentityVerified("github:captain")})
	return f.seatWithCaptainSeq(repo, e.Sequence)
}

func (f *watchAllStopE2E) seatWithCaptainSeq(repo string, captainSeq int64) (watchseat.Seat, string) {
	f.t.Helper()
	tok, err := f.tokens.Issue(context.Background(), watchseat.SubjectPrefix+repo, []string{"read:runs", "write:runs"})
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
// on the context, because the routes are pending) and waits for the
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
	srv.waitWatchActNotices()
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

func (f *watchAllStopE2E) do(method, path, bearer, body string) *httptest.ResponseRecorder {
	f.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+bearer)
	w := httptest.NewRecorder()
	f.s.Handler().ServeHTTP(w, req)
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

// TestWatchAllStopE2E_PendingRoutesRefusedThroughMintedToken: the seat's
// minted token through bearerAuth and the watch fence reaches no all-stop
// handler while the entries are pending: each route answers 403
// watch_verb_unavailable with exactly one refusal row, and no all-stop row
// is written.
func TestWatchAllStopE2E_PendingRoutesRefusedThroughMintedToken(t *testing.T) {
	f := newWatchAllStopE2E(t)
	_, tok := f.seatWithLiveCaptain(watchAllStopE2ERepo)
	calls := []struct{ method, path, body string }{
		{http.MethodGet, "/v0/all-stop?repo=" + url.QueryEscape(watchAllStopE2ERepo), ""},
		{http.MethodPost, "/v0/all-stop/engage", watchEngageBody(watchAllStopE2ERepo, inHours(1))},
		{http.MethodPost, "/v0/all-stop/release", releaseBody(watchAllStopE2ERepo, uuid.NewString())},
	}
	for i, c := range calls {
		w := f.do(c.method, c.path, tok, c.body)
		if w.Code != http.StatusForbidden || allStopErrCode(t, w) != "watch_verb_unavailable" {
			t.Fatalf("%s %s = %d %s; want 403 watch_verb_unavailable", c.method, c.path, w.Code, w.Body.String())
		}
		if n := f.count(`SELECT count(*) FROM audit_entries WHERE category = $1 AND payload->>'code' = 'watch_verb_unavailable'`,
			auditWatchActionRefused); n != i+1 {
			t.Fatalf("after %s %s: refusal rows = %d, want %d (one per request)", c.method, c.path, n, i+1)
		}
	}
	if n := f.count(`SELECT count(*) FROM audit_entries WHERE category = ANY($1)`,
		[]string{allstop.CategoryEngaged, allstop.CategoryReleased}); n != 0 {
		t.Fatalf("all-stop rows = %d, want 0", n)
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
	for _, q := range []string{"", "?category=" + allstop.CategoryEngaged, "?category=" + allstop.CategoryReleased} {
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
// all-stop act: a JSON entry's "category" field anywhere in the document, or
// a CSV row's category column. A notice's act_category is not an act row.
func allStopRowsIn(t *testing.T, name, body string) int {
	t.Helper()
	isAct := func(c string) bool { return c == allstop.CategoryEngaged || c == allstop.CategoryReleased }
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
func (f *watchAllStopE2E) assertNoticeAs(tok string, rcpt, foreign uuid.UUID, actSeq int64, stopID string, expires time.Time, rule, reason string) {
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
	if strings.Contains(body, foreign.String()) || strings.Contains(body, reason) {
		f.t.Errorf("run %s notice names the other account's run or the reason: %s", rcpt, body)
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
			f.assertNoticeAs(bTok, runB, runA, engSeq, stopID, exp, allStopReleaseRuleWatch, "is wedged")
			f.assertNoticeAs(aTok, runA, runB, engSeq, stopID, exp, allStopReleaseRuleWatch, "is wedged")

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
				f.s.waitWatchActNotices()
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
				f.assertNoticeAs(bTok, runB, runA, relSeq, stopID, exp, watchAllStopReleasedRule, "is wedged")
				f.assertNoticeAs(aTok, runA, runB, relSeq, stopID, exp, watchAllStopReleasedRule, "is wedged")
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

// releaseByOverMCP reads release_by through the registered fishhawk_all_stop
// status tool, over the SDK's in-memory transport, dialing srv with bearer.
func releaseByOverMCP(t *testing.T, ts *httptest.Server, bearer, repo string) json.RawMessage {
	t.Helper()
	ctx := context.Background()
	mcpSrv := mcpserver.NewServer(mcpserver.Config{BackendURL: ts.URL, APIToken: bearer})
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
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "fishhawk_all_stop", Arguments: map[string]any{"action": "status", "repo": repo}})
	if err != nil || res.IsError {
		t.Fatalf("fishhawk_all_stop status: err %v result %s", err, toolText(res))
	}
	raw, _ := json.Marshal(res.StructuredContent)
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
