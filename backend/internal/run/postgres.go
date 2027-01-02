package run

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	auditdb "github.com/kuhlman-labs/fishhawk/backend/internal/audit/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pglock"
	rundb "github.com/kuhlman-labs/fishhawk/backend/internal/run/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/stagepin"
)

// RetryChildOnceIndex is the name of the partial unique index (migration 0076,
// E45.22 / #2043) enforcing at most one CI-failure retry child per
// (parent run, retry attempt): CREATE UNIQUE INDEX ... ON runs (parent_run_id,
// retry_attempt) WHERE parent_run_id IS NOT NULL AND retry_attempt > 0. The
// retry paths scope their benign concurrent-race catch to a collision on THIS
// index specifically (see IsRetryChildDuplicate), so an unrelated 23505 —
// notably the (repo, idempotency_key) uniqueness the same INSERT can trip —
// stays a hard error.
//
// CALLER CONTRACT the index cannot enforce: both racing deliveries MUST derive
// retry_attempt as parent.RetryAttempt + 1 from the PARENT row. A value derived
// from the latest existing CHILD makes the two inserts disagree, the index
// never fires, and two children land while a concurrency test still sees one
// row per attempt value.
const RetryChildOnceIndex = "runs_retry_child_once_idx"

// ErrRetryChildDuplicate is a sentinel a fake Repository can return from
// CreateRun to simulate LOSING the concurrent CI-failure-retry race (the
// deterministic race-loser of the RetryChildOnceIndex collision).
// IsRetryChildDuplicate recognizes it alongside a real driver-surfaced
// unique_violation on that index, so a retry path's benign "someone else won"
// branch can be exercised without importing pgconn or standing up real
// Postgres.
var ErrRetryChildDuplicate = errors.New("run: duplicate ci-failure retry child")

// IsRetryChildDuplicate reports whether err is the SPECIFIC benign
// retry-race collision: a unique_violation on the RetryChildOnceIndex partial
// unique index, or the ErrRetryChildDuplicate sentinel (for fakes). It
// deliberately does NOT match a 23505 on any OTHER constraint the run INSERT
// can trip — swallowing those would treat an unrelated integrity failure as a
// won race and silently drop a retry that never happened.
func IsRetryChildDuplicate(err error) bool {
	return errors.Is(err, ErrRetryChildDuplicate) ||
		audit.IsDuplicateOnConstraint(err, RetryChildOnceIndex)
}

// pgxQueries is the minimum surface used by both *pgxpool.Pool and
// pgx.Tx, satisfied by both via their respective Begin/Acquire APIs.
// Keeping the adapter agnostic here lets the same query code run
// inside or outside a transaction.
type pgxQueries interface {
	rundb.DBTX
}

// postgresRepo is the production Repository implementation. State
// transitions are wrapped in a SERIALIZABLE-eligible transaction
// with SELECT … FOR UPDATE to prevent two concurrent transitions
// from observing the same prior state.
type postgresRepo struct {
	pool *pgxpool.Pool

	// locks is the pool-wide pglock holder budget WithConsolidatedPROpenLock
	// and WithDivergenceAnswerLock share with every other pglock helper on
	// the pool (#4591).
	locks *pglock.Budget

	// stageTerminalObserver / runTerminalObserver are the post-commit
	// terminal hooks (#4127); nil when none is installed.
	stageTerminalObserver atomic.Pointer[StageTerminalObserver]
	runTerminalObserver   atomic.Pointer[TerminalRunObserver]

	// addedRunTerminalObservers are the observers AddRunTerminalObserver
	// appended (#5935), fired after runTerminalObserver. Copy-on-write: an
	// add stores a fresh slice, so notifyRunTerminal reads it lock-free.
	addedRunTerminalObservers atomic.Pointer[[]TerminalRunObserver]
	addRunTerminalMu          sync.Mutex
}

// Compile-time assertions that the concrete postgres repo carries the
// terminal-observer capabilities (#4127), so fishhawkd's wiring cannot
// silently degrade to "no amendment ever lapses".
var (
	_ StageTerminalObservable = (*postgresRepo)(nil)
	_ TerminalRunObservable   = (*postgresRepo)(nil)
)

// Compile-time assertion that the added run-terminal observers (#5935) are
// reachable on the concrete repo captainrequest.InstallRetirementHooks probes.
var _ TerminalRunObserverAdder = (*postgresRepo)(nil)

// SetStageTerminalObserver installs the StageTerminalObserver; nil clears it.
func (r *postgresRepo) SetStageTerminalObserver(obs StageTerminalObserver) {
	if obs == nil {
		r.stageTerminalObserver.Store(nil)
		return
	}
	r.stageTerminalObserver.Store(&obs)
}

// SetRunTerminalObserver installs the TerminalRunObserver; nil clears it.
func (r *postgresRepo) SetRunTerminalObserver(obs TerminalRunObserver) {
	if obs == nil {
		r.runTerminalObserver.Store(nil)
		return
	}
	r.runTerminalObserver.Store(&obs)
}

// AddRunTerminalObserver appends obs to the added run-terminal observers
// (#5935). A nil obs is ignored. It never touches the Set slot.
func (r *postgresRepo) AddRunTerminalObserver(obs TerminalRunObserver) {
	if obs == nil {
		return
	}
	r.addRunTerminalMu.Lock()
	defer r.addRunTerminalMu.Unlock()
	var next []TerminalRunObserver
	if cur := r.addedRunTerminalObservers.Load(); cur != nil {
		next = append(next, *cur...)
	}
	next = append(next, obs)
	r.addedRunTerminalObservers.Store(&next)
}

// notifyStageTerminal fires the installed StageTerminalObserver for a
// committed stage in a terminal state. Call it only AFTER the transaction
// committed.
func (r *postgresRepo) notifyStageTerminal(ctx context.Context, s *Stage) {
	if s == nil || !s.State.IsTerminal() {
		return
	}
	if obs := r.stageTerminalObserver.Load(); obs != nil {
		(*obs)(ctx, s)
	}
}

// notifyRunTerminal is the run-level sibling of notifyStageTerminal.
func (r *postgresRepo) notifyRunTerminal(ctx context.Context, run *Run) {
	if run == nil || !run.State.IsTerminal() {
		return
	}
	if obs := r.runTerminalObserver.Load(); obs != nil {
		(*obs)(ctx, run)
	}
	if added := r.addedRunTerminalObservers.Load(); added != nil {
		for _, obs := range *added {
			obs(ctx, run)
		}
	}
}

// NewPostgresRepository wraps a pgxpool.Pool to satisfy Repository.
// Caller retains ownership of the pool and is responsible for Close.
func NewPostgresRepository(pool *pgxpool.Pool) Repository {
	return &postgresRepo{pool: pool, locks: pglock.BudgetFor(pool)}
}

// --- Run methods ---

// BeginRunCreation lets a caller save a run and its dependent rows together.
// The caller owns tenant setup, commit and rollback.
func (r *postgresRepo) BeginRunCreation(ctx context.Context) (pgx.Tx, error) {
	return r.pool.Begin(ctx)
}

func (r *postgresRepo) CreateRun(ctx context.Context, p CreateRunParams) (*Run, error) {
	return createRun(ctx, rundb.New(r.pool), p)
}

// CreateRunTx runs CreateRun on the caller's transaction.
// The caller owns postgres.SetTenant before use, commit and rollback.
func CreateRunTx(ctx context.Context, tx pgx.Tx, p CreateRunParams) (*Run, error) {
	if err := requireRunTx(tx, "create run"); err != nil {
		return nil, err
	}
	return createRun(ctx, rundb.New(tx), p)
}

func createRun(ctx context.Context, q *rundb.Queries, p CreateRunParams) (*Run, error) {
	var snapshotBytes []byte
	if p.RequiredChecksSnapshot != nil {
		b, err := json.Marshal(p.RequiredChecksSnapshot)
		if err != nil {
			return nil, fmt.Errorf("marshal required_checks_snapshot: %w", err)
		}
		snapshotBytes = b
	}
	var issueContextBytes []byte
	if p.IssueContext != nil {
		b, err := json.Marshal(p.IssueContext)
		if err != nil {
			return nil, fmt.Errorf("marshal issue_context: %w", err)
		}
		issueContextBytes = b
	}

	// The migration's column-level DEFAULT 1 only applies when the
	// column is omitted from INSERT — since sqlc lists it in every
	// generated INSERT, a zero in CreateRunParams would persist as 0
	// and trip the SPA's "Retry 0/0" rendering. Promote 0 → 1 here so
	// callers that don't set the field still get the sane default.
	maxRetries := p.MaxRetriesSnapshot
	if maxRetries <= 0 {
		maxRetries = 1
	}
	// runner_kind: empty input → migration default `github_actions`.
	// Same pattern as max_retries: sqlc emits the column on every
	// INSERT, so we substitute the default at the repo layer
	// instead of relying on the column default (which only fires
	// when the INSERT omits the column).
	runnerKind := p.RunnerKind
	if runnerKind == "" {
		runnerKind = RunnerKindGitHubActions
	}
	row, err := q.CreateRun(ctx, rundb.CreateRunParams{
		ID:                     uuid.New(),
		Repo:                   p.Repo,
		WorkflowID:             p.WorkflowID,
		WorkflowSha:            p.WorkflowSHA,
		TriggerSource:          string(p.TriggerSource),
		TriggerRef:             p.TriggerRef,
		State:                  string(StatePending),
		InstallationID:         p.InstallationID,
		InstallationRef:        p.InstallationRef,
		IdempotencyKey:         p.IdempotencyKey,
		ParentRunID:            p.ParentRunID,
		RequiredChecksSnapshot: snapshotBytes,
		WorkflowSpec:           p.WorkflowSpec,
		RetryAttempt:           int32(p.RetryAttempt),
		MaxRetriesSnapshot:     int32(maxRetries),
		RunnerKind:             runnerKind,
		IssueContext:           issueContextBytes,
		DecomposedFrom:         p.DecomposedFrom,
		Drive:                  p.Drive,
		SliceIndex:             intPtrToInt32Ptr(p.SliceIndex),
		UpstreamRunID:          p.UpstreamRunID,
		WorkingDir:             p.WorkingDir,
		// Passed VERBATIM — deliberately NOT the max_retries / runner_kind
		// zero-value promotion above. nil must persist as SQL NULL ("no
		// persisted determination"); promoting it to false would assert
		// non-grooming for a row nothing decided (migration 0082, #2806).
		RequiresCharter: p.RequiresCharter,
		// Passed VERBATIM: nil persists as SQL NULL ("no commit recorded at
		// admission", migration 0091 / #3746) and is never substituted with a
		// ref. A malformed value is NOT normalized here — the
		// runs_document_base_commit_check constraint refuses it, so a branch
		// name or an uppercase SHA fails the insert instead of persisting a
		// mutable read point.
		DocumentBaseCommit: p.DocumentBaseCommit,
		// The ADR-104 Q3 starter-stamped mark (migration 0116, #4526).
		AutoDispatch: p.AutoDispatch,
	})
	if err != nil {
		return nil, fmt.Errorf("create run: %w", err)
	}
	return rowToRun(row), nil
}

func (r *postgresRepo) GetRunByIdempotencyKey(ctx context.Context, repo, key string) (*Run, error) {
	return getRunByIdempotencyKey(ctx, rundb.New(r.pool), repo, key)
}

// GetRunByIdempotencyKeyTx runs GetRunByIdempotencyKey on the caller's transaction.
// The caller owns postgres.SetTenant before use, commit and rollback.
func GetRunByIdempotencyKeyTx(ctx context.Context, tx pgx.Tx, repo, key string) (*Run, error) {
	if err := requireRunTx(tx, "get run by idempotency_key"); err != nil {
		return nil, err
	}
	return getRunByIdempotencyKey(ctx, rundb.New(tx), repo, key)
}

func getRunByIdempotencyKey(ctx context.Context, q *rundb.Queries, repo, key string) (*Run, error) {
	row, err := q.GetRunByIdempotencyKey(ctx, rundb.GetRunByIdempotencyKeyParams{
		Repo:           repo,
		IdempotencyKey: &key,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get run by idempotency_key: %w", err)
	}
	return rowToRun(row), nil
}

func (r *postgresRepo) GetRun(ctx context.Context, id uuid.UUID) (*Run, error) {
	return getRun(ctx, rundb.New(r.pool), id)
}

// WorkflowIDsForRuns resolves the distinct runs referenced by a calibration
// scan. Missing runs are absent from the result.
func (r *postgresRepo) WorkflowIDsForRuns(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]string, error) {
	rows, err := rundb.New(r.pool).ListRunWorkflowIDs(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("list run workflow IDs: %w", err)
	}
	workflows := make(map[uuid.UUID]string, len(rows))
	for _, row := range rows {
		workflows[row.ID] = row.WorkflowID
	}
	return workflows, nil
}

// GetRunTx runs GetRun on the caller's transaction.
// The caller owns postgres.SetTenant before use, commit and rollback.
func GetRunTx(ctx context.Context, tx pgx.Tx, id uuid.UUID) (*Run, error) {
	if err := requireRunTx(tx, "get run"); err != nil {
		return nil, err
	}
	return getRun(ctx, rundb.New(tx), id)
}

func getRun(ctx context.Context, q *rundb.Queries, id uuid.UUID) (*Run, error) {
	row, err := q.GetRun(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get run: %w", err)
	}
	return rowToRun(row), nil
}

// GetRunAccountID satisfies the REQUIRED AccountGetter portion of Repository
// (ADR-057 / E44.5, promoted from an optional capability by E44.11 / #2074):
// just the run's account_id, "" for an untenanted NULL row, ErrNotFound for a
// missing run.
func (r *postgresRepo) GetRunAccountID(ctx context.Context, id uuid.UUID) (string, error) {
	q := rundb.New(r.pool)
	acct, err := q.GetRunAccountID(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("get run account_id: %w", err)
	}
	if acct == nil {
		return "", nil
	}
	return acct.String(), nil
}

func (r *postgresRepo) ListRuns(ctx context.Context, f ListRunsFilter) ([]*Run, error) {
	return listRuns(ctx, rundb.New(r.pool), f)
}

func requireRunTx(tx pgx.Tx, op string) error {
	if tx == nil {
		return fmt.Errorf("%s: a transaction is required", op)
	}
	return nil
}

// ListRunsTx is ListRuns on the caller's open transaction: the same query,
// filter validation and ordering, read at the statement's snapshot with the
// transaction's settings (app.account_id, row_security) in force. The
// all-stop watch verbs page their notice audience with it under the record
// lock (#6185). A pool read (ListRuns) carries no app.account_id.
// The caller owns postgres.SetTenant before use, commit and rollback.
func ListRunsTx(ctx context.Context, tx pgx.Tx, f ListRunsFilter) ([]*Run, error) {
	if err := requireRunTx(tx, "list runs"); err != nil {
		return nil, err
	}
	return listRuns(ctx, rundb.New(tx), f)
}

// listRuns is the one ListRuns body shared by the pool and transaction
// reads, so both validate Limit/Offset and apply NonTerminal in SQL before
// LIMIT/OFFSET (#5225) identically.
func listRuns(ctx context.Context, q *rundb.Queries, f ListRunsFilter) ([]*Run, error) {
	if f.Limit <= 0 {
		return nil, fmt.Errorf("list runs: limit must be > 0")
	}
	if f.Offset < 0 {
		return nil, fmt.Errorf("list runs: offset must be >= 0")
	}
	params := rundb.ListRunsParams{
		Repo:           f.Repo,
		WorkflowID:     f.WorkflowID,
		State:          f.State,
		PullRequestUrl: f.PullRequestURL,
		TriggerRef:     f.TriggerRef,
		RunnerKind:     f.RunnerKind,
		DecomposedFrom: f.DecomposedFrom,
		ParentRunID:    f.ParentRunID,
		AccountID:      accountIDArg(f.AccountID),
		NonTerminal:    f.NonTerminal,
		Lim:            int32(f.Limit),
		Off:            int32(f.Offset),
	}
	var rows []rundb.Run
	var err error
	if f.OldestFirst {
		// The conversion compiles only while the two queries take the same
		// filter arms.
		rows, err = q.ListRunsOldestFirst(ctx, rundb.ListRunsOldestFirstParams(params))
	} else {
		rows, err = q.ListRuns(ctx, params)
	}
	if err != nil {
		return nil, fmt.Errorf("list runs: %w", err)
	}
	out := make([]*Run, 0, len(rows))
	for _, row := range rows {
		out = append(out, rowToRun(row))
	}
	return out, nil
}

// nonTerminalRunIDsSQL is the all-stop watch audience's decision-point
// statement: every non-terminal run of repo, in one statement and one
// snapshot, with NO LIMIT. $2 NULL spans every account; a set $2 keeps that
// account's runs plus the untenanted (NULL-account) runs, exactly the runs a
// stop in that partition binds (allstop.Binds). The state literal set
// mirrors the sqlc non_terminal clause of ListRuns and State.IsTerminal,
// pinned by TestNonTerminalLiteralTracksIsTerminal.
const nonTerminalRunIDsSQL = `SELECT id FROM runs WHERE repo = $1 AND ($2::uuid IS NULL OR account_id = $2 OR account_id IS NULL) AND state NOT IN ('succeeded', 'failed', 'cancelled') ORDER BY created_at DESC, id DESC`

// ListNonTerminalRunIDsTx returns the ids of every non-terminal run of repo
// visible in scope, on the caller's open transaction, in ONE statement with
// no limit (created_at DESC, id DESC). accountID "" spans every account; a
// non-empty accountID must be a UUID and keeps that account's runs plus the
// untenanted ones. A malformed accountID or an empty repo is refused rather
// than widened to every account. Rows the transaction's row-level security
// hides are not returned (or the read raises, under row_security = off).
func ListNonTerminalRunIDsTx(ctx context.Context, tx pgx.Tx, repo, accountID string) ([]uuid.UUID, error) {
	if tx == nil {
		return nil, fmt.Errorf("list non-terminal run ids: a transaction is required")
	}
	if repo == "" {
		return nil, fmt.Errorf("list non-terminal run ids: repo is required")
	}
	var acct *uuid.UUID
	if accountID != "" {
		id, err := uuid.Parse(accountID)
		if err != nil {
			return nil, fmt.Errorf("list non-terminal run ids: account id %q is not a UUID: %w", accountID, err)
		}
		acct = &id
	}
	rows, err := tx.Query(ctx, nonTerminalRunIDsSQL, repo, acct)
	if err != nil {
		return nil, fmt.Errorf("list non-terminal run ids: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return nil, fmt.Errorf("list non-terminal run ids: %w", err)
	}
	return ids, nil
}

func (r *postgresRepo) TransitionRun(ctx context.Context, id uuid.UUID, to State) (*Run, error) {
	var result *Run
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		q := rundb.New(tx)
		current, err := q.LockRunForUpdate(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("lock run: %w", err)
		}
		from := State(current.State)
		if from == to {
			result = rowToRun(current)
			return nil
		}
		if !ValidRunTransition(from, to) {
			return InvalidTransitionError{Kind: "run", From: string(from), To: string(to)}
		}
		updated, err := q.UpdateRunState(ctx, rundb.UpdateRunStateParams{
			ID:    id,
			State: string(to),
		})
		if err != nil {
			return fmt.Errorf("update run state: %w", err)
		}
		result = rowToRun(updated)
		return nil
	})
	if err != nil {
		return nil, err
	}
	r.notifyRunTerminal(ctx, result)
	return result, nil
}

// RetryRun is the explicit run-level reopen out of a terminal state
// (#698). Gated by ValidRunRetryTransition (today only failed →
// running), it reuses the plain UpdateRunState query: a run row
// carries no failure metadata to clear (FailureCategory/FailureReason
// live only on stages), so no dedicated clearing query — and thus no
// sqlc regeneration — is required. Same FOR UPDATE locking as
// TransitionRun so a concurrent transition can't race the reopen.
func (r *postgresRepo) RetryRun(ctx context.Context, id uuid.UUID, to State) (*Run, error) {
	var result *Run
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		q := rundb.New(tx)
		current, err := q.LockRunForUpdate(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("lock run: %w", err)
		}
		result, err = retryLockedRun(ctx, q, current.ID, State(current.State), to)
		return err
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// retryLockedRun requires the row lock and state read on q's transaction.
func retryLockedRun(ctx context.Context, q *rundb.Queries, id uuid.UUID, from, to State) (*Run, error) {
	if !ValidRunRetryTransition(from, to) {
		return nil, InvalidTransitionError{Kind: "run", From: string(from), To: string(to)}
	}
	updated, err := q.UpdateRunState(ctx, rundb.UpdateRunStateParams{
		ID:    id,
		State: string(to),
	})
	if err != nil {
		return nil, fmt.Errorf("update run state: %w", err)
	}

	return rowToRun(updated), nil
}

// ResolveRunnerKind reconciles a runner self-report (carried in the SIGNED
// trace-bundle manifest, #1346 / ADR-045) against the run's persisted
// runner_kind, under a FOR UPDATE row lock so two concurrent uploads can't
// race the lock decision. The contract (see RunnerKindResolution):
//
//   - observed empty or not a ValidRunnerKind → no-op zero result (an
//     unrecognized report never persists; the create-time hint stands).
//   - run not yet resolved → LOCK it: UpdateRunnerKind(observed),
//     runner_kind_resolved=true. Changed iff observed != prior hint.
//   - already resolved, observed == locked → no-op (re-affirmation; a
//     second stage's bundle reports the same channel).
//   - already resolved, observed != locked → MISMATCH: leave the row
//     UNCHANGED (warn, never silently flip) and report Mismatch so the
//     caller emits the runner_kind_mismatch guardrail audit.
//
// Not part of the run.Repository interface: the trace handler consumes it
// through an optional capability assertion (best-effort, like AddRunCost /
// ParkScopeCompletenessAndAppend), so the many hand-rolled test fakes that
// don't reconcile runner_kind need no stub.
func (r *postgresRepo) ResolveRunnerKind(ctx context.Context, runID uuid.UUID, observed string) (RunnerKindResolution, error) {
	if observed == "" {
		return RunnerKindResolution{}, nil
	}
	if _, ok := ValidRunnerKinds[observed]; !ok {
		return RunnerKindResolution{}, nil
	}
	var result RunnerKindResolution
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		q := rundb.New(tx)
		current, err := q.LockRunForUpdate(ctx, runID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("lock run: %w", err)
		}
		prior := current.RunnerKind
		if current.RunnerKindResolved {
			if prior == observed {
				// Re-affirmation: already locked to the same channel.
				result = RunnerKindResolution{Locked: prior, Observed: observed, Prior: prior}
				return nil
			}
			// Disagreement with the locked kind: do NOT mutate.
			result = RunnerKindResolution{Mismatch: true, Locked: prior, Observed: observed, Prior: prior}
			return nil
		}
		// First report: lock runner_kind to the observed channel.
		updated, err := q.UpdateRunnerKind(ctx, rundb.UpdateRunnerKindParams{
			ID:         runID,
			RunnerKind: observed,
		})
		if err != nil {
			return fmt.Errorf("update runner_kind: %w", err)
		}
		result = RunnerKindResolution{
			Locked:   updated.RunnerKind,
			Changed:  prior != observed,
			Observed: observed,
			Prior:    prior,
		}
		return nil
	})
	if err != nil {
		return RunnerKindResolution{}, err
	}
	return result, nil
}

// --- Stage methods ---

func (r *postgresRepo) SetRunPullRequestURL(ctx context.Context, id uuid.UUID, url string) (*Run, error) {
	if url == "" {
		return nil, fmt.Errorf("set run pull_request_url: url required")
	}
	q := rundb.New(r.pool)
	row, err := q.SetRunPullRequestURL(ctx, rundb.SetRunPullRequestURLParams{
		ID:             id,
		PullRequestUrl: &url,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("set run pull_request_url: %w", err)
	}
	return rowToRun(row), nil
}

// AddRunCost accumulates the estimated per-run cost rollup (#649) and
// pins the resolved model id. deltaUSD is added to the running total;
// resolvedModel is last-write-wins, skipped when empty so a model-less
// bundle doesn't clobber a prior pin. Returns ErrNotFound when the run
// doesn't exist.
//
// Not part of the run.Repository interface: the trace handler consumes
// it through an optional capability assertion (best-effort, like the
// rest of that handler), so test fakes that don't roll cost need no
// stub.
func (r *postgresRepo) AddRunCost(ctx context.Context, id uuid.UUID, deltaUSD float64, resolvedModel string) (*Run, error) {
	q := rundb.New(r.pool)
	row, err := q.AddRunCost(ctx, rundb.AddRunCostParams{
		ID:            id,
		DeltaUsd:      deltaUSD,
		ResolvedModel: resolvedModel,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("add run cost: %w", err)
	}
	return rowToRun(row), nil
}

// SetRunPredictedRuntimeMinutes stamps the approved plan's
// predicted_runtime_minutes onto the run row (E48.62 / #2489). The MCP
// surface derives its advertised stage-wait poll cadence from it, so caching
// the prediction as a plain column spares every status read an artifact
// fetch.
//
// Like AddRunCost above, deliberately NOT part of the run.Repository
// interface: the approval handler consumes it through an optional capability
// assertion (runPredictionRecorder in internal/server/approvals.go), so the
// two dozen test fakes that neither stamp nor read a prediction need no stub.
//
// NOT check-then-write, and deliberately not a conditional UPDATE. The value
// is derived solely from the IMMUTABLE approved plan artifact, so a
// re-approval writes the same bytes: there is no observed-then-written state
// to race and a concurrent second caller cannot lose an update that differed.
// A reviewer can check that property against the artifact's immutability
// rather than re-deriving it from the UPDATE's isolation level.
func (r *postgresRepo) SetRunPredictedRuntimeMinutes(ctx context.Context, id uuid.UUID, minutes int) (*Run, error) {
	q := rundb.New(r.pool)
	row, err := q.SetRunPredictedRuntimeMinutes(ctx, rundb.SetRunPredictedRuntimeMinutesParams{
		ID:                      id,
		PredictedRuntimeMinutes: int32(minutes), //nolint:gosec // plan-validated minute count; never near int32 range
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("set run predicted runtime minutes: %w", err)
	}
	return rowToRun(row), nil
}

// DeletePendingAcceptanceStage physically removes the stage row identified by
// id when — and only when — it is a PENDING acceptance stage (E72.1 / #3325).
// The plan gate's acceptance-omission hook calls it after the approved plan
// declares verification.acceptance_surface: none, so the run is genuinely
// minted without an acceptance stage instead of carrying one that would only
// ever short-circuit. Returns true when a row was deleted and false when the
// predicates matched nothing (already gone, not pending, or not an acceptance
// stage) — the predicates are the refusal, so there is no prior read to race.
//
// audit_entries.stage_id and approvals.stage_id are ON DELETE RESTRICT: a row
// referencing the stage makes the DELETE fail and the error is returned
// wrapped, never swallowed, so the caller can fail open with the stage intact.
//
// Like SetRunPredictedRuntimeMinutes above, deliberately NOT part of the
// run.Repository interface: the server consumes it through an optional
// capability assertion (acceptanceStageOmitter in
// internal/server/acceptance_omission.go), so the many test fakes that never
// omit a stage need no stub.
func (r *postgresRepo) DeletePendingAcceptanceStage(ctx context.Context, id uuid.UUID) (bool, error) {
	q := rundb.New(r.pool)
	rows, err := q.DeletePendingAcceptanceStage(ctx, id)
	if err != nil {
		return false, fmt.Errorf("delete pending acceptance stage: %w", err)
	}
	return rows > 0, nil
}

// SumWorkflowCostInRange sums runs.cost_usd_total across every run of
// one workflow in a repo whose created_at falls in the half-open
// calendar period [from, to) (ADR-030 advisory budgets, #688). The
// trace handler calls this to total a workflow's period spend before
// evaluating it against an advisory budget ceiling. Returns 0 (not an
// error) when no runs match the window.
//
// Like AddRunCost, NOT part of the run.Repository interface: the trace
// handler consumes it through an optional capability assertion
// (best-effort), so test fakes that don't sum cost need no stub.
func (r *postgresRepo) SumWorkflowCostInRange(ctx context.Context, repo, workflowID string, from, to time.Time) (float64, error) {
	return sumWorkflowCostInRange(ctx, rundb.New(r.pool), repo, workflowID, from, to)
}

// SumWorkflowCostInRangeTx runs SumWorkflowCostInRange on the caller's transaction.
// The caller owns postgres.SetTenant before use, commit and rollback.
func SumWorkflowCostInRangeTx(ctx context.Context, tx pgx.Tx, repo, workflowID string, from, to time.Time) (float64, error) {
	if err := requireRunTx(tx, "sum workflow cost in range"); err != nil {
		return 0, err
	}
	return sumWorkflowCostInRange(ctx, rundb.New(tx), repo, workflowID, from, to)
}

func sumWorkflowCostInRange(ctx context.Context, q *rundb.Queries, repo, workflowID string, from, to time.Time) (float64, error) {
	total, err := q.SumWorkflowCostInRange(ctx, rundb.SumWorkflowCostInRangeParams{
		Repo:        repo,
		WorkflowID:  workflowID,
		CreatedAt:   pgtype.Timestamptz{Time: from, Valid: true},
		CreatedAt_2: pgtype.Timestamptz{Time: to, Valid: true},
	})
	if err != nil {
		return 0, fmt.Errorf("sum workflow cost in range: %w", err)
	}
	return total, nil
}

func (r *postgresRepo) CreateStage(ctx context.Context, p CreateStageParams) (*Stage, error) {
	return createStage(ctx, rundb.New(r.pool), p)
}

// CreateStageTx runs CreateStage on the caller's transaction.
// The caller owns postgres.SetTenant before use, commit and rollback.
func CreateStageTx(ctx context.Context, tx pgx.Tx, p CreateStageParams) (*Stage, error) {
	if err := requireRunTx(tx, "create stage"); err != nil {
		return nil, err
	}
	return createStage(ctx, rundb.New(tx), p)
}

func createStage(ctx context.Context, q *rundb.Queries, p CreateStageParams) (*Stage, error) {
	var gateType *string
	var approversBytes []byte
	if p.Gate != nil {
		k := string(p.Gate.Kind)
		gateType = &k
		if p.Gate.Approvers != nil {
			b, err := json.Marshal(p.Gate.Approvers)
			if err != nil {
				return nil, fmt.Errorf("marshal gate approvers: %w", err)
			}
			approversBytes = b
		}
	}

	row, err := q.CreateStage(ctx, rundb.CreateStageParams{
		ID:               uuid.New(),
		RunID:            p.RunID,
		Sequence:         int32(p.Sequence),
		StageType:        string(p.Type),
		ExecutorKind:     string(p.ExecutorKind),
		ExecutorRef:      p.ExecutorRef,
		State:            string(StageStatePending),
		GateSla:          p.GateSLA,
		RequiresApproval: p.RequiresApproval,
		GateType:         gateType,
		GateApprovers:    approversBytes,
	})
	if err != nil {
		return nil, fmt.Errorf("create stage: %w", err)
	}
	return rowToStage(row), nil
}

func (r *postgresRepo) GetStage(ctx context.Context, id uuid.UUID) (*Stage, error) {
	return getStage(ctx, rundb.New(r.pool), id)
}

// GetStageTx runs GetStage on the caller's transaction.
// The caller owns postgres.SetTenant before use, commit and rollback.
func GetStageTx(ctx context.Context, tx pgx.Tx, id uuid.UUID) (*Stage, error) {
	if err := requireRunTx(tx, "get stage"); err != nil {
		return nil, err
	}
	return getStage(ctx, rundb.New(tx), id)
}

func getStage(ctx context.Context, q *rundb.Queries, id uuid.UUID) (*Stage, error) {
	row, err := q.GetStage(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get stage: %w", err)
	}
	return rowToStage(row), nil
}

func (r *postgresRepo) ListStagesForRun(ctx context.Context, runID uuid.UUID) ([]*Stage, error) {
	return listStagesForRun(ctx, rundb.New(r.pool), runID)
}

// ListStagesForRunTx runs ListStagesForRun on the caller's transaction.
// The caller owns postgres.SetTenant before use, commit and rollback.
func ListStagesForRunTx(ctx context.Context, tx pgx.Tx, runID uuid.UUID) ([]*Stage, error) {
	if err := requireRunTx(tx, "list stages"); err != nil {
		return nil, err
	}
	return listStagesForRun(ctx, rundb.New(tx), runID)
}

func listStagesForRun(ctx context.Context, q *rundb.Queries, runID uuid.UUID) ([]*Stage, error) {
	rows, err := q.ListStagesForRun(ctx, runID)
	if err != nil {
		return nil, fmt.Errorf("list stages: %w", err)
	}
	out := make([]*Stage, 0, len(rows))
	for _, row := range rows {
		out = append(out, rowToStage(row))
	}
	return out, nil
}

func (r *postgresRepo) ListStagesAwaitingApproval(ctx context.Context) ([]*Stage, error) {
	q := rundb.New(r.pool)
	rows, err := q.ListStagesAwaitingApproval(ctx)
	if err != nil {
		return nil, fmt.Errorf("list stages awaiting approval: %w", err)
	}
	out := make([]*Stage, 0, len(rows))
	for _, row := range rows {
		out = append(out, rowToStage(row))
	}
	return out, nil
}

func (r *postgresRepo) ListReviewStagesAwaitingApproval(ctx context.Context) ([]*Stage, error) {
	q := rundb.New(r.pool)
	rows, err := q.ListReviewStagesAwaitingApproval(ctx)
	if err != nil {
		return nil, fmt.Errorf("list review stages awaiting approval: %w", err)
	}
	out := make([]*Stage, 0, len(rows))
	for _, row := range rows {
		out = append(out, rowToStage(row))
	}
	return out, nil
}

func (r *postgresRepo) ListStagesDispatched(ctx context.Context) ([]*Stage, error) {
	q := rundb.New(r.pool)
	rows, err := q.ListStagesDispatched(ctx)
	if err != nil {
		return nil, fmt.Errorf("list stages dispatched: %w", err)
	}
	out := make([]*Stage, 0, len(rows))
	for _, row := range rows {
		out = append(out, rowToStage(row))
	}
	return out, nil
}

func (r *postgresRepo) ListDeployStagesAwaitingDeployment(ctx context.Context) ([]*Stage, error) {
	q := rundb.New(r.pool)
	rows, err := q.ListDeployStagesAwaitingDeployment(ctx)
	if err != nil {
		return nil, fmt.Errorf("list deploy stages awaiting deployment: %w", err)
	}
	out := make([]*Stage, 0, len(rows))
	for _, row := range rows {
		out = append(out, rowToStage(row))
	}
	return out, nil
}

func (r *postgresRepo) ListDeployStagesRollbackPending(ctx context.Context) ([]*Stage, error) {
	q := rundb.New(r.pool)
	rows, err := q.ListDeployStagesRollbackPending(ctx)
	if err != nil {
		return nil, fmt.Errorf("list deploy stages rollback pending: %w", err)
	}
	out := make([]*Stage, 0, len(rows))
	for _, row := range rows {
		out = append(out, rowToStage(row))
	}
	return out, nil
}

func (r *postgresRepo) ListStagesAwaitingChildren(ctx context.Context) ([]*Stage, error) {
	q := rundb.New(r.pool)
	rows, err := q.ListStagesAwaitingChildren(ctx)
	if err != nil {
		return nil, fmt.Errorf("list stages awaiting children: %w", err)
	}
	out := make([]*Stage, 0, len(rows))
	for _, row := range rows {
		out = append(out, rowToStage(row))
	}
	return out, nil
}

func (r *postgresRepo) TransitionStage(ctx context.Context, id uuid.UUID, to StageState, completion *StageCompletion) (*Stage, error) {
	return r.transitionStage(ctx, id, to, completion, nil, "")
}

// Compile-time assertion that the concrete postgres repo carries the
// StageCASTransitioner capability (#2672, in the #2518 shape). Removing or
// renaming TransitionStageFrom now fails the BUILD rather than degrading a
// caller at runtime: the reap path (backend/internal/server/reap_failure.go)
// hard-REQUIRES this capability and REFUSES a repo that lacks it instead of
// falling back to run.FailStage — a fallback that could destroy a live park.
var _ StageCASTransitioner = (*postgresRepo)(nil)

// TransitionStageFrom is the compare-and-swap sibling of TransitionStage
// (StageCASTransitioner): it applies the move ONLY when the stage's
// row-locked current state still equals `from`. Because the comparison
// happens inside the same transaction that holds the LockStageForUpdate
// row lock, the check-and-transition is atomic — a concurrent writer that
// flipped the stage after the caller's load cannot slip a stale-premise
// transition through. A mismatch returns StageStateChangedError and
// mutates nothing. run.FailStage consumes this to refuse a fan-in park (or
// any other flip) landing mid-flight instead of destroying it.
func (r *postgresRepo) TransitionStageFrom(ctx context.Context, id uuid.UUID, from, to StageState, completion *StageCompletion) (*Stage, error) {
	return r.transitionStage(ctx, id, to, completion, &from, "")
}

// Compile-time assertion that the concrete postgres repo carries the
// StageAttemptCASTransitioner capability (#3598): removing or renaming
// TransitionStageFromAttempt fails the BUILD rather than silently steering
// the attempt-pinned reap consumer into its capability-absent refusal.
var _ StageAttemptCASTransitioner = (*postgresRepo)(nil)

// TransitionStageFromAttempt is the attempt-pinned compare-and-swap
// (StageAttemptCASTransitioner, #3598): TransitionStageFrom plus a comparison
// of the row-locked dispatched_at's StageAttemptToken against
// expectedAttempt, evaluated in the same row-locked transaction. A matching
// state with a superseded attempt returns StageAttemptChangedError and
// mutates nothing. An empty expectedAttempt degrades to TransitionStageFrom.
func (r *postgresRepo) TransitionStageFromAttempt(ctx context.Context, id uuid.UUID, from, to StageState, expectedAttempt string, completion *StageCompletion) (*Stage, error) {
	return r.transitionStage(ctx, id, to, completion, &from, expectedAttempt)
}

var _ StagePlanCASTransitioner = (*postgresRepo)(nil)

// TransitionStageFromPlan implements StagePlanCASTransitioner. The transition
// comes first because it takes the stage lock; a changed plan rolls it back.
func (r *postgresRepo) TransitionStageFromPlan(ctx context.Context, id uuid.UUID, from, to StageState, expectedAttempt string, planArtifactID uuid.UUID) (*Stage, error) {
	if err := validateStageCompletion(to, nil); err != nil {
		return nil, err
	}
	var result *Stage
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		var err error
		if result, err = transitionStageTx(ctx, tx, id, to, nil, &from, expectedAttempt); err != nil {
			return err
		}
		newest, err := artifact.NewestPlanTx(ctx, tx, id)
		if err == nil && newest != planArtifactID {
			err = StagePlanChangedError{StageID: id, Expected: planArtifactID, Newest: newest}
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	r.notifyStageTerminal(ctx, result)
	return result, nil
}

// StageEdgeGuardRow is one audit row a StageEdgeGuard's Decide reads.
type StageEdgeGuardRow struct {
	Category string
	Sequence int64
	StageID  *uuid.UUID
	Payload  []byte
}

// StageEdgeGuard is the evidence check TransitionStageFromAttemptGuarded runs
// inside the edge's transaction. Decide reads every row of Categories on the
// stage's run, after both row locks; a non-nil return refuses the edge and comes
// back unwrapped. Decide is pure: it does no I/O and takes no lock.
//
// LegacyIdentity is how an unstamped stage takes the edge: an empty expected
// attempt then matches only a row whose dispatched_at is still nil, so it is that
// legacy row's exact identity and never a wildcard.
type StageEdgeGuard struct {
	Categories     []string
	Decide         func([]StageEdgeGuardRow) error
	LegacyIdentity bool
}

// ErrStageEdgeGuardInvalid refuses a guarded edge before any SQL: an empty
// expected attempt without LegacyIdentity, no categories, or a nil Decide.
var ErrStageEdgeGuardInvalid = errors.New("run: invalid stage edge guard")

// GuardedStageTransitioner is an OPTIONAL capability on the concrete postgres
// repo (ADR-140 (#5047) D8, D9): the attempt-pinned compare-and-swap with a
// StageEdgeGuard decided in the same transaction. Kept OFF the Repository
// interface for the same reason StageAttemptCASTransitioner is.
type GuardedStageTransitioner interface {
	TransitionStageFromAttemptGuarded(ctx context.Context, id uuid.UUID, from, to StageState, expectedAttempt string, completion *StageCompletion, guard StageEdgeGuard) (*Stage, error)
}

// Compile-time assertion that the concrete postgres repo carries the guarded
// edge, so production can never fall into a consumer's capability-absent refusal.
var _ GuardedStageTransitioner = (*postgresRepo)(nil)

// lockStageForGuardedEdge is the guarded edge's first lock. See its step 1.
const lockStageForGuardedEdge = `SELECT run_id, dispatched_at FROM stages WHERE id = $1 FOR NO KEY UPDATE`

// TransitionStageFromAttemptGuarded is the atomic evidence-checked edge
// (ADR-140 (#5047) D8, D9). Ordering is LOAD-BEARING and runs in ONE transaction
// at the server-default READ COMMITTED:
//
//  1. Take the stage order lock, then lock the stage row, then the run row (the
//     documented order, see lockStageOrder).
//     Every chained audit append takes the run row lock, so an append either
//     committed before this lock was granted or commits after this transaction.
//     The first stage lock is FOR NO KEY UPDATE, not LockStageForUpdate's FOR
//     UPDATE: an append holding the run lock then takes FOR KEY SHARE on this row
//     through audit_entries.stage_id's foreign key, so FOR UPDATE here would close
//     a stage -> run -> stage cycle against an ordinary verdict write (40P01).
//  2. Read each guard category on the same transaction. READ COMMITTED takes a
//     fresh snapshot per statement, so these reads see every append committed
//     before the lock was granted; a read above the lock would not.
//  3. Run Decide; its error rolls back and returns unwrapped.
//  4. Compare identity and state in transitionStageTx (its re-lock is a no-op).
//
// A reject committed after this commit stays outside the guarantee. The generic
// TransitionStageFromAttempt's empty-token contract is untouched. The terminal
// observer fires only after commit.
func (r *postgresRepo) TransitionStageFromAttemptGuarded(ctx context.Context, id uuid.UUID, from, to StageState, expectedAttempt string, completion *StageCompletion, guard StageEdgeGuard) (*Stage, error) {
	if (expectedAttempt == "" && !guard.LegacyIdentity) || len(guard.Categories) == 0 || guard.Decide == nil {
		return nil, ErrStageEdgeGuardInvalid
	}
	if err := validateStageCompletion(to, completion); err != nil {
		return nil, err
	}
	var result *Stage
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		q := rundb.New(tx)
		var current struct {
			RunID        uuid.UUID
			DispatchedAt *time.Time
		}
		if err := lockStageOrder(ctx, tx, id); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, lockStageForGuardedEdge, id).Scan(&current.RunID, &current.DispatchedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("lock stage: %w", err)
		}
		if _, err := q.LockRunForUpdate(ctx, current.RunID); err != nil {
			return fmt.Errorf("lock run: %w", err)
		}
		var guardRows []StageEdgeGuardRow
		for _, category := range guard.Categories {
			rows, err := auditdb.New(tx).ListAuditEntriesByCategory(ctx, auditdb.ListAuditEntriesByCategoryParams{RunID: &current.RunID, Category: category})
			if err != nil {
				return fmt.Errorf("read %s: %w", category, err)
			}
			for _, row := range rows {
				guardRows = append(guardRows, StageEdgeGuardRow{Category: row.Category, Sequence: row.Sequence, StageID: row.StageID, Payload: row.Payload})
			}
		}
		if err := guard.Decide(guardRows); err != nil {
			return err
		}
		if expectedAttempt == "" && StageAttemptToken(current.DispatchedAt) != "" {
			return StageAttemptChangedError{StageID: id, Expected: expectedAttempt, Actual: StageAttemptToken(current.DispatchedAt)}
		}
		result, err = transitionStageTx(ctx, tx, id, to, completion, &from, expectedAttempt)
		return err
	})
	if err != nil {
		return nil, err
	}
	r.notifyStageTerminal(ctx, result)
	return result, nil
}

// transitionStage is the shared body of TransitionStage (expectedFrom
// nil — byte-identical to the pre-refactor behavior), TransitionStageFrom
// (expectedFrom non-nil — a compare-and-swap under the row lock) and
// TransitionStageFromAttempt (expectedFrom non-nil plus a non-empty
// expectedAttempt — the CAS additionally pinned to the stage's live attempt,
// #3598). An empty expectedAttempt is inert. Every downstream step
// (same-state short-circuit, completion validation, started_at/ended_at
// stamping, override-table union) is shared, not duplicated.
func (r *postgresRepo) transitionStage(ctx context.Context, id uuid.UUID, to StageState, completion *StageCompletion, expectedFrom *StageState, expectedAttempt string) (*Stage, error) {
	if err := validateStageCompletion(to, completion); err != nil {
		return nil, err
	}
	var result *Stage
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		var err error
		result, err = transitionStageTx(ctx, tx, id, to, completion, expectedFrom, expectedAttempt)
		return err
	})
	if err != nil {
		return nil, err
	}
	r.notifyStageTerminal(ctx, result)
	return result, nil
}

// TransitionStageFromTx is the TRANSACTION-SCOPED compare-and-swap (#3964 /
// ADR-087): the same row-locked CAS as TransitionStageFrom
// (LockStageForUpdate, StageStateChangedError on drift, the
// ValidStageTransition union, started_at/ended_at stamping) run inside the
// CALLER's transaction rather than one of its own, so a caller can commit the
// stage move atomically with its own writes — or roll both back. The
// precedent is audit.AppendChainedTx. backend/internal/concurrency's Admit is
// the consumer: its slot-held mark and the dispatched CAS commit together.
//
// It carries no StageCompletion, so a move INTO failed (which requires a
// FailureCategory) is refused before any SQL runs. The row lock it takes is
// held until the caller's transaction ends.
func TransitionStageFromTx(ctx context.Context, tx pgx.Tx, id uuid.UUID, from, to StageState) (*Stage, error) {
	if err := validateStageCompletion(to, nil); err != nil {
		return nil, err
	}
	return transitionStageTx(ctx, tx, id, to, nil, &from, "")
}

// TransitionStageFromLiveRunTx is TransitionStageFromTx plus a run-liveness
// check in the SAME transaction (#4035): after the row-locked CAS succeeds it
// reads the stage's run state and returns RunTerminalError when the run is
// terminal (succeeded, failed, cancelled), so the caller's transaction rolls
// the CAS back and the stage is never admitted for a dead run. The CAS runs
// first, so drift still answers StageStateChangedError before liveness.
//
// The run read is a plain SELECT (no FOR SHARE/UPDATE): it adds no lock edge,
// so the documented order (admission mutex → group lock → stage order lock →
// stage row → run row) is unchanged. A caller that locks the stage row itself
// before this call takes LockStageOrder before that. Under READ COMMITTED each statement sees every commit made
// before it began, so a run that went terminal before this read is never
// admitted. A cancel committing after the read linearizes as a cancel of an
// already-dispatched run (the existing cancel path); FOR SHARE would only
// order that cancel after this transaction, not prevent the dispatch, so it is
// deliberately not taken. concurrency.PostgresStore.Admit is the grouped
// consumer; postgresRepo.TransitionStageFromLiveRun is the bare one.
func TransitionStageFromLiveRunTx(ctx context.Context, tx pgx.Tx, id uuid.UUID, from, to StageState) (*Stage, error) {
	stage, err := TransitionStageFromTx(ctx, tx, id, from, to)
	if err != nil {
		return nil, err
	}
	var runState string
	if err := tx.QueryRow(ctx, `SELECT state FROM runs WHERE id = $1`, stage.RunID).Scan(&runState); err != nil {
		return nil, fmt.Errorf("read run state: %w", err)
	}
	if state := State(runState); state.IsTerminal() {
		return nil, RunTerminalError{RunID: stage.RunID, State: state}
	}
	return stage, nil
}

// Compile-time assertion that the concrete postgres repo carries the
// StageLiveRunCASTransitioner capability (#4035), so the host-dispatch
// marker's bare arm cannot silently degrade to the liveness-blind CAS.
var _ StageLiveRunCASTransitioner = (*postgresRepo)(nil)

// TransitionStageFromLiveRun runs TransitionStageFromLiveRunTx in its own
// transaction (StageLiveRunCASTransitioner): a RunTerminalError rolls the CAS
// back, leaving the stage untouched.
func (r *postgresRepo) TransitionStageFromLiveRun(ctx context.Context, id uuid.UUID, from, to StageState) (*Stage, error) {
	var result *Stage
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		var err error
		result, err = TransitionStageFromLiveRunTx(ctx, tx, id, from, to)
		return err
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// Compile-time assertion that the concrete postgres repo carries the
// RunReopenReviver capability (#4082), so the pull_request.reopened handler's
// type assertion cannot silently degrade to its reviver_unavailable refusal.
var _ RunReopenReviver = (*postgresRepo)(nil)

// ReviveRunOnReopen is the PR-reopen revive (RunReopenReviver, #4082): in ONE
// transaction it re-parks the run's cancelled review stage at
// awaiting_approval and reopens the cancelled run to running. Locks are taken
// stage row first, then run row — the order TransitionStageFromLiveRunTx
// documents — so it cannot deadlock against that path. Every precondition is
// checked under the locks BEFORE any write, and any refusal returns an error
// wrapping ErrReopenNotApplicable so BeginFunc rolls back: either both rows
// move or neither does.
//
// It reuses the existing UpdateStageState and UpdateRunState queries. For the
// non-terminal awaiting_approval target UpdateStageState writes ended_at,
// failure_category and failure_reason as NULL (the params leave them unset),
// clearing the cancel's ended_at; started_at is COALESCEd, so it is kept.
func (r *postgresRepo) ReviveRunOnReopen(ctx context.Context, runID, reviewStageID uuid.UUID) (*Run, *Stage, error) {
	var (
		revivedRun   *Run
		revivedStage *Stage
	)
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		q := rundb.New(tx)
		stage, err := q.LockStageForUpdate(ctx, reviewStageID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("lock stage: %w", err)
		}
		if stage.RunID != runID {
			return fmt.Errorf("%w: stage %s belongs to run %s, not %s", ErrReopenNotApplicable, reviewStageID, stage.RunID, runID)
		}
		stageType, stageFrom := StageType(stage.StageType), StageState(stage.State)
		if !ValidStageReopenTransition(stageType, stageFrom, StageStateAwaitingApproval) {
			return fmt.Errorf("%w: %s stage %s is %s; only a cancelled review stage is re-parked", ErrReopenNotApplicable, stageType, reviewStageID, stageFrom)
		}
		// runID == stage.run_id here, and stages.run_id references runs.id,
		// so the run row exists; a lock error is an infrastructure failure.
		current, err := q.LockRunForUpdate(ctx, runID)
		if err != nil {
			return fmt.Errorf("lock run: %w", err)
		}
		if runFrom := State(current.State); !ValidRunReopenTransition(runFrom, StateRunning) {
			return fmt.Errorf("%w: run %s is %s; only a cancelled run is reopened", ErrReopenNotApplicable, runID, runFrom)
		}
		updatedStage, err := q.UpdateStageState(ctx, rundb.UpdateStageStateParams{
			ID:    reviewStageID,
			State: string(StageStateAwaitingApproval),
		})
		if err != nil {
			return fmt.Errorf("update stage state: %w", err)
		}
		updatedRun, err := q.UpdateRunState(ctx, rundb.UpdateRunStateParams{
			ID:    runID,
			State: string(StateRunning),
		})
		if err != nil {
			return fmt.Errorf("update run state: %w", err)
		}
		revivedStage, revivedRun = rowToStage(updatedStage), rowToRun(updatedRun)
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return revivedRun, revivedStage, nil
}

// Compile-time assertion that the concrete postgres repo carries the
// StrandedStageMergeSuperseder capability (#4222), so reconcile-merge's
// stranded arm cannot silently degrade to its capability-absent refusal.
var _ StrandedStageMergeSuperseder = (*postgresRepo)(nil)

// SupersedeStrandedStageOnMerge is the stranded merge-supersede
// (StrandedStageMergeSuperseder, #4222): in ONE transaction it row-locks the
// stage and refuses, before any write, on state drift
// (StageStateChangedError), attempt drift for a non-empty expectedAttempt
// (StageAttemptChangedError), a (stage_type, from) pair outside
// stageStrandedMergeSupersedeTransitions (InvalidTransitionError) and, for a
// dispatched/running row, a DB-stamped updated_at after idleCutoff
// (StageRecentlyActiveError). Only then does it write `superseded` through the
// existing UpdateStageState query (failure fields NULL, started_at COALESCEd)
// with ended_at stamped, mirroring transitionStageTx's terminal stamping.
//
// It deliberately does NOT route through transitionStageTx: that union is
// shared by every ordinary transition caller, and admitting running →
// superseded there would let any of them retire a live stage.
func (r *postgresRepo) SupersedeStrandedStageOnMerge(ctx context.Context, stageID uuid.UUID, from StageState, expectedAttempt string, idleCutoff time.Time) (*Stage, error) {
	var result *Stage
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		q := rundb.New(tx)
		current, err := q.LockStageForUpdate(ctx, stageID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("lock stage: %w", err)
		}
		locked := rowToStage(current)
		if locked.State != from {
			return StageStateChangedError{StageID: stageID, Expected: from, Actual: locked.State}
		}
		if expectedAttempt != "" {
			if actual := StageAttemptToken(locked.DispatchedAt); actual != expectedAttempt {
				return StageAttemptChangedError{StageID: stageID, Expected: expectedAttempt, Actual: actual}
			}
		}
		if !ValidStageStrandedMergeSupersedeTransition(locked.Type, from, StageStateSuperseded) {
			return InvalidTransitionError{Kind: "stage", From: string(from), To: string(StageStateSuperseded)}
		}
		// Liveness re-check under the row lock: updated_at is Postgres-stamped
		// (stages_set_updated_at trigger) on every transition and heartbeat,
		// so a runner reporting after the caller's liveness read is caught
		// here. It dominates dispatched_at and started_at, both of which are
		// stamped by an UPDATE that also bumps it.
		if strandedStageInFlight(from) && locked.UpdatedAt.After(idleCutoff) {
			return StageRecentlyActiveError{StageID: stageID, State: from, LastActivity: locked.UpdatedAt, IdleCutoff: idleCutoff}
		}
		updated, err := q.UpdateStageState(ctx, rundb.UpdateStageStateParams{
			ID:      stageID,
			State:   string(StageStateSuperseded),
			EndedAt: pgtype.Timestamptz{Time: time.Now().UTC(), Valid: true},
		})
		if err != nil {
			return fmt.Errorf("update stage state: %w", err)
		}
		result = rowToStage(updated)
		return nil
	})
	if err != nil {
		return nil, err
	}
	r.notifyStageTerminal(ctx, result)
	return result, nil
}

// validateStageCompletion is the completion/FailureCategory pairing rule every
// stage transition enforces before touching the database.
func validateStageCompletion(to StageState, completion *StageCompletion) error {
	if to == StageStateFailed && (completion == nil || completion.FailureCategory == nil) {
		return errors.New("transition to failed requires StageCompletion with FailureCategory")
	}
	if to != StageStateFailed && completion != nil && completion.FailureCategory != nil {
		return errors.New("FailureCategory only valid when transitioning to failed")
	}
	return nil
}

// transitionStageTx is the row-locked body shared by transitionStage (which
// opens its own transaction) and TransitionStageFromTx (which runs in the
// caller's). The caller has already applied validateStageCompletion.
func transitionStageTx(ctx context.Context, tx pgx.Tx, id uuid.UUID, to StageState, completion *StageCompletion, expectedFrom *StageState, expectedAttempt string) (*Stage, error) {
	now := time.Now().UTC()
	q := rundb.New(tx)
	if err := lockStageOrder(ctx, tx, id); err != nil {
		return nil, err
	}
	current, err := q.LockStageForUpdate(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("lock stage: %w", err)
	}
	// The attempt comes first: for a result of an earlier attempt the state says
	// nothing, and FailStage would follow a changed state.
	if err := stagepin.Check(ctx, id, int(current.Execution)); err != nil {
		return nil, err
	}
	from := StageState(current.State)
	// Compare-and-swap: when the caller pinned an expected from-state
	// (TransitionStageFrom), refuse atomically under the row lock if the
	// current state has drifted since the caller's load. Checked BEFORE
	// the same-state short-circuit so an already-flipped stage (e.g. a
	// stage another writer already failed or parked) surfaces as a typed
	// StageStateChangedError rather than a silent idempotent success.
	if expectedFrom != nil && from != *expectedFrom {
		return nil, StageStateChangedError{StageID: id, Expected: *expectedFrom, Actual: from}
	}
	// Attempt pin (#3598): evaluated against the SAME row-locked read as
	// the state comparison above, so state and attempt are decided
	// atomically — a running(A) → failed → retry → pending → dispatched →
	// running(B) cycle satisfies a state-only `from == running` predicate,
	// and only this comparison tells the two attempts apart. Checked
	// BEFORE the same-state short-circuit so a superseded attempt is
	// refused even when the stage already sits in the target state.
	if expectedAttempt != "" {
		if actual := StageAttemptToken(rowToStage(current).DispatchedAt); actual != expectedAttempt {
			return nil, StageAttemptChangedError{StageID: id, Expected: expectedAttempt, Actual: actual}
		}
	}
	if from == to {
		return rowToStage(current), nil
	}
	if from == StageStateSucceeded && to == StageStatePending && StageType(current.StageType) == StageTypePlan {
		return nil, fmt.Errorf("%w: stage %s", ErrPlanStageSettled, id)
	}
	// The fix-up re-open (awaiting_approval → pending, #762) is an
	// explicit override off the normal machine: admit it here in
	// addition to the ordinary transitions so run.FixupStage can
	// reuse this method without a dedicated repo verb. The fix-up
	// RECOVERY edges (failed → succeeded/awaiting_approval, review
	// pending → awaiting_approval, #788) are admitted the same way so
	// run.RestoreFixupStage can restore the review gate on a failed
	// fix-up re-dispatch. The plan-revise re-open (awaiting_approval →
	// pending for a plan stage, #1099) is admitted the same way via
	// ValidStageReviseTransition so run.RevisePlanStage can re-open a
	// parked plan stage in place. The domain gates in run.FixupStage /
	// run.RestoreFixupStage / run.RevisePlanStage are the real guards;
	// ordinary callers never compute these edges by accident. Note
	// `failed → succeeded` is admissible ONLY through the recovery
	// table — it must never leak into the ordinary path, where it would
	// fake success.
	// The merge-supersede edge (→ superseded, #3083) is admitted here
	// too, and it is the one arm of this union that is TYPE-AWARE: it
	// is consulted with the ROW-LOCKED stage's own stage_type, so the
	// default-deny (stage_type, state) pair table is enforced at this
	// boundary rather than only inside the sweep that calls it. That
	// matters because `superseded` is terminal — completeRun's #968
	// guard passes it — so a caller reaching the repository directly
	// with a state-only premise could otherwise sweep a `pending` plan
	// stage and fabricate a `succeeded` run around work never done.
	if !ValidStageTransition(from, to) &&
		!ValidStageFixupTransition(from, to) &&
		!ValidStageFixupRecoveryTransition(from, to) &&
		!ValidStageReviseTransition(from, to) &&
		!ValidStageMergeSupersedeTransition(StageType(current.StageType), from, to) &&
		(!ValidStageRejectTransition(from, to) || completion == nil || completion.FailureCategory == nil || *completion.FailureCategory != FailureD) {
		return nil, InvalidTransitionError{Kind: "stage", From: string(from), To: string(to)}
	}

	if err := refuseOutOfOrder(ctx, tx, id, StageType(current.StageType), from, to); err != nil {
		return nil, err
	}

	params := rundb.UpdateStageStateParams{
		ID:    id,
		State: string(to),
	}
	// Stamp started_at the first time we leave Pending/Dispatched.
	if to == StageStateRunning && !current.StartedAt.Valid {
		params.StartedAt = pgtype.Timestamptz{Time: now, Valid: true}
	}
	// Stamp ended_at when entering a terminal state.
	if to.IsTerminal() {
		params.EndedAt = pgtype.Timestamptz{Time: now, Valid: true}
	}
	if completion != nil {
		if completion.FailureCategory != nil {
			cat := string(*completion.FailureCategory)
			params.FailureCategory = &cat
		}
		if completion.FailureReason != nil {
			params.FailureReason = completion.FailureReason
		}
	}

	updated, err := q.UpdateStageState(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("update stage state: %w", err)
	}
	return rowToStage(updated), nil
}

// planStageAhead is the first plan stage before stage $1 that has not succeeded.
const planStageAhead = `
SELECT p.id, p.state FROM stages p
  JOIN stages s ON s.run_id = p.run_id AND p.sequence < s.sequence
 WHERE s.id = $1 AND p.stage_type = 'plan' AND p.state <> 'succeeded'
 ORDER BY p.sequence
 LIMIT 1`

// refuseStartBehindPlan is the one check of the plan hold; refuseOutOfOrder calls
// it for every write that starts a stage (TestPlanHold_EveryStageWriter).
//
// It reads the plan stage without a lock, so it adds nothing to the lock order
// stage, then run. That is enough because succeeded is
// final for a plan stage (ErrPlanStageSettled): a plan read as succeeded is
// still succeeded at the commit. Without that rule it would need the lock.
func refuseStartBehindPlan(ctx context.Context, tx pgx.Tx, id uuid.UUID) error {
	held := PlanNotSucceededError{StageID: id}
	err := tx.QueryRow(ctx, planStageAhead, id).Scan(&held.PlanStageID, &held.PlanState)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the plan stage ahead: %w", err)
	}
	return held
}

// ResumeAwaitingInputAndAppend atomically re-opens a parked plan stage
// (awaiting_input → pending) AND appends the clarification_answered
// audit entry in ONE pgx transaction (#1090). It closes the
// append-after-transition gap in the clarification answer-and-resume
// seam: if the audit append fails, the closure returns an error so
// BeginFunc rolls the whole transaction back and the stage stays at
// awaiting_input (re-answerable), instead of being left pending with no
// persisted answer.
//
// The compare-and-set under the stage row lock is the single-winner
// gate for a double-submit: a concurrent caller that arrives after the
// stage left awaiting_input observes current.State != awaiting_input,
// gets won=false (nil error), and never appends an orphaned audit
// entry. The winning caller gets won=true and the updated stage.
//
// Both repos are constructed from the same *pgxpool.Pool, so a single
// transaction spans the stages and audit_entries tables. Lock order is
// stage-row then run-row (audit.AppendChainedTx locks the run); no
// other path holds the run lock while waiting on a stage lock, so no
// deadlock is introduced.
//
// This is an OPTIONAL capability on the concrete postgres repo (not on
// the Repository interface): the clarification handler type-asserts it
// and falls back to the two-step path for in-memory fakes.
func (r *postgresRepo) ResumeAwaitingInputAndAppend(ctx context.Context, stageID uuid.UUID, p audit.ChainAppendParams) (*Stage, bool, error) {
	var result *Stage
	won := false
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		q := rundb.New(tx)
		current, err := q.LockStageForUpdate(ctx, stageID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("lock stage: %w", err)
		}
		// Compare-and-set: only the caller that observes the stage still
		// parked moves it. A loser of a double-submit commits a no-op
		// (won stays false) and writes no audit entry.
		if StageState(current.State) != StageStateAwaitingInput {
			result = rowToStage(current)
			return nil
		}

		// pending is non-terminal and not Running, so neither started_at
		// nor ended_at is stamped — mirrors TransitionStage's handling of
		// this target.
		updated, err := q.UpdateStageState(ctx, rundb.UpdateStageStateParams{
			ID:    stageID,
			State: string(StageStatePending),
		})
		if err != nil {
			return fmt.Errorf("update stage state: %w", err)
		}

		// Append the clarification_answered entry in the SAME tx. Any
		// error here aborts the closure so BeginFunc rolls back the
		// transition too — the stage stays awaiting_input.
		if _, err := audit.AppendChainedTx(ctx, tx, p); err != nil {
			return err
		}

		result = rowToStage(updated)
		won = true
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return result, won, nil
}

// ParkScopeCompletenessAndAppend atomically parks an implement stage for
// an operator scope-completeness decision (#1231): it transitions the
// stage running → awaiting_scope_decision, writes the held-commit
// ScopeCompletenessPark payload, AND appends the scope_completeness_parked
// audit entry in ONE pgx transaction. If the audit append fails the
// closure returns an error so BeginFunc rolls the whole transaction back
// and the stage stays running (the runner's report can be retried),
// mirroring ResumeAwaitingInputAndAppend's append-after-transition gap
// close (#1090).
//
// The compare-and-set under the stage row lock is the single-winner gate
// for a duplicate runner delivery: a caller that arrives after the stage
// already left running observes current.State != running, gets won=false
// (nil error), and never appends an orphaned audit entry. The winning
// caller gets won=true and the parked stage.
//
// This is an OPTIONAL capability on the concrete postgres repo (not on
// the Repository interface): the pull-request park handler type-asserts
// it and falls back to a two-step path for in-memory fakes.
func (r *postgresRepo) ParkScopeCompletenessAndAppend(ctx context.Context, stageID uuid.UUID, park ScopeCompletenessPark, p audit.ChainAppendParams) (*Stage, bool, error) {
	payload, err := json.Marshal(park)
	if err != nil {
		return nil, false, fmt.Errorf("marshal scope completeness park: %w", err)
	}
	var result *Stage
	won := false
	err = pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		q := rundb.New(tx)
		current, err := q.LockStageForUpdate(ctx, stageID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("lock stage: %w", err)
		}
		from := StageState(current.State)
		// Compare-and-set: only the caller that observes the stage still
		// running parks it. A loser of a duplicate delivery commits a
		// no-op (won stays false) and writes no audit entry.
		if from != StageStateRunning {
			result = rowToStage(current)
			return nil
		}
		if !ValidStageTransition(from, StageStateAwaitingScopeDecision) {
			return InvalidTransitionError{Kind: "stage", From: string(from), To: string(StageStateAwaitingScopeDecision)}
		}

		// awaiting_scope_decision is non-terminal and not Running, so
		// neither started_at nor ended_at is stamped — mirrors
		// TransitionStage's handling of a non-terminal target.
		updated, err := q.ParkScopeCompleteness(ctx, rundb.ParkScopeCompletenessParams{
			ID:                    stageID,
			State:                 string(StageStateAwaitingScopeDecision),
			ScopeCompletenessPark: payload,
		})
		if err != nil {
			return fmt.Errorf("park scope completeness: %w", err)
		}

		// Append the scope_completeness_parked entry in the SAME tx. Any
		// error here aborts the closure so BeginFunc rolls back the park
		// too — the stage stays running.
		if _, err := audit.AppendChainedTx(ctx, tx, p); err != nil {
			return err
		}

		result = rowToStage(updated)
		won = true
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return result, won, nil
}

var _ PlanReviser = (*postgresRepo)(nil)

// RevisePlanStageAndAppend implements PlanReviser. It locks the stage FOR NO KEY
// UPDATE and then the run before it moves the stage, for the reason given at
// TransitionStageFromAttemptGuarded: an audit append holds the run and then
// needs KEY SHARE on the stage.
func (r *postgresRepo) RevisePlanStageAndAppend(ctx context.Context, stageID uuid.UUID, expectedAttempt string, p audit.ChainAppendParams) (*Stage, error) {
	var result *Stage
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		var runID uuid.UUID
		var dispatchedAt *time.Time
		if err := lockStageOrder(ctx, tx, stageID); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, lockStageForGuardedEdge, stageID).Scan(&runID, &dispatchedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("lock stage: %w", err)
		}
		if _, err := rundb.New(tx).LockRunForUpdate(ctx, runID); err != nil {
			return fmt.Errorf("lock run: %w", err)
		}
		if actual := StageAttemptToken(dispatchedAt); expectedAttempt == "" && actual != "" {
			return StageAttemptChangedError{StageID: stageID, Expected: expectedAttempt, Actual: actual}
		}
		gate := StageStateAwaitingApproval
		if result, err = transitionStageTx(ctx, tx, stageID, StageStatePending, nil, &gate, expectedAttempt); err != nil {
			return err
		}
		if _, err := audit.AppendChainedTx(ctx, tx, p); err != nil {
			return fmt.Errorf("%w: %w", ErrReviseNotRecorded, err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// Compile-time assertion that the concrete postgres repo carries the
// ScopeParkDecider capability (#2559): the scope-completeness decision handler
// hard-requires it, so removing a verb fails the BUILD rather than refusing every
// exempt and fail decision at runtime.
var _ ScopeParkDecider = (*postgresRepo)(nil)

// ExemptScopeParkAndAppend is ScopeParkDecider's exempt verb: it resumes the
// parked stage to pending and appends the decision's audit entry in one
// transaction.
func (r *postgresRepo) ExemptScopeParkAndAppend(ctx context.Context, stageID uuid.UUID, expectedAttempt string, p audit.ChainAppendParams) (*Stage, bool, error) {
	return r.decideScopePark(ctx, stageID, expectedAttempt, StageStatePending, nil, p)
}

// FailScopeParkAndAppend is ScopeParkDecider's fail verb: it fails the parked
// stage category B with reason and appends the decision's audit entry in one
// transaction.
func (r *postgresRepo) FailScopeParkAndAppend(ctx context.Context, stageID uuid.UUID, expectedAttempt, reason string, p audit.ChainAppendParams) (*Stage, bool, error) {
	category := FailureB
	return r.decideScopePark(ctx, stageID, expectedAttempt, StageStateFailed,
		&StageCompletion{FailureCategory: &category, FailureReason: &reason}, p)
}

// decideScopePark is the shared body of both ScopeParkDecider verbs. A lost
// decision commits a no-op: the compare-and-swap refused before any write, and no
// entry is appended. Any other error, including a failed append or a failed
// commit, rolls back both writes and leaves the stage parked.
//
// Lock order is stage row then run row (audit.AppendChainedTx locks the run), as
// in ResumeAwaitingInputAndAppend. The observer fires only after a winning commit,
// so the fail verb keeps the behavior run.FailStage had through transitionStage.
func (r *postgresRepo) decideScopePark(ctx context.Context, stageID uuid.UUID, expectedAttempt string, to StageState, completion *StageCompletion, p audit.ChainAppendParams) (*Stage, bool, error) {
	if err := validateStageCompletion(to, completion); err != nil {
		return nil, false, err
	}
	var result *Stage
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if err := lockStageOrder(ctx, tx, stageID); err != nil {
			return err
		}
		// An empty expectedAttempt is the legacy identity, a stage with no
		// dispatched_at, not a wildcard. transitionStageTx skips its comparison on
		// empty for its other callers, so compare it here. This takes the row lock
		// transitionStageTx then re-takes in the same transaction, so the identity
		// cannot change before the state comparison and the audit append.
		if expectedAttempt == "" {
			current, err := rundb.New(tx).LockStageForUpdate(ctx, stageID)
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			if err != nil {
				return fmt.Errorf("lock stage: %w", err)
			}
			if StageAttemptToken(rowToStage(current).DispatchedAt) != expectedAttempt {
				return nil
			}
		}
		parked := StageStateAwaitingScopeDecision
		updated, err := transitionStageTx(ctx, tx, stageID, to, completion, &parked, expectedAttempt)
		if err != nil {
			var stateChanged StageStateChangedError
			var attemptChanged StageAttemptChangedError
			if errors.As(err, &stateChanged) || errors.As(err, &attemptChanged) {
				return nil
			}
			return fmt.Errorf("decide scope park from %s: %w", parked, err)
		}
		if _, err := audit.AppendChainedTx(ctx, tx, p); err != nil {
			return err
		}
		result = updated
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	if result == nil {
		return nil, false, nil
	}
	r.notifyStageTerminal(ctx, result)
	return result, true, nil
}

// RetryStage is the explicit override out of a terminal state. The
// failure_category, failure_reason, and ended_at fields are
// cleared; the updated_at trigger fires on the row update so any
// timer keyed off it (notably the SLA ticker) restarts.
func (r *postgresRepo) RetryStage(ctx context.Context, id uuid.UUID, to StageState) (*Stage, error) {
	var result *Stage
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		var err error
		result, err = retryStageTx(ctx, tx, id, to)
		return err
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func retryStageTx(ctx context.Context, tx pgx.Tx, id uuid.UUID, to StageState) (*Stage, error) {
	if err := lockStageOrder(ctx, tx, id); err != nil {
		return nil, err
	}
	current, err := rundb.New(tx).LockStageForUpdate(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("lock stage: %w", err)
	}
	if err := stagepin.Check(ctx, id, int(current.Execution)); err != nil {
		return nil, err
	}
	return retryLockedStage(ctx, tx, current.ID, StageType(current.StageType), StageState(current.State), to)
}

// retryLockedStage requires the stage order lock, the row lock and the state read
// on tx.
func retryLockedStage(ctx context.Context, tx pgx.Tx, id uuid.UUID, typ StageType, from, to StageState) (*Stage, error) {
	if !ValidStageRetryTransition(from, to) {
		return nil, InvalidTransitionError{Kind: "stage", From: string(from), To: string(to)}
	}
	if err := refuseOutOfOrder(ctx, tx, id, typ, from, to); err != nil {
		return nil, err
	}

	// RetryStageState atomically clears failure_category,
	// failure_reason, ended_at and increments self_retry_count.
	updated, err := rundb.New(tx).RetryStageState(ctx, rundb.RetryStageStateParams{
		ID:    id,
		State: string(to),
	})
	if err != nil {
		return nil, fmt.Errorf("retry stage state: %w", err)
	}

	return rowToStage(updated), nil
}

// --- Conversions between DB and domain types ---

func rowToRun(r rundb.Run) *Run {
	out := &Run{
		ID:                 r.ID,
		Repo:               r.Repo,
		WorkflowID:         r.WorkflowID,
		WorkflowSHA:        r.WorkflowSha,
		TriggerSource:      TriggerSource(r.TriggerSource),
		TriggerRef:         r.TriggerRef,
		InstallationID:     r.InstallationID,
		InstallationRef:    r.InstallationRef,
		RequiresCharter:    r.RequiresCharter,
		DocumentBaseCommit: r.DocumentBaseCommit,
		IdempotencyKey:     r.IdempotencyKey,
		ParentRunID:        r.ParentRunID,
		PullRequestURL:     r.PullRequestUrl,
		WorkflowSpec:       r.WorkflowSpec,
		RetryAttempt:       int(r.RetryAttempt),
		MaxRetriesSnapshot: int(r.MaxRetriesSnapshot),
		RunnerKind:         r.RunnerKind,
		RunnerKindResolved: r.RunnerKindResolved,
		State:              State(r.State),
		CreatedAt:          r.CreatedAt.Time,
		UpdatedAt:          r.UpdatedAt.Time,
	}
	// JSONB → struct. Empty bytes means the column is NULL — the
	// run pre-dates the snapshot wiring or skipped protection
	// lookup (CLI / UI path). We tolerate a malformed payload by
	// dropping the field rather than failing the read; the postgres
	// adapter is on the request hot path and a corrupt snapshot
	// shouldn't 500 every run-detail page. The audit log is the
	// source of truth on what was captured at run-create.
	if len(r.RequiredChecksSnapshot) > 0 {
		var snap RequiredChecksSnapshot
		if err := json.Unmarshal(r.RequiredChecksSnapshot, &snap); err == nil {
			out.RequiredChecksSnapshot = &snap
		}
	}
	// Same tolerance posture as RequiredChecksSnapshot: drop a
	// corrupt blob rather than 500 the run-detail page. The audit
	// log records what was captured at run-create.
	if len(r.IssueContext) > 0 {
		var ic IssueContext
		if err := json.Unmarshal(r.IssueContext, &ic); err == nil {
			out.IssueContext = &ic
		}
	}
	out.DecomposedFrom = r.DecomposedFrom
	out.UpstreamRunID = r.UpstreamRunID
	// NULL account_id → "" (untenanted); a set value → its UUID string
	// (ADR-057 / E44.5). Every Run-returning sqlc query now carries account_id
	// in its RETURNING/SELECT list (the E45.22 / #2043 regeneration restored
	// the expansions a hand-edited copy of this generated package had drifted
	// away from), so the tenant is populated on every read path; a nil column
	// still maps to "" here, which is what an untenanted row scans as.
	if r.AccountID != nil {
		out.AccountID = r.AccountID.String()
	}
	out.CostUSDTotal = r.CostUsdTotal
	out.ResolvedModel = r.ResolvedModel
	out.Drive = r.Drive
	// AutoDispatch (migration 0116, #4526) rides the single shared mapper:
	// every Run-returning sqlc query selects auto_dispatch and scans it.
	out.AutoDispatch = r.AutoDispatch
	out.SliceIndex = int32PtrToIntPtr(r.SliceIndex)
	// WorkingDir round-trips through the single shared row mapper (E66.42 /
	// #2482). Every Run-returning sqlc query now carries working_dir in its
	// RETURNING/SELECT list and scans it — CreateRun, GetRun, ListRuns,
	// GetRunByIdempotencyKey, LockRunForUpdate, and the Update* / AddRunCost /
	// SetRunPullRequestURL set — so the binding is populated on every read
	// path. AccountID above rides the same contract since the E45.22 / #2043
	// regeneration (pinned by TestPostgres_AccountID_PopulatedOnEveryRunReturningPath,
	// #2880): every one of those queries scans account_id too.
	out.WorkingDir = r.WorkingDir
	// PredictedRuntimeMinutes rides the same single shared row mapper (E48.62
	// / #2489): every Run-returning sqlc query carries
	// predicted_runtime_minutes in its RETURNING/SELECT list and scans it, so
	// the stamped prediction is populated on every read path (GetRun,
	// ListRuns, GetRunByIdempotencyKey, LockRunForUpdate, and the Update* /
	// AddRunCost / SetRun* set). 0 is the unstamped state, not an error.
	out.PredictedRuntimeMinutes = int(r.PredictedRuntimeMinutes)
	// InstallationRef rides the same single shared row mapper (E45.22 / #2043,
	// migration 0076): it is assigned in the struct literal above, and the
	// three-state contract (nil / pointer-to-"" / a value) is preserved
	// verbatim — this mapper deliberately does NOT normalize a
	// pointer-to-empty-string to nil, because the two states mean different
	// things to the credential-resolution and forge-derivation consumers.
	//
	// RequiresCharter (migration 0082, #2806) rides the same shared mapper
	// and is assigned in the struct literal above: every Run-returning sqlc
	// query carries requires_charter in its RETURNING/SELECT list and scans
	// it, so the persisted determination is populated on every read path.
	// The tri-state is preserved verbatim — SQL NULL scans back as nil and is
	// never coerced to false, which is what keeps a "no persisted
	// determination" row distinguishable from a persisted non-grooming one.
	//
	// DocumentBaseCommit (migration 0091, #3746) rides the same mapper on the
	// same terms: every Run-returning query selects document_base_commit and
	// scans it, and SQL NULL scans back as nil ("no commit recorded at
	// admission"), never as "" — so a consumer cannot mistake an unrecorded
	// row for an empty ref.
	return out
}

// intPtrToInt32Ptr / int32PtrToIntPtr bridge the run domain's *int
// SliceIndex (E24.1 / #1141) and the sqlc-generated *int32 column. nil
// (non-decomposed run) round-trips to nil; a value round-trips
// unchanged — a slice index never approaches int32 range, so the
// narrowing conversion is lossless in practice.
// accountIDArg maps a ListRunsFilter.AccountID (empty = no constraint,
// else an account UUID string) to the nullable *uuid.UUID the sqlc filter
// takes (ADR-057 / E44.5). A malformed non-empty value maps to nil (no
// constraint) rather than erroring — the handler validates the account
// source (the caller's resolved Identity.AccountID), so this is defensive.
func accountIDArg(s string) *uuid.UUID {
	if s == "" {
		return nil
	}
	id, err := uuid.Parse(s)
	if err != nil {
		return nil
	}
	return &id
}

func intPtrToInt32Ptr(v *int) *int32 {
	if v == nil {
		return nil
	}
	n := int32(*v)
	return &n
}

func int32PtrToIntPtr(v *int32) *int {
	if v == nil {
		return nil
	}
	n := int(*v)
	return &n
}

func rowToStage(s rundb.Stage) *Stage {
	out := &Stage{
		ID:               s.ID,
		RunID:            s.RunID,
		Sequence:         int(s.Sequence),
		Type:             StageType(s.StageType),
		ExecutorKind:     ExecutorKind(s.ExecutorKind),
		ExecutorRef:      s.ExecutorRef,
		State:            StageState(s.State),
		FailureReason:    s.FailureReason,
		GateSLA:          s.GateSla,
		RequiresApproval: s.RequiresApproval,
		SelfRetryCount:   int(s.SelfRetryCount),
		Execution:        int(s.Execution),
		CreatedAt:        s.CreatedAt.Time,
		UpdatedAt:        s.UpdatedAt.Time,
	}
	if s.StartedAt.Valid {
		t := s.StartedAt.Time
		out.StartedAt = &t
	}
	if s.DispatchedAt.Valid {
		// Per-attempt dispatch clock (#3335), stamped by the migration 0072
		// trigger on every transition into 'dispatched' — reset by a fix-up
		// re-dispatch/retry, unlike started_at.
		t := s.DispatchedAt.Time
		out.DispatchedAt = &t
	}
	if s.StateEnteredAt.Valid {
		t := s.StateEnteredAt.Time
		out.StateEnteredAt = &t
	}
	if s.EndedAt.Valid {
		t := s.EndedAt.Time
		out.EndedAt = &t
	}
	if s.FailureCategory != nil {
		fc := FailureCategory(*s.FailureCategory)
		out.FailureCategory = &fc
	}
	if s.GateType != nil {
		// Pre-#213 rows have NULL gate_type; nil Gate is the right
		// projection in that case (mirror dispatcher's logic that
		// only writes Gate when the spec defines one). The
		// gate_blocking_checks column was dropped in migration 0018
		// (#254).
		gate := &Gate{
			Kind: GateKind(*s.GateType),
		}
		if len(s.GateApprovers) > 0 {
			var ap GateApprovers
			// Persist failure shouldn't crash the read path — drop the
			// approvers payload and keep the rest. The DB-side write
			// went through json.Marshal so this should never trigger
			// in practice.
			if err := json.Unmarshal(s.GateApprovers, &ap); err == nil {
				gate.Approvers = &ap
			}
		}
		out.Gate = gate
	}
	// JSONB → struct. Empty bytes means the column is NULL — the stage is
	// not parked for a scope-completeness decision (#1231). Same tolerance
	// posture as the gate/snapshot reads above: drop a corrupt blob rather
	// than 500 the read path; the audit log is the source of truth on what
	// was parked.
	if len(s.ScopeCompletenessPark) > 0 {
		var park ScopeCompletenessPark
		if err := json.Unmarshal(s.ScopeCompletenessPark, &park); err == nil {
			out.ScopeCompletenessPark = &park
		}
	}
	return out
}

// Compile-time assertion that the concrete postgres repo carries the
// ConsolidatedPROpenLocker capability (#4110). serve.go wires
// run.NewPostgresRepository bare and the orchestrator probes the capability by
// type assertion, so removing or renaming WithConsolidatedPROpenLock must fail
// the BUILD rather than silently dropping the cross-process half of the
// once-only consolidated-PR open.
var _ ConsolidatedPROpenLocker = (*postgresRepo)(nil)

// consolidatedPROpenLockDomain domain-separates the consolidated-PR-open
// advisory-lock key space from every other advisory key in the backend
// (refinement filing, captain, audit chain, concurrency).
const consolidatedPROpenLockDomain = "fishhawk:consolidated-pr-open:"

// consolidatedPROpenLockKey derives the advisory-lock key serializing one
// decomposed parent's consolidated-PR open: the first 8 bytes, big-endian, of
// a sha256 over consolidatedPROpenLockDomain and the run UUID bytes (the
// captainLockKey shape). A residual 1-in-2^64 collision only serializes two
// unrelated opens.
func consolidatedPROpenLockKey(runID uuid.UUID) int64 {
	h := sha256.New()
	h.Write([]byte(consolidatedPROpenLockDomain))
	h.Write(runID[:])
	sum := h.Sum(nil)
	return int64(binary.BigEndian.Uint64(sum[:8])) //nolint:gosec // deliberate wrap: advisory-lock keys are opaque int64s
}

// consolidatedPROpenFnTimeout bounds WithConsolidatedPROpenLock's fn: one
// forge create plus the artifact insert, URL stamp and audit append (#4591).
const consolidatedPROpenFnTimeout = 5 * time.Minute

// WithConsolidatedPROpenLock implements ConsolidatedPROpenLocker (#4110): a
// SESSION-level advisory lock keyed on consolidatedPROpenLockKey, run through
// pglock.WithSessionLock on the pool-wide pglock holder budget (#4591).
// Session-level rather than xact-level so fn's own repository writes commit
// independently on other pool connections while the lock is held.
//
// The lock is TRIED, and a held lock re-tries every pglock.Poll holding
// neither a budget slot nor a connection; the wait ends only with ctx, and a
// failed acquisition returns an error naming the lock with fn never run. fn
// runs on a context bounded by consolidatedPROpenFnTimeout (even under a
// deadline-free caller ctx) and marked as inside a pglock lock, so fn must not
// take another one (pglock.ErrNestedLock). A panic in fn still unlocks. A
// lock-holding session never returns to the pool in doubt: a failed lock
// query or unlock closes the connection. When the unlock fails or finds no
// lock after fn returned nil, the call returns an error wrapping
// pglock.ErrLockLapsed (the exclusion may have lapsed); the caller's next
// Advance retries and its in-lock re-read finds a stamped URL.
//
// LOCK ORDER: the orchestrator takes its in-process per-parent mutex FIRST and
// this advisory lock SECOND; every caller must keep that order. Residual: a
// goroutine waiting on that sync.Mutex cannot observe ctx cancellation (the
// accepted #1936 posture); the wait here can.
func (r *postgresRepo) WithConsolidatedPROpenLock(ctx context.Context, parentRunID uuid.UUID, fn func(context.Context) error) error {
	return pglock.WithSessionLock(ctx, r.pool, r.locks, consolidatedPROpenLockKey(parentRunID),
		pglock.Options{Name: "consolidated PR open lock", FnTimeout: consolidatedPROpenFnTimeout}, fn)
}

// Compile-time assertion that the concrete postgres repo carries the
// DivergenceAnswerLocker capability (#3891). serve.go wires
// run.NewPostgresRepository bare and the divergence answer handler probes the
// capability by type assertion, so removing or renaming
// WithDivergenceAnswerLock must fail the BUILD rather than silently dropping
// the per-question serialization that stops a concurrent duplicate answer
// from filing a second doctrine_change work item.
var _ DivergenceAnswerLocker = (*postgresRepo)(nil)

// divergenceAnswerLockDomain domain-separates the divergence-answer
// advisory-lock key space from every other advisory key in the backend
// (consolidated-PR open, refinement filing, captain, audit chain,
// concurrency).
const divergenceAnswerLockDomain = "fishhawk:divergence-answer:"

// divergenceAnswerLockKey derives the advisory-lock key serializing one
// divergence question's answer: the first 8 bytes, big-endian, of a sha256
// over divergenceAnswerLockDomain, the run UUID bytes and the big-endian
// sequence (the consolidatedPROpenLockKey shape). A residual 1-in-2^64
// collision only serializes two unrelated answers.
func divergenceAnswerLockKey(runID uuid.UUID, sequence int64) int64 {
	var seqBytes [8]byte
	binary.BigEndian.PutUint64(seqBytes[:], uint64(sequence)) //nolint:gosec // deliberate reinterpretation: the sequence is hashed, never compared
	h := sha256.New()
	h.Write([]byte(divergenceAnswerLockDomain))
	h.Write(runID[:])
	h.Write(seqBytes[:])
	sum := h.Sum(nil)
	return int64(binary.BigEndian.Uint64(sum[:8])) //nolint:gosec // deliberate wrap: advisory-lock keys are opaque int64s
}

// divergenceAnswerFnTimeout bounds WithDivergenceAnswerLock's fn: the
// conventions load, the installation resolve, the forge filing and the audit
// append (mirrors consolidatedPROpenFnTimeout).
const divergenceAnswerFnTimeout = 5 * time.Minute

// WithDivergenceAnswerLock implements DivergenceAnswerLocker (#3891): a
// SESSION-level advisory lock keyed on divergenceAnswerLockKey, run through
// pglock.WithSessionLock on the pool-wide pglock holder budget (#4591) the
// consolidated-PR-open lock also uses. Session-level so fn's audit append
// commits independently on another pool connection while the lock is held.
// The acquisition, fn deadline, unlock and lapse contract is pglock's.
func (r *postgresRepo) WithDivergenceAnswerLock(ctx context.Context, runID uuid.UUID, sequence int64, fn func(context.Context) error) error {
	return pglock.WithSessionLock(ctx, r.pool, r.locks, divergenceAnswerLockKey(runID, sequence),
		pglock.Options{Name: "divergence answer lock", FnTimeout: divergenceAnswerFnTimeout}, fn)
}

// Compile-time check that postgresRepo implements Repository.
var _ Repository = (*postgresRepo)(nil)

// pgxQueries is unused at the type level today; keeping it ensures
// future tx-scoped helpers can declare the right interface without
// importing rundb.
var _ pgxQueries = rundb.DBTX(nil)
