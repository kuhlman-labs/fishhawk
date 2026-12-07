package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concurrency"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// The cross-layer tests for local stage concurrency groups (#3964 /
// ADR-087): the REAL host-dispatch handler over a pgtest Postgres run
// repository, audit repository and the Postgres concurrency store. Every
// verdict is read back from committed state (stage rows, slot rows, audit
// rows), never from the response alone. Time fixtures are set by SQL against
// the database clock, and every dispatched_at backdate moves the slot row's
// held_dispatched_at with it so the holder stays the SAME attempt the row
// admitted (approval condition 5).

type scPG struct {
	t     *testing.T
	pool  *pgxpool.Pool
	repo  run.Repository
	audit audit.Repository
	srv   *Server
}

func newSCPG(t *testing.T, store func(*pgxpool.Pool) concurrency.Store) *scPG {
	t.Helper()
	return newSCPGWith(t, store, nil)
}

// newSCPGWith is newSCPG with the server Config passed through mut before
// New (nil: unchanged), e.g. to set Config.DefaultHostCapacity or wire a
// heartbeat repository over f.pool.
func newSCPGWith(t *testing.T, store func(*pgxpool.Pool) concurrency.Store, mut func(cfg *Config, pool *pgxpool.Pool)) *scPG {
	t.Helper()
	pool := pgtest.NewPool(t)
	f := &scPG{t: t, pool: pool, repo: run.NewPostgresRepository(pool), audit: audit.NewPostgresRepository(pool)}
	cfg := Config{Addr: "127.0.0.1:0", RunRepo: f.repo, AuditRepo: f.audit}
	if store != nil {
		cfg.Concurrency = store(pool)
	}
	if mut != nil {
		mut(&cfg, pool)
	}
	f.srv = New(cfg)
	return f
}

// withDefaultHostCapacity sets fishhawkd's --default-host-capacity (ADR-094
// A5 rung (b)) on a newSCPGWith fixture.
func withDefaultHostCapacity(n int) func(*Config, *pgxpool.Pool) {
	return func(cfg *Config, _ *pgxpool.Pool) { cfg.DefaultHostCapacity = n }
}

func pgStore(pool *pgxpool.Pool) concurrency.Store { return concurrency.NewPostgresStore(pool) }

// stage creates a run for repo with one agent stage of typ parked at
// awaiting_host_dispatch.
func (f *scPG) stage(repo string, typ run.StageType) *run.Stage {
	f.t.Helper()
	ctx := context.Background()
	r, err := f.repo.CreateRun(ctx, run.CreateRunParams{
		Repo: repo, WorkflowID: "wf", WorkflowSHA: "deadbeef", TriggerSource: run.TriggerCLI,
	})
	if err != nil {
		f.t.Fatalf("create run: %v", err)
	}
	st, err := f.repo.CreateStage(ctx, run.CreateStageParams{
		RunID: r.ID, Sequence: 1, Type: typ, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code",
	})
	if err != nil {
		f.t.Fatalf("create stage: %v", err)
	}
	st, err = f.repo.TransitionStage(ctx, st.ID, run.StageStateAwaitingHostDispatch, nil)
	if err != nil {
		f.t.Fatalf("park stage: %v", err)
	}
	return st
}

func (f *scPG) impl() *run.Stage { return f.stage("kuhlman-labs/fishhawk", run.StageTypeImplement) }

func (f *scPG) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), sql, args...); err != nil {
		f.t.Fatalf("exec %q: %v", sql, err)
	}
}

func (f *scPG) setSpec(st *run.Stage, doc string) {
	f.t.Helper()
	f.exec(`UPDATE runs SET workflow_spec = $1 WHERE id = $2`, []byte(doc), st.RunID)
}

func (f *scPG) state(id uuid.UUID) run.StageState {
	f.t.Helper()
	st, err := f.repo.GetStage(context.Background(), id)
	if err != nil {
		f.t.Fatalf("get stage: %v", err)
	}
	return st.State
}

func (f *scPG) to(id uuid.UUID, states ...run.StageState) {
	f.t.Helper()
	for _, s := range states {
		var c *run.StageCompletion
		if s == run.StageStateFailed {
			cat, reason := run.FailureC, "runner died"
			c = &run.StageCompletion{FailureCategory: &cat, FailureReason: &reason}
		}
		if _, err := f.repo.TransitionStage(context.Background(), id, s, c); err != nil {
			f.t.Fatalf("transition %s -> %s: %v", id, s, err)
		}
	}
}

type scSlotRow struct {
	state      string
	enqueuedAt time.Time
	acquiredAt *time.Time
}

func (f *scPG) slot(id uuid.UUID) (scSlotRow, bool) {
	f.t.Helper()
	var r scSlotRow
	err := f.pool.QueryRow(context.Background(),
		`SELECT state, enqueued_at, acquired_at FROM stage_concurrency_slots WHERE stage_id = $1`, id).
		Scan(&r.state, &r.enqueuedAt, &r.acquiredAt)
	if err != nil {
		return scSlotRow{}, false
	}
	return r, true
}

// backdateHolder moves a holder's dispatched_at back AND keeps the slot row's
// held_dispatched_at on the same attempt (approval condition 5).
func (f *scPG) backdateHolder(id uuid.UUID, ago string) {
	f.t.Helper()
	f.exec(`UPDATE stages SET dispatched_at = now() - $2::interval WHERE id = $1`, id, ago)
	f.exec(`UPDATE stage_concurrency_slots s SET held_dispatched_at = st.dispatched_at FROM stages st WHERE st.id = s.stage_id AND s.stage_id = $1`, id)
}

// mark POSTs the host-dispatch marker as an operator write:runs token with
// the given raw body ("" = no body).
func (f *scPG) mark(st *run.Stage, body string) *httptest.ResponseRecorder {
	f.t.Helper()
	var req *http.Request
	target := "/v0/runs/" + st.RunID.String() + "/stages/" + st.ID.String() + "/host-dispatch"
	if body == "" {
		req = httptest.NewRequest(http.MethodPost, target, nil)
	} else {
		req = httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
	}
	req.SetPathValue("run_id", st.RunID.String())
	req.SetPathValue("stage_id", st.ID.String())
	w := httptest.NewRecorder()
	f.srv.handleHostDispatchStage(w, withHostDispatchOperator(req))
	return w
}

func hostBody(h string) string { return `{"host":"` + h + `"}` }

// admitted asserts a 200 transitioned:true grouped admission.
func (f *scPG) admitted(st *run.Stage, body string) hostDispatchResponse {
	f.t.Helper()
	w := f.mark(st, body)
	if w.Code != http.StatusOK {
		f.t.Fatalf("marker %s = %d, want 200:\n%s", st.ID, w.Code, w.Body.String())
	}
	resp := decodeHostDispatch(f.t, w)
	if !resp.Transitioned || resp.StageState != string(run.StageStateDispatched) {
		f.t.Fatalf("marker %s = %+v, want transitioned:true dispatched", st.ID, resp)
	}
	if got := f.state(st.ID); got != run.StageStateDispatched {
		f.t.Fatalf("stage %s reads %s after admission, want dispatched", st.ID, got)
	}
	return resp
}

type queuedDetails struct {
	StageID             string              `json:"stage_id"`
	Group               string              `json:"group"`
	Limit               int                 `json:"limit"`
	Position            int                 `json:"position"`
	Holders             []concurrencyHolder `json:"holders"`
	EnqueuedAt          time.Time           `json:"enqueued_at"`
	Contended           bool                `json:"contended"`
	QueueTTLSeconds     int                 `json:"queue_ttl_seconds"`
	PollIntervalSeconds int                 `json:"poll_interval_seconds"`
}

// queued asserts a 409 concurrency_slot_queued with the stage READ BACK still
// awaiting_host_dispatch, and returns the decoded details + raw body.
func (f *scPG) queued(st *run.Stage, body string) (queuedDetails, string, string) {
	f.t.Helper()
	w := f.mark(st, body)
	if w.Code != http.StatusConflict {
		f.t.Fatalf("marker %s = %d, want 409:\n%s", st.ID, w.Code, w.Body.String())
	}
	var env struct {
		Error struct {
			Code    string          `json:"code"`
			Message string          `json:"message"`
			Details json.RawMessage `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		f.t.Fatalf("decode 409: %v", err)
	}
	if env.Error.Code != "concurrency_slot_queued" {
		f.t.Fatalf("409 code = %q, want concurrency_slot_queued:\n%s", env.Error.Code, w.Body.String())
	}
	if got := w.Header().Get("Retry-After"); got != "5" {
		f.t.Errorf("Retry-After = %q, want 5", got)
	}
	var d queuedDetails
	if err := json.Unmarshal(env.Error.Details, &d); err != nil {
		f.t.Fatalf("decode details: %v", err)
	}
	if got := f.state(st.ID); got != run.StageStateAwaitingHostDispatch {
		f.t.Fatalf("queued stage %s reads %s, want awaiting_host_dispatch (untouched)", st.ID, got)
	}
	return d, env.Error.Message, string(env.Error.Details)
}

func holderIDs(hs []concurrencyHolder) []uuid.UUID {
	out := make([]uuid.UUID, 0, len(hs))
	for _, h := range hs {
		out = append(out, h.StageID)
	}
	return out
}

func sameStageIDs(got []uuid.UUID, want ...uuid.UUID) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// TestHostDispatch_SecondLocalImplementQueued is the issue's core
// counterfactual: a second local implement on the same host is QUEUED (409,
// stage untouched) behind the first, not admitted.
func TestHostDispatch_SecondLocalImplementQueued(t *testing.T) {
	f := newSCPG(t, pgStore)
	a, b := f.impl(), f.impl()

	resp := f.admitted(a, hostBody("h1"))
	if resp.Concurrency == nil || resp.Concurrency.Group != "local-implement:h1" || resp.Concurrency.Limit != 1 || resp.Concurrency.QueuedBefore {
		t.Fatalf("admitted concurrency block = %+v, want {local-implement:h1, 1, queued_before:false}", resp.Concurrency)
	}

	d, msg, _ := f.queued(b, hostBody("h1"))
	waiter, err := f.repo.GetRun(t.Context(), b.RunID)
	if err != nil || waiter.RunnerKindResolved {
		t.Fatalf("queued run should remain unresolved: %+v, err=%v", waiter, err)
	}
	if d.Position != 1 || !sameStageIDs(holderIDs(d.Holders), a.ID) || d.Holders[0].RunID != a.RunID {
		t.Fatalf("queued details = %+v, want position 1 behind holder A", d)
	}
	if d.Group != "local-implement:h1" || d.Limit != 1 || d.QueueTTLSeconds != 60 || d.PollIntervalSeconds != 5 || d.StageID != b.ID.String() {
		t.Errorf("queued details = %+v, want group/limit/ttl/poll/stage_id", d)
	}
	if !strings.Contains(msg, "held by run "+a.RunID.String()) {
		t.Errorf("409 message %q does not name holder A", msg)
	}
	if row, ok := f.slot(b.ID); !ok || row.state != "queued" {
		t.Fatalf("B slot row = %+v (present %v), want queued", row, ok)
	}
}

// A local attempt can die before it uploads any trace. Exercise the real
// admission and retry handlers and observe both the forge and the audit log.
func TestRetryStage_BeforeFirstTrace(t *testing.T) {
	for _, tc := range []struct {
		name           string
		hostAdmission  bool
		wantState      run.StageState
		wantDispatches int
	}{
		{"admitted locally", true, run.StageStateAwaitingHostDispatch, 0},
		{"local hint only", false, run.StageStateDispatched, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gh, client := newDeployTriggerGitHub(t)
			f := newSCPGWith(t, pgStore, func(cfg *Config, _ *pgxpool.Pool) {
				cfg.Orchestrator = &orchestrator.Orchestrator{Runs: cfg.RunRepo, GitHub: client}
			})
			stage := f.stage("customer/example", run.StageTypePlan)
			f.exec(`UPDATE runs SET runner_kind='local', installation_id=42, drive=true, max_retries_snapshot=1 WHERE id=$1`, stage.RunID)
			if tc.hostAdmission {
				f.admitted(stage, hostBody("dev"))
			} else {
				f.to(stage.ID, run.StageStateDispatched)
			}
			f.to(stage.ID, run.StageStateRunning, run.StageStateFailed)
			w := postRetry(t, f.srv, stage.ID)
			if w.Code != http.StatusOK {
				t.Fatalf("retry = %d: %s", w.Code, w.Body.String())
			}
			if got := f.state(stage.ID); got != tc.wantState {
				t.Errorf("retried stage = %s, want %s", got, tc.wantState)
			}
			if got := gh.hits(); got != tc.wantDispatches {
				t.Errorf("GitHub requests = %d, want %d", got, tc.wantDispatches)
			}
			rows := f.listRunAuditPayloads(stage.RunID, "run_auto_advanced")
			if len(rows) != 1 || rows[0]["to"] != "plan:"+string(tc.wantState) {
				t.Fatalf("retry disposition = %+v, want %s", rows, tc.wantState)
			}
		})
	}
}

// TestHostDispatch_StageBlocksVisible pins the `concurrency` block on all
// three stage reads (list, get, run-stage wait envelope), for a queued stage
// and a holder, and its release once the holder settles.
func TestHostDispatch_StageBlocksVisible(t *testing.T) {
	f := newSCPG(t, pgStore)
	a, b := f.impl(), f.impl()
	f.admitted(a, hostBody("h1"))
	f.queued(b, hostBody("h1"))

	for name, blk := range f.blocks(b) {
		if blk == nil {
			t.Fatalf("%s: B has no concurrency block", name)
		}
		if blk.Status != "awaiting_concurrency_slot" || blk.Position != 1 || !blk.WaiterLive ||
			!sameStageIDs(holderIDs(blk.Holders), a.ID) || blk.Group != "local-implement:h1" || blk.Limit != 1 {
			t.Errorf("%s: B block = %+v, want queued at 1 behind A with a live waiter", name, blk)
		}
	}
	aStage, _ := f.repo.GetStage(context.Background(), a.ID)
	for name, blk := range f.blocks(a) {
		if blk == nil || blk.Status != "holding" || blk.Host != "h1" || blk.AcquiredAt == nil ||
			blk.HeldDispatchedAt == nil || !blk.HeldDispatchedAt.Equal(*aStage.DispatchedAt) {
			t.Errorf("%s: A block = %+v, want holding on h1 for the admitted attempt", name, blk)
		}
	}

	// A waiter that stopped refreshing reads waiter_live:false.
	f.exec(`UPDATE stage_concurrency_slots SET last_seen_at = clock_timestamp() - interval '61 seconds' WHERE stage_id = $1`, b.ID)
	if blk := f.blocks(b)["get"]; blk == nil || blk.WaiterLive {
		t.Errorf("stale B block = %+v, want waiter_live:false", blk)
	}

	f.to(a.ID, run.StageStateRunning, run.StageStateSucceeded)
	f.admitted(b, hostBody("h1"))
	for name, blk := range f.blocks(b) {
		if blk == nil || blk.Status != "holding" || len(blk.Holders) != 1 {
			t.Errorf("%s: B block after admission = %+v, want holding", name, blk)
		}
	}
	for name, blk := range f.blocks(a) {
		if blk != nil {
			t.Errorf("%s: settled A still carries a block %+v", name, blk)
		}
	}
}

// blocks reads the stage's concurrency block through all three read handlers.
func (f *scPG) blocks(st *run.Stage) map[string]*stageConcurrency {
	f.t.Helper()
	out := map[string]*stageConcurrency{}

	req := httptest.NewRequest(http.MethodGet, "/v0/runs/"+st.RunID.String()+"/stages", nil)
	req.SetPathValue("run_id", st.RunID.String())
	w := httptest.NewRecorder()
	f.srv.handleListRunStages(w, req)
	var list struct {
		Items []stageResponse `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || w.Code != http.StatusOK {
		f.t.Fatalf("list stages = %d %v:\n%s", w.Code, err, w.Body.String())
	}
	for i := range list.Items {
		if list.Items[i].ID == st.ID {
			out["list"] = list.Items[i].Concurrency
		}
	}

	req = httptest.NewRequest(http.MethodGet, "/v0/stages/"+st.ID.String(), nil)
	req.SetPathValue("stage_id", st.ID.String())
	w = httptest.NewRecorder()
	f.srv.handleGetStage(w, req)
	var one stageResponse
	if err := json.Unmarshal(w.Body.Bytes(), &one); err != nil || w.Code != http.StatusOK {
		f.t.Fatalf("get stage = %d %v:\n%s", w.Code, err, w.Body.String())
	}
	out["get"] = one.Concurrency

	req = httptest.NewRequest(http.MethodGet, "/v0/runs/"+st.RunID.String()+"/stages/"+st.ID.String(), nil)
	req.SetPathValue("run_id", st.RunID.String())
	req.SetPathValue("stage_id", st.ID.String())
	w = httptest.NewRecorder()
	f.srv.handleGetRunStage(w, withHostDispatchOperator(req))
	var wait runStageWaitResponse
	if err := json.Unmarshal(w.Body.Bytes(), &wait); err != nil || w.Code != http.StatusOK {
		f.t.Fatalf("get run stage = %d %v:\n%s", w.Code, err, w.Body.String())
	}
	out["wait"] = wait.Concurrency
	return out
}

// TestHostDispatch_EmptyHoldersRendered is approval condition 2's rendering
// half: a stage queued behind an earlier WAITER (no live holder) renders
// holders as [] (never null) in the 409 details and the stage block, and the
// message names the empty case instead of an empty "held by".
func TestHostDispatch_EmptyHoldersRendered(t *testing.T) {
	f := newSCPG(t, pgStore)
	a, b, c := f.impl(), f.impl(), f.impl()
	f.admitted(a, hostBody("h1"))
	f.queued(b, hostBody("h1"))
	f.queued(c, hostBody("h1"))
	f.to(a.ID, run.StageStateRunning, run.StageStateSucceeded)

	d, msg, raw := f.queued(c, hostBody("h1")) // B is ahead and fresh; no holder
	if d.Position != 2 || !strings.Contains(raw, `"holders":[]`) {
		t.Fatalf("details = %s, want position 2 with holders []", raw)
	}
	if !strings.Contains(msg, "no live holders; queued behind earlier waiters") || strings.Contains(msg, "held by") {
		t.Errorf("message = %q, want the empty-holders wording", msg)
	}
	req := httptest.NewRequest(http.MethodGet, "/v0/stages/"+c.ID.String(), nil)
	req.SetPathValue("stage_id", c.ID.String())
	rec := httptest.NewRecorder()
	f.srv.handleGetStage(rec, req)
	if !strings.Contains(rec.Body.String(), `"holders":[]`) {
		t.Errorf("stage block = %s, want holders []", rec.Body.String())
	}
}

func TestConcurrencyQueuedMessage_Arms(t *testing.T) {
	h := concurrency.Holder{RunID: uuid.New(), StageID: uuid.New()}
	for _, tc := range []struct {
		name string
		adm  concurrency.Admission
		want string
	}{
		{"held", concurrency.Admission{Position: 1, Holders: []concurrency.Holder{h}}, "held by run " + h.RunID.String() + " stage " + h.StageID.String()},
		{"contended", concurrency.Admission{Position: 1, Holders: []concurrency.Holder{}, Contended: true}, "no live holders; another admission held the group lock"},
		{"waiters", concurrency.Admission{Position: 2, Holders: []concurrency.Holder{}}, "no live holders; queued behind earlier waiters"},
	} {
		if got := concurrencyQueuedMessage("g", 1, tc.adm); !strings.Contains(got, tc.want) {
			t.Errorf("%s: message %q missing %q", tc.name, got, tc.want)
		}
	}
	if got := toConcurrencyHolders(nil); got == nil || len(got) != 0 {
		t.Errorf("toConcurrencyHolders(nil) = %#v, want a non-nil empty slice", got)
	}
}

// TestHostDispatch_CrashReleaseViaReapFailure: the existing reap machinery
// moves a crashed holder out of running, which releases its slot at once.
func TestHostDispatch_CrashReleaseViaReapFailure(t *testing.T) {
	f := newSCPG(t, pgStore)
	a, b := f.impl(), f.impl()
	f.admitted(a, hostBody("h1"))
	f.to(a.ID, run.StageStateRunning)
	f.queued(b, hostBody("h1"))

	req := httptest.NewRequest(http.MethodPost, "/v0/runs/"+a.RunID.String()+"/stages/"+a.ID.String()+"/reap-failure",
		strings.NewReader(`{"category":"C","reason":"runner died","expected_state":"running"}`))
	req.SetPathValue("run_id", a.RunID.String())
	req.SetPathValue("stage_id", a.ID.String())
	w := httptest.NewRecorder()
	f.srv.handleReapStageFailure(w, withHostDispatchOperator(req))
	if w.Code != http.StatusOK {
		t.Fatalf("reap-failure = %d:\n%s", w.Code, w.Body.String())
	}
	f.admitted(b, hostBody("h1"))
}

// TestHostDispatch_HeartbeatKeepsHolderLive is approval condition 5: a
// RUNNING holder whose dispatched_at is past RunningStaleAfter (the slot row
// kept on the same attempt) stays live ONLY because the REAL progress
// handler stamped a fresh progress.reported_at.
func TestHostDispatch_HeartbeatKeepsHolderLive(t *testing.T) {
	setup := func(t *testing.T) (*scPG, *run.Stage, *run.Stage) {
		f := newSCPG(t, pgStore)
		a, b := f.impl(), f.impl()
		f.admitted(a, hostBody("h1"))
		f.to(a.ID, run.StageStateRunning)
		f.backdateHolder(a.ID, "50 minutes")
		return f, a, b
	}
	t.Run("no heartbeat: past the backstop, B is admitted", func(t *testing.T) {
		f, _, b := setup(t)
		f.admitted(b, hostBody("h1"))
	})
	t.Run("fresh heartbeat: A still holds", func(t *testing.T) {
		f, a, b := setup(t)
		w := postProgressDirect(t, f.srv, a.RunID.String(), a.ID.String(), progressBody(t, stageProgressReport{
			LastEvent: "assistant", TurnsThisAttempt: 3, TokensThisAttempt: 100,
		}))
		if w.Code/100 != 2 {
			t.Fatalf("progress POST = %d:\n%s", w.Code, w.Body.String())
		}
		d, _, _ := f.queued(b, hostBody("h1"))
		if !sameStageIDs(holderIDs(d.Holders), a.ID) {
			t.Fatalf("holders = %+v, want A kept live by its heartbeat", d.Holders)
		}
	})
}

// TestHostDispatch_ReopenedStageQueuesBehindLiveHolder: a stage re-opened by
// the retry or fix-up path comes back through the marker as a NEW episode —
// its previous-episode held row restarts as queued at the tail behind the
// current holder and is not counted as a holder itself.
func TestHostDispatch_ReopenedStageQueuesBehindLiveHolder(t *testing.T) {
	for _, tc := range []struct {
		name   string
		park   []run.StageState
		reopen func(f *scPG, id uuid.UUID) error
	}{
		{"retry", []run.StageState{run.StageStateRunning, run.StageStateFailed}, func(f *scPG, id uuid.UUID) error {
			_, err := run.RetryStage(context.Background(), f.repo, id, run.RetryOptions{})
			return err
		}},
		{"fixup", []run.StageState{run.StageStateRunning, run.StageStateAwaitingApproval}, func(f *scPG, id uuid.UUID) error {
			_, err := run.FixupStage(context.Background(), f.repo, id, run.FixupOptions{MaxPasses: 1, HardCeiling: 3})
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSCPG(t, pgStore)
			a, b, c := f.impl(), f.impl(), f.impl()
			f.admitted(a, hostBody("h1"))
			f.to(a.ID, tc.park...)
			old, _ := f.slot(a.ID)
			f.admitted(b, hostBody("h1"))
			if err := tc.reopen(f, a.ID); err != nil {
				t.Fatalf("re-open: %v", err)
			}
			if got := f.state(a.ID); got != run.StageStatePending {
				t.Fatalf("re-opened A reads %s, want pending", got)
			}
			// Orchestrator.Advance parks a host-dispatched stage at
			// awaiting_host_dispatch before the marker sees it.
			f.to(a.ID, run.StageStateAwaitingHostDispatch)
			d, _, _ := f.queued(a, hostBody("h1"))
			if d.Position != 1 || !sameStageIDs(holderIDs(d.Holders), b.ID) {
				t.Fatalf("re-opened A details = %+v, want position 1 behind B", d)
			}
			row, _ := f.slot(a.ID)
			if row.state != "queued" || old.acquiredAt == nil || !row.enqueuedAt.After(*old.acquiredAt) {
				t.Fatalf("A slot row = %+v (old %+v), want queued with a restarted enqueued_at", row, old)
			}
			dc, _, _ := f.queued(c, hostBody("h1"))
			if !sameStageIDs(holderIDs(dc.Holders), b.ID) || dc.Position != 2 {
				t.Fatalf("C details = %+v, want holders [B] only and A ahead", dc)
			}
		})
	}
}

// TestHostDispatch_DefaultGroupKeyAndLimitShipped (done-means): the default
// group is per host at limit 1, and an absent body lands in
// local-implement:unknown.
func TestHostDispatch_DefaultGroupKeyAndLimitShipped(t *testing.T) {
	f := newSCPG(t, pgStore)
	a, b, c, d, e := f.impl(), f.impl(), f.impl(), f.impl(), f.impl()
	f.admitted(a, hostBody("h1"))
	if q, _, _ := f.queued(b, hostBody("h1")); q.Group != "local-implement:h1" || q.Limit != 1 {
		t.Fatalf("h1 queue = %+v, want local-implement:h1 limit 1", q)
	}
	if resp := f.admitted(c, hostBody("h2")); resp.Concurrency.Group != "local-implement:h2" {
		t.Fatalf("h2 admission group = %q", resp.Concurrency.Group)
	}
	if resp := f.admitted(d, ""); resp.Concurrency.Group != "local-implement:unknown" {
		t.Fatalf("no-body admission group = %q, want local-implement:unknown", resp.Concurrency.Group)
	}
	if q, _, _ := f.queued(e, `{"host":""}`); q.Group != "local-implement:unknown" {
		t.Fatalf("empty-host queue group = %q, want local-implement:unknown", q.Group)
	}
}

// TestHostDispatch_InvalidHostRejected: every malformed body answers 400
// validation_failed with the stage untouched and no slot row.
func TestHostDispatch_InvalidHostRejected(t *testing.T) {
	f := newSCPG(t, pgStore)
	for name, body := range map[string]string{
		"too long":       hostBody(strings.Repeat("h", 300)),
		"slash":          hostBody("a/b"),
		"unknown key":    `{"host":"h1","x":1}`,
		"malformed json": `{"host":`,
		"oversized":      `{"host":"h1","pad":"` + strings.Repeat("x", 5000) + `"}`,
		"nonce too long": `{"host":"h1","admission_nonce":"` + strings.Repeat("n", 65) + `"}`,
		"nonce bad char": `{"host":"h1","admission_nonce":"n/1"}`,
		"nonce no host":  `{"admission_nonce":"n.1"}`,
	} {
		t.Run(name, func(t *testing.T) {
			st := f.impl()
			w := f.mark(st, body)
			if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "validation_failed") {
				t.Fatalf("marker = %d, want 400 validation_failed:\n%s", w.Code, w.Body.String())
			}
			if got := f.state(st.ID); got != run.StageStateAwaitingHostDispatch {
				t.Fatalf("stage reads %s, want awaiting_host_dispatch", got)
			}
			if _, ok := f.slot(st.ID); ok {
				t.Fatal("a rejected marker wrote a slot row")
			}
		})
	}
}

// TestHostDispatch_AdmissionNonceRecordedAndEchoed (approval condition 3): an
// admission records the request's admission_nonce on the held slot and echoes
// it in the 200 block; every stage read's holding block carries it; a queued
// stage's block carries none; an admission without a nonce carries none.
func TestHostDispatch_AdmissionNonceRecordedAndEchoed(t *testing.T) {
	f := newSCPG(t, pgStore)
	a, b := f.impl(), f.impl()
	resp := f.admitted(a, `{"host":"h1","admission_nonce":"nonce-a-1"}`)
	if resp.Concurrency == nil || resp.Concurrency.AdmissionNonce != "nonce-a-1" {
		t.Fatalf("admission block = %+v, want admission_nonce echoed", resp.Concurrency)
	}
	f.queued(b, `{"host":"h1","admission_nonce":"nonce-b-1"}`)
	for name, blk := range f.blocks(a) {
		if blk == nil || blk.Status != "holding" || blk.AdmissionNonce != "nonce-a-1" {
			t.Errorf("%s: A block = %+v, want holding with admission_nonce nonce-a-1", name, blk)
		}
	}
	for name, blk := range f.blocks(b) {
		if blk == nil || blk.AdmissionNonce != "" {
			t.Errorf("%s: queued B block = %+v, want no admission_nonce", name, blk)
		}
	}
	// B is admitted by a nonce-less marker (a direct dispatch): no nonce.
	f.to(a.ID, run.StageStateRunning, run.StageStateSucceeded)
	if resp := f.admitted(b, hostBody("h1")); resp.Concurrency == nil || resp.Concurrency.AdmissionNonce != "" {
		t.Fatalf("nonce-less admission block = %+v, want no admission_nonce", resp.Concurrency)
	}
	if blk := f.blocks(b)["get"]; blk == nil || blk.Status != "holding" || blk.AdmissionNonce != "" {
		t.Fatalf("B block = %+v, want holding with no admission_nonce", blk)
	}
}

// TestHostDispatch_TerminalRunRefused: a stage whose run is succeeded, failed
// or cancelled is never host-spawned — 409 dispatch_not_admissible naming the
// run state, the stage READ BACK untouched and no slot row — with or without a
// slot store, and on the already-dispatched idempotent arm too.
func TestHostDispatch_TerminalRunRefused(t *testing.T) {
	paths := map[run.State][]run.State{
		run.StateSucceeded: {run.StateRunning, run.StateSucceeded},
		run.StateFailed:    {run.StateFailed},
		run.StateCancelled: {run.StateCancelled},
	}
	for name, store := range map[string]func(*pgxpool.Pool) concurrency.Store{"slot store": pgStore, "no store": nil} {
		for terminal, path := range paths {
			for _, dispatched := range []bool{false, true} {
				t.Run(name+"/"+string(terminal)+map[bool]string{false: "/parked", true: "/dispatched"}[dispatched], func(t *testing.T) {
					f := newSCPG(t, store)
					st := f.impl()
					want := run.StageStateAwaitingHostDispatch
					if dispatched {
						f.to(st.ID, run.StageStateDispatched)
						want = run.StageStateDispatched
					}
					for _, to := range path {
						if _, err := f.repo.TransitionRun(context.Background(), st.RunID, to); err != nil {
							t.Fatalf("run -> %s: %v", to, err)
						}
					}
					w := f.mark(st, hostBody("h1"))
					if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "dispatch_not_admissible") ||
						!strings.Contains(w.Body.String(), `"run_state":"`+string(terminal)+`"`) {
						t.Fatalf("marker = %d, want 409 dispatch_not_admissible naming run_state %s:\n%s", w.Code, terminal, w.Body.String())
					}
					if got := f.state(st.ID); got != want {
						t.Fatalf("stage reads %s, want %s (untouched)", got, want)
					}
					if _, ok := f.slot(st.ID); ok {
						t.Fatal("a refused marker wrote a slot row")
					}
				})
			}
		}
	}
}

// TestHostDispatch_PlanStageHoldsCapacity (ADR-094 D4/D5, #4241): an
// undeclared plan stage holds one slot of the host capacity group and
// nothing else. It is admitted beside an implement holder, its block names
// host:h1:capacity at the default capacity (the binding group, as the set's
// only group), and its one slot row is that group's, held.
func TestHostDispatch_PlanStageHoldsCapacity(t *testing.T) {
	f := newSCPG(t, pgStore)
	a := f.impl()
	p := f.stage("kuhlman-labs/fishhawk", run.StageTypePlan)
	f.admitted(a, hostBody("h1"))
	resp := f.admitted(p, hostBody("h1"))
	want := []concurrencyGroupRef{{Group: "host:h1:capacity", Scope: "host", Limit: concurrency.DefaultHostCapacity}}
	if c := resp.Concurrency; c == nil || c.Group != "host:h1:capacity" || c.Limit != concurrency.DefaultHostCapacity || !slices.Equal(c.Groups, want) {
		t.Fatalf("plan admission block = %+v, want host:h1:capacity at %d and groups %+v", resp.Concurrency, concurrency.DefaultHostCapacity, want)
	}
	if rows := f.slotRows(p.ID); len(rows) != 1 || rows[0].key != "host:h1:capacity" || rows[0].state != "held" {
		t.Fatalf("plan slot rows = %+v, want one held host:h1:capacity row", rows)
	}
}

func concurrencySpec(block string) string {
	doc := `version: "2"
workflows:
  wf:
    stages:
      - id: implement
        type: implement
        executor:
          agent: claude-code
`
	if block != "" {
		doc += "        concurrency:" + block + "\n"
	}
	return doc
}

// TestHostDispatch_SpecLimitTwoAdmitsBoth (done-means): a declared limit 2
// on the default group admits two and queues the third.
func TestHostDispatch_SpecLimitTwoAdmitsBoth(t *testing.T) {
	f := newSCPG(t, pgStore)
	a, b, c := f.impl(), f.impl(), f.impl()
	for _, st := range []*run.Stage{a, b, c} {
		f.setSpec(st, concurrencySpec("\n          limit: 2"))
	}
	f.admitted(a, hostBody("h1"))
	if resp := f.admitted(b, hostBody("h1")); resp.Concurrency.Limit != 2 || resp.Concurrency.Group != "local-implement:h1" {
		t.Fatalf("B admission block = %+v, want local-implement:h1 limit 2", resp.Concurrency)
	}
	if d, _, _ := f.queued(c, hostBody("h1")); d.Limit != 2 || len(d.Holders) != 2 {
		t.Fatalf("C details = %+v, want limit 2 behind two holders", d)
	}
}

// TestHostDispatch_SpecNamedGroupRepoScoped: a named group is repository
// scoped — queued behind a same-repo holder, admitted beside another repo's.
// The named shorthand ADDS its group to the implement default set (ADR-094
// A2), so every stage also holds local-implement:<host>; C runs on a third
// host, where that group is free, so only the repository group decides it.
func TestHostDispatch_SpecNamedGroupRepoScoped(t *testing.T) {
	f := newSCPG(t, pgStore)
	a := f.stage("org/one", run.StageTypeImplement)
	b := f.stage("org/one", run.StageTypeImplement)
	c := f.stage("org/two", run.StageTypeImplement)
	for _, st := range []*run.Stage{a, b, c} {
		f.setSpec(st, concurrencySpec("\n          group: deploy-target"))
	}
	if resp := f.admitted(a, hostBody("h1")); !hasGroupRef(resp.Concurrency.Groups, "spec:org/one:deploy-target", 1) {
		t.Fatalf("A groups = %+v, want spec:org/one:deploy-target", resp.Concurrency.Groups)
	}
	_, _, raw := f.queued(b, hostBody("h2"))
	if g, ok := groupStateOf(queuedGroups(t, raw), "spec:org/one:deploy-target"); !ok || !sameStageIDs(holderIDs(g.Holders), a.ID) {
		t.Fatalf("B details.groups = %s, want queued behind A in the repo group (host-independent)", raw)
	}
	f.admitted(c, hostBody("h3"))
}

// TestHostDispatch_SpecParseFailureFallsBackToDefault: an unparseable spec
// falls back to the restrictive default (implement limit 1).
func TestHostDispatch_SpecParseFailureFallsBackToDefault(t *testing.T) {
	f := newSCPG(t, pgStore)
	a, b := f.impl(), f.impl()
	for _, st := range []*run.Stage{a, b} {
		f.setSpec(st, "version: [not a spec")
	}
	f.admitted(a, hostBody("h1"))
	if d, _, _ := f.queued(b, hostBody("h1")); d.Limit != 1 || d.Group != "local-implement:h1" {
		t.Fatalf("details = %+v, want the default group at limit 1", d)
	}
}

// TestHostDispatch_AlreadyDispatchedArmUnchanged: the idempotent arm is
// byte-identical — transitioned:false, no block, no slot row.
func TestHostDispatch_AlreadyDispatchedArmUnchanged(t *testing.T) {
	f := newSCPG(t, pgStore)
	a := f.impl()
	f.to(a.ID, run.StageStateDispatched)
	w := f.mark(a, hostBody("h1"))
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "concurrency") {
		t.Fatalf("marker = %d %s, want 200 without a concurrency block", w.Code, w.Body.String())
	}
	if resp := decodeHostDispatch(t, w); resp.Transitioned {
		t.Fatalf("resp = %+v, want transitioned:false", resp)
	}
	if _, ok := f.slot(a.ID); ok {
		t.Fatal("idempotent arm wrote a slot row")
	}
}

// TestHostDispatch_NilStoreUnchanged: no slot store = today's marker (both
// admitted, body ignored, no block).
func TestHostDispatch_NilStoreUnchanged(t *testing.T) {
	f := newSCPG(t, nil)
	a, b := f.impl(), f.impl()
	for _, st := range []*run.Stage{a, b} {
		w := f.mark(st, hostBody("not/valid"))
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "concurrency") {
			t.Fatalf("nil-store marker = %d %s, want a plain 200", w.Code, w.Body.String())
		}
		if got := f.state(st.ID); got != run.StageStateDispatched {
			t.Fatalf("stage reads %s, want dispatched", got)
		}
	}
	if blk := f.blocks(a)["get"]; blk != nil {
		t.Fatalf("nil store rendered a block %+v", blk)
	}
}

// driftStore moves the stage under the marker (after its load, before the
// admission's row lock) and then delegates to the real store, so the
// admission's drift check fires on committed state.
type driftStore struct {
	concurrency.Store
	repo run.Repository
	to   []run.StageState
}

func (d driftStore) Admit(ctx context.Context, req concurrency.Request) (concurrency.Admission, error) {
	for _, s := range d.to {
		if _, err := d.repo.TransitionStage(ctx, req.StageID, s, nil); err != nil {
			return concurrency.Admission{}, err
		}
	}
	return d.Store.Admit(ctx, req)
}

// TestHostDispatch_DriftDuringAdmissionReclassified: a stage moved between
// the marker's load and the admission is reclassified exactly as the bare
// CAS's drift — cancelled → 409 dispatch_not_admissible, dispatched by
// another writer → 200 transitioned:false — and no slot row is written.
func TestHostDispatch_DriftDuringAdmissionReclassified(t *testing.T) {
	for _, tc := range []struct {
		name     string
		to       []run.StageState
		wantCode int
		wantBody string
	}{
		{"cancelled", []run.StageState{run.StageStateCancelled}, http.StatusConflict, "dispatch_not_admissible"},
		{"dispatched by another writer", []run.StageState{run.StageStateDispatched}, http.StatusOK, `"transitioned":false`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSCPG(t, func(pool *pgxpool.Pool) concurrency.Store {
				return driftStore{Store: concurrency.NewPostgresStore(pool), repo: run.NewPostgresRepository(pool), to: tc.to}
			})
			a := f.impl()
			w := f.mark(a, hostBody("h1"))
			if w.Code != tc.wantCode || !strings.Contains(w.Body.String(), tc.wantBody) {
				t.Fatalf("marker = %d %s, want %d %s", w.Code, w.Body.String(), tc.wantCode, tc.wantBody)
			}
			if _, ok := f.slot(a.ID); ok {
				t.Fatal("a drifted admission wrote a slot row")
			}
		})
	}
}

// terminalStore moves the stage's RUN to a terminal state under the marker
// (after the handler's run read, before the admission's CAS) and then
// delegates to the real store, so only the admission's in-transaction
// liveness read can refuse (#4035).
type terminalStore struct {
	concurrency.Store
	repo run.Repository
	to   run.State
}

func (d terminalStore) Admit(ctx context.Context, req concurrency.Request) (concurrency.Admission, error) {
	if _, err := d.repo.TransitionRun(ctx, req.RunID, d.to); err != nil {
		return concurrency.Admission{}, err
	}
	return d.Store.Admit(ctx, req)
}

// TestHostDispatch_RunTerminalDuringAdmissionRefused: a run that goes terminal
// between the marker's run read and the grouped admission is refused with the
// pre-read's exact 409 dispatch_not_admissible (naming run_state), the stage
// stays parked, no slot row survives and no admitted audit row is written.
func TestHostDispatch_RunTerminalDuringAdmissionRefused(t *testing.T) {
	for _, terminal := range []run.State{run.StateCancelled, run.StateFailed} {
		t.Run(string(terminal), func(t *testing.T) {
			f := newSCPG(t, func(pool *pgxpool.Pool) concurrency.Store {
				return terminalStore{Store: concurrency.NewPostgresStore(pool), repo: run.NewPostgresRepository(pool), to: terminal}
			})
			a := f.impl()
			w := f.mark(a, hostBody("h1"))
			if w.Code != http.StatusConflict ||
				!strings.Contains(w.Body.String(), `"dispatch_not_admissible"`) ||
				!strings.Contains(w.Body.String(), `"run_state":"`+string(terminal)+`"`) {
				t.Fatalf("marker = %d %s, want 409 dispatch_not_admissible with run_state %s", w.Code, w.Body.String(), terminal)
			}
			if got := f.state(a.ID); got != run.StageStateAwaitingHostDispatch {
				t.Fatalf("stage reads %s after the terminal-run refusal, want awaiting_host_dispatch", got)
			}
			if row, ok := f.slot(a.ID); ok {
				t.Fatalf("slot row %+v survived the terminal-run refusal, want none", row)
			}
			for _, r := range f.auditRows(a.RunID) {
				if r.category == CategoryStageConcurrencyAdmitted {
					t.Fatalf("admitted audit row %+v written for a refused admission", r.payload)
				}
			}
		})
	}
}

// errStore fails every call.
type errStore struct{}

func (errStore) Admit(context.Context, concurrency.Request) (concurrency.Admission, error) {
	return concurrency.Admission{}, errors.New("db down")
}

func (errStore) StatusForStages(context.Context, []uuid.UUID) (map[uuid.UUID]concurrency.Status, error) {
	return nil, errors.New("db down")
}

func (errStore) Promote(context.Context, concurrency.PromoteRequest) (concurrency.Promotion, error) {
	return concurrency.Promotion{}, errors.New("db down")
}

// TestHostDispatch_StoreErrorFailsClosed: a non-drift admission error answers
// 500 and leaves the stage parked (nothing spawns on a 5xx), and a status
// read error omits the block rather than failing the read.
func TestHostDispatch_StoreErrorFailsClosed(t *testing.T) {
	f := newSCPG(t, func(*pgxpool.Pool) concurrency.Store { return errStore{} })
	a := f.impl()
	w := f.mark(a, hostBody("h1"))
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "internal_error") {
		t.Fatalf("marker = %d %s, want 500 internal_error", w.Code, w.Body.String())
	}
	if got := f.state(a.ID); got != run.StageStateAwaitingHostDispatch {
		t.Fatalf("stage reads %s after a store error, want awaiting_host_dispatch", got)
	}
	for name, blk := range f.blocks(a) {
		if blk != nil {
			t.Errorf("%s: block %+v rendered on a status read error", name, blk)
		}
	}
}

// TestHostDispatch_ConcurrencyAuditRows: stage_concurrency_queued is written
// once per queue episode (not per poll) and stage_concurrency_admitted on
// every grouped admission.
func TestHostDispatch_ConcurrencyAuditRows(t *testing.T) {
	f := newSCPG(t, pgStore)
	a, b := f.impl(), f.impl()
	f.admitted(a, hostBody("h1"))
	f.queued(b, hostBody("h1"))
	f.queued(b, hostBody("h1"))
	f.to(a.ID, run.StageStateRunning, run.StageStateSucceeded)
	f.admitted(b, hostBody("h1"))

	rows := f.auditRows(b.RunID)
	var queued, admitted []map[string]any
	for _, r := range rows {
		switch r.category {
		case CategoryStageConcurrencyQueued:
			queued = append(queued, r.payload)
		case CategoryStageConcurrencyAdmitted:
			admitted = append(admitted, r.payload)
		}
	}
	if len(queued) != 1 || queued[0]["group"] != "local-implement:h1" || queued[0]["host"] != "h1" || queued[0]["position"] != float64(1) {
		t.Fatalf("queued rows = %+v, want exactly one for the episode", queued)
	}
	// A fresh first enqueue forfeited nothing (#5725): the stale-restart keys
	// are ABSENT, not null or empty.
	assertNoStaleRestartKeys(t, "fresh queued row", queued[0])
	if len(admitted) != 1 || admitted[0]["queued_before"] != true {
		t.Fatalf("admitted rows = %+v, want one with queued_before:true", admitted)
	}
	if aRows := f.auditRows(a.RunID); len(aRows) != 1 || aRows[0].category != CategoryStageConcurrencyAdmitted || aRows[0].payload["queued_before"] != false {
		t.Fatalf("A audit rows = %+v, want one admitted row with queued_before:false", aRows)
	}
	for _, c := range []string{CategoryStageConcurrencyQueued, CategoryStageConcurrencyAdmitted} {
		if !audit.IsKnownCategory(c) {
			t.Errorf("%s is not registered in audit/categories.go", c)
		}
	}
}

// staleRestartKeys are the stage_concurrency_queued payload keys a stale
// restart adds (#5725).
var staleRestartKeys = []string{"restart_reason", "refresh_gap_seconds", "previous_enqueued_at"}

func assertNoStaleRestartKeys(t *testing.T, who string, payload map[string]any) {
	t.Helper()
	for _, k := range staleRestartKeys {
		if _, ok := payload[k]; ok {
			t.Fatalf("%s carries %q (%v), want the key absent: %+v", who, k, payload[k], payload)
		}
	}
}

// listRunAuditPayloads reads the run's rows of one category back through the
// audit list HANDLER (GET /v0/runs/{run_id}/audit?category=...), the read
// route an operator uses, and returns their payloads in sequence order.
func (f *scPG) listRunAuditPayloads(runID uuid.UUID, category string) []map[string]any {
	f.t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v0/runs/"+runID.String()+"/audit?category="+category, nil)
	req.SetPathValue("run_id", runID.String())
	req = withIdentity(req, Identity{Subject: "github:ops", TokenID: "tok-op", Scopes: []string{"read:audit"}})
	w := httptest.NewRecorder()
	f.srv.handleListRunAudit(w, req)
	if w.Code != http.StatusOK {
		f.t.Fatalf("GET audit = %d: %s", w.Code, w.Body.String())
	}
	var body struct {
		Items []struct {
			Category string          `json:"category"`
			Payload  json.RawMessage `json:"payload"`
		} `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		f.t.Fatalf("decode audit list: %v", err)
	}
	out := make([]map[string]any, 0, len(body.Items))
	for _, it := range body.Items {
		if it.Category != category {
			f.t.Fatalf("audit list item category = %q, want %q", it.Category, category)
		}
		var p map[string]any
		if err := json.Unmarshal(it.Payload, &p); err != nil {
			f.t.Fatalf("decode payload: %v", err)
		}
		out = append(out, p)
	}
	return out
}

// TestHostDispatch_StaleRestartQueuedAuditRow (#5725) crosses marker HTTP →
// handler → concurrency store → Postgres → audit append → audit list
// handler: a waiter whose queued row went stale past QueueTTL restarts at the
// tail, and the stage_concurrency_queued row of the new episode carries
// restart_reason: stale_restart, refresh_gap_seconds and previous_enqueued_at
// (the forfeited episode's enqueued_at); the first episode's row carries none.
func TestHostDispatch_StaleRestartQueuedAuditRow(t *testing.T) {
	f := newSCPG(t, pgStore)
	a, b := f.impl(), f.impl()
	f.admitted(a, hostBody("h1"))
	first, _, _ := f.queued(b, hostBody("h1"))
	f.queued(b, hostBody("h1")) // a fresh poll: same episode, no new row
	f.exec(`UPDATE stage_concurrency_slots SET last_seen_at = clock_timestamp() - interval '61 seconds' WHERE stage_id = $1`, b.ID)
	again, _, _ := f.queued(b, hostBody("h1"))
	if !again.EnqueuedAt.After(first.EnqueuedAt) {
		t.Fatalf("B enqueued_at %v → %v, want a tail restart", first.EnqueuedAt, again.EnqueuedAt)
	}

	var sqlQueued []map[string]any
	for _, r := range f.auditRows(b.RunID) {
		if r.category == CategoryStageConcurrencyQueued {
			sqlQueued = append(sqlQueued, r.payload)
		}
	}
	read := f.listRunAuditPayloads(b.RunID, CategoryStageConcurrencyQueued)
	for name, queued := range map[string][]map[string]any{"audit table": sqlQueued, "audit list handler": read} {
		if len(queued) != 2 {
			t.Fatalf("%s: %d stage_concurrency_queued rows %+v, want 2 (one per episode)", name, len(queued), queued)
		}
		assertNoStaleRestartKeys(t, name+" first episode row", queued[0])
		second := queued[1]
		if second["restart_reason"] != concurrency.RestartReasonStale {
			t.Fatalf("%s second row restart_reason = %v, want %q: %+v", name, second["restart_reason"], concurrency.RestartReasonStale, second)
		}
		if gap, ok := second["refresh_gap_seconds"].(float64); !ok || gap < 61 {
			t.Fatalf("%s second row refresh_gap_seconds = %v, want a number >= 61", name, second["refresh_gap_seconds"])
		}
		raw, ok := second["previous_enqueued_at"].(string)
		if !ok {
			t.Fatalf("%s second row previous_enqueued_at = %v, want an RFC 3339 string", name, second["previous_enqueued_at"])
		}
		prev, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil || !prev.Equal(first.EnqueuedAt) {
			t.Fatalf("%s second row previous_enqueued_at = %q (%v), want the first episode's %v", name, raw, err, first.EnqueuedAt)
		}
	}
}

type scAuditRow struct {
	category string
	payload  map[string]any
}

func (f *scPG) auditRows(runID uuid.UUID) []scAuditRow {
	f.t.Helper()
	rows, err := f.pool.Query(context.Background(),
		`SELECT category, payload FROM audit_entries WHERE run_id = $1 AND category LIKE 'stage_concurrency_%' ORDER BY sequence`, runID)
	if err != nil {
		f.t.Fatalf("read audit: %v", err)
	}
	defer rows.Close()
	var out []scAuditRow
	for rows.Next() {
		var r scAuditRow
		var raw []byte
		if err := rows.Scan(&r.category, &raw); err != nil {
			f.t.Fatalf("scan audit: %v", err)
		}
		_ = json.Unmarshal(raw, &r.payload)
		out = append(out, r)
	}
	return out
}

// TestHostDispatch_OtherAccountHolderNotDisclosed is approval condition 6 at
// the handler: a holder in another account is neither counted (the other
// account's stage is admitted) nor disclosed in the 409 details or the stage
// block. The pgtest role is a superuser and BYPASSES RLS — the production
// runtime posture today — so the scoping under test is the store's explicit
// runs.account_id match, not RLS.
func TestHostDispatch_OtherAccountHolderNotDisclosed(t *testing.T) {
	f := newSCPG(t, pgStore)
	acct1, acct2 := uuid.New(), uuid.New()
	for _, id := range []uuid.UUID{acct1, acct2} {
		f.exec(`INSERT INTO accounts (id, account_key) VALUES ($1, $2)`, id, "cc-"+id.String())
	}
	a, b, c := f.impl(), f.impl(), f.impl()
	f.exec(`UPDATE runs SET account_id = $1 WHERE id = $2`, acct1, a.RunID)
	f.exec(`UPDATE runs SET account_id = $1 WHERE id = $2`, acct2, b.RunID)
	f.exec(`UPDATE runs SET account_id = $1 WHERE id = $2`, acct1, c.RunID)
	f.admitted(a, hostBody("h1"))
	f.admitted(b, hostBody("h1")) // same host label, other account
	if blk := f.blocks(b)["get"]; blk == nil || !sameStageIDs(holderIDs(blk.Holders), b.ID) {
		t.Fatalf("account-2 block = %+v, want holders [B] only", blk)
	}
	d, _, raw := f.queued(c, hostBody("h1"))
	if !sameStageIDs(holderIDs(d.Holders), a.ID) || strings.Contains(raw, b.ID.String()) {
		t.Fatalf("account-1 details = %s, want holders [A] and no trace of B", raw)
	}
}

// ---- ADR-092 D3 (#4200): merge-candidate verify-only passes are admitted
// through their own per-host group, local-verify:<host> (limit 1).

// appendStageAudit appends one chained audit row bound to the stage.
func (f *scPG) appendStageAudit(st *run.Stage, category string, payload any) {
	f.t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		f.t.Fatalf("marshal %s payload: %v", category, err)
	}
	kind := audit.ActorSystem
	stageID := st.ID
	if _, err := f.audit.AppendChained(context.Background(), audit.ChainAppendParams{
		RunID: st.RunID, StageID: &stageID, Timestamp: time.Now().UTC(),
		Category: category, ActorKind: &kind, Payload: raw,
	}); err != nil {
		f.t.Fatalf("append %s: %v", category, err)
	}
}

// mcTrigger is a fully populated merge-candidate verify trigger for head.
func mcTrigger(head string) mergeCandidateVerifyTrigger {
	return mergeCandidateVerifyTrigger{
		Branch: "fishhawk/run", BaseRef: "main", ExpectedHeadSHA: head,
		Cause: mergeCandidateCauseBaseAdvance, VerifyCommand: "scripts/test verify",
	}
}

// triggerPass appends a LIVE merge-candidate verify trigger to the stage.
func (f *scPG) triggerPass(st *run.Stage, head string) {
	f.t.Helper()
	f.appendStageAudit(st, CategoryStageMergeCandidateVerifyTriggered, mcTrigger(head))
}

// slotGroup reads the key of the stage's one committed slot row that is not
// the host capacity group's (every set carries that one, ADR-094 D4).
func (f *scPG) slotGroup(id uuid.UUID) string {
	f.t.Helper()
	var keys []string
	for _, r := range f.slotRows(id) {
		if !concurrency.IsCapacityGroupKey(r.key) {
			keys = append(keys, r.key)
		}
	}
	if len(keys) != 1 {
		f.t.Fatalf("slot rows of %s = %+v, want exactly one non-capacity group", id, f.slotRows(id))
	}
	return keys[0]
}

// TestHostDispatch_MergeCandidatePassAdmittedThroughVerifyGroup is the
// issue's core counterfactual: local-implement:h1 (limit 1) is HELD by
// another run's implement with three implements queued behind it, and a
// stage carrying a LIVE merge-candidate verify trigger is admitted AT ONCE
// through local-verify:h1 (limit 1). With the routing branch removed from
// resolveStageConcurrency the pass resolves to local-implement:h1, whose only
// slot is held, and the marker answers 409 concurrency_slot_queued at
// position 4. The pass holds no implement slot: a later implement still sees
// only the implement holder.
//
// The host has capacity 8 as headroom, through fishhawkd's
// --default-host-capacity (ADR-094 A5: a request's capacity no longer sizes
// admission). Under ADR-094 A4 the three queued implements are blocked on
// local-implement:h1 and reserve no slot of host:h1:capacity, so the default
// capacity 3 would admit the pass too (1 holder + 0 < 3). 8 keeps capacity
// out of the path even if every queued implement were counted (1 + 3 < 8),
// leaving the verify group the only group in the path.
func TestHostDispatch_MergeCandidatePassAdmittedThroughVerifyGroup(t *testing.T) {
	f := newSCPGWith(t, pgStore, withDefaultHostCapacity(8))
	holder := f.impl()
	f.admitted(holder, hostBody("h1"))
	for i := 1; i <= 3; i++ {
		if d, _, _ := f.queued(f.impl(), hostBody("h1")); d.Position != i {
			t.Fatalf("implement %d queued at %d, want %d", i, d.Position, i)
		}
	}

	pass := f.impl()
	f.triggerPass(pass, "aaaa1111")
	resp := f.admitted(pass, hostBody("h1"))
	if resp.Concurrency == nil || resp.Concurrency.Group != "local-verify:h1" || resp.Concurrency.Limit != 1 || resp.Concurrency.QueuedBefore {
		t.Fatalf("pass admission block = %+v, want {local-verify:h1, limit 1, queued_before:false}", resp.Concurrency)
	}
	if g := f.slotGroup(pass.ID); g != "local-verify:h1" {
		t.Fatalf("pass slot row group = %q, want local-verify:h1", g)
	}
	if blk := f.blocks(pass)["get"]; blk == nil || blk.Status != "holding" || blk.Group != "local-verify:h1" || blk.Limit != 1 {
		t.Fatalf("pass stage block = %+v, want holding in local-verify:h1 limit 1", blk)
	}

	d, _, raw := f.queued(f.impl(), hostBody("h1"))
	impl, _ := groupStateOf(queuedGroups(t, raw), "local-implement:h1")
	if d.Group != "local-implement:h1" || d.Position != 4 || !sameStageIDs(holderIDs(d.Holders), holder.ID) || !sameStageIDs(holderIDs(impl.Holders), holder.ID) {
		t.Fatalf("next implement details = %s, want position 4 behind the implement holder only", raw)
	}
}

// TestHostDispatch_SecondMergeCandidatePassQueuesInVerifyGroup: a second pass
// on the host queues behind the first in local-verify:h1 (limit 1), and its
// 409 holders list names the first pass only — never the implement holder
// (which shares only the host capacity group with the passes). An absent body
// lands in local-verify:unknown.
func TestHostDispatch_SecondMergeCandidatePassQueuesInVerifyGroup(t *testing.T) {
	f := newSCPG(t, pgStore)
	impl := f.impl()
	f.admitted(impl, hostBody("h1"))
	p1, p2, p3 := f.impl(), f.impl(), f.impl()
	for _, st := range []*run.Stage{p1, p2, p3} {
		f.triggerPass(st, "bbbb2222")
	}
	f.admitted(p1, hostBody("h1"))

	d, _, raw := f.queued(p2, hostBody("h1"))
	verify, _ := groupStateOf(queuedGroups(t, raw), "local-verify:h1")
	if d.Group != "local-verify:h1" || d.Limit != 1 || d.Position != 1 || !sameStageIDs(holderIDs(d.Holders), p1.ID) || !sameStageIDs(holderIDs(verify.Holders), p1.ID) {
		t.Fatalf("second pass details = %s, want queued at 1 in local-verify:h1 behind the first pass only", raw)
	}

	if resp := f.admitted(p3, ""); resp.Concurrency == nil || resp.Concurrency.Group != "local-verify:unknown" {
		t.Fatalf("no-body pass admission block = %+v, want local-verify:unknown", resp.Concurrency)
	}
}

// TestHostDispatch_NonPassReopensStayInImplementGroup (no regression): an
// implement stage whose newest re-open is NOT a live merge-candidate pass —
// a fix-up, a conflict resolution, or a pass already CONSUMED by a later
// merge_candidate_verified row (the D6 routed fix-up that follows a red pass)
// — runs an agent and is admitted through local-implement:h1. A verify group
// held by another pass is irrelevant to it.
func TestHostDispatch_NonPassReopensStayInImplementGroup(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(f *scPG, st *run.Stage)
	}{
		{"fixup", func(f *scPG, st *run.Stage) {
			f.appendStageAudit(st, CategoryStageFixupTriggered, map[string]any{"pass": 1})
		}},
		{"conflict resolution", func(f *scPG, st *run.Stage) {
			f.appendStageAudit(st, CategoryStageConflictResolutionTriggered, map[string]any{"branch": "fishhawk/run", "base_ref": "main"})
		}},
		{"consumed pass then routed fixup", func(f *scPG, st *run.Stage) {
			f.triggerPass(st, "cccc3333")
			f.appendStageAudit(st, CategoryMergeCandidateVerified, map[string]any{"result": mergeCandidateResultFailed, "head_sha": "cccc3333"})
			f.appendStageAudit(st, CategoryStageFixupTriggered, map[string]any{"rule": mergeCandidateDelegatedRule})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSCPG(t, pgStore)
			other := f.impl()
			f.triggerPass(other, "dddd4444")
			f.admitted(other, hostBody("h1"))

			st := f.impl()
			tc.setup(f, st)
			resp := f.admitted(st, hostBody("h1"))
			if resp.Concurrency == nil || resp.Concurrency.Group != "local-implement:h1" || resp.Concurrency.Limit != 1 {
				t.Fatalf("admission block = %+v, want local-implement:h1 limit 1", resp.Concurrency)
			}
			if g := f.slotGroup(st.ID); g != "local-implement:h1" {
				t.Fatalf("slot row group = %q, want local-implement:h1", g)
			}
		})
	}
}

// TestHostDispatch_MergeCandidatePassIgnoresDeclaredImplementGroup isolates
// the ORDERING of the routing branch: with the implement stage declaring
// concurrency {group: impl, limit: 2}, a full implement is admitted through
// spec:<repo>:impl (added to its default local-implement:h1) while a pass is
// admitted through local-verify:h1. Placing the pass branch after the
// declared lookup gives the pass the implement set, whose local-implement:h1
// slot the full implement holds, so the pass queues.
func TestHostDispatch_MergeCandidatePassIgnoresDeclaredImplementGroup(t *testing.T) {
	f := newSCPG(t, pgStore)
	full, pass := f.impl(), f.impl()
	for _, st := range []*run.Stage{full, pass} {
		f.setSpec(st, concurrencySpec("\n          group: impl\n          limit: 2"))
	}
	if resp := f.admitted(full, hostBody("h1")); !hasGroupRef(resp.Concurrency.Groups, "spec:kuhlman-labs/fishhawk:impl", 2) {
		t.Fatalf("full implement block = %+v, want spec:kuhlman-labs/fishhawk:impl limit 2 in its set", resp.Concurrency)
	}
	f.triggerPass(pass, "eeee5555")
	if resp := f.admitted(pass, hostBody("h1")); resp.Concurrency.Group != "local-verify:h1" || resp.Concurrency.Limit != 1 {
		t.Fatalf("pass block = %+v, want local-verify:h1 limit 1 (the declared implement group must not capture a pass)", resp.Concurrency)
	}
}

// triggerReadErrAudit fails every merge-candidate trigger read.
type triggerReadErrAudit struct{ audit.Repository }

func (a triggerReadErrAudit) ListForRunByCategory(ctx context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	if category == CategoryStageMergeCandidateVerifyTriggered {
		return nil, errors.New("audit read down")
	}
	return a.Repository.ListForRunByCategory(ctx, runID, category)
}

// TestHostDispatch_UnreadableTriggerRoutesAsImplement: when the trigger is
// malformed / half-populated the prompt endpoint serves NO pass and the
// runner runs an ordinary implement, so the marker WARN-logs and admits the
// stage through local-implement:h1 — and, with local-implement:h1 held,
// QUEUES it there rather than admitting it through the free verify group. A
// trigger READ ERROR is refused earlier (#4811): the marker's
// superseded-pass check fails closed with 500 dependency_check_failed before
// any routing, leaving the stage untouched and writing no slot or queue row.
func TestHostDispatch_UnreadableTriggerRoutesAsImplement(t *testing.T) {
	for _, tc := range []struct {
		name    string
		setup   func(f *scPG, st *run.Stage)
		refused bool
	}{
		{"read error", func(f *scPG, st *run.Stage) {
			f.triggerPass(st, "ffff6666")
			f.srv.cfg.AuditRepo = triggerReadErrAudit{f.audit}
		}, true},
		{"half-populated payload", func(f *scPG, st *run.Stage) {
			tr := mcTrigger("")
			f.appendStageAudit(st, CategoryStageMergeCandidateVerifyTriggered, tr)
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSCPG(t, pgStore)
			var logs bytes.Buffer
			f.srv.cfg.Logger = slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			holder := f.impl()
			f.admitted(holder, hostBody("h1"))

			st := f.impl()
			tc.setup(f, st)
			if tc.refused {
				w := f.mark(st, hostBody("h1"))
				if code, _ := decodeHostDispatchError(t, w); w.Code != http.StatusInternalServerError || code != "dependency_check_failed" {
					t.Fatalf("marker %s = %d %q, want 500 dependency_check_failed (#4811):\n%s", st.ID, w.Code, code, w.Body.String())
				}
				if got := f.state(st.ID); got != run.StageStateAwaitingHostDispatch {
					t.Errorf("stage %s reads %s, want untouched awaiting_host_dispatch", st.ID, got)
				}
				if row, ok := f.slot(st.ID); ok {
					t.Errorf("stage %s has a slot/queue row %+v, want none", st.ID, row)
				}
				return
			}
			d, _, _ := f.queued(st, hostBody("h1"))
			if d.Group != "local-implement:h1" || !sameStageIDs(holderIDs(d.Holders), holder.ID) {
				t.Fatalf("details = %+v, want queued in local-implement:h1 behind the implement holder", d)
			}
			if !strings.Contains(logs.String(), "merge-candidate verify trigger unreadable") || !strings.Contains(logs.String(), st.ID.String()) {
				t.Fatalf("no routing WARN naming the stage was logged:\n%s", logs.String())
			}
		})
	}
}

// TestHostDispatch_MergeCandidateRoutingBoundaries: a non-implement stage is
// never a pass (the prompt endpoint serves one only for implement), so a plan
// stage carrying a trigger row holds only the host capacity group; and with
// no audit repository wired an implement stage keeps the default implement
// group.
func TestHostDispatch_MergeCandidateRoutingBoundaries(t *testing.T) {
	t.Run("plan stage with a trigger row holds only capacity", func(t *testing.T) {
		f := newSCPG(t, pgStore)
		p := f.stage("kuhlman-labs/fishhawk", run.StageTypePlan)
		f.triggerPass(p, "abab7777")
		if resp := f.admitted(p, hostBody("h1")); resp.Concurrency == nil || len(resp.Concurrency.Groups) != 1 || resp.Concurrency.Group != "host:h1:capacity" {
			t.Fatalf("plan admission block = %+v, want host:h1:capacity alone", resp.Concurrency)
		}
		if rows := f.slotRows(p.ID); len(rows) != 1 || rows[0].key != "host:h1:capacity" {
			t.Fatalf("plan slot rows = %+v, want host:h1:capacity alone", rows)
		}
	})
	t.Run("nil audit repository keeps the implement group", func(t *testing.T) {
		f := newSCPG(t, pgStore)
		st := f.impl()
		f.srv.cfg.AuditRepo = nil
		if resp := f.admitted(st, hostBody("h1")); resp.Concurrency == nil || resp.Concurrency.Group != "local-implement:h1" {
			t.Fatalf("admission block = %+v, want local-implement:h1", resp.Concurrency)
		}
	})
}

// TestOpenAPIDocumentsConcurrency pins the API contract doc to the surface:
// the optional body, the 409 code and the Stage concurrency schema.
func TestOpenAPIDocumentsConcurrency(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "api", "v0.openapi.yaml"))
	if err != nil {
		t.Fatalf("read openapi: %v", err)
	}
	doc := string(raw)
	for _, want := range []string{"concurrency_slot_queued", "StageConcurrency:", "HostDispatchRequest:", "awaiting_concurrency_slot", "held_dispatched_at", "admission_nonce"} {
		if !strings.Contains(doc, want) {
			t.Errorf("docs/api/v0.openapi.yaml does not document %q", want)
		}
	}
}
