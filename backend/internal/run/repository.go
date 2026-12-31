package run

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
)

// ErrNotFound signals a missing run or stage. The Postgres adapter
// translates pgx.ErrNoRows into this; callers can errors.Is against
// it without depending on the database driver.
var ErrNotFound = errors.New("not found")

// ErrReopenNotApplicable is the sentinel every RunReopenReviver refusal wraps
// (#4082): the run or stage passed to ReviveRunOnReopen is not in the shape
// the PR-reopen revive may write. The wrapping message names the failed
// precondition. Nothing is mutated when it is returned.
var ErrReopenNotApplicable = errors.New("run not revivable on reopen")

// CreateRunParams are the inputs needed to insert a new run.
type CreateRunParams struct {
	Repo           string
	WorkflowID     string
	WorkflowSHA    string
	TriggerSource  TriggerSource
	TriggerRef     *string
	InstallationID *int64
	// InstallationRef is the ADR-057 / ADR-058 forge-neutral credential
	// reference persisted on the run row (migration 0076). Nil means "no ref"
	// — the create path had none to stamp and consumers fall back to
	// InstallationID. A pointer to the empty string is a DIFFERENT state
	// (recorded-as-empty) and callers must not substitute it for nil. See
	// Run.InstallationRef for the full contract.
	InstallationRef *string
	// IdempotencyKey, when non-nil, makes the create idempotent
	// against (Repo, *IdempotencyKey): a duplicate insert
	// returns the existing row instead of failing on the unique
	// constraint. Webhook-driven creates leave this nil; the
	// receiver dedups via X-GitHub-Delivery upstream.
	IdempotencyKey *string
	// ParentRunID, when non-nil, threads the new run as a follow-
	// up to an existing run (#216). Set by the dispatcher when a
	// fresh trigger lands for a (repo, trigger_ref) tuple that
	// already has a non-terminal run.
	ParentRunID *uuid.UUID
	// UpstreamRunID, when non-nil, names the upstream feature_change run
	// the deploy stage's required_upstream pre-flight gate evaluates
	// (E23.11 / #1417). NOT parent_run_id (#216): a deploy-gate safety
	// pointer kept off the follow-up/lineage column so the get_plan
	// resolution walk, resume/retry recovery, and decomposition
	// provenance consumers are unaffected. Nil → the gate evaluates the
	// current run (the appended-deploy path).
	UpstreamRunID *uuid.UUID
	// RequiredChecksSnapshot is the GitHub branch protection /
	// ruleset snapshot the dispatcher captured at run-create time
	// (#251 / ADR-017). Nil for non-dispatcher creates and for
	// CLI / UI runs in v0 — those paths don't gate on CI.
	RequiredChecksSnapshot *RequiredChecksSnapshot
	// WorkflowSpec is the raw bytes of the workflow file the
	// dispatcher fetched + validated at run-create time (#283).
	// Cached on the run row so the trace handler's policy re-
	// evaluation reads from storage instead of refetching from
	// GitHub. Nil for CLI / UI run-create paths that don't fetch
	// a spec.
	WorkflowSpec []byte
	// RetryAttempt is the new run's position in the auto-retry
	// chain (#279). 0 for original runs; parent.RetryAttempt + 1
	// for CI-failure retries (cap-enforced by the dispatcher).
	RetryAttempt int
	// MaxRetriesSnapshot is the workflow's
	// on_ci_failure.max_retries cap at run-create time (#280).
	// 0 means "use the migration's default" (1); callers should
	// pass the explicit value from spec parsing — see
	// dispatcher.resolveMaxRetriesForCreate.
	MaxRetriesSnapshot int
	// RunnerKind tags the execution backend that will run this run
	// (ADR-022 / #388). Empty string means "use the migration's
	// default" (RunnerKindGitHubActions); callers stamping a
	// non-GHA backend (Phase C local-runner; future K8s) pass it
	// explicitly. The backend rejects unknown values at the API
	// boundary; only callers known to be valid reach the repo.
	RunnerKind string
	// IssueContext caches the triggering GitHub issue's title,
	// body, url, and number on the run row (#415). Set by the API
	// runs handler when the CLI ships an `issue_context` body
	// alongside `workflow_spec`; the operator's `gh` CLI is the
	// source of truth on the local path. Nil for webhook-dispatched
	// runs and for non-issue triggers — the prompt builder falls
	// back to the existing GitHub fetch path in those cases.
	IssueContext *IssueContext
	// DecomposedFrom, when non-nil, identifies the parent run that
	// minted this child run during orchestrator fanout (#455).
	DecomposedFrom *uuid.UUID
	// Drive opts the run into backend auto-advancement of mechanical
	// transitions (#1023 / #996 theme 1). Resolved by the API handler
	// at run-create time — the workflow spec's `drive` default
	// overridden by the per-run POST /v0/runs field — and snapshotted
	// on the row (migration 0031) so a spec edit mid-run can't change
	// an in-flight run's advancement behavior. False means
	// operator-driven (the default at every layer).
	Drive bool
	// SliceIndex is the decomposed child's 0-based sub_plan position
	// (E24.1 / #1141 / ADR-041). Set by orchestrator fanout for each
	// minted decomposition child; nil for non-decomposed creates. The
	// runner reads it back off the prompt-fetch response to route the
	// child onto its own sole-writer slice branch.
	SliceIndex *int
	// WorkingDir binds the local checkout the run's local stages execute
	// in, recorded ONCE at start_run and inherited by every later
	// runner-spawning verb (E66.42 / #2482). Empty means 'no binding' — a
	// github_actions run has no local checkout, and a legacy row carries the
	// migration 0065 '' default. Persisted verbatim; the MCP layer, not this
	// layer, owns the transport-conditional absolute-path validation.
	WorkingDir string
	// RequiresCharter is the grooming determination to persist on the run
	// row (migration 0082, E54.13 / #2806). A root mint site stamps a
	// pointer to the WorkflowRequiresCharter verdict for the resolved
	// workflow; a child mint inherits the parent's value verbatim via
	// ChildParamsFrom. nil means "no persisted determination" and is
	// persisted as SQL NULL — the repo layer never promotes it to false,
	// because NULL and FALSE are different states to the consumer (see
	// Run.RequiresCharter for the full tri-state contract).
	RequiresCharter *bool
	// DocumentBaseCommit is the run-admission document base commit to
	// persist on the run row (migration 0091, E55.7 / #3746). A root mint
	// site stamps the lowercase 40-hex default-branch head captured at
	// admission (nil when the capture degraded); a child mint inherits the
	// parent's value verbatim via ChildParamsFrom. nil persists as SQL NULL
	// ("no commit recorded"); a value outside the lowercase 40-hex form is
	// refused by the runs_document_base_commit_check constraint, so
	// CreateRun returns an error rather than persisting a mutable ref (see
	// Run.DocumentBaseCommit for the full contract).
	DocumentBaseCommit *string
	// AutoDispatch is the ADR-104 Q3 starter-stamped host-dispatcher mark to
	// persist (migration 0116, E88.2 / #4526); see Run.AutoDispatch. A root
	// mint site sets it from its starter (campaign driver true, operator
	// opt-in, webhook never); a child mint inherits the parent's value via
	// ChildParamsFrom.
	AutoDispatch bool
}

// CreateStageParams are the inputs needed to insert a new stage.
type CreateStageParams struct {
	RunID        uuid.UUID
	Sequence     int
	Type         StageType
	ExecutorKind ExecutorKind
	ExecutorRef  string
	// GateSLA is the gate's `sla` string from the workflow spec at
	// dispatch time, e.g. "4_business_hours". Nil when the stage's
	// gate has no SLA. The SLA ticker reads it back to detect
	// awaiting_approval timeouts.
	GateSLA *string

	// RequiresApproval is true when the workflow-spec stage
	// definition includes any approval-typed gate. Determines the
	// trace-upload-handler's post-upload transition: true → walk
	// to awaiting_approval; false → walk to succeeded directly.
	// Per migration 0013 (#207).
	RequiresApproval bool

	// Gate captures the workflow-spec gate shape so downstream
	// surfaces (the review-stage UI, future check-state ingestion)
	// don't need to re-parse the spec. Per migration 0014 (#213).
	// Nil when the stage has no gate; otherwise carries the *first*
	// gate's type / blocking_checks / approvers (mirrors how
	// GateSLA / RequiresApproval scope to the first approval gate).
	Gate *Gate
}

// StageCompletion captures the optional metadata that accompanies a
// terminal-state stage transition. FailureCategory and FailureReason
// MUST be set when transitioning to StageStateFailed; both MUST be
// nil otherwise.
type StageCompletion struct {
	FailureCategory *FailureCategory
	FailureReason   *string
}

// ListRunsFilter scopes a ListRuns query. Empty strings / nil
// pointers mean "no constraint" — same convention as the
// underlying SQL. Limit must be > 0; Offset must be >= 0.
type ListRunsFilter struct {
	Repo       string
	WorkflowID string
	State      string
	// PullRequestURL filters to runs whose implement-stage
	// pull_request artifact landed at the given URL. Used by the
	// threaded-runs view (#216) to render every run on a PR.
	PullRequestURL *string
	// TriggerRef filters by the parsed trigger source ref (e.g.
	// "issue:42"). Used by the dispatcher to find prior runs on
	// the same issue when threading a new follow-up (#216).
	TriggerRef *string
	// RunnerKind filters by execution backend (ADR-022 / #388).
	// Empty = no constraint; equality match against
	// runs.runner_kind otherwise. Compliance consumers use this
	// to filter to `github_actions`-only reports.
	RunnerKind *string
	// DecomposedFrom filters to runs minted as children of the
	// given parent run (#455). Nil = no constraint.
	DecomposedFrom *uuid.UUID
	// AccountID scopes the listing to a tenant workspace account
	// (ADR-057 / E44.5). Empty = no constraint. When set, the query
	// keeps rows whose account_id equals it OR whose account_id is NULL
	// (untenanted rows stay visible) — the account-scoped list contract
	// the /v0/runs handler enforces against the caller's Identity.AccountID.
	AccountID string
	// ParentRunID filters to children minted with this parent_run_id —
	// the lineage loadApprovedPlanForRun walks upward (#216). Nil = no
	// constraint. parent_run_id is the SHARED provenance thread of EVERY
	// child kind: ChildParamsFrom sets it for operator recoveries, CI
	// retries AND decomposition slices alike, so a slice carries BOTH
	// parent_run_id and decomposed_from and this filter alone does NOT
	// select recovery children (#2549). A caller that wants the
	// recovery lineage ONLY must additionally require
	// DecomposedFrom == nil — see server.newestTerminalRecoveryDescendant,
	// which does exactly that.
	ParentRunID *uuid.UUID
	// NonTerminal, when true, keeps only rows whose state is non-terminal
	// (State.IsTerminal false: pending, running), applied IN SQL BEFORE
	// LIMIT/OFFSET (#5225). A caller that wants "the open runs" must use this
	// rather than skip terminal rows in Go: a Go-side skip after the LIMIT
	// misses an open run sitting behind a page of newer terminal ones. False
	// (the zero value) is no constraint.
	NonTerminal bool
	// OldestFirst, when true, orders the listing created_at ASC, id ASC, so
	// Limit keeps the OLDEST matching runs (#6518). False (the zero value) is
	// the default newest-first order.
	OldestFirst bool
	Limit       int
	Offset      int
}

// Repository persists runs and stages and applies state-machine
// transitions atomically.
//
// Implementations MUST guarantee that two concurrent transition
// calls observing the same prior state cannot both succeed. The
// Postgres adapter does this with row-level SELECT … FOR UPDATE
// inside a transaction; in-memory test fakes use a mutex.
type Repository interface {
	// AccountGetter is a REQUIRED part of the interface (E44.11 / #2074):
	// every Repository implementation MUST be able to resolve a run's
	// owning tenant account, so no wiring can silently skip the lookup.
	AccountGetter

	CreateRun(ctx context.Context, p CreateRunParams) (*Run, error)
	GetRun(ctx context.Context, id uuid.UUID) (*Run, error)

	// GetRunByIdempotencyKey returns the existing run for
	// (repo, key) if one exists. Used by POST /v0/runs to
	// resolve an Idempotency-Key header to an already-created
	// run. Returns ErrNotFound when no row matches.
	GetRunByIdempotencyKey(ctx context.Context, repo, key string) (*Run, error)

	// ListRuns returns runs matching filter, ordered created_at
	// DESC with an id tiebreak. Caller is responsible for the
	// pagination math; this method just hands back the page.
	ListRuns(ctx context.Context, f ListRunsFilter) ([]*Run, error)

	// TransitionRun moves a run to the target state. Returns
	// InvalidTransitionError if the run is in a state from which
	// the target is not reachable. Same-state (idempotent) calls
	// return the unchanged run.
	TransitionRun(ctx context.Context, id uuid.UUID, to State) (*Run, error)

	// RetryRun is the explicit run-level reopen override off a
	// terminal state — today only failed → running per the
	// runRetryTransitions table in transition.go (#698). Reuses the
	// plain UpdateRunState query: runs carry no failure metadata to
	// clear (only stages do), so no dedicated clearing query is
	// needed. Returns InvalidTransitionError when the run is not in a
	// state from which the retry target is reachable. The high-level
	// run.RedriveChild helper calls this after validating the run is a
	// failed decomposition child.
	RetryRun(ctx context.Context, id uuid.UUID, to State) (*Run, error)

	// SetRunPullRequestURL backfills the implement-stage PR URL
	// onto the run row when the pull_request artifact lands
	// (#216). Idempotent: setting the same URL twice is a no-op.
	// Returns ErrNotFound when the run doesn't exist.
	SetRunPullRequestURL(ctx context.Context, id uuid.UUID, url string) (*Run, error)

	CreateStage(ctx context.Context, p CreateStageParams) (*Stage, error)
	GetStage(ctx context.Context, id uuid.UUID) (*Stage, error)
	ListStagesForRun(ctx context.Context, runID uuid.UUID) ([]*Stage, error)

	// ListStagesAwaitingApproval returns every stage currently in
	// awaiting_approval with a non-null GateSLA. The SLA ticker
	// scans this to find timeout candidates without re-parsing the
	// workflow spec. Order is undefined except that it is stable
	// (Postgres adapter orders by updated_at ASC for early-exit
	// efficiency).
	ListStagesAwaitingApproval(ctx context.Context) ([]*Stage, error)

	// ListReviewStagesAwaitingApproval returns every review stage
	// currently in awaiting_approval, REGARDLESS of GateSLA. The merge
	// reconciler scans this to find review gates to resolve from live PR
	// state. Distinct from ListStagesAwaitingApproval — that one filters
	// to a non-null GateSLA for the SLA ticker, which would hide the
	// feature_change review gate (it carries no sla) from the reconciler
	// (#725). Ordered updated_at ASC.
	ListReviewStagesAwaitingApproval(ctx context.Context) ([]*Stage, error)

	// NOTE (#1386 / E23.6): the deploy reconciler's analogous
	// "ListDeployStagesAwaitingDeployment" (deploy stages parked at
	// awaiting_deployment) is deliberately NOT on this broad interface. It is
	// a capability only the deploy executor consumes, so it lives on the
	// concrete *postgresRepo and is reached through deployreconciler's narrow
	// DeployStageSource interface (serve.go type-asserts cfg.RunRepo to it) —
	// keeping it off run.Repository avoids forcing a stub into every
	// run.Repository test fake for a method nothing else calls. Its rollback
	// sibling "ListDeployStagesRollbackPending" (#1398 — deploy stages with a
	// deployment_rollback_initiated audit entry and no deployment_rollback_completed)
	// is off this interface for the same reason: only the deploy reconciler's
	// rollback scan consumes it, so it likewise lives on *postgresRepo and
	// reaches the reconciler through the widened DeployStageSource.

	// ListStagesAwaitingChildren returns every stage currently in
	// awaiting_children state. The child-completion sweeper scans
	// this to find parent stages whose children may have reached
	// terminal states. Ordered updated_at ASC.
	ListStagesAwaitingChildren(ctx context.Context) ([]*Stage, error)

	// ListStagesDispatched returns every stage currently in
	// 'dispatched' state. The dispatch watchdog (E8.4 #158) scans
	// this to find stages stuck past a configurable timeout — the
	// runner never reported in (action timeout, GitHub-side
	// dispatch failure, network partition). Ordered updated_at ASC.
	ListStagesDispatched(ctx context.Context) ([]*Stage, error)

	// TransitionStage moves a stage to the target state. completion
	// must be non-nil and populated when transitioning to
	// StageStateFailed; nil otherwise.
	//
	// Same-state (idempotent) calls return the unchanged stage and a
	// nil error — the row is not mutated and UpdatedAt is not bumped.
	// Racing callers (e.g. maybeAdvanceDecomposedParent from
	// concurrent child completions) rely on this: when the parent
	// stage was already advanced by the first caller, subsequent
	// callers silently no-op rather than returning an error. "No
	// change" is not surfaced as a distinct outcome.
	TransitionStage(ctx context.Context, id uuid.UUID, to StageState, completion *StageCompletion) (*Stage, error)

	// RetryStage is the explicit override path off a terminal state —
	// today only failed → awaiting_approval per the
	// stageRetryTransitions table in transition.go. Clears the
	// stage's failure_category, failure_reason, and ended_at; the
	// updated_at trigger restarts any timer keyed off it (SLA in
	// particular). The high-level run.RetryStage helper calls this
	// after deciding the retry is applicable; direct callers must
	// already hold that decision.
	RetryStage(ctx context.Context, id uuid.UUID, to StageState) (*Stage, error)
}

// StageCASTransitioner is an OPTIONAL capability on the concrete postgres
// repo — a compare-and-swap sibling of TransitionStage that applies the
// move ONLY when the stage's row-locked current state still equals `from`.
// If another writer flipped the stage between the caller's load and this
// call, it returns StageStateChangedError and mutates nothing; otherwise
// it behaves exactly like TransitionStage (same completion validation,
// started_at/ended_at stamping, override-table union).
//
// It is deliberately kept OFF the Repository interface — mirroring the
// ResumeAwaitingInputAndAppend / ParkScopeCompletenessAndAppend /
// AddRunCost precedent — because adding a method to Repository would break
// every manually-written full-interface test fake (~20 across the
// backend). run.FailStage type-asserts this capability and drives its
// transitions through it when present (production postgresRepo), falling
// back to the plain Repository.TransitionStage path for in-memory fakes
// that do not implement it. That fallback retains the (fake-only) post-load
// race window; production always has the capability.
type StageCASTransitioner interface {
	TransitionStageFrom(ctx context.Context, id uuid.UUID, from, to StageState, completion *StageCompletion) (*Stage, error)
}

// ScopeParkDecider is an OPTIONAL capability on the concrete postgres repo: the
// operator's exempt and fail decisions on a scope-completeness park (#2559). Each
// verb commits the stage's move out of awaiting_scope_decision AND the decision's
// audit entry in ONE transaction, so the chain can never say `exempted` for a
// stage whose exemption did not apply. The prompt emission gate reads that entry
// as authorization to open a PR from the held commit.
//
// Two named verbs rather than a target-state parameter, so a caller cannot write
// an arbitrary transition through this capability:
//
//   - ExemptScopeParkAndAppend moves the stage to pending.
//   - FailScopeParkAndAppend moves the stage to failed, category B, with reason.
//
// Both compare state AND attempt under the stage row lock: the row must still be
// awaiting_scope_decision and StageAttemptToken of its dispatched_at must equal
// expectedAttempt. The attempt pin stops a decision stalled through an exempt, a
// re-dispatch and a re-park from authorizing the newer held commit, which a
// state-only comparison would admit. An empty expectedAttempt is the identity of a
// legacy row with no dispatched_at and matches only such a row: unlike
// TransitionStageFromAttempt's empty value, it is never a wildcard here.
//
// Results:
//
//   - won=true with the updated stage: both writes committed.
//   - won=false with a nil stage and nil error: the decision lost to a concurrent
//     one or a newer attempt. It wrote nothing.
//   - a non-nil error (ErrNotFound for a missing stage): nothing committed, and a
//     still-parked stage can be decided again.
//
// Kept OFF the Repository interface for the same reason StageCASTransitioner is.
// Its consumer, the server's scope-completeness decision handler, REFUSES a repo
// without it rather than falling back to two separate writes, because that
// fallback is the split this capability removes.
type ScopeParkDecider interface {
	ExemptScopeParkAndAppend(ctx context.Context, stageID uuid.UUID, expectedAttempt string, p audit.ChainAppendParams) (*Stage, bool, error)
	FailScopeParkAndAppend(ctx context.Context, stageID uuid.UUID, expectedAttempt, reason string, p audit.ChainAppendParams) (*Stage, bool, error)
}

// RunReopenReviver is an OPTIONAL capability on the concrete postgres repo —
// the repository half of the PR-reopen revive (#4082). ReviveRunOnReopen
// re-parks a run's cancelled REVIEW stage at awaiting_approval AND reopens
// the cancelled run to running, in ONE transaction, or does neither.
//
// It locks the stage row and then the run row (the order
// TransitionStageFromLiveRunTx documents) and refuses, wrapping
// ErrReopenNotApplicable and rolling back, unless: the stage belongs to
// runID; ValidStageReopenTransition(stage_type, state, awaiting_approval)
// holds (a review stage that is cancelled); and ValidRunReopenTransition(
// run state, running) holds (the run is cancelled). A missing row returns
// ErrNotFound. The edges live in their own tables (transition.go), so no
// other repository method can write them.
//
// It decides only WHICH state pair may be written. Whether a reopen is a
// revive at all (the close cancelled a running run, the reopen is inside the
// window, the head is unchanged, no stage is in flight) is the caller's
// decision: the server's pull_request.reopened handler is the only caller.
//
// Kept OFF the Repository interface for the same reason StageCASTransitioner
// is — widening Repository would break every manually-written full-interface
// test fake — and probed with a type assertion by its consumer.
//
//nolint:revive // the approved #4082 plan names run.RunReopenReviver as the server handler's type assertion; "Run" names the run (not the stage) being reopened.
type RunReopenReviver interface {
	ReviveRunOnReopen(ctx context.Context, runID, reviewStageID uuid.UUID) (*Run, *Stage, error)
}

// StrandedStageMergeSuperseder is an OPTIONAL capability on the concrete
// postgres repo — the repository half of reconcile-merge's opt-in stranded
// arm (#4222). SupersedeStrandedStageOnMerge terminalizes ONE stage stranded
// in flight (or a never-opened gate) on a run whose PR already merged, in its
// own transaction. Under the LockStageForUpdate row lock and BEFORE any write
// it refuses, mutating nothing:
//
//   - the row's state differs from `from` → StageStateChangedError;
//   - a non-empty expectedAttempt differs from StageAttemptToken of the row's
//     dispatched_at → StageAttemptChangedError (an empty one is inert: a
//     legacy pre-0072 row has no attempt anchor);
//   - ValidStageStrandedMergeSupersedeTransition(row stage_type, from,
//     superseded) is false → InvalidTransitionError;
//   - the row is dispatched/running and its DB-stamped updated_at is AFTER
//     idleCutoff → StageRecentlyActiveError. This closes the window between
//     the caller's liveness read and the write: a heartbeat landing in it
//     bumps updated_at through the stages_set_updated_at trigger and the
//     write is refused. A zero idleCutoff refuses every in-flight row
//     (fail-closed). A pending row is not liveness-checked.
//
// Otherwise it writes `superseded` with ended_at stamped. A missing row
// returns ErrNotFound. The edge lives in its own table (transition.go) and is
// NOT in transitionStageTx's union, so no other repository method can retire
// a dispatched/running stage as superseded.
//
// It decides only WHICH state pair may be written and whether the row was
// active after the cutoff. Merge evidence, the idle threshold and the opt-in
// are the caller's decision: the server's reconcile-merge handler is the only
// caller.
//
// Kept OFF the Repository interface for the same reason StageCASTransitioner
// is — widening Repository would break every manually-written full-interface
// test fake — and probed with a type assertion by its consumer, which refuses
// when it is absent.
type StrandedStageMergeSuperseder interface {
	SupersedeStrandedStageOnMerge(ctx context.Context, stageID uuid.UUID, from StageState, expectedAttempt string, idleCutoff time.Time) (*Stage, error)
}

// StageAttemptCASTransitioner is an OPTIONAL capability on the concrete
// postgres repo — the attempt-pinned sibling of StageCASTransitioner (#3598).
// TransitionStageFromAttempt applies the move ONLY when the stage's
// row-locked current state equals `from` AND StageAttemptToken of the
// row-locked dispatched_at equals `expectedAttempt`. Both comparisons happen
// inside the SAME transaction under the SAME LockStageForUpdate row lock as
// the existing state CAS, so state and attempt are decided atomically against
// one read and no re-dispatch can interleave between them. State is compared
// FIRST: a state mismatch returns StageStateChangedError; a matching state
// with a mismatched attempt returns StageAttemptChangedError; either mutates
// NOTHING. The attempt is checked BEFORE the same-state short-circuit, so a
// superseded attempt is refused even when the stage already sits in `to`.
// An EMPTY expectedAttempt disables the attempt comparison, making the call
// byte-identical to TransitionStageFrom.
//
// expectedAttempt is the RENDERED token rather than a time.Time on purpose:
// both sides render from the same Postgres-stamped column through the one
// helper, so no timestamptz-vs-RFC3339Nano precision round-trip can make an
// equal attempt compare unequal.
//
// Kept OFF the Repository interface for the same reason StageCASTransitioner
// is — widening Repository would break every manually-written full-interface
// test fake — and probed with a type assertion by its consumer.
type StageAttemptCASTransitioner interface {
	TransitionStageFromAttempt(ctx context.Context, id uuid.UUID, from, to StageState, expectedAttempt string, completion *StageCompletion) (*Stage, error)
}

// StagePlanCASTransitioner is an OPTIONAL capability on the concrete postgres
// repo: TransitionStageFromAttempt plus, in the SAME transaction, a check that
// planArtifactID is still the stage's newest plan (uuid.Nil: that it holds none).
// It returns StagePlanChangedError and mutates nothing when it is not. The plan
// upload stores under the same stage lock, so the plan a gate approved is the
// newest one when the stage succeeds. Kept OFF the Repository interface like
// StageAttemptCASTransitioner.
type StagePlanCASTransitioner interface {
	TransitionStageFromPlan(ctx context.Context, id uuid.UUID, from, to StageState, expectedAttempt string, planArtifactID uuid.UUID) (*Stage, error)
}

// StageLiveRunCASTransitioner is an OPTIONAL capability on the concrete
// postgres repo (#4035): TransitionStageFrom (no completion) plus, in the SAME
// transaction, a read of the stage's run that refuses with RunTerminalError —
// rolling the CAS back — when the run is terminal. The host-dispatch marker's
// bare (ungrouped) arm prefers it so a run cancelled or failed after the
// handler's own run read is still never admitted.
//
// Kept OFF the Repository interface for the same reason StageCASTransitioner
// is: in-memory fakes keep compiling and keep their current behaviour.
type StageLiveRunCASTransitioner interface {
	TransitionStageFromLiveRun(ctx context.Context, id uuid.UUID, from, to StageState) (*Stage, error)
}

// StageTerminalObserver is called with the committed stage after a stage
// transition lands in a terminal state (succeeded, failed, cancelled,
// superseded; E83.64 / #4127). It runs POST-COMMIT and synchronously on the
// caller's goroutine, and it is best-effort: it returns nothing, so it can
// never fail or roll back the transition, and it owns its own error handling.
// It may fire again for a same-state re-application, so an observer must be
// idempotent. fishhawkd wires it to scopeamendment.LapseOnStageTerminal.
type StageTerminalObserver func(ctx context.Context, s *Stage)

// TerminalRunObserver is the run-level sibling of StageTerminalObserver: called
// with the committed run after TransitionRun lands in a terminal state
// (succeeded, failed, cancelled). Same post-commit, synchronous, best-effort,
// idempotent contract. fishhawkd wires it to scopeamendment.LapseOnRunTerminal
// (the Set slot) and, through TerminalRunObserverAdder, to the captain-request
// evaluator (#5935).
type TerminalRunObserver func(ctx context.Context, r *Run)

// StageTerminalObservable is an OPTIONAL capability on the concrete postgres
// repo (#4127): install (or, with nil, clear) the stage-terminal observer.
// transitionStage (TransitionStage, TransitionStageFrom,
// TransitionStageFromAttempt), FailScopeParkAndAppend and
// SupersedeStrandedStageOnMerge fire it. The transaction-scoped package functions
// TransitionStageFromTx and TransitionStageFromLiveRunTx do NOT: they commit in the
// caller's transaction, and their only caller (concurrency.Admit) moves a stage to
// dispatched. A terminal write outside these paths is repaired by
// scopeamendment's startup backfill, not instantly.
//
// Kept OFF the Repository interface so in-memory fakes keep compiling.
type StageTerminalObservable interface {
	SetStageTerminalObserver(StageTerminalObserver)
}

// TerminalRunObservable is the run-level sibling of StageTerminalObservable:
// TransitionRun fires the installed TerminalRunObserver. RetryRun and
// ReviveRunOnReopen do not (they move a run OUT of a terminal state).
type TerminalRunObservable interface {
	SetRunTerminalObserver(TerminalRunObserver)
}

// TerminalRunObserverAdder is an OPTIONAL capability on the concrete postgres
// repo (#5935): append a TerminalRunObserver BESIDE the single Set slot that
// scopeamendment.InstallLapseHooks owns. TransitionRun fires the Set observer
// first, then each added observer in the order added. SetRunTerminalObserver
// (including Set(nil)) touches only its own slot, never an added observer.
// captainrequest.InstallRetirementHooks is the consumer.
//
// Kept OFF the Repository interface so in-memory fakes keep compiling.
type TerminalRunObserverAdder interface {
	AddRunTerminalObserver(TerminalRunObserver)
}

// ConsolidatedPROpenLocker is an OPTIONAL capability on the concrete postgres
// repo — the cross-process half of the decomposed parent's once-only
// consolidated-PR open (#4110). The orchestrator's maybeOpenConsolidatedPR runs
// its read-URL -> create -> record-artifact -> stamp-URL -> audit critical
// section inside it, so two fishhawkd processes (Helm split mode puts the
// child-completion sweeper on the worker pod and the event-driven settle on the
// api pods) cannot both open a PR for the same parent.
//
// Kept OFF the Repository interface for the same reason StageCASTransitioner
// is — widening Repository would break every manually-written full-interface
// test fake — and probed with a type assertion by its consumer. A repo without
// it (the in-memory fakes) leaves only the orchestrator's in-process mutex.
type ConsolidatedPROpenLocker interface {
	// WithConsolidatedPROpenLock runs fn while holding a cross-process mutual
	// exclusion keyed on parentRunID. A concurrent call for the SAME run waits
	// (a try-lock poll holding no connection between tries) until the holder's
	// fn returns; calls for distinct runs never contend for one lock, though
	// they may wait, bounded by ctx, for a slot on the pool-wide pglock holder
	// budget every pglock helper shares (#4591). When the lock cannot be
	// acquired (a database error, or ctx cancelled while waiting) fn is NOT run
	// and the error is returned; fn's own error is returned unchanged. fn's
	// ctx carries the lock's fn deadline (even when the caller's has none) and
	// is marked as inside a pglock lock, so fn must not take another pglock
	// lock (pglock.ErrNestedLock). When fn returned nil but the unlock failed
	// or found no lock, the call returns an error wrapping pglock.ErrLockLapsed
	// (the exclusion may have lapsed) instead of swallowing it.
	//
	// LOCK ORDER: callers take the orchestrator's in-process per-parent mutex
	// FIRST and this session advisory lock SECOND, and every caller must keep
	// that order. Taking the process mutex first means at most one goroutine
	// per process holds or waits on a pooled connection for a given parent, and
	// a fixed order across the two layers rules out a lock-order inversion.
	// Residual: the process mutex is a plain sync.Mutex, so a goroutine waiting
	// on it cannot observe ctx cancellation — it parks until the holder's forge
	// calls return (the accepted #1936 stageAdmissionLocks posture). The wait on
	// THIS lock is ctx-aware.
	WithConsolidatedPROpenLock(ctx context.Context, parentRunID uuid.UUID, fn func(context.Context) error) error
}

// DivergenceAnswerLocker is an OPTIONAL capability on the concrete postgres
// repo: the cross-process per-question mutual exclusion for
// POST /v0/runs/{run_id}/divergence/{sequence}/answer (#3891). The server runs
// the answer verb's already-answered re-read, the doctrine_change filing and
// the precedent_divergence_answered append inside it, so two concurrent
// submissions for one question cannot both pass the check and both file.
//
// Kept OFF the Repository interface for the same reason as
// ConsolidatedPROpenLocker (widening Repository would break every
// manually-written full-interface test fake) and probed with a type assertion
// by its consumer. A repo without it (the in-memory fakes) runs the section
// unserialized.
type DivergenceAnswerLocker interface {
	// WithDivergenceAnswerLock runs fn while holding a cross-process mutual
	// exclusion keyed on (runID, sequence). A concurrent call for the SAME
	// (run, sequence) waits (a try-lock poll holding no connection between
	// tries) until the holder's fn returns; a different sequence or run never
	// contends for the same lock, though every call may wait, bounded by ctx,
	// for a slot on the pool-wide pglock holder budget every pglock helper
	// shares (#4591). When the lock cannot be acquired (a database error, or
	// ctx cancelled while waiting) fn is NOT run and the error is returned;
	// fn's own error is returned unchanged. fn's ctx carries the lock's fn
	// deadline and is marked as inside a pglock lock, so fn must not take
	// another pglock lock (pglock.ErrNestedLock). When fn returned nil but the
	// unlock failed or found no lock, the call returns an error wrapping
	// pglock.ErrLockLapsed (the exclusion may have lapsed).
	WithDivergenceAnswerLock(ctx context.Context, runID uuid.UUID, sequence int64, fn func(context.Context) error) error
}

// AccountGetter is the cheap tenant-account lookup (ADR-057 / E44.5) that
// returns just a run's account_id ("" for an untenanted NULL row, the account
// UUID string otherwise) without materializing the whole run.
//
// It is REQUIRED, not optional: Repository embeds it (E44.11 / #2074), so
// every Repository implementation must resolve a run's account. The named
// interface survives as a readable name for the capability and as the anchor
// for the `var _ run.AccountGetter = run.Repository(nil)` compile-time
// assertion that a future refactor pulling the method back off Repository must
// break.
//
// The bearer-auth mcp:run path calls it UNCONDITIONALLY — there is no
// type-assertion degrade left, so a wiring gap can no longer produce an
// accountless mcp identity (the #2074 exposure). Returning "" with a nil error
// is the untenanted happy path (empty AccountID, allowed); ANY error fails
// CLOSED with 503. BaseFake provides a stub so a fake embedding it satisfies
// Repository.
type AccountGetter interface {
	GetRunAccountID(ctx context.Context, id uuid.UUID) (string, error)
}
