package scopeamendment_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	artifactdb "github.com/kuhlman-labs/fishhawk/backend/internal/artifact/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	auditdb "github.com/kuhlman-labs/fishhawk/backend/internal/audit/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/decisionindex"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pglock"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/scopeamendment"
)

// harness bundles the repo plus a run + implement stage the
// amendments can hang off.
type harness struct {
	pool    *pgxpool.Pool
	repo    scopeamendment.Repository
	runRepo run.Repository
	runID   uuid.UUID
	stageID uuid.UUID
}

func newHarness(t *testing.T) harness {
	t.Helper()
	url := pgtest.NewURL(t)
	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("MigrateUp: %v", err)
	}
	pool, err := pgxpool.New(context.Background(), url)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)
	runRepo := run.NewPostgresRepository(pool)
	r, err := runRepo.CreateRun(context.Background(), run.CreateRunParams{
		Repo:          "kuhlman-labs/fishhawk",
		WorkflowID:    "feature_change",
		WorkflowSHA:   "deadbeef",
		TriggerSource: run.TriggerCLI,
	})
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	st, err := runRepo.CreateStage(context.Background(), run.CreateStageParams{
		RunID:        r.ID,
		Sequence:     1,
		Type:         run.StageTypeImplement,
		ExecutorKind: run.ExecutorAgent,
		ExecutorRef:  "fishhawk/runner@v1",
	})
	if err != nil {
		t.Fatalf("create stage: %v", err)
	}
	return harness{
		pool:    pool,
		repo:    scopeamendment.NewPostgresRepository(pool),
		runRepo: runRepo,
		runID:   r.ID,
		stageID: st.ID,
	}
}

func (h harness) create(t *testing.T, paths ...scopeamendment.PathEntry) *scopeamendment.Amendment {
	t.Helper()
	if len(paths) == 0 {
		paths = []scopeamendment.PathEntry{{Path: "backend/internal/server/extra.go", Operation: scopeamendment.OperationModify}}
	}
	a, err := h.repo.Create(context.Background(), scopeamendment.CreateParams{
		RunID:   h.runID,
		StageID: h.stageID,
		Paths:   paths,
		Reason:  "the seam needs this file",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	return a
}

func TestPostgres_Create_RoundTrips(t *testing.T) {
	h := newHarness(t)
	a := h.create(t,
		scopeamendment.PathEntry{Path: "a/b.go", Operation: scopeamendment.OperationModify},
		scopeamendment.PathEntry{Path: "c/new.go", Operation: scopeamendment.OperationCreate},
	)
	if a.ID == uuid.Nil {
		t.Error("ID is zero")
	}
	if a.Status != scopeamendment.StatusPending {
		t.Errorf("Status = %q, want pending", a.Status)
	}
	if a.RequestedAt.IsZero() {
		t.Error("RequestedAt zero")
	}
	got, err := h.repo.GetByID(context.Background(), a.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if len(got.Paths) != 2 || got.Paths[0].Path != "a/b.go" || got.Paths[1].Operation != scopeamendment.OperationCreate {
		t.Errorf("Paths round-trip mismatch: %+v", got.Paths)
	}
	if got.Reason != "the seam needs this file" {
		t.Errorf("Reason = %q", got.Reason)
	}
}

func TestPostgres_Create_RejectsInvalidPaths(t *testing.T) {
	h := newHarness(t)
	_, err := h.repo.Create(context.Background(), scopeamendment.CreateParams{
		RunID:   h.runID,
		StageID: h.stageID,
		Paths:   []scopeamendment.PathEntry{{Path: "../escape.go", Operation: scopeamendment.OperationModify}},
		Reason:  "r",
	})
	if err == nil {
		t.Fatal("Create with '..' path should error")
	}
}

func TestPostgres_ListByRun_OldestFirst(t *testing.T) {
	h := newHarness(t)
	first := h.create(t, scopeamendment.PathEntry{Path: "first.go", Operation: scopeamendment.OperationModify})
	second := h.create(t, scopeamendment.PathEntry{Path: "second.go", Operation: scopeamendment.OperationModify})

	items, err := h.repo.ListByRun(context.Background(), h.runID)
	if err != nil {
		t.Fatalf("ListByRun: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("len = %d, want 2", len(items))
	}
	if items[0].ID != first.ID || items[1].ID != second.ID {
		t.Errorf("order wrong: got [%s, %s], want [%s, %s]",
			items[0].ID, items[1].ID, first.ID, second.ID)
	}
	// Foreign run lists empty.
	empty, err := h.repo.ListByRun(context.Background(), uuid.New())
	if err != nil {
		t.Fatalf("ListByRun(foreign): %v", err)
	}
	if len(empty) != 0 {
		t.Errorf("foreign run returned %d rows", len(empty))
	}
}

func TestPostgres_CountByStage_StatusBlind(t *testing.T) {
	h := newHarness(t)
	a := h.create(t)
	h.create(t)
	// Deny the first — the count must still include it (budget bounds
	// operator interruptions, not approvals).
	if _, err := h.repo.Decide(context.Background(), scopeamendment.DecideParams{
		ID: a.ID, Status: scopeamendment.StatusDenied, Reason: "no", DecidedBy: "github:operator",
	}); err != nil {
		t.Fatalf("Decide: %v", err)
	}
	n, err := h.repo.CountByStage(context.Background(), h.stageID)
	if err != nil {
		t.Fatalf("CountByStage: %v", err)
	}
	if n != 2 {
		t.Errorf("count = %d, want 2 (denied rows still consume budget)", n)
	}
}

func TestPostgres_Decide_ApproveThenConflict(t *testing.T) {
	h := newHarness(t)
	a := h.create(t)
	decided, err := h.repo.Decide(context.Background(), scopeamendment.DecideParams{
		ID: a.ID, Status: scopeamendment.StatusApproved, Reason: "ok", DecidedBy: "github:operator",
	})
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if decided.Status != scopeamendment.StatusApproved {
		t.Errorf("Status = %q, want approved", decided.Status)
	}
	if decided.DecidedBy == nil || *decided.DecidedBy != "github:operator" {
		t.Errorf("DecidedBy = %v", decided.DecidedBy)
	}
	if decided.DecidedAt == nil {
		t.Error("DecidedAt nil after decision")
	}
	// Second decide → ErrAlreadyDecided.
	_, err = h.repo.Decide(context.Background(), scopeamendment.DecideParams{
		ID: a.ID, Status: scopeamendment.StatusDenied, Reason: "flip", DecidedBy: "github:other",
	})
	if !errors.Is(err, scopeamendment.ErrAlreadyDecided) {
		t.Errorf("err = %v, want ErrAlreadyDecided", err)
	}
}

func TestPostgres_Decide_NotFound(t *testing.T) {
	h := newHarness(t)
	_, err := h.repo.Decide(context.Background(), scopeamendment.DecideParams{
		ID: uuid.New(), Status: scopeamendment.StatusApproved, Reason: "r", DecidedBy: "github:operator",
	})
	if !errors.Is(err, scopeamendment.ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestPostgres_Decide_RejectsBadStatus(t *testing.T) {
	h := newHarness(t)
	a := h.create(t)
	_, err := h.repo.Decide(context.Background(), scopeamendment.DecideParams{
		ID: a.ID, Status: scopeamendment.StatusPending, Reason: "r", DecidedBy: "github:operator",
	})
	if err == nil {
		t.Fatal("Decide with status=pending should error")
	}
}

// --- #4127 lapse ---

// newRunStage creates a fresh run + implement stage on the harness pool.
func (h harness) newRunStage(t *testing.T) (uuid.UUID, uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	r, err := h.runRepo.CreateRun(ctx, run.CreateRunParams{
		Repo: "kuhlman-labs/fishhawk", WorkflowID: "feature_change", WorkflowSHA: "deadbeef", TriggerSource: run.TriggerCLI,
	})
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	return r.ID, h.newStage(t, r.ID, 1)
}

func (h harness) newStage(t *testing.T, runID uuid.UUID, seq int) uuid.UUID {
	t.Helper()
	st, err := h.runRepo.CreateStage(context.Background(), run.CreateStageParams{
		RunID: runID, Sequence: seq, Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "fishhawk/runner@v1",
	})
	if err != nil {
		t.Fatalf("create stage: %v", err)
	}
	return st.ID
}

func (h harness) createOn(t *testing.T, runID, stageID uuid.UUID, path string) *scopeamendment.Amendment {
	t.Helper()
	a, err := h.repo.Create(context.Background(), scopeamendment.CreateParams{
		RunID: runID, StageID: stageID, Reason: "needed",
		Paths: []scopeamendment.PathEntry{{Path: path, Operation: scopeamendment.OperationModify}},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	return a
}

func (h harness) get(t *testing.T, id uuid.UUID) *scopeamendment.Amendment {
	t.Helper()
	a, err := h.repo.GetByID(context.Background(), id)
	if err != nil {
		t.Fatalf("GetByID(%s): %v", id, err)
	}
	return a
}

// walk moves a stage through the given states with the run repository.
func (h harness) walk(t *testing.T, stageID uuid.UUID, states ...run.StageState) {
	t.Helper()
	for _, to := range states {
		var completion *run.StageCompletion
		if to == run.StageStateFailed {
			cat, reason := run.FailureB, "scope"
			completion = &run.StageCompletion{FailureCategory: &cat, FailureReason: &reason}
		}
		if _, err := h.runRepo.TransitionStage(context.Background(), stageID, to, completion); err != nil {
			t.Fatalf("stage → %s: %v", to, err)
		}
	}
}

type lapsedEntry struct {
	AmendmentID    string `json:"amendment_id"`
	StageID        string `json:"stage_id"`
	Trigger        string `json:"trigger"`
	DecisionReason string `json:"decision_reason"`
	Source         string `json:"source"`
}

func (h harness) lapsedEntries(t *testing.T, runID uuid.UUID) []lapsedEntry {
	t.Helper()
	entries, err := audit.NewPostgresRepository(h.pool).ListForRunByCategory(context.Background(), runID, scopeamendment.CategoryLapsed)
	if err != nil {
		t.Fatalf("ListForRunByCategory: %v", err)
	}
	out := make([]lapsedEntry, 0, len(entries))
	for _, e := range entries {
		var le lapsedEntry
		if err := json.Unmarshal(e.Payload, &le); err != nil {
			t.Fatalf("unmarshal lapsed payload: %v", err)
		}
		if e.ActorKind == nil || *e.ActorKind != audit.ActorSystem {
			t.Errorf("lapsed entry actor_kind = %v, want system", e.ActorKind)
		}
		out = append(out, le)
	}
	return out
}

func assertLapsed(t *testing.T, a *scopeamendment.Amendment, wantTrigger string) {
	t.Helper()
	if a.Status != scopeamendment.StatusLapsed {
		t.Errorf("amendment %s status = %q, want lapsed", a.ID, a.Status)
		return
	}
	if a.DecidedAt == nil {
		t.Errorf("amendment %s decided_at nil, want the lapse time", a.ID)
	}
	if a.DecidedBy != nil {
		t.Errorf("amendment %s decided_by = %q, want nil (no operator decided it)", a.ID, *a.DecidedBy)
	}
	if a.DecisionReason == nil || !strings.Contains(*a.DecisionReason, wantTrigger) {
		t.Errorf("amendment %s decision_reason = %v, want it to name %q", a.ID, a.DecisionReason, wantTrigger)
	}
}

// TestPostgres_LapseHooks_CrossBoundary is the end-to-end test of the #4127
// lapse rule (option b): run repo → InstallLapseHooks (the function fishhawkd
// calls) → scopeamendment repo → audit chain, on one pgtest database.
//
//   - a stage that SUCCEEDS lapses its pending request (one stage_terminal
//     entry);
//   - a stage that FAILS on a live run keeps its requests pending, and a
//     later approve lands and survives the retry (the fold reads approved
//     rows);
//   - that same run then CANCELLED lapses the remaining pending request (one
//     run_terminal entry) and leaves the approved one untouched.
//
// MECHANISM: with the hooks absent nothing else touches a row, so it stays
// pending and the lapsed assertions fail; with failed added to the lapsing
// stage states the failed-stage rows lapse and the "still pending" assertion
// fails.
func TestPostgres_LapseHooks_CrossBoundary(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if l := scopeamendment.InstallLapseHooks(h.runRepo, h.repo, slog.New(slog.NewTextHandler(io.Discard, nil))); l == nil {
		t.Fatal("InstallLapseHooks returned nil for the postgres repositories")
	}

	// (1) stage succeeds with an undecided request → lapsed.
	succeeded := h.create(t)
	h.walk(t, h.stageID, run.StageStateDispatched, run.StageStateRunning, run.StageStateSucceeded)
	assertLapsed(t, h.get(t, succeeded.ID), "stage succeeded")
	if got := h.lapsedEntries(t, h.runID); len(got) != 1 || got[0].AmendmentID != succeeded.ID.String() ||
		got[0].Source != scopeamendment.LapseSourceStageTerminal || got[0].Trigger != "stage succeeded" {
		t.Errorf("lapsed entries on the succeeded stage's run = %+v, want one stage_terminal entry for %s", got, succeeded.ID)
	}

	// (2) a stage that fails on a live run keeps its requests pending.
	liveRun, failedStage := h.newRunStage(t)
	if _, err := h.runRepo.TransitionRun(ctx, liveRun, run.StateRunning); err != nil {
		t.Fatalf("run → running: %v", err)
	}
	toApprove := h.createOn(t, liveRun, failedStage, "a.go")
	stillPending := h.createOn(t, liveRun, failedStage, "b.go")
	h.walk(t, failedStage, run.StageStateDispatched, run.StageStateRunning, run.StageStateFailed)
	for _, a := range []*scopeamendment.Amendment{toApprove, stillPending} {
		if got := h.get(t, a.ID); got.Status != scopeamendment.StatusPending || got.DecidedAt != nil {
			t.Errorf("amendment %s on a failed stage of a live run: status = %q decided_at = %v, want still pending", a.ID, got.Status, got.DecidedAt)
		}
	}
	if got := h.lapsedEntries(t, liveRun); len(got) != 0 {
		t.Errorf("lapsed entries after a stage failure on a live run = %+v, want none", got)
	}
	// ... and a late approval lands and survives the retry.
	approved, err := h.repo.Decide(ctx, scopeamendment.DecideParams{
		ID: toApprove.ID, Status: scopeamendment.StatusApproved, Reason: "ok", DecidedBy: "github:operator",
	})
	if err != nil || approved.Status != scopeamendment.StatusApproved {
		t.Fatalf("Decide(approve) on the failed stage's pending request = (%v, %v), want approved", approved, err)
	}
	if _, err := h.runRepo.RetryStage(ctx, failedStage, run.StageStatePending); err != nil {
		t.Fatalf("RetryStage(failed → pending): %v", err)
	}
	items, err := h.repo.ListByRun(ctx, liveRun)
	if err != nil {
		t.Fatalf("ListByRun: %v", err)
	}
	folded := 0
	for _, a := range items {
		if a.StageID == failedStage && a.Status == scopeamendment.StatusApproved {
			folded++
		}
	}
	if folded != 1 {
		t.Errorf("approved rows on the retried stage = %d, want 1 (the fold source)", folded)
	}

	// (3) that same run then cancelled → the remaining pending request lapses.
	if _, err := h.runRepo.TransitionRun(ctx, liveRun, run.StateCancelled); err != nil {
		t.Fatalf("run → cancelled: %v", err)
	}
	assertLapsed(t, h.get(t, stillPending.ID), "run cancelled")
	if got := h.get(t, toApprove.ID); got.Status != scopeamendment.StatusApproved || got.DecidedBy == nil || *got.DecidedBy != "github:operator" {
		t.Errorf("approved amendment after the run was cancelled = %+v, want it untouched", got)
	}
	if got := h.lapsedEntries(t, liveRun); len(got) != 1 || got[0].AmendmentID != stillPending.ID.String() ||
		got[0].Source != scopeamendment.LapseSourceRunTerminal || got[0].Trigger != "run cancelled" {
		t.Errorf("lapsed entries after the run was cancelled = %+v, want one run_terminal entry for %s", got, stillPending.ID)
	}
	// The first run's chain gained nothing from the second run's lapse.
	if got := h.lapsedEntries(t, h.runID); len(got) != 1 {
		t.Errorf("lapsed entries on the first run = %d, want still 1", len(got))
	}
}

// TestPostgres_Decide_LapsedRefused: a lapsed row refuses approve AND deny
// with ErrLapsed (not ErrAlreadyDecided), and the row is unchanged.
func TestPostgres_Decide_LapsedRefused(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.create(t)
	lapser := h.repo.(scopeamendment.Lapser)
	if _, err := lapser.LapseForStage(ctx, scopeamendment.LapseParams{
		StageID: h.stageID, Trigger: "stage succeeded", Source: scopeamendment.LapseSourceStageTerminal,
	}); err != nil {
		t.Fatalf("LapseForStage: %v", err)
	}
	before := h.get(t, a.ID)
	for _, status := range []scopeamendment.Status{scopeamendment.StatusApproved, scopeamendment.StatusDenied} {
		_, err := h.repo.Decide(ctx, scopeamendment.DecideParams{ID: a.ID, Status: status, Reason: "late", DecidedBy: "github:operator"})
		if !errors.Is(err, scopeamendment.ErrLapsed) || errors.Is(err, scopeamendment.ErrAlreadyDecided) {
			t.Errorf("Decide(%s) on a lapsed row: err = %v, want ErrLapsed (and not ErrAlreadyDecided)", status, err)
		}
	}
	after := h.get(t, a.ID)
	if after.Status != scopeamendment.StatusLapsed || after.DecidedBy != nil ||
		*after.DecisionReason != *before.DecisionReason || !after.DecidedAt.Equal(*before.DecidedAt) {
		t.Errorf("lapsed row after refused decides = %+v, want unchanged from %+v", after, before)
	}
}

// TestPostgres_LapseForStage_OnlyPendingRows: only the pending row lapses, the
// approved row is untouched, exactly one entry is written, and a repeat call
// lapses nothing and writes nothing.
func TestPostgres_LapseForStage_OnlyPendingRows(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	approved := h.create(t)
	if _, err := h.repo.Decide(ctx, scopeamendment.DecideParams{ID: approved.ID, Status: scopeamendment.StatusApproved, Reason: "ok", DecidedBy: "github:operator"}); err != nil {
		t.Fatalf("Decide: %v", err)
	}
	approvedBefore := h.get(t, approved.ID)
	pending := h.create(t)
	lapser := h.repo.(scopeamendment.Lapser)
	p := scopeamendment.LapseParams{StageID: h.stageID, Trigger: "stage cancelled", Source: scopeamendment.LapseSourceStageTerminal}
	lapsed, err := lapser.LapseForStage(ctx, p)
	if err != nil {
		t.Fatalf("LapseForStage: %v", err)
	}
	if len(lapsed) != 1 || lapsed[0].ID != pending.ID {
		t.Fatalf("lapsed = %+v, want only the pending row %s", lapsed, pending.ID)
	}
	assertLapsed(t, h.get(t, pending.ID), "stage cancelled")
	got := h.get(t, approved.ID)
	if got.Status != scopeamendment.StatusApproved || *got.DecisionReason != *approvedBefore.DecisionReason ||
		got.DecidedBy == nil || *got.DecidedBy != "github:operator" || !got.DecidedAt.Equal(*approvedBefore.DecidedAt) {
		t.Errorf("approved row after the lapse = %+v, want byte-unchanged from %+v", got, approvedBefore)
	}
	if n := len(h.lapsedEntries(t, h.runID)); n != 1 {
		t.Errorf("lapsed entries = %d, want 1", n)
	}
	again, err := lapser.LapseForStage(ctx, p)
	if err != nil || len(again) != 0 {
		t.Errorf("repeat LapseForStage = (%v, %v), want no rows", again, err)
	}
	if n := len(h.lapsedEntries(t, h.runID)); n != 1 {
		t.Errorf("lapsed entries after a repeat lapse = %d, want still 1", n)
	}
}

// TestPostgres_Lapse_RejectsBadParams covers the lapse input guards.
func TestPostgres_Lapse_RejectsBadParams(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.create(t)
	lapser := h.repo.(scopeamendment.Lapser)
	ok := scopeamendment.LapseParams{StageID: h.stageID, RunID: h.runID, Trigger: "stage succeeded", Source: scopeamendment.LapseSourceStageTerminal}
	cases := map[string]func() error{
		"stage: nil stage_id": func() error { p := ok; p.StageID = uuid.Nil; _, err := lapser.LapseForStage(ctx, p); return err },
		"run: nil run_id":     func() error { p := ok; p.RunID = uuid.Nil; _, err := lapser.LapseForRun(ctx, p); return err },
		"stage: blank trigger": func() error {
			p := ok
			p.Trigger = "  "
			_, err := lapser.LapseForStage(ctx, p)
			return err
		},
		"run: empty source": func() error { p := ok; p.Source = ""; _, err := lapser.LapseForRun(ctx, p); return err },
	}
	for name, call := range cases {
		if err := call(); err == nil {
			t.Errorf("%s: err = nil, want a refusal", name)
		}
	}
	if got := h.get(t, a.ID); got.Status != scopeamendment.StatusPending {
		t.Errorf("row after refused lapses = %q, want still pending", got.Status)
	}
}

// TestPostgres_LapseStranded_BackfillIdempotent reproduces the pre-#4127 data
// shape (stage/run states written with NO hooks installed) and pins the
// startup backfill: rows on succeeded/cancelled/superseded stages and on a
// cancelled run lapse, a failed stage on a live run and a running stage keep
// theirs, the issue's acceptance count reaches 0, and a second pass is a no-op.
func TestPostgres_LapseStranded_BackfillIdempotent(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	setStage := func(id uuid.UUID, state string) {
		t.Helper()
		if _, err := h.pool.Exec(ctx, `UPDATE stages SET state = $2 WHERE id = $1`, id, state); err != nil {
			t.Fatalf("seed stage state %s: %v", state, err)
		}
	}
	// Live run (h.runID, pending): one stage per state.
	type seeded struct {
		a       *scopeamendment.Amendment
		trigger string // "" = must stay pending
	}
	var rows []seeded
	for i, st := range []struct{ state, trigger string }{
		{"succeeded", "stage succeeded"},
		{"cancelled", "stage cancelled"},
		{"superseded", "stage superseded"},
		{"failed", ""},
		{"running", ""},
	} {
		stageID := h.newStage(t, h.runID, 10+i)
		setStage(stageID, st.state)
		rows = append(rows, seeded{h.createOn(t, h.runID, stageID, st.state+".go"), st.trigger})
	}
	// Cancelled run: its failed stage's row lapses on the RUN.
	deadRun, deadStage := h.newRunStage(t)
	setStage(deadStage, "failed")
	if _, err := h.pool.Exec(ctx, `UPDATE runs SET state = 'cancelled' WHERE id = $1`, deadRun); err != nil {
		t.Fatalf("seed run state: %v", err)
	}
	rows = append(rows, seeded{h.createOn(t, deadRun, deadStage, "dead.go"), "run cancelled"})

	lapser := h.repo.(scopeamendment.Lapser)
	n, err := lapser.LapseStranded(ctx)
	if err != nil {
		t.Fatalf("LapseStranded: %v", err)
	}
	if n != 4 {
		t.Errorf("LapseStranded = %d, want 4", n)
	}
	for _, r := range rows {
		got := h.get(t, r.a.ID)
		if r.trigger == "" {
			if got.Status != scopeamendment.StatusPending {
				t.Errorf("row %s (%s) status = %q, want still pending", r.a.ID, r.a.Paths[0].Path, got.Status)
			}
			continue
		}
		assertLapsed(t, got, r.trigger)
	}
	entries := append(h.lapsedEntries(t, h.runID), h.lapsedEntries(t, deadRun)...)
	if len(entries) != 4 {
		t.Errorf("lapsed entries = %d, want 4", len(entries))
	}
	for _, e := range entries {
		if e.Source != scopeamendment.LapseSourceStartupBackfill {
			t.Errorf("lapsed entry %+v source = %q, want startup_backfill", e, e.Source)
		}
	}
	var stale int
	if err := h.pool.QueryRow(ctx, `SELECT count(*) FROM scope_amendments sa
JOIN stages s ON s.id = sa.stage_id JOIN runs r ON r.id = sa.run_id
WHERE sa.status = 'pending' AND (s.state IN ('succeeded','cancelled','superseded') OR r.state IN ('succeeded','cancelled'))`).Scan(&stale); err != nil {
		t.Fatalf("acceptance count: %v", err)
	}
	if stale != 0 {
		t.Errorf("stale pending rows after the backfill = %d, want 0", stale)
	}
	again, err := lapser.LapseStranded(ctx)
	if err != nil || again != 0 {
		t.Errorf("second LapseStranded = (%d, %v), want (0, nil)", again, err)
	}
	if got := len(h.lapsedEntries(t, h.runID)) + len(h.lapsedEntries(t, deadRun)); got != 4 {
		t.Errorf("lapsed entries after a second pass = %d, want still 4", got)
	}
}

// TestPostgres_LapseHooks_FailedRunKeepsPending is the cross-boundary pin of
// the #4127 option-a ruling: a FAILED run does not lapse its requests, because
// fishhawk_retry_stage reopens it (server/retry.go, failed → running). It
// drives the exact path orchestrator.completeRun takes — the implement stage
// fails, then TransitionRun(run → failed) through the observer
// InstallLapseHooks installed — and asserts the request is still pending, a
// late approve lands, and the approved row survives RetryStage (failed →
// pending) plus the run reopen as the fold source.
//
// MECHANISM: with failed back in RunStateLapses the run-terminal observer
// lapses the row on run → failed, so the "still pending" assertion and the
// approve go RED.
func TestPostgres_LapseHooks_FailedRunKeepsPending(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if l := scopeamendment.InstallLapseHooks(h.runRepo, h.repo, slog.New(slog.NewTextHandler(io.Discard, nil))); l == nil {
		t.Fatal("InstallLapseHooks returned nil for the postgres repositories")
	}
	runID, stageID := h.newRunStage(t)
	if _, err := h.runRepo.TransitionRun(ctx, runID, run.StateRunning); err != nil {
		t.Fatalf("run → running: %v", err)
	}
	pending := h.createOn(t, runID, stageID, "a.go")
	h.walk(t, stageID, run.StageStateDispatched, run.StageStateRunning, run.StageStateFailed)
	// orchestrator.completeRun: a failed stage moves the run to failed.
	if _, err := h.runRepo.TransitionRun(ctx, runID, run.StateFailed); err != nil {
		t.Fatalf("run → failed: %v", err)
	}
	if got := h.get(t, pending.ID); got.Status != scopeamendment.StatusPending || got.DecidedAt != nil || got.DecisionReason != nil {
		t.Fatalf("amendment on a failed stage of a FAILED run: status = %q decided_at = %v decision_reason = %v, want still pending (a failed run is recoverable)",
			got.Status, got.DecidedAt, got.DecisionReason)
	}
	if got := h.lapsedEntries(t, runID); len(got) != 0 {
		t.Errorf("lapsed entries after run → failed = %+v, want none", got)
	}
	approved, err := h.repo.Decide(ctx, scopeamendment.DecideParams{
		ID: pending.ID, Status: scopeamendment.StatusApproved, Reason: "ok", DecidedBy: "github:operator",
	})
	if err != nil || approved.Status != scopeamendment.StatusApproved {
		t.Fatalf("Decide(approve) on a failed run's pending request = (%v, %v), want approved", approved, err)
	}
	// The fishhawk_retry_stage path: stage failed → pending, run failed → running.
	if _, err := h.runRepo.RetryStage(ctx, stageID, run.StageStatePending); err != nil {
		t.Fatalf("RetryStage(failed → pending): %v", err)
	}
	if _, err := h.runRepo.RetryRun(ctx, runID, run.StateRunning); err != nil {
		t.Fatalf("RetryRun(failed → running): %v", err)
	}
	items, err := h.repo.ListByRun(ctx, runID)
	if err != nil {
		t.Fatalf("ListByRun: %v", err)
	}
	folded := 0
	for _, a := range items {
		if a.ID == pending.ID && a.StageID == stageID && a.Status == scopeamendment.StatusApproved {
			folded++
		}
	}
	if folded != 1 {
		t.Errorf("approved rows on the retried stage = %d (items %+v), want 1 (the fold source)", folded, items)
	}
}

// TestPostgres_LapseStranded_FailedRunKeepsPending pins the backfill half of
// the #4127 option-a ruling: a pending row on a failed stage of a FAILED run
// is not lapsed by LapseStranded, while the same shape on a CANCELLED or
// SUCCEEDED run is. It also pins that the backfill's SQL run literal set
// agrees with RunStateLapses, the observer predicate.
//
// MECHANISM: with failed back in RunStateLapses the parity assertion goes
// RED; with 'failed' back in the SQL run literal set the failed run's row
// lapses and the "still pending" assertion goes RED.
func TestPostgres_LapseStranded_FailedRunKeepsPending(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	cases := []struct {
		runState   string
		wantLapsed bool
	}{
		{"failed", false},
		{"cancelled", true},
		{"succeeded", true},
	}
	seeded := make([]*scopeamendment.Amendment, len(cases))
	for i, c := range cases {
		runID, stageID := h.newRunStage(t)
		if _, err := h.pool.Exec(ctx, `UPDATE stages SET state = 'failed' WHERE id = $1`, stageID); err != nil {
			t.Fatalf("seed stage state: %v", err)
		}
		if _, err := h.pool.Exec(ctx, `UPDATE runs SET state = $2 WHERE id = $1`, runID, c.runState); err != nil {
			t.Fatalf("seed run state %s: %v", c.runState, err)
		}
		seeded[i] = h.createOn(t, runID, stageID, c.runState+".go")
	}
	n, err := h.repo.(scopeamendment.Lapser).LapseStranded(ctx)
	if err != nil {
		t.Fatalf("LapseStranded: %v", err)
	}
	if n != 2 {
		t.Errorf("LapseStranded = %d, want 2 (the cancelled and succeeded runs only)", n)
	}
	for i, c := range cases {
		if got := scopeamendment.RunStateLapses(c.runState); got != c.wantLapsed {
			t.Errorf("RunStateLapses(%q) = %v, want %v — the observer predicate (scopeamendment.go RunStateLapses) and the backfill's run literal set "+
				"(queries.sql + db/queries.sql.go ListStrandedPendingScopeAmendmentStages) must agree", c.runState, got, c.wantLapsed)
		}
		got := h.get(t, seeded[i].ID)
		if c.wantLapsed {
			assertLapsed(t, got, "run "+c.runState)
			continue
		}
		if got.Status != scopeamendment.StatusPending || got.DecidedAt != nil {
			t.Errorf("row on a failed stage of a %s run: status = %q decided_at = %v, want still pending", c.runState, got.Status, got.DecidedAt)
		}
	}
}

// TestPostgres_Lapse_AuditAppendFailureRollsBack pins lapse()'s
// one-transaction contract: a trigger makes the chained
// scope_amendment_lapsed INSERT fail AFTER the lapse UPDATE matched rows, and
// both lapse paths must surface the failure with every row still pending and
// no lapsed entry written.
//
// MECHANISM: run the UPDATE on r.pool instead of the transaction and the flip
// commits on its own — the rows read back lapsed (RED on the read-back, not
// on the error).
func TestPostgres_Lapse_AuditAppendFailureRollsBack(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	rows := []*scopeamendment.Amendment{h.create(t), h.create(t)}
	for _, ddl := range []string{
		`CREATE FUNCTION fail_lapsed_append() RETURNS trigger LANGUAGE plpgsql AS $$
		 BEGIN
		   IF NEW.category = 'scope_amendment_lapsed' THEN
		     RAISE EXCEPTION 'forced lapsed-append failure';
		   END IF;
		   RETURN NEW;
		 END $$`,
		`CREATE TRIGGER fail_lapsed_append BEFORE INSERT ON audit_entries
		   FOR EACH ROW EXECUTE FUNCTION fail_lapsed_append()`,
	} {
		if _, err := h.pool.Exec(ctx, ddl); err != nil {
			t.Fatalf("install failing trigger: %v\n%s", err, ddl)
		}
	}
	lapser := h.repo.(scopeamendment.Lapser)
	calls := map[string]func() ([]*scopeamendment.Amendment, error){
		"LapseForStage": func() ([]*scopeamendment.Amendment, error) {
			return lapser.LapseForStage(ctx, scopeamendment.LapseParams{StageID: h.stageID, Trigger: "stage succeeded", Source: scopeamendment.LapseSourceStageTerminal})
		},
		"LapseForRun": func() ([]*scopeamendment.Amendment, error) {
			return lapser.LapseForRun(ctx, scopeamendment.LapseParams{RunID: h.runID, Trigger: "run cancelled", Source: scopeamendment.LapseSourceRunTerminal})
		},
	}
	for name, call := range calls {
		lapsed, err := call()
		if err == nil || !strings.Contains(err.Error(), "forced lapsed-append failure") {
			t.Fatalf("%s under the failing trigger = (%v, %v), want the forced failure surfaced", name, lapsed, err)
		}
		if lapsed != nil {
			t.Errorf("%s returned rows %+v alongside the error, want nil", name, lapsed)
		}
		for _, a := range rows {
			if got := h.get(t, a.ID); got.Status != scopeamendment.StatusPending || got.DecidedAt != nil || got.DecisionReason != nil {
				t.Errorf("%s: row %s after the failed append: status = %q decided_at = %v decision_reason = %v, want still pending (the flip must roll back with the entry)",
					name, a.ID, got.Status, got.DecidedAt, got.DecisionReason)
			}
		}
		if got := h.lapsedEntries(t, h.runID); len(got) != 0 {
			t.Errorf("%s: lapsed entries after the failed append = %+v, want none", name, got)
		}
	}
}

// TestLapseOnTerminal_DetachedFromCallerCancel: both observer bodies lapse
// even when the caller's ctx is already cancelled. MECHANISM: a cancelled ctx
// makes pgx fail BeginFunc immediately, so without context.WithoutCancel the
// row stays pending.
func TestLapseOnTerminal_DetachedFromCallerCancel(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	lapser := h.repo.(scopeamendment.Lapser)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	onStage := h.create(t)
	scopeamendment.LapseOnStageTerminal(ctx, lapser, logger, h.stageID, string(run.StageStateSucceeded))
	assertLapsed(t, h.get(t, onStage.ID), "stage succeeded")

	runID, stageID := h.newRunStage(t)
	onRun := h.createOn(t, runID, stageID, "x.go")
	scopeamendment.LapseOnRunTerminal(ctx, lapser, logger, runID, string(run.StateCancelled))
	assertLapsed(t, h.get(t, onRun.ID), "run cancelled")
}

// fakeLapser records lapse calls and returns canned results.
type fakeLapser struct {
	stageCalls []scopeamendment.LapseParams
	runCalls   []scopeamendment.LapseParams
	rows       int
	stranded   int
	err        error
}

func (f *fakeLapser) result() ([]*scopeamendment.Amendment, error) {
	if f.err != nil {
		return nil, f.err
	}
	return make([]*scopeamendment.Amendment, f.rows), nil
}

func (f *fakeLapser) LapseForStage(_ context.Context, p scopeamendment.LapseParams) ([]*scopeamendment.Amendment, error) {
	f.stageCalls = append(f.stageCalls, p)
	return f.result()
}

func (f *fakeLapser) LapseForRun(_ context.Context, p scopeamendment.LapseParams) ([]*scopeamendment.Amendment, error) {
	f.runCalls = append(f.runCalls, p)
	return f.result()
}

func (f *fakeLapser) LapseStranded(context.Context) (int, error) { return f.stranded, f.err }

func bufLogger() (*slog.Logger, *strings.Builder) {
	var buf strings.Builder
	return slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})), &buf
}

// TestLapseOnTerminal_StateFilter pins rule (b) as narrowed by the #4127
// option-a ruling: a stage lapses its requests only on
// succeeded/cancelled/superseded — NOT on failed or a live state — and a run
// only on succeeded/cancelled — NOT on failed (fishhawk_retry_stage reopens a
// failed run) or a live state.
func TestLapseOnTerminal_StateFilter(t *testing.T) {
	ctx := context.Background()
	for state, want := range map[string]bool{
		"succeeded": true, "cancelled": true, "superseded": true,
		"failed": false, "running": false, "pending": false, "awaiting_approval": false,
	} {
		f := &fakeLapser{}
		scopeamendment.LapseOnStageTerminal(ctx, f, nil, uuid.New(), state)
		if got := len(f.stageCalls) == 1; got != want {
			t.Errorf("stage %s: lapsed = %v, want %v", state, got, want)
		}
		if want && (f.stageCalls[0].Trigger != "stage "+state || f.stageCalls[0].Source != scopeamendment.LapseSourceStageTerminal) {
			t.Errorf("stage %s: params = %+v, want trigger %q source stage_terminal", state, f.stageCalls[0], "stage "+state)
		}
	}
	for state, want := range map[string]bool{
		"succeeded": true, "cancelled": true, "failed": false, "running": false, "pending": false,
	} {
		f := &fakeLapser{}
		scopeamendment.LapseOnRunTerminal(ctx, f, nil, uuid.New(), state)
		if got := len(f.runCalls) == 1; got != want {
			t.Errorf("run %s: lapsed = %v, want %v", state, got, want)
		}
		if want && (f.runCalls[0].Trigger != "run "+state || f.runCalls[0].Source != scopeamendment.LapseSourceRunTerminal) {
			t.Errorf("run %s: params = %+v, want trigger %q source run_terminal", state, f.runCalls[0], "run "+state)
		}
	}
}

// TestLapseOnTerminal_LogsErrorsAndCounts: a lapse error is a WARN naming the
// stage/run id (never propagated, no panic); a non-zero lapse is an INFO.
func TestLapseOnTerminal_LogsErrorsAndCounts(t *testing.T) {
	ctx := context.Background()
	stageID, runID := uuid.New(), uuid.New()

	logger, buf := bufLogger()
	failing := &fakeLapser{err: errors.New("db down")}
	scopeamendment.LapseOnStageTerminal(ctx, failing, logger, stageID, "succeeded")
	scopeamendment.LapseOnRunTerminal(ctx, failing, logger, runID, "cancelled")
	out := buf.String()
	for _, want := range []string{"level=WARN", "stage_id=" + stageID.String(), "run_id=" + runID.String(), "db down", "startup backfill"} {
		if !strings.Contains(out, want) {
			t.Errorf("log %q missing %q", out, want)
		}
	}

	logger, buf = bufLogger()
	scopeamendment.LapseOnStageTerminal(ctx, &fakeLapser{rows: 2}, logger, stageID, "cancelled")
	if out := buf.String(); !strings.Contains(out, "level=INFO") || !strings.Contains(out, "lapsed=2") {
		t.Errorf("log after lapsing 2 rows = %q, want an INFO with lapsed=2", out)
	}
	logger, buf = bufLogger()
	scopeamendment.LapseOnStageTerminal(ctx, &fakeLapser{}, logger, stageID, "cancelled")
	if out := buf.String(); out != "" {
		t.Errorf("log after lapsing nothing = %q, want none", out)
	}
}

// TestInstallLapseHooks_WarnsOnMissingCapability: a repository lacking a
// capability is a WARN, never a silent no-op.
func TestInstallLapseHooks_WarnsOnMissingCapability(t *testing.T) {
	logger, buf := bufLogger()
	if l := scopeamendment.InstallLapseHooks(struct{}{}, struct{}{}, logger); l != nil {
		t.Errorf("InstallLapseHooks(non-Lapser) = %v, want nil", l)
	}
	if out := buf.String(); !strings.Contains(out, "level=WARN") || !strings.Contains(out, "Lapser capability") {
		t.Errorf("log = %q, want a WARN naming the Lapser capability", out)
	}

	logger, buf = bufLogger()
	f := &fakeLapser{}
	if l := scopeamendment.InstallLapseHooks(struct{}{}, f, logger); l != f {
		t.Errorf("InstallLapseHooks(non-observable run repo) = %v, want the lapser (the backfill still runs)", l)
	}
	for _, want := range []string{"StageTerminalObservable", "TerminalRunObservable"} {
		found := false
		for _, line := range strings.Split(buf.String(), "\n") {
			if strings.Contains(line, "level=WARN") && strings.Contains(line, want) {
				found = true
			}
		}
		if !found {
			t.Errorf("log = %q, want a WARN line naming %s", buf.String(), want)
		}
	}
}

// TestBackfillStranded_Logging: nil lapser is a no-op, an error is a WARN, a
// non-zero count is an INFO, zero logs nothing.
func TestBackfillStranded_Logging(t *testing.T) {
	ctx := context.Background()
	logger, buf := bufLogger()
	scopeamendment.BackfillStranded(ctx, nil, logger)
	scopeamendment.BackfillStranded(ctx, &fakeLapser{}, logger)
	if out := buf.String(); out != "" {
		t.Errorf("log for nil lapser / zero lapsed = %q, want none", out)
	}
	scopeamendment.BackfillStranded(ctx, &fakeLapser{stranded: 1, err: errors.New("one stage failed")}, logger)
	if out := buf.String(); !strings.Contains(out, "level=WARN") || !strings.Contains(out, "one stage failed") {
		t.Errorf("log after a failed backfill = %q, want a WARN with the error", out)
	}
	logger, buf = bufLogger()
	scopeamendment.BackfillStranded(ctx, &fakeLapser{stranded: 53}, logger)
	if out := buf.String(); !strings.Contains(out, "level=INFO") || !strings.Contains(out, "lapsed=53") {
		t.Errorf("log after lapsing 53 rows = %q, want an INFO with lapsed=53", out)
	}
}

// --- ListPendingWithStage (E85.2 / #4146) -------------------------------------

func (h harness) listPending(t *testing.T, lookback time.Duration, limit int) []scopeamendment.PendingWithStage {
	t.Helper()
	rows, err := scopeamendment.NewPendingLister(h.pool).ListPendingWithStage(context.Background(), lookback, limit)
	if err != nil {
		t.Fatalf("ListPendingWithStage(%s, %d): %v", lookback, limit, err)
	}
	return rows
}

func (h harness) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := h.pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func pendingIDs(rows []scopeamendment.PendingWithStage) []uuid.UUID {
	out := make([]uuid.UUID, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.ID)
	}
	return out
}

func TestPostgres_ListPendingWithStage_ReturnsStageStateAndDBNow(t *testing.T) {
	h := newHarness(t)
	a := h.create(t)
	st, err := h.runRepo.GetStage(context.Background(), h.stageID)
	if err != nil {
		t.Fatalf("GetStage: %v", err)
	}
	rows := h.listPending(t, time.Hour, 10)
	if len(rows) != 1 {
		t.Fatalf("rows = %+v, want the one pending amendment", rows)
	}
	r := rows[0]
	if r.ID != a.ID || r.RunID != h.runID || r.StageID != h.stageID || r.Status != scopeamendment.StatusPending {
		t.Errorf("row = %+v", r)
	}
	if r.StageState == nil || *r.StageState != string(st.State) {
		t.Errorf("StageState = %v, want %q", r.StageState, st.State)
	}
	if !r.RequestedAt.Equal(a.RequestedAt) {
		t.Errorf("RequestedAt = %s, want %s", r.RequestedAt, a.RequestedAt)
	}
	// Both are database timestamps: the read's now() is at or after the
	// insert's (one clock domain, #3048).
	if r.ObservedAt.IsZero() || r.ObservedAt.Before(r.RequestedAt) {
		t.Errorf("ObservedAt = %s, want the database now() at or after RequestedAt %s", r.ObservedAt, r.RequestedAt)
	}
}

func TestPostgres_ListPendingWithStage_ExcludesNonPendingRows(t *testing.T) {
	h := newHarness(t)
	pending, lapsed, denied, approved := h.create(t), h.create(t), h.create(t), h.create(t)
	h.exec(t, `UPDATE scope_amendments SET status = 'lapsed' WHERE id = $1`, lapsed.ID)
	for id, status := range map[uuid.UUID]scopeamendment.Status{denied.ID: scopeamendment.StatusDenied, approved.ID: scopeamendment.StatusApproved} {
		if _, err := h.repo.Decide(context.Background(), scopeamendment.DecideParams{ID: id, Status: status, Reason: "r", DecidedBy: "op"}); err != nil {
			t.Fatalf("Decide(%s): %v", status, err)
		}
	}
	rows := h.listPending(t, time.Hour, 10)
	if got := pendingIDs(rows); len(got) != 1 || got[0] != pending.ID {
		t.Errorf("ids = %v, want only the pending row %s (lapsed %s, denied %s, approved %s excluded)",
			got, pending.ID, lapsed.ID, denied.ID, approved.ID)
	}
}

func TestPostgres_ListPendingWithStage_LookbackExcludesOldRows(t *testing.T) {
	h := newHarness(t)
	fresh, old := h.create(t), h.create(t)
	h.exec(t, `UPDATE scope_amendments SET requested_at = now() - interval '8 days' WHERE id = $1`, old.ID)
	if got := pendingIDs(h.listPending(t, 7*24*time.Hour, 10)); len(got) != 1 || got[0] != fresh.ID {
		t.Errorf("7-day lookback ids = %v, want only the fresh row %s (the 8-day-old %s excluded)", got, fresh.ID, old.ID)
	}
	if got := pendingIDs(h.listPending(t, 9*24*time.Hour, 10)); len(got) != 2 {
		t.Errorf("9-day lookback ids = %v, want both rows", got)
	}
}

// TestPostgres_ListPendingWithStage_NewestFirst (condition 2): the scan is
// newest first, so a bounded page always holds the freshest rows.
func TestPostgres_ListPendingWithStage_NewestFirst(t *testing.T) {
	h := newHarness(t)
	oldest, middle, newest := h.create(t), h.create(t), h.create(t)
	h.exec(t, `UPDATE scope_amendments SET requested_at = now() - interval '3 minutes' WHERE id = $1`, oldest.ID)
	h.exec(t, `UPDATE scope_amendments SET requested_at = now() - interval '2 minutes' WHERE id = $1`, middle.ID)
	h.exec(t, `UPDATE scope_amendments SET requested_at = now() - interval '1 minute' WHERE id = $1`, newest.ID)
	if got := pendingIDs(h.listPending(t, time.Hour, 1)); len(got) != 1 || got[0] != newest.ID {
		t.Errorf("limit 1 ids = %v, want the newest row %s", got, newest.ID)
	}
	got := pendingIDs(h.listPending(t, time.Hour, 10))
	if want := []uuid.UUID{newest.ID, middle.ID, oldest.ID}; len(got) != 3 || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Errorf("ids = %v, want newest first %v", got, want)
	}
}

func TestPostgres_ListPendingWithStage_RejectsBadArgs(t *testing.T) {
	h := newHarness(t)
	lister := scopeamendment.NewPendingLister(h.pool)
	for _, tc := range []struct {
		name     string
		lookback time.Duration
		limit    int
		wantErr  string
	}{
		{"zero lookback", 0, 10, "lookback must be positive"},
		{"negative lookback", -time.Second, 10, "lookback must be positive"},
		{"zero limit", time.Hour, 0, "limit must be positive"},
		{"negative limit", time.Hour, -1, "limit must be positive"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := lister.ListPendingWithStage(context.Background(), tc.lookback, tc.limit)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("ListPendingWithStage(%s, %d) = (%v, %v), want an error naming %q", tc.lookback, tc.limit, rows, err, tc.wantErr)
			}
		})
	}
	t.Run("limit above int32 is clamped", func(t *testing.T) {
		h.create(t)
		rows, err := lister.ListPendingWithStage(context.Background(), time.Hour, math.MaxInt32+1)
		if err != nil || len(rows) != 1 {
			t.Errorf("ListPendingWithStage(1h, MaxInt32+1) = (%d rows, %v), want the one row", len(rows), err)
		}
	})
}

// TestPostgres_ScopeAmendmentsHasNoDeadlineColumn pins the premise of the ops
// monitor's window probe: scope_amendments stores no deadline, so the probe
// derives it from requested_at + the configured window. requested_at must be
// present, so a wrong table name cannot pass vacuously.
func TestPostgres_ScopeAmendmentsHasNoDeadlineColumn(t *testing.T) {
	h := newHarness(t)
	rows, err := h.pool.Query(context.Background(),
		`SELECT column_name FROM information_schema.columns WHERE table_name = 'scope_amendments'`)
	if err != nil {
		t.Fatalf("columns: %v", err)
	}
	defer rows.Close()
	cols := map[string]bool{}
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			t.Fatalf("scan: %v", err)
		}
		cols[c] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	if !cols["requested_at"] {
		t.Fatalf("scope_amendments columns %v lack requested_at", cols)
	}
	if cols["deadline"] {
		t.Errorf("scope_amendments has a deadline column: the ops monitor's derived deadline (requested_at + window, backend/internal/opsmonitor/README.md) must read it instead")
	}
}

func evidenceRequest(runID, stageID uuid.UUID) scopeamendment.CreateParams {
	return scopeamendment.CreateParams{
		RunID: runID, StageID: stageID, Reason: "include the coupled test",
		Paths: []scopeamendment.PathEntry{{Path: "  pkg/helper_test.go ", Operation: scopeamendment.OperationCreate}},
	}
}

func evidenceDecision(id uuid.UUID) scopeamendment.DecideParams {
	return scopeamendment.DecideParams{
		ID: id, Status: scopeamendment.StatusApproved, DecidedBy: "github:operator", Reason: "coupled test",
	}
}

func TestEvidenceTxRequiresTransaction(t *testing.T) {
	ctx := t.Context()
	id := uuid.New()
	request := evidenceRequest(uuid.New(), uuid.New())
	cases := []struct {
		name, op string
		call     func(pgx.Tx) error
	}{
		{"CreateTx", "scopeamendment: create", func(tx pgx.Tx) error { _, err := scopeamendment.CreateTx(ctx, tx, request); return err }},
		{"GetByIDTx", "scopeamendment: get", func(tx pgx.Tx) error { _, err := scopeamendment.GetByIDTx(ctx, tx, id); return err }},
		{"ListByRunTx", "scopeamendment: list", func(tx pgx.Tx) error { _, err := scopeamendment.ListByRunTx(ctx, tx, request.RunID); return err }},
		{"DecideTx", "scopeamendment: decide", func(tx pgx.Tx) error { _, err := scopeamendment.DecideTx(ctx, tx, evidenceDecision(id)); return err }},
		{"ListForStageTx", "list artifacts", func(tx pgx.Tx) error { _, err := artifact.ListForStageTx(ctx, tx, request.StageID); return err }},
		{"ListAllForRunByCategoryTx", "list audit entries by category", func(tx pgx.Tx) error {
			_, err := audit.ListAllForRunByCategoryTx(ctx, tx, request.RunID, "plan_reused_from")
			return err
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.call(nil); err == nil || err.Error() != tc.op+": a transaction is required" {
				t.Fatalf("nil transaction = %v, want early refusal from %s", err, tc.name)
			}
		})
	}
	t.Run("closed", func(t *testing.T) {
		tx, err := pgtest.NewPool(t).Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if err := tc.call(tx); !errors.Is(err, pgx.ErrTxClosed) {
					t.Fatalf("%s closed transaction = %v, want ErrTxClosed", tc.name, err)
				}
			})
		}
	})
}

// Observe the write before PostgreSQL normalizes timestamptz to an instant.
type decisionClockTx struct {
	pgx.Tx
	stamp time.Time
}

func (tx *decisionClockTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	for _, arg := range args {
		if at, ok := arg.(pgtype.Timestamptz); ok && at.Valid {
			tx.stamp = at.Time
		}
	}
	return tx.Tx.QueryRow(ctx, sql, args...)
}

func TestAmendmentTx(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	for _, name := range []string{
		"approved", "denied", "twice", "missing", "lapsed", "bad-status", "bad-path",
		"missing-run", "missing-stage", "other-run", "rollback", "commit", "malformed",
	} {
		t.Run(name, func(t *testing.T) {
			runID, stageID := h.newRunStage(t)
			tx, err := h.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			p := evidenceRequest(runID, stageID)
			var refusal string
			switch name {
			case "missing-run":
				p.RunID = uuid.Nil
				refusal = "scopeamendment: run_id required"
			case "missing-stage":
				p.StageID = uuid.Nil
				refusal = "scopeamendment: stage_id required"
			case "bad-path":
				p.Paths[0].Path = "../escape.go"
				refusal = "scopeamendment: path \"../escape.go\" must not contain '..'"
			case "missing":
				id := uuid.New()
				if _, err := scopeamendment.GetByIDTx(ctx, tx, id); !errors.Is(err, scopeamendment.ErrNotFound) {
					t.Fatalf("missing get = %v, want ErrNotFound", err)
				}
				if _, err := scopeamendment.DecideTx(ctx, tx, evidenceDecision(id)); !errors.Is(err, scopeamendment.ErrNotFound) {
					t.Fatalf("missing decision = %v, want ErrNotFound", err)
				}
				return
			}
			a, err := scopeamendment.CreateTx(ctx, tx, p)
			if refusal != "" {
				if err == nil || err.Error() != refusal || a != nil {
					t.Fatalf("create = %+v, %v, want %s", a, err, refusal)
				}
				return
			}
			if err != nil || a == nil || a.ID == uuid.Nil || a.RunID != runID || a.StageID != stageID ||
				a.Status != scopeamendment.StatusPending || a.RequestedAt.IsZero() || a.Reason != p.Reason ||
				len(a.Paths) != 1 || a.Paths[0].Path != "pkg/helper_test.go" || a.Paths[0].Operation != scopeamendment.OperationCreate {
				t.Fatalf("normalized pending request = %+v, %v", a, err)
			}
			d := evidenceDecision(a.ID)
			switch name {
			case "denied":
				d.Status = scopeamendment.StatusDenied
			case "bad-status":
				d.Status = scopeamendment.StatusPending
				_, err := scopeamendment.DecideTx(ctx, tx, d)
				if err == nil || err.Error() != `scopeamendment: decision status must be "approved" or "denied", got "pending"` {
					t.Fatalf("invalid status = %v, want decision status refusal", err)
				}
				got, err := scopeamendment.GetByIDTx(ctx, tx, a.ID)
				if err != nil || !reflect.DeepEqual(got, a) {
					t.Fatalf("invalid decision changed request: %+v, %v", got, err)
				}
				return
			case "lapsed":
				if _, err := tx.Exec(ctx, `UPDATE scope_amendments SET status='lapsed', decided_at=now(),
					decision_reason='lapsed undecided: stage succeeded before an operator decision' WHERE id=$1`, a.ID); err != nil {
					t.Fatal(err)
				}
				if _, err := scopeamendment.DecideTx(ctx, tx, d); !errors.Is(err, scopeamendment.ErrLapsed) {
					t.Fatalf("uncommitted lapse = %v, want ErrLapsed", err)
				}
				got, err := scopeamendment.GetByIDTx(ctx, tx, a.ID)
				if err != nil || got == nil || got.Status != scopeamendment.StatusLapsed || got.DecidedBy != nil || got.DecidedAt == nil {
					t.Fatalf("lapse overwritten: %+v, %v", got, err)
				}
				return
			case "malformed":
				// A read failure during conflict classification retains the pool's ErrNotFound fallback.
				if _, err := tx.Exec(ctx, `UPDATE scope_amendments SET paths='{}', status='denied',
					decision_reason='no', decided_by='operator', decided_at=now() WHERE id=$1`, a.ID); err != nil {
					t.Fatal(err)
				}
				var decode *json.UnmarshalTypeError
				if _, err := scopeamendment.GetByIDTx(ctx, tx, a.ID); !errors.As(err, &decode) {
					t.Fatalf("get malformed paths = %v", err)
				}
				if _, err := scopeamendment.ListByRunTx(ctx, tx, runID); !errors.As(err, &decode) {
					t.Fatalf("list malformed paths = %v", err)
				}
				if _, err := scopeamendment.DecideTx(ctx, tx, d); !errors.Is(err, scopeamendment.ErrNotFound) {
					t.Fatalf("fallback = %v, want ErrNotFound", err)
				}
				return
			}
			clock := &decisionClockTx{Tx: tx}
			decided, err := scopeamendment.DecideTx(ctx, clock, d)
			if err != nil || decided == nil || decided.ID != a.ID || decided.Status != d.Status ||
				decided.DecidedBy == nil || *decided.DecidedBy != d.DecidedBy || decided.DecisionReason == nil ||
				*decided.DecisionReason != d.Reason || decided.DecidedAt == nil || clock.stamp.Location() != time.UTC ||
				!decided.DecidedAt.Equal(clock.stamp.Truncate(time.Microsecond)) || clock.stamp.IsZero() {
				t.Fatalf("decision = %+v, %v, UTC write = %v", decided, err, clock.stamp)
			}
			if name == "twice" {
				d.Status = scopeamendment.StatusDenied
				d.DecidedBy = "github:other"
				if _, err := scopeamendment.DecideTx(ctx, tx, d); !errors.Is(err, scopeamendment.ErrAlreadyDecided) {
					t.Errorf("second decision = %v, want ErrAlreadyDecided", err)
				}
			}
			got, err := scopeamendment.GetByIDTx(ctx, tx, a.ID)
			if err != nil || !reflect.DeepEqual(got, decided) {
				t.Fatalf("get after decision = %+v, %v, want %+v", got, err, decided)
			}
			if name == "other-run" {
				checkAmendmentOrder(t, tx, h, a)
				return
			}
			list, err := scopeamendment.ListByRunTx(ctx, tx, runID)
			if err != nil || len(list) != 1 || !reflect.DeepEqual(list[0], decided) {
				t.Fatalf("transaction list = %+v, %v, want decision", list, err)
			}
			if _, err := h.repo.GetByID(ctx, a.ID); !errors.Is(err, scopeamendment.ErrNotFound) {
				t.Fatalf("outside before commit = %v", err)
			}
			if name == "rollback" {
				if err := tx.Rollback(ctx); err != nil {
					t.Fatal(err)
				}
				if _, err := h.repo.GetByID(ctx, a.ID); !errors.Is(err, scopeamendment.ErrNotFound) {
					t.Fatalf("outside after rollback = %v", err)
				}
				return
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if got, err := h.repo.GetByID(ctx, a.ID); err != nil || !reflect.DeepEqual(got, decided) {
				t.Fatalf("committed get = %+v, %v", got, err)
			}
			if got, err := h.repo.ListByRun(ctx, runID); err != nil || !reflect.DeepEqual(got, list) {
				t.Fatalf("committed list = %+v, %v", got, err)
			}
		})
	}
}

func checkAmendmentOrder(t *testing.T, tx pgx.Tx, h harness, last *scopeamendment.Amendment) {
	t.Helper()
	// Oppose insertion order and UUID order for the tie. The earlier pair
	// must also precede the original request regardless of its random ID.
	low := uuid.MustParse("ffffffff-ffff-ffff-ffff-fffffffffffe")
	high := uuid.MustParse("ffffffff-ffff-ffff-ffff-ffffffffffff")
	_, err := tx.Exec(t.Context(), `INSERT INTO scope_amendments (id,run_id,stage_id,paths,reason,requested_at)
		VALUES ($1,$3,$4,'[]','high',now()-interval '1 day'),
		       (gen_random_uuid(),$5,$6,'[]','foreign',now()),
		       ($2,$3,$4,'[]','low',now()-interval '1 day')`, high, low, last.RunID, last.StageID, h.runID, h.stageID)
	if err != nil {
		t.Fatal(err)
	}
	got, err := scopeamendment.ListByRunTx(t.Context(), tx, last.RunID)
	if err != nil || len(got) != 3 || got[0].ID != low || got[1].ID != high || got[2].ID != last.ID ||
		!got[0].RequestedAt.Equal(got[1].RequestedAt) || !got[1].RequestedAt.Before(got[2].RequestedAt) {
		t.Fatalf("list = %+v, %v, want only target in (requested_at,id) order", got, err)
	}
}

func TestEvidenceDecisionCategories(t *testing.T) {
	for category, want := range map[string]bool{
		"scope_amendment_decided":         true,
		"scope_amendment_refused":         false,
		"plan_reused_from":                false,
		"reviewer_capability_unavailable": false,
		"run_rejected_misconfigured":      false,
	} {
		if got := decisionindex.IsDecisionBearing(category); got != want {
			t.Errorf("IsDecisionBearing(%q) = %t, want %t", category, got, want)
		}
	}
}

// One statement observes all stores and both heads at the same snapshot
// in a fresh test database. A partial commit changes at least one field.
type evidenceState struct {
	runs, stages, plans, approved, amendments, entries int
	runHead, globalHead                                string
}

func readEvidence(ctx context.Context, db auditdb.DBTX, account uuid.UUID) (evidenceState, error) {
	var s evidenceState
	err := db.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM runs),
		(SELECT count(*) FROM stages),
		(SELECT count(*) FROM artifacts),
		(SELECT count(*) FROM scope_amendments WHERE status='approved'),
		(SELECT count(*) FROM scope_amendments),
		(SELECT count(*) FROM audit_entries),
		COALESCE((SELECT entry_hash FROM audit_entries WHERE run_id IS NOT NULL ORDER BY sequence DESC LIMIT 1),''),
		COALESCE((SELECT entry_hash FROM audit_entries WHERE run_id IS NULL AND account_id=$1 ORDER BY sequence DESC LIMIT 1),'')`,
		account).Scan(&s.runs, &s.stages, &s.plans, &s.approved, &s.amendments, &s.entries, &s.runHead, &s.globalHead)
	return s, err
}

func checkEvidenceDB(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestEvidenceTransaction(t *testing.T) {
	for _, outcome := range []string{"commit", "abort", "append-fault"} {
		t.Run(outcome, func(t *testing.T) {
			pool := pgtest.NewPool(t)
			ctx := t.Context()
			account := uuid.New()
			_, err := pool.Exec(ctx, `INSERT INTO accounts(id,account_key) VALUES ($1,'evidence')`, account)
			checkEvidenceDB(t, err)
			repo := audit.NewPostgresRepository(pool)
			at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			actor, subject := audit.ActorUser, "github:operator"
			global := audit.GlobalChainAppendParams{AccountID: &account, Category: "reviewer_capability_unavailable",
				Timestamp: at, ActorKind: &actor, ActorSubject: &subject, Payload: json.RawMessage(`{"provider":"first"}`)}
			seed, err := repo.AppendGlobalChained(ctx, global)
			checkEvidenceDB(t, err)
			// A newer global entry in another partition cannot be our predecessor.
			_, err = repo.AppendGlobalChained(ctx, audit.GlobalChainAppendParams{Timestamp: at, Category: global.Category, Payload: global.Payload})
			checkEvidenceDB(t, err)
			before := evidenceState{entries: 2, globalHead: seed.EntryHash}
			observer, err := pool.Acquire(ctx)
			checkEvidenceDB(t, err)
			defer observer.Release()

			// The observer belongs to the harness. Neither callback checks out a
			// connection or runs any SQL outside the supplied transaction.
			probe, stop := context.WithCancel(ctx)
			ready, done := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(done)
				select {
				case <-probe.Done():
					return
				case <-ready:
					if got, err := readEvidence(probe, observer, account); err != nil || got != before {
						t.Errorf("visible before completion: %+v, %v, want %+v", got, err, before)
					}
				}
			}()
			defer func() { stop(); <-done }()
			abort := errors.New("abort staged evidence")
			var staged evidenceState
			err = pglock.WithTxAttempt(ctx, pool, pglock.BudgetFor(pool), pglock.Options{Name: t.Name(), FnTimeout: 3 * time.Second},
				func(context.Context, pgx.Tx) (bool, error) { return true, nil },
				func(ctx context.Context, tx pgx.Tx) error {
					last := stageRunEvidence(t, ctx, tx, account, at)
					global.Timestamp = at.Add(time.Minute)
					appended := stageGlobalEvidence(t, ctx, tx, global, seed)
					staged = evidenceState{runs: 1, stages: 2, plans: 1, approved: 1, amendments: 1, entries: 5, runHead: last.EntryHash, globalHead: appended.EntryHash}
					if inside, err := readEvidence(ctx, tx, account); err != nil || inside != staged {
						t.Fatalf("staged evidence = %+v, %v, want %+v", inside, err, staged)
					}
					close(ready)
					select {
					case <-done:
					case <-ctx.Done():
						return ctx.Err()
					}
					switch outcome {
					case "abort":
						return abort
					case "append-fault":
						bad := audit.ActorKind("invalid")
						global.ActorKind = &bad
						_, err := audit.AppendGlobalChainedTx(ctx, tx, global)
						return err
					}
					return nil
				})
			want := before
			switch outcome {
			case "commit":
				checkEvidenceDB(t, err)
				want = staged
			case "abort":
				if !errors.Is(err, abort) {
					t.Fatalf("abort = %v, want staged abort", err)
				}
			case "append-fault":
				var pgErr *pgconn.PgError
				if !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.ConstraintName != "audit_entries_actor_kind_check" {
					t.Fatalf("last append = %v, want actor constraint violation", err)
				}
			}
			if after, err := readEvidence(ctx, observer, account); err != nil || after != want {
				t.Fatalf("durable evidence = %+v, %v, want %+v", after, err, want)
			}
		})
	}
}

// stageRunEvidence consumes the uncommitted plan and decision as the
// provenance payload, then reads the linked entry on the same transaction.
func stageRunEvidence(t *testing.T, ctx context.Context, tx pgx.Tx, account uuid.UUID, at time.Time) *audit.Entry {
	t.Helper()
	actor, subject := audit.ActorUser, "github:operator"
	checkEvidenceDB(t, postgres.SetTenant(ctx, tx, account.String()))
	r, err := run.CreateRunTx(ctx, tx, run.CreateRunParams{Repo: "acme/app", WorkflowID: "change", WorkflowSHA: "abc", TriggerSource: run.TriggerCLI})
	checkEvidenceDB(t, err)
	// CreateRun does not assign a tenant. Seed the account stamp explicitly.
	_, err = tx.Exec(ctx, "UPDATE runs SET account_id=$1 WHERE id=$2", account, r.ID)
	checkEvidenceDB(t, err)
	stage := func(seq int, typ run.StageType) uuid.UUID {
		s, err := run.CreateStageTx(ctx, tx, run.CreateStageParams{RunID: r.ID, Sequence: seq, Type: typ, ExecutorKind: run.ExecutorAgent, ExecutorRef: "runner"})
		checkEvidenceDB(t, err)
		return s.ID
	}
	plan, impl := stage(1, run.StageTypePlan), stage(2, run.StageTypeImplement)
	version := "standard_v1"
	planRow, err := artifactdb.New(tx).CreateArtifact(ctx, artifactdb.CreateArtifactParams{
		ID: uuid.New(), StageID: plan, Kind: string(artifact.KindPlan), SchemaVersion: &version,
		Content: []byte(`{"summary":"coupled test"}`), ContentHash: "plan-hash"})
	checkEvidenceDB(t, err)
	plans, err := artifact.ListForStageTx(ctx, tx, plan)
	checkEvidenceDB(t, err)
	if len(plans) != 1 || plans[0].ID != planRow.ID || plans[0].ContentHash != planRow.ContentHash {
		t.Fatalf("transaction plan = %+v, want %s", plans, planRow.ID)
	}
	a, err := scopeamendment.CreateTx(ctx, tx, evidenceRequest(r.ID, impl))
	checkEvidenceDB(t, err)
	approved, err := scopeamendment.DecideTx(ctx, tx, evidenceDecision(a.ID))
	checkEvidenceDB(t, err)
	got, err := scopeamendment.GetByIDTx(ctx, tx, a.ID)
	checkEvidenceDB(t, err)
	list, err := scopeamendment.ListByRunTx(ctx, tx, r.ID)
	checkEvidenceDB(t, err)
	if approved == nil || approved.Status != scopeamendment.StatusApproved || !reflect.DeepEqual(got, approved) || len(list) != 1 || !reflect.DeepEqual(list[0], approved) {
		t.Fatalf("transaction amendment = %+v, list = %+v", got, list)
	}
	first, err := audit.AppendChainedTx(ctx, tx, audit.ChainAppendParams{
		RunID: r.ID, StageID: &plan, Category: "plan_generated", Timestamp: at, Payload: json.RawMessage(`{}`)})
	checkEvidenceDB(t, err)
	payload := map[string]uuid.UUID{"plan_artifact_id": plans[0].ID, "amendment_id": got.ID}
	body, err := json.Marshal(payload)
	checkEvidenceDB(t, err)
	at = at.Add(time.Minute)
	last, err := audit.AppendChainedTx(ctx, tx, audit.ChainAppendParams{
		RunID: r.ID, StageID: &impl, Category: "plan_reused_from", Timestamp: at,
		ActorKind: &actor, ActorSubject: &subject, Payload: body})
	checkEvidenceDB(t, err)
	entries, err := audit.ListAllForRunByCategoryTx(ctx, tx, r.ID, "plan_reused_from")
	checkEvidenceDB(t, err)
	if len(entries) != 1 {
		t.Fatalf("transaction provenance count = %d, want 1", len(entries))
	}
	entry := entries[0]
	var decoded map[string]uuid.UUID
	if entry.Category != "plan_reused_from" || entry.ID != last.ID || entry.Sequence <= first.Sequence || entry.RunID == nil || *entry.RunID != r.ID ||
		entry.StageID == nil || *entry.StageID != impl || entry.AccountID == nil || *entry.AccountID != account ||
		entry.PrevHash == nil || *entry.PrevHash != first.EntryHash || first.PrevHash != nil ||
		entry.ActorKind == nil || *entry.ActorKind != actor || entry.ActorSubject == nil || *entry.ActorSubject != subject ||
		!entry.Timestamp.Equal(at) || json.Unmarshal(entry.Payload, &decoded) != nil || !reflect.DeepEqual(decoded, payload) {
		t.Fatalf("run chain evidence = %+v", entry)
	}
	return last
}

func stageGlobalEvidence(t *testing.T, ctx context.Context, tx pgx.Tx, global audit.GlobalChainAppendParams, seed *audit.Entry) *audit.Entry {
	t.Helper()

	global.Payload = json.RawMessage(`{"provider":"second"}`)
	appended, err := audit.AppendGlobalChainedTx(ctx, tx, global)
	checkEvidenceDB(t, err)
	head, err := auditdb.New(tx).GetLastGlobalAuditEntryForAccount(ctx, global.AccountID)
	checkEvidenceDB(t, err)
	var diagnostic map[string]string
	if head.ID != appended.ID || head.Sequence <= seed.Sequence || head.RunID != nil || head.StageID != nil || head.AccountID == nil || *head.AccountID != *global.AccountID ||
		head.Category != global.Category || head.PrevHash == nil || *head.PrevHash != seed.EntryHash ||
		head.ActorKind == nil || *head.ActorKind != string(*global.ActorKind) || head.ActorSubject == nil || *head.ActorSubject != *global.ActorSubject ||
		!head.Ts.Time.Equal(global.Timestamp) || json.Unmarshal(head.Payload, &diagnostic) != nil || diagnostic["provider"] != "second" {
		t.Fatalf("global chain evidence = %+v", head)
	}
	return appended
}
