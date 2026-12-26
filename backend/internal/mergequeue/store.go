package mergequeue

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/pglock"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// PostgresStore is the pgx-backed Store over merge_candidate_queue_entries
// (0101).
//
// Connection and lock contract (README.md § "Atomicity and lock order"): one
// mutation is ONE transaction on ONE pooled connection, under the per-base
// pg_advisory_xact_lock (a blocking lock: a mutation waits its turn rather
// than answering without deciding). Enqueue first takes a per-run lock, then
// every base lock it needs in ascending key order; the by-entry mutations
// take the entry's one base lock, then the entry row (FOR UPDATE). No path
// takes a row lock before an advisory lock, so the order is acyclic.
//
// Tenancy: every read and write runs on the raw pool with NO tenant GUC set,
// under the runtime role (a superuser today, which bypasses RLS). Account
// scoping is therefore EXPLICIT: every per-base read joins runs.account_id
// and matches the base's account (IS NOT DISTINCT FROM, so untenanted runs
// share one scope), and the lock key is per account.
type PostgresStore struct {
	pool *pgxpool.Pool
	// locks is the pool-wide pglock holder budget WithMergeIntentLock shares
	// with every other pglock helper on the pool, so lock holders alone can
	// never occupy every connection their fns need (README.md § "Merge-intent
	// lock").
	locks *pglock.Budget

	// afterLiveCheck is a test hook, nil in production: it runs inside
	// AdmitNext after the live-entry check found none and before the oldest
	// held entry is selected — the seam the lock-serialization test parks an
	// admitter on.
	afterLiveCheck func(ctx context.Context)
	// afterPeek is a test hook, nil in production: it runs inside Enqueue
	// after the active-entry peek and before the base locks — the seam the
	// settled-between-peek-and-lock test settles the peeked entry on.
	afterPeek func(ctx context.Context)
	// afterPromotePeek is a test hook, nil in production: it runs inside
	// Promote after the unlocked active-entry peek and before the locks.
	afterPromotePeek func(ctx context.Context)
	// afterPromotePosition is a test hook, nil in production: it runs inside
	// Promote after the old-position read and before the guarded write.
	afterPromotePosition func(ctx context.Context)
	// afterWithdrawPeek is a test hook, nil in production: it runs inside
	// WithdrawIntent after the unlocked active-entry peek and before the
	// base lock.
	afterWithdrawPeek func(ctx context.Context)

	// invalidationHook receives every non-empty speculative-train
	// invalidation set in the mutation's own transaction (WithInvalidationHook;
	// README.md § "Train"). nil: the invalidation still stands and one warning
	// is logged (runInvalidationHook).
	invalidationHook InvalidationHook
}

// StoreOption configures NewPostgresStore.
type StoreOption func(*PostgresStore)

// WithInvalidationHook installs the hook every order-changing write hands its
// invalidated candidates to, before COMMIT (#5648 installs the production
// hook, which appends merge_queue_candidate_invalidated).
func WithInvalidationHook(h InvalidationHook) StoreOption {
	return func(s *PostgresStore) { s.invalidationHook = h }
}

var (
	_ Store            = (*PostgresStore)(nil)
	_ Promoter         = (*PostgresStore)(nil)
	_ IntentWithdrawer = (*PostgresStore)(nil)
	_ EjectionReader   = (*PostgresStore)(nil)
	_ ReentryReader    = (*PostgresStore)(nil)
	_ Resumer          = (*PostgresStore)(nil)
)

// NewPostgresStore returns the Postgres queue store.
func NewPostgresStore(pool *pgxpool.Pool, opts ...StoreOption) *PostgresStore {
	s := &PostgresStore{pool: pool, locks: pglock.BudgetFor(pool)}
	for _, o := range opts {
		o(s)
	}
	return s
}

// trainSteps accumulates one transaction's reorderStep results per base, so
// the invalidation hook runs ONCE per base, after every write and before
// COMMIT (README.md § "Train").
type trainSteps struct {
	bases []Base
	sets  map[Base]*baseSteps
}

type baseSteps struct {
	revision    int64
	invalidated []Invalidation
}

func (t *trainSteps) add(base Base, r stepResult) {
	if !r.Found {
		return // the depth-1 fast path: no train row, nothing to record
	}
	if t.sets == nil {
		t.sets = map[Base]*baseSteps{}
	}
	b, ok := t.sets[base]
	if !ok {
		b = &baseSteps{}
		t.sets[base] = b
		t.bases = append(t.bases, base)
	}
	b.revision = r.Revision
	b.invalidated = append(b.invalidated, r.Invalidated...)
}

// invalidated is every recorded invalidation, base by base in step order;
// nil when none.
func (t *trainSteps) invalidated() []Invalidation {
	var out []Invalidation
	for _, base := range t.bases {
		out = append(out, t.sets[base].invalidated...)
	}
	return out
}

// trainStep runs one order-changing write through reorderStep and records
// its result.
func trainStep(ctx context.Context, tx pgx.Tx, steps *trainSteps, base Base, mutated uuid.UUID,
	cause InvalidationCause, write func(old trainSnapshot) (bool, error)) error {
	r, err := reorderStep(ctx, tx, base, mutated, cause, write)
	if err != nil {
		return err
	}
	steps.add(base, r)
	return nil
}

// recordInvalidations hands each base's invalidation set to the hook, once
// per base (runInvalidationHook); a hook error rolls the caller's whole
// transaction back.
func (s *PostgresStore) recordInvalidations(ctx context.Context, tx pgx.Tx, steps *trainSteps) error {
	for _, base := range steps.bases {
		b := steps.sets[base]
		if err := runInvalidationHook(ctx, tx, s.invalidationHook, base, b.revision, b.invalidated); err != nil {
			return err
		}
	}
	return nil
}

// settleCause is the D4 cause of a settle to state.
func settleCause(state State) InvalidationCause {
	switch state {
	case StateMerged:
		return CauseEntryMerged
	case StateEjected:
		return CauseEntryEjected
	}
	return CauseEntryDropped
}

// admissionStaleSQL is built from the Go constant (an integer, never input).
var admissionStaleSQL = fmt.Sprintf("interval '%d seconds'", int(AdmissionStaleAfter/time.Second))

const entryCols = `e.id, e.run_id, COALESCE(r.account_id::text, ''), e.repo, e.base_ref, e.state,
  COALESCE(e.phase, ''), COALESCE(e.eject_reason, ''), e.enqueued_at, e.anchored_head_sha,
  COALESCE(e.anchored_base_sha, ''), e.anchored_at, e.admitted_at, e.settled_at, e.updated_at,
  e.merge_intent_at, COALESCE(e.merge_intent_sequence, 0), e.admission_epoch,
  COALESCE(e.yield_reason, ''), COALESCE(e.yield_detail, ''), e.yielded_at, e.approval_wait_started_at,
  COALESCE(GREATEST(0, (EXTRACT(EPOCH FROM clock_timestamp() - e.yielded_at) * 1000000)::bigint), 0),
  e.order_key, COALESCE(GREATEST(0, (EXTRACT(EPOCH FROM clock_timestamp() - e.settled_at) * 1000000)::bigint), 0),
  e.yield_revision, e.row4_flag, e.approval_wait_open, e.gate_wait_started_at, e.gate_wait_epoch,
  e.gate_hold_tokens, e.gate_tokens_refilled_at, e.train_conflict_at, COALESCE(e.train_barrier, '')`

// effectiveKeySQL is an entry's queue-order key on alias e: the promote's
// order_key when set (0111), else enqueued_at. Every row without a promotion
// is therefore strict FIFO by eligibility time.
const effectiveKeySQL = `COALESCE(e.order_key, e.enqueued_at)`

const entryFrom = `
FROM merge_candidate_queue_entries e
JOIN runs r ON r.id = e.run_id`

// basePredicate scopes a per-base read to one account: $1 repo, $2 base ref,
// $3 account.
const basePredicate = `e.repo = $1 AND e.base_ref = $2 AND r.account_id IS NOT DISTINCT FROM $3`

func scanEntry(row pgx.Row, extra ...any) (Entry, error) {
	var e Entry
	var state, phase string
	var yieldAgeUS, settledAgeUS int64
	dest := append([]any{&e.ID, &e.RunID, &e.AccountID, &e.Repo, &e.BaseRef, &state,
		&phase, &e.EjectReason, &e.EnqueuedAt, &e.AnchoredHeadSHA,
		&e.AnchoredBaseSHA, &e.AnchoredAt, &e.AdmittedAt, &e.SettledAt, &e.UpdatedAt,
		&e.MergeIntentAt, &e.MergeIntentSequence, &e.AdmissionEpoch,
		&e.YieldReason, &e.YieldDetail, &e.YieldedAt, &e.ApprovalWaitStartedAt, &yieldAgeUS,
		&e.OrderKey, &settledAgeUS,
		&e.YieldRevision, &e.Row4Flag, &e.ApprovalWaitOpen, &e.GateWaitStartedAt, &e.GateWaitEpoch,
		&e.GateHoldTokens, &e.GateTokensRefilledAt, &e.TrainConflictAt, &e.TrainBarrier}, extra...)
	if err := row.Scan(dest...); err != nil {
		return Entry{}, err
	}
	e.State, e.Phase = State(state), Phase(phase)
	e.YieldAge = time.Duration(yieldAgeUS) * time.Microsecond
	e.SettledAge = time.Duration(settledAgeUS) * time.Microsecond
	return e, nil
}

// acctArg encodes a Base/Entry account string for IS NOT DISTINCT FROM ("" is
// NULL, the untenanted scope). Callers validate the string first.
func acctArg(account string) pgtype.UUID {
	id, err := uuid.Parse(account)
	if err != nil {
		return pgtype.UUID{}
	}
	return pgtype.UUID{Bytes: id, Valid: true}
}

func getEntryTx(ctx context.Context, tx pgx.Tx, id uuid.UUID) (Entry, error) {
	e, err := scanEntry(tx.QueryRow(ctx, `SELECT `+entryCols+entryFrom+` WHERE e.id = $1 FOR UPDATE OF e`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Entry{}, fmt.Errorf("entry %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return Entry{}, fmt.Errorf("mergequeue: read entry: %w", err)
	}
	return e, nil
}

func lockTx(ctx context.Context, tx pgx.Tx, keys ...int64) error {
	slices.Sort(keys)
	keys = slices.Compact(keys)
	for _, k := range keys {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, k); err != nil {
			return fmt.Errorf("mergequeue: advisory lock: %w", err)
		}
	}
	return nil
}

// Enqueue puts a run's pass in its base's queue. See README.md § "Enqueue".
func (s *PostgresStore) Enqueue(ctx context.Context, req EnqueueRequest) (EnqueueResult, error) {
	if req.RunID == uuid.Nil || req.BaseRef == "" || req.HeadSHA == "" {
		return EnqueueResult{}, fmt.Errorf("%w: run id, base ref and head sha are required", ErrInvalidRequest)
	}
	if req.Yield != nil {
		if err := req.Yield.validate(); err != nil {
			return EnqueueResult{}, err
		}
	}
	var out EnqueueResult
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var repo, acct string
		err := tx.QueryRow(ctx, `SELECT repo, COALESCE(account_id::text, '') FROM runs WHERE id = $1`, req.RunID).Scan(&repo, &acct)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("run %s: %w", req.RunID, ErrNotFound)
		}
		if err != nil {
			return fmt.Errorf("mergequeue: read run: %w", err)
		}
		// The per-run lock serializes every Enqueue of this run, so the
		// active entry peeked below can only stay put or be settled by a
		// by-entry mutation before the base locks are held.
		if err := lockTx(ctx, tx, runLockKey(req.RunID)); err != nil {
			return err
		}
		var peekID uuid.UUID
		var peekRepo, peekBase string
		err = tx.QueryRow(ctx, `SELECT id, repo, base_ref FROM merge_candidate_queue_entries
WHERE run_id = $1 AND state IN ('held', 'live')`, req.RunID).Scan(&peekID, &peekRepo, &peekBase)
		peeked := err == nil
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("mergequeue: read active entry: %w", err)
		}
		if s.afterPeek != nil {
			s.afterPeek(ctx)
		}
		keys := []int64{lockKey(acct, repo, req.BaseRef)}
		if peeked {
			keys = append(keys, lockKey(acct, peekRepo, peekBase))
		}
		if err := lockTx(ctx, tx, keys...); err != nil {
			return err
		}

		// Re-read the peeked entry under its base lock: a by-entry mutation
		// may have settled it after the peek, and a terminal row is never
		// re-anchored (the run re-enters with a fresh row).
		var cur *Entry
		if peeked {
			e, err := getEntryTx(ctx, tx, peekID)
			if err != nil {
				return err
			}
			if e.State.Active() {
				cur = &e
			}
		}
		newBase := Base{AccountID: acct, Repo: repo, BaseRef: req.BaseRef}
		var steps trainSteps
		switch {
		case cur != nil && cur.Repo == repo && cur.BaseRef == req.BaseRef:
			var e Entry
			var changed bool
			// Same-base re-anchor arm, step 1: a moved head invalidates the
			// entry's own candidate and everything behind it (head_changed).
			if err := trainStep(ctx, tx, &steps, newBase, cur.ID, CauseHeadChanged, func(trainSnapshot) (bool, error) {
				var err error
				e, changed, err = reanchorTx(ctx, tx, *cur, req.HeadSHA, req.BaseSHA)
				return changed && cur.AnchoredHeadSHA != req.HeadSHA, err
			}); err != nil {
				return err
			}
			out = EnqueueResult{Entry: e, Outcome: EnqueueReanchored, AnchorChanged: changed}
			if req.MergeIntent {
				e, recorded, err := markIntentTx(ctx, tx, e, req.IntentSequence)
				if err != nil {
					return err
				}
				out.Entry, out.IntentRecorded = e, recorded
			}
			// A live entry is never marked: merge_run's yield applies only to
			// an entry that is not holding the line.
			if req.Yield != nil && out.Entry.State == StateHeld { // Enqueue marker live-row guard
				// Step 2: the marked HELD entry leaves the train (entry_yielded).
				if err := trainStep(ctx, tx, &steps, newBase, cur.ID, CauseEntryYielded, func(trainSnapshot) (bool, error) {
					var err error
					e, err = markYieldTx(ctx, tx, out.Entry, *req.Yield)
					return true, err
				}); err != nil {
					return err
				}
				out.Entry, out.Marked = e, true
			}
		case cur != nil:
			// Base-change arm: the drop on the OLD base (base_changed), then
			// the insert on the new one (entry_joined).
			var dropped Entry
			if err := trainStep(ctx, tx, &steps, cur.Base(), cur.ID, CauseBaseChanged, func(trainSnapshot) (bool, error) {
				var err error
				dropped, err = settleTx(ctx, tx, cur.ID, StateDropped, ReasonBaseChanged)
				return true, err
			}); err != nil {
				return err
			}
			e, err := insertStep(ctx, tx, &steps, newBase, req, repo)
			if err != nil {
				return err
			}
			out = EnqueueResult{Entry: e, Outcome: EnqueueBaseChanged, Dropped: &dropped, IntentRecorded: req.MergeIntent, Marked: req.Yield != nil}
		default:
			e, err := insertStep(ctx, tx, &steps, newBase, req, repo)
			if err != nil {
				return err
			}
			out = EnqueueResult{Entry: e, Outcome: EnqueueInserted, IntentRecorded: req.MergeIntent, Marked: req.Yield != nil}
		}
		out.Invalidated = steps.invalidated()
		if err := s.recordInvalidations(ctx, tx, &steps); err != nil {
			return err
		}
		if out.IntentRecorded {
			return recordIntentTx(ctx, tx, out.Entry.RunID, req.RecordIntent)
		}
		return nil
	})
	if err != nil {
		return EnqueueResult{}, err
	}
	return out, nil
}

// insertStep is insertTx through reorderStep (entry_joined): a tail insert
// leaves the train prefix whole.
func insertStep(ctx context.Context, tx pgx.Tx, steps *trainSteps, base Base, req EnqueueRequest, repo string) (Entry, error) {
	var e Entry
	err := trainStep(ctx, tx, steps, base, uuid.Nil, CauseEntryJoined, func(trainSnapshot) (bool, error) {
		var err error
		e, err = insertTx(ctx, tx, req, repo)
		return true, err
	})
	return e, err
}

// insertTx inserts a held row at the base's tail with no order_key (a fresh
// row is never promoted, so a re-entry joins behind every held entry):
// enqueued_at (the FIFO key),
// anchored_at, (with MergeIntent) merge_intent_at and (with Yield) yielded_at
// are one database-clock instant, and merge_intent_sequence and the yield
// reason and detail are stamped in the same statement. A marked insert is a
// marker write: its yield_revision is 1 and its row4_flag the marker's Row4.
func insertTx(ctx context.Context, tx pgx.Tx, req EnqueueRequest, repo string) (Entry, error) {
	var id uuid.UUID
	var yieldReason, yieldDetail string
	var row4 bool
	if req.Yield != nil {
		yieldReason, yieldDetail, row4 = req.Yield.Reason, req.Yield.Detail, req.Yield.Row4
	}
	if err := tx.QueryRow(ctx, `INSERT INTO merge_candidate_queue_entries
  (run_id, repo, base_ref, state, enqueued_at, anchored_head_sha, anchored_base_sha, anchored_at, merge_intent_at, merge_intent_sequence,
   yield_reason, yield_detail, yielded_at, yield_revision, row4_flag)
SELECT $1, $2, $3, 'held', c.ts, $4, NULLIF($5, ''), c.ts, CASE WHEN $6::bool THEN c.ts END,
  CASE WHEN $6::bool THEN NULLIF($7::bigint, 0) END,
  NULLIF($8::text, ''), CASE WHEN $8::text <> '' THEN NULLIF($9::text, '') END, CASE WHEN $8::text <> '' THEN c.ts END,
  CASE WHEN $8::text <> '' THEN 1 ELSE 0 END, $8::text <> '' AND $10::bool
FROM (SELECT clock_timestamp() AS ts) c
RETURNING id`, req.RunID, repo, req.BaseRef, req.HeadSHA, req.BaseSHA, req.MergeIntent, req.IntentSequence,
		yieldReason, yieldDetail, row4).Scan(&id); err != nil {
		return Entry{}, fmt.Errorf("mergequeue: insert entry: %w", err)
	}
	return getEntryTx(ctx, tx, id)
}

// reanchorTx moves an active entry's anchor in place, keeping its state,
// phase and enqueued_at. An unchanged anchor writes nothing.
func reanchorTx(ctx context.Context, tx pgx.Tx, cur Entry, headSHA, baseSHA string) (Entry, bool, error) {
	if cur.AnchoredHeadSHA == headSHA && cur.AnchoredBaseSHA == baseSHA {
		return cur, false, nil
	}
	if _, err := tx.Exec(ctx, `UPDATE merge_candidate_queue_entries
SET anchored_head_sha = $2, anchored_base_sha = NULLIF($3, ''), anchored_at = clock_timestamp()
WHERE id = $1`, cur.ID, headSHA, baseSHA); err != nil {
		return Entry{}, false, fmt.Errorf("mergequeue: reanchor entry: %w", err)
	}
	e, err := getEntryTx(ctx, tx, cur.ID)
	return e, true, err
}

// markYieldTx stamps a HELD entry's yield marker: reason and detail are the
// request's, and yielded_at keeps an existing value (COALESCE), so a re-marked
// entry stays in the same yield episode and its approval-wait anchor is kept;
// an unmarked entry continues m.Continue's cleared episode when its base ref
// matches (yieldContinueSQL), else stamps the database clock. It is a marker
// write: yield_revision is bumped and row4_flag ORs m.Row4. The caller
// guarantees the entry is held (a live row is never marked; the 0109 CHECK
// refuses one).
func markYieldTx(ctx context.Context, tx pgx.Tx, cur Entry, m YieldMarker) (Entry, error) {
	contAt, contBase := m.continueArgs()
	if _, err := tx.Exec(ctx, `UPDATE merge_candidate_queue_entries
SET yield_reason = $2, yield_detail = NULLIF($3, ''), yielded_at = COALESCE(yielded_at, `+yieldContinueSQL+`, clock_timestamp()),
    yield_revision = yield_revision + 1, row4_flag = row4_flag OR $6::bool
WHERE id = $1`, cur.ID, m.Reason, m.Detail, contAt, contBase, m.Row4); err != nil {
		return Entry{}, fmt.Errorf("mergequeue: mark yield: %w", err)
	}
	return getEntryTx(ctx, tx, cur.ID)
}

// markIntentTx stamps an active entry's merge_intent_at, and seq as its
// merge_intent_sequence in the SAME statement, when merge_intent_at is NULL,
// and reports whether it did; an already-set intent writes nothing, so a
// recorded sequence is never overwritten.
func markIntentTx(ctx context.Context, tx pgx.Tx, cur Entry, seq int64) (Entry, bool, error) {
	if cur.MergeIntentAt != nil {
		return cur, false, nil
	}
	if _, err := tx.Exec(ctx, `UPDATE merge_candidate_queue_entries
SET merge_intent_at = clock_timestamp(), merge_intent_sequence = NULLIF($2::bigint, 0)
WHERE id = $1 AND merge_intent_at IS NULL`, cur.ID, seq); err != nil {
		return Entry{}, false, fmt.Errorf("mergequeue: mark merge intent: %w", err)
	}
	e, err := getEntryTx(ctx, tx, cur.ID)
	return e, true, err
}

// recordIntentTx runs a merge-intent call's record-before-commit callback
// on the run's Status read inside tx; its error rolls the call back.
func recordIntentTx(ctx context.Context, tx pgx.Tx, runID uuid.UUID, record RecordIntentFunc) error {
	if record == nil {
		return nil
	}
	st, found, err := activeForRun(ctx, tx, runID)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("mergequeue: run %s has no active entry to record intent on", runID)
	}
	if err := record(ctx, st); err != nil {
		return fmt.Errorf("%w: %w", ErrIntentUnrecorded, err)
	}
	return nil
}

// settleTx moves an ACTIVE entry to a terminal state. It is the ONE place
// every settle reaches (Settle, SettleAt, Enqueue's base-change drop and
// WithdrawIntent), so it also clears the ADR-150 D6 train-conflict hold of
// every held entry BEHIND the settled one on its base (clearConflictBehindSQL),
// before the settle, while the entry's own state is still readable.
func settleTx(ctx context.Context, tx pgx.Tx, id uuid.UUID, state State, reason string) (Entry, error) {
	if _, err := tx.Exec(ctx, clearConflictBehindSQL, id); err != nil { // settle conflict-hold clear
		return Entry{}, fmt.Errorf("mergequeue: clear train-conflict holds: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE merge_candidate_queue_entries
SET state = $2, eject_reason = NULLIF($3, ''), settled_at = clock_timestamp()
WHERE id = $1 AND state IN ('held', 'live')`, id, string(state), reason); err != nil {
		return Entry{}, fmt.Errorf("mergequeue: settle entry: %w", err)
	}
	return getEntryTx(ctx, tx, id)
}

// clearConflictBehindSQL clears the train-conflict hold of every held entry
// BEHIND the active entry $1 on its base and account: every held entry when
// $1 is live (live sorts first), else every held entry whose (effective key,
// id) is after $1's. Queue order here INCLUDES yielded entries by their key
// (approval condition 3), so settling a yielded entry ahead clears a hold
// behind it.
const clearConflictBehindSQL = `UPDATE merge_candidate_queue_entries h SET train_conflict_at = NULL
FROM runs hr, merge_candidate_queue_entries s JOIN runs sr ON sr.id = s.run_id
WHERE s.id = $1 AND s.state IN ('held', 'live') AND hr.id = h.run_id
  AND h.repo = s.repo AND h.base_ref = s.base_ref AND hr.account_id IS NOT DISTINCT FROM sr.account_id
  AND h.state = 'held' AND h.train_conflict_at IS NOT NULL AND h.id <> s.id
  AND (s.state = 'live' OR (COALESCE(h.order_key, h.enqueued_at), h.id) > (COALESCE(s.order_key, s.enqueued_at), s.id))`

// AdmitNext admits the base's first UNMARKED held entry by effective key
// (effectiveKeySQL, id) when the base has no live one. See README.md §
// "AdmitNext".
func (s *PostgresStore) AdmitNext(ctx context.Context, base Base) (Admission, error) {
	return s.admit(ctx, base, nil)
}

// AdmitNextReclaiming is AdmitNext that also re-claims a live admitted or
// advancing entry admitted before req.AdmittedBefore (a database-clock
// instant), recording every re-claim through req.Record before COMMIT. See
// README.md § "AdmitNextReclaiming".
func (s *PostgresStore) AdmitNextReclaiming(ctx context.Context, req ReclaimRequest) (Admission, error) {
	switch {
	case req.AdmittedBefore.IsZero():
		return Admission{}, fmt.Errorf("%w: a re-claiming admission requires the boot instant (AdmittedBefore)", ErrInvalidRequest)
	case req.Record == nil:
		return Admission{}, fmt.Errorf("%w: a Record callback is required (a re-claim never commits unrecorded)", ErrInvalidRequest)
	}
	return s.admit(ctx, req.Base, &req)
}

// DatabaseNow reads the database clock (clock_timestamp()).
func (s *PostgresStore) DatabaseNow(ctx context.Context) (time.Time, error) {
	var now time.Time
	if err := s.pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return time.Time{}, fmt.Errorf("mergequeue: read database clock: %w", err)
	}
	return now, nil
}

// reclaimablePhasesSQL are the live phases a re-claim may take over: the
// admission's own steps (ADR-093 D8). verifying, unverified, passed, merging
// and settling are never re-claimed.
const reclaimablePhasesSQL = `('` + string(PhaseAdmitted) + `', '` + string(PhaseAdvancing) + `')`

// admit is the ONE admit transaction AdmitNext and AdmitNextReclaiming share
// (reclaim nil: AdmitNext): the same base lock, live check, held select and
// re-claim UPDATE, so the yielded-row skip and the re-claim's column
// preservation are one path (ADR-093 D8 ruling R6).
func (s *PostgresStore) admit(ctx context.Context, base Base, reclaim *ReclaimRequest) (Admission, error) {
	if err := base.validate(); err != nil {
		return Admission{}, err
	}
	acct := acctArg(base.AccountID)
	var admittedBefore *time.Time // NULL for AdmitNext: the disjunct is false
	if reclaim != nil {
		admittedBefore = &reclaim.AdmittedBefore
	}
	var out Admission
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockTx(ctx, tx, lockKey(base.AccountID, base.Repo, base.BaseRef)); err != nil {
			return err
		}
		var stale bool
		live, err := scanEntry(tx.QueryRow(ctx, `SELECT `+entryCols+`,
  COALESCE(e.phase IN `+reclaimablePhasesSQL+` AND (e.admitted_at <= clock_timestamp() - `+admissionStaleSQL+`
    OR e.admitted_at < $4::timestamptz), false)`+entryFrom+`
WHERE `+basePredicate+` AND e.state = 'live'
ORDER BY e.admitted_at, e.id
LIMIT 1
FOR UPDATE OF e`, base.Repo, base.BaseRef, acct, admittedBefore), &stale)
		switch {
		case err == nil && stale:
			// A crash mid-admission: re-claim it so exactly one pump re-runs
			// the (idempotent) admission work. ONLY admitted_at and the epoch
			// move: the anchor, order_key, enqueued_at, the yield columns and
			// approval_wait_started_at are kept (R6).
			if _, err := tx.Exec(ctx, `UPDATE merge_candidate_queue_entries
SET admitted_at = clock_timestamp(), admission_epoch = admission_epoch + 1
WHERE id = $1`, live.ID); err != nil {
				return fmt.Errorf("mergequeue: reclaim admission: %w", err)
			}
			e, err := getEntryTx(ctx, tx, live.ID)
			if err != nil {
				return err
			}
			if err := rebindCandidateEpochTx(ctx, tx, e); err != nil { // re-claim candidate epoch rebind
				return err
			}
			if reclaim != nil {
				if err := reclaim.Record(ctx, tx, e); err != nil { // AdmitNextReclaiming record-before-commit
					return fmt.Errorf("%w: %w", ErrReclaimUnrecorded, err)
				}
			}
			out = Admission{Admitted: true, Readmitted: true, Entry: &e}
			return nil
		case err == nil:
			out = Admission{Entry: &live}
			return nil
		case !errors.Is(err, pgx.ErrNoRows):
			return fmt.Errorf("mergequeue: read live entry: %w", err)
		}
		if s.afterLiveCheck != nil {
			s.afterLiveCheck(ctx)
		}
		// ADR-156 D3: a standing operator merge window admits nothing, the A2
		// occupant exemption below included (README.md § "Operator merge
		// window"). A stale live re-claim above is untouched.
		if stands, err := admitWindowBarrierTx(ctx, tx, base, &out); err != nil || stands { // ADR-156 D3 admission barrier
			return err
		}
		// ADR-152 D2: an occupied base admits only its occupant's own entry
		// (README.md § "Base ownership").
		if occupied, err := s.admitOccupiedTx(ctx, tx, base, &out); err != nil || occupied {
			return err
		}
		// A yielded (marked) held entry is skipped entirely: clearing its
		// marker is the only way back in (ADR-112 R3).
		next, err := scanEntry(tx.QueryRow(ctx, `SELECT `+entryCols+entryFrom+`
WHERE `+basePredicate+` AND e.state = 'held' AND e.yielded_at IS NULL
ORDER BY `+effectiveKeySQL+`, e.id
LIMIT 1
FOR UPDATE OF e`, base.Repo, base.BaseRef, acct))
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("mergequeue: read next held entry: %w", err)
		}
		e, err := admitHeldTx(ctx, tx, next.ID)
		if err != nil {
			return err
		}
		out = Admission{Admitted: true, Entry: &e}
		return nil
	})
	if err != nil {
		return Admission{}, err
	}
	return out, nil
}

// admitWindowBarrierTx is admit's ADR-156 D3 barrier, under its base lock:
// a standing window (waiting or in effect) sets out.Window and reports true,
// so nothing is admitted.
func admitWindowBarrierTx(ctx context.Context, tx pgx.Tx, base Base, out *Admission) (bool, error) {
	w, err := MergeWindowStandsTx(ctx, tx, base)
	if err != nil || w == nil {
		return false, err
	}
	id := w.ID
	*out = Admission{Window: &id}
	return true, nil
}

// MergeWindowBarrierError is ErrMergeWindowBarrier (errors.Is matches it)
// naming the standing window that refused a barrier-checked write: a pass
// start, a candidate creation or a late candidate result (ADR-156 D3).
type MergeWindowBarrierError struct {
	Window MergeWindow
}

func (e *MergeWindowBarrierError) Error() string {
	return fmt.Sprintf("%v: window %s (pull request #%d) on %s %s", ErrMergeWindowBarrier,
		e.Window.ID, e.Window.PRNumber, e.Window.Repo, e.Window.BaseRef)
}

// Is matches ErrMergeWindowBarrier.
func (*MergeWindowBarrierError) Is(target error) bool { return target == ErrMergeWindowBarrier }

// MergeWindowPassStarter is the ADR-156 W2 atomic pass start and its W1
// return to place, reached through a type assertion (fakes are unchanged).
type MergeWindowPassStarter interface {
	StartEntryPass(ctx context.Context, req StartEntryPassRequest) (StartEntryPassResult, error)
	ReturnEntryToPrePass(ctx context.Context, entryID uuid.UUID, epoch int64) (Entry, error)
	StartCandidatePass(ctx context.Context, req StartCandidatePassRequest) (Candidate, error)
	ReturnCandidateToPrePass(ctx context.Context, candidateID uuid.UUID) (Candidate, error)
}

var _ MergeWindowPassStarter = (*PostgresStore)(nil)

// PassRecordFunc records a pass start (the server's merge-candidate trigger
// append, through audit.AppendChainedTx) INSIDE the transaction that starts
// the pass. An error rolls the whole start back.
type PassRecordFunc func(ctx context.Context, tx pgx.Tx) error

// StartEntryPassRequest starts one entry-path verify pass for RunID on Base.
type StartEntryPassRequest struct {
	RunID  uuid.UUID
	Base   Base
	Record PassRecordFunc
}

// StartEntryPassResult is StartEntryPass's verdict. Entry is the run's live
// entry on the base after the call (nil when it has none); Stamped reports
// this call moved it to phase verifying.
type StartEntryPassResult struct {
	Entry   *Entry
	Stamped bool
}

// passStartPhasesSQL are the live pre-pass phases StartEntryPass stamps
// verifying from (ADR-156 W2, approval condition C2): every non-terminal
// phase a pass can start from, passed included (a same-base rebase keeps
// passed, and the holds-the-line path starts from unverified). verifying is
// already stamped; merging and settling never start a pass, so a trigger on
// them commits alone, as before.
const passStartPhasesSQL = `('` + string(PhaseAdmitted) + `', '` + string(PhaseAdvancing) + `', '` +
	string(PhaseUnverified) + `', '` + string(PhasePassed) + `')`

// StartEntryPass is the ATOMIC entry-path pass start (ADR-156 W2): ONE
// transaction under the base lock that refuses a standing window
// (*MergeWindowBarrierError, nothing written and Record not called), then
// calls Record, then compare-and-swaps the run's live entry on the base from
// a pre-pass phase (passStartPhasesSQL) to verifying, then commits. A
// non-live entry or another phase commits the trigger alone. A Record error,
// or a crash before COMMIT, rolls back both, so a committed verifying phase
// always has its trigger.
func (s *PostgresStore) StartEntryPass(ctx context.Context, req StartEntryPassRequest) (StartEntryPassResult, error) {
	if req.RunID == uuid.Nil || req.Record == nil {
		return StartEntryPassResult{}, fmt.Errorf("%w: run id and a Record callback are required", ErrInvalidRequest)
	}
	if err := req.Base.validate(); err != nil {
		return StartEntryPassResult{}, err
	}
	base := req.Base
	var out StartEntryPassResult
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockTx(ctx, tx, lockKey(base.AccountID, base.Repo, base.BaseRef)); err != nil {
			return err
		}
		stands, err := MergeWindowStandsTx(ctx, tx, base)
		if err != nil {
			return err
		}
		if stands != nil { // ADR-156 D3 pass-start barrier
			return &MergeWindowBarrierError{Window: *stands}
		}
		if err := req.Record(ctx, tx); err != nil {
			return err
		}
		var id uuid.UUID
		err = tx.QueryRow(ctx, `UPDATE merge_candidate_queue_entries e SET phase = '`+string(PhaseVerifying)+`'
FROM runs r
WHERE r.id = e.run_id AND e.run_id = $4 AND `+basePredicate+`
  AND e.state = 'live' AND e.phase IN `+passStartPhasesSQL+`
RETURNING e.id`, base.Repo, base.BaseRef, acctArg(base.AccountID), req.RunID).Scan(&id)
		switch {
		case err == nil:
			out.Stamped = true
		case !errors.Is(err, pgx.ErrNoRows):
			return fmt.Errorf("mergequeue: stamp pass start: %w", err)
		}
		e, err := scanEntry(tx.QueryRow(ctx, `SELECT `+entryCols+entryFrom+`
WHERE `+basePredicate+` AND e.run_id = $4 AND e.state = 'live'`, base.Repo, base.BaseRef, acctArg(base.AccountID), req.RunID))
		switch {
		case err == nil:
			out.Entry = &e
		case !errors.Is(err, pgx.ErrNoRows):
			return fmt.Errorf("mergequeue: read started entry: %w", err)
		}
		return nil
	})
	if err != nil {
		return StartEntryPassResult{}, err
	}
	return out, nil
}

// ReturnEntryToPrePass is the ADR-156 W1 return to place: a LIVE entry in
// phase verifying at epoch returns to held at its ORIGINAL place (enqueued_at
// kept, phase and admitted_at cleared), the Unadmit transition, after a pass
// start the slot grant refused under a window. Any other state, epoch or
// phase is ErrStateConflict and writes nothing.
func (s *PostgresStore) ReturnEntryToPrePass(ctx context.Context, entryID uuid.UUID, epoch int64) (Entry, error) {
	return s.unadmit(ctx, entryID, epoch, PhaseVerifying)
}

// admitHeldTx makes the held entry id live at a new admission epoch and
// rebinds its candidates to that epoch, under the caller's base lock.
func admitHeldTx(ctx context.Context, tx pgx.Tx, id uuid.UUID) (Entry, error) {
	if _, err := tx.Exec(ctx, `UPDATE merge_candidate_queue_entries
SET state = 'live', phase = $2, admitted_at = clock_timestamp(), admission_epoch = admission_epoch + 1
WHERE id = $1 AND state = 'held'`, id, string(PhaseAdmitted)); err != nil {
		return Entry{}, fmt.Errorf("mergequeue: admit entry: %w", err)
	}
	e, err := getEntryTx(ctx, tx, id)
	if err != nil {
		return Entry{}, err
	}
	if err := rebindCandidateEpochTx(ctx, tx, e); err != nil { // admission candidate epoch rebind
		return Entry{}, err
	}
	return e, nil
}

// rebindCandidateEpochTx rebinds the admitted entry's LIVE candidates to its
// new admission epoch, in the admission's own transaction (ADR-150 D7,
// approval condition 2): a candidate result committed with the pre-bump epoch
// then changes nothing, while a candidate built while its entry was held
// still commits after admission. A plain admission changes no order, so no
// candidate is invalidated and the train revision is untouched; the occupant
// admission ahead of the line reorders through trainStep (admitOccupiedTx).
func rebindCandidateEpochTx(ctx context.Context, tx pgx.Tx, e Entry) error {
	if _, err := tx.Exec(ctx, `UPDATE merge_queue_candidates SET admission_epoch = $2
WHERE entry_id = $1 AND account_id IS NOT DISTINCT FROM $3 AND state IN `+liveCandidateStatesSQL,
		e.ID, e.AdmissionEpoch, acctArg(e.AccountID)); err != nil {
		return fmt.Errorf("mergequeue: rebind candidate admission epoch: %w", err)
	}
	return nil
}

// withEntry runs fn in one transaction holding the entry's base lock and its
// row lock. The base lock is derived from a plain read first; repo and
// base_ref never change on a row, so the key stays correct.
func (s *PostgresStore) withEntry(ctx context.Context, id uuid.UUID, fn func(tx pgx.Tx, cur Entry) error) error {
	if id == uuid.Nil {
		return fmt.Errorf("%w: entry id is required", ErrInvalidRequest)
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var repo, baseRef, acct string
		err := tx.QueryRow(ctx, `SELECT e.repo, e.base_ref, COALESCE(r.account_id::text, '')`+entryFrom+` WHERE e.id = $1`, id).
			Scan(&repo, &baseRef, &acct)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("entry %s: %w", id, ErrNotFound)
		}
		if err != nil {
			return fmt.Errorf("mergequeue: read entry base: %w", err)
		}
		if err := lockTx(ctx, tx, lockKey(acct, repo, baseRef)); err != nil {
			return err
		}
		cur, err := getEntryTx(ctx, tx, id)
		if err != nil {
			return err
		}
		return fn(tx, cur)
	})
}

func stateConflict(cur Entry, want string) error {
	return fmt.Errorf("%w: entry %s is %s, want %s", ErrStateConflict, cur.ID, cur.State, want)
}

// epochConflict is a CAS refusal: the entry is no longer live at the epoch
// the caller's decision was made against.
func epochConflict(cur Entry, epoch int64) error {
	return fmt.Errorf("%w: entry %s is %s at admission epoch %d, want live at epoch %d",
		ErrStateConflict, cur.ID, cur.State, cur.AdmissionEpoch, epoch)
}

// phaseConflict is a phase CAS refusal (#4876): the entry is live at the
// epoch but has moved past the phase the caller's decision was made against.
func phaseConflict(cur Entry, epoch int64, want Phase) error {
	return fmt.Errorf("%w: entry %s is %s, phase %q at admission epoch %d, want live, phase %q at epoch %d",
		ErrStateConflict, cur.ID, cur.State, cur.Phase, cur.AdmissionEpoch, want, epoch)
}

// Unadmit returns a live entry to held at its ORIGINAL place (enqueued_at is
// kept), clearing its phase and admitted_at, for a transient admission
// failure. It is a compare-and-swap on the admission epoch: an entry that is
// not live, or was re-admitted since epoch, is ErrStateConflict and is not
// touched.
func (s *PostgresStore) Unadmit(ctx context.Context, entryID uuid.UUID, epoch int64) (Entry, error) {
	return s.unadmit(ctx, entryID, epoch, "")
}

// UnadmitPassed is Unadmit with one more compare-and-swap condition: the
// entry's phase is passed (#4876), for a merge-on-pass readvance applied
// outside the run's merge-intent lock. SetPhase keeps the admission epoch, so
// the epoch check alone cannot see a concurrent pump that stamped merging (or
// settling) and claimed the dispatch; a phase other than passed is
// ErrStateConflict and writes nothing.
func (s *PostgresStore) UnadmitPassed(ctx context.Context, entryID uuid.UUID, epoch int64) (Entry, error) {
	return s.unadmit(ctx, entryID, epoch, PhasePassed)
}

// unadmit is Unadmit, UnadmitPassed and ReturnEntryToPrePass: phase, when
// non-empty, is the phase the live entry must also be in; empty accepts any
// phase.
func (s *PostgresStore) unadmit(ctx context.Context, entryID uuid.UUID, epoch int64, phase Phase) (Entry, error) {
	var out Entry
	err := s.withEntry(ctx, entryID, func(tx pgx.Tx, cur Entry) error {
		if cur.State != StateLive || cur.AdmissionEpoch != epoch { // Unadmit admission-epoch CAS
			return epochConflict(cur, epoch)
		}
		if phase != "" && cur.Phase != phase { // UnadmitPassed / ReturnEntryToPrePass phase CAS (#4876)
			return phaseConflict(cur, epoch, phase)
		}
		var steps trainSteps
		if err := trainStep(ctx, tx, &steps, cur.Base(), cur.ID, CauseEntryUnadmitted, func(trainSnapshot) (bool, error) {
			if _, err := tx.Exec(ctx, `UPDATE merge_candidate_queue_entries
SET state = 'held', phase = NULL, admitted_at = NULL
WHERE id = $1`, cur.ID); err != nil {
				return false, fmt.Errorf("mergequeue: unadmit entry: %w", err)
			}
			return true, nil
		}); err != nil {
			return err
		}
		e, err := getEntryTx(ctx, tx, cur.ID)
		if err != nil {
			return err
		}
		out = e
		return s.recordInvalidations(ctx, tx, &steps)
	})
	if err != nil {
		return Entry{}, err
	}
	return out, nil
}

// SetPhase records a LIVE entry's phase, a compare-and-swap on the admission
// epoch: an entry that is not live, or was re-admitted since epoch, is
// ErrStateConflict and is not touched; an unchanged phase writes nothing.
func (s *PostgresStore) SetPhase(ctx context.Context, entryID uuid.UUID, epoch int64, phase Phase) (Entry, error) {
	if phase == "" {
		return Entry{}, fmt.Errorf("%w: phase is required", ErrInvalidRequest)
	}
	var out Entry
	err := s.withEntry(ctx, entryID, func(tx pgx.Tx, cur Entry) error {
		if cur.State != StateLive || cur.AdmissionEpoch != epoch { // SetPhase admission-epoch CAS
			return epochConflict(cur, epoch)
		}
		if cur.Phase == phase {
			out = cur
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE merge_candidate_queue_entries SET phase = $2 WHERE id = $1`, cur.ID, string(phase)); err != nil {
			return fmt.Errorf("mergequeue: set phase: %w", err)
		}
		e, err := getEntryTx(ctx, tx, cur.ID)
		out = e
		return err
	})
	if err != nil {
		return Entry{}, err
	}
	return out, nil
}

// Reanchor moves an active entry's anchored head (and base tip) in place,
// keeping state, phase and enqueued_at. A terminal entry is
// ErrStateConflict; an unchanged anchor writes nothing.
func (s *PostgresStore) Reanchor(ctx context.Context, entryID uuid.UUID, headSHA, baseSHA string) (Entry, error) {
	if headSHA == "" {
		return Entry{}, fmt.Errorf("%w: head sha is required", ErrInvalidRequest)
	}
	var out Entry
	err := s.withEntry(ctx, entryID, func(tx pgx.Tx, cur Entry) error {
		if !cur.State.Active() {
			return stateConflict(cur, "held or live")
		}
		e, err := s.reanchorStep(ctx, tx, cur, headSHA, baseSHA)
		out = e
		return err
	})
	if err != nil {
		return Entry{}, err
	}
	return out, nil
}

// ReanchorAt is Reanchor for the admission owner: a compare-and-swap on the
// admission epoch. An entry that is not live, or was re-admitted since epoch,
// is ErrStateConflict and is not touched; an unchanged anchor writes nothing.
func (s *PostgresStore) ReanchorAt(ctx context.Context, entryID uuid.UUID, epoch int64, headSHA, baseSHA string) (Entry, error) {
	if headSHA == "" {
		return Entry{}, fmt.Errorf("%w: head sha is required", ErrInvalidRequest)
	}
	var out Entry
	err := s.withEntry(ctx, entryID, func(tx pgx.Tx, cur Entry) error {
		if cur.State != StateLive || cur.AdmissionEpoch != epoch { // ReanchorAt admission-epoch CAS
			return epochConflict(cur, epoch)
		}
		e, err := s.reanchorStep(ctx, tx, cur, headSHA, baseSHA)
		out = e
		return err
	})
	if err != nil {
		return Entry{}, err
	}
	return out, nil
}

// reanchorStep is reanchorTx through reorderStep (head_changed). Only a moved
// HEAD (Hₖ, what a candidate is built on) is an order mutation: a
// base-SHA-only move is written but invalidates nothing, and an unchanged
// anchor writes nothing.
func (s *PostgresStore) reanchorStep(ctx context.Context, tx pgx.Tx, cur Entry, headSHA, baseSHA string) (Entry, error) {
	e := cur
	var steps trainSteps
	if err := trainStep(ctx, tx, &steps, cur.Base(), cur.ID, CauseHeadChanged, func(trainSnapshot) (bool, error) {
		var changed bool
		var err error
		e, changed, err = reanchorTx(ctx, tx, cur, headSHA, baseSHA)
		return changed && cur.AnchoredHeadSHA != headSHA, err
	}); err != nil {
		return Entry{}, err
	}
	return e, s.recordInvalidations(ctx, tx, &steps)
}

// settleStep is settleTx through reorderStep, with the settle's D4 cause.
func (s *PostgresStore) settleStep(ctx context.Context, tx pgx.Tx, cur Entry, state State, reason string) (SettleResult, error) {
	var e Entry
	var steps trainSteps
	if err := trainStep(ctx, tx, &steps, cur.Base(), cur.ID, settleCause(state), func(trainSnapshot) (bool, error) {
		var err error
		e, err = settleTx(ctx, tx, cur.ID, state, reason)
		return true, err
	}); err != nil {
		return SettleResult{}, err
	}
	out := SettleResult{Entry: e, Settled: true, Invalidated: steps.invalidated()}
	return out, s.recordInvalidations(ctx, tx, &steps)
}

// validateSettle refuses a malformed settle before any SQL runs.
func validateSettle(state State, reason string) error {
	if !state.Terminal() {
		return fmt.Errorf("%w: settle state %q is not merged, ejected or dropped", ErrInvalidRequest, state)
	}
	if state != StateMerged && reason == "" {
		return fmt.Errorf("%w: a %s entry requires a reason", ErrInvalidRequest, state)
	}
	return nil
}

// SettleAt is Settle for the admission owner and merge-on-pass resume-branch
// decisions (the passed branch uses SettlePassed): a compare-and-swap on the
// admission epoch. An already-terminal entry writes nothing and returns that
// entry (Settled=false), like Settle; a held entry, or a live one re-admitted
// since epoch, is ErrStateConflict and is not touched.
func (s *PostgresStore) SettleAt(ctx context.Context, entryID uuid.UUID, epoch int64, state State, reason string) (SettleResult, error) {
	return s.settleAt(ctx, entryID, epoch, "", state, reason)
}

// SettlePassed is SettleAt with one more compare-and-swap condition: the
// entry's phase is passed (#5154), for a merge-on-pass passed-branch settle
// applied outside the run's merge-intent lock. SetPhase keeps the admission
// epoch, so the epoch check alone cannot see a concurrent pump that stamped
// merging (or settling) and claimed the dispatch; a phase other than passed
// is ErrStateConflict and writes nothing. The phase check runs before the
// settle's train step, so a refusal also invalidates nothing (ADR-150 D4): no
// candidate is invalidated, the train revision does not move and the
// InvalidationHook is not called. An already-terminal entry is SettleAt's
// no-op (Settled=false).
func (s *PostgresStore) SettlePassed(ctx context.Context, entryID uuid.UUID, epoch int64, state State, reason string) (SettleResult, error) {
	return s.settleAt(ctx, entryID, epoch, PhasePassed, state, reason)
}

// settleAt is SettleAt and SettlePassed: phase, when non-empty, is the phase
// the live entry must also be in; empty accepts any phase.
func (s *PostgresStore) settleAt(ctx context.Context, entryID uuid.UUID, epoch int64, phase Phase, state State, reason string) (SettleResult, error) {
	if err := validateSettle(state, reason); err != nil {
		return SettleResult{}, err
	}
	var out SettleResult
	err := s.withEntry(ctx, entryID, func(tx pgx.Tx, cur Entry) error {
		if cur.State.Terminal() {
			out = SettleResult{Entry: cur}
			return nil
		}
		if cur.State != StateLive || cur.AdmissionEpoch != epoch { // SettleAt admission-epoch CAS
			return epochConflict(cur, epoch)
		}
		if phase != "" && cur.Phase != phase { // SettlePassed phase CAS (#5154)
			return phaseConflict(cur, epoch, phase)
		}
		var err error
		out, err = s.settleStep(ctx, tx, cur, state, reason)
		return err
	})
	if err != nil {
		return SettleResult{}, err
	}
	return out, nil
}

// Settle moves an active entry to merged, ejected or dropped. Ejected and
// dropped require a reason. On an already-terminal entry it writes nothing
// and returns that entry with its first state (Settled=false).
func (s *PostgresStore) Settle(ctx context.Context, entryID uuid.UUID, state State, reason string) (SettleResult, error) {
	if err := validateSettle(state, reason); err != nil {
		return SettleResult{}, err
	}
	var out SettleResult
	err := s.withEntry(ctx, entryID, func(tx pgx.Tx, cur Entry) error {
		if !cur.State.Active() {
			out = SettleResult{Entry: cur}
			return nil
		}
		var err error
		out, err = s.settleStep(ctx, tx, cur, state, reason)
		return err
	})
	if err != nil {
		return SettleResult{}, err
	}
	return out, nil
}

// MarkMergeIntent records the operator's merge intent on an ACTIVE entry,
// stamping req.IntentSequence as merge_intent_sequence in the same statement.
// A terminal entry is ErrStateConflict; an already-set intent writes nothing
// (the recorded sequence is never overwritten) and calls no record
// (IntentRecorded=false). req.Record, when non-nil, runs inside the
// transaction after the write and before commit; its error rolls the write
// back (ErrIntentUnrecorded). A nil req records with neither. Lock order is
// SetPhase's.
func (s *PostgresStore) MarkMergeIntent(ctx context.Context, entryID uuid.UUID, req *MergeIntentRequest) (MergeIntentResult, error) {
	var seq int64
	var record RecordIntentFunc
	if req != nil {
		seq, record = req.IntentSequence, req.Record
	}
	var out MergeIntentResult
	err := s.withEntry(ctx, entryID, func(tx pgx.Tx, cur Entry) error {
		if !cur.State.Active() {
			return stateConflict(cur, "held or live")
		}
		e, recorded, err := markIntentTx(ctx, tx, cur, seq)
		if err != nil {
			return err
		}
		out = MergeIntentResult{Entry: e, IntentRecorded: recorded}
		if !recorded {
			return nil
		}
		return recordIntentTx(ctx, tx, e.RunID, record)
	})
	if err != nil {
		return MergeIntentResult{}, err
	}
	return out, nil
}

// ApprovalWait starts or continues the head-of-line approval wait of a LIVE
// entry (ADR-112 R3): a compare-and-swap on the admission epoch that stamps
// approval_wait_started_at once per yield episode (COALESCE: a readvance, a
// re-admission, a stale re-claim and, docs/adr/112 A3.7, a ClearYield never
// reset it, so a later approval-fold block in the same episode gets no fresh
// window and judges EXPIRED at once), marks the wait open
// (approval_wait_open) and judges window's expiry against the anchor on the
// database clock, in one transaction. A held or
// terminal entry, or one re-admitted since epoch, is ErrStateConflict and is
// not touched; window <= 0 is ErrInvalidRequest. See README.md § "Yield".
func (s *PostgresStore) ApprovalWait(ctx context.Context, entryID uuid.UUID, epoch int64, window time.Duration) (ApprovalWaitResult, error) {
	return s.approvalWait(ctx, entryID, epoch, "", window)
}

// ApprovalWaitPassed is ApprovalWait with one more compare-and-swap
// condition: the entry's phase is passed (#5154), for a merge-on-pass
// await_approval wait applied outside the run's merge-intent lock. SetPhase
// keeps the admission epoch, so the epoch check alone cannot see a concurrent
// pump that stamped merging (or settling) and claimed the dispatch; a phase
// other than passed is ErrStateConflict and writes nothing (no anchor is
// stamped, approval_wait_open is unchanged and nothing is judged).
func (s *PostgresStore) ApprovalWaitPassed(ctx context.Context, entryID uuid.UUID, epoch int64, window time.Duration) (ApprovalWaitResult, error) {
	return s.approvalWait(ctx, entryID, epoch, PhasePassed, window)
}

// approvalWait is ApprovalWait and ApprovalWaitPassed: phase, when non-empty,
// is the phase the live entry must also be in; empty accepts any phase.
func (s *PostgresStore) approvalWait(ctx context.Context, entryID uuid.UUID, epoch int64, phase Phase, window time.Duration) (ApprovalWaitResult, error) {
	if window <= 0 {
		return ApprovalWaitResult{}, fmt.Errorf("%w: approval wait window %s, want a positive duration", ErrInvalidRequest, window)
	}
	var out ApprovalWaitResult
	err := s.withEntry(ctx, entryID, func(tx pgx.Tx, cur Entry) error {
		if cur.State != StateLive || cur.AdmissionEpoch != epoch { // ApprovalWait admission-epoch CAS
			return epochConflict(cur, epoch)
		}
		if phase != "" && cur.Phase != phase { // ApprovalWaitPassed phase CAS (#5154)
			return phaseConflict(cur, epoch, phase)
		}
		if _, err := tx.Exec(ctx, `UPDATE merge_candidate_queue_entries
SET approval_wait_started_at = COALESCE(approval_wait_started_at, clock_timestamp()), approval_wait_open = true
WHERE id = $1`, cur.ID); err != nil {
			return fmt.Errorf("mergequeue: start approval wait: %w", err)
		}
		e, err := getEntryTx(ctx, tx, cur.ID)
		if err != nil {
			return err
		}
		var remainingUS int64
		if err := tx.QueryRow(ctx, `SELECT GREATEST(0, (EXTRACT(EPOCH FROM
  (approval_wait_started_at + $2::bigint * interval '1 microsecond') - clock_timestamp()) * 1000000)::bigint)
FROM merge_candidate_queue_entries WHERE id = $1`, cur.ID, window.Microseconds()).Scan(&remainingUS); err != nil {
			return fmt.Errorf("mergequeue: judge approval wait: %w", err)
		}
		out = ApprovalWaitResult{Entry: e, Expired: remainingUS == 0, Remaining: time.Duration(remainingUS) * time.Microsecond}
		return nil
	})
	if err != nil {
		return ApprovalWaitResult{}, err
	}
	return out, nil
}

// gateRefillSQL is the hold budget's refill period in seconds, built from the
// Go constant (an integer, never input).
var gateRefillSQL = fmt.Sprintf("%d", int64(GateHoldRefill/time.Second))

// gateOpenSQL opens an admission epoch's merge-gate window ($1 entry, $2
// epoch, $3 window in microseconds) in ONE statement on the database clock
// (docs/adr/112 A3.2/A3.7, approval condition "GateWait refill"):
//
//   - charge: the previous window's hold, bounded by the window, is charged
//     to the refill clock (clock = gate_tokens_refilled_at + LEAST(window,
//     now - gate_wait_started_at)), so the time a row spends holding never
//     refills it; clock never passes now (the previous spend stamped
//     gate_tokens_refilled_at <= gate_wait_started_at);
//   - refill: k = floor((now - clock) / GateHoldRefill), CLAMPED to [0,
//     GateHoldBudget] (a refill clock in the future accrues nothing; no
//     negative remainder is carried); available = LEAST(budget, tokens + k);
//   - spend: with available > 0, one token is spent, the window stamped
//     (gate_wait_started_at = now, gate_wait_epoch = $2) in the same
//     statement, and gate_tokens_refilled_at moves to now when the bucket was
//     full or capped, the clock was NULL or in the future, else to clock +
//     k * refill (the remainder kept), never past now. With available = 0
//     NOTHING is written and no row is returned.
var gateOpenSQL = `WITH c AS (SELECT clock_timestamp() AS now),
a AS (
  SELECT e.gate_hold_tokens::bigint AS tokens, c.now,
    CASE WHEN e.gate_tokens_refilled_at IS NOT NULL AND e.gate_wait_started_at IS NOT NULL
      THEN e.gate_tokens_refilled_at + LEAST($3::bigint * interval '1 microsecond', GREATEST(interval '0', c.now - e.gate_wait_started_at))
      ELSE e.gate_tokens_refilled_at END AS clock
  FROM merge_candidate_queue_entries e, c WHERE e.id = $1),
r AS (
  SELECT a.*, CASE WHEN a.clock IS NULL THEN 0
    ELSE floor(EXTRACT(EPOCH FROM a.now - a.clock) / ` + gateRefillSQL + `)::bigint END AS kraw
  FROM a),
k AS (
  SELECT r.*, GREATEST(0, LEAST(` + fmt.Sprint(GateHoldBudget) + `, r.kraw)) AS k FROM r)
UPDATE merge_candidate_queue_entries e SET
  gate_hold_tokens = LEAST(` + fmt.Sprint(GateHoldBudget) + `, k.tokens + k.k) - 1,
  gate_wait_started_at = k.now, gate_wait_epoch = $2,
  gate_tokens_refilled_at = CASE
    WHEN k.clock IS NULL OR k.clock > k.now OR k.tokens + k.kraw >= ` + fmt.Sprint(GateHoldBudget) + ` THEN k.now
    ELSE k.clock + k.k * interval '` + gateRefillSQL + ` seconds' END
FROM k
WHERE e.id = $1 AND LEAST(` + fmt.Sprint(GateHoldBudget) + `, k.tokens + k.k) > 0
RETURNING e.id`

// GateWait opens or continues the merge-gate window of a LIVE entry at epoch
// (docs/adr/112 A3.2/A3.7), a compare-and-swap on state live and the
// admission epoch, in one transaction on the database clock only. When
// gate_wait_epoch already equals epoch the window CONTINUES (no spend: a (b)
// hold then a (c) hold in one epoch spends one token) and expiry is judged
// against gate_wait_started_at. Otherwise the epoch opens a FRESH window:
// the refill accrues lazily and one hold token is spent atomically with the
// stamp (gateOpenSQL); an empty budget answers NoToken and writes nothing.
// It never reads or writes approval_wait_started_at or approval_wait_open. A
// held or terminal entry, or one re-admitted since epoch, is ErrStateConflict
// and is not touched; window <= 0 is ErrInvalidRequest. See README.md §
// "Yield".
func (s *PostgresStore) GateWait(ctx context.Context, entryID uuid.UUID, epoch int64, window time.Duration) (GateWaitResult, error) {
	if window <= 0 {
		return GateWaitResult{}, fmt.Errorf("%w: merge-gate wait window %s, want a positive duration", ErrInvalidRequest, window)
	}
	var out GateWaitResult
	err := s.withEntry(ctx, entryID, func(tx pgx.Tx, cur Entry) error {
		if cur.State != StateLive || cur.AdmissionEpoch != epoch { // GateWait admission-epoch CAS
			return epochConflict(cur, epoch)
		}
		if cur.GateWaitEpoch == nil || *cur.GateWaitEpoch != epoch { // GateWait once-per-epoch window
			var id uuid.UUID
			err := tx.QueryRow(ctx, gateOpenSQL, cur.ID, epoch, window.Microseconds()).Scan(&id)
			if errors.Is(err, pgx.ErrNoRows) { // GateWait empty budget: nothing written
				out = GateWaitResult{Entry: cur, NoToken: true}
				return nil
			}
			if err != nil {
				return fmt.Errorf("mergequeue: open merge-gate window: %w", err)
			}
			out.Opened = true
		}
		e, err := getEntryTx(ctx, tx, cur.ID)
		if err != nil {
			return err
		}
		var remainingUS int64
		if err := tx.QueryRow(ctx, `SELECT GREATEST(0, (EXTRACT(EPOCH FROM
  (gate_wait_started_at + $2::bigint * interval '1 microsecond') - clock_timestamp()) * 1000000)::bigint)
FROM merge_candidate_queue_entries WHERE id = $1`, cur.ID, window.Microseconds()).Scan(&remainingUS); err != nil {
			return fmt.Errorf("mergequeue: judge merge-gate window: %w", err)
		}
		out.Entry, out.Expired, out.Remaining = e, remainingUS == 0, time.Duration(remainingUS)*time.Microsecond
		return nil
	})
	if err != nil {
		return GateWaitResult{}, err
	}
	return out, nil
}

// Yield moves a LIVE entry at epoch to held and marks it yielded, in ONE
// statement (ADR-112 R3): state held, phase and admitted_at cleared,
// enqueued_at and order_key kept (a cleared row rejoins at its original
// effective key),
// yield_reason, yield_detail and yielded_at (database clock, or the
// marker's continued episode when the base ref matches it: yieldContinueSQL)
// stamped, yield_revision bumped, row4_flag ORed with marker.Row4, and
// approval_wait_started_at kept. It is a compare-and-swap on the
// admission epoch: a held or terminal entry, or one re-admitted since epoch,
// is ErrStateConflict and is not touched. An empty reason is
// ErrInvalidRequest.
func (s *PostgresStore) Yield(ctx context.Context, entryID uuid.UUID, epoch int64, marker YieldMarker) (Entry, error) {
	return s.yield(ctx, entryID, epoch, "", marker)
}

// YieldPassed is Yield with one more compare-and-swap condition: the entry's
// phase is passed (#4876), for a merge-on-pass yield applied outside the
// run's merge-intent lock. SetPhase keeps the admission epoch, so the epoch
// check alone cannot see a concurrent pump that stamped merging (or settling)
// and claimed the dispatch; a phase other than passed is ErrStateConflict and
// writes nothing (no marker, yield_revision unchanged).
func (s *PostgresStore) YieldPassed(ctx context.Context, entryID uuid.UUID, epoch int64, marker YieldMarker) (Entry, error) {
	return s.yield(ctx, entryID, epoch, PhasePassed, marker)
}

// yield is Yield and YieldPassed: phase, when non-empty, is the phase the
// live entry must also be in; empty accepts any phase.
func (s *PostgresStore) yield(ctx context.Context, entryID uuid.UUID, epoch int64, phase Phase, marker YieldMarker) (Entry, error) {
	if err := marker.validate(); err != nil {
		return Entry{}, err
	}
	var out Entry
	err := s.withEntry(ctx, entryID, func(tx pgx.Tx, cur Entry) error {
		if cur.State != StateLive || cur.AdmissionEpoch != epoch { // Yield admission-epoch CAS
			return epochConflict(cur, epoch)
		}
		if phase != "" && cur.Phase != phase { // YieldPassed phase CAS (#4876)
			return phaseConflict(cur, epoch, phase)
		}
		contAt, contBase := marker.continueArgs()
		var steps trainSteps
		if err := trainStep(ctx, tx, &steps, cur.Base(), cur.ID, CauseEntryYielded, func(trainSnapshot) (bool, error) {
			if _, err := tx.Exec(ctx, `UPDATE merge_candidate_queue_entries
SET state = 'held', phase = NULL, admitted_at = NULL,
    yield_reason = $2, yield_detail = NULLIF($3, ''), yielded_at = COALESCE(`+yieldContinueSQL+`, clock_timestamp()),
    yield_revision = yield_revision + 1, row4_flag = row4_flag OR $6::bool
WHERE id = $1`, cur.ID, marker.Reason, marker.Detail, contAt, contBase, marker.Row4); err != nil {
				return false, fmt.Errorf("mergequeue: yield entry: %w", err)
			}
			return true, nil
		}); err != nil {
			return err
		}
		e, err := getEntryTx(ctx, tx, cur.ID)
		if err != nil {
			return err
		}
		out = e
		return s.recordInvalidations(ctx, tx, &steps)
	})
	if err != nil {
		return Entry{}, err
	}
	return out, nil
}

// yieldContinueSQL is the episode continuation of a yield write ($4 the
// continued yielded_at, $5 its base ref, YieldMarker.Continue): the continued
// yielded_at when the row's base_ref equals it, WHATEVER the head or reason
// (docs/adr/112 A3.7), else NULL (the caller COALESCEs to the database clock,
// a new episode).
const yieldContinueSQL = `CASE WHEN base_ref = $5::text THEN $4::timestamptz END`

// yieldCASTx runs one compare-and-swap UPDATE on a yielded entry: set is the
// SET clause, args from $4; every such write bumps yield_revision. The
// predicate is the marker's identity (docs/adr/112 A3.6): state held, marked,
// the anchored head the caller judged ($2) and the revision it read ($3). A
// continued episode reuses (anchored head, yielded_at), so only the revision
// tells a delayed probe's stale read from a newer marker. A row matching none
// is ErrStateConflict and is not touched.
//
// order, when non-nil, makes the write an order mutation: it runs through
// reorderStep with cause, and order(cur) reports whether the committed write
// changed the train (ClearYield always; ReanchorYielded only on a moved head).
func (s *PostgresStore) yieldCASTx(ctx context.Context, op string, entryID uuid.UUID, headSHA string, revision int64,
	cause InvalidationCause, order func(cur Entry) bool, set string, args ...any) (Entry, error) {
	if headSHA == "" || revision < 0 {
		return Entry{}, fmt.Errorf("%w: %s requires the anchored head sha and a non-negative yield revision", ErrInvalidRequest, op)
	}
	var out Entry
	err := s.withEntry(ctx, entryID, func(tx pgx.Tx, cur Entry) error {
		write := func(trainSnapshot) (bool, error) {
			tag, err := tx.Exec(ctx, `UPDATE merge_candidate_queue_entries SET `+set+`, yield_revision = yield_revision + 1
WHERE id = $1 AND state = 'held' AND yielded_at IS NOT NULL AND anchored_head_sha = $2 AND yield_revision = $3`, // yield marker CAS
				append([]any{cur.ID, headSHA, revision}, args...)...)
			if err != nil {
				return false, fmt.Errorf("mergequeue: %s: %w", op, err)
			}
			if tag.RowsAffected() == 0 {
				return false, fmt.Errorf("%w: %s: entry %s is %s at head %q revision %d (yielded at %v), want held and marked at head %q revision %d",
					ErrStateConflict, op, cur.ID, cur.State, cur.AnchoredHeadSHA, cur.YieldRevision, cur.YieldedAt, headSHA, revision)
			}
			return order != nil && order(cur), nil
		}
		var steps trainSteps
		if order == nil {
			if _, err := write(trainSnapshot{}); err != nil {
				return err
			}
		} else if err := trainStep(ctx, tx, &steps, cur.Base(), cur.ID, cause, write); err != nil {
			return err
		}
		e, err := getEntryTx(ctx, tx, cur.ID)
		if err != nil {
			return err
		}
		out = e
		return s.recordInvalidations(ctx, tx, &steps)
	})
	if err != nil {
		return Entry{}, err
	}
	return out, nil
}

// ClearYield clears a yielded entry's marker and CLOSES its approval wait
// (approval_wait_open = false), a compare-and-swap on (held, marked,
// anchored_head_sha, yield_revision) under the base lock: the row rejoins the
// line at its original effective key (enqueued_at, or a kept order_key).
// docs/adr/112 A3.7: approval_wait_started_at is RETAINED (a later
// approval-fold block in the same episode gets no fresh window), and
// row4_flag is cleared only when clearRow4 is true (the caller read the fresh
// snapshot showing the row-4 condition gone). A row whose head moved, whose
// marker was rewritten since (another revision) or that is no longer held is
// ErrStateConflict and keeps its marker. See README.md § "Yield".
func (s *PostgresStore) ClearYield(ctx context.Context, entryID uuid.UUID, headSHA string, revision int64, clearRow4 bool) (Entry, error) {
	return s.yieldCASTx(ctx, "clear yield", entryID, headSHA, revision, CauseYieldCleared, func(Entry) bool { return true },
		`yield_reason = NULL, yield_detail = NULL, yielded_at = NULL, approval_wait_open = false,
    row4_flag = row4_flag AND NOT $4::bool`, clearRow4)
}

// UpdateYield rewrites a yielded entry's reason and detail (a yield
// transition: yielded_at, the anchor and the wait anchor are kept) and ORs
// marker.Row4 into row4_flag (no transition clears it), the same
// compare-and-swap as ClearYield. An empty reason is ErrInvalidRequest.
func (s *PostgresStore) UpdateYield(ctx context.Context, entryID uuid.UUID, headSHA string, revision int64, marker YieldMarker) (Entry, error) {
	if err := marker.validate(); err != nil {
		return Entry{}, err
	}
	return s.yieldCASTx(ctx, "update yield", entryID, headSHA, revision, "", nil,
		`yield_reason = $4, yield_detail = NULLIF($5, ''), row4_flag = row4_flag OR $6::bool`, marker.Reason, marker.Detail, marker.Row4)
}

// ReanchorYielded moves a yielded entry's anchor to the PR's current head
// (newHeadSHA, newBaseSHA) KEEPING the marker, yielded_at, the approval
// anchor, row4_flag and the hold budget (the same episode: a head move never
// clears a marker, so a push loop cannot buy a fresh wait window per push).
// It is the same compare-and-swap as ClearYield on the OLD head (headSHA): a
// stale probe is ErrStateConflict and is not touched. It is a marker write,
// so yield_revision is bumped even on an unchanged anchor.
func (s *PostgresStore) ReanchorYielded(ctx context.Context, entryID uuid.UUID, headSHA string, revision int64, newHeadSHA, newBaseSHA string) (Entry, error) {
	if newHeadSHA == "" {
		return Entry{}, fmt.Errorf("%w: reanchor yielded requires the new head sha", ErrInvalidRequest)
	}
	// Only a moved head is an order mutation (reanchorStep's rule): the
	// yielded entry is no slot, so its own live candidate alone goes.
	return s.yieldCASTx(ctx, "reanchor yielded", entryID, headSHA, revision, CauseHeadChanged,
		func(cur Entry) bool { return cur.AnchoredHeadSHA != newHeadSHA },
		`anchored_head_sha = $4, anchored_base_sha = NULLIF($5, ''),
    anchored_at = CASE WHEN anchored_head_sha = $4 AND anchored_base_sha IS NOT DISTINCT FROM NULLIF($5, '') THEN anchored_at ELSE clock_timestamp() END`,
		newHeadSHA, newBaseSHA)
}

// intentFnTimeout bounds every fn run under the merge-intent lock: the
// merge_run intent decision's DB work, and (ADR-093 slice 2) merge-on-pass's,
// the inline merge_run tail's and the delegated arm's forge reads and merge
// call, each carrying its own per-call timeout well under this bound. It is
// applied even when the caller's context carries no deadline.
const intentFnTimeout = 90 * time.Second

// WithMergeIntentLock runs fn while holding the run's merge-intent lock: a
// SESSION-level advisory lock on intentLockKey, held on one dedicated pooled
// connection that runs no transaction while fn runs on others, through
// pglock.WithSessionLock on the pool-wide pglock budget. See README.md §
// "Merge-intent lock".
//
// The lock is TRIED, and a held lock re-tries every pglock.Poll holding
// neither a budget slot nor a connection between tries; the wait is bounded
// only by ctx, and a canceled ctx returns its error with fn never run. fn
// runs on a context bounded by intentFnTimeout and marked as inside a pglock
// lock (fn must not take another one: pglock.ErrNestedLock). A panic in fn
// still unlocks.
//
// fn's error is returned as is. When fn returned nil but the unlock failed or
// found no lock (the session died mid-fn, so the exclusion may have lapsed),
// the result wraps both ErrIntentLockLapsed and pglock.ErrLockLapsed.
func (s *PostgresStore) WithMergeIntentLock(ctx context.Context, runID uuid.UUID, fn func(context.Context) error) error {
	if runID == uuid.Nil {
		return fmt.Errorf("%w: run id is required", ErrInvalidRequest)
	}
	err := pglock.WithSessionLock(ctx, s.pool, s.locks, intentLockKey(runID),
		pglock.Options{Name: "mergequeue: intent lock", FnTimeout: intentFnTimeout}, fn)
	if errors.Is(err, pglock.ErrLockLapsed) {
		return fmt.Errorf("%w: %w", ErrIntentLockLapsed, err)
	}
	return err
}

// ClaimMergeDispatch claims the run's ONE merge dispatch (approval condition
// D1): a plain INSERT into merge_dispatch_claims, so the UNIQUE run_id
// constraint, not any lock, is what admits exactly one claim per run. A
// unique violation is ErrAlreadyDispatched, returned with the existing claim
// (read back on the pool; the zero claim when that read fails). An unknown
// run is ErrNotFound. See README.md § "Merge-dispatch ledger".
func (s *PostgresStore) ClaimMergeDispatch(ctx context.Context, runID uuid.UUID, path, headSHA string) (DispatchClaim, error) {
	if runID == uuid.Nil || headSHA == "" {
		return DispatchClaim{}, fmt.Errorf("%w: run id and head sha are required", ErrInvalidRequest)
	}
	switch path {
	case DispatchPathInline, DispatchPathDelegated, DispatchPathQueue:
	default:
		return DispatchClaim{}, fmt.Errorf("%w: dispatch path %q is not inline, delegated or queue", ErrInvalidRequest, path)
	}
	c, err := scanClaim(s.pool.QueryRow(ctx, `INSERT INTO merge_dispatch_claims (run_id, state, path, head_sha)
VALUES ($1, 'dispatched', $2, $3)
RETURNING `+claimCols, runID, path, headSHA))
	if err == nil {
		return c, nil
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "23505": // unique_violation: the D1 UNIQUE run_id
			existing, found, rerr := s.mergeDispatchFor(ctx, runID)
			if rerr != nil || !found {
				// The claim exists but could not be read back: still
				// ErrAlreadyDispatched (fail closed), with the run id and an
				// explicit unknown state so no caller renders empty fields.
				return DispatchClaim{RunID: runID, State: DispatchUnknown, Path: DispatchUnknownField, HeadSHA: DispatchUnknownField},
					fmt.Errorf("run %s: %w (the existing claim could not be read: %v)", runID, ErrAlreadyDispatched, rerr)
			}
			return existing, fmt.Errorf("run %s: %w", runID, ErrAlreadyDispatched)
		case "23503": // foreign_key_violation: no such run
			return DispatchClaim{}, fmt.Errorf("run %s: %w", runID, ErrNotFound)
		}
	}
	return DispatchClaim{}, fmt.Errorf("mergequeue: claim merge dispatch: %w", err)
}

// MarkMergeDispatchFailed moves the run's dispatch claim to dispatch_failed
// for an UNCERTAIN forge outcome, recording cause and the database-clock
// instant. The claim is UPDATED, never deleted, so a later dispatch is still
// refused until reconciliation or the operator re-arm (README.md §
// "Merge-dispatch ledger"). A repeat keeps the first failure. In the SAME
// statement the run's base occupancy, if any, is marked uncertain (README.md
// § "Base ownership"): it never moves and no typed release ends it. A run
// with no claim is ErrNotFound.
func (s *PostgresStore) MarkMergeDispatchFailed(ctx context.Context, runID uuid.UUID, cause string) error {
	if runID == uuid.Nil {
		return fmt.Errorf("%w: run id is required", ErrInvalidRequest)
	}
	var marked int
	err := s.pool.QueryRow(ctx, `WITH c AS (UPDATE merge_dispatch_claims
SET state = 'dispatch_failed',
    failed_at = COALESCE(failed_at, clock_timestamp()),
    failure_cause = COALESCE(failure_cause, NULLIF($2, ''))
WHERE run_id = $1
RETURNING run_id),
o AS (UPDATE merge_base_occupancies SET uncertain_at = COALESCE(uncertain_at, clock_timestamp())
WHERE run_id IN (SELECT run_id FROM c))
SELECT count(*) FROM c`, runID, cause).Scan(&marked)
	if err != nil {
		return fmt.Errorf("mergequeue: mark merge dispatch failed: %w", err)
	}
	if marked == 0 {
		return fmt.Errorf("run %s has no merge dispatch claim: %w", runID, ErrNotFound)
	}
	return nil
}

// ReleaseMergeDispatch DELETEs the run's dispatch claim, a compare-and-swap
// on the EXACT claim (run_id, state 'dispatched', path, head_sha and
// claimed_at), for a forge outcome that guarantees nothing was applied
// (README.md § "Merge-dispatch ledger": the release / uncertain split). A
// claim that no longer matches, a dispatch_failed claim, or another holder's
// claim is never deleted: ErrStateConflict. Call it under the run's
// merge-intent lock.
func (s *PostgresStore) ReleaseMergeDispatch(ctx context.Context, claim DispatchClaim) error {
	if claim.RunID == uuid.Nil || claim.HeadSHA == "" || claim.ClaimedAt.IsZero() {
		return fmt.Errorf("%w: run id, head sha and claimed_at are required", ErrInvalidRequest)
	}
	tag, err := s.pool.Exec(ctx, `DELETE FROM merge_dispatch_claims
WHERE run_id = $1 AND state = 'dispatched' AND path = $2 AND head_sha = $3 AND claimed_at = $4`,
		claim.RunID, claim.Path, claim.HeadSHA, claim.ClaimedAt)
	if err != nil {
		return fmt.Errorf("mergequeue: release merge dispatch: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("run %s: the dispatch claim no longer matches the one released: %w", claim.RunID, ErrStateConflict)
	}
	return nil
}

// MergeDispatch reads the run's dispatch claim; found=false when it has none.
func (s *PostgresStore) MergeDispatch(ctx context.Context, runID uuid.UUID) (DispatchClaim, bool, error) {
	return s.mergeDispatchFor(ctx, runID)
}

const claimCols = `run_id, state, path, head_sha, claimed_at, failed_at, COALESCE(failure_cause, '')`

func scanClaim(row pgx.Row) (DispatchClaim, error) {
	var c DispatchClaim
	var state string
	if err := row.Scan(&c.RunID, &state, &c.Path, &c.HeadSHA, &c.ClaimedAt, &c.FailedAt, &c.FailureCause); err != nil {
		return DispatchClaim{}, err
	}
	c.State = DispatchState(state)
	return c, nil
}

// mergeDispatchFor reads the run's dispatch claim.
func (s *PostgresStore) mergeDispatchFor(ctx context.Context, runID uuid.UUID) (DispatchClaim, bool, error) {
	c, err := scanClaim(s.pool.QueryRow(ctx, `SELECT `+claimCols+` FROM merge_dispatch_claims WHERE run_id = $1`, runID))
	if errors.Is(err, pgx.ErrNoRows) {
		return DispatchClaim{}, false, nil
	}
	if err != nil {
		return DispatchClaim{}, false, fmt.Errorf("mergequeue: read merge dispatch claim: %w", err)
	}
	return c, true, nil
}

// rowQuerier is the QueryRow half shared by the pool and a transaction.
type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// activeForRun is ActiveForRun on q: the pool for the read surface, the
// call's transaction for a RecordIntentFunc.
func activeForRun(ctx context.Context, q rowQuerier, runID uuid.UUID) (Status, bool, error) {
	var st Status
	var liveRun pgtype.UUID
	e, err := scanEntry(q.QueryRow(ctx, `SELECT `+entryCols+`,
  CASE WHEN e.state = 'held' THEN (
    SELECT count(*) FROM merge_candidate_queue_entries h JOIN runs hr ON hr.id = h.run_id
    WHERE h.repo = e.repo AND h.base_ref = e.base_ref AND h.state = 'held'
      AND hr.account_id IS NOT DISTINCT FROM r.account_id
      AND (h.yielded_at IS NOT NULL, COALESCE(h.order_key, h.enqueued_at), h.id) <= (e.yielded_at IS NOT NULL, `+effectiveKeySQL+`, e.id)
  ) ELSE 0 END,
  (SELECT l.run_id FROM merge_candidate_queue_entries l JOIN runs lr ON lr.id = l.run_id
    WHERE l.repo = e.repo AND l.base_ref = e.base_ref AND l.state = 'live'
      AND lr.account_id IS NOT DISTINCT FROM r.account_id
    ORDER BY l.admitted_at, l.id LIMIT 1)`+entryFrom+`
WHERE e.run_id = $1 AND e.state IN ('held', 'live')`, runID), &st.Position, &liveRun)
	if errors.Is(err, pgx.ErrNoRows) {
		return Status{}, false, nil
	}
	if err != nil {
		return Status{}, false, fmt.Errorf("mergequeue: active entry for run: %w", err)
	}
	st.Entry = e
	if liveRun.Valid {
		id := uuid.UUID(liveRun.Bytes)
		st.LiveRunID = &id
	}
	return st, true, nil
}

// ActiveForRun returns the run's active entry with its held position and the
// base's live run, counted within the run's own account. found is false when
// the run has no active entry.
func (s *PostgresStore) ActiveForRun(ctx context.Context, runID uuid.UUID) (Status, bool, error) {
	return activeForRun(ctx, s.pool, runID)
}

// ListForBase returns the base's active entries in queue order: the live
// entry first, then unmarked held entries by (effective key, id), then
// yielded held entries by (effective key, id); the effective key is
// effectiveKeySQL. Never nil.
func (s *PostgresStore) ListForBase(ctx context.Context, base Base) ([]Entry, error) {
	if err := base.validate(); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `SELECT `+entryCols+entryFrom+`
WHERE `+basePredicate+` AND e.state IN ('held', 'live')
ORDER BY (e.state = 'live') DESC, (e.yielded_at IS NOT NULL), `+effectiveKeySQL+`, e.id`, base.Repo, base.BaseRef, acctArg(base.AccountID))
	if err != nil {
		return nil, fmt.Errorf("mergequeue: list base: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Entry, error) { return scanEntry(row) })
	if err != nil {
		return nil, fmt.Errorf("mergequeue: scan base: %w", err)
	}
	return out, nil
}

// ActiveBases returns every base with a held or live entry, ordered by
// (account, repo, base ref). Never nil. It is the periodic pump's sweep list
// (backend/internal/server/README.md, "Periodic pump"): across every account,
// like the rest of the store.
func (s *PostgresStore) ActiveBases(ctx context.Context) ([]Base, error) {
	rows, err := s.pool.Query(ctx, `SELECT DISTINCT COALESCE(r.account_id::text, ''), e.repo, e.base_ref`+entryFrom+`
WHERE e.state IN ('held', 'live')
ORDER BY 1, 2, 3`)
	if err != nil {
		return nil, fmt.Errorf("mergequeue: list active bases: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Base, error) {
		var b Base
		err := row.Scan(&b.AccountID, &b.Repo, &b.BaseRef)
		return b, err
	})
	if err != nil {
		return nil, fmt.Errorf("mergequeue: scan active bases: %w", err)
	}
	return out, nil
}

// RecentLineTurns returns the line-turn durations (settled_at − admitted_at,
// database clock) of the base's newest `limit` MERGED entries, newest settle
// first, scoped to the base's account like ListForBase. An entry merged
// without ever being admitted has no line turn and is skipped. Never nil;
// limit < 1 is ErrInvalidRequest. The ETA basis of ADR-093's queue read.
func (s *PostgresStore) RecentLineTurns(ctx context.Context, base Base, limit int) ([]time.Duration, error) {
	if err := base.validate(); err != nil {
		return nil, err
	}
	if limit < 1 {
		return nil, fmt.Errorf("%w: line-turn limit %d, want at least 1", ErrInvalidRequest, limit)
	}
	rows, err := s.pool.Query(ctx, `SELECT GREATEST(0, (EXTRACT(EPOCH FROM e.settled_at - e.admitted_at) * 1000000)::bigint)`+entryFrom+`
WHERE `+basePredicate+` AND e.state = 'merged' AND e.admitted_at IS NOT NULL
ORDER BY e.settled_at DESC, e.id DESC
LIMIT $4`, base.Repo, base.BaseRef, acctArg(base.AccountID), limit)
	if err != nil {
		return nil, fmt.Errorf("mergequeue: recent line turns: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (time.Duration, error) {
		var us int64
		err := row.Scan(&us)
		return time.Duration(us) * time.Microsecond, err
	})
	if err != nil {
		return nil, fmt.Errorf("mergequeue: scan line turns: %w", err)
	}
	return out, nil
}

// promoteKeySQL writes the promoted entry's order key: 1 ms ahead of the
// minimum effective key over every OTHER unmarked held entry on the same base
// and account ($1 repo, $2 base ref, $3 account), so the newest promote wins.
// enqueued_at and every other row are untouched. The write is GUARDED, in
// this same statement, on an entry still being strictly ahead of the
// caller's own (effective key $4, id $5): with none ahead, min() is not a
// key to write and bool_or over zero rows is NULL, so the guard matches no
// row (the concurrency store's #4312 shape).
const promoteKeySQL = `WITH others AS (
  SELECT min(` + effectiveKeySQL + `) AS k,
    bool_or((` + effectiveKeySQL + `, e.id) < ($4::timestamptz, $5::uuid)) AS ahead` + entryFrom + `
  WHERE ` + basePredicate + ` AND e.state = 'held' AND e.yielded_at IS NULL AND e.id <> $5::uuid
)
UPDATE merge_candidate_queue_entries SET order_key = others.k - interval '1 millisecond'
FROM others
WHERE id = $5::uuid AND state = 'held' AND yielded_at IS NULL AND others.ahead
RETURNING id`

// promoteBehindSQL writes ONLY the promoted entry's ($3) order key, directly
// behind the protected entry $1 and ahead of the next held entry $2:
// next.key - LEAST(1 ms, (next.key - protected.key) / 2), guarded in the same
// statement on (protected.key, protected.id) < (new key, $3) < (next.key,
// next.id). A miss (the two keys are within 2 µs) writes nothing and returns
// no row: ErrPromoteNoRoom. The protected entry's own order_key is never
// written, so an unpromoted position 1 never reads as Promoted().
const promoteBehindSQL = `WITH l AS (SELECT COALESCE(order_key, enqueued_at) AS k FROM merge_candidate_queue_entries WHERE id = $1::uuid),
n AS (SELECT COALESCE(order_key, enqueued_at) AS k FROM merge_candidate_queue_entries WHERE id = $2::uuid),
v AS (SELECT l.k AS lk, n.k AS nk, n.k - LEAST(interval '1 millisecond', (n.k - l.k) / 2) AS k FROM l, n)
UPDATE merge_candidate_queue_entries SET order_key = v.k
FROM v
WHERE id = $3::uuid AND state = 'held' AND yielded_at IS NULL
  AND (v.lk, $1::uuid) < (v.k, $3::uuid) AND (v.k, $3::uuid) < (v.nk, $2::uuid)
RETURNING id`

// promoteTarget reads the promote target of entry id from the OLD train
// snapshot (approval condition 1, README.md § "Promote"). A held entry
// ahead of id is PROTECTED, never displaced, when it is:
//
//   - position 1, the first active unmarked entry in queue order, and busy:
//     it holds a candidate in any state but invalidated (building,
//     verifying, passed, failed or landed), or a reserved one;
//   - the head of the DERIVED train (after the landed filter and the
//     conflict skip) holding a live candidate;
//   - any entry whose live candidate an unresolved landing reservation names.
//
// behind is the LAST protected held entry ahead of id in queue order, or
// uuid.Nil when none (today's to-the-head promote; a live position 1 is
// never displaced either way). target is the held entry directly behind it,
// the one the promoted key goes ahead of: id itself means the entry is
// already at its target. With no train row (old.Found=false) no candidate
// exists, so nothing is protected.
func promoteTarget(old trainSnapshot, id uuid.UUID) (behind, target uuid.UUID) {
	if !old.Found {
		return uuid.Nil, uuid.Nil
	}
	self := slices.IndexFunc(old.Queue, func(q queueRow) bool { return q.EntryID == id })
	if self < 0 {
		return uuid.Nil, uuid.Nil
	}
	protected := map[uuid.UUID]bool{}
	if len(old.Queue) > 0 {
		if q := old.Queue[0]; !q.Live && (q.Landed || q.Candidate != nil) {
			protected[q.EntryID] = true
		}
	}
	if slots := deriveSlots(old.Queue); len(slots) > 0 && slots[0].LiveCandidateID != uuid.Nil {
		protected[slots[0].EntryID] = true
	}
	last := -1
	for i, q := range old.Queue[:self] {
		if q.Live {
			continue
		}
		if protected[q.EntryID] || (q.Candidate != nil && q.Candidate.Reserved) {
			last = i
		}
	}
	if last < 0 {
		return uuid.Nil, uuid.Nil
	}
	return old.Queue[last].EntryID, old.Queue[last+1].EntryID
}

// Promote moves a run's held entry to the head of its base's line among the
// unmarked held entries (ADR-093 D2), or directly behind the last protected
// held entry ahead of it (promoteTarget; ADR-150 D4). See README.md §
// "Promote".
//
// One transaction on one pooled connection: the run's account (an unknown
// run is ErrNotFound), the per-run lock (Enqueue holds it across a base
// change, so the peeked entry cannot be swapped for another base's row), an
// unlocked peek of the run's active entry, the base lock taken BLOCKING, the
// entry re-read FOR UPDATE, then classify: none → ErrNotQueued, live →
// ErrEntryLive, yielded → ErrEntryYielded. An entry already at its promote
// target (first, or directly behind the last protected entry) answers
// Changed=false with nothing written and Record not called; no key room
// behind a protected entry is ErrPromoteNoRoom with nothing written. The key
// write runs through reorderStep (cause promoted); then the optional
// req.Guard (README.md § "Promote guard"), then the invalidation hook, then
// req.Record. Any error, including one returned by the Guard, the hook or
// req.Record, rolls the whole promotion back.
func (s *PostgresStore) Promote(ctx context.Context, req PromoteRequest) (Promotion, error) {
	switch {
	case req.RunID == uuid.Nil:
		return Promotion{}, fmt.Errorf("%w: run id is required", ErrInvalidRequest)
	case req.Record == nil:
		return Promotion{}, fmt.Errorf("%w: a Record callback is required (a promotion never commits unaudited)", ErrInvalidRequest)
	}
	var out Promotion
	var db interface {
		Begin(context.Context) (pgx.Tx, error)
	} = s.pool
	if req.Tx != nil { // the caller's transaction: a savepoint, no second connection
		db = req.Tx
	}
	err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		var err error
		out, err = s.promoteTx(ctx, tx, req)
		return err
	})
	if err != nil {
		return Promotion{}, err
	}
	return out, nil
}

func (s *PostgresStore) promoteTx(ctx context.Context, tx pgx.Tx, req PromoteRequest) (Promotion, error) {
	var acct string
	err := tx.QueryRow(ctx, `SELECT COALESCE(account_id::text, '') FROM runs WHERE id = $1`, req.RunID).Scan(&acct)
	if errors.Is(err, pgx.ErrNoRows) {
		return Promotion{}, fmt.Errorf("run %s: %w", req.RunID, ErrNotFound)
	}
	if err != nil {
		return Promotion{}, fmt.Errorf("mergequeue: promote: read run: %w", err)
	}
	if err := lockTx(ctx, tx, runLockKey(req.RunID)); err != nil {
		return Promotion{}, err
	}
	var peekID uuid.UUID
	var repo, baseRef string
	err = tx.QueryRow(ctx, `SELECT id, repo, base_ref FROM merge_candidate_queue_entries
WHERE run_id = $1 AND state IN ('held', 'live')`, req.RunID).Scan(&peekID, &repo, &baseRef)
	if errors.Is(err, pgx.ErrNoRows) {
		return Promotion{}, fmt.Errorf("run %s: %w", req.RunID, ErrNotQueued)
	}
	if err != nil {
		return Promotion{}, fmt.Errorf("mergequeue: promote: read active entry: %w", err)
	}
	if s.afterPromotePeek != nil {
		s.afterPromotePeek(ctx)
	}
	if err := lockTx(ctx, tx, lockKey(acct, repo, baseRef)); err != nil {
		return Promotion{}, err
	}
	cur, err := getEntryTx(ctx, tx, peekID)
	if err != nil {
		return Promotion{}, err
	}
	switch {
	case cur.State == StateLive: // Promote live-entry refusal
		return Promotion{}, fmt.Errorf("run %s entry %s: %w", req.RunID, cur.ID, ErrEntryLive)
	case cur.State != StateHeld:
		// Settled by a by-entry mutation between the peek and the base lock.
		return Promotion{}, fmt.Errorf("run %s entry %s is %s: %w", req.RunID, cur.ID, cur.State, ErrNotQueued)
	case cur.Yielded(): // Promote yielded-entry refusal
		return Promotion{}, fmt.Errorf("run %s entry %s (%s): %w", req.RunID, cur.ID, cur.YieldReason, ErrEntryYielded)
	}

	// The held position of an unmarked entry counts only unmarked entries
	// ahead (yielded ones sort after it), so activeForRun's Position is the
	// place among the unmarked held entries.
	before, err := promoteStatus(ctx, tx, req.RunID)
	if err != nil {
		return Promotion{}, err
	}
	out := Promotion{Entry: before.Entry, OldPosition: before.Position, NewPosition: before.Position, LiveRunID: before.LiveRunID}
	if before.Position == 1 {
		return out, nil // already first: write nothing, record nothing
	}
	if s.afterPromotePosition != nil {
		s.afterPromotePosition(ctx)
	}
	key := cur.EnqueuedAt
	if cur.OrderKey != nil {
		key = *cur.OrderKey
	}
	base := Base{AccountID: acct, Repo: repo, BaseRef: baseRef}
	var steps trainSteps
	var noRoom, wrote bool
	err = trainStep(ctx, tx, &steps, base, cur.ID, CausePromoted, func(old trainSnapshot) (bool, error) {
		var written uuid.UUID
		var err error
		switch behind, target := promoteTarget(old, cur.ID); {
		case behind == uuid.Nil:
			// No protected held entry ahead: today's to-the-head write.
			err = tx.QueryRow(ctx, promoteKeySQL, repo, baseRef, acctArg(acct), key, cur.ID).Scan(&written)
			if errors.Is(err, pgx.ErrNoRows) {
				// The guard failed: no entry is ahead at the write instant (the
				// last one left since the position read). The row is held,
				// unmarked and locked FOR UPDATE, so the UPDATE cannot miss for
				// any other reason; this is the already-first answer.
				out.OldPosition, out.NewPosition = 1, 1
				return false, nil
			}
		case target == cur.ID:
			return false, nil // already directly behind the protected entries
		default:
			err = tx.QueryRow(ctx, promoteBehindSQL, behind, target, cur.ID).Scan(&written)
			if errors.Is(err, pgx.ErrNoRows) { // Promote no-key-room refusal
				noRoom = true
				return false, nil
			}
		}
		if err != nil {
			return false, fmt.Errorf("mergequeue: promote: write order key: %w", err)
		}
		wrote = true
		return true, nil
	})
	switch {
	case err != nil:
		return Promotion{}, err
	case noRoom:
		return Promotion{}, fmt.Errorf("run %s entry %s: %w", req.RunID, cur.ID, ErrPromoteNoRoom)
	case !wrote:
		return out, nil // at its promote target: nothing written, Record not called
	}
	after, err := promoteStatus(ctx, tx, req.RunID)
	if err != nil {
		return Promotion{}, err
	}
	out.Entry, out.NewPosition, out.LiveRunID, out.Changed = after.Entry, after.Position, after.LiveRunID, true
	out.Invalidated = steps.invalidated()
	if req.Guard != nil { // Promote guard: after the D4 set, before the hook and Record
		passed, err := promoteGuardPassed(ctx, tx, base, cur.ID, key, after.Entry)
		if err != nil {
			return Promotion{}, err
		}
		check := PromoteCheck{Base: base, Entry: out.Entry, OldPosition: out.OldPosition, NewPosition: out.NewPosition,
			Passed: passed, Invalidated: out.Invalidated}
		if err := req.Guard(ctx, tx, check); err != nil {
			return Promotion{}, fmt.Errorf("mergequeue: promote: guard: %w", err)
		}
	}
	if err := s.recordInvalidations(ctx, tx, &steps); err != nil {
		return Promotion{}, err
	}
	if err := req.Record(ctx, tx, out); err != nil { // Promote record-before-commit
		return Promotion{}, fmt.Errorf("mergequeue: promote: record: %w", err)
	}
	return out, nil
}

// promoteGuardPassedSQL lists the unmarked held entries of one base ($1
// repo, $2 base ref, $3 account) the promote passed: strictly ahead of the
// promoted entry ($4) at its OLD effective key ($5) and strictly behind it
// at its NEW key ($6). Only the promoted entry's order key is written, so
// every other row's key is unchanged and (effective key, id) order is the
// OLD queue order. NO LIMIT: the Guard sees every passed entry (README.md §
// "Promote guard").
const promoteGuardPassedSQL = `SELECT e.id, e.run_id, e.order_key IS NOT NULL` + entryFrom + `
WHERE ` + basePredicate + ` AND e.state = 'held' AND e.yielded_at IS NULL AND e.id <> $4::uuid
  AND (` + effectiveKeySQL + `, e.id) < ($5::timestamptz, $4::uuid)
  AND (` + effectiveKeySQL + `, e.id) > ($6::timestamptz, $4::uuid)
ORDER BY ` + effectiveKeySQL + `, e.id`

// promoteGuardPassed reads the Guard's passed entries on the promotion's
// transaction, under its base lock. oldKey is the promoted entry's effective
// key before the write; after is the entry re-read after it. Never nil.
func promoteGuardPassed(ctx context.Context, tx pgx.Tx, base Base, id uuid.UUID, oldKey time.Time, after Entry) ([]PassedEntry, error) {
	newKey := after.EnqueuedAt
	if after.OrderKey != nil {
		newKey = *after.OrderKey
	}
	rows, err := tx.Query(ctx, promoteGuardPassedSQL, base.Repo, base.BaseRef, acctArg(base.AccountID), id, oldKey, newKey)
	if err != nil {
		return nil, fmt.Errorf("mergequeue: promote: read passed entries: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (PassedEntry, error) {
		var p PassedEntry
		err := row.Scan(&p.EntryID, &p.RunID, &p.Promoted)
		return p, err
	})
	if err != nil {
		return nil, fmt.Errorf("mergequeue: promote: read passed entries: %w", err)
	}
	if out == nil {
		out = []PassedEntry{}
	}
	return out, nil
}

// promoteStatus is activeForRun inside Promote's transaction, under its
// locks.
func promoteStatus(ctx context.Context, tx pgx.Tx, runID uuid.UUID) (Status, error) {
	st, found, err := activeForRun(ctx, tx, runID)
	if err != nil {
		return Status{}, err
	}
	if !found {
		return Status{}, fmt.Errorf("mergequeue: promote: run %s lost its active entry under the lock", runID)
	}
	return st, nil
}

// WithdrawIntent withdraws the merge intent of a run's YIELDED held entry by
// settling it dropped with ReasonIntentWithdrawn (ADR-112 R3, #4685). See
// README.md § "Withdraw intent".
//
// One transaction on one pooled connection, Promote's lock order: the run's
// account (an unknown run is ErrNotFound), the per-run lock, an unlocked peek
// of the run's active entry (none is ErrNotQueued), the base lock BLOCKING,
// the entry re-read FOR UPDATE, then classify: live → ErrEntryLive, settled
// since the peek → ErrNotQueued, no intent → ErrNoIntent, unmarked →
// ErrEntryNotYielded; then any merge_dispatch_claims row for the run →
// ErrDispatchClaimed (the ledger is read, never written). Nothing is written
// on any refusal. Then the settle, and req.Record before COMMIT; any error,
// including Record's, rolls the whole withdrawal back.
func (s *PostgresStore) WithdrawIntent(ctx context.Context, req WithdrawIntentRequest) (Withdrawal, error) {
	switch {
	case req.RunID == uuid.Nil:
		return Withdrawal{}, fmt.Errorf("%w: run id is required", ErrInvalidRequest)
	case req.Record == nil:
		return Withdrawal{}, fmt.Errorf("%w: a Record callback is required (a withdrawal never commits unaudited)", ErrInvalidRequest)
	}
	var out Withdrawal
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var err error
		out, err = s.withdrawIntentTx(ctx, tx, req)
		return err
	})
	if err != nil {
		return Withdrawal{}, err
	}
	return out, nil
}

func (s *PostgresStore) withdrawIntentTx(ctx context.Context, tx pgx.Tx, req WithdrawIntentRequest) (Withdrawal, error) {
	var acct string
	err := tx.QueryRow(ctx, `SELECT COALESCE(account_id::text, '') FROM runs WHERE id = $1`, req.RunID).Scan(&acct)
	if errors.Is(err, pgx.ErrNoRows) {
		return Withdrawal{}, fmt.Errorf("run %s: %w", req.RunID, ErrNotFound)
	}
	if err != nil {
		return Withdrawal{}, fmt.Errorf("mergequeue: withdraw intent: read run: %w", err)
	}
	if err := lockTx(ctx, tx, runLockKey(req.RunID)); err != nil {
		return Withdrawal{}, err
	}
	var peekID uuid.UUID
	var repo, baseRef string
	err = tx.QueryRow(ctx, `SELECT id, repo, base_ref FROM merge_candidate_queue_entries
WHERE run_id = $1 AND state IN ('held', 'live')`, req.RunID).Scan(&peekID, &repo, &baseRef)
	if errors.Is(err, pgx.ErrNoRows) {
		return Withdrawal{}, fmt.Errorf("run %s: %w", req.RunID, ErrNotQueued)
	}
	if err != nil {
		return Withdrawal{}, fmt.Errorf("mergequeue: withdraw intent: read active entry: %w", err)
	}
	if s.afterWithdrawPeek != nil {
		s.afterWithdrawPeek(ctx)
	}
	if err := lockTx(ctx, tx, lockKey(acct, repo, baseRef)); err != nil {
		return Withdrawal{}, err
	}
	cur, err := getEntryTx(ctx, tx, peekID)
	if err != nil {
		return Withdrawal{}, err
	}
	switch {
	case cur.State == StateLive: // WithdrawIntent live-entry refusal
		return Withdrawal{}, fmt.Errorf("run %s entry %s: %w", req.RunID, cur.ID, ErrEntryLive)
	case cur.State != StateHeld:
		// Settled by a by-entry mutation between the peek and the base lock.
		return Withdrawal{}, fmt.Errorf("run %s entry %s is %s: %w", req.RunID, cur.ID, cur.State, ErrNotQueued)
	case cur.MergeIntentAt == nil: // WithdrawIntent no-intent refusal
		return Withdrawal{}, fmt.Errorf("run %s entry %s: %w", req.RunID, cur.ID, ErrNoIntent)
	case !cur.Yielded(): // WithdrawIntent unmarked-entry refusal
		return Withdrawal{}, fmt.Errorf("run %s entry %s: %w", req.RunID, cur.ID, ErrEntryNotYielded)
	}
	claim, claimed, err := mergeDispatchTx(ctx, tx, req.RunID)
	if err != nil {
		return Withdrawal{}, err
	}
	if claimed { // WithdrawIntent dispatch-claim refusal
		return Withdrawal{}, fmt.Errorf("run %s (claim %s, path %s, head %s): %w",
			req.RunID, claim.State, claim.Path, claim.HeadSHA, ErrDispatchClaimed)
	}
	var e Entry
	var steps trainSteps
	base := Base{AccountID: acct, Repo: repo, BaseRef: baseRef}
	if err := trainStep(ctx, tx, &steps, base, cur.ID, CauseIntentWithdrawn, func(trainSnapshot) (bool, error) {
		var err error
		e, err = settleTx(ctx, tx, cur.ID, StateDropped, ReasonIntentWithdrawn)
		return true, err
	}); err != nil {
		return Withdrawal{}, err
	}
	out := Withdrawal{Entry: e, Invalidated: steps.invalidated()}
	var live pgtype.UUID
	err = tx.QueryRow(ctx, `SELECT l.run_id FROM merge_candidate_queue_entries l JOIN runs lr ON lr.id = l.run_id
WHERE l.repo = $1 AND l.base_ref = $2 AND l.state = 'live' AND lr.account_id IS NOT DISTINCT FROM $3
ORDER BY l.admitted_at, l.id LIMIT 1`, repo, baseRef, acctArg(acct)).Scan(&live)
	switch {
	case err == nil && live.Valid:
		id := uuid.UUID(live.Bytes)
		out.LiveRunID = &id
	case err != nil && !errors.Is(err, pgx.ErrNoRows):
		return Withdrawal{}, fmt.Errorf("mergequeue: withdraw intent: read live entry: %w", err)
	}
	if err := s.recordInvalidations(ctx, tx, &steps); err != nil {
		return Withdrawal{}, err
	}
	if err := req.Record(ctx, tx, out); err != nil { // WithdrawIntent record-before-commit
		return Withdrawal{}, fmt.Errorf("mergequeue: withdraw intent: record: %w", err)
	}
	return out, nil
}

// mergeDispatchTx is MergeDispatch inside a caller's transaction.
func mergeDispatchTx(ctx context.Context, tx pgx.Tx, runID uuid.UUID) (DispatchClaim, bool, error) {
	c, err := scanClaim(tx.QueryRow(ctx, `SELECT `+claimCols+` FROM merge_dispatch_claims WHERE run_id = $1`, runID))
	if errors.Is(err, pgx.ErrNoRows) {
		return DispatchClaim{}, false, nil
	}
	if err != nil {
		return DispatchClaim{}, false, fmt.Errorf("mergequeue: withdraw intent: read merge dispatch claim: %w", err)
	}
	return c, true, nil
}

// newestRowSQL keeps only the run's NEWEST row (alias e): no row of the same
// run with a later (enqueued_at, id). A run's rows are inserted one episode
// at a time, each on the database clock after the previous one settled, so
// enqueued_at orders them; a promotion never rewrites it.
const newestRowSQL = `NOT EXISTS (SELECT 1 FROM merge_candidate_queue_entries n
    WHERE n.run_id = e.run_id AND (n.enqueued_at, n.id) > (e.enqueued_at, e.id))`

// LatestForRun returns the run's NEWEST row in any state (newestRowSQL's
// order); found=false when the run never had one.
func (s *PostgresStore) LatestForRun(ctx context.Context, runID uuid.UUID) (Entry, bool, error) {
	if runID == uuid.Nil {
		return Entry{}, false, fmt.Errorf("%w: run id is required", ErrInvalidRequest)
	}
	e, err := scanEntry(s.pool.QueryRow(ctx, `SELECT `+entryCols+entryFrom+`
WHERE e.run_id = $1
ORDER BY e.enqueued_at DESC, e.id DESC
LIMIT 1`, runID))
	if errors.Is(err, pgx.ErrNoRows) {
		return Entry{}, false, nil
	}
	if err != nil {
		return Entry{}, false, fmt.Errorf("mergequeue: latest entry for run: %w", err)
	}
	return e, true, nil
}

// UnresolvedEjections returns the base's EJECTED rows that are still their
// run's newest row (no re-entry, no later episode), newest settle first, at
// most limit, scoped to the base's account like ListForBase. Never nil;
// limit < 1 is ErrInvalidRequest.
func (s *PostgresStore) UnresolvedEjections(ctx context.Context, base Base, limit int) ([]Entry, error) {
	if err := base.validate(); err != nil {
		return nil, err
	}
	if limit < 1 {
		return nil, fmt.Errorf("%w: ejection limit %d, want at least 1", ErrInvalidRequest, limit)
	}
	return s.collectEntries(ctx, "unresolved ejections", `SELECT `+entryCols+entryFrom+`
WHERE `+basePredicate+` AND e.state = 'ejected' AND `+newestRowSQL+`
ORDER BY e.settled_at DESC, e.id DESC
LIMIT $4`, base.Repo, base.BaseRef, acctArg(base.AccountID), limit)
}

// ReentryCandidates returns the rows ADR-093 D4's automatic re-entry may
// consider: EJECTED with ReentryReason, carrying merge intent, still their
// run's newest row, and belonging to a run that is not terminal (succeeded,
// failed, cancelled). Oldest settle first, at most limit, across every
// account (the sweep, like ActiveBases), strictly after the exclusive keyset
// cursor after when it is non-nil. Never nil; limit < 1 is ErrInvalidRequest.
// Eligibility, the fix-up and the forge are the caller's.
func (s *PostgresStore) ReentryCandidates(ctx context.Context, after *ReentryCursor, limit int) ([]Entry, error) {
	if limit < 1 {
		return nil, fmt.Errorf("%w: re-entry limit %d, want at least 1", ErrInvalidRequest, limit)
	}
	args := []any{ReentryReason, string(run.StateSucceeded), string(run.StateFailed), string(run.StateCancelled), limit}
	cursorSQL := ""
	if after != nil {
		cursorSQL = `
  AND (e.settled_at, e.id) > ($6, $7)`
		args = append(args, after.SettledAt, after.ID)
	}
	return s.collectEntries(ctx, "re-entry candidates", `SELECT `+entryCols+entryFrom+`
WHERE e.state = 'ejected' AND e.eject_reason = $1 AND e.merge_intent_at IS NOT NULL
  AND r.state NOT IN ($2, $3, $4) AND `+newestRowSQL+cursorSQL+`
ORDER BY e.settled_at, e.id
LIMIT $5`, args...)
}

// collectEntries runs a multi-row entry read on the pool. Never nil.
func (s *PostgresStore) collectEntries(ctx context.Context, what, sql string, args ...any) ([]Entry, error) {
	rows, err := s.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("mergequeue: %s: %w", what, err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Entry, error) { return scanEntry(row) })
	if err != nil {
		return nil, fmt.Errorf("mergequeue: scan %s: %w", what, err)
	}
	return out, nil
}
