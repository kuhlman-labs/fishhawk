package receiptcutover

import (
	"context"
	"errors"
	"math"
	"net"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/golang-migrate/migrate/v4/database"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

// The zero value uses pgx directly. Tests wrap the individual connection's
// dialer and tracer before the one-shot guard is applied.
type sessionFactory struct {
	configure func(*pgx.ConnConfig)
}

// Both the connection and its transaction use the same statement boundary.
type sessionSQL interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

type ownerSession struct {
	claim     claimedAttempt
	budget    *budget
	conn      *pgx.Conn
	transport net.Conn
	key       int64
	identity  sessionIdentity
	server    serverWindow
	caps      [4]time.Duration
	waits     [4]int32
}

var (
	errTarget  = errors.New("ambiguous cutover migration target")
	errConfig  = errors.New("unsupported cutover connection settings")
	errConnect = errors.New("cutover connection failed")
	errRedial  = errors.New("cutover second dial refused")
)

// pgx5 Open uses the URL path (including the slash), CURRENT_SCHEMA
// and its default journal. Require the trusted migration URL to pin public
// explicitly. A default inherited from a role or database cannot be
// reconstructed after overriding search_path in the startup packet.
func parseMigrationURL(dsn string) (*url.URL, string, error) {
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") ||
		u.Fragment != "" || u.RawPath != "" || !strings.HasPrefix(u.Path, "/") ||
		len(u.Path) < 2 || strings.Contains(u.Path[1:], "/") || u.Path == "/." || u.Path == "/.." {
		return nil, "", errTarget
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil || q.Get("search_path") != "public" || os.Getenv("PGSERVICE") != "" {
		return nil, "", errTarget
	}
	for name, values := range q {
		if len(values) != 1 || strings.TrimSpace(name) != name || strings.HasPrefix(name, "x-") ||
			slices.Contains([]string{"database", "dbname", "service", "servicefile", "options"}, name) {
			return nil, "", errTarget
		}
	}
	// Socket URLs carry their one host in the query. A host list, even
	// with identical entries, is not a single destination.
	host := u.Hostname()
	if q.Has("host") {
		if u.Host != "" {
			return nil, "", errTarget
		}
		host = q.Get("host")
	}
	if host == "" || strings.Contains(host, ",") || (u.Port() != "" && q.Has("port")) {
		return nil, "", errTarget
	}
	// pgx keeps literal plus signs. Encode spaces as %20 while leaving
	// escaped plus signs (%2B) and all other escapes intact.
	u.RawQuery = strings.ReplaceAll(q.Encode(), "+", "%20")
	return u, host, nil
}

func migrationConfig(dsn string) (*pgx.ConnConfig, int64, error) {
	u, host, err := parseMigrationURL(dsn)
	if err != nil {
		return nil, 0, err
	}
	cfg, err := pgx.ParseConfig(u.String())
	if err != nil || cfg.Database != u.Path[1:] || cfg.Host != host || cfg.ValidateConnect != nil ||
		cfg.DefaultQueryExecMode == pgx.QueryExecModeSimpleProtocol {
		return nil, 0, errConfig
	}
	// In particular reject PGOPTIONS, role changes and aliases that could
	// compete with the settings below. target_session_attrs can itself
	// execute SQL before our first query (ValidateConnect above).
	for k := range cfg.RuntimeParams {
		switch k {
		case "application_name", "timezone", "search_path", "row_security", "default_transaction_isolation":
		default:
			if !slices.Contains(waitNames, k) {
				return nil, 0, errConfig
			}
		}
	}
	id, err := database.GenerateAdvisoryLockId(u.Path, "public", "schema_migrations")
	if err != nil {
		return nil, 0, errTarget
	}
	key, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return nil, 0, errTarget
	}
	return cfg, key, nil
}

// Same order as the C-collated pg_settings read below.
var waitNames = []string{
	"idle_in_transaction_session_timeout", "idle_session_timeout", "lock_timeout", "statement_timeout",
}

// Accept unambiguous PostgreSQL integer settings. Unknown units, fractions
// and overflow must not silently discard a tighter configured cap.
func waitCap(value string) (time.Duration, error) {
	number := strings.TrimRight(value, "abcdefghijklmnopqrstuvwxyz")
	n, err := strconv.ParseUint(number, 10, 31)
	unit, ok := map[string]uint64{"": 1, "ms": 1, "s": 1000, "min": 60000, "h": 3600000, "d": 86400000}[value[len(number):]]
	if err != nil || !ok || (len(number) > 1 && number[0] == '0') || n*unit > math.MaxInt32 {
		return 0, errConfig
	}
	return time.Duration(n*unit) * time.Millisecond, nil
}

func (s *ownerSession) limits(w budgetWindow) ([4]int32, error) {
	var waits [4]int32
	for i, cap := range s.caps {
		ms, err := w.waitMillis(cap)
		if err != nil {
			return waits, err
		}
		waits[i] = ms
	}
	return waits, nil
}

const trustedPath = "pg_catalog, pg_temp"

func (s *ownerSession) arm(cfg *pgx.ConnConfig, w budgetWindow) error {
	params := cfg.RuntimeParams
	for i, name := range waitNames {
		if text, ok := params[name]; ok {
			cap, err := waitCap(text)
			if err != nil {
				return err
			}
			s.caps[i] = cap
		}
	}
	waits, err := s.limits(w)
	if err != nil {
		return err
	}
	s.waits = waits
	for i, name := range waitNames {
		params[name] = strconv.Itoa(int(waits[i]))
	}
	params["search_path"] = trustedPath
	params["row_security"] = "off"
	// session_replication_role is privileged. Read it back and require
	// origin even on a login that cannot set it.
	cfg.Fallbacks = nil
	dial := cfg.DialFunc
	var used atomic.Bool
	cfg.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
		// Also fences pgconn's asynchronous CancelRequest on a broken stream.
		if !used.CompareAndSwap(false, true) {
			return nil, errRedial
		}
		if _, err := s.budget.acquiring(); err != nil {
			return nil, err
		}
		raw, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		if err := s.budget.bindTransport(raw); err != nil {
			return nil, err
		}
		s.transport = raw
		return raw, nil
	}
	return nil
}

// The caller owns close on success. On failure return the already closed
// session so that known backend evidence survives a refusal.
func (f sessionFactory) open(dsn string, claim claimedAttempt, b *budget) (*ownerSession, error) {
	s := &ownerSession{claim: claim, budget: b}
	if err := f.connect(s, dsn); err != nil {
		s.close()
		return s, err
	}
	return s, nil
}

func (f sessionFactory) connect(s *ownerSession, dsn string) error {
	cfg, key, err := migrationConfig(dsn)
	if err != nil {
		return err
	}
	s.key = key
	if f.configure != nil {
		f.configure(cfg)
	}
	w, err := s.budget.acquiring()
	if err != nil {
		return err
	}
	if err := s.arm(cfg, w); err != nil {
		return err
	}
	ctx, cancel := w.callContext()
	defer cancel()
	s.conn, err = pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		// A canceled first dial can also cause pgx to try another address.
		// Preserve the original cause across that refused fallback.
		if _, cause := s.budget.acquiring(); cause != nil {
			return cause
		}
		if errors.Is(err, errRedial) {
			return errRedial
		}
		return errConnect
	}
	pg := s.conn.PgConn()
	peer := pg.Conn().RemoteAddr()
	s.identity = sessionIdentity{Network: peer.Network(), Peer: peer.String(), PID: pg.PID()}
	w, err = s.budget.acquiring()
	if err != nil {
		return err
	}
	first, done := w.callContext()
	defer done()
	row, err := readSession(first, s.conn)
	if err != nil {
		return err
	}
	s.identity.Database, s.identity.SessionUser, s.identity.CurrentUser = row.Database, row.Login, row.Role
	s.identity.BackendStart = row.Start.Time
	if err := s.check(row); err != nil {
		return err
	}
	s.server, err = s.budget.serverCutoff(row.Now)
	if err != nil {
		return err
	}
	if err := s.claim.verifyService(first, s.identity); err != nil {
		return err
	}
	_, err = s.budget.acquiring()
	return err
}

type sessionRow struct {
	PID                         uint32
	Start, Now                  pgtype.Timestamptz
	Database, Login, Role       string
	Path, Security, Replication string
	DefaultIsolation, Isolation string
	Waits                       [4]int32
}

const sessionQuery = `SELECT pg_catalog.pg_backend_pid(), a.backend_start, pg_catalog.clock_timestamp(),
	pg_catalog.current_database(), session_user, current_user,
	pg_catalog.current_setting('search_path'), pg_catalog.current_setting('row_security'),
	pg_catalog.current_setting('session_replication_role'),
	pg_catalog.current_setting('default_transaction_isolation'), pg_catalog.current_setting('transaction_isolation'),
	(SELECT pg_catalog.array_agg(setting::integer ORDER BY name COLLATE "C")
	 FROM pg_catalog.pg_settings WHERE name IN ('idle_in_transaction_session_timeout',
	 'idle_session_timeout','lock_timeout','statement_timeout'))
	FROM pg_catalog.pg_stat_activity a WHERE a.pid=pg_catalog.pg_backend_pid()`

func readSession(ctx context.Context, q sessionSQL) (sessionRow, error) {
	rows, err := q.Query(ctx, sessionQuery)
	if err != nil {
		return sessionRow{}, errors.New("cutover session query failed")
	}
	row, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[sessionRow])
	if err != nil {
		return sessionRow{}, errors.New("expected one readable cutover session")
	}
	return row, nil
}

func (s *ownerSession) check(r sessionRow) error {
	id := s.identity
	cfg := s.conn.Config()
	switch {
	case r.PID == 0 || r.PID != id.PID:
		return errors.New("cutover handshake PID mismatch")
	case !r.Start.Valid || r.Start.InfinityModifier != pgtype.Finite || r.Start.Time.IsZero() || !r.Start.Time.Equal(id.BackendStart):
		return errors.New("invalid cutover backend start")
	case r.Database != cfg.Database:
		return errors.New("cutover database mismatch")
	case r.Login != cfg.User || r.Role != r.Login:
		return errors.New("cutover owner mismatch")
	case r.Path != trustedPath || r.Security != "off" || r.Replication != "origin":
		return errors.New("unsafe cutover session settings")
	case r.DefaultIsolation != "read committed" || r.Isolation != "read committed":
		return errors.New("cutover requires read committed")
	case r.Waits != s.waits:
		return errors.New("cutover wait settings mismatch")
	}
	return nil
}

// Re-read on the locked transaction before trusting the initial proof.
// Do not repair a changed setting before checking it.
func (s *ownerSession) recheck(tx pgx.Tx) error {
	if tx.Conn() != s.conn {
		return errors.New("different cutover transaction connection")
	}
	w, err := s.budget.installing()
	if err != nil {
		return err
	}
	ctx, cancel := w.callContext()
	defer cancel()
	row, err := readSession(ctx, tx)
	if err != nil {
		return err
	}
	if err := s.check(row); err != nil {
		return err
	}
	// Tighten the observation floor on the locked session without
	// granting any more time than the startup sample allowed.
	now := row.Now
	if !now.Valid || now.InfinityModifier != pgtype.Finite ||
		now.Time.Before(s.server.sample) || !now.Time.Before(s.server.cutoff) {
		return errServerTime
	}
	s.server.sample = now.Time
	if err := s.claim.recheck(ctx, s.identity); err != nil {
		return err
	}
	_, err = s.budget.installing()
	return err
}

const refreshQuery = `SELECT
	pg_catalog.set_config('idle_in_transaction_session_timeout',$1,false),
	pg_catalog.set_config('idle_session_timeout',$2,false),
	pg_catalog.set_config('lock_timeout',$3,false),
	pg_catalog.set_config('statement_timeout',$4,false)`

// Refresh before each statement, including acquisition outside BEGIN.
// Charge the refresh itself before handing out the actual call context.
// The caller samples its phase again on return from the statement.
func (s *ownerSession) before(q sessionSQL, phase func() (budgetWindow, error)) (budgetWindow, error) {
	w, err := phase()
	if err != nil {
		return budgetWindow{}, err
	}
	waits, err := s.limits(w)
	if err != nil {
		return budgetWindow{}, err
	}
	ctx, cancel := w.callContext()
	defer cancel()
	if _, err := q.Exec(ctx, refreshQuery, strconv.Itoa(int(waits[0])), strconv.Itoa(int(waits[1])),
		strconv.Itoa(int(waits[2])), strconv.Itoa(int(waits[3]))); err != nil {
		return budgetWindow{}, errors.New("cutover wait refresh failed")
	}
	s.waits = waits
	w, err = phase()
	if err != nil {
		return budgetWindow{}, err
	}
	if _, err := w.waitMillis(0); err != nil {
		return budgetWindow{}, err
	}
	return w, nil
}

// Only teardown may use an independent context. Never extend a statement
// or COMMIT. Keep the watchdog armed through the COMMIT reply.
const teardownLimit = 5 * time.Second

func rollbackSession(tx pgx.Tx) error {
	ctx, cancel := context.WithTimeout(context.Background(), teardownLimit)
	defer cancel()
	if err := tx.Rollback(ctx); err != nil {
		return errors.New("cutover rollback unconfirmed")
	}
	return nil
}

func (s *ownerSession) close() {
	defer s.budget.stop()
	if s.conn != nil {
		ctx, cancel := context.WithTimeout(context.Background(), teardownLimit)
		defer cancel()
		_ = s.conn.Close(ctx)
	}
	// pgx can mark a broken connection closed before asyncClose finishes.
	if s.transport != nil {
		_ = s.transport.Close()
	}
}
