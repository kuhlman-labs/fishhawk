package server

// Cross-boundary tests for the watch promotion verbs (E5715.1 / #6019,
// ADR-151 D2(c)). Each request crosses every seam the enablement joins: a
// minted watch/<repository> token from the Postgres token store, bearerAuth's
// resolveWatchSeat (the Postgres seat store), fenceWatchSeat (the watchseat
// route table with both promotion entries live), the promote handlers' watch
// arm, WithLiveSeat's transaction, the Postgres merge-queue and concurrency
// stores (their in-transaction Guards), the audit chain and the act-notice
// engine with a stubbed watchCrewSend. Every verdict is read back from
// COMMITTED state after the call.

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
	"github.com/kuhlman-labs/fishhawk/backend/internal/captain"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concurrency"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

const watchTrafficRepo = "kuhlman-labs/fishhawk"

type watchTrafficE2E struct {
	*scPG
	tokens apitoken.Repository
	seats  *watchseat.PostgresRepository
	mu     sync.Mutex
	sent   map[uuid.UUID][]crewmessage.Message
}

// newWatchTrafficE2E is the newSCPG harness (the Postgres run, audit and
// concurrency stores) plus the merge queue, the token and seat stores, and a
// recording watchCrewSend. pool, when non-nil, replaces the pgtest pool.
func newWatchTrafficE2E(t *testing.T, pool *pgxpool.Pool) *watchTrafficE2E {
	t.Helper()
	f := &watchTrafficE2E{sent: map[uuid.UUID][]crewmessage.Message{}}
	var sc *scPG
	if pool == nil {
		sc = newSCPGWith(t, pgStore, func(cfg *Config, pool *pgxpool.Pool) { f.wire(cfg, pool) })
	} else {
		sc = &scPG{t: t, pool: pool, repo: run.NewPostgresRepository(pool), audit: audit.NewPostgresRepository(pool)}
		cfg := Config{Addr: "127.0.0.1:0", RunRepo: sc.repo, AuditRepo: sc.audit, Concurrency: concurrency.NewPostgresStore(pool)}
		f.wire(&cfg, pool)
		sc.srv = New(cfg)
	}
	f.scPG = sc
	f.srv.watchCaptainRead = func(context.Context, *uuid.UUID, string) (*captain.Record, error) {
		return &captain.Record{Subject: "github:captain", AssignedSequence: 1}, nil
	}
	prevSend, prevReady := watchCrewSend, watchCrewSendReady
	watchCrewSend = func(_ *Server, _ context.Context, p crewmessage.SendParams) (int64, error) {
		msg, err := crewmessage.Parse(p.RawMessage)
		if err != nil {
			return 0, err
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		id := uuid.MustParse(msg.Anchor.RunID)
		f.sent[id] = append(f.sent[id], *msg)
		return int64(len(f.sent)), nil
	}
	watchCrewSendReady = func(*Server) bool { return true }
	t.Cleanup(func() { watchCrewSend, watchCrewSendReady = prevSend, prevReady })
	return f
}

func (f *watchTrafficE2E) wire(cfg *Config, pool *pgxpool.Pool) {
	f.tokens = apitoken.NewPostgresRepository(pool)
	f.seats = watchseat.NewPostgresRepository(pool)
	cfg.APITokenRepo = f.tokens
	cfg.WatchSeatRepo = f.seats
	cfg.MergeQueue = mergequeue.NewPostgresStore(pool)
}

// seat mints a profile watch token and attaches a live seat with grants.
func (f *watchTrafficE2E) seat(grants ...string) (string, watchseat.Seat) {
	f.t.Helper()
	ctx := context.Background()
	subject, err := watchseat.SubjectFor(watchTrafficRepo)
	if err != nil {
		f.t.Fatal(err)
	}
	tok, err := f.tokens.Issue(ctx, subject, watchseat.Scopes())
	if err != nil {
		f.t.Fatalf("issue: %v", err)
	}
	seat, err := f.seats.Attach(ctx, watchseat.AttachParams{Repository: watchTrafficRepo, Grants: grants, TokenID: tok.ID.String(),
		AttachedBy: "github:captain", CaptainSubject: "github:captain", CaptainSequence: 1,
		Unproven: true, ProofBasis: watchseat.ProofBasisInterimCaptainCredential})
	if err != nil {
		f.t.Fatalf("attach: %v", err)
	}
	return tok.PlainText, seat
}

// serve sends a watch request through s.Handler() WITHOUT draining the
// detached notice delivery: safe from concurrent goroutines, whose caller
// drains bgWatchActNotices once after every request returned.
func (f *watchTrafficE2E) serve(ctx context.Context, path, bearer string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"reason":"WATCH-REASON unblocks the line"}`)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+bearer)
	w := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(w, req)
	return w
}

// post is serve followed by draining the detached notice delivery. It is for
// SEQUENTIAL use only: a drain (WaitGroup.Wait) racing another request's Add
// is a WaitGroup misuse, so concurrent callers use serve and drain once.
func (f *watchTrafficE2E) post(ctx context.Context, path, bearer string) *httptest.ResponseRecorder {
	w := f.serve(ctx, path, bearer)
	f.srv.bgWatchActNotices.Wait()
	return w
}

func (f *watchTrafficE2E) code(w *httptest.ResponseRecorder) string {
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &env)
	return env.Error.Code
}

// refusals counts the committed watch_action_refused rows carrying code.
func (f *watchTrafficE2E) refusals(code string) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM audit_entries WHERE category = $1 AND payload->>'code' = $2`, auditWatchActionRefused, code).Scan(&n); err != nil {
		f.t.Fatalf("count refusals: %v", err)
	}
	return n
}

func (f *watchTrafficE2E) newRun(repo string) uuid.UUID {
	f.t.Helper()
	r, err := f.repo.CreateRun(context.Background(), run.CreateRunParams{Repo: repo, WorkflowID: "feature_change", WorkflowSHA: "sha", TriggerSource: run.TriggerCLI})
	if err != nil {
		f.t.Fatalf("create run: %v", err)
	}
	return r.ID
}

// entry seeds a merge-queue entry of a fresh seat-repository run on main,
// enqueued ago seconds back (the mergequeue store tests' seed shape).
func (f *watchTrafficE2E) entry(state string, ago int) (entryID, runID uuid.UUID) {
	f.t.Helper()
	entryID, runID = uuid.New(), f.newRun(watchTrafficRepo)
	f.exec(`INSERT INTO merge_candidate_queue_entries (id, run_id, repo, base_ref, state, phase, enqueued_at, anchored_head_sha, admitted_at)
VALUES ($1::uuid, $2, $3, 'main', $4::text, CASE WHEN $4::text = 'live' THEN 'verifying' END,
  clock_timestamp() - make_interval(secs => $5::float8), 'h-' || $1::text, CASE WHEN $4::text = 'live' THEN clock_timestamp() END)`,
		entryID, runID, watchTrafficRepo, state, float64(ago))
	return entryID, runID
}

// candidate seeds a speculative-train candidate for entryID at position.
func (f *watchTrafficE2E) candidate(trainID, entryID uuid.UUID, position int, state string) uuid.UUID {
	f.t.Helper()
	var id uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO merge_queue_candidates
  (account_id, train_id, entry_id, run_id, position, train_revision, admission_epoch, predecessor_candidate_id,
   predecessor_sha, predecessor_tree_sha, head_sha, candidate_sha, candidate_tree_sha, verify_config, state)
SELECT r.account_id, $1, e.id, e.run_id, $3, 0, e.admission_epoch, CASE WHEN $3::int = 1 THEN NULL ELSE gen_random_uuid() END,
  'pred', 'pred-tree', e.anchored_head_sha, 'c-' || e.id, 't-' || e.id, 'scripts/test verify', $4::text
FROM merge_candidate_queue_entries e JOIN runs r ON r.id = e.run_id WHERE e.id = $2
RETURNING id`, trainID, entryID, position, state).Scan(&id); err != nil {
		f.t.Fatalf("seed candidate: %v", err)
	}
	return id
}

// heldOrder reads the committed held order on main.
func (f *watchTrafficE2E) heldOrder() []uuid.UUID {
	f.t.Helper()
	rows, err := f.pool.Query(context.Background(), `SELECT id FROM merge_candidate_queue_entries
WHERE repo = $1 AND base_ref = 'main' AND state = 'held' ORDER BY COALESCE(order_key, enqueued_at), id`, watchTrafficRepo)
	if err != nil {
		f.t.Fatalf("read order: %v", err)
	}
	defer rows.Close()
	var out []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, id)
	}
	return out
}

func (f *watchTrafficE2E) scalar(sql string, args ...any) string {
	f.t.Helper()
	var s string
	if err := f.pool.QueryRow(context.Background(), sql, args...).Scan(&s); err != nil {
		f.t.Fatalf("query %q: %v", sql, err)
	}
	return s
}

func (f *watchTrafficE2E) sends(id uuid.UUID) []crewmessage.Message {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]crewmessage.Message(nil), f.sent[id]...)
}

func (f *watchTrafficE2E) totalSends() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, ms := range f.sent {
		n += len(ms)
	}
	return n
}

// checkNoticeKey asserts every watch_act_notice row on runID carries the
// dedupe_key line of msg's detail (#6184 D67 9).
func (f *watchTrafficE2E) checkNoticeKey(t *testing.T, runID uuid.UUID, msg crewmessage.Message) {
	t.Helper()
	i := strings.LastIndex(msg.Payload.Detail, "\ndedupe_key: ")
	if i < 0 {
		t.Errorf("run %s notice detail %q has no dedupe_key line", runID, msg.Payload.Detail)
		return
	}
	key := msg.Payload.Detail[i+len("\ndedupe_key: "):]
	rows, err := f.audit.ListForRunByCategory(context.Background(), runID, CategoryWatchActNotice)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range rows {
		var p watchActNoticePayload
		if err := json.Unmarshal(e.Payload, &p); err != nil || p.DedupeKey != key {
			t.Errorf("run %s %s row dedupe_key = %q, want the document's %q", runID, p.Phase, p.DedupeKey, key)
		}
	}
}

// noticePhases counts runID's watch_act_notice rows by phase.
func (f *watchTrafficE2E) noticePhases(runID uuid.UUID) map[string]int {
	f.t.Helper()
	rows, err := f.audit.ListForRunByCategory(context.Background(), runID, CategoryWatchActNotice)
	if err != nil {
		f.t.Fatal(err)
	}
	out := map[string]int{}
	for _, e := range rows {
		var p watchActNoticePayload
		if json.Unmarshal(e.Payload, &p) == nil {
			out[p.Phase]++
		}
	}
	return out
}

func (f *watchTrafficE2E) mqPromotePath(runID uuid.UUID) string {
	return "/v0/runs/" + runID.String() + "/merge-queue/promote"
}

func samePositions(a, b []uuid.UUID) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// E1 (C10, the issue's counterfactual): held [A, B, C], each holding a
// VERIFYING train candidate. Promoting C would invalidate B's in-flight pass
// (ADR-150 D4), so the watch is refused 403 watch_promotion_invalidates_pass
// with one refusal row; the committed order stays [A, B, C] and B's
// candidate stays verifying. Counterfactual: deleting the Invalidated branch
// of watchMergeQueueGuard commits C ahead of B and invalidates B's pass: RED.
func TestWatchTraffic_PromotionNeverCancelsInFlightPass(t *testing.T) {
	f := newWatchTrafficE2E(t, nil)
	bearer, _ := f.seat(watchseat.GrantPromotion)
	var trainID uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO merge_queue_trains (account_id, repo, base_ref) VALUES (NULL, $1, 'main') RETURNING id`,
		watchTrafficRepo).Scan(&trainID); err != nil {
		t.Fatalf("seed train: %v", err)
	}
	a, _ := f.entry("held", 30)
	b, _ := f.entry("held", 20)
	c, cRun := f.entry("held", 10)
	f.candidate(trainID, a, 1, "verifying")
	candB := f.candidate(trainID, b, 2, "verifying")
	f.candidate(trainID, c, 3, "verifying")

	w := f.post(context.Background(), f.mqPromotePath(cRun), bearer)
	if w.Code != http.StatusForbidden || f.code(w) != "watch_promotion_invalidates_pass" {
		t.Fatalf("watch promote of C = %d %s; want 403 watch_promotion_invalidates_pass", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "invalidated_run_ids") {
		t.Errorf("refusal %s names no invalidated_run_ids", w.Body.String())
	}
	if n := f.refusals("watch_promotion_invalidates_pass"); n != 1 {
		t.Fatalf("watch_action_refused rows = %d, want exactly one", n)
	}
	if got := f.heldOrder(); !samePositions(got, []uuid.UUID{a, b, c}) {
		t.Fatalf("committed held order = %v, want [A B C] unchanged", got)
	}
	if st := f.scalar(`SELECT state FROM merge_queue_candidates WHERE id = $1`, candB); st != "verifying" {
		t.Fatalf("B's candidate = %q, want verifying (the in-flight pass stands)", st)
	}
	if n := f.scalar(`SELECT count(*)::text FROM audit_entries WHERE category = $1`, CategoryMergeQueuePromoted); n != "0" {
		t.Fatalf("merge_queue_promoted rows = %s after a refused act, want 0", n)
	}
	if f.totalSends() != 0 {
		t.Fatal("a refused act sent a notice")
	}
}

// E2: [A live] then held [X, B, C]; a human first promotes B through the human route
// (its merge_queue_promoted row is actor_kind user), so the order is
// [B, X, C]. The watch promote of C would pass B: 403
// watch_promotion_past_human_promotion, nothing committed. Counterfactual:
// deleting the non-agent branch of watchPassedPromotionStands admits it.
func TestWatchTraffic_PastHumanPromotionRefused(t *testing.T) {
	f := newWatchTrafficE2E(t, nil)
	bearer, _ := f.seat(watchseat.GrantPromotion)
	// A live entry holds the line, so the pump the human promote triggers
	// admits nothing and B stays held.
	f.entry("live", 40)
	x, _ := f.entry("held", 30)
	b, bRun := f.entry("held", 20)
	c, cRun := f.entry("held", 10)

	req := httptest.NewRequest(http.MethodPost, f.mqPromotePath(bRun), strings.NewReader(`{"reason":"human expedite"}`))
	req.SetPathValue("run_id", bRun.String())
	req = req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, promoteOperator))
	hw := httptest.NewRecorder()
	f.srv.handleMergeQueuePromote(hw, req)
	if hw.Code != http.StatusOK || !strings.Contains(hw.Body.String(), `"promoted":true`) {
		t.Fatalf("human promote of B = %d %s", hw.Code, hw.Body.String())
	}
	if got := f.heldOrder(); !samePositions(got, []uuid.UUID{b, x, c}) {
		t.Fatalf("order after the human promote = %v, want [B X C]", got)
	}

	w := f.post(context.Background(), f.mqPromotePath(cRun), bearer)
	if w.Code != http.StatusForbidden || f.code(w) != "watch_promotion_past_human_promotion" || !strings.Contains(w.Body.String(), watchPromotionBasisNonAgent) {
		t.Fatalf("watch promote of C = %d %s; want 403 watch_promotion_past_human_promotion basis non_agent_promotion", w.Code, w.Body.String())
	}
	if got := f.heldOrder(); !samePositions(got, []uuid.UUID{b, x, c}) {
		t.Fatalf("committed order = %v, want [B X C] unchanged", got)
	}
	if f.refusals("watch_promotion_past_human_promotion") != 1 || f.totalSends() != 0 {
		t.Fatalf("refusal rows %d, sends %d; want one row and no notice", f.refusals("watch_promotion_past_human_promotion"), f.totalSends())
	}
}

// E3: a seat without the promotion grant is refused by the fence on both
// routes, 403 watch_grant_not_held, one row each, nothing written.
func TestWatchTraffic_SeatWithoutGrantRefused(t *testing.T) {
	f := newWatchTrafficE2E(t, nil)
	bearer, _ := f.seat(watchseat.GrantAllStop)
	_, cRun := f.entry("held", 10)
	_, ws := f.holderAndWaiters(2)
	for i, path := range []string{f.mqPromotePath(cRun), "/v0/stages/" + ws[1].ID.String() + "/concurrency/promote"} {
		w := f.post(context.Background(), path, bearer)
		if w.Code != http.StatusForbidden || f.code(w) != "watch_grant_not_held" {
			t.Fatalf("POST %s = %d %s; want 403 watch_grant_not_held", path, w.Code, w.Body.String())
		}
		if n := f.refusals("watch_grant_not_held"); n != i+1 {
			t.Fatalf("refusal rows = %d, want %d", n, i+1)
		}
	}
	if f.orderKey(ws[1].ID) != nil || f.entryOrderKeySet(cRun) {
		t.Fatal("a refused promote wrote an order key")
	}
}

func (f *watchTrafficE2E) entryOrderKeySet(runID uuid.UUID) bool {
	return f.scalar(`SELECT (order_key IS NOT NULL)::text FROM merge_candidate_queue_entries WHERE run_id = $1`, runID) == "true"
}

// E4 (C10, T3): a holder of ANOTHER repository holds local-implement:h1 and
// four fresh seat-repository waiters queue behind it; the watch promotes the
// last. 200; the act's notice_runs names the four runs and each run's chain
// carries claimed and sent watch_act_notice rows, with one run-anchored
// operator notice each. The host-scoped group's counts are withheld from the
// 200 body and the act row. The holder still holds and the promoted waiter
// is still queued (next admission only). Counterfactual: skipping
// startWatchActNoticeDelivery after commit leaves no notice rows (no sweep
// runs here): RED.
func TestWatchTraffic_StagePromoteNotifiesEveryRun(t *testing.T) {
	f := newWatchTrafficE2E(t, nil)
	bearer, seat := f.seat(watchseat.GrantPromotion)
	h := f.stage("other/holder-repo", run.StageTypeImplement)
	f.admitted(h, hostBody("h1"))
	ws := make([]*run.Stage, 4)
	for i := range ws {
		ws[i] = f.impl()
		f.queued(ws[i], hostBody("h1"))
	}
	last := ws[3]

	w := f.post(context.Background(), "/v0/stages/"+last.ID.String()+"/concurrency/promote", bearer)
	resp := decodePromote(t, w)
	if !resp.Promoted || resp.AuditSequence == nil || resp.Group != "local-implement:h1" {
		t.Fatalf("watch promote = %+v; want promoted with an audit sequence", resp)
	}
	if resp.Limit != 0 || resp.OldPosition != 0 || resp.NewPosition != 0 || len(resp.Holders) != 0 || strings.Contains(w.Body.String(), h.RunID.String()) {
		t.Fatalf("watch 200 body %s carries host-group counts or the other repository's holder; want them withheld", w.Body.String())
	}
	rows := f.promotedRows()
	if len(rows) != 1 || rows[0].actorSubject != seat.Subject() {
		t.Fatalf("promoted rows = %+v, want one watch act", rows)
	}
	act := rows[0].payload
	for _, k := range []string{"limit", "old_position", "new_position"} {
		if v, ok := act[k]; ok && v != float64(0) {
			t.Errorf("act row %s = %v, want withheld on a host-scoped group", k, v)
		}
	}
	if act["seat_id"] != seat.ID {
		t.Errorf("act seat_id = %v, want %s", act["seat_id"], seat.ID)
	}
	noticeRuns, _ := act["notice_runs"].([]any)
	want := map[string]bool{}
	for _, st := range ws {
		want[st.RunID.String()] = true
	}
	if len(noticeRuns) != 4 {
		t.Fatalf("notice_runs = %v, want the promoted run and the three passed runs", noticeRuns)
	}
	for _, id := range noticeRuns {
		if !want[id.(string)] {
			t.Errorf("notice_runs names %v, not one of the four waiters' runs", id)
		}
	}
	for _, st := range ws {
		if ph := f.noticePhases(st.RunID); ph["claimed"] != 1 || ph["sent"] != 1 {
			t.Errorf("run %s notice phases = %v, want one claimed and one sent", st.RunID, ph)
		}
		msgs := f.sends(st.RunID)
		if len(msgs) != 1 || msgs[0].RecipientRole != crewmessage.RoleOperator || msgs[0].Anchor.RunID != st.RunID.String() {
			t.Errorf("run %s notices = %+v, want one operator notice anchored on it", st.RunID, msgs)
			continue
		}
		// #6184 D67 9 PATH check: the claim row's dedupe_key is the key line
		// the (faked) send received.
		f.checkNoticeKey(t, st.RunID, msgs[0])
	}
	if len(f.sends(h.RunID)) != 0 {
		t.Error("the holder's run (not passed) was noticed")
	}
	if blk := f.blocks(h)["get"]; blk == nil || blk.Status != "holding" {
		t.Errorf("holder block = %+v, want still holding (never preempted)", blk)
	}
	if got := f.state(last.ID); got != run.StageStateAwaitingHostDispatch {
		t.Errorf("promoted stage = %s, want still awaiting_host_dispatch (next admission only)", got)
	}
}

// E4b (#6019 D45 item 2, T3): the end-to-end cross-repository negative. On
// local-implement:h1 (limit 1) a holder of this repository holds the slot,
// a waiter of ANOTHER repository queues, then this repository's waiter
// queues behind it. The watch promote of its own waiter would pass the
// foreign waiter: 403 watch_promotion_crosses_repository, the order key is
// unchanged, exactly one watch_action_refused row, and neither the response
// body nor that persisted row names the foreign stage, run or repository.
// Counterfactual: delete the cross-repository check in watchStageGuard ->
// the promote commits (200) and writes an order key: RED.
func TestWatchTraffic_CrossRepositoryPassRefused(t *testing.T) {
	f := newWatchTrafficE2E(t, nil)
	bearer, _ := f.seat(watchseat.GrantPromotion)
	const foreignRepo = "other/foreign-waiter-repo"
	f.admitted(f.impl(), hostBody("h1"))
	foreign := f.stage(foreignRepo, run.StageTypeImplement)
	f.queued(foreign, hostBody("h1"))
	own := f.impl()
	f.queued(own, hostBody("h1"))
	ownKey, foreignKey := f.orderKey(own.ID), f.orderKey(foreign.ID)

	w := f.post(context.Background(), "/v0/stages/"+own.ID.String()+"/concurrency/promote", bearer)
	if w.Code != http.StatusForbidden || f.code(w) != "watch_promotion_crosses_repository" {
		t.Fatalf("watch promote = %d %s; want 403 watch_promotion_crosses_repository", w.Code, w.Body.String())
	}
	if got := f.orderKey(own.ID); (got == nil) != (ownKey == nil) || (got != nil && !got.Equal(*ownKey)) {
		t.Errorf("own waiter order key = %v, want unchanged %v", got, ownKey)
	}
	if got := f.orderKey(foreign.ID); (got == nil) != (foreignKey == nil) || (got != nil && !got.Equal(*foreignKey)) {
		t.Errorf("foreign waiter order key = %v, want unchanged %v", got, foreignKey)
	}
	if n := f.scalar(`SELECT count(*)::text FROM audit_entries WHERE category = $1`, auditWatchActionRefused); n != "1" {
		t.Fatalf("watch_action_refused rows = %s, want exactly one", n)
	}
	row := f.scalar(`SELECT payload::text FROM audit_entries WHERE category = $1 AND payload->>'code' = 'watch_promotion_crosses_repository'`,
		auditWatchActionRefused)
	for _, secret := range []string{foreign.ID.String(), foreign.RunID.String(), foreignRepo} {
		if strings.Contains(w.Body.String(), secret) {
			t.Errorf("the refusal body %s names the foreign %q", w.Body.String(), secret)
		}
		if strings.Contains(row, secret) {
			t.Errorf("the persisted refusal row %s names the foreign %q", row, secret)
		}
	}
	if rows := f.promotedRows(); len(rows) != 0 {
		t.Errorf("stage_concurrency_promoted rows = %+v after a refused act, want none", rows)
	}
	if f.totalSends() != 0 {
		t.Error("a refused act sent a notice")
	}
}

// E5 (C10): [A live, B held, C held] with no candidates. The watch promote
// of C answers 200 new_position 1; A is still live and C still held. The
// existing never-preempt property, so it has no counterfactual.
func TestWatchTraffic_MergeQueueActNextAdmissionOnly(t *testing.T) {
	f := newWatchTrafficE2E(t, nil)
	bearer, _ := f.seat(watchseat.GrantPromotion)
	a, aRun := f.entry("live", 40)
	b, bRun := f.entry("held", 20)
	c, cRun := f.entry("held", 10)

	w := f.post(context.Background(), f.mqPromotePath(cRun), bearer)
	if w.Code != http.StatusOK {
		t.Fatalf("watch promote of C = %d %s", w.Code, w.Body.String())
	}
	var resp mergeQueuePromoteResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || !resp.Promoted || resp.NewPosition != 1 || resp.LiveRunID != aRun.String() {
		t.Fatalf("response = %s (%v); want promoted to 1 behind live A", w.Body.String(), err)
	}
	if st := f.scalar(`SELECT state FROM merge_candidate_queue_entries WHERE id = $1`, a); st != "live" {
		t.Fatalf("A = %s, want still live", st)
	}
	if got := f.heldOrder(); !samePositions(got, []uuid.UUID{c, b}) {
		t.Fatalf("held order = %v, want [C B] with C still held", got)
	}
	for _, id := range []uuid.UUID{cRun, bRun} {
		if len(f.sends(id)) != 1 {
			t.Errorf("run %s notices = %d, want one (promoted and passed runs)", id, len(f.sends(id)))
		}
	}
}

// T2 (approval condition T2): the promotion and the Guard's reads run on the
// seat's transaction, so one watch act holds ONE connection (within T2's
// bound of the seat connection plus the promote connection). On a MaxConns=3
// pool, two concurrent watch promotes
// and one non-watch promote of the same base all complete, none hitting
// its context deadline.
func TestWatchTraffic_SmallPoolConcurrentPromotes(t *testing.T) {
	cfg, err := pgxpool.ParseConfig(pgtest.NewURL(t))
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 3
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("open pool: %v", err)
	}
	t.Cleanup(pool.Close)
	f := newWatchTrafficE2E(t, pool)
	bearer, _ := f.seat(watchseat.GrantPromotion)
	var runs []uuid.UUID
	for i := 0; i < 4; i++ {
		_, r := f.entry("held", 50-i*10)
		runs = append(runs, r)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	results := make([]string, 3)
	for i, r := range runs[2:] {
		wg.Add(1)
		go func(i int, r uuid.UUID) {
			defer wg.Done()
			w := f.serve(ctx, f.mqPromotePath(r), bearer)
			results[i] = fmt.Sprintf("watch %d: %d %s", i, w.Code, w.Body.String())
		}(i, r)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		req := httptest.NewRequest(http.MethodPost, f.mqPromotePath(runs[1]), strings.NewReader(`{"reason":"human"}`)).WithContext(ctx)
		req.SetPathValue("run_id", runs[1].String())
		req = req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, promoteOperator))
		w := httptest.NewRecorder()
		f.srv.handleMergeQueuePromote(w, req)
		results[2] = fmt.Sprintf("human: %d %s", w.Code, w.Body.String())
	}()
	wg.Wait()
	f.srv.bgWatchActNotices.Wait() // drained once, after every handler returned
	if ctx.Err() != nil {
		t.Fatalf("a promote hit the context deadline: %v (%v)", ctx.Err(), results)
	}
	for _, r := range results {
		// A watch promote may be refused past the human's promotion (the
		// guardrail); every call must complete with an answer, never a 5xx.
		if !strings.Contains(r, " 200 ") && !strings.Contains(r, "watch_promotion_past_human_promotion") {
			t.Errorf("promote did not complete cleanly: %s", r)
		}
	}
}

// smallWatchPool opens a pgtest pool capped at conns connections.
func smallWatchPool(t *testing.T, conns int32) *pgxpool.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(pgtest.NewURL(t))
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = conns
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("open pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// watchSeatTxBarrier installs watchPromotionInSeatTx so each of n watch
// promotes, before its store promote, waits INSIDE its seat transaction
// (holding that connection) until all n hold one. It never releases
// silently: if fewer than n arrive within 5s, or a request context ends
// first, the test FAILS naming how many arrived (the pool was never
// saturated). The returned channel closes when all n arrived. Restored on
// cleanup.
func watchSeatTxBarrier(t *testing.T, n int) <-chan struct{} {
	t.Helper()
	var mu sync.Mutex
	arrived := 0
	all := make(chan struct{})
	count := func() int { mu.Lock(); defer mu.Unlock(); return arrived }
	prev := watchPromotionInSeatTx
	watchPromotionInSeatTx = func(ctx context.Context, promoted bool) error {
		if promoted {
			return nil
		}
		mu.Lock()
		arrived++
		if arrived == n {
			close(all)
		}
		mu.Unlock()
		select {
		case <-all:
		case <-time.After(5 * time.Second):
			t.Errorf("seat-transaction barrier timed out: %d of %d watch promotes arrived; the pool was never saturated", count(), n)
		case <-ctx.Done():
			t.Errorf("seat-transaction barrier: a request context ended with %d of %d watch promotes arrived: %v", count(), n, ctx.Err())
		}
		return nil
	}
	t.Cleanup(func() { watchPromotionInSeatTx = prev })
	return all
}

// serveAll sends every path concurrently as the watch bearer under ctx and
// returns once all answered, WITHOUT draining the detached notice delivery
// (the caller drains once).
func (f *watchTrafficE2E) serveAll(ctx context.Context, paths []string, bearer string) []*httptest.ResponseRecorder {
	out := make([]*httptest.ResponseRecorder, len(paths))
	var wg sync.WaitGroup
	for i, path := range paths {
		wg.Add(1)
		go func(i int, path string) {
			defer wg.Done()
			out[i] = f.serve(ctx, path, bearer)
		}(i, path)
	}
	wg.Wait()
	return out
}

// #6019 review 10b3530e / 33b3171f / c2c8e0e7 (approval condition T2): a
// COMPLETE watch promote (bearer auth, the seat's WithLiveSeat transaction,
// the store promote with its in-transaction Guard, the act row, notice
// delivery) holds ONE pooled connection and never waits for a second while
// holding it. On a MaxConns=3 pool, three concurrent watch promotes each
// park inside their seat transaction until all three hold one (every pooled
// connection is then a seat transaction; the barrier FAILS the test if they
// never all arrive), and one concurrent NON-watch (human operator) promote
// of the same base starts the moment they do. Every call completes before
// the deadline with an answer, never a 5xx, and at least one watch promote
// answers 200. Counterfactual: drop the PromoteRequest.Tx handoff (the store
// begins its own transaction on the pool) -> each seat transaction waits for
// a connection none can release and the deadline expires: RED. One subtest
// per store.
func TestWatchTraffic_SaturatedPoolWatchPromotesProgress(t *testing.T) {
	const conns = 3
	check := func(t *testing.T, f *watchTrafficE2E, paths []string, bearer string, human func(ctx context.Context) *httptest.ResponseRecorder) {
		t.Helper()
		saturated := watchSeatTxBarrier(t, len(paths))
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		var hw *httptest.ResponseRecorder
		humanDone := make(chan struct{})
		go func() {
			defer close(humanDone)
			select {
			case <-saturated:
				hw = human(ctx)
			case <-ctx.Done():
			}
		}()
		results := f.serveAll(ctx, paths, bearer)
		<-humanDone
		f.srv.bgWatchActNotices.Wait() // drained once, after every handler returned
		if ctx.Err() != nil {
			t.Fatalf("a promote hit the context deadline on a saturated pool: %v", ctx.Err())
		}
		ok := 0
		for i, w := range results {
			// A later watch promote may be refused past an earlier act or the
			// human's promotion (a guardrail answer); every call must
			// complete, never a 5xx.
			if w.Code == http.StatusOK {
				ok++
			} else if f.code(w) != "watch_promotion_past_human_promotion" {
				t.Errorf("watch promote %d = %d %s", i, w.Code, w.Body.String())
			}
		}
		if ok == 0 {
			t.Errorf("no watch promote answered 200 on the saturated pool")
		}
		if hw == nil {
			t.Fatal("the concurrent human promote never ran")
		}
		if hw.Code >= http.StatusInternalServerError {
			t.Errorf("concurrent human promote = %d %s, want a non-5xx answer", hw.Code, hw.Body.String())
		}
	}
	t.Run("merge queue", func(t *testing.T) {
		f := newWatchTrafficE2E(t, smallWatchPool(t, conns))
		bearer, _ := f.seat(watchseat.GrantPromotion)
		var paths []string
		var humanRun uuid.UUID
		for i := 0; i < conns+2; i++ {
			_, r := f.entry("held", 60-i*10)
			switch {
			case i == conns+1:
				humanRun = r
			case i > 0:
				paths = append(paths, f.mqPromotePath(r))
			}
		}
		check(t, f, paths, bearer, func(ctx context.Context) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodPost, f.mqPromotePath(humanRun), strings.NewReader(`{"reason":"human expedite"}`)).WithContext(ctx)
			req.SetPathValue("run_id", humanRun.String())
			req = req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, promoteOperator))
			w := httptest.NewRecorder()
			f.srv.handleMergeQueuePromote(w, req)
			return w
		})
	})
	t.Run("stage", func(t *testing.T) {
		f := newWatchTrafficE2E(t, smallWatchPool(t, conns))
		bearer, _ := f.seat(watchseat.GrantPromotion)
		f.admitted(f.stage("other/holder-repo", run.StageTypeImplement), hostBody("h1"))
		var paths []string
		var humanStage uuid.UUID
		for i := 0; i < conns+2; i++ {
			st := f.impl()
			f.queued(st, hostBody("h1"))
			switch {
			case i == conns+1:
				humanStage = st.ID
			case i > 0:
				paths = append(paths, "/v0/stages/"+st.ID.String()+"/concurrency/promote")
			}
		}
		check(t, f, paths, bearer, func(ctx context.Context) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodPost, "/v0/stages/"+humanStage.String()+"/concurrency/promote",
				strings.NewReader(promoteBody("human expedite"))).WithContext(ctx)
			req.SetPathValue("stage_id", humanStage.String())
			req = req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, promoteOperator))
			w := httptest.NewRecorder()
			f.srv.handlePromoteQueuedStage(w, req)
			return w
		})
	})
}

// #6019 review b6d1b94c: the promotion commits WITH the seat transaction. A
// seat transaction that fails after the store's Promote returned (the
// watchPromotionInSeatTx hook stands in for a failed seat COMMIT or a
// dropped seat connection) leaves nothing committed: no order key, no act
// row, no notice, so the 500 "rolled back; the order is unchanged" answer is
// true. Counterfactual: drop the PromoteRequest.Tx handoff -> the promote
// commits on its own connection before the seat transaction fails, and the
// order key and the act row persist: RED. One subtest per store.
func TestWatchTraffic_SeatTxFailureRollsBackPromotion(t *testing.T) {
	failAfterPromote := func(t *testing.T) {
		prev := watchPromotionInSeatTx
		watchPromotionInSeatTx = func(_ context.Context, promoted bool) error {
			if promoted {
				return errors.New("the seat transaction fails after the promote")
			}
			return nil
		}
		t.Cleanup(func() { watchPromotionInSeatTx = prev })
	}
	t.Run("merge queue", func(t *testing.T) {
		f := newWatchTrafficE2E(t, nil)
		bearer, _ := f.seat(watchseat.GrantPromotion)
		a, _ := f.entry("held", 30)
		b, bRun := f.entry("held", 20)
		failAfterPromote(t)
		w := f.post(context.Background(), f.mqPromotePath(bRun), bearer)
		if w.Code != http.StatusInternalServerError || f.code(w) != mqPromoteCodeFailed {
			t.Fatalf("watch promote = %d %s, want 500 %s", w.Code, w.Body.String(), mqPromoteCodeFailed)
		}
		if f.entryOrderKeySet(bRun) {
			t.Error("the order key committed although the seat transaction rolled back")
		}
		if got := f.heldOrder(); !samePositions(got, []uuid.UUID{a, b}) {
			t.Errorf("held order = %v, want unchanged [A B]", got)
		}
		if n := f.scalar(`SELECT count(*)::text FROM audit_entries WHERE category = $1`, CategoryMergeQueuePromoted); n != "0" {
			t.Errorf("merge_queue_promoted rows = %s, want 0", n)
		}
		if n := f.totalSends(); n != 0 {
			t.Errorf("notices sent = %d, want 0", n)
		}
	})
	t.Run("stage", func(t *testing.T) {
		f := newWatchTrafficE2E(t, nil)
		bearer, _ := f.seat(watchseat.GrantPromotion)
		f.admitted(f.stage("other/holder-repo", run.StageTypeImplement), hostBody("h1"))
		first, last := f.impl(), f.impl()
		f.queued(first, hostBody("h1"))
		f.queued(last, hostBody("h1"))
		failAfterPromote(t)
		w := f.post(context.Background(), "/v0/stages/"+last.ID.String()+"/concurrency/promote", bearer)
		if w.Code != http.StatusInternalServerError || f.code(w) != promoteCodeFailed {
			t.Fatalf("watch promote = %d %s, want 500 %s", w.Code, w.Body.String(), promoteCodeFailed)
		}
		if n := f.scalar(`SELECT count(*)::text FROM stage_concurrency_slots WHERE stage_id = $1 AND order_key IS NOT NULL`, last.ID); n != "0" {
			t.Errorf("keyed slot rows = %s, want 0 (the order key rolled back)", n)
		}
		if rows := f.promotedRows(); len(rows) != 0 {
			t.Errorf("stage_concurrency_promoted rows = %+v, want none", rows)
		}
		if n := f.totalSends(); n != 0 {
			t.Errorf("notices sent = %d, want 0", n)
		}
	})
}
