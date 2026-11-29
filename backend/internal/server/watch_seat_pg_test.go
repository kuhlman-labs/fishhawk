package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captain"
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
