package postgres_test

import (
	"context"
	"errors"
	"maps"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

type clockStamp struct {
	since time.Time
	xmin  string
}

func (s clockStamp) String() string {
	return s.since.Format(time.RFC3339Nano) + " xmin=" + s.xmin
}

func clockSet(t *testing.T, db *pgx.Conn) map[uuid.UUID]clockStamp {
	t.Helper()
	rows, err := db.Query(t.Context(), "SELECT run_id,terminal_since,xmin::text FROM "+clockTable)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := make(map[uuid.UUID]clockStamp)
	for rows.Next() {
		var id uuid.UUID
		var stamp clockStamp
		if err := rows.Scan(&id, &stamp.since, &stamp.xmin); err != nil {
			t.Fatal(err)
		}
		got[id] = stamp
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return got
}

func clockNow(t *testing.T, db *pgx.Conn) time.Time {
	t.Helper()
	return repositoryValue[time.Time](t, db, "SELECT clock_timestamp()")
}

func clockInterval(t *testing.T, stamp clockStamp, lower, upper time.Time) {
	t.Helper()
	if stamp.xmin == "" || !stamp.since.After(lower) || stamp.since.After(upper) {
		t.Fatalf("clock %+v outside database interval (%s, %s]", stamp, lower, upper)
	}
}

func clockRunState(t *testing.T, db *pgx.Conn, id uuid.UUID, want string) {
	t.Helper()
	if got := repositoryValue[string](t, db, "SELECT state FROM public.runs WHERE id=$1", id); got != want {
		t.Fatalf("run %s state=%s, want %s", id, got, want)
	}
}

func TestRunTerminalClockTransitions(t *testing.T) {
	timer := pg16StartTiming(t)
	defer timer.done()
	db := clockClone(t, timer)
	w, read := db.writer, db.reader
	states := []string{"pending", "running", "succeeded", "failed", "cancelled"}
	// These terminal runs predate the attachment. No edit or terminal
	// switch may supply their missing evidence, even with other clocks present.
	type missing struct {
		id       uuid.UUID
		from, to string
	}
	var historical []missing
	for _, from := range states[2:] {
		for _, to := range states[2:] {
			id := uuid.New()
			repositoryExec(t, w, clockInsertRun, id, from)
			historical = append(historical, missing{id, from, to})
		}
	}
	repositoryExec(t, w, clockRemoveBarrier+"; "+clockAttach)
	want := make(map[uuid.UUID]clockStamp)
	check := func(t *testing.T) {
		t.Helper()
		got := clockSet(t, read)
		if !maps.Equal(got, want) {
			t.Fatalf("clock set (instant and xmin)=%v, want %v", got, want)
		}
	}
	// Only accept a newly observed tuple on genuine entry. Keep the
	// previous tuple (or its absence) unless the run leaves a terminal state.
	record := func(t *testing.T, id uuid.UUID, from, to string, lower time.Time) {
		t.Helper()
		clockRunState(t, read, id, to)
		wasTerminal, isTerminal := run.State(from).IsTerminal(), run.State(to).IsTerminal()
		switch {
		case wasTerminal && !isTerminal:
			delete(want, id)
		case !wasTerminal && isTerminal:
			stamp := clockSet(t, read)[id]
			clockInterval(t, stamp, lower, clockNow(t, read))
			want[id] = stamp
		}
	}
	write := func(t *testing.T, id uuid.UUID, from, to string) {
		t.Helper()
		sql := clockUpdateRun
		if from == "" {
			sql = clockInsertRun
		}
		lower := clockNow(t, read)
		repositoryExec(t, w, sql, id, to)
		record(t, id, from, to, lower)
		check(t)
	}
	edit := func(t *testing.T, id uuid.UUID, state string) {
		t.Helper()
		repositoryExec(t, w, "UPDATE public.runs SET trigger_ref='edited' WHERE id=$1", id)
		clockRunState(t, read, id, state)
		check(t)
	}
	check(t)
	for _, old := range historical {
		t.Run("absent-"+old.from+"-"+old.to, func(t *testing.T) {
			edit(t, old.id, old.from)
			write(t, old.id, old.from, old.to)
			write(t, old.id, old.to, "running")
			write(t, old.id, "running", old.from)
		})
	}
	for _, from := range states {
		for _, to := range states {
			t.Run(from+"-"+to, func(t *testing.T) {
				id := uuid.New()
				write(t, id, "", from)
				edit(t, id, from)
				write(t, id, from, to)
			})
		}
	}
	t.Run("seeded-nonterminal", func(t *testing.T) {
		id := uuid.New()
		write(t, id, "", "pending")
		repositoryExec(t, w, clockInsert, id)
		want[id] = clockSet(t, read)[id]
		check(t)
		edit(t, id, "pending")
		write(t, id, "pending", "running")
	})
	t.Run("mixed", func(t *testing.T) {
		a, b, c, d := uuid.New(), uuid.New(), uuid.New(), uuid.New()
		write(t, a, "", "running")
		write(t, b, "", "failed")
		write(t, c, "", "succeeded")
		write(t, d, "", "pending")
		lower := clockNow(t, read)
		repositoryExec(t, w, `UPDATE public.runs SET state=CASE id
			WHEN $1 THEN 'failed' WHEN $2 THEN 'running' WHEN $3 THEN 'cancelled' ELSE 'running' END
			WHERE id IN ($1,$2,$3,$4)`, a, b, c, d)
		record(t, a, "running", "failed", lower)
		record(t, b, "failed", "running", lower)
		record(t, c, "succeeded", "cancelled", lower)
		record(t, d, "pending", "running", lower)
		check(t)
		write(t, b, "running", "succeeded")
		repositoryExec(t, w, "DELETE FROM public.runs WHERE id=$1", b)
		delete(want, b)
		check(t)
	})
	t.Run("source", func(t *testing.T) {
		id := uuid.New()
		write(t, id, "", "running")
		repositoryExec(t, w, `CREATE TEMP TABLE runs (LIKE public.runs INCLUDING DEFAULTS);
			CREATE TRIGGER foreign_source AFTER INSERT OR UPDATE ON pg_temp.runs
			FOR EACH ROW EXECUTE FUNCTION `+clockRoutine)
		_, err := w.Exec(t.Context(), `INSERT INTO pg_temp.runs(id,repo,workflow_id,workflow_sha,trigger_source,state)
			VALUES ($1,'Owner/Repo','wf','sha','cli','failed')`, id)
		var pg *pgconn.PgError
		if !errors.As(err, &pg) || pg.Code != "P0001" || pg.Message != "fishhawk_track_run_terminal_clock requires public.runs" {
			t.Errorf("want source-OID refusal, got %v", err)
		}
		check(t)
	})
	t.Run("shape", func(t *testing.T) {
		id := uuid.New()
		write(t, id, "", "failed")
		repositoryExec(t, w, "DROP TRIGGER track_terminal ON public.runs")
		const update = "UPDATE public.runs SET state='running' WHERE id=$1"
		const remove = "DELETE FROM public.runs WHERE id=$1"
		const message = "fishhawk_track_run_terminal_clock requires AFTER INSERT OR UPDATE FOR EACH ROW"
		for _, tc := range []struct{ event, level, sql string }{
			{"BEFORE UPDATE", "ROW", update},
			{"AFTER UPDATE", "STATEMENT", update},
			{"BEFORE DELETE", "ROW", remove},
			{"AFTER DELETE", "ROW", remove},
		} {
			t.Run(tc.event+" "+tc.level, func(t *testing.T) {
				repositoryExec(t, w, "CREATE TRIGGER wrong_shape "+tc.event+" ON public.runs FOR EACH "+tc.level+
					" EXECUTE FUNCTION "+clockRoutine)
				defer pg16Drop(t, w, "DROP TRIGGER wrong_shape ON public.runs")
				before := clockSnapshot(t, read)
				_, err := w.Exec(t.Context(), tc.sql, id)
				var pg *pgconn.PgError
				if !errors.As(err, &pg) || pg.Code != "P0001" || pg.Message != message {
					t.Errorf("want P0001 %q, got %v", message, err)
				}
				if clockSnapshot(t, read) != before {
					t.Error("wrong trigger shape changed runs or clocks (values or xmin)")
				}
			})
		}
	})
}

func TestRunTerminalClockIDChanges(t *testing.T) {
	timer := pg16StartTiming(t)
	defer timer.done()
	db := clockClone(t, timer)
	w, read := db.writer, db.reader
	historical, witness := uuid.New(), uuid.New()
	repositoryExec(t, w, clockInsertRun, historical, "failed")
	repositoryExec(t, w, clockRemoveBarrier+"; "+clockAttach)
	repositoryExec(t, w, clockInsertRun, witness, "cancelled")
	if _, ok := clockSet(t, read)[witness]; !ok {
		t.Fatal("missing clock for the unrelated cancelled run")
	}

	const (
		foreignKey = "run_terminal_clocks_run_id_fkey"
		runCount   = "SELECT count(*) FROM public.runs WHERE id=$1"
		otherRuns  = `SELECT jsonb_agg(jsonb_build_array(r.xmin,r) ORDER BY id)::text
			FROM public.runs r WHERE id NOT IN ($1,$2)`
	)
	for _, tc := range []struct {
		name, from, to string
		refused, entry bool
	}{
		{name: "terminal-id-only", from: "failed", refused: true},
		{name: "id-and-reopen", from: "failed", to: "running", refused: true},
		{name: "nonterminal-id-only", from: "running"},
		{name: "id-and-enter", from: "running", to: "failed", entry: true},
		{name: "historical-id-only", from: "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldID, newID := historical, uuid.New()
			if tc.name != "historical-id-only" {
				oldID = uuid.New()
				repositoryExec(t, w, clockInsertRun, oldID, tc.from)
			}
			clockRunState(t, read, oldID, tc.from)
			if n := repositoryValue[int](t, read, runCount, newID); n != 0 {
				t.Fatalf("new run ID %s is already present", newID)
			}
			clocks := clockSet(t, read)
			if _, ok := clocks[oldID]; ok != tc.refused {
				t.Fatalf("old run ID %s clock present=%t, want %t", oldID, ok, tc.refused)
			}
			if _, ok := clocks[newID]; ok {
				t.Fatalf("new run ID %s already has a clock", newID)
			}

			update := "UPDATE public.runs SET id=$2 WHERE id=$1"
			args := []any{oldID, newID}
			wantState := tc.from
			if tc.to != "" {
				update = "UPDATE public.runs SET id=$2,state=$3 WHERE id=$1"
				args = append(args, tc.to)
				wantState = tc.to
			}
			if tc.refused {
				before := clockSnapshot(t, read)
				repositoryReject(t, w, "23503", foreignKey, update, args...)
				if after := clockSnapshot(t, read); after != before {
					t.Fatalf("refused update changed committed runs or clocks (values or xmin)\nbefore: %s\nafter: %s", before, after)
				}
				return
			}

			preimage := repositoryValue[string](t, read, "SELECT to_jsonb(r)::text FROM public.runs r WHERE id=$1", oldID)
			unrelated := repositoryValue[string](t, read, otherRuns, oldID, newID)
			lower := clockNow(t, read)
			rows, err := w.Query(t.Context(), update+" RETURNING transaction_timestamp(),xmin::text", args...)
			if err != nil {
				t.Fatal(err)
			}
			type updatedRun struct {
				At   time.Time
				Xmin string
			}
			updated, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[updatedRun])
			if err != nil {
				t.Fatalf("expected exactly one updated run: %v", err)
			}
			upper := clockNow(t, read)

			if n := repositoryValue[int](t, read, runCount, oldID); n != 0 {
				t.Fatalf("old run ID %s is still present", oldID)
			}
			wantRun := repositoryValue[string](t, read, `SELECT jsonb_build_array($1::text,
				$2::jsonb || jsonb_build_object('id',$3::uuid,'state',$4::text,'updated_at',$5::timestamptz))::text`,
				updated.Xmin, preimage, newID, wantState, updated.At)
			gotRun := repositoryValue[string](t, read, `SELECT jsonb_build_array(r.xmin,r)::text
				FROM public.runs r WHERE id=$1`, newID)
			if gotRun != wantRun {
				t.Fatalf("committed run (values and xmin)=%s, want %s", gotRun, wantRun)
			}
			if after := repositoryValue[string](t, read, otherRuns, oldID, newID); after != unrelated {
				t.Fatalf("unrelated runs changed (values or xmin)\nbefore: %s\nafter: %s", unrelated, after)
			}
			gotClocks := clockSet(t, read)
			if tc.entry {
				stamp := gotClocks[newID]
				clockInterval(t, stamp, lower, upper)
				if stamp.xmin != updated.Xmin {
					t.Fatalf("new clock xmin=%s, want updated run xmin=%s", stamp.xmin, updated.Xmin)
				}
				clocks[newID] = stamp
			}
			if !maps.Equal(gotClocks, clocks) {
				t.Fatalf("clock set (instant and xmin)=%v, want %v", gotClocks, clocks)
			}
		})
	}
}

// Include the full run and both physical tuples so that rewriting the same
// values cannot pass for a rollback.
func clockSnapshot(t *testing.T, db *pgx.Conn) string {
	t.Helper()
	return repositoryValue[string](t, db, `SELECT jsonb_build_array(
		(SELECT jsonb_agg(jsonb_build_array(r.xmin,r) ORDER BY id) FROM public.runs r),
		(SELECT jsonb_agg(jsonb_build_array(c.xmin,c) ORDER BY run_id) FROM public.run_terminal_clocks c))::text`)
}

func clockRollbackOpen(t *testing.T, db *pgx.Conn) {
	t.Helper()
	if db.PgConn().TxStatus() != 'I' {
		op137Rollback(t, db, "ROLLBACK")
	}
}

func TestRunTerminalClockTransactions(t *testing.T) {
	timer := pg16StartTiming(t)
	defer timer.done()
	db := clockClone(t, timer)
	w, read := db.writer, db.reader
	repositoryExec(t, w, clockRemoveBarrier+"; "+clockAttach)
	const backdated = `INSERT INTO public.runs(id,repo,workflow_id,workflow_sha,trigger_source,state,created_at,updated_at)
		VALUES ($1,'Owner/Repo','wf','sha','cli',$2,'2000-01-01 UTC','2001-01-01 UTC')`
	for _, name := range []string{"insert", "entry", "reentry"} {
		t.Run(name, func(t *testing.T) {
			id := uuid.New()
			if name != "insert" {
				repositoryExec(t, w, backdated, id, "running")
			}
			before := clockSnapshot(t, read)
			repositoryExec(t, w, "BEGIN")
			defer clockRollbackOpen(t, w)
			start := repositoryValue[time.Time](t, w, "SELECT transaction_timestamp()")
			enter := func(sql, state string) time.Time {
				lower := clockNow(t, read)
				if !lower.After(start) {
					t.Fatalf("lower bound %s must follow %s", lower, start)
				}
				repositoryExec(t, w, sql, id, state)
				upper := clockNow(t, read)
				clockRunState(t, w, id, state)
				clockInterval(t, clockSet(t, w)[id], lower, upper)
				return upper
			}
			sql := clockUpdateRun
			if name == "insert" {
				sql = backdated
			}
			upper := enter(sql, "failed")
			if name == "reentry" {
				repositoryExec(t, w, clockUpdateRun, id, "running")
				clockRunState(t, w, id, "running")
				if _, ok := clockSet(t, w)[id]; ok {
					t.Fatal("reopen retained the first interval")
				}
				start = upper
				upper = enter(clockUpdateRun, "cancelled")
			}
			inside := clockSnapshot(t, w)
			if clockSnapshot(t, read) != before || !clockNow(t, read).After(upper) {
				t.Fatal("expected unchanged external snapshot through delayed commit")
			}
			repositoryExec(t, w, "COMMIT")
			if clockSnapshot(t, read) != inside {
				t.Fatal("commit changed the observed run or event-time tuple")
			}
		})
	}
	for _, name := range []string{"insert", "entry", "reopen"} {
		t.Run("abort-"+name, func(t *testing.T) {
			id := uuid.New()
			sql, state := clockUpdateRun, "failed"
			switch name {
			case "insert":
				sql = clockInsertRun
			case "entry":
				repositoryExec(t, w, clockInsertRun, id, "running")
			case "reopen":
				repositoryExec(t, w, clockInsertRun, id, "succeeded")
				state = "pending"
			}
			before := clockSnapshot(t, read)
			change := func() {
				lower := clockNow(t, read)
				repositoryExec(t, w, sql, id, state)
				clockRunState(t, w, id, state)
				clocks := clockSet(t, w)
				if name == "reopen" {
					if _, ok := clocks[id]; ok || clockSet(t, read)[id].xmin == "" {
						t.Fatal("expected only the writer to see the clock removed")
					}
				} else {
					clockInterval(t, clocks[id], lower, clockNow(t, read))
				}
				if clockSnapshot(t, w) == before || clockSnapshot(t, read) != before {
					t.Fatal("uncommitted run and clock changes must be local")
				}
			}
			repositoryExec(t, w, "BEGIN")
			defer clockRollbackOpen(t, w)
			op137Savepoint(t, w, change)
			if clockSnapshot(t, w) != before || clockSnapshot(t, read) != before {
				t.Fatal("savepoint did not restore both tuples")
			}
			change()
			op137Rollback(t, w, "ROLLBACK")
			if clockSnapshot(t, w) != before || clockSnapshot(t, read) != before {
				t.Fatal("abort did not restore both tuples")
			}
		})
	}
	t.Run("fault", func(t *testing.T) {
		first, bad := uuid.New(), uuid.New()
		repositoryExec(t, w, clockInsertRun, first, "running")
		repositoryExec(t, w, clockInsertRun, bad, "running")
		repositoryExec(t, w, `CREATE FUNCTION public.reject_clock() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN RAISE EXCEPTION 'fixture clock failure'; END $$;
			CREATE TRIGGER reject_target AFTER INSERT ON public.run_terminal_clocks
			FOR EACH ROW WHEN (NEW.run_id='`+bad.String()+`') EXECUTE FUNCTION public.reject_clock()`)
		before := clockSnapshot(t, read)
		_, err := w.Exec(t.Context(), "UPDATE public.runs SET state='failed' WHERE id IN ($1,$2)", first, bad)
		var pg *pgconn.PgError
		if !errors.As(err, &pg) || pg.Code != "P0001" || pg.Message != "fixture clock failure" {
			t.Errorf("want injected clock failure, got %v", err)
		}
		if clockSnapshot(t, read) != before {
			t.Error("clock failure left partial run or clock effects")
		}
	})
}

func TestRunTerminalClockContention(t *testing.T) {
	timer := pg16StartTiming(t)
	defer timer.done()
	db := clockClone(t, timer)
	blocker, read := db.writer, db.reader
	waiter := clockRead(t, db.url)
	repositoryExec(t, blocker, clockRemoveBarrier+"; "+clockAttach)
	for _, finish := range []string{"COMMIT", "ROLLBACK"} {
		t.Run(finish, func(t *testing.T) {
			id := uuid.New()
			repositoryExec(t, blocker, clockInsertRun, id, "failed")
			original := clockSet(t, read)[id]
			if original.xmin == "" {
				t.Fatal("missing original terminal interval")
			}
			for _, conn := range []*pgx.Conn{blocker, waiter} {
				repositoryExec(t, conn, "BEGIN ISOLATION LEVEL READ COMMITTED")
				defer clockRollbackOpen(t, conn)
			}
			repositoryExec(t, blocker, clockUpdateRun, id, "running")
			if _, ok := clockSet(t, blocker)[id]; ok || clockSet(t, read)[id] != original {
				t.Fatal("uncommitted reopen must hide the clock only from its writer")
			}
			lower := clockWaitAndRelease(t, blocker, waiter, read, id, finish)
			repositoryExec(t, waiter, "COMMIT")
			clockRunState(t, read, id, "cancelled")
			got := clockSet(t, read)[id]
			if finish == "COMMIT" {
				clockInterval(t, got, lower, clockNow(t, read))
				if got.xmin == original.xmin {
					t.Fatal("entry after committed reopen preserved original tuple")
				}
			} else if got != original {
				t.Fatalf("switch after aborted reopen changed clock from %+v to %+v", original, got)
			}
		})
	}
}

// The waiting statement has no state predicate. READ COMMITTED must
// re-evaluate OLD against whichever tuple survives the first writer.
func clockWaitAndRelease(t *testing.T, blocker, waiter, read *pgx.Conn, id uuid.UUID, finish string) time.Time {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(10*time.Second))
	defer cancel()
	done := make(chan struct{})
	var updateErr error
	go func() {
		defer close(done)
		var tag pgconn.CommandTag
		tag, updateErr = waiter.Exec(ctx, clockUpdateRun, id, "cancelled")
		if updateErr == nil && tag.RowsAffected() != 1 {
			updateErr = errors.New("waiting UPDATE did not affect exactly one run")
		}
	}()
	defer func() {
		clockRollbackOpen(t, blocker)
		cancel()
		cleanup, stop := pg16Context()
		defer stop()
		select {
		case <-done:
		case <-cleanup.Done():
			t.Error("waiting writer did not exit")
		}
	}()
	for {
		var start, lower time.Time
		err := read.QueryRow(ctx, `SELECT query_start,clock_timestamp() FROM pg_stat_activity
			WHERE pid=$1 AND state='active' AND $2=ANY(pg_blocking_pids(pid))`,
			waiter.PgConn().PID(), blocker.PgConn().PID()).Scan(&start, &lower)
		if errors.Is(err, pgx.ErrNoRows) {
			select {
			case <-done:
				t.Fatalf("update finished without waiting: %v", updateErr)
			case <-time.After(20 * time.Millisecond):
				continue
			}
		}
		if err != nil || !lower.After(start) {
			t.Fatalf("want blocker after query start %s, observed %s: %v", start, lower, err)
		}
		repositoryExec(t, blocker, finish)
		select {
		case <-done:
		case <-ctx.Done():
			t.Fatal("waiting writer did not finish after release")
		}
		if updateErr != nil {
			t.Fatal(updateErr)
		}
		return lower
	}
}
