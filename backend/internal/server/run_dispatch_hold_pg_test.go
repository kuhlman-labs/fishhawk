package server

// Postgres tests for the episode-bound dispatch hold (#4762): the guarded
// appends cross the handler / resolver -> audit.GuardedChainAppender ->
// Postgres run-row lock boundary the in-memory fakes only model.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

type untilMergedPG struct {
	pool *pgxpool.Pool
	ar   audit.Repository
	rr   run.Repository
}

func newUntilMergedPG(t *testing.T) *untilMergedPG {
	t.Helper()
	pool := pgtest.NewPool(t)
	return &untilMergedPG{pool: pool, ar: audit.NewPostgresRepository(pool), rr: run.NewPostgresRepository(pool)}
}

func (f *untilMergedPG) seedRun(t *testing.T) *run.Run {
	t.Helper()
	ctx := context.Background()
	id := uuid.New()
	if _, err := f.pool.Exec(ctx, `INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind)
		VALUES ($1, 'kuhlman-labs/fishhawk', 'feature_change', 'sha', 'cli', 'running', 'local')`, id); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	r, err := f.rr.GetRun(ctx, id)
	if err != nil {
		t.Fatalf("read seeded run: %v", err)
	}
	return r
}

func (f *untilMergedPG) seedRow(t *testing.T, runID uuid.UUID, category string, payload any) int64 {
	t.Helper()
	raw, _ := json.Marshal(payload)
	e, err := f.ar.AppendChained(context.Background(), audit.ChainAppendParams{
		RunID: runID, Timestamp: time.Now().UTC(), Category: category, Payload: raw,
	})
	if err != nil {
		t.Fatalf("seed %s: %v", category, err)
	}
	return e.Sequence
}

func (f *untilMergedPG) count(t *testing.T, runID uuid.UUID, category string) int {
	t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM audit_entries WHERE run_id = $1 AND category = $2`, runID, category).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", category, err)
	}
	return n
}

// untilMergedHookedRepo forwards the real repository's guarded append, firing
// a one-shot hook BEFORE delegating (so before the lock and the guard).
type untilMergedHookedRepo struct {
	audit.Repository
	once sync.Once
	hook func()
}

func (h *untilMergedHookedRepo) AppendChainedGuarded(ctx context.Context, p audit.ChainAppendParams, guard audit.AppendGuard) (*audit.Entry, error) {
	if h.hook != nil {
		h.once.Do(h.hook)
	}
	return h.Repository.(audit.GuardedChainAppender).AppendChainedGuarded(ctx, p, guard)
}

// TestRunDispatchHoldPG_ConcurrentAutoClearOneRow (P1): 8 concurrent
// write-capable evaluations of one satisfied episode commit exactly one
// cleared row through the real AppendChainedGuarded.
func TestRunDispatchHoldPG_ConcurrentAutoClearOneRow(t *testing.T) {
	f := newUntilMergedPG(t)
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: f.rr, AuditRepo: f.ar})
	held := f.seedRun(t)
	target := f.seedRun(t)
	f.seedRow(t, held.ID, CategoryRunDispatchHoldSet, runDispatchHoldAuditPayload{Action: "set", Reason: "wait",
		UntilMerged: []untilMergedTarget{{Ref: target.ID.String(), RunID: target.ID.String()}}})
	f.seedRow(t, target.ID, CategoryPRMerged, map[string]any{"merged": true})
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if hold, err := s.resolveRunDispatchHold(context.Background(), held); err != nil || hold != nil {
				t.Errorf("resolve = %+v (%v); want released", hold, err)
			}
		}()
	}
	wg.Wait()
	if n := f.count(t, held.ID, CategoryRunDispatchHoldCleared); n != 1 {
		t.Fatalf("cleared rows = %d, want exactly 1", n)
	}
}

// TestRunDispatchHoldPG_ManualClearRacingReSetLeavesReSetHeld (P2): the E1
// race against the real run-row lock. The clear observes S1; before its
// guarded append a racer commits a clear of S1 and a new set S2. The clear
// answers changed:false naming S2, and S2 stays held.
func TestRunDispatchHoldPG_ManualClearRacingReSetLeavesReSetHeld(t *testing.T) {
	f := newUntilMergedPG(t)
	held := f.seedRun(t)
	s1 := f.seedRow(t, held.ID, CategoryRunDispatchHoldSet, runDispatchHoldAuditPayload{Action: "set", Reason: "S1"})
	var s2 int64
	hooked := &untilMergedHookedRepo{Repository: f.ar}
	hooked.hook = func() {
		f.seedRow(t, held.ID, CategoryRunDispatchHoldCleared, runDispatchHoldAuditPayload{Action: "clear", Reason: "racer", ClearsSetSequence: s1})
		s2 = f.seedRow(t, held.ID, CategoryRunDispatchHoldSet, runDispatchHoldAuditPayload{Action: "set", Reason: "S2"})
	}
	s := New(Config{Addr: "127.0.0.1:0", RunRepo: f.rr, AuditRepo: hooked})
	req := httptest.NewRequest(http.MethodPost, "/v0/runs/"+held.ID.String()+"/dispatch-hold", strings.NewReader(`{"action":"clear","reason":"release S1"}`))
	req.SetPathValue("run_id", held.ID.String())
	req = holdOperator(req)
	w := httptest.NewRecorder()
	s.handleRunDispatchHold(w, req)
	var resp runDispatchHoldResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || w.Code != http.StatusOK || resp.Changed ||
		resp.DispatchHold == nil || resp.DispatchHold.AuditSequence != s2 {
		t.Fatalf("racing clear = %d %s; want changed:false naming S2 (seq %d)", w.Code, w.Body.String(), s2)
	}
	if hold, err := s.resolveRunDispatchHold(context.Background(), held); err != nil || hold == nil || hold.AuditSequence != s2 {
		t.Fatalf("after the race hold = %+v (%v); want S2 held", hold, err)
	}
	if n := f.count(t, held.ID, CategoryRunDispatchHoldCleared); n != 1 {
		t.Fatalf("cleared rows = %d, want only the racer's", n)
	}
}
