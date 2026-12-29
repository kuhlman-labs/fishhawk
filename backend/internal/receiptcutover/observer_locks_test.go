package receiptcutover

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// Substitute only the source rows. Keep the observer's predicates,
// projections, parameter binding and decoder in the path.
type receiptObsSource struct {
	sessionSQL
	rewrite                      func(string) string
	calls                        []string
	queryErr, scanErr, streamErr error
	closed                       bool
}

func (q *receiptObsSource) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	q.calls = append(q.calls, sql)
	if q.rewrite != nil {
		sql = q.rewrite(sql)
	}
	if q.queryErr != nil {
		err := q.queryErr
		q.queryErr = nil
		// A successful empty lock stream has a summary. Other
		// projections have no compatible summary columns.
		return &receiptObsZero{seen: sql != receiptObsLocksSQL}, err
	}
	rows, err := q.sessionSQL.Query(ctx, sql, args...)
	if err != nil {
		return rows, err
	}
	return &receiptObsStream{Rows: rows, source: q}, nil
}

type receiptObsStream struct {
	pgx.Rows
	source *receiptObsSource
}

func (r *receiptObsStream) Scan(dest ...any) error {
	if err := r.Rows.Scan(dest...); err != nil {
		return err
	}
	err := r.source.scanErr
	r.source.scanErr = nil
	return err
}

func (r *receiptObsStream) Err() error {
	err := r.source.streamErr
	r.source.streamErr = nil
	return errors.Join(r.Rows.Err(), err)
}

func (r *receiptObsStream) Close() {
	r.source.closed = true
	r.Rows.Close()
}

func receiptObsWithSource(s *receiptObsSession, q *receiptObsSource) *receiptObsSession {
	copy := *s
	q.sessionSQL = s.q
	copy.q = q
	return &copy
}

func TestObserverLocks(t *testing.T) {
	db := newFixture(t)
	want := expectedLocks(t, db)
	a := newLockTrial(t, db, readClock)
	if err := a.acquire(); err != nil {
		t.Fatal(err)
	}
	xid := value[string](t, a.s.conn, "SELECT pg_current_xact_id()::xid::text")
	probe := &sessionProbe{}
	independent := &fixture{dsn: db.dsn, reader: db.connect(t)}
	s := receiptObsTestOpen(t, independent, a.s.identity, probe)
	dbid := value[uint32](t, db.reader, "SELECT oid FROM pg_database WHERE datname=current_database()")
	t.Run("database", func(t *testing.T) {
		inv, err := s.receiptObsInventory()
		if err != nil || inv.database != dbid {
			t.Fatalf("database OID=%d want=%d err=%v", inv.database, dbid, err)
		}
	})
	t.Run("grants", func(t *testing.T) {
		first := len(probe.queries)
		check, err := s.receiptObsCheck()
		trace := probe.queries[first:]
		if !slices.Equal(trace, []string{receiptObsInventorySQL, receiptObsActivitySQL, receiptObsLocksSQL, receiptObsActivitySQL}) {
			t.Fatalf("check order changed: queries=%d err=%v", len(trace), err)
		}
		sql := strings.ToLower(strings.Join(trace, " "))
		if strings.Contains(sql, "public.") || strings.Contains(sql, "advisory_lock") ||
			strings.Count(sql, "pg_catalog.pg_stat_activity") != 2 || !strings.Contains(sql, "pg_catalog.pg_class") {
			t.Fatalf("non-catalog trace: heap=%t advisory=%t", strings.Contains(sql, "public."), strings.Contains(sql, "advisory_lock"))
		}
		if strings.Count(sql, "pg_catalog.pg_locks") != 1 || !strings.Contains(sql, "held as materialized") {
			t.Fatalf("lock snapshots=%d materialized=%t", strings.Count(sql, "pg_catalog.pg_locks"), strings.Contains(sql, "held as materialized"))
		}
		if err != nil || check.exited || check.grant.xid == "" || check.grant.xid != xid || check.grant.lock.relation != want[2].relation {
			t.Fatalf("required live XID %s and runs grant, got %+v err=%v", xid, check, err)
		}
		t.Logf("owner=%d xid=%s grant=%+v outstanding=%d", s.owner.PID, xid, check.grant.lock, check.outstanding)
		requireLocks(t, db.reader, s.owner.PID, want...)
		requireLocks(t, db.reader, s.q.(*pgx.Conn).PgConn().PID())
		n := value[int](t, db.reader, "SELECT count(*) FROM pg_locks WHERE pid=$1", s.owner.PID)
		locks, err := s.receiptObsLocks()
		if err != nil || len(locks) != n || check.outstanding != n {
			t.Fatalf("locks=%d check=%d want=%d err=%v", len(locks), check.outstanding, n, err)
		}
		inv, err := s.receiptObsInventory()
		if err != nil || inv.database != dbid || s.key != want[0].key {
			t.Fatalf("inventory=%+v key=%d err=%v", inv, s.key, err)
		}
		for i, name := range []string{"", "schema_migrations", "runs", "operator_action_receipts", "run_terminal_clocks", "receipt_cutover_observation"} {
			w := want[i]
			if inv.heaps[name] != w.relation {
				t.Fatalf("%s oid=%d want=%d", name, inv.heaps[name], w.relation)
			}
			l := receiptObsLock{pid: s.owner.PID, kind: "relation", database: dbid, relation: w.relation, mode: w.mode, granted: true, virtual: check.grant.lock.virtual}
			if i == 0 {
				l.kind, l.key, l.subID = "advisory", s.key, 1
			}
			if !slices.Contains(locks, l) {
				t.Fatalf("missing grant %+v in %+v", l, locks)
			}
		}
	})
	a.finish(t, db)
	t.Run("clear", func(t *testing.T) {
		clear, err := s.receiptObsCheck()
		if err != nil || !clear.exited || clear.outstanding != 0 {
			t.Fatalf("after exit=%+v err=%v", clear, err)
		}
	})
	t.Run("read-order", func(t *testing.T) { receiptObsReadOrder(t, s) })
	t.Run("inventory", func(t *testing.T) { receiptObsBadInventory(t, s) })
	t.Run("one-left", func(t *testing.T) { receiptObsOneLeft(t, s, dbid, want) })
	t.Run("stream", func(t *testing.T) { receiptObsLockStream(t, s) })
}

func receiptObsBadInventory(t *testing.T, s *receiptObsSession) {
	// The substitute relation has only the five candidates. Changing a
	// qualification leaves exactly one bad candidate for its filter.
	const source = `(SELECT %s AS oid, %s AS relname, %s AS relnamespace, %s AS relkind, %s AS relpersistence
		FROM pg_catalog.pg_class WHERE relnamespace='public'::regnamespace
		AND relname IN ('schema_migrations','runs','operator_action_receipts','run_terminal_clocks','receipt_cutover_observation') %s) c`
	for _, name := range []string{"namespace", "kind", "persistence", "wrong-name", "missing", "missing-last", "duplicate", "zero", "same-oid", "db-zero", "db-change", "extra", "project-name", "scan", "stream"} {
		t.Run(name, func(t *testing.T) {
			q := &receiptObsSource{}
			q.rewrite = func(sql string) string {
				oid, rel, ns, kind, persistence, extra := "oid", "relname", "relnamespace", "relkind", "relpersistence", ""
				switch name {
				case "namespace":
					ns = "CASE WHEN relname='runs' THEN 'pg_catalog'::regnamespace ELSE relnamespace END"
				case "kind":
					kind = "CASE WHEN relname='runs' THEN 'v' ELSE relkind END"
				case "persistence":
					persistence = "CASE WHEN relname='runs' THEN 'u' ELSE relpersistence END"
				case "wrong-name":
					rel = "CASE WHEN relname='runs' THEN 'wrong' ELSE relname END"
				case "missing":
					extra = "AND relname<>'runs'"
				case "missing-last":
					extra = "AND relname<>'schema_migrations'"
				case "duplicate":
					rel = "CASE WHEN relname='runs' THEN 'schema_migrations' ELSE relname END"
				case "zero":
					oid = "CASE WHEN relname='runs' THEN 0::oid ELSE oid END"
				case "same-oid":
					oid = "1::oid"
				case "db-zero":
					return strings.Replace(sql, "SELECT d.oid", "SELECT 0::oid", 1)
				case "db-change":
					return strings.Replace(sql, "SELECT d.oid", "SELECT CASE WHEN relname='runs' THEN 1::oid ELSE d.oid END", 1)
				case "extra":
					extra = "UNION ALL SELECT 1::oid,'schema_migrations','public'::regnamespace,'r','p'"
				case "project-name":
					return strings.Replace(sql, "d.oid, c.relname", "d.oid, CASE WHEN relname='runs' THEN 'wrong' ELSE relname END", 1)
				case "scan":
					q.scanErr = errors.New("inventory scan")
				case "stream":
					q.streamErr = errors.New("inventory stream")
				}
				return strings.Replace(sql, "pg_catalog.pg_class c", fmt.Sprintf(source, oid, rel, ns, kind, persistence, extra), 1)
			}
			got, err := receiptObsWithSource(s, q).receiptObsInventory()
			if err == nil || got.heaps != nil {
				t.Errorf("accepted %s inventory=%+v", name, got)
			}
		})
	}
}

func receiptObsOneLeft(t *testing.T, s *receiptObsSession, dbid uint32, want []lockSample) {
	for _, name := range []string{"migration", "schema", "runs", "receipts", "clocks", "observation", "upgrade", "extra", "waiting", "no-database", "other-database", "other-pid"} {
		t.Run(name, func(t *testing.T) {
			pid, db, rel, mode := s.owner.PID, fmt.Sprint(dbid), "NULL", "ExclusiveLock"
			kind, class, obj, sub, granted := "relation", "NULL", "NULL", "NULL", true
			switch name {
			case "migration":
				kind, class, obj, sub = "advisory", fmt.Sprint(want[0].key>>32), fmt.Sprint(uint32(want[0].key)), "1"
			case "upgrade":
				rel, mode = fmt.Sprint(want[2].relation), "AccessExclusiveLock"
			case "extra":
				rel = "1"
			case "waiting":
				granted = false
			case "no-database":
				db, kind = "NULL", "virtualxid"
			case "other-database":
				db = "1"
			case "other-pid":
				pid++
			default:
				i := slices.Index([]string{"", "schema", "runs", "receipts", "clocks", "observation"}, name)
				rel, mode = fmt.Sprint(want[i].relation), want[i].mode
			}
			source := fmt.Sprintf(`(SELECT %d::int pid,'%s'::text locktype,%s::oid database,%s::oid relation,
				'%s'::text mode,%t granted,'7/2'::text virtualtransaction,NULL::xid transactionid,
				%s::oid classid,%s::oid objid,%s::smallint objsubid) controlled`, pid, kind, db, rel, mode, granted, class, obj, sub)
			q := &receiptObsSource{rewrite: func(sql string) string { return strings.Replace(sql, "pg_catalog.pg_locks", source, 1) }}
			got, err := receiptObsWithSource(s, q).receiptObsCheck()
			n := 1
			if name == "other-pid" {
				n = 0
			}
			if err != nil || !got.exited || got.outstanding != n {
				t.Errorf("%s outstanding=%d exited=%t err=%v want=%d", name, got.outstanding, got.exited, err, n)
			}
		})
	}
}

func receiptObsLockStream(t *testing.T, s *receiptObsSession) {
	for _, name := range []string{"query", "missing", "duplicate", "scan", "stream", "truncated"} {
		t.Run(name, func(t *testing.T) {
			q := &receiptObsSource{}
			switch name {
			case "query":
				q.queryErr = errors.New("query failed")
			case "missing":
				q.rewrite = func(sql string) string { return sql + " LIMIT 0" }
			case "duplicate":
				q.rewrite = func(sql string) string {
					return "SELECT * FROM (" + sql + ") r UNION ALL SELECT * FROM (" + sql + ") s"
				}
			case "scan":
				q.scanErr = errors.New("scan failed")
			case "stream":
				q.streamErr = errors.New("trailing failure")
			case "truncated":
				q.rewrite = func(sql string) string { return strings.Replace(sql, "count(*)", "count(*)+1", 1) }
			}
			locks, err := receiptObsWithSource(s, q).receiptObsLocks()
			if err == nil || locks != nil {
				t.Errorf("accepted %s stream locks=%v", name, locks)
			}
			if name != "query" && !q.closed {
				t.Error("stream left open")
			}
		})
	}
}

// A valid zero summary remains reachable behind each injected failure.
type receiptObsZero struct {
	pgx.Rows
	seen         bool
	scan, stream error
}

func (r *receiptObsZero) Next() bool {
	if r.seen {
		return false
	}
	r.seen = true
	return true
}
func (r *receiptObsZero) Scan(dest ...any) error { *dest[0].(*bool) = true; return r.scan }
func (r *receiptObsZero) Close()                 {}
func (r *receiptObsZero) Err() error             { return r.stream }

func TestObserverContinuity(t *testing.T) {
	t.Run("grants", receiptObsGrantTable)
	db := newFixture(t)
	id := receiptObsTestBinding(t, db.writer).owner
	probe := &sessionProbe{}
	s := receiptObsTestOpen(t, db, id, probe)
	acquire := func() receiptObsCheck {
		execSQL(t, db.writer, "BEGIN")
		execSQL(t, db.writer, "LOCK TABLE ONLY public.runs IN SHARE ROW EXCLUSIVE MODE")
		xid := value[string](t, db.writer, "SELECT pg_current_xact_id()::xid::text")
		got, err := s.receiptObsCheck()
		if err != nil || got.grant.xid != xid || got.exited {
			t.Fatalf("grant=%+v want xid=%s err=%v", got, xid, err)
		}
		return got
	}
	first := acquire()
	second, err := s.receiptObsCheck()
	if err != nil || !first.grant.receiptObsContinuous(second.grant) || first.interval.after.upper < first.interval.before.lower || second.interval.before.lower < first.interval.after.lower {
		t.Fatalf("continuous samples first=%+v second=%+v err=%v", first, second, err)
	}
	t.Run("brackets", func(t *testing.T) { receiptObsBrackets(t, s) })
	t.Run("finite", func(t *testing.T) {
		dbid := value[uint32](t, db.reader, "SELECT oid FROM pg_database WHERE datname=current_database()")
		for _, stamp := range []string{"NULL::timestamptz", "'infinity'::timestamptz", "'0001-01-01 00:00:00+00'::timestamptz"} {
			q := &receiptObsSource{rewrite: func(sql string) string { return strings.Replace(sql, "backend_start", stamp, 1) }}
			trial := receiptObsWithSource(s, q)
			// Pair the malformed projection with its decoded zero time, so
			// equality alone cannot stand in for the finiteness check.
			trial.owner.BackendStart = time.Time{}
			a, _, err := trial.receiptObsActivity(dbid)
			if err == nil {
				t.Errorf("accepted %s activity present=%t", stamp, a.present)
			}
		}
	})
	execSQL(t, db.writer, "ROLLBACK")
	lost, err := s.receiptObsCheck()
	if err != nil || lost.exited || lost.grant != (receiptObsGrant{}) || first.grant.receiptObsContinuous(lost.grant) {
		t.Fatalf("after rollback=%+v err=%v", lost, err)
	}
	next := acquire()
	if next.grant.backend != first.grant.backend || next.grant.lock.relation != first.grant.lock.relation ||
		next.grant.xid == first.grant.xid || first.grant.receiptObsContinuous(next.grant) {
		t.Fatalf("reacquisition first=%+v next=%+v", first.grant, next.grant)
	}
	execSQL(t, db.writer, "ROLLBACK")
	t.Run("owner-exit", func(t *testing.T) {
		// Independently witness exit before the lock read. One surrounding
		// transaction would retain the first activity snapshot.
		q := &receiptObsSource{}
		q.rewrite = func(sql string) string {
			if sql == receiptObsLocksSQL {
				closeSession(t, db.writer)
				ctx, cancel := context.WithTimeout(t.Context(), timescale.D(5*time.Second))
				defer cancel()
				for {
					var gone bool
					if err := db.reader.QueryRow(ctx, "SELECT NOT EXISTS(SELECT FROM pg_stat_activity WHERE pid=$1)", id.PID).Scan(&gone); err != nil {
						t.Fatal(err)
					}
					if gone {
						break
					}
					time.Sleep(20 * time.Millisecond)
				}
			}
			return sql
		}
		check, err := receiptObsWithSource(s, q).receiptObsCheck()
		if err != nil || check.exited || check.outstanding != 0 || check.grant != (receiptObsGrant{}) || !check.departed {
			t.Fatalf("exit between activity reads: departed=%t cleared=%t outstanding=%d err=%v", check.departed, check.exited, check.outstanding, err)
		}
		clear, err := s.receiptObsCheck()
		if err != nil || !clear.exited || clear.outstanding != 0 {
			t.Fatalf("fresh clearance=%+v err=%v", clear, err)
		}
	})
}

func receiptObsBrackets(t *testing.T, s *receiptObsSession) {
	for _, which := range []int{1, 2} {
		for _, name := range []string{"pid", "recycled", "masked", "infinite", "login", "database", "duplicate", "failed", "scan", "stream", "absent", "xid", "no-xid"} {
			t.Run(fmt.Sprintf("%d-%s", which, name), func(t *testing.T) {
				reads := 0
				q := &receiptObsSource{}
				q.rewrite = func(sql string) string {
					if sql != receiptObsActivitySQL {
						return sql
					}
					reads++
					if reads != which {
						return sql
					}
					pid, db, login, start, xid, extra := "pid", "datid", "usename", "backend_start", "backend_xid", ""
					switch name {
					case "pid":
						return strings.Replace(sql, "SELECT pid", "SELECT pid+1", 1)
					case "recycled":
						start = "backend_start+interval '1 second'"
					case "masked":
						start = "NULL::timestamptz"
					case "infinite":
						start = "'infinity'::timestamptz"
					case "login":
						login = "'wrong'::name"
					case "database":
						db = "1::oid"
					case "duplicate":
						extra = "CROSS JOIN generate_series(1,2)"
					case "scan":
						q.scanErr = errors.New("activity scan")
					case "stream":
						q.streamErr = errors.New("activity stream")
					case "failed":
						q.queryErr = errors.New("activity failure")
					case "absent":
						extra = "WHERE false"
					case "xid":
						xid = "'1'::xid"
					case "no-xid":
						xid = "NULL::xid"
					}
					source := fmt.Sprintf("(SELECT %s pid,%s datid,%s usename,%s backend_start,%s backend_xid FROM pg_catalog.pg_stat_activity %s) a", pid, db, login, start, xid, extra)
					return strings.Replace(sql, "pg_catalog.pg_stat_activity", source, 1)
				}
				got, err := receiptObsWithSource(s, q).receiptObsCheck()
				valid := name == "xid" || name == "no-xid" || (name == "absent" && which == 2)
				count := 4
				if !valid && which == 1 && name != "absent" {
					count = 2
				}
				if (err == nil) != valid || got.grant != (receiptObsGrant{}) || got.exited || len(q.calls) != count ||
					!slices.Equal(q.calls, []string{receiptObsInventorySQL, receiptObsActivitySQL, receiptObsLocksSQL, receiptObsActivitySQL}[:count]) {
					t.Errorf("activity %d %s calls=%d accepted=%t exited=%t grant=%+v", which, name, len(q.calls), err == nil, got.exited, got.grant)
				}
			})
		}
	}
}

func receiptObsGrantTable(t *testing.T) {
	b := receiptObsBackend{11, 20, "login", time.Now().UTC()}
	a := receiptObsActivity{b, "27", true}
	l := receiptObsLock{pid: b.pid, kind: "relation", database: b.database, relation: 30, mode: "ShareRowExclusiveLock", granted: true, virtual: "3/7"}
	x := receiptObsLock{pid: b.pid, kind: "transactionid", mode: "ExclusiveLock", granted: true, virtual: l.virtual, xid: a.xid}
	good := receiptObsGrant{b, l, a.xid}
	empty := receiptObsGrant{}
	if got := receiptObsHeld(a, a, 30, []receiptObsLock{l, x}); got != good || !good.receiptObsContinuous(got) || empty.receiptObsContinuous(empty) {
		t.Fatalf("grant=%+v empty continuous=%t", got, empty.receiptObsContinuous(empty))
	}
	for _, name := range []string{"missing-before", "missing-after", "no-xid", "changed-xid", "pid", "type", "database", "oid", "mode", "waiting", "no-virtual", "missing", "double", "tx-missing", "tx-double", "tx-pid", "tx-type", "tx-mode", "tx-waiting", "tx-virtual", "tx-xid"} {
		t.Run(name, func(t *testing.T) {
			before, after := a, a
			locks := []receiptObsLock{l, x}
			switch name {
			case "missing-before":
				before.present = false
			case "missing-after":
				after.present = false
			case "no-xid":
				before.xid, after.xid, locks[1].xid = "", "", ""
			case "changed-xid":
				after.xid = "28"
			case "pid":
				locks[0].pid++
			case "type":
				locks[0].kind = "page"
			case "database":
				locks[0].database++
			case "oid":
				locks[0].relation++
			case "mode":
				locks[0].mode = "ExclusiveLock"
			case "waiting":
				locks[0].granted = false
			case "no-virtual":
				locks[0].virtual, locks[1].virtual = "", ""
			case "missing":
				locks = locks[1:]
			case "double":
				locks = append(locks, l)
			case "tx-missing":
				locks = locks[:1]
			case "tx-double":
				locks = append(locks, x)
			case "tx-pid":
				locks[1].pid++
			case "tx-type":
				locks[1].kind = "virtualxid"
			case "tx-mode":
				locks[1].mode = "ShareLock"
			case "tx-waiting":
				locks[1].granted = false
			case "tx-virtual":
				locks[1].virtual = "3/8"
			case "tx-xid":
				locks[1].xid = "28"
			}
			got := receiptObsHeld(before, after, 30, locks)
			if got != empty || got.receiptObsContinuous(good) || good.receiptObsContinuous(got) {
				t.Errorf("%s produced grant=%+v", name, got)
			}
		})
	}
	for _, name := range []string{"pid", "start", "database", "login", "relation", "virtual", "xid"} {
		before, rel, tx := a, l, x
		switch name {
		case "pid":
			before.backend.pid++
			rel.pid++
			tx.pid++
		case "start":
			before.backend.start = before.backend.start.Add(time.Microsecond)
		case "database":
			before.backend.database++
			rel.database++
		case "login":
			before.backend.login += "x"
		case "relation":
			rel.relation++
		case "virtual":
			rel.virtual, tx.virtual = "3/8", "3/8"
		case "xid":
			before.xid, tx.xid = "28", "28"
		}
		next := receiptObsHeld(before, before, rel.relation, []receiptObsLock{rel, tx})
		if next == empty || good.receiptObsContinuous(next) || next.receiptObsContinuous(good) {
			t.Errorf("continuity accepted changed %s grant=%+v", name, next)
		}
	}
}

// Use the actual autocommit queries, but charge one deterministic tick
// per stamp. Closing a stream must precede its second stamp.
func receiptObsReadOrder(t *testing.T, s *receiptObsSession) {
	for stop := 0; stop <= 4; stop++ {
		q := &receiptObsSource{}
		q.rewrite = func(sql string) string {
			q.closed = false
			if len(q.calls) == stop {
				q.queryErr = errors.New("one bad read")
			}
			return sql
		}
		trial := receiptObsWithSource(s, q)
		start := time.Now()
		clock := receiptObsLiveClock(start)
		clock.origin.errorBound = 0
		var seq uint64
		clock.read = func() receiptObsSample {
			seq++
			if seq%2 == 0 && len(q.calls) != stop && !q.closed {
				t.Errorf("stamp %d before drain", seq)
			}
			now := start.Add(time.Duration(seq) * time.Millisecond)
			return receiptObsSample{clockSample{now, now.Round(0), true}, seq, 0, true, true}
		}
		trial.timeline = receiptObsRequireTimeline(t, start, clock)
		got, err := trial.receiptObsCheck()
		if stop == 0 {
			if err != nil || !got.exited || seq != 8 || got.interval.before.lower != 3*time.Millisecond || got.interval.after.upper != 8*time.Millisecond {
				t.Errorf("stamps=%d interval=%+v exited=%t err=%v", seq, got.interval, got.exited, err)
			}
		} else if err == nil || len(q.calls) != stop || got != (receiptObsCheck{}) || seq != uint64(stop*2) {
			t.Errorf("fault %d calls=%d stamps=%d cleared=%t err=%v", stop, len(q.calls), seq, got.exited, err)
		}
	}
}
