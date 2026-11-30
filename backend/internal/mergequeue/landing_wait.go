package mergequeue

// landing_wait.go is the enqueue-to-landing wait read behind ADR-150 D8's
// queue-read wait metric (#5651). README.md § "Queue read surface (D8)" is
// the contract.

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// LandingWaitReader is the enqueue-to-landing wait read (ADR-150 D8): a
// separate capability like EjectionReader, so every existing fake keeps
// compiling and a caller without it degrades.
type LandingWaitReader interface {
	// RecentLandingWaits returns the wait (settled_at − enqueued_at,
	// database clock) of the base's newest limit MERGED entries, newest
	// settle first, account-scoped. Never nil; limit < 1 is
	// ErrInvalidRequest.
	RecentLandingWaits(ctx context.Context, base Base, limit int) ([]time.Duration, error)
}

var _ LandingWaitReader = (*PostgresStore)(nil)

// RecentLandingWaits returns the landing waits (settled_at − enqueued_at,
// database clock) of the base's newest `limit` MERGED entries, newest settle
// first, scoped to the base's account like ListForBase. Unlike
// RecentLineTurns, a merged entry never admitted still counts: it waited
// from enqueue to landing. A negative interval reads as 0. Never nil;
// limit < 1 is ErrInvalidRequest.
func (s *PostgresStore) RecentLandingWaits(ctx context.Context, base Base, limit int) ([]time.Duration, error) {
	if err := base.validate(); err != nil {
		return nil, err
	}
	if limit < 1 {
		return nil, fmt.Errorf("%w: landing-wait limit %d, want at least 1", ErrInvalidRequest, limit)
	}
	rows, err := s.pool.Query(ctx, `SELECT GREATEST(0, (EXTRACT(EPOCH FROM e.settled_at - e.enqueued_at) * 1000000)::bigint)`+entryFrom+`
WHERE `+basePredicate+` AND e.state = 'merged' AND e.settled_at IS NOT NULL
ORDER BY e.settled_at DESC, e.id DESC
LIMIT $4`, base.Repo, base.BaseRef, acctArg(base.AccountID), limit)
	if err != nil {
		return nil, fmt.Errorf("mergequeue: recent landing waits: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (time.Duration, error) {
		var us int64
		err := row.Scan(&us)
		return time.Duration(us) * time.Microsecond, err
	})
	if err != nil {
		return nil, fmt.Errorf("mergequeue: scan landing waits: %w", err)
	}
	return out, nil // CollectRows never returns nil
}
