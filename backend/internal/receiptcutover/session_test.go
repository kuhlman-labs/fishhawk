package receiptcutover

import (
	"context"
	"errors"
	"maps"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/golang-migrate/migrate/v4/database"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// Keep the template's credentials, socket and options. Pin the migration
// schema independently of the owner's private startup path.
func migrationURL(t *testing.T, db *fixture, settings ...string) string {
	t.Helper()
	u, err := url.Parse(db.dsn)
	if err != nil {
		t.Fatal("bad clone URL")
	}
	q := u.Query()
	q.Set("search_path", "public")
	for i := 0; i < len(settings); i += 2 {
		q.Set(settings[i], settings[i+1])
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func sessionClaim(t *testing.T, db *fixture) (*claimFixture, claimedAttempt) {
	t.Helper()
	_, tip := migrationSource(t)
	f := newClaimFixture(t, db, tip)
	f.want.Acquisition, f.want.Total = timescale.D(20*time.Second), timescale.D(50*time.Second)
	f.input.Acquisition, f.input.Total = f.want.Acquisition.String(), f.want.Total.String()
	f.auth = newAuthority(t, f.want)
	f.proof.Authority = f.auth
	claim, err := claimAttempt(t.Context(), f.input, f.src, f.proof)
	if err != nil {
		t.Fatal(err)
	}
	return f, claim
}

// Count distinct sockets, including asynchronous cleanup. pgx may call
// Close more than once on the very same socket.
type observedSocket struct {
	net.Conn
	once   sync.Once
	closes *atomic.Int32
}

func (c *observedSocket) Close() error {
	c.once.Do(func() { c.closes.Add(1) })
	return c.Conn.Close()
}

type sessionProbe struct {
	dials, closes       atomic.Int32
	firstDial, observed time.Time
	params              map[string]string
	queries             []string
	deadlines           []time.Time
	configure           func(*pgx.ConnConfig)
	startup             func(map[string]string)
	afterConnect        func()
	afterQuery          func()
}

func (p *sessionProbe) factory() sessionFactory {
	return sessionFactory{configure: func(cfg *pgx.ConnConfig) {
		cfg.Tracer = p
		if p.configure != nil {
			p.configure(cfg)
		}
		dial := cfg.DialFunc
		cfg.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
			if p.dials.Add(1) == 1 {
				p.firstDial = time.Now()
			}
			c, err := dial(ctx, network, address)
			if err != nil {
				return nil, err
			}
			return &observedSocket{Conn: c, closes: &p.closes}, nil
		}
	}}
}

func (p *sessionProbe) TraceConnectStart(ctx context.Context, d pgx.TraceConnectStartData) context.Context {
	p.params = maps.Clone(d.ConnConfig.RuntimeParams)
	if p.startup != nil {
		p.startup(d.ConnConfig.RuntimeParams)
	}
	return ctx
}

func (p *sessionProbe) TraceConnectEnd(_ context.Context, _ pgx.TraceConnectEndData) {
	if p.afterConnect != nil {
		p.afterConnect()
	}
}

func (p *sessionProbe) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if d.SQL == installedQuery {
		p.observed = time.Time{}
		if len(d.Args) > 5 {
			p.observed, _ = d.Args[5].(time.Time)
		}
	}
	p.queries = append(p.queries, d.SQL)
	deadline, _ := ctx.Deadline()
	p.deadlines = append(p.deadlines, deadline)
	return ctx
}

func (p *sessionProbe) TraceQueryEnd(_ context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {
	if p.afterQuery != nil {
		p.afterQuery()
	}
}

func TestObserverProbe(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(time.Second))
	defer cancel()
	deadline, _ := ctx.Deadline()
	now := time.Now()
	args := []any{"service", 141, nil, 123, now.Add(-time.Second), now, now.Add(time.Second)}
	var p sessionProbe
	trace := func(sql string, args []any, want time.Time) {
		t.Helper()
		i := len(p.queries)
		defer func() {
			if failure := recover(); failure != nil {
				t.Fatalf("trace %d panicked: %v", i, failure)
			}
		}()
		got := p.TraceQueryStart(ctx, nil, pgx.TraceQueryStartData{SQL: sql, Args: args})
		if got != ctx || len(p.queries) != i+1 || p.queries[i] != sql ||
			len(p.deadlines) != i+1 || !p.deadlines[i].Equal(deadline) || !p.observed.Equal(want) {
			t.Fatalf("trace %d observed=%v want=%v", i, p.observed, want)
		}
	}
	trace(insertObservation, args, time.Time{})
	for _, bad := range [][]any{nil, args[:5], {nil, nil, nil, nil, nil, "time"}} {
		trace(installedQuery, args[:6], now)
		trace(installedQuery, bad, time.Time{})
	}
	trace(installedQuery, args, now)
	args[5] = now.Add(time.Second)
	trace(refreshQuery, args, now)
}

func requireSessionExit(t *testing.T, db *fixture, s *ownerSession) {
	t.Helper()
	select {
	case <-s.budget.done:
	default:
		t.Fatal("returned without joining watchdog")
	}
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(10*time.Second))
	defer cancel()
	for s.identity.PID != 0 {
		var gone bool
		err := db.reader.QueryRow(ctx, `SELECT NOT EXISTS(SELECT FROM pg_catalog.pg_stat_activity WHERE pid=$1)`, int32(s.identity.PID)).Scan(&gone)
		if err != nil {
			t.Fatalf("waiting for owner backend exit: %v", err)
		}
		if gone {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Count the forbidden next call even when a later rollback or disconnect
// could hide it. Compare independent durable images only after backend exit.
func (p *sessionProbe) refuse(t *testing.T, db *fixture, dsn string, c claimedAttempt, b *budget, want string, dials, closes int32, sql int) {
	t.Helper()
	before := snapshot(t, db)
	s, err := p.factory().open(dsn, c, b)
	if err == nil {
		_, _ = s.conn.Exec(t.Context(), "SELECT pg_catalog.pg_try_advisory_lock($1::bigint)", s.key)
		s.close()
	}
	requireSessionExit(t, db, s)
	before.requireChanges(t, snapshot(t, db))
	if err == nil || err.Error() != want || p.dials.Load() != dials || p.closes.Load() != closes || len(p.queries) != sql ||
		(sql == 1 && p.queries[0] != sessionQuery) {
		t.Fatalf("want %q, got %v, dials=%d closes=%d SQL=%d", want, err, p.dials.Load(), p.closes.Load(), len(p.queries))
	}
}

// Independent pg_settings read, by name, without using the evidence query's
// array order, cap conversion, or startup parameter list.
func expectWaits(t *testing.T, c *pgx.Conn, want map[string]int32) {
	t.Helper()
	for name, ms := range want {
		got := value[int32](t, c, `SELECT setting::int FROM pg_catalog.pg_settings WHERE name=$1`, name)
		if got != ms {
			t.Fatalf("%s=%dms, want %dms", name, got, ms)
		}
	}
}

func TestCutoverStartup(t *testing.T) {
	db := newFixture(t)
	t.Run("budget", func(t *testing.T) { checkSessionBudget(t, db) })
	execSQL(t, db.writer, `CREATE VIEW public.pg_stat_activity AS SELECT 0 AS pid;
		CREATE TABLE public.cutover_decoy (id integer)`)
	base := timescale.D(10 * time.Second)
	names := []string{"lock_timeout", "statement_timeout", "idle_in_transaction_session_timeout", "idle_session_timeout"}
	for _, name := range names {
		for _, tc := range []struct {
			name, setting string
			tight         bool
		}{
			{"absent", "", false}, {"disabled", "0", false}, {"loose", "1d", false},
			{"tight", strconv.FormatInt(base.Milliseconds(), 10) + "ms", true},
		} {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				_, c := sessionClaim(t, db)
				b := startTestBudget(t.Context(), c.attempt)
				defer b.stop()
				elapsed := base/2 + 500*time.Microsecond
				atElapsed(b, elapsed)
				params := []string{"row_security", "on"}
				if tc.setting != "" {
					params = append(params, name, tc.setting)
				}
				var p sessionProbe
				s, err := p.factory().open(migrationURL(t, db, params...), c, b)
				defer s.close()
				if !slices.Equal(p.queries, []string{sessionQuery}) || !p.deadlines[0].Equal(b.acquisitionEvidence().Started.Add(c.Acquisition)) ||
					p.params["row_security"] != "off" || p.params["search_path"] != "pg_catalog, pg_temp" {
					t.Fatal("missing startup protection or bounded first query")
				}
				want := map[string]int32{}
				for _, key := range names {
					ms := int32((c.Acquisition - elapsed).Milliseconds())
					if tc.tight && key == name {
						ms = int32(base.Milliseconds())
					}
					if p.params[key] != strconv.Itoa(int(ms)) {
						t.Fatalf("startup %s=%q want %d", key, p.params[key], ms)
					}
					want[key] = ms
				}
				if err != nil {
					t.Fatal(err)
				}
				expectWaits(t, s.conn, want)
				if !value[bool](t, s.conn, `SELECT current_setting('row_security')='off'
					AND current_setting('search_path')='pg_catalog, pg_temp'
					AND current_setting('session_replication_role')='origin'
					AND to_regclass('cutover_decoy') IS NULL AND to_regclass('public.cutover_decoy') IS NOT NULL
					AND 'pg_stat_activity'::regclass='pg_catalog.pg_stat_activity'::regclass`) {
					t.Fatal("unsafe startup resolution")
				}
				atElapsed(b, base+500*time.Microsecond)
				if _, err := s.before(s.conn, b.acquiring); err != nil {
					t.Fatal(err)
				}
				for _, key := range names {
					want[key] = int32(base.Milliseconds() - 1)
				}
				expectWaits(t, s.conn, want)
				tx, err := s.conn.Begin(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				if err := b.acquired(); err != nil {
					t.Fatal(err)
				}
				if _, err := s.before(tx, b.installing); err != nil {
					t.Fatal(err)
				}
				for _, key := range names {
					want[key] = int32((c.Total - base).Milliseconds() - 1)
				}
				if tc.tight {
					want[name] = int32(base.Milliseconds())
				}
				expectWaits(t, s.conn, want)
				if err := s.recheck(tx); err != nil {
					t.Fatal(err)
				}
				start := time.Now()
				if err := rollbackSession(tx); err != nil {
					t.Fatal(err)
				}
				deadline := p.deadlines[len(p.deadlines)-1]
				if !deadline.After(start) || deadline.After(time.Now().Add(teardownLimit)) {
					t.Fatalf("unbounded rollback deadline %v", deadline)
				}
			})
		}
		t.Run(name+"/conflict", func(t *testing.T) {
			_, c := sessionClaim(t, db)
			p := sessionProbe{startup: func(m map[string]string) { m[name] = "0" }}
			p.refuse(t, db, migrationURL(t, db), c, startTestBudget(t.Context(), c.attempt), "cutover wait settings mismatch", 1, 1, 1)
		})
	}
	for key, val := range map[string]string{"search_path": "public, pg_catalog", "row_security": "on", "default_transaction_isolation": "serializable"} {
		t.Run("conflict/"+key, func(t *testing.T) {
			_, c := sessionClaim(t, db)
			p := sessionProbe{startup: func(m map[string]string) { m[key] = val }}
			want := "unsafe cutover session settings"
			if key == "default_transaction_isolation" {
				want = "cutover requires read committed"
			}
			p.refuse(t, db, migrationURL(t, db), c, startTestBudget(t.Context(), c.attempt), want, 1, 1, 1)
		})
	}
	for _, bad := range []string{"", "-1", "500us", "010", "1.5ms", "25d", "2147483648"} {
		t.Run("cap/"+bad, func(t *testing.T) {
			_, c := sessionClaim(t, db)
			var p sessionProbe
			p.refuse(t, db, migrationURL(t, db, "lock_timeout", bad), c, startTestBudget(t.Context(), c.attempt), errConfig.Error(), 0, 0, 0)
		})
	}
}

// Change one result of the real self-activity query, including cardinality.
// The caller still scans PostgreSQL values on the original transaction.
type evidenceTx struct {
	pgx.Tx
	old, replacement string
	queries          int
}

func (f *evidenceTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	f.queries++
	if sql == sessionQuery {
		sql = strings.Replace(sql, f.old, f.replacement, 1)
	}
	return f.Tx.Query(ctx, sql, args...)
}

type missingService struct{ ownerVerifier }

func (missingService) VerifyService(context.Context, string, sessionIdentity) error {
	return errors.New("private owner failure")
}

func TestCutoverIdentity(t *testing.T) {
	db := newFixture(t)
	other := newFixture(t)
	for _, name := range []string{"same-label-other-clone", "missing-proof", "wrong-proof", "after-drain"} {
		t.Run(name, func(t *testing.T) {
			f, c := sessionClaim(t, db)
			target := db
			switch name {
			case "same-label-other-clone":
				target = other
			case "missing-proof":
				c.trust.Owner = missingService{c.trust.Owner}
			case "wrong-proof":
				f.owner.reader = other.reader
			case "after-drain":
				f.owner.afterVerify = func() { f.owner.reader = other.reader }
			}
			var p sessionProbe
			b := startTestBudget(t.Context(), c.attempt)
			if name != "after-drain" {
				p.refuse(t, target, migrationURL(t, target), c, b, "unverified database service", 1, 1, 1)
				return
			}
			before := snapshot(t, db)
			s, err := p.factory().open(migrationURL(t, db), c, b)
			if err != nil {
				t.Fatal(err)
			}
			defer s.close()
			tx, err := s.conn.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if err := b.acquired(); err != nil {
				t.Fatal(err)
			}
			err = s.recheck(tx)
			if err == nil || err.Error() != "unverified database service" || f.auth.reads.Load() != 1 {
				t.Fatalf("admitted revoked service proof: %v, reads=%d", err, f.auth.reads.Load())
			}
			if err := rollbackSession(tx); err != nil {
				t.Fatal(err)
			}
			s.close()
			requireSessionExit(t, db, s)
			before.requireChanges(t, snapshot(t, db))
		})
	}
	const missing = "expected one readable cutover session"
	const start = "invalid cutover backend start"
	const settings = "unsafe cutover session settings"
	for _, tc := range []struct{ name, old, replacement, want string }{
		{"control", "", "", ""},
		{"missing", "WHERE a.pid=", "WHERE false AND a.pid=", missing},
		{"duplicate", "pg_stat_activity a", "pg_stat_activity a CROSS JOIN (VALUES (1),(2)) x(n)", missing},
		{"masked", "a.backend_start", "NULL::timestamptz", start},
		{"infinite", "a.backend_start", "'infinity'::timestamptz", start},
		{"negative-infinite", "a.backend_start", "'-infinity'::timestamptz", start},
		{"zero-start", "a.backend_start", "'0001-01-01 UTC'::timestamptz", start},
		{"wrong-start", "a.backend_start", "a.backend_start + interval '1 microsecond'", start},
		{"wrong-pid", "pg_catalog.pg_backend_pid()", "a.pid+1", "cutover handshake PID mismatch"},
		{"wrong-database", "pg_catalog.current_database()", "'other'::name", "cutover database mismatch"},
		{"wrong-login", "session_user", "'other'::name", "cutover owner mismatch"},
		{"effective-role", "current_user", "'other'::name", "cutover owner mismatch"},
		{"replica", "pg_catalog.current_setting('session_replication_role')", "'replica'::text", settings},
		{"local", "pg_catalog.current_setting('session_replication_role')", "'local'::text", settings},
		{"default-isolation", "pg_catalog.current_setting('default_transaction_isolation')", "'serializable'::text", "cutover requires read committed"},
		{"isolation", "pg_catalog.current_setting('transaction_isolation')", "'repeatable read'::text", "cutover requires read committed"},
		{"other-connection", "", "", "different cutover transaction connection"},
		{"read-error", "a.backend_start", "a.missing_column", "cutover session query failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Isolate read failures from the subsequent PID check, which
			// would also refuse a synthetic empty result.
			if tc.name == "missing" || tc.name == "read-error" {
				tx, err := db.writer.Begin(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				_, err = readSession(t.Context(), &evidenceTx{Tx: tx, old: tc.old, replacement: tc.replacement})
				if rb := rollbackSession(tx); rb != nil {
					t.Fatal(rb)
				}
				if err == nil || err.Error() != tc.want {
					t.Errorf("reader returned an unusable row: %v", err)
				}
			}
			f, c := sessionClaim(t, db)
			before := snapshot(t, db)
			verified := 0
			f.owner.afterVerify = func() { verified++ }
			b := startTestBudget(t.Context(), c.attempt)
			lower := value[time.Time](t, db.reader, "SELECT clock_timestamp()")
			began := time.Now()
			s, err := (sessionFactory{}).open(migrationURL(t, db), c, b)
			if err != nil {
				t.Fatal(err)
			}
			defer s.close()
			t.Logf("verified connection=%s", time.Since(began))
			upper := value[time.Time](t, db.reader, "SELECT clock_timestamp()")
			wantID, err := fixtureSession(t.Context(), s.conn)
			if err != nil || s.identity != wantID || verified != 1 ||
				s.server.sample.Before(lower) || s.server.sample.After(upper) ||
				!s.server.cutoff.After(s.server.sample) || s.server.cutoff.Sub(s.server.sample) > c.Total {
				t.Fatalf("missing independent identity or first server sample: %v verifications=%d", err, verified)
			}
			conn := s.conn
			if tc.name == "other-connection" {
				conn = db.writer
			}
			tx, err := conn.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if err := b.acquired(); err != nil {
				t.Fatal(err)
			}
			probe := &evidenceTx{Tx: tx, old: tc.old, replacement: tc.replacement}
			err = s.recheck(probe)
			if tc.name == "other-connection" && probe.queries != 0 {
				t.Errorf("queried a different connection %d times", probe.queries)
			}
			if rb := rollbackSession(tx); rb != nil {
				t.Fatal(rb)
			}
			s.close()
			requireSessionExit(t, db, s)
			before.requireChanges(t, snapshot(t, db))
			if tc.want == "" {
				if err != nil || verified != 2 || f.auth.reads.Load() != 1 {
					t.Fatalf("missing fresh proof: %v verifications=%d reads=%d", err, verified, f.auth.reads.Load())
				}
			} else if err == nil || err.Error() != tc.want || verified != 1 || f.auth.reads.Load() != 0 {
				t.Fatalf("want %q before authority recheck, got %v verifications=%d reads=%d", tc.want, err, verified, f.auth.reads.Load())
			}
		})
	}
}

// Each logical destination is an in-process socket, even in a networkless
// gate. The second speaks enough PostgreSQL to complete a real pgx connect.
// No credentials from the clone are sent to either listener.
func fallbackPeer(t *testing.T, success bool) net.Addr {
	t.Helper()
	// Keep socket names within the Darwin sun_path limit.
	dir, err := os.MkdirTemp("/tmp", "fh-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	listener, err := net.Listen("unix", filepath.Join(dir, "pg"))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	t.Cleanup(func() { listener.Close(); <-done })
	go func() {
		defer close(done)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(timescale.D(10 * time.Second)))
		server := pgproto3.NewBackend(conn, conn)
		msg, err := server.ReceiveStartupMessage()
		if err != nil {
			return
		}
		if _, tls := msg.(*pgproto3.SSLRequest); tls {
			_, _ = conn.Write([]byte{'N'})
			return
		}
		if !success {
			return
		}
		server.Send(&pgproto3.AuthenticationOk{})
		server.Send(&pgproto3.BackendKeyData{ProcessID: 12345, SecretKey: make([]byte, 4)})
		server.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
		if server.Flush() == nil {
			_, _ = server.Receive()
		}
	}()
	return listener.Addr()
}

func checkFallback(t *testing.T, db *fixture, tls bool) {
	t.Helper()
	dsn := "postgres://owner@probe.invalid:5432/clone?search_path=public&sslmode="
	if tls {
		dsn += "prefer"
	} else {
		dsn += "disable"
	}
	for _, guarded := range []bool{false, true} {
		first, second := fallbackPeer(t, false), fallbackPeer(t, true)
		var lookups, hits atomic.Int32
		p := sessionProbe{configure: func(cfg *pgx.ConnConfig) {
			cfg.LookupFunc = func(context.Context, string) ([]string, error) {
				call := lookups.Add(1)
				if call > 1 {
					return []string{"192.0.2.2"}, nil
				}
				if tls {
					return []string{"192.0.2.1"}, nil
				}
				return []string{"192.0.2.1", "192.0.2.2"}, nil
			}
			dial := cfg.DialFunc
			cfg.DialFunc = func(ctx context.Context, _, addr string) (net.Conn, error) {
				target := first
				if addr == "192.0.2.2:5432" {
					hits.Add(1)
					target = second
				}
				return dial(ctx, target.Network(), target.String())
			}
		}}
		if !guarded {
			cfg, err := pgx.ParseConfig(dsn)
			if err != nil {
				t.Fatal(err)
			}
			p.factory().configure(cfg)
			ctx, cancel := context.WithTimeout(t.Context(), timescale.D(10*time.Second))
			conn, err := pgx.ConnectConfig(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			closeSession(t, conn)
			cancel()
			if p.dials.Load() != 2 || hits.Load() != 1 || p.closes.Load() != 2 {
				t.Fatal("second destination was not reachable")
			}
			continue
		}
		_, c := sessionClaim(t, db)
		want := errRedial
		if tls {
			want = errConnect
		}
		t.Cleanup(func() {
			if lookups.Load() != 1 || hits.Load() != 0 {
				t.Errorf("lookups=%d second destination hits=%d", lookups.Load(), hits.Load())
			}
		})
		p.refuse(t, db, dsn, c, startTestBudget(t.Context(), c.attempt), want.Error(), 1, 1, 0)
	}
}

func TestCutoverOneConnection(t *testing.T) {
	db := newFixture(t)
	t.Run("escaped-values", func(t *testing.T) {
		const dsn = "postgres://owner:p%20%2B%25@127.0.0.1/clone?search_path=public&application_name=a%20b%2Bc%25&default_transaction_isolation=read%20committed"
		cfg, _, err := migrationConfig(dsn)
		if err != nil || cfg.Password != "p +%" || cfg.RuntimeParams["application_name"] != "a b+c%" ||
			cfg.RuntimeParams["default_transaction_isolation"] != "read committed" {
			t.Fatal("pgx did not receive exact escaped settings and password")
		}
		if _, _, err := migrationConfig(dsn + "&connect_timeout=private%20value"); err != errConfig {
			t.Fatal("expected fixed settings error without URL, password or parameter values")
		}
	})
	for name, dsn := range map[string]string{
		"unix": "postgres://owner@/clone?host=/pgsock&sslmode=disable&search_path=public",
		"tcp":  "postgresql://owner@127.0.0.1:5432/clone?sslmode=disable&search_path=public",
	} {
		t.Run("key/"+name, func(t *testing.T) {
			cfg, key, err := migrationConfig(dsn)
			want, _ := database.GenerateAdvisoryLockId("/clone", "public", "schema_migrations")
			if err != nil || cfg.Database != "clone" || strconv.FormatInt(key, 10) != want {
				t.Fatalf("migration key=%d want %s err=%v", key, want, err)
			}
		})
	}
	dsn := migrationURL(t, db)
	u, _ := url.Parse(dsn)
	for _, tc := range []struct {
		name, dsn string
		want      error
	}{
		{"missing-path", strings.Replace(dsn, u.Path+"?", "/?", 1), errTarget},
		{"nested-path", strings.Replace(dsn, u.Path+"?", u.Path+"/child?", 1), errTarget},
		{"encoded-slash", strings.Replace(dsn, u.Path+"?", u.Path+"%2Fchild?", 1), errTarget},
		{"scheme", strings.Replace(dsn, u.Scheme+":", "other:", 1), errTarget},
		{"fragment", dsn + "#fragment", errTarget},
		{"malformed", dsn + "&x=%zz", errTarget},
		{"missing-schema", db.dsn, errTarget},
		{"schema", migrationURL(t, db, "search_path", "other"), errTarget},
		{"duplicate", dsn + "&search_path=public", errTarget},
		{"key-whitespace", dsn + "& search_path=other", errTarget},
		{"database", dsn + "&database=" + u.Path[1:], errTarget},
		{"dbname", dsn + "&dbname=" + u.Path[1:], errTarget},
		{"journal", dsn + "&x-migrations-table=custom", errTarget},
		{"quoted", dsn + "&x-migrations-table-quoted=true", errTarget},
		{"options", migrationURL(t, db, "options", "-csearch_path=other"), errTarget},
		{"service", dsn + "&service=alternate", errTarget},
		{"host-list", "postgres://owner@first,second/clone?search_path=public", errTarget},
		{"socket-list", "postgres://owner@/clone?host=/first,/second&search_path=public", errTarget},
		{"host-override", "postgres://owner@first/clone?host=second&search_path=public", errTarget},
		{"port-override", "postgres://owner@first:5432/clone?port=1234&search_path=public", errTarget},
		{"no-host", "postgres://owner@/clone?search_path=public", errTarget},
		{"invalid-pgx", migrationURL(t, db, "connect_timeout", "bad"), errConfig},
		{"pre-query", dsn + "&target_session_attrs=read-write", errConfig},
		{"unbound", dsn + "&default_query_exec_mode=simple_protocol", errConfig},
		{"replication-role", dsn + "&session_replication_role=replica", errConfig},
		{"role", dsn + "&role=other", errConfig},
		{"timeout-alias", dsn + "&LOCK_TIMEOUT=0", errConfig},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, c := sessionClaim(t, db)
			if tc.want == errTarget {
				if target, _, err := parseMigrationURL(tc.dsn); target != nil || !errors.Is(err, errTarget) {
					t.Errorf("ambiguous target reached pgx configuration: %v", err)
				}
			}
			// A missing guard must never send a synthetic host through DNS.
			// Keep a reachable in-process destination behind every refusal.
			p := sessionProbe{configure: func(cfg *pgx.ConnConfig) {
				dst := fallbackPeer(t, true)
				cfg.LookupFunc = func(context.Context, string) ([]string, error) { return []string{"192.0.2.1"}, nil }
				dial := cfg.DialFunc
				cfg.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) {
					return dial(ctx, dst.Network(), dst.String())
				}
			}}
			p.refuse(t, db, tc.dsn, c, startTestBudget(t.Context(), c.attempt), tc.want.Error(), 0, 0, 0)
		})
	}
	for _, tc := range []struct {
		key, value string
		want       error
	}{
		{"PGSERVICE", "unexpected", errTarget},
		{"PGOPTIONS", "-csearch_path=other", errConfig},
	} {
		t.Run(tc.key, func(t *testing.T) {
			t.Setenv(tc.key, tc.value)
			if tc.key == "PGSERVICE" {
				t.Setenv("PGSERVICEFILE", filepath.Join(t.TempDir(), "absent"))
				if target, _, err := parseMigrationURL(dsn); target != nil || !errors.Is(err, errTarget) {
					t.Errorf("unexpected service reached pgx configuration: %v", err)
				}
			}
			if cfg, _, err := migrationConfig(dsn); cfg != nil || !errors.Is(err, tc.want) {
				t.Fatalf("environment override passed configuration: %v", err)
			}
		})
	}
	t.Run("addresses", func(t *testing.T) { checkFallback(t, db, false) })
	t.Run("tls", func(t *testing.T) { checkFallback(t, db, true) })
	t.Run("first-query-disconnect", func(t *testing.T) {
		_, c := sessionClaim(t, db)
		var socket net.Conn
		p := sessionProbe{configure: func(cfg *pgx.ConnConfig) {
			dial := cfg.DialFunc
			cfg.DialFunc = func(ctx context.Context, n, a string) (net.Conn, error) {
				raw, err := dial(ctx, n, a)
				socket = raw
				return raw, err
			}
		}, afterConnect: func() { socket.Close() }}
		p.refuse(t, db, dsn, c, startTestBudget(t.Context(), c.attempt), "cutover session query failed", 1, 1, 1)
	})
	t.Run("dial-error", func(t *testing.T) {
		_, c := sessionClaim(t, db)
		p := sessionProbe{configure: func(cfg *pgx.ConnConfig) {
			cfg.LookupFunc = func(context.Context, string) ([]string, error) { return []string{"192.0.2.1"}, nil }
			dial := cfg.DialFunc
			cfg.DialFunc = func(ctx context.Context, n, a string) (net.Conn, error) {
				ctx, cancel := context.WithCancel(ctx)
				cancel()
				_, err := dial(ctx, n, a)
				return nil, errors.Join(err, errors.New("private transport detail"))
			}
		}}
		p.refuse(t, db, dsn, c, startTestBudget(t.Context(), c.attempt), errConnect.Error(), 1, 0, 0)
	})
	t.Run("watchdog", func(t *testing.T) {
		_, c := sessionClaim(t, db)
		before := snapshot(t, db)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var p sessionProbe
		s, err := p.factory().open(dsn, c, startTestBudget(ctx, c.attempt))
		if err != nil {
			t.Fatal(err)
		}
		defer s.close()
		cancel()
		select {
		case <-s.budget.done:
		case <-time.After(timescale.D(10 * time.Second)):
			t.Fatal("watchdog stalled")
		}
		if p.closes.Load() != 1 || p.dials.Load() != 1 || len(p.queries) != 1 {
			t.Fatalf("watchdog dials=%d closes=%d SQL=%d", p.dials.Load(), p.closes.Load(), len(p.queries))
		}
		requireSessionExit(t, db, s)
		before.requireChanges(t, snapshot(t, db))
	})
	t.Run("bounded-close", checkBoundedClose)
	t.Run("connect-canceled", func(t *testing.T) {
		_, c := sessionClaim(t, db)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		p := sessionProbe{configure: func(cfg *pgx.ConnConfig) {
			dial := cfg.DialFunc
			cfg.DialFunc = func(ctx context.Context, n, a string) (net.Conn, error) {
				conn, err := dial(ctx, n, a)
				cancel()
				return conn, err
			}
		}}
		p.refuse(t, db, dsn, c, startTestBudget(ctx, c.attempt), context.Canceled.Error(), 1, 1, 0)
	})
	t.Run("broken-stream", func(t *testing.T) {
		_, c := sessionClaim(t, db)
		before := snapshot(t, db)
		var p sessionProbe
		s, err := p.factory().open(dsn, c, startTestBudget(t.Context(), c.attempt))
		if err != nil {
			t.Fatal(err)
		}
		defer s.close()
		tx, err := s.conn.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if err := s.transport.Close(); err != nil {
			t.Fatal(err)
		}
		_, err = s.before(tx, s.budget.acquiring)
		if err == nil || err.Error() != "cutover wait refresh failed" {
			t.Fatalf("broken connection permitted refresh: %v", err)
		}
		if err := rollbackSession(tx); err == nil || err.Error() != "cutover rollback unconfirmed" {
			t.Fatalf("false rollback: %v", err)
		}
		s.close()
		select {
		case <-s.conn.PgConn().CleanupDone():
		case <-time.After(timescale.D(10 * time.Second)):
			t.Fatal("pgx cleanup stalled")
		}
		requireSessionExit(t, db, s)
		before.requireChanges(t, snapshot(t, db))
		if p.dials.Load() != 1 || p.closes.Load() != 1 || !slices.Equal(p.queries, []string{sessionQuery, "begin", refreshQuery, "rollback"}) {
			t.Fatalf("broken stream: dials=%d closes=%d sql=%v", p.dials.Load(), p.closes.Load(), p.queries)
		}
	})
}

// Move the elapsed reading at a precise protocol boundary. The socket and
// PostgreSQL are real. No test depends on winning a subsecond race.
func checkSessionBudget(t *testing.T, db *fixture) {
	for _, tc := range []struct {
		name          string
		dials, closes int32
		queries       int
		want          error
	}{
		{"before-connect", 0, 0, 0, errAcquisition},
		{"fractional-startup", 0, 0, 0, errWait},
		{"before-dial", 0, 0, 0, errAcquisition},
		{"after-connect", 1, 1, 0, errAcquisition},
		{"after-first-query", 1, 1, 1, errAcquisition},
		{"after-proof", 1, 1, 1, errAcquisition},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := sessionClaim(t, db)
			b := startTestBudget(t.Context(), c.attempt)
			expire := func() { atElapsed(b, c.Acquisition) }
			var p sessionProbe
			verified := 0
			f.owner.afterVerify = func() { verified++ }
			switch tc.name {
			case "before-connect":
				p.configure = func(*pgx.ConnConfig) { expire() }
			case "fractional-startup":
				p.configure = func(*pgx.ConnConfig) { atElapsed(b, c.Acquisition-time.Nanosecond) }
			case "before-dial":
				p.startup = func(map[string]string) { expire() }
			case "after-connect":
				p.afterConnect = expire
			case "after-first-query":
				p.afterQuery = expire
			case "after-proof":
				f.owner.afterVerify = func() { verified++; expire() }
			}
			if tc.name == "before-connect" || tc.name == "fractional-startup" {
				t.Cleanup(func() {
					if p.params != nil {
						t.Error("expired startup entered ConnectConfig")
					}
				})
			}
			p.refuse(t, db, migrationURL(t, db), c, b, tc.want.Error(), tc.dials, tc.closes, tc.queries)
			if (verified == 1) != (tc.name == "after-proof") {
				t.Fatalf("proof reached %d times", verified)
			}
		})
	}
	for _, tc := range []struct {
		name      string
		remaining time.Duration
		after     bool
		want      error
	}{
		{"before-refresh", 0, false, errAcquisition},
		{"fractional-before", time.Nanosecond, false, errWait},
		{"after-refresh", 0, true, errAcquisition},
		{"fractional-after", time.Nanosecond, true, errWait},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, c := sessionClaim(t, db)
			before := snapshot(t, db)
			b := startTestBudget(t.Context(), c.attempt)
			atElapsed(b, 0)
			var p sessionProbe
			s, err := p.factory().open(migrationURL(t, db), c, b)
			if err != nil {
				t.Fatal(err)
			}
			defer s.close()
			expire := func() { atElapsed(b, c.Acquisition-tc.remaining) }
			count := 1
			if tc.after {
				p.afterQuery = expire
				count++
			} else {
				expire()
			}
			w, err := s.before(s.conn, b.acquiring)
			if err == nil {
				_, _ = s.conn.Exec(t.Context(), "SELECT 1")
			}
			s.close()
			requireSessionExit(t, db, s)
			before.requireChanges(t, snapshot(t, db))
			if !errors.Is(err, tc.want) || w.ctx != nil || len(p.queries) != count {
				t.Fatalf("permitted next operation or wrong boundary: %v SQL=%d", err, len(p.queries))
			}
		})
	}
	for _, name := range []string{"no-acquisition", "late-recheck"} {
		t.Run(name, func(t *testing.T) {
			f, c := sessionClaim(t, db)
			before := snapshot(t, db)
			b := startTestBudget(t.Context(), c.attempt)
			atElapsed(b, 0)
			var p sessionProbe
			s, err := p.factory().open(migrationURL(t, db), c, b)
			if err != nil {
				t.Fatal(err)
			}
			defer s.close()
			tx, err := s.conn.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			want, reads, sql := errPhase, int32(0), 2
			if name == "late-recheck" {
				if err := b.acquired(); err != nil {
					t.Fatal(err)
				}
				want, reads, sql = errTotal, 1, 3
				f.owner.afterVerify = func() { atElapsed(b, c.Total) }
			}
			err = s.recheck(tx)
			s.close()
			requireSessionExit(t, db, s)
			before.requireChanges(t, snapshot(t, db))
			if !errors.Is(err, want) || f.auth.reads.Load() != reads || len(p.queries) != sql {
				t.Fatalf("recheck crossed budget: %v reads=%d SQL=%d", err, f.auth.reads.Load(), len(p.queries))
			}
		})
	}
}

// Deliberately never read Terminate. Advance virtual time until the pgx
// context unblocks the write, with a separate escape for a missing bound.
func checkBoundedClose(t *testing.T) {
	cfg, err := pgx.ParseConfig("postgres://owner@127.0.0.1/clone?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 3*teardownLimit)
		defer cancel()
		b := trialBudget(ctx, attempt{Acquisition: 4 * teardownLimit, Total: 5 * teardownLimit})
		defer b.stop()
		s := &ownerSession{budget: b}
		cfg.LookupFunc = func(context.Context, string) ([]string, error) { return []string{"127.0.0.1"}, nil }
		client, peer := net.Pipe()
		defer peer.Close()
		cfg.DialFunc = func(context.Context, string, string) (net.Conn, error) { return client, nil }
		w, err := b.acquiring()
		if err != nil {
			t.Fatal(err)
		}
		if err := s.arm(cfg, w); err != nil {
			t.Fatal(err)
		}
		go func() {
			server := pgproto3.NewBackend(peer, peer)
			if _, err := server.ReceiveStartupMessage(); err != nil {
				return
			}
			server.Send(&pgproto3.AuthenticationOk{})
			server.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
			_ = server.Flush()
		}()
		s.conn, err = pgx.ConnectConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		s.close()
		if d := time.Since(start); d != teardownLimit || !s.conn.IsClosed() {
			t.Fatalf("blocked teardown took %s, want %s", d, teardownLimit)
		}
	})
}
