package receiptcutover

import (
	"context"
	"errors"
	"math"
	"net"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

var (
	errAcquisition = errors.New("cutover acquisition deadline reached")
	errTotal       = errors.New("cutover total deadline reached")
	errClock       = errors.New("unreliable cutover clock")
	errPhase       = errors.New("missing cutover acquisition evidence")
	errWait        = errors.New("no positive cutover wait in milliseconds")
	errServerTime  = errors.New("invalid cutover server time")
)

// Start before the first possible dial. The owner serializes operations and
// defers stop on every exit. Only the watchdog runs alongside the owner.
type budget struct {
	mu sync.Mutex

	// Absolute deadlines in the elapsed domain, whose zero is evidence.Started.
	acquisition, total time.Duration
	read               func() clockSample
	last               clockSample
	elapsed            time.Duration
	evidence           acquisitionEvidence

	ctx       context.Context
	cancel    context.CancelFunc
	failure   error
	timer     *time.Timer
	done      chan struct{}
	transport net.Conn
	stopped   bool
}

// Keep the last successful upper bound even on a subsequent failure.
// Complete is false while any additional required lock is outstanding.
type acquisitionEvidence struct {
	Started  time.Time
	Elapsed  time.Duration
	Complete bool
}

type clockSample struct {
	instant time.Time // carries Go's monotonic reading
	wall    time.Time
	certain bool
}

func readClock() clockSample {
	now := time.Now()
	// Round(0) strips the monotonic reading. Equality means it was absent.
	wall := now.Round(0)
	return clockSample{instant: now, wall: wall, certain: now != wall} //nolint:staticcheck // QF1009: Equal ignores the field we need.
}

func startBudget(parent context.Context, a attempt) *budget {
	return startBudgetWithClock(parent, a, readClock)
}

func startBudgetWithClock(parent context.Context, a attempt, read func() clockSample) *budget {
	first := read()
	deadline := first.instant.Add(min(a.Acquisition, a.Total))
	ctx, cancel := context.WithCancel(parent)
	b := &budget{
		acquisition: a.Acquisition, total: a.Total,
		read: read, last: first, evidence: acquisitionEvidence{Started: first.instant},
		ctx: ctx, cancel: cancel,
		timer: time.NewTimer(watchDelay(deadline)),
		done:  make(chan struct{}),
	}
	go b.watch()
	return b
}

// Recheck the wall clock even with a stalled owner on platforms
// whose monotonic clock stops during suspend.
func watchDelay(deadline time.Time) time.Duration {
	return min(time.Second, time.Until(deadline))
}

// A window belongs to one operation. Use its deadline for the pgx call
// and its remaining time for server settings. Cancel the call context on
// return, leaving the independent watchdog armed between calls.
type budgetWindow struct {
	ctx       context.Context
	deadline  time.Time
	remaining time.Duration
	total     time.Duration
}

func (w budgetWindow) callContext() (context.Context, context.CancelFunc) {
	return context.WithDeadline(w.ctx, w.deadline)
}

// PostgreSQL's timeout GUCs are signed integer milliseconds. Zero as a
// configured cap means disabled. Never emit zero or round a wait up.
func (w budgetWindow) waitMillis(cap time.Duration) (int32, error) {
	d := w.remaining
	if cap != 0 {
		d = min(d, cap)
	}
	ms := min(d/time.Millisecond, math.MaxInt32)
	if ms < 1 {
		return 0, errWait
	}
	return int32(ms), nil
}

// sampleLocked charges the longer interval on each step. A pause seen
// only on the wall clock cannot be refunded by a later slow wall interval.
// Subtract before adding to avoid wrapping even at MaxInt64 duration.
func (b *budget) sampleLocked() (budgetWindow, error) {
	if b.failure != nil {
		return budgetWindow{}, b.failure
	}
	if err := b.ctx.Err(); err != nil {
		return budgetWindow{}, err
	}
	now := b.read()
	mono, wall := now.instant.Sub(b.last.instant), now.wall.Sub(b.last.wall)
	if !b.last.certain || !now.certain || mono < 0 || wall < 0 {
		return budgetWindow{}, b.failLocked(errClock)
	}
	step := max(mono, wall)
	if !b.evidence.Complete && b.acquisition < b.total && step >= b.acquisition-b.elapsed {
		return budgetWindow{}, b.failLocked(errAcquisition)
	}
	if step >= b.total-b.elapsed {
		return budgetWindow{}, b.failLocked(errTotal)
	}
	b.elapsed += step
	b.last = now
	total := b.total - b.elapsed
	remaining := total
	if !b.evidence.Complete {
		remaining = min(remaining, b.acquisition-b.elapsed)
	}
	deadline := now.instant.Add(remaining)
	b.timer.Reset(watchDelay(deadline))
	return budgetWindow{b.ctx, deadline, remaining, total}, nil
}

func (b *budget) failLocked(err error) error {
	b.failure = err
	b.cancel()
	return err
}

// Call before and after each required lock, including a late upgrade.
// Re-entering acquisition invalidates the old proof and rearms the
// original, possibly already exhausted, earlier deadline.
func (b *budget) acquiring() (budgetWindow, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.evidence.Complete = false
	return b.sampleLocked()
}

// Call only on successful return of the last required lock. Sampling and
// handoff are atomic with respect to watchdog expiry.
func (b *budget) acquired() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.evidence.Complete {
		return b.failLocked(errPhase)
	}
	if _, err := b.sampleLocked(); err != nil {
		return err
	}
	// There is only one timer. Even an already dispatched wake will
	// resample under this mutex and see only the total limit.
	b.evidence.Elapsed = b.elapsed
	b.evidence.Complete = true
	return nil
}

func (b *budget) acquisitionEvidence() acquisitionEvidence {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.evidence
}

// Call around each installation operation and again immediately before
// COMMIT, even after a successful final server check.
func (b *budget) installing() (budgetWindow, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.evidence.Complete {
		return budgetWindow{}, b.failLocked(errPhase)
	}
	return b.sampleLocked()
}

// Pair one early database reading with the total remaining AFTER its
// reply. Retain both instants for the final SQL predicate and readback.
// PostgreSQL timestamps have microsecond precision.
type serverWindow struct {
	sample, cutoff time.Time
}

func (b *budget) serverCutoff(stamp pgtype.Timestamptz) (serverWindow, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	w, err := b.sampleLocked()
	if err != nil {
		return serverWindow{}, err
	}
	cutoff := stamp.Time.Add(w.total.Truncate(time.Microsecond))
	if !stamp.Valid || stamp.InfinityModifier != pgtype.Finite || stamp.Time.IsZero() || !cutoff.After(stamp.Time) {
		return serverWindow{}, b.failLocked(errServerTime)
	}
	return serverWindow{stamp.Time, cutoff}, nil
}

// The one-shot DialFunc hands over the raw transport before returning it
// to pgx. A dial completing after cancellation must close its own socket.
func (b *budget) bindTransport(conn net.Conn) error {
	b.mu.Lock()
	_, err := b.sampleLocked()
	if err == nil {
		b.transport = conn
	}
	b.mu.Unlock()
	if err != nil {
		_ = conn.Close()
	}
	return err
}

func (b *budget) watch() {
	defer close(b.done)
	for {
		select {
		case <-b.ctx.Done():
		case <-b.timer.C:
		}
		b.mu.Lock()
		if b.stopped {
			b.mu.Unlock()
			return
		}
		_, err := b.sampleLocked()
		conn := b.transport
		b.mu.Unlock()
		if err != nil {
			if conn != nil {
				_ = conn.Close()
			}
			return
		}
	}
}

// Record a positive COMMIT reply immediately, before any further time
// evaluation. If expiry won, even a later reply cannot resolve this
// invocation. A winning reply says nothing about the time of release.
func (b *budget) acknowledgeCommit() bool {
	return b.stop()
}

// Join an in-flight close even if the caller is already canceled.
// Only acknowledgeCommit uses the result.
func (b *budget) stop() bool {
	b.mu.Lock()
	active := b.ctx.Err() == nil
	if active {
		b.stopped = true
		b.cancel()
	}
	b.timer.Stop()
	b.mu.Unlock()
	<-b.done
	return active
}
