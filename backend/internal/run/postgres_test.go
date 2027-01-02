package run_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pglock"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// makeRun is a small helper that creates a run with sensible defaults.
func makeRun(t *testing.T, repo run.Repository) *run.Run {
	t.Helper()
	r, err := repo.CreateRun(context.Background(), run.CreateRunParams{
		Repo:          "kuhlman-labs/fishhawk",
		WorkflowID:    "feature_change",
		WorkflowSHA:   "deadbeef",
		TriggerSource: run.TriggerCLI,
	})
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	return r
}

func makeStage(t *testing.T, repo run.Repository, runID uuid.UUID, seq int) *run.Stage {
	t.Helper()
	s, err := repo.CreateStage(context.Background(), run.CreateStageParams{
		RunID:        runID,
		Sequence:     seq,
		Type:         run.StageTypePlan,
		ExecutorKind: run.ExecutorAgent,
		ExecutorRef:  "claude-code",
	})
	if err != nil {
		t.Fatalf("create stage: %v", err)
	}
	return s
}

// TestCreateRun_PersistsWorkingDir pins the working_dir binding (E66.42 /
// #2482) across all THREE Run read paths — CreateRun's own return, GetRun, and
// ListRuns — against a real Postgres. The three reads hit three different sqlc
// expansion sites, so a column-list/scan positional mismatch in the hand-edited
// db/queries.sql.go (which would silently mis-bind two adjacent TEXT columns)
// surfaces here as a wrong string, not a compile error.
func TestCreateRun_PersistsWorkingDir(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()

	const wd = "/Users/dev/src/fishhawk"
	created, err := repo.CreateRun(ctx, run.CreateRunParams{
		Repo:          "kuhlman-labs/fishhawk",
		WorkflowID:    "feature_change",
		WorkflowSHA:   "deadbeef",
		TriggerSource: run.TriggerCLI,
		RunnerKind:    run.RunnerKindLocal,
		WorkingDir:    wd,
	})
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	if created.WorkingDir != wd {
		t.Errorf("CreateRun returned WorkingDir = %q, want %q", created.WorkingDir, wd)
	}

	got, err := repo.GetRun(ctx, created.ID)
	if err != nil {
		t.Fatalf("get run: %v", err)
	}
	if got.WorkingDir != wd {
		t.Errorf("GetRun returned WorkingDir = %q, want %q", got.WorkingDir, wd)
	}

	list, err := repo.ListRuns(ctx, run.ListRunsFilter{Repo: "kuhlman-labs/fishhawk", Limit: 100})
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}
	var found bool
	for _, r := range list {
		if r.ID == created.ID {
			found = true
			if r.WorkingDir != wd {
				t.Errorf("ListRuns returned WorkingDir = %q, want %q", r.WorkingDir, wd)
			}
		}
	}
	if !found {
		t.Fatalf("ListRuns did not return the created run %s", created.ID)
	}

	// An unbound run reads back "" through the same three paths (the migration
	// 0065 '' default), not a spurious value from a shifted column.
	unbound, err := repo.CreateRun(ctx, run.CreateRunParams{
		Repo:          "kuhlman-labs/fishhawk",
		WorkflowID:    "feature_change",
		WorkflowSHA:   "deadbeef",
		TriggerSource: run.TriggerCLI,
	})
	if err != nil {
		t.Fatalf("create unbound run: %v", err)
	}
	if unbound.WorkingDir != "" {
		t.Errorf("unbound CreateRun WorkingDir = %q, want \"\"", unbound.WorkingDir)
	}
	gotUnbound, err := repo.GetRun(ctx, unbound.ID)
	if err != nil {
		t.Fatalf("get unbound run: %v", err)
	}
	if gotUnbound.WorkingDir != "" {
		t.Errorf("unbound GetRun WorkingDir = %q, want \"\"", gotUnbound.WorkingDir)
	}
}

// TestPostgres_AccountID_RoundTrip exercises migration 0055's nullable
// runs.account_id (ADR-057 / E44.5): a run bound to a tenant account reads its
// account back through GetRun AND the GetRunAccountID capability, while an
// untenanted (NULL) run surfaces "". CreateRun does not set account_id (the
// backfill/writer lands in a later child), so the binding is a raw UPDATE.
func TestPostgres_AccountID_RoundTrip(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()

	plain := makeRun(t, repo)
	if plain.AccountID != "" {
		t.Errorf("untenanted AccountID = %q, want empty", plain.AccountID)
	}

	acctID := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO accounts (id, account_key) VALUES ($1, $2)`,
		acctID, "acct-"+acctID.String()[:8]); err != nil {
		t.Fatalf("insert account: %v", err)
	}
	tenanted := makeRun(t, repo)
	if _, err := pool.Exec(ctx, `UPDATE runs SET account_id = $1 WHERE id = $2`, acctID, tenanted.ID); err != nil {
		t.Fatalf("bind account: %v", err)
	}

	got, err := repo.GetRun(ctx, tenanted.ID)
	if err != nil {
		t.Fatalf("get run: %v", err)
	}
	if got.AccountID != acctID.String() {
		t.Errorf("GetRun AccountID = %q, want %q", got.AccountID, acctID.String())
	}

	// Called straight through the run.Repository value: GetRunAccountID is a
	// REQUIRED interface method since E44.11 / #2074, so satisfaction is
	// COMPILER-enforced and the old runtime type assertion (with its t.Fatal)
	// can no longer fail — it is replaced by this direct call.
	acct, err := repo.GetRunAccountID(ctx, tenanted.ID)
	if err != nil {
		t.Fatalf("get run account id: %v", err)
	}
	if acct != acctID.String() {
		t.Errorf("GetRunAccountID = %q, want %q", acct, acctID.String())
	}
	acctPlain, err := repo.GetRunAccountID(ctx, plain.ID)
	if err != nil {
		t.Fatalf("get run account id (untenanted): %v", err)
	}
	if acctPlain != "" {
		t.Errorf("untenanted GetRunAccountID = %q, want empty", acctPlain)
	}
	if _, err := repo.GetRunAccountID(ctx, uuid.New()); !errors.Is(err, run.ErrNotFound) {
		t.Errorf("GetRunAccountID(missing) err = %v, want ErrNotFound", err)
	}
}

// TestPostgres_AccountID_PopulatedOnEveryRunReturningPath pins the runtime
// effect of the E45.22 / #2043 sqlc regeneration recorded in #2880: account_id
// is scanned on EVERY Run-returning query, not only GetRun / ListRuns. One
// subtest per path — the state-writing ones (TransitionRun and RetryRun via
// UpdateRunState, SetRunPullRequestURL, AddRunCost,
// SetRunPredictedRuntimeMinutes) and the read paths (GetRunByIdempotencyKey,
// ListRuns) — so a single RETURNING/SELECT list missing the column names its
// query. An untenanted control walks the same paths and still reads "".
// Binding is a raw UPDATE, as in TestPostgres_AccountID_RoundTrip: CreateRun
// does not set account_id (#1830 NULL-allow window).
func TestPostgres_AccountID_PopulatedOnEveryRunReturningPath(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()
	// AddRunCost / SetRunPredictedRuntimeMinutes are optional capabilities the
	// handlers type-assert on the concrete repo (costRepo / predictionRepo
	// below), not run.Repository methods.
	cr, ok := repo.(costRepo)
	if !ok {
		t.Fatal("postgres repo does not implement AddRunCost")
	}
	pr, ok := repo.(predictionRepo)
	if !ok {
		t.Fatal("postgres repo does not implement SetRunPredictedRuntimeMinutes")
	}

	acctID := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO accounts (id, account_key) VALUES ($1, $2)`,
		acctID, "acct-"+acctID.String()[:8]); err != nil {
		t.Fatalf("insert account: %v", err)
	}

	// createKeyed creates a run under an idempotency key so the
	// GetRunByIdempotencyKey path has a row to resolve.
	createKeyed := func(t *testing.T, key string) *run.Run {
		t.Helper()
		r, err := repo.CreateRun(ctx, run.CreateRunParams{
			Repo:           "kuhlman-labs/fishhawk",
			WorkflowID:     "feature_change",
			WorkflowSHA:    "deadbeef",
			TriggerSource:  run.TriggerCLI,
			IdempotencyKey: &key,
		})
		if err != nil {
			t.Fatalf("create run: %v", err)
		}
		return r
	}

	// paths enumerates every Run-returning repository path under test; each
	// returns the *run.Run the path itself handed back (never a fresh GetRun,
	// which would mask a missing RETURNING column on the path).
	paths := []struct {
		name string
		call func(t *testing.T, r *run.Run, key string) *run.Run
	}{
		{"TransitionRun", func(t *testing.T, r *run.Run, _ string) *run.Run {
			got, err := repo.TransitionRun(ctx, r.ID, run.StateRunning)
			if err != nil {
				t.Fatalf("TransitionRun: %v", err)
			}
			return got
		}},
		{"RetryRun", func(t *testing.T, r *run.Run, _ string) *run.Run {
			for _, to := range []run.State{run.StateRunning, run.StateFailed} {
				if _, err := repo.TransitionRun(ctx, r.ID, to); err != nil {
					t.Fatalf("TransitionRun(%s): %v", to, err)
				}
			}
			got, err := repo.RetryRun(ctx, r.ID, run.StateRunning)
			if err != nil {
				t.Fatalf("RetryRun: %v", err)
			}
			return got
		}},
		{"SetRunPullRequestURL", func(t *testing.T, r *run.Run, _ string) *run.Run {
			got, err := repo.SetRunPullRequestURL(ctx, r.ID, "https://github.com/kuhlman-labs/fishhawk/pull/1")
			if err != nil {
				t.Fatalf("SetRunPullRequestURL: %v", err)
			}
			return got
		}},
		{"AddRunCost", func(t *testing.T, r *run.Run, _ string) *run.Run {
			got, err := cr.AddRunCost(ctx, r.ID, 0.25, "claude-sonnet-5")
			if err != nil {
				t.Fatalf("AddRunCost: %v", err)
			}
			return got
		}},
		{"SetRunPredictedRuntimeMinutes", func(t *testing.T, r *run.Run, _ string) *run.Run {
			got, err := pr.SetRunPredictedRuntimeMinutes(ctx, r.ID, 26)
			if err != nil {
				t.Fatalf("SetRunPredictedRuntimeMinutes: %v", err)
			}
			return got
		}},
		{"GetRunByIdempotencyKey", func(t *testing.T, r *run.Run, key string) *run.Run {
			got, err := repo.GetRunByIdempotencyKey(ctx, r.Repo, key)
			if err != nil {
				t.Fatalf("GetRunByIdempotencyKey: %v", err)
			}
			return got
		}},
		{"ListRuns", func(t *testing.T, r *run.Run, _ string) *run.Run {
			rs, err := repo.ListRuns(ctx, run.ListRunsFilter{Limit: 1000})
			if err != nil {
				t.Fatalf("ListRuns: %v", err)
			}
			for _, cand := range rs {
				if cand.ID == r.ID {
					return cand
				}
			}
			t.Fatalf("ListRuns did not return run %s", r.ID)
			return nil
		}},
	}

	for _, p := range paths {
		t.Run(p.name, func(t *testing.T) {
			// Tenant-bound run: the path must hand the account back.
			key := "tenanted-" + p.name + "-" + uuid.NewString()
			tenanted := createKeyed(t, key)
			if _, err := pool.Exec(ctx, `UPDATE runs SET account_id = $1 WHERE id = $2`, acctID, tenanted.ID); err != nil {
				t.Fatalf("bind account: %v", err)
			}
			got := p.call(t, tenanted, key)
			if got.ID != tenanted.ID {
				t.Fatalf("%s returned run %s, want %s", p.name, got.ID, tenanted.ID)
			}
			if got.AccountID != acctID.String() {
				t.Errorf("%s AccountID = %q, want %q", p.name, got.AccountID, acctID.String())
			}

			// Untenanted control: the same path still reads "".
			plainKey := "plain-" + p.name + "-" + uuid.NewString()
			plain := createKeyed(t, plainKey)
			gotPlain := p.call(t, plain, plainKey)
			if gotPlain.AccountID != "" {
				t.Errorf("untenanted %s AccountID = %q, want empty", p.name, gotPlain.AccountID)
			}
		})
	}
}

// TestPostgres_ListRuns_AccountFilter exercises ListRunsFilter.AccountID
// (ADR-057 / E44.5): a set filter keeps same-account runs PLUS untenanted
// (NULL account_id) runs, and excludes other accounts' runs.
func TestPostgres_ListRuns_AccountFilter(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()

	acctA, acctB := uuid.New(), uuid.New()
	for _, id := range []uuid.UUID{acctA, acctB} {
		if _, err := pool.Exec(ctx, `INSERT INTO accounts (id, account_key) VALUES ($1, $2)`,
			id, "acct-"+id.String()[:8]); err != nil {
			t.Fatalf("insert account: %v", err)
		}
	}
	runA, runB, runU := makeRun(t, repo), makeRun(t, repo), makeRun(t, repo)
	if _, err := pool.Exec(ctx, `UPDATE runs SET account_id=$1 WHERE id=$2`, acctA, runA.ID); err != nil {
		t.Fatalf("bind A: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE runs SET account_id=$1 WHERE id=$2`, acctB, runB.ID); err != nil {
		t.Fatalf("bind B: %v", err)
	}

	ids := func(rs []*run.Run) map[uuid.UUID]bool {
		m := map[uuid.UUID]bool{}
		for _, r := range rs {
			m[r.ID] = true
		}
		return m
	}

	// Account A: A + untenanted visible, B excluded.
	rs, err := repo.ListRuns(ctx, run.ListRunsFilter{AccountID: acctA.String(), Limit: 100})
	if err != nil {
		t.Fatalf("list A: %v", err)
	}
	got := ids(rs)
	if !got[runA.ID] || !got[runU.ID] || got[runB.ID] {
		t.Errorf("account A listing = %v; want runA+runU, not runB", got)
	}

	// No filter: all three visible.
	rs, err = repo.ListRuns(ctx, run.ListRunsFilter{Limit: 100})
	if err != nil {
		t.Fatalf("list all: %v", err)
	}
	got = ids(rs)
	if !got[runA.ID] || !got[runB.ID] || !got[runU.ID] {
		t.Errorf("unfiltered listing = %v; want all three", got)
	}
}

func TestPostgres_CreateAndGetRun(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)

	created := makeRun(t, repo)
	if created.State != run.StatePending {
		t.Errorf("initial state = %q, want pending", created.State)
	}

	got, err := repo.GetRun(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("get run: %v", err)
	}
	if got.ID != created.ID {
		t.Errorf("id mismatch")
	}
	if got.Repo != "kuhlman-labs/fishhawk" {
		t.Errorf("repo = %q", got.Repo)
	}
}

// TestPostgres_Drive_RoundTrip exercises migration 0031: a run created
// with Drive=true reads back true, and the default path (params zero
// value) reads back false — the legacy-row semantics.
func TestPostgres_Drive_RoundTrip(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)

	driven, err := repo.CreateRun(context.Background(), run.CreateRunParams{
		Repo:          "kuhlman-labs/fishhawk",
		WorkflowID:    "feature_change",
		WorkflowSHA:   "deadbeef",
		TriggerSource: run.TriggerCLI,
		Drive:         true,
	})
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	if !driven.Drive {
		t.Errorf("created Drive = false, want true")
	}
	got, err := repo.GetRun(context.Background(), driven.ID)
	if err != nil {
		t.Fatalf("get run: %v", err)
	}
	if !got.Drive {
		t.Errorf("read-back Drive = false, want true")
	}

	plain := makeRun(t, repo)
	if plain.Drive {
		t.Errorf("default Drive = true, want false")
	}
}

// TestPostgres_SliceIndex_RoundTrip exercises the nullable runs.slice_index
// column (E24.1 / #1141): a decomposed child persists and reads back its
// 0-based sub_plan position, while a run created without a SliceIndex
// round-trips as nil (the non-decomposed default).
func TestPostgres_SliceIndex_RoundTrip(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)

	idx := 2
	child, err := repo.CreateRun(context.Background(), run.CreateRunParams{
		Repo:          "kuhlman-labs/fishhawk",
		WorkflowID:    "feature_change",
		WorkflowSHA:   "deadbeef",
		TriggerSource: run.TriggerCLI,
		SliceIndex:    &idx,
	})
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	if child.SliceIndex == nil || *child.SliceIndex != 2 {
		t.Errorf("created SliceIndex = %v, want 2", child.SliceIndex)
	}
	got, err := repo.GetRun(context.Background(), child.ID)
	if err != nil {
		t.Fatalf("get run: %v", err)
	}
	if got.SliceIndex == nil || *got.SliceIndex != 2 {
		t.Errorf("read-back SliceIndex = %v, want 2", got.SliceIndex)
	}

	// Slice 0 must round-trip as a non-nil pointer to 0, distinct from the
	// nil non-decomposed default — the runner reads slice_index only when
	// decomposed_from_run_id is set, so a child's 0 must survive persistence.
	zero := 0
	sliceZero, err := repo.CreateRun(context.Background(), run.CreateRunParams{
		Repo:          "kuhlman-labs/fishhawk",
		WorkflowID:    "feature_change",
		WorkflowSHA:   "deadbeef",
		TriggerSource: run.TriggerCLI,
		SliceIndex:    &zero,
	})
	if err != nil {
		t.Fatalf("create slice-0 run: %v", err)
	}
	if sliceZero.SliceIndex == nil || *sliceZero.SliceIndex != 0 {
		t.Errorf("slice-0 SliceIndex = %v, want non-nil 0", sliceZero.SliceIndex)
	}

	// A run created without a SliceIndex (non-decomposed) reads back nil.
	plain := makeRun(t, repo)
	if plain.SliceIndex != nil {
		t.Errorf("default SliceIndex = %v, want nil", plain.SliceIndex)
	}
	gotPlain, err := repo.GetRun(context.Background(), plain.ID)
	if err != nil {
		t.Fatalf("get plain run: %v", err)
	}
	if gotPlain.SliceIndex != nil {
		t.Errorf("read-back default SliceIndex = %v, want nil", gotPlain.SliceIndex)
	}
}

// TestPostgres_UpstreamRunID_RoundTrip exercises migration 0043 (#1417): a
// run created with UpstreamRunID set reads it back (proving the migration +
// sqlc regen + rowToRun mapping agree), and a run created without one reads
// back nil — the appended-deploy / legacy-row default. The upstream run is
// created first because upstream_run_id is an FK to runs(id).
func TestPostgres_UpstreamRunID_RoundTrip(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)

	upstream := makeRun(t, repo)
	deployRun, err := repo.CreateRun(context.Background(), run.CreateRunParams{
		Repo:          "kuhlman-labs/fishhawk",
		WorkflowID:    "release",
		WorkflowSHA:   "deadbeef",
		TriggerSource: run.TriggerCLI,
		UpstreamRunID: &upstream.ID,
	})
	if err != nil {
		t.Fatalf("create deploy run: %v", err)
	}
	if deployRun.UpstreamRunID == nil || *deployRun.UpstreamRunID != upstream.ID {
		t.Errorf("created UpstreamRunID = %v, want %v", deployRun.UpstreamRunID, upstream.ID)
	}
	got, err := repo.GetRun(context.Background(), deployRun.ID)
	if err != nil {
		t.Fatalf("get deploy run: %v", err)
	}
	if got.UpstreamRunID == nil || *got.UpstreamRunID != upstream.ID {
		t.Errorf("read-back UpstreamRunID = %v, want %v", got.UpstreamRunID, upstream.ID)
	}

	// A run created without an UpstreamRunID (appended-deploy / non-deploy)
	// reads back nil — today's current-run evaluation default.
	plain := makeRun(t, repo)
	if plain.UpstreamRunID != nil {
		t.Errorf("default UpstreamRunID = %v, want nil", plain.UpstreamRunID)
	}
	gotPlain, err := repo.GetRun(context.Background(), plain.ID)
	if err != nil {
		t.Fatalf("get plain run: %v", err)
	}
	if gotPlain.UpstreamRunID != nil {
		t.Errorf("read-back default UpstreamRunID = %v, want nil", gotPlain.UpstreamRunID)
	}
}

func TestPostgres_GetRun_NotFound(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)

	_, err := repo.GetRun(context.Background(), uuid.New())
	if !errors.Is(err, run.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestPostgres_GetRunByIdempotencyKey_HappyPath(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)

	key := "abc123"
	created, err := repo.CreateRun(context.Background(), run.CreateRunParams{
		Repo:           "x/y",
		WorkflowID:     "feature_change",
		WorkflowSHA:    "deadbeef",
		TriggerSource:  run.TriggerCLI,
		IdempotencyKey: &key,
	})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	got, err := repo.GetRunByIdempotencyKey(context.Background(), "x/y", key)
	if err != nil {
		t.Fatalf("GetRunByIdempotencyKey: %v", err)
	}
	if got.ID != created.ID {
		t.Errorf("got %s, want %s", got.ID, created.ID)
	}
	if got.IdempotencyKey == nil || *got.IdempotencyKey != key {
		t.Errorf("IdempotencyKey round-trip failed: %v", got.IdempotencyKey)
	}
}

func TestPostgres_GetRunByIdempotencyKey_NotFound(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	_, err := repo.GetRunByIdempotencyKey(context.Background(), "x/y", "nope")
	if !errors.Is(err, run.ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestPostgres_DuplicateIdempotencyKey_ConflictsAtDB(t *testing.T) {
	// The unique partial index covers (repo, idempotency_key)
	// where idempotency_key IS NOT NULL. The handler checks for
	// the existing row before insert; this test pins the DB-level
	// guarantee that a race between two callers can't both
	// insert.
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)

	key := "shared"
	if _, err := repo.CreateRun(context.Background(), run.CreateRunParams{
		Repo:           "x/y",
		WorkflowID:     "w",
		WorkflowSHA:    "s",
		TriggerSource:  run.TriggerCLI,
		IdempotencyKey: &key,
	}); err != nil {
		t.Fatalf("first CreateRun: %v", err)
	}
	_, err := repo.CreateRun(context.Background(), run.CreateRunParams{
		Repo:           "x/y",
		WorkflowID:     "w",
		WorkflowSHA:    "s",
		TriggerSource:  run.TriggerCLI,
		IdempotencyKey: &key,
	})
	if err == nil {
		t.Fatal("expected duplicate-key error from DB")
	}
}

func TestPostgres_NullIdempotencyKey_DoesNotCollide(t *testing.T) {
	// Two runs with no idempotency_key (nil) should both succeed —
	// the partial index excludes NULLs so they don't conflict.
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	for i := 0; i < 2; i++ {
		if _, err := repo.CreateRun(context.Background(), run.CreateRunParams{
			Repo:          "x/y",
			WorkflowID:    "w",
			WorkflowSHA:   "s",
			TriggerSource: run.TriggerCLI,
		}); err != nil {
			t.Fatalf("CreateRun #%d: %v", i, err)
		}
	}
}

func TestPostgres_ListRuns(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)

	// Three runs across two repos and two states.
	r1, err := repo.CreateRun(context.Background(), run.CreateRunParams{
		Repo: "x/y", WorkflowID: "feature_change", WorkflowSHA: "sha1",
		TriggerSource: run.TriggerCLI,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateRun(context.Background(), run.CreateRunParams{
		Repo: "x/y", WorkflowID: "hotfix", WorkflowSHA: "sha2",
		TriggerSource: run.TriggerCLI,
	}); err != nil {
		t.Fatal(err)
	}
	r3, err := repo.CreateRun(context.Background(), run.CreateRunParams{
		Repo: "a/b", WorkflowID: "feature_change", WorkflowSHA: "sha3",
		TriggerSource: run.TriggerUI,
	})
	if err != nil {
		t.Fatal(err)
	}

	// No filter: returns all 3.
	all, err := repo.ListRuns(context.Background(), run.ListRunsFilter{Limit: 10})
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(all) != 3 {
		t.Errorf("got %d, want 3", len(all))
	}

	// Repo filter.
	xy, err := repo.ListRuns(context.Background(), run.ListRunsFilter{Repo: "x/y", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(xy) != 2 {
		t.Errorf("got %d for repo x/y, want 2", len(xy))
	}

	// Workflow filter combined with repo filter.
	xyHotfix, err := repo.ListRuns(context.Background(),
		run.ListRunsFilter{Repo: "x/y", WorkflowID: "hotfix", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(xyHotfix) != 1 {
		t.Errorf("got %d for x/y+hotfix, want 1", len(xyHotfix))
	}

	// State filter (transition r1 → running first).
	if _, err := repo.TransitionRun(context.Background(), r1.ID, run.StateRunning); err != nil {
		t.Fatal(err)
	}
	running, err := repo.ListRuns(context.Background(),
		run.ListRunsFilter{State: string(run.StateRunning), Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(running) != 1 || running[0].ID != r1.ID {
		t.Errorf("running filter broken: %+v", running)
	}

	// Limit + offset pagination — page 1 of 2 with limit=2.
	page1, err := repo.ListRuns(context.Background(), run.ListRunsFilter{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(page1) != 2 {
		t.Errorf("page1 = %d, want 2", len(page1))
	}
	page2, err := repo.ListRuns(context.Background(), run.ListRunsFilter{Limit: 2, Offset: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(page2) != 1 {
		t.Errorf("page2 = %d, want 1", len(page2))
	}

	// Bad limit / offset surface as errors.
	if _, err := repo.ListRuns(context.Background(), run.ListRunsFilter{Limit: 0}); err == nil {
		t.Error("expected error on limit=0")
	}
	if _, err := repo.ListRuns(context.Background(), run.ListRunsFilter{Limit: 1, Offset: -1}); err == nil {
		t.Error("expected error on negative offset")
	}

	_ = r3 // silence "declared and not used" if filters change.
}

// TestPostgres_ListRuns_ParentRunIDFilter proves the new ParentRunID filter
// (#1751) selects only recovery children minted with parent_run_id = the given
// run, and DOES NOT conflate them with decomposition children (decomposed_from)
// or unrelated runs. This is the cross-layer guard for the hand-edited
// positional-parameter renumber in db/queries.sql.go: a wrong $8/$9/$10 mapping
// fails here.
// TestPostgres_ListRuns_NonTerminalFilter pins ListRunsFilter.NonTerminal
// (#5225) against the real SQL. Part one creates one run in EACH run.State and
// asserts NonTerminal:true returns exactly the runs whose State.IsTerminal() is
// false, which ties the SQL literal set ('succeeded','failed','cancelled') to
// the Go predicate: a state added to one side and not the other reddens here.
// Part two seeds an OLDER open run behind three NEWER terminal runs and asserts
// Limit 1 still returns the open one, so the filter runs BEFORE the LIMIT.
//
// Counterfactual: drop the non_terminal arm from db/queries.sql.go's listRuns
// constant and part one returns the three terminal runs too, and part two
// returns the newest cancelled run.
func TestPostgres_ListRuns_NonTerminalFilter(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()

	create := func(repoName string) *run.Run {
		t.Helper()
		r, err := repo.CreateRun(ctx, run.CreateRunParams{
			Repo: repoName, WorkflowID: "backlog_grooming", WorkflowSHA: "sha",
			TriggerSource: run.TriggerCLI,
		})
		if err != nil {
			t.Fatalf("create run: %v", err)
		}
		return r
	}
	setState := func(id uuid.UUID, st run.State) {
		t.Helper()
		// A direct UPDATE: no single transition path reaches every state.
		if _, err := pool.Exec(ctx, `UPDATE runs SET state=$1 WHERE id=$2`, string(st), id); err != nil {
			t.Fatalf("set state %s: %v", st, err)
		}
	}

	// Part one: every run.State, one run each.
	allStates := []run.State{run.StatePending, run.StateRunning, run.StateSucceeded, run.StateFailed, run.StateCancelled}
	wantOpen := map[uuid.UUID]run.State{}
	for _, st := range allStates {
		r := create("states/one")
		setState(r.ID, st)
		if !st.IsTerminal() {
			wantOpen[r.ID] = st
		}
	}
	if len(wantOpen) != 2 {
		t.Fatalf("fixture expects 2 non-terminal states, got %d (%v); update allStates for a new run.State", len(wantOpen), wantOpen)
	}
	open, err := repo.ListRuns(ctx, run.ListRunsFilter{Repo: "states/one", NonTerminal: true, Limit: 100})
	if err != nil {
		t.Fatalf("list non-terminal: %v", err)
	}
	if len(open) != len(wantOpen) {
		t.Errorf("NonTerminal returned %d runs, want %d (the !State.IsTerminal set)", len(open), len(wantOpen))
	}
	for _, r := range open {
		if r.State.IsTerminal() {
			t.Errorf("NonTerminal returned terminal run %s in state %s", r.ID, r.State)
		}
		if _, ok := wantOpen[r.ID]; !ok {
			t.Errorf("NonTerminal returned unexpected run %s (%s)", r.ID, r.State)
		}
	}
	// The zero value is no constraint.
	everything, err := repo.ListRuns(ctx, run.ListRunsFilter{Repo: "states/one", Limit: 100})
	if err != nil {
		t.Fatalf("list unfiltered: %v", err)
	}
	if len(everything) != len(allStates) {
		t.Errorf("unfiltered list returned %d runs, want %d", len(everything), len(allStates))
	}

	// Part two: an OLDER open run behind three NEWER terminal runs.
	older := create("states/two")
	setState(older.ID, run.StateRunning)
	base := time.Now().UTC().Add(-time.Hour)
	if _, err := pool.Exec(ctx, `UPDATE runs SET created_at=$1 WHERE id=$2`, base, older.ID); err != nil {
		t.Fatalf("pin created_at: %v", err)
	}
	for i := 0; i < 3; i++ {
		r := create("states/two")
		setState(r.ID, run.StateCancelled)
		if _, err := pool.Exec(ctx, `UPDATE runs SET created_at=$1 WHERE id=$2`, base.Add(time.Duration(i+1)*time.Minute), r.ID); err != nil {
			t.Fatalf("pin created_at: %v", err)
		}
	}
	page, err := repo.ListRuns(ctx, run.ListRunsFilter{Repo: "states/two", NonTerminal: true, Limit: 1})
	if err != nil {
		t.Fatalf("list limit 1: %v", err)
	}
	if len(page) != 1 || page[0].ID != older.ID {
		t.Fatalf("NonTerminal Limit 1 = %v, want the older open run %s: the filter must apply before the LIMIT", page, older.ID)
	}
}

func TestPostgres_ListRuns_ParentRunIDFilter(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()

	parent := makeRun(t, repo)

	// A recovery child carries parent_run_id = parent.
	recoveryChild, err := repo.CreateRun(ctx, run.CreateRunParams{
		Repo: "kuhlman-labs/fishhawk", WorkflowID: "feature_change", WorkflowSHA: "sha-rec",
		TriggerSource: run.TriggerCLI, ParentRunID: &parent.ID,
	})
	if err != nil {
		t.Fatalf("create recovery child: %v", err)
	}
	// A decomposition child carries decomposed_from = parent — a DISTINCT
	// lineage that the ParentRunID filter must NOT return.
	if _, err := repo.CreateRun(ctx, run.CreateRunParams{
		Repo: "kuhlman-labs/fishhawk", WorkflowID: "feature_change", WorkflowSHA: "sha-dec",
		TriggerSource: run.TriggerCLI, DecomposedFrom: &parent.ID,
	}); err != nil {
		t.Fatalf("create decomposition child: %v", err)
	}
	// An unrelated run with no lineage pointer at all.
	if _, err := repo.CreateRun(ctx, run.CreateRunParams{
		Repo: "kuhlman-labs/fishhawk", WorkflowID: "feature_change", WorkflowSHA: "sha-unrel",
		TriggerSource: run.TriggerCLI,
	}); err != nil {
		t.Fatalf("create unrelated run: %v", err)
	}

	got, err := repo.ListRuns(ctx, run.ListRunsFilter{ParentRunID: &parent.ID, Limit: 10})
	if err != nil {
		t.Fatalf("list runs by parent_run_id: %v", err)
	}
	if len(got) != 1 || got[0].ID != recoveryChild.ID {
		t.Fatalf("ParentRunID filter = %d runs %v, want exactly the recovery child %s", len(got), runIDs(got), recoveryChild.ID)
	}
	if got[0].ParentRunID == nil || *got[0].ParentRunID != parent.ID {
		t.Errorf("recovery child ParentRunID = %v, want %s", got[0].ParentRunID, parent.ID)
	}

	// A nil ParentRunID is no constraint: every run (parent + 3 children) is
	// returned, proving the filter defaults off.
	all, err := repo.ListRuns(ctx, run.ListRunsFilter{Limit: 10})
	if err != nil {
		t.Fatalf("list runs unfiltered: %v", err)
	}
	if len(all) != 4 {
		t.Errorf("unfiltered = %d, want 4 (parent + 3 children)", len(all))
	}
}

// runIDs projects run ids for test failure messages.
func runIDs(runs []*run.Run) []uuid.UUID {
	out := make([]uuid.UUID, len(runs))
	for i, r := range runs {
		out[i] = r.ID
	}
	return out
}

func TestPostgres_TransitionRun_HappyPath(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)

	r := makeRun(t, repo)

	moved, err := repo.TransitionRun(context.Background(), r.ID, run.StateRunning)
	if err != nil {
		t.Fatalf("transition pending → running: %v", err)
	}
	if moved.State != run.StateRunning {
		t.Errorf("state = %q, want running", moved.State)
	}

	moved, err = repo.TransitionRun(context.Background(), r.ID, run.StateSucceeded)
	if err != nil {
		t.Fatalf("transition running → succeeded: %v", err)
	}
	if moved.State != run.StateSucceeded {
		t.Errorf("state = %q, want succeeded", moved.State)
	}
}

// TestPostgres_RetryRun_ReopensFailed exercises the run-level reopen
// override (#698): a failed run goes back to running, and every other
// column is left intact (RetryRun reuses UpdateRunState; runs carry no
// failure metadata to clear).
func TestPostgres_RetryRun_ReopensFailed(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)

	r := makeRun(t, repo)
	if _, err := repo.TransitionRun(context.Background(), r.ID, run.StateRunning); err != nil {
		t.Fatalf("pending → running: %v", err)
	}
	failed, err := repo.TransitionRun(context.Background(), r.ID, run.StateFailed)
	if err != nil {
		t.Fatalf("running → failed: %v", err)
	}
	if failed.State != run.StateFailed {
		t.Fatalf("state = %q, want failed", failed.State)
	}

	reopened, err := repo.RetryRun(context.Background(), r.ID, run.StateRunning)
	if err != nil {
		t.Fatalf("RetryRun failed → running: %v", err)
	}
	if reopened.State != run.StateRunning {
		t.Errorf("state = %q, want running", reopened.State)
	}
	// Non-state columns untouched by the reopen.
	if reopened.Repo != r.Repo || reopened.WorkflowID != r.WorkflowID || reopened.WorkflowSHA != r.WorkflowSHA {
		t.Errorf("RetryRun clobbered a non-state column: %+v", reopened)
	}
	if reopened.MaxRetriesSnapshot != failed.MaxRetriesSnapshot {
		t.Errorf("max_retries_snapshot = %d, want %d", reopened.MaxRetriesSnapshot, failed.MaxRetriesSnapshot)
	}
}

// TestPostgres_RetryRun_RejectsNonFailed asserts the narrow retry
// table: only failed → running is permitted. A running run cannot be
// "reopened".
func TestPostgres_RetryRun_RejectsNonFailed(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)

	r := makeRun(t, repo) // pending
	_, err := repo.RetryRun(context.Background(), r.ID, run.StateRunning)
	var inv run.InvalidTransitionError
	if !errors.As(err, &inv) {
		t.Fatalf("err = %v, want InvalidTransitionError", err)
	}
}

func TestPostgres_TransitionRun_Idempotent(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)

	r := makeRun(t, repo)
	first, err := repo.TransitionRun(context.Background(), r.ID, run.StateRunning)
	if err != nil {
		t.Fatalf("first transition: %v", err)
	}
	second, err := repo.TransitionRun(context.Background(), r.ID, run.StateRunning)
	if err != nil {
		t.Fatalf("idempotent re-apply: %v", err)
	}
	if first.UpdatedAt.UnixNano() != second.UpdatedAt.UnixNano() {
		t.Errorf("idempotent re-apply mutated row (updated_at changed)")
	}
}

func TestPostgres_TransitionRun_InvalidRejected(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)

	r := makeRun(t, repo)
	_, err := repo.TransitionRun(context.Background(), r.ID, run.StateSucceeded)
	var ite run.InvalidTransitionError
	if !errors.As(err, &ite) {
		t.Fatalf("err = %v, want InvalidTransitionError", err)
	}
	if ite.Kind != "run" || ite.From != "pending" || ite.To != "succeeded" {
		t.Errorf("ite = %+v", ite)
	}
}

func TestPostgres_TransitionRun_AfterTerminal(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)

	r := makeRun(t, repo)
	if _, err := repo.TransitionRun(context.Background(), r.ID, run.StateRunning); err != nil {
		t.Fatalf("→running: %v", err)
	}
	if _, err := repo.TransitionRun(context.Background(), r.ID, run.StateSucceeded); err != nil {
		t.Fatalf("→succeeded: %v", err)
	}
	_, err := repo.TransitionRun(context.Background(), r.ID, run.StateRunning)
	var ite run.InvalidTransitionError
	if !errors.As(err, &ite) {
		t.Fatalf("err = %v, want InvalidTransitionError when leaving terminal", err)
	}
}

// TestPostgres_SucceededRunNeverLeavesSucceeded is the cross-layer proof of the
// absorbing-succeeded property (#2586), taken at the ONLY surface that writes
// runs.state. TestRunSucceededIsAbsorbing pins the in-memory tables; this test
// drives a real run through the real postgres repository and attempts every
// escape the repository exposes.
//
// Reading the row back after each attempt is MANDATORY, not decorative: the
// control's effect is COMMITTED STATE. An error-identity-only assertion would
// still pass if a relaxed gate wrote the row and the write were then reported as
// an error for some other reason, so the persisted state is the load-bearing
// assertion. (The counterfactual — adding StateSucceeded → StateRunning to
// runRetryTransitions — turns the RetryRun case red on exactly that re-read.)
//
// The property is consumed by server.guardDecompositionWaveOrder, whose
// sibling-state snapshot is not atomic with its stage CAS: a dependency that has
// reached `succeeded` cannot regress inside that window.
func TestPostgres_SucceededRunNeverLeavesSucceeded(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)

	r := makeRun(t, repo)
	if _, err := repo.TransitionRun(ctx, r.ID, run.StateRunning); err != nil {
		t.Fatalf("pending → running: %v", err)
	}
	// A cancelled review stage of this run, so the ReviveRunOnReopen escape
	// below is refused by its RUN-state check alone.
	review := makeTypedStage(t, repo, r.ID, 0, run.StageTypeReview)
	if _, err := repo.TransitionStage(ctx, review.ID, run.StageStateCancelled, nil); err != nil {
		t.Fatalf("review → cancelled: %v", err)
	}
	settled, err := repo.TransitionRun(ctx, r.ID, run.StateSucceeded)
	if err != nil {
		t.Fatalf("running → succeeded: %v", err)
	}
	if settled.State != run.StateSucceeded {
		t.Fatalf("setup: state = %q, want succeeded", settled.State)
	}

	// Every escape the repository exposes: the ordinary transition path into
	// each non-succeeded state, plus the run-level retry override.
	escapes := []struct {
		name string
		call func() (*run.Run, error)
	}{
		{"TransitionRun→running", func() (*run.Run, error) { return repo.TransitionRun(ctx, r.ID, run.StateRunning) }},
		{"TransitionRun→failed", func() (*run.Run, error) { return repo.TransitionRun(ctx, r.ID, run.StateFailed) }},
		{"TransitionRun→cancelled", func() (*run.Run, error) { return repo.TransitionRun(ctx, r.ID, run.StateCancelled) }},
		{"RetryRun→running", func() (*run.Run, error) { return repo.RetryRun(ctx, r.ID, run.StateRunning) }},
		// The PR-reopen revive (#4082), the third runs.state writer. Its
		// review-stage precondition is satisfied by construction (a cancelled
		// review stage of THIS run), so only its run-state check stands
		// between it and the escape.
		{"ReviveRunOnReopen", func() (*run.Run, error) {
			rr, _, err := repo.(run.RunReopenReviver).ReviveRunOnReopen(ctx, r.ID, review.ID)
			return rr, err
		}},
	}
	for _, esc := range escapes {
		t.Run(esc.name, func(t *testing.T) {
			_, err := esc.call()
			var ite run.InvalidTransitionError
			switch {
			case esc.name == "ReviveRunOnReopen":
				if !errors.Is(err, run.ErrReopenNotApplicable) {
					t.Errorf("err = %v, want ErrReopenNotApplicable", err)
				}
			case !errors.As(err, &ite):
				t.Errorf("err = %v, want InvalidTransitionError", err)
			case ite.Kind != "run" || ite.From != string(run.StateSucceeded):
				t.Errorf("ite = %+v, want kind=run from=succeeded", ite)
			}
			// COMMITTED STATE after the attempt returned — the assertion the
			// error identity cannot substitute for.
			cur, gerr := repo.GetRun(ctx, r.ID)
			if gerr != nil {
				t.Fatalf("get run: %v", gerr)
			}
			if cur.State != run.StateSucceeded {
				t.Errorf("persisted state = %q after %s, want succeeded (run left an absorbing state)", cur.State, esc.name)
			}
			curReview, gerr := repo.GetStage(ctx, review.ID)
			if gerr != nil {
				t.Fatalf("get review stage: %v", gerr)
			}
			if curReview.State != run.StageStateCancelled {
				t.Errorf("review stage persisted state = %q after %s, want cancelled (a refused escape wrote the stage)", curReview.State, esc.name)
			}
		})
	}
}

// walkStage drives a stage through `states` in order via the ordinary
// TransitionStage path, failing the test on any refused hop.
func walkStage(t *testing.T, repo run.Repository, id uuid.UUID, states ...run.StageState) {
	t.Helper()
	for _, to := range states {
		if _, err := repo.TransitionStage(context.Background(), id, to, nil); err != nil {
			t.Fatalf("stage %s → %s: %v", id, to, err)
		}
	}
}

// walkRun drives a run through `states` in order via TransitionRun.
func walkRun(t *testing.T, repo run.Repository, id uuid.UUID, states ...run.State) {
	t.Helper()
	for _, to := range states {
		if _, err := repo.TransitionRun(context.Background(), id, to); err != nil {
			t.Fatalf("run %s → %s: %v", id, to, err)
		}
	}
}

// reopenFixture is one run in the shape the PR-reopen revive is built for
// (#4082), seeded through the ordinary transition paths: implement succeeded
// (PR opened), review parked at awaiting_approval and then cancelled by the PR
// close, the run cancelled by completeRun. Callers perturb it from there.
type reopenFixture struct {
	run       *run.Run
	implement *run.Stage
	review    *run.Stage
}

// seedReopenFixture builds a reopenFixture up to (but not including) the
// close. With closeIt, it applies the close the way the pull_request.closed
// handler and completeRun do: review awaiting_approval → cancelled, then run
// running → cancelled.
func seedReopenFixture(t *testing.T, repo run.Repository, closeIt bool) reopenFixture {
	t.Helper()
	r := makeRun(t, repo)
	walkRun(t, repo, r.ID, run.StateRunning)
	impl := makeTypedStage(t, repo, r.ID, 0, run.StageTypeImplement)
	walkStage(t, repo, impl.ID, run.StageStateDispatched, run.StageStateRunning, run.StageStateSucceeded)
	rev := makeTypedStage(t, repo, r.ID, 1, run.StageTypeReview)
	walkStage(t, repo, rev.ID, run.StageStateDispatched, run.StageStateRunning, run.StageStateAwaitingApproval)
	if closeIt {
		walkStage(t, repo, rev.ID, run.StageStateCancelled)
		walkRun(t, repo, r.ID, run.StateCancelled)
	}
	return reopenFixture{run: r, implement: impl, review: rev}
}

// reread returns the committed run and stage rows.
func reread(t *testing.T, repo run.Repository, runID, stageID uuid.UUID) (*run.Run, *run.Stage) {
	t.Helper()
	r, err := repo.GetRun(context.Background(), runID)
	if err != nil {
		t.Fatalf("get run %s: %v", runID, err)
	}
	s, err := repo.GetStage(context.Background(), stageID)
	if err != nil {
		t.Fatalf("get stage %s: %v", stageID, err)
	}
	return r, s
}

// TestPostgres_ReviveRunOnReopen_RevivesPRClosedRun is the positive half of
// the PR-reopen revive's repository capability (#4082): from a real close
// shape, ONE call re-parks the review stage at awaiting_approval (ended_at
// cleared, started_at kept) and reopens the run to running. Both rows are
// read back, because the capability's effect is committed state.
func TestPostgres_ReviveRunOnReopen_RevivesPRClosedRun(t *testing.T) {
	ctx := context.Background()
	repo := run.NewPostgresRepository(pgtest.NewPool(t))
	f := seedReopenFixture(t, repo, true)

	closedRun, closedReview := reread(t, repo, f.run.ID, f.review.ID)
	if closedRun.State != run.StateCancelled || closedReview.State != run.StageStateCancelled || closedReview.EndedAt == nil {
		t.Fatalf("setup: run=%s review=%s ended_at=%v, want cancelled/cancelled/stamped",
			closedRun.State, closedReview.State, closedReview.EndedAt)
	}

	gotRun, gotStage, err := repo.(run.RunReopenReviver).ReviveRunOnReopen(ctx, f.run.ID, f.review.ID)
	if err != nil {
		t.Fatalf("ReviveRunOnReopen: %v", err)
	}
	if gotRun.State != run.StateRunning || gotStage.State != run.StageStateAwaitingApproval {
		t.Errorf("returned run=%s stage=%s, want running/awaiting_approval", gotRun.State, gotStage.State)
	}

	curRun, curReview := reread(t, repo, f.run.ID, f.review.ID)
	if curRun.State != run.StateRunning {
		t.Errorf("persisted run state = %q, want running", curRun.State)
	}
	if curReview.State != run.StageStateAwaitingApproval {
		t.Errorf("persisted review state = %q, want awaiting_approval", curReview.State)
	}
	if curReview.EndedAt != nil {
		t.Errorf("review ended_at = %v, want nil (a re-parked gate is not terminal)", curReview.EndedAt)
	}
	if curReview.FailureCategory != nil || curReview.FailureReason != nil {
		t.Errorf("review failure metadata = %v/%v, want nil", curReview.FailureCategory, curReview.FailureReason)
	}
	if curReview.StartedAt == nil || closedReview.StartedAt == nil || !curReview.StartedAt.Equal(*closedReview.StartedAt) {
		t.Errorf("review started_at = %v, want preserved %v", curReview.StartedAt, closedReview.StartedAt)
	}
	impl, err := repo.GetStage(ctx, f.implement.ID)
	if err != nil {
		t.Fatalf("get implement stage: %v", err)
	}
	if impl.State != run.StageStateSucceeded {
		t.Errorf("implement stage state = %q, want succeeded (the revive touches only the review stage)", impl.State)
	}

	// The revived run is an ordinary running run at its review gate: the
	// normal merge path resolves it.
	walkStage(t, repo, f.review.ID, run.StageStateSucceeded)
	walkRun(t, repo, f.run.ID, run.StateSucceeded)

	// A second revive of the now-succeeded run is refused (redelivery).
	if _, _, err := repo.(run.RunReopenReviver).ReviveRunOnReopen(ctx, f.run.ID, f.review.ID); !errors.Is(err, run.ErrReopenNotApplicable) {
		t.Errorf("revive of a succeeded run: err = %v, want ErrReopenNotApplicable", err)
	}
}

// TestPostgres_ReviveRunOnReopen_Refusals pins one refusal per precondition
// of ReviveRunOnReopen (#4082). Every case RE-READS every row the revive could
// have written: the control's effect is committed state, and a refusal that
// fired after a partial write would still return the same error identity.
func TestPostgres_ReviveRunOnReopen_Refusals(t *testing.T) {
	ctx := context.Background()
	repo := run.NewPostgresRepository(pgtest.NewPool(t))
	reviver := repo.(run.RunReopenReviver)

	type rowWant struct {
		runID   uuid.UUID
		run     run.State
		stageID uuid.UUID
		stage   run.StageState
	}
	cases := []struct {
		name string
		// setup returns the (runID, stageID) to pass and every row that must
		// be unchanged afterwards.
		setup   func(t *testing.T) (uuid.UUID, uuid.UUID, []rowWant)
		wantErr error
	}{
		{
			name: "run succeeded",
			setup: func(t *testing.T) (uuid.UUID, uuid.UUID, []rowWant) {
				f := seedReopenFixture(t, repo, false)
				walkStage(t, repo, f.review.ID, run.StageStateCancelled)
				walkRun(t, repo, f.run.ID, run.StateSucceeded)
				return f.run.ID, f.review.ID, []rowWant{{f.run.ID, run.StateSucceeded, f.review.ID, run.StageStateCancelled}}
			},
			wantErr: run.ErrReopenNotApplicable,
		},
		{
			name: "run failed",
			setup: func(t *testing.T) (uuid.UUID, uuid.UUID, []rowWant) {
				f := seedReopenFixture(t, repo, false)
				walkStage(t, repo, f.review.ID, run.StageStateCancelled)
				walkRun(t, repo, f.run.ID, run.StateFailed)
				return f.run.ID, f.review.ID, []rowWant{{f.run.ID, run.StateFailed, f.review.ID, run.StageStateCancelled}}
			},
			wantErr: run.ErrReopenNotApplicable,
		},
		{
			// The run-state check is the ONLY control on this fixture: the
			// review stage is a cancelled review of this run, so the stage
			// checks pass. Absent the run check the stage would be re-parked
			// at awaiting_approval under a run that never closed.
			name: "run running with review cancelled",
			setup: func(t *testing.T) (uuid.UUID, uuid.UUID, []rowWant) {
				f := seedReopenFixture(t, repo, false)
				walkStage(t, repo, f.review.ID, run.StageStateCancelled)
				return f.run.ID, f.review.ID, []rowWant{{f.run.ID, run.StateRunning, f.review.ID, run.StageStateCancelled}}
			},
			wantErr: run.ErrReopenNotApplicable,
		},
		{
			// A cancelled IMPLEMENT stage of a cancelled run: only the
			// stage-type arm of ValidStageReopenTransition refuses it.
			name: "non-review stage",
			setup: func(t *testing.T) (uuid.UUID, uuid.UUID, []rowWant) {
				r := makeRun(t, repo)
				walkRun(t, repo, r.ID, run.StateRunning)
				impl := makeTypedStage(t, repo, r.ID, 0, run.StageTypeImplement)
				walkStage(t, repo, impl.ID, run.StageStateDispatched, run.StageStateRunning, run.StageStateCancelled)
				walkRun(t, repo, r.ID, run.StateCancelled)
				return r.ID, impl.ID, []rowWant{{r.ID, run.StateCancelled, impl.ID, run.StageStateCancelled}}
			},
			wantErr: run.ErrReopenNotApplicable,
		},
		{
			// Run A's id with run B's cancelled review stage. Both runs are
			// PR-closed, so every check but run_id ownership passes.
			name: "review stage of a different cancelled run",
			setup: func(t *testing.T) (uuid.UUID, uuid.UUID, []rowWant) {
				a := seedReopenFixture(t, repo, true)
				b := seedReopenFixture(t, repo, true)
				return a.run.ID, b.review.ID, []rowWant{
					{a.run.ID, run.StateCancelled, a.review.ID, run.StageStateCancelled},
					{b.run.ID, run.StateCancelled, b.review.ID, run.StageStateCancelled},
				}
			},
			wantErr: run.ErrReopenNotApplicable,
		},
		{
			// An operator-cancelled run: the run is cancelled but the review
			// stage is still parked (a run cancel does not cancel stages).
			name: "review still awaiting_approval",
			setup: func(t *testing.T) (uuid.UUID, uuid.UUID, []rowWant) {
				f := seedReopenFixture(t, repo, false)
				walkRun(t, repo, f.run.ID, run.StateCancelled)
				return f.run.ID, f.review.ID, []rowWant{{f.run.ID, run.StateCancelled, f.review.ID, run.StageStateAwaitingApproval}}
			},
			wantErr: run.ErrReopenNotApplicable,
		},
		{
			name: "stage not found",
			setup: func(t *testing.T) (uuid.UUID, uuid.UUID, []rowWant) {
				f := seedReopenFixture(t, repo, true)
				return f.run.ID, uuid.New(), []rowWant{{f.run.ID, run.StateCancelled, f.review.ID, run.StageStateCancelled}}
			},
			wantErr: run.ErrNotFound,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runID, stageID, wants := tc.setup(t)
			gotRun, gotStage, err := reviver.ReviveRunOnReopen(ctx, runID, stageID)
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("err = %v, want %v", err, tc.wantErr)
			}
			if gotRun != nil || gotStage != nil {
				t.Errorf("returned run=%v stage=%v on refusal, want nil/nil", gotRun, gotStage)
			}
			for _, w := range wants {
				curRun, curStage := reread(t, repo, w.runID, w.stageID)
				if curRun.State != w.run {
					t.Errorf("run %s persisted state = %q, want %q (refused revive wrote the run)", w.runID, curRun.State, w.run)
				}
				if curStage.State != w.stage {
					t.Errorf("stage %s persisted state = %q, want %q (refused revive wrote the stage)", w.stageID, curStage.State, w.stage)
				}
			}
		})
	}
}

// TestPostgres_ReopenEdgesRefusedByOrdinaryPaths pins, at the repository
// boundary, that the revive's two edges did not leak into the ordinary
// writers (#4082): on a PR-closed run, TransitionRun / RetryRun refuse
// cancelled → running and TransitionStage / RetryStage refuse review
// cancelled → awaiting_approval, and the rows stay cancelled.
func TestPostgres_ReopenEdgesRefusedByOrdinaryPaths(t *testing.T) {
	ctx := context.Background()
	repo := run.NewPostgresRepository(pgtest.NewPool(t))
	f := seedReopenFixture(t, repo, true)

	if _, err := repo.TransitionRun(ctx, f.run.ID, run.StateRunning); err == nil {
		t.Error("TransitionRun(cancelled → running) succeeded, want refusal")
	}
	if _, err := repo.RetryRun(ctx, f.run.ID, run.StateRunning); err == nil {
		t.Error("RetryRun(cancelled → running) succeeded, want refusal")
	}
	if _, err := repo.TransitionStage(ctx, f.review.ID, run.StageStateAwaitingApproval, nil); err == nil {
		t.Error("TransitionStage(review cancelled → awaiting_approval) succeeded, want refusal")
	}
	if _, err := repo.RetryStage(ctx, f.review.ID, run.StageStateAwaitingApproval); err == nil {
		t.Error("RetryStage(review cancelled → awaiting_approval) succeeded, want refusal")
	}
	curRun, curReview := reread(t, repo, f.run.ID, f.review.ID)
	if curRun.State != run.StateCancelled || curReview.State != run.StageStateCancelled {
		t.Errorf("persisted run=%s review=%s, want cancelled/cancelled", curRun.State, curReview.State)
	}
}

func TestPostgres_ConcurrentTransition_ExactlyOneWins(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)

	r := makeRun(t, repo)

	const goroutines = 10
	results := make([]error, goroutines)
	var wg sync.WaitGroup
	wg.Add(goroutines)

	for i := 0; i < goroutines; i++ {
		i := i
		go func() {
			defer wg.Done()
			_, err := repo.TransitionRun(context.Background(), r.ID, run.StateCancelled)
			results[i] = err
		}()
	}
	wg.Wait()

	// All goroutines target the same target state. With FOR UPDATE
	// + idempotent same-state re-apply, every goroutine should
	// either be the first to succeed or observe the prior cancelled
	// state and no-op. None should fail with InvalidTransitionError.
	for i, err := range results {
		if err != nil {
			t.Errorf("goroutine %d failed: %v", i, err)
		}
	}

	final, err := repo.GetRun(context.Background(), r.ID)
	if err != nil {
		t.Fatalf("get final run: %v", err)
	}
	if final.State != run.StateCancelled {
		t.Errorf("final state = %q, want cancelled", final.State)
	}
}

func TestPostgres_ConcurrentDifferentTargets_ExactlyOneWins(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)

	r := makeRun(t, repo)
	if _, err := repo.TransitionRun(context.Background(), r.ID, run.StateRunning); err != nil {
		t.Fatalf("→running: %v", err)
	}

	// Race two concurrent transitions: one wants succeeded, the
	// other wants failed. Exactly one should succeed; the other
	// must see the now-terminal state and fail with
	// InvalidTransitionError (terminal → terminal is forbidden).
	type result struct {
		state run.State
		err   error
	}
	results := make([]result, 2)
	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		_, err := repo.TransitionRun(context.Background(), r.ID, run.StateSucceeded)
		results[0] = result{run.StateSucceeded, err}
	}()
	go func() {
		defer wg.Done()
		_, err := repo.TransitionRun(context.Background(), r.ID, run.StateFailed)
		results[1] = result{run.StateFailed, err}
	}()
	wg.Wait()

	winners, losers := 0, 0
	for _, r := range results {
		if r.err == nil {
			winners++
			continue
		}
		var ite run.InvalidTransitionError
		if !errors.As(r.err, &ite) {
			t.Errorf("non-winner err = %v, want InvalidTransitionError", r.err)
			continue
		}
		losers++
	}
	if winners != 1 || losers != 1 {
		t.Errorf("winners=%d losers=%d, want 1 of each", winners, losers)
	}
}

func TestPostgres_StageLifecycle(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)

	r := makeRun(t, repo)
	s := makeStage(t, repo, r.ID, 0)

	if s.State != run.StageStatePending {
		t.Errorf("initial state = %q, want pending", s.State)
	}
	if s.StartedAt != nil {
		t.Errorf("StartedAt should be nil before running")
	}

	dispatched, err := repo.TransitionStage(context.Background(), s.ID, run.StageStateDispatched, nil)
	if err != nil {
		t.Fatalf("→dispatched: %v", err)
	}
	if dispatched.StartedAt != nil {
		t.Errorf("StartedAt should still be nil after dispatched")
	}

	running, err := repo.TransitionStage(context.Background(), s.ID, run.StageStateRunning, nil)
	if err != nil {
		t.Fatalf("→running: %v", err)
	}
	if running.StartedAt == nil {
		t.Errorf("StartedAt should be stamped on first entry to running")
	}

	succeeded, err := repo.TransitionStage(context.Background(), s.ID, run.StageStateSucceeded, nil)
	if err != nil {
		t.Fatalf("→succeeded: %v", err)
	}
	if succeeded.EndedAt == nil {
		t.Errorf("EndedAt should be stamped on terminal transition")
	}
}

// TestPostgres_StageDispatchedAtResetsOnRedispatch pins the #3335 invariant the
// deadline derivation relies on: dispatched_at (migration 0072 trigger) is
// RE-STAMPED on every transition into 'dispatched', so a fix-up re-dispatch
// resets it, while started_at (written under COALESCE) stays frozen at the
// original start. The reset is proven by comparing the two dispatched_at values
// against EACH OTHER — both DB-stamped by the trigger (same clock domain) —
// never against started_at, which TransitionStage stamps from the Go-side clock
// (a cross-clock comparison, #3048).
func TestPostgres_StageDispatchedAtResetsOnRedispatch(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()

	r := makeRun(t, repo)
	s := makeStage(t, repo, r.ID, 0)

	// First dispatch → running: dispatched_at and started_at both stamped.
	dispatched1, err := repo.TransitionStage(ctx, s.ID, run.StageStateDispatched, nil)
	if err != nil {
		t.Fatalf("→dispatched: %v", err)
	}
	if dispatched1.DispatchedAt == nil {
		t.Fatal("DispatchedAt should be stamped on first entry to dispatched")
	}
	dispatchedAt1 := *dispatched1.DispatchedAt
	running, err := repo.TransitionStage(ctx, s.ID, run.StageStateRunning, nil)
	if err != nil {
		t.Fatalf("→running: %v", err)
	}
	if running.StartedAt == nil {
		t.Fatal("StartedAt should be stamped on first entry to running")
	}
	started1 := *running.StartedAt

	// Model a fix-up re-open: running → awaiting_approval (the review gate) →
	// pending (the fix-up re-open edge) → dispatched again.
	if _, err := repo.TransitionStage(ctx, s.ID, run.StageStateAwaitingApproval, nil); err != nil {
		t.Fatalf("→awaiting_approval: %v", err)
	}
	if _, err := repo.TransitionStage(ctx, s.ID, run.StageStatePending, nil); err != nil {
		t.Fatalf("→pending (fix-up re-open): %v", err)
	}
	dispatched2, err := repo.TransitionStage(ctx, s.ID, run.StageStateDispatched, nil)
	if err != nil {
		t.Fatalf("→dispatched (re-dispatch): %v", err)
	}

	// dispatched_at RESET: the re-dispatch is stamped strictly AFTER the first
	// dispatch (both DB now(), separate transactions), proving the trigger
	// re-fired rather than the column surviving under COALESCE.
	if dispatched2.DispatchedAt == nil {
		t.Fatal("DispatchedAt should be re-stamped on re-dispatch")
	}
	if !dispatched2.DispatchedAt.After(dispatchedAt1) {
		t.Errorf("re-dispatch DispatchedAt = %v, want strictly after the first dispatch %v (reset)", dispatched2.DispatchedAt, dispatchedAt1)
	}
	// started_at FROZEN under COALESCE: unchanged by the re-dispatch.
	if dispatched2.StartedAt == nil || !dispatched2.StartedAt.Equal(started1) {
		t.Errorf("StartedAt = %v, want unchanged at %v (COALESCE, never overwritten)", dispatched2.StartedAt, started1)
	}
}

func TestPostgres_StageFailureRequiresCompletion(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)

	r := makeRun(t, repo)
	s := makeStage(t, repo, r.ID, 0)
	if _, err := repo.TransitionStage(context.Background(), s.ID, run.StageStateDispatched, nil); err != nil {
		t.Fatalf("→dispatched: %v", err)
	}
	if _, err := repo.TransitionStage(context.Background(), s.ID, run.StageStateRunning, nil); err != nil {
		t.Fatalf("→running: %v", err)
	}

	// Missing completion → adapter rejects.
	_, err := repo.TransitionStage(context.Background(), s.ID, run.StageStateFailed, nil)
	if err == nil {
		t.Fatal("expected error when failing without StageCompletion")
	}

	// With completion → succeeds and persists category + reason.
	cat := run.FailureA
	reason := "agent invoked /quit unexpectedly"
	failed, err := repo.TransitionStage(context.Background(), s.ID, run.StageStateFailed, &run.StageCompletion{
		FailureCategory: &cat,
		FailureReason:   &reason,
	})
	if err != nil {
		t.Fatalf("transition with completion: %v", err)
	}
	if failed.FailureCategory == nil || *failed.FailureCategory != run.FailureA {
		t.Errorf("FailureCategory = %v, want A", failed.FailureCategory)
	}
	if failed.FailureReason == nil || *failed.FailureReason != reason {
		t.Errorf("FailureReason = %v, want %q", failed.FailureReason, reason)
	}
}

// TestPostgres_TransitionStageFrom_MismatchRefused pins the CAS refusal
// against real Postgres (#1903): with the stage parked awaiting_children, a
// TransitionStageFrom anchored to the stale `pending` expected state must
// refuse atomically under the FOR UPDATE row lock — returning a typed
// StageStateChangedError and leaving the park's row completely unchanged (no
// failure metadata, no ended_at stamped).
func TestPostgres_TransitionStageFrom_MismatchRefused(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()

	r := makeRun(t, repo)
	s := makeStage(t, repo, r.ID, 0) // pending
	// Park it awaiting_children (pending → awaiting_children is a base edge).
	if _, err := repo.TransitionStage(ctx, s.ID, run.StageStateAwaitingChildren, nil); err != nil {
		t.Fatalf("park awaiting_children: %v", err)
	}

	cas, ok := repo.(run.StageCASTransitioner)
	if !ok {
		t.Fatal("postgres repo does not implement StageCASTransitioner")
	}
	cat := run.FailureC
	reason := "raced reap against a decomposed parent"
	_, err := cas.TransitionStageFrom(ctx, s.ID, run.StageStatePending, run.StageStateFailed,
		&run.StageCompletion{FailureCategory: &cat, FailureReason: &reason})
	if err == nil {
		t.Fatal("TransitionStageFrom against a stale expected state returned nil error")
	}
	var sce run.StageStateChangedError
	if !errors.As(err, &sce) {
		t.Fatalf("error = %v, want StageStateChangedError via errors.As", err)
	}
	if sce.Expected != run.StageStatePending || sce.Actual != run.StageStateAwaitingChildren {
		t.Errorf("StageStateChangedError = {expected:%q actual:%q}, want {pending awaiting_children}",
			sce.Expected, sce.Actual)
	}

	// The park row is intact: still awaiting_children, no failure metadata,
	// no ended_at stamped.
	cur, err := repo.GetStage(ctx, s.ID)
	if err != nil {
		t.Fatalf("get stage: %v", err)
	}
	if cur.State != run.StageStateAwaitingChildren {
		t.Errorf("state = %q, want awaiting_children (park preserved)", cur.State)
	}
	if cur.FailureCategory != nil || cur.FailureReason != nil {
		t.Errorf("failure metadata stamped on a refused CAS: cat=%v reason=%v",
			cur.FailureCategory, cur.FailureReason)
	}
	if cur.EndedAt != nil {
		t.Errorf("ended_at stamped on a refused CAS: %v", cur.EndedAt)
	}
}

// TestPostgres_TransitionStageFrom_MatchTransitions pins that when the
// expected from-state matches, TransitionStageFrom applies identical
// completion semantics to TransitionStage: the stage lands failed with the
// category/reason and a stamped ended_at (#1903).
func TestPostgres_TransitionStageFrom_MatchTransitions(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()

	r := makeRun(t, repo)
	s := makeStage(t, repo, r.ID, 0) // pending
	if _, err := repo.TransitionStage(ctx, s.ID, run.StageStateDispatched, nil); err != nil {
		t.Fatalf("→dispatched: %v", err)
	}
	if _, err := repo.TransitionStage(ctx, s.ID, run.StageStateRunning, nil); err != nil {
		t.Fatalf("→running: %v", err)
	}

	cas := repo.(run.StageCASTransitioner)
	cat := run.FailureB
	reason := "policy violation post-trace"
	got, err := cas.TransitionStageFrom(ctx, s.ID, run.StageStateRunning, run.StageStateFailed,
		&run.StageCompletion{FailureCategory: &cat, FailureReason: &reason})
	if err != nil {
		t.Fatalf("TransitionStageFrom (matching expected): %v", err)
	}
	if got.State != run.StageStateFailed {
		t.Errorf("state = %q, want failed", got.State)
	}
	if got.FailureCategory == nil || *got.FailureCategory != run.FailureB {
		t.Errorf("failure category = %v, want B", got.FailureCategory)
	}
	if got.FailureReason == nil || *got.FailureReason != reason {
		t.Errorf("failure reason = %v, want %q", got.FailureReason, reason)
	}
	if got.EndedAt == nil {
		t.Error("ended_at not stamped on terminal CAS transition")
	}
}

// attemptCAS returns the repo's StageAttemptCASTransitioner capability, taken
// through the constructor's Repository-typed return value so a decorator that
// erased the capability fails here rather than passing on the concrete type.
func attemptCAS(t *testing.T, repo run.Repository) run.StageAttemptCASTransitioner {
	t.Helper()
	cas, ok := repo.(run.StageAttemptCASTransitioner)
	if !ok {
		t.Fatal("postgres repo does not implement StageAttemptCASTransitioner")
	}
	return cas
}

// dispatchToRunning walks a stage into dispatched (the migration 0072 trigger
// stamps dispatched_at) and then running, returning the attempt token read
// back off the DB-stamped dispatched row.
func dispatchToRunning(t *testing.T, repo run.Repository, id uuid.UUID) string {
	t.Helper()
	ctx := context.Background()
	d, err := repo.TransitionStage(ctx, id, run.StageStateDispatched, nil)
	if err != nil {
		t.Fatalf("→dispatched: %v", err)
	}
	if d.DispatchedAt == nil {
		t.Fatal("PRECONDITION: dispatched_at not stamped on entry to dispatched")
	}
	if _, err := repo.TransitionStage(ctx, id, run.StageStateRunning, nil); err != nil {
		t.Fatalf("→running: %v", err)
	}
	return run.StageAttemptToken(d.DispatchedAt)
}

// redispatchToRunning drives the REAL retry cycle a superseded attempt races
// against: running → failed → RetryStage → pending → dispatched → running. The
// trigger re-stamps dispatched_at on the second entry into dispatched, so the
// returned token is attempt B. It asserts B != A loudly so a fixture that
// failed to re-stamp fails rather than greening the stale-attempt tests.
func redispatchToRunning(t *testing.T, repo run.Repository, id uuid.UUID, tokenA string) string {
	t.Helper()
	ctx := context.Background()
	cat := run.FailureC
	reason := "attempt A died"
	if _, err := repo.TransitionStage(ctx, id, run.StageStateFailed,
		&run.StageCompletion{FailureCategory: &cat, FailureReason: &reason}); err != nil {
		t.Fatalf("→failed: %v", err)
	}
	if _, err := repo.RetryStage(ctx, id, run.StageStatePending); err != nil {
		t.Fatalf("retry → pending: %v", err)
	}
	tokenB := dispatchToRunning(t, repo, id)
	if tokenB == "" || tokenB == tokenA {
		t.Fatalf("PRECONDITION: re-dispatch did not re-stamp the attempt: A=%q B=%q", tokenA, tokenB)
	}
	return tokenB
}

// assertStageUnchanged reads the stage back and asserts the refused CAS
// mutated nothing: same state, same dispatched_at attempt, no failure stamp.
func assertStageUnchanged(t *testing.T, repo run.Repository, id uuid.UUID, wantState run.StageState, wantAttempt string) {
	t.Helper()
	cur, err := repo.GetStage(context.Background(), id)
	if err != nil {
		t.Fatalf("get stage: %v", err)
	}
	if cur.State != wantState {
		t.Errorf("state = %q, want %q (refused CAS must not mutate)", cur.State, wantState)
	}
	if got := run.StageAttemptToken(cur.DispatchedAt); got != wantAttempt {
		t.Errorf("attempt = %q, want %q (live attempt preserved)", got, wantAttempt)
	}
	if cur.FailureCategory != nil || cur.FailureReason != nil || cur.EndedAt != nil {
		t.Errorf("refused CAS stamped completion: cat=%v reason=%v ended=%v",
			cur.FailureCategory, cur.FailureReason, cur.EndedAt)
	}
}

// TestPostgres_TransitionStageFromAttempt_MatchingAttemptTransitions pins the
// happy path against the real migration 0072 trigger (#3598): pinning the live
// attempt token read off the stage row lets running → failed apply.
func TestPostgres_TransitionStageFromAttempt_MatchingAttemptTransitions(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()

	r := makeRun(t, repo)
	s := makeStage(t, repo, r.ID, 0)
	token := dispatchToRunning(t, repo, s.ID)

	cat := run.FailureC
	reason := "runner self-report"
	got, err := attemptCAS(t, repo).TransitionStageFromAttempt(ctx, s.ID, run.StageStateRunning, run.StageStateFailed, token,
		&run.StageCompletion{FailureCategory: &cat, FailureReason: &reason})
	if err != nil {
		t.Fatalf("TransitionStageFromAttempt (live attempt): %v", err)
	}
	if got.State != run.StageStateFailed {
		t.Errorf("returned state = %q, want failed", got.State)
	}
	cur, err := repo.GetStage(ctx, s.ID)
	if err != nil {
		t.Fatalf("get stage: %v", err)
	}
	if cur.State != run.StageStateFailed {
		t.Errorf("read-back state = %q, want failed", cur.State)
	}
}

// TestPostgres_TransitionStageFromAttempt_StaleAttemptRefused is the case the
// whole #3598 change exists for: attempt A's token is captured from the row
// BEFORE a real retry cycle re-dispatches the stage as attempt B. The stage is
// `running` again, so the STATE predicate PASSES — only the in-transaction
// attempt predicate can refuse the write. It must return
// StageAttemptChangedError and leave attempt B's row untouched (state and
// dispatched_at read back unchanged).
func TestPostgres_TransitionStageFromAttempt_StaleAttemptRefused(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()

	r := makeRun(t, repo)
	s := makeStage(t, repo, r.ID, 0)
	tokenA := dispatchToRunning(t, repo, s.ID)
	tokenB := redispatchToRunning(t, repo, s.ID, tokenA)

	cat := run.FailureC
	reason := "stale report from attempt A"
	_, err := attemptCAS(t, repo).TransitionStageFromAttempt(ctx, s.ID, run.StageStateRunning, run.StageStateFailed, tokenA,
		&run.StageCompletion{FailureCategory: &cat, FailureReason: &reason})
	var ace run.StageAttemptChangedError
	if !errors.As(err, &ace) {
		t.Fatalf("error = %v, want StageAttemptChangedError via errors.As", err)
	}
	if ace.StageID != s.ID || ace.Expected != tokenA || ace.Actual != tokenB {
		t.Errorf("StageAttemptChangedError = %+v, want {stage:%s expected:%q actual:%q}", ace, s.ID, tokenA, tokenB)
	}
	assertStageUnchanged(t, repo, s.ID, run.StageStateRunning, tokenB)
}

// TestPostgres_TransitionStageFromAttempt_EmptyExpectedAttemptBehavesLikeStateOnlyCAS
// is the back-compat pin (#3598): an EMPTY expectedAttempt disables the
// attempt comparison, so after a re-dispatch the call applies exactly as
// TransitionStageFrom does, and a state mismatch still surfaces as
// StageStateChangedError (state is compared first, even with a pin).
func TestPostgres_TransitionStageFromAttempt_EmptyExpectedAttemptBehavesLikeStateOnlyCAS(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()
	cas := attemptCAS(t, repo)
	cat := run.FailureC
	reason := "state-only CAS"
	completion := &run.StageCompletion{FailureCategory: &cat, FailureReason: &reason}

	r := makeRun(t, repo)
	s := makeStage(t, repo, r.ID, 0)
	tokenA := dispatchToRunning(t, repo, s.ID)
	tokenB := redispatchToRunning(t, repo, s.ID, tokenA)

	// State mismatch wins over the attempt pin: a stale from-state pinned
	// with the LIVE attempt is a StageStateChangedError, not an attempt error.
	_, err := cas.TransitionStageFromAttempt(ctx, s.ID, run.StageStateDispatched, run.StageStateFailed, tokenB, completion)
	var sce run.StageStateChangedError
	if !errors.As(err, &sce) {
		t.Fatalf("state mismatch error = %v, want StageStateChangedError", err)
	}
	assertStageUnchanged(t, repo, s.ID, run.StageStateRunning, tokenB)

	// Empty attempt: attempt B's stage transitions on the state predicate alone.
	got, err := cas.TransitionStageFromAttempt(ctx, s.ID, run.StageStateRunning, run.StageStateFailed, "", completion)
	if err != nil {
		t.Fatalf("TransitionStageFromAttempt (empty attempt): %v", err)
	}
	if got.State != run.StageStateFailed {
		t.Errorf("state = %q, want failed (empty attempt = state-only CAS)", got.State)
	}
}

// TestPostgres_TransitionStageFromAttempt_StaleAttemptRefusedEvenWhenAlreadyInTargetState
// pins that the attempt comparison runs AHEAD of the same-state short-circuit
// (#3598): attempt A reporting running → running against a stage now running
// under attempt B must be REFUSED, not returned as a silent idempotent success.
func TestPostgres_TransitionStageFromAttempt_StaleAttemptRefusedEvenWhenAlreadyInTargetState(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()

	r := makeRun(t, repo)
	s := makeStage(t, repo, r.ID, 0)
	tokenA := dispatchToRunning(t, repo, s.ID)
	tokenB := redispatchToRunning(t, repo, s.ID, tokenA)

	_, err := attemptCAS(t, repo).TransitionStageFromAttempt(ctx, s.ID, run.StageStateRunning, run.StageStateRunning, tokenA, nil)
	var ace run.StageAttemptChangedError
	if !errors.As(err, &ace) {
		t.Fatalf("error = %v, want StageAttemptChangedError (attempt checked before the same-state short-circuit)", err)
	}
	assertStageUnchanged(t, repo, s.ID, run.StageStateRunning, tokenB)
}

// TestNewPostgresRepository_ImplementsStageCASTransitioner closes the
// interface-erasure half the concrete `var _ StageCASTransitioner =
// (*postgresRepo)(nil)` assertion cannot cover (#2672): the constructor's
// declared return type is the Repository INTERFACE, so a future decorator
// returned from NewPostgresRepository could erase the CAS capability while the
// concrete-value assertion stayed green. Asserting the returned VALUE satisfies
// run.StageCASTransitioner pins that the reap path's hard requirement survives
// whatever the constructor wraps around the repo. Pool-free: the constructor
// only stores the field (postgres.go:37) and never dereferences it, so this
// needs no testcontainer.
func TestNewPostgresRepository_ImplementsStageCASTransitioner(t *testing.T) {
	repo := run.NewPostgresRepository(nil)
	if _, ok := repo.(run.StageCASTransitioner); !ok {
		t.Fatalf("NewPostgresRepository(nil) returned a %T that does not implement run.StageCASTransitioner; "+
			"the reap path would refuse it at runtime", repo)
	}
}

func TestPostgres_ListStagesForRun_OrderedBySequence(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)

	r := makeRun(t, repo)
	// Insert out of order; expect listing returns sorted by sequence.
	makeStage(t, repo, r.ID, 2)
	makeStage(t, repo, r.ID, 0)
	makeStage(t, repo, r.ID, 1)

	stages, err := repo.ListStagesForRun(context.Background(), r.ID)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(stages) != 3 {
		t.Fatalf("len = %d, want 3", len(stages))
	}
	for i, s := range stages {
		if s.Sequence != i {
			t.Errorf("stages[%d].Sequence = %d, want %d", i, s.Sequence, i)
		}
	}
}

func TestPostgres_StageGate_RoundTripPreservesShape(t *testing.T) {
	// Per #213: the dispatcher writes the workflow-spec gate shape
	// onto the stages row so the review-stage UI can render it
	// without re-parsing the spec. Round-trip a populated Gate
	// (kind + blocking_checks + approvers) through CreateStage +
	// GetStage + ListStagesForRun and assert nothing's dropped.
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	r := makeRun(t, repo)

	s, err := repo.CreateStage(context.Background(), run.CreateStageParams{
		RunID:            r.ID,
		Sequence:         0,
		Type:             run.StageTypeReview,
		ExecutorKind:     run.ExecutorHuman,
		ExecutorRef:      "human",
		RequiresApproval: true,
		Gate: &run.Gate{
			Kind: run.GateKindApproval,
			Approvers: &run.GateApprovers{
				AnyOf: []string{"founder", "tech-lead"},
			},
		},
	})
	if err != nil {
		t.Fatalf("CreateStage: %v", err)
	}
	if s.Gate == nil {
		t.Fatal("CreateStage returned Gate=nil; want round-tripped shape")
	}
	if s.Gate.Kind != run.GateKindApproval {
		t.Errorf("Gate.Kind = %q, want approval", s.Gate.Kind)
	}
	if s.Gate.Approvers == nil || len(s.Gate.Approvers.AnyOf) != 2 {
		t.Fatalf("Gate.Approvers = %+v, want any_of with 2 entries", s.Gate.Approvers)
	}

	got, err := repo.GetStage(context.Background(), s.ID)
	if err != nil {
		t.Fatalf("GetStage: %v", err)
	}
	if got.Gate == nil || got.Gate.Kind != run.GateKindApproval {
		t.Errorf("GetStage Gate = %+v", got.Gate)
	}

	stages, err := repo.ListStagesForRun(context.Background(), r.ID)
	if err != nil {
		t.Fatalf("ListStagesForRun: %v", err)
	}
	if len(stages) != 1 || stages[0].Gate == nil {
		t.Fatalf("ListStagesForRun returned %d stages; first.Gate=%+v",
			len(stages), stages[0].Gate)
	}
}

func TestPostgres_ListReviewStagesAwaitingApproval_IncludesSLALess(t *testing.T) {
	// #725 regression at the persistence→repository seam: the merge
	// reconciler's listing must return review stages parked in
	// awaiting_approval REGARDLESS of gate_sla. The feature_change review
	// gate carries no sla, so the SLA ticker's gate_sla-filtered query
	// (ListStagesAwaitingApproval) hides it — which is exactly why the
	// reconciler needs its own SLA-independent query.
	//
	// The Go fake ignores gate_sla entirely, so only this real-SQL test
	// proves the WHERE clause is right (cf. #618: per-layer units pass
	// while the seam breaks).
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()

	// park transitions one review stage through the lifecycle to
	// awaiting_approval and returns its id.
	park := func(gateSLA *string) uuid.UUID {
		r := makeRun(t, repo)
		s, err := repo.CreateStage(ctx, run.CreateStageParams{
			RunID:            r.ID,
			Sequence:         0,
			Type:             run.StageTypeReview,
			ExecutorKind:     run.ExecutorHuman,
			ExecutorRef:      "human",
			RequiresApproval: true,
			GateSLA:          gateSLA,
		})
		if err != nil {
			t.Fatalf("CreateStage: %v", err)
		}
		for _, to := range []run.StageState{run.StageStateDispatched, run.StageStateRunning, run.StageStateAwaitingApproval} {
			if _, err := repo.TransitionStage(ctx, s.ID, to, nil); err != nil {
				t.Fatalf("→%s: %v", to, err)
			}
		}
		return s.ID
	}

	sla := "4_business_hours"
	slaLessID := park(nil)     // the bug-defining case
	slaBearingID := park(&sla) // the SLA ticker's case

	// New query: BOTH review stages, SLA-independent.
	reviewStages, err := repo.ListReviewStagesAwaitingApproval(ctx)
	if err != nil {
		t.Fatalf("ListReviewStagesAwaitingApproval: %v", err)
	}
	got := map[uuid.UUID]bool{}
	for _, s := range reviewStages {
		got[s.ID] = true
	}
	if !got[slaLessID] {
		t.Errorf("ListReviewStagesAwaitingApproval dropped the SLA-less review stage %s (the #725 bug)", slaLessID)
	}
	if !got[slaBearingID] {
		t.Errorf("ListReviewStagesAwaitingApproval dropped the SLA-bearing review stage %s", slaBearingID)
	}

	// Control: the unchanged SLA ticker query still excludes the SLA-less
	// stage and includes only the SLA-bearing one.
	slaStages, err := repo.ListStagesAwaitingApproval(ctx)
	if err != nil {
		t.Fatalf("ListStagesAwaitingApproval: %v", err)
	}
	slaGot := map[uuid.UUID]bool{}
	for _, s := range slaStages {
		slaGot[s.ID] = true
	}
	if slaGot[slaLessID] {
		t.Errorf("ListStagesAwaitingApproval returned the SLA-less stage %s; its gate_sla filter should exclude it", slaLessID)
	}
	if !slaGot[slaBearingID] {
		t.Errorf("ListStagesAwaitingApproval dropped the SLA-bearing stage %s", slaBearingID)
	}
}

func TestPostgres_DeployStage_PersistRoundTrip(t *testing.T) {
	// #1400 done-means: a real deploy stage row must be insertable and its
	// deploy-only type + states must round-trip through Postgres. Before
	// migration 0038 widened stages_type_check ('deploy') and
	// stages_state_check ('awaiting_deploy_approval' / 'awaiting_deployment'),
	// the CreateStage insert here failed with SQLSTATE 23514 (check_violation)
	// and the transitions were unreachable. The insert succeeding IS the
	// load-bearing assertion (the Go fake doesn't enforce the CHECK).
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()
	r := makeRun(t, repo)

	s, err := repo.CreateStage(ctx, run.CreateStageParams{
		RunID:        r.ID,
		Sequence:     0,
		Type:         run.StageTypeDeploy,
		ExecutorKind: run.ExecutorAgent,
		ExecutorRef:  "claude-code",
	})
	if err != nil {
		t.Fatalf("CreateStage(deploy): %v", err)
	}
	if s.Type != run.StageTypeDeploy {
		t.Errorf("CreateStage Type = %q, want %q", s.Type, run.StageTypeDeploy)
	}

	// Walk the deploy lifecycle: pending → awaiting_deploy_approval (the
	// pre-execution gate park) → dispatched → running → awaiting_deployment
	// (the in-flight external-pipeline poll). Each transition's persisted
	// state must satisfy the widened stages_state_check.
	for _, to := range []run.StageState{
		run.StageStateAwaitingDeployApproval,
		run.StageStateDispatched,
		run.StageStateRunning,
		run.StageStateAwaitingDeployment,
	} {
		got, err := repo.TransitionStage(ctx, s.ID, to, nil)
		if err != nil {
			t.Fatalf("→%s: %v", to, err)
		}
		if got.State != to {
			t.Errorf("after transition State = %q, want %q", got.State, to)
		}
	}

	// GetStage confirms the deploy type + the in-flight deploy state survive
	// a fresh read from Postgres.
	got, err := repo.GetStage(ctx, s.ID)
	if err != nil {
		t.Fatalf("GetStage: %v", err)
	}
	if got.Type != run.StageTypeDeploy {
		t.Errorf("GetStage Type = %q, want %q", got.Type, run.StageTypeDeploy)
	}
	if got.State != run.StageStateAwaitingDeployment {
		t.Errorf("GetStage State = %q, want %q", got.State, run.StageStateAwaitingDeployment)
	}
}

func TestPostgres_AcceptanceStage_PersistRoundTrip(t *testing.T) {
	// #1519 done-means: a real acceptance stage row must be insertable and its
	// type must round-trip through Postgres. This is the load-bearing test for
	// the "constant + migration MUST ship together" acceptance criterion:
	// before migration 0044 widened stages_type_check to admit 'acceptance',
	// the CreateStage insert here fails with SQLSTATE 23514 (check_violation) —
	// the Go fake doesn't enforce the CHECK, so only a real Postgres insert
	// proves the pairing (the exact #1390/#1399 deploy failure mode). Unlike
	// the deploy round-trip, acceptance adds NO new states: it walks the
	// existing agent-stage lifecycle exactly like review.
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()
	r := makeRun(t, repo)

	s, err := repo.CreateStage(ctx, run.CreateStageParams{
		RunID:        r.ID,
		Sequence:     0,
		Type:         run.StageTypeAcceptance,
		ExecutorKind: run.ExecutorAgent,
		ExecutorRef:  "claude-code",
	})
	if err != nil {
		t.Fatalf("CreateStage(acceptance): %v", err)
	}
	if s.Type != run.StageTypeAcceptance {
		t.Errorf("CreateStage Type = %q, want %q", s.Type, run.StageTypeAcceptance)
	}

	// Walk the ordinary agent-stage lifecycle: pending → dispatched → running
	// → succeeded. Each persisted state must satisfy the UNCHANGED
	// stages_state_check (0044 widens only the type CHECK).
	for _, to := range []run.StageState{
		run.StageStateDispatched,
		run.StageStateRunning,
		run.StageStateSucceeded,
	} {
		got, err := repo.TransitionStage(ctx, s.ID, to, nil)
		if err != nil {
			t.Fatalf("→%s: %v", to, err)
		}
		if got.State != to {
			t.Errorf("after transition State = %q, want %q", got.State, to)
		}
	}

	// GetStage confirms the acceptance type survives a fresh read from Postgres.
	got, err := repo.GetStage(ctx, s.ID)
	if err != nil {
		t.Fatalf("GetStage: %v", err)
	}
	if got.Type != run.StageTypeAcceptance {
		t.Errorf("GetStage Type = %q, want %q", got.Type, run.StageTypeAcceptance)
	}
	if got.State != run.StageStateSucceeded {
		t.Errorf("GetStage State = %q, want %q", got.State, run.StageStateSucceeded)
	}
}

// rollbackLister is the narrow type-assert for the rollback-pending listing,
// which is off the broad run.Repository interface by design (#1398).
type rollbackLister interface {
	ListDeployStagesRollbackPending(ctx context.Context) ([]*run.Stage, error)
}

func TestPostgres_ListDeployStagesRollbackPending(t *testing.T) {
	// #1398 done-means: the rollback scan must return a deploy stage with a
	// deployment_rollback_initiated audit entry and NO deployment_rollback_completed,
	// EXCLUDE one that has both, and EXCLUDE a non-deploy stage (the EXISTS /
	// NOT-EXISTS join across audit_entries is the crux — not compile-enforced).
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	lister, ok := repo.(rollbackLister)
	if !ok {
		t.Fatal("postgres repo does not implement ListDeployStagesRollbackPending")
	}
	auditRepo := audit.NewPostgresRepository(pool)
	ctx := context.Background()
	r := makeRun(t, repo)

	// deployStage parks a fresh deploy stage at a terminal (succeeded) state —
	// the realistic precondition for a rollback (only a settled deploy is
	// rolled back).
	deployStage := func(seq int) *run.Stage {
		s, err := repo.CreateStage(ctx, run.CreateStageParams{
			RunID: r.ID, Sequence: seq, Type: run.StageTypeDeploy,
			ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code",
		})
		if err != nil {
			t.Fatalf("CreateStage(deploy seq=%d): %v", seq, err)
		}
		// pending → awaiting_deploy_approval → dispatched → running →
		// awaiting_deployment → succeeded.
		for _, to := range []run.StageState{
			run.StageStateAwaitingDeployApproval, run.StageStateDispatched,
			run.StageStateRunning, run.StageStateAwaitingDeployment, run.StageStateSucceeded,
		} {
			if _, err := repo.TransitionStage(ctx, s.ID, to, nil); err != nil {
				t.Fatalf("→%s: %v", to, err)
			}
		}
		return s
	}
	appendAudit := func(stageID uuid.UUID, category string) {
		sid := stageID
		kind := audit.ActorKind("system")
		if _, err := auditRepo.AppendChained(ctx, audit.ChainAppendParams{
			RunID:     r.ID,
			StageID:   &sid,
			Timestamp: time.Now().UTC(),
			Category:  category,
			ActorKind: &kind,
			Payload:   []byte(`{"rollback":true}`),
		}); err != nil {
			t.Fatalf("append %s: %v", category, err)
		}
	}

	// A: initiated, NOT completed → pending (should be returned).
	pending := deployStage(0)
	appendAudit(pending.ID, "deployment_rollback_initiated")

	// B: initiated AND completed → finalized (should be EXCLUDED).
	done := deployStage(1)
	appendAudit(done.ID, "deployment_rollback_initiated")
	appendAudit(done.ID, "deployment_rollback_completed")

	// C: a non-deploy (plan) stage carrying a rollback_initiated entry →
	// EXCLUDED by the stage_type = 'deploy' filter.
	nonDeploy := makeStage(t, repo, r.ID, 2)
	appendAudit(nonDeploy.ID, "deployment_rollback_initiated")

	got, err := lister.ListDeployStagesRollbackPending(ctx)
	if err != nil {
		t.Fatalf("ListDeployStagesRollbackPending: %v", err)
	}
	ids := map[uuid.UUID]bool{}
	for _, s := range got {
		ids[s.ID] = true
	}
	if !ids[pending.ID] {
		t.Errorf("rollback-pending listing dropped the initiated-only deploy stage %s", pending.ID)
	}
	if ids[done.ID] {
		t.Errorf("rollback-pending listing included the already-completed deploy stage %s", done.ID)
	}
	if ids[nonDeploy.ID] {
		t.Errorf("rollback-pending listing included the non-deploy stage %s", nonDeploy.ID)
	}
}

func TestPostgres_ListStagesAwaitingApproval_IncludesDeployStage(t *testing.T) {
	// The SLA ticker's gate_sla-filtered query (ListStagesAwaitingApproval)
	// was broadened (#1390 / #1399) to also surface deploy stages parked at
	// awaiting_deploy_approval with a non-null gate_sla. This real-SQL test
	// pins that a deploy stage with a gate_sla is returned — the insert and
	// the awaiting_deploy_approval park both depend on migration 0038.
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()
	r := makeRun(t, repo)

	sla := "4_business_hours"
	s, err := repo.CreateStage(ctx, run.CreateStageParams{
		RunID:            r.ID,
		Sequence:         0,
		Type:             run.StageTypeDeploy,
		ExecutorKind:     run.ExecutorAgent,
		ExecutorRef:      "claude-code",
		RequiresApproval: true,
		GateSLA:          &sla,
	})
	if err != nil {
		t.Fatalf("CreateStage(deploy): %v", err)
	}
	// Park directly at the pre-execution gate (pending → awaiting_deploy_approval).
	if _, err := repo.TransitionStage(ctx, s.ID, run.StageStateAwaitingDeployApproval, nil); err != nil {
		t.Fatalf("→awaiting_deploy_approval: %v", err)
	}

	stages, err := repo.ListStagesAwaitingApproval(ctx)
	if err != nil {
		t.Fatalf("ListStagesAwaitingApproval: %v", err)
	}
	got := map[uuid.UUID]bool{}
	for _, st := range stages {
		got[st.ID] = true
	}
	if !got[s.ID] {
		t.Errorf("ListStagesAwaitingApproval dropped the awaiting_deploy_approval deploy stage %s (gate_sla set)", s.ID)
	}
}

func TestPostgres_StageGate_NilWhenSpecHasNoGate(t *testing.T) {
	// The dispatcher passes Gate=nil for gateless stages (e.g.
	// implement). The persisted row's Gate must come back nil too,
	// otherwise the UI would mis-render an "approval coming" panel
	// for a stage that's never going to need one.
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	r := makeRun(t, repo)

	s, err := repo.CreateStage(context.Background(), run.CreateStageParams{
		RunID:        r.ID,
		Sequence:     0,
		Type:         run.StageTypeImplement,
		ExecutorKind: run.ExecutorAgent,
		ExecutorRef:  "claude-code",
		// Gate omitted.
	})
	if err != nil {
		t.Fatal(err)
	}
	if s.Gate != nil {
		t.Errorf("CreateStage Gate = %+v, want nil", s.Gate)
	}
	got, err := repo.GetStage(context.Background(), s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Gate != nil {
		t.Errorf("GetStage Gate = %+v, want nil", got.Gate)
	}
}

func TestPostgres_TransitionStage_SameState_NoOp(t *testing.T) {
	// Pins the same-state no-op contract documented on
	// Repository.TransitionStage: when the stage is already in the
	// target state, the call must return the unchanged stage (nil
	// error) without bumping updated_at.
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)

	r := makeRun(t, repo)
	s := makeStage(t, repo, r.ID, 0)

	// Walk to succeeded via the normal lifecycle.
	if _, err := repo.TransitionStage(context.Background(), s.ID, run.StageStateDispatched, nil); err != nil {
		t.Fatalf("→dispatched: %v", err)
	}
	if _, err := repo.TransitionStage(context.Background(), s.ID, run.StageStateRunning, nil); err != nil {
		t.Fatalf("→running: %v", err)
	}
	first, err := repo.TransitionStage(context.Background(), s.ID, run.StageStateSucceeded, nil)
	if err != nil {
		t.Fatalf("→succeeded: %v", err)
	}

	// Call again with the same target state.
	second, err := repo.TransitionStage(context.Background(), s.ID, run.StageStateSucceeded, nil)
	if err != nil {
		t.Fatalf("same-state re-apply returned error: %v", err)
	}
	if second.State != run.StageStateSucceeded {
		t.Errorf("state = %q, want succeeded", second.State)
	}
	if first.UpdatedAt.UnixNano() != second.UpdatedAt.UnixNano() {
		t.Errorf("same-state re-apply mutated row (updated_at changed)")
	}
}

func TestPostgres_StageGate_CheckGateHasNoApprovers(t *testing.T) {
	// routine_change.workflows.yaml's review stage uses a check-only
	// gate (no approvers; just blocking_checks). The persisted Gate
	// must reflect Kind=check and Approvers=nil so the UI can
	// suppress the approval panel.
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	r := makeRun(t, repo)

	s, err := repo.CreateStage(context.Background(), run.CreateStageParams{
		RunID:        r.ID,
		Sequence:     0,
		Type:         run.StageTypeReview,
		ExecutorKind: run.ExecutorAgent,
		ExecutorRef:  "claude-code",
		Gate: &run.Gate{
			Kind: run.GateKindCheck,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if s.Gate == nil || s.Gate.Kind != run.GateKindCheck {
		t.Fatalf("Gate = %+v", s.Gate)
	}
	if s.Gate.Approvers != nil {
		t.Errorf("Approvers = %+v, want nil for check gate", s.Gate.Approvers)
	}
}

// runnerKindResolverRepo is the optional runner_kind reconciliation surface
// the trace handler consumes via capability assertion (#1346 / ADR-045).
// ResolveRunnerKind is not part of run.Repository (adding it would break the
// many hand-rolled fakes), so the test asserts for it the same way the
// server does.
type runnerKindResolverRepo interface {
	ResolveRunnerKind(ctx context.Context, runID uuid.UUID, observed string) (run.RunnerKindResolution, error)
}

func runnerKindResolver(t *testing.T, repo run.Repository) runnerKindResolverRepo {
	t.Helper()
	rk, ok := repo.(runnerKindResolverRepo)
	if !ok {
		t.Fatal("postgres repo does not implement ResolveRunnerKind")
	}
	return rk
}

// TestPostgres_ResolveRunnerKind_FirstReportFlipsAndLocks is the #1344 fix
// (done-means #1): an un-resolved run defaulting to github_actions, on its
// FIRST signed-manifest report of `local`, flips runner_kind to local and
// locks it (runner_kind_resolved=true).
func TestPostgres_ResolveRunnerKind_FirstReportFlipsAndLocks(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	rk := runnerKindResolver(t, repo)
	ctx := context.Background()

	r := makeRun(t, repo) // default runner_kind = github_actions, unresolved
	if r.RunnerKind != run.RunnerKindGitHubActions || r.RunnerKindResolved {
		t.Fatalf("seed: runner_kind=%q resolved=%v, want github_actions/false", r.RunnerKind, r.RunnerKindResolved)
	}

	res, err := rk.ResolveRunnerKind(ctx, r.ID, run.RunnerKindLocal)
	if err != nil {
		t.Fatalf("ResolveRunnerKind: %v", err)
	}
	if !res.Changed || res.Mismatch || res.Locked != run.RunnerKindLocal || res.Prior != run.RunnerKindGitHubActions {
		t.Errorf("resolution = %+v, want Changed locked=local prior=github_actions", res)
	}
	got, err := repo.GetRun(ctx, r.ID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if got.RunnerKind != run.RunnerKindLocal || !got.RunnerKindResolved {
		t.Errorf("persisted runner_kind=%q resolved=%v, want local/true", got.RunnerKind, got.RunnerKindResolved)
	}
}

// TestPostgres_ResolveRunnerKind_FirstReportLocksSameValue is done-means #2:
// a first report of github_actions on the github_actions-default run locks
// it (resolved=true) but reports Changed=false (the hint was already right).
func TestPostgres_ResolveRunnerKind_FirstReportLocksSameValue(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	rk := runnerKindResolver(t, repo)
	ctx := context.Background()

	r := makeRun(t, repo)
	res, err := rk.ResolveRunnerKind(ctx, r.ID, run.RunnerKindGitHubActions)
	if err != nil {
		t.Fatalf("ResolveRunnerKind: %v", err)
	}
	if res.Changed || res.Mismatch || res.Locked != run.RunnerKindGitHubActions {
		t.Errorf("resolution = %+v, want locked=github_actions not changed not mismatch", res)
	}
	got, err := repo.GetRun(ctx, r.ID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if got.RunnerKind != run.RunnerKindGitHubActions || !got.RunnerKindResolved {
		t.Errorf("persisted runner_kind=%q resolved=%v, want github_actions/true", got.RunnerKind, got.RunnerKindResolved)
	}
}

// TestPostgres_ResolveRunnerKind_MismatchLeavesRowUnchanged is done-means #3,
// BOTH guardrail directions: once a run is LOCKED, a later report disagreeing
// with the locked kind returns Mismatch and does NOT mutate the row.
func TestPostgres_ResolveRunnerKind_MismatchLeavesRowUnchanged(t *testing.T) {
	cases := []struct {
		name        string
		lockTo      string
		thenObserve string
	}{
		{name: "locked_local_observe_github", lockTo: run.RunnerKindLocal, thenObserve: run.RunnerKindGitHubActions},
		{name: "locked_github_observe_local", lockTo: run.RunnerKindGitHubActions, thenObserve: run.RunnerKindLocal},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pool := pgtest.NewPool(t)
			repo := run.NewPostgresRepository(pool)
			rk := runnerKindResolver(t, repo)
			ctx := context.Background()

			r := makeRun(t, repo)
			// First report locks runner_kind to lockTo.
			if _, err := rk.ResolveRunnerKind(ctx, r.ID, tc.lockTo); err != nil {
				t.Fatalf("lock ResolveRunnerKind: %v", err)
			}
			// Disagreeing second report.
			res, err := rk.ResolveRunnerKind(ctx, r.ID, tc.thenObserve)
			if err != nil {
				t.Fatalf("mismatch ResolveRunnerKind: %v", err)
			}
			if !res.Mismatch || res.Changed {
				t.Errorf("resolution = %+v, want Mismatch not Changed", res)
			}
			if res.Prior != tc.lockTo || res.Observed != tc.thenObserve {
				t.Errorf("resolution prior/observed = %q/%q, want %q/%q", res.Prior, res.Observed, tc.lockTo, tc.thenObserve)
			}
			got, err := repo.GetRun(ctx, r.ID)
			if err != nil {
				t.Fatalf("GetRun: %v", err)
			}
			if got.RunnerKind != tc.lockTo || !got.RunnerKindResolved {
				t.Errorf("row mutated on mismatch: runner_kind=%q resolved=%v, want %q/true (unchanged)", got.RunnerKind, got.RunnerKindResolved, tc.lockTo)
			}
		})
	}
}

// TestPostgres_ResolveRunnerKind_UnrecognizedReportIsNoOp covers the
// fail-closed guard: an empty or non-ValidRunnerKind observed value never
// persists (the create-time hint stands) and returns the zero resolution.
func TestPostgres_ResolveRunnerKind_UnrecognizedReportIsNoOp(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	rk := runnerKindResolver(t, repo)
	ctx := context.Background()

	r := makeRun(t, repo)
	for _, observed := range []string{"", "kubernetes", "GITHUB_ACTIONS"} {
		res, err := rk.ResolveRunnerKind(ctx, r.ID, observed)
		if err != nil {
			t.Fatalf("ResolveRunnerKind(%q): %v", observed, err)
		}
		if res != (run.RunnerKindResolution{}) {
			t.Errorf("ResolveRunnerKind(%q) = %+v, want zero (no-op)", observed, res)
		}
	}
	got, err := repo.GetRun(ctx, r.ID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if got.RunnerKind != run.RunnerKindGitHubActions || got.RunnerKindResolved {
		t.Errorf("row mutated by unrecognized report: runner_kind=%q resolved=%v, want github_actions/false", got.RunnerKind, got.RunnerKindResolved)
	}
}

// TestPostgres_ResolveRunnerKind_NotFound covers the missing-run error
// branch: a valid observed value against a non-existent run returns
// ErrNotFound (which the trace handler degrades to a WARN).
func TestPostgres_ResolveRunnerKind_NotFound(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	rk := runnerKindResolver(t, repo)

	_, err := rk.ResolveRunnerKind(context.Background(), uuid.New(), run.RunnerKindLocal)
	if !errors.Is(err, run.ErrNotFound) {
		t.Errorf("ResolveRunnerKind on missing run = %v, want ErrNotFound", err)
	}
}

// costRepo is the optional cost-rollup surface the trace handler
// consumes via capability assertion (#649 / #688). AddRunCost and
// SumWorkflowCostInRange are not part of run.Repository, so the test
// asserts for them the same way the server does.
type costRepo interface {
	AddRunCost(ctx context.Context, id uuid.UUID, deltaUSD float64, resolvedModel string) (*run.Run, error)
	SumWorkflowCostInRange(ctx context.Context, repo, workflowID string, from, to time.Time) (float64, error)
}

func TestPostgres_SumWorkflowCostInRange(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	cr, ok := repo.(costRepo)
	if !ok {
		t.Fatal("postgres repo does not implement AddRunCost/SumWorkflowCostInRange")
	}
	ctx := context.Background()

	// Two feature_change runs in the same repo + one routine_change run,
	// plus a feature_change run in a different repo. The window sum must
	// filter on (repo, workflow_id) and the [from, to) range.
	r1 := makeRun(t, repo) // feature_change @ kuhlman-labs/fishhawk
	r2 := makeRun(t, repo) // feature_change @ kuhlman-labs/fishhawk
	r3, err := repo.CreateRun(ctx, run.CreateRunParams{
		Repo: "kuhlman-labs/fishhawk", WorkflowID: "routine_change",
		WorkflowSHA: "deadbeef", TriggerSource: run.TriggerCLI,
	})
	if err != nil {
		t.Fatalf("create routine_change run: %v", err)
	}
	rOther, err := repo.CreateRun(ctx, run.CreateRunParams{
		Repo: "other/repo", WorkflowID: "feature_change",
		WorkflowSHA: "deadbeef", TriggerSource: run.TriggerCLI,
	})
	if err != nil {
		t.Fatalf("create other-repo run: %v", err)
	}

	for _, c := range []struct {
		id  uuid.UUID
		usd float64
	}{
		{r1.ID, 10}, {r2.ID, 5}, {r3.ID, 100}, {rOther.ID, 7},
	} {
		if _, err := cr.AddRunCost(ctx, c.id, c.usd, "claude"); err != nil {
			t.Fatalf("add run cost: %v", err)
		}
	}

	now := time.Now()
	from := now.Add(-time.Hour)
	to := now.Add(time.Hour)

	// feature_change @ fishhawk over the current window: 10 + 5.
	got, err := cr.SumWorkflowCostInRange(ctx, "kuhlman-labs/fishhawk", "feature_change", from, to)
	if err != nil {
		t.Fatalf("sum feature_change: %v", err)
	}
	if got != 15 {
		t.Errorf("feature_change sum = %v, want 15", got)
	}

	// routine_change is summed separately (workflow_id filter).
	got, err = cr.SumWorkflowCostInRange(ctx, "kuhlman-labs/fishhawk", "routine_change", from, to)
	if err != nil {
		t.Fatalf("sum routine_change: %v", err)
	}
	if got != 100 {
		t.Errorf("routine_change sum = %v, want 100", got)
	}

	// A different repo's runs never leak into the sum (repo filter).
	got, err = cr.SumWorkflowCostInRange(ctx, "kuhlman-labs/fishhawk", "feature_change",
		now.Add(2*time.Hour), now.Add(3*time.Hour))
	if err != nil {
		t.Fatalf("sum future window: %v", err)
	}
	if got != 0 {
		t.Errorf("future-window sum = %v, want 0 (range excludes all runs)", got)
	}

	// An empty match returns 0, never an error (COALESCE).
	got, err = cr.SumWorkflowCostInRange(ctx, "kuhlman-labs/fishhawk", "no_such_workflow", from, to)
	if err != nil {
		t.Fatalf("sum unknown workflow: %v", err)
	}
	if got != 0 {
		t.Errorf("unknown-workflow sum = %v, want 0", got)
	}
}

// resumeAppender is the optional combined-commit capability the
// clarification handler type-asserts on the concrete postgres repo
// (#1090). It is not part of run.Repository, so the test asserts it the
// same way the handler does.
type resumeAppender interface {
	ResumeAwaitingInputAndAppend(ctx context.Context, stageID uuid.UUID, p audit.ChainAppendParams) (*run.Stage, bool, error)
}

// seedAwaitingInputStage creates a run + plan stage and walks it
// pending → running → awaiting_input, the state a clarification_request
// parks a plan stage at.
func seedAwaitingInputStage(t *testing.T, repo run.Repository) (*run.Run, *run.Stage) {
	t.Helper()
	ctx := context.Background()
	r := makeRun(t, repo)
	s := makeStage(t, repo, r.ID, 0)
	for _, to := range []run.StageState{run.StageStateDispatched, run.StageStateRunning} {
		if _, err := repo.TransitionStage(ctx, s.ID, to, nil); err != nil {
			t.Fatalf("transition to %s: %v", to, err)
		}
	}
	parked, err := repo.TransitionStage(ctx, s.ID, run.StageStateAwaitingInput, nil)
	if err != nil {
		t.Fatalf("transition to awaiting_input: %v", err)
	}
	return r, parked
}

// clarificationParams builds a clarification_answered ChainAppendParams
// for the run/stage with the given JSON payload bytes.
func clarificationParams(runID, stageID uuid.UUID, payload []byte) audit.ChainAppendParams {
	sid := stageID
	subject := "operator@example.com"
	kind := audit.ActorKind("user")
	return audit.ChainAppendParams{
		RunID:        runID,
		StageID:      &sid,
		Timestamp:    time.Now().UTC(),
		Category:     "clarification_answered",
		ActorKind:    &kind,
		ActorSubject: &subject,
		Payload:      payload,
	}
}

func TestPostgres_ResumeAwaitingInputAndAppend_HappyPath(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ra, ok := repo.(resumeAppender)
	if !ok {
		t.Fatal("postgres repo does not implement ResumeAwaitingInputAndAppend")
	}
	auditRepo := audit.NewPostgresRepository(pool)
	ctx := context.Background()

	r, parked := seedAwaitingInputStage(t, repo)
	payload := []byte(`{"conditions":"Q1: Postgres"}`)

	stage, won, err := ra.ResumeAwaitingInputAndAppend(ctx, parked.ID, clarificationParams(r.ID, parked.ID, payload))
	if err != nil {
		t.Fatalf("ResumeAwaitingInputAndAppend: %v", err)
	}
	if !won {
		t.Fatal("won = false, want true for the single resuming caller")
	}
	if stage.State != run.StageStatePending {
		t.Errorf("stage state = %q, want pending", stage.State)
	}

	// The stage really committed at pending.
	got, err := repo.GetStage(ctx, parked.ID)
	if err != nil {
		t.Fatalf("GetStage: %v", err)
	}
	if got.State != run.StageStatePending {
		t.Errorf("persisted stage state = %q, want pending", got.State)
	}

	// Exactly one clarification_answered entry persisted in the same tx.
	entries, err := auditRepo.ListForRunByCategory(ctx, r.ID, "clarification_answered")
	if err != nil {
		t.Fatalf("ListForRunByCategory: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("clarification_answered entries = %d, want 1", len(entries))
	}
}

func TestPostgres_ResumeAwaitingInputAndAppend_AppendFailureRollsBack(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ra, ok := repo.(resumeAppender)
	if !ok {
		t.Fatal("postgres repo does not implement ResumeAwaitingInputAndAppend")
	}
	auditRepo := audit.NewPostgresRepository(pool)
	ctx := context.Background()

	r, parked := seedAwaitingInputStage(t, repo)

	// PostgreSQL jsonb rejects the \u0000 unicode escape in string values,
	// so the audit INSERT fails AFTER the stage CAS — the whole transaction
	// must roll back, leaving the stage at awaiting_input.
	payload := []byte(`{"conditions":"\u0000"}`)
	stage, won, err := ra.ResumeAwaitingInputAndAppend(ctx, parked.ID, clarificationParams(r.ID, parked.ID, payload))
	if err == nil {
		t.Fatal("expected an error from the jsonb \\u0000 append, got nil")
	}
	if won {
		t.Error("won = true on a rolled-back transaction; want false")
	}
	if stage != nil {
		t.Errorf("stage = %+v on failure, want nil", stage)
	}

	// The stage stayed re-answerable at awaiting_input (rollback worked).
	got, err := repo.GetStage(ctx, parked.ID)
	if err != nil {
		t.Fatalf("GetStage: %v", err)
	}
	if got.State != run.StageStateAwaitingInput {
		t.Errorf("stage state = %q after rollback, want awaiting_input", got.State)
	}

	// No orphaned audit entry.
	entries, err := auditRepo.ListForRunByCategory(ctx, r.ID, "clarification_answered")
	if err != nil {
		t.Fatalf("ListForRunByCategory: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("clarification_answered entries = %d after rollback, want 0", len(entries))
	}
}

func TestPostgres_ResumeAwaitingInputAndAppend_LoserCAS(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ra, ok := repo.(resumeAppender)
	if !ok {
		t.Fatal("postgres repo does not implement ResumeAwaitingInputAndAppend")
	}
	auditRepo := audit.NewPostgresRepository(pool)
	ctx := context.Background()

	r, parked := seedAwaitingInputStage(t, repo)

	// First caller wins and moves the stage to pending.
	if _, won, err := ra.ResumeAwaitingInputAndAppend(ctx, parked.ID, clarificationParams(r.ID, parked.ID, []byte(`{"conditions":"first"}`))); err != nil || !won {
		t.Fatalf("first call: won=%v err=%v, want won=true err=nil", won, err)
	}

	// Second caller observes the stage already pending: won=false, no new
	// audit entry, no error.
	stage, won, err := ra.ResumeAwaitingInputAndAppend(ctx, parked.ID, clarificationParams(r.ID, parked.ID, []byte(`{"conditions":"second"}`)))
	if err != nil {
		t.Fatalf("second call err = %v, want nil", err)
	}
	if won {
		t.Error("second call won = true, want false (loser of the CAS)")
	}
	if stage == nil || stage.State != run.StageStatePending {
		t.Errorf("loser stage = %+v, want pending row", stage)
	}

	entries, err := auditRepo.ListForRunByCategory(ctx, r.ID, "clarification_answered")
	if err != nil {
		t.Fatalf("ListForRunByCategory: %v", err)
	}
	if len(entries) != 1 {
		t.Errorf("clarification_answered entries = %d, want 1 (loser must not append)", len(entries))
	}
}

func TestPostgres_ResumeAwaitingInputAndAppend_MissingStage(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ra, ok := repo.(resumeAppender)
	if !ok {
		t.Fatal("postgres repo does not implement ResumeAwaitingInputAndAppend")
	}
	ctx := context.Background()

	_, won, err := ra.ResumeAwaitingInputAndAppend(ctx, uuid.New(), clarificationParams(uuid.New(), uuid.New(), []byte(`{}`)))
	if !errors.Is(err, run.ErrNotFound) {
		t.Fatalf("err = %v, want run.ErrNotFound", err)
	}
	if won {
		t.Error("won = true for a missing stage, want false")
	}
}

// scopeCompletenessParker is the optional combined-commit capability the
// pull-request park handler type-asserts on the concrete postgres repo
// (#1231). Like resumeAppender it is not part of run.Repository, so the
// test asserts it the same way the handler does.
type scopeCompletenessParker interface {
	ParkScopeCompletenessAndAppend(ctx context.Context, stageID uuid.UUID, park run.ScopeCompletenessPark, p audit.ChainAppendParams) (*run.Stage, bool, error)
}

// seedRunningImplementStage creates a run + implement stage and walks it
// pending → dispatched → running, the state a missing-declared-scope-file
// park fires from.
func seedRunningImplementStage(t *testing.T, repo run.Repository) (*run.Run, *run.Stage) {
	t.Helper()
	ctx := context.Background()
	r := makeRun(t, repo)
	s, err := repo.CreateStage(ctx, run.CreateStageParams{
		RunID:        r.ID,
		Sequence:     0,
		Type:         run.StageTypeImplement,
		ExecutorKind: run.ExecutorAgent,
		ExecutorRef:  "claude-code",
	})
	if err != nil {
		t.Fatalf("create implement stage: %v", err)
	}
	for _, to := range []run.StageState{run.StageStateDispatched, run.StageStateRunning} {
		if _, err := repo.TransitionStage(ctx, s.ID, to, nil); err != nil {
			t.Fatalf("transition to %s: %v", to, err)
		}
	}
	running, err := repo.GetStage(ctx, s.ID)
	if err != nil {
		t.Fatalf("GetStage: %v", err)
	}
	return r, running
}

// parkParams builds a scope_completeness_parked ChainAppendParams.
func parkParams(runID, stageID uuid.UUID, payload []byte) audit.ChainAppendParams {
	sid := stageID
	subject := "system"
	kind := audit.ActorKind("system")
	return audit.ChainAppendParams{
		RunID:        runID,
		StageID:      &sid,
		Timestamp:    time.Now().UTC(),
		Category:     "scope_completeness_parked",
		ActorKind:    &kind,
		ActorSubject: &subject,
		Payload:      payload,
	}
}

func TestPostgres_ParkScopeCompletenessAndAppend_RoundTrip(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	pk, ok := repo.(scopeCompletenessParker)
	if !ok {
		t.Fatal("postgres repo does not implement ParkScopeCompletenessAndAppend")
	}
	auditRepo := audit.NewPostgresRepository(pool)
	ctx := context.Background()

	r, running := seedRunningImplementStage(t, repo)
	park := run.ScopeCompletenessPark{
		HeldCommitSHA:   "1111111111111111111111111111111111111111",
		RunBranch:       "fishhawk/run-aaa/slice-0",
		VerifiedTreeSHA: "2222222222222222222222222222222222222222",
		// #2563: the base commit the held commit was built on rides the same
		// JSONB column (no migration) — the exempt resume ships it as base_sha.
		BaseSHA:      "5555555555555555555555555555555555555555",
		MissingPaths: []string{"backend/internal/foo/foo_test.go", "docs/foo.md"},
		// #2501: the second shortfall class rides the same JSONB column.
		UnsatisfiedAssertions: []run.UnsatisfiedAssertion{
			{Type: "file_contains", Path: "backend/internal/foo/foo.go", Literal: "ALPHA"},
			{Type: "test_asserts", Path: "backend/internal/foo/foo_test.go", Literal: "BETA"},
		},
	}

	stage, won, err := pk.ParkScopeCompletenessAndAppend(ctx, running.ID, park, parkParams(r.ID, running.ID, []byte(`{"k":"v"}`)))
	if err != nil {
		t.Fatalf("ParkScopeCompletenessAndAppend: %v", err)
	}
	if !won {
		t.Fatal("won = false, want true for the single parking caller")
	}
	if stage.State != run.StageStateAwaitingScopeDecision {
		t.Errorf("stage state = %q, want awaiting_scope_decision", stage.State)
	}
	// The Stage the park returns carries the row's dispatch clock (#2880: the
	// E45.22 / #2043 regeneration restored progress + dispatched_at to the
	// ParkScopeCompleteness RETURNING list). Compared against the row's own
	// dispatched_at read back from Postgres — the same clock domain — never a
	// Go-side time.Now() (#3048).
	if stage.DispatchedAt == nil {
		t.Fatal("returned Stage.DispatchedAt = nil, want the dispatched row's dispatched_at")
	}
	var rowDispatchedAt time.Time
	if err := pool.QueryRow(ctx, `SELECT dispatched_at FROM stages WHERE id = $1`, running.ID).Scan(&rowDispatchedAt); err != nil {
		t.Fatalf("read dispatched_at: %v", err)
	}
	if !stage.DispatchedAt.Equal(rowDispatchedAt) {
		t.Errorf("returned Stage.DispatchedAt = %v, want the row's dispatched_at %v", stage.DispatchedAt, rowDispatchedAt)
	}

	// The park payload round-trips through the JSONB column on a fresh read.
	got, err := repo.GetStage(ctx, running.ID)
	if err != nil {
		t.Fatalf("GetStage: %v", err)
	}
	if got.State != run.StageStateAwaitingScopeDecision {
		t.Errorf("persisted stage state = %q, want awaiting_scope_decision", got.State)
	}
	if got.ScopeCompletenessPark == nil {
		t.Fatal("persisted ScopeCompletenessPark = nil, want round-tripped payload")
	}
	if got.ScopeCompletenessPark.HeldCommitSHA != park.HeldCommitSHA ||
		got.ScopeCompletenessPark.RunBranch != park.RunBranch ||
		got.ScopeCompletenessPark.VerifiedTreeSHA != park.VerifiedTreeSHA ||
		got.ScopeCompletenessPark.BaseSHA != park.BaseSHA ||
		len(got.ScopeCompletenessPark.MissingPaths) != 2 {
		t.Errorf("ScopeCompletenessPark = %+v, want %+v", got.ScopeCompletenessPark, park)
	}
	// #2501: the assertion-class shortfall survives the JSONB write/read with
	// Type/Path/Literal intact and order preserved.
	gotAssertions := got.ScopeCompletenessPark.UnsatisfiedAssertions
	if len(gotAssertions) != 2 {
		t.Fatalf("UnsatisfiedAssertions = %+v, want 2 entries", gotAssertions)
	}
	if gotAssertions[0] != park.UnsatisfiedAssertions[0] || gotAssertions[1] != park.UnsatisfiedAssertions[1] {
		t.Errorf("UnsatisfiedAssertions = %+v, want %+v (order-preserving, fields intact)",
			gotAssertions, park.UnsatisfiedAssertions)
	}

	// Exactly one scope_completeness_parked entry persisted in the same tx.
	entries, err := auditRepo.ListForRunByCategory(ctx, r.ID, "scope_completeness_parked")
	if err != nil {
		t.Fatalf("ListForRunByCategory: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("scope_completeness_parked entries = %d, want 1", len(entries))
	}
}

// TestPostgres_ParkScopeCompletenessAndAppend_AssertionOnlyRoundTrip pins the
// #2501 assertion-CLASS park: a park carrying an EMPTY MissingPaths and a
// non-empty UnsatisfiedAssertions round-trips through the JSONB column intact.
func TestPostgres_ParkScopeCompletenessAndAppend_AssertionOnlyRoundTrip(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	pk, ok := repo.(scopeCompletenessParker)
	if !ok {
		t.Fatal("postgres repo does not implement ParkScopeCompletenessAndAppend")
	}
	ctx := context.Background()

	r, running := seedRunningImplementStage(t, repo)
	park := run.ScopeCompletenessPark{
		HeldCommitSHA:   "3333333333333333333333333333333333333333",
		RunBranch:       "fishhawk/run-bbb/stage-0",
		VerifiedTreeSHA: "4444444444444444444444444444444444444444",
		UnsatisfiedAssertions: []run.UnsatisfiedAssertion{
			{Type: "file_contains", Path: "docs/api/v0.md", Literal: "unsatisfied_assertions"},
		},
	}
	if _, won, err := pk.ParkScopeCompletenessAndAppend(ctx, running.ID, park, parkParams(r.ID, running.ID, []byte(`{}`))); err != nil || !won {
		t.Fatalf("park: won=%v err=%v", won, err)
	}
	got, err := repo.GetStage(ctx, running.ID)
	if err != nil {
		t.Fatalf("GetStage: %v", err)
	}
	if got.ScopeCompletenessPark == nil {
		t.Fatal("persisted ScopeCompletenessPark = nil")
	}
	if len(got.ScopeCompletenessPark.MissingPaths) != 0 {
		t.Errorf("assertion-only park must persist no missing paths, got %v", got.ScopeCompletenessPark.MissingPaths)
	}
	if len(got.ScopeCompletenessPark.UnsatisfiedAssertions) != 1 ||
		got.ScopeCompletenessPark.UnsatisfiedAssertions[0] != park.UnsatisfiedAssertions[0] {
		t.Errorf("UnsatisfiedAssertions = %+v, want %+v",
			got.ScopeCompletenessPark.UnsatisfiedAssertions, park.UnsatisfiedAssertions)
	}
}

func TestPostgres_ParkScopeCompletenessAndAppend_LoserCAS(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	pk := repo.(scopeCompletenessParker)
	auditRepo := audit.NewPostgresRepository(pool)
	ctx := context.Background()

	r, running := seedRunningImplementStage(t, repo)
	park := run.ScopeCompletenessPark{HeldCommitSHA: "abc", RunBranch: "b", VerifiedTreeSHA: "t", MissingPaths: []string{"x"}}

	// First caller wins.
	if _, won, err := pk.ParkScopeCompletenessAndAppend(ctx, running.ID, park, parkParams(r.ID, running.ID, []byte(`{}`))); err != nil || !won {
		t.Fatalf("first park: won=%v err=%v, want won=true nil", won, err)
	}
	// Second caller observes the stage already left running → no-op, won=false,
	// and must NOT append a second audit entry.
	stage, won, err := pk.ParkScopeCompletenessAndAppend(ctx, running.ID, park, parkParams(r.ID, running.ID, []byte(`{}`)))
	if err != nil {
		t.Fatalf("second park err = %v, want nil", err)
	}
	if won {
		t.Error("won = true for the losing caller, want false")
	}
	if stage == nil || stage.State != run.StageStateAwaitingScopeDecision {
		t.Errorf("loser stage = %+v, want awaiting_scope_decision row", stage)
	}
	entries, err := auditRepo.ListForRunByCategory(ctx, r.ID, "scope_completeness_parked")
	if err != nil {
		t.Fatalf("ListForRunByCategory: %v", err)
	}
	if len(entries) != 1 {
		t.Errorf("scope_completeness_parked entries = %d, want 1 (loser must not append)", len(entries))
	}
}

// seedParkedImplementStage creates an implement stage parked in
// awaiting_scope_decision, through the real parker, holding heldCommit.
func seedParkedImplementStage(t *testing.T, repo run.Repository, heldCommit string) (*run.Run, *run.Stage) {
	t.Helper()
	r, running := seedRunningImplementStage(t, repo)
	return r, parkRunningStage(t, repo, r.ID, running.ID, heldCommit)
}

func parkRunningStage(t *testing.T, repo run.Repository, runID, stageID uuid.UUID, heldCommit string) *run.Stage {
	t.Helper()
	park := run.ScopeCompletenessPark{HeldCommitSHA: heldCommit, RunBranch: "b", VerifiedTreeSHA: "t", MissingPaths: []string{"x"}}
	parked, won, err := repo.(scopeCompletenessParker).ParkScopeCompletenessAndAppend(
		context.Background(), stageID, park, parkParams(runID, stageID, []byte(`{}`)))
	if err != nil || !won {
		t.Fatalf("park: won=%v err=%v, want won=true nil", won, err)
	}
	return parked
}

const (
	scopeExemptedCategory = "scope_completeness_exempted"
	scopeFailedCategory   = "scope_completeness_failed"
)

// scopeDecisionParams builds a decision audit entry for category with payload.
func scopeDecisionParams(runID, stageID uuid.UUID, category string, payload []byte) audit.ChainAppendParams {
	p := parkParams(runID, stageID, payload)
	p.Category = category
	return p
}

// scopeParkVerbs drives both ScopeParkDecider verbs from one table.
var scopeParkVerbs = []struct {
	name, category string
	target         run.StageState
	decide         func(ctx context.Context, d run.ScopeParkDecider, stageID uuid.UUID, attempt string, p audit.ChainAppendParams) (*run.Stage, bool, error)
}{
	{"exempt", scopeExemptedCategory, run.StageStatePending,
		func(ctx context.Context, d run.ScopeParkDecider, stageID uuid.UUID, attempt string, p audit.ChainAppendParams) (*run.Stage, bool, error) {
			return d.ExemptScopeParkAndAppend(ctx, stageID, attempt, p)
		}},
	{"fail", scopeFailedCategory, run.StageStateFailed,
		func(ctx context.Context, d run.ScopeParkDecider, stageID uuid.UUID, attempt string, p audit.ChainAppendParams) (*run.Stage, bool, error) {
			return d.FailScopeParkAndAppend(ctx, stageID, attempt, "the shortfall is load-bearing", p)
		}},
}

func scopeEntryCount(t *testing.T, auditRepo audit.Repository, runID uuid.UUID, category string) int {
	t.Helper()
	entries, err := auditRepo.ListForRunByCategory(context.Background(), runID, category)
	if err != nil {
		t.Fatalf("ListForRunByCategory(%s): %v", category, err)
	}
	return len(entries)
}

func stageStateOf(t *testing.T, repo run.Repository, stageID uuid.UUID) run.StageState {
	t.Helper()
	got, err := repo.GetStage(context.Background(), stageID)
	if err != nil {
		t.Fatalf("GetStage: %v", err)
	}
	return got.State
}

func TestPostgres_ScopeParkDecision_ExemptCommitsBoth(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	decider := repo.(run.ScopeParkDecider)
	auditRepo := audit.NewPostgresRepository(pool)
	ctx := context.Background()

	var terminal atomic.Int32
	repo.(run.StageTerminalObservable).SetStageTerminalObserver(func(context.Context, *run.Stage) { terminal.Add(1) })

	r, parked := seedParkedImplementStage(t, repo, "abc")
	stage, won, err := decider.ExemptScopeParkAndAppend(ctx, parked.ID, run.StageAttemptToken(parked.DispatchedAt),
		scopeDecisionParams(r.ID, parked.ID, scopeExemptedCategory, []byte(`{"k":"v"}`)))
	if err != nil || !won {
		t.Fatalf("won=%v err=%v, want won=true nil", won, err)
	}
	if stage == nil || stage.State != run.StageStatePending {
		t.Errorf("returned stage = %+v, want pending", stage)
	}
	got, err := repo.GetStage(ctx, parked.ID)
	if err != nil {
		t.Fatalf("GetStage: %v", err)
	}
	if got.State != run.StageStatePending || got.FailureCategory != nil || got.EndedAt != nil {
		t.Errorf("committed stage = %q category=%v ended_at=%v, want pending with neither", got.State, got.FailureCategory, got.EndedAt)
	}
	if got.ScopeCompletenessPark == nil || got.ScopeCompletenessPark.HeldCommitSHA != "abc" {
		t.Errorf("park = %+v, want the held commit retained for the re-dispatch", got.ScopeCompletenessPark)
	}
	if n := scopeEntryCount(t, auditRepo, r.ID, scopeExemptedCategory); n != 1 {
		t.Errorf("exempted entries = %d, want 1", n)
	}
	if n := terminal.Load(); n != 0 {
		t.Errorf("terminal observer calls = %d, want 0: pending is not terminal", n)
	}
}

func TestPostgres_ScopeParkDecision_FailCommitsBoth(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	decider := repo.(run.ScopeParkDecider)
	auditRepo := audit.NewPostgresRepository(pool)
	ctx := context.Background()

	var observed []run.StageState
	var mu sync.Mutex
	repo.(run.StageTerminalObservable).SetStageTerminalObserver(func(_ context.Context, s *run.Stage) {
		mu.Lock()
		defer mu.Unlock()
		observed = append(observed, s.State)
	})

	r, parked := seedParkedImplementStage(t, repo, "abc")
	stage, won, err := decider.FailScopeParkAndAppend(ctx, parked.ID, run.StageAttemptToken(parked.DispatchedAt), "re-scope this",
		scopeDecisionParams(r.ID, parked.ID, scopeFailedCategory, []byte(`{"k":"v"}`)))
	if err != nil || !won {
		t.Fatalf("won=%v err=%v, want won=true nil", won, err)
	}
	if stage == nil || stage.State != run.StageStateFailed {
		t.Errorf("returned stage = %+v, want failed", stage)
	}
	got, err := repo.GetStage(ctx, parked.ID)
	if err != nil {
		t.Fatalf("GetStage: %v", err)
	}
	if got.State != run.StageStateFailed {
		t.Errorf("committed state = %q, want failed", got.State)
	}
	if got.FailureCategory == nil || *got.FailureCategory != run.FailureB {
		t.Errorf("failure category = %v, want B", got.FailureCategory)
	}
	if got.FailureReason == nil || *got.FailureReason != "re-scope this" {
		t.Errorf("failure reason = %v, want the operator's reason", got.FailureReason)
	}
	if got.EndedAt == nil {
		t.Error("ended_at = nil, want it stamped on the terminal state")
	}
	if n := scopeEntryCount(t, auditRepo, r.ID, scopeFailedCategory); n != 1 {
		t.Errorf("failed entries = %d, want 1", n)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(observed) != 1 || observed[0] != run.StageStateFailed {
		t.Errorf("terminal observer saw %v, want exactly one failed", observed)
	}
}

// TestPostgres_ScopeParkDecision_AppendFailureRollsBack covers two failed appends,
// both AFTER the stage moved in the same transaction. jsonb rejects the \u0000
// escape, so the INSERT fails and Postgres aborts the transaction itself. A missing
// run fails the append in Go with the transaction still healthy, so only the
// helper's error return stops it committing a stage move with no entry.
func TestPostgres_ScopeParkDecision_AppendFailureRollsBack(t *testing.T) {
	failures := []struct {
		name   string
		params func(runID, stageID uuid.UUID, category string) audit.ChainAppendParams
	}{
		{"jsonb_rejects_payload", func(runID, stageID uuid.UUID, category string) audit.ChainAppendParams {
			return scopeDecisionParams(runID, stageID, category, []byte(`{"reason":"\u0000"}`))
		}},
		{"run_missing_tx_healthy", func(_, stageID uuid.UUID, category string) audit.ChainAppendParams {
			return scopeDecisionParams(uuid.New(), stageID, category, []byte(`{}`))
		}},
	}
	for _, verb := range scopeParkVerbs {
		for _, failure := range failures {
			t.Run(verb.name+"/"+failure.name, func(t *testing.T) {
				pool := pgtest.NewPool(t)
				repo := run.NewPostgresRepository(pool)
				auditRepo := audit.NewPostgresRepository(pool)
				ctx := context.Background()

				var terminal atomic.Int32
				repo.(run.StageTerminalObservable).SetStageTerminalObserver(func(context.Context, *run.Stage) { terminal.Add(1) })

				r, parked := seedParkedImplementStage(t, repo, "abc")
				stage, won, decideErr := verb.decide(ctx, repo.(run.ScopeParkDecider), parked.ID, run.StageAttemptToken(parked.DispatchedAt),
					failure.params(r.ID, parked.ID, verb.category))

				got, err := repo.GetStage(ctx, parked.ID)
				if err != nil {
					t.Fatalf("GetStage: %v", err)
				}
				if got.State != run.StageStateAwaitingScopeDecision || got.FailureCategory != nil || got.EndedAt != nil {
					t.Errorf("stage = %q category=%v ended_at=%v, want it untouched in the park", got.State, got.FailureCategory, got.EndedAt)
				}
				if n := scopeEntryCount(t, auditRepo, r.ID, verb.category); n != 0 {
					t.Errorf("%s entries = %d, want 0", verb.category, n)
				}
				if n := terminal.Load(); n != 0 {
					t.Errorf("terminal observer calls = %d, want 0 on a rolled-back decision", n)
				}
				if decideErr == nil {
					t.Error("err = nil, want the failed append's error")
				}
				if won || stage != nil {
					t.Errorf("won=%v stage=%+v, want false and nil on a rolled-back decision", won, stage)
				}
			})
		}
	}
}

// TestPostgres_ScopeParkDecision_CommitFailureRollsBackEntry fails the transaction
// at COMMIT, after both statements succeeded, with a test-only deferred constraint
// trigger. pgtest gives each test its own database, so the trigger is isolated.
func TestPostgres_ScopeParkDecision_CommitFailureRollsBackEntry(t *testing.T) {
	for _, verb := range scopeParkVerbs {
		t.Run(verb.name, func(t *testing.T) {
			pool := pgtest.NewPool(t)
			repo := run.NewPostgresRepository(pool)
			auditRepo := audit.NewPostgresRepository(pool)
			ctx := context.Background()

			r, parked := seedParkedImplementStage(t, repo, "abc")
			if _, err := pool.Exec(ctx, `
CREATE FUNCTION fishhawk_test_refuse_decided() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	IF NEW.state IN ('pending', 'failed') THEN
		RAISE EXCEPTION 'test-only: refusing to commit a decided stage';
	END IF;
	RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER fishhawk_test_refuse_decided AFTER UPDATE ON stages
	DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
	EXECUTE FUNCTION fishhawk_test_refuse_decided();`); err != nil {
				t.Fatalf("install deferred trigger: %v", err)
			}

			stage, won, err := verb.decide(ctx, repo.(run.ScopeParkDecider), parked.ID, run.StageAttemptToken(parked.DispatchedAt),
				scopeDecisionParams(r.ID, parked.ID, verb.category, []byte(`{}`)))
			if got := stageStateOf(t, repo, parked.ID); got != run.StageStateAwaitingScopeDecision {
				t.Errorf("stage state = %q, want it left parked", got)
			}
			if n := scopeEntryCount(t, auditRepo, r.ID, verb.category); n != 0 {
				t.Errorf("%s entries = %d, want 0: the entry must not outlive the failed commit", verb.category, n)
			}
			if err == nil {
				t.Error("err = nil, want the commit-time failure")
			}
			if won || stage != nil {
				t.Errorf("won=%v stage=%+v, want false and nil", won, stage)
			}
		})
	}
}

// TestPostgres_ScopeParkDecision_SecondDecisionLoses: the attempt is unchanged, so
// only the from-state pin refuses the second decision. Without it, exempt-then-exempt
// would take transitionStageTx's same-state short-circuit and append again.
func TestPostgres_ScopeParkDecision_SecondDecisionLoses(t *testing.T) {
	for _, first := range scopeParkVerbs {
		for _, second := range scopeParkVerbs {
			t.Run(first.name+"_then_"+second.name, func(t *testing.T) {
				pool := pgtest.NewPool(t)
				repo := run.NewPostgresRepository(pool)
				decider := repo.(run.ScopeParkDecider)
				auditRepo := audit.NewPostgresRepository(pool)
				ctx := context.Background()

				r, parked := seedParkedImplementStage(t, repo, "abc")
				attempt := run.StageAttemptToken(parked.DispatchedAt)
				if _, won, err := first.decide(ctx, decider, parked.ID, attempt,
					scopeDecisionParams(r.ID, parked.ID, first.category, []byte(`{}`))); err != nil || !won {
					t.Fatalf("first decision: won=%v err=%v, want won=true nil", won, err)
				}

				stage, won, err := second.decide(ctx, decider, parked.ID, attempt,
					scopeDecisionParams(r.ID, parked.ID, second.category, []byte(`{}`)))
				if err != nil {
					t.Fatalf("second decision err = %v, want nil", err)
				}
				if won || stage != nil {
					t.Errorf("second decision won=%v stage=%+v, want false and nil", won, stage)
				}
				if got := stageStateOf(t, repo, parked.ID); got != first.target {
					t.Errorf("stage state = %q, want the first decision's %q", got, first.target)
				}
				total := scopeEntryCount(t, auditRepo, r.ID, scopeExemptedCategory) +
					scopeEntryCount(t, auditRepo, r.ID, scopeFailedCategory)
				if total != 1 {
					t.Errorf("decision entries = %d, want exactly 1", total)
				}
			})
		}
	}
}

// TestPostgres_ScopeParkDecision_StaleAttemptLoses is the ABA case: exempt,
// re-dispatch, re-park on a newer held commit. The state matches again, so only the
// attempt pin refuses a decision resolved against the first park.
func TestPostgres_ScopeParkDecision_StaleAttemptLoses(t *testing.T) {
	for _, verb := range scopeParkVerbs {
		t.Run(verb.name, func(t *testing.T) {
			pool := pgtest.NewPool(t)
			repo := run.NewPostgresRepository(pool)
			decider := repo.(run.ScopeParkDecider)
			auditRepo := audit.NewPostgresRepository(pool)
			ctx := context.Background()

			r, parked := seedParkedImplementStage(t, repo, "first-held-commit")
			staleAttempt := run.StageAttemptToken(parked.DispatchedAt)
			if _, won, err := decider.ExemptScopeParkAndAppend(ctx, parked.ID, staleAttempt,
				scopeDecisionParams(r.ID, parked.ID, scopeExemptedCategory, []byte(`{}`))); err != nil || !won {
				t.Fatalf("first exempt: won=%v err=%v, want won=true nil", won, err)
			}
			for _, to := range []run.StageState{run.StageStateDispatched, run.StageStateRunning} {
				if _, err := repo.TransitionStage(ctx, parked.ID, to, nil); err != nil {
					t.Fatalf("transition to %s: %v", to, err)
				}
			}
			reparked := parkRunningStage(t, repo, r.ID, parked.ID, "newer-held-commit")
			if run.StageAttemptToken(reparked.DispatchedAt) == staleAttempt {
				t.Fatalf("fixture: re-dispatch kept attempt %q, want a new one", staleAttempt)
			}
			before := scopeEntryCount(t, auditRepo, r.ID, verb.category)

			stage, won, err := verb.decide(ctx, decider, parked.ID, staleAttempt,
				scopeDecisionParams(r.ID, parked.ID, verb.category, []byte(`{}`)))
			if err != nil {
				t.Fatalf("stale decision err = %v, want nil", err)
			}
			if won || stage != nil {
				t.Errorf("stale decision won=%v stage=%+v, want false and nil", won, stage)
			}
			if got := stageStateOf(t, repo, parked.ID); got != run.StageStateAwaitingScopeDecision {
				t.Errorf("stage state = %q, want the newer park left undecided", got)
			}
			if n := scopeEntryCount(t, auditRepo, r.ID, verb.category); n != before {
				t.Errorf("%s entries = %d, want %d: the stale decision must append nothing", verb.category, n, before)
			}
		})
	}
}

// TestPostgres_ScopeParkDecision_ConcurrentSingleWinner races mixed decisions from
// a start barrier under -race. The deadline turns a lock-order deadlock into a
// failure rather than a hung test binary.
func TestPostgres_ScopeParkDecision_ConcurrentSingleWinner(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	decider := repo.(run.ScopeParkDecider)
	auditRepo := audit.NewPostgresRepository(pool)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	r, parked := seedParkedImplementStage(t, repo, "abc")
	attempt := run.StageAttemptToken(parked.DispatchedAt)

	const racers = 8
	type outcome struct {
		verb string
		won  bool
		err  error
	}
	outcomes := make([]outcome, racers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range racers {
		verb := scopeParkVerbs[i%len(scopeParkVerbs)]
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, won, err := verb.decide(ctx, decider, parked.ID, attempt,
				scopeDecisionParams(r.ID, parked.ID, verb.category, []byte(`{}`)))
			outcomes[i] = outcome{verb: verb.name, won: won, err: err}
		}()
	}
	close(start)
	wg.Wait()

	var winner string
	wins := 0
	for _, o := range outcomes {
		if o.err != nil {
			t.Errorf("%s decision err = %v, want nil", o.verb, o.err)
		}
		if o.won {
			wins++
			winner = o.verb
		}
	}
	if wins != 1 {
		t.Fatalf("winners = %d, want exactly 1: %+v", wins, outcomes)
	}
	exempted := scopeEntryCount(t, auditRepo, r.ID, scopeExemptedCategory)
	failed := scopeEntryCount(t, auditRepo, r.ID, scopeFailedCategory)
	if exempted+failed != 1 {
		t.Errorf("decision entries = %d exempted + %d failed, want exactly 1", exempted, failed)
	}
	state := stageStateOf(t, repo, parked.ID)
	switch winner {
	case "exempt":
		if state != run.StageStatePending || exempted != 1 {
			t.Errorf("exempt won: state=%q exempted=%d, want pending and 1", state, exempted)
		}
	case "fail":
		if state != run.StageStateFailed || failed != 1 {
			t.Errorf("fail won: state=%q failed=%d, want failed and 1", state, failed)
		}
	}
}

func TestPostgres_ScopeParkDecision_MissingStage(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()

	// The empty and non-empty attempts reach the not-found through different locks.
	for _, attempt := range []struct{ name, token string }{
		{"legacy_identity", ""},
		{"attempt_token", "2026-11-04T00:00:00Z"},
	} {
		for _, verb := range scopeParkVerbs {
			t.Run(verb.name+"/"+attempt.name, func(t *testing.T) {
				stage, won, err := verb.decide(ctx, repo.(run.ScopeParkDecider), uuid.New(), attempt.token,
					scopeDecisionParams(uuid.New(), uuid.New(), verb.category, []byte(`{}`)))
				if !errors.Is(err, run.ErrNotFound) {
					t.Fatalf("err = %v, want run.ErrNotFound", err)
				}
				if won || stage != nil {
					t.Errorf("won=%v stage=%+v, want false and nil", won, stage)
				}
			})
		}
	}
}

// seedLegacyAttempt gives a parked stage the legacy attempt identity: no
// dispatched_at, as on a row that predates the column (migration 0072).
func seedLegacyAttempt(t *testing.T, pool *pgxpool.Pool, repo run.Repository, stageID uuid.UUID) *run.Stage {
	t.Helper()
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `UPDATE stages SET dispatched_at = NULL WHERE id = $1`, stageID); err != nil {
		t.Fatalf("clear dispatched_at: %v", err)
	}
	legacy, err := repo.GetStage(ctx, stageID)
	if err != nil {
		t.Fatalf("GetStage: %v", err)
	}
	if legacy.DispatchedAt != nil {
		t.Fatalf("fixture: dispatched_at = %v, want nil", legacy.DispatchedAt)
	}
	return legacy
}

// assertScopeParkUntouched reads the COMMITTED row and compares it with before. An
// unchanged updated_at shows nothing wrote the row at all.
func assertScopeParkUntouched(t *testing.T, repo run.Repository, before *run.Stage) {
	t.Helper()
	got, err := repo.GetStage(context.Background(), before.ID)
	if err != nil {
		t.Fatalf("GetStage: %v", err)
	}
	if got.State != before.State {
		t.Errorf("stage state = %q, want %q", got.State, before.State)
	}
	if gotToken, wantToken := run.StageAttemptToken(got.DispatchedAt), run.StageAttemptToken(before.DispatchedAt); gotToken != wantToken {
		t.Errorf("attempt = %q, want %q", gotToken, wantToken)
	}
	if !got.UpdatedAt.Equal(before.UpdatedAt) {
		t.Errorf("updated_at = %v, want %v: the row was written", got.UpdatedAt, before.UpdatedAt)
	}
	if got.FailureCategory != nil || got.EndedAt != nil {
		t.Errorf("category=%v ended_at=%v, want neither", got.FailureCategory, got.EndedAt)
	}
}

// TestPostgres_ScopeParkDecision_LegacyIdentityAdmitted: a stage with no
// dispatched_at is decided with the token the handler derives from that row, and
// both writes commit.
func TestPostgres_ScopeParkDecision_LegacyIdentityAdmitted(t *testing.T) {
	for _, verb := range scopeParkVerbs {
		t.Run(verb.name, func(t *testing.T) {
			pool := pgtest.NewPool(t)
			repo := run.NewPostgresRepository(pool)
			auditRepo := audit.NewPostgresRepository(pool)
			ctx := context.Background()

			r, parked := seedParkedImplementStage(t, repo, "abc")
			legacy := seedLegacyAttempt(t, pool, repo, parked.ID)

			stage, won, err := verb.decide(ctx, repo.(run.ScopeParkDecider), legacy.ID, run.StageAttemptToken(legacy.DispatchedAt),
				scopeDecisionParams(r.ID, legacy.ID, verb.category, []byte(`{}`)))
			if err != nil || !won {
				t.Fatalf("won=%v err=%v, want won=true nil", won, err)
			}
			if stage == nil || stage.State != verb.target {
				t.Errorf("returned stage = %+v, want %q", stage, verb.target)
			}
			if got := stageStateOf(t, repo, legacy.ID); got != verb.target {
				t.Errorf("committed state = %q, want %q", got, verb.target)
			}
			if n := scopeEntryCount(t, auditRepo, r.ID, verb.category); n != 1 {
				t.Errorf("%s entries = %d, want 1", verb.category, n)
			}
		})
	}
}

// TestPostgres_ScopeParkDecision_AttemptIdentityDriftLoses: the expected identity
// must equal the row's exactly, in both directions, and a decision that does not
// match writes nothing.
func TestPostgres_ScopeParkDecision_AttemptIdentityDriftLoses(t *testing.T) {
	cases := []struct {
		name string
		// arrange returns the row to compare against and the identity to decide with.
		arrange func(t *testing.T, pool *pgxpool.Pool, repo run.Repository, r *run.Run, parked *run.Stage) (*run.Stage, string)
	}{
		{"empty_identity_on_dispatched_attempt", func(_ *testing.T, _ *pgxpool.Pool, _ run.Repository, _ *run.Run, parked *run.Stage) (*run.Stage, string) {
			return parked, ""
		}},
		{"attempt_token_on_legacy_row", func(t *testing.T, pool *pgxpool.Pool, repo run.Repository, _ *run.Run, parked *run.Stage) (*run.Stage, string) {
			token := run.StageAttemptToken(parked.DispatchedAt)
			return seedLegacyAttempt(t, pool, repo, parked.ID), token
		}},
		{"empty_identity_after_legacy_row_re_dispatched", func(t *testing.T, pool *pgxpool.Pool, repo run.Repository, r *run.Run, parked *run.Stage) (*run.Stage, string) {
			ctx := context.Background()
			legacy := seedLegacyAttempt(t, pool, repo, parked.ID)
			if _, won, err := repo.(run.ScopeParkDecider).ExemptScopeParkAndAppend(ctx, legacy.ID, "",
				scopeDecisionParams(r.ID, legacy.ID, scopeExemptedCategory, []byte(`{}`))); err != nil || !won {
				t.Fatalf("legacy exempt: won=%v err=%v, want won=true nil", won, err)
			}
			for _, to := range []run.StageState{run.StageStateDispatched, run.StageStateRunning} {
				if _, err := repo.TransitionStage(ctx, legacy.ID, to, nil); err != nil {
					t.Fatalf("transition to %s: %v", to, err)
				}
			}
			reparked := parkRunningStage(t, repo, r.ID, legacy.ID, "newer-held-commit")
			if reparked.DispatchedAt == nil {
				t.Fatal("fixture: re-dispatch left dispatched_at nil")
			}
			return reparked, ""
		}},
	}
	for _, tc := range cases {
		for _, verb := range scopeParkVerbs {
			t.Run(tc.name+"/"+verb.name, func(t *testing.T) {
				pool := pgtest.NewPool(t)
				repo := run.NewPostgresRepository(pool)
				auditRepo := audit.NewPostgresRepository(pool)
				ctx := context.Background()

				r, parked := seedParkedImplementStage(t, repo, "abc")
				before, identity := tc.arrange(t, pool, repo, r, parked)
				entries := scopeEntryCount(t, auditRepo, r.ID, verb.category)
				var terminal atomic.Int32
				repo.(run.StageTerminalObservable).SetStageTerminalObserver(func(context.Context, *run.Stage) { terminal.Add(1) })

				stage, won, err := verb.decide(ctx, repo.(run.ScopeParkDecider), before.ID, identity,
					scopeDecisionParams(r.ID, before.ID, verb.category, []byte(`{}`)))

				assertScopeParkUntouched(t, repo, before)
				if n := scopeEntryCount(t, auditRepo, r.ID, verb.category); n != entries {
					t.Errorf("%s entries = %d, want %d: the lost decision must append nothing", verb.category, n, entries)
				}
				if n := terminal.Load(); n != 0 {
					t.Errorf("terminal observer calls = %d, want 0 on a lost decision", n)
				}
				if err != nil {
					t.Errorf("err = %v, want nil", err)
				}
				if won || stage != nil {
					t.Errorf("won=%v stage=%+v, want false and nil", won, stage)
				}
			})
		}
	}
}

// TestPostgres_ScopeParkDecision_LegacyIdentityLockFailureRefuses: another
// transaction holds the stage row, and the decision's context is cancelled once it
// is waiting on that lock. That is an error, not a lost decision, and nothing is
// written. The error text is the observable: a transaction whose lock failed cannot
// commit, so swallowing the failure would still return some error, just not this one.
func TestPostgres_ScopeParkDecision_LegacyIdentityLockFailureRefuses(t *testing.T) {
	for _, verb := range scopeParkVerbs {
		t.Run(verb.name, func(t *testing.T) {
			pool := pgtest.NewPool(t)
			repo := run.NewPostgresRepository(pool)
			auditRepo := audit.NewPostgresRepository(pool)
			ctx := context.Background()

			r, parked := seedParkedImplementStage(t, repo, "abc")
			legacy := seedLegacyAttempt(t, pool, repo, parked.ID)
			holder, err := pool.Begin(ctx)
			if err != nil {
				t.Fatalf("begin: %v", err)
			}
			defer func() { _ = holder.Rollback(ctx) }()
			if _, err := holder.Exec(ctx, `SELECT id FROM stages WHERE id = $1 FOR UPDATE`, legacy.ID); err != nil {
				t.Fatalf("hold row lock: %v", err)
			}

			waiting, cancel := context.WithCancel(ctx)
			defer cancel()
			go func() {
				for waiting.Err() == nil {
					var blocked int
					err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
						WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&blocked)
					if err == nil && blocked > 0 {
						cancel()
						return
					}
					time.Sleep(5 * time.Millisecond)
				}
			}()
			stage, won, decideErr := verb.decide(waiting, repo.(run.ScopeParkDecider), legacy.ID, "",
				scopeDecisionParams(r.ID, legacy.ID, verb.category, []byte(`{}`)))
			if err := holder.Rollback(ctx); err != nil {
				t.Fatalf("release row lock: %v", err)
			}

			assertScopeParkUntouched(t, repo, legacy)
			if n := scopeEntryCount(t, auditRepo, r.ID, verb.category); n != 0 {
				t.Errorf("%s entries = %d, want 0", verb.category, n)
			}
			if decideErr == nil || !strings.Contains(decideErr.Error(), "lock stage") {
				t.Errorf("err = %v, want the lock failure", decideErr)
			}
			if won || stage != nil {
				t.Errorf("won=%v stage=%+v, want false and nil", won, stage)
			}
		})
	}
}

// TestPostgres_ScopeParkDecision_HelperRefusesMismatchedCompletion calls the helper
// directly, because neither verb can pass an invalid completion. It pins the
// defense-in-depth guard a future verb would rely on.
func TestPostgres_ScopeParkDecision_HelperRefusesMismatchedCompletion(t *testing.T) {
	category := run.FailureB
	cases := []struct {
		name       string
		to         run.StageState
		completion *run.StageCompletion
	}{
		{"failed_without_completion", run.StageStateFailed, nil},
		{"failed_without_category", run.StageStateFailed, &run.StageCompletion{}},
		{"pending_with_category", run.StageStatePending, &run.StageCompletion{FailureCategory: &category}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pool := pgtest.NewPool(t)
			repo := run.NewPostgresRepository(pool)
			auditRepo := audit.NewPostgresRepository(pool)
			ctx := context.Background()

			var terminal atomic.Int32
			repo.(run.StageTerminalObservable).SetStageTerminalObserver(func(context.Context, *run.Stage) { terminal.Add(1) })
			r, parked := seedParkedImplementStage(t, repo, "abc")
			attempt := run.StageAttemptToken(parked.DispatchedAt)
			params := scopeDecisionParams(r.ID, parked.ID, scopeExemptedCategory, []byte(`{}`))

			// A cancelled context fails any database call, so only a check made ahead
			// of the database can return the validation error here.
			cancelled, cancel := context.WithCancel(ctx)
			cancel()
			if _, _, err := run.DecideScopeParkForTest(cancelled, repo, parked.ID, attempt, tc.to, tc.completion, params); err == nil || !strings.Contains(err.Error(), "FailureCategory") {
				t.Errorf("err on a cancelled context = %v, want the validation error ahead of the database", err)
			}

			stage, won, err := run.DecideScopeParkForTest(ctx, repo, parked.ID, attempt, tc.to, tc.completion, params)

			assertScopeParkUntouched(t, repo, parked)
			if n := scopeEntryCount(t, auditRepo, r.ID, scopeExemptedCategory); n != 0 {
				t.Errorf("%s entries = %d, want 0", scopeExemptedCategory, n)
			}
			if n := terminal.Load(); n != 0 {
				t.Errorf("terminal observer calls = %d, want 0", n)
			}
			if err == nil || !strings.Contains(err.Error(), "FailureCategory") {
				t.Errorf("err = %v, want the validation error", err)
			}
			if won || stage != nil {
				t.Errorf("won=%v stage=%+v, want false and nil", won, stage)
			}
		})
	}
}

// predictionRepo is the optional predicted-runtime surface the approval handler
// consumes via capability assertion (E48.62 / #2489). Like AddRunCost above,
// SetRunPredictedRuntimeMinutes is deliberately NOT part of run.Repository —
// widening the interface would force a no-op stub into every one of the two
// dozen test doubles that implement it. The test asserts for it exactly the way
// server.recordPlanPredictedRuntime does.
type predictionRepo interface {
	SetRunPredictedRuntimeMinutes(ctx context.Context, id uuid.UUID, minutes int) (*run.Run, error)
}

// TestPostgres_SetRunPredictedRuntimeMinutes drives the real Postgres
// round-trip for the E48.62 / #2489 stamp: the column defaults to the unstamped
// 0, the setter persists a value that survives a fresh GetRun, and a repeat
// write of the same value is idempotent.
//
// It is also what validates the HAND-EDITED sqlc output: a mis-ordered or
// omitted column in any Run-returning Scan fails here immediately rather than
// silently mapping the wrong field.
func TestPostgres_SetRunPredictedRuntimeMinutes(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	pr, ok := repo.(predictionRepo)
	if !ok {
		t.Fatal("postgres repo does not implement SetRunPredictedRuntimeMinutes")
	}
	ctx := context.Background()

	r := makeRun(t, repo)
	if r.PredictedRuntimeMinutes != 0 {
		t.Errorf("fresh run PredictedRuntimeMinutes = %d, want 0 (unstamped)", r.PredictedRuntimeMinutes)
	}
	fetched, err := repo.GetRun(ctx, r.ID)
	if err != nil {
		t.Fatalf("GetRun (unstamped): %v", err)
	}
	if fetched.PredictedRuntimeMinutes != 0 {
		t.Errorf("unstamped GetRun PredictedRuntimeMinutes = %d, want 0", fetched.PredictedRuntimeMinutes)
	}

	stamped, err := pr.SetRunPredictedRuntimeMinutes(ctx, r.ID, 42)
	if err != nil {
		t.Fatalf("SetRunPredictedRuntimeMinutes: %v", err)
	}
	if stamped.PredictedRuntimeMinutes != 42 {
		t.Errorf("returned row PredictedRuntimeMinutes = %d, want 42", stamped.PredictedRuntimeMinutes)
	}
	// The returned row could be right while the shared row mapper is wrong on
	// the READ queries, so re-read through GetRun.
	fetched, err = repo.GetRun(ctx, r.ID)
	if err != nil {
		t.Fatalf("GetRun (stamped): %v", err)
	}
	if fetched.PredictedRuntimeMinutes != 42 {
		t.Errorf("stamped GetRun PredictedRuntimeMinutes = %d, want 42", fetched.PredictedRuntimeMinutes)
	}

	// Idempotent: the value comes from the IMMUTABLE approved plan artifact, so
	// a re-approval writes the same bytes.
	if _, err := pr.SetRunPredictedRuntimeMinutes(ctx, r.ID, 42); err != nil {
		t.Fatalf("SetRunPredictedRuntimeMinutes (repeat): %v", err)
	}
	fetched, err = repo.GetRun(ctx, r.ID)
	if err != nil {
		t.Fatalf("GetRun (repeat): %v", err)
	}
	if fetched.PredictedRuntimeMinutes != 42 {
		t.Errorf("repeat-stamp GetRun PredictedRuntimeMinutes = %d, want 42", fetched.PredictedRuntimeMinutes)
	}

	// A missing run is ErrNotFound, not a silent success — the same posture
	// AddRunCost takes, so the caller's WARN branch has something to log.
	if _, err := pr.SetRunPredictedRuntimeMinutes(ctx, uuid.New(), 7); !errors.Is(err, run.ErrNotFound) {
		t.Errorf("SetRunPredictedRuntimeMinutes on missing run = %v, want ErrNotFound", err)
	}
}

// TestPostgres_ParkScopeCompletenessAndAppend_BuildRequiredRoundTrip is b1, the
// #2548 durability pin. Two halves:
//
//   - a build-required-CLASS park (empty MissingPaths / UnsatisfiedAssertions,
//     non-empty BuildRequiredPaths + OwningSlices) round-trips through the JSONB
//     column intact — including the pointer SliceIndex, which is what makes the
//     unattributed degrade distinguishable from slice 0 — and appends exactly one
//     scope_completeness_parked entry in the same tx; and
//   - a PRE-#2548 park row (no build_required_paths key at all) still decodes,
//     with the new fields nil. The column is JSONB, so there is no migration and
//     an existing parked stage must keep resolving through the unchanged path.
func TestPostgres_ParkScopeCompletenessAndAppend_BuildRequiredRoundTrip(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	pk, ok := repo.(scopeCompletenessParker)
	if !ok {
		t.Fatal("postgres repo does not implement ParkScopeCompletenessAndAppend")
	}
	auditRepo := audit.NewPostgresRepository(pool)
	ctx := context.Background()

	r, running := seedRunningImplementStage(t, repo)
	owningSlice := 1
	park := run.ScopeCompletenessPark{
		HeldCommitSHA:      "1111111111111111111111111111111111111111",
		RunBranch:          "fishhawk/run-parent/slice-0",
		VerifiedTreeSHA:    "2222222222222222222222222222222222222222",
		BaseSHA:            "5555555555555555555555555555555555555555",
		BuildRequiredPaths: []string{"backend/internal/server/prompt.go", "backend/internal/server/reads.go"},
		OwningSlices: []run.BuildRequiredOwner{
			{Path: "backend/internal/server/prompt.go", SliceIndex: &owningSlice, SliceTitle: "prompt plumbing"},
			{Path: "backend/internal/server/reads.go"}, // unattributed — the degrade shape
		},
	}

	stage, won, err := pk.ParkScopeCompletenessAndAppend(ctx, running.ID, park,
		parkParams(r.ID, running.ID, []byte(`{"k":"v"}`)))
	if err != nil {
		t.Fatalf("ParkScopeCompletenessAndAppend: %v", err)
	}
	if !won || stage.State != run.StageStateAwaitingScopeDecision {
		t.Fatalf("won=%v state=%q, want true/awaiting_scope_decision", won, stage.State)
	}

	got, err := repo.GetStage(ctx, running.ID)
	if err != nil {
		t.Fatalf("GetStage: %v", err)
	}
	gp := got.ScopeCompletenessPark
	if gp == nil {
		t.Fatal("persisted ScopeCompletenessPark = nil")
	}
	if len(gp.BuildRequiredPaths) != 2 ||
		gp.BuildRequiredPaths[0] != "backend/internal/server/prompt.go" ||
		gp.BuildRequiredPaths[1] != "backend/internal/server/reads.go" {
		t.Errorf("BuildRequiredPaths = %v, want the two paths order-preserved", gp.BuildRequiredPaths)
	}
	if len(gp.MissingPaths) != 0 || len(gp.UnsatisfiedAssertions) != 0 {
		t.Errorf("a build-required-class park must carry neither older class: %+v", gp)
	}
	if len(gp.OwningSlices) != 2 {
		t.Fatalf("OwningSlices = %+v, want 2 entries", gp.OwningSlices)
	}
	if gp.OwningSlices[0].SliceIndex == nil || *gp.OwningSlices[0].SliceIndex != 1 ||
		gp.OwningSlices[0].SliceTitle != "prompt plumbing" {
		t.Errorf("OwningSlices[0] = %+v, want slice_index 1 / \"prompt plumbing\"", gp.OwningSlices[0])
	}
	// The UNATTRIBUTED entry must survive as nil, not coerce to slice 0 — a
	// coerced zero would falsely blame the first sub-plan.
	if gp.OwningSlices[1].SliceIndex != nil || gp.OwningSlices[1].SliceTitle != "" {
		t.Errorf("OwningSlices[1] = %+v, want an UNATTRIBUTED entry (nil slice_index)", gp.OwningSlices[1])
	}

	entries, err := auditRepo.ListForRunByCategory(ctx, r.ID, "scope_completeness_parked")
	if err != nil {
		t.Fatalf("ListForRunByCategory: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("scope_completeness_parked entries = %d, want 1", len(entries))
	}

	// A PRE-#2548 row: written with only the older keys, it still decodes and
	// the new fields are nil.
	r2, running2 := seedRunningImplementStage(t, repo)
	legacy := run.ScopeCompletenessPark{
		HeldCommitSHA:   "3333333333333333333333333333333333333333",
		RunBranch:       "fishhawk/run-aaa/stage-bbb",
		VerifiedTreeSHA: "4444444444444444444444444444444444444444",
		BaseSHA:         "6666666666666666666666666666666666666666",
		MissingPaths:    []string{"docs/foo.md"},
	}
	if _, _, err := pk.ParkScopeCompletenessAndAppend(ctx, running2.ID, legacy,
		parkParams(r2.ID, running2.ID, []byte(`{"k":"v"}`))); err != nil {
		t.Fatalf("legacy park: %v", err)
	}
	gotLegacy, err := repo.GetStage(ctx, running2.ID)
	if err != nil {
		t.Fatalf("GetStage(legacy): %v", err)
	}
	if gotLegacy.ScopeCompletenessPark == nil {
		t.Fatal("legacy park did not round-trip")
	}
	if gotLegacy.ScopeCompletenessPark.BuildRequiredPaths != nil ||
		gotLegacy.ScopeCompletenessPark.OwningSlices != nil {
		t.Errorf("a pre-#2548 park row must decode with the new fields NIL, got %+v",
			gotLegacy.ScopeCompletenessPark)
	}
	if len(gotLegacy.ScopeCompletenessPark.MissingPaths) != 1 {
		t.Errorf("the legacy shortfall must survive unchanged: %+v", gotLegacy.ScopeCompletenessPark)
	}
}

// TestPostgres_ParkScopeCompleteness_PRTextRoundTrip is m7: the agent-authored
// PR text (#2570) round-trips through the park's JSONB column, and a PRE-change
// payload — one written before the struct carried the fields — still decodes,
// with both fields EMPTY rather than erroring. That additive-no-migration
// property is what lets this ship without a schema change, and what makes the
// backend's issue-context fallback the correct behavior for every existing row.
func TestPostgres_ParkScopeCompleteness_PRTextRoundTrip(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	pk, ok := repo.(scopeCompletenessParker)
	if !ok {
		t.Fatal("postgres repo does not implement ParkScopeCompletenessAndAppend")
	}
	ctx := context.Background()

	r, running := seedRunningImplementStage(t, repo)
	park := run.ScopeCompletenessPark{
		HeldCommitSHA:   "1111111111111111111111111111111111111111",
		RunBranch:       "fishhawk/run-aaa/slice-0",
		VerifiedTreeSHA: "2222222222222222222222222222222222222222",
		BaseSHA:         "5555555555555555555555555555555555555555",
		MissingPaths:    []string{"docs/foo.md"},
		PRTitle:         "feat(server): carry agent PR text across a resume",
		PRBody:          "## Summary\n\n- capture at park time\n\nCloses #2570",
	}
	if _, won, err := pk.ParkScopeCompletenessAndAppend(ctx, running.ID, park,
		parkParams(r.ID, running.ID, []byte(`{}`))); err != nil || !won {
		t.Fatalf("park: won=%v err=%v, want won=true nil", won, err)
	}
	got, err := repo.GetStage(ctx, running.ID)
	if err != nil {
		t.Fatalf("GetStage: %v", err)
	}
	if got.ScopeCompletenessPark == nil {
		t.Fatal("persisted ScopeCompletenessPark = nil")
	}
	if got.ScopeCompletenessPark.PRTitle != park.PRTitle {
		t.Errorf("PRTitle = %q, want %q", got.ScopeCompletenessPark.PRTitle, park.PRTitle)
	}
	if got.ScopeCompletenessPark.PRBody != park.PRBody {
		t.Errorf("PRBody = %q, want %q", got.ScopeCompletenessPark.PRBody, park.PRBody)
	}

	// A PRE-#2570 payload decodes with both fields empty and no error, so every
	// already-written park row stays readable with no migration and no repair.
	var legacy run.ScopeCompletenessPark
	legacyJSON := []byte(`{"held_commit_sha":"abc","run_branch":"b","verified_tree_sha":"t",` +
		`"base_sha":"z","missing_paths":["x"]}`)
	if err := json.Unmarshal(legacyJSON, &legacy); err != nil {
		t.Fatalf("a pre-#2570 park payload must still decode: %v", err)
	}
	if legacy.PRTitle != "" || legacy.PRBody != "" {
		t.Errorf("a pre-#2570 payload must decode the PR text EMPTY, got (%q, %q)", legacy.PRTitle, legacy.PRBody)
	}
	if legacy.HeldCommitSHA != "abc" || len(legacy.MissingPaths) != 1 {
		t.Errorf("the pre-#2570 payload's own fields must be unaffected: %+v", legacy)
	}
}

// TestCreateRun_PersistsInstallationRef pins the ADR-057 / ADR-058
// installation_ref column (E45.22 / #2043, migration 0076) across all THREE
// Run read paths — CreateRun's own return, GetRun, and ListRuns — against a
// real Postgres, for all THREE persisted states.
//
// The three states are asserted separately because they are NOT
// interchangeable downstream: nil falls back to installation_id, a
// pointer-to-empty-string ALSO falls back but is a different provenance, and a
// value is authoritative. A mapper that normalized "" to nil (or nil to "")
// would collapse two of them and pass a single-state test.
//
// Three read paths because each is a distinct sqlc column-list/scan expansion
// site: a positional mismatch between the RETURNING list and the Scan targets
// would silently mis-bind two adjacent nullable TEXT columns and surface here
// as a wrong string rather than as a compile error.
func TestCreateRun_PersistsInstallationRef(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()

	empty := ""
	gitlabRef := "gitlab:5"
	githubRef := "12345"

	cases := []struct {
		name string
		ref  *string
	}{
		{"gitlab ref round-trips verbatim", &gitlabRef},
		{"backfilled bare-decimal github ref round-trips verbatim", &githubRef},
		{"nil ref round-trips as nil", nil},
		{"recorded-empty ref round-trips as pointer-to-empty, NOT nil", &empty},
	}

	created := make(map[uuid.UUID]*string, len(cases))
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, err := repo.CreateRun(ctx, run.CreateRunParams{
				Repo:            "kuhlman-labs/fishhawk-installation-ref",
				WorkflowID:      "feature_change",
				WorkflowSHA:     "deadbeef",
				TriggerSource:   run.TriggerCLI,
				InstallationRef: tc.ref,
			})
			if err != nil {
				t.Fatalf("create run: %v", err)
			}
			assertRefEqual(t, "CreateRun", r.InstallationRef, tc.ref)

			got, err := repo.GetRun(ctx, r.ID)
			if err != nil {
				t.Fatalf("get run: %v", err)
			}
			assertRefEqual(t, "GetRun", got.InstallationRef, tc.ref)
			created[r.ID] = tc.ref
		})
	}

	list, err := repo.ListRuns(ctx, run.ListRunsFilter{Repo: "kuhlman-labs/fishhawk-installation-ref", Limit: 100})
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}
	seen := 0
	for _, r := range list {
		want, ok := created[r.ID]
		if !ok {
			continue
		}
		seen++
		assertRefEqual(t, "ListRuns", r.InstallationRef, want)
	}
	if seen != len(created) {
		t.Errorf("ListRuns returned %d of the %d created runs", seen, len(created))
	}
}

// assertRefEqual compares two *string installation refs, distinguishing nil
// from a pointer to the empty string — the distinction the three-state contract
// rests on.
func assertRefEqual(t *testing.T, path string, got, want *string) {
	t.Helper()
	switch {
	case want == nil && got == nil:
	case want == nil:
		t.Errorf("%s InstallationRef = %q, want nil", path, *got)
	case got == nil:
		t.Errorf("%s InstallationRef = nil, want %q", path, *want)
	case *got != *want:
		t.Errorf("%s InstallationRef = %q, want %q", path, *got, *want)
	}
}

// TestCreateRun_PersistsRequiresCharter pins the runs.requires_charter column
// (migration 0082, E54.13 / #2806) across all THREE Run read paths —
// CreateRun's own return, GetRun, and ListRuns — against a real Postgres, for
// all THREE persisted states.
//
// The nil arm is the load-bearing one: it proves SQL NULL scans back as nil
// rather than being coerced to false, which is what keeps a row with NO
// persisted determination distinguishable from a persisted NON-grooming row.
// A repo layer that promoted nil → false on write (the max_retries /
// runner_kind default-substitution pattern next to it) or a mapper that
// coerced NULL → false on read would collapse two of the three states and
// pass a two-state test.
//
// Three read paths because each is a distinct sqlc column-list/scan expansion
// site in the hand-edited generated package: a query whose SELECT/RETURNING
// list or Scan targets missed the column fails at runtime (pgx column-count
// or scan error), never at compile time, so the ListRuns arm is what makes a
// missed site fail loudly instead of silently dropping the fact on one path.
func TestCreateRun_PersistsRequiresCharter(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()

	yes, no := true, false
	cases := []struct {
		name string
		val  *bool
	}{
		{"persisted grooming (true) round-trips as true", &yes},
		{"persisted non-grooming (false) round-trips as false, NOT nil", &no},
		{"no persisted determination (nil) round-trips as nil, NOT false", nil},
	}

	created := make(map[uuid.UUID]*bool, len(cases))
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, err := repo.CreateRun(ctx, run.CreateRunParams{
				Repo:            "kuhlman-labs/fishhawk-requires-charter",
				WorkflowID:      "backlog_grooming",
				WorkflowSHA:     "deadbeef",
				TriggerSource:   run.TriggerCLI,
				RequiresCharter: tc.val,
			})
			if err != nil {
				t.Fatalf("create run: %v", err)
			}
			assertBoolPtrEqual(t, "CreateRun", r.RequiresCharter, tc.val)

			got, err := repo.GetRun(ctx, r.ID)
			if err != nil {
				t.Fatalf("get run: %v", err)
			}
			assertBoolPtrEqual(t, "GetRun", got.RequiresCharter, tc.val)
			created[r.ID] = tc.val
		})
	}

	list, err := repo.ListRuns(ctx, run.ListRunsFilter{Repo: "kuhlman-labs/fishhawk-requires-charter", Limit: 100})
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}
	seen := 0
	for _, r := range list {
		want, ok := created[r.ID]
		if !ok {
			continue
		}
		seen++
		assertBoolPtrEqual(t, "ListRuns", r.RequiresCharter, want)
	}
	if seen != len(created) {
		t.Errorf("ListRuns returned %d of the %d created runs", seen, len(created))
	}
}

// assertBoolPtrEqual compares two *bool values, distinguishing nil from a
// pointer to false — the distinction the requires_charter tri-state rests on.
func assertBoolPtrEqual(t *testing.T, path string, got, want *bool) {
	t.Helper()
	switch {
	case want == nil && got == nil:
	case want == nil:
		t.Errorf("%s RequiresCharter = %v, want nil (NULL must not be coerced to a bool)", path, *got)
	case got == nil:
		t.Errorf("%s RequiresCharter = nil, want %v", path, *want)
	case *got != *want:
		t.Errorf("%s RequiresCharter = %v, want %v", path, *got, *want)
	}
}

// TestCreateRun_PersistsDocumentBaseCommit pins the run-admission document
// base commit's round trip (migration 0091, E55.7 / #3746): nil and a
// lowercase 40-hex value each survive CreateRun -> GetRun -> ListRuns and a
// state transition (an UPDATE ... RETURNING path) distinctly. nil must scan
// back as nil, never "", so an unrecorded row cannot pass for an empty ref.
// The ListRuns and TransitionRun arms exist because a missed hand-edited sqlc
// site is a runtime pgx column-count error, not a compile error.
func TestCreateRun_PersistsDocumentBaseCommit(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()

	const repoSlug = "kuhlman-labs/fishhawk-document-base-commit"
	commit := "0123456789abcdef0123456789abcdef01234567"
	cases := []struct {
		name string
		val  *string
	}{
		{"a recorded admission commit round-trips verbatim", &commit},
		{"no recorded commit (nil) round-trips as nil, NOT empty", nil},
	}

	created := make(map[uuid.UUID]*string, len(cases))
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, err := repo.CreateRun(ctx, run.CreateRunParams{
				Repo:               repoSlug,
				WorkflowID:         "feature_change",
				WorkflowSHA:        "deadbeef",
				TriggerSource:      run.TriggerCLI,
				DocumentBaseCommit: tc.val,
			})
			if err != nil {
				t.Fatalf("create run: %v", err)
			}
			assertStringPtrEqual(t, "CreateRun", r.DocumentBaseCommit, tc.val)

			got, err := repo.GetRun(ctx, r.ID)
			if err != nil {
				t.Fatalf("get run: %v", err)
			}
			assertStringPtrEqual(t, "GetRun", got.DocumentBaseCommit, tc.val)

			moved, err := repo.TransitionRun(ctx, r.ID, run.StateRunning)
			if err != nil {
				t.Fatalf("transition run: %v", err)
			}
			assertStringPtrEqual(t, "TransitionRun", moved.DocumentBaseCommit, tc.val)
			created[r.ID] = tc.val
		})
	}

	list, err := repo.ListRuns(ctx, run.ListRunsFilter{Repo: repoSlug, Limit: 100})
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}
	seen := 0
	for _, r := range list {
		want, ok := created[r.ID]
		if !ok {
			continue
		}
		seen++
		assertStringPtrEqual(t, "ListRuns", r.DocumentBaseCommit, want)
	}
	if seen != len(created) {
		t.Errorf("ListRuns returned %d of the %d created runs", seen, len(created))
	}
}

// TestCreateRun_RejectsNonCommitDocumentBaseCommit pins the
// runs_document_base_commit_check constraint (migration 0091, #3746) through
// the real repository: a branch name, an uppercase SHA and a short SHA are
// each refused with SQLSTATE 23514 naming the constraint, AND no row is
// persisted — the control's effect is committed state, so the test reads the
// table back rather than trusting the error alone. Without the CHECK a mutable
// ref could be persisted as the run's document read point.
func TestCreateRun_RejectsNonCommitDocumentBaseCommit(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()

	const repoSlug = "kuhlman-labs/fishhawk-document-base-commit-check"
	commit := "0123456789abcdef0123456789abcdef01234567"
	for _, bad := range []string{"main", "0123456789ABCDEF0123456789ABCDEF01234567", commit[:12]} {
		t.Run(bad, func(t *testing.T) {
			val := bad
			_, err := repo.CreateRun(ctx, run.CreateRunParams{
				Repo:               repoSlug,
				WorkflowID:         "feature_change",
				WorkflowSHA:        "deadbeef",
				TriggerSource:      run.TriggerCLI,
				DocumentBaseCommit: &val,
			})
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.ConstraintName != "runs_document_base_commit_check" {
				t.Errorf("CreateRun(DocumentBaseCommit=%q) error = %v, want SQLSTATE 23514 from runs_document_base_commit_check", bad, err)
			}
		})
	}

	list, err := repo.ListRuns(ctx, run.ListRunsFilter{Repo: repoSlug, Limit: 100})
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}
	for _, r := range list {
		got := "<nil>"
		if r.DocumentBaseCommit != nil {
			got = *r.DocumentBaseCommit
		}
		t.Errorf("run %s persisted with DocumentBaseCommit=%q, want no row for a non-commit value", r.ID, got)
	}
}

// assertStringPtrEqual compares two *string values, distinguishing nil from a
// pointer to "" — the distinction the document_base_commit contract rests on.
func assertStringPtrEqual(t *testing.T, path string, got, want *string) {
	t.Helper()
	switch {
	case want == nil && got == nil:
	case want == nil:
		t.Errorf("%s DocumentBaseCommit = %q, want nil (NULL must not be coerced to a string)", path, *got)
	case got == nil:
		t.Errorf("%s DocumentBaseCommit = nil, want %q", path, *want)
	case *got != *want:
		t.Errorf("%s DocumentBaseCommit = %q, want %q", path, *got, *want)
	}
}

// TestCreateRun_RetryChildOnceIndexIsBenignDuplicate is the persistence-layer
// half of the constraint-based retry dedup (#2043, C1/BC3): a SECOND child run
// at the same (parent_run_id, retry_attempt) with retry_attempt > 0 must come
// back as an error run.IsRetryChildDuplicate recognizes, so a retry path can
// take its benign "someone else won" branch instead of surfacing a failure.
//
// It also pins the NEGATIVE side, which is what stops the helper being a
// blanket 23505 swallow: a duplicate on the (repo, idempotency_key) partial
// unique index — a DIFFERENT constraint the same INSERT can trip — must NOT be
// recognized. A helper that matched any unique_violation would treat an
// unrelated integrity failure as a won race.
func TestCreateRun_RetryChildOnceIndexIsBenignDuplicate(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()

	parent := makeRun(t, repo)

	childParams := func(attempt int) run.CreateRunParams {
		p := run.ChildParamsFrom(parent)
		// BC3: the attempt is derived from the PARENT row, which is what makes
		// two concurrent deliveries compute the SAME value and collide.
		p.RetryAttempt = attempt
		return p
	}

	if _, err := repo.CreateRun(ctx, childParams(parent.RetryAttempt+1)); err != nil {
		t.Fatalf("first retry child: %v", err)
	}
	_, err := repo.CreateRun(ctx, childParams(parent.RetryAttempt+1))
	if err == nil {
		t.Fatal("second retry child at the same attempt SUCCEEDED; want a unique_violation on runs_retry_child_once_idx")
	}
	if !run.IsRetryChildDuplicate(err) {
		t.Errorf("IsRetryChildDuplicate(%v) = false, want true", err)
	}

	// A collision on a DIFFERENT constraint is not laundered into the benign
	// branch. (repo, idempotency_key) is unique, and CreateRun surfaces the
	// raw driver error for it.
	key := "shared-idempotency-key"
	base := run.CreateRunParams{
		Repo:           "kuhlman-labs/fishhawk-other-constraint",
		WorkflowID:     "feature_change",
		WorkflowSHA:    "deadbeef",
		TriggerSource:  run.TriggerCLI,
		IdempotencyKey: &key,
	}
	if _, err := repo.CreateRun(ctx, base); err != nil {
		t.Fatalf("first idempotency-keyed run: %v", err)
	}
	_, otherErr := repo.CreateRun(ctx, base)
	if otherErr == nil {
		t.Fatal("duplicate idempotency key SUCCEEDED; want a unique_violation")
	}
	if run.IsRetryChildDuplicate(otherErr) {
		t.Errorf("IsRetryChildDuplicate(%v) = true for an idempotency-key collision; the helper must be scoped to runs_retry_child_once_idx", otherErr)
	}
}

// TestCreateRun_ConcurrentRetryChildrenRaceToOne is the CONCURRENCY pin on
// runs_retry_child_once_idx and the counterfactual vehicle for it (concerns
// 54dec6e2 / 2dd03fa3).
//
// The test above is single-threaded: it inserts twice in sequence, so a
// read-then-write dedup would also pass it. This one drives two goroutines at
// one parent against a REAL Postgres, where nothing but the index decides the
// outcome — drop the index and both inserts succeed. That is the whole point of
// replacing the read-then-write with a constraint: the losing INSERT must fail
// atomically rather than depend on a prior SELECT that another transaction can
// interleave behind.
//
// It pins BC3's caller contract at the same time. Both racers derive the
// attempt from the PARENT row (parent.RetryAttempt + 1), never from the latest
// existing child, so they compute the SAME value and genuinely collide. A
// child-derived value would make the two inserts disagree, the partial unique
// index would never fire, and this test would pass while the defect it exists
// to close stayed open — so the surviving child's attempt is asserted, not just
// its count.
func TestCreateRun_ConcurrentRetryChildrenRaceToOne(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()

	parent := makeRun(t, repo)
	const racers = 2

	// Every racer derives its attempt from the PARENT, per BC3.
	attempt := parent.RetryAttempt + 1

	var (
		wg      sync.WaitGroup
		start   = make(chan struct{})
		mu      sync.Mutex
		winners []*run.Run
		losers  []error
	)
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p := run.ChildParamsFrom(parent)
			p.RetryAttempt = attempt
			<-start // release both goroutines as close to simultaneously as possible
			child, err := repo.CreateRun(ctx, p)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				losers = append(losers, err)
				return
			}
			winners = append(winners, child)
		}()
	}
	close(start)
	wg.Wait()

	if len(winners) != 1 {
		t.Fatalf("successful inserts = %d, want exactly 1 (the index must serialise the race); losers = %v",
			len(winners), losers)
	}
	if len(losers) != racers-1 {
		t.Fatalf("failed inserts = %d, want %d", len(losers), racers-1)
	}
	for _, err := range losers {
		if !run.IsRetryChildDuplicate(err) {
			t.Errorf("loser error = %v, want one run.IsRetryChildDuplicate recognizes "+
				"(otherwise the retry path surfaces a 5xx instead of taking its benign branch)", err)
		}
	}
	if got := winners[0].RetryAttempt; got != attempt {
		t.Errorf("surviving child retry_attempt = %d, want %d (parent-derived, per BC3)", got, attempt)
	}

	// And the database agrees: exactly one child row exists for this parent at
	// this attempt. Counting rows rather than trusting the return values is
	// what makes this a state assertion — a control that fired and was then
	// rolled back would still have returned a plausible error above.
	var rows int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM runs WHERE parent_run_id = $1 AND retry_attempt = $2`,
		parent.ID, attempt).Scan(&rows); err != nil {
		t.Fatalf("count children: %v", err)
	}
	if rows != 1 {
		t.Errorf("persisted retry children at attempt %d = %d, want 1", attempt, rows)
	}
}

// TestIsRetryChildDuplicate_Sentinel pins the sentinel-for-fakes half of the
// idiom (mirroring audit.ErrMergeVerdictDuplicate): a fake Repository with no
// Postgres can return run.ErrRetryChildDuplicate from CreateRun and a retry
// path's benign branch still engages, wrapped or bare. An unrelated error does
// not.
func TestIsRetryChildDuplicate_Sentinel(t *testing.T) {
	if !run.IsRetryChildDuplicate(run.ErrRetryChildDuplicate) {
		t.Error("bare ErrRetryChildDuplicate must be recognized")
	}
	if !run.IsRetryChildDuplicate(fmt.Errorf("create run: %w", run.ErrRetryChildDuplicate)) {
		t.Error("wrapped ErrRetryChildDuplicate must be recognized")
	}
	if run.IsRetryChildDuplicate(errors.New("some other failure")) {
		t.Error("an unrelated error must NOT be recognized as the benign retry race")
	}
	if run.IsRetryChildDuplicate(nil) {
		t.Error("nil must NOT be recognized as the benign retry race")
	}
}

// makeTypedStage creates a stage of an explicit type (makeStage hardcodes
// `plan`). The merge-supersede pair table is TYPE-aware, so its tests need to
// seed real acceptance/review/plan rows rather than reuse the plan default.
func makeTypedStage(t *testing.T, repo run.Repository, runID uuid.UUID, seq int, typ run.StageType) *run.Stage {
	t.Helper()
	s, err := repo.CreateStage(context.Background(), run.CreateStageParams{
		RunID:        runID,
		Sequence:     seq,
		Type:         typ,
		ExecutorKind: run.ExecutorAgent,
		ExecutorRef:  "claude-code",
	})
	if err != nil {
		t.Fatalf("create %s stage: %v", typ, err)
	}
	return s
}

// TestPostgres_TransitionStage_AdmitsSupersedeForAdmittedPair is the POSITIVE
// half of the pair-table counterfactual (E64.2 / #3083, operator condition 2a).
// It drives acceptance@awaiting_host_dispatch → superseded DIRECTLY THROUGH THE
// REPOSITORY and asserts the move landed: the ordinary transition table does
// NOT contain this edge, so the ONLY thing that admits it is the
// ValidStageMergeSupersedeTransition arm in transitionStage's union. Deleting
// that arm turns this test RED.
//
// It also proves migration 0079's widened stages_state_check actually admits
// the value: a no-op migration fails the UPDATE with SQLSTATE 23514 here, not
// silently. And it pins terminal stamping — ended_at must be set, which is what
// Orchestrator.completeRun's #968 guard and the run-detail UI both read.
func TestPostgres_TransitionStage_AdmitsSupersedeForAdmittedPair(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()

	r := makeRun(t, repo)
	s := makeTypedStage(t, repo, r.ID, 0, run.StageTypeAcceptance)
	// Park it the way a fix-up pass does: pending → awaiting_host_dispatch.
	if _, err := repo.TransitionStage(ctx, s.ID, run.StageStateAwaitingHostDispatch, nil); err != nil {
		t.Fatalf("park awaiting_host_dispatch: %v", err)
	}

	got, err := repo.TransitionStage(ctx, s.ID, run.StageStateSuperseded, nil)
	if err != nil {
		t.Fatalf("acceptance@awaiting_host_dispatch → superseded refused: %v "+
			"(the merge-supersede arm of transitionStage's union is what admits it)", err)
	}
	if got.State != run.StageStateSuperseded {
		t.Errorf("returned state = %q, want superseded", got.State)
	}
	if got.EndedAt == nil {
		t.Error("ended_at not stamped: superseded must be terminal or completeRun's #968 guard will refuse the run")
	}

	// Read the COMMITTED state back — the control's effect is persisted state,
	// not just the returned value.
	cur, err := repo.GetStage(ctx, s.ID)
	if err != nil {
		t.Fatalf("get stage: %v", err)
	}
	if cur.State != run.StageStateSuperseded {
		t.Errorf("persisted state = %q, want superseded (migration 0079 must admit the value)", cur.State)
	}
	if cur.FailureCategory != nil || cur.FailureReason != nil {
		t.Errorf("failure metadata stamped on a supersede: cat=%v reason=%v (superseded is not a failure)",
			cur.FailureCategory, cur.FailureReason)
	}

	// The second admitted row, review@awaiting_approval, on its own stage.
	rev := makeTypedStage(t, repo, r.ID, 1, run.StageTypeReview)
	for _, to := range []run.StageState{run.StageStateDispatched, run.StageStateRunning, run.StageStateAwaitingApproval} {
		if _, err := repo.TransitionStage(ctx, rev.ID, to, nil); err != nil {
			t.Fatalf("review → %s: %v", to, err)
		}
	}
	if _, err := repo.TransitionStage(ctx, rev.ID, run.StageStateSuperseded, nil); err != nil {
		t.Fatalf("review@awaiting_approval → superseded refused: %v", err)
	}
	curRev, err := repo.GetStage(ctx, rev.ID)
	if err != nil {
		t.Fatalf("get review stage: %v", err)
	}
	if curRev.State != run.StageStateSuperseded {
		t.Errorf("review persisted state = %q, want superseded", curRev.State)
	}
}

// TestTransitionStage_RefusesSupersedeForUnadmittedPair is the NEGATIVE half
// (E64.2 / #3083, operator condition 2a). Its discriminating mutation is
// DELETING THE TYPE CHECK INSIDE the predicate (the `p.StageType == stageType`
// clause in run.MergeSupersedable), which degrades the pair table to a
// state-only allow-list. Under that mutation plan@awaiting_approval is admitted
// — it carries the review row's STATE — and this test goes RED.
//
// Error identity alone is INSUFFICIENT here because the control's effect is
// COMMITTED STATE, so the row is re-read after the call to prove nothing moved.
// If it had, Orchestrator.completeRun's #968 guard would pass the now-terminal
// stage and stamp the run `succeeded` around a plan that never ran.
func TestTransitionStage_RefusesSupersedeForUnadmittedPair(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()

	cases := []struct {
		name      string
		stageType run.StageType
		park      []run.StageState // transitions to reach the from-state
		wantState run.StageState
	}{
		{
			// The state-only-degradation discriminator: plan carries REVIEW's
			// admitted state. Green only while the predicate checks the type.
			name:      "plan at awaiting_approval (review's admitted state, wrong type)",
			stageType: run.StageTypePlan,
			park:      []run.StageState{run.StageStateDispatched, run.StageStateRunning, run.StageStateAwaitingApproval},
			wantState: run.StageStateAwaitingApproval,
		},
		{
			// Same shape against acceptance's admitted state.
			name:      "implement at awaiting_host_dispatch (acceptance's admitted state, wrong type)",
			stageType: run.StageTypeImplement,
			park:      []run.StageState{run.StageStateAwaitingHostDispatch},
			wantState: run.StageStateAwaitingHostDispatch,
		},
		{
			// The #968 shape the plan names: work never done.
			name:      "plan at pending",
			stageType: run.StageTypePlan,
			park:      nil,
			wantState: run.StageStatePending,
		},
		{
			// Right type, unadmitted state: acceptance mid-flight.
			name:      "acceptance running",
			stageType: run.StageTypeAcceptance,
			park:      []run.StageState{run.StageStateDispatched, run.StageStateRunning},
			wantState: run.StageStateRunning,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := makeTypedStage(t, repo, makeRun(t, repo).ID, 0, tc.stageType)
			for _, to := range tc.park {
				if _, err := repo.TransitionStage(ctx, s.ID, to, nil); err != nil {
					t.Fatalf("park → %s: %v", to, err)
				}
			}

			_, err := repo.TransitionStage(ctx, s.ID, run.StageStateSuperseded, nil)
			if err == nil {
				t.Fatalf("%s @ %s → superseded was ADMITTED; the pair table must deny it "+
					"(a state-only predicate would admit it and let completeRun fabricate a succeeded run)",
					tc.stageType, tc.wantState)
			}
			var ite run.InvalidTransitionError
			if !errors.As(err, &ite) {
				t.Fatalf("error = %v, want run.InvalidTransitionError via errors.As", err)
			}
			if ite.Kind != "stage" || ite.To != string(run.StageStateSuperseded) {
				t.Errorf("InvalidTransitionError = %+v, want {Kind:stage To:superseded}", ite)
			}

			// COMMITTED STATE is the real assertion: re-read the row.
			cur, err := repo.GetStage(ctx, s.ID)
			if err != nil {
				t.Fatalf("get stage: %v", err)
			}
			if cur.State != tc.wantState {
				t.Errorf("persisted state = %q, want %q (the refused transition must mutate nothing)",
					cur.State, tc.wantState)
			}
			if cur.EndedAt != nil {
				t.Errorf("ended_at stamped on a refused supersede: %v", cur.EndedAt)
			}
		})
	}
}

// TestPostgres_RecordStageProgress_RefusedOnSupersededStage is the done-means
// for the RecordStageProgress terminal predicate (#3083). The predicate lives
// in TWO places — queries.sql (the authority) and the hand-mirrored
// `recordStageProgress` constant in db/queries.sql.go — and only the CONSTANT
// is what actually executes. Editing one and not the other is invisible to the
// compiler, so this asserts the observable behavior: a heartbeat against a
// superseded stage matches ZERO rows (applied=false), exactly as against a
// succeeded one, instead of silently mutating a terminal row.
func TestPostgres_RecordStageProgress_RefusedOnSupersededStage(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	store := progressStore(t, repo)
	ctx := context.Background()

	r := makeRun(t, repo)
	s := makeTypedStage(t, repo, r.ID, 0, run.StageTypeAcceptance)
	if _, err := repo.TransitionStage(ctx, s.ID, run.StageStateAwaitingHostDispatch, nil); err != nil {
		t.Fatalf("park awaiting_host_dispatch: %v", err)
	}

	// Control: while parked (non-terminal) the heartbeat IS applied. Without
	// this the assertion below could pass for an unrelated reason.
	applied, err := store.RecordStageProgress(ctx, s.ID,
		run.StageProgress{LastEvent: "assistant", ReportedAt: time.Now().UTC()})
	if err != nil {
		t.Fatalf("RecordStageProgress on a parked stage: %v", err)
	}
	if !applied {
		t.Fatal("heartbeat not applied on a parked (non-terminal) stage; the fixture is wrong")
	}

	if _, err := repo.TransitionStage(ctx, s.ID, run.StageStateSuperseded, nil); err != nil {
		t.Fatalf("→ superseded: %v", err)
	}

	applied, err = store.RecordStageProgress(ctx, s.ID,
		run.StageProgress{LastEvent: "tool_use", ReportedAt: time.Now().UTC()})
	if err != nil {
		t.Fatalf("RecordStageProgress on a superseded stage: %v", err)
	}
	if applied {
		t.Error("heartbeat APPLIED to a superseded stage: the RecordStageProgress terminal predicate " +
			"is missing 'superseded' in queries.sql, in the hand-mirrored db/queries.sql.go constant, or both")
	}
}

// acceptanceStageOmitter is the narrow capability the server's plan-gate
// acceptance-omission hook asserts on the RunRepo (E72.1 / #3325). Declared
// here rather than imported so the test pins the POSTGRES repository's shape
// against the consumer's expectation without a server import.
type acceptanceStageOmitter interface {
	DeletePendingAcceptanceStage(ctx context.Context, id uuid.UUID) (bool, error)
}

func omitterStore(t *testing.T, repo run.Repository) acceptanceStageOmitter {
	t.Helper()
	o, ok := repo.(acceptanceStageOmitter)
	if !ok {
		t.Fatalf("postgres repo does not implement DeletePendingAcceptanceStage; the server's optional capability assertion would silently retain every stage")
	}
	return o
}

// TestPostgres_DeletePendingAcceptanceStage_DeletesPending is the done-means
// (E72.1 / #3325): a pending acceptance stage is removed and true is returned.
func TestPostgres_DeletePendingAcceptanceStage_DeletesPending(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()

	r := makeRun(t, repo)
	makeTypedStage(t, repo, r.ID, 0, run.StageTypePlan)
	acc := makeTypedStage(t, repo, r.ID, 1, run.StageTypeAcceptance)

	deleted, err := omitterStore(t, repo).DeletePendingAcceptanceStage(ctx, acc.ID)
	if err != nil {
		t.Fatalf("DeletePendingAcceptanceStage: %v", err)
	}
	if !deleted {
		t.Fatal("deleted = false, want true for a pending acceptance stage")
	}
	if _, err := repo.GetStage(ctx, acc.ID); !errors.Is(err, run.ErrNotFound) {
		t.Errorf("GetStage after delete err = %v, want ErrNotFound", err)
	}
	stages, err := repo.ListStagesForRun(ctx, r.ID)
	if err != nil {
		t.Fatalf("ListStagesForRun: %v", err)
	}
	for _, st := range stages {
		if st.Type == run.StageTypeAcceptance {
			t.Errorf("acceptance stage %s still listed after delete", st.ID)
		}
	}
	if len(stages) != 1 {
		t.Errorf("stages after delete = %d, want 1 (the plan stage survives)", len(stages))
	}
}

// TestPostgres_DeletePendingAcceptanceStage_RefusesNonPending pins the state
// predicate: a succeeded acceptance stage matches zero rows and is retained.
func TestPostgres_DeletePendingAcceptanceStage_RefusesNonPending(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()

	r := makeRun(t, repo)
	acc := makeTypedStage(t, repo, r.ID, 0, run.StageTypeAcceptance)
	for _, to := range []run.StageState{run.StageStateDispatched, run.StageStateRunning, run.StageStateSucceeded} {
		if _, err := repo.TransitionStage(ctx, acc.ID, to, nil); err != nil {
			t.Fatalf("→ %s: %v", to, err)
		}
	}

	deleted, err := omitterStore(t, repo).DeletePendingAcceptanceStage(ctx, acc.ID)
	if err != nil {
		t.Fatalf("DeletePendingAcceptanceStage: %v", err)
	}
	if deleted {
		t.Error("deleted = true for a SUCCEEDED acceptance stage: the state = 'pending' predicate is missing from queries.sql, the hand-mirrored db/queries.sql.go constant, or both")
	}
	got, err := repo.GetStage(ctx, acc.ID)
	if err != nil {
		t.Fatalf("GetStage after refused delete: %v (row must be intact)", err)
	}
	if got.State != run.StageStateSucceeded {
		t.Errorf("state = %q, want succeeded (row untouched)", got.State)
	}
}

// TestPostgres_DeletePendingAcceptanceStage_RefusesNonAcceptance pins the type
// predicate: a pending IMPLEMENT stage matches zero rows and is retained.
func TestPostgres_DeletePendingAcceptanceStage_RefusesNonAcceptance(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()

	r := makeRun(t, repo)
	impl := makeTypedStage(t, repo, r.ID, 0, run.StageTypeImplement)

	deleted, err := omitterStore(t, repo).DeletePendingAcceptanceStage(ctx, impl.ID)
	if err != nil {
		t.Fatalf("DeletePendingAcceptanceStage: %v", err)
	}
	if deleted {
		t.Error("deleted = true for a pending IMPLEMENT stage: the stage_type = 'acceptance' predicate is missing from queries.sql, the hand-mirrored db/queries.sql.go constant, or both")
	}
	if _, err := repo.GetStage(ctx, impl.ID); err != nil {
		t.Fatalf("GetStage after refused delete: %v (row must be intact)", err)
	}
}

// TestPostgres_DeletePendingAcceptanceStage_RefusedByReferencingAuditRow pins
// the ON DELETE RESTRICT posture the omission hook's fail-open relies on: an
// audit_entries row scoped to the pending acceptance stage makes the DELETE
// error (never cascade), and the stage row stays intact.
func TestPostgres_DeletePendingAcceptanceStage_RefusedByReferencingAuditRow(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()

	r := makeRun(t, repo)
	acc := makeTypedStage(t, repo, r.ID, 0, run.StageTypeAcceptance)
	if _, err := pool.Exec(ctx,
		`INSERT INTO audit_entries (id, run_id, stage_id, category, payload, entry_hash)
		 VALUES ($1, $2, $3, 'stage_permissions_declared', '{}'::jsonb, 'h')`,
		uuid.New(), r.ID, acc.ID); err != nil {
		t.Fatalf("seed referencing audit row: %v", err)
	}

	deleted, err := omitterStore(t, repo).DeletePendingAcceptanceStage(ctx, acc.ID)
	if err == nil {
		t.Fatalf("DeletePendingAcceptanceStage returned nil error (deleted=%v) with a RESTRICT-referencing audit row; want a foreign-key error", deleted)
	}
	if deleted {
		t.Error("deleted = true alongside an error")
	}
	if _, err := repo.GetStage(ctx, acc.ID); err != nil {
		t.Fatalf("GetStage after refused delete: %v (row must be intact)", err)
	}
}

// TestTransitionStageFromTx pins the transaction-scoped CAS (#3964): it
// applies inside the CALLER's transaction (visible, with dispatched_at
// stamped, only after commit), reverts with the caller's rollback, refuses
// drift with StageStateChangedError, and refuses a move into failed (it
// carries no FailureCategory) before any SQL runs.
func TestTransitionStageFromTx(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()
	newParked := func() *run.Stage {
		r := makeRun(t, repo)
		s := makeStage(t, repo, r.ID, 1)
		s, err := repo.TransitionStage(ctx, s.ID, run.StageStateAwaitingHostDispatch, nil)
		if err != nil {
			t.Fatalf("park: %v", err)
		}
		return s
	}

	t.Run("commits with the caller", func(t *testing.T) {
		s := newParked()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		got, err := run.TransitionStageFromTx(ctx, tx, s.ID, run.StageStateAwaitingHostDispatch, run.StageStateDispatched)
		if err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("TransitionStageFromTx: %v", err)
		}
		if got.State != run.StageStateDispatched || got.DispatchedAt == nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("returned stage = %+v, want dispatched with dispatched_at", got)
		}
		if outside, _ := repo.GetStage(ctx, s.ID); outside.State != run.StageStateAwaitingHostDispatch {
			_ = tx.Rollback(ctx)
			t.Fatalf("uncommitted move visible outside the transaction: %s", outside.State)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("commit: %v", err)
		}
		after, _ := repo.GetStage(ctx, s.ID)
		if after.State != run.StageStateDispatched || after.DispatchedAt == nil || !after.DispatchedAt.Equal(*got.DispatchedAt) {
			t.Fatalf("after commit = %+v, want dispatched with the returned dispatched_at", after)
		}
	})
	t.Run("reverts with the caller's rollback", func(t *testing.T) {
		s := newParked()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		if _, err := run.TransitionStageFromTx(ctx, tx, s.ID, run.StageStateAwaitingHostDispatch, run.StageStateDispatched); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("TransitionStageFromTx: %v", err)
		}
		if err := tx.Rollback(ctx); err != nil {
			t.Fatalf("rollback: %v", err)
		}
		if after, _ := repo.GetStage(ctx, s.ID); after.State != run.StageStateAwaitingHostDispatch || after.DispatchedAt != nil {
			t.Fatalf("after rollback = %+v, want untouched", after)
		}
	})
	t.Run("refuses drift", func(t *testing.T) {
		s := newParked()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		_, err = run.TransitionStageFromTx(ctx, tx, s.ID, run.StageStatePending, run.StageStateDispatched)
		var changed run.StageStateChangedError
		if !errors.As(err, &changed) || changed.Actual != run.StageStateAwaitingHostDispatch {
			t.Fatalf("err = %v, want StageStateChangedError(actual awaiting_host_dispatch)", err)
		}
	})
	t.Run("refuses a move into failed", func(t *testing.T) {
		// dispatched → failed is a VALID edge, so only the completion guard
		// can refuse it (an awaiting_host_dispatch fixture would be masked by
		// the transition table).
		s := newParked()
		if _, err := repo.TransitionStage(ctx, s.ID, run.StageStateDispatched, nil); err != nil {
			t.Fatalf("dispatch: %v", err)
		}
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		_, err = run.TransitionStageFromTx(ctx, tx, s.ID, run.StageStateDispatched, run.StageStateFailed)
		if err == nil || !strings.Contains(err.Error(), "FailureCategory") {
			_ = tx.Rollback(ctx)
			t.Fatalf("err = %v, want the FailureCategory refusal", err)
		}
		_ = tx.Commit(ctx)
		if after, _ := repo.GetStage(ctx, s.ID); after.State != run.StageStateDispatched {
			t.Fatalf("stage = %s after refused move into failed, want dispatched", after.State)
		}
	})
	t.Run("missing stage is ErrNotFound", func(t *testing.T) {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := run.TransitionStageFromTx(ctx, tx, uuid.New(), run.StageStatePending, run.StageStateDispatched); !errors.Is(err, run.ErrNotFound) {
			t.Fatalf("err = %v, want ErrNotFound", err)
		}
	})
}

// TestTransitionStageFromLiveRunTx pins the live-run CAS (#4035) through both
// entry points — the transaction-scoped TransitionStageFromLiveRunTx (committed
// by the caller) and the repo's StageLiveRunCASTransitioner method. A live run
// admits; a terminal run (succeeded, failed, cancelled) refuses with
// RunTerminalError and the stage READ BACK is still awaiting_host_dispatch with
// dispatched_at unset — the CAS that ran first was rolled back. Drift on a
// terminal run answers StageStateChangedError (the CAS runs first), and an
// unknown stage is ErrNotFound.
func TestTransitionStageFromLiveRunTx(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()
	liveCAS, ok := repo.(run.StageLiveRunCASTransitioner)
	if !ok {
		t.Fatalf("NewPostgresRepository returned a %T without StageLiveRunCASTransitioner", repo)
	}

	entries := map[string]func(id uuid.UUID, from, to run.StageState) (*run.Stage, error){
		"tx": func(id uuid.UUID, from, to run.StageState) (*run.Stage, error) {
			var out *run.Stage
			err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
				var err error
				out, err = run.TransitionStageFromLiveRunTx(ctx, tx, id, from, to)
				return err
			})
			return out, err
		},
		"repo": func(id uuid.UUID, from, to run.StageState) (*run.Stage, error) {
			return liveCAS.TransitionStageFromLiveRun(ctx, id, from, to)
		},
	}
	// newParked seeds a stage at awaiting_host_dispatch on a run walked to
	// runState BY CONSTRUCTION (repo.TransitionRun), never via the control.
	newParked := func(t *testing.T, runState run.State) *run.Stage {
		t.Helper()
		r := makeRun(t, repo)
		s := makeStage(t, repo, r.ID, 1)
		s, err := repo.TransitionStage(ctx, s.ID, run.StageStateAwaitingHostDispatch, nil)
		if err != nil {
			t.Fatalf("park: %v", err)
		}
		path := map[run.State][]run.State{
			run.StatePending:   nil,
			run.StateSucceeded: {run.StateRunning, run.StateSucceeded},
			run.StateFailed:    {run.StateFailed},
			run.StateCancelled: {run.StateCancelled},
		}[runState]
		for _, to := range path {
			if _, err := repo.TransitionRun(ctx, r.ID, to); err != nil {
				t.Fatalf("run → %s: %v", to, err)
			}
		}
		return s
	}

	for name, call := range entries {
		t.Run(name, func(t *testing.T) {
			t.Run("live run admits", func(t *testing.T) {
				s := newParked(t, run.StatePending)
				got, err := call(s.ID, run.StageStateAwaitingHostDispatch, run.StageStateDispatched)
				if err != nil {
					t.Fatalf("live-run CAS: %v", err)
				}
				if got.State != run.StageStateDispatched {
					t.Fatalf("returned state = %s, want dispatched", got.State)
				}
				if after, _ := repo.GetStage(ctx, s.ID); after.State != run.StageStateDispatched || after.DispatchedAt == nil {
					t.Fatalf("read-back = %+v, want dispatched with dispatched_at", after)
				}
			})
			for _, terminal := range []run.State{run.StateSucceeded, run.StateFailed, run.StateCancelled} {
				t.Run("run "+string(terminal)+" refuses", func(t *testing.T) {
					s := newParked(t, terminal)
					got, err := call(s.ID, run.StageStateAwaitingHostDispatch, run.StageStateDispatched)
					var rte run.RunTerminalError
					if !errors.As(err, &rte) || rte.RunID != s.RunID || rte.State != terminal {
						t.Fatalf("err = %v (stage %+v), want RunTerminalError{%s %s}", err, got, s.RunID, terminal)
					}
					if got != nil {
						t.Errorf("returned stage = %+v alongside the refusal, want nil", got)
					}
					after, err := repo.GetStage(ctx, s.ID)
					if err != nil {
						t.Fatalf("read back: %v", err)
					}
					if after.State != run.StageStateAwaitingHostDispatch || after.DispatchedAt != nil {
						t.Fatalf("read-back = {state:%s dispatched_at:%v}, want awaiting_host_dispatch with dispatched_at unset (CAS rolled back)",
							after.State, after.DispatchedAt)
					}
				})
			}
			t.Run("drift on a terminal run is StageStateChangedError", func(t *testing.T) {
				s := newParked(t, run.StateCancelled)
				_, err := call(s.ID, run.StageStatePending, run.StageStateDispatched)
				var changed run.StageStateChangedError
				if !errors.As(err, &changed) || changed.Actual != run.StageStateAwaitingHostDispatch {
					t.Fatalf("err = %v, want StageStateChangedError(actual awaiting_host_dispatch) before liveness", err)
				}
			})
			t.Run("missing stage is ErrNotFound", func(t *testing.T) {
				if _, err := call(uuid.New(), run.StageStatePending, run.StageStateDispatched); !errors.Is(err, run.ErrNotFound) {
					t.Fatalf("err = %v, want ErrNotFound", err)
				}
			})
		})
	}
}

// strandedSuperseder returns the repo's StrandedStageMergeSuperseder
// capability (#4222), taken through the constructor's Repository-typed return
// value so a decorator that erased the capability fails here.
func strandedSuperseder(t *testing.T, repo run.Repository) run.StrandedStageMergeSuperseder {
	t.Helper()
	s, ok := repo.(run.StrandedStageMergeSuperseder)
	if !ok {
		t.Fatal("postgres repo does not implement StrandedStageMergeSuperseder")
	}
	return s
}

// seedRunningTypedStage creates a stage of typ and walks it to running,
// returning the attempt token and the DB-stamped updated_at READ BACK from the
// row. Every idle cutoff in the stranded-supersede tests is derived from that
// read-back value, never from time.Now (AGENTS.md cross-clock rule, #3048).
func seedRunningTypedStage(t *testing.T, repo run.Repository, typ run.StageType) (*run.Stage, string, time.Time) {
	t.Helper()
	r := makeRun(t, repo)
	s := makeTypedStage(t, repo, r.ID, 0, typ)
	token := dispatchToRunning(t, repo, s.ID)
	cur, err := repo.GetStage(context.Background(), s.ID)
	if err != nil {
		t.Fatalf("get stage: %v", err)
	}
	if cur.State != run.StageStateRunning || token == "" {
		t.Fatalf("PRECONDITION: stage state=%q token=%q, want running with an attempt token", cur.State, token)
	}
	return cur, token, cur.UpdatedAt
}

// TestPostgres_SupersedeStrandedStageOnMerge_SupersedesRunningImplement is the
// positive path (#4222): an implement stage stranded at running, idle as of
// the cutoff (cutoff == its DB-stamped updated_at, the inclusive boundary),
// is terminalized as superseded with ended_at stamped and no failure metadata,
// read back from the COMMITTED row.
func TestPostgres_SupersedeStrandedStageOnMerge_SupersedesRunningImplement(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()

	s, token, updatedAt := seedRunningTypedStage(t, repo, run.StageTypeImplement)
	got, err := strandedSuperseder(t, repo).SupersedeStrandedStageOnMerge(ctx, s.ID, run.StageStateRunning, token, updatedAt)
	if err != nil {
		t.Fatalf("SupersedeStrandedStageOnMerge(implement@running, idle): %v", err)
	}
	if got.State != run.StageStateSuperseded || got.EndedAt == nil {
		t.Errorf("returned state=%q ended_at=%v, want superseded with ended_at stamped", got.State, got.EndedAt)
	}
	cur, err := repo.GetStage(ctx, s.ID)
	if err != nil {
		t.Fatalf("get stage: %v", err)
	}
	if cur.State != run.StageStateSuperseded {
		t.Errorf("persisted state = %q, want superseded", cur.State)
	}
	if cur.EndedAt == nil {
		t.Error("persisted ended_at is nil: superseded is terminal and completeRun's #968 guard reads it")
	}
	if cur.FailureCategory != nil || cur.FailureReason != nil {
		t.Errorf("failure metadata stamped on a supersede: cat=%v reason=%v", cur.FailureCategory, cur.FailureReason)
	}
}

// TestPostgres_SupersedeStrandedStageOnMerge_RefusesStateDrift pins the state
// pin: the caller classified the stage as dispatched, the locked row is
// running. implement@dispatched is ALSO a table row and the cutoff is idle, so
// the state comparison is the only control in the path — deleting it lets the
// write land. The COMMITTED row is re-read, not just the error identity.
func TestPostgres_SupersedeStrandedStageOnMerge_RefusesStateDrift(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()

	s, token, updatedAt := seedRunningTypedStage(t, repo, run.StageTypeImplement)
	_, err := strandedSuperseder(t, repo).SupersedeStrandedStageOnMerge(ctx, s.ID, run.StageStateDispatched, token, updatedAt)
	var sce run.StageStateChangedError
	if !errors.As(err, &sce) {
		t.Fatalf("error = %v, want StageStateChangedError", err)
	}
	if sce.Expected != run.StageStateDispatched || sce.Actual != run.StageStateRunning {
		t.Errorf("StageStateChangedError = %+v, want expected dispatched, actual running", sce)
	}
	assertStageUnchanged(t, repo, s.ID, run.StageStateRunning, token)
}

// TestPostgres_SupersedeStrandedStageOnMerge_RefusesAttemptDrift pins the
// attempt pin: the state matches but the caller's attempt token names a
// different dispatch, so the premise belongs to another attempt.
func TestPostgres_SupersedeStrandedStageOnMerge_RefusesAttemptDrift(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()

	s, token, updatedAt := seedRunningTypedStage(t, repo, run.StageTypeImplement)
	stale := time.Date(2026, 6, 7, 12, 0, 0, 0, time.UTC)
	staleToken := run.StageAttemptToken(&stale)
	if staleToken == token {
		t.Fatalf("PRECONDITION: fabricated token equals the live one: %q", token)
	}
	_, err := strandedSuperseder(t, repo).SupersedeStrandedStageOnMerge(ctx, s.ID, run.StageStateRunning, staleToken, updatedAt)
	var ace run.StageAttemptChangedError
	if !errors.As(err, &ace) {
		t.Fatalf("error = %v, want StageAttemptChangedError", err)
	}
	if ace.Expected != staleToken || ace.Actual != token {
		t.Errorf("StageAttemptChangedError = %+v, want expected %q actual %q", ace, staleToken, token)
	}
	assertStageUnchanged(t, repo, s.ID, run.StageStateRunning, token)
}

// TestPostgres_SupersedeStrandedStageOnMerge_RefusesUnadmittedType pins the
// type-aware table at the repository boundary: a PLAN stage at running carries
// an admitted STATE on the wrong type. State, attempt and liveness all pass,
// so the table check is the only control in the path.
func TestPostgres_SupersedeStrandedStageOnMerge_RefusesUnadmittedType(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()

	s, token, updatedAt := seedRunningTypedStage(t, repo, run.StageTypePlan)
	_, err := strandedSuperseder(t, repo).SupersedeStrandedStageOnMerge(ctx, s.ID, run.StageStateRunning, token, updatedAt)
	var ite run.InvalidTransitionError
	if !errors.As(err, &ite) {
		t.Fatalf("error = %v, want InvalidTransitionError (plan@running is not a stranded row)", err)
	}
	if ite.Kind != "stage" || ite.From != string(run.StageStateRunning) || ite.To != string(run.StageStateSuperseded) {
		t.Errorf("InvalidTransitionError = %+v, want {stage running superseded}", ite)
	}
	assertStageUnchanged(t, repo, s.ID, run.StageStateRunning, token)
}

// TestPostgres_SupersedeStrandedStageOnMerge_RefusesActivityAfterCutoff pins
// the liveness TOCTOU close (#4222, approval condition 3): the caller decided
// the stage was idle as of the updated_at it READ (cutoff = that value), then
// a runner heartbeat landed before the write. The heartbeat bumps updated_at
// through the stages_set_updated_at trigger, and the row-locked re-check
// refuses. State, attempt and type all pass, so the cutoff comparison is the
// only control in the path.
func TestPostgres_SupersedeStrandedStageOnMerge_RefusesActivityAfterCutoff(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()

	s, token, cutoff := seedRunningTypedStage(t, repo, run.StageTypeImplement)
	applied, err := progressStore(t, repo).RecordStageProgress(ctx, s.ID,
		run.StageProgress{LastEvent: "assistant", ReportedAt: cutoff})
	if err != nil || !applied {
		t.Fatalf("PRECONDITION: heartbeat applied=%v err=%v", applied, err)
	}
	beat, err := repo.GetStage(ctx, s.ID)
	if err != nil {
		t.Fatalf("get stage: %v", err)
	}
	if !beat.UpdatedAt.After(cutoff) {
		t.Fatalf("PRECONDITION: heartbeat did not advance updated_at (%v, cutoff %v); the trigger assumption is broken",
			beat.UpdatedAt, cutoff)
	}

	_, err = strandedSuperseder(t, repo).SupersedeStrandedStageOnMerge(ctx, s.ID, run.StageStateRunning, token, cutoff)
	var rae run.StageRecentlyActiveError
	if !errors.As(err, &rae) {
		t.Fatalf("error = %v, want StageRecentlyActiveError (a heartbeat after the cutoff must refuse the write)", err)
	}
	if rae.StageID != s.ID || rae.State != run.StageStateRunning || !rae.LastActivity.Equal(beat.UpdatedAt) || !rae.IdleCutoff.Equal(cutoff) {
		t.Errorf("StageRecentlyActiveError = %+v, want stage %s running, last activity %v, cutoff %v",
			rae, s.ID, beat.UpdatedAt, cutoff)
	}
	assertStageUnchanged(t, repo, s.ID, run.StageStateRunning, token)
}

// TestPostgres_SupersedeStrandedStageOnMerge_ZeroCutoffRefusesInFlight pins
// the fail-closed default: a caller that passes no idle cutoff cannot retire
// a dispatched or running stage.
func TestPostgres_SupersedeStrandedStageOnMerge_ZeroCutoffRefusesInFlight(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()

	s, token, _ := seedRunningTypedStage(t, repo, run.StageTypeAcceptance)
	_, err := strandedSuperseder(t, repo).SupersedeStrandedStageOnMerge(ctx, s.ID, run.StageStateRunning, token, time.Time{})
	var rae run.StageRecentlyActiveError
	if !errors.As(err, &rae) {
		t.Fatalf("error = %v, want StageRecentlyActiveError (zero cutoff must fail closed)", err)
	}
	assertStageUnchanged(t, repo, s.ID, run.StageStateRunning, token)
}

// TestPostgres_SupersedeStrandedStageOnMerge_PendingGateNotLivenessChecked
// pins that a never-opened gate (review@pending, the 74e8eade shape) is not
// subject to the liveness re-check: no runner holds it, so even a zero cutoff
// admits it.
func TestPostgres_SupersedeStrandedStageOnMerge_PendingGateNotLivenessChecked(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()

	r := makeRun(t, repo)
	s := makeTypedStage(t, repo, r.ID, 0, run.StageTypeReview)
	got, err := strandedSuperseder(t, repo).SupersedeStrandedStageOnMerge(ctx, s.ID, run.StageStatePending, "", time.Time{})
	if err != nil {
		t.Fatalf("SupersedeStrandedStageOnMerge(review@pending): %v", err)
	}
	if got.State != run.StageStateSuperseded {
		t.Errorf("returned state = %q, want superseded", got.State)
	}
	cur, err := repo.GetStage(ctx, s.ID)
	if err != nil {
		t.Fatalf("get stage: %v", err)
	}
	if cur.State != run.StageStateSuperseded || cur.EndedAt == nil {
		t.Errorf("persisted state=%q ended_at=%v, want superseded with ended_at", cur.State, cur.EndedAt)
	}
}

// TestPostgres_SupersedeStrandedStageOnMerge_NotFound pins the missing-row
// mapping.
func TestPostgres_SupersedeStrandedStageOnMerge_NotFound(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	_, err := strandedSuperseder(t, repo).SupersedeStrandedStageOnMerge(context.Background(), uuid.New(), run.StageStateRunning, "", time.Time{})
	if !errors.Is(err, run.ErrNotFound) {
		t.Fatalf("error = %v, want ErrNotFound", err)
	}
}

// TestPostgres_TransitionStageFrom_StillRefusesRunningToSuperseded pins that
// the stranded edge did not leak into transitionStageTx's union (#4222):
// every ordinary transition entry point refuses implement running →
// superseded, and the committed row is still running.
func TestPostgres_TransitionStageFrom_StillRefusesRunningToSuperseded(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()

	s, token, _ := seedRunningTypedStage(t, repo, run.StageTypeImplement)
	cas, ok := repo.(run.StageCASTransitioner)
	if !ok {
		t.Fatal("postgres repo does not implement StageCASTransitioner")
	}
	attempts := []struct {
		name string
		call func() error
	}{
		{"TransitionStage", func() error {
			_, err := repo.TransitionStage(ctx, s.ID, run.StageStateSuperseded, nil)
			return err
		}},
		{"TransitionStageFrom", func() error {
			_, err := cas.TransitionStageFrom(ctx, s.ID, run.StageStateRunning, run.StageStateSuperseded, nil)
			return err
		}},
		{"TransitionStageFromAttempt", func() error {
			_, err := attemptCAS(t, repo).TransitionStageFromAttempt(ctx, s.ID, run.StageStateRunning, run.StageStateSuperseded, token, nil)
			return err
		}},
	}
	for _, a := range attempts {
		var ite run.InvalidTransitionError
		if err := a.call(); !errors.As(err, &ite) {
			t.Errorf("%s(implement running → superseded) error = %v, want InvalidTransitionError", a.name, err)
		}
	}
	assertStageUnchanged(t, repo, s.ID, run.StageStateRunning, token)
}

// terminalRecorder records every StageTerminalObserver / TerminalRunObserver
// call (#4127). Its slices are appended ONLY by the observers, so with the
// notify call sites removed from postgres.go they stay empty.
type terminalRecorder struct {
	mu     sync.Mutex
	stages []run.StageState
	runs   []run.State
}

func (rec *terminalRecorder) stage(_ context.Context, s *run.Stage) {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	rec.stages = append(rec.stages, s.State)
}

func (rec *terminalRecorder) run(_ context.Context, r *run.Run) {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	rec.runs = append(rec.runs, r.State)
}

func (rec *terminalRecorder) snapshot() ([]run.StageState, []run.State) {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	return append([]run.StageState(nil), rec.stages...), append([]run.State(nil), rec.runs...)
}

func installRecorder(t *testing.T, repo run.Repository) *terminalRecorder {
	t.Helper()
	so, ok := repo.(run.StageTerminalObservable)
	if !ok {
		t.Fatalf("postgres repo %T does not implement run.StageTerminalObservable", repo)
	}
	ro, ok := repo.(run.TerminalRunObservable)
	if !ok {
		t.Fatalf("postgres repo %T does not implement run.TerminalRunObservable", repo)
	}
	rec := &terminalRecorder{}
	so.SetStageTerminalObserver(rec.stage)
	ro.SetRunTerminalObserver(rec.run)
	return rec
}

// TestPostgres_StageTerminalObserver_FiresOnTerminalOnly pins the #4127 hook:
// non-terminal stage moves fire nothing, the running → failed commit fires
// exactly once with the committed state, a nil observer stops the calls, and
// a stranded merge-supersede fires once with superseded.
func TestPostgres_StageTerminalObserver_FiresOnTerminalOnly(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()
	rec := installRecorder(t, repo)

	r := makeRun(t, repo)
	s := makeStage(t, repo, r.ID, 0)
	for _, to := range []run.StageState{run.StageStateDispatched, run.StageStateRunning} {
		if _, err := repo.TransitionStage(ctx, s.ID, to, nil); err != nil {
			t.Fatalf("→%s: %v", to, err)
		}
	}
	if stages, _ := rec.snapshot(); len(stages) != 0 {
		t.Fatalf("observer calls after non-terminal moves = %v, want none", stages)
	}
	cat, reason := run.FailureA, "boom"
	if _, err := repo.TransitionStage(ctx, s.ID, run.StageStateFailed, &run.StageCompletion{FailureCategory: &cat, FailureReason: &reason}); err != nil {
		t.Fatalf("→failed: %v", err)
	}
	if stages, _ := rec.snapshot(); len(stages) != 1 || stages[0] != run.StageStateFailed {
		t.Fatalf("observer calls after running → failed = %v, want exactly [failed]", stages)
	}

	// A refused transition (CAS mismatch) commits nothing and fires nothing.
	if _, err := repo.(run.StageCASTransitioner).TransitionStageFrom(ctx, s.ID, run.StageStateRunning, run.StageStateSucceeded, nil); err == nil {
		t.Fatal("TransitionStageFrom(running → succeeded) on a failed stage succeeded, want a state-changed refusal")
	}
	if stages, _ := rec.snapshot(); len(stages) != 1 {
		t.Fatalf("observer calls after a refused CAS = %v, want still exactly one", stages)
	}

	// Stranded merge-supersede fires once with superseded.
	st, token, updatedAt := seedRunningTypedStage(t, repo, run.StageTypeImplement)
	if _, err := strandedSuperseder(t, repo).SupersedeStrandedStageOnMerge(ctx, st.ID, run.StageStateRunning, token, updatedAt); err != nil {
		t.Fatalf("SupersedeStrandedStageOnMerge: %v", err)
	}
	if stages, _ := rec.snapshot(); len(stages) != 2 || stages[1] != run.StageStateSuperseded {
		t.Fatalf("observer calls after a stranded supersede = %v, want [failed superseded]", stages)
	}

	// Clearing the observer stops the calls.
	repo.(run.StageTerminalObservable).SetStageTerminalObserver(nil)
	s2 := makeStage(t, repo, makeRun(t, repo).ID, 0)
	for _, to := range []run.StageState{run.StageStateDispatched, run.StageStateRunning, run.StageStateSucceeded} {
		if _, err := repo.TransitionStage(ctx, s2.ID, to, nil); err != nil {
			t.Fatalf("→%s: %v", to, err)
		}
	}
	if stages, _ := rec.snapshot(); len(stages) != 2 {
		t.Fatalf("observer calls after SetStageTerminalObserver(nil) = %v, want no new call", stages)
	}
}

// TestPostgres_TerminalRunObserver_FiresOnTerminalOnly pins the run-level
// sibling (#4127): pending → running fires nothing, running → cancelled fires
// exactly once with cancelled, RetryRun (failed → running) fires nothing, and
// a nil observer stops the calls.
func TestPostgres_TerminalRunObserver_FiresOnTerminalOnly(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()
	rec := installRecorder(t, repo)

	r := makeRun(t, repo)
	if _, err := repo.TransitionRun(ctx, r.ID, run.StateRunning); err != nil {
		t.Fatalf("→running: %v", err)
	}
	if _, runs := rec.snapshot(); len(runs) != 0 {
		t.Fatalf("observer calls after pending → running = %v, want none", runs)
	}
	if _, err := repo.TransitionRun(ctx, r.ID, run.StateCancelled); err != nil {
		t.Fatalf("→cancelled: %v", err)
	}
	if _, runs := rec.snapshot(); len(runs) != 1 || runs[0] != run.StateCancelled {
		t.Fatalf("observer calls after running → cancelled = %v, want exactly [cancelled]", runs)
	}

	r2 := makeRun(t, repo)
	for _, to := range []run.State{run.StateRunning, run.StateFailed} {
		if _, err := repo.TransitionRun(ctx, r2.ID, to); err != nil {
			t.Fatalf("→%s: %v", to, err)
		}
	}
	if _, err := repo.RetryRun(ctx, r2.ID, run.StateRunning); err != nil {
		t.Fatalf("RetryRun: %v", err)
	}
	if _, runs := rec.snapshot(); len(runs) != 2 || runs[1] != run.StateFailed {
		t.Fatalf("observer calls after running → failed → (retry) running = %v, want [cancelled failed]", runs)
	}

	repo.(run.TerminalRunObservable).SetRunTerminalObserver(nil)
	if _, err := repo.TransitionRun(ctx, r2.ID, run.StateSucceeded); err != nil {
		t.Fatalf("→succeeded: %v", err)
	}
	if _, runs := rec.snapshot(); len(runs) != 2 {
		t.Fatalf("observer calls after SetRunTerminalObserver(nil) = %v, want no new call", runs)
	}
}

// TestPostgres_TerminalRunObserver_AddedObserversFire pins the added-observer
// fan-out (#5935): the Set slot (scopeamendment's lapse hook) fires FIRST,
// then each added observer in order, once per terminal transition; a
// non-terminal transition fires none; Set(nil) clears only the Set slot.
func TestPostgres_TerminalRunObserver_AddedObserversFire(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()

	var (
		mu    sync.Mutex
		calls []string
	)
	record := func(name string) run.TerminalRunObserver {
		return func(_ context.Context, r *run.Run) {
			mu.Lock()
			defer mu.Unlock()
			calls = append(calls, name+":"+string(r.State))
		}
	}
	snapshot := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), calls...)
	}

	adder, ok := repo.(run.TerminalRunObserverAdder)
	if !ok {
		t.Fatalf("postgres repo %T lacks run.TerminalRunObserverAdder", repo)
	}
	// Add BEFORE Set: the firing order is Set-first by construction, not by
	// installation order.
	adder.AddRunTerminalObserver(record("added1"))
	repo.(run.TerminalRunObservable).SetRunTerminalObserver(record("set"))
	adder.AddRunTerminalObserver(record("added2"))
	adder.AddRunTerminalObserver(nil) // ignored

	r := makeRun(t, repo)
	if _, err := repo.TransitionRun(ctx, r.ID, run.StateRunning); err != nil {
		t.Fatalf("→running: %v", err)
	}
	if got := snapshot(); len(got) != 0 {
		t.Fatalf("observer calls after pending → running = %v, want none", got)
	}
	if _, err := repo.TransitionRun(ctx, r.ID, run.StateCancelled); err != nil {
		t.Fatalf("→cancelled: %v", err)
	}
	want := []string{"set:cancelled", "added1:cancelled", "added2:cancelled"}
	if got := snapshot(); !slices.Equal(got, want) {
		t.Fatalf("observer calls after running → cancelled = %v, want %v (Set first, then added in order)", got, want)
	}

	repo.(run.TerminalRunObservable).SetRunTerminalObserver(nil)
	r2 := makeRun(t, repo)
	for _, to := range []run.State{run.StateRunning, run.StateFailed} {
		if _, err := repo.TransitionRun(ctx, r2.ID, to); err != nil {
			t.Fatalf("→%s: %v", to, err)
		}
	}
	want = append(want, "added1:failed", "added2:failed")
	if got := snapshot(); !slices.Equal(got, want) {
		t.Fatalf("observer calls after Set(nil) and running → failed = %v, want %v (added observers keep firing)", got, want)
	}
}

// TestCreateRun_AutoDispatchRoundTrip pins the ADR-104 Q3 host-dispatcher mark
// (migration 0116, E88.2 / #4526) through every Run-returning read path the
// dispatcher and the run read rely on: CreateRun's RETURNING, GetRun,
// TransitionRun (an Update* query) and ListRuns. A Run-returning query that
// missed the column in its SELECT list fails here as a pgx column-count error;
// a dropped mapping in rowToRun reads false for the marked row.
func TestCreateRun_AutoDispatchRoundTrip(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()

	const repoSlug = "kuhlman-labs/fishhawk-auto-dispatch"
	created := make(map[uuid.UUID]bool, 2)
	for _, marked := range []bool{true, false} {
		t.Run(fmt.Sprintf("auto_dispatch=%v", marked), func(t *testing.T) {
			r, err := repo.CreateRun(ctx, run.CreateRunParams{
				Repo:          repoSlug,
				WorkflowID:    "feature_change",
				WorkflowSHA:   "deadbeef",
				TriggerSource: run.TriggerCLI,
				RunnerKind:    run.RunnerKindLocal,
				AutoDispatch:  marked,
			})
			if err != nil {
				t.Fatalf("create run: %v", err)
			}
			if r.AutoDispatch != marked {
				t.Errorf("CreateRun AutoDispatch = %v, want %v", r.AutoDispatch, marked)
			}
			got, err := repo.GetRun(ctx, r.ID)
			if err != nil {
				t.Fatalf("get run: %v", err)
			}
			if got.AutoDispatch != marked {
				t.Errorf("GetRun AutoDispatch = %v, want %v", got.AutoDispatch, marked)
			}
			moved, err := repo.TransitionRun(ctx, r.ID, run.StateRunning)
			if err != nil {
				t.Fatalf("transition run: %v", err)
			}
			if moved.AutoDispatch != marked {
				t.Errorf("TransitionRun AutoDispatch = %v, want %v", moved.AutoDispatch, marked)
			}
			created[r.ID] = marked
		})
	}

	list, err := repo.ListRuns(ctx, run.ListRunsFilter{Repo: repoSlug, Limit: 100})
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}
	seen := 0
	for _, r := range list {
		want, ok := created[r.ID]
		if !ok {
			continue
		}
		seen++
		if r.AutoDispatch != want {
			t.Errorf("ListRuns run %s AutoDispatch = %v, want %v", r.ID, r.AutoDispatch, want)
		}
	}
	if seen != len(created) {
		t.Errorf("ListRuns returned %d of the %d created runs", seen, len(created))
	}
}

// ---- Transaction reads for the all-stop watch audience (#6185) ----

func seedAccount(t *testing.T, pool *pgxpool.Pool) uuid.UUID {
	t.Helper()
	id := uuid.New()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO accounts (id, account_key) VALUES ($1, $2)`, id, "acct-"+id.String()[:8]); err != nil {
		t.Fatalf("insert account: %v", err)
	}
	return id
}

// seedRuns inserts n runs of repo in state for account (NULL when nil),
// created_at spaced one second apart from base.
func seedRuns(t *testing.T, pool *pgxpool.Pool, repo string, state run.State, acct *uuid.UUID, n int, base time.Time) []uuid.UUID {
	t.Helper()
	ids := make([]uuid.UUID, n)
	for i := range ids {
		ids[i] = uuid.New()
		if _, err := pool.Exec(context.Background(), `INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind, account_id, created_at)
			VALUES ($1, $2, 'feature_change', 'sha', 'cli', $3, 'local', $4, $5)`,
			ids[i], repo, string(state), acct, base.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatalf("seed run: %v", err)
		}
	}
	return ids
}

func idSet(ids []uuid.UUID) map[uuid.UUID]bool {
	out := map[uuid.UUID]bool{}
	for _, id := range ids {
		out[id] = true
	}
	return out
}

func TestPostgres_ListRunsTx_SameAsListRuns(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()
	base := time.Now().UTC().Add(-time.Hour)
	seedRuns(t, pool, "tx/same", run.StateRunning, nil, 7, base)
	seedRuns(t, pool, "tx/same", run.StateSucceeded, nil, 5, base.Add(time.Minute))

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, f := range []run.ListRunsFilter{
		{Repo: "tx/same", Limit: 100},
		{Repo: "tx/same", NonTerminal: true, Limit: 3},
		{Repo: "tx/same", NonTerminal: true, Limit: 3, Offset: 3},
		{Repo: "tx/same", State: string(run.StateSucceeded), Limit: 2, Offset: 1},
	} {
		want, err := repo.ListRuns(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		got, err := run.ListRunsTx(ctx, tx, f)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != len(want) {
			t.Fatalf("filter %+v: ListRunsTx returned %d runs, ListRuns %d", f, len(got), len(want))
		}
		for i := range got {
			if got[i].ID != want[i].ID {
				t.Fatalf("filter %+v: row %d = %s, ListRuns %s (same order required)", f, i, got[i].ID, want[i].ID)
			}
		}
	}
	// The same Limit/Offset validation.
	for _, f := range []run.ListRunsFilter{{Repo: "tx/same"}, {Repo: "tx/same", Limit: 1, Offset: -1}} {
		if _, err := run.ListRunsTx(ctx, tx, f); err == nil {
			t.Errorf("ListRunsTx(%+v) = nil error, want the ListRuns validation error", f)
		}
	}
	if _, err := run.ListRunsTx(ctx, nil, run.ListRunsFilter{Limit: 1}); err == nil {
		t.Error("ListRunsTx(nil tx) = nil error, want refused")
	}
	// It reads ON the transaction: a run inserted inside tx is visible to
	// ListRunsTx and not to the pool read.
	inTx := uuid.New()
	if _, err := tx.Exec(ctx, `INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind)
		VALUES ($1, 'tx/same', 'feature_change', 'sha', 'cli', 'pending', 'local')`, inTx); err != nil {
		t.Fatal(err)
	}
	got, err := run.ListRunsTx(ctx, tx, run.ListRunsFilter{Repo: "tx/same", NonTerminal: true, Limit: 100})
	if err != nil || !idSet(runIDs(got))[inTx] {
		t.Fatalf("ListRunsTx did not see the run inserted on its own transaction (%v)", err)
	}
	pooled, err := repo.ListRuns(ctx, run.ListRunsFilter{Repo: "tx/same", NonTerminal: true, Limit: 100})
	if err != nil || idSet(runIDs(pooled))[inTx] {
		t.Fatalf("pool ListRuns saw an uncommitted run (%v)", err)
	}
}

func TestPostgres_ListNonTerminalRunIDsTx_ScopeAndStates(t *testing.T) {
	pool := pgtest.NewPool(t)
	ctx := context.Background()
	const repoName = "scope/repo"
	a, b := seedAccount(t, pool), seedAccount(t, pool)
	base := time.Now().UTC().Add(-time.Hour)
	// 230 untenanted live runs: more than any page, and no LIMIT applies.
	nullLive := seedRuns(t, pool, repoName, run.StatePending, nil, 230, base)
	aLive := seedRuns(t, pool, repoName, run.StateRunning, &a, 3, base.Add(10*time.Minute))
	bLive := seedRuns(t, pool, repoName, run.StateRunning, &b, 2, base.Add(20*time.Minute))
	seedRuns(t, pool, repoName, run.StateSucceeded, &a, 4, base.Add(30*time.Minute))
	seedRuns(t, pool, repoName, run.StateCancelled, nil, 4, base.Add(40*time.Minute))
	seedRuns(t, pool, "other/repo", run.StatePending, &a, 2, base)

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	union := func(sets ...[]uuid.UUID) map[uuid.UUID]bool {
		out := map[uuid.UUID]bool{}
		for _, s := range sets {
			for _, id := range s {
				out[id] = true
			}
		}
		return out
	}
	for _, c := range []struct {
		name string
		acct string
		want map[uuid.UUID]bool
	}{
		{"every account", "", union(nullLive, aLive, bLive)},
		{"account A", a.String(), union(nullLive, aLive)},
		{"account B", b.String(), union(nullLive, bLive)},
	} {
		got, err := run.ListNonTerminalRunIDsTx(ctx, tx, repoName, c.acct)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if len(got) != len(c.want) || len(idSet(got)) != len(got) {
			t.Fatalf("%s: %d ids (%d distinct), want %d", c.name, len(got), len(idSet(got)), len(c.want))
		}
		for _, id := range got {
			if !c.want[id] {
				t.Fatalf("%s: unexpected run %s", c.name, id)
			}
		}
	}
	// Order: created_at DESC, so the newest live run (B's last) is first.
	got, err := run.ListNonTerminalRunIDsTx(ctx, tx, repoName, "")
	if err != nil || got[0] != bLive[len(bLive)-1] || got[len(got)-1] != nullLive[0] {
		t.Fatalf("order: first %v last %v (%v); want newest B run first, oldest NULL run last", got[0], got[len(got)-1], err)
	}
	// Fail closed on a malformed scope instead of widening to every account.
	if ids, err := run.ListNonTerminalRunIDsTx(ctx, tx, repoName, "not-a-uuid"); err == nil {
		t.Fatalf("malformed account id = (%d ids, nil), want an error", len(ids))
	}
	if _, err := run.ListNonTerminalRunIDsTx(ctx, tx, "", ""); err == nil {
		t.Fatal("empty repo = nil error, want refused")
	}
	if _, err := run.ListNonTerminalRunIDsTx(ctx, nil, repoName, ""); err == nil {
		t.Fatal("nil tx = nil error, want refused")
	}
}

// TestNonTerminalLiteralTracksIsTerminal pins the decision-point statement's
// state literal set (and ListRunsTx's NonTerminal filter) to
// State.IsTerminal over EVERY State constant declared in run.go, so a new
// State that is not added to the SQL literal goes RED here.
func TestNonTerminalLiteralTracksIsTerminal(t *testing.T) {
	states := declaredRunStates(t)
	if len(states) < 5 {
		t.Fatalf("parsed %d State constants from run.go (%v), want at least 5", len(states), states)
	}
	pool := pgtest.NewPool(t)
	ctx := context.Background()
	const repoName = "literal/repo"
	want := map[uuid.UUID]run.State{}
	all := map[uuid.UUID]run.State{}
	for _, st := range states {
		id := seedRuns(t, pool, repoName, st, nil, 1, time.Now().UTC())[0]
		all[id] = st
		if !st.IsTerminal() {
			want[id] = st
		}
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	ids, err := run.ListNonTerminalRunIDsTx(ctx, tx, repoName, "")
	if err != nil {
		t.Fatal(err)
	}
	paged, err := run.ListRunsTx(ctx, tx, run.ListRunsFilter{Repo: repoName, NonTerminal: true, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string]map[uuid.UUID]bool{"ListNonTerminalRunIDsTx": idSet(ids), "ListRunsTx NonTerminal": idSet(runIDs(paged))} {
		for id, st := range all {
			_, isOpen := want[id]
			if got[id] != isOpen {
				t.Errorf("%s: state %q returned=%v, want %v (State.IsTerminal=%v); update the state literal in run/postgres.go nonTerminalRunIDsSQL and queries.sql ListRuns non_terminal", name, st, got[id], isOpen, st.IsTerminal())
			}
		}
	}
}

// TestPostgres_ListRuns_OldestFirst (#6518): OldestFirst reverses the order
// before the LIMIT, so a cut keeps the oldest rows, breaks created_at ties by
// id, and applies the same filter arms; the zero value keeps newest first.
func TestPostgres_ListRuns_OldestFirst(t *testing.T) {
	t.Parallel()
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := context.Background()

	var oldest []uuid.UUID
	for i := range 4 {
		r, err := repo.CreateRun(ctx, run.CreateRunParams{Repo: "order/one", WorkflowID: "w", WorkflowSHA: "sha", TriggerSource: run.TriggerCLI})
		checkRunDB(t, err)
		// Runs 2 and 3 share a created_at.
		_, err = pool.Exec(ctx, `UPDATE runs SET created_at = '2026-01-01T00:00:00Z'::timestamptz + make_interval(hours => $1) WHERE id = $2`, min(i, 2), r.ID)
		checkRunDB(t, err)
		oldest = append(oldest, r.ID)
	}
	if oldest[2].String() > oldest[3].String() {
		oldest[2], oldest[3] = oldest[3], oldest[2]
	}
	older, err := repo.CreateRun(ctx, run.CreateRunParams{Repo: "order/two", WorkflowID: "w", WorkflowSHA: "sha", TriggerSource: run.TriggerCLI})
	checkRunDB(t, err)
	_, err = pool.Exec(ctx, `UPDATE runs SET created_at = '2025-01-01T00:00:00Z' WHERE id = $1`, older.ID)
	checkRunDB(t, err)

	newest := slices.Clone(oldest)
	slices.Reverse(newest)
	for _, tc := range []struct {
		name string
		f    run.ListRunsFilter
		want []uuid.UUID
	}{
		{"oldest first, cut", run.ListRunsFilter{Repo: "order/one", State: "pending", OldestFirst: true, Limit: 3}, oldest[:3]},
		{"oldest first, offset", run.ListRunsFilter{Repo: "order/one", OldestFirst: true, Limit: 3, Offset: 3}, oldest[3:]},
		{"oldest first, filtered out", run.ListRunsFilter{Repo: "order/one", State: "failed", OldestFirst: true, Limit: 3}, nil},
		{"default, cut", run.ListRunsFilter{Repo: "order/one", Limit: 3}, newest[:3]},
	} {
		got, err := repo.ListRuns(ctx, tc.f)
		checkRunDB(t, err)
		if ids := runIDs(got); !slices.Equal(ids, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, ids, tc.want)
		}
	}
}

// declaredRunStates parses run.go for every constant of type State.
func declaredRunStates(t *testing.T) []run.State {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "run.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []run.State
	for _, d := range f.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs := spec.(*ast.ValueSpec)
			if id, ok := vs.Type.(*ast.Ident); !ok || id.Name != "State" {
				continue
			}
			for _, v := range vs.Values {
				if lit, ok := v.(*ast.BasicLit); ok && lit.Kind == token.STRING {
					out = append(out, run.State(strings.Trim(lit.Value, `"`)))
				}
			}
		}
	}
	return out
}

func runAttempt(t *testing.T, pool *pgxpool.Pool, effect func(context.Context, pgx.Tx) error) error {
	t.Helper()
	return pglock.WithTxAttempt(t.Context(), pool, pglock.BudgetFor(pool),
		pglock.Options{Name: t.Name(), FnTimeout: 3 * time.Second},
		func(context.Context, pgx.Tx) (bool, error) { return true, nil }, effect)
}

func checkRunDB(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestRunOperationsTx(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := run.NewPostgresRepository(pool)
	ctx := t.Context()
	opener, ok := repo.(interface {
		BeginRunCreation(context.Context) (pgx.Tx, error)
	})
	if !ok {
		t.Fatalf("%T lacks BeginRunCreation", repo)
	}
	abort := errors.New("abort run creation")
	from := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	to := from.Add(time.Hour)
	params := func(repo, key string) run.CreateRunParams {
		return run.CreateRunParams{Repo: repo, WorkflowID: "change", WorkflowSHA: "abc", TriggerSource: run.TriggerCLI, IdempotencyKey: &key}
	}
	t.Run("repository pool", func(t *testing.T) {
		for _, commit := range []bool{false, true} {
			tx, err := opener.BeginRunCreation(ctx)
			checkRunDB(t, err)
			defer func() { _ = tx.Rollback(ctx) }()
			checkRunDB(t, postgres.SetTenant(ctx, tx, ""))
			row, err := run.CreateRunTx(ctx, tx, params("acme/pool", "key"))
			checkRunDB(t, err)
			if commit {
				checkRunDB(t, tx.Commit(ctx))
			} else {
				checkRunDB(t, tx.Rollback(ctx))
			}
			got, err := repo.GetRun(ctx, row.ID)
			if commit && (err != nil || got.ID != row.ID) || !commit && !errors.Is(err, run.ErrNotFound) {
				t.Fatalf("commit=%t: pool read %v, %v", commit, got, err)
			}
		}
	})
	for _, name := range []string{"commit", "abort", "defaults", "gate-fields", "parent-list", "key-miss", "id-miss", "stage-miss"} {
		t.Run(name, func(t *testing.T) {
			p := params("acme/"+name, "Key")
			p.WorkflowSpec = []byte("version: 2\n# keep bytes\n")
			p.IssueContext = &run.IssueContext{Title: "sample", Labels: []string{"urgent"}}
			p.RequiredChecksSnapshot = &run.RequiredChecksSnapshot{Contexts: []string{"check"}}
			p.RequiresCharter = new(false)
			p.RetryAttempt = 2
			if name == "defaults" {
				p.MaxRetriesSnapshot = -1
			}
			var child *run.Run
			var stages []*run.Stage
			err := runAttempt(t, pool, func(ctx context.Context, tx pgx.Tx) error {
				parent, err := run.CreateRunTx(ctx, tx, p)
				checkRunDB(t, err)
				if parent.ID == uuid.Nil || parent.State != run.StatePending || parent.MaxRetriesSnapshot != 1 || parent.RunnerKind != run.RunnerKindGitHubActions || parent.ParentRunID != nil || parent.InstallationRef != nil {
					t.Fatalf("unexpected defaults: %+v", parent)
				}
				cp := run.ChildParamsFrom(parent)
				cp.RetryAttempt = parent.RetryAttempt
				cp.IdempotencyKey = new("child")
				child, err = run.CreateRunTx(ctx, tx, cp)
				checkRunDB(t, err)
				if child.ID == parent.ID || child.RetryAttempt != 2 || child.ParentRunID == nil || *child.ParentRunID != parent.ID ||
					!reflect.DeepEqual(child.WorkflowSpec, p.WorkflowSpec) || !reflect.DeepEqual(child.RequiredChecksSnapshot, p.RequiredChecksSnapshot) ||
					!reflect.DeepEqual(child.IssueContext, p.IssueContext) || child.RequiresCharter == nil || *child.RequiresCharter {
					t.Fatalf("child inheritance: %+v", child)
				}
				gotParent, err := run.GetRunTx(ctx, tx, *child.ParentRunID)
				checkRunDB(t, err)
				if !reflect.DeepEqual(parent, gotParent) {
					t.Fatal("expected uncommitted parent")
				}
				_, err = tx.Exec(ctx, "UPDATE runs SET cost_usd_total=7, created_at=$2 WHERE id=$1", child.ID, from)
				checkRunDB(t, err)
				child, err = run.GetRunTx(ctx, tx, child.ID)
				checkRunDB(t, err)
				byKey, err := run.GetRunByIdempotencyKeyTx(ctx, tx, p.Repo, "child")
				checkRunDB(t, err)
				if name == "parent-list" {
					// Same repo and workflow, different parent.
					_, err = run.CreateRunTx(ctx, tx, run.ChildParamsFrom(child))
					checkRunDB(t, err)
				}
				children, err := run.ListRunsTx(ctx, tx, run.ListRunsFilter{ParentRunID: &parent.ID, Limit: 5})
				checkRunDB(t, err)
				cost, err := run.SumWorkflowCostInRangeTx(ctx, tx, p.Repo, p.WorkflowID, from, to)
				checkRunDB(t, err)
				if cost != 7 || child.CostUSDTotal != 7 || !reflect.DeepEqual(child, byKey) || !reflect.DeepEqual(children, []*run.Run{child}) {
					t.Fatalf("uncommitted reads: child=%v key=%v children=%v cost=%v", child, byKey, children, cost)
				}
				gate := &run.Gate{Kind: run.GateKindApproval, Approvers: &run.GateApprovers{AnyOf: []string{"maintainer"}}}
				if name == "gate-fields" {
					gate.Approvers = &run.GateApprovers{AllOf: []string{"admin", "owner"}}
				}
				sp := run.CreateStageParams{RunID: child.ID, Sequence: 2, Type: run.StageTypeImplement,
					ExecutorKind: run.ExecutorAgent, ExecutorRef: "agent", Gate: gate, GateSLA: new("4_business_hours"), RequiresApproval: true}
				second, err := run.CreateStageTx(ctx, tx, sp)
				checkRunDB(t, err)
				first, err := run.CreateStageTx(ctx, tx, run.CreateStageParams{RunID: child.ID, Sequence: 1, Type: run.StageTypePlan, ExecutorKind: run.ExecutorAgent})
				checkRunDB(t, err)
				got, err := run.GetStageTx(ctx, tx, second.ID)
				checkRunDB(t, err)
				stages, err = run.ListStagesForRunTx(ctx, tx, child.ID)
				checkRunDB(t, err)
				if first.ID == uuid.Nil || first.ID == second.ID || first.Gate != nil || first.State != run.StageStatePending ||
					!got.RequiresApproval || !reflect.DeepEqual(got.GateSLA, sp.GateSLA) || !reflect.DeepEqual(got.Gate, gate) ||
					!reflect.DeepEqual(got, second) || !reflect.DeepEqual(stages, []*run.Stage{first, second}) {
					t.Fatalf("gate or sequence mismatch: %+v stages=%v", got, stages)
				}
				switch name {
				case "abort":
					return abort
				case "key-miss":
					for _, pair := range [][2]string{{p.Repo, "key"}, {p.Repo, " Key"}, {p.Repo + "-other", "Key"}} {
						if _, err := run.GetRunByIdempotencyKeyTx(ctx, tx, pair[0], pair[1]); !errors.Is(err, run.ErrNotFound) {
							t.Fatalf("key miss %v: %v", pair, err)
						}
					}
				case "id-miss":
					if _, err := run.GetRunTx(ctx, tx, uuid.New()); !errors.Is(err, run.ErrNotFound) {
						t.Fatalf("run miss: %v", err)
					}
				case "stage-miss":
					if _, err := run.GetStageTx(ctx, tx, uuid.New()); !errors.Is(err, run.ErrNotFound) {
						t.Fatalf("stage miss: %v", err)
					}
				}
				return nil
			})
			if name == "abort" {
				if !errors.Is(err, abort) {
					t.Fatalf("abort: %v", err)
				}
				if _, err := repo.GetRun(ctx, child.ID); !errors.Is(err, run.ErrNotFound) {
					t.Fatalf("child survived abort: %v", err)
				}
				if _, err := repo.GetRun(ctx, *child.ParentRunID); !errors.Is(err, run.ErrNotFound) {
					t.Fatalf("parent survived abort: %v", err)
				}
				if _, err := repo.GetStage(ctx, stages[0].ID); !errors.Is(err, run.ErrNotFound) {
					t.Fatalf("stage survived abort: %v", err)
				}
				return
			}
			checkRunDB(t, err)
			persisted, err := repo.GetRun(ctx, child.ID)
			checkRunDB(t, err)
			keyed, err := repo.GetRunByIdempotencyKey(ctx, p.Repo, "child")
			checkRunDB(t, err)
			gotStages, err := repo.ListStagesForRun(ctx, child.ID)
			checkRunDB(t, err)
			total, err := repo.(costRepo).SumWorkflowCostInRange(ctx, p.Repo, p.WorkflowID, from, to)
			checkRunDB(t, err)
			if !reflect.DeepEqual(persisted, child) || !reflect.DeepEqual(keyed, child) || !reflect.DeepEqual(gotStages, stages) || total != 7 {
				t.Fatal("committed pool reads differ from transaction")
			}
		})
	}
	t.Run("cost-boundaries", func(t *testing.T) {
		checkRunDB(t, runAttempt(t, pool, func(ctx context.Context, tx pgx.Tx) error {
			for i, at := range []time.Time{from, from.Add(time.Minute), to, from.Add(-time.Second), from, from} {
				p := params("acme/cost", fmt.Sprint(i))
				if i == 4 {
					p.Repo = "acme/other"
				}
				if i == 5 {
					p.WorkflowID = "other"
				}
				row, err := run.CreateRunTx(ctx, tx, p)
				checkRunDB(t, err)
				_, err = tx.Exec(ctx, "UPDATE runs SET created_at=$2, cost_usd_total=$3 WHERE id=$1", row.ID, at, i+1)
				checkRunDB(t, err)
			}
			cost, err := run.SumWorkflowCostInRangeTx(ctx, tx, "acme/cost", "change", from, to)
			checkRunDB(t, err)
			if cost != 3 {
				t.Fatalf("half-open cost=%v, want 3", cost)
			}
			return nil
		}))
	})
	for _, name := range []string{"duplicate-key", "duplicate-retry"} {
		t.Run(name, func(t *testing.T) {
			retry := name == "duplicate-retry"
			want := "runs_idempotency_key_repo_idx"
			if retry {
				want = run.RetryChildOnceIndex
			}
			err := runAttempt(t, pool, func(ctx context.Context, tx pgx.Tx) error {
				p := params("acme/"+name, "same")
				p.RetryAttempt = 2
				parent, err := run.CreateRunTx(ctx, tx, p)
				checkRunDB(t, err)
				if retry {
					p = run.ChildParamsFrom(parent)
					p.RetryAttempt = parent.RetryAttempt + 1
					first, err := run.CreateRunTx(ctx, tx, p)
					checkRunDB(t, err)
					if first.RetryAttempt != 3 {
						t.Fatalf("CI attempt=%d", first.RetryAttempt)
					}
				}
				_, err = run.CreateRunTx(ctx, tx, p)
				return err
			})
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "23505" || pgErr.ConstraintName != want || run.IsRetryChildDuplicate(err) != retry {
				t.Fatalf("want %s, got %v", want, err)
			}
		})
	}
	accounts := []string{uuid.NewString(), uuid.NewString(), ""}
	var rows []*run.Run
	var ids []uuid.UUID
	for i, account := range accounts {
		row, err := repo.CreateRun(ctx, params("acme/tenant", fmt.Sprint(i)))
		checkRunDB(t, err)
		if account != "" {
			_, err = pool.Exec(ctx, "INSERT INTO accounts (id,account_key) VALUES ($1,$2)", account, "acct-"+account[:8])
			checkRunDB(t, err)
		}
		_, err = pool.Exec(ctx, "UPDATE runs SET account_id=NULLIF($2,'')::uuid,cost_usd_total=$3,created_at=$4 WHERE id=$1", row.ID, account, i+1, from)
		checkRunDB(t, err)
		rows = append(rows, row)
		ids = append(ids, makeStage(t, repo, row.ID, 1).ID)
	}
	for i, name := range []string{"tenant-a", "tenant-b", "accountless"} {
		t.Run(name, func(t *testing.T) {
			err := runAttempt(t, pool, func(ctx context.Context, tx pgx.Tx) error {
				// Roll back the probe role and its grants with the transaction.
				role := "run_probe_" + strings.ReplaceAll(uuid.NewString(), "-", "")
				for _, stmt := range []string{
					"CREATE ROLE " + role + " NOSUPERUSER NOBYPASSRLS",
					"GRANT " + role + " TO CURRENT_USER",
					"GRANT USAGE ON SCHEMA public TO " + role,
					"GRANT SELECT ON ALL TABLES IN SCHEMA public TO " + role,
					"SET LOCAL ROLE " + role,
				} {
					_, err := tx.Exec(ctx, stmt)
					checkRunDB(t, err)
				}
				var restricted bool
				checkRunDB(t, tx.QueryRow(ctx, "SELECT NOT rolsuper AND NOT rolbypassrls FROM pg_roles WHERE rolname=current_user").Scan(&restricted))
				if !restricted {
					t.Fatal("test role bypasses RLS")
				}
				checkRunDB(t, postgres.SetTenant(ctx, tx, accounts[i]))
				visible, err := run.ListRunsTx(ctx, tx, run.ListRunsFilter{Repo: "acme/tenant", Limit: 10})
				checkRunDB(t, err)
				cost, err := run.SumWorkflowCostInRangeTx(ctx, tx, "acme/tenant", "change", from, to)
				checkRunDB(t, err)
				var sum float64
				var count int
				for j, row := range rows {
					byID, e1 := run.GetRunTx(ctx, tx, row.ID)
					byKey, e2 := run.GetRunByIdempotencyKeyTx(ctx, tx, row.Repo, *row.IdempotencyKey)
					stage, e3 := run.GetStageTx(ctx, tx, ids[j])
					list, e4 := run.ListStagesForRunTx(ctx, tx, row.ID)
					checkRunDB(t, e4)
					listed := slices.ContainsFunc(visible, func(r *run.Run) bool { return r.ID == row.ID })
					if j == i || accounts[j] == "" {
						if e1 != nil || e2 != nil || e3 != nil || byID.ID != row.ID || byID.AccountID != accounts[j] || byKey.ID != row.ID || stage.ID != ids[j] || len(list) != 1 || list[0].ID != ids[j] || !listed {
							t.Fatalf("invisible allowed row %d: %v %v %v", j, e1, e2, e3)
						}
						sum += float64(j + 1)
						count++
					} else if !errors.Is(e1, run.ErrNotFound) || !errors.Is(e2, run.ErrNotFound) || !errors.Is(e3, run.ErrNotFound) || len(list) != 0 || listed {
						t.Fatalf("cross-tenant row %d: %v %v %v", j, e1, e2, e3)
					}
				}
				if sum != cost || len(visible) != count {
					t.Fatalf("tenant cost/count=%v/%d want %v/%d", cost, len(visible), sum, count)
				}
				return abort
			})
			if !errors.Is(err, abort) {
				t.Fatalf("probe failed: %v", err)
			}
		})
	}
}

func TestPostgres_WorkflowIDsForRuns(t *testing.T) {
	repo := run.NewPostgresRepository(pgtest.NewPool(t))
	reader, ok := repo.(interface {
		WorkflowIDsForRuns(context.Context, []uuid.UUID) (map[uuid.UUID]string, error)
	})
	if !ok {
		t.Fatal("postgres run store lacks WorkflowIDsForRuns")
	}
	a := makeRun(t, repo)
	b, err := repo.CreateRun(t.Context(), run.CreateRunParams{Repo: a.Repo, WorkflowID: "other", WorkflowSHA: "deadbeef", TriggerSource: run.TriggerCLI})
	if err != nil {
		t.Fatal(err)
	}
	makeRun(t, repo)
	ids := []uuid.UUID{b.ID, a.ID, a.ID, uuid.New()}
	got, err := reader.WorkflowIDsForRuns(t.Context(), ids)
	want := map[uuid.UUID]string{a.ID: "feature_change", b.ID: "other"}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("lookup = %v, %v, want %v", got, err, want)
	}
	if got, err := reader.WorkflowIDsForRuns(t.Context(), nil); err != nil || len(got) != 0 {
		t.Fatalf("empty = %v, %v", got, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got, err := reader.WorkflowIDsForRuns(ctx, ids); !errors.Is(err, context.Canceled) || got != nil {
		t.Fatalf("cancelled = %v, %v", got, err)
	}
}
