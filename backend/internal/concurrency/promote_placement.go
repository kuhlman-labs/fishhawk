package concurrency

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// PromotePlacement selects where Promote keys the stage (README.md
// § "Placement modes"). The zero value is today's mode.
type PromotePlacement int

const (
	// PlaceAheadOfAll keys the stage 1 ms ahead of every other fresh waiter
	// in every group of its set, so the newest promote wins (the operator
	// verb and the campaign hotfix auto-promote).
	PlaceAheadOfAll PromotePlacement = iota
	// PlaceBehindPromoted keys the stage behind every fresh waiter carrying
	// a promotion and ahead of every fresh unpromoted waiter, in every group
	// of its set (ADR-094 A7, the merge-queue head-of-line admission). It
	// promotes at most once per queue episode (ErrAlreadyPromoted), and it
	// writes the key EVEN WHEN the stage's position does not change, so a
	// stage already in place carries a promotion and a later
	// PlaceBehindPromoted pass lands behind it.
	PlaceBehindPromoted
)

// PlaceBehindPromoted refusals. Each writes nothing and does not call Record.
var (
	// ErrAlreadyPromoted: the stage's slot rows already carry an order key in
	// this queue episode (any mode), so a PlaceBehindPromoted promote is a
	// no-op: at most one head-of-line promotion per episode, and an
	// operator's promote is never re-keyed.
	ErrAlreadyPromoted = errors.New("concurrency: stage is already promoted in this queue episode")
	// ErrNoPlacement: no timestamptz key lies strictly between the latest
	// promoted waiter's key and the earliest unpromoted waiter's enqueued_at
	// (a 1 µs gap or an inverted pair), so the stage cannot be placed behind
	// every promotion and ahead of every unpromoted waiter.
	ErrNoPlacement = errors.New("concurrency: no order key places the stage behind every promoted waiter and ahead of every unpromoted one")
)

// promoteBehindPromotedSQL writes a PlaceBehindPromoted key to every row of
// the stage ($2) over its set ($1, a text[]), for account $3, with the
// stage's own enqueued_at as $4. lo is the latest order key among the OTHER
// fresh promoted waiters and hi the earliest enqueued_at among the OTHER
// fresh unpromoted waiters, both under the aheadSQL freshness predicate and
// both from ONE scan in this same statement (promoteKeySQL's #4312 rule). The
// key is lo + 1 µs when lo exists, else COALESCE(hi, $4) - 1 ms. The write is
// GUARDED on lo < key < hi (a NULL bound passes), and is applied to every row
// of the stage even when it does not move it. A failed guard matches no row.
var promoteBehindPromotedSQL = `WITH others AS (
  SELECT max(s.order_key) FILTER (WHERE s.order_key IS NOT NULL) AS lo,
    min(s.enqueued_at) FILTER (WHERE s.order_key IS NULL) AS hi
  FROM stage_concurrency_slots s
  JOIN stages st ON st.id = s.stage_id
  JOIN runs r ON r.id = s.run_id
  WHERE ` + freshWaiterPredicate(`s.group_key = ANY($1::text[])`) + `
), placed AS (
  SELECT lo, hi, CASE WHEN lo IS NOT NULL THEN lo + interval '1 microsecond'
    ELSE COALESCE(hi, $4::timestamptz) - interval '1 millisecond' END AS k
  FROM others
), written AS (
  UPDATE stage_concurrency_slots SET order_key = placed.k
  FROM placed
  WHERE stage_id = $2 AND state = 'queued'
    AND (placed.lo IS NULL OR placed.k > placed.lo)
    AND (placed.hi IS NULL OR placed.k < placed.hi)
  RETURNING order_key AS key
)
SELECT min(key), count(*) FROM written`

// promoteBehindPromotedTx is promoteTx's PlaceBehindPromoted branch, entered
// after step (5) with the stage's rows locked FOR UPDATE and classified as
// fresh queued rows, and the old positions read into pgs. It never writes
// enqueued_at or last_seen_at, and never touches another stage's rows.
func (s *PostgresStore) promoteBehindPromotedTx(ctx context.Context, tx pgx.Tx, req PromoteRequest, groups []string, acct pgtype.UUID, enqueuedAt time.Time,
	pgs []PromotionGroup, position func(group string, key time.Time) (int, error), result func(changed bool) Promotion) (Promotion, error) {
	var promoted bool
	if err := tx.QueryRow(ctx, `SELECT bool_or(order_key IS NOT NULL) FROM stage_concurrency_slots WHERE stage_id = $1`, req.StageID).Scan(&promoted); err != nil {
		return Promotion{}, fmt.Errorf("concurrency: promote: read order key: %w", err)
	}
	if promoted {
		return Promotion{}, fmt.Errorf("concurrency: promote stage %s: %w", req.StageID, ErrAlreadyPromoted)
	}
	if s.afterPromotePosition != nil {
		s.afterPromotePosition(ctx)
	}
	var written *time.Time
	var n int
	if err := tx.QueryRow(ctx, promoteBehindPromotedSQL, groups, req.StageID, acct, enqueuedAt).Scan(&written, &n); err != nil {
		return Promotion{}, fmt.Errorf("concurrency: promote: write order key: %w", err)
	}
	if n == 0 || written == nil {
		return Promotion{}, fmt.Errorf("concurrency: promote stage %s: %w", req.StageID, ErrNoPlacement)
	}
	for i := range pgs {
		np, err := position(pgs[i].Key, *written)
		if err != nil {
			return Promotion{}, err
		}
		pgs[i].NewPosition = np
	}
	// Changed even when every position is unchanged: the key was written, so
	// the promotion is audited (OldPosition may equal NewPosition).
	out := result(true)
	if err := req.Record(ctx, tx, out); err != nil {
		return Promotion{}, err
	}
	return out, nil
}
