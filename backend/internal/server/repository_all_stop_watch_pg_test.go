package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/allstop"
	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// The officer of the watch's all-stop verbs on real Postgres seat, all-stop,
// run and audit stores (#6185): the seat transaction, the record lock, the
// decision-point audience and the act commit together. Notices go through a
// recording watchCrewSend (the real Mailbox.Send e2e is
// repository_all_stop_watch_e2e_test.go).

const watchAllStopPGRepo = "acme/watch-stop"

type watchAllStopPG struct {
	t     *testing.T
	pool  *pgxpool.Pool
	s     *Server
	store *allstop.Store
	seats *watchseat.PostgresRepository
	seat  watchseat.Seat
	runs  *audiencePG
	mu    sync.Mutex
	sent  map[uuid.UUID]int
}

func newWatchAllStopPG(t *testing.T) *watchAllStopPG {
	t.Helper()
	pool := pgtest.NewPool(t)
	f := &watchAllStopPG{t: t, pool: pool, store: allstop.NewStore(pool), seats: watchseat.NewPostgresRepository(pool), sent: map[uuid.UUID]int{}}
	f.runs = newAudiencePGOn(t, pool)
	f.seat = f.attach(1)
	f.s = New(Config{Addr: "127.0.0.1:0", AllStopStore: f.store, WatchSeatRepo: f.seats,
		RunRepo: run.NewPostgresRepository(pool), AuditRepo: audit.NewPostgresRepository(pool),
		AuditSequence: audit.NewSequenceReader(pool)})
	prevSend, prevReady := watchCrewSend, watchCrewSendReady
	watchCrewSend = func(_ *Server, _ context.Context, p crewmessage.SendParams) (int64, error) {
		msg, err := crewmessage.Parse(p.RawMessage)
		if err != nil {
			return 0, err
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.sent[uuid.MustParse(msg.Anchor.RunID)]++
		return int64(len(f.sent)), nil
	}
	watchCrewSendReady = func(*Server) bool { return true }
	t.Cleanup(func() { watchCrewSend, watchCrewSendReady = prevSend, prevReady })
	return f
}

// attach attaches an untenanted all_stop seat on the fixture repository
// (after retiring the live one, for a replacement generation).
func (f *watchAllStopPG) attach(want int) watchseat.Seat {
	f.t.Helper()
	tok, err := apitoken.NewPostgresRepository(f.pool).Issue(context.Background(), watchseat.SubjectPrefix+watchAllStopPGRepo, []string{"read:runs", "write:runs"})
	if err != nil {
		f.t.Fatalf("issue: %v", err)
	}
	seat, err := f.seats.Attach(context.Background(), watchseat.AttachParams{Repository: watchAllStopPGRepo,
		Grants: []string{watchseat.GrantAllStop}, TokenID: tok.ID.String(), AttachedBy: "github:captain",
		CaptainSubject: "github:captain", CaptainSequence: 1, ProofBasis: "test"})
	if err != nil {
		f.t.Fatalf("attach: %v", err)
	}
	if seat.Generation != want {
		f.t.Fatalf("seat generation = %d, want %d", seat.Generation, want)
	}
	return seat
}

func (f *watchAllStopPG) retire(seat watchseat.Seat) {
	f.t.Helper()
	if _, err := f.seats.Retire(context.Background(), seat.AccountID, seat.ID,
		watchseat.RetireParams{Reason: watchseat.ReasonRetiredByHuman, By: "github:captain"}); err != nil {
		f.t.Fatalf("retire: %v", err)
	}
}

// serve drives a handler as seat (seat and identity on the context).
func (f *watchAllStopPG) serve(seat watchseat.Seat, target, body string) *httptest.ResponseRecorder {
	f.t.Helper()
	req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
	id := Identity{Subject: seat.Subject(), TokenID: seat.TokenID, AccountID: seat.AccountID, Scopes: []string{"read:runs", "write:runs"}}
	ctx := context.WithValue(req.Context(), ctxKeyIdentity, id)
	req = req.WithContext(withWatchSeat(ctx, &seat))
	w := httptest.NewRecorder()
	if strings.HasSuffix(target, "/engage") {
		f.s.handleAllStopEngage(w, req)
	} else {
		f.s.handleAllStopRelease(w, req)
	}
	f.s.waitWatchActNotices()
	return w
}

func (f *watchAllStopPG) sends(id uuid.UUID) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sent[id]
}

// lastRow reads the newest all-stop row of category from the committed
// chain.
func (f *watchAllStopPG) lastRow(category string) map[string]any {
	f.t.Helper()
	var raw []byte
	if err := f.pool.QueryRow(context.Background(),
		`SELECT payload FROM audit_entries WHERE category = $1 ORDER BY sequence DESC LIMIT 1`, category).Scan(&raw); err != nil {
		f.t.Fatalf("read %s row: %v", category, err)
	}
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return m
}

func (f *watchAllStopPG) count(sql string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		f.t.Fatalf("count: %v", err)
	}
	return n
}

func noticeRunsOf(row map[string]any) map[string]bool {
	out := map[string]bool{}
	list, _ := row["notice_runs"].([]any)
	for _, v := range list {
		out[v.(string)] = true
	}
	return out
}

func pgEngageBody(hours float64) string {
	return watchEngageBody(watchAllStopPGRepo, inHours(hours))
}

// TestWatchAllStopPG_EngageNotifiesEveryAudienceRun: a watch engage on the
// real stores commits a row whose notice_runs is exactly the non-terminal
// runs the stop binds (tenanted and untenanted alike for an untenanted
// stop), and each of them is notified; a terminal run is not.
func TestWatchAllStopPG_EngageNotifiesEveryAudienceRun(t *testing.T) {
	f := newWatchAllStopPG(t)
	acct := uuid.New()
	if _, err := f.pool.Exec(context.Background(), `INSERT INTO accounts (id, account_key) VALUES ($1, $2)`, acct, "acct-"+acct.String()); err != nil {
		t.Fatalf("seed account: %v", err)
	}
	live := append(f.runs.createRunsIn(t, watchAllStopPGRepo, 3, nil, run.StateRunning),
		f.runs.createRunsIn(t, watchAllStopPGRepo, 2, &acct, run.StatePending)...)
	done := f.runs.createRunsIn(t, watchAllStopPGRepo, 1, nil, run.StateSucceeded)
	w := f.serve(f.seat, "/v0/all-stop/engage", pgEngageBody(2))
	if w.Code != http.StatusOK {
		t.Fatalf("engage = %d %s", w.Code, w.Body.String())
	}
	row := f.lastRow(allstop.CategoryEngaged)
	got := noticeRunsOf(row)
	if len(got) != len(live) || got[done[0].String()] {
		t.Fatalf("notice_runs = %v; want exactly the %d live runs", got, len(live))
	}
	for _, id := range live {
		if !got[id.String()] || f.sends(id) != 1 {
			t.Fatalf("live run %s: in notice_runs %v, sends %d; want in and 1", id, got[id.String()], f.sends(id))
		}
	}
	if f.sends(done[0]) != 0 {
		t.Fatal("a terminal run was notified")
	}
	if row["seat_id"] != f.seat.ID || row["seat_generation"] != float64(f.seat.Generation) {
		t.Fatalf("engaged row seat = %v/%v", row["seat_id"], row["seat_generation"])
	}
}

// TestWatchAllStopPG_ReleaseSuccessEndToEnd: the seat releases its own stop:
// 200, released, acknowledgment and basis owner, the release row carries
// notice_runs and the ORIGINAL stop_expires_at, and each recipient is
// notified of the release.
func TestWatchAllStopPG_ReleaseSuccessEndToEnd(t *testing.T) {
	f := newWatchAllStopPG(t)
	live := f.runs.createRunsIn(t, watchAllStopPGRepo, 2, nil, run.StateRunning)
	w := f.serve(f.seat, "/v0/all-stop/engage", pgEngageBody(3))
	if w.Code != http.StatusOK {
		t.Fatalf("engage = %d %s", w.Code, w.Body.String())
	}
	var eng allStopVerbResponse
	_ = json.Unmarshal(w.Body.Bytes(), &eng)
	engaged := f.lastRow(allstop.CategoryEngaged)
	w = f.serve(f.seat, "/v0/all-stop/release", releaseBody(watchAllStopPGRepo, eng.Stop.StopID))
	if w.Code != http.StatusOK {
		t.Fatalf("release = %d %s", w.Code, w.Body.String())
	}
	var rel allStopVerbResponse
	_ = json.Unmarshal(w.Body.Bytes(), &rel)
	if rel.ReleaseBasis != string(allstop.BasisOwner) || rel.Frozen || rel.Acknowledgment != "ack: understood" ||
		rel.IdentityVerified == nil || !*rel.IdentityVerified {
		t.Fatalf("release body = %+v", rel)
	}
	row := f.lastRow(allstop.CategoryReleased)
	if row["stop_expires_at"] != engaged["expires_at"] || row["stop_expires_at"] == nil {
		t.Fatalf("stop_expires_at = %v; want the engage's expires_at %v", row["stop_expires_at"], engaged["expires_at"])
	}
	got := noticeRunsOf(row)
	for _, id := range live {
		if !got[id.String()] || f.sends(id) != 2 {
			t.Fatalf("run %s: in release notice_runs %v, sends %d; want in and 2 (engage + release)", id, got[id.String()], f.sends(id))
		}
	}
	st, err := f.store.ReadAdmission(context.Background(), allstop.AdmissionScope{Repo: watchAllStopPGRepo})
	if err != nil || len(st.Engaged) != 0 {
		t.Fatalf("after release: engaged %v err %v", st.Engaged, err)
	}
}

// TestWatchAllStopPG_ReplacementGenerationRefused: a replacement seat on the
// same repository and partition (the same subject, the next generation)
// cannot release its predecessor's stop: 403 watch_all_stop_not_owned, the
// stop stays engaged, one persisted refusal row.
func TestWatchAllStopPG_ReplacementGenerationRefused(t *testing.T) {
	f := newWatchAllStopPG(t)
	w := f.serve(f.seat, "/v0/all-stop/engage", pgEngageBody(1))
	if w.Code != http.StatusOK {
		t.Fatalf("engage = %d %s", w.Code, w.Body.String())
	}
	var eng allStopVerbResponse
	_ = json.Unmarshal(w.Body.Bytes(), &eng)
	f.retire(f.seat)
	next := f.attach(2)
	if next.Subject() != f.seat.Subject() {
		t.Fatalf("replacement subject %q != %q", next.Subject(), f.seat.Subject())
	}
	w = f.serve(next, "/v0/all-stop/release", releaseBody(watchAllStopPGRepo, eng.Stop.StopID))
	if w.Code != http.StatusForbidden || allStopErrCode(t, w) != "watch_all_stop_not_owned" {
		t.Fatalf("replacement release = %d %s; want 403 watch_all_stop_not_owned", w.Code, w.Body.String())
	}
	st, _ := f.store.ReadAdmission(context.Background(), allstop.AdmissionScope{Repo: watchAllStopPGRepo})
	if len(st.Engaged) != 1 {
		t.Fatalf("engaged = %v; want the stop kept", st.Engaged)
	}
	if n := f.count(`SELECT count(*) FROM audit_entries WHERE category = $1 AND payload->>'code' = $2`,
		auditWatchActionRefused, "watch_all_stop_not_owned"); n != 1 {
		t.Fatalf("persisted refusal rows = %d, want 1", n)
	}
}

// TestWatchAllStopPG_SeatRetiredBeforeCommit: a seat retired between the
// arm's admission and the seat lock answers 401 watch_seat_retired with no
// engaged row, and its ONE refusal row persists on the real audit store
// (constraint 1).
func TestWatchAllStopPG_SeatRetiredBeforeCommit(t *testing.T) {
	f := newWatchAllStopPG(t)
	f.runs.createRunsIn(t, watchAllStopPGRepo, 1, nil, run.StateRunning)
	watchAllStopBeforeCommit = func(_ context.Context, seat watchseat.Seat) { f.retire(seat) }
	t.Cleanup(func() { watchAllStopBeforeCommit = nil })
	w := f.serve(f.seat, "/v0/all-stop/engage", pgEngageBody(1))
	if w.Code != http.StatusUnauthorized || allStopErrCode(t, w) != "watch_seat_retired" {
		t.Fatalf("= %d %s; want 401 watch_seat_retired", w.Code, w.Body.String())
	}
	if n := f.count(`SELECT count(*) FROM audit_entries WHERE category = $1`, allstop.CategoryEngaged); n != 0 {
		t.Fatalf("engaged rows = %d, want 0", n)
	}
	if n := f.count(`SELECT count(*) FROM audit_entries WHERE category = $1 AND payload->>'code' = $2`,
		auditWatchActionRefused, "watch_seat_retired"); n != 1 {
		t.Fatalf("persisted refusal rows = %d, want 1", n)
	}
}
