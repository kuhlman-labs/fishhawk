package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// Watch events end to end over real Postgres (ADR-151 D3, #5716): the real
// audit chain writers, migration 0124's xact_id default, the feed SQL, the
// handler and the JSON body. A "restart" is a fresh server.New on the same
// pool.

const wevPGRepo = "acme/watch-events"

type wevPG struct {
	t     *testing.T
	pool  *pgxpool.Pool
	cfg   Config
	audit audit.Repository
}

func newWevPG(t *testing.T) *wevPG {
	t.Helper()
	pool := pgtest.NewPool(t)
	f := &wevPG{t: t, pool: pool, audit: audit.NewPostgresRepository(pool)}
	f.cfg = Config{Addr: "127.0.0.1:0", RunRepo: run.NewPostgresRepository(pool), AuditRepo: f.audit,
		CampaignRepo: campaign.NewPostgresRepository(pool), AuditFeed: audit.NewRepositoryFeedReader(pool)}
	return f
}

func (f *wevPG) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), sql, args...); err != nil {
		f.t.Fatalf("exec %q: %v", sql, err)
	}
}

func (f *wevPG) account() uuid.UUID {
	id := uuid.New()
	f.exec(`INSERT INTO accounts (id, account_key) VALUES ($1, $2)`, id, "wev-"+id.String()[:8])
	return id
}

func (f *wevPG) insertRun(repo string, acct uuid.UUID) uuid.UUID {
	id := uuid.New()
	f.exec(`INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, account_id)
		VALUES ($1, $2, 'feature_change', 'sha', 'cli', 'pending', $3)`, id, repo, acct)
	return id
}

func (f *wevPG) insertCampaign(repo string, acct uuid.UUID) uuid.UUID {
	id := uuid.New()
	f.exec(`INSERT INTO campaigns (id, repo, epic_ref, state, account_id) VALUES ($1, $2, 'issue:1', 'running', $3)`, id, repo, acct)
	return id
}

func (f *wevPG) appendRun(runID uuid.UUID, cat string) uuid.UUID {
	f.t.Helper()
	e, err := f.audit.AppendChained(context.Background(), audit.ChainAppendParams{
		RunID: runID, Timestamp: time.Now().UTC(), Category: cat, Payload: json.RawMessage(`{"action":"set","reason":"held"}`)})
	if err != nil {
		f.t.Fatalf("AppendChained: %v", err)
	}
	return e.ID
}

func (f *wevPG) appendCampaign(campID, acct uuid.UUID, cat string) uuid.UUID {
	f.t.Helper()
	payload, _ := json.Marshal(map[string]any{"campaign_id": campID.String(), "from": "running", "to": "paused"})
	e, err := f.audit.AppendGlobalChained(context.Background(), audit.GlobalChainAppendParams{
		Timestamp: time.Now().UTC(), Category: cat, Payload: payload, AccountID: &acct})
	if err != nil {
		f.t.Fatalf("AppendGlobalChained: %v", err)
	}
	return e.ID
}

func (f *wevPG) get(s *Server, acct uuid.UUID, cursor string) (int, watchEventsResponse, string) {
	f.t.Helper()
	q := url.Values{}
	if cursor != "" {
		q.Set("cursor", cursor)
	}
	req := httptest.NewRequest(http.MethodGet, "/v0/repos/"+wevPGRepo+"/watch-events?"+q.Encode(), nil)
	req.SetPathValue("owner", "acme")
	req.SetPathValue("name", "watch-events")
	w := httptest.NewRecorder()
	s.handleGetWatchEvents(w, withIdentity(req, wstIdentity(acct.String())))
	var resp watchEventsResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	return w.Code, resp, w.Body.String()
}

// pollFor re-reads the SAME cursor until the delivered entry ids include
// every want id (the horizon has passed the appended rows) or 10 s pass
// (E10(a)); a concurrent transaction elsewhere on the cluster only delays it.
func (f *wevPG) pollFor(s *Server, acct uuid.UUID, cursor string, want ...uuid.UUID) watchEventsResponse {
	f.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		code, resp, body := f.get(s, acct, cursor)
		if code != http.StatusOK {
			f.t.Fatalf("watch events = %d %s", code, body)
		}
		got := map[string]bool{}
		for _, e := range resp.Events {
			got[e.EntryID] = true
		}
		all := true
		for _, id := range want {
			all = all && got[id.String()]
		}
		if all || time.Now().After(deadline) {
			return resp
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// xactOf reads an audit row's writing transaction id.
func (f *wevPG) xactOf(id uuid.UUID) uint64 {
	f.t.Helper()
	var raw string
	if err := f.pool.QueryRow(context.Background(), `SELECT xact_id::text FROM audit_entries WHERE id = $1`, id).Scan(&raw); err != nil {
		f.t.Fatalf("read xact_id of %s: %v", id, err)
	}
	x, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		f.t.Fatalf("xact_id %q: %v", raw, err)
	}
	return x
}

// TestWatchEventsPG_RestartResumesWithNoGap: a session stores its cursor, rows
// are appended (in-repository run and campaign rows, plus a foreign-repository
// and a foreign-account row), and a fresh server reading with the stored
// cursor returns the post-cursor in-repository rows in order and never the
// foreign or unlisted ones. The pre-session row is tolerated only as the
// documented at-least-once start overlap (audit README, "Start"): the
// test cluster is shared across test binaries, so another binary's open
// writing transaction can hold the init horizon at or below that row's
// transaction. It must be absent when its transaction is below the init
// cursor's position (as TestRepositoryFeed_ZeroAfterStartsAtHorizon).
func TestWatchEventsPG_RestartResumesWithNoGap(t *testing.T) {
	f := newWevPG(t)
	acctA, acctB := f.account(), f.account()
	runA := f.insertRun(wevPGRepo, acctA)
	runForeignRepo := f.insertRun("acme/other", acctA)
	runForeignAcct := f.insertRun(wevPGRepo, acctB)
	campA := f.insertCampaign(wevPGRepo, acctA)

	before := f.appendRun(runA, "run_dispatch_hold_set") // before the session: never delivered
	code, init, body := f.get(New(f.cfg), acctA, "")
	if code != http.StatusOK || !init.Initialized || init.NextCursor == "" {
		t.Fatalf("init = %d %s", code, body)
	}

	inRun := f.appendRun(runA, "run_dispatch_hold_set")
	foreignRepo := f.appendRun(runForeignRepo, "run_dispatch_hold_set")
	foreignAcct := f.appendRun(runForeignAcct, "run_dispatch_hold_set")
	inCamp := f.appendCampaign(campA, acctA, "campaign_advanced")
	unlisted := f.appendRun(runA, "plan_approved") // not a watch category

	initPos, _, reason := decodeWatchCursor(init.NextCursor, wevPGRepo)
	if reason != "" {
		t.Fatalf("init cursor %q: %s", init.NextCursor, reason)
	}
	beforeXact := f.xactOf(before)

	restarted := New(f.cfg)
	resp := f.pollFor(restarted, acctA, init.NextCursor, inRun, inCamp)
	var rest []watchEvent
	for _, ev := range resp.Events {
		switch ev.EntryID {
		case before.String():
			if beforeXact < initPos.Xact {
				t.Fatalf("the pre-session row %s (xact %d) below the init horizon %d was delivered", before, beforeXact, initPos.Xact)
			}
			continue // the documented start overlap
		case foreignRepo.String(), foreignAcct.String(), unlisted.String():
			t.Fatalf("restart read delivered %s (foreign repo %s, foreign account %s, unlisted %s)",
				ev.EntryID, foreignRepo, foreignAcct, unlisted)
		}
		rest = append(rest, ev)
	}
	if len(rest) != 2 || rest[0].EntryID != inRun.String() || rest[1].EntryID != inCamp.String() {
		t.Fatalf("restart read = %v, want %s then %s (before %s)", wevEntryIDs(resp), inRun, inCamp, before)
	}
	if rest[0].Kind != watchKindHoldSet || rest[0].RunID != runA.String() ||
		rest[1].Kind != watchKindCampaignItemState || rest[1].CampaignID != campA.String() {
		t.Fatalf("events = %+v", rest)
	}
	// Re-reading from the returned cursor does not re-deliver them (single
	// shot: a negative assertion).
	if _, again, _ := f.get(restarted, acctA, resp.NextCursor); len(again.Events) != 0 {
		t.Fatalf("re-read from next_cursor = %v, want none", wevEntryIDs(again))
	}
}

// TestWatchEventsPG_CursorAheadRefused (E8): a cursor whose transaction is
// beyond the cluster's next xid answers 400 watch_events_cursor_ahead.
func TestWatchEventsPG_CursorAheadRefused(t *testing.T) {
	f := newWevPG(t)
	acct := f.account()
	ahead := encodeWatchCursor(wevPGRepo, audit.FeedPosition{Xact: 1 << 60, Seq: 1}, "")
	code, _, body := f.get(New(f.cfg), acct, ahead)
	if code != http.StatusBadRequest || !jsonHasCode(body, "watch_events_cursor_ahead") {
		t.Fatalf("ahead cursor = %d %s, want 400 watch_events_cursor_ahead", code, body)
	}
}

func jsonHasCode(body, code string) bool {
	var m struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	return json.Unmarshal([]byte(body), &m) == nil && m.Error.Code == code
}
