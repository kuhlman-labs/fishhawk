package mergequeue

// candidate.go is the speculative train's candidate store (ADR-150 D6, D7;
// #5646): candidate creation under the at-most-d cap, the fenced commits of
// candidate results (built, verdict, test-merge wait, landing reservation),
// verdict reuse on the three-part key, the D6 train-conflict hold, the
// candidate-scoped D4 invalidations, the D6 train-red ejection and the locked
// liveness read the branch-deletion drain uses. Persistence only: nothing here builds a
// candidate or calls the forge. README.md § "Train" is the contract.
//
// The D7 fence: every candidate result commits by compare-and-swap on the
// candidate identity (id plus CREATION train revision), its from-state, the
// caller's admission epoch (CandidateRef.AdmissionEpoch, extending ADR-109's
// epoch CAS) AND candidate.admission_epoch = entry.admission_epoch. Admission
// rebinds a live candidate's epoch in its own transaction
// (rebindCandidateEpochTx), so a commit carrying the pre-bump epoch changes
// nothing while a candidate built while its entry was held still commits at
// the epoch admission handed out. Each fence check runs on rows locked under
// the base lock (withCandidate), so check and write are one atomic step.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// CandidateState is a merge_queue_candidates.state (0122). building,
// verifying, passed and failed are live; invalidated and landed are terminal.
type CandidateState string

const (
	// CandidateBuilding is a created candidate whose commit Cₖ is not built yet.
	CandidateBuilding CandidateState = "building"
	// CandidateVerifying is a built candidate awaiting its verdict.
	CandidateVerifying CandidateState = "verifying"
	// CandidatePassed is a candidate whose verify passed (or reused a pass).
	CandidatePassed CandidateState = "passed"
	// CandidateFailed is a candidate whose verify failed (or reused a failure).
	CandidateFailed CandidateState = "failed"
	// CandidateInvalidated is a candidate a D4 cause invalidated (terminal).
	CandidateInvalidated CandidateState = "invalidated"
	// CandidateLanded is a candidate the landing child merged (terminal; #5649
	// owns the transition).
	CandidateLanded CandidateState = "landed"
)

// liveCandidateStates mirrors liveCandidateStatesSQL.
var liveCandidateStates = []CandidateState{CandidateBuilding, CandidateVerifying, CandidatePassed, CandidateFailed}

// VerdictOutcome is a train verdict (merge_queue_verdicts.outcome). D2's
// not_required is never a train verdict.
type VerdictOutcome string

const (
	// VerdictPassed is a passing candidate verify.
	VerdictPassed VerdictOutcome = "passed"
	// VerdictFailed is a failing candidate verify.
	VerdictFailed VerdictOutcome = "failed"
)

func (o VerdictOutcome) valid() bool { return o == VerdictPassed || o == VerdictFailed }

// MaxTrainDepth is the deepest train 0122 stores (the position CHECK).
const MaxTrainDepth = 8

var (
	// ErrTrainFull refuses a candidate when d entries already hold live
	// candidates on the train (the at-most-d invariant, D7).
	ErrTrainFull = errors.New("mergequeue: the train already holds its depth of live candidates")
	// ErrReservationHeld refuses a landing reservation while the base has an
	// unresolved one (at most one per base, D7).
	ErrReservationHeld = errors.New("mergequeue: the base already holds an unresolved landing reservation")
	// ErrNoReusableVerdict refuses AdoptVerdict when no verdict matches the
	// candidate's own three-part key.
	ErrNoReusableVerdict = errors.New("mergequeue: no recorded verdict matches the candidate's verdict key")
	// ErrStaleCandidate is a fenced-commit refusal: the candidate, its entry
	// or the train moved since the caller's decision was made. Nothing was
	// written.
	ErrStaleCandidate = fmt.Errorf("mergequeue: stale candidate: %w", ErrStateConflict)
	// ErrNoInvalidationHook refuses CreateCandidate on a store with no
	// InvalidationHook: a candidate never exists unaudited, so no
	// invalidation set of one is ever discarded.
	ErrNoInvalidationHook = errors.New("mergequeue: creating a candidate requires an installed invalidation hook")
	// ErrBaseOccupied refuses a candidate creation or a candidate pass start
	// while ANOTHER run occupies the base (merge_base_occupancies, #4832):
	// the occupant's landing owns the base tip, so nothing builds or verifies
	// a train candidate on top of it. Nothing was written. A train pump treats
	// it as "skip this candidate this pump" (no eject, no invalidation).
	ErrBaseOccupied = fmt.Errorf("mergequeue: the base is occupied by another run: %w", ErrStateConflict)
)

// invalidateCandidateCauses is InvalidateCandidate's closed accepted set:
// the D4 candidate-scoped causes. Each is a rule-(b) cause
// (invalidatesMutated), because InvalidateCandidate changes no order and a
// non-(b) cause would commit an EMPTY invalidation (#5648 S1).
var invalidateCandidateCauses = []InvalidationCause{
	CauseBranchMissing, CauseMergeConflict, CauseHeadChanged, CauseBaseChanged,
	CauseBuildStale, CauseOperatorWindow, CausePassNotExecuted,
}

// CandidateRef names one candidate for a fenced commit: its identity (ID plus
// its CREATION train revision) and the admission epoch the caller's decision
// was made against (Candidate.AdmissionEpoch as read, or the epoch an
// admission returned).
type CandidateRef struct {
	ID             uuid.UUID
	TrainRevision  int64
	AdmissionEpoch int64
}

// Candidate is one merge_queue_candidates row. PredecessorCandidateID is
// uuid.Nil at position 1 (PredecessorSHA is then the base tip B);
// CandidateSHA and CandidateTreeSHA are "" until built.
type Candidate struct {
	ID                     uuid.UUID
	TrainID                uuid.UUID
	EntryID                uuid.UUID
	RunID                  uuid.UUID
	Base                   Base
	Position               int
	TrainRevision          int64
	AdmissionEpoch         int64
	PredecessorCandidateID uuid.UUID
	PredecessorSHA         string
	PredecessorTreeSHA     string
	HeadSHA                string
	CandidateSHA           string
	CandidateTreeSHA       string
	VerifyConfig           string
	State                  CandidateState
	VerdictReused          bool
	InvalidationCause      InvalidationCause
	InvalidatedAt          *time.Time
	TestMergeWaitStartedAt *time.Time
	// PassStartedAt is when the candidate's verify pass started
	// (StartCandidatePass, 0127); nil before, and after
	// ReturnCandidateToPrePass. ADR-156 D4 blocker (a) reads it.
	PassStartedAt *time.Time
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// Ref is the candidate's fenced-commit reference at its current epoch.
func (c Candidate) Ref() CandidateRef {
	return CandidateRef{ID: c.ID, TrainRevision: c.TrainRevision, AdmissionEpoch: c.AdmissionEpoch}
}

// VerdictKey is D7's verdict-reuse key within one repository and account:
// (verify configuration, tree of Cₖ₋₁, tree of Cₖ). AccountID "" is the
// untenanted scope, distinct from every tenanted one.
type VerdictKey struct {
	AccountID          string
	Repo               string
	VerifyConfig       string
	PredecessorTreeSHA string
	CandidateTreeSHA   string
}

func (k VerdictKey) validate() error {
	if k.Repo == "" || k.VerifyConfig == "" || k.PredecessorTreeSHA == "" || k.CandidateTreeSHA == "" {
		return fmt.Errorf("%w: a verdict key requires repo, verify config and both trees", ErrInvalidRequest)
	}
	return Base{AccountID: k.AccountID, Repo: k.Repo, BaseRef: "-"}.validate()
}

// Verdict is one merge_queue_verdicts row. SourceCandidateID is uuid.Nil once
// its candidate row is gone.
type Verdict struct {
	ID                uuid.UUID
	Key               VerdictKey
	Outcome           VerdictOutcome
	SourceCandidateID uuid.UUID
	RecordedAt        time.Time
}

// Reservation is one merge_queue_landing_reservations row. Resolution is ""
// and ResolvedAt nil while unresolved; only the landing child resolves one.
type Reservation struct {
	ID            uuid.UUID
	TrainID       uuid.UUID
	CandidateID   uuid.UUID
	EntryID       uuid.UUID
	RunID         uuid.UUID
	Base          Base
	HeadSHA       string
	CandidateSHA  string
	TrainRevision int64
	ReservedAt    time.Time
	ResolvedAt    *time.Time
	Resolution    string
}

// CreateCandidateRequest asks for candidate C(Position) of the base's
// derived train, built on PredecessorCandidateID's Cₖ₋₁ (uuid.Nil at
// position 1, where PredecessorSHA / PredecessorTreeSHA are the base tip B).
// TrainRevision is the revision the caller read the train order at; Depth is
// the effective train depth d (2..MaxTrainDepth).
type CreateCandidateRequest struct {
	Base                   Base
	EntryID                uuid.UUID
	Position               int
	PredecessorCandidateID uuid.UUID
	PredecessorSHA         string
	PredecessorTreeSHA     string
	HeadSHA                string
	VerifyConfig           string
	Depth                  int
	TrainRevision          int64
}

func (r CreateCandidateRequest) validate() error {
	if err := r.Base.validate(); err != nil {
		return err
	}
	switch {
	case r.EntryID == uuid.Nil:
		return fmt.Errorf("%w: entry id is required", ErrInvalidRequest)
	case r.Position < 1 || r.Position > MaxTrainDepth:
		return fmt.Errorf("%w: candidate position %d, want 1..%d", ErrInvalidRequest, r.Position, MaxTrainDepth)
	case r.Depth < 2 || r.Depth > MaxTrainDepth:
		return fmt.Errorf("%w: train depth %d, want 2..%d", ErrInvalidRequest, r.Depth, MaxTrainDepth)
	case r.PredecessorSHA == "" || r.PredecessorTreeSHA == "" || r.HeadSHA == "" || r.VerifyConfig == "":
		return fmt.Errorf("%w: predecessor sha and tree, head sha and verify config are required", ErrInvalidRequest)
	case r.TrainRevision < 0:
		return fmt.Errorf("%w: train revision %d is negative", ErrInvalidRequest, r.TrainRevision)
	case (r.Position == 1) != (r.PredecessorCandidateID == uuid.Nil):
		return fmt.Errorf("%w: position 1 builds on the base tip with no predecessor candidate; every later position names one", ErrInvalidRequest)
	}
	return nil
}

// TestMergeWaitResult is StartTestMergeWait's outcome.
type TestMergeWaitResult struct {
	// Candidate is the row after the call (TestMergeWaitStartedAt set).
	Candidate Candidate
	// Started reports THIS call stamped the start; a later call keeps it.
	Started bool
	// Expired reports the window has elapsed since the start, on the
	// database clock.
	Expired bool
	// Remaining is the window left (0 when Expired).
	Remaining time.Duration
}

// CandidateStore is the speculative train's candidate persistence
// (README.md § "Train"). By-reference methods take no caller account: any
// route over them authorizes first.
type CandidateStore interface {
	// CreateCandidate inserts candidate C(Position) in state building at the
	// current train revision, refusing (writing nothing) an invalid request,
	// a hookless store (ErrNoInvalidationHook), a stopped train
	// (ErrTrainStopped), a stale revision, an entry that is not the derived
	// train's slot Position-1 at HeadSHA, a predecessor that is not that
	// slot's predecessor's live built candidate, an entry already holding a
	// live candidate, and a train already holding Depth live candidates
	// (ErrTrainFull).
	CreateCandidate(ctx context.Context, req CreateCandidateRequest) (Candidate, error)
	// MarkBuilt records Cₖ and its tree: building to verifying, fenced.
	MarkBuilt(ctx context.Context, ref CandidateRef, candidateSHA, treeSHA string) (Candidate, error)
	// RecordVerdict moves verifying to outcome, fenced, and upserts the
	// verdict on the candidate's own three-part key (the latest outcome wins).
	RecordVerdict(ctx context.Context, ref CandidateRef, outcome VerdictOutcome) (Candidate, error)
	// AdoptVerdict moves verifying to the outcome recorded on the candidate's
	// own key (verdict_reused), fenced; ErrNoReusableVerdict when none.
	AdoptVerdict(ctx context.Context, ref CandidateRef) (Candidate, error)
	// ReusableVerdict reads the verdict recorded on key (found=false: none).
	ReusableVerdict(ctx context.Context, key VerdictKey) (Verdict, bool, error)
	// StartTestMergeWait stamps a passed candidate's test-merge wait start
	// once, on the database clock, and judges window's expiry against it.
	StartTestMergeWait(ctx context.Context, ref CandidateRef, window time.Duration) (TestMergeWaitResult, error)
	// ReserveLanding takes the base's one landing reservation for a passed
	// candidate that heads the derived train at the caller's observed
	// trainRevision with its entry still anchored at the candidate's head.
	ReserveLanding(ctx context.Context, ref CandidateRef, trainRevision int64) (Reservation, error)
	// UnresolvedReservation reads the base's unresolved reservation.
	UnresolvedReservation(ctx context.Context, base Base) (Reservation, bool, error)
	// HoldForConflict sets the D6 train-conflict hold on the entry of a
	// building or verifying candidate past position 1 (merge_conflict),
	// invalidating its own candidate and every one behind it.
	HoldForConflict(ctx context.Context, ref CandidateRef) ([]Invalidation, error)
	// InvalidateCandidate invalidates the candidate and every one behind it
	// with a candidate-scoped D4 cause (invalidateCandidateCauses).
	InvalidateCandidate(ctx context.Context, ref CandidateRef, cause InvalidationCause) ([]Invalidation, error)
	// EjectOnTrainRed settles a failed candidate's entry ejected (D6) only
	// while every slot ahead of it is passed; any failed check settles
	// nothing (Settled=false).
	EjectOnTrainRed(ctx context.Context, req EjectOnTrainRedRequest) (TrainRedEjection, error)
	// CandidateLiveUnderBaseLock reads whether the candidate is live while
	// holding the base lock, so it never reads a row an uncommitted
	// invalidation is still writing.
	CandidateLiveUnderBaseLock(ctx context.Context, base Base, candidateID uuid.UUID) (bool, error)
	// Candidates lists the base's live candidates in queue (slot) order.
	Candidates(ctx context.Context, base Base) ([]Candidate, error)
}

var _ CandidateStore = (*PostgresStore)(nil)

const candidateCols = `c.id, c.train_id, c.entry_id, c.run_id, COALESCE(c.account_id::text, ''), t.repo, t.base_ref,
  c.position, c.train_revision, c.admission_epoch, c.predecessor_candidate_id, c.predecessor_sha,
  c.predecessor_tree_sha, c.head_sha, COALESCE(c.candidate_sha, ''), COALESCE(c.candidate_tree_sha, ''),
  c.verify_config, c.state, c.verdict_reused, COALESCE(c.invalidation_cause, ''), c.invalidated_at,
  c.test_merge_wait_started_at, c.pass_started_at, c.created_at, c.updated_at`

const candidateFrom = `
FROM merge_queue_candidates c
JOIN merge_queue_trains t ON t.id = c.train_id`

func scanCandidate(row pgx.Row) (Candidate, error) {
	var c Candidate
	var pred *uuid.UUID
	var state, cause string
	if err := row.Scan(&c.ID, &c.TrainID, &c.EntryID, &c.RunID, &c.Base.AccountID, &c.Base.Repo, &c.Base.BaseRef,
		&c.Position, &c.TrainRevision, &c.AdmissionEpoch, &pred, &c.PredecessorSHA,
		&c.PredecessorTreeSHA, &c.HeadSHA, &c.CandidateSHA, &c.CandidateTreeSHA,
		&c.VerifyConfig, &state, &c.VerdictReused, &cause, &c.InvalidatedAt,
		&c.TestMergeWaitStartedAt, &c.PassStartedAt, &c.CreatedAt, &c.UpdatedAt); err != nil {
		return Candidate{}, err
	}
	if pred != nil {
		c.PredecessorCandidateID = *pred
	}
	c.State, c.InvalidationCause = CandidateState(state), InvalidationCause(cause)
	return c, nil
}

func getCandidateTx(ctx context.Context, tx pgx.Tx, id uuid.UUID) (Candidate, error) {
	c, err := scanCandidate(tx.QueryRow(ctx, `SELECT `+candidateCols+candidateFrom+` WHERE c.id = $1 FOR UPDATE OF c`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Candidate{}, fmt.Errorf("candidate %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return Candidate{}, fmt.Errorf("mergequeue: read candidate: %w", err)
	}
	return c, nil
}

// withCandidate runs fn in one transaction holding the candidate's base lock,
// then the candidate row and its entry row (FOR UPDATE): the advisory lock
// first, as withEntry. The base is derived from an unlocked read; a
// candidate's train never changes.
func (s *PostgresStore) withCandidate(ctx context.Context, ref CandidateRef, fn func(tx pgx.Tx, c Candidate, e Entry) error) error {
	if ref.ID == uuid.Nil {
		return fmt.Errorf("%w: candidate id is required", ErrInvalidRequest)
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var acct, repo, baseRef string
		err := tx.QueryRow(ctx, `SELECT COALESCE(t.account_id::text, ''), t.repo, t.base_ref`+candidateFrom+` WHERE c.id = $1`, ref.ID).
			Scan(&acct, &repo, &baseRef)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("candidate %s: %w", ref.ID, ErrNotFound)
		}
		if err != nil {
			return fmt.Errorf("mergequeue: read candidate base: %w", err)
		}
		if err := lockTx(ctx, tx, lockKey(acct, repo, baseRef)); err != nil {
			return err
		}
		c, err := getCandidateTx(ctx, tx, ref.ID)
		if err != nil {
			return err
		}
		e, err := getEntryTx(ctx, tx, c.EntryID)
		if err != nil {
			return err
		}
		return fn(tx, c, e)
	})
}

// fenceCandidate is the D7 compare-and-swap, checked on the rows withCandidate
// locked: the candidate identity (creation revision), its from-state, the
// caller's admission epoch, and candidate.admission_epoch =
// entry.admission_epoch. Any miss is ErrStaleCandidate and nothing is written.
func fenceCandidate(c Candidate, e Entry, ref CandidateRef, from ...CandidateState) error {
	switch {
	case c.TrainRevision != ref.TrainRevision: // candidate identity CAS
		return fmt.Errorf("%w: candidate %s was created at train revision %d, not %d", ErrStaleCandidate, c.ID, c.TrainRevision, ref.TrainRevision)
	case !slices.Contains(from, c.State): // candidate from-state CAS
		return fmt.Errorf("%w: candidate %s is %s, want one of %v", ErrStaleCandidate, c.ID, c.State, from)
	case c.AdmissionEpoch != ref.AdmissionEpoch: // caller admission-epoch CAS
		return fmt.Errorf("%w: candidate %s is at admission epoch %d, the commit carries %d", ErrStaleCandidate, c.ID, c.AdmissionEpoch, ref.AdmissionEpoch)
	case c.AdmissionEpoch != e.AdmissionEpoch: // candidate epoch = entry epoch CAS
		return fmt.Errorf("%w: candidate %s is at admission epoch %d, its entry at %d", ErrStaleCandidate, c.ID, c.AdmissionEpoch, e.AdmissionEpoch)
	}
	return nil
}

// CreateCandidate inserts candidate C(Position). See CandidateStore and
// README.md § "Train".
func (s *PostgresStore) CreateCandidate(ctx context.Context, req CreateCandidateRequest) (Candidate, error) {
	if err := req.validate(); err != nil {
		return Candidate{}, err
	}
	if s.invalidationHook == nil { // CreateCandidate hook-required refusal
		return Candidate{}, ErrNoInvalidationHook
	}
	base := req.Base
	var out Candidate
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockTx(ctx, tx, lockKey(base.AccountID, base.Repo, base.BaseRef)); err != nil {
			return err
		}
		t, err := ensureTrainTx(ctx, tx, base)
		if err != nil {
			return err
		}
		if t.Stopped { // CreateCandidate stopped-train refusal
			return fmt.Errorf("%w: %s %s stopped (%s)", ErrTrainStopped, base.Repo, base.BaseRef, t.StopReason)
		}
		win, err := MergeWindowStandsTx(ctx, tx, base)
		if err != nil {
			return err
		}
		stands := win != nil
		if stands { // ADR-156 D3 candidate creation barrier
			return &MergeWindowBarrierError{Window: *win}
		}
		if t.Revision != req.TrainRevision { // CreateCandidate train-revision CAS
			return fmt.Errorf("%w: train revision is %d, the request was made at %d", ErrStaleCandidate, t.Revision, req.TrainRevision)
		}
		e, err := scanEntry(tx.QueryRow(ctx, `SELECT `+entryCols+entryFrom+`
WHERE e.id = $4 AND `+basePredicate+` FOR UPDATE OF e`, base.Repo, base.BaseRef, acctArg(base.AccountID), req.EntryID))
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("entry %s on %s %s: %w", req.EntryID, base.Repo, base.BaseRef, ErrNotFound)
		}
		if err != nil {
			return fmt.Errorf("mergequeue: read entry: %w", err)
		}
		if e.AnchoredHeadSHA != req.HeadSHA { // CreateCandidate head-equality refusal
			return fmt.Errorf("%w: entry %s is anchored at %s, the request builds %s", ErrStaleCandidate, e.ID, e.AnchoredHeadSHA, req.HeadSHA)
		}
		if err := refuseOtherOccupantTx(ctx, tx, base, e.RunID); err != nil { // CreateCandidate occupancy refusal (#4832)
			return err
		}
		queue, err := readSnapshotTx(ctx, tx, base)
		if err != nil {
			return err
		}
		slots := deriveSlots(queue)
		idx := req.Position - 1
		// An inactive, yielded, conflict-held or barrier-truncated entry is
		// never a slot, so this one check refuses all of them.
		if idx >= len(slots) || slots[idx].EntryID != e.ID { // CreateCandidate slot-position refusal
			return fmt.Errorf("%w: entry %s is not position %d of the derived train", ErrStaleCandidate, e.ID, req.Position)
		}
		if idx > 0 {
			if err := checkPredecessorTx(ctx, tx, slots[idx-1], req); err != nil {
				return err
			}
		}
		pool, err := readPoolTx(ctx, tx, t)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(pool, func(c poolCandidate) bool { return c.EntryID == e.ID }) { // CreateCandidate one-live-per-entry refusal
			return fmt.Errorf("%w: entry %s already holds a live candidate", ErrStaleCandidate, e.ID)
		}
		if len(pool) >= req.Depth { // CreateCandidate at-most-d cap
			return fmt.Errorf("%w: %d live candidates at depth %d", ErrTrainFull, len(pool), req.Depth)
		}
		var pred *uuid.UUID
		if req.PredecessorCandidateID != uuid.Nil {
			pred = &req.PredecessorCandidateID
		}
		var id uuid.UUID
		if err := tx.QueryRow(ctx, `INSERT INTO merge_queue_candidates
  (account_id, train_id, entry_id, run_id, position, train_revision, admission_epoch, predecessor_candidate_id,
   predecessor_sha, predecessor_tree_sha, head_sha, verify_config)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12) RETURNING id`,
			acctArg(base.AccountID), t.ID, e.ID, e.RunID, req.Position, t.Revision, e.AdmissionEpoch, pred,
			req.PredecessorSHA, req.PredecessorTreeSHA, req.HeadSHA, req.VerifyConfig).Scan(&id); err != nil {
			return fmt.Errorf("mergequeue: insert candidate: %w", err)
		}
		out, err = getCandidateTx(ctx, tx, id)
		return err
	})
	if err != nil {
		return Candidate{}, err
	}
	return out, nil
}

// checkPredecessorTx refuses a request whose predecessor is not the live,
// built candidate of the slot ahead (prev), with equal id, Cₖ₋₁ and tree.
func checkPredecessorTx(ctx context.Context, tx pgx.Tx, prev TrainSlot, req CreateCandidateRequest) error {
	if prev.LiveCandidateID != req.PredecessorCandidateID { // predecessor identity refusal
		return fmt.Errorf("%w: position %d's predecessor is candidate %s, not %s", ErrStaleCandidate, req.Position, prev.LiveCandidateID, req.PredecessorCandidateID)
	}
	p, err := getCandidateTx(ctx, tx, prev.LiveCandidateID)
	if err != nil {
		return err
	}
	// An unbuilt predecessor has no Cₖ₋₁, so it never equals the request's
	// (validated non-empty) PredecessorSHA: this one check refuses it too.
	if p.CandidateSHA != req.PredecessorSHA || p.CandidateTreeSHA != req.PredecessorTreeSHA { // predecessor commit/tree refusal
		return fmt.Errorf("%w: predecessor candidate %s is %s (tree %s), the request builds on %s (tree %s)",
			ErrStaleCandidate, p.ID, p.CandidateSHA, p.CandidateTreeSHA, req.PredecessorSHA, req.PredecessorTreeSHA)
	}
	return nil
}

// MarkBuilt records Cₖ and its tree, fenced: building to verifying. A build
// result that commits while an operator merge window stands on the base (a
// late result, ADR-156 D3) is not recorded: the candidate and every one
// behind it are invalidated with CauseOperatorWindow, that invalidation
// COMMITS, and MarkBuilt then answers *MergeWindowBarrierError with the
// invalidated candidate.
func (s *PostgresStore) MarkBuilt(ctx context.Context, ref CandidateRef, candidateSHA, treeSHA string) (Candidate, error) {
	if candidateSHA == "" || treeSHA == "" {
		return Candidate{}, fmt.Errorf("%w: candidate sha and tree sha are required", ErrInvalidRequest)
	}
	var out Candidate
	var barrier *MergeWindowBarrierError
	err := s.withCandidate(ctx, ref, func(tx pgx.Tx, c Candidate, e Entry) error {
		if err := fenceCandidate(c, e, ref, CandidateBuilding); err != nil {
			return err
		}
		win, err := MergeWindowStandsTx(ctx, tx, c.Base)
		if err != nil {
			return err
		}
		stands := win != nil
		if stands { // ADR-156 D3 late candidate result
			var steps trainSteps
			// No order changes: rule (b) on the candidate's own entry selects
			// it and every candidate behind it.
			if err := trainStep(ctx, tx, &steps, c.Base, e.ID, CauseOperatorWindow, func(trainSnapshot) (bool, error) {
				return true, nil
			}); err != nil {
				return err
			}
			if err := s.recordInvalidations(ctx, tx, &steps); err != nil {
				return err
			}
			barrier = &MergeWindowBarrierError{Window: *win}
			out, err = getCandidateTx(ctx, tx, c.ID)
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE merge_queue_candidates
SET state = 'verifying', candidate_sha = $2, candidate_tree_sha = $3 WHERE id = $1`, c.ID, candidateSHA, treeSHA); err != nil {
			return fmt.Errorf("mergequeue: mark candidate built: %w", err)
		}
		out, err = getCandidateTx(ctx, tx, c.ID)
		return err
	})
	if err != nil {
		return Candidate{}, err
	}
	if barrier != nil {
		return out, barrier
	}
	return out, nil
}

// StartCandidatePassRequest starts the verify pass of one live candidate.
type StartCandidatePassRequest struct {
	CandidateID uuid.UUID
	Record      PassRecordFunc
}

// StartCandidatePass is the ATOMIC candidate-path pass start (ADR-156 W2),
// StartEntryPass's shape: ONE transaction under the base lock that refuses a
// candidate not in state verifying (ErrStaleCandidate) and a standing window
// (*MergeWindowBarrierError); then, AFTER the window check so ADR-156's
// refusal precedence is unchanged (#5648 S2), a candidate whose admission
// epoch differs from its entry's, an entry that is LIVE or terminal (both
// ErrStaleCandidate) and a base another run occupies (ErrBaseOccupied); every
// refusal writes nothing with Record not called. Then it calls Record, stamps
// pass_started_at (kept when already set) and commits. A Record error rolls
// back both.
func (s *PostgresStore) StartCandidatePass(ctx context.Context, req StartCandidatePassRequest) (Candidate, error) {
	if req.Record == nil {
		return Candidate{}, fmt.Errorf("%w: a Record callback is required", ErrInvalidRequest)
	}
	var out Candidate
	err := s.withCandidate(ctx, CandidateRef{ID: req.CandidateID}, func(tx pgx.Tx, c Candidate, e Entry) error {
		if c.State != CandidateVerifying { // StartCandidatePass verifying-state refusal
			return fmt.Errorf("%w: candidate %s is %s, want %s", ErrStaleCandidate, c.ID, c.State, CandidateVerifying)
		}
		win, err := MergeWindowStandsTx(ctx, tx, c.Base)
		if err != nil {
			return err
		}
		if win != nil { // ADR-156 D3 candidate pass-start barrier
			return &MergeWindowBarrierError{Window: *win}
		}
		if c.AdmissionEpoch != e.AdmissionEpoch { // StartCandidatePass candidate-epoch = entry-epoch refusal (S2)
			return fmt.Errorf("%w: candidate %s is at admission epoch %d, its entry at %d", ErrStaleCandidate, c.ID, c.AdmissionEpoch, e.AdmissionEpoch)
		}
		if e.State != StateHeld { // StartCandidatePass LIVE/terminal entry refusal (S2, R5)
			return fmt.Errorf("%w: candidate %s's entry %s is %s, a train pass runs only for a held entry", ErrStaleCandidate, c.ID, e.ID, e.State)
		}
		if err := refuseOtherOccupantTx(ctx, tx, c.Base, c.RunID); err != nil { // StartCandidatePass occupancy refusal (R0)
			return err
		}
		if err := req.Record(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE merge_queue_candidates SET pass_started_at = COALESCE(pass_started_at, clock_timestamp())
WHERE id = $1`, c.ID); err != nil {
			return fmt.Errorf("mergequeue: stamp candidate pass start: %w", err)
		}
		out, err = getCandidateTx(ctx, tx, c.ID)
		return err
	})
	if err != nil {
		return Candidate{}, err
	}
	return out, nil
}

// ReturnCandidateToPrePass clears a candidate's pass_started_at under its
// base lock after a pass start the slot grant refused under a window (ADR-156
// W1). It never invalidates and never changes the candidate's state; an
// unstarted candidate writes nothing.
func (s *PostgresStore) ReturnCandidateToPrePass(ctx context.Context, candidateID uuid.UUID) (Candidate, error) {
	var out Candidate
	err := s.withCandidate(ctx, CandidateRef{ID: candidateID}, func(tx pgx.Tx, c Candidate, _ Entry) error {
		if c.PassStartedAt == nil {
			out = c
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE merge_queue_candidates SET pass_started_at = NULL WHERE id = $1`, c.ID); err != nil {
			return fmt.Errorf("mergequeue: clear candidate pass start: %w", err)
		}
		var err error
		out, err = getCandidateTx(ctx, tx, c.ID)
		return err
	})
	if err != nil {
		return Candidate{}, err
	}
	return out, nil
}

// verdictKeyOf is the candidate's OWN three-part key.
func verdictKeyOf(c Candidate) VerdictKey {
	return VerdictKey{AccountID: c.Base.AccountID, Repo: c.Base.Repo, VerifyConfig: c.VerifyConfig,
		PredecessorTreeSHA: c.PredecessorTreeSHA, CandidateTreeSHA: c.CandidateTreeSHA}
}

// RecordVerdict moves a verifying candidate to outcome, fenced, and upserts
// the verdict on its own key: INSERT ... ON CONFLICT on 0122's expression
// index merge_queue_verdicts_key_idx, the latest outcome winning.
func (s *PostgresStore) RecordVerdict(ctx context.Context, ref CandidateRef, outcome VerdictOutcome) (Candidate, error) {
	if !outcome.valid() { // RecordVerdict closed outcome set (never not_required)
		return Candidate{}, fmt.Errorf("%w: verdict outcome %q, want passed or failed", ErrInvalidRequest, outcome)
	}
	var out Candidate
	err := s.withCandidate(ctx, ref, func(tx pgx.Tx, c Candidate, e Entry) error {
		if err := fenceCandidate(c, e, ref, CandidateVerifying); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE merge_queue_candidates SET state = $2 WHERE id = $1`, c.ID, string(outcome)); err != nil {
			return fmt.Errorf("mergequeue: record candidate verdict: %w", err)
		}
		k := verdictKeyOf(c)
		if _, err := tx.Exec(ctx, `INSERT INTO merge_queue_verdicts
  (account_id, repo, verify_config, predecessor_tree_sha, candidate_tree_sha, outcome, source_candidate_id)
VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (repo, verify_config, predecessor_tree_sha, candidate_tree_sha,
  COALESCE(account_id, '00000000-0000-0000-0000-000000000000'::uuid))
DO UPDATE SET outcome = EXCLUDED.outcome, source_candidate_id = EXCLUDED.source_candidate_id, recorded_at = clock_timestamp()`,
			acctArg(k.AccountID), k.Repo, k.VerifyConfig, k.PredecessorTreeSHA, k.CandidateTreeSHA, string(outcome), c.ID); err != nil {
			return fmt.Errorf("mergequeue: upsert verdict: %w", err)
		}
		var err error
		out, err = getCandidateTx(ctx, tx, c.ID)
		return err
	})
	if err != nil {
		return Candidate{}, err
	}
	return out, nil
}

// AdoptVerdict moves a verifying candidate to the outcome recorded on its own
// key, fenced, marking verdict_reused; ErrNoReusableVerdict when none.
func (s *PostgresStore) AdoptVerdict(ctx context.Context, ref CandidateRef) (Candidate, error) {
	var out Candidate
	err := s.withCandidate(ctx, ref, func(tx pgx.Tx, c Candidate, e Entry) error {
		if err := fenceCandidate(c, e, ref, CandidateVerifying); err != nil {
			return err
		}
		v, found, err := reusableVerdict(ctx, tx, verdictKeyOf(c))
		if err != nil {
			return err
		}
		if !found { // AdoptVerdict exact-key refusal
			return fmt.Errorf("%w: candidate %s", ErrNoReusableVerdict, c.ID)
		}
		if _, err := tx.Exec(ctx, `UPDATE merge_queue_candidates SET state = $2, verdict_reused = true WHERE id = $1`,
			c.ID, string(v.Outcome)); err != nil {
			return fmt.Errorf("mergequeue: adopt verdict: %w", err)
		}
		out, err = getCandidateTx(ctx, tx, c.ID)
		return err
	})
	if err != nil {
		return Candidate{}, err
	}
	return out, nil
}

// ReusableVerdict reads the verdict recorded on key: every key term must
// match, the account by IS NOT DISTINCT FROM (an untenanted verdict is
// reusable by an untenanted key only).
func (s *PostgresStore) ReusableVerdict(ctx context.Context, key VerdictKey) (Verdict, bool, error) {
	if err := key.validate(); err != nil {
		return Verdict{}, false, err
	}
	return reusableVerdict(ctx, s.pool, key)
}

func reusableVerdict(ctx context.Context, q rowQuerier, key VerdictKey) (Verdict, bool, error) {
	v := Verdict{Key: key}
	var outcome string
	var src *uuid.UUID
	err := q.QueryRow(ctx, `SELECT id, outcome, source_candidate_id, recorded_at FROM merge_queue_verdicts
WHERE account_id IS NOT DISTINCT FROM $1 AND repo = $2 AND verify_config = $3
  AND predecessor_tree_sha = $4 AND candidate_tree_sha = $5`,
		acctArg(key.AccountID), key.Repo, key.VerifyConfig, key.PredecessorTreeSHA, key.CandidateTreeSHA).
		Scan(&v.ID, &outcome, &src, &v.RecordedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Verdict{}, false, nil
	}
	if err != nil {
		return Verdict{}, false, fmt.Errorf("mergequeue: read verdict: %w", err)
	}
	v.Outcome = VerdictOutcome(outcome)
	if src != nil {
		v.SourceCandidateID = *src
	}
	return v, true, nil
}

// StartTestMergeWait stamps a passed candidate's test-merge wait start ONCE
// (a later call keeps it) on the database clock and judges window's expiry
// against it there, fenced. window <= 0 is ErrInvalidRequest.
func (s *PostgresStore) StartTestMergeWait(ctx context.Context, ref CandidateRef, window time.Duration) (TestMergeWaitResult, error) {
	if window <= 0 {
		return TestMergeWaitResult{}, fmt.Errorf("%w: test-merge wait window %s, want a positive duration", ErrInvalidRequest, window)
	}
	var out TestMergeWaitResult
	err := s.withCandidate(ctx, ref, func(tx pgx.Tx, c Candidate, e Entry) error {
		if err := fenceCandidate(c, e, ref, CandidatePassed); err != nil {
			return err
		}
		// The start is stamped once: the locked row's NULL decides it.
		started := c.TestMergeWaitStartedAt == nil
		if started { // StartTestMergeWait stamp-once guard
			if _, err := tx.Exec(ctx, `UPDATE merge_queue_candidates
SET test_merge_wait_started_at = clock_timestamp() WHERE id = $1`, c.ID); err != nil {
				return fmt.Errorf("mergequeue: start test-merge wait: %w", err)
			}
		}
		var remainingUS int64
		if err := tx.QueryRow(ctx, `SELECT GREATEST(0, (EXTRACT(EPOCH FROM
  (test_merge_wait_started_at + $2::bigint * interval '1 microsecond') - clock_timestamp()) * 1000000)::bigint)
FROM merge_queue_candidates WHERE id = $1`, c.ID, window.Microseconds()).Scan(&remainingUS); err != nil {
			return fmt.Errorf("mergequeue: judge test-merge wait: %w", err)
		}
		got, err := getCandidateTx(ctx, tx, c.ID)
		if err != nil {
			return err
		}
		out = TestMergeWaitResult{Candidate: got, Started: started, Expired: remainingUS == 0,
			Remaining: time.Duration(remainingUS) * time.Microsecond}
		return nil
	})
	if err != nil {
		return TestMergeWaitResult{}, err
	}
	return out, nil
}

const reservationCols = `r.id, r.train_id, r.candidate_id, r.entry_id, r.run_id, COALESCE(r.account_id::text, ''),
  t.repo, t.base_ref, r.head_sha, r.candidate_sha, r.train_revision, r.reserved_at, r.resolved_at, COALESCE(r.resolution, '')`

func scanReservation(row pgx.Row) (Reservation, error) {
	var r Reservation
	err := row.Scan(&r.ID, &r.TrainID, &r.CandidateID, &r.EntryID, &r.RunID, &r.Base.AccountID,
		&r.Base.Repo, &r.Base.BaseRef, &r.HeadSHA, &r.CandidateSHA, &r.TrainRevision, &r.ReservedAt, &r.ResolvedAt, &r.Resolution)
	return r, err
}

// ReserveLanding takes the base's landing reservation for the candidate. It
// refuses, writing nothing, a stopped train (ErrTrainStopped), an unresolved
// reservation on the base (ErrReservationHeld; the partial unique index backs
// it), a candidate that is not passed at ref, an entry no longer anchored at
// the candidate's head, a train revision moved since the caller read
// trainRevision, and a candidate whose entry does not head the derived
// train. Nothing in this package releases, replaces or resolves a
// reservation.
func (s *PostgresStore) ReserveLanding(ctx context.Context, ref CandidateRef, trainRevision int64) (Reservation, error) {
	var out Reservation
	err := s.withCandidate(ctx, ref, func(tx pgx.Tx, c Candidate, e Entry) error {
		t, found, err := trainRowTx(ctx, tx, c.Base)
		if err != nil {
			return err
		}
		if !found || t.ID != c.TrainID {
			return fmt.Errorf("mergequeue: candidate %s names train %s, which is not the base's train", c.ID, c.TrainID)
		}
		if t.Stopped { // ReserveLanding stopped-train refusal
			return fmt.Errorf("%w: %s %s stopped (%s)", ErrTrainStopped, t.Base.Repo, t.Base.BaseRef, t.StopReason)
		}
		var held bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM merge_queue_landing_reservations
WHERE train_id = $1 AND resolved_at IS NULL)`, t.ID).Scan(&held); err != nil {
			return fmt.Errorf("mergequeue: read unresolved reservation: %w", err)
		}
		if held { // ReserveLanding one-unresolved-per-base refusal
			return fmt.Errorf("%w: %s %s", ErrReservationHeld, t.Base.Repo, t.Base.BaseRef)
		}
		if err := fenceCandidate(c, e, ref, CandidatePassed); err != nil {
			return err
		}
		if c.HeadSHA != e.AnchoredHeadSHA { // ReserveLanding head-equality refusal
			return fmt.Errorf("%w: candidate %s builds %s, its entry is anchored at %s", ErrStaleCandidate, c.ID, c.HeadSHA, e.AnchoredHeadSHA)
		}
		if t.Revision != trainRevision { // ReserveLanding train-revision currency
			return fmt.Errorf("%w: train revision is %d, the caller read %d", ErrStaleCandidate, t.Revision, trainRevision)
		}
		queue, err := readSnapshotTx(ctx, tx, c.Base)
		if err != nil {
			return err
		}
		if slots := deriveSlots(queue); len(slots) == 0 || slots[0].LiveCandidateID != c.ID { // ReserveLanding position-1 refusal
			return fmt.Errorf("%w: candidate %s does not head the derived train", ErrStaleCandidate, c.ID)
		}
		var id uuid.UUID
		err = tx.QueryRow(ctx, `INSERT INTO merge_queue_landing_reservations
  (account_id, train_id, candidate_id, entry_id, run_id, head_sha, candidate_sha, train_revision)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING id`,
			acctArg(c.Base.AccountID), t.ID, c.ID, c.EntryID, c.RunID, c.HeadSHA, c.CandidateSHA, t.Revision).Scan(&id)
		if err != nil { // merge_queue_landing_reservations_unresolved_idx backstops the held check
			return fmt.Errorf("mergequeue: insert landing reservation: %w", err)
		}
		out, err = scanReservation(tx.QueryRow(ctx, `SELECT `+reservationCols+`
FROM merge_queue_landing_reservations r JOIN merge_queue_trains t ON t.id = r.train_id WHERE r.id = $1`, id))
		if err != nil {
			return fmt.Errorf("mergequeue: read landing reservation: %w", err)
		}
		return nil
	})
	if err != nil {
		return Reservation{}, err
	}
	return out, nil
}

// UnresolvedReservation reads the base's unresolved landing reservation
// (found=false: none), scoped by account.
func (s *PostgresStore) UnresolvedReservation(ctx context.Context, base Base) (Reservation, bool, error) {
	if err := base.validate(); err != nil {
		return Reservation{}, false, err
	}
	r, err := scanReservation(s.pool.QueryRow(ctx, `SELECT `+reservationCols+`
FROM merge_queue_landing_reservations r JOIN merge_queue_trains t ON t.id = r.train_id
WHERE t.repo = $1 AND t.base_ref = $2 AND t.account_id IS NOT DISTINCT FROM $3
  AND r.account_id IS NOT DISTINCT FROM $3 AND r.resolved_at IS NULL`, base.Repo, base.BaseRef, acctArg(base.AccountID)))
	if errors.Is(err, pgx.ErrNoRows) {
		return Reservation{}, false, nil
	}
	if err != nil {
		return Reservation{}, false, fmt.Errorf("mergequeue: read unresolved reservation: %w", err)
	}
	return r, true, nil
}

// HoldForConflict sets the D6 train-conflict hold on the entry of a building
// or verifying candidate past position 1, fenced, through reorderStep
// (merge_conflict): the entry keeps its queue position but leaves the derived
// train, so its own candidate and every one behind it are invalidated and
// the slot behind builds on its predecessor instead. A position-1 conflict is
// with the base, which the depth-1 cycle owns (ErrStaleCandidate).
func (s *PostgresStore) HoldForConflict(ctx context.Context, ref CandidateRef) ([]Invalidation, error) {
	var out []Invalidation
	err := s.withCandidate(ctx, ref, func(tx pgx.Tx, c Candidate, e Entry) error {
		if err := fenceCandidate(c, e, ref, CandidateBuilding, CandidateVerifying); err != nil {
			return err
		}
		if c.PredecessorCandidateID == uuid.Nil { // HoldForConflict position-1 refusal
			return fmt.Errorf("%w: candidate %s builds on the base; a position-1 conflict belongs to the depth-1 cycle", ErrStaleCandidate, c.ID)
		}
		var steps trainSteps
		if err := trainStep(ctx, tx, &steps, c.Base, e.ID, CauseMergeConflict, func(trainSnapshot) (bool, error) {
			tag, err := tx.Exec(ctx, `UPDATE merge_candidate_queue_entries SET train_conflict_at = clock_timestamp()
WHERE id = $1 AND train_conflict_at IS NULL`, e.ID)
			if err != nil {
				return false, fmt.Errorf("mergequeue: set train-conflict hold: %w", err)
			}
			return tag.RowsAffected() == 1, nil
		}); err != nil {
			return err
		}
		out = steps.invalidated()
		return s.recordInvalidations(ctx, tx, &steps)
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// InvalidateCandidate invalidates a live candidate and every one behind it,
// fenced, with a candidate-scoped D4 cause (invalidateCandidateCauses:
// branch_missing, merge_conflict for a position-1 build only, head_changed,
// base_changed, build_stale, operator_window, pass_not_executed). A reserved
// candidate is never invalidated.
func (s *PostgresStore) InvalidateCandidate(ctx context.Context, ref CandidateRef, cause InvalidationCause) ([]Invalidation, error) {
	if !slices.Contains(invalidateCandidateCauses, cause) { // InvalidateCandidate closed cause set
		return nil, fmt.Errorf("%w: candidate invalidation cause %q, want one of %v", ErrInvalidRequest, cause, invalidateCandidateCauses)
	}
	var out []Invalidation
	err := s.withCandidate(ctx, ref, func(tx pgx.Tx, c Candidate, e Entry) error {
		if err := fenceCandidate(c, e, ref, liveCandidateStates...); err != nil {
			return err
		}
		if cause == CauseMergeConflict && c.PredecessorCandidateID != uuid.Nil { // InvalidateCandidate position-1 merge_conflict refusal
			return fmt.Errorf("%w: candidate %s builds past position 1; its conflict is HoldForConflict's", ErrInvalidRequest, c.ID)
		}
		var steps trainSteps
		// No order changes: rule (b) on the candidate's own entry selects it
		// and every candidate behind it.
		if err := trainStep(ctx, tx, &steps, c.Base, e.ID, cause, func(trainSnapshot) (bool, error) {
			return true, nil
		}); err != nil {
			return err
		}
		out = steps.invalidated()
		return s.recordInvalidations(ctx, tx, &steps)
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Candidates lists the base's live candidates in queue (slot) order: the
// live entry's first, then by (effective key, entry id). Never nil.
func (s *PostgresStore) Candidates(ctx context.Context, base Base) ([]Candidate, error) {
	if err := base.validate(); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `SELECT `+candidateCols+candidateFrom+`
JOIN merge_candidate_queue_entries e ON e.id = c.entry_id
WHERE t.repo = $1 AND t.base_ref = $2 AND t.account_id IS NOT DISTINCT FROM $3
  AND c.account_id IS NOT DISTINCT FROM $3 AND c.state IN `+liveCandidateStatesSQL+`
ORDER BY (e.state = 'live') DESC, `+effectiveKeySQL+`, e.id`, base.Repo, base.BaseRef, acctArg(base.AccountID))
	if err != nil {
		return nil, fmt.Errorf("mergequeue: list candidates: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Candidate, error) { return scanCandidate(row) })
	if err != nil {
		return nil, fmt.Errorf("mergequeue: scan candidates: %w", err)
	}
	if out == nil {
		out = []Candidate{}
	}
	return out, nil
}

// refuseOtherOccupantTx refuses (ErrBaseOccupied) when a run other than runID
// occupies base. The caller holds the base lock.
func refuseOtherOccupantTx(ctx context.Context, tx pgx.Tx, base Base, runID uuid.UUID) error {
	occupants, err := occupantsTx(ctx, tx, base)
	if err != nil {
		return err
	}
	for _, r := range occupants {
		if r != runID {
			return fmt.Errorf("%w: run %s occupies %s %s", ErrBaseOccupied, r, base.Repo, base.BaseRef)
		}
	}
	return nil
}

// EjectOnTrainRedRequest asks EjectOnTrainRed to act on a failed candidate.
// EntryEpoch is the admission epoch the caller observed on the candidate's
// entry; LiveHeadVerifiedTreeSHA is the tree of the LIVE head's anchored
// head when its depth-1 verdict passed ("" otherwise).
type EjectOnTrainRedRequest struct {
	Ref                     CandidateRef
	EntryEpoch              int64
	LiveHeadVerifiedTreeSHA string
	Reason                  string
}

// TrainRedEjection is EjectOnTrainRed's outcome. Settled=false settled
// nothing and Refusal names the failed check.
type TrainRedEjection struct {
	Settled bool
	Refusal string
	Settle  SettleResult
}

// EjectOnTrainRed is ADR-150 D6's train-red ejection (#5648 R3), under the
// base lock: the failed candidate must be current (fenceCandidate, from-state
// failed), its entry active at EntryEpoch, the candidate its entry's derived
// slot built on the slot ahead's live candidate, and EVERY slot ahead must
// hold a live candidate in state passed, except a LIVE position 1, which
// counts only when LiveHeadVerifiedTreeSHA is non-empty and equals that
// slot's candidate tree. Then the entry settles ejected with Reason through
// settleStep (its entry_ejected step invalidates the candidate and every one
// behind it through the hook). Any failed check writes nothing and returns
// Settled=false with the check named in Refusal: the red stays held.
func (s *PostgresStore) EjectOnTrainRed(ctx context.Context, req EjectOnTrainRedRequest) (TrainRedEjection, error) {
	if req.Reason == "" {
		return TrainRedEjection{}, fmt.Errorf("%w: a train-red ejection requires a reason", ErrInvalidRequest)
	}
	var out TrainRedEjection
	err := s.withCandidate(ctx, req.Ref, func(tx pgx.Tx, c Candidate, e Entry) error {
		if err := fenceCandidate(c, e, req.Ref, CandidateFailed); err != nil { // EjectOnTrainRed candidate currency
			out.Refusal = err.Error()
			return nil
		}
		if !e.State.Active() || e.AdmissionEpoch != req.EntryEpoch { // EjectOnTrainRed entry epoch
			out.Refusal = fmt.Sprintf("entry %s is %s at admission epoch %d, the caller observed %d", e.ID, e.State, e.AdmissionEpoch, req.EntryEpoch)
			return nil
		}
		queue, err := readSnapshotTx(ctx, tx, c.Base)
		if err != nil {
			return err
		}
		slots := deriveSlots(queue)
		idx := slices.IndexFunc(slots, func(sl TrainSlot) bool { return sl.EntryID == e.ID })
		if idx < 0 || slots[idx].LiveCandidateID != c.ID { // EjectOnTrainRed slot currency
			out.Refusal = fmt.Sprintf("candidate %s is not its entry's derived-train slot", c.ID)
			return nil
		}
		wantPred := uuid.Nil
		if idx > 0 {
			wantPred = slots[idx-1].LiveCandidateID
		}
		if c.PredecessorCandidateID != wantPred { // EjectOnTrainRed predecessor currency
			out.Refusal = fmt.Sprintf("candidate %s was built on %s, the slot ahead holds %s", c.ID, c.PredecessorCandidateID, wantPred)
			return nil
		}
		for i := range idx { // EjectOnTrainRed every-slot-ahead-passed
			why, err := slotAheadPassedTx(ctx, tx, queue, slots[i], i, req.LiveHeadVerifiedTreeSHA)
			if err != nil || why != "" {
				out.Refusal = why
				return err
			}
		}
		res, err := s.settleStep(ctx, tx, e, StateEjected, req.Reason)
		if err != nil {
			return err
		}
		out = TrainRedEjection{Settled: true, Settle: res}
		return nil
	})
	if err != nil {
		return TrainRedEjection{}, err
	}
	return out, nil
}

// slotAheadPassedTx answers "" when the slot ahead at index i counts as
// passed for D6, else why not: it holds a live candidate in state passed, or
// it is the LIVE position 1 whose candidate tree equals liveHeadTree (the
// head's depth-1 verdict passed at that tree).
func slotAheadPassedTx(ctx context.Context, tx pgx.Tx, queue []queueRow, slot TrainSlot, i int, liveHeadTree string) (string, error) {
	if slot.LiveCandidateID == uuid.Nil {
		return fmt.Sprintf("position %d holds no live candidate", i+1), nil
	}
	p, err := getCandidateTx(ctx, tx, slot.LiveCandidateID)
	if err != nil {
		return "", err
	}
	live := i == 0 && slices.ContainsFunc(queue, func(q queueRow) bool { return q.EntryID == slot.EntryID && q.Live })
	if live {
		if liveHeadTree == "" || liveHeadTree != p.CandidateTreeSHA { // LIVE position-1 tree equality
			return fmt.Sprintf("the live head's verified tree %q does not equal C1's tree %q", liveHeadTree, p.CandidateTreeSHA), nil
		}
		return "", nil
	}
	if p.State != CandidatePassed { // slot-ahead passed-state check
		return fmt.Sprintf("position %d's candidate %s is %s, not passed", i+1, p.ID, p.State), nil
	}
	return "", nil
}

// CandidateLiveUnderBaseLock reports whether the candidate is live (building,
// verifying, passed or failed) on base, read in a transaction holding the
// SAME per-base advisory lock every invalidating transaction holds until its
// COMMIT, so it waits out an in-flight invalidation and never reads its
// pre-commit row (#5648 K2). A candidate absent on base is not live.
func (s *PostgresStore) CandidateLiveUnderBaseLock(ctx context.Context, base Base, candidateID uuid.UUID) (bool, error) {
	if err := base.validate(); err != nil {
		return false, err
	}
	var live bool
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lockTx(ctx, tx, lockKey(base.AccountID, base.Repo, base.BaseRef)); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1`+candidateFrom+`
WHERE c.id = $4 AND t.repo = $1 AND t.base_ref = $2 AND t.account_id IS NOT DISTINCT FROM $3
  AND c.account_id IS NOT DISTINCT FROM $3 AND c.state IN `+liveCandidateStatesSQL+`)`,
			base.Repo, base.BaseRef, acctArg(base.AccountID), candidateID).Scan(&live)
	})
	if err != nil {
		return false, fmt.Errorf("mergequeue: read candidate liveness under the base lock: %w", err)
	}
	return live, nil
}
