package receiptcutover

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

type receiptObsInput struct {
	underlying func() clockSample
	first      *clockSample // already sampled at handoff
}

func receiptObsLiveClock(start time.Time, input ...receiptObsInput) receiptObsClock {
	var in receiptObsInput
	if len(input) != 0 {
		in = input[0]
	}
	origin := clockSample{start, start.Round(0), true}
	project := newTestReader(in.underlying, &origin)
	var sequence uint64
	return receiptObsClock{
		origin: receiptObsSample{origin, 0, time.Millisecond, true, true},
		read: func() receiptObsSample {
			sequence++
			if sequence == 1 && in.first != nil {
				return receiptObsSample{*in.first, sequence, time.Millisecond, true, true}
			}
			return receiptObsSample{project(), sequence, time.Millisecond, true, true}
		},
		covered: true, maxGap: timescale.D(4 * time.Second),
	}
}

func receiptObsLiveTimeline(t *testing.T) *receiptObsTimeline {
	t.Helper()
	now := time.Now()
	return receiptObsRequireTimeline(t, now, receiptObsLiveClock(now))
}

type receiptObsProof struct {
	testOwner
	calls    int
	got      sessionIdentity
	deadline time.Time
}

func (v *receiptObsProof) VerifyService(ctx context.Context, service string, id sessionIdentity) error {
	v.calls++
	v.got = id
	v.deadline, _ = ctx.Deadline()
	return v.testOwner.VerifyService(ctx, service, id)
}

func receiptObsTestProof(db *fixture) *receiptObsProof {
	return &receiptObsProof{testOwner: testOwner{reader: db.reader, history: cleanHistory("primary EU")}}
}

func receiptObsTestBinding(t *testing.T, c *pgx.Conn) receiptObsBinding {
	t.Helper()
	id, err := fixtureSession(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	return receiptObsBinding{reservation: reservation{Attempt: attempt{Service: "primary EU"}}, owner: id, started: time.Now()}
}

func receiptObsTestOpen(t *testing.T, db *fixture, owner sessionIdentity, p *sessionProbe) *receiptObsSession {
	t.Helper()
	s, err := (receiptObsFactory{configure: p.factory().configure}).receiptObsOpen(t.Context(), timescale.D(12*time.Second), migrationURL(t, db),
		receiptObsBinding{reservation: reservation{Attempt: attempt{Service: "primary EU"}}, owner: owner}, receiptObsLiveTimeline(t), receiptObsTestProof(db))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.receiptObsClose(); err != nil {
			t.Error(err)
		}
	})
	return s
}

type receiptObsFlags struct {
	login, super, createDB, createRole, replication, bypassRLS, readAllStats bool
}

type receiptObsProfile struct {
	user, network string
	version       int
	flags         receiptObsFlags
}

// Match postgres/role_fixture_test.go. A supplied external service is
// never counted as a bootstrap or runner profile.
func (p receiptObsProfile) matches(route string, peer receiptObsActivity, owner sessionIdentity) bool {
	if !peer.present || peer.backend.pid != owner.PID || !peer.backend.start.Equal(owner.BackendStart) || peer.backend.login != owner.SessionUser {
		return false
	}
	if route == "external" {
		f := p.flags
		return p.version >= 160000 && f.login && f.createDB && f.createRole && (f.super || f.bypassRLS)
	}
	want := receiptObsProfile{"fishhawk", "unix", 160016, receiptObsFlags{login: true, createDB: true, createRole: true, bypassRLS: true}}
	if route == "bootstrap" {
		want.network = "tcp"
		want.flags.super, want.flags.replication, want.flags.readAllStats = true, true, true
	}
	return p == want
}

func receiptObsProfileTest(t *testing.T, s *receiptObsSession, c *pgx.Conn) {
	route := "bootstrap"
	if os.Getenv("FISHHAWK_GATE_CONTAINER") == "1" {
		route = "gate"
	} else if os.Getenv("FISHHAWK_TEST_PG_URL") != "" {
		route = "external"
	}
	p := receiptObsProfile{network: c.PgConn().Conn().RemoteAddr().Network()}
	f := &p.flags
	err := c.QueryRow(s.ctx, `SELECT session_user, current_setting('server_version_num')::int,
		rolcanlogin, rolsuper, rolcreatedb, rolcreaterole, rolreplication, rolbypassrls,
		pg_catalog.pg_has_role(current_user,'pg_read_all_stats','USAGE')
		FROM pg_catalog.pg_roles WHERE rolname=current_user`).Scan(&p.user, &p.version,
		&f.login, &f.super, &f.createDB, &f.createRole, &f.replication, &f.bypassRLS, &f.readAllStats)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("route=%s server_version_num=%d login=%q flags=%+v network=%s", route, p.version, p.user, p.flags, p.network)
	oid := value[uint32](t, c, "SELECT oid FROM pg_database WHERE datname=current_database()")
	peer, _, err := s.receiptObsActivity(oid)
	if err != nil || !p.matches(route, peer, s.owner) {
		t.Fatalf("profile or owner visibility failed: peer=%+v err=%v", peer, err)
	}
	t.Logf("live owner pid=%d backend_start=%s observer=%d", peer.backend.pid, peer.backend.start, c.PgConn().PID())
}

func TestObserverSession(t *testing.T) {
	t.Run("missing-verifier", func(t *testing.T) {
		var connects int
		f := receiptObsFactory{connect: func(context.Context, *pgx.ConnConfig) (*pgx.Conn, error) {
			connects++
			return nil, errors.New("unexpected connect")
		}}
		got, err := f.receiptObsOpen(t.Context(), timescale.D(time.Second), "postgres://owner@127.0.0.1/db?search_path=public", receiptObsBinding{}, receiptObsLiveTimeline(t), nil)
		if got != nil || err == nil || connects != 0 {
			t.Errorf("missing verifier connects=%d", connects)
		}
	})
	t.Run("identity", receiptObsIdentityTest)
	t.Run("profile-guards", receiptObsProfileGuards)
	t.Run("clock", receiptObsClockTest)
	t.Run("interrupted", receiptObsInterrupted)
	t.Run("startup", receiptObsStartup)
	db := newFixture(t)
	b := receiptObsTestBinding(t, db.writer)
	life := timescale.D(12 * time.Second)
	dsn := migrationURL(t, db, "lock_timeout", "2s", "statement_timeout", "1d", "default_transaction_isolation", "serializable")
	t.Run("profile", func(t *testing.T) {
		p := &sessionProbe{}
		proof := receiptObsTestProof(db)
		f := receiptObsFactory{configure: p.factory().configure}
		configure := f.configure
		f.configure = func(cfg *pgx.ConnConfig) {
			configure(cfg)
			cfg.Fallbacks = []*pgconn.FallbackConfig{{Host: cfg.Host, Port: cfg.Port}}
		}
		begin := time.Now()
		f.connect = func(ctx context.Context, cfg *pgx.ConnConfig) (*pgx.Conn, error) {
			d, ok := ctx.Deadline()
			if !ok || d.Before(begin.Add(life)) || d.After(time.Now().Add(life)) {
				t.Fatalf("connect deadline finite=%t remaining=%s", ok, time.Until(d))
			}
			if len(cfg.Fallbacks) != 0 {
				t.Fatalf("fallbacks=%d", len(cfg.Fallbacks))
			}
			params := cfg.RuntimeParams
			for k, want := range map[string]string{"search_path": trustedPath, "row_security": "off", "default_transaction_read_only": "on", "default_transaction_isolation": "read committed", "lock_timeout": "2000"} {
				if params[k] != want {
					t.Fatalf("startup %s=%q want %q", k, params[k], want)
				}
			}
			for _, k := range []string{"statement_timeout", "idle_session_timeout", "idle_in_transaction_session_timeout"} {
				ms, _ := strconv.Atoi(params[k])
				if ms <= 0 || params[k] != params["statement_timeout"] || time.Duration(ms)*time.Millisecond > life {
					t.Fatalf("%s=%d", k, ms)
				}
			}
			return pgx.ConnectConfig(ctx, cfg)
		}
		timeline := receiptObsLiveTimeline(t)
		s, err := f.receiptObsOpen(t.Context(), life, dsn, b, timeline, proof)
		if err != nil {
			t.Fatalf("setup error=%v queries=%d proofs=%d", err, len(p.queries), proof.calls)
		}
		c := s.q.(*pgx.Conn)
		defer closeSession(t, c)
		d, _ := s.ctx.Deadline()
		if !slices.Equal(p.queries, []string{sessionQuery, receiptObsReadOnly}) || !slices.Equal(p.deadlines, []time.Time{d, d}) || proof.calls != 1 || proof.deadline != d || timeline.last.sequence != 8 {
			t.Fatalf("setup queries=%d deadlines=%v proofs=%d stamps=%d", len(p.queries), p.deadlines, proof.calls, timeline.last.sequence)
		}
		actual, err := fixtureSession(t.Context(), c)
		if err != nil || actual != proof.got || actual.PID == b.owner.PID {
			t.Fatalf("proof identity=%+v actual=%+v err=%v", proof.got, actual, err)
		}
		receiptObsProfileTest(t, s, c)
		receiptObsVerifyFaults(t, s, c, proof)
		_, release := peerTransaction(t, db.writer)
		execSQL(t, db.writer, "LOCK TABLE ONLY public.runs IN SHARE ROW EXCLUSIVE MODE")
		want := expectedLocks(t, db)[2]
		s.cancel()
		before := len(p.queries)
		if _, err := s.receiptObsCheck(); err == nil || len(p.queries) != before {
			t.Fatalf("canceled check err=%v new queries=%d", err, len(p.queries)-before)
		}
		requireLocks(t, db.reader, b.owner.PID, want)
		release()
		if err := s.receiptObsClose(); err != nil || !c.IsClosed() || p.closes.Load() != 1 || p.dials.Load() != 1 {
			t.Fatalf("close=%v closed=%t canceled=%v closes=%d dials=%d", err, c.IsClosed(), s.ctx.Err(), p.closes.Load(), p.dials.Load())
		}
	})
	t.Run("one-dial", func(t *testing.T) {
		cfg, _, err := migrationConfig(dsn)
		if err != nil {
			t.Fatal(err)
		}
		p := &sessionProbe{}
		p.factory().configure(cfg)
		s := &receiptObsSession{}
		if _, err := s.receiptObsArm(cfg, life); err != nil {
			t.Fatal(err)
		}
		network, address := pgconn.NetworkAddress(cfg.Host, cfg.Port)
		ctx, cancel := context.WithTimeout(t.Context(), life)
		defer cancel()
		c, err := cfg.DialFunc(ctx, network, address)
		if err != nil {
			t.Fatal("first physical dial failed")
		}
		defer c.Close()
		second, err := cfg.DialFunc(ctx, network, address)
		if second != nil {
			second.Close()
		}
		if !errors.Is(err, errRedial) || p.dials.Load() != 1 {
			t.Fatalf("physical dials=%d refused=%t", p.dials.Load(), errors.Is(err, errRedial))
		}
	})
	t.Run("refusals", func(t *testing.T) {
		other := &fixture{dsn: pgtest.NewURL(t)}
		other.writer = other.connect(t)
		foreign := receiptObsTestBinding(t, other.writer)
		for _, tc := range []struct {
			name, dsn              string
			binding                receiptObsBinding
			dials, queries, proofs int
		}{
			{"config", migrationURL(t, db, "search_path", "pg_catalog"), b, 0, 0, 0},
			{"wait", migrationURL(t, db, "lock_timeout", "1.5s"), b, 0, 0, 0},
			{"partial", dsn, b, 1, 0, 0},
			{"foreign-owner", migrationURL(t, other), b, 1, 1, 0},
			{"same-label", migrationURL(t, other), foreign, 1, 2, 1},
			{"canceled-proof", dsn, b, 1, 2, 1},
			{"wrong-peer", dsn, b, 1, 2, 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				p := &sessionProbe{}
				f := receiptObsFactory{configure: p.factory().configure}
				v := receiptObsTestProof(db)
				if tc.name == "canceled-proof" {
					v.afterVerify = cancel
				}
				if tc.name == "wrong-peer" {
					p.configure = func(cfg *pgx.ConnConfig) {
						dial := cfg.DialFunc
						cfg.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
							c, err := dial(ctx, network, address)
							if err != nil {
								return nil, err
							}
							return receiptObsWrongPeer{c}, nil
						}
					}
				}
				var opened *pgx.Conn
				f.connect = func(ctx context.Context, cfg *pgx.ConnConfig) (*pgx.Conn, error) {
					c, err := pgx.ConnectConfig(ctx, cfg)
					opened = c
					if err == nil && tc.name == "partial" {
						return c, errors.New("private dial detail")
					}
					return c, err
				}
				s, err := f.receiptObsOpen(ctx, life, tc.dsn, tc.binding, receiptObsLiveTimeline(t), v)
				if opened != nil {
					defer closeSession(t, opened)
				}
				if s != nil || err == nil || int(p.dials.Load()) != tc.dials || int(p.closes.Load()) != tc.dials || len(p.queries) != tc.queries || v.calls != tc.proofs || (opened != nil && !opened.IsClosed()) {
					t.Fatalf("accepted=%t dials=%d closes=%d queries=%d proofs=%d pgxClosed=%t", s != nil, p.dials.Load(), p.closes.Load(), len(p.queries), v.calls, opened != nil && opened.IsClosed())
				}
			})
		}
	})
}

func receiptObsIdentityTest(t *testing.T) {
	cfg := &pgx.ConnConfig{}
	cfg.Database, cfg.User = "db", "login"
	id := sessionIdentity{Database: "db", SessionUser: "login", PID: 11}
	good := sessionRow{PID: 12, Start: pgtype.Timestamptz{Time: time.Now(), Valid: true}, Database: "db", Login: "login", Role: "login",
		Path: trustedPath, Security: "off", Replication: "origin", DefaultIsolation: "read committed", Isolation: "read committed", Waits: [4]int32{1, 2, 3, 4}}
	if !receiptObsAccept(good, 12, cfg, id, good.Waits) {
		t.Fatal("valid session refused")
	}
	for _, name := range []string{"zero", "handshake", "self", "invalid", "infinite", "zero-start", "config-db", "config-user", "owner-db", "owner-user", "role", "path", "security", "replication", "default", "isolation", "wait0", "wait1", "wait2", "wait3"} {
		t.Run(name, func(t *testing.T) {
			r, pid, c, owner := good, good.PID, *cfg, id
			switch name {
			case "zero":
				r.PID, pid = 0, 0
			case "handshake":
				pid++
			case "self":
				owner.PID = pid
			case "invalid":
				r.Start.Valid = false
			case "infinite":
				r.Start.InfinityModifier = pgtype.Infinity
			case "zero-start":
				r.Start.Time = time.Time{}
			case "config-db":
				c.Database += "x"
			case "config-user":
				c.User += "x"
			case "owner-db":
				owner.Database += "x"
			case "owner-user":
				owner.SessionUser += "x"
			case "role":
				r.Role += "x"
			case "path":
				r.Path = "public"
			case "security":
				r.Security = "on"
			case "replication":
				r.Replication = "replica"
			case "default":
				r.DefaultIsolation = "serializable"
			case "isolation":
				r.Isolation = "repeatable read"
			default:
				r.Waits[name[4]-'0']++
			}
			if receiptObsAccept(r, pid, &c, owner, good.Waits) {
				t.Errorf("accepted %s", name)
			}
		})
	}
}

func receiptObsStartup(t *testing.T) {
	for _, tc := range []struct {
		remaining time.Duration
		cap       string
		want      [4]int32
		err       error
	}{
		{time.Millisecond - 1, "1s", [4]int32{}, errWait},
		{time.Second, "bad", [4]int32{}, errConfig},
		{2001*time.Millisecond + 999*time.Microsecond, "1s", [4]int32{1000, 2001, 2001, 2001}, nil},
	} {
		cfg := &pgx.ConnConfig{}
		cfg.RuntimeParams = map[string]string{waitNames[0]: tc.cap, waitNames[1]: "1d", waitNames[2]: "0"}
		got, err := (&receiptObsSession{}).receiptObsArm(cfg, tc.remaining)
		if got != tc.want || !errors.Is(err, tc.err) {
			t.Errorf("remaining=%s cap=%q waits=%v err=%v", tc.remaining, tc.cap, got, err)
		}
	}
}

func receiptObsProfileGuards(t *testing.T) {
	id := sessionIdentity{PID: 10, SessionUser: "fishhawk", BackendStart: time.Now()}
	peer := receiptObsActivity{present: true, backend: receiptObsBackend{pid: 10, start: id.BackendStart, login: "fishhawk"}}
	gate := receiptObsProfile{"fishhawk", "unix", 160016, receiptObsFlags{true, false, true, true, false, true, false}}
	bootstrap := receiptObsProfile{"fishhawk", "tcp", 160016, receiptObsFlags{true, true, true, true, true, true, true}}
	external := gate
	external.version = 170000
	external.flags.super, external.flags.bypassRLS = true, false
	if !external.matches("external", peer, id) || external.matches("gate", peer, id) || external.matches("bootstrap", peer, id) {
		t.Fatal("external superuser misclassified")
	}
	for route, profile := range map[string]receiptObsProfile{"bootstrap": bootstrap, "gate": gate, "external": gate} {
		if !profile.matches(route, peer, id) {
			t.Fatalf("rejected %s", route)
		}
		for _, defect := range []string{"absent", "pid", "start", "login", "flags", "version", "transport", "principal", "cannot-login", "no-create-role", "no-bypass"} {
			p, a := profile, peer
			switch defect {
			case "absent":
				a.present = false
			case "pid":
				a.backend.pid++
			case "start":
				a.backend.start = time.Time{}
			case "login":
				a.backend.login += "x"
			case "flags":
				switch route {
				case "gate":
					p.flags = bootstrap.flags
				case "bootstrap":
					p.flags = gate.flags
				default:
					p.flags.createDB = false
				}
			case "cannot-login":
				p.flags.login = false
			case "no-create-role":
				p.flags.createRole = false
			case "no-bypass":
				p.flags.bypassRLS = false
			case "version":
				p.version = 150000
			case "transport", "principal":
				if route == "external" {
					continue
				}
				if defect == "transport" {
					p.network += "x"
				} else {
					p.user += "x"
				}
			}
			if p.matches(route, a, id) {
				t.Errorf("accepted %s %s", route, defect)
			}
		}
	}
}

type receiptObsFaultSQL struct {
	sessionSQL
	fault string
	calls int
}

func (q *receiptObsFaultSQL) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	q.calls++
	if q.fault == "session" {
		return nil, errors.New("private session detail")
	}
	if q.fault == "wrong-role" {
		sql = strings.Replace(sql, "current_user", "'other'", 1)
	}
	return q.sessionSQL.Query(ctx, sql, args...)
}

func (q *receiptObsFaultSQL) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	q.calls++
	switch q.fault {
	case "default-off":
		sql = "SELECT 'off','on'"
	case "current-off":
		sql = "SELECT 'on','off'"
	case "read-error":
		return receiptObsTrailingError{}
	}
	return q.sessionSQL.QueryRow(ctx, sql, args...)
}

type receiptObsTrailingError struct{}

func (receiptObsTrailingError) Scan(dest ...any) error {
	*dest[0].(*string), *dest[1].(*string) = "on", "on"
	return errors.New("trailing read-only error")
}

func receiptObsVerifyFaults(t *testing.T, s *receiptObsSession, c *pgx.Conn, proof *receiptObsProof) {
	t.Helper()
	row, err := readSession(s.ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	for _, fault := range []string{"session", "wrong-role", "default-off", "current-off", "read-error", "session-clock", "session-cancel"} {
		q := &receiptObsFaultSQL{sessionSQL: c, fault: fault}
		trial := *s
		trial.q = q
		want := 2
		if fault == "session" || fault == "wrong-role" || fault == "session-clock" || fault == "session-cancel" {
			want = 1
		}
		trial.timeline = receiptObsLiveTimeline(t)
		ctx, cancel := context.WithCancel(s.ctx)
		trial.ctx = ctx
		if fault == "session-clock" || fault == "session-cancel" {
			read := trial.timeline.read
			trial.timeline.read = func() receiptObsSample {
				sample := read()
				if sample.sequence == 2 {
					if fault == "session-clock" {
						sample.present = false
					} else {
						cancel()
					}
				}
				return sample
			}
		}
		err := trial.receiptObsVerify(c, c.Config(), row.Waits, "primary EU", proof)
		cancel()
		if err == nil || q.calls != want || proof.calls != 1 || trial.timeline.last.sequence != uint64(want*2) {
			t.Errorf("%s accepted=%t queries=%d proofs=%d stamps=%d", fault, err == nil, q.calls, proof.calls, trial.timeline.last.sequence)
		}
	}
}

func receiptObsClockTest(t *testing.T) {
	ctx, cancelBase := context.WithCancel(t.Context())
	defer cancelBase()
	s := receiptObsSession{ctx: ctx, cancel: cancelBase}
	if err := s.receiptObsClose(); err != nil || ctx.Err() == nil {
		t.Errorf("close err=%v canceled=%v", err, ctx.Err())
	}

	for _, fault := range []string{"before", "after", "cancel", "healthy"} {
		ctx, cancel := context.WithCancel(t.Context())
		start := time.Now()
		clock := receiptObsLiveClock(start)
		n, calls := 0, 0
		clock.read = func() receiptObsSample {
			n++
			now := start.Add(time.Duration(n) * time.Millisecond)
			valid := (n != 1 || fault != "before") && (n != 2 || fault != "after")
			return receiptObsSample{clockSample{now, now.Round(0), true}, uint64(n), 0, valid, true}
		}
		clock.origin.errorBound = 0
		s := receiptObsSession{ctx: ctx, timeline: receiptObsRequireTimeline(t, start, clock)}
		if fault == "cancel" {
			cancel()
		}
		span, err := s.receiptObsBracket(func() error { calls++; return nil })
		cancel()
		if fault == "healthy" {
			if err != nil || span.before.lower != time.Millisecond || span.after.upper != 2*time.Millisecond {
				t.Fatalf("healthy span=%+v err=%v", span, err)
			}
		} else if err == nil || span != (receiptObsInterval{}) || (calls == 1) != (fault == "after") {
			t.Errorf("%s calls=%d span=%+v err=%v", fault, calls, span, err)
		}
	}
}

// Let pgx mark the connection closed and stall its asynchronous Terminate
// on a pipe with no reader. Only the observer can dispose the socket now.
func receiptObsInterrupted(t *testing.T) {
	cfg, err := pgx.ParseConfig("postgres://owner@127.0.0.1/clone?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	// synctest omits the monotonic reading. Supply a fixed, certain sample
	// from outside the bubble for this transport-only exercise.
	origin := time.Now()
	clock := receiptObsLiveClock(origin)
	next := clock.origin
	clock.read = func() receiptObsSample { next.sequence++; return next }
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 3*teardownLimit)
		defer cancel()
		s := &receiptObsSession{ctx: ctx, cancel: cancel, timeline: receiptObsRequireTimeline(t, origin, clock)}
		client, peer := net.Pipe()
		defer peer.Close()
		cfg.LookupFunc = func(context.Context, string) ([]string, error) { return []string{"127.0.0.1"}, nil }
		cfg.DialFunc = func(context.Context, string, string) (net.Conn, error) { return client, nil }
		p := &sessionProbe{}
		p.factory().configure(cfg)
		if _, err := s.receiptObsArm(cfg, teardownLimit); err != nil {
			t.Fatal(err)
		}
		go func() {
			server := pgproto3.NewBackend(peer, peer)
			if _, err := server.ReceiveStartupMessage(); err != nil {
				return
			}
			server.Send(&pgproto3.AuthenticationOk{})
			server.Send(&pgproto3.BackendKeyData{ProcessID: 1, SecretKey: []byte{1, 2, 3, 4}})
			server.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
			_ = server.Flush()
			_, _ = server.Receive()
			cancel()
		}()
		c, err := pgx.ConnectConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		s.q, s.closeConn = c, c.Close
		_, err = s.receiptObsLocks()
		synctest.Wait()
		if err == nil || !c.IsClosed() || p.closes.Load() != 0 {
			t.Fatalf("interruption err=%v closed=%t sockets closed=%d", err, c.IsClosed(), p.closes.Load())
		}
		start := time.Now()
		_ = s.receiptObsClose()
		if p.closes.Load() != 1 || p.dials.Load() != 1 || time.Since(start) > teardownLimit {
			t.Fatalf("interrupted closes=%d dials=%d", p.closes.Load(), p.dials.Load())
		}
		select {
		case <-c.PgConn().CleanupDone():
		case <-time.After(teardownLimit):
			t.Fatal("async close survived disposal")
		}
	})
}

func TestObserverRedaction(t *testing.T) {
	db := &fixture{dsn: pgtest.NewURL(t)}
	b := receiptObsTestBinding(t, db.connect(t))
	dsn := migrationURL(t, db)
	var logs bytes.Buffer
	old := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(old)
	for _, stage := range []string{"parse", "dial", "verifier", "query", "scan", "stream", "close", "transport"} {
		for _, marker := range []string{"postgres://dummy@invalid/" + stage, "password-marker-" + stage} {
			cause := errors.New(marker)
			ctx, cancel := context.WithCancel(t.Context())
			s := receiptObsSession{ctx: ctx, cancel: cancel, timeline: receiptObsLiveTimeline(t)}
			var err error
			switch stage {
			case "close":
				cancel()
				s.closeConn = func(closeCtx context.Context) error {
					d, ok := closeCtx.Deadline()
					if !ok || time.Until(d) > teardownLimit || closeCtx.Err() != nil {
						t.Errorf("unbounded or canceled disposal: finite=%t err=%v", ok, closeCtx.Err())
					}
					return cause
				}
				err = s.receiptObsClose()
			case "transport":
				s.transport = receiptObsBadClose{err: cause}
				err = s.receiptObsClose()
			case "query", "scan", "stream":
				q := &receiptObsZeroSQL{stage: stage, cause: cause}
				s.q = q
				var locks []receiptObsLock
				locks, err = s.receiptObsLocks()
				if locks != nil {
					t.Errorf("%s returned locks=%v", stage, locks)
				}
			case "parse", "dial":
				f := receiptObsFactory{connect: func(context.Context, *pgx.ConnConfig) (*pgx.Conn, error) { return nil, cause }}
				dsn := "postgres://owner@127.0.0.1/db?search_path=public"
				if stage == "parse" {
					dsn = marker + "%XX"
				}
				var got *receiptObsSession
				got, err = f.receiptObsOpen(ctx, time.Second, dsn, receiptObsBinding{}, s.timeline, &receiptObsReject{cause: cause})
				if got != nil {
					t.Errorf("%s returned session", stage)
				}
			case "verifier":
				v := receiptObsReject{cause: cause}
				var got *receiptObsSession
				got, err = (receiptObsFactory{}).receiptObsOpen(ctx, timescale.D(12*time.Second), dsn, b, s.timeline, &v)
				if got != nil || v.calls != 1 {
					t.Errorf("verifier calls=%d returned session=%t", v.calls, got != nil)
				}
			}
			cancel()
			if err == nil || err.Error() != "receipt observer unavailable" || errors.Unwrap(err) != nil || errors.Is(err, cause) ||
				strings.Contains(fmt.Sprintf("%+v %#v %s", err, err, &logs), marker) {
				t.Errorf("%s leaked cause=%t diagnostic=%v", stage, errors.Is(err, cause), err)
			}
		}
	}
}

type receiptObsReject struct {
	ownerVerifier
	cause error
	calls int
}

func (v *receiptObsReject) VerifyService(context.Context, string, sessionIdentity) error {
	v.calls++
	return v.cause
}

type receiptObsBadClose struct {
	net.Conn
	err error
}

func (c receiptObsBadClose) Close() error { return c.err }

type receiptObsZeroSQL struct {
	sessionSQL
	stage string
	cause error
}

func (q *receiptObsZeroSQL) Query(context.Context, string, ...any) (pgx.Rows, error) {
	rows := &receiptObsZero{}
	switch q.stage {
	case "query":
		return rows, q.cause
	case "scan":
		rows.scan = q.cause
	case "stream":
		rows.stream = q.cause
	}
	return rows, nil
}

type receiptObsWrongPeer struct{ net.Conn }

func (c receiptObsWrongPeer) RemoteAddr() net.Addr {
	return &net.UnixAddr{Net: c.Conn.RemoteAddr().Network(), Name: "wrong peer"}
}
