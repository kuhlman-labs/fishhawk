package captainrequest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// This file is the retirement evaluator (ADR-159 D4 Evaluation; #5935): the
// hooks production transitions call, the post-commit request-terminal
// cascade, and the bounded periodic sweep. docs/evaluate.md is its contract.
//
// The evaluator never decides a retirement itself. It selects CANDIDATES and
// calls Desk.Retire with a Recheck wrapping the predicate's source
// (predicates.go); Retire's chain check and that Recheck, both under the
// request lock, remain the only admission controls. Blocks are never read.

// maxCascadeDepth bounds a chain of request_closed cascades. Requests form a
// DAG (a request_closed reference must already exist at raise), so the cap is
// defence in depth, never the termination argument.
const maxCascadeDepth = 16

// EvaluatorOptions configures an Evaluator.
type EvaluatorOptions struct {
	// Logger receives the evaluator's WARN lines. nil selects slog.Default().
	Logger *slog.Logger
	// Now is the observation clock the sources read. nil selects the Desk's.
	Now func() time.Time
}

// Evaluator retires captain requests whose declared predicate became true.
// Every entry point is best-effort: it never returns or propagates an error
// to the transition that called it; the sweep repairs what a hook missed.
type Evaluator struct {
	desk   *Desk
	logger *slog.Logger
	now    func() time.Time

	// hookTimeout, sweepBatch and sweepInterval are the Desk's Limits with
	// each non-positive value replaced by its DefaultLimits value
	// (evaluatorLimits).
	hookTimeout   time.Duration
	sweepBatch    int
	sweepInterval time.Duration

	// mu serializes sweeps and guards cursor, the sequence of the last raised
	// entry the previous sweep examined (0 = start over).
	mu     sync.Mutex
	cursor int64

	// retire is Desk.Retire. Tests replace it with a counting seam.
	retire func(ctx context.Context, p RetireParams) (*Request, bool, error)
}

// NewEvaluator returns an Evaluator over desk and installs its post-commit
// request-terminal observer on the Desk, so every Answer, Withdraw, Dismiss,
// Retire and superseding Raise on that Desk cascades to request_closed
// dependents. Build ONE Desk per process and one Evaluator on it: a second
// Desk without an Evaluator fires no cascade (the sweep still repairs).
func NewEvaluator(desk *Desk, opts EvaluatorOptions) *Evaluator {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	now := opts.Now
	if now == nil {
		now = desk.now
	}
	e := &Evaluator{desk: desk, logger: logger, now: now, retire: desk.Retire}
	e.hookTimeout, e.sweepBatch, e.sweepInterval = evaluatorLimits(desk.limits)
	desk.setTerminalObserver(e.onRequestTerminal)
	return e
}

// evaluatorLimits returns HookTimeout, SweepBatch and SweepInterval from
// limits, each non-positive value replaced by its DefaultLimits value.
// NewDesk defaults Limits all-or-nothing, so a partially populated Limits
// leaves these zero, and a zero would give every hook an already-expired
// context, make Sweep read LIMIT 0 and index an empty batch, and make
// RunSweeper's time.NewTicker panic outside any recover.
func evaluatorLimits(limits Limits) (time.Duration, int, time.Duration) {
	def := DefaultLimits()
	hook, batch, interval := limits.HookTimeout, limits.SweepBatch, limits.SweepInterval
	if hook <= 0 {
		hook = def.HookTimeout
	}
	if batch <= 0 {
		batch = def.SweepBatch
	}
	if interval <= 0 {
		interval = def.SweepInterval
	}
	return hook, batch, interval
}

// hookDepthKey carries the cascade depth of a hook context. Its presence
// marks a context that is already detached and bounded by a hook.
type hookDepthKey struct{}

// guard runs one hook entry point. Unless ctx is already a hook context (a
// cascade link), it detaches ctx from the caller's cancellation and bounds it
// with Limits.HookTimeout, so the whole cascade shares ONE total deadline. A
// panic is recovered and logged at WARN; nothing reaches the caller.
func (e *Evaluator) guard(ctx context.Context, hook string, fn func(ctx context.Context)) {
	defer func() {
		if r := recover(); r != nil {
			e.logger.Warn("captain-request evaluator: hook panicked; the sweep repairs",
				slog.String("hook", hook), slog.String("panic", fmt.Sprint(r)))
		}
	}()
	if _, ok := ctx.Value(hookDepthKey{}).(int); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), e.hookTimeout)
		defer cancel()
		ctx = context.WithValue(ctx, hookDepthKey{}, 0)
	}
	fn(ctx)
}

// OnRunTerminal evaluates run_terminal and run_merged for runID. It is the
// run-terminal observer (run.TerminalRunObserver adapts to it).
func (e *Evaluator) OnRunTerminal(ctx context.Context, runID uuid.UUID) {
	e.guard(ctx, "run_terminal", func(ctx context.Context) {
		e.evaluateUUID(ctx, PredicateRunTerminal, runID)
		e.evaluateUUID(ctx, PredicateRunMerged, runID)
	})
}

// OnMergeEvidence evaluates run_merged for runID. The server calls it after
// each successful merge-evidence append.
func (e *Evaluator) OnMergeEvidence(ctx context.Context, runID uuid.UUID) {
	e.guard(ctx, "merge_evidence", func(ctx context.Context) {
		e.evaluateUUID(ctx, PredicateRunMerged, runID)
	})
}

// OnCampaignTerminal evaluates campaign_terminal for campaignID.
func (e *Evaluator) OnCampaignTerminal(ctx context.Context, campaignID uuid.UUID) {
	e.guard(ctx, "campaign_terminal", func(ctx context.Context) {
		e.evaluateUUID(ctx, PredicateCampaignTerminal, campaignID)
	})
}

// onRequestTerminal is the Desk's post-commit request-terminal observer
// (ADR-159 D4 Cascade). It retires each open request that declared
// request_closed on the closed request, each in its OWN Desk.Retire
// transaction taking only that request's lock. A candidate must share the
// closed request's account AND repository (in SQL) and name its ID after
// ParseID (in Go).
func (e *Evaluator) onRequestTerminal(ctx context.Context, account *uuid.UUID, repository string, id ID) {
	e.guard(ctx, "request_closed", func(ctx context.Context) {
		depth, _ := ctx.Value(hookDepthKey{}).(int)
		if depth >= maxCascadeDepth {
			e.logger.Warn("captain-request evaluator: cascade depth cap reached; the sweep repairs",
				slog.String("request", id.String()), slog.Int("depth", depth))
			return
		}
		ctx = context.WithValue(ctx, hookDepthKey{}, depth+1)
		key, err := containsKey(PredicateRequestClosed, id.String())
		if err != nil {
			e.warn("request_closed", nil, err)
			return
		}
		cands, err := e.candidates(ctx, cascadeCandidatesSQL, key, account, repository)
		if err != nil {
			e.warn("request_closed", nil, err)
			return
		}
		for _, c := range cands {
			e.retireFirst(ctx, "request_closed", c, 0, func(w RetirePredicate) bool {
				if w.Predicate != PredicateRequestClosed {
					return false
				}
				ref, err := ParseID(w.Ref)
				return err == nil && ref == id
			})
		}
	})
}

// evaluateUUID retires each open request that declared predicate on ref.
// Candidates are matched in SQL by JSONB containment on the canonical ref
// text and filtered in Go after uuid.Parse.
func (e *Evaluator) evaluateUUID(ctx context.Context, predicate Predicate, ref uuid.UUID) {
	key, err := containsKey(predicate, ref.String())
	if err != nil {
		e.warn(string(predicate), nil, err)
		return
	}
	cands, err := e.candidates(ctx, hookCandidatesSQL, key)
	if err != nil {
		e.warn(string(predicate), nil, err)
		return
	}
	for _, c := range cands {
		e.retireFirst(ctx, string(predicate), c, 0, func(w RetirePredicate) bool {
			if w.Predicate != predicate {
				return false
			}
			got, err := uuid.Parse(w.Ref)
			return err == nil && got == ref
		})
	}
}

// retireFirst calls Retire once per declared predicate match admits, in
// declaration order, until one retires. It reports whether the request
// retired and how many Retire calls failed. ErrClosed and a predicate that
// does not hold are benign; every other error is logged at WARN.
//
// A positive callTimeout bounds each Retire call on its own: the sweep passes
// HookTimeout, so a request lock held by a stuck transaction costs a sweep at
// most that per call (counted in Errors) instead of stalling it. Hooks pass
// 0: the hook's one total deadline (guard) already bounds every call.
func (e *Evaluator) retireFirst(ctx context.Context, hook string, c candidate, callTimeout time.Duration, match func(RetirePredicate) bool) (bool, int) {
	failed := 0
	for _, w := range c.retireWhen {
		if !match(w) {
			continue
		}
		rctx, cancel := ctx, context.CancelFunc(func() {})
		if callTimeout > 0 {
			rctx, cancel = context.WithTimeout(ctx, callTimeout)
		}
		_, retired, err := e.retire(rctx, RetireParams{
			Account: c.account, Repository: c.repository, ID: c.id, Predicate: w.Predicate,
			Recheck: recheckFor(c.account, c.repository, w, e.now),
		})
		cancel()
		if errors.Is(err, ErrClosed) {
			return false, failed
		}
		if err != nil {
			failed++
			e.warn(hook, &c, err)
			continue
		}
		if retired {
			return true, failed
		}
	}
	return false, failed
}

func (e *Evaluator) warn(hook string, c *candidate, err error) {
	attrs := []any{slog.String("hook", hook), slog.String("error", err.Error())}
	if c != nil {
		attrs = append(attrs, slog.String("repository", c.repository), slog.String("request", c.id.String()))
	}
	e.logger.Warn("captain-request evaluator: retirement not applied; the sweep repairs", attrs...)
}

// SweepResult reports one sweep: the open requests with predicates it
// examined, how many it retired, and how many Retire calls failed (a closed
// request and a predicate that does not hold are not failures).
type SweepResult struct {
	Examined int
	Retired  int
	Errors   int
}

// Sweep examines at most Limits.SweepBatch open requests that declared a
// retirement predicate, in raised-sequence order after an in-memory cursor
// that wraps to the start when a batch comes back short, and calls Retire
// once per declared predicate until one retires (ADR-159 D4: a bounded
// periodic sweep for missed transitions and expires_at). It is cross-account
// system work: the read carries no tenant GUC (postgres/tenant.go), and each
// retirement runs in Desk.Retire's own tenant transaction, each under its own
// HookTimeout deadline. The error is a failed candidate read; per-request
// failures, a Retire that hit its deadline included, are counted, logged and
// swallowed.
func (e *Evaluator) Sweep(ctx context.Context) (SweepResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	batch := e.sweepBatch
	cands, err := e.candidates(ctx, sweepCandidatesSQL, e.cursor, batch)
	if err != nil {
		return SweepResult{}, err
	}
	if len(cands) < batch {
		e.cursor = 0
	} else {
		e.cursor = cands[len(cands)-1].sequence
	}
	var res SweepResult
	for _, c := range cands {
		res.Examined++
		retired, failed := e.retireFirst(ctx, "sweep", c, e.hookTimeout, func(RetirePredicate) bool { return true })
		res.Errors += failed
		if retired {
			res.Retired++
		}
	}
	return res, nil
}

// RunSweeper runs Sweep every Limits.SweepInterval until ctx is done. A
// failed or panicking sweep is logged at WARN and the ticker continues.
func (e *Evaluator) RunSweeper(ctx context.Context) {
	t := time.NewTicker(e.sweepInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			e.sweepOnce(ctx)
		}
	}
}

func (e *Evaluator) sweepOnce(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			e.logger.Warn("captain-request evaluator: sweep panicked", slog.String("panic", fmt.Sprint(r)))
		}
	}()
	if _, err := e.Sweep(ctx); err != nil {
		e.logger.Warn("captain-request evaluator: sweep failed", slog.String("error", err.Error()))
	}
}

// candidate is one open request read from a raised entry.
type candidate struct {
	sequence   int64
	account    *uuid.UUID
	repository string
	id         ID
	retireWhen []RetirePredicate
}

// openRaised selects raised entries on the global chain with NO terminal
// entry for the same (account, kind, number): the no-terminal-entry
// anti-join every selector shares, so a closed request is never a candidate.
// The candidates are bounded by open requests; the rows the scan reads still
// grow with raised history (docs/evaluate.md, Hook cost). It reads the
// CHAIN, never the projection.
const openRaised = `SELECT r.sequence, r.account_id, r.payload FROM audit_entries r
	WHERE r.run_id IS NULL
	  AND r.category = 'captain_request_raised'
	  AND NOT EXISTS (SELECT 1 FROM audit_entries t
		WHERE t.run_id IS NULL
		  AND t.account_id IS NOT DISTINCT FROM r.account_id
		  AND t.category IN ('captain_request_answered', 'captain_request_withdrawn',
		                     'captain_request_dismissed', 'captain_request_retired')
		  AND t.payload->>'kind' = r.payload->>'kind'
		  AND t.payload->>'number' = r.payload->>'number')`

// hookCandidatesSQL matches the predicate AND its ref by JSONB containment on
// retire_when ($1 is [{"predicate": …, "ref": …}]).
const hookCandidatesSQL = openRaised + `
	  AND r.payload->'retire_when' @> $1::jsonb
	ORDER BY r.sequence`

// cascadeCandidatesSQL is hookCandidatesSQL scoped to the closed request's
// account ($2, NULL = untenanted) AND repository ($3): a request in another
// account or repository is never a candidate, whatever its ref says.
const cascadeCandidatesSQL = openRaised + `
	  AND r.payload->'retire_when' @> $1::jsonb
	  AND r.account_id IS NOT DISTINCT FROM $2
	  AND r.payload->>'repository' = $3
	ORDER BY r.sequence`

// sweepCandidatesSQL reads open requests with a non-empty retire_when after
// the cursor ($1), at most $2.
const sweepCandidatesSQL = openRaised + `
	  AND jsonb_typeof(r.payload->'retire_when') = 'array'
	  AND jsonb_array_length(r.payload->'retire_when') > 0
	  AND r.sequence > $1
	ORDER BY r.sequence
	LIMIT $2`

// containsKey is the JSONB containment operand for one predicate and ref.
func containsKey(predicate Predicate, ref string) (string, error) {
	b, err := json.Marshal([]RetirePredicate{{Predicate: predicate, Ref: ref}})
	if err != nil {
		return "", fmt.Errorf("captainrequest: containment key: %w", err)
	}
	return string(b), nil
}

// candidates runs one selector on the pool, with no tenant GUC (cross-account
// system work), and decodes each raised payload. A payload that does not
// decode to a valid reference is skipped: it names no request Retire could
// load.
func (e *Evaluator) candidates(ctx context.Context, sql string, args ...any) ([]candidate, error) {
	rows, err := e.desk.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("captainrequest: read retirement candidates: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (candidate, error) {
		var (
			c       candidate
			payload []byte
		)
		if err := row.Scan(&c.sequence, &c.account, &payload); err != nil {
			return candidate{}, err
		}
		var p RaisedPayload
		if err := json.Unmarshal(payload, &p); err != nil || !p.valid() {
			return candidate{sequence: c.sequence}, nil
		}
		c.repository, c.id, c.retireWhen = p.Repository, p.PayloadRef.ID(), p.RetireWhen
		return c, nil
	})
	if err != nil {
		return nil, fmt.Errorf("captainrequest: read retirement candidates: %w", err)
	}
	return out, nil
}
