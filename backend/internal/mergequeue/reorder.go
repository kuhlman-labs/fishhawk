package mergequeue

// reorder.go is the speculative train's snapshot and invalidation core
// (ADR-150 D2, D4, D6, D7; #5646): the D4 cause vocabulary, the train row
// (0122 merge_queue_trains), the derived train (deriveSlots), the order
// comparison (firstChange), the invalidation set (invalidationSet) and the
// one transactional step every order-changing store write runs through
// (reorderStep). README.md § "Train" is the contract.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// InvalidationCause is the closed D4 vocabulary a candidate is invalidated
// with (merge_queue_candidates.invalidation_cause, and the cause the
// merge_queue_candidate_invalidated audit row carries).
type InvalidationCause string

const (
	// CauseEntryJoined records that an entry joined the base's queue (Enqueue's insert).
	CauseEntryJoined InvalidationCause = "entry_joined"
	// CauseHeadChanged records that an entry's anchored head Hₖ moved.
	CauseHeadChanged InvalidationCause = "head_changed"
	// CauseBaseChanged records that an entry's PR moved to another base, dropping it here.
	CauseBaseChanged InvalidationCause = "base_changed"
	// CauseEntryMerged records that an entry settled merged other than through its own
	// train landing.
	CauseEntryMerged InvalidationCause = "entry_merged"
	// CauseEntryEjected records that an entry settled ejected.
	CauseEntryEjected InvalidationCause = "entry_ejected"
	// CauseEntryDropped records that an entry settled dropped.
	CauseEntryDropped InvalidationCause = "entry_dropped"
	// CauseEntryUnadmitted records that a live entry returned to held.
	CauseEntryUnadmitted InvalidationCause = "entry_unadmitted"
	// CauseEntryYielded records that an entry was marked yielded and left the train.
	CauseEntryYielded InvalidationCause = "entry_yielded"
	// CauseYieldCleared records that a yielded entry's marker cleared and it rejoined.
	CauseYieldCleared InvalidationCause = "yield_cleared"
	// CausePromoted records that an operator promote moved an entry.
	CausePromoted InvalidationCause = "promoted"
	// CauseIntentWithdrawn records that a yielded entry's merge intent was withdrawn.
	CauseIntentWithdrawn InvalidationCause = "intent_withdrawn"
	// CauseMergeConflict records that an entry's candidate conflicted with C(k-1) and the
	// entry took the D6 train-conflict hold.
	CauseMergeConflict InvalidationCause = "merge_conflict"
	// CauseBarrierChanged records that an entry's D2 train barrier was set or cleared.
	CauseBarrierChanged InvalidationCause = "barrier_changed"
	// CauseTrainStopped records that the base's train stopped (D6).
	CauseTrainStopped InvalidationCause = "train_stopped"
	// CauseBaseTreeChanged records that the base tip's tree differs from C₀'s (D4).
	CauseBaseTreeChanged InvalidationCause = "base_tree_changed"
	// CauseDepthChanged records that the effective depth or a D1 input changed (D4).
	CauseDepthChanged InvalidationCause = "depth_changed"
	// CauseBranchMissing records that a candidate branch is missing or not at Cₖ (D4).
	CauseBranchMissing InvalidationCause = "branch_missing"
	// CauseOperatorWindow records that a candidate's build result committed
	// while an operator merge window stood on its base (ADR-156 D3).
	CauseOperatorWindow InvalidationCause = "operator_window"
	// CauseBuildStale records that a candidate stayed building past the build
	// bound, or its build failed at position 1 (ADR-150 D4; #5648 R8).
	CauseBuildStale InvalidationCause = "build_stale"
	// CausePassNotExecuted records that a candidate's verify pass could not run
	// at Cₖ (ADR-150 D3's fetch-failure class; #5648).
	CausePassNotExecuted InvalidationCause = "pass_not_executed"
)

// invalidationCauses is the closed set, in declaration order.
var invalidationCauses = []InvalidationCause{
	CauseEntryJoined, CauseHeadChanged, CauseBaseChanged, CauseEntryMerged, CauseEntryEjected,
	CauseEntryDropped, CauseEntryUnadmitted, CauseEntryYielded, CauseYieldCleared, CausePromoted,
	CauseIntentWithdrawn, CauseMergeConflict, CauseBarrierChanged, CauseTrainStopped,
	CauseBaseTreeChanged, CauseDepthChanged, CauseBranchMissing, CauseOperatorWindow,
	CauseBuildStale, CausePassNotExecuted,
}

// Valid reports whether c is one of the closed D4 causes.
func (c InvalidationCause) Valid() bool { return slices.Contains(invalidationCauses, c) }

// invalidatesMutated reports whether c is one of ADR-150 D4's per-entry
// events ("each of these invalidates position k and every position behind
// it", plus promotion of an entry holding a candidate), so reorderStep's rule
// (b) invalidates the mutated entry's own live candidate and everything
// behind it even when the order diff is empty (operator_window, a late
// candidate result under an ADR-156 window, is one too, and so are the
// candidate-scoped build_stale and pass_not_executed, #5648: InvalidateCandidate
// changes no order, so a cause outside rule (b) would commit an EMPTY
// invalidation). entry_unadmitted is
// deliberately NOT one (approval condition 7): returning a live entry to held
// invalidates only what its order diff does. entry_joined, yield_cleared and
// barrier_changed are order mutations only; the invalidate-all causes never
// reach rule (b).
func (c InvalidationCause) invalidatesMutated() bool {
	switch c {
	case CauseHeadChanged, CauseBaseChanged, CauseEntryMerged, CauseEntryEjected, CauseEntryDropped,
		CauseEntryYielded, CausePromoted, CauseIntentWithdrawn, CauseMergeConflict, CauseBranchMissing,
		CauseOperatorWindow, CauseBuildStale, CausePassNotExecuted:
		return true
	}
	return false
}

var (
	// ErrInvalidationUnrecorded wraps an InvalidationHook error: the whole
	// mutation rolled back, so no candidate was invalidated unrecorded.
	ErrInvalidationUnrecorded = errors.New("mergequeue: candidate invalidation not recorded")
	// ErrTrainStopped is a refusal on a base whose train is stopped (D6).
	ErrTrainStopped = errors.New("mergequeue: the base's merge train is stopped")
)

// Invalidation is one candidate a mutation invalidated. Position and
// TrainRevision are the candidate's own CREATION values and HeadSHA its own
// Hₖ; nothing here names the triggering entry, run or head.
type Invalidation struct {
	CandidateID   uuid.UUID
	EntryID       uuid.UUID
	RunID         uuid.UUID
	Position      int
	TrainRevision int64
	Cause         InvalidationCause
	HeadSHA       string
}

// InvalidationHook receives every non-empty invalidation set of one base in
// the mutation's own transaction, after the writes and before COMMIT, with
// the train revision the mutation left. An error rolls the whole mutation
// back (ErrInvalidationUnrecorded). #5648 installs the production hook
// (server trainInvalidationHook), which appends merge_queue_candidate_invalidated
// on each invalidated candidate's run chain in run-id order.
type InvalidationHook func(ctx context.Context, tx pgx.Tx, base Base, revision int64, invalidated []Invalidation) error

// Train is one merge_queue_trains row (0122). Stop columns are retained as
// history after a resume; "" and nil are NULL.
type Train struct {
	ID                   uuid.UUID
	Base                 Base
	Revision             int64
	Stopped              bool
	StoppedAt            *time.Time
	StopReason           string
	StopDetail           string
	ResumedAt            *time.Time
	ResumedBy            string
	ResumeReason         string
	CapabilityOutcome    string
	CapabilityRecordedAt *time.Time
}

// TrainSlot is one position of the derived train, in slot order (index i is
// position i+1). PredecessorEntryID is uuid.Nil at position 1 (the base tip
// is its predecessor); LiveCandidateID is uuid.Nil when the entry holds no
// live candidate. Slot positions can differ from a candidate's stored
// creation position after a landed entry ahead is filtered out.
type TrainSlot struct {
	EntryID            uuid.UUID
	RunID              uuid.UUID
	HeadSHA            string
	PredecessorEntryID uuid.UUID
	LiveCandidateID    uuid.UUID
}

// liveCandidateStatesSQL are the live candidate states (0122's
// merge_queue_candidates_live_entry_idx predicate); invalidated and landed
// are terminal.
const liveCandidateStatesSQL = `('building', 'verifying', 'passed', 'failed')`

// queueRow is one active unmarked entry of a train snapshot, with the train
// state joined onto it.
type queueRow struct {
	EntryID      uuid.UUID
	RunID        uuid.UUID
	HeadSHA      string
	Live         bool
	ConflictHeld bool
	Barrier      string
	// Landed: the entry holds a landed candidate (it landed and is not yet
	// settled).
	Landed bool
	// Candidate is the entry's live candidate, nil when none.
	Candidate *snapshotCandidate
}

// snapshotCandidate is a queue row's live candidate. Reserved: an unresolved
// landing reservation names it.
type snapshotCandidate struct {
	ID            uuid.UUID
	State         string
	Position      int
	TrainRevision int64
	HeadSHA       string
	Reserved      bool
}

// trainSnapshot is one read of a base's train under its lock. Found=false is
// the depth-1 fast path: no train row exists, and Queue is not read.
type trainSnapshot struct {
	Found bool
	Train Train
	Queue []queueRow
}

// Slots is the snapshot's derived train.
func (s trainSnapshot) Slots() []TrainSlot { return deriveSlots(s.Queue) }

// deriveSlots derives the train from queue order (README.md § "Train"):
//
//  1. the landed filter: every entry holding a landed candidate that comes
//     before the first slot is dropped (the leading landed run), so a landed
//     but unsettled head and its later settle leave the slots behind it
//     unchanged;
//  2. the barrier: the first entry with a train barrier TRUNCATES the train,
//     so no slot exists at or behind it (D2);
//  3. the conflict hold: an entry holding the D6 train-conflict hold is
//     SKIPPED; it keeps its queue position but is never a slot nor a
//     predecessor.
//
// Never nil.
func deriveSlots(queue []queueRow) []TrainSlot {
	out := []TrainSlot{}
	for _, row := range queue {
		if len(out) == 0 && row.Landed {
			continue
		}
		if row.Barrier != "" {
			break
		}
		if row.ConflictHeld {
			continue
		}
		s := TrainSlot{EntryID: row.EntryID, RunID: row.RunID, HeadSHA: row.HeadSHA}
		if n := len(out); n > 0 {
			s.PredecessorEntryID = out[n-1].EntryID
		}
		if row.Candidate != nil {
			s.LiveCandidateID = row.Candidate.ID
		}
		out = append(out, s)
	}
	return out
}

// firstChange returns the first index whose slot (entry, predecessor entry)
// differs between prev and next, or the shorter length when one is a prefix
// of the other; len(prev) when they are equal.
func firstChange(prev, next []TrainSlot) int {
	n := min(len(prev), len(next))
	for i := range n {
		if prev[i].EntryID != next[i].EntryID || prev[i].PredecessorEntryID != next[i].PredecessorEntryID {
			return i
		}
	}
	return n
}

// slotsChanged reports whether the derived slot lists differ.
func slotsChanged(prev, next []TrainSlot) bool {
	return len(prev) != len(next) || firstChange(prev, next) != len(prev)
}

// poolCandidate is one live candidate of the train (the invalidation pool).
type poolCandidate struct {
	ID            uuid.UUID
	EntryID       uuid.UUID
	RunID         uuid.UUID
	Position      int
	TrainRevision int64
	HeadSHA       string
	Reserved      bool
}

// invalidationSet selects, in pool order, the live candidates a mutation
// invalidates (D4):
//
//   - (a) keep = firstChange(prev, next): only candidates of entries in the
//     unchanged prefix next[:keep] survive;
//   - (b) when ruleB and the mutated entry holds a live candidate inside
//     next[:keep] at index j, keep = j: its own candidate and everything
//     behind it go even when the order diff is empty;
//   - a candidate an unresolved landing reservation names is never selected.
//
// A pool candidate whose entry is not a slot at all (yielded, conflict-held,
// behind a barrier, settled) is selected too.
func invalidationSet(prev, next []TrainSlot, pool []poolCandidate, mutated uuid.UUID, ruleB bool) []poolCandidate {
	keep := firstChange(prev, next)
	if ruleB && mutated != uuid.Nil && slices.ContainsFunc(pool, func(c poolCandidate) bool { return c.EntryID == mutated }) {
		if j := slices.IndexFunc(next[:keep], func(s TrainSlot) bool { return s.EntryID == mutated }); j >= 0 {
			keep = j
		}
	}
	kept := make(map[uuid.UUID]bool, keep)
	for _, s := range next[:keep] {
		kept[s.EntryID] = true
	}
	var out []poolCandidate
	for _, c := range pool {
		if kept[c.EntryID] || c.Reserved {
			continue
		}
		out = append(out, c)
	}
	return out
}

const trainCols = `id, COALESCE(account_id::text, ''), repo, base_ref, revision, stopped, stopped_at,
  COALESCE(stop_reason, ''), COALESCE(stop_detail, ''), resumed_at, COALESCE(resumed_by, ''),
  COALESCE(resume_reason, ''), COALESCE(capability_outcome, ''), capability_recorded_at`

// trainKeyPredicate scopes a merge_queue_trains read to one base: $1 repo,
// $2 base ref, $3 account (IS NOT DISTINCT FROM, so an untenanted train is
// its own scope, distinct from every tenanted one).
const trainKeyPredicate = `repo = $1 AND base_ref = $2 AND account_id IS NOT DISTINCT FROM $3`

func scanTrain(row pgx.Row) (Train, error) {
	var t Train
	err := row.Scan(&t.ID, &t.Base.AccountID, &t.Base.Repo, &t.Base.BaseRef, &t.Revision, &t.Stopped, &t.StoppedAt,
		&t.StopReason, &t.StopDetail, &t.ResumedAt, &t.ResumedBy, &t.ResumeReason, &t.CapabilityOutcome, &t.CapabilityRecordedAt)
	return t, err
}

// trainRowTx reads the base's train row FOR UPDATE. found=false is the
// depth-1 fast path. The caller holds the base lock.
func trainRowTx(ctx context.Context, tx pgx.Tx, base Base) (Train, bool, error) {
	t, err := scanTrain(tx.QueryRow(ctx, `SELECT `+trainCols+` FROM merge_queue_trains
WHERE `+trainKeyPredicate+` FOR UPDATE`, base.Repo, base.BaseRef, acctArg(base.AccountID)))
	if errors.Is(err, pgx.ErrNoRows) {
		return Train{}, false, nil
	}
	if err != nil {
		return Train{}, false, fmt.Errorf("mergequeue: read train: %w", err)
	}
	return t, true, nil
}

// ensureTrainTx returns the base's train row, inserting it (revision 0, not
// stopped) when absent. The caller holds the base lock, which serializes the
// insert; merge_queue_trains_key_idx is the backstop.
func ensureTrainTx(ctx context.Context, tx pgx.Tx, base Base) (Train, error) {
	t, found, err := trainRowTx(ctx, tx, base)
	if err != nil || found {
		return t, err
	}
	t, err = scanTrain(tx.QueryRow(ctx, `INSERT INTO merge_queue_trains (account_id, repo, base_ref)
VALUES ($3, $1, $2) RETURNING `+trainCols, base.Repo, base.BaseRef, acctArg(base.AccountID)))
	if err != nil {
		return Train{}, fmt.Errorf("mergequeue: insert train: %w", err)
	}
	return t, nil
}

// snapshotSQL is readSnapshotTx's ONE statement: the base's ACTIVE UNMARKED
// entries in ListForBase's order (live first, then by (effective key, id));
// yielded entries are excluded, as AdmitNext skips them. Entries are scoped
// through runs.account_id; the candidate and reservation joins carry the
// same explicit account predicate ($3).
const snapshotSQL = `SELECT e.id, e.run_id, e.anchored_head_sha, e.state = 'live',
  e.train_conflict_at IS NOT NULL, COALESCE(e.train_barrier, ''),
  EXISTS (SELECT 1 FROM merge_queue_candidates l
          WHERE l.entry_id = e.id AND l.state = 'landed' AND l.account_id IS NOT DISTINCT FROM $3),
  c.id, COALESCE(c.state, ''), COALESCE(c.position, 0), COALESCE(c.train_revision, 0), COALESCE(c.head_sha, ''),
  EXISTS (SELECT 1 FROM merge_queue_landing_reservations res
          WHERE res.candidate_id = c.id AND res.resolved_at IS NULL AND res.account_id IS NOT DISTINCT FROM $3)
` + entryFrom + `
LEFT JOIN merge_queue_candidates c ON c.entry_id = e.id AND c.state IN ` + liveCandidateStatesSQL + `
  AND c.account_id IS NOT DISTINCT FROM $3
WHERE ` + basePredicate + ` AND e.state IN ('held', 'live') AND e.yielded_at IS NULL
ORDER BY (e.state = 'live') DESC, ` + effectiveKeySQL + `, e.id`

// readSnapshotTx reads the base's queue rows (snapshotSQL). Never nil.
func readSnapshotTx(ctx context.Context, tx pgx.Tx, base Base) ([]queueRow, error) {
	rows, err := tx.Query(ctx, snapshotSQL, base.Repo, base.BaseRef, acctArg(base.AccountID))
	if err != nil {
		return nil, fmt.Errorf("mergequeue: read train snapshot: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (queueRow, error) {
		var q queueRow
		var candID *uuid.UUID
		var c snapshotCandidate
		if err := row.Scan(&q.EntryID, &q.RunID, &q.HeadSHA, &q.Live, &q.ConflictHeld, &q.Barrier, &q.Landed,
			&candID, &c.State, &c.Position, &c.TrainRevision, &c.HeadSHA, &c.Reserved); err != nil {
			return queueRow{}, err
		}
		if candID != nil {
			c.ID = *candID
			q.Candidate = &c
		}
		return q, nil
	})
	if err != nil {
		return nil, fmt.Errorf("mergequeue: scan train snapshot: %w", err)
	}
	if out == nil {
		out = []queueRow{}
	}
	return out, nil
}

// readPoolTx reads every live candidate of the train (by train_id, the
// invalidation pool), in (position, id) order.
func readPoolTx(ctx context.Context, tx pgx.Tx, t Train) ([]poolCandidate, error) {
	rows, err := tx.Query(ctx, `SELECT c.id, c.entry_id, c.run_id, c.position, c.train_revision, c.head_sha,
  EXISTS (SELECT 1 FROM merge_queue_landing_reservations res
          WHERE res.candidate_id = c.id AND res.resolved_at IS NULL AND res.account_id IS NOT DISTINCT FROM $2)
FROM merge_queue_candidates c
WHERE c.train_id = $1 AND c.account_id IS NOT DISTINCT FROM $2 AND c.state IN `+liveCandidateStatesSQL+`
ORDER BY c.position, c.id`, t.ID, acctArg(t.Base.AccountID))
	if err != nil {
		return nil, fmt.Errorf("mergequeue: read live candidates: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (poolCandidate, error) {
		var c poolCandidate
		err := row.Scan(&c.ID, &c.EntryID, &c.RunID, &c.Position, &c.TrainRevision, &c.HeadSHA, &c.Reserved)
		return c, err
	})
	if err != nil {
		return nil, fmt.Errorf("mergequeue: scan live candidates: %w", err)
	}
	return out, nil
}

// stepResult is one reorderStep's (or invalidateAllTx's) outcome. Revision
// is the train revision after the step (0 on the fast path); Invalidated is
// in (position, id) order.
type stepResult struct {
	Found        bool
	Changed      bool
	SlotsChanged bool
	Revision     int64
	Invalidated  []Invalidation
}

// reorderStep runs one order-changing write and its D4 invalidation in the
// caller's transaction, which holds the base lock. With no train row it runs
// write only (old.Found=false), so a depth-1 base reads and writes no train
// state. Otherwise it reads the old snapshot, runs write (a no-change write,
// changed=false, skips everything else), reads the new snapshot, invalidates
// invalidationSet's selection with cause (rule (b) only for the D4 per-entry
// causes, invalidatesMutated) and bumps the train revision when the slot list
// changed or anything was invalidated.
//
// It never calls the hook: the caller passes every step's Invalidated for one
// base to runInvalidationHook once, after its writes and before COMMIT.
func reorderStep(ctx context.Context, tx pgx.Tx, base Base, mutated uuid.UUID, cause InvalidationCause,
	write func(old trainSnapshot) (bool, error)) (stepResult, error) {
	if !cause.Valid() {
		return stepResult{}, fmt.Errorf("%w: invalidation cause %q", ErrInvalidRequest, cause)
	}
	t, found, err := trainRowTx(ctx, tx, base)
	if err != nil {
		return stepResult{}, err
	}
	if !found {
		changed, err := write(trainSnapshot{})
		return stepResult{Changed: changed}, err
	}
	oldQueue, err := readSnapshotTx(ctx, tx, base)
	if err != nil {
		return stepResult{}, err
	}
	changed, err := write(trainSnapshot{Found: true, Train: t, Queue: oldQueue})
	if err != nil || !changed {
		return stepResult{Found: true, Revision: t.Revision}, err
	}
	newQueue, err := readSnapshotTx(ctx, tx, base)
	if err != nil {
		return stepResult{}, err
	}
	pool, err := readPoolTx(ctx, tx, t)
	if err != nil {
		return stepResult{}, err
	}
	oldSlots, newSlots := deriveSlots(oldQueue), deriveSlots(newQueue)
	set := invalidationSet(oldSlots, newSlots, pool, mutated, cause.invalidatesMutated())
	moved := slotsChanged(oldSlots, newSlots)
	res, err := commitInvalidationTx(ctx, tx, t, set, cause, moved)
	res.Changed, res.SlotsChanged = true, moved
	return res, err
}

// invalidateAllTx invalidates every unreserved live candidate of the base's
// train with cause (keep = 0: stop and rebuild) and bumps the revision. With
// no train row it does nothing (Found=false).
func invalidateAllTx(ctx context.Context, tx pgx.Tx, base Base, cause InvalidationCause) (stepResult, error) {
	if !cause.Valid() {
		return stepResult{}, fmt.Errorf("%w: invalidation cause %q", ErrInvalidRequest, cause)
	}
	t, found, err := trainRowTx(ctx, tx, base)
	if err != nil || !found {
		return stepResult{}, err
	}
	pool, err := readPoolTx(ctx, tx, t)
	if err != nil {
		return stepResult{}, err
	}
	res, err := commitInvalidationTx(ctx, tx, t, invalidationSet(nil, nil, pool, uuid.Nil, false), cause, true)
	res.Changed = true
	return res, err
}

// commitInvalidationTx writes set invalidated with cause and, when bump or
// anything was invalidated, bumps the train revision. Both writes carry t's
// account predicate (IS NOT DISTINCT FROM) beside the id, as every base-keyed
// train statement does (README.md § "Tenancy"), so a set or train row of
// another account is a refused miss, never a write.
func commitInvalidationTx(ctx context.Context, tx pgx.Tx, t Train, set []poolCandidate, cause InvalidationCause, bump bool) (stepResult, error) {
	res := stepResult{Found: true, Revision: t.Revision}
	if len(set) > 0 {
		ids := make([]uuid.UUID, len(set))
		for i, c := range set {
			ids[i] = c.ID
		}
		tag, err := tx.Exec(ctx, `UPDATE merge_queue_candidates
SET state = 'invalidated', invalidation_cause = $2, invalidated_at = clock_timestamp()
WHERE id = ANY($1) AND account_id IS NOT DISTINCT FROM $3 AND state IN `+liveCandidateStatesSQL,
			ids, string(cause), acctArg(t.Base.AccountID))
		if err != nil {
			return stepResult{}, fmt.Errorf("mergequeue: invalidate candidates: %w", err)
		}
		if int(tag.RowsAffected()) != len(set) {
			return stepResult{}, fmt.Errorf("mergequeue: invalidated %d of %d live candidates under the base lock", tag.RowsAffected(), len(set))
		}
		for _, c := range set {
			res.Invalidated = append(res.Invalidated, Invalidation{CandidateID: c.ID, EntryID: c.EntryID, RunID: c.RunID,
				Position: c.Position, TrainRevision: c.TrainRevision, Cause: cause, HeadSHA: c.HeadSHA})
		}
	}
	if bump || len(set) > 0 {
		if err := tx.QueryRow(ctx, `UPDATE merge_queue_trains SET revision = revision + 1
WHERE id = $1 AND account_id IS NOT DISTINCT FROM $2 RETURNING revision`,
			t.ID, acctArg(t.Base.AccountID)).Scan(&res.Revision); err != nil {
			return stepResult{}, fmt.Errorf("mergequeue: bump train revision: %w", err)
		}
	}
	return res, nil
}

// runInvalidationHook hands one base's invalidation set to hook, once per
// base per transaction, after the writes and before COMMIT; an empty set
// calls nothing. A hook error is wrapped in ErrInvalidationUnrecorded so the
// caller's transaction rolls the whole mutation back. With no hook installed
// (approval condition 6) the invalidation still stands, so state stays
// correct and the mutation is never refused, and ONE warning names the count
// and the causes: those rows carry no merge_queue_candidate_invalidated audit
// row.
func runInvalidationHook(ctx context.Context, tx pgx.Tx, hook InvalidationHook, base Base, revision int64, invalidated []Invalidation) error {
	if len(invalidated) == 0 {
		return nil
	}
	if hook == nil {
		var causes []string
		for _, inv := range invalidated {
			if c := string(inv.Cause); !slices.Contains(causes, c) {
				causes = append(causes, c)
			}
		}
		slog.Default().WarnContext(ctx, "mergequeue: candidates invalidated with no invalidation hook installed; no audit row records them",
			"count", len(invalidated), "cause", strings.Join(causes, ","),
			"repo", base.Repo, "base_ref", base.BaseRef, "train_revision", revision)
		return nil
	}
	if err := hook(ctx, tx, base, revision, invalidated); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidationUnrecorded, err)
	}
	return nil
}

// Train reads the base's train row (found=false: none, the depth-1 fast
// path). See README.md § "Train".
func (s *PostgresStore) Train(ctx context.Context, base Base) (Train, bool, error) {
	if err := base.validate(); err != nil {
		return Train{}, false, err
	}
	t, err := scanTrain(s.pool.QueryRow(ctx, `SELECT `+trainCols+` FROM merge_queue_trains WHERE `+trainKeyPredicate,
		base.Repo, base.BaseRef, acctArg(base.AccountID)))
	if errors.Is(err, pgx.ErrNoRows) {
		return Train{}, false, nil
	}
	if err != nil {
		return Train{}, false, fmt.Errorf("mergequeue: read train: %w", err)
	}
	return t, true, nil
}

// TrainOrder reads the base's derived train and its revision from one
// consistent snapshot: the slots builders build against (revision 0 when the
// base has no train row). Never nil.
func (s *PostgresStore) TrainOrder(ctx context.Context, base Base) (int64, []TrainSlot, error) {
	if err := base.validate(); err != nil {
		return 0, nil, err
	}
	var revision int64
	var queue []queueRow
	err := pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT revision FROM merge_queue_trains WHERE `+trainKeyPredicate,
			base.Repo, base.BaseRef, acctArg(base.AccountID)).Scan(&revision)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("mergequeue: read train revision: %w", err)
		}
		queue, err = readSnapshotTx(ctx, tx, base)
		return err
	})
	if err != nil {
		return 0, nil, err
	}
	return revision, deriveSlots(queue), nil
}
