package run

import (
	"context"
	"crypto/sha256"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/pglock"
)

// ReceiptLockKind selects the scopes needed by a keyed operation.
type ReceiptLockKind uint8

// ReceiptStart needs only the repository lock. All other kinds also need
// the original caller's lock.
const (
	ReceiptStart   ReceiptLockKind = iota + 1 // all start sources
	ReceiptRecover                            // flat and in-place
	ReceiptRetry
	ReceiptDispatch
	ReceiptContinuation
	ReceiptExpiry
)

// ReceiptLockRequest carries the authorized repository and already trimmed
// key. Except for starts, supply either the authenticated caller's account
// or explicit Local. Continuation and expiry use the original binding.
type ReceiptLockRequest struct {
	Kind      ReceiptLockKind
	Repo      string
	Key       string
	AccountID uuid.UUID
	Local     bool
}

// ReceiptLockedTx is valid only during the trusted effect.
type ReceiptLockedTx struct{ tx pgx.Tx }

// Tx returns the transaction holding all requested locks.
func (l ReceiptLockedTx) Tx() pgx.Tx { return l.tx }

// Receipt lock errors distinguish request and setup refusals, acquisition
// failure and the two failure outcomes after effect entry.
var (
	ErrReceiptLockInvalid        = errors.New("run: invalid receipt lock request")
	ErrReceiptLockNested         = errors.New("run: nested receipt lock")
	ErrReceiptLockNilPool        = errors.New("run: nil receipt lock pool")
	ErrReceiptLockInvalidOptions = errors.New("run: invalid receipt lock options")
	ErrReceiptLockBudgetMismatch = errors.New("run: receipt lock budget mismatch")
	ErrReceiptLockPoolTooSmall   = errors.New("run: receipt lock pool too small")
	// ErrReceiptLockUnavailable is a retryable failure before effect entry.
	ErrReceiptLockUnavailable = errors.New("run: receipt lock unavailable")
	// ErrReceiptEffect means the effect returned an error and requested rollback.
	ErrReceiptEffect = errors.New("run: receipt effect failed")
	// ErrReceiptCompletion means the effect returned nil but commit is unconfirmed.
	ErrReceiptCompletion = errors.New("run: receipt commit unconfirmed")
)

// WithReceiptLocks is dormant. The proposed encoding may change until
// ratified. A Captain-ratified ADR is required before any writer uses it.
// The first writer must name that ADR and remove the guard in the same
// change. Add the activation barrier and fresh mode proof first (#6467).
//
// It tries the repository key before any caller key and runs effect at most
// once on the successful READ COMMITTED transaction. Use only the supplied
// context and Tx sequentially. Never retain the Tx or end it independently.
// Only ErrReceiptLockUnavailable signals retryable acquisition failure.
// ErrReceiptCompletion can hide a commit. Never replay after effect entry.
// See docs/receipt-locks.md for the integration contract.
func WithReceiptLocks(ctx context.Context, pool *pgxpool.Pool, req ReceiptLockRequest, effect func(context.Context, ReceiptLockedTx) error) error {
	p, err := prepareReceiptLocks(req, effect, sha256.Sum256)
	if err != nil {
		return err
	}
	return executeReceiptLocks(ctx, pool, pglock.BudgetFor(pool), p)
}

type preparedReceiptLocks struct {
	pairs  []receiptLockPair
	opts   pglock.Options
	effect func(context.Context, ReceiptLockedTx) error
}

func prepareReceiptLocks(req ReceiptLockRequest, effect func(context.Context, ReceiptLockedTx) error, digest func([]byte) [sha256.Size]byte) (preparedReceiptLocks, error) {
	if req.Repo == "" || req.Key == "" || req.Key != strings.TrimSpace(req.Key) || effect == nil {
		return preparedReceiptLocks{}, ErrReceiptLockInvalid
	}
	switch req.Kind {
	case ReceiptStart:
		// Starts share a repository key across all callers.
	case ReceiptRecover, ReceiptRetry, ReceiptDispatch, ReceiptContinuation, ReceiptExpiry:
		if req.Local == (req.AccountID != uuid.Nil) {
			return preparedReceiptLocks{}, ErrReceiptLockInvalid
		}
	default:
		return preparedReceiptLocks{}, ErrReceiptLockInvalid
	}

	p := preparedReceiptLocks{
		pairs:  []receiptLockPair{receiptLockKey(receiptRepoTag, []byte(req.Repo), req.Key, digest)},
		opts:   pglock.Options{Name: "receipt", FnTimeout: 3 * time.Second, JitterTxPoll: true},
		effect: effect,
	}
	if req.Kind != ReceiptStart {
		if req.Local {
			p.pairs = append(p.pairs, receiptLockKey(receiptLocalTag, nil, req.Key, digest))
		} else {
			p.pairs = append(p.pairs, receiptLockKey(receiptAccountTag, req.AccountID[:], req.Key, digest))
		}
	}
	return p, nil
}

func executeReceiptLocks(ctx context.Context, pool *pgxpool.Pool, budget *pglock.Budget, p preparedReceiptLocks) error {
	try := func(work context.Context, tx pgx.Tx) (bool, error) {
		for _, pair := range p.pairs {
			if ok, err := tryReceiptLock(work, tx, pair); !ok || err != nil {
				return false, err
			}
		}
		return true, nil
	}
	var entered, returnedNil bool
	err := pglock.WithTxAttempt(ctx, pool, budget, p.opts, try, func(work context.Context, tx pgx.Tx) error {
		entered = true
		err := p.effect(work, ReceiptLockedTx{tx: tx})
		returnedNil = err == nil
		return err
	})

	// Progress takes precedence over any sentinel wrapped by the effect.
	// Expose only canonical errors, never pglock diagnostics or driver text.
	switch {
	case err == nil:
		return nil
	case returnedNil:
		return ErrReceiptCompletion
	case entered:
		return ErrReceiptEffect
	case errors.Is(err, pglock.ErrNestedLock):
		return errors.Join(ErrReceiptLockNested, pglock.ErrNestedLock)
	case errors.Is(err, pglock.ErrInvalidOptions):
		if pool == nil {
			return errors.Join(ErrReceiptLockNilPool, pglock.ErrInvalidOptions)
		}
		return errors.Join(ErrReceiptLockInvalidOptions, pglock.ErrInvalidOptions)
	case errors.Is(err, pglock.ErrBudgetMismatch):
		return errors.Join(ErrReceiptLockBudgetMismatch, pglock.ErrBudgetMismatch)
	case errors.Is(err, pglock.ErrPoolTooSmall):
		return errors.Join(ErrReceiptLockPoolTooSmall, pglock.ErrPoolTooSmall)
	}
	if cause := ctx.Err(); cause != nil {
		return errors.Join(ErrReceiptLockUnavailable, cause)
	}
	return ErrReceiptLockUnavailable
}
