package server

// Postgres tests for watch-set dispatch holds (#5714 slice 4, Q1-Q8): the
// watch act commits under the seat's live lock (WithLiveSeat's tx), the
// guarded appends race on the real run-row lock, the notices go through the
// real crewmessage.Mailbox, and run-bound reads are checked against what the
// handler and the mailbox actually committed. Q9 is the existing
// TestPostgresRepository_RetireIsNotStarvedByOverlappingActs, re-run
// unchanged.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

const watchHoldPGRepo = "acme/watch-hold"

// watchHoldPG is one Postgres database with a live hold_dispatch seat.
type watchHoldPG struct {
	t     *testing.T
	pool  *pgxpool.Pool
	ar    audit.Repository
	rr    run.Repository
	seats *watchseat.PostgresRepository
	seat  watchseat.Seat
	now   time.Time
	mu    sync.Mutex
}

func newWatchHoldPG(t *testing.T) *watchHoldPG {
	t.Helper()
	pool := pgtest.NewPool(t)
	f := &watchHoldPG{t: t, pool: pool, ar: audit.NewPostgresRepository(pool), rr: run.NewPostgresRepository(pool),
		seats: watchseat.NewPostgresRepository(pool), now: time.Now().UTC()}
	tok, err := apitoken.NewPostgresRepository(pool).Issue(context.Background(), watchseat.SubjectPrefix+watchHoldPGRepo, []string{"write:runs"})
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	d := 60
	f.seat, err = f.seats.Attach(context.Background(), watchseat.AttachParams{Repository: watchHoldPGRepo,
		Grants: []string{watchseat.GrantHoldDispatch}, DelayThresholdMinutes: &d, TokenID: tok.ID.String(), AttachedBy: "github:captain",
		CaptainSubject: "github:captain", CaptainSequence: 1, ProofBasis: "test"})
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	return f
}

// server is a fresh Server over the shared database, with a real mailbox and
// the fixture's settable clock.
func (f *watchHoldPG) server() *Server {
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: f.rr, AuditRepo: f.ar, WatchSeatRepo: f.seats,
		CampaignRepo: campaign.NewPostgresRepository(f.pool), CrewMailbox: crewmessage.NewMailbox(f.pool, 0)})
	s.nowFunc = f.clock
	f.t.Cleanup(s.waitHoldNotices)
	return s
}

func (f *watchHoldPG) clock() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *watchHoldPG) advance(d time.Duration) {
	f.mu.Lock()
	f.now = f.now.Add(d)
	f.mu.Unlock()
}

func (f *watchHoldPG) seedRun() *run.Run {
	f.t.Helper()
	ctx := context.Background()
	id := uuid.New()
	if _, err := f.pool.Exec(ctx, `INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind)
		VALUES ($1, $2, 'feature_change', 'sha', 'cli', 'running', 'local')`, id, watchHoldPGRepo); err != nil {
		f.t.Fatalf("seed run: %v", err)
	}
	r, err := f.rr.GetRun(ctx, id)
	if err != nil {
		f.t.Fatalf("read seeded run: %v", err)
	}
	return r
}

func (f *watchHoldPG) asWatch(req *http.Request) *http.Request {
	ctx := context.WithValue(req.Context(), ctxKeyIdentity, Identity{
		Subject: f.seat.Subject(), TokenID: f.seat.TokenID, Scopes: []string{"write:runs"},
	})
	return req.WithContext(withWatchSeat(ctx, &f.seat))
}

func (f *watchHoldPG) post(s *Server, runID uuid.UUID, body string) *httptest.ResponseRecorder {
	f.t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v0/runs/"+runID.String()+"/dispatch-hold", strings.NewReader(body))
	req.SetPathValue("run_id", runID.String())
	req = f.asWatch(req)
	w := httptest.NewRecorder()
	s.handleRunDispatchHold(w, req)
	s.bgHoldNotices.Wait()
	return w
}

func (f *watchHoldPG) rows(runID uuid.UUID, category string) []*audit.Entry {
	f.t.Helper()
	out, err := f.ar.ListForRunByCategory(context.Background(), runID, category)
	if err != nil {
		f.t.Fatalf("list %s: %v", category, err)
	}
	return out
}

func (f *watchHoldPG) set(s *Server, runID uuid.UUID, body string) int64 {
	f.t.Helper()
	w := f.post(s, runID, body)
	if w.Code != http.StatusOK {
		f.t.Fatalf("set = %d %s", w.Code, w.Body.String())
	}
	resp := decodeHoldResponse(f.t, w)
	if !resp.Changed {
		f.t.Fatalf("set changed nothing: %s", w.Body.String())
	}
	return resp.AuditSequence
}

// Q1: a watch set commits under the live seat: the row is on the chain with
// the seat's setter stamp.
func TestWatchHoldPG_CommitsUnderLiveSeat(t *testing.T) {
	f := newWatchHoldPG(t)
	s := f.server()
	r := f.seedRun()
	seq := f.set(s, r.ID, `{"action":"set","reason":"watch: wave conflict","expires_in_minutes":30,"evidence_paths":["p/a.go"]}`)
	sets := f.rows(r.ID, CategoryRunDispatchHoldSet)
	if len(sets) != 1 || sets[0].Sequence != seq {
		t.Fatalf("set rows = %d; want the one committed at %d", len(sets), seq)
	}
	st := setterOf(sets[0])
	if st.Kind != dispatchHoldSetterWatch || st.SeatID != f.seat.ID || st.SeatGeneration != f.seat.Generation ||
		st.DelayKey != holdDelayKeyForLineage(r.ID) {
		t.Fatalf("setter = %+v; want the live seat's watch stamp keyed lineage:%s", st, r.ID)
	}
}

// Q2: a seat retired after authentication (the seat is already on ctx) and
// before the commit records NOTHING: 401 watch_seat_retired.
func TestWatchHoldPG_RetireBetweenAuthAndCommitRecordsNothing(t *testing.T) {
	f := newWatchHoldPG(t)
	s := f.server()
	r := f.seedRun()
	watchHoldSetHook(t, func(ctx context.Context, seat watchseat.Seat) {
		if _, err := f.seats.Retire(ctx, seat.AccountID, seat.ID, watchseat.RetireParams{Reason: watchseat.ReasonRetiredByHuman, By: "github:captain"}); err != nil {
			t.Errorf("retire in hook: %v", err)
		}
	})
	w := f.post(s, r.ID, `{"action":"set","reason":"watch: late","expires_in_minutes":30,"evidence_paths":["p/a.go"]}`)
	if w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), "watch_seat_retired") {
		t.Fatalf("set after retire = %d %s; want 401 watch_seat_retired", w.Code, w.Body.String())
	}
	if n := len(f.rows(r.ID, CategoryRunDispatchHoldSet)); n != 0 {
		t.Fatalf("set rows = %d; want 0 after a retire between auth and commit", n)
	}
}

// Q3: an expiry release racing a renewal of the same episode: both
// re-check under the run-row lock, so they never BOTH commit, and the
// committed state agrees with the winner.
func TestWatchHoldPG_ExpiryReleaseRacingRenewalEndsNothing(t *testing.T) {
	f := newWatchHoldPG(t)
	s := f.server()
	r := f.seedRun()
	seq := f.set(s, r.ID, `{"action":"set","reason":"watch: race","expires_in_minutes":5,"evidence_paths":["p/a.go"]}`)
	// The renewal pre-check passes at +4m; the clock then passes the expiry
	// before its guarded append, while a write-capable read releases.
	f.advance(4 * time.Minute)
	holdRenewBeforeCommit = func() { f.advance(2 * time.Minute) }
	t.Cleanup(func() { holdRenewBeforeCommit = nil })
	var wg sync.WaitGroup
	var renew *httptest.ResponseRecorder
	wg.Add(2)
	go func() {
		defer wg.Done()
		renew = f.post(s, r.ID, fmt.Sprintf(`{"action":"renew","reason":"watch: still racing","expires_in_minutes":60,"episode_sequence":%d}`, seq))
	}()
	go func() {
		defer wg.Done()
		_, _ = f.server().evaluateOwnUntilMerged(context.Background(), r.ID, true)
	}()
	wg.Wait()
	_, _ = f.server().evaluateOwnUntilMerged(context.Background(), r.ID, true)
	renewed := len(f.rows(r.ID, CategoryRunDispatchHoldRenewed))
	cleared := len(f.rows(r.ID, CategoryRunDispatchHoldCleared))
	if renewed != 0 {
		t.Fatalf("renewed rows = %d (renew %d %s); want 0: the episode lapsed before the renewal's guarded append", renewed, renew.Code, renew.Body.String())
	}
	if cleared != 1 {
		t.Fatalf("cleared rows = %d; want exactly one expiry release", cleared)
	}
}

// Q4: a stale watch clear (naming an episode a human already cleared, after
// the watch set a new one) changes nothing: 200 changed:false, the new
// episode stays held.
func TestWatchHoldPG_StaleClearRacingHumanClearAndNewWatchSetChangesNothing(t *testing.T) {
	f := newWatchHoldPG(t)
	s := f.server()
	r := f.seedRun()
	s1 := f.set(s, r.ID, `{"action":"set","reason":"watch: first","expires_in_minutes":30,"evidence_paths":["p/a.go"]}`)
	human := audit.ActorUser
	subject := "github:captain"
	raw, _ := json.Marshal(runDispatchHoldAuditPayload{Action: runDispatchHoldActionClear, Reason: "human", Actor: subject, ClearsSetSequence: s1,
		dispatchHoldClearFields: dispatchHoldClearFields{Release: dispatchHoldReleaseManual, ClearedSetterKind: dispatchHoldSetterWatch}})
	if _, err := f.ar.AppendChained(context.Background(), audit.ChainAppendParams{RunID: r.ID, Timestamp: f.clock(),
		Category: CategoryRunDispatchHoldCleared, ActorKind: &human, ActorSubject: &subject, Payload: raw}); err != nil {
		t.Fatal(err)
	}
	s2 := f.set(s, r.ID, `{"action":"set","reason":"watch: second","expires_in_minutes":30,"evidence_paths":["p/a.go"]}`)
	w := f.post(s, r.ID, fmt.Sprintf(`{"action":"clear","reason":"stale","episode_sequence":%d}`, s1))
	if w.Code != http.StatusOK || decodeHoldResponse(t, w).Changed {
		t.Fatalf("stale clear = %d %s; want 200 changed:false", w.Code, w.Body.String())
	}
	if n := len(f.rows(r.ID, CategoryRunDispatchHoldCleared)); n != 1 {
		t.Fatalf("cleared rows = %d; want only the human clear", n)
	}
	if hold, err := s.projectRunDispatchHold(context.Background(), r); err != nil || hold == nil || hold.AuditSequence != s2 {
		t.Fatalf("hold = %+v, %v; want S2 (%d) held", hold, err, s2)
	}
}

// watchHoldPGRead reads path through handler as id and returns the body.
func watchHoldPGRead(t *testing.T, handler http.HandlerFunc, path string, pathRunID string, id Identity) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if pathRunID != "" {
		req.SetPathValue("run_id", pathRunID)
	}
	req = withIdentity(req, id)
	w := httptest.NewRecorder()
	handler(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET %s = %d %s", path, w.Code, w.Body.String())
	}
	return w.Body.String()
}

// Q5 (condition Q3): a real watch set, renewal and watch clear through the
// handler and the real Mailbox, each with a distinct reason and evidence.
// Every run-bound read (the audit feed, category-filtered too; the crew
// lane; GET /v0/runs/{id}) carries none of the CROSS-RUN fields
// (evidence_paths, expires_at), while the operator's notices exist.
func TestWatchHoldPG_RunBoundReadsCarryNoHoldDetailThroughRealMailbox(t *testing.T) {
	f := newWatchHoldPG(t)
	s := f.server()
	r := f.seedRun()
	seq := f.set(s, r.ID, `{"action":"set","reason":"R-SET-REASON","expires_in_minutes":30,"evidence_paths":["p/SECRET-EVIDENCE.go"]}`)
	w := f.post(s, r.ID, fmt.Sprintf(`{"action":"renew","reason":"R-RENEW-REASON","expires_in_minutes":45,"episode_sequence":%d}`, seq))
	if w.Code != http.StatusOK || !decodeHoldResponse(t, w).Changed {
		t.Fatalf("renew = %d %s", w.Code, w.Body.String())
	}
	held := s.cfg.AuditRepo
	sets := f.rows(r.ID, CategoryRunDispatchHoldSet)
	renewals := f.rows(r.ID, CategoryRunDispatchHoldRenewed)
	if len(sets) != 1 || len(renewals) != 1 {
		t.Fatalf("sets=%d renewals=%d; want 1 and 1", len(sets), len(renewals))
	}
	var sp runDispatchHoldAuditPayload
	_ = json.Unmarshal(sets[0].Payload, &sp)
	rp, _ := decodeHoldRenewed(renewals[0])
	leaks := []string{"SECRET-EVIDENCE", sp.ExpiresAt.Format(time.RFC3339Nano), rp.ExpiresAt.Format(time.RFC3339Nano), "evidence_paths", `"expires_at"`}
	// A run-bound read of GET /v0/runs/{id} while held: no cross-run field.
	runBound := Identity{Subject: "mcp:run:" + r.ID.String(), TokenID: "tok-run", Scopes: []string{"read:runs", "read:audit", scopeWriteMessages}}
	bodies := map[string]string{
		"GET run (held)": watchHoldPGRead(t, s.handleGetRun, "/v0/runs/"+r.ID.String(), r.ID.String(), runBound),
	}
	w = f.post(s, r.ID, fmt.Sprintf(`{"action":"clear","reason":"R-CLEAR-REASON","episode_sequence":%d}`, seq))
	if w.Code != http.StatusOK || !decodeHoldResponse(t, w).Changed {
		t.Fatalf("clear = %d %s", w.Code, w.Body.String())
	}
	_ = held
	perRun := "/v0/runs/" + r.ID.String() + "/audit"
	for _, cat := range []string{"", "crew_message_sent", CategoryRunDispatchHoldNotice, CategoryRunDispatchHoldSet, CategoryRunDispatchHoldRenewed, CategoryRunDispatchHoldCleared} {
		q := ""
		if cat != "" {
			q = "?category=" + cat
		}
		bodies["per-run audit "+cat] = watchHoldPGRead(t, s.handleListRunAudit, perRun+q, r.ID.String(), runBound)
		sep := "?"
		if q != "" {
			sep = "&"
		}
		bodies["global audit "+cat] = watchHoldPGRead(t, s.handleListGlobalAudit, "/v0/audit"+q+sep+"run_id="+r.ID.String(), "", runBound)
	}
	bodies["crew lane"] = watchHoldPGRead(t, s.handleListCrewMessages, "/v0/crew-messages?run_id="+r.ID.String(), "", runBound)
	var lane struct {
		Items []struct {
			SentSequence int64 `json:"sent_sequence"`
		} `json:"items"`
	}
	_ = json.Unmarshal([]byte(bodies["crew lane"]), &lane)
	if len(lane.Items) < 3 {
		t.Fatalf("crew lane items = %d; want the set, renewal and clear notices", len(lane.Items))
	}
	documents := ""
	for _, it := range lane.Items {
		seq := fmt.Sprint(it.SentSequence)
		req := httptest.NewRequest(http.MethodGet, "/v0/crew-messages/"+seq, nil)
		req.SetPathValue("sequence", seq)
		req = withIdentity(req, runBound)
		w := httptest.NewRecorder()
		s.handleGetCrewMessage(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("GET crew message %s = %d %s", seq, w.Code, w.Body.String())
		}
		bodies["crew message "+seq] = w.Body.String()
		documents += w.Body.String()
	}
	for name, body := range bodies {
		for _, leak := range leaks {
			if strings.Contains(body, leak) {
				t.Errorf("run-bound %s carries %q: %s", name, leak, body)
			}
		}
	}
	// The operator notices exist (sent) and are on the crew lane; the act
	// reasons are inline (Q3), the cross-run detail is not.
	phases := map[string]int{}
	for _, e := range f.rows(r.ID, CategoryRunDispatchHoldNotice) {
		var p dispatchHoldNoticePayload
		_ = json.Unmarshal(e.Payload, &p)
		phases[p.Phase]++
	}
	if phases["sent"] < 3 {
		t.Fatalf("notice phases = %v; want a sent notice for the set, the renewal and the clear", phases)
	}
	for _, reason := range []string{"R-SET-REASON", "R-RENEW-REASON", "R-CLEAR-REASON"} {
		if !strings.Contains(documents, reason) {
			t.Errorf("run-anchored notices lack the inline act reason %q (Q3): %s", reason, documents)
		}
	}
}

// Q7: a lapsed watch episode on a run that turned TERMINAL is released by a
// sweep tick: one {release expired} row and a sent notice.
func TestWatchHoldPG_LapsedWatchEpisodeOnTerminalRunReleasedBySweep(t *testing.T) {
	f := newWatchHoldPG(t)
	s := f.server()
	r := f.seedRun()
	f.set(s, r.ID, `{"action":"set","reason":"watch: terminal","expires_in_minutes":15,"evidence_paths":["p/a.go"]}`)
	if _, err := f.pool.Exec(context.Background(), `UPDATE runs SET state = 'cancelled' WHERE id = $1`, r.ID); err != nil {
		t.Fatal(err)
	}
	f.advance(16 * time.Minute)
	s.sweepWatchHolds(context.Background(), newHoldSweepState())
	s.bgHoldNotices.Wait()
	var released int
	var releaseSeq int64
	for _, e := range f.rows(r.ID, CategoryRunDispatchHoldCleared) {
		if fl, _ := decodeHoldClearFields(e); fl.Release == dispatchHoldReleaseExpired {
			released++
			releaseSeq = e.Sequence
		}
	}
	if released != 1 {
		t.Fatalf("expired releases = %d; want 1 on the terminal run", released)
	}
	sent := 0
	for _, e := range f.rows(r.ID, CategoryRunDispatchHoldNotice) {
		var p dispatchHoldNoticePayload
		_ = json.Unmarshal(e.Payload, &p)
		if p.Phase == "sent" && p.ActSequence == releaseSeq {
			sent++
		}
	}
	if sent == 0 {
		t.Fatalf("no sent notice for the release; rows = %d", len(f.rows(r.ID, CategoryRunDispatchHoldNotice)))
	}
}

// Q8: two replicas delivering the same run's notices concurrently claim each
// obligation ONCE: one crew message per (act, recipient).
func TestWatchHoldPG_NoticeClaimOnceAcrossReplicas(t *testing.T) {
	f := newWatchHoldPG(t)
	r := f.seedRun()
	// Seed the watch set BY CONSTRUCTION so no inline delivery runs first.
	p := runDispatchHoldAuditPayload{Action: runDispatchHoldActionSet, Reason: "watch: replicas", Actor: f.seat.Subject()}
	p.Setter = &dispatchHoldSetter{Kind: dispatchHoldSetterWatch, SeatID: f.seat.ID, SeatGeneration: f.seat.Generation, DelayThresholdMinutes: 60, DelayKey: holdDelayKeyForLineage(r.ID)}
	exp := f.clock().Add(time.Hour)
	p.ExpiresAt = &exp
	raw, _ := json.Marshal(p)
	agent, subject := audit.ActorAgent, f.seat.Subject()
	if _, err := f.ar.AppendChained(context.Background(), audit.ChainAppendParams{RunID: r.ID, Timestamp: f.clock(),
		Category: CategoryRunDispatchHoldSet, ActorKind: &agent, ActorSubject: &subject, Payload: raw}); err != nil {
		t.Fatal(err)
	}
	a, b := f.server(), f.server()
	var wg sync.WaitGroup
	for _, s := range []*Server{a, b, a, b} {
		wg.Add(1)
		go func(s *Server) {
			defer wg.Done()
			_, _ = s.deliverHoldNotices(context.Background(), r.ID)
		}(s)
	}
	wg.Wait()
	var crew int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM crew_messages WHERE run_id = $1`, r.ID).Scan(&crew); err != nil {
		t.Fatalf("count crew: %v", err)
	}
	claims := 0
	for _, e := range f.rows(r.ID, CategoryRunDispatchHoldNotice) {
		var np dispatchHoldNoticePayload
		_ = json.Unmarshal(e.Payload, &np)
		if np.Phase == "claimed" {
			claims++
		}
	}
	if crew != 1 || claims != 1 {
		t.Fatalf("crew messages = %d, claims = %d; want exactly one of each across replicas", crew, claims)
	}
}

// watchHoldPGSeedSet appends one watch-set row on runID for delayKey at ts BY
// CONSTRUCTION (no inline notice or delay evaluation) and returns its
// sequence. Safe from several goroutines: it reports through t.Errorf.
func (f *watchHoldPG) watchHoldPGSeedSet(runID uuid.UUID, delayKey string, ts time.Time) int64 {
	p := runDispatchHoldAuditPayload{Action: runDispatchHoldActionSet, Reason: "watch: concurrent first set", Actor: f.seat.Subject()}
	p.Setter = &dispatchHoldSetter{Kind: dispatchHoldSetterWatch, SeatID: f.seat.ID, SeatGeneration: f.seat.Generation, DelayThresholdMinutes: 60, DelayKey: delayKey}
	raw, _ := json.Marshal(p)
	agent, subject := audit.ActorAgent, f.seat.Subject()
	e, err := f.ar.AppendChained(context.Background(), audit.ChainAppendParams{RunID: runID, Timestamp: ts,
		Category: CategoryRunDispatchHoldSet, ActorKind: &agent, ActorSubject: &subject, Payload: raw})
	if err != nil {
		f.t.Errorf("seed set on %s: %v", runID, err)
		return 0
	}
	return e.Sequence
}

// Q6 (#5714 R5, condition Q2): concurrent FIRST watch sets for one campaign
// key from several goroutines, then a campaign item replacement of the ANCHOR
// run (its episode ends, a replacement run sets), each multiple evaluated by two
// Server replicas over the one database at once. Under in-order commits (every
// set row committed before any evaluation) each crossed multiple escalates
// exactly ONCE, on the one anchor run, through the real audit store's
// run-row-locked claim and the real Mailbox.
func TestWatchHoldPG_OneEscalationPerMultipleUnderConcurrentFirstSetsAndReplacement(t *testing.T) {
	f := newWatchHoldPG(t)
	ctx := context.Background()
	key := holdDelayKeyCampaignPrefix + uuid.New().String()
	runs := []*run.Run{f.seedRun(), f.seedRun(), f.seedRun()}
	t0 := f.clock()
	seqs := make([]int64, len(runs))
	var wg sync.WaitGroup
	for i, r := range runs {
		wg.Add(1)
		go func(i int, id uuid.UUID) {
			defer wg.Done()
			seqs[i] = f.watchHoldPGSeedSet(id, key, t0)
		}(i, r.ID)
	}
	wg.Wait()
	anchor, anchorSeq := uuid.Nil, int64(0)
	for i, seq := range seqs {
		if anchorSeq == 0 || seq < anchorSeq {
			anchor, anchorSeq = runs[i].ID, seq
		}
	}
	a, b := f.server(), f.server()
	evaluateBoth := func() {
		var ew sync.WaitGroup
		for _, s := range []*Server{a, b, a, b} {
			ew.Add(1)
			go func(s *Server) {
				defer ew.Done()
				if _, err := s.evaluateWatchHoldDelay(ctx, "", key); err != nil {
					t.Errorf("replica evaluation: %v", err)
				}
			}(s)
		}
		ew.Wait()
	}
	// sent counts the sent delay rows per multiple on every carrying run and
	// fails on one off the anchor.
	sent := func(carrying ...*run.Run) map[int]int {
		out := map[int]int{}
		for _, r := range carrying {
			for _, e := range f.rows(r.ID, CategoryRunDispatchHoldDelayEscalated) {
				var p dispatchHoldDelayPayload
				_ = json.Unmarshal(e.Payload, &p)
				if p.DelayKey != key || p.Phase != holdNoticePhaseSent {
					continue
				}
				out[p.Multiple]++
				if r.ID != anchor {
					t.Errorf("multiple %d escalated on %s, want only the anchor %s", p.Multiple, r.ID, anchor)
				}
			}
		}
		return out
	}
	escalations := func() int {
		var n int
		if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM crew_messages WHERE message_type = 'escalation' AND recipient_role = 'captain'`).Scan(&n); err != nil {
			t.Fatalf("count escalations: %v", err)
		}
		return n
	}

	// Three open episodes for 25 minutes: 75 of a 60-minute threshold.
	f.advance(25 * time.Minute)
	evaluateBoth()
	evaluateBoth()
	if got := sent(runs...); got[1] != 1 || len(got) != 1 {
		t.Fatalf("sent rows after multiple 1 = %v; want exactly one at multiple 1", got)
	}
	if n := escalations(); n != 1 {
		t.Fatalf("captain escalations after multiple 1 = %d; want 1", n)
	}

	// Item replacement OF THE ANCHOR RUN ITSELF (#5714 concern 2cd5efe2): its
	// episode ends (its rows stay counted, and its set row stays the key's
	// lowest settled one) and the replacement run sets under the same key. An
	// anchor chosen among current or open item runs would move off it here.
	var replaced *run.Run
	for _, r := range runs {
		if r.ID == anchor {
			replaced = r
		}
	}
	human, subject := audit.ActorUser, "github:captain"
	raw, _ := json.Marshal(runDispatchHoldAuditPayload{Action: runDispatchHoldActionClear, Reason: "item replaced", Actor: subject,
		ClearsSetSequence:       f.rows(replaced.ID, CategoryRunDispatchHoldSet)[0].Sequence,
		dispatchHoldClearFields: dispatchHoldClearFields{Release: dispatchHoldReleaseManual, ClearedSetterKind: dispatchHoldSetterWatch}})
	if _, err := f.ar.AppendChained(ctx, audit.ChainAppendParams{RunID: replaced.ID, Timestamp: f.clock(),
		Category: CategoryRunDispatchHoldCleared, ActorKind: &human, ActorSubject: &subject, Payload: raw}); err != nil {
		t.Fatal(err)
	}
	replacement := f.seedRun()
	if f.watchHoldPGSeedSet(replacement.ID, key, f.clock()) == 0 {
		t.FailNow()
	}
	carrying := append(runs, replacement)
	// 75 + 3 open episodes (the two other first sets and the replacement) x 16
	// minutes = 123: multiple 2, still sent on the original anchor.
	f.advance(16 * time.Minute)
	evaluateBoth()
	evaluateBoth()
	if got := sent(carrying...); got[1] != 1 || got[2] != 1 || len(got) != 2 {
		t.Fatalf("sent rows after multiple 2 = %v; want exactly one at multiple 1 and one at multiple 2", got)
	}
	if n := escalations(); n != 2 {
		t.Fatalf("captain escalations after multiple 2 = %d; want 2 (one per multiple)", n)
	}
	rep, err := a.evaluateWatchHoldDelay(ctx, "", key)
	if err != nil || rep.Anchor != anchor || rep.Multiple != 2 || rep.Phase != holdNoticePhaseSent {
		t.Fatalf("report = %+v, %v; want multiple 2 settled sent on the anchor %s", rep, err, anchor)
	}
}

// holdPGOutcomeFault wraps the real repository: it fails the FIRST unguarded
// notice outcome append (AppendChainedGuarded of run_dispatch_hold_notice)
// and forwards the stamped claim and the obligation read unchanged.
type holdPGOutcomeFault struct {
	audit.Repository
	mu     sync.Mutex
	failed bool
}

func (h *holdPGOutcomeFault) AppendChainedGuarded(ctx context.Context, p audit.ChainAppendParams, guard audit.AppendGuard) (*audit.Entry, error) {
	h.mu.Lock()
	fail := !h.failed && p.Category == CategoryRunDispatchHoldNotice
	if fail {
		h.failed = true
	}
	h.mu.Unlock()
	if fail {
		return nil, errors.New("holdPGOutcomeFault: injected outcome append failure")
	}
	return h.Repository.(audit.GuardedChainAppender).AppendChainedGuarded(ctx, p, guard)
}

func (h *holdPGOutcomeFault) AppendChainedGuardedStamped(ctx context.Context, p audit.ChainAppendParams, stamp audit.AppendStamp) (*audit.Entry, error) {
	return h.Repository.(audit.GuardedStampAppender).AppendChainedGuardedStamped(ctx, p, stamp)
}

func (h *holdPGOutcomeFault) ReadObligationRows(ctx context.Context, q audit.ObligationQuery) ([]*audit.Entry, error) {
	return h.Repository.(audit.ObligationReader).ReadObligationRows(ctx, q)
}

// #6184 (D67 9), cross-boundary with the REAL crewmessage mailbox: a watch
// set and a human clear owe three hold notices (operator x2 on the held run's
// chain; the watch notice repository-anchored, so its crew_message_sent row
// lands on the GLOBAL chain). The first outcome append fails; after stamp +
// max(lease, backoff) the second claim re-sends. Every claim and outcome
// row's dedupe_key equals the key line of EVERY persisted crew_message_sent
// document of its obligation (two for the re-sent one), and the watch
// notice's document is on the global chain (run_id NULL).
func TestWatchHoldPG_DedupeKeyEqualsPersistedNoticesIncludingGlobalChain(t *testing.T) {
	f := newWatchHoldPG(t)
	r := f.seedRun()
	ctx := context.Background()
	p := runDispatchHoldAuditPayload{Action: runDispatchHoldActionSet, Reason: "watch: key", Actor: f.seat.Subject()}
	p.Setter = &dispatchHoldSetter{Kind: dispatchHoldSetterWatch, SeatID: f.seat.ID, SeatGeneration: f.seat.Generation}
	raw, _ := json.Marshal(p)
	agent, subject := audit.ActorAgent, f.seat.Subject()
	set, err := f.ar.AppendChained(ctx, audit.ChainAppendParams{RunID: r.ID, Timestamp: f.clock(),
		Category: CategoryRunDispatchHoldSet, ActorKind: &agent, ActorSubject: &subject, Payload: raw})
	if err != nil {
		t.Fatal(err)
	}
	human, captain := audit.ActorUser, "github:captain"
	cp, _ := json.Marshal(map[string]any{"action": "clear", "reason": "human clear", "actor": captain, "clears_set_sequence": set.Sequence})
	if _, err := f.ar.AppendChained(ctx, audit.ChainAppendParams{RunID: r.ID, Timestamp: f.clock(),
		Category: CategoryRunDispatchHoldCleared, ActorKind: &human, ActorSubject: &captain, Payload: cp}); err != nil {
		t.Fatal(err)
	}
	s := f.server()
	s.cfg.AuditRepo = &holdPGOutcomeFault{Repository: f.ar}
	if _, err := s.deliverHoldNotices(ctx, r.ID); err != nil {
		t.Fatal(err)
	}
	f.advance(holdNoticeClaimLease)
	if rep, err := s.deliverHoldNotices(ctx, r.ID); err != nil || rep.Outstanding != 0 {
		t.Fatalf("second pass = %+v, %v; want every obligation sent", rep, err)
	}
	type doc struct {
		global bool
		text   string
	}
	var docs []doc
	rows, err := f.pool.Query(ctx, `SELECT run_id IS NULL, payload::text FROM audit_entries WHERE category = 'crew_message_sent'`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var d doc
		if err := rows.Scan(&d.global, &d.text); err != nil {
			t.Fatal(err)
		}
		docs = append(docs, d)
	}
	rows.Close()
	keys := map[string]int{}
	for _, e := range f.rows(r.ID, CategoryRunDispatchHoldNotice) {
		var np dispatchHoldNoticePayload
		_ = json.Unmarshal(e.Payload, &np)
		want := holdNoticeKey(r.ID, np.ActSequence, np.Recipient)
		if np.DedupeKey != want {
			t.Errorf("%s row key = %q, want %q", np.Phase, np.DedupeKey, want)
		}
		keys[np.DedupeKey]++
	}
	if len(keys) != 3 {
		t.Fatalf("obligation keys = %v, want 3", keys)
	}
	resent := 0
	for key := range keys {
		var n int
		var global bool
		for _, d := range docs {
			if strings.Contains(d.text, "dedupe_key: "+key) {
				n++
				global = d.global
			}
		}
		if n == 2 {
			resent++
		}
		if n < 1 || n > 2 {
			t.Errorf("key %s: %d persisted documents, want 1 or 2", key, n)
		}
		if strings.HasSuffix(key, ":"+holdNoticeRecipientWatch) != global {
			t.Errorf("key %s: global chain = %v, want only the watch notice there", key, global)
		}
	}
	if resent != 1 {
		t.Errorf("re-sent obligations = %d, want exactly the one whose outcome append failed", resent)
	}
}
