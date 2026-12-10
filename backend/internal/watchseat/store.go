package watchseat

// The watch_seats store (migration 0123). One row per attach; at most one
// LIVE row per (account, repository). The attach facts are immutable (the
// watch_seats_refuse_update trigger); the only write after the insert is the
// one-time retire.
//
// ACCOUNT PARTITION: every method takes the caller's account (empty = the
// untenanted partition) and matches it EXACTLY: an untenanted seat never
// answers a tenanted caller and the reverse. Every method runs inside
// postgres.WithTenant AND carries that explicit account WHERE: the runtime
// superuser bypasses RLS (backend/internal/postgres/tenant.go), so the WHERE
// is the operative control and the 0123 policy is defense in depth.
//
// CLOCK DOMAIN: attached_at and retired_at are the DATABASE clock
// (clock_timestamp()), read while the row lock is held. WithLiveSeat's
// guarantee is stated against retired_at, so it must be taken after Retire
// holds the row lock, never at transaction start (now()).
//
// Hand-written pgx, not sqlc: a local `sqlc generate` regenerates every
// package in backend/sqlc.yaml (the dispatcherheartbeat precedent).

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/pglock"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
)

// Store sentinels.
var (
	// ErrNotFound: no seat matches in the caller's account partition.
	ErrNotFound = errors.New("watchseat: seat not found")
	// ErrSeatExists: the repository already has a live seat, or a concurrent
	// attach took the generation (both unique indexes map here).
	ErrSeatExists = errors.New("watchseat: a live seat already exists for the repository")
	// ErrSeatRetired: the seat is retired. Retire returns it with the retired
	// seat, so a second retire is idempotent for its caller.
	ErrSeatRetired = errors.New("watchseat: seat is retired")
	// ErrSeatNewerThanEvent: RetireLive found a live seat attached under a
	// captain record at or after the triggering event, so the event does not
	// retire it.
	ErrSeatNewerThanEvent = errors.New("watchseat: live seat postdates the captain event")
)

// The unique indexes Attach maps to ErrSeatExists.
const (
	liveIndex       = "watch_seats_live_idx"
	generationIndex = "watch_seats_generation_idx"
)

// Seat is one watch_seats row.
type Seat struct {
	ID string
	// AccountID is the seat's account; empty means untenanted.
	AccountID  string
	Repository string
	Generation int
	// Grants is the D2 grant subset, fixed at attach, in attach order.
	Grants []string
	// SpendCapUSD is set exactly when GrantVerificationJobs is held.
	SpendCapUSD *float64
	// DelayThresholdMinutes is set exactly when GrantHoldDispatch is held.
	DelayThresholdMinutes *int
	// TokenID is the seat's own api_tokens row: the ONE token every
	// retirement path revokes.
	TokenID         string
	AttachedBy      string
	CaptainSubject  string
	CaptainSequence int64
	Unproven        bool
	ProofBasis      string
	AttachedAt      time.Time
	// RetiredAt is nil while the seat is live.
	RetiredAt     *time.Time
	RetiredReason string
	RetiredBy     string
	RetireNote    string
}

// Live reports whether the seat is not retired.
func (s Seat) Live() bool { return s.RetiredAt == nil }

// Subject returns the seat's watch/<repository> token subject.
func (s Seat) Subject() string { return SubjectPrefix + s.Repository }

// Holds reports whether the seat holds grant.
func (s Seat) Holds(grant string) bool { return Holds(s.Grants, grant) }

// AttachParams is one attach. Attach validates it with the package rules
// before any write; the 0123 CHECKs are the same rules.
type AttachParams struct {
	AccountID             string
	Repository            string
	Grants                []string
	SpendCapUSD           *float64
	DelayThresholdMinutes *int
	// TokenID is the freshly minted watch token's id (a UUID).
	TokenID         string
	AttachedBy      string
	CaptainSubject  string
	CaptainSequence int64
	Unproven        bool
	ProofBasis      string
}

// RetireParams is one retirement.
type RetireParams struct {
	// Reason is one of RetireReasons().
	Reason string
	// By is the retiring actor (a subject, or "system"); required.
	By string
	// Note is free text (the human retire reason); optional.
	Note string
}

// Repository is the watch seat store seam.
type Repository interface {
	// Attach inserts a live seat with generation = the partition's highest
	// generation for the repository + 1. ErrSeatExists when the repository
	// already has a live seat or a concurrent attach took the generation.
	Attach(ctx context.Context, p AttachParams) (Seat, error)
	// GetByToken returns the seat bound to tokenID in accountID's partition,
	// in any state. ErrNotFound when none.
	GetByToken(ctx context.Context, accountID, tokenID string) (Seat, error)
	// GetLive returns the repository's live seat. ErrNotFound when none.
	GetLive(ctx context.Context, accountID, repository string) (Seat, error)
	// Retire retires seatID once, under a row lock, and returns the retired
	// seat. An already-retired seat returns (that seat, ErrSeatRetired) and is
	// left unchanged. ErrNotFound when no such seat.
	Retire(ctx context.Context, accountID, seatID string, p RetireParams) (Seat, error)
	// RetireLive retires the repository's live seat only when its
	// captain_sequence is BELOW eventSequence (the captain hook). It returns
	// ErrNotFound when no seat is live, and (the live seat,
	// ErrSeatNewerThanEvent) when the seat was attached at or after the event.
	RetireLive(ctx context.Context, accountID, repository string, eventSequence int64, p RetireParams) (Seat, error)
	// WithLiveSeat locks seatID FOR SHARE, returns ErrSeatRetired when it is
	// retired (ErrNotFound when absent), and otherwise runs fn in that same
	// transaction with the locked seat, committing on success. A retire blocks
	// until every in-flight fn commits, and an fn never starts after a retire
	// commits: an act committed under WithLiveSeat either commits before the
	// seat's retired_at or is refused (ADR-151 D1).
	WithLiveSeat(ctx context.Context, accountID, seatID string, fn func(ctx context.Context, tx pgx.Tx, seat Seat) error) error
	// WithLiveSeatClearance is WithLiveSeat under the per-(account,
	// repository) watch clearance lock (E5717.1, #6036). repository must be
	// the seat's repository (ErrClearanceRepositoryMismatch otherwise, fn
	// never run). The lock wait is cancellable and bounded by
	// ClearanceLockWait; a lock never taken returns an error wrapping
	// ErrClearanceLockUnavailable and fn never ran. Once the lock is held, fn
	// and the transaction's BEGIN and COMMIT run on a context that ignores the
	// caller's cancellation and is bounded by ClearanceFnBudget, so a nil
	// return means fn's writes COMMITTED. fn must use only tx (one pooled
	// transaction: ADR-108 invariant 1), must not take a pglock lock (refused
	// ErrNestedLock) and must not call back into this repository.
	WithLiveSeatClearance(ctx context.Context, accountID, seatID, repository string, fn func(ctx context.Context, tx pgx.Tx, seat Seat) error) error
}

func accountParam(accountID string) (*uuid.UUID, error) {
	if accountID == "" {
		return nil, nil
	}
	id, err := uuid.Parse(accountID)
	if err != nil {
		return nil, fmt.Errorf("watchseat: account id %q is not a UUID: %w", accountID, err)
	}
	return &id, nil
}

func uuidParam(name, v string) (uuid.UUID, error) {
	id, err := uuid.Parse(v)
	if err != nil {
		return uuid.UUID{}, fmt.Errorf("watchseat: %s %q is not a UUID: %w", name, v, err)
	}
	return id, nil
}

// validateAttach applies the package rules to p; every 0123 CHECK has a Go
// twin here so a bad attach is a typed error, not a 23514.
func validateAttach(p AttachParams) error {
	if _, err := accountParam(p.AccountID); err != nil {
		return err
	}
	if err := ValidateRepository(p.Repository); err != nil {
		return err
	}
	if err := ValidateGrant(p.Grants); err != nil {
		return err
	}
	if err := ValidateParameters(p.Grants, p.SpendCapUSD, p.DelayThresholdMinutes); err != nil {
		return err
	}
	if _, err := uuidParam("token id", p.TokenID); err != nil {
		return err
	}
	if p.AttachedBy == "" || p.CaptainSubject == "" || p.ProofBasis == "" {
		return errors.New("watchseat: attach needs attached_by, captain_subject and proof_basis")
	}
	return nil
}

func validateRetire(p RetireParams) error {
	if !ValidRetireReason(p.Reason) {
		return fmt.Errorf("watchseat: retire reason %q is not one of %v", p.Reason, RetireReasons())
	}
	if p.By == "" {
		return errors.New("watchseat: retire needs the retiring actor")
	}
	return nil
}

// PostgresRepository is the pgx-backed Repository.
type PostgresRepository struct {
	pool *pgxpool.Pool
	// locks is the pool's ONE pglock holder budget (pglock.BudgetFor), which
	// the watch clearance lock shares with every other pglock helper.
	locks *pglock.Budget
	// afterGeneration, when set (tests only), runs inside Attach's
	// transaction after the generation is read and before the insert, so a
	// test can interleave a concurrent attach deterministically.
	afterGeneration func()
}

// NewPostgresRepository returns a Repository over pool.
func NewPostgresRepository(pool *pgxpool.Pool) *PostgresRepository {
	return &PostgresRepository{pool: pool, locks: pglock.BudgetFor(pool)}
}

var _ Repository = (*PostgresRepository)(nil)

// accountMatch is the EXACT partition predicate over parameter $1; the
// COALESCE pair is the 0123 unique indexes' key.
const accountMatch = `COALESCE(account_id, '00000000-0000-0000-0000-000000000000'::uuid) = COALESCE($1::uuid, '00000000-0000-0000-0000-000000000000'::uuid)`

const seatColumns = `id::text, COALESCE(account_id::text, ''), repository, generation, grants,
	spend_cap_usd::float8, delay_threshold_minutes, token_id::text, attached_by, captain_subject,
	captain_sequence, unproven, proof_basis, attached_at, retired_at,
	COALESCE(retired_reason, ''), COALESCE(retired_by, ''), COALESCE(retire_note, '')`

func scanSeat(row pgx.Row) (Seat, error) {
	var (
		s     Seat
		delay *int32
	)
	if err := row.Scan(&s.ID, &s.AccountID, &s.Repository, &s.Generation, &s.Grants,
		&s.SpendCapUSD, &delay, &s.TokenID, &s.AttachedBy, &s.CaptainSubject,
		&s.CaptainSequence, &s.Unproven, &s.ProofBasis, &s.AttachedAt, &s.RetiredAt,
		&s.RetiredReason, &s.RetiredBy, &s.RetireNote); err != nil {
		return Seat{}, err
	}
	if delay != nil {
		d := int(*delay)
		s.DelayThresholdMinutes = &d
	}
	if s.Grants == nil {
		s.Grants = []string{}
	}
	s.AttachedAt = s.AttachedAt.UTC()
	if s.RetiredAt != nil {
		t := s.RetiredAt.UTC()
		s.RetiredAt = &t
	}
	return s, nil
}

// one reads at most one seat; ErrNotFound on no rows.
func one(row pgx.Row) (Seat, error) {
	s, err := scanSeat(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return Seat{}, ErrNotFound
	}
	return s, err
}

const nextGenerationSQL = `SELECT COALESCE(MAX(generation), 0) + 1 FROM watch_seats WHERE ` + accountMatch + ` AND repository = $2`

const insertSQL = `INSERT INTO watch_seats (account_id, repository, generation, grants, spend_cap_usd,
	delay_threshold_minutes, token_id, attached_by, captain_subject, captain_sequence, unproven,
	proof_basis, attached_at)
	VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, clock_timestamp())
	RETURNING ` + seatColumns

// Attach implements Repository.
func (p *PostgresRepository) Attach(ctx context.Context, a AttachParams) (Seat, error) {
	if err := validateAttach(a); err != nil {
		return Seat{}, err
	}
	acct, _ := accountParam(a.AccountID)
	tokenID, _ := uuidParam("token id", a.TokenID)
	grants := append([]string{}, a.Grants...)
	var seat Seat
	err := postgres.WithTenant(ctx, p.pool, a.AccountID, func(tx pgx.Tx) error {
		var gen int
		if err := tx.QueryRow(ctx, nextGenerationSQL, acct, a.Repository).Scan(&gen); err != nil {
			return err
		}
		if p.afterGeneration != nil {
			p.afterGeneration()
		}
		var err error
		seat, err = scanSeat(tx.QueryRow(ctx, insertSQL, acct, a.Repository, gen, grants, a.SpendCapUSD,
			a.DelayThresholdMinutes, tokenID, a.AttachedBy, a.CaptainSubject, a.CaptainSequence,
			a.Unproven, a.ProofBasis))
		return err
	})
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" &&
			(pgErr.ConstraintName == liveIndex || pgErr.ConstraintName == generationIndex) {
			return Seat{}, fmt.Errorf("%w (%s)", ErrSeatExists, pgErr.ConstraintName)
		}
		return Seat{}, fmt.Errorf("watchseat: attach: %w", err)
	}
	return seat, nil
}

const getByTokenSQL = `SELECT ` + seatColumns + ` FROM watch_seats WHERE ` + accountMatch + ` AND token_id = $2`

// GetByToken implements Repository.
func (p *PostgresRepository) GetByToken(ctx context.Context, accountID, tokenID string) (Seat, error) {
	acct, err := accountParam(accountID)
	if err != nil {
		return Seat{}, err
	}
	tok, err := uuid.Parse(tokenID)
	if err != nil {
		// A token id that is not a UUID can bind no seat (token_id is UUID).
		return Seat{}, ErrNotFound
	}
	return p.read(ctx, accountID, getByTokenSQL, acct, tok)
}

const getLiveSQL = `SELECT ` + seatColumns + ` FROM watch_seats WHERE ` + accountMatch + ` AND repository = $2 AND retired_at IS NULL`

// GetLive implements Repository.
func (p *PostgresRepository) GetLive(ctx context.Context, accountID, repository string) (Seat, error) {
	acct, err := accountParam(accountID)
	if err != nil {
		return Seat{}, err
	}
	return p.read(ctx, accountID, getLiveSQL, acct, repository)
}

func (p *PostgresRepository) read(ctx context.Context, accountID, sql string, args ...any) (Seat, error) {
	var seat Seat
	err := postgres.WithTenant(ctx, p.pool, accountID, func(tx pgx.Tx) error {
		var err error
		seat, err = one(tx.QueryRow(ctx, sql, args...))
		return err
	})
	if errors.Is(err, ErrNotFound) {
		return Seat{}, ErrNotFound
	}
	if err != nil {
		return Seat{}, fmt.Errorf("watchseat: read: %w", err)
	}
	return seat, nil
}

const lockByIDSQL = `SELECT ` + seatColumns + ` FROM watch_seats WHERE ` + accountMatch + ` AND id = $2`

const lockLiveSQL = `SELECT ` + seatColumns + ` FROM watch_seats WHERE ` + accountMatch + ` AND repository = $2 AND retired_at IS NULL FOR UPDATE`

const retireSQL = `UPDATE watch_seats SET retired_at = clock_timestamp(), retired_reason = $2,
	retired_by = $3, retire_note = NULLIF($4, '')
	WHERE id = $1 AND retired_at IS NULL
	RETURNING ` + seatColumns

// Retire implements Repository.
func (p *PostgresRepository) Retire(ctx context.Context, accountID, seatID string, r RetireParams) (Seat, error) {
	if err := validateRetire(r); err != nil {
		return Seat{}, err
	}
	acct, err := accountParam(accountID)
	if err != nil {
		return Seat{}, err
	}
	id, err := uuid.Parse(seatID)
	if err != nil {
		return Seat{}, ErrNotFound
	}
	var seat Seat
	err = postgres.WithTenant(ctx, p.pool, accountID, func(tx pgx.Tx) error {
		if err := gateSeatByID(ctx, tx, acct, id, gateExclusive); err != nil {
			return err
		}
		cur, err := one(tx.QueryRow(ctx, lockByIDSQL+` FOR UPDATE`, acct, id))
		if err != nil {
			return err
		}
		if !cur.Live() {
			seat = cur
			return ErrSeatRetired
		}
		seat, err = scanSeat(tx.QueryRow(ctx, retireSQL, id, r.Reason, r.By, r.Note))
		return err
	})
	return retireResult(seat, err)
}

// RetireLive implements Repository.
func (p *PostgresRepository) RetireLive(ctx context.Context, accountID, repository string, eventSequence int64, r RetireParams) (Seat, error) {
	if err := validateRetire(r); err != nil {
		return Seat{}, err
	}
	acct, err := accountParam(accountID)
	if err != nil {
		return Seat{}, err
	}
	var seat Seat
	err = postgres.WithTenant(ctx, p.pool, accountID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, gateExclusive, seatGateKey(acct, repository)); err != nil {
			return err
		}
		cur, err := one(tx.QueryRow(ctx, lockLiveSQL, acct, repository))
		if err != nil {
			return err
		}
		if cur.CaptainSequence >= eventSequence {
			seat = cur
			return ErrSeatNewerThanEvent
		}
		id, _ := uuid.Parse(cur.ID)
		seat, err = scanSeat(tx.QueryRow(ctx, retireSQL, id, r.Reason, r.By, r.Note))
		return err
	})
	return retireResult(seat, err)
}

// The seat gate makes the stop live. PostgreSQL row locks are not
// writer-fair: a new FOR SHARE joins the current share holders while a FOR
// UPDATE waits, so a continuous run of overlapping WithLiveSeat calls could
// starve Retire. The heavyweight advisory-lock queue is fair: a shared
// request that conflicts with a WAITING exclusive one queues behind it. So
// every Retire and RetireLive takes the (account, repository) gate exclusive,
// and every WithLiveSeat takes it shared, BEFORE its row lock, in the same
// transaction. The gate orders access; the row locks still carry the
// commit-before-retired_at guarantee.
const (
	gateShared    = `SELECT pg_advisory_xact_lock_shared($1)`
	gateExclusive = `SELECT pg_advisory_xact_lock($1)`
)

// seatGateKey is the gate's pg_advisory_xact_lock key: the first 8 bytes of
// sha256("fishhawk:watch-seat:" || account-or-"untenanted" || 0x00 ||
// repository). The domain prefix keeps it disjoint from the captain, chain
// and queue keys; a residual 1-in-2^64 collision only serializes two
// unrelated writers.
func seatGateKey(accountID *uuid.UUID, repository string) int64 {
	h := sha256.New()
	h.Write([]byte("fishhawk:watch-seat:"))
	if accountID != nil {
		h.Write(accountID[:])
	} else {
		h.Write([]byte("untenanted"))
	}
	h.Write([]byte{0})
	h.Write([]byte(repository))
	sum := h.Sum(nil)
	return int64(binary.BigEndian.Uint64(sum[:8])) //nolint:gosec // deliberate wrap: advisory-lock keys are opaque int64s
}

const seatRepositorySQL = `SELECT repository FROM watch_seats WHERE ` + accountMatch + ` AND id = $2`

// gateSeatByID takes seatID's gate in mode. The repository is read
// unlocked: it is an attach fact the watch_seats_refuse_update trigger keeps
// immutable, so the key cannot change between this read and the row lock.
// ErrNotFound when no such seat.
func gateSeatByID(ctx context.Context, tx pgx.Tx, acct *uuid.UUID, seatID uuid.UUID, mode string) error {
	var repository string
	if err := tx.QueryRow(ctx, seatRepositorySQL, acct, seatID).Scan(&repository); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	_, err := tx.Exec(ctx, mode, seatGateKey(acct, repository))
	return err
}

func retireResult(seat Seat, err error) (Seat, error) {
	switch {
	case err == nil:
		return seat, nil
	case errors.Is(err, ErrNotFound):
		return Seat{}, ErrNotFound
	case errors.Is(err, ErrSeatRetired), errors.Is(err, ErrSeatNewerThanEvent):
		return seat, err
	default:
		return Seat{}, fmt.Errorf("watchseat: retire: %w", err)
	}
}

// WithLiveSeat implements Repository. FOR SHARE conflicts with Retire's FOR
// UPDATE: a retire waits for every in-flight fn to commit, and a WithLiveSeat
// that queues behind a retire re-reads the row once it commits and sees it
// retired (READ COMMITTED re-check of a locked row). The shared seat gate is
// taken first, so a call that starts while a retire waits queues behind it
// instead of joining the share holders.
func (p *PostgresRepository) WithLiveSeat(ctx context.Context, accountID, seatID string, fn func(ctx context.Context, tx pgx.Tx, seat Seat) error) error {
	acct, err := accountParam(accountID)
	if err != nil {
		return err
	}
	id, err := uuid.Parse(seatID)
	if err != nil {
		return ErrNotFound
	}
	return p.withLiveSeat(ctx, accountID, acct, id, fn)
}

// withLiveSeat is WithLiveSeat's transaction after argument parsing: the
// shared seat gate, the FOR SHARE row lock, the live check, then fn, all on
// one postgres.WithTenant transaction begun and committed on ctx.
func (p *PostgresRepository) withLiveSeat(ctx context.Context, accountID string, acct *uuid.UUID, id uuid.UUID, fn func(ctx context.Context, tx pgx.Tx, seat Seat) error) error {
	return postgres.WithTenant(ctx, p.pool, accountID, func(tx pgx.Tx) error {
		if err := gateSeatByID(ctx, tx, acct, id, gateShared); err != nil {
			return err
		}
		seat, err := one(tx.QueryRow(ctx, lockByIDSQL+` FOR SHARE`, acct, id))
		if err != nil {
			return err
		}
		if !seat.Live() {
			return ErrSeatRetired
		}
		return fn(ctx, tx, seat)
	})
}

// The watch clearance lock (E5717.1, #6036). A clearance decides whether a
// run's planned scope overlaps live work and commits a dispatch hold (or its
// release) under the watch seat; two clearances in one repository must not
// interleave their read-decide-commit, or two runs waiting on each other could
// both commit reciprocal holds. So every clearance in an (account, repository)
// runs under one advisory lock.
//
// ADR-108 shape: the lock is a pglock SESSION lock taken through
// pglock.WithSessionLock on pglock.BudgetFor(pool), the budget every lock
// holder on the pool shares, so the clearance adds no private connection
// budget and the ADR-108 reserve of pglock.ReservedConns stays intact. A
// holder uses one lock connection plus one fn connection: WithLiveSeat's
// transaction, on which fn does every locked read and write.
//
// Lock order: the clearance lock, then (inside fn's transaction) the shared
// seat gate and the seat row FOR SHARE, then whatever row locks fn takes. The
// hold verb and Retire never take the clearance lock, so no cycle exists.
const (
	// ClearanceLockWait bounds the wait for the clearance lock (budget slot,
	// connection and lock). The wait also ends when the caller's ctx does.
	ClearanceLockWait = 5 * time.Second
	// ClearanceFnBudget bounds fn's transaction once the lock is held: the
	// pglock FnTimeout, and the deadline of the detached context fn's
	// BEGIN, statements and COMMIT run on.
	ClearanceFnBudget = 5 * time.Second
	// clearanceLockName names the lock in pglock errors.
	clearanceLockName = "watch clearance"
)

var (
	// ErrClearanceLockUnavailable is a WithLiveSeatClearance call that never
	// held the clearance lock: the wait ended (ClearanceLockWait or the
	// caller's ctx; the pglock budget full or the lock held throughout), or
	// pglock refused the call (a pool below pglock.MinPoolConns, a nested
	// lock). It wraps the pglock or context error. fn never ran.
	ErrClearanceLockUnavailable = errors.New("watchseat: watch clearance lock unavailable")
	// ErrClearanceRepositoryMismatch is a WithLiveSeatClearance call whose
	// repository is not the seat's: the lock it took is not the seat's
	// repository lock, so fn is refused.
	ErrClearanceRepositoryMismatch = errors.New("watchseat: clearance repository is not the seat's repository")
)

// clearanceLockKey is the clearance lock's int64 key, computed in Go: the
// first 8 bytes of sha256("fishhawk:watch-clearance:" ||
// account-or-"untenanted" || 0x00 || repository), the seatGateKey encoding
// under its own domain prefix. The prefix keeps it disjoint from the seat
// gate: a clearance holder's own transaction takes the seat gate SHARED while
// the holder's session holds this key EXCLUSIVE, so a shared key would
// self-block. An untenanted call hashes the literal "untenanted", so it has a
// key of its own and never a NULL one.
func clearanceLockKey(accountID *uuid.UUID, repository string) int64 {
	h := sha256.New()
	h.Write([]byte("fishhawk:watch-clearance:"))
	if accountID != nil {
		h.Write(accountID[:])
	} else {
		h.Write([]byte("untenanted"))
	}
	h.Write([]byte{0})
	h.Write([]byte(repository))
	sum := h.Sum(nil)
	return int64(binary.BigEndian.Uint64(sum[:8])) //nolint:gosec // deliberate wrap: advisory-lock keys are opaque int64s
}

// clearanceFnContext is the context fn's transaction runs on once the lock is
// held: lockCtx's values (the pglock nesting marker among them) without its
// cancellation, bounded by ClearanceFnBudget. The caller can abandon the
// wait, but not a transaction that already holds the lock, so a commit is
// never cut off by the caller and a nil return always means COMMIT
// succeeded.
func clearanceFnContext(lockCtx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(lockCtx), ClearanceFnBudget)
}

// clearanceSeatFn wraps fn with the repository check: the lock is keyed by
// the caller's repository, so fn runs only when that is the seat's.
func clearanceSeatFn(repository string, fn func(ctx context.Context, tx pgx.Tx, seat Seat) error) func(ctx context.Context, tx pgx.Tx, seat Seat) error {
	return func(ctx context.Context, tx pgx.Tx, seat Seat) error {
		if seat.Repository != repository {
			return fmt.Errorf("%w: seat %s is %q, clearance named %q", ErrClearanceRepositoryMismatch, seat.ID, seat.Repository, repository)
		}
		return fn(ctx, tx, seat)
	}
}

// WithLiveSeatClearance implements Repository.
func (p *PostgresRepository) WithLiveSeatClearance(ctx context.Context, accountID, seatID, repository string, fn func(ctx context.Context, tx pgx.Tx, seat Seat) error) error {
	acct, err := accountParam(accountID)
	if err != nil {
		return err
	}
	id, err := uuid.Parse(seatID)
	if err != nil {
		return ErrNotFound
	}
	waitCtx, cancel := context.WithTimeout(ctx, ClearanceLockWait)
	defer cancel()
	locked := false
	err = pglock.WithSessionLock(waitCtx, p.pool, p.locks, clearanceLockKey(acct, repository),
		pglock.Options{Name: clearanceLockName, FnTimeout: ClearanceFnBudget},
		func(lockCtx context.Context) error {
			locked = true
			fnCtx, cancel := clearanceFnContext(lockCtx)
			defer cancel()
			return p.withLiveSeat(fnCtx, accountID, acct, id, clearanceSeatFn(repository, fn))
		})
	if err != nil && !locked {
		return fmt.Errorf("%w: %w", ErrClearanceLockUnavailable, err)
	}
	return err
}

// MemoryRepository is an in-memory Repository with the same account,
// uniqueness, retire and WithLiveSeat semantics, for tests. WithLiveSeat
// passes a nil pgx.Tx; fn must not call back into the repository's Retire
// (as in Postgres, that self-waits). Set the *Err fields to inject failures;
// Put seeds a row by construction (no validation), so a test can build a
// state the API refuses to produce.
type MemoryRepository struct {
	mu   sync.Mutex
	live sync.RWMutex // WithLiveSeat holds it shared across fn; Retire exclusive
	rows []Seat
	now  func() time.Time
	// clearance holds one 1-slot channel per (account, repository): the
	// in-memory clearance lock (guarded by mu).
	clearance map[string]chan struct{}

	AttachErr     error
	GetByTokenErr error
	GetLiveErr    error
	RetireErr     error
}

// NewMemoryRepository returns an empty MemoryRepository on the wall clock.
func NewMemoryRepository() *MemoryRepository {
	return &MemoryRepository{now: time.Now}
}

var _ Repository = (*MemoryRepository)(nil)

func copySeat(s Seat) Seat {
	s.Grants = append([]string{}, s.Grants...)
	if s.SpendCapUSD != nil {
		v := *s.SpendCapUSD
		s.SpendCapUSD = &v
	}
	if s.DelayThresholdMinutes != nil {
		v := *s.DelayThresholdMinutes
		s.DelayThresholdMinutes = &v
	}
	if s.RetiredAt != nil {
		v := *s.RetiredAt
		s.RetiredAt = &v
	}
	return s
}

func (m *MemoryRepository) clock() time.Time {
	if m.now == nil {
		return time.Now().UTC()
	}
	return m.now().UTC()
}

// Put stores s as-is (a copy), replacing a row with the same ID. An empty ID
// gets a fresh UUID. It returns the stored seat.
func (m *MemoryRepository) Put(s Seat) Seat {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s.ID == "" {
		s.ID = uuid.NewString()
	}
	s = copySeat(s)
	for i := range m.rows {
		if m.rows[i].ID == s.ID {
			m.rows[i] = s
			return copySeat(s)
		}
	}
	m.rows = append(m.rows, s)
	return copySeat(s)
}

// Seats returns every stored seat (all accounts), ordered by account,
// repository and generation.
func (m *MemoryRepository) Seats() []Seat {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Seat, 0, len(m.rows))
	for _, s := range m.rows {
		out = append(out, copySeat(s))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].AccountID != out[j].AccountID {
			return out[i].AccountID < out[j].AccountID
		}
		if out[i].Repository != out[j].Repository {
			return out[i].Repository < out[j].Repository
		}
		return out[i].Generation < out[j].Generation
	})
	return out
}

// Attach implements Repository.
func (m *MemoryRepository) Attach(_ context.Context, a AttachParams) (Seat, error) {
	if err := validateAttach(a); err != nil {
		return Seat{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.AttachErr != nil {
		return Seat{}, m.AttachErr
	}
	gen := 0
	for _, s := range m.rows {
		if s.TokenID == a.TokenID {
			return Seat{}, fmt.Errorf("watchseat: attach: token %s already binds seat %s", a.TokenID, s.ID)
		}
		if s.AccountID != a.AccountID || s.Repository != a.Repository {
			continue
		}
		if s.Live() {
			return Seat{}, fmt.Errorf("%w (%s)", ErrSeatExists, liveIndex)
		}
		if s.Generation > gen {
			gen = s.Generation
		}
	}
	s := Seat{
		ID: uuid.NewString(), AccountID: a.AccountID, Repository: a.Repository, Generation: gen + 1,
		Grants: a.Grants, SpendCapUSD: a.SpendCapUSD, DelayThresholdMinutes: a.DelayThresholdMinutes,
		TokenID: a.TokenID, AttachedBy: a.AttachedBy, CaptainSubject: a.CaptainSubject,
		CaptainSequence: a.CaptainSequence, Unproven: a.Unproven, ProofBasis: a.ProofBasis,
		AttachedAt: m.clock(),
	}
	s = copySeat(s)
	m.rows = append(m.rows, s)
	return copySeat(s), nil
}

// GetByToken implements Repository.
func (m *MemoryRepository) GetByToken(_ context.Context, accountID, tokenID string) (Seat, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.GetByTokenErr != nil {
		return Seat{}, m.GetByTokenErr
	}
	for _, s := range m.rows {
		if s.AccountID == accountID && s.TokenID == tokenID {
			return copySeat(s), nil
		}
	}
	return Seat{}, ErrNotFound
}

// GetLive implements Repository.
func (m *MemoryRepository) GetLive(_ context.Context, accountID, repository string) (Seat, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.GetLiveErr != nil {
		return Seat{}, m.GetLiveErr
	}
	if i := m.liveIndexLocked(accountID, repository); i >= 0 {
		return copySeat(m.rows[i]), nil
	}
	return Seat{}, ErrNotFound
}

func (m *MemoryRepository) liveIndexLocked(accountID, repository string) int {
	for i, s := range m.rows {
		if s.AccountID == accountID && s.Repository == repository && s.Live() {
			return i
		}
	}
	return -1
}

func (m *MemoryRepository) retireLocked(i int, r RetireParams) Seat {
	at := m.clock()
	m.rows[i].RetiredAt = &at
	m.rows[i].RetiredReason = r.Reason
	m.rows[i].RetiredBy = r.By
	m.rows[i].RetireNote = r.Note
	return copySeat(m.rows[i])
}

// Retire implements Repository.
func (m *MemoryRepository) Retire(_ context.Context, accountID, seatID string, r RetireParams) (Seat, error) {
	if err := validateRetire(r); err != nil {
		return Seat{}, err
	}
	m.live.Lock()
	defer m.live.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.RetireErr != nil {
		return Seat{}, m.RetireErr
	}
	for i, s := range m.rows {
		if s.ID != seatID || s.AccountID != accountID {
			continue
		}
		if !s.Live() {
			return copySeat(s), ErrSeatRetired
		}
		return m.retireLocked(i, r), nil
	}
	return Seat{}, ErrNotFound
}

// RetireLive implements Repository.
func (m *MemoryRepository) RetireLive(_ context.Context, accountID, repository string, eventSequence int64, r RetireParams) (Seat, error) {
	if err := validateRetire(r); err != nil {
		return Seat{}, err
	}
	m.live.Lock()
	defer m.live.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.RetireErr != nil {
		return Seat{}, m.RetireErr
	}
	i := m.liveIndexLocked(accountID, repository)
	if i < 0 {
		return Seat{}, ErrNotFound
	}
	if m.rows[i].CaptainSequence >= eventSequence {
		return copySeat(m.rows[i]), ErrSeatNewerThanEvent
	}
	return m.retireLocked(i, r), nil
}

// WithLiveSeat implements Repository with a nil pgx.Tx.
func (m *MemoryRepository) WithLiveSeat(ctx context.Context, accountID, seatID string, fn func(ctx context.Context, tx pgx.Tx, seat Seat) error) error {
	m.live.RLock()
	defer m.live.RUnlock()
	m.mu.Lock()
	var (
		seat  Seat
		found bool
	)
	for _, s := range m.rows {
		if s.ID == seatID && s.AccountID == accountID {
			seat, found = copySeat(s), true
			break
		}
	}
	m.mu.Unlock()
	if !found {
		return ErrNotFound
	}
	if !seat.Live() {
		return ErrSeatRetired
	}
	return fn(ctx, nil, seat)
}

// clearanceSlot returns the (account, repository) clearance lock channel.
func (m *MemoryRepository) clearanceSlot(accountID, repository string) chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.clearance == nil {
		m.clearance = map[string]chan struct{}{}
	}
	k := accountID + "\x00" + repository
	ch, ok := m.clearance[k]
	if !ok {
		ch = make(chan struct{}, 1)
		m.clearance[k] = ch
	}
	return ch
}

// WithLiveSeatClearance implements Repository with a per-(account,
// repository) lock and a nil pgx.Tx. It has no connection budget: the wait is
// bounded by ClearanceLockWait and the caller's ctx, and an ended wait
// returns ErrClearanceLockUnavailable. fn runs on the same detached,
// ClearanceFnBudget-bounded context as the Postgres store's.
func (m *MemoryRepository) WithLiveSeatClearance(ctx context.Context, accountID, seatID, repository string, fn func(ctx context.Context, tx pgx.Tx, seat Seat) error) error {
	slot := m.clearanceSlot(accountID, repository)
	waitCtx, cancel := context.WithTimeout(ctx, ClearanceLockWait)
	defer cancel()
	select {
	case slot <- struct{}{}:
	case <-waitCtx.Done():
		return fmt.Errorf("%w: %s: %w", ErrClearanceLockUnavailable, clearanceLockName, waitCtx.Err())
	}
	defer func() { <-slot }()
	fnCtx, fnCancel := clearanceFnContext(ctx)
	defer fnCancel()
	return m.WithLiveSeat(fnCtx, accountID, seatID, clearanceSeatFn(repository, fn))
}
