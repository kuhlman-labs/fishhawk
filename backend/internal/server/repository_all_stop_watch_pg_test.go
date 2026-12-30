package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/allstop"
	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/issuecomment"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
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
	t.Cleanup(f.drain)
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
	f.drain()
	return w
}

func (f *watchAllStopPG) drain() {
	f.s.waitWatchActNotices()
	f.s.waitHoldNotices()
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

// Page fixtures write acts directly so they stay independent of the request
// trigger, the run audience and the periodic sweep.
func newWatchPagePG(t *testing.T) *watchAllStopPG {
	f := newWatchAllStopPG(t)
	f.s.cfg.CrewMailbox = crewmessage.NewMailbox(f.pool, 0)
	f.s.nowFunc = func() time.Time { return time.Date(2040, 5, 6, 7, 8, 9, 0, time.UTC) }
	return f
}

func (f *watchAllStopPG) pageEngage(part *uuid.UUID, expiry time.Time, runs ...uuid.UUID) *allstop.Applied {
	f.t.Helper()
	now := expiry.Add(-time.Hour)
	p := allstop.ApplyParams{Partition: part, Repo: watchAllStopPGRepo, Actor: f.seat.Subject(), ActorKind: audit.ActorAgent, Timestamp: now}
	a, err := f.store.Apply(f.t.Context(), p, func(st allstop.State) (allstop.Event, error) {
		return allstop.Engage(st, allstop.EngageInput{Repo: p.Repo, Actor: p.Actor, ActorKind: string(p.ActorKind),
			Partition: part, Agent: true, Watch: &allstop.WatchOwner{SeatID: f.seat.ID, Generation: f.seat.Generation},
			Reason: "private-reason-canary", Now: now, ExpiresAt: &expiry, WatchMaxExpiry: 24 * time.Hour, NoticeRuns: runs})
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return a
}

func (f *watchAllStopPG) pageRelease(a *allstop.Applied) allstop.State {
	f.t.Helper()
	p := allstop.ApplyParams{Partition: a.Event.Partition, Repo: a.Event.Repo, Actor: "github:captain", ActorKind: audit.ActorUser, Timestamp: f.s.nowFunc()}
	r, err := f.store.Apply(f.t.Context(), p, func(st allstop.State) (allstop.Event, error) {
		return allstop.Release(st, allstop.ReleaseInput{Repo: p.Repo, StopID: a.Event.StopID, Actor: p.Actor, ActorKind: string(p.ActorKind),
			Partition: p.Partition, Authority: allstop.AuthoritySittingCaptain, Acknowledgment: "private-ack-canary"})
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return r.State
}

func pageIDFor(a *allstop.Applied, kind string) watchPageID {
	return watchPageID{Partition: a.Event.Partition, Repo: a.Event.Repo, StopID: a.Event.StopID, ActSequence: a.Entry.Sequence, PageKind: kind}
}

// Seed history independently of the decoder and engine.
func (f *watchAllStopPG) seedPage(id watchPageID, phase string, attempt int, claim int64, at time.Time) int64 {
	f.t.Helper()
	p := map[string]any{"repo": id.Repo, "stop_id": id.StopID, "act_sequence": id.ActSequence, "page_kind": id.PageKind,
		"phase": phase, "attempt": attempt, "dedupe_key": fmt.Sprintf("all-stop:%d:%s", id.ActSequence, id.PageKind)}
	if phase != "claimed" {
		p["claim_sequence"] = claim
	}
	if phase == "failed" {
		p["error_class"], p["retry_at"] = "send_failed", at.Add(30*time.Second)
	}
	if phase == "sent" {
		p["crew_sequence"] = 1234
	}
	raw, err := json.Marshal(p)
	if err != nil {
		f.t.Fatal(err)
	}
	kind := audit.ActorSystem
	e, err := f.s.cfg.AuditRepo.AppendGlobalChained(f.t.Context(), audit.GlobalChainAppendParams{
		Timestamp: at, Category: allstop.CategoryWatchPage, AccountID: id.Partition, ActorKind: &kind, Payload: raw})
	if err != nil {
		f.t.Fatal(err)
	}
	return e.Sequence
}

func (f *watchAllStopPG) pageEntries(category string) []*audit.Entry {
	f.t.Helper()
	rows, err := f.s.cfg.AuditSequence.ReadAfterSequence(f.t.Context(), audit.SequenceReadParams{Categories: []string{category}, Limit: 100})
	if err != nil {
		f.t.Fatal(err)
	}
	return rows
}

type watchPageAppendFunc func(context.Context, *uuid.UUID, string, string, time.Time,
	func(allstop.State, []allstop.ChainEntry) (json.RawMessage, error)) (*audit.Entry, error)

func (fn watchPageAppendFunc) AppendWatchPage(ctx context.Context, part *uuid.UUID, repo, stop string, stamp time.Time,
	decide func(allstop.State, []allstop.ChainEntry) (json.RawMessage, error)) (*audit.Entry, error) {
	return fn(ctx, part, repo, stop, stamp, decide)
}

type watchPageSendFunc func(context.Context, crewmessage.SendParams) (*crewmessage.Row, error)

func (fn watchPageSendFunc) Send(ctx context.Context, p crewmessage.SendParams) (*crewmessage.Row, error) {
	return fn(ctx, p)
}

func TestWatchPage_ReleaseWins(t *testing.T) {
	f := newWatchPagePG(t)
	now := f.s.nowFunc()
	a := f.pageEngage(nil, now)
	engage := pageIDFor(a, "engage")
	seq := f.seedPage(engage, "claimed", 1, 0, a.Entry.Timestamp)
	f.seedPage(engage, "sent", 1, seq, a.Entry.Timestamp)
	second := f.pageEngage(nil, now.Add(time.Hour))
	var history []allstop.ChainEntry
	for _, e := range f.pageEntries(allstop.CategoryWatchPage) {
		history = append(history, allstop.ChainEntry{Category: e.Category, Sequence: e.Sequence, AccountID: e.AccountID,
			Timestamp: e.Timestamp, Payload: e.Payload})
	}
	var stale watchPageID
	for _, c := range watchPageCandidates(second.State, history, now) {
		if c.id.ActSequence == a.Entry.Sequence && c.id.PageKind == "expiry" {
			stale = c.id
		}
	}
	if stale.StopID != a.Event.StopID {
		t.Fatal("did not discover first stop's due expiry")
	}

	// Pause the first append before it takes the lock. Let the release
	// commit synchronously, then allow the real store to take a fresh read.
	var released bool
	store := watchPageAppendFunc(func(ctx context.Context, part *uuid.UUID, repo, stop string, stamp time.Time,
		decide func(allstop.State, []allstop.ChainEntry) (json.RawMessage, error)) (*audit.Entry, error) {
		if !released {
			st := f.pageRelease(a)
			if len(st.Engaged) != 1 || st.Engaged[0].StopID != second.Event.StopID || len(st.Released) != 1 {
				t.Fatalf("expected the second stop to keep the repository frozen: %+v", st)
			}
			released = true
		}
		return f.store.AppendWatchPage(ctx, part, repo, stop, stamp, decide)
	})
	if err := f.s.deliverWatchPage(t.Context(), store, f.s.cfg.CrewMailbox, stale); err != nil {
		t.Fatal(err)
	}
	f.drain()
	if !released {
		t.Fatal("stale candidate did not reach locked decision")
	}
	if n := len(f.pageEntries(allstop.CategoryWatchPage)); n != 2 {
		t.Errorf("release won but expiry wrote %d extra protocol rows", n-2)
	}
	if n := len(f.pageEntries(crewmessage.CategorySent)); n != 0 {
		t.Errorf("release won but expiry sent %d escalations", n)
	}
	// An orphan failed outcome is not evidence that expiry was claimed.
	f.seedPage(stale, "failed", 1, 99999, now.Add(-time.Hour))
	if _, err := f.s.claimWatchPage(t.Context(), f.store, stale); !errors.Is(err, errNoticeClaimLost) {
		t.Errorf("orphan outcome admitted a released expiry: %v", err)
	}
	if n := len(f.pageEntries(allstop.CategoryWatchPage)); n != 3 {
		t.Fatalf("orphan outcome admitted a new claim: %d rows", n)
	}
}

func TestWatchPage_LockedEligibility(t *testing.T) {
	f := newWatchPagePG(t)
	now := f.s.nowFunc()
	a := f.pageEngage(nil, now)
	id := pageIDFor(a, "expiry")
	other := uuid.New()
	future := now.Add(time.Microsecond)
	// A human can also set an expiry. Exercise that actual source as well
	// as the isolated ownership marker below.
	p := allstop.ApplyParams{Repo: id.Repo, Actor: "github:owner", ActorKind: audit.ActorUser, Timestamp: now.Add(-time.Hour)}
	human, err := f.store.Apply(t.Context(), p, func(st allstop.State) (allstop.Event, error) {
		return allstop.Engage(st, allstop.EngageInput{Repo: p.Repo, Actor: p.Actor, ActorKind: string(p.ActorKind),
			Reason: "human freeze", Now: p.Timestamp, ExpiresAt: &now})
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"engage", "expiry"} {
		if _, err := f.s.claimWatchPage(t.Context(), f.store, pageIDFor(human, kind)); !errors.Is(err, errNoticeClaimLost) {
			t.Errorf("accepted a human %s: %v", kind, err)
		}
	}
	if n := len(f.pageEntries(allstop.CategoryWatchPage)); n != 0 {
		t.Fatalf("human stop wrote %d pages", n)
	}
	// Replace just the callback's view, retaining the real transaction and
	// append. In particular SQL cannot mask the engine's partition guard.
	for name, alter := range map[string]func(*allstop.State){
		"absent":    func(st *allstop.State) { st.Engaged = nil },
		"future":    func(st *allstop.State) { st.Engaged[0].ExpiresAt = &future },
		"human":     func(st *allstop.State) { st.Engaged[0].OwnerSeatID, st.Engaged[0].OwnerSeatGeneration = "", 0 },
		"sequence":  func(st *allstop.State) { st.Engaged[0].Sequence++ },
		"stop":      func(st *allstop.State) { st.Engaged[0].StopID = uuid.NewString() },
		"partition": func(st *allstop.State) { st.Engaged[0].Partition = &other },
		"repo":      func(st *allstop.State) { st.Engaged[0].Repo += "-other" },
	} {
		t.Run(name, func(t *testing.T) {
			store := watchPageAppendFunc(func(ctx context.Context, part *uuid.UUID, repo, stop string, stamp time.Time,
				decide func(allstop.State, []allstop.ChainEntry) (json.RawMessage, error)) (*audit.Entry, error) {
				return f.store.AppendWatchPage(ctx, part, repo, stop, stamp, func(st allstop.State, pages []allstop.ChainEntry) (json.RawMessage, error) {
					alter(&st)
					return decide(st, pages)
				})
			})
			if _, err := f.s.claimWatchPage(t.Context(), store, id); !errors.Is(err, errNoticeClaimLost) {
				t.Errorf("%s source authorized claim: %v", name, err)
			}
			if n := len(f.pageEntries(allstop.CategoryWatchPage)); n != 0 {
				t.Fatalf("%s source wrote %d pages", name, n)
			}
		})
	}

	second := f.pageEngage(nil, now)
	decoy := id
	decoy.ActSequence = second.Entry.Sequence
	f.seedPage(decoy, "sent", 1, 123, now)
	keys := map[string]bool{}
	for _, src := range []*allstop.Applied{a, second} {
		for _, kind := range []string{"engage", "expiry"} {
			c, err := f.s.claimWatchPage(t.Context(), f.store, pageIDFor(src, kind))
			if err != nil || c.attempt != 1 || c.released {
				t.Fatalf("%s at expiry with other history: claim %+v, err %v", kind, c, err)
			}
			row := f.lastRow(allstop.CategoryWatchPage)
			want := fmt.Sprintf("all-stop:%d:%s", src.Entry.Sequence, kind)
			if row["dedupe_key"] != want || keys[want] || row["stop_id"] != src.Event.StopID || row["page_kind"] != kind ||
				row["act_sequence"] != float64(src.Entry.Sequence) || row["phase"] != "claimed" {
				t.Fatalf("wrong or colliding identity for %s: %v", want, row)
			}
			keys[want] = true
		}
	}

	// The previous expiry claim committed before this release. It stays
	// owed, but only once its lease ends, and carries the locked release.
	f.pageRelease(a)
	f.s.nowFunc = func() time.Time { return now.Add(2*time.Minute - time.Microsecond) }
	if _, err := f.s.claimWatchPage(t.Context(), f.store, id); !errors.Is(err, errNoticeClaimLost) {
		t.Errorf("reclaimed a released expiry inside the lease: %v", err)
	}
	f.s.nowFunc = func() time.Time { return now.Add(2 * time.Minute) }
	for _, kind := range []string{"engage", "expiry"} {
		c, err := f.s.claimWatchPage(t.Context(), f.store, pageIDFor(a, kind))
		if err != nil || !c.released || c.attempt != 2 {
			t.Fatalf("lost historical %s claim: %+v, err %v", kind, c, err)
		}
	}
}

func TestWatchPage_ConcurrentClaims(t *testing.T) {
	for _, prior := range []bool{false, true} {
		t.Run(fmt.Sprintf("retry=%t", prior), func(t *testing.T) {
			f := newWatchPagePG(t)
			now := f.s.nowFunc()
			a := f.pageEngage(nil, now)
			// Both contenders discovered this before any previous attempts.
			id := pageIDFor(a, "expiry")
			base, attempt := 0, 1
			if prior {
				claim := f.seedPage(id, "claimed", 1, 0, now)
				f.seedPage(id, "failed", 1, claim, now)
				base, attempt = 2, 2
				f.s.nowFunc = func() time.Time { return now.Add(30*time.Second - time.Microsecond) }
				if _, err := f.s.claimWatchPage(t.Context(), f.store, id); !errors.Is(err, errNoticeClaimLost) || len(f.pageEntries(allstop.CategoryWatchPage)) != base {
					t.Fatalf("early retry admitted before retry_at: %v", err)
				}
				f.s.nowFunc = func() time.Time { return now.Add(30 * time.Second) }
			}

			entered, resume := make(chan struct{}), make(chan struct{})
			var sends atomic.Int32
			sender := watchPageSendFunc(func(ctx context.Context, p crewmessage.SendParams) (*crewmessage.Row, error) {
				if sends.Add(1) == 1 {
					close(entered)
					select {
					case <-resume:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
				return f.s.cfg.CrewMailbox.Send(ctx, p)
			})
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			var workers sync.WaitGroup
			workers.Go(func() { done <- f.s.deliverWatchPage(ctx, f.store, sender, id) })
			defer workers.Wait()
			defer cancel()
			unblock := sync.OnceFunc(func() { close(resume) })
			defer unblock()
			select {
			case <-entered:
			case err := <-done:
				t.Fatalf("first contender never reached the mailbox: %v", err)
			case <-time.After(timescale.D(5 * time.Second)):
				t.Fatal("first contender stalled")
			}
			rows := f.pageEntries(allstop.CategoryWatchPage)
			if len(rows) != base+1 || len(f.pageEntries(crewmessage.CategorySent)) != 0 {
				t.Fatalf("claim not committed before send: %d rows", len(rows))
			}
			row := f.lastRow(allstop.CategoryWatchPage)
			if row["phase"] != "claimed" || row["attempt"] != float64(attempt) {
				t.Errorf("locked attempt = %v, want %d", row, attempt)
			}
			if err := f.s.deliverWatchPage(ctx, f.store, sender, id); err != nil {
				t.Error(err)
			}
			if n := len(f.pageEntries(allstop.CategoryWatchPage)); n != base+1 || sends.Load() != 1 {
				t.Errorf("second contender inside lease: %d rows, %d sends", n, sends.Load())
			}
			unblock()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(timescale.D(5 * time.Second)):
				t.Fatal("delivery did not complete")
			}
			f.drain()
			f.s.nowFunc = func() time.Time { return now.Add(48 * time.Hour) }
			if err := f.s.deliverWatchPage(ctx, f.store, sender, id); err != nil {
				t.Fatal(err)
			}
			f.drain()
			row = f.lastRow(allstop.CategoryWatchPage)
			if len(f.pageEntries(allstop.CategoryWatchPage)) != base+2 || sends.Load() != 1 || len(f.pageEntries(crewmessage.CategorySent)) != 1 ||
				row["phase"] != "sent" || row["attempt"] != float64(attempt) || row["claim_sequence"] != float64(rows[base].Sequence) {
				t.Fatalf("settled obligation repeated or miscorrelated: %d sends, last row %v", sends.Load(), row)
			}
		})
	}
}

func TestWatchPage_CommittedHandoff(t *testing.T) {
	for _, want := range []string{"paged", "vacant", "no_channel"} {
		t.Run(want, func(t *testing.T) {
			f := newWatchPagePG(t)
			var account *uuid.UUID
			if want != "vacant" {
				acct := uuid.New()
				account = &acct
				if _, err := f.pool.Exec(t.Context(), "INSERT INTO accounts (id, account_key) VALUES ($1, $2)", acct, "acct-"+acct.String()); err != nil {
					t.Fatal(err)
				}
			}
			captain := &captainStub{}
			if want != "vacant" {
				captain.seat(account, watchAllStopPGRepo, "github:captain", true)
			}
			pager := &stubRepositoryPager{pageClassRecorder: &pageClassRecorder{}}
			if want != "no_channel" {
				pager.sinks = []string{"local"}
				pager.res = issuecomment.RepositoryPageResult{Sinks: pager.sinks, ClaimSequences: []int64{42}}
			}
			f.s.issueNotifier, f.s.watchCaptainRead = pager, captain.read
			runID := uuid.New()
			a := f.pageEngage(account, f.s.nowFunc(), runID)
			guidance := "This stop may since have been released. Check current status before acting."
			if want == "no_channel" {
				f.pageRelease(a)
				if f.lastRow(allstop.CategoryReleased)["acknowledgment"] != "private-ack-canary" {
					t.Fatal("missing private acknowledgment in source")
				}
				guidance = "This stop has already been released."
			}
			id := pageIDFor(a, "engage")
			key := fmt.Sprintf("all-stop:%d:engage", a.Entry.Sequence)
			// Reserve a different connection for the pre-send observation.
			observer, err := f.pool.Acquire(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer observer.Release()
			sends := 0
			sender := watchPageSendFunc(func(ctx context.Context, p crewmessage.SendParams) (*crewmessage.Row, error) {
				sends++
				var n int
				err := observer.QueryRow(ctx, `SELECT count(*) FROM audit_entries WHERE category=$1 AND run_id IS NULL
					AND account_id IS NOT DISTINCT FROM $2 AND payload->>'phase'='claimed' AND payload->>'dedupe_key'=$3`,
					allstop.CategoryWatchPage, account, key).Scan(&n)
				if err != nil || n != 1 {
					t.Fatalf("at Send: %d committed claims, err %v", n, err)
				}
				return f.s.cfg.CrewMailbox.Send(ctx, p)
			})
			if err := f.s.deliverWatchPage(t.Context(), f.store, sender, id); err != nil {
				t.Fatal(err)
			}
			f.drain()
			protocol, crew, pages := f.pageEntries(allstop.CategoryWatchPage), f.pageEntries(crewmessage.CategorySent), f.pageEntries(CategoryCrewEscalationPage)
			if sends != 1 || len(protocol) != 2 || len(crew) != 1 || len(pages) != 1 {
				t.Fatalf("handoff: sends=%d protocol=%d crew=%d pager=%d", sends, len(protocol), len(crew), len(pages))
			}
			for _, e := range []*audit.Entry{protocol[0], crew[0], protocol[1], pages[0]} {
				if e.RunID != nil || !allstop.SamePartition(e.AccountID, account) || e.ActorKind == nil || *e.ActorKind != audit.ActorSystem {
					t.Fatalf("wrong chain or actor: %+v", e)
				}
				for _, secret := range []string{"private-reason-canary", "private-ack-canary", runID.String(), "notice_runs", "acknowledgment"} {
					if strings.Contains(string(e.Payload), secret) {
						t.Errorf("copied %q into %s", secret, e.Category)
					}
				}
			}
			for i, phase := range []string{"claimed", "sent"} {
				var p map[string]any
				err := json.Unmarshal(protocol[i].Payload, &p)
				if err != nil || p["repo"] != id.Repo || p["stop_id"] != id.StopID || p["act_sequence"] != float64(id.ActSequence) ||
					p["page_kind"] != "engage" || p["phase"] != phase || p["dedupe_key"] != key || p["attempt"] != float64(1) {
					t.Fatalf("wrong %s payload: %v, err %v", phase, p, err)
				}
				if phase == "sent" && (p["claim_sequence"] != float64(protocol[0].Sequence) || p["crew_sequence"] != float64(crew[0].Sequence)) {
					t.Fatalf("uncorrelated outcome: %v", p)
				}
			}
			row, err := f.s.cfg.CrewMailbox.Store().Get(t.Context(), crew[0].Sequence)
			if err != nil || row.ThreadRootSequence != crew[0].Sequence || row.Repository != id.Repo || !allstop.SamePartition(row.AccountID, account) ||
				row.RunID != nil || row.SenderRole != "watch" || row.RecipientRole != "captain" || row.MessageType != "escalation" {
				t.Fatalf("wrong projected root: %+v, err %v", row, err)
			}
			var wire struct {
				Message json.RawMessage `json:"message"`
			}
			if err := json.Unmarshal(crew[0].Payload, &wire); err != nil {
				t.Fatal(err)
			}
			msg, err := crewmessage.Parse(wire.Message)
			if err != nil || msg.SchemaVersion != crewmessage.SchemaVersion || msg.Payload.RecommendedDefault == "" || msg.Payload.Tradeoffs == "" ||
				len(msg.Evidence) != 1 || msg.Evidence[0].Kind != "audit_entry" || msg.Evidence[0].Ref != fmt.Sprint(a.Entry.Sequence) {
				t.Fatalf("invalid escalation: %+v, err %v", msg, err)
			}
			for _, text := range []string{key, id.Repo, id.StopID, "engagement", "reason", guidance} {
				if !strings.Contains(msg.Payload.Summary, text) {
					t.Errorf("summary missing %q: %s", text, msg.Payload.Summary)
				}
			}
			p := f.lastRow(CategoryCrewEscalationPage)
			if p["source_sequence"] != float64(row.SentSequence) || p["repository"] != id.Repo || p["outcome"] != want || len(captain.lookups()) != 1 {
				t.Fatalf("expected %s for crew sequence %d: %v", want, row.SentSequence, p)
			}
			calls := pager.calls()
			if want == "paged" {
				if len(calls) != 1 || calls[0].SourceSequence != row.SentSequence || !calls[0].OccurredAt.Equal(row.SentAt) ||
					!allstop.SamePartition(calls[0].AccountID, account) || calls[0].Repository != id.Repo {
					t.Fatalf("pager did not receive the committed row: %+v", calls)
				}
			} else if len(calls) != 0 {
				t.Fatalf("unexpected push: %+v", calls)
			}

			if want == "no_channel" {
				return // Release cancelled the unclaimed expiry.
			}
			// Use a second open claim. A terminal fold cannot mask the
			// correlation check, and a real claim exists for the wrong kind.
			c, err := f.s.claimWatchPage(t.Context(), f.store, pageIDFor(a, "expiry"))
			if err != nil {
				t.Fatal(err)
			}
			wrongSequence, wrongAttempt, wrongPhase := c, c, c
			wrongSequence.sequence = protocol[0].Sequence
			wrongAttempt.attempt++
			wrongPhase.id, wrongPhase.sequence = id, protocol[1].Sequence
			for _, bad := range []watchPageClaim{wrongSequence, wrongAttempt, wrongPhase} {
				if err := f.s.recordWatchPageOutcome(t.Context(), f.store, bad, row.SentSequence, ""); !errors.Is(err, errNoticeClaimLost) {
					t.Errorf("outcome for mismatched claim %+v: %v", bad, err)
				}
			}
			if n := len(f.pageEntries(allstop.CategoryWatchPage)); n != 3 {
				t.Fatalf("wrong-claim outcome committed, got %d rows", n)
			}
		})
	}
}

func TestWatchPage_DetachedMissingDependencies(t *testing.T) {
	f := newWatchPagePG(t)
	a := f.pageEngage(nil, f.s.nowFunc())
	mailbox := f.s.cfg.CrewMailbox
	prev := watchPageRegistered
	t.Cleanup(func() {
		f.drain()
		watchPageRegistered = prev
	})
	var starts, appends atomic.Int32
	store := struct {
		AllStopStore
		watchPageStore
	}{f.store, watchPageAppendFunc(func(ctx context.Context, part *uuid.UUID, repo, stop string, stamp time.Time,
		decide func(allstop.State, []allstop.ChainEntry) (json.RawMessage, error)) (*audit.Entry, error) {
		appends.Add(1)
		return f.store.AppendWatchPage(ctx, part, repo, stop, stamp, decide)
	})}
	watchPageRegistered = func(context.Context) { starts.Add(1) }
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, missing := range []string{"page store", "mailbox"} {
		f.s.cfg.AllStopStore, f.s.cfg.CrewMailbox = store, mailbox
		if missing == "page store" {
			f.s.cfg.AllStopStore = struct{ AllStopStore }{f.store}
		} else {
			f.s.cfg.CrewMailbox = nil
		}
		f.s.startWatchAllStopPage(ctx, a.Entry)
		waitDetachedPages(t, f.s)
		f.drain()
		if starts.Load() != 0 || appends.Load() != 0 || len(f.pageEntries(allstop.CategoryWatchPage)) != 0 ||
			len(f.pageEntries(crewmessage.CategorySent)) != 0 || len(f.pageEntries(CategoryCrewEscalationPage)) != 0 {
			t.Errorf("without %s: %d starts and %d appends, want no work", missing, starts.Load(), appends.Load())
		}
	}
	f.s.cfg.AllStopStore, f.s.cfg.CrewMailbox = store, mailbox
	for _, invalid := range []func(*audit.Entry){
		func(e *audit.Entry) { e.Category = allstop.CategoryReleased },
		func(e *audit.Entry) { e.RunID = &e.ID },
		func(e *audit.Entry) { e.ActorSubject = nil },
		func(e *audit.Entry) { human := "github:captain"; e.ActorSubject = &human },
		func(e *audit.Entry) { e.Payload = json.RawMessage(`{"repo":"acme/watch-stop"}`) },
		func(e *audit.Entry) { e.Payload = json.RawMessage(`{"stop_id":"s"}`) },
		func(e *audit.Entry) { e.Payload = json.RawMessage(`{`) },
	} {
		e := *a.Entry
		invalid(&e)
		f.s.startWatchAllStopPage(ctx, &e)
	}
	f.s.startWatchAllStopPage(ctx, nil)
	f.drain()
	if starts.Load() != 0 {
		t.Fatalf("registered %d workers for invalid sources", starts.Load())
	}

	// The caller must already own the registration when the hook runs.
	// Start draining here, before a worker could register for itself.
	drained := make(chan struct{})
	start := time.Now()
	watchPageRegistered = func(worker context.Context) {
		starts.Add(1)
		end, ok := worker.Deadline()
		if !ok || worker.Err() != nil || end.Before(start.Add(30*time.Second)) || end.After(time.Now().Add(30*time.Second)) {
			t.Errorf("detached deadline %v, start %v, err %v", end, start, worker.Err())
		}
		// Re-resolution in the worker would now lose both capabilities.
		f.s.cfg.AllStopStore, f.s.cfg.CrewMailbox = nil, nil
		waiting := make(chan struct{})
		go func() {
			close(waiting)
			f.s.waitHoldNotices()
			close(drained)
		}()
		<-waiting
		select {
		case <-drained:
			t.Error("drain returned before detached goroutine launch")
		case <-time.After(timescale.D(50 * time.Millisecond)):
		}
	}
	f.s.startWatchAllStopPage(ctx, a.Entry)
	select {
	case <-drained:
	case <-time.After(timescale.D(5 * time.Second)):
		t.Fatal("detached page failed to drain")
	}
	f.drain()
	if starts.Load() != 1 || appends.Load() != 2 || len(f.pageEntries(allstop.CategoryWatchPage)) != 2 ||
		len(f.pageEntries(crewmessage.CategorySent)) != 1 || len(f.pageEntries(CategoryCrewEscalationPage)) != 1 {
		t.Fatalf("valid zero-recipient act: %d starts and %d appends, expected one complete delivery", starts.Load(), appends.Load())
	}
}

// Hold the record until PostgreSQL has observed both attempts. The existing
// mailbox barrier in ConcurrentClaims covers the separate post-commit race.
func TestWatchPage_WaitingClaims(t *testing.T) {
	for _, abandon := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel=%t", abandon), func(t *testing.T) {
			f := newWatchPagePG(t)
			id := pageIDFor(f.pageEngage(nil, f.s.nowFunc()), "engage")
			key := leaseLockKey("allstop", nil, id.Repo)
			ctx, cancel := context.WithTimeout(t.Context(), timescale.D(30*time.Second))
			var wg sync.WaitGroup
			defer func() { cancel(); wg.Wait() }()
			holder, err := f.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = holder.Rollback(t.Context()) }()
			if _, err := holder.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", key); err != nil {
				t.Fatal(err)
			}
			var callbacks, sends atomic.Int32
			store := watchPageAppendFunc(func(c context.Context, part *uuid.UUID, repo, stop string, at time.Time,
				decide func(allstop.State, []allstop.ChainEntry) (json.RawMessage, error)) (*audit.Entry, error) {
				return f.store.AppendWatchPage(c, part, repo, stop, at, func(st allstop.State, pages []allstop.ChainEntry) (json.RawMessage, error) {
					callbacks.Add(1)
					return decide(st, pages)
				})
			})
			sender := watchPageSendFunc(func(c context.Context, p crewmessage.SendParams) (*crewmessage.Row, error) {
				sends.Add(1)
				return f.s.cfg.CrewMailbox.Send(c, p)
			})
			n := 2
			if abandon {
				n = 1
			}
			done := make(chan error, n)
			for range n {
				wg.Go(func() { done <- f.s.deliverWatchPage(ctx, store, sender, id) })
			}
			for f.count(`SELECT count(*) FROM pg_stat_activity WHERE datname=current_database()
				AND state='idle in transaction' AND query LIKE 'SELECT 1 WHERE pg_try_advisory_xact_lock%'`) != n {
				select {
				case <-ctx.Done():
					t.Fatal("claims never contended for the record")
				case <-time.After(10 * time.Millisecond):
				}
			}
			if abandon {
				cancel()
				if err := <-done; !errors.Is(err, context.Canceled) || callbacks.Load() != 0 || sends.Load() != 0 || len(f.pageEntries(allstop.CategoryWatchPage)) != 0 {
					t.Fatalf("cancelled claim: err=%v callbacks=%d sends=%d", err, callbacks.Load(), sends.Load())
				}
			}
			if err := holder.Rollback(t.Context()); err != nil {
				t.Fatal(err)
			}
			if !abandon {
				for range n {
					if err := <-done; err != nil {
						t.Fatal(err)
					}
				}
				f.drain()
				rows := f.pageEntries(allstop.CategoryWatchPage)
				if len(rows) != 2 || sends.Load() != 1 || len(f.pageEntries(crewmessage.CategorySent)) != 1 ||
					f.lastRow(allstop.CategoryWatchPage)["claim_sequence"] != float64(rows[0].Sequence) {
					t.Fatalf("contending claims: rows=%d sends=%d", len(rows), sends.Load())
				}
			}
			var free bool
			if err := f.pool.QueryRow(t.Context(), "SELECT pg_try_advisory_xact_lock($1)", key).Scan(&free); err != nil || !free {
				t.Fatalf("record still held: %v", err)
			}
		})
	}
}
