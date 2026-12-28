package receiptcutover

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

type outcome string

const (
	refused   outcome = "refused" // no submission by this call, even on a denied repeat
	aborted   outcome = "aborted"
	unknown   outcome = "unknown"
	committed outcome = "committed"
)

// Only the deployment authority can reconcile this evidence. Even a
// confirmed commit says nothing about timely lock release or admission.
type result struct {
	Outcome      outcome
	PID          uint32
	BackendStart time.Time
	Acquisition  acquisitionEvidence
}

// Private, per-invocation dependencies. Tests can observe the actual pgx
// transaction and control the elapsed clock without process-wide hooks.
type driver struct {
	source      releaseSource
	sessions    sessionFactory
	start       func(context.Context, attempt) *budget
	transaction func(pgx.Tx) pgx.Tx
}

func newDriver() driver {
	return driver{
		source: embeddedRelease(), start: startBudget,
		transaction: func(tx pgx.Tx) pgx.Tx { return tx },
	}
}

// run consumes exactly one reservation before the first possible dial.
// Retain evidence even on a partial acquisition or an unconfirmed rollback.
func (d driver) run(ctx context.Context, dsn string, in attemptInput, proof trust) (r result, err error) {
	claim, err := claimAttempt(ctx, in, d.source, proof)
	if err != nil {
		return result{Outcome: refused}, fmt.Errorf("claim: %w", err)
	}

	b := d.start(ctx, claim.attempt)
	s, err := d.sessions.open(dsn, claim, b)
	r.PID, r.BackendStart = s.identity.PID, s.identity.BackendStart
	defer func() { r.Acquisition = b.acquisitionEvidence() }()
	if err != nil {
		r.Outcome = refused
		if s.transport != nil {
			// Startup reached a backend, but no transaction was submitted.
			r.Outcome = aborted
		}
		return r, fmt.Errorf("connect: %w", err)
	}

	r.Outcome = aborted
	tx, err := s.acquire()
	defer func() {
		if rollbackErr := s.release(tx); rollbackErr != nil {
			r.Outcome = unknown
			err = errors.Join(err, rollbackErr)
		}
	}()
	if err != nil {
		return r, fmt.Errorf("acquire: %w", err)
	}
	tx = d.transaction(tx)
	checked, err := s.preflight(tx, d.source)
	if err != nil {
		return r, fmt.Errorf("preflight: %w", err)
	}
	if err := checked.install(); err != nil {
		return r, fmt.Errorf("install: %w", err)
	}

	// Charge the last reply and the refresh itself. Keep the watchdog
	// armed through the response, with no additional time for COMMIT.
	w, err := s.before(checked.tx, b.installing)
	if err != nil {
		return r, fmt.Errorf("before commit: %w", err)
	}
	call, cancel := w.callContext()
	defer cancel()

	// No further SQL after this point, including a deferred ROLLBACK.
	// Inspect the actual command tag: pgx.Tx.Commit accepts any non-error
	// tag other than ROLLBACK. Discard the dedicated session in all cases.
	tx = nil
	r.Outcome = unknown
	tag, sendErr := checked.tx.Exec(call, "COMMIT")
	switch {
	case sendErr != nil:
		return r, errors.New("commit: unconfirmed submission or reply")
	case tag.String() == "ROLLBACK":
		r.Outcome = aborted
		return r, fmt.Errorf("commit: %w", pgx.ErrTxCommitRollback)
	case tag.String() != "COMMIT":
		return r, errors.New("commit: missing positive acknowledgment")
	}
	// pgx received COMMIT. Expiry or cancellation while returning the
	// tag cannot undo that evidence or establish when locks were released.
	b.stop()
	r.Outcome = committed
	return r, nil
}
