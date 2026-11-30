package mergequeue

// train_view.go is the queue read's one-snapshot train read (ADR-150 D8,
// #5651): the train row, the derived slots, the live candidates and the
// unresolved landing reservation, read together so the positions, their
// candidates and the revision cannot disagree. README.md § "Queue read
// surface (D8)" is the contract.

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// TrainView is one consistent read of a base's train. Found=false: the base
// has no merge_queue_trains row (Train is zero and Revision 0); Slots are
// still derived from the queue. Slots and Candidates are never nil;
// Reservation is nil when no unresolved reservation exists.
type TrainView struct {
	Found bool
	Train Train
	// Revision is Train.Revision, 0 when Found is false.
	Revision int64
	// Slots is the derived train in slot order (deriveSlots).
	Slots []TrainSlot
	// Candidates is the base's live candidates in queue order, as Candidates
	// lists them.
	Candidates []Candidate
	// Reservation is the base's unresolved landing reservation, nil when none.
	Reservation *Reservation
}

// TrainViewReader is the queue read's train read (ADR-150 D8): a separate
// capability like EjectionReader, so every existing fake keeps compiling and
// a caller without it degrades.
type TrainViewReader interface {
	TrainView(ctx context.Context, base Base) (TrainView, error)
}

var _ TrainViewReader = (*PostgresStore)(nil)

// trainViewRowSQL is TrainView's train-row read: Train's query, with NO row
// lock, because a read-only transaction refuses SELECT ... FOR UPDATE
// (SQLSTATE 25006), so trainRowTx is not usable here.
const trainViewRowSQL = `SELECT ` + trainCols + ` FROM merge_queue_trains WHERE ` + trainKeyPredicate

// trainViewCandidatesSQL is Candidates' query: the base's live candidates in
// queue (slot) order, account-scoped on both the train and the candidate.
const trainViewCandidatesSQL = `SELECT ` + candidateCols + candidateFrom + `
JOIN merge_candidate_queue_entries e ON e.id = c.entry_id
WHERE t.repo = $1 AND t.base_ref = $2 AND t.account_id IS NOT DISTINCT FROM $3
  AND c.account_id IS NOT DISTINCT FROM $3 AND c.state IN ` + liveCandidateStatesSQL + `
ORDER BY (e.state = 'live') DESC, ` + effectiveKeySQL + `, e.id`

// trainViewReservationSQL is UnresolvedReservation's query.
const trainViewReservationSQL = `SELECT ` + reservationCols + `
FROM merge_queue_landing_reservations r JOIN merge_queue_trains t ON t.id = r.train_id
WHERE t.repo = $1 AND t.base_ref = $2 AND t.account_id IS NOT DISTINCT FROM $3
  AND r.account_id IS NOT DISTINCT FROM $3 AND r.resolved_at IS NULL`

// TrainView reads the base's train row, derived slots, live candidates and
// unresolved reservation in ONE repeatable-read, read-only transaction. Every
// read is lock-free: it takes no row lock and no advisory lock, and writes
// nothing.
func (s *PostgresStore) TrainView(ctx context.Context, base Base) (TrainView, error) {
	if err := base.validate(); err != nil {
		return TrainView{}, err
	}
	var out TrainView
	err := pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		args := []any{base.Repo, base.BaseRef, acctArg(base.AccountID)}
		t, err := scanTrain(tx.QueryRow(ctx, trainViewRowSQL, args...))
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			out.Found, out.Train, out.Revision = false, Train{}, 0
		case err != nil:
			return fmt.Errorf("mergequeue: read train view row: %w", err)
		default:
			out.Found, out.Train, out.Revision = true, t, t.Revision
		}
		queue, err := readSnapshotTx(ctx, tx, base)
		if err != nil {
			return err
		}
		out.Slots = deriveSlots(queue)
		rows, err := tx.Query(ctx, trainViewCandidatesSQL, args...)
		if err != nil {
			return fmt.Errorf("mergequeue: read train view candidates: %w", err)
		}
		cands, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Candidate, error) { return scanCandidate(row) })
		if err != nil {
			return fmt.Errorf("mergequeue: scan train view candidates: %w", err)
		}
		out.Candidates = cands // CollectRows never returns nil
		r, err := scanReservation(tx.QueryRow(ctx, trainViewReservationSQL, args...))
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			out.Reservation = nil
		case err != nil:
			return fmt.Errorf("mergequeue: read train view reservation: %w", err)
		default:
			out.Reservation = &r
		}
		return nil
	})
	if err != nil {
		return TrainView{}, err
	}
	return out, nil
}
