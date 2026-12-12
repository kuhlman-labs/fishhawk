package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captain"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// Watch seat end to end over real Postgres (ADR-151 D1/D2, E116.2 / #5711):
// HTTP -> bearerAuth identity and fence -> the real watchseat store, the real
// api_tokens repository and the real captain.Store. Every retirement is read
// back from the watch_seats row, the token row and the audit chain BEFORE any
// watch request, so the lazy per-request check cannot mask a missing eager
// captain hook.

const watchPGRepo = "acme/watch"

type watchPG struct {
	t      *testing.T
	pool   *pgxpool.Pool
	srv    *Server
	tokens apitoken.Repository
	seats  *watchseat.PostgresRepository
}

func newWatchPG(t *testing.T) *watchPG {
	t.Helper()
	pool := pgtest.NewPool(t)
	f := &watchPG{t: t, pool: pool, tokens: apitoken.NewPostgresRepository(pool), seats: watchseat.NewPostgresRepository(pool)}
	f.srv = New(Config{
		Addr:          "127.0.0.1:0",
		APITokenRepo:  f.tokens,
		RunRepo:       run.NewPostgresRepository(pool),
		AuditRepo:     audit.NewPostgresRepository(pool),
		CaptainStore:  captain.NewStore(pool),
		WatchSeatRepo: f.seats,
	})
	return f
}

func (f *watchPG) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), sql, args...); err != nil {
		f.t.Fatalf("exec %q: %v", sql, err)
	}
}

func (f *watchPG) bearer(subject string, scopes ...string) string {
	f.t.Helper()
	tok, err := f.tokens.Issue(context.Background(), subject, scopes)
	if err != nil {
		f.t.Fatalf("issue: %v", err)
	}
	return tok.PlainText
}

func (f *watchPG) do(method, path, bearer, body string) *httptest.ResponseRecorder {
	f.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+bearer)
	w := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(w, req)
	return w
}

func (f *watchPG) mustStatus(w *httptest.ResponseRecorder, status int, what string) {
	f.t.Helper()
	if w.Code != status {
		f.t.Fatalf("%s = %d %s, want %d", what, w.Code, w.Body.String(), status)
	}
}

func (f *watchPG) attach(bearer, body string) watchSeatAttachResponse {
	f.t.Helper()
	w := f.do("POST", "/v0/watch-seats", bearer, body)
	f.mustStatus(w, http.StatusCreated, "attach")
	var resp watchSeatAttachResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		f.t.Fatal(err)
	}
	return resp
}

// row reads a watch_seats row straight from the table.
func (f *watchPG) row(seatID string) (retiredReason *string, grants []string, spendCap *float64, delay *int) {
	f.t.Helper()
	if err := f.pool.QueryRow(context.Background(),
		`SELECT retired_reason, grants, spend_cap_usd::float8, delay_threshold_minutes FROM watch_seats WHERE id = $1`, seatID).
		Scan(&retiredReason, &grants, &spendCap, &delay); err != nil {
		f.t.Fatalf("read seat row: %v", err)
	}
	return
}

func (f *watchPG) tokenRevoked(id string) bool {
	f.t.Helper()
	tok, err := f.tokens.GetByID(context.Background(), uuid.MustParse(id))
	if err != nil {
		f.t.Fatalf("token: %v", err)
	}
	return tok.RevokedAt != nil
}

// auditRows returns the payloads of category's rows naming seatID.
func (f *watchPG) auditRows(category, seatID string) []map[string]any {
	f.t.Helper()
	rows, err := f.pool.Query(context.Background(),
		`SELECT payload FROM audit_entries WHERE category = $1 AND payload->>'seat_id' = $2 ORDER BY sequence`, category, seatID)
	if err != nil {
		f.t.Fatalf("read audit: %v", err)
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			f.t.Fatal(err)
		}
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		out = append(out, m)
	}
	return out
}

// requireRetiredBy asserts, from the database, that the captain event
// retired the seat with reason category, revoked its token and recorded it.
func (f *watchPG) requireRetiredBy(seat watchSeatAttachResponse, category string) {
	f.t.Helper()
	reason, _, _, _ := f.row(seat.Seat.SeatID)
	if reason == nil || *reason != category {
		f.t.Fatalf("seat after %s: retired_reason = %v, want %s (the eager hook did not run)", category, reason, category)
	}
	if !f.tokenRevoked(seat.Seat.TokenID) {
		f.t.Fatalf("seat token still active after %s", category)
	}
	rows := f.auditRows(auditWatchSeatRetired, seat.Seat.SeatID)
	if len(rows) != 1 || rows[0]["reason"] != category || rows[0]["token_revoked"] != true || rows[0]["captain_event_sequence"] == nil {
		f.t.Fatalf("watch_seat_retired rows = %v", rows)
	}
}

func TestWatchSeatPG_EndToEnd(t *testing.T) {
	f := newWatchPG(t)
	runID := uuid.New()
	f.exec(`INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind, workflow_spec)
		VALUES ($1, $2, 'feature_change', 'sha', 'cli', 'running', 'local', $3)`, runID, watchPGRepo, trivialSpec)
	capB := f.bearer("github:captain", "write:approvals", "write:runs", "read:runs")
	bobB := f.bearer("github:bob", "write:approvals", "write:runs", "read:runs")
	verb := func(bearer, name, body string) {
		t.Helper()
		f.mustStatus(f.do("POST", "/v0/captain/"+name, bearer, body), http.StatusOK, "captain "+name)
	}
	repoBody := `{"repo":"` + watchPGRepo + `"}`
	verb(capB, "claim", repoBody)

	// Non-default grant and parameters round-trip POST -> row -> GET -> audit.
	seat1 := f.attach(capB, `{"repository":"`+watchPGRepo+`","grant":["all_stop","maintenance_window","hold_dispatch","verification_jobs"],"spend_cap_usd":12.5,"delay_threshold_minutes":90}`)
	reason, grants, spend, delay := f.row(seat1.Seat.SeatID)
	if reason != nil || strings.Join(grants, ",") != "all_stop,maintenance_window,hold_dispatch,verification_jobs" ||
		spend == nil || *spend != 12.5 || delay == nil || *delay != 90 {
		t.Fatalf("stored row: reason %v grants %v spend %v delay %v", reason, grants, spend, delay)
	}
	g := f.do("GET", "/v0/watch-seats?repository="+watchPGRepo, capB, "")
	f.mustStatus(g, 200, "GET seat")
	var got watchSeatGetResponse
	_ = json.Unmarshal(g.Body.Bytes(), &got)
	if !got.Attached || got.Seat == nil || got.Seat.Generation != 1 || *got.Seat.SpendCapUSD != 12.5 || *got.Seat.DelayThresholdMinutes != 90 ||
		strings.Join(got.Seat.Grant, ",") != strings.Join(grants, ",") {
		t.Fatalf("GET = %s", g.Body.String())
	}
	att := f.auditRows(auditWatchSeatAttached, seat1.Seat.SeatID)
	if len(att) != 1 || att[0]["spend_cap_usd"] != 12.5 || att[0]["delay_threshold_minutes"] != float64(90) ||
		len(att[0]["grant"].([]any)) != 4 || att[0]["unproven"] != true {
		t.Fatalf("watch_seat_attached = %v", att)
	}

	// The minted bearer reads its run and is fenced off a verb.
	f.mustStatus(f.do("GET", "/v0/runs/"+runID.String(), seat1.Token, ""), 200, "watch reads its run")
	w := f.do("POST", "/v0/runs/"+runID.String()+"/cancel", seat1.Token, `{"reason":"x"}`)
	if w.Code != 403 || !strings.Contains(w.Body.String(), "watch_route_forbidden") {
		t.Fatalf("watch cancel = %d %s, want 403 watch_route_forbidden", w.Code, w.Body.String())
	}
	var refused int
	_ = f.pool.QueryRow(context.Background(), `SELECT count(*) FROM audit_entries WHERE category = $1 AND payload->>'code' = 'watch_route_forbidden'`,
		auditWatchActionRefused).Scan(&refused)
	if refused != 1 {
		t.Fatalf("watch_action_refused rows = %d, want 1", refused)
	}

	// captain_relinquished retires seat 1 eagerly.
	verb(capB, "relinquish", repoBody)
	f.requireRetiredBy(seat1, captain.CategoryRelinquished)
	// The revoked bearer authenticates as nothing (an untenanted run read is
	// open to anonymous here), so probe a route that requires a token.
	f.mustStatus(f.do("GET", "/v0/watch-seats?repository="+watchPGRepo, seat1.Token, ""), http.StatusUnauthorized, "retired watch bearer")

	// captain_claimed retires a live seat attached under an EARLIER captain
	// record (seeded by construction while the repository is vacant: a seat
	// the relinquish hook missed).
	subj, _ := watchseat.SubjectFor(watchPGRepo)
	stray, err := f.tokens.Issue(context.Background(), subj, watchseat.Scopes())
	if err != nil {
		t.Fatal(err)
	}
	straySeat, err := f.seats.Attach(context.Background(), watchseat.AttachParams{Repository: watchPGRepo, Grants: []string{},
		TokenID: stray.ID.String(), AttachedBy: "github:captain", CaptainSubject: "github:captain", CaptainSequence: seat1.Seat.CaptainSequence,
		Unproven: true, ProofBasis: watchseat.ProofBasisInterimCaptainCredential})
	if err != nil {
		t.Fatal(err)
	}
	verb(capB, "claim", repoBody)
	f.requireRetiredBy(watchSeatAttachResponse{Seat: renderWatchSeat(straySeat)}, captain.CategoryClaimed)

	// captain_assigned (offer then accept) retires the new captain's seat.
	seat3 := f.attach(capB, `{"repository":"`+watchPGRepo+`","grant":[]}`)
	if seat3.Seat.Generation != 3 {
		t.Fatalf("third seat generation = %d, want 3", seat3.Seat.Generation)
	}
	verb(capB, "offer", `{"repo":"`+watchPGRepo+`","successor":"github:bob"}`)
	verb(bobB, "accept", repoBody)
	f.requireRetiredBy(seat3, captain.CategoryAssigned)
	// The revoked bearer authenticates as nothing (an untenanted run read is
	// open to anonymous here), so probe a route that requires a token.
	f.mustStatus(f.do("GET", "/v0/watch-seats?repository="+watchPGRepo, seat3.Token, ""), http.StatusUnauthorized, "retired watch bearer")

	// Concurrent attach by the new captain: exactly one 201 and one 409, and
	// every token but the winner's is revoked.
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i] = f.do("POST", "/v0/watch-seats", bobB, `{"repository":"`+watchPGRepo+`","grant":[]}`).Code
		}(i)
	}
	wg.Wait()
	if got := codes[0] + codes[1]; got != 201+409 || codes[0] == codes[1] {
		t.Fatalf("concurrent attach codes = %v, want one 201 and one 409", codes)
	}
	live, err := f.seats.GetLive(context.Background(), "", watchPGRepo)
	if err != nil {
		t.Fatal(err)
	}
	toks, err := f.tokens.ListForSubject(context.Background(), subj)
	if err != nil {
		t.Fatal(err)
	}
	if len(toks) != 1 || toks[0].ID.String() != live.TokenID {
		t.Fatalf("active watch tokens = %d, want exactly the winner's", len(toks))
	}
}

// TestWatchSeatPG_UniqueViolationsMapToSeatExists: both unique indexes
// (one live seat; one row per generation) map to ErrSeatExists. The
// generation case is isolated by a test-only trigger that pins the inserted
// generation to an existing retired row's, so the live index cannot fire.
func TestWatchSeatPG_UniqueViolationsMapToSeatExists(t *testing.T) {
	f := newWatchPG(t)
	ctx := context.Background()
	subj, _ := watchseat.SubjectFor(watchPGRepo)
	attach := func() (watchseat.Seat, error) {
		tok, err := f.tokens.Issue(ctx, subj, watchseat.Scopes())
		if err != nil {
			t.Fatal(err)
		}
		return f.seats.Attach(ctx, watchseat.AttachParams{Repository: watchPGRepo, Grants: []string{}, TokenID: tok.ID.String(),
			AttachedBy: "github:c", CaptainSubject: "github:c", CaptainSequence: 1, Unproven: true,
			ProofBasis: watchseat.ProofBasisInterimCaptainCredential})
	}
	first, err := attach()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := attach(); !errors.Is(err, watchseat.ErrSeatExists) {
		t.Fatalf("live-index violation = %v, want ErrSeatExists", err)
	}
	if _, err := f.seats.Retire(ctx, "", first.ID, watchseat.RetireParams{Reason: watchseat.ReasonRetiredByHuman, By: "github:c"}); err != nil {
		t.Fatal(err)
	}
	f.exec(`CREATE FUNCTION watch_test_pin_generation() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN NEW.generation := 1; RETURN NEW; END $$`)
	f.exec(`CREATE TRIGGER watch_test_pin_generation BEFORE INSERT ON watch_seats FOR EACH ROW EXECUTE FUNCTION watch_test_pin_generation()`)
	if _, err := attach(); !errors.Is(err, watchseat.ErrSeatExists) {
		t.Fatalf("generation-index violation = %v, want ErrSeatExists", err)
	}
}

// TestWatchSeatPG_CrewMessagesEndToEnd is the cross-boundary walk for the
// watch crew-message lane (E116.4 / #5713, ADR-151 D2/D7). A real
// watch/<repository> api token, minted by the captain's attach with
// watchseat.Scopes(), drives s.Handler() through bearerAuth,
// resolveWatchSeat, fenceWatchSeat and the crew handlers into the Postgres
// chain and projection. Per approval condition N3 the repository notice is
// addressed to captain; an operator still lists it through the repository
// anchor.
func TestWatchSeatPG_CrewMessagesEndToEnd(t *testing.T) {
	f := newWatchPG(t)
	ctx := context.Background()
	f.srv = New(Config{
		Addr:          "127.0.0.1:0",
		APITokenRepo:  f.tokens,
		RunRepo:       run.NewPostgresRepository(f.pool),
		AuditRepo:     audit.NewPostgresRepository(f.pool),
		CaptainStore:  captain.NewStore(f.pool),
		WatchSeatRepo: f.seats,
		CrewMailbox:   crewmessage.NewMailbox(f.pool, 0),
	})
	// The captain claim derives the repository's approval predicate from a run.
	f.exec(`INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind, workflow_spec)
		VALUES ($1, $2, 'feature_change', 'sha', 'cli', 'running', 'local', $3)`, uuid.New(), watchPGRepo, trivialSpec)
	capB := f.bearer("github:captain", "write:approvals", "write:runs", "read:runs")
	f.mustStatus(f.do("POST", "/v0/captain/claim", capB, `{"repo":"`+watchPGRepo+`"}`), http.StatusOK, "captain claim")
	seat := f.attach(capB, `{"repository":"`+watchPGRepo+`","grant":[]}`)
	watchSubject := watchseat.SubjectPrefix + watchPGRepo
	opB := f.bearer("github:operator", "read:runs", "read:audit", "write:stages")

	countSent := func() int {
		t.Helper()
		var n int
		if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM audit_entries WHERE category = $1`, crewmessage.CategorySent).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	refusals := func(code string) int {
		t.Helper()
		var n int
		if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM audit_entries WHERE category = $1 AND payload->>'code' = $2 AND payload->>'seat_id' = $3`,
			auditWatchActionRefused, code, seat.Seat.SeatID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	sendAs := func(bearer, doc string) crewMessageResponse {
		t.Helper()
		w := f.do("POST", "/v0/crew-messages", bearer, doc)
		f.mustStatus(w, http.StatusCreated, "crew send")
		var resp crewMessageResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		return resp
	}
	list := func(bearer, query string) []crewMessageResponse {
		t.Helper()
		w := f.do("GET", "/v0/crew-messages"+query, bearer, "")
		f.mustStatus(w, http.StatusOK, "crew list "+query)
		var resp crewMessageListResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		return resp.Items
	}

	// 1. The watch bearer sends a repository-anchored notice to captain: 201,
	// sender_role watch, on the global chain with the watch as agent actor.
	notice := sendAs(seat.Token, crewDoc("notice", "", "captain", `{"repository":"`+watchPGRepo+`"}`, `{"summary":"WATCH-E2E queue stalled"}`))
	if notice.SenderRole != string(crewmessage.RoleWatch) || notice.Anchor.Repository != watchPGRepo || notice.Anchor.RunID != nil {
		t.Fatalf("notice = %+v, want sender_role watch on the repository anchor", notice)
	}
	var actorKind, actorSubject string
	var runID *uuid.UUID
	if err := f.pool.QueryRow(ctx, `SELECT actor_kind, actor_subject, run_id FROM audit_entries WHERE sequence = $1`, notice.SentSequence).
		Scan(&actorKind, &actorSubject, &runID); err != nil {
		t.Fatal(err)
	}
	if actorKind != string(audit.ActorAgent) || actorSubject != watchSubject || runID != nil {
		t.Fatalf("chain entry = %s/%s run %v, want agent/%s on the global chain", actorKind, actorSubject, runID, watchSubject)
	}
	// Another repository holds a row (an operator's captain-sent notice).
	other := sendAs(opB, crewDoc("notice", "", "captain", `{"repository":"acme/other"}`, `{"summary":"OTHER-REPO"}`))

	// 2. An operator lists the watch notice through the repository anchor and
	// reads it rendered inside the envelope.
	if items := list(opB, "?repository="+watchPGRepo); len(items) != 1 || items[0].SentSequence != notice.SentSequence {
		t.Fatalf("operator repository list = %+v, want exactly the watch notice", items)
	}
	requireOnlyInsideEnvelope(t, decodeCrewGet(t, f.do("GET", seqPath(notice.SentSequence), opB, "")).Rendered, "WATCH-E2E")

	// 3. The watch lists its own repository (only its rows) and reads its
	// notice; the other repository's row is 404 with ONE refusal row (N7).
	if items := list(seat.Token, "?repository="+watchPGRepo); len(items) != 1 || items[0].SentSequence != notice.SentSequence {
		t.Fatalf("watch own-repository list = %+v, want exactly its notice", items)
	}
	requireOnlyInsideEnvelope(t, decodeCrewGet(t, f.do("GET", seqPath(notice.SentSequence), seat.Token, "")).Rendered, "WATCH-E2E")
	w := f.do("GET", seqPath(other.SentSequence), seat.Token, "")
	requireCrewRefusal(t, w, http.StatusNotFound, "crew_message_not_found")
	if strings.Contains(w.Body.String(), "OTHER-REPO") {
		t.Fatal("the 404 leaked the other repository's message")
	}
	if n := refusals("crew_message_not_found"); n != 1 {
		t.Fatalf("crew_message_not_found refusal rows = %d, want 1", n)
	}

	// 4. The fence binds the watch's list to its repository.
	for i, q := range []string{"?repository=acme/other", ""} {
		requireCrewRefusal(t, f.do("GET", "/v0/crew-messages"+q, seat.Token, ""), http.StatusForbidden, "watch_repository_mismatch")
		if n := refusals("watch_repository_mismatch"); n != i+1 {
			t.Fatalf("watch_repository_mismatch refusal rows = %d, want %d", n, i+1)
		}
	}

	// 5. A watch work_request is refused before the mailbox: nothing sent,
	// exactly one watch_action_refused row.
	before := countSent()
	requireCrewRefusal(t, f.do("POST", "/v0/crew-messages", seat.Token,
		workRequestDoc(`{"repository":"`+watchPGRepo+`"}`)),
		http.StatusForbidden, "watch_type_not_permitted")
	if got := countSent(); got != before {
		t.Fatalf("crew_message_sent entries %d -> %d after a refused watch work_request", before, got)
	}
	if n := refusals("watch_type_not_permitted"); n != 1 {
		t.Fatalf("watch_type_not_permitted refusal rows = %d, want 1", n)
	}
}

func seqPath(n int64) string { return "/v0/crew-messages/" + strconv.FormatInt(n, 10) }

// wpgToolResult posts one tools/call body to /mcp with bearer and decodes
// the raw response (a JSON body or an SSE "data:" frame) into the tool
// result's error flag, structured output and text content.
func wpgToolResult(t *testing.T, mf *mcpFixture, bearer, call string) (isError bool, structured json.RawMessage, text string) {
	t.Helper()
	status, body := mf.postMCP(t, bearer, "", call)
	if status != http.StatusOK {
		t.Fatalf("/mcp status = %d, want 200:\n%s", status, body)
	}
	payload := strings.TrimSpace(body)
	for _, line := range strings.Split(body, "\n") {
		if d, ok := strings.CutPrefix(line, "data:"); ok {
			payload = strings.TrimSpace(d)
			break
		}
	}
	var env struct {
		Result *struct {
			IsError           bool            `json:"isError"`
			StructuredContent json.RawMessage `json:"structuredContent"`
			Content           []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(payload), &env); err != nil {
		t.Fatalf("decode /mcp response: %v\n%s", err, body)
	}
	if env.Error != nil || env.Result == nil {
		t.Fatalf("/mcp JSON-RPC error or no result:\n%s", body)
	}
	var b strings.Builder
	for _, c := range env.Result.Content {
		b.WriteString(c.Text)
	}
	return env.Result.IsError, env.Result.StructuredContent, b.String()
}

// TestWatchSeat_ReadsOverMCPHTTPCrewRoundTrip is the SUCCESSFUL crew round
// trip over /mcp for a watch seat (#5845): a real watch/<repository> api
// token, minted by the captain's attach, calls fishhawk_send_crew_message
// over /mcp (the watch tool gate, the real mcpserver tool, the REST dial-back
// through bearerAuth, resolveWatchSeat and fenceWatchSeat, the crew handler,
// the Postgres chain and projection), then fishhawk_read_crew_messages with
// its own repository lists that message's sequence. No watch_action_refused
// row is appended. It needs Postgres because crewmessage.Mailbox is concrete
// over a pgx DBTX; the refused /mcp crew arms that never reach the mailbox
// are in TestWatchSeat_ReadsOverMCPHTTP (watch_seat_reads_test.go), whose
// name prefix this test shares.
func TestWatchSeat_ReadsOverMCPHTTPCrewRoundTrip(t *testing.T) {
	f := newWatchPG(t)
	ctx := context.Background()
	ts := httptest.NewUnstartedServer(nil)
	t.Cleanup(ts.Close)
	addr := ts.Listener.Addr().String()
	f.srv = New(Config{
		Addr:             addr,
		MCPSelfURL:       "http://" + addr,
		MCPServerFactory: testMCPServerFactory,
		APITokenRepo:     f.tokens,
		RunRepo:          run.NewPostgresRepository(f.pool),
		AuditRepo:        audit.NewPostgresRepository(f.pool),
		CaptainStore:     captain.NewStore(f.pool),
		WatchSeatRepo:    f.seats,
		CrewMailbox:      crewmessage.NewMailbox(f.pool, 0),
	})
	if f.srv.mcpRoute.mode != mcpRouteEnabled {
		t.Fatalf("route mode = %v (reason %q), want mcpRouteEnabled on a loopback httptest listener", f.srv.mcpRoute.mode, f.srv.mcpRoute.reason)
	}
	ts.Config.Handler = f.srv.Handler()
	ts.Start()
	mf := &mcpFixture{ts: ts, server: f.srv}

	// The captain claim derives the repository's approval predicate from a run.
	f.exec(`INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind, workflow_spec)
		VALUES ($1, $2, 'feature_change', 'sha', 'cli', 'running', 'local', $3)`, uuid.New(), watchPGRepo, trivialSpec)
	capB := f.bearer("github:captain", "write:approvals", "write:runs", "read:runs")
	f.mustStatus(f.do("POST", "/v0/captain/claim", capB, `{"repo":"`+watchPGRepo+`"}`), http.StatusOK, "captain claim")
	seat := f.attach(capB, `{"repository":"`+watchPGRepo+`","grant":[]}`)

	refusals := func() int {
		t.Helper()
		var n int
		if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM audit_entries WHERE category = $1 AND payload->>'seat_id' = $2`,
			auditWatchActionRefused, seat.Seat.SeatID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	isErr, structured, text := wpgToolResult(t, mf, seat.Token, callToolBody(1, "fishhawk_send_crew_message", map[string]any{
		"message": map[string]any{
			"schema_version": "crew-message-v1",
			"type":           "notice",
			"recipient_role": "captain",
			"anchor":         map[string]any{"repository": watchPGRepo},
			"payload":        map[string]any{"summary": "WATCH-MCP round trip"},
		},
	}))
	if isErr {
		t.Fatalf("fishhawk_send_crew_message over /mcp failed for the watch bearer: %s", text)
	}
	var sent struct {
		Message struct {
			SentSequence int64  `json:"sent_sequence"`
			SenderRole   string `json:"sender_role"`
			Anchor       struct {
				Repository string `json:"repository"`
			} `json:"anchor"`
		} `json:"message"`
	}
	if err := json.Unmarshal(structured, &sent); err != nil {
		t.Fatalf("decode send output: %v\n%s", err, structured)
	}
	if sent.Message.SentSequence <= 0 || sent.Message.SenderRole != string(crewmessage.RoleWatch) || sent.Message.Anchor.Repository != watchPGRepo {
		t.Fatalf("send output = %s, want a watch notice on %s with a sequence", structured, watchPGRepo)
	}
	var onChain int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM audit_entries WHERE sequence = $1 AND category = $2`,
		sent.Message.SentSequence, crewmessage.CategorySent).Scan(&onChain); err != nil {
		t.Fatal(err)
	}
	if onChain != 1 {
		t.Fatalf("crew_message_sent entries at sequence %d = %d, want 1 (the send reached the Postgres chain)", sent.Message.SentSequence, onChain)
	}

	isErr, structured, text = wpgToolResult(t, mf, seat.Token, callToolBody(2, "fishhawk_read_crew_messages", map[string]any{
		"repository": watchPGRepo,
	}))
	if isErr {
		t.Fatalf("fishhawk_read_crew_messages over /mcp failed for the watch bearer: %s", text)
	}
	var listed struct {
		Messages []struct {
			SentSequence int64 `json:"sent_sequence"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(structured, &listed); err != nil {
		t.Fatalf("decode read output: %v\n%s", err, structured)
	}
	if len(listed.Messages) != 1 || listed.Messages[0].SentSequence != sent.Message.SentSequence {
		t.Fatalf("watch repository listing over /mcp = %s, want exactly sequence %d", structured, sent.Message.SentSequence)
	}
	if n := refusals(); n != 0 {
		t.Fatalf("the /mcp crew round trip appended %d watch_action_refused rows for the seat, want 0", n)
	}
}

// --- Captain repository partition (#6207, Captain ruling D89 = C).

// seedPartitionAccount inserts a workspace account row and returns its id.
func (f *watchPG) seedPartitionAccount() uuid.UUID {
	f.t.Helper()
	acct := uuid.New()
	f.exec(`INSERT INTO accounts (id, account_key) VALUES ($1, $2)`, acct, "watch-"+acct.String()[:8])
	return acct
}

// seedPartitionRun inserts a trivial-spec run of watchPGRepo in acct's
// partition (nil = untenanted), the claim predicate's input.
func (f *watchPG) seedPartitionRun(acct *uuid.UUID) uuid.UUID {
	f.t.Helper()
	id := uuid.New()
	f.exec(`INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind, workflow_spec, account_id)
		VALUES ($1, $2, 'feature_change', 'sha', 'cli', 'running', 'local', $3, $4)`, id, watchPGRepo, trivialSpec, acct)
	return id
}

func (f *watchPG) tenantedBearer(subject string, acct uuid.UUID, scopes ...string) string {
	f.t.Helper()
	tok, err := f.tokens.IssueForAccount(context.Background(), subject, scopes, acct.String())
	if err != nil {
		f.t.Fatalf("issue for account: %v", err)
	}
	return tok.PlainText
}

// requireNoWatchSeatWritten asserts, from the database, that no seat row, no
// watch_seat_attached row and no active watch token exist for watchPGRepo.
func (f *watchPG) requireNoWatchSeatWritten() {
	f.t.Helper()
	ctx := context.Background()
	var seats, attached int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM watch_seats WHERE repository = $1`, watchPGRepo).Scan(&seats); err != nil {
		f.t.Fatal(err)
	}
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM audit_entries WHERE category = $1 AND payload->>'repository' = $2`,
		auditWatchSeatAttached, watchPGRepo).Scan(&attached); err != nil {
		f.t.Fatal(err)
	}
	subj, _ := watchseat.SubjectFor(watchPGRepo)
	toks, err := f.tokens.ListForSubject(ctx, subj)
	if err != nil {
		f.t.Fatal(err)
	}
	if seats != 0 || attached != 0 || len(toks) != 0 {
		f.t.Fatalf("a refused attach wrote: %d watch_seats rows, %d watch_seat_attached rows, %d watch tokens; want 0, 0, 0", seats, attached, len(toks))
	}
}

// TestWatchSeatPG_AttachByRepositoryPartitionCaptainWithTenantedToken (C6 /
// D2): the repository is untenanted and github:captain sits there (claimed
// with an untenanted bearer). The SAME subject's TENANTED bearer is refused
// 409 captain_partition_mismatch, so no seat lands in the attacher's
// partition. The attacher's partition holds no captain entry, but the
// repository-partition read WOULD find the captain, so only the partition
// refusal stops the attach.
func TestWatchSeatPG_AttachByRepositoryPartitionCaptainWithTenantedToken(t *testing.T) {
	f := newWatchPG(t)
	f.srv.cfg.RepoPartitions = staticRepoPartitions{watchPGRepo: {Basis: captainPartitionBasisAppNotInstalled}}
	acct := f.seedPartitionAccount()
	f.seedPartitionRun(nil)
	capU := f.bearer("github:captain", "write:approvals", "write:runs", "read:runs")
	f.mustStatus(f.do("POST", "/v0/captain/claim", capU, `{"repo":"`+watchPGRepo+`"}`), http.StatusOK, "untenanted claim")

	capA := f.tenantedBearer("github:captain", acct, "write:approvals", "write:runs", "read:runs")
	w := f.do("POST", "/v0/watch-seats", capA, `{"repository":"`+watchPGRepo+`","grant":[]}`)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"code":"captain_partition_mismatch"`) ||
		!strings.Contains(w.Body.String(), `"caller_partition":"account"`) || !strings.Contains(w.Body.String(), `"repository_partition":"untenanted"`) {
		t.Fatalf("tenanted attach on an untenanted repository = %d %s, want 409 captain_partition_mismatch", w.Code, w.Body.String())
	}
	f.requireNoWatchSeatWritten()
}

// TestWatchSeatPG_AttachInRepositoryPartitionReachesRuns (C6 positive arm,
// D3): the repository is mapped to account A, the captain claims there with
// an A bearer, and the same A bearer attaches. The minted watch token reads
// the repository's runs.
func TestWatchSeatPG_AttachInRepositoryPartitionReachesRuns(t *testing.T) {
	f := newWatchPG(t)
	acct := f.seedPartitionAccount()
	f.srv.cfg.RepoPartitions = staticRepoPartitions{watchPGRepo: {AccountID: &acct, Basis: captainPartitionBasisInstallationAccount}}
	runA := f.seedPartitionRun(&acct)
	capA := f.tenantedBearer("github:captain", acct, "write:approvals", "write:runs", "read:runs")
	f.mustStatus(f.do("POST", "/v0/captain/claim", capA, `{"repo":"`+watchPGRepo+`"}`), http.StatusOK, "account claim")

	seat := f.attach(capA, `{"repository":"`+watchPGRepo+`","grant":[]}`)
	var seatAcct *uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `SELECT account_id FROM watch_seats WHERE id = $1`, seat.Seat.SeatID).Scan(&seatAcct); err != nil {
		t.Fatal(err)
	}
	if seatAcct == nil || *seatAcct != acct || seat.Seat.CaptainSubject != "github:captain" {
		t.Fatalf("seat account %v captain %q, want %s and github:captain", seatAcct, seat.Seat.CaptainSubject, acct)
	}
	f.mustStatus(f.do("GET", "/v0/runs/"+runA.String(), seat.Token, ""), http.StatusOK, "watch reads the repository's run")
	if reason, _, _, _ := f.row(seat.Seat.SeatID); reason != nil {
		t.Fatalf("seat retired (%s) after reading a run; the identity check lost the captain", *reason)
	}
}

// TestWatchSeatPG_IdentityReadsRepositoryPartitionCaptain: the watch
// identity reads the captain record in the REPOSITORY's partition, not the
// seat's. A seat in account A, seeded by construction, was attached under the
// captain who sits in the untenanted repository partition; A's own partition
// holds no captain entry. A reader of the seat's partition would find the
// seat vacant and retire it (401); the repository-partition read keeps it.
func TestWatchSeatPG_IdentityReadsRepositoryPartitionCaptain(t *testing.T) {
	f := newWatchPG(t)
	ctx := context.Background()
	f.srv.cfg.RepoPartitions = staticRepoPartitions{watchPGRepo: {Basis: captainPartitionBasisAppNotInstalled}}
	acct := f.seedPartitionAccount()
	f.seedPartitionRun(nil)
	runA := f.seedPartitionRun(&acct)
	capU := f.bearer("github:captain", "write:approvals", "write:runs", "read:runs")
	f.mustStatus(f.do("POST", "/v0/captain/claim", capU, `{"repo":"`+watchPGRepo+`"}`), http.StatusOK, "untenanted claim")
	snap, err := f.srv.cfg.CaptainStore.Read(ctx, nil, watchPGRepo)
	if err != nil || snap.State.Current == nil {
		t.Fatalf("untenanted captain = %v, %v", snap, err)
	}

	subj, _ := watchseat.SubjectFor(watchPGRepo)
	tok, err := f.tokens.IssueForAccount(ctx, subj, watchseat.Scopes(), acct.String())
	if err != nil {
		t.Fatal(err)
	}
	seat, err := f.seats.Attach(ctx, watchseat.AttachParams{AccountID: acct.String(), Repository: watchPGRepo, Grants: []string{},
		TokenID: tok.ID.String(), AttachedBy: "github:captain", CaptainSubject: "github:captain",
		CaptainSequence: snap.State.Current.AssignedSequence, Unproven: true, ProofBasis: watchseat.ProofBasisInterimCaptainCredential})
	if err != nil {
		t.Fatal(err)
	}
	f.mustStatus(f.do("GET", "/v0/runs/"+runA.String(), tok.PlainText, ""), http.StatusOK, "watch reads its run")
	if reason, _, _, _ := f.row(seat.ID); reason != nil {
		t.Fatalf("seat retired (%s): the identity read the seat's partition, not the repository's", *reason)
	}
}
