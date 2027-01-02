package server

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	rundb "github.com/kuhlman-labs/fishhawk/backend/internal/run/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// watchClearanceRecord consumes a confirmed check from watchClearanceRead.
// A nil answer means authority could not be confirmed. An answer with
// sequence zero still goes to the captain without a reference. Never retry
// an append whose commit is uncertain.
func (s *Server) watchClearanceRecord(parent context.Context, w watchClearanceWindow, check *watchClearanceCheck,
	l watchClearanceLineage, pairs watchClearancePairs, stageID uuid.UUID, trigger, amendmentID string,
) (*watchClearanceAnsweredPayload, int64) {
	ctx, cancel := watchClearanceContext(parent, w.rowEnd)
	defer cancel()
	seat, id := check.seat, check.subject.ID
	answer := func(d watchClearanceDecision) *watchClearanceAnsweredPayload {
		p := watchClearanceAnsweredFrom(id, trigger, amendmentID, seat.Generation, pairs, d, watchClearanceCommitResult{})
		return &p
	}
	var verified *watchClearanceAnsweredPayload
	var entry *audit.Entry
	var timer *time.Timer
	confirmed := false
	lockEnd := watchClearanceLockEnd(time.Now(), w.rowEnd)
	err := s.cfg.WatchSeatRepo.WithLiveSeat(ctx, seat.AccountID, seat.ID, func(ctx context.Context, tx pgx.Tx, live watchseat.Seat) error {
		// WithLiveSeat commits on its input context AFTER this callback.
		// Arm cancellation here and keep it armed through that commit.
		timer = time.AfterFunc(watchseat.ClearanceFnBudget, cancel)
		if live.ID != seat.ID || live.Generation != seat.Generation || live.AccountID != seat.AccountID ||
			live.Repository != seat.Repository || live.CaptainSubject != seat.CaptainSubject || live.CaptainSequence != seat.CaptainSequence {
			return watchseat.ErrSeatRetired
		}

		confirmed = true

		if len(l.ids) > 0 && (l.ids[0] != id || l.accountID != live.AccountID || l.repo != live.Repository) {
			l = watchClearanceLineage{}
		}
		read := watchClearanceTxReader{tx: tx}
		var get watchClearanceGetRun
		if tx != nil {
			if err := watchClearanceLockRuns(ctx, tx, lockEnd, id, &l); err != nil {
				return err
			}
			get = func(ctx context.Context, id uuid.UUID) (*run.Run, error) { return run.GetRunTx(ctx, tx, id) }
		} else {
			get, read.fallback = s.cfg.RunRepo.GetRun, s.cfg.AuditRepo
		}
		// Even an unknown scan (no lineage or hold reads) must only
		// append to a subject still in this seat's partition.
		scope := watchClearanceLineage{accountID: live.AccountID, repo: live.Repository}
		subject, err := scope.watchClearanceMember(ctx, get, id)
		if err != nil {
			return err
		}
		locked := func(ctx context.Context, requested uuid.UUID) (*run.Run, error) {
			if requested == id {
				return subject, nil
			}
			return get(ctx, requested)
		}
		verified = answer(watchClearanceHoldFold(ctx, l, locked, read, s.nowFunc(), check.decision))
		if watchClearanceExpired(ctx) {
			return context.DeadlineExceeded
		}
		// The fold maps a failed read to unknown. An aborted SQL
		// transaction cannot even record that answer.
		if tx != nil && tx.Conn().PgConn().TxStatus() == 'E' {
			return errWatchClearanceReadUnavailable
		}
		body, err := json.Marshal(verified)
		if err != nil {
			return err
		}
		actor, kind := live.Subject(), audit.ActorAgent
		// CurrentAttemptOnly would take a stage lock after the run locks.
		p := audit.ChainAppendParams{RunID: id, StageID: &stageID, Timestamp: s.nowFunc().UTC(),
			Category: CategoryWatchClearanceAnswered, ActorKind: &kind, ActorSubject: &actor, Payload: body}
		switch {
		case tx != nil:
			entry, err = audit.AppendChainedTx(ctx, tx, p)
		case s.cfg.AuditRepo != nil:
			entry, err = s.cfg.AuditRepo.AppendChained(ctx, p)
		default:
			return errWatchClearanceReadUnavailable
		}
		return err
	})
	if timer != nil {
		// Cleanup only. The deferred cancel also runs on return, so a late
		// timer would just cancel the same context again.
		timer.Stop()
	}
	if !confirmed {
		class := "seat_unconfirmed"
		if watchClearanceExpired(ctx) || errors.Is(err, context.DeadlineExceeded) {
			class = watchClearanceEvidenceCheckTimeout
		}
		s.cfg.Logger.WarnContext(parent, "watch clearance seat", "run_id", id, "stage_id", stageID, "failure", class)
		return nil, 0
	}
	switch {
	case errors.Is(err, watchseat.ErrSeatRetired), errors.Is(err, watchseat.ErrNotFound), errors.Is(err, errWatchClearanceTxReadOutOfSet):
		return nil, 0
	case err == nil && entry != nil:
		return verified, entry.Sequence
	case watchClearanceExpired(ctx), errors.Is(err, context.DeadlineExceeded):
		return answer(watchClearanceRecordUnknown(check.decision, watchClearanceEvidenceCheckTimeout)), 0
	case entry != nil:
		// The insert succeeded but the commit was not acknowledged. The
		// row may already exist, so neither cite it nor append again.
		return answer(watchClearanceRecordUnknown(check.decision, watchClearanceEvidenceCommitFailed)), 0
	case verified != nil:
		return verified, 0
	case check.decision.Outcome == watchClearanceOutcomeUnknown:
		return answer(check.decision), 0
	default:
		return answer(watchClearanceRecordUnknown(check.decision, watchClearanceEvidenceHoldStateUnknown)), 0
	}
}

func watchClearanceRecordUnknown(d watchClearanceDecision, reason string) watchClearanceDecision {
	d.Outcome, d.Reason = watchClearanceOutcomeUnknown, reason
	d.Evidence = watchClearanceClosedEvidence(d.Evidence, []string{reason})
	return d
}

func watchClearanceLockEnd(start, rowEnd time.Time) time.Time {
	end := start.Add(2 * time.Second)
	if reserve := rowEnd.Add(-100 * time.Millisecond); reserve.Before(end) {
		return reserve
	}
	return end
}

// Use the same run-row locks as audit.AppendChainedTx. Sort a copy so the
// fold still walks subject first. The child deadline covers the whole set,
// including time spent in earlier waits. Restore the caller's lock_timeout
// on success only: on failure the caller rolls back immediately.
func watchClearanceLockRuns(parent context.Context, tx pgx.Tx, end time.Time, subject uuid.UUID, l *watchClearanceLineage) error {
	ctx, cancel := context.WithDeadline(parent, end)
	defer cancel()
	var previous string
	if err := tx.QueryRow(ctx, "SHOW lock_timeout").Scan(&previous); err != nil {
		return err
	}
	const set = "SELECT set_config('lock_timeout', $1, true)"
	q := rundb.New(tx)
	for _, id := range watchClearanceSortedIDs(append([]uuid.UUID{subject}, l.ids...)) {
		ms := time.Until(end).Milliseconds()
		if ms <= 0 {
			return context.DeadlineExceeded
		}
		if _, err := tx.Exec(ctx, set, strconv.FormatInt(ms, 10)); err != nil {
			return err
		}
		_, err := q.LockRunForUpdate(ctx, id)
		var pgErr *pgconn.PgError
		switch {
		case errors.Is(err, pgx.ErrNoRows) && id != subject:
			// No lock was taken. Never follow a link to a row that
			// could reappear before the fold.
			*l = watchClearanceLineage{}
		case errors.As(err, &pgErr) && pgErr.Code == "55P03":
			return context.DeadlineExceeded
		case err != nil:
			return err
		}
	}
	_, err := tx.Exec(ctx, set, previous)
	return err
}
