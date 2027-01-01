package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// Keep the real shared gate, tenant transaction and commit. Hooks can pause
// a statement, substitute a seat field or force rollback after a real insert.
type clearanceRecordSeats struct {
	watchseat.Repository
	before func(context.Context, pgx.Tx, *watchseat.Seat) pgx.Tx
	after  func(context.Context, pgx.Tx) error
}

func (r *clearanceRecordSeats) WithLiveSeat(ctx context.Context, account, id string, fn func(context.Context, pgx.Tx, watchseat.Seat) error) error {
	return r.Repository.WithLiveSeat(ctx, account, id, func(ctx context.Context, tx pgx.Tx, seat watchseat.Seat) error {
		if r.before != nil {
			tx = r.before(ctx, tx, &seat)
		}
		if err := fn(ctx, tx, seat); err != nil {
			return err
		}
		if r.after != nil {
			return r.after(ctx, tx)
		}
		return nil
	})
}

type clearanceRecordPG struct {
	*clearanceCommitPG
	pool  *pgxpool.Pool
	s     *Server
	seats *clearanceRecordSeats
	check watchClearanceCheck
	line  watchClearanceLineage
	stage uuid.UUID
	ctx   context.Context
	wg    sync.WaitGroup
}

func clearanceNewRecordPG(t *testing.T, ancestorFirst bool) *clearanceRecordPG {
	t.Helper()
	base := newClearanceCommitPG(t)
	// Only the observer and competing writers use the larger pool.
	f := &clearanceRecordPG{clearanceCommitPG: base, pool: base.pool(6), s: base.server(base.pool(1)), stage: uuid.New()}
	f.seats = &clearanceRecordSeats{Repository: f.s.cfg.WatchSeatRepo}
	f.s.cfg.WatchSeatRepo = f.seats
	var cancel context.CancelFunc
	f.ctx, cancel = context.WithTimeout(t.Context(), timescale.D(20*time.Second))
	t.Cleanup(func() { cancel(); f.wg.Wait() })
	subject, parent := f.seedRun(f.pool), f.seedRun(f.pool)
	if (parent.ID.String() < subject.ID.String()) != ancestorFirst {
		subject, parent = parent, subject
	}
	f.exec("UPDATE runs SET parent_run_id=$2 WHERE id=$1", subject.ID, parent.ID)
	subject.ParentRunID = &parent.ID
	f.exec(`INSERT INTO stages (id, run_id, sequence, stage_type, executor_kind, executor_ref, state)
		 VALUES ($1,$2,1,'plan','agent','claude-code','running')`, f.stage, subject.ID)
	f.check = watchClearanceCheck{seat: f.seat, subject: subject,
		decision: watchClearanceDecision{Action: "none", Outcome: "clearance", Reason: "no_code_overlap"}}
	f.line = watchClearanceLineage{ids: []uuid.UUID{subject.ID, parent.ID}, repo: subject.Repo}
	return f
}

func (f *clearanceRecordPG) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(f.ctx, sql, args...); err != nil {
		f.t.Fatal(err)
	}
}

type clearanceRecorded struct {
	answer *watchClearanceAnsweredPayload
	seq    int64
}

func (f *clearanceRecordPG) record(end time.Time) clearanceRecorded {
	answer, seq := f.s.watchClearanceRecord(f.ctx, watchClearanceWindow{rowEnd: end}, &f.check,
		f.line, watchClearancePairs{}, f.stage, watchClearanceTriggerPlanSubmitted, "")
	return clearanceRecorded{answer, seq}
}

func (f *clearanceRecordPG) run() clearanceRecorded {
	return f.record(time.Now().Add(timescale.D(12 * time.Second)))
}

// A fresh checkout must see exactly the returned sequence and verdict.
func (f *clearanceRecordPG) expect(got clearanceRecorded, outcome, reason string, committed bool) {
	f.t.Helper()
	rows, err := audit.NewPostgresRepository(f.pool).ListForRunByCategory(f.ctx, f.check.subject.ID, CategoryWatchClearanceAnswered)
	if err != nil {
		f.t.Fatal(err)
	}
	if (outcome == "") != (got.answer == nil) || got.answer != nil && (got.answer.Outcome != outcome || got.answer.Reason != reason) {
		f.t.Fatalf("answer %+v, want %s/%s", got.answer, outcome, reason)
	}
	if !committed {
		if got.seq != 0 || len(rows) != 0 {
			f.t.Fatalf("uncommitted reference %d, durable rows %d", got.seq, len(rows))
		}
		return
	}
	if got.seq <= 0 || len(rows) != 1 || rows[0].Sequence != got.seq {
		f.t.Fatalf("reference %d, committed rows %+v", got.seq, rows)
	}
	row := rows[0]
	var p watchClearanceAnsweredPayload
	if err := json.Unmarshal(row.Payload, &p); err != nil || !reflect.DeepEqual(p, *got.answer) ||
		p.RunID != f.check.subject.ID || p.SeatGeneration != f.seat.Generation ||
		row.StageID == nil || *row.StageID != f.stage || row.ActorKind == nil || *row.ActorKind != audit.ActorAgent ||
		row.ActorSubject == nil || *row.ActorSubject != f.seat.Subject() {
		f.t.Fatalf("stored row %+v payload %+v, returned %+v (%v)", row, p, got.answer, err)
	}
}

func (f *clearanceRecordPG) append(id uuid.UUID, category, payload string) (*audit.Entry, error) {
	return audit.NewPostgresRepository(f.pool).AppendChained(f.ctx, audit.ChainAppendParams{
		RunID: id, Category: category, Timestamp: time.Now().UTC(), Payload: json.RawMessage(payload)})
}

func (f *clearanceRecordPG) retire() error {
	_, err := watchseat.NewPostgresRepository(f.pool).Retire(f.ctx, f.seat.AccountID, f.seat.ID,
		watchseat.RetireParams{Reason: watchseat.ReasonRetiredByHuman, By: "github:captain"})
	return err
}

func TestWatchClearanceRecordPG(t *testing.T) {
	t.Run("one connection including merge proof", func(t *testing.T) {
		f := clearanceNewRecordPG(t, true)
		old, live := f.seedRun(f.pool), f.seedRun(f.pool)
		if _, err := f.append(old.ID, CategoryPRMerged, "{}"); err != nil {
			t.Fatal(err)
		}
		if _, err := f.append(f.check.subject.ID, CategoryRunDispatchHoldSet, fmt.Sprintf(`{"until_merged":[{"run_id":%q}]}`, old.ID)); err != nil {
			t.Fatal(err)
		}
		f.check.decision = watchClearanceDecision{Action: "none", Outcome: "hold_recommended", Reason: "no_grant", Targets: []uuid.UUID{live.ID}}
		amendment := uuid.NewString()
		ctx, cancel := context.WithCancel(f.ctx)
		cancel()
		a, seq := f.s.watchClearanceRecord(ctx, watchClearanceWindow{rowEnd: time.Now().Add(timescale.D(8 * time.Second))},
			&f.check, f.line, codePairs(live.ID), f.stage, watchClearanceTriggerAmendmentPending, amendment)
		f.expect(clearanceRecorded{a, seq}, "hold_recommended", "satisfied_hold_new_overlap", true)
		if a.Trigger != "scope_amendment_pending" || a.AmendmentID != amendment || !slices.Equal(a.LiveTargets, []uuid.UUID{live.ID}) || len(a.CodeOverlaps) != 1 {
			t.Fatalf("lost amendment or targets: %+v", a)
		}
		f.noActs(3)
	})
	for _, tc := range []struct {
		name   string
		change func(*watchseat.Seat)
	}{
		{"seat id", func(s *watchseat.Seat) { s.ID = uuid.NewString() }},
		{"generation", func(s *watchseat.Seat) { s.Generation++ }},
		{"account", func(s *watchseat.Seat) { s.AccountID = uuid.NewString() }},
		{"repository", func(s *watchseat.Seat) { s.Repository = "foreign/repo" }},
		{"captain", func(s *watchseat.Seat) { s.CaptainSubject = "github:other" }},
		{"reassignment", func(s *watchseat.Seat) { s.CaptainSequence++ }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := clearanceNewRecordPG(t, true)
			f.seats.before = func(_ context.Context, tx pgx.Tx, seat *watchseat.Seat) pgx.Tx {
				tc.change(seat)
				return &clearanceReadTx{Tx: tx, onLock: func(context.Context, uuid.UUID) { t.Error("run lock taken under mismatched seat") }}
			}
			f.expect(f.run(), "", "", false)
		})
	}
	t.Run("retired before admission", func(t *testing.T) {
		f := clearanceNewRecordPG(t, true)
		if err := f.retire(); err != nil {
			t.Fatal(err)
		}
		f.expect(f.run(), "", "", false)
	})
	t.Run("missing seat", func(t *testing.T) {
		f := clearanceNewRecordPG(t, true)
		f.check.seat.ID = uuid.NewString()
		f.expect(f.run(), "", "", false)
	})
	t.Run("subject moved even on timeout", func(t *testing.T) {
		f := clearanceNewRecordPG(t, true)
		f.check.decision = watchClearanceDecision{Outcome: "unknown", Reason: "check_timeout"}
		f.line = watchClearanceLineage{}
		f.exec("UPDATE runs SET repo='foreign/repo' WHERE id=$1", f.check.subject.ID)
		f.expect(f.run(), "", "", false)
	})
	t.Run("unavailable lineage preserves timeout", func(t *testing.T) {
		f := clearanceNewRecordPG(t, true)
		f.check.decision = watchClearanceDecision{Outcome: "unknown", Reason: "check_timeout"}
		f.line = watchClearanceLineage{}
		f.expect(f.run(), "unknown", "check_timeout", true)
	})
	t.Run("link changed", func(t *testing.T) {
		f := clearanceNewRecordPG(t, true)
		f.exec("UPDATE runs SET parent_run_id=NULL WHERE id=$1", f.check.subject.ID)
		f.expect(f.run(), "unknown", "hold_state_unknown", true)
	})
	for _, name := range []string{"different prepared subject", "different prepared repo", "different prepared account"} {
		t.Run(name, func(t *testing.T) {
			f := clearanceNewRecordPG(t, true)
			switch name {
			case "different prepared subject":
				f.line.ids = f.line.ids[1:]
			case "different prepared repo":
				f.line.repo = "another/repo"
			case "different prepared account":
				f.line.accountID = uuid.NewString()
			}
			f.seats.before = func(_ context.Context, tx pgx.Tx, _ *watchseat.Seat) pgx.Tx {
				return &clearanceReadTx{Tx: tx, onLock: func(_ context.Context, id uuid.UUID) {
					if id != f.check.subject.ID {
						t.Error("locked an ancestor from another lineage")
					}
				}}
			}
			f.expect(f.run(), "unknown", "hold_state_unknown", true)
		})
	}
	t.Run("failed insert retains locked verdict", func(t *testing.T) {
		f := clearanceNewRecordPG(t, true)
		if _, err := f.append(f.line.ids[1], CategoryRunDispatchHoldSet, "{}"); err != nil {
			t.Fatal(err)
		}
		f.exec("ALTER TABLE audit_entries ADD CONSTRAINT refuse_answer CHECK (category <> 'watch_clearance_answered')")
		f.expect(f.run(), "hold_withheld", "already_held", false)
	})
	t.Run("rollback after insert", func(t *testing.T) {
		f := clearanceNewRecordPG(t, true)
		var inserted int
		f.seats.after = func(ctx context.Context, tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, "SELECT count(*) FROM audit_entries WHERE category='watch_clearance_answered'").Scan(&inserted); err != nil {
				return err
			}
			return errors.New("force rollback")
		}
		// The caller cannot distinguish this rollback from a lost commit acknowledgement.
		f.expect(f.run(), "unknown", "commit_failed", false)
		if inserted != 1 {
			t.Fatalf("rows before rollback %d", inserted)
		}
	})
	t.Run("aborted hold read", func(t *testing.T) {
		f := clearanceNewRecordPG(t, true)
		var attempted bool
		f.seats.before = func(_ context.Context, tx pgx.Tx, _ *watchseat.Seat) pgx.Tx {
			return &clearanceReadTx{Tx: tx, onRead: func(ctx context.Context) error {
				_, err := tx.Exec(ctx, "SELECT 1/0")
				return err
			}, onAppend: func() { attempted = true }}
		}
		f.expect(f.run(), "unknown", "hold_state_unknown", false)
		if attempted {
			t.Fatal("attempted append on aborted SQL")
		}
	})
}

// All runs and the global chain in this clone are ours. Every extra hold,
// renewal, clear, delay or notice would be another row or post-commit act.
func (f *clearanceRecordPG) noActs(want int) {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(f.ctx, "SELECT count(*) FROM audit_entries").Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	if n != want || f.posts.Load() != 0 {
		f.t.Fatalf("audit rows %d, posts %d, want %d and zero", n, f.posts.Load(), want)
	}
}

type clearanceReadTx struct {
	pgx.Tx
	onRead   func(context.Context) error
	onAppend func()
	onLock   func(context.Context, uuid.UUID)
	read     bool
}

func (tx *clearanceReadTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	tx.read = true
	if tx.onRead != nil {
		if err := tx.onRead(ctx); err != nil {
			return nil, err
		}
	}
	return tx.Tx.Query(ctx, sql, args...)
}

func (tx *clearanceReadTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	// AppendChainedTx re-locks the subject after the last hold read.
	if strings.Contains(sql, "LockRunForUpdate") {
		if tx.read && tx.onAppend != nil {
			tx.onAppend()
		} else if !tx.read && tx.onLock != nil {
			tx.onLock(ctx, args[0].(uuid.UUID))
		}
	}
	return tx.Tx.QueryRow(ctx, sql, args...)
}

type clearanceEmptyAppend struct{ audit.Repository }

func (clearanceEmptyAppend) AppendChained(context.Context, audit.ChainAppendParams) (*audit.Entry, error) {
	return nil, nil
}

func TestWatchClearanceRecordMemory(t *testing.T) {
	t.Run("pin subject", func(t *testing.T) {
		f := newClearanceCommitFixture(t)
		var reads int
		f.s.cfg.RunRepo = clearanceProbeRuns{get: func(context.Context, uuid.UUID) (*run.Run, error) {
			reads++
			if reads > 1 {
				return f.peer, nil
			}
			return f.subject, nil
		}}
		a, seq := f.s.watchClearanceRecord(t.Context(), watchClearanceWindow{rowEnd: time.Now().Add(timescale.D(time.Second))},
			&watchClearanceCheck{seat: f.seat, subject: f.subject, decision: watchClearanceDecision{Outcome: "clearance", Reason: "no_code_overlap"}},
			watchClearanceLineage{ids: []uuid.UUID{f.subject.ID}, repo: f.subject.Repo}, watchClearancePairs{}, uuid.New(), watchClearanceTriggerPlanSubmitted, "")
		if reads != 1 || a == nil || a.Outcome != "clearance" || seq != 1 || len(f.aud.appended) != 1 || f.aud.appended[0].RunID != f.subject.ID {
			t.Fatalf("subject reads %d, answer %+v, sequence %d", reads, a, seq)
		}
	})
	for _, name := range []string{"held", "missing audit", "failed append", "empty result", "read error", "missing run", "prior unknown"} {
		t.Run(name, func(t *testing.T) {
			f := newClearanceCommitFixture(t)
			id := f.subject.ID
			check := &watchClearanceCheck{seat: f.seat, subject: f.subject, decision: watchClearanceDecision{Outcome: "clearance", Reason: "no_code_overlap"}}
			f.aud.seeded = []*audit.Entry{{RunID: &id, Category: CategoryRunDispatchHoldSet, Sequence: 12, Payload: json.RawMessage("{}")}}
			outcome, reason, rows := "hold_withheld", "already_held", 1
			switch name {
			case "missing audit":
				f.s.cfg.AuditRepo = nil
				outcome, reason, rows = "unknown", "hold_state_unknown", 0
			case "failed append":
				f.aud.appendErr = errors.New("write")
				rows = 0
			case "empty result":
				f.s.cfg.AuditRepo = clearanceEmptyAppend{f.aud}
				rows = 0
			case "read error":
				f.aud.holdListErr = errors.New("read")
				outcome, reason = "unknown", "hold_state_unknown"
			case "missing run", "prior unknown":
				delete(f.rr.runs, id)
				outcome, reason, rows = "unknown", "hold_state_unknown", 0
				if name == "prior unknown" {
					check.decision = watchClearanceDecision{Outcome: "unknown", Reason: "plan_absent"}
					reason = "plan_absent"
				}
			}
			a, seq := f.s.watchClearanceRecord(t.Context(), watchClearanceWindow{rowEnd: time.Now().Add(timescale.D(time.Second))}, check,
				watchClearanceLineage{ids: []uuid.UUID{id}, repo: f.subject.Repo}, watchClearancePairs{}, uuid.New(), watchClearanceTriggerPlanSubmitted, "")
			if a == nil || a.Outcome != outcome || a.Reason != reason || seq != int64(rows) || len(f.aud.appended) != rows ||
				rows == 1 && f.aud.appended[0].Category != CategoryWatchClearanceAnswered || f.posts.count() != 0 {
				t.Fatalf("answer %+v seq %d, rows %+v posts %d", a, seq, f.aud.appended, f.posts.count())
			}
		})
	}
}

func clearanceAwait[T any](t *testing.T, ch <-chan T, end time.Time) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(time.Until(end)):
		t.Fatalf("work still blocked at %s", end)
		panic("unreachable")
	}
}

func (f *clearanceRecordPG) start(end time.Time) <-chan clearanceRecorded {
	done := make(chan clearanceRecorded, 1)
	f.wg.Go(func() { done <- f.record(end) })
	return done
}

// Count actual waiters on this holder, not open transactions or sleeping
// goroutines. A writer that slips past the lock breaks the wait immediately.
func (f *clearanceRecordPG) waiters(pid uint32, want int, slipped <-chan struct{}) bool {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(f.ctx, timescale.D(3*time.Second))
	defer cancel()
	for {
		var n int
		if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname=current_database() AND $1=ANY(pg_blocking_pids(pid))`, pid).Scan(&n); err != nil {
			f.t.Fatalf("waiting for %d blocked by %d: %v", want, pid, err)
		}
		if n == want {
			return true
		}
		select {
		case <-slipped:
			return false
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestWatchClearanceHoldRacePG(t *testing.T) {
	for index, runName := range []string{"subject", "ancestor"} {
		t.Run(runName+" before locks", func(t *testing.T) {
			f := clearanceNewRecordPG(t, index == 1)
			// The completed scan says clear. Only the locked read sees this set.
			id := f.line.ids[index]
			set, err := f.append(id, CategoryRunDispatchHoldSet, "{}")
			if err != nil {
				t.Fatal(err)
			}
			got := f.run()
			f.expect(got, "hold_withheld", "already_held", true)
			if got.seq <= set.Sequence {
				t.Fatalf("answer %d before set %d", got.seq, set.Sequence)
			}
			f.noActs(2)
		})
		for _, ancestorFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s waiting parentFirst=%t", runName, ancestorFirst), func(t *testing.T) {
				f := clearanceNewRecordPG(t, ancestorFirst)
				id := f.line.ids[index]
				paused, resume := make(chan uint32, 1), make(chan struct{})
				f.seats.before = func(ctx context.Context, tx pgx.Tx, _ *watchseat.Seat) pgx.Tx {
					return &clearanceReadTx{Tx: tx, onAppend: func() {
						paused <- tx.Conn().PgConn().PID()
						select {
						case <-resume:
						case <-ctx.Done():
						}
					}}
				}
				end := time.Now().Add(timescale.D(8 * time.Second))
				done := f.start(end)
				pid := clearanceAwait(t, paused, end)
				written := make(chan struct{})
				var set *audit.Entry
				var err error
				f.wg.Go(func() { set, err = f.append(id, CategoryRunDispatchHoldSet, "{}"); close(written) })
				blocked := f.waiters(pid, 1, written)
				close(resume)
				got := clearanceAwait(t, done, end)
				clearanceAwait(t, written, end)
				f.expect(got, "clearance", "no_code_overlap", true)
				sets, readErr := audit.NewPostgresRepository(f.pool).ListForRunByCategory(f.ctx, id, CategoryRunDispatchHoldSet)
				if err != nil || readErr != nil || len(sets) != 1 || sets[0].Sequence != set.Sequence {
					t.Fatalf("writer %v, read %v, sets %+v", err, readErr, sets)
				}
				if !blocked || got.seq >= set.Sequence {
					t.Fatalf("blocked=%v, answer %d must precede set %d", blocked, got.seq, set.Sequence)
				}
				if got.answer.Trigger != "plan_submitted" || got.answer.AmendmentID != "" {
					t.Fatalf("plan answer %+v", got.answer)
				}
				f.noActs(2)
			})
		}
	}
}

func (f *clearanceRecordPG) block(id uuid.UUID) pgx.Tx {
	f.t.Helper()
	tx, err := f.pool.Begin(f.ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	if _, err := tx.Exec(f.ctx, "SELECT id FROM runs WHERE id=$1 FOR UPDATE", id); err != nil {
		f.t.Fatal(err)
	}
	return tx
}

// Both waiters must leave the queue and commit while the external blocker
// is still held. A timeout reported without releasing locks cannot pass.
func (f *clearanceRecordPG) expectRelease(pid uint32, id uuid.UUID, done <-chan clearanceRecorded, end time.Time) {
	f.t.Helper()
	const ordinary = "plan_generated"
	writes := make(chan error, 2)
	f.wg.Go(func() { _, err := f.append(id, ordinary, "{}"); writes <- err })
	f.wg.Go(func() { writes <- f.retire() })
	f.waiters(pid, 2, nil)
	for range 2 {
		if err := clearanceAwait(f.t, writes, end); err != nil {
			f.t.Fatal(err)
		}
	}
	f.expect(clearanceAwait(f.t, done, end), "unknown", "check_timeout", false)
	stored, err := watchseat.NewPostgresRepository(f.pool).GetByToken(f.ctx, f.seat.AccountID, f.seat.TokenID)
	if err != nil || stored.Live() || stored.ID != f.seat.ID {
		f.t.Fatalf("retirement %+v, err %v", stored, err)
	}
	rows, err := audit.NewPostgresRepository(f.pool).ListForRunByCategory(f.ctx, id, ordinary)
	if err != nil || len(rows) != 1 {
		f.t.Fatalf("ordinary append %d, err %v", len(rows), err)
	}
	f.noActs(1)
}

func TestWatchClearanceLockBudgetPG(t *testing.T) {
	for _, name := range []string{"show", "set", "restore", "lock", "lock timeout", "missing subject", "missing ancestor", "zero remaining"} {
		t.Run(name, func(t *testing.T) {
			f := clearanceNewRecordPG(t, name != "missing subject")
			fault := &clearanceLockFault{name: name}
			f.seats.before = func(_ context.Context, tx pgx.Tx, _ *watchseat.Seat) pgx.Tx { fault.Tx = tx; return fault }
			// An absent ancestor could reappear unlocked. The underlying
			// row exists for subsequent reads, and would falsely clear.
			reason := "hold_state_unknown"
			if name == "lock timeout" || name == "zero remaining" {
				reason = "check_timeout"
			}
			end := time.Now().Add(timescale.D(8 * time.Second))
			if name == "zero remaining" {
				end = time.Now().Add(500 * time.Millisecond)
			}
			f.expect(f.record(end), "unknown", reason, name == "missing ancestor")
			if !fault.hit || (name == "zero remaining" || name == "show") && fault.sets != 0 {
				t.Fatalf("fault reached %t, timeout writes %d", fault.hit, fault.sets)
			}
		})
	}
	t.Run("absolute limits", func(t *testing.T) {
		start := time.Now()
		if watchseat.ClearanceFnBudget != 5*time.Second ||
			watchClearanceLockEnd(start, start.Add(12*time.Second)) != start.Add(2*time.Second) ||
			watchClearanceLockEnd(start, start.Add(1200*time.Millisecond)) != start.Add(1100*time.Millisecond) {
			t.Fatal("want 5s through commit, 2s for all run locks with 100ms row reserve")
		}
	})
	t.Run("release after 1.25s", func(t *testing.T) {
		f := clearanceNewRecordPG(t, false)
		blocker := f.block(f.check.subject.ID)
		start := time.Now()
		end := start.Add(timescale.D(8 * time.Second))
		done := f.start(end)
		f.waiters(blocker.Conn().PgConn().PID(), 1, nil)
		// This release is relative to the fixed production cutoff. Only
		// the watchdog can scale without moving it outside the lock window.
		<-time.After(time.Until(start.Add(1250 * time.Millisecond)))
		if err := blocker.Commit(f.ctx); err != nil {
			t.Fatal(err)
		}
		f.expect(clearanceAwait(t, done, end), "clearance", "no_code_overlap", true)
	})
	t.Run("tight row end", func(t *testing.T) {
		f := clearanceNewRecordPG(t, true)
		blocker := f.block(f.line.ids[1])
		var cutoff time.Time
		f.seats.before = func(_ context.Context, tx pgx.Tx, _ *watchseat.Seat) pgx.Tx {
			return &clearanceReadTx{Tx: tx, onLock: func(ctx context.Context, _ uuid.UUID) { cutoff, _ = ctx.Deadline() }}
		}
		end := time.Now().Add(1200 * time.Millisecond)
		done := f.start(end)
		f.waiters(blocker.Conn().PgConn().PID(), 1, nil)
		f.expect(clearanceAwait(t, done, end.Add(timescale.D(time.Second))), "unknown", "check_timeout", false)
		if cutoff != end.Add(-100*time.Millisecond) {
			t.Fatalf("row reserve %s, want 100ms", end.Sub(cutoff))
		}
	})
	t.Run("cumulative waits free retirement and ancestor", func(t *testing.T) {
		f := clearanceNewRecordPG(t, true)
		ancestor := f.line.ids[1]
		first, second := f.block(ancestor), f.block(f.check.subject.ID)
		holder := make(chan uint32, 1)
		f.seats.before = func(_ context.Context, tx pgx.Tx, _ *watchseat.Seat) pgx.Tx {
			holder <- tx.Conn().PgConn().PID()
			return tx
		}
		start := time.Now()
		done := f.start(start.Add(timescale.D(12 * time.Second)))
		f.waiters(first.Conn().PgConn().PID(), 1, nil)
		// Spend over half of the single production lock budget on the
		// first wait. The second cannot restart the two seconds.
		<-time.After(time.Until(start.Add(1100 * time.Millisecond)))
		if err := first.Commit(f.ctx); err != nil {
			t.Fatal(err)
		}
		f.waiters(second.Conn().PgConn().PID(), 1, nil)
		f.expectRelease(<-holder, ancestor, done, start.Add(2*time.Second+timescale.D(600*time.Millisecond)))
	})
	for _, name := range []string{"stalled read", "stalled commit", "row ends first"} {
		t.Run(name, func(t *testing.T) {
			f := clearanceNewRecordPG(t, true)
			paused := make(chan uint32, 1)
			var attempted bool
			stall := func(ctx context.Context, tx pgx.Tx) error {
				paused <- tx.Conn().PgConn().PID()
				<-ctx.Done()
				return ctx.Err()
			}
			if name == "stalled commit" {
				f.seats.after = stall
			} else {
				f.seats.before = func(_ context.Context, tx pgx.Tx, _ *watchseat.Seat) pgx.Tx {
					return &clearanceReadTx{Tx: tx, onRead: func(ctx context.Context) error { return stall(ctx, tx) }, onAppend: func() { attempted = true }}
				}
			}
			start := time.Now()
			rowEnd, limit := start.Add(timescale.D(12*time.Second)), 5*time.Second
			if name == "row ends first" {
				limit = 1200 * time.Millisecond
				rowEnd = start.Add(limit)
			}
			end := start.Add(limit + timescale.D(time.Second))
			done := f.start(rowEnd)
			pid := clearanceAwait(t, paused, end)
			f.expectRelease(pid, f.check.subject.ID, done, end)
			if attempted {
				t.Fatal("attempted append after expired hold read")
			}
			if elapsed := time.Since(start); elapsed < limit {
				t.Fatalf("stopped after %s, want full %s budget", elapsed, limit)
			}
		})
	}
	t.Run("settings and order", func(t *testing.T) {
		f := clearanceNewRecordPG(t, true)
		var ids []uuid.UUID
		var waits []int
		var restored string
		f.seats.before = func(ctx context.Context, tx pgx.Tx, _ *watchseat.Seat) pgx.Tx {
			if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout='7s'"); err != nil {
				t.Fatal(err)
			}
			return &clearanceReadTx{Tx: tx, onLock: func(ctx context.Context, id uuid.UUID) {
				var ms int
				if err := tx.QueryRow(ctx, "SELECT setting::int FROM pg_settings WHERE name='lock_timeout'").Scan(&ms); err != nil {
					t.Fatal(err)
				}
				ids = append(ids, id)
				waits = append(waits, ms)
				if len(ids) == 1 {
					time.Sleep(10 * time.Millisecond)
				}
			}, onRead: func(ctx context.Context) error {
				return tx.QueryRow(ctx, "SHOW lock_timeout").Scan(&restored)
			}}
		}
		f.expect(f.run(), "clearance", "no_code_overlap", true)
		if !slices.Equal(ids, []uuid.UUID{f.line.ids[1], f.line.ids[0]}) ||
			waits[0] > 2000 || waits[1] <= 0 || waits[1] >= waits[0] || restored != "7s" {
			t.Fatalf("lock order %v, timeouts %v, restored %q", ids, waits, restored)
		}
	})
}

// Fail one statement without poisoning the transaction. Continuing past
// the failure would therefore be observable as a committed answer.
type clearanceLockFault struct {
	pgx.Tx
	name string
	hit  bool
	sets int
}

type clearanceFaultRow struct{ err error }

func (r clearanceFaultRow) Scan(...any) error { return r.err }

func (tx *clearanceLockFault) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if !tx.hit && sql == "SHOW lock_timeout" {
		switch tx.name {
		case "show":
			tx.hit = true
			return clearanceFaultRow{errors.New("show")}
		case "zero remaining":
			tx.hit = true
			<-ctx.Done()
			return clearanceFaultRow{nil} // late success
		}
	}
	if !tx.hit && strings.Contains(sql, "LockRunForUpdate") {
		switch tx.name {
		case "lock":
			tx.hit = true
			return clearanceFaultRow{errors.New("lock")}
		case "lock timeout":
			tx.hit = true
			return clearanceFaultRow{&pgconn.PgError{Code: "55P03"}}
		case "missing subject", "missing ancestor":
			tx.hit = true
			return clearanceFaultRow{pgx.ErrNoRows}
		}
	}
	return tx.Tx.QueryRow(ctx, sql, args...)
}

func (tx *clearanceLockFault) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if strings.Contains(sql, "set_config('lock_timeout'") {
		tx.sets++
		if tx.name == "set" && tx.sets == 1 || tx.name == "restore" && tx.sets == 3 {
			tx.hit = true
			return pgconn.CommandTag{}, errors.New(tx.name)
		}
	}
	return tx.Tx.Exec(ctx, sql, args...)
}
