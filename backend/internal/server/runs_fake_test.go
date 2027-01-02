package server

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/scopeamendment"
)

// fakeRepo is a minimum in-memory implementation of run.Repository
// for handler tests. The Postgres adapter is exercised separately
// in backend/internal/run/postgres_test.go via testcontainers, so
// this fake only needs to satisfy the contract well enough that
// the handler logic gets coverage.
type fakeRepo struct {
	mu   sync.Mutex
	runs map[uuid.UUID]*run.Run

	// stagesByRun tracks CreateStage calls so #411 tests can assert
	// the API runs handler actually persists stages from the spec.
	// Ordered by spec sequence (the slice index).
	stagesByRun map[uuid.UUID][]*run.Stage

	// createStageErr lets a test fail the create-stage path so the
	// rollback / 500 surface is reachable.
	createStageErr error

	// createErr / getErr / transitionErr / listErr let tests inject
	// failures without instrumenting fakeRepo's internals.
	createErr     error
	getErr        error
	transitionErr error
	listErr       error

	// lastListFilter captures the most-recent ListRuns filter for
	// tests that need to assert filter-forwarding (runner_kind,
	// pull_request_url, etc.).
	lastListFilter run.ListRunsFilter

	// lastCreateRunParams captures the most-recent CreateRun call so
	// tests that need to assert workflow-spec persistence
	// (WorkflowSpec bytes, MaxRetriesSnapshot) can inspect the
	// params the handler built.
	lastCreateRunParams run.CreateRunParams

	getRunCalls     int
	workflowBatches [][]uuid.UUID
}

func newFakeRepo() *fakeRepo {
	return &fakeRepo{
		runs:        map[uuid.UUID]*run.Run{},
		stagesByRun: map[uuid.UUID][]*run.Stage{},
	}
}

func (f *fakeRepo) CreateRun(_ context.Context, p run.CreateRunParams) (*run.Run, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastCreateRunParams = p
	if f.createErr != nil {
		return nil, f.createErr
	}
	now := time.Now().UTC()
	// Mirror the postgres adapter's empty → github_actions default
	// so the fake's behavior tracks production.
	runnerKind := p.RunnerKind
	if runnerKind == "" {
		runnerKind = run.RunnerKindGitHubActions
	}
	r := &run.Run{
		ID:                 uuid.New(),
		Repo:               p.Repo,
		WorkflowID:         p.WorkflowID,
		WorkflowSHA:        p.WorkflowSHA,
		TriggerSource:      p.TriggerSource,
		TriggerRef:         p.TriggerRef,
		InstallationID:     p.InstallationID,
		IdempotencyKey:     p.IdempotencyKey,
		ParentRunID:        p.ParentRunID,
		DecomposedFrom:     p.DecomposedFrom,
		SliceIndex:         p.SliceIndex,
		RunnerKind:         runnerKind,
		WorkflowSpec:       p.WorkflowSpec,
		MaxRetriesSnapshot: p.MaxRetriesSnapshot,
		IssueContext:       p.IssueContext,
		UpstreamRunID:      p.UpstreamRunID,
		// Mirror the postgres adapter's field-by-field copy so the run's
		// bound checkout (E66.42 / #2482) survives the HTTP round-trip tests
		// that drive this fake instead of Postgres.
		WorkingDir: p.WorkingDir,
		// Persist the required-checks snapshot (#2506) the same way, so an
		// HTTP-seam assertion reads back what handleCreateRun -> capture
		// passed rather than a dropped nil.
		RequiredChecksSnapshot: p.RequiredChecksSnapshot,
		// Same again for the gitlab installation_ref (E45.46 / #3463): the
		// forge read surfaces derive from it, so a dropped ref would make the
		// 201-body / GET forge:gitlab assertions vacuous.
		InstallationRef: p.InstallationRef,
		// The ADR-104 Q3 host-dispatcher mark (E88.2 / #4526), so the POST ->
		// GET round-trip reads back what the handler threaded.
		AutoDispatch: p.AutoDispatch,
		State:        run.StatePending,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	f.runs[r.ID] = r
	return r, nil
}

func (f *fakeRepo) GetRun(_ context.Context, id uuid.UUID) (*run.Run, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getRunCalls++
	if f.getErr != nil {
		return nil, f.getErr
	}
	r, ok := f.runs[id]
	if !ok {
		return nil, run.ErrNotFound
	}
	return r, nil
}

// GetRunAccountID satisfies run.AccountGetter (ADR-057 / E44.5): the cheap
// tenant-account lookup the bearer-auth mcp:run path uses. Returns the run's
// AccountID ("" for untenanted) or ErrNotFound.
func (f *fakeRepo) GetRunAccountID(_ context.Context, id uuid.UUID) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getErr != nil {
		return "", f.getErr
	}
	r, ok := f.runs[id]
	if !ok {
		return "", run.ErrNotFound
	}
	return r.AccountID, nil
}

// transitionErr lets tests inject specific errors out of TransitionRun
// so the cancel handler's branches (404, 409, 500) are reachable.
// listErr does the same for ListRuns.
//
// The remaining stage methods aren't exercised by these handler tests
// but must exist so fakeRepo satisfies run.Repository.

func (f *fakeRepo) GetRunByIdempotencyKey(_ context.Context, repo, key string) (*run.Run, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.runs {
		if r.Repo == repo && r.IdempotencyKey != nil && *r.IdempotencyKey == key {
			return r, nil
		}
	}
	return nil, run.ErrNotFound
}

func (f *fakeRepo) TransitionRun(_ context.Context, id uuid.UUID, to run.State) (*run.Run, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.transitionErr != nil {
		return nil, f.transitionErr
	}
	r, ok := f.runs[id]
	if !ok {
		return nil, run.ErrNotFound
	}
	// Match the postgres adapter's transition rules: same-state is
	// idempotent, terminal states reject further transitions.
	if r.State == to {
		return r, nil
	}
	if r.State == run.StateSucceeded || r.State == run.StateFailed || r.State == run.StateCancelled {
		return nil, run.InvalidTransitionError{Kind: "run", From: string(r.State), To: string(to)}
	}
	r.State = to
	r.UpdatedAt = time.Now().UTC()
	return r, nil
}

// RetryRun mirrors postgresRepo's run-level reopen override: only the
// failed → running transition in the runRetryTransitions table is
// permitted (#698).
func (f *fakeRepo) RetryRun(_ context.Context, id uuid.UUID, to run.State) (*run.Run, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.runs[id]
	if !ok {
		return nil, run.ErrNotFound
	}
	if !run.ValidRunRetryTransition(r.State, to) {
		return nil, run.InvalidTransitionError{Kind: "run", From: string(r.State), To: string(to)}
	}
	r.State = to
	r.UpdatedAt = time.Now().UTC()
	return r, nil
}

func (f *fakeRepo) ListRuns(_ context.Context, fil run.ListRunsFilter) ([]*run.Run, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastListFilter = fil
	if f.listErr != nil {
		return nil, f.listErr
	}
	var matched []*run.Run
	for _, r := range f.runs {
		if fil.Repo != "" && r.Repo != fil.Repo {
			continue
		}
		if fil.WorkflowID != "" && r.WorkflowID != fil.WorkflowID {
			continue
		}
		if fil.State != "" && string(r.State) != fil.State {
			continue
		}
		if fil.PullRequestURL != nil {
			if r.PullRequestURL == nil || *r.PullRequestURL != *fil.PullRequestURL {
				continue
			}
		}
		if fil.TriggerRef != nil {
			if r.TriggerRef == nil || *r.TriggerRef != *fil.TriggerRef {
				continue
			}
		}
		if fil.ParentRunID != nil {
			if r.ParentRunID == nil || *r.ParentRunID != *fil.ParentRunID {
				continue
			}
		}
		// DecomposedFrom arm (#2546): the decomposition wave-order guard's
		// sibling walk filters on this. Without it every seeded run would
		// appear as a sibling of any parent, so a guard test could pass for the
		// wrong reason (the not-minted refusal seeds an unrelated run carrying a
		// matching slice_index but a DIFFERENT DecomposedFrom to pin this).
		if fil.DecomposedFrom != nil {
			if r.DecomposedFrom == nil || *r.DecomposedFrom != *fil.DecomposedFrom {
				continue
			}
		}
		// Account scoping (ADR-057 / E44.5): a set filter keeps same-account
		// rows plus untenanted (empty AccountID) rows, mirroring the SQL
		// (account_id = $ OR account_id IS NULL).
		if fil.AccountID != "" && r.AccountID != "" && r.AccountID != fil.AccountID {
			continue
		}
		// NonTerminal arm (#5225): mirrors the SQL's
		// `NOT non_terminal OR state NOT IN (terminal)` and, like it, runs
		// BEFORE the sort and limit below.
		if fil.NonTerminal && r.State.IsTerminal() {
			continue
		}
		matched = append(matched, r)
	}
	// Order matches the SQL: created_at DESC, id DESC, or both ASC under
	// OldestFirst (#6518), applied before the limit below.
	sort.Slice(matched, func(i, j int) bool {
		if fil.OldestFirst {
			i, j = j, i
		}
		if !matched[i].CreatedAt.Equal(matched[j].CreatedAt) {
			return matched[i].CreatedAt.After(matched[j].CreatedAt)
		}
		return matched[i].ID.String() > matched[j].ID.String()
	})
	if fil.Offset >= len(matched) {
		return nil, nil
	}
	end := fil.Offset + fil.Limit
	if end > len(matched) {
		end = len(matched)
	}
	return matched[fil.Offset:end], nil
}

func (f *fakeRepo) SetRunPullRequestURL(_ context.Context, id uuid.UUID, url string) (*run.Run, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.runs[id]
	if !ok {
		return nil, run.ErrNotFound
	}
	u := url
	r.PullRequestURL = &u
	r.UpdatedAt = time.Now().UTC()
	return r, nil
}

func (f *fakeRepo) CreateStage(_ context.Context, p run.CreateStageParams) (*run.Stage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.createStageErr != nil {
		return nil, f.createStageErr
	}
	now := time.Now().UTC()
	stage := &run.Stage{
		ID:               uuid.New(),
		RunID:            p.RunID,
		Sequence:         p.Sequence,
		Type:             p.Type,
		ExecutorKind:     p.ExecutorKind,
		ExecutorRef:      p.ExecutorRef,
		State:            run.StageStatePending,
		GateSLA:          p.GateSLA,
		RequiresApproval: p.RequiresApproval,
		Gate:             p.Gate,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	f.stagesByRun[p.RunID] = append(f.stagesByRun[p.RunID], stage)
	return stage, nil
}

// stagesFor returns the stage slice the handler created for the
// given run, in spec order. Tests use this to assert one Stage row
// per stage definition lands when workflow_spec is present.
func (f *fakeRepo) stagesFor(runID uuid.UUID) []*run.Stage {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]*run.Stage, len(f.stagesByRun[runID]))
	copy(out, f.stagesByRun[runID])
	return out
}

func (f *fakeRepo) GetStage(_ context.Context, id uuid.UUID) (*run.Stage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, stages := range f.stagesByRun {
		for _, st := range stages {
			if st.ID == id {
				return st, nil
			}
		}
	}
	return nil, run.ErrNotFound
}
func (f *fakeRepo) ListStagesForRun(_ context.Context, _ uuid.UUID) ([]*run.Stage, error) {
	return nil, errors.New("fakeRepo: ListStagesForRun not implemented")
}
func (f *fakeRepo) ListStagesAwaitingApproval(context.Context) ([]*run.Stage, error) {
	return nil, errors.New("fakeRepo: ListStagesAwaitingApproval not implemented")
}
func (f *fakeRepo) ListReviewStagesAwaitingApproval(context.Context) ([]*run.Stage, error) {
	return nil, errors.New("fakeRepo: ListStagesAwaitingApproval not implemented")
}

func (f *fakeRepo) ListStagesAwaitingChildren(context.Context) ([]*run.Stage, error) {
	return nil, errors.New("fakeRepo: ListStagesAwaitingApproval not implemented")
}

func (f *fakeRepo) ListStagesDispatched(context.Context) ([]*run.Stage, error) {
	return nil, nil
}

func (f *fakeRepo) RetryStage(context.Context, uuid.UUID, run.StageState) (*run.Stage, error) {
	return nil, errors.New("not used")
}
func (f *fakeRepo) TransitionStage(_ context.Context, _ uuid.UUID, _ run.StageState, _ *run.StageCompletion) (*run.Stage, error) {
	return nil, errors.New("fakeRepo: TransitionStage not implemented")
}

// testOperatorAccountID is the resolved workspace account the shared
// cookie-session operator identity carries (ADR-057 / E44.5). Fixed so
// account-scoped list/export fixtures over untenanted (empty-account) runs
// stay visible and full-chain write-tier fixtures resolve as admin.
const testOperatorAccountID = "00000000-0000-0000-0000-0000000000ac"

// fakeAccountRoles is the server.AccountRoles stub. It returns a fixed role
// for every lookup (admin by default) so cookie write-tier enforcement resolves
// deterministically; err lets a test exercise the 503 role-resolution branch.
type fakeAccountRoles struct {
	role string
	err  error
}

func (f fakeAccountRoles) MemberRole(_ context.Context, _, _, _ string) (string, error) {
	return f.role, f.err
}

func (f fakeAccountRoles) LoginMayCreateToken(context.Context, string, identity.ForgeUser) (bool, error) {
	return f.role == account.RoleAdmin, f.err
}

func (f fakeAccountRoles) ApproveAsAdmin(_ context.Context, _, _, _ string, fn func(pgx.Tx, account.GrantRevision) error) (bool, error) {
	if f.err != nil || f.role != account.RoleAdmin {
		return false, f.err
	}
	return true, fn(nil, account.GrantRevision{ID: uuid.New(), Revision: 1})
}

func (f fakeAccountRoles) StillAdmin(context.Context, pgx.Tx, string, string, string, account.GrantRevision) (bool, error) {
	return f.role == account.RoleAdmin, f.err
}

// newServer builds a Server wired to repo, with the Handler() exposed
// so tests can call it via httptest.NewRecorder. It wires a default
// admin AccountRoles so the shared testOperatorIdentity resolves as admin on
// the write-tier account middleware when a test drives the full mux.
func newServer(t *testing.T, repo run.Repository) *Server {
	t.Helper()
	return New(Config{Addr: "127.0.0.1:0", RunRepo: repo, AccountRoles: fakeAccountRoles{role: account.RoleAdmin}})
}

// testOperatorIdentity returns an Identity that represents a
// cookie-session operator (no TokenID, no Scopes). The requireWriteScope
// guard lets cookie-session callers through unconditionally, so this
// is the correct fixture for tests that exercise handler logic past
// the auth gate. It carries a resolved AccountID (ADR-057 / E44.5) so the
// account-ownership middleware's write-tier role-bounding — when a test drives
// the full mux — resolves against the newServer admin AccountRoles rather than
// 403 account_unresolved. Handler-direct tests (the common case) bypass the
// route-registration wrapper, so the field is inert for them.
func testOperatorIdentity() Identity {
	return Identity{
		Subject:   "github:test-operator",
		UserID:    "00000000-0000-0000-0000-000000000001",
		SessionID: "00000000-0000-0000-0000-000000000002",
		AccountID: testOperatorAccountID,
	}
}

// withAuth injects a session-user identity into req's context so
// the scope guard passes when calling handlers directly (not via
// s.Handler(), which would overwrite the identity via bearerAuth).
func withAuth(req *http.Request) *http.Request {
	return req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, testOperatorIdentity()))
}

func workflowIDsIn(runs map[uuid.UUID]*run.Run, ids []uuid.UUID) map[uuid.UUID]string {
	result := make(map[uuid.UUID]string)
	for _, id := range ids {
		if r := runs[id]; r != nil {
			result[id] = r.WorkflowID
		}
	}
	return result
}

func (r *fakeRepo) WorkflowIDsForRuns(_ context.Context, ids []uuid.UUID) (map[uuid.UUID]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.workflowBatches = append(r.workflowBatches, append([]uuid.UUID(nil), ids...))
	return workflowIDsIn(r.runs, ids), nil
}

// Keep the outer repository's writes and traces. Rollback removes just this
// attempt, including its secondary indexes.
type fakeMintTx struct {
	run.Repository
	scopeWriter
	id          uuid.UUID
	undo        func(uuid.UUID)
	tenantSQL   string
	onCommit    func()
	rollbackErr error
}

func (tx *fakeMintTx) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	tx.tenantSQL = sql
	return pgconn.CommandTag{}, nil
}

func (tx *fakeMintTx) CreateRun(ctx context.Context, p run.CreateRunParams) (*run.Run, error) {
	row, err := tx.Repository.CreateRun(ctx, p)
	if err == nil {
		tx.id = row.ID
	}
	return row, err
}

func (tx *fakeMintTx) Commit(context.Context) error {
	if tx.onCommit != nil {
		tx.onCommit()
	}
	tx.undo = nil
	return nil
}

func (tx *fakeMintTx) Rollback(context.Context) error {
	if tx.undo == nil {
		return pgx.ErrTxClosed
	}
	if tx.id != uuid.Nil {
		tx.undo(tx.id)
		if a, ok := tx.scopeWriter.(*fakeScopeAmendmentRepo); ok {
			a.mu.Lock()
			defer a.mu.Unlock()
			a.order = slices.DeleteFunc(a.order, func(id uuid.UUID) bool {
				if a.rows[id].RunID != tx.id {
					return false
				}
				delete(a.rows, id)
				return true
			})
		}
	}
	return tx.rollbackErr
}

func (f *fakeRepo) beginMint(_ context.Context, runs run.Repository, amendments scopeamendment.Repository) (mintTx, error) {
	return &fakeMintTx{Repository: runs, scopeWriter: amendments, undo: func(id uuid.UUID) {
		f.mu.Lock()
		defer f.mu.Unlock()
		delete(f.runs, id)
		delete(f.stagesByRun, id)
	}}, nil
}

func (r *promptRunRepo) beginMint(_ context.Context, runs run.Repository, amendments scopeamendment.Repository) (mintTx, error) {
	return &fakeMintTx{Repository: runs, scopeWriter: amendments, undo: func(id uuid.UUID) {
		r.stateMu.Lock()
		defer r.stateMu.Unlock()
		delete(r.getRuns, id)
		for _, st := range r.stagesByRunID[id] {
			delete(r.getStages, st.ID)
		}
		delete(r.stagesByRunID, id)
	}}, nil
}
