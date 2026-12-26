package run

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pglock"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

func recoveryOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func recoveryAttempt(ctx context.Context, pool *pgxpool.Pool, effect func(context.Context, pgx.Tx) error) error {
	return pglock.WithTxAttempt(ctx, pool, pglock.BudgetFor(pool), pglock.Options{Name: "recovery", FnTimeout: 3 * time.Second},
		func(context.Context, pgx.Tx) (bool, error) { return true, nil }, effect)
}

func TestRunTxRequiresTransaction(t *testing.T) {
	ctx := t.Context()
	id := uuid.New()
	target := RecoveryTarget{RunID: id, ImplementID: uuid.New(), Lineage: []RecoveryIdentity{{ID: id, Repo: "acme/app"}}}
	calls := map[string]func(pgx.Tx) error{
		"CreateRunTx": func(tx pgx.Tx) error {
			_, err := CreateRunTx(ctx, tx, CreateRunParams{Repo: "acme/app", WorkflowID: "fix", WorkflowSHA: "abc", TriggerSource: TriggerCLI})
			return err
		},
		"GetRunTx":                 func(tx pgx.Tx) error { _, err := GetRunTx(ctx, tx, id); return err },
		"GetRunByIdempotencyKeyTx": func(tx pgx.Tx) error { _, err := GetRunByIdempotencyKeyTx(ctx, tx, "acme/app", "k"); return err },
		"CreateStageTx": func(tx pgx.Tx) error {
			_, err := CreateStageTx(ctx, tx, CreateStageParams{RunID: id, Type: StageTypePlan, Sequence: 1, ExecutorKind: ExecutorAgent})
			return err
		},
		"GetStageTx":         func(tx pgx.Tx) error { _, err := GetStageTx(ctx, tx, id); return err },
		"ListStagesForRunTx": func(tx pgx.Tx) error { _, err := ListStagesForRunTx(ctx, tx, id); return err },
		"ListRunsTx":         func(tx pgx.Tx) error { _, err := ListRunsTx(ctx, tx, ListRunsFilter{Limit: 1}); return err },
		"SumWorkflowCostInRangeTx": func(tx pgx.Tx) error {
			_, err := SumWorkflowCostInRangeTx(ctx, tx, "acme/app", "fix", time.Unix(0, 0), time.Unix(60, 0))
			return err
		},
		"LockRecoveryTx": func(tx pgx.Tx) error { _, err := LockRecoveryTx(ctx, tx, target); return err },
		"RedriveChildTx": func(tx pgx.Tx) error { _, err := RedriveChildTx(ctx, tx, target); return err },
	}
	if err := requireRunTx(nil, "probe"); err == nil || err.Error() != "probe: a transaction is required" {
		t.Fatalf("nil transaction validation = %v", err)
	}
	pool := pgtest.NewPool(t)
	closed, err := pool.Begin(ctx)
	recoveryOK(t, err)
	recoveryOK(t, closed.Rollback(ctx))
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			if err := call(nil); err == nil || !strings.HasSuffix(err.Error(), ": a transaction is required") {
				t.Fatalf("nil tx: %v", err)
			}
			if err := call(closed); !errors.Is(err, pgx.ErrTxClosed) {
				t.Fatalf("closed tx: %v", err)
			}
		})
	}
}

// Stage IDs descend in sequence order. The child sorts after its parent.
// Each fixture owns a fresh database, so the same IDs work in every case.
type recoveryFixture struct {
	pool                                     *pgxpool.Pool
	target                                   RecoveryTarget
	child, parent, first, later, plan, other uuid.UUID
}

func (f recoveryFixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	tag, err := f.pool.Exec(t.Context(), query, args...)
	recoveryOK(t, err)
	if tag.RowsAffected() == 0 {
		t.Fatalf("fixture changed no rows: %s", query)
	}
}

func newRecoveryFixture(t *testing.T) recoveryFixture {
	t.Helper()
	f := recoveryFixture{pool: pgtest.NewPool(t), child: uuid.UUID{9}, parent: uuid.UUID{8}, first: uuid.UUID{3}, later: uuid.UUID{1}, plan: uuid.UUID{2}, other: uuid.UUID{7}}
	f.exec(t, `INSERT INTO runs(id,repo,workflow_id,workflow_sha,trigger_source)
 VALUES ($1,'acme/app','fix','abc','cli'),($2,'acme/app','fix','abc','cli')`, f.parent, f.other)
	f.exec(t, `INSERT INTO runs(id,repo,workflow_id,workflow_sha,trigger_source,state,parent_run_id,decomposed_from,slice_index,retry_attempt)
 VALUES ($1,'acme/app','fix','abc','cli','failed',$2,$2,0,2)`, f.child, f.parent)
	f.exec(t, `INSERT INTO stages(id,run_id,sequence,stage_type,executor_kind,executor_ref,state,failure_category,failure_reason,ended_at,self_retry_count)
 VALUES ($1,$2,1,'implement','agent','a','failed','B','prior',now(),4),
 ($3,$2,2,'implement','agent','a','failed','B','later',now(),1),
 ($4,$5,1,'plan','agent','a','succeeded',NULL,NULL,now(),0)`, f.first, f.child, f.later, f.plan, f.parent)
	f.target = RecoveryTarget{RunID: f.child, ImplementID: f.first, Lineage: []RecoveryIdentity{
		RecoveryIdentityOf(&Run{ID: f.child, ParentRunID: &f.parent, DecomposedFrom: &f.parent, SliceIndex: new(0), Repo: "acme/app"}, nil),
		RecoveryIdentityOf(&Run{ID: f.parent, Repo: "acme/app"}, []*Stage{{ID: f.plan, Type: StageTypePlan, State: StageStateSucceeded}}),
	}}
	return f
}

// Include timestamps and every unselected row, so even a redundant write
// or a reset of the other failed implement stage is observable.
func (f recoveryFixture) snapshot(t *testing.T) []any {
	t.Helper()
	var s []any
	recoveryOK(t, f.pool.QueryRow(t.Context(), `SELECT jsonb_build_array(
 (SELECT jsonb_agg(r ORDER BY id) FROM runs r),
 (SELECT jsonb_agg(s ORDER BY id) FROM stages s))`).Scan(&s))
	return s
}

type recoveryProbe struct {
	pgx.Tx
	beforeLocks      func(context.Context)
	beforeSecondList bool
	writes           []string
	fault            string
	lists            int
}

var errRecoveryFault = errors.New("injected recovery query failure")

type recoveryFaultRow struct{}

func (recoveryFaultRow) Scan(...any) error { return errRecoveryFault }

func (p *recoveryProbe) QueryRow(ctx context.Context, query string, args ...any) pgx.Row {
	if query == lockStageForGuardedEdge && p.beforeLocks != nil {
		p.beforeLocks(ctx)
		p.beforeLocks = nil
	}
	for _, name := range []string{"GetRun", "LockRunForUpdate", "RetryStageState", "UpdateRunState"} {
		if strings.HasPrefix(query, "-- name: "+name+" ") {
			if name == "RetryStageState" || name == "UpdateRunState" {
				p.writes = append(p.writes, name)
			}
			if p.fault == name {
				return recoveryFaultRow{}
			}
		}
	}
	if query == lockStageForGuardedEdge && p.fault == "stage-lock" {
		return recoveryFaultRow{}
	}
	return p.Tx.QueryRow(ctx, query, args...)
}

func (p *recoveryProbe) Query(ctx context.Context, query string, args ...any) (pgx.Rows, error) {
	if strings.HasPrefix(query, "-- name: ListStagesForRun ") {
		p.lists++
		if p.beforeSecondList && p.lists == 2 {
			p.beforeLocks(ctx)
			p.beforeLocks = nil
		}
		if p.fault == fmt.Sprintf("list-%d", p.lists) {
			return nil, errRecoveryFault
		}
	}
	return p.Tx.Query(ctx, query, args...)
}

func TestRedriveChildTx(t *testing.T) {
	for _, name := range []string{"success", "forced-abort", "stage-write-error", "run-write-error", "invalid-stage-edge", "invalid-run-edge", "GetRun", "stage-lock", "LockRunForUpdate", "list-1", "list-3"} {
		t.Run(name, func(t *testing.T) {
			f := newRecoveryFixture(t)
			ctx := t.Context()
			repo := NewPostgresRepository(f.pool)
			before := f.snapshot(t)
			if strings.HasPrefix(name, "invalid-") {
				var err error
				if name == "invalid-stage-edge" {
					_, err = repo.RetryStage(ctx, f.first, StageStateRunning)
				} else {
					_, err = repo.RetryRun(ctx, f.child, StatePending)
				}
				var invalid InvalidTransitionError
				unchanged := reflect.DeepEqual(f.snapshot(t), before)
				if !errors.As(err, &invalid) || !unchanged {
					t.Fatalf("invalid retry: err=%v unchanged=%v", err, unchanged)
				}
				return
			}
			abort := errors.New("forced abort")
			probe := &recoveryProbe{fault: name}
			want := []string{"RetryStageState", "UpdateRunState"}
			switch name {
			case "stage-write-error":
				probe.fault = "RetryStageState"
				want = want[:1]
			case "run-write-error":
				probe.fault = "UpdateRunState"
			case "success", "forced-abort":
			default:
				want = nil
			}
			var d *RedriveDecision
			err := recoveryAttempt(ctx, f.pool, func(ctx context.Context, tx pgx.Tx) error {
				probe.Tx = tx
				var err error
				d, err = RedriveChildTx(ctx, probe, f.target)
				if err != nil {
					return err
				}
				if name == "forced-abort" {
					return abort
				}
				return nil
			})
			if !slices.Equal(probe.writes, want) {
				t.Fatalf("writes=%v want %v, error=%v", probe.writes, want, err)
			}
			switch name {
			case "success":
				recoveryOK(t, err)
			case "forced-abort":
				if !errors.Is(err, abort) {
					t.Fatalf("abort: %v", err)
				}
			default:
				if !errors.Is(err, errRecoveryFault) || d != nil {
					t.Fatalf("lost %s failure: decision=%v err=%v", name, d, err)
				}
			}
			if name != "success" && !reflect.DeepEqual(f.snapshot(t), before) {
				t.Fatal("failed operation persisted changes")
			}
			if name != "success" && name != "forced-abort" {
				return
			}
			if d == nil || d.Run == nil || d.Stage == nil {
				t.Fatalf("missing decision rows: %+v", d)
			}
			if d.PriorCategory != FailureB || d.PriorReason != "prior" ||
				d.Run.ID != f.child || d.Run.State != StateRunning || d.Run.RetryAttempt != 2 ||
				d.Stage.ID != f.first || d.Stage.State != StageStatePending || d.Stage.SelfRetryCount != 5 ||
				d.Stage.FailureCategory != nil || d.Stage.FailureReason != nil || d.Stage.EndedAt != nil {
				t.Fatalf("wrong decision: %+v run=%+v stage=%+v", d, d.Run, d.Stage)
			}
			if name == "success" {
				r, err := repo.GetRun(ctx, f.child)
				recoveryOK(t, err)
				stages, err := repo.ListStagesForRun(ctx, f.child)
				recoveryOK(t, err)
				if !reflect.DeepEqual(r, d.Run) || len(stages) != 2 || !reflect.DeepEqual(stages[0], d.Stage) || stages[1].State != StageStateFailed || stages[1].SelfRetryCount != 1 {
					t.Fatalf("committed rows: %+v %+v", r, stages)
				}
			}
		})
	}
}

// The test driver owns the competing connection. Pause the worker just
// before its first lock, or between discovery reads for the ownership race.
func TestRecoveryTxDrift(t *testing.T) {
	for _, tc := range []struct{ name, reason string }{
		{"stage-added", "stage membership"}, {"stage-moved-during-discovery", "duplicate stage"}, {"stage-missing", "lock recovery stage"}, {"stage-replaced", "lock recovery stage"}, {"stage-owner", "stage owner"},
		{"empty-lineage", "wrong target"}, {"wrong-target", "wrong target"}, {"wrong-hop", "unexpected parent hop"}, {"missing-run", "discover run"}, {"parent", "locked identity"}, {"decomposed-from", "locked identity"},
		{"slice", "locked identity"}, {"repo", "locked identity"}, {"tenant", "locked identity"}, {"null-tenant", "locked identity"}, {"tenant-switch", "locked identity"},
		{"pinned-lineage", "locked identity"}, {"plan-stage", "locked identity"}, {"plan-reordered", "locked identity"}, {"plan-id", "discovery"}, {"selected-implement", "first implement stage"}, {"sequence", "first implement stage"},
		{"no-implement", "first implement stage"}, {"implement-on-parent", "first implement stage"}, {"earlier-nonfailed", "first implement stage"}, {"locked-reason", "changed after discovery"}, {"stage-state", "not failed"}, {"missing-category", "no FailureCategory"}, {"other-category", "not category B"}, {"not-child", "no parent"},
		{"run-running", "state \"running\""}, {"run-cancelled", "state \"cancelled\""}, {"run-succeeded", "state \"succeeded\""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRecoveryFixture(t)
			account := uuid.New()
			want := ErrRecoveryDrift
			var update string
			var args []any
			switch tc.name {
			case "stage-added":
				update = "INSERT INTO stages(id,run_id,sequence,stage_type,executor_kind,executor_ref) VALUES($1,$2,3,'review','human','r')"
				args = []any{uuid.New(), f.child}
			case "stage-moved-during-discovery":
				update = "UPDATE stages SET run_id=$2 WHERE id=$1"
				args = []any{f.later, f.parent}
			case "stage-missing":
				update = "DELETE FROM stages WHERE id=$1"
				args = []any{f.later}
			case "stage-replaced":
				update = "UPDATE stages SET id=$2 WHERE id=$1"
				args = []any{f.later, uuid.New()}
			case "stage-owner":
				update = "UPDATE stages SET run_id=$2 WHERE id=$1"
				args = []any{f.later, f.other}
			case "empty-lineage":
				f.target.Lineage = nil
			case "wrong-target":
				f.target.RunID = f.other
			case "wrong-hop":
				f.target.Lineage[1] = RecoveryIdentity{ID: f.other, Repo: "acme/app"}
			case "missing-run":
				f.exec(t, "DELETE FROM runs WHERE id=$1", f.child)
			case "parent":
				update = "UPDATE runs SET parent_run_id=$2 WHERE id=$1"
				args = []any{f.child, f.other}
			case "decomposed-from":
				update = "UPDATE runs SET decomposed_from=$2 WHERE id=$1"
				args = []any{f.child, f.other}
			case "slice":
				update = "UPDATE runs SET slice_index=NULL WHERE id=$1"
				args = []any{f.child}
			case "repo", "pinned-lineage":
				update = "UPDATE runs SET repo='acme/other' WHERE id=$1"
				args = []any{f.parent}
			case "tenant-switch":
				// The privileged pool can see both accounts across the switch.
				other := uuid.New()
				f.exec(t, "INSERT INTO accounts(id,account_key) VALUES($1,'tenant-a'),($2,'tenant-b')", account, other)
				f.exec(t, "UPDATE runs SET account_id=$2 WHERE id=$1", f.child, account)
				f.target.Lineage[0].AccountID = account.String()
				update = "UPDATE runs SET account_id=$2 WHERE id=$1"
				args = []any{f.child, other}
			case "tenant", "null-tenant":
				f.exec(t, "INSERT INTO accounts(id,account_key) VALUES($1,'tenant-a')", account)
				if tc.name == "tenant" {
					f.exec(t, "UPDATE runs SET account_id=$2 WHERE id=$1", f.child, account)
					f.target.Lineage[0].AccountID = account.String()
					update = "UPDATE runs SET account_id=NULL WHERE id=$1"
					args = []any{f.child}
				} else {
					update = "UPDATE runs SET account_id=$2 WHERE id=$1"
					args = []any{f.child, account}
				}
			case "plan-reordered":
				f.exec(t, "INSERT INTO stages(id,run_id,sequence,stage_type,executor_kind,executor_ref,state) VALUES($1,$2,2,'plan','agent','a','succeeded')", uuid.UUID{4}, f.parent)
				update = "UPDATE stages SET sequence=3 WHERE id=$1"
				args = []any{f.plan}
			case "plan-stage":
				update = "UPDATE stages SET state='pending' WHERE id=$1"
				args = []any{f.plan}
			case "plan-id":
				f.target.Lineage[1].PlanID = uuid.New()
			case "selected-implement":
				f.target.ImplementID = f.later
			case "sequence":
				update = "UPDATE stages SET sequence=3 WHERE id=$1"
				args = []any{f.first}
			case "implement-on-parent":
				f.exec(t, "UPDATE stages SET stage_type='review' WHERE run_id=$1", f.child)
				f.exec(t, "INSERT INTO stages(id,run_id,sequence,stage_type,executor_kind,executor_ref,state,failure_category) VALUES($1,$2,2,'implement','agent','a','failed','B')", uuid.UUID{4}, f.parent)
				f.target.ImplementID = uuid.UUID{4}
			case "no-implement":
				f.exec(t, "UPDATE stages SET stage_type='review' WHERE run_id=$1", f.child)
			case "earlier-nonfailed":
				f.exec(t, "UPDATE stages SET state='succeeded',failure_category=NULL,failure_reason=NULL WHERE id=$1", f.first)
				f.target.ImplementID = f.later
			case "locked-reason":
				update = "UPDATE stages SET failure_reason=$2 WHERE id=$1"
				args = []any{f.first, tc.reason}
			case "stage-state":
				// The later implement is still failed B. General redrive would take it.
				want = ErrRedriveNotApplicable
				update = "UPDATE stages SET state='succeeded' WHERE id=$1"
				args = []any{f.first}
			case "missing-category", "other-category":
				want = ErrRedriveNotApplicable
				var category any
				if tc.name == "other-category" {
					category = "C"
				}
				update = "UPDATE stages SET failure_category=$2 WHERE id=$1"
				args = []any{f.first, category}
			case "not-child":
				want = ErrRedriveNotApplicable
				f.exec(t, "UPDATE runs SET decomposed_from=NULL WHERE id=$1", f.child)
				f.target.Lineage[0].DecomposedFrom = recoveryValue[uuid.UUID](nil)
			case "run-running", "run-cancelled", "run-succeeded":
				want = ErrRedriveNotApplicable
				update = "UPDATE runs SET state=$2 WHERE id=$1"
				args = []any{f.child, strings.TrimPrefix(tc.name, "run-")}
			}

			probe := &recoveryProbe{beforeSecondList: tc.name == "stage-moved-during-discovery"}
			ready, resume := make(chan struct{}), make(chan struct{})
			if update != "" {
				probe.beforeLocks = func(ctx context.Context) {
					close(ready)
					select {
					case <-resume:
					case <-ctx.Done():
					}
				}
			}
			before := f.snapshot(t)
			var decision *RedriveDecision
			done := make(chan error, 1)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			go func() {
				done <- recoveryAttempt(ctx, f.pool, func(ctx context.Context, tx pgx.Tx) error {
					probe.Tx = tx
					var err error
					decision, err = RedriveChildTx(ctx, probe, f.target)
					return err
				})
			}()
			if update != "" {
				select {
				case <-ready:
					f.exec(t, update, args...)
					before = f.snapshot(t)
					if tc.name == "pinned-lineage" {
						// The caller reuses the slice after discovery. The original
						// authorization must still govern the lock comparison.
						f.target.Lineage[1].Repo = "acme/other"
					}
					close(resume)
				case err := <-done:
					t.Fatalf("returned before competing commit: %v", err)
				}
			}
			err := <-done
			unchanged := reflect.DeepEqual(before, f.snapshot(t))
			if tc.name == "locked-reason" {
				if err != nil || decision == nil || decision.PriorReason != tc.reason || unchanged {
					t.Fatalf("locked prior reason: decision=%+v err=%v", decision, err)
				}
				return
			}
			if !errors.Is(err, want) || !strings.Contains(err.Error(), tc.reason) || len(probe.writes) != 0 || !unchanged {
				if tc.name == "run-succeeded" {
					t.Log("Recheck the absorbing-state argument in run/{README.md,transition.go} and server/{decomposition_dispatch_guard.go,decomposition_dispatch_guard_test.go,docs/dispatch.md}")
				}
				t.Fatalf("want %v (%s) before reset, got %v writes=%v unchanged=%v", want, tc.reason, err, probe.writes, unchanged)
			}
		})
	}
}

func TestRecoveryTxLocalPlan(t *testing.T) {
	f := newRecoveryFixture(t)
	for _, state := range []StageState{"", StageStatePending, StageStateSucceeded} {
		switch state {
		case StageStatePending:
			f.exec(t, "INSERT INTO stages(id,run_id,sequence,stage_type,executor_kind,executor_ref) VALUES($1,$2,3,'plan','agent','a')", uuid.UUID{4}, f.child)
			f.target.Lineage[0].PlanID = uuid.UUID{4}
		case StageStateSucceeded:
			f.exec(t, "UPDATE stages SET state='succeeded' WHERE id=$1", uuid.UUID{4})
		}
		f.target.Lineage[0].PlanState = state
		recoveryOK(t, recoveryAttempt(t.Context(), f.pool, func(ctx context.Context, tx pgx.Tx) error {
			locked, err := LockRecoveryTx(ctx, tx, f.target)
			if err != nil {
				return err
			}
			if locked.Run.ID != f.child || locked.Implement.ID != f.first ||
				!slices.Equal(locked.Lineage, f.target.Lineage) {
				t.Fatalf("wrong locked rows or plan lineage: %+v", locked)
			}
			return nil
		}))
	}
}

func TestRecoveryBlocksStageInsert(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(8*time.Second))
	defer cancel()
	tx, err := f.pool.Begin(ctx)
	recoveryOK(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = LockRecoveryTx(ctx, tx, f.target)
	recoveryOK(t, err)

	// After the final reload, the new stage's FK needs KEY SHARE on the
	// parent run. NO KEY UPDATE would let the insert through.
	writer, err := f.pool.Acquire(ctx)
	recoveryOK(t, err)
	defer writer.Release()
	pid := writer.Conn().PgConn().PID()
	insertCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		defer close(done)
		_, err := writer.Exec(insertCtx, `INSERT INTO stages(id,run_id,sequence,stage_type,executor_kind,executor_ref)
 VALUES($1,$2,2,'review','human','r')`, uuid.UUID{4}, f.parent)
		done <- err
	}()
	defer func() { stop(); <-done }()

	for blocked := false; !blocked; {
		select {
		case err := <-done:
			t.Fatalf("stage insert on parent %s finished before recovery released its lock: %v", f.parent, err)
		default:
		}
		recoveryOK(t, tx.QueryRow(ctx, "SELECT pg_backend_pid() = ANY(pg_blocking_pids($1))", pid).Scan(&blocked))
	}
	recoveryOK(t, tx.Commit(ctx))
	recoveryOK(t, <-done)
}

// Probe with separate autocommit statements. A NOWAIT conflict aborts the
// probing transaction, so reusing a transaction would mask missing locks.
func TestRecoveryLockOrder(t *testing.T) {
	for _, name := range []string{"uuid-order", "uuid-order-middle", "stage-before-run", "no-upgrade"} {
		t.Run(name, func(t *testing.T) {
			f := newRecoveryFixture(t)
			ctx, cancel := context.WithTimeout(t.Context(), timescale.D(8*time.Second))
			defer cancel()
			a, err := f.pool.Begin(ctx)
			recoveryOK(t, err)
			defer func() { _ = a.Rollback(ctx) }()
			c, err := f.pool.Acquire(ctx)
			recoveryOK(t, err)
			defer c.Release()
			blockedStage := f.first
			switch name {
			case "uuid-order-middle":
				// Blocking on UUID 2 distinguishes 1,2,3 from 2,1,3.
				blockedStage = f.plan
			case "stage-before-run":
				blockedStage = uuid.Nil
			}
			if blockedStage != uuid.Nil {
				_, err = a.Exec(ctx, "SELECT id FROM stages WHERE id=$1 FOR NO KEY UPDATE", blockedStage)
			} else {
				_, err = a.Exec(ctx, "SELECT id FROM runs WHERE id=$1 FOR UPDATE", f.child)
			}
			recoveryOK(t, err)
			pid := make(chan uint32, 1)
			reset, release := make(chan struct{}), make(chan struct{})
			done := make(chan error, 1)
			appendEntry := func(ctx context.Context, tx pgx.Tx, cat string) error {
				_, err := audit.AppendChainedTx(ctx, tx, audit.ChainAppendParams{RunID: f.child, StageID: &f.first, Timestamp: time.Now().UTC(), Category: cat, Payload: []byte("{}")})
				return err
			}
			go func() {
				done <- recoveryAttempt(ctx, f.pool, func(ctx context.Context, tx pgx.Tx) error {
					pid <- tx.Conn().PgConn().PID()
					if _, err := RedriveChildTx(ctx, tx, f.target); err != nil {
						return err
					}
					close(reset)
					select {
					case <-release:
					case <-ctx.Done():
						return ctx.Err()
					}
					return appendEntry(ctx, tx, "after_reset")
				})
			}()
			var worker uint32
			select {
			case worker = <-pid:
			case err := <-done:
				t.Fatalf("worker startup: %v", err)
			}
			var blockedOn string
			for blockedOn == "" {
				select {
				case err := <-done:
					t.Fatalf("worker exited before lock wait: %v", err)
				case <-reset:
					t.Fatal("reset before required lock wait")
				default:
				}
				recoveryOK(t, c.QueryRow(ctx, `SELECT COALESCE((SELECT query FROM pg_stat_activity
 WHERE pid=$1 AND $2=ANY(pg_blocking_pids(pid))),'')`, worker, a.Conn().PgConn().PID()).Scan(&blockedOn))
			}
			conflict := func(sql string, id uuid.UUID) {
				t.Helper()
				_, err := c.Exec(ctx, sql, id)
				var pgErr *pgconn.PgError
				if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
					t.Fatalf("row %s not locked before wait: %v", id, err)
				}
			}
			for _, id := range []uuid.UUID{f.later, f.plan, f.first} {
				if id == blockedStage {
					break
				}
				conflict("SELECT id FROM stages WHERE id=$1 FOR NO KEY UPDATE NOWAIT", id)
			}
			if blockedStage != uuid.Nil {
				// Neither run may have been taken ahead of the blocked stage.
				for _, id := range []uuid.UUID{f.parent, f.child} {
					_, err = c.Exec(ctx, "SELECT id FROM runs WHERE id=$1 FOR UPDATE NOWAIT", id)
					recoveryOK(t, err)
				}
			} else {
				if !strings.Contains(blockedOn, "LockRunForUpdate") {
					t.Fatalf("expected run lock wait, got %s", blockedOn)
				}
				conflict("SELECT id FROM runs WHERE id=$1 FOR UPDATE NOWAIT", f.parent)
			}
			// In stage-before-run A needs FK key share while B waits on A.
			// Probe independently first so an overly strong stage lock fails
			// immediately, without relying on deadlock detection or a timer.
			if blockedStage == uuid.Nil {
				_, err = c.Exec(ctx, "SELECT id FROM stages WHERE id=$1 FOR KEY SHARE NOWAIT", f.first)
				recoveryOK(t, err)
			}
			recoveryOK(t, appendEntry(ctx, a, "before_reset"))
			recoveryOK(t, a.Commit(ctx))
			select {
			case <-reset:
			case err := <-done:
				t.Fatalf("worker reset: %v", err)
			}
			_, err = c.Exec(ctx, "SELECT id FROM stages WHERE id=$1 FOR KEY SHARE NOWAIT", f.first)
			recoveryOK(t, err)
			close(release)
			recoveryOK(t, <-done)
			entries, err := audit.NewPostgresRepository(f.pool).ListForRun(ctx, f.child)
			recoveryOK(t, err)
			if len(entries) != 2 || entries[0].Category != "before_reset" || entries[1].Category != "after_reset" || entries[0].Sequence >= entries[1].Sequence || entries[1].PrevHash == nil || *entries[1].PrevHash != entries[0].EntryHash {
				t.Fatalf("audit chain: %+v", entries)
			}
			repo := NewPostgresRepository(f.pool)
			child, err := repo.GetRun(ctx, f.child)
			recoveryOK(t, err)
			stage, err := repo.GetStage(ctx, f.first)
			recoveryOK(t, err)
			if child.State != StateRunning || stage.State != StageStatePending || stage.SelfRetryCount != 5 {
				t.Fatalf("reset missing: %s %s %d", child.State, stage.State, stage.SelfRetryCount)
			}
		})
	}
}
