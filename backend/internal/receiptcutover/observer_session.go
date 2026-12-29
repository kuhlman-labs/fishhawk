package receiptcutover

import (
	"context"
	"errors"
	"net"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// One observer owns the context, transport and timeline until disposal.
// The caller supplies an observer-only parent and verifier. No driver state
// or connection string belongs in the evidence.
type receiptObsSession struct {
	ctx       context.Context
	cancel    context.CancelFunc
	timeline  *receiptObsTimeline
	q         sessionSQL
	closeConn func(context.Context) error
	transport net.Conn
	key       int64
	owner     sessionIdentity
}

// No external error text, URL or nested cause crosses this boundary.
func receiptObsFailure(_ error) error {
	return errors.New("receipt observer unavailable")
}

type receiptObsInterval struct {
	before, after receiptObsBounds
}

// Call synchronously through the final drain. The same boundary covers
// setup, catalog reads and the later readback. Each SQL operation uses the
// original connection directly, in its own autocommit transaction.
func (s *receiptObsSession) receiptObsBracket(call func() error) (receiptObsInterval, error) {
	before, ok := s.timeline.receiptObsStamp()
	if !ok || s.ctx.Err() != nil {
		return receiptObsInterval{}, receiptObsFailure(s.ctx.Err())
	}
	err := call()
	after, ok := s.timeline.receiptObsStamp()
	if err != nil || !ok || s.ctx.Err() != nil {
		return receiptObsInterval{}, receiptObsFailure(err)
	}
	return receiptObsInterval{before, after}, nil
}

func (s *receiptObsSession) receiptObsClose() error {
	s.cancel()
	ctx, cancel := context.WithTimeout(context.Background(), teardownLimit)
	defer cancel()
	var err error
	if s.closeConn != nil {
		err = s.closeConn(ctx)
	}
	// pgx can report closed while asynchronous cleanup is still pending.
	if s.transport != nil {
		if e := s.transport.Close(); !errors.Is(e, net.ErrClosed) {
			err = errors.Join(err, e)
		}
	}
	if err != nil {
		return receiptObsFailure(err)
	}
	return nil
}

// Reuse the integer conversion on a value window, without an owner budget.
func (s *receiptObsSession) receiptObsArm(cfg *pgx.ConnConfig, remaining time.Duration) ([4]int32, error) {
	var waits [4]int32
	params := cfg.RuntimeParams
	for i, name := range waitNames {
		var limit time.Duration
		var err error
		if text, ok := params[name]; ok {
			limit, err = waitCap(text)
			if err != nil {
				return waits, err
			}
		}
		waits[i], err = (budgetWindow{remaining: remaining}).waitMillis(limit)
		if err != nil {
			return waits, err
		}
		params[name] = strconv.Itoa(int(waits[i]))
	}
	params["search_path"] = trustedPath
	params["row_security"] = "off"
	params["default_transaction_isolation"] = "read committed"
	params["default_transaction_read_only"] = "on"
	cfg.Fallbacks = nil
	dial := cfg.DialFunc
	var used atomic.Bool
	cfg.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
		if !used.CompareAndSwap(false, true) {
			return nil, errRedial
		}
		raw, err := dial(ctx, network, address)
		s.transport = raw
		return raw, err
	}
	return waits, nil
}

type receiptObsPrincipal struct{ database, login string }
type receiptObsSettings struct {
	path, security, replication, defaults, isolation string
	waits                                            [4]int32
}

func receiptObsFinite(t pgtype.Timestamptz) bool {
	return t.Valid && t.InfinityModifier == pgtype.Finite && !t.Time.IsZero()
}

func receiptObsAccept(r sessionRow, pid uint32, cfg *pgx.ConnConfig, owner sessionIdentity, waits [4]int32) bool {
	actual := receiptObsPrincipal{r.Database, r.Login}
	settings := receiptObsSettings{r.Path, r.Security, r.Replication, r.DefaultIsolation, r.Isolation, r.Waits}
	return r.PID > 0 && r.PID == pid && r.PID != owner.PID && receiptObsFinite(r.Start) &&
		actual == (receiptObsPrincipal{cfg.Database, cfg.User}) &&
		// S18 assumes the migration-owner login for dormant tests only.
		actual == (receiptObsPrincipal{owner.Database, owner.SessionUser}) &&
		r.Role == r.Login &&
		settings == (receiptObsSettings{trustedPath, "off", "origin", "read committed", "read committed", waits})
}

const receiptObsReadOnly = `SELECT pg_catalog.current_setting('default_transaction_read_only'),
	pg_catalog.current_setting('transaction_read_only')`

type receiptObsFactory struct {
	configure func(*pgx.ConnConfig)
	connect   func(context.Context, *pgx.ConnConfig) (*pgx.Conn, error)
}

func (f receiptObsFactory) receiptObsOpen(parent context.Context, lifetime time.Duration, dsn string, b receiptObsBinding,
	timeline *receiptObsTimeline, verifier ownerVerifier) (*receiptObsSession, error) {
	if verifier == nil {
		return nil, receiptObsFailure(nil)
	}
	ctx, cancel := context.WithTimeout(parent, lifetime)
	s := &receiptObsSession{ctx: ctx, cancel: cancel, timeline: timeline, owner: b.owner}
	if err := f.receiptObsConnect(s, dsn, b.Attempt.Service, verifier); err != nil {
		_ = s.receiptObsClose()
		return nil, err
	}
	return s, nil
}

func (f receiptObsFactory) receiptObsConnect(s *receiptObsSession, dsn, service string, verifier ownerVerifier) error {
	var conn *pgx.Conn
	var cfg *pgx.ConnConfig
	var waits [4]int32
	_, err := s.receiptObsBracket(func() error {
		var err error
		cfg, s.key, err = migrationConfig(dsn)
		if err != nil {
			return err
		}
		if f.configure != nil {
			f.configure(cfg)
		}
		deadline, _ := s.ctx.Deadline()
		waits, err = s.receiptObsArm(cfg, time.Until(deadline))
		if err != nil {
			return err
		}
		if f.connect == nil {
			f.connect = pgx.ConnectConfig
		}
		conn, err = f.connect(s.ctx, cfg)
		if conn != nil {
			s.q, s.closeConn = conn, conn.Close
		}
		return err
	})
	if err != nil {
		return err
	}
	return s.receiptObsVerify(conn, cfg, waits, service, verifier)
}

func (s *receiptObsSession) receiptObsVerify(conn *pgx.Conn, cfg *pgx.ConnConfig, waits [4]int32, service string, verifier ownerVerifier) error {
	pg := conn.PgConn()
	peer := pg.Conn().RemoteAddr()
	var r sessionRow
	_, err := s.receiptObsBracket(func() error {
		var err error
		r, err = readSession(s.ctx, s.q)
		return err
	})
	if err != nil || !receiptObsAccept(r, pg.PID(), cfg, s.owner, waits) {
		return receiptObsFailure(err)
	}
	var flags [2]string
	_, err = s.receiptObsBracket(func() error {
		return s.q.QueryRow(s.ctx, receiptObsReadOnly).Scan(&flags[0], &flags[1])
	})
	if err != nil || flags != [2]string{"on", "on"} {
		return receiptObsFailure(err)
	}
	id := sessionIdentity{peer.Network(), peer.String(), r.Database, r.Login, r.Role, r.PID, r.Start.Time}
	_, err = s.receiptObsBracket(func() error {
		return verifier.VerifyService(s.ctx, service, id)
	})
	return err
}
