// Package orchestrator owns the "after stage N succeeds, dispatch
// stage N+1" loop. The webhook dispatcher (PR #121) creates the
// Run + every Stage row up front but only fires workflow_dispatch
// for the first stage. Subsequent stages stay in `pending` until
// this orchestrator advances them — typically called from the
// approval handler after a gate passes.
//
// Advance is idempotent at every step: if the next pending stage
// has already been transitioned to dispatched (by a redelivered
// approval, by a parallel orchestrator call), the underlying
// state-machine accepts the same-state re-application as a no-op.
//
// Today the orchestrator only fires workflow_dispatch for agent
// stages. Human stages transition to awaiting_approval directly so
// the next approval can come in. v0.x adds notification fan-out
// for human stages (Slack ping, GitHub assignment, etc.).
package orchestrator

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/budget"
	"github.com/kuhlman-labs/fishhawk/backend/internal/defaultbranch"
	"github.com/kuhlman-labs/fishhawk/backend/internal/drive"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/runnerbackend"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
	"github.com/kuhlman-labs/fishhawk/backend/internal/wavecoverage"
)

// GitHubAPI is the slice of githubclient.Client the orchestrator
// uses. Extracting an interface lets tests substitute a stub.
type GitHubAPI interface {
	DispatchWorkflow(ctx context.Context, scope forge.CredentialScope,
		repo forge.RepoRef, workflowFile, ref string,
		inputs githubclient.DispatchInputs) error
	// EnableAutoMerge queues a PR for auto-merge once branch
	// protection clears (#255 / ADR-017). Used by routine_change-
	// style workflows whose review stage is a check-only gate.
	EnableAutoMerge(ctx context.Context, scope forge.CredentialScope,
		repo forge.RepoRef, prNumber int,
		method forge.MergeMethod) error
	// CreatePullRequest opens the single consolidated PR for a
	// decomposed parent run (#714 / ADR-032) once all children have
	// pushed to the shared branch. Returns ErrPullRequestExists when a
	// PR already exists for head/base — GitHub does not reliably return
	// it for two creates landing sub-second apart (#4110), so the open is
	// serialized by the once-only guard rather than relying on it.
	CreatePullRequest(ctx context.Context, scope forge.CredentialScope,
		repo forge.RepoRef, head, base, title, body string) (*forge.PullRequest, error)
	// ListOpenPullRequestsByHead recovers the existing open PR for a
	// head branch — used by the consolidated-PR open BEFORE creating (adopt
	// an already-open PR, #4110) and to resolve the URL after
	// CreatePullRequest returns ErrPullRequestExists (#714).
	ListOpenPullRequestsByHead(ctx context.Context, scope forge.CredentialScope,
		repo forge.RepoRef, headBranch, base string) ([]forge.PullRequest, error)
	// GetBranchSHA resolves a branch ref to its tip SHA, reporting
	// absence as (_, false, nil). Used by the fan-in step (ADR-041 /
	// #1142) to read the base ref and probe the consolidated branch.
	GetBranchSHA(ctx context.Context, scope forge.CredentialScope,
		repo forge.RepoRef, branch string) (string, bool, error)
	// CreateRef creates a branch ref at sha (idempotent on a 422
	// "already exists"). The fan-in step creates the consolidated branch
	// from the run's base ref when it does not yet exist (ADR-041 /
	// #1142 — under E24.1 nobody else creates it).
	CreateRef(ctx context.Context, scope forge.CredentialScope,
		repo forge.RepoRef, branch, sha string) error
	// MergeBranch performs a server-side merge of head into base,
	// returning the resulting merge commit SHA (empty on a 204 nothing-to-
	// merge) and ErrMergeConflict on a 409. The fan-in step merges each
	// succeeded slice branch onto the consolidated branch in slice order
	// (ADR-041 / #1142) and records each merge SHA in slices_integrated so
	// the ADR-035 lineage guard attributes the integration merges (#1459).
	MergeBranch(ctx context.Context, scope forge.CredentialScope,
		repo forge.RepoRef, base, head, commitMessage string) (string, error)
}

// ConsolidatedReviewDispatcher dispatches the gating agent implement
// review against a decomposed parent's consolidated PR diff (#1060) after
// Advance dispatches the parent's review stage — or, when acceptance runs
// ahead of review, its acceptance stage (#4785). It is implemented
// server-side (*server.Server): the review machinery depends on the
// orchestrator, so calling it from here directly would close an import
// cycle. The dispatch is best-effort and idempotent — the implementation
// dedups on its own started-key and no-ops for non-decomposed runs — so
// the orchestrator fires it fire-and-forget.
type ConsolidatedReviewDispatcher interface {
	DispatchConsolidatedReview(ctx context.Context, parentRunID uuid.UUID, base, head string)
}

// FanInVerifyGate answers whether a decomposed parent's consolidated head has a
// SETTLED ADR-090 merge-candidate verify (#4785): passed, not_required or
// failed. It is implemented server-side (*server.Server), which owns the
// merge-candidate verify chain, so the orchestrator cannot read it without an
// import cycle. Advance consults it before dispatching a decomposed parent's
// acceptance stage in a workflow that orders acceptance ahead of review, and
// holds acceptance `pending` while it answers false. The hook is READ-ONLY:
// starting the verify-only pass stays inside DispatchConsolidatedReview's
// detached goroutine, so Advance can never re-enter itself through it.
type FanInVerifyGate interface {
	FanInVerifySettled(ctx context.Context, runID uuid.UUID, base, branch string) (FanInVerifyAnswer, error)
}

// FanInVerifyAnswer is the FanInVerifyGate's answer (#4792). Settled false
// holds acceptance. Settled true releases it, and a non-empty UnavailableReason
// (one of the FanInVerifyUnavailable* constants) only ever accompanies
// Settled=true: acceptance was released with NO verify consulted because the
// hook could not look (no run repository, no forge compare). The hook stays
// read-only and writes no audit row; the orchestrator, the only layer that sees
// every fail-open arm, logs and records the reason. UnavailableDetail is a
// bounded, server-built string (never a wrapped upstream error).
//
// HeadSHA (#4846) is the consolidated head the answer judged: set on every
// compare-derived answer (settled or not) and empty on every arm that compared
// nothing (no run repository, a child, no children, a forge that is not wired).
// Advance carries it onto a decomposed parent's acceptance short-circuit verdict
// as head_sha, so the verdict names the head it covers.
type FanInVerifyAnswer struct {
	Settled           bool
	HeadSHA           string
	UnavailableReason string
	UnavailableDetail string
}

// RunCancelledObserver is notified AFTER completeRun resolves a run to the
// `cancelled` terminal state (#3389) — the PR-closed-without-merge path,
// where a review stage cancelled by the forge event cancels the run without
// any server-side cancel verb firing. It is implemented server-side
// (*server.Server), which owns the audit + approval-chain machinery the
// observer needs, so the orchestrator cannot call it directly without an
// import cycle. `source` names the cancel sink ("stage_cancelled" from here).
// Best-effort and fire-and-forget: the implementation never returns an error
// and the orchestrator never blocks on it.
type RunCancelledObserver interface {
	OnRunCancelled(ctx context.Context, runID uuid.UUID, source string)
}

// AutoMergeHold reports why a run's pull request must not be handed to forge
// auto-merge (ADR-180 point 5, #5444): another run published it, or that could
// not be established. Implemented by *server.Server, which owns the
// publication records.
type AutoMergeHold interface {
	AutoMergeHeld(ctx context.Context, r *run.Run) error
}

// EffectiveAcceptanceResolver resolves the EFFECTIVE acceptance verification
// for a run (#3181): the approved plan's verification with its
// acceptance_criteria replaced by the run's effective live set — operator
// retirements removed, restatements applied, operator-added criteria appended
// — as recorded on the run's approval chain. It is implemented server-side
// (*server.Server), which owns the approval-chain machinery, so the
// orchestrator cannot compute it without an import cycle. The short-circuit
// predicates in tryShortCircuitAcceptanceCore evaluate its result; an error
// makes the caller fall back to the plan's verification verbatim.
type EffectiveAcceptanceResolver interface {
	EffectiveAcceptanceVerification(ctx context.Context, runID uuid.UUID, p *plan.Plan) (plan.Verification, error)
}

// SliceConcernImporter copies every open HIGH or MEDIUM review concern of a
// decomposed parent's succeeded children into the parent's own concern ledger
// at fan-in (E94.1 / #4692, ADR-117 D2), so the parent's fix-up routing, the
// consolidated review and the merge-eligibility leg see them. It is
// implemented server-side (*server.Server), which owns the concern store and
// the audit chain, so the orchestrator cannot call it directly without an
// import cycle. It is idempotent: an already-imported child concern is a
// no-op, so every fan-in pass may call it with the full succeeded set.
type SliceConcernImporter interface {
	ImportSliceConcerns(ctx context.Context, parentRunID uuid.UUID, childRunIDs []uuid.UUID) error
}

// Orchestrator wires the run repository to a GitHub client to
// advance a run's stages. Construct directly via the public fields;
// every dependency is required (the orchestrator no-ops if any is
// nil, but production callers should always wire all four).
type Orchestrator struct {
	Runs   run.Repository
	GitHub GitHubAPI
	Logger *slog.Logger

	// Artifacts is the artifact repository the fanout helper reads to
	// load the approved plan. When nil, decomposition detection is
	// disabled and Advance falls through to the legacy single-implement
	// path even on plans that declare sub_plans.
	Artifacts artifact.Repository

	// Audit emits plan_decomposed entries when the orchestrator mints
	// child runs. Nil-safe; a nil Audit means the fanout still happens
	// but the audit is dropped (logged at warn).
	Audit audit.Repository

	// DefaultBranch resolves a repository's base branch from the forge
	// default_branch (#4660) for the consolidated PR, the fan-in base and
	// the consolidated-review trigger. Nil means every base read refuses
	// with resolver_unconfigured — never a guessed branch. fishhawkd wires
	// the githubclient's shared resolver (githubclient.Client.DefaultBranches)
	// so these reads share one TTL cache with the server.
	DefaultBranch defaultbranch.Source

	// ActionsWorkflowFile is the customer-side .github/workflows/
	// file. Defaults to "fishhawk.yml" at use time.
	ActionsWorkflowFile string

	// ConsolidatedReview, when wired, dispatches the gating consolidated
	// implement review for a decomposed parent run after Advance
	// dispatches the parent's review stage with the consolidated PR
	// present (#1060), or its acceptance stage when acceptance runs ahead
	// of review (#4785), or to re-enter D5 on recovery (#5920). Nil disables the dispatch — ordinary (non-
	// decomposed) runs and the CLI/dev posture are unaffected.
	ConsolidatedReview ConsolidatedReviewDispatcher

	// RunCancelled, when wired, is notified after completeRun transitions a
	// run to `cancelled` (#3389) so the server can record any approved
	// acceptance-scenario retirement the cancel dropped. Wired by server.New
	// as a back-reference exactly like ConsolidatedReview; nil = the CLI/dev
	// posture, no observer, no notification. Never fired on a failed or
	// succeeded resolution.
	RunCancelled RunCancelledObserver

	// AutoMergeHold, when wired, is asked before forge auto-merge is enabled;
	// an error stops the call and leaves the stage dispatched, as a failed
	// forge call does.
	// Wired by server.New. Nil = the CLI/dev posture.
	AutoMergeHold AutoMergeHold

	// EffectiveAcceptance, when wired, resolves the EFFECTIVE acceptance
	// verification (#3181) the three acceptance short-circuit predicates
	// evaluate, so an operator-added drivable criterion on an otherwise
	// all-skip-with-basis plan makes the acceptance stage dispatch instead of
	// settling to not_validated with the added criterion never driven. Wired
	// by server.New as a back-reference exactly like RunCancelled. Nil = the
	// CLI/dev posture: the predicates read the approved plan verbatim, which
	// is also the fallback on a resolver error (WARN-logged).
	EffectiveAcceptance EffectiveAcceptanceResolver

	// FanInVerify, when wired, holds a decomposed parent's never-dispatched
	// acceptance stage `pending` until the consolidated head's fan-in
	// merge-candidate verify settles (#4785), in a workflow that orders
	// acceptance before review. It may also implement FanInRecoveryGate
	// to protect a reopened first round (#5920). Wired by server.New as a back-reference
	// exactly like ConsolidatedReview / EffectiveAcceptance. Nil = the
	// CLI/dev posture: acceptance dispatches as before (the consolidated PR is
	// still opened first and the consolidated review still fired).
	FanInVerify FanInVerifyGate

	// ChildPRRecovery checks one exact pushed entry while opening the parent
	// PR. Only a disposition crosses this boundary (ADR-174).
	ChildPRRecovery func(context.Context, *audit.Entry) ChildPRRecovery

	// SliceConcerns, when wired, imports the succeeded children's open HIGH
	// and MEDIUM concerns into the parent's ledger on every fan-in pass
	// (E94.1 / #4692, ADR-117 D2), immediately before slices_integrated is
	// written. Wired by server.New as a back-reference exactly like
	// ConsolidatedReview / RunCancelled. Nil = the CLI/dev posture: nothing
	// is imported. A non-nil importer's error FAILS the fan-in pass closed:
	// no slices_integrated row is written and the parent stays parked.
	SliceConcerns SliceConcernImporter

	// MaxParallelChildren is the global default cap on how many decomposed
	// child runs may dispatch concurrently (E24.6 / #1146), wired from
	// server.Config.MaxParallelChildren (FISHHAWKD_MAX_PARALLEL_CHILDREN).
	// fanoutIfDecomposed resolves the effective cap from the run's cached
	// workflow spec via spec.EffectiveMaxParallel(MaxParallelChildren) and
	// surfaces it (log + plan_decomposed payload). 0 = unlimited. This is
	// the cap RESOLUTION seam only; concurrency throttling that consumes
	// the resolved value lands in E24.3 (#1143) — all children are still
	// minted here.
	MaxParallelChildren int

	// Drive, when wired, emits the run_auto_advanced audit trail for the
	// decomposed-child dispatch (RuleChildrenDispatch, E24.3 / #1143) so
	// each concurrent child dispatch is attributable to a named rule.
	// Nil-safe: Engine.Record/Recorded guard a nil receiver, so an
	// unwired Drive disables the audit while DispatchDecomposedChildren
	// still dispatches the children (the dispatch is the shipped
	// behavior; the audit is pure observability).
	Drive *drive.Engine

	// ExternalURL is the operator-facing base URL used to render the
	// consolidated PR body's audit-log footer (#1774), mirroring the
	// runner's cfg.backendURL for the single-run implement PR. Wired from
	// server.Config.ExternalURL in newStageOrchestrator. Empty (the CLI/dev
	// posture) degrades the audit-log URL to a relative `/v0/runs/<id>/audit`,
	// matching the defensive nil-URL posture elsewhere in this file.
	ExternalURL string

	// stageAdmissionLocks fences Advance and TryShortCircuitAcceptance
	// against each other and the concurrent host-dispatch spawn
	// marker (server.handleHostDispatchStage) WITHIN one fishhawkd process
	// (#1936). It maps a stage UUID -> *sync.Mutex; LockStageAdmission is the
	// shared accessor. Zero-value usable — the struct-literal
	// construction used throughout production wiring and tests needs no
	// constructor change (sync.Map's zero value is ready, and each mutex is
	// created lazily via LoadOrStore).
	//
	// DELIBERATELY NEVER EVICTS (binding condition 2, #1936): one mutex per
	// admission-touched stage per process lifetime, negligible at v0 volume.
	// Eviction is not an oversight — deleting a key while a concurrent
	// LoadOrStore could observe it is a correctness hazard (two callers ending up
	// on different mutex instances for the same stage, defeating the fence) not
	// worth the handful of bytes reclaimed. Do NOT add eviction.
	//
	// The fence is single-process only. The multi-replica upgrade is a
	// DB-transactional walk; out of scope for v0, which deploys a single replica
	// (docs/deploy/kubernetes.md). A two-process race is exactly what an
	// in-process lock cannot serialize, so the residual is documented rather than
	// silently claimed closed.
	stageAdmissionLocks sync.Map

	// consolidatedPROpenLocks is the IN-PROCESS layer of the decomposed
	// parent's once-only consolidated-PR open (#4110): parent run UUID ->
	// *sync.Mutex, taken by lockConsolidatedPROpen around maybeOpenConsolidatedPR's
	// critical section. Zero-value usable and DELIBERATELY NEVER EVICTS, for
	// the same reason stageAdmissionLocks does not (an eviction racing a
	// LoadOrStore could hand two callers different mutexes for one parent):
	// one mutex per decomposed parent per process lifetime. The cross-process
	// layer is run.ConsolidatedPROpenLocker, always taken SECOND.
	consolidatedPROpenLocks sync.Map

	// fanInSettleLocks is the IN-PROCESS per-parent fan-in settle mutex
	// (#4610): parent run UUID -> *sync.Mutex, taken by LockFanInSettle around
	// every decomposed-parent settle's re-read-stage -> IntegrateSlices ->
	// awaiting_children CAS -> audit critical section, by all three settlers
	// (maybeAdvanceDecomposedParent, the childcompletion sweeper, the
	// /consolidate handler). Zero-value usable and DELIBERATELY NEVER EVICTS,
	// for the same reason consolidatedPROpenLocks does not (an eviction racing
	// a LoadOrStore could hand two callers different mutexes for one parent):
	// one mutex per decomposed parent per process lifetime. The cross-process
	// backstop is run.SettleAwaitingChildrenStage's compare-and-swap.
	fanInSettleLocks sync.Map

	// fanInHolds counts consecutive decomposed-parent acceptance holds per
	// parent run (#4785), guarded by fanInHoldMu, so the hold log line carries
	// a hold_attempt that tells a repeated hold (the verify-only pass never
	// started — no trigger row) from the first. Observability only: in-process,
	// reset on release and on restart.
	fanInHoldMu sync.Mutex
	fanInHolds  map[uuid.UUID]int
}

// lockConsolidatedPROpen acquires the in-process consolidated-PR-open mutex
// for a parent run and returns its unlock function (#4110). Caller MUST invoke
// the returned unlock exactly once (defer it). Not reentrant, and not
// ctx-aware: a waiter parks until the holder's forge calls return.
func (o *Orchestrator) lockConsolidatedPROpen(runID uuid.UUID) func() {
	m, _ := o.consolidatedPROpenLocks.LoadOrStore(runID, &sync.Mutex{})
	// LoadOrStore only ever stores a *sync.Mutex, so the assertion cannot fail.
	mu, _ := m.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// LockFanInSettle acquires the in-process fan-in settle mutex for a decomposed
// parent run and returns its unlock function (#4610). Every settler of a
// decomposed parent's awaiting_children stage takes it — the event-driven
// maybeAdvanceDecomposedParent, the childcompletion sweeper (through the
// fishhawkd adapter) and the POST /v0/runs/{run_id}/consolidate handler — and
// RE-READS the stage inside it, so a waiter that finds the parent already
// settled does nothing. Caller MUST invoke the returned unlock exactly once.
// Not reentrant, and not ctx-aware (the accepted #1936 posture shared with
// lockConsolidatedPROpen): a waiter parks until the holder's IntegrateSlices
// forge calls return.
//
// Lock order: it is taken FIRST and is NEVER held across Advance, so it never
// nests with the consolidated-PR-open locks Advance takes. A settler releases
// it after its settle transition and audit append and only then calls Advance.
func (o *Orchestrator) LockFanInSettle(runID uuid.UUID) func() {
	m, _ := o.fanInSettleLocks.LoadOrStore(runID, &sync.Mutex{})
	// LoadOrStore only ever stores a *sync.Mutex, so the assertion cannot fail.
	mu, _ := m.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// withConsolidatedPROpenDBLock runs fn under the run repository's
// cross-process consolidated-PR-open lock when the repository implements
// run.ConsolidatedPROpenLocker (production postgres), propagating a lock
// error WITHOUT running fn — the open is never attempted unguarded. A
// repository without the capability (the in-memory fakes) runs fn directly;
// the in-process mutex the caller already holds still serializes it.
func (o *Orchestrator) withConsolidatedPROpenDBLock(ctx context.Context, runID uuid.UUID, fn func(context.Context) error) error {
	locker, ok := o.Runs.(run.ConsolidatedPROpenLocker)
	if ok {
		return locker.WithConsolidatedPROpenLock(ctx, runID, fn)
	}
	return fn(ctx)
}

// LockStageAdmission acquires the per-stage admission mutex for stageID and
// returns its unlock function (#1936). It is the single fence shared by the
// acceptance paths in Advance, TryShortCircuitAcceptance and the
// host-dispatch spawn marker (server.handleHostDispatchStage): holding it across
// each side's read -> admissibility/eligibility check -> transition serializes
// the callers so the marker cannot observe a walk-intermediate 'dispatched' and
// proceed to spawn while the walk continues to succeeded. The mutex is created
// lazily on first use (LoadOrStore) and never evicted — see the
// stageAdmissionLocks field comment for the accepted-trade-off rationale.
//
// Caller MUST invoke the returned unlock exactly once (defer it). The lock is a
// plain sync.Mutex, so it is NOT reentrant: no code path acquires it twice on
// one goroutine (host-dispatch never re-enters, and TryShortCircuitAcceptance
// releases it BEFORE the Advance re-entry).
func (o *Orchestrator) LockStageAdmission(stageID uuid.UUID) func() {
	m, _ := o.stageAdmissionLocks.LoadOrStore(stageID, &sync.Mutex{})
	// LoadOrStore only ever stores a *sync.Mutex, so the assertion cannot fail;
	// the two-value form keeps errcheck happy without a superfluous nil branch.
	mu, _ := m.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// DeployAheadNotSucceeded returns the first deploy-typed stage sequenced BEFORE
// target whose state is anything other than succeeded, or nil when every
// earlier deploy stage succeeded (or there is none) — the post-deploy hold
// (E35.1 / #1598, ADR-053). A stage behind a deploy is dispatchable ONLY once
// that deploy SUCCEEDED: awaiting approval, in flight, failed, cancelled and
// superseded all hold it, because the stage after a deploy (a post-deploy
// acceptance stage) validates the deployed environment and a deploy that did
// not succeed left nothing valid to validate. Keying on "non-terminal" alone is
// NOT enough: ResolveDeploymentFromPollState commits the deploy's failure
// before the run advance that fails the run, so a `failed` deploy under a
// still-`running` run is a reachable window.
//
// Pure (no I/O) and exported because both admission surfaces enforce it:
// Orchestrator.Advance before it parks or dispatches its next pending stage,
// and the host-dispatch spawn marker (server.handleHostDispatchStage) before
// its admitting CAS. stages need not be ordered; the result is the
// lowest-sequenced match when they are (the repository orders by sequence).
func DeployAheadNotSucceeded(stages []*run.Stage, target *run.Stage) *run.Stage {
	if target == nil {
		return nil
	}
	for _, s := range stages {
		if s == nil || s.ID == target.ID {
			continue
		}
		if s.Type == run.StageTypeDeploy && s.Sequence < target.Sequence && s.State != run.StageStateSucceeded {
			return s
		}
	}
	return nil
}

// PlanAheadNotSucceeded returns the first plan stage sequenced BEFORE target
// that has not succeeded, or nil. Stages behind a plan stage work from its
// approved plan, so none of them starts before the plan stage has succeeded.
//
// Pure like DeployAheadNotSucceeded, and enforced by the same admission
// surfaces: Advance, TryShortCircuitAcceptance and the host-dispatch marker.
// They read the stages before they start one, and the answer still holds then:
// the repository never moves a plan stage out of succeeded
// (run.ErrPlanStageSettled).
func PlanAheadNotSucceeded(stages []*run.Stage, target *run.Stage) *run.Stage {
	if target == nil {
		return nil
	}
	for _, s := range stages {
		if s != nil && s.Type == run.StageTypePlan && s.Sequence < target.Sequence && s.State != run.StageStateSucceeded {
			return s
		}
	}
	return nil
}

// Outcome describes what Advance did. Useful for telemetry and
// for callers (the approval handler) that want to react to
// "run completed" vs "next stage dispatched."
type Outcome string

// Outcome values.
const (
	OutcomeDispatched   Outcome = "dispatched"    // a next stage was dispatched
	OutcomeRunCompleted Outcome = "run_completed" // no more stages; run transitioned to succeeded
	OutcomeDecomposed   Outcome = "decomposed"    // parent's implement stage parked in awaiting_children; N child runs minted
	OutcomeNoOp         Outcome = "noop"          // run not in a state that accepts advancement
)

// Advance looks at the run's stages and transitions the next
// pending one to dispatched, firing workflow_dispatch when the
// stage is agent-driven. If no pending stage remains, the run
// itself transitions to succeeded.
//
// A failed or cancelled stage completes the run (failed / cancelled), with
// ONE exception (#4356, #4426): a category-C (infrastructure) failure of an
// acceptance or implement stage PARKS the run instead — Advance returns
// OutcomeNoOp, the run stays running and the stage stays failed and
// retry-eligible — unless the merge already overtook it
// (run.ClassifyInfraFailurePark's post-merge carve-out), the failed implement
// stage is a decomposed parent's fan-in or a re-opened pass (the
// implement-only exclusions; the one re-opened pass that parks is an
// operator's runner-loss reap of a live merge-candidate verify-only pass,
// #4816), or the stage has spent
// run.InfraFailureParkRetryBudget parks, in which case the run fails and a
// stage_infra_park_budget_exhausted row says why.
//
// Errors from the underlying repos surface as wrapped errors;
// callers usually log + acknowledge rather than retry. The
// orchestrator is intended to be called from a request handler,
// not from a background loop.
func (o *Orchestrator) Advance(ctx context.Context, runID uuid.UUID) (Outcome, error) {
	return o.advance(ctx, runID, advanceNormal, nil)
}

// InitializeHumanReviewFirst only initializes the first human review. Unlike
// Advance, it cannot dispatch a later stage if another publisher parks the
// review between the caller's eligibility check and this fresh repository read.
func (o *Orchestrator) InitializeHumanReviewFirst(ctx context.Context, runID uuid.UUID) (Outcome, error) {
	return o.advance(ctx, runID, firstHumanReviewOnly, nil)
}

// AdvanceRetriedStage also returns the dispatch disposition of the requested
// stage. A walk that advanced a different stage or reached a gate leaves it
// empty. Capture it during dispatch because the host can claim a park before
// the retry handler reads the stage back.
func (o *Orchestrator) AdvanceRetriedStage(ctx context.Context, runID, stageID uuid.UUID) (run.StageState, error) {
	receipt := retryDispatch{stageID: stageID}
	_, err := o.advance(ctx, runID, advanceNormal, &receipt)
	return receipt.state, err
}

type retryDispatch struct {
	stageID uuid.UUID
	state   run.StageState
}

type advanceMode int

const (
	advanceNormal advanceMode = iota
	firstHumanReviewOnly
	afterFirstReviewStart
)

// AdvanceAfterFirstReviewStart wakes pending acceptance after the winning
// first start append (#5920). The round already exists. Suppress its re-fire
// even if a short circuit immediately advances to human review.
func (o *Orchestrator) AdvanceAfterFirstReviewStart(ctx context.Context, runID uuid.UUID) (Outcome, error) {
	return o.advance(ctx, runID, afterFirstReviewStart, nil)
}

// advance walks the run once. A start that the repository refuses because an
// implement stage was reopened after the walk had read the stages is a hold like
// any other: the end of that stage advances the run again.
func (o *Orchestrator) advance(ctx context.Context, runID uuid.UUID, mode advanceMode, retry *retryDispatch) (Outcome, error) {
	out, err := o.advanceOnce(ctx, runID, mode, retry)
	var held run.ImplementNotFinishedError
	if errors.As(err, &held) {
		o.logImplementHold(ctx, runID, held.StageID, held.ImplementStageID, held.ImplementState)
		return OutcomeNoOp, nil
	}
	return out, err
}

func (o *Orchestrator) logImplementHold(ctx context.Context, runID, stageID, implementID uuid.UUID, state run.StageState) {
	o.logger().LogAttrs(ctx, slog.LevelInfo, "orchestrator advance no-op: stage held until the implement stage has finished",
		slog.String("run_id", runID.String()),
		slog.String("stage_id", stageID.String()),
		slog.String("implement_stage_id", implementID.String()),
		slog.String("implement_state", string(state)),
	)
}

func (o *Orchestrator) advanceOnce(ctx context.Context, runID uuid.UUID, mode advanceMode, retry *retryDispatch) (Outcome, error) {
	if o.Runs == nil {
		return OutcomeNoOp, errors.New("orchestrator: Runs is nil")
	}

	r, err := o.Runs.GetRun(ctx, runID)
	if err != nil {
		return OutcomeNoOp, fmt.Errorf("orchestrator: get run: %w", err)
	}
	if r.State.IsTerminal() {
		// Already done — nothing to advance.
		return OutcomeNoOp, nil
	}

	stages, err := o.Runs.ListStagesForRun(ctx, runID)
	if err != nil {
		return OutcomeNoOp, fmt.Errorf("orchestrator: list stages: %w", err)
	}

	if mode == firstHumanReviewOnly {
		if len(stages) == 0 {
			return OutcomeNoOp, nil
		}
		first := stages[0]
		if first.Sequence != 0 || first.Type != run.StageTypeReview || first.ExecutorKind != run.ExecutorHuman ||
			(first.State != run.StageStatePending && first.State != run.StageStateDispatched && first.State != run.StageStateRunning) {
			return OutcomeNoOp, nil
		}
		stages = stages[:1]
	}

	// Walk pending → running before any stage transitions so the
	// terminal target (succeeded / failed) is reachable. The state
	// machine rejects pending → terminal directly; without this
	// step every run that completes its stages stays stuck in
	// pending. Idempotent on subsequent Advance calls (same-state
	// transitions are no-ops at the repo layer).
	if r.State == run.StatePending {
		updated, err := o.Runs.TransitionRun(ctx, r.ID, run.StateRunning)
		if err != nil {
			return OutcomeNoOp, fmt.Errorf("orchestrator: transition run to running: %w", err)
		}
		r = updated
	}

	// Find the next pending stage in sequence order. The
	// repository returns stages ordered by sequence ascending, so
	// we walk and pick the first non-terminal pending one.
	//
	// If we hit a failed or cancelled stage before finding a
	// pending one, the run is over — completing as failed (or
	// cancelled) is correct, and dispatching downstream stages
	// would be wrong because the upstream output they depended on
	// never landed. The #4356 / #4426 / #4816 exception: a category-C
	// acceptance, first-execution non-decomposed-parent implement, or
	// operator-reaped live merge-candidate verify-pass implement, failure
	// parks the run (see run.ClassifyInfraFailurePark) — nothing downstream
	// is dispatched, the run just stays running.
	var next *run.Stage
	var gated *run.Stage
	for _, s := range stages {
		if s.State == run.StageStateFailed || s.State == run.StageStateCancelled {
			if s.State == run.StageStateFailed {
				park, history, err := o.classifyInfraFailurePark(ctx, r, stages, s)
				if err != nil {
					return OutcomeNoOp, err
				}
				if park == run.InfraParkRetryable {
					o.logger().LogAttrs(ctx, slog.LevelInfo, "orchestrator advance no-op: stage failed category C; run parked retry-eligible",
						slog.String("run_id", r.ID.String()),
						slog.String("stage_id", s.ID.String()),
						slog.String("stage_type", string(s.Type)),
						slog.String("failure_reason", derefString(s.FailureReason)),
						slog.Int("prior_parks", history.PriorParks),
						slog.Int("budget", run.InfraFailureParkRetryBudget),
					)
					if !history.CurrentEpisodeParked {
						o.emitInfraParked(ctx, r, s, history)
					}
					return OutcomeNoOp, nil
				}
				if park == run.InfraParkBudgetExhausted {
					return o.completeRunInfraParkExhausted(ctx, r, stages, s, history)
				}
			}
			return o.completeRun(ctx, r, stages)
		}
		// A human review-first initializer can be interrupted between its
		// mechanical transitions. Resume that walk, never an agent execution.
		resumeHumanReview := s.Sequence == 0 && s.Type == run.StageTypeReview && s.ExecutorKind == run.ExecutorHuman &&
			(s.State == run.StageStateDispatched || s.State == run.StageStateRunning)
		if s.State == run.StageStatePending || resumeHumanReview {
			next = s
			break
		}
		if !s.State.IsTerminal() && gated == nil {
			// Non-terminal but not pending: dispatched, running,
			// awaiting_approval, or awaiting_children — an open gate or
			// in-flight stage.
			gated = s
		}
	}

	if mode == firstHumanReviewOnly && next == nil {
		return OutcomeNoOp, nil
	}
	if next == nil {
		// #968: a run must never roll up succeeded while a gate is still
		// open or a stage is in flight. With nothing pending but a
		// non-terminal stage present (e.g. a review re-parked at
		// awaiting_approval), there is nothing to dispatch AND nothing to
		// complete — stay running at the gate.
		if gated != nil {
			o.logger().LogAttrs(ctx, slog.LevelInfo, "orchestrator advance no-op: stage non-terminal, nothing pending",
				slog.String("run_id", r.ID.String()),
				slog.String("stage_id", gated.ID.String()),
				slog.String("stage_state", string(gated.State)),
			)
			return OutcomeNoOp, nil
		}
		// Every stage has terminated successfully. completeRun
		// transitions the run to succeeded.
		return o.completeRun(ctx, r, stages)
	}

	// Review-first human gates have no preceding runner to provide their PR.
	// Keep the run live but the gate undispatched until that declared input
	// arrives. A missing URL is never evidence of operator-approval consent.
	if next.Sequence == 0 && next.Type == run.StageTypeReview && next.ExecutorKind == run.ExecutorHuman &&
		(r.PullRequestURL == nil || *r.PullRequestURL == "") {
		parsed, err := spec.ParseBytes(r.WorkflowSpec)
		if err != nil {
			return OutcomeNoOp, fmt.Errorf("orchestrator: resolve review-first inputs: %w", err)
		}
		wf, ok := parsed.Workflows[r.WorkflowID]
		if !ok || len(wf.Stages) == 0 || wf.Stages[0].Type != spec.StageTypeReview || !wf.Stages[0].Executor.Human {
			return OutcomeNoOp, fmt.Errorf("orchestrator: review-first workflow declaration unavailable")
		}
		if spec.StageDeclaresPullRequestInput(wf.Stages[0]) {
			return OutcomeNoOp, nil
		}
	}

	// E35.1 (#1598, ADR-053): post-deploy hold. The walk above records a
	// non-terminal stage as `gated` but keeps walking to the first PENDING one,
	// so a stage sequenced after a deploy would be dispatched while that deploy
	// is still awaiting approval or in flight (finishApprovalAdvance re-enters
	// Advance right after the deploy approval parks the deploy at
	// awaiting_deployment). A stage behind an earlier deploy stage advances only
	// once EVERY earlier deploy SUCCEEDED (DeployAheadNotSucceeded). A failed or
	// cancelled deploy never reaches here — the walk routes it to completeRun —
	// so on this path the hold fires on an in-flight deploy. Placed BEFORE the
	// deploy pre-execution park, so a SECOND deploy stage behind an in-flight
	// first deploy also stays `pending` rather than parking at
	// awaiting_deploy_approval. A plan stage holds later stages the same way
	// (PlanAheadNotSucceeded below); no other predecessor type does.
	if held := DeployAheadNotSucceeded(stages, next); held != nil {
		o.logger().LogAttrs(ctx, slog.LevelInfo, "orchestrator advance no-op: stage held behind an unsucceeded deploy stage",
			slog.String("run_id", r.ID.String()),
			slog.String("stage_id", next.ID.String()),
			slog.String("deploy_stage_id", held.ID.String()),
			slog.String("deploy_state", string(held.State)),
		)
		return OutcomeNoOp, nil
	}

	// The walk also passes a plan stage that is dispatched, running or at its
	// gate. The stages behind it wait until it has succeeded.
	if held := PlanAheadNotSucceeded(stages, next); held != nil {
		o.logger().LogAttrs(ctx, slog.LevelInfo, "orchestrator advance no-op: stage held until the plan stage has succeeded",
			slog.String("run_id", r.ID.String()),
			slog.String("stage_id", next.ID.String()),
			slog.String("plan_stage_id", held.ID.String()),
			slog.String("plan_state", string(held.State)),
		)
		return OutcomeNoOp, nil
	}

	// ADR-038 (#1384): a deploy stage's effect IS the side effect, so its
	// gate is PRE-execution. Park the pending deploy stage at its
	// pre-execution approval gate (pending → awaiting_deploy_approval) and
	// return WITHOUT dispatching — nothing ships until an operator approves
	// the deploy INTENT (checkDeployPreflight at the approval gate). This is
	// the inverse of the plan/implement/review stages, which dispatch first
	// and gate after. Return OutcomeDispatched (advanced to the gate,
	// consistent with the human-stage gate path). Idempotent: a re-entrant
	// Advance hits the same-state no-op (awaiting_deploy_approval is settled,
	// so the next Advance finds it as `gated`, not pending). Placed BEFORE
	// the decomposition / consolidated-PR / dispatch block so no
	// fireDispatch / workflow_dispatch can fire for a deploy stage.
	if next.Type == run.StageTypeDeploy {
		if held := run.UnfinishedImplementAhead(stages, next); held != nil {
			o.logImplementHold(ctx, r.ID, next.ID, held.ID, held.State)
			return OutcomeNoOp, nil
		}
		if _, err := o.Runs.TransitionStage(ctx, next.ID, run.StageStateAwaitingDeployApproval, nil); err != nil {
			return OutcomeNoOp, fmt.Errorf("orchestrator: park deploy stage at pre-execution gate: %w", err)
		}
		o.logger().LogAttrs(ctx, slog.LevelInfo, "orchestrator parked deploy stage at pre-execution approval gate",
			slog.String("run_id", r.ID.String()),
			slog.String("stage_id", next.ID.String()),
			slog.Int("sequence", next.Sequence),
		)
		return OutcomeDispatched, nil
	}

	// A pending human gate cannot overtake a decomposed parent's earlier
	// acceptance, even after the first review round (#5920).
	if next.Type == run.StageTypeReview && next.ExecutorKind == run.ExecutorHuman && r.DecomposedFrom == nil {
		held, err := o.holdHumanReview(ctx, r, stages, next, mode)
		if err != nil || held {
			return OutcomeNoOp, err
		}
	}

	// Open the PR outside admission. Then re-read the target and decide
	// under the same fence as the marker, keeping it through settlement or
	// dispatch (including a hosted trigger). Never enter D5 under this lock.
	var releaseAcceptance func()
	var gate fanInDecision
	if next.Type == run.StageTypeAcceptance {
		if r.DecomposedFrom == nil && firstImplementStageID(stages) != uuid.Nil && (r.PullRequestURL == nil || *r.PullRequestURL == "") {
			anchor := next
			for _, stage := range stages {
				if stage.Type == run.StageTypeReview {
					anchor = stage
					break
				}
			}
			if _, err := o.maybeOpenConsolidatedPR(ctx, r, anchor); err != nil {
				return OutcomeNoOp, fmt.Errorf("orchestrator: open consolidated pr: %w", err)
			}
		}

		releaseAcceptance = sync.OnceFunc(o.LockStageAdmission(next.ID))
		defer releaseAcceptance()
		r, stages, next, err = o.readAcceptance(ctx, runID, next.ID)
		if err != nil || next == nil || next.State != run.StageStatePending {
			return OutcomeNoOp, err
		}
		for _, stage := range stages {
			if stage.Sequence < next.Sequence && (stage.State == run.StageStatePending || stage.State == run.StageStateFailed || stage.State == run.StageStateCancelled) {
				return OutcomeNoOp, nil
			}
		}
		if DeployAheadNotSucceeded(stages, next) != nil {
			return OutcomeNoOp, nil
		}
		gate, err = o.consolidateBeforeAcceptance(ctx, r, stages, next)
		if err != nil {
			return OutcomeNoOp, fmt.Errorf("orchestrator: consolidate before acceptance: %w", err)
		}
		if gate.held {
			releaseAcceptance()
			if gate.requestReview && mode != afterFirstReviewStart {
				o.ConsolidatedReview.DispatchConsolidatedReview(ctx, r.ID, gate.base, consolidatedBranch(r.ID))
			}
			return OutcomeNoOp, nil
		}
	}

	// No stage starts behind an unfinished implement stage (ADR-115 D1). Checked
	// here and not at the top: for a decomposed parent the steps above open the PR
	// and start the first review round while implement is at work, and they start
	// no stage.
	if held := run.UnfinishedImplementAhead(stages, next); held != nil {
		o.logImplementHold(ctx, r.ID, next.ID, held.ID, held.State)
		return OutcomeNoOp, nil
	}

	// E38.3 (#1657): auto-terminate a degenerate acceptance stage. When the
	// approved plan declares verification.out_of_scope with ZERO
	// acceptance_criteria, the acceptance stage has no observable criterion to
	// validate — dispatching it would only stall the run waiting for an operator
	// to run a no-op stage (the operator deadlock this closes, the #1612
	// companion). Walk it straight to succeeded exactly like dispatchAutoMergeStage
	// does for auto-merge (the state machine forbids pending → succeeded directly),
	// emit an acceptance_skipped_out_of_scope marker so auditcomplete exempts it
	// from the trace-required rule, then re-enter Advance so the now-terminal
	// acceptance stage lets the run reach completeRun → succeeded in the SAME call.
	// Guarded by o.Artifacts != nil (a harness without the artifact repo takes the
	// unchanged dispatch path — decomposition children have no plan stage anyway,
	// so loadApprovedPlan returns nil for them and this never fires). Placed AFTER
	// the decomposed-parent fan-in hold above (#4846) and BEFORE the
	// decomposition / review-gate consolidated-PR / dispatch block so no
	// workflow_dispatch can fire for the skipped stage. A load error surfaces (do NOT silently
	// dispatch); a nil plan or a false predicate falls through to the unchanged
	// operator-dispatched acceptance path.
	//
	// #1728 (E41.5) rides the SAME approved-plan load with a second, disjoint
	// predicate: when the approved plan declares ZERO acceptance_criteria AND
	// ZERO out_of_scope, there is no observable criterion to validate and no
	// out_of_scope justification, so short-circuit the acceptance stage straight
	// to succeeded — but record a REAL verdict
	// (acceptance_outcome_recorded, verdict=not_validated, basis=empty-criteria,
	// #2347) rather than an acceptance_skipped_out_of_scope marker, so downstream
	// next_actions surfaces acceptance_not_validated and auto-close/merge proceed
	// on that merge-eligible-but-unvalidated basis. The two predicates are
	// disjoint by construction (E38.3 requires out_of_scope>0; #1728 requires
	// out_of_scope==0), so at most one fires.
	if next.Type == run.StageTypeAcceptance && o.Artifacts != nil {
		// Advance passes no before-settle callback: consolidateBeforeAcceptance
		// has already recorded any fail-open release above.
		sc, _, err := o.tryShortCircuitAcceptanceCore(ctx, r, stages, next, gate.headSHA, nil)
		if err != nil {
			return OutcomeNoOp, err
		}
		if sc != nil {
			// The stage settled to succeeded and the matching audit was
			// emitted; re-enter Advance so the now-terminal acceptance stage
			// lets the run reach completeRun → succeeded (or the next stage)
			// in the SAME call.
			releaseAcceptance()
			return o.advance(ctx, runID, mode, nil)
		}
	}

	// ADR-025 D4: when the approved plan declares decomposition,
	// fan the parent's implement stage out into child runs rather
	// than dispatching it. Only checked when the next pending stage
	// is the implement type and Artifacts is wired — the legacy
	// path runs unchanged otherwise. Children themselves never
	// fanout (their plans are scoped narrow enough that they fit
	// the budget) — we skip the check when this run is a child.
	if next.Type == run.StageTypeImplement && o.Artifacts != nil && r.DecomposedFrom == nil {
		decomposed, err := o.fanoutIfDecomposed(ctx, r, stages, next)
		if err != nil {
			return OutcomeNoOp, fmt.Errorf("orchestrator: fanout: %w", err)
		}
		if decomposed {
			return OutcomeDecomposed, nil
		}
	}

	// ADR-032 (#714): a decomposed parent reaching its review gate opens
	// ONE consolidated PR for the whole decomposition. The children
	// pushed their commits onto the shared branch and opened no PR of
	// their own, so the parent run carries no pull_request_url and the
	// merge reconciler would never resolve its review. Stamp the URL here
	// — BEFORE dispatchStage — so the review dispatches with the PR
	// present and reconciles on the consolidated PR's merge. This gate
	// covers BOTH settle paths because the sweeper's resolveParent and
	// maybeAdvanceDecomposedParent both finish by calling Advance.
	isParentReviewGate := next.Type == run.StageTypeReview && r.DecomposedFrom == nil
	if isParentReviewGate && (r.PullRequestURL == nil || *r.PullRequestURL == "") {
		updated, err := o.maybeOpenConsolidatedPR(ctx, r, next)
		if err != nil {
			return OutcomeNoOp, fmt.Errorf("orchestrator: open consolidated pr: %w", err)
		}
		r = updated
	}

	out, parked, err := o.dispatchStage(ctx, r, next)
	if err == nil && retry != nil && retry.stageID == next.ID && next.ExecutorKind == run.ExecutorAgent && out == OutcomeDispatched {
		retry.state = run.StageStateDispatched
		if parked {
			retry.state = run.StageStateAwaitingHostDispatch
		}
	}

	// Acceptance dispatch audit (E31.6 / #1534, ADR-049): when an
	// acceptance-typed stage was successfully advanced (the agent fireDispatch
	// path OR the human awaiting_approval walk, both via dispatchStage), emit an
	// acceptance_dispatched entry so the living anchor renders the dispatch line
	// (E31.3 already registered the category + renderer). Best-effort:
	// emitAcceptanceDispatched never unwinds the dispatch.
	//
	// The `!parked` gate (E64.53 / #3174) keeps this emit to the BACKEND-
	// TRIGGERED dispatch. A runner_kind-locked-local stage does NOT spawn here:
	// dispatchStage parks it at awaiting_host_dispatch and still returns
	// (OutcomeDispatched, nil), so an emit on that branch would anchor a
	// dispatch that may never happen — and, once the host-dispatch marker writes
	// its own anchor at the moment of the spawn, would be a SECOND anchor for
	// the same episode. The duplicate misreports the dispatch count on the
	// living-anchor timeline and shifts the review→dispatch latency boundary
	// (server/latency.go keys on this category). The local anchor is therefore
	// owned solely by the host-dispatch marker (server.handleHostDispatchStage),
	// which is what makes a re-opened stage's re-dispatch advance it.
	if err == nil && !parked && next.Type == run.StageTypeAcceptance {
		o.emitAcceptanceDispatched(ctx, r.ID, next.ID, next.Sequence, string(next.ExecutorKind))
	}

	if releaseAcceptance != nil {
		releaseAcceptance()
	}

	// ADR-032 / #1060: once the decomposed parent's review stage is
	// dispatched WITH the consolidated PR present, dispatch the gating
	// implement review against the whole consolidated diff (the diff that
	// actually merges) so a child-raised high gates the parent merge. The
	// trigger lives here — where the decomposed-parent + consolidated-PR
	// condition is already computed — but the dispatch itself is
	// server-side (import-cycle avoidance). Fire-and-forget after a
	// successful dispatch; the dispatcher no-ops for ordinary runs (a
	// DecomposedFrom==nil run with a PR but no children, e.g. a normal
	// feature run) and dedups its own re-fire. base/head match
	// maybeOpenConsolidatedPR exactly. The acceptance arm (#4785) fires it
	// too, once initial acceptance is released. A recovery wake already
	// has a round. The later review-gate re-fire dedups
	// through the dispatcher's started-key guard.
	//
	// The base is the repository's resolved default branch (#4660). An
	// unresolved read SKIPS the review dispatch with a WARN naming the
	// reason — the stage dispatch above already happened, the run's review
	// status stays none until the forge read recovers and review is retried.
	if err == nil && mode != afterFirstReviewStart && (isParentReviewGate || (gate.isParent && !gate.recovery)) && o.ConsolidatedReview != nil &&
		r.PullRequestURL != nil && *r.PullRequestURL != "" {
		base, berr := gate.base, gate.baseErr
		if base == "" && berr == nil {
			base, berr = o.runBaseBranch(ctx, r)
		}
		if berr != nil {
			reason, _ := defaultbranch.ReasonOf(berr)
			o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: consolidated review not dispatched: default branch unresolved",
				slog.String("run_id", r.ID.String()),
				slog.String("reason", string(reason)),
				slog.String("error", berr.Error()))
		} else {
			o.ConsolidatedReview.DispatchConsolidatedReview(ctx, r.ID, base, consolidatedBranch(r.ID))
		}
	}

	return out, err
}

// reconcileStuckRunsPageSize bounds each ListRuns page the startup
// recovery sweep walks. Small constant — at v0 scale the running-run
// count is tiny; this only bounds memory if it ever grows.
const reconcileStuckRunsPageSize = 100

// ReconcileStuckRuns is the one-time startup recovery for runs stuck in
// the {all stages terminal, run non-terminal} class (#727): the
// merge-resolution path used to transition the review stage without
// completing the run, leaving runs like 0c50834a / e3316c14 in
// {review succeeded, run running} forever. It pages every running run,
// and for any whose stages are ALL terminal calls Advance — which routes
// through completeRun and resolves the run to succeeded/failed/cancelled
// per the existing stage scan.
//
// Skips any run with a non-terminal stage so a genuinely in-flight run is
// never force-completed. Idempotent: an already-terminal run is a
// completeRun no-op, and a second pass finds nothing to advance. Returns
// the count advanced. Reuses existing repo methods only (no new query).
//
// Best-effort PER RUN: a failure on one run (stage-scan or Advance error)
// is logged and skipped so it cannot block recovery of the others — a
// single unresolvable run never wedges the whole boot sweep. Only a
// systemic ListRuns paging failure aborts (and is returned).
func (o *Orchestrator) ReconcileStuckRuns(ctx context.Context) (int, error) {
	if o.Runs == nil {
		return 0, errors.New("orchestrator: Runs is nil")
	}

	advanced := 0
	failed := 0
	offset := 0
	for {
		runs, err := o.Runs.ListRuns(ctx, run.ListRunsFilter{
			State:  string(run.StateRunning),
			Limit:  reconcileStuckRunsPageSize,
			Offset: offset,
		})
		if err != nil {
			// A paging failure is systemic (not specific to one run), so
			// abort the sweep — best-effort applies per-run, not to the
			// listing itself.
			return advanced, fmt.Errorf("orchestrator: reconcile list runs: %w", err)
		}
		if len(runs) == 0 {
			break
		}
		for _, r := range runs {
			// Best-effort PER RUN: a failure on one run (e.g. its record
			// was partially cleaned up and Advance hits ErrNotFound) must
			// not block recovery of the others. Log and continue rather
			// than aborting the whole boot sweep (#727).
			stuck, err := o.runStagesAllTerminal(ctx, r.ID)
			if err != nil {
				failed++
				o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator reconcile: skipped run on stage-scan error",
					slog.String("run_id", r.ID.String()),
					slog.String("error", err.Error()),
				)
				continue
			}
			if !stuck {
				continue
			}
			if _, err := o.Advance(ctx, r.ID); err != nil {
				failed++
				o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator reconcile: skipped run on advance error",
					slog.String("run_id", r.ID.String()),
					slog.String("error", err.Error()),
				)
				continue
			}
			advanced++
			o.logger().LogAttrs(ctx, slog.LevelInfo, "orchestrator reconciled stuck run",
				slog.String("run_id", r.ID.String()),
			)
		}
		if len(runs) < reconcileStuckRunsPageSize {
			break
		}
		offset += len(runs)
	}

	o.logger().LogAttrs(ctx, slog.LevelInfo, "orchestrator stuck-run reconciliation complete",
		slog.Int("advanced", advanced),
		slog.Int("failed", failed),
	)
	return advanced, nil
}

// runStagesAllTerminal reports whether a run has at least one stage and
// EVERY stage is terminal. A run with no stages, or any non-terminal
// stage, returns false — the gate ReconcileStuckRuns uses to avoid
// force-completing a genuinely in-flight run.
func (o *Orchestrator) runStagesAllTerminal(ctx context.Context, runID uuid.UUID) (bool, error) {
	stages, err := o.Runs.ListStagesForRun(ctx, runID)
	if err != nil {
		return false, fmt.Errorf("orchestrator: reconcile list stages for run %s: %w", runID, err)
	}
	if len(stages) == 0 {
		return false, nil
	}
	for _, s := range stages {
		if !s.State.IsTerminal() {
			return false, nil
		}
	}
	return true, nil
}

// holdHumanReview enforces ordering independently of PR, verify and review
// history. A local park leaves human review next in the walk. Re-enter D5
// for a proven first round without dispatching acceptance again.
func (o *Orchestrator) holdHumanReview(ctx context.Context, r *run.Run, stages []*run.Stage, next *run.Stage, mode advanceMode) (bool, error) {
	for _, acc := range stages {
		if acc.Type != run.StageTypeAcceptance || acc.Sequence >= next.Sequence || acc.State.IsTerminal() {
			continue
		}
		if acc.State != run.StageStateAwaitingHostDispatch || mode == afterFirstReviewStart {
			return hasDecomposedChildren(ctx, o.Runs, r.ID)
		}
		unlock := o.LockStageAdmission(acc.ID)
		parent, err := hasDecomposedChildren(ctx, o.Runs, r.ID)
		if err != nil || !parent {
			unlock()
			return parent, err
		}
		fresh, rows, target, err := o.readAcceptance(ctx, r.ID, acc.ID)
		var d fanInDecision
		if err == nil && target != nil && target.State == run.StageStateAwaitingHostDispatch {
			d, err = o.recoveryDecision(ctx, fresh, rows, true)
		}
		unlock()
		if d.requestReview {
			o.ConsolidatedReview.DispatchConsolidatedReview(ctx, fresh.ID, d.base, consolidatedBranch(fresh.ID))
		}
		return true, err
	}
	return false, nil
}

// consolidateBeforeAcceptance decides under admission, after any PR open.
// Record releases here, but leave any D5 dispatch to the unlocked caller.
func (o *Orchestrator) consolidateBeforeAcceptance(ctx context.Context, r *run.Run, stages []*run.Stage, next *run.Stage) (fanInDecision, error) {
	isParent, err := o.decomposedParentForAcceptance(ctx, r, stages)
	if err != nil || !isParent {
		return fanInDecision{}, err
	}
	d, err := o.decideFanInAcceptance(ctx, r, stages)
	if err != nil {
		return fanInDecision{}, err
	}
	d.isParent = true
	if d.held {
		o.logger().LogAttrs(ctx, slog.LevelInfo, "orchestrator advance no-op: decomposed parent acceptance held until the consolidated fan-in verify settles",
			slog.String("remedy", d.remedy),
			slog.String("run_id", r.ID.String()),
			slog.String("acceptance_stage_id", next.ID.String()),
			slog.String("consolidated_branch", consolidatedBranch(r.ID)),
			slog.String("head_sha", d.headSHA),
			slog.Int("hold_attempt", o.noteFanInAcceptanceHold(r.ID)),
		)
		return d, nil
	}
	// Every skip of the hold names itself (#4792): a release with no fan-in
	// verify consulted is logged and recorded as fan_in_verify_unavailable,
	// never held and never silent.
	if d.baseErr != nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: decomposed parent acceptance hold not applied: default branch unresolved",
			slog.String("run_id", r.ID.String()),
			slog.String("acceptance_stage_id", next.ID.String()),
			slog.String("reason", d.unavailableDetail),
			slog.String("error", d.baseErr.Error()))
	}
	if d.unavailableReason != "" {
		o.recordFanInVerifyUnavailable(ctx, r, next, d.unavailableReason, d.unavailableDetail)
	}
	o.clearFanInAcceptanceHold(r.ID)
	return d, nil
}

// noteFanInAcceptanceHold increments and returns the in-process consecutive
// hold count for a parent (#4785). A count above 1 on a parent whose implement
// stage was never re-opened means the verify-only pass could not start (no
// trigger row): see the hold residual in the README.
func (o *Orchestrator) noteFanInAcceptanceHold(runID uuid.UUID) int {
	o.fanInHoldMu.Lock()
	defer o.fanInHoldMu.Unlock()
	if o.fanInHolds == nil {
		o.fanInHolds = make(map[uuid.UUID]int)
	}
	o.fanInHolds[runID]++
	return o.fanInHolds[runID]
}

// clearFanInAcceptanceHold drops the parent's hold count once acceptance is
// released.
func (o *Orchestrator) clearFanInAcceptanceHold(runID uuid.UUID) {
	o.fanInHoldMu.Lock()
	defer o.fanInHoldMu.Unlock()
	delete(o.fanInHolds, runID)
}

// maybeOpenConsolidatedPR opens the single consolidated PR for a
// decomposed parent run reaching its review gate (#714 / ADR-032) and
// stamps pull_request_url on the run, returning the (reloaded) run so
// the in-flight Advance dispatches the review with the URL present.
//
// The open is ONCE-ONLY per parent run (#4110). The periodic child-completion
// sweeper, the event-driven maybeAdvanceDecomposedParent and the acceptance
// short-circuit re-entry can all call Advance on the parent near-
// simultaneously, create-PR is not idempotent, and GitHub does not reliably
// 422 a second create for the same head/base landing ~0.1 s after the first
// (#4108/#4109, #4272/#4273). So the whole read-URL -> create ->
// record-artifact -> stamp-URL -> audit critical section
// (openConsolidatedPRLocked) runs under TWO locks, always in this order:
//
//  1. the in-process per-parent mutex (lockConsolidatedPROpen) — covers the
//     single-process deployment and every fake-backed path;
//  2. the run repository's cross-process advisory lock
//     (run.ConsolidatedPROpenLocker, when implemented) — Helm split mode runs
//     the sweeper on the worker pod and the event-driven settle on the api
//     pods, i.e. in different processes.
//
// The loser re-reads the run INSIDE both locks, finds the winner's URL and
// returns it without calling the forge. A lock-acquisition error returns
// without opening anything, so the next Advance retries. Residual: the
// in-process mutex is not ctx-aware, so a waiter parks until the holder's
// forge calls return (the accepted #1936 posture).
//
// Graceful-skip (returns the run unchanged, nil error) when: the run has
// no decomposed children (an ordinary PR-less run, never a parent), the
// URL is already set, or GitHub/installation isn't wired (CLI/dev
// posture — same as fireDispatch/enableAutoMerge; the parent stays
// PR-less, narrowing rather than regressing prior behavior). A genuine
// GitHub error surfaces so the next Advance retries (the awaiting_children
// stage is already succeeded, so the retry re-enters this gate).
func (o *Orchestrator) maybeOpenConsolidatedPR(ctx context.Context, r *run.Run, reviewStage *run.Stage) (*run.Run, error) {
	// (a) Only decomposed parents. A run with zero children is an
	// ordinary PR-less / commit-yourself run — never open a PR for it.
	parent, err := hasDecomposedChildren(ctx, o.Runs, r.ID)
	if err != nil || !parent {
		return r, err
	}

	// Lock order: the in-process mutex FIRST, then the cross-process advisory
	// lock (see run.ConsolidatedPROpenLocker).
	unlockProcess := o.lockConsolidatedPROpen(r.ID)
	defer unlockProcess()

	var opened *run.Run
	err = o.withConsolidatedPROpenDBLock(ctx, r.ID, func(ctx context.Context) error {
		var openErr error
		opened, openErr = o.openConsolidatedPRLocked(ctx, r, reviewStage)
		return openErr
	})
	if opened == nil {
		opened = r
	}
	return opened, err
}

// openConsolidatedPRLocked is maybeOpenConsolidatedPR's critical section
// (#4110). It MUST run under both consolidated-PR-open locks: the (b)
// re-read is authoritative only because a concurrent winner has already
// stamped its URL by the time this caller gets the locks.
func (o *Orchestrator) openConsolidatedPRLocked(ctx context.Context, r *run.Run, reviewStage *run.Stage) (*run.Run, error) {
	// (b) Re-read under the locks: a URL stamped by a concurrent winner is
	// authoritative, so the loser returns it without calling the forge.
	fresh, err := o.Runs.GetRun(ctx, r.ID)
	if err != nil {
		return r, fmt.Errorf("reload run: %w", err)
	}
	if fresh.PullRequestURL != nil && *fresh.PullRequestURL != "" {
		o.logger().LogAttrs(ctx, slog.LevelInfo, "orchestrator: consolidated PR already opened by a concurrent advance",
			slog.String("run_id", fresh.ID.String()),
			slog.String("pull_request_url", *fresh.PullRequestURL))
		return fresh, nil
	}
	r = fresh

	// (d) Graceful-skip when GitHub can't be reached (no client / no
	// installation). The parent stays PR-less — same posture as
	// fireDispatch. consolidatedPROpenSkips (fanin_hold.go, #4846) MIRRORS these
	// two conditions for the read-only fan-in hold predicate; change both
	// together.
	if o.GitHub == nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: GitHub not configured; skipping consolidated PR",
			slog.String("run_id", r.ID.String()))
		return r, nil
	}
	if r.InstallationID == nil || *r.InstallationID == 0 {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: run has no installation_id; skipping consolidated PR",
			slog.String("run_id", r.ID.String()))
		return r, nil
	}
	scope := forge.FromGitHubInstallationID(*r.InstallationID)

	repo, err := parseRepo(r.Repo)
	if err != nil {
		return r, fmt.Errorf("parse repo %q: %w", r.Repo, err)
	}

	head := consolidatedBranch(r.ID)
	base, err := o.baseBranch(ctx, scope, repo)
	if err != nil {
		return r, fmt.Errorf("resolve base branch: %w", err)
	}

	// Gather the inputs the aligned PR body (#1774) needs. Every load is
	// defensive: a failure logs at WARN and proceeds with a nil plan / empty
	// child ids so a missing artifact or child-list error NEVER fails the open.
	stages, serr := o.Runs.ListStagesForRun(ctx, r.ID)
	if serr != nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: list stages for consolidated PR body failed; proceeding without implement stage id / plan",
			slog.String("run_id", r.ID.String()),
			slog.String("error", serr.Error()))
		stages = nil
	}
	implStageID := firstImplementStageID(stages)
	var approvedPlan *plan.Plan
	if o.Artifacts != nil {
		if p, _, perr := o.loadApprovedPlan(ctx, stages); perr != nil {
			o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: load approved plan for consolidated PR body failed; proceeding with nil plan",
				slog.String("run_id", r.ID.String()),
				slog.String("error", perr.Error()))
		} else {
			approvedPlan = p
		}
	}
	childIDs, cerr := o.listAllDecomposedChildren(ctx, r.ID)
	if cerr != nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: list decomposed children for consolidated PR body failed; proceeding with empty child ids",
			slog.String("run_id", r.ID.String()),
			slog.String("error", cerr.Error()))
		childIDs = nil
	}
	// listAllDecomposedChildren returns created_at DESC (repository contract);
	// reverse to created_at ASC to approximate the children's mint order so the
	// per-slice bullet pairing lines up with the plan's sub_plans ordering.
	childRunIDs := childRunIDsInMintOrder(childIDs)
	// Each succeeded slice's own Test plan / Notes (#5192), read from its
	// newest child_pushed row. Degrades per slice with a WARN; never fails the
	// open, and adds no forge call.
	slices := o.consolidatedSliceTexts(ctx, r, approvedPlan, childIDs)

	title, body := consolidatedPRTitleBody(r, approvedPlan, implStageID, head, o.ExternalURL, childRunIDs, slices, cerr != nil)

	// Defence in depth (#4110): before creating, adopt an already-open PR for
	// the consolidated head — a retry after a create-succeeded / stamp-failed
	// crash, or a duplicate opened before the lock existed. The lock above is
	// the primary guard; this list can lag GitHub's read-after-write, so it is
	// never relied on alone. A list error fails CLOSED (no create, no URL
	// stamp) and the next Advance retries.
	preexisting, preErr := o.GitHub.ListOpenPullRequestsByHead(ctx, scope, repo, head, base)
	if preErr != nil {
		return r, fmt.Errorf("list open prs for consolidated head %q before create: %w", head, preErr)
	}

	// (e) Adopt the pre-existing PR, or open one and recover the existing PR
	// on ErrPullRequestExists (the retained last backstop).
	var prURL string
	var prNumber int
	adopted := false
	if len(preexisting) > 0 {
		o.warnDuplicateConsolidatedPRs(ctx, r.ID, head, preexisting)
		existing := oldestPullRequest(preexisting)
		prURL = existing.HTMLURL
		prNumber = existing.Number
		adopted = true
	} else {
		pr, err := o.GitHub.CreatePullRequest(ctx, scope, repo, head, base, title, body)
		switch {
		case err == nil:
			prURL = pr.HTMLURL
			prNumber = pr.Number
		case errors.Is(err, forge.ErrPullRequestExists):
			existing, lerr := o.GitHub.ListOpenPullRequestsByHead(ctx, scope, repo, head, base)
			if lerr != nil {
				return r, fmt.Errorf("recover existing pr for head %q: %w", head, lerr)
			}
			if len(existing) == 0 {
				return r, fmt.Errorf("pr already exists for head %q but none returned by list", head)
			}
			o.warnDuplicateConsolidatedPRs(ctx, r.ID, head, existing)
			recovered := oldestPullRequest(existing)
			prURL = recovered.HTMLURL
			prNumber = recovered.Number
		default:
			return r, fmt.Errorf("create consolidated pr: %w", err)
		}
	}
	if prURL == "" {
		return r, fmt.Errorf("consolidated pr opened but URL is empty")
	}

	// (#1732) Record the kind=pull_request artifact on the parent implement
	// stage BEFORE stamping pull_request_url. The single-run flow records
	// that artifact in the runner-driven PR-upload handler, but the decomposed
	// parent's PR is opened here — so without this, audit_complete's Rule 3
	// (hasPullRequest over the implement stage) reports pr_missing on every
	// decomposed parent. Ordering matters: recording BEFORE the URL stamp means
	// the (b) "URL already set -> return early" short-circuit above can never
	// observe a URL-stamped-but-artifact-missing state. On an error, return it
	// (unwind) WITHOUT stamping the URL so the next Advance re-enters this gate
	// with the URL still empty, adopts the PR via the pre-create list (or the
	// ErrPullRequestExists recovery when the list lags), and records the
	// artifact on retry.
	if err := o.recordConsolidatedPRArtifact(ctx, r, prURL, prNumber, head, base); err != nil {
		return r, fmt.Errorf("record consolidated pull_request artifact: %w", err)
	}

	// (f) Stamp the URL, reload so the in-flight Advance dispatches the
	// review with it present, and emit a best-effort audit entry.
	updated, err := o.Runs.SetRunPullRequestURL(ctx, r.ID, prURL)
	if err != nil {
		return r, fmt.Errorf("set pull_request_url: %w", err)
	}
	o.emitConsolidatedPROpened(ctx, r.ID, reviewStage.ID, prURL)
	msg := "orchestrator opened consolidated PR"
	if adopted {
		msg = "orchestrator adopted existing open consolidated PR"
	}
	o.logger().LogAttrs(ctx, slog.LevelInfo, msg,
		slog.String("run_id", r.ID.String()),
		slog.String("head", head),
		slog.String("base", base),
		slog.String("pull_request_url", prURL),
	)
	return updated, nil
}

// oldestPullRequest returns the lowest-numbered (earliest-opened) PR in prs,
// or the zero PullRequest when prs is empty. Both consolidated-PR adopt paths
// (the pre-create list and the ErrPullRequestExists recovery) pick through it
// so a pair of duplicates always resolves to the same PR (#4110).
func oldestPullRequest(prs []forge.PullRequest) forge.PullRequest {
	if len(prs) == 0 {
		return forge.PullRequest{}
	}
	oldest := prs[0]
	for _, pr := range prs[1:] {
		if pr.Number < oldest.Number {
			oldest = pr
		}
	}
	return oldest
}

// warnDuplicateConsolidatedPRs WARN-logs every open PR URL when more than one
// PR is open for a parent's consolidated head (#4110): a duplicate already
// exists and the operator must close all but the adopted (lowest-numbered) one.
func (o *Orchestrator) warnDuplicateConsolidatedPRs(ctx context.Context, runID uuid.UUID, head string, prs []forge.PullRequest) {
	if len(prs) <= 1 {
		return
	}
	urls := make([]string, 0, len(prs))
	for _, pr := range prs {
		urls = append(urls, pr.HTMLURL)
	}
	o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: multiple open consolidated PRs for one parent; adopting the lowest-numbered, close the others",
		slog.String("run_id", runID.String()),
		slog.String("head", head),
		slog.String("adopted_pull_request_url", oldestPullRequest(prs).HTMLURL),
		slog.Any("open_pull_request_urls", urls))
}

// recordConsolidatedPRArtifact records the kind=pull_request artifact on the
// decomposed parent's IMPLEMENT stage when the orchestrator opens the
// consolidated PR (#1732). The single-run flow records this artifact in the
// runner-driven PR-upload handler (server/pullrequest.go), so audit_complete's
// Rule 3 (hasPullRequest over the implement stage) passes there. A decomposed
// parent's PR is opened by the orchestrator, which never recorded the artifact
// — leaving audit_complete permanently red (pr_missing) on an otherwise-healthy
// run. This helper closes that gap on every fan-in settle path, since both the
// event-driven sweeper and the on-demand /consolidate endpoint funnel through
// Advance -> maybeOpenConsolidatedPR.
//
// The recorded content mirrors the field shape the runner's pull_request
// artifact ships and the three downstream consumers decode: head_sha +
// pr_number (auditcheckpublisher.decodeHeadSHA readiness,
// webhook.decodeArtifactHeadSHA synchronize matching, auditcomplete.decodePRArtifact
// foreign-commit gather). An empty head_sha makes the publisher treat the run
// as "not ready to publish", so the consolidated branch tip is resolved via
// GetBranchSHA to carry a real SHA.
//
// Graceful skip (nil error) when o.Artifacts == nil, mirroring the GitHub/
// installation nil-skip posture in maybeOpenConsolidatedPR. IDEMPOTENT: there
// is NO unique (stage_id, kind) DB constraint, so a naive Create on a race or
// retry would duplicate — the helper ListForStage-guards and skips Create when
// a kind=pull_request artifact already exists. The ListForStage-then-Create
// guard is non-atomic on its own; it is serialized because its only caller,
// openConsolidatedPRLocked, runs under the once-only consolidated-PR-open
// locks (in-process mutex + run.ConsolidatedPROpenLocker, #4110).
func (o *Orchestrator) recordConsolidatedPRArtifact(ctx context.Context, r *run.Run, prURL string, prNumber int, head, base string) error {
	// Graceful skip: a harness without the artifact repo can't record the
	// artifact — same posture as maybeOpenConsolidatedPR's GitHub/installation
	// nil-skip. The parent stays artifact-less; narrowing, not regressing.
	if o.Artifacts == nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: Artifacts not configured; skipping consolidated pull_request artifact",
			slog.String("run_id", r.ID.String()))
		return nil
	}

	// Locate the parent IMPLEMENT stage — the same stage auditcomplete's Rule 3
	// checks (NOT the review stage maybeOpenConsolidatedPR receives).
	stages, err := o.Runs.ListStagesForRun(ctx, r.ID)
	if err != nil {
		return fmt.Errorf("list stages for consolidated pull_request artifact: %w", err)
	}
	implID := firstImplementStageID(stages)
	if implID == uuid.Nil {
		return fmt.Errorf("no implement stage on run %s to record consolidated pull_request artifact", r.ID)
	}

	// Idempotency: skip Create when a pull_request artifact already exists on
	// the implement stage (no unique (stage_id, kind) constraint exists, so a
	// naive Create on a race/retry would duplicate).
	existing, err := o.Artifacts.ListForStage(ctx, implID)
	if err != nil {
		return fmt.Errorf("list artifacts for implement stage %s: %w", implID, err)
	}
	for _, a := range existing {
		if a.Kind == artifact.KindPullRequest {
			return nil
		}
	}

	// Resolve the consolidated branch tip so the artifact carries a real
	// head_sha (empty head_sha makes the publisher treat the run as not ready
	// to publish). base_sha is resolved best-effort for a complete artifact;
	// only head_sha and pr_number are load-bearing for the consumers.
	repo, err := parseRepo(r.Repo)
	if err != nil {
		return fmt.Errorf("parse repo %q: %w", r.Repo, err)
	}
	headSHA, _, err := o.GitHub.GetBranchSHA(ctx, forge.FromGitHubInstallationID(*r.InstallationID), repo, head)
	if err != nil {
		return fmt.Errorf("resolve consolidated head %q: %w", head, err)
	}
	// base_sha is best-effort per the doc comment: only head_sha and pr_number
	// are load-bearing for the consumers. A transient failure resolving the base
	// branch tip must NOT unwind the artifact record (and, per the ordering, the
	// URL stamp) — log it and leave base_sha empty rather than forcing a retry.
	baseSHA, _, berr := o.GitHub.GetBranchSHA(ctx, forge.FromGitHubInstallationID(*r.InstallationID), repo, base)
	if berr != nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: best-effort consolidated base_sha resolution failed; recording artifact without it",
			slog.String("run_id", r.ID.String()),
			slog.String("base", base),
			slog.Any("error", berr))
		baseSHA = ""
	}

	content, err := json.Marshal(map[string]any{
		"pr_number": prNumber,
		"pr_url":    prURL,
		"branch":    head,
		"head_sha":  headSHA,
		"base_sha":  baseSHA,
		"origin":    "orchestrator_consolidated",
	})
	if err != nil {
		return fmt.Errorf("marshal consolidated pull_request artifact: %w", err)
	}
	sum := sha256.Sum256(content)
	contentHash := hex.EncodeToString(sum[:])

	if _, err := o.Artifacts.Create(ctx, artifact.CreateParams{
		StageID:     implID,
		Kind:        artifact.KindPullRequest,
		Content:     content,
		ContentHash: contentHash,
		// SchemaVersion intentionally nil for v0 — mirrors the runner-driven
		// PR-upload handler.
	}); err != nil {
		return fmt.Errorf("create consolidated pull_request artifact: %w", err)
	}
	o.logger().LogAttrs(ctx, slog.LevelInfo, "orchestrator recorded consolidated pull_request artifact",
		slog.String("run_id", r.ID.String()),
		slog.String("stage_id", implID.String()),
		slog.String("head", head),
		slog.String("head_sha", headSHA),
		slog.Int("pr_number", prNumber),
	)
	return nil
}

// shortRunID returns the first 8 characters of a run UUID's string
// form. It MUST stay in sync with the runner's shortID helper
// (runner/cmd/fishhawk-runner/main.go): the runner names each decomposed
// child's sole-writer slice branch under
// "fishhawk/run-<shortID(parentRunID)>/slice-<n>", and the orchestrator's
// sliceBranch must produce the byte-identical name. A divergence would
// orphan the children's commits from the fan-in merge. The branch-name
// unit test asserts the exact strings for a known UUID so a drift fails
// the unit suite, not only the Docker e2e.
func shortRunID(id uuid.UUID) string {
	s := id.String()
	if len(s) < 8 {
		return s
	}
	return s[:8]
}

// runBranchPrefix is the stable per-run branch namespace
// "fishhawk/run-<short>". The slice branches nest UNDER it
// (runBranchPrefix+"/slice-<n>") while the consolidated branch is a
// NON-NESTING sibling (runBranchPrefix+"-consolidated"). These two MUST
// NOT nest: git stores refs as a filesystem-like hierarchy under
// .git/refs/heads, so a ref whose full path is a strict prefix of an
// existing ref's path (refs/heads/<prefix> vs refs/heads/<prefix>/slice-0)
// cannot be created — the directory/file (D/F) conflict that 422'd fan-in
// 100% in production (#1243). Keeping the consolidated name a sibling of,
// rather than a parent directory of, the slice refs eliminates it.
func runBranchPrefix(parentID uuid.UUID) string {
	return "fishhawk/run-" + shortRunID(parentID)
}

// consolidatedBranch is the consolidated branch and the consolidated PR's
// head: the branch each slice merges onto during fan-in. It is a
// non-nesting sibling of the slice branches (see runBranchPrefix for the
// D/F-conflict rationale) — the children push to their slice branches, NOT
// to this one.
func consolidatedBranch(parentID uuid.UUID) string {
	return runBranchPrefix(parentID) + "-consolidated"
}

// ConsolidatedBranch is the canonical, exported derivation of the
// consolidated PR head / decomposed-parent fix-up branch. It delegates to
// the single unexported consolidatedBranch formula so there is exactly one
// source of truth for the name. Out-of-package consumers (e.g.
// server.fixupBranchForRun) MUST call this rather than re-hardcoding the
// "fishhawk/run-<short>-consolidated" literal — a duplicated reconstruction
// silently diverged on the #1243 rename and orphaned parent fix-up commits
// (#1245).
func ConsolidatedBranch(parentID uuid.UUID) string {
	return consolidatedBranch(parentID)
}

// conventionalCommitHeaderRe matches a Conventional Commits v1.0.0 header
// (#1572): a lowercase type from the allowed set, an optional lowercase scope
// in parens, an optional breaking-change `!`, then `: ` and a non-empty
// description. Used by consolidatedPRTitleBody (#1774) to decide whether the
// issue title is already a conventional header (used verbatim) or needs the
// `chore: ` prefix.
//
// BYTE-IDENTICAL MIRROR of runner/cmd/fishhawk-runner/main.go's
// conventionalCommitHeaderRe. The runner is a separate Go module, so this
// cannot be imported and MUST stay in sync — the runner side carries a
// cross-reference comment pointing back here. The consolidatedPRTitleBody unit
// test asserts the shipped title shape, so a drift that changed the
// verbatim-vs-prefix decision fails the suite.
var conventionalCommitHeaderRe = regexp.MustCompile(`^(feat|fix|docs|refactor|test|chore|perf|build)(\([a-z0-9/._-]+\))?!?: .+$`)

// consolidatedPRTitleBody renders the decomposed parent's consolidated PR
// title + body (#1774) aligned with the single-run implement PR the runner
// produces in prTitleAndBody. The title is a Conventional Commits header (the
// issue title verbatim when it already matches, else `chore: <title>`, else a
// deterministic run-id-stamped fallback); the body carries `## Summary` (the
// approved-plan summary plus a per-slice bullet list from decomposition
// sub_plans), a `Closes #N` line for issue-triggered parents, and the SAME
// attribution footer literal the runner appends. A plan that declares a
// PARTIAL delivery (plan.(*Plan).IsPartialDelivery, E83.52 / #4085) gets
// `Refs #N` instead, so merging the consolidated PR does not close the issue; a
// nil plan keeps `Closes #N`.
//
// ADR-174 reserves Notes for every successful indexed child, even when its
// newest push lacks usable text. A failed listing is explicitly unknown.
// Fit the whole Markdown body, including the parent footer. Prefer losing
// prose to losing references. Only an irreducible overflow may replace
// entries with a count and the parent listing locator.
//
// Defensive by construction: nil/empty IssueContext, a nil plan, and a plan
// lacking a summary or sub_plan titles each still yield a valid, run-id-stamped
// PR — the open never fails on missing context. childIDs pairs positionally
// with p.Decomposition.SubPlans; the pairing is descriptive metadata only, so a
// length mismatch degrades to titles-only bullets rather than mispairing.
func consolidatedPRTitleBody(r *run.Run, p *plan.Plan, implStageID uuid.UUID, head, baseURL string, childIDs []uuid.UUID, slices []sliceText, listingFailed bool) (title, body string) {
	// Title: a Conventional Commits header. An issue title that already
	// matches the header shape is used verbatim (no double prefix); a
	// non-conventional title gets the `chore: ` prefix; no issue title falls
	// back to a deterministic run-id-stamped chore subject.
	switch {
	case r.IssueContext != nil && r.IssueContext.Title != "":
		if conventionalCommitHeaderRe.MatchString(r.IssueContext.Title) {
			title = r.IssueContext.Title
		} else {
			title = "chore: " + r.IssueContext.Title
		}
	default:
		title = fmt.Sprintf("chore: fishhawk consolidated run %s", shortRunID(r.ID))
	}

	issue := 0
	if r.IssueContext != nil {
		issue = r.IssueContext.Number
	}
	md := sliceMarkdown{issue: issue, partial: p.IsPartialDelivery(), repo: r.Repo}
	closing := ""
	if issue > 0 {
		keyword := "Closes"
		if md.partial {
			keyword = "Refs"
		}
		closing = fmt.Sprintf("\n\n%s #%d", keyword, issue)
	}
	footer := closing + consolidatedPRFooter(r.ID, implStageID, head, baseURL)
	relative := closing + consolidatedPRFooter(r.ID, implStageID, head, "")

	var b strings.Builder
	b.WriteString("## Summary\n\n")
	if p != nil && p.Summary != "" {
		summary := p.Summary
		if len(slices) > 0 || listingFailed {
			summary = md.quote(md.clean(summary))
		}
		b.WriteString(summary)
	} else {
		fmt.Fprintf(&b, "Consolidated changes for decomposed run %s.", r.ID)
	}
	summary := b.String()
	if p != nil && p.Decomposition != nil && len(p.Decomposition.SubPlans) > 0 {
		b.WriteString("\n")
		for i, sub := range p.Decomposition.SubPlans {
			label := sub.Title
			if len(slices) > 0 || listingFailed {
				label = md.label(label)
			}
			b.WriteString("\n- " + label)
			if len(childIDs) == len(p.Decomposition.SubPlans) {
				fmt.Fprintf(&b, " (run %s)", shortRunID(childIDs[i]))
			}
		}
	}
	if listingFailed {
		footer = childListUnavailable + footer
		relative = childListUnavailable + relative
	}
	return title, md.fit(slices, b.String(), summary, footer, relative, consolidatedBodyBudget)
}

// consolidatedPRFooter renders the Fishhawk attribution footer appended to the
// consolidated PR body (#1774).
//
// BYTE-IDENTICAL MIRROR of the agent-path footer literal in
// runner/cmd/fishhawk-runner/main.go's prTitleAndBody. The runner is a separate
// Go module, so this cannot be imported and MUST stay in sync — the runner side
// carries a cross-reference comment pointing back here, and the
// consolidatedPRTitleBody unit test asserts the exact footer shape so a drift
// fails the suite. baseURL is right-trimmed of a trailing slash exactly as the
// runner does; an empty baseURL renders a relative `/v0/runs/<id>/audit`.
func consolidatedPRFooter(runID, implStageID uuid.UUID, head, baseURL string) string {
	return fmt.Sprintf(
		"\n\n---\n_Opened by [Fishhawk](https://github.com/kuhlman-labs/fishhawk) for run `%s`, stage `%s`._\n_Branch: `%s` · Audit log: `%s/v0/runs/%s/audit`._\n",
		runID, implStageID, head,
		strings.TrimRight(baseURL, "/"), runID,
	)
}

// firstImplementStageID returns the id of the first implement-typed stage in
// the run's stage list, or uuid.Nil when there is none. It is the single
// derivation reused by both the consolidated-PR footer (#1774) and
// recordConsolidatedPRArtifact (#1732) so the implement stage they reference is
// always the same one.
func firstImplementStageID(stages []*run.Stage) uuid.UUID {
	for _, s := range stages {
		if s.Type == run.StageTypeImplement {
			return s.ID
		}
	}
	return uuid.Nil
}

// childRunIDsInMintOrder reverses the created_at-DESC child list
// (listAllDecomposedChildren's repository ordering) into created_at-ASC order,
// approximating the children's mint order so the consolidated PR body's
// per-slice bullets pair positionally with the plan's sub_plans (#1774). The
// pairing is descriptive metadata only — consolidatedPRTitleBody degrades to
// titles-only bullets on any count mismatch — so an imperfect approximation
// never mispairs load-bearing state.
func childRunIDsInMintOrder(children []*run.Run) []uuid.UUID {
	ids := make([]uuid.UUID, 0, len(children))
	for i := len(children) - 1; i >= 0; i-- {
		ids = append(ids, children[i].ID)
	}
	return ids
}

// emitConsolidatedPROpened writes a consolidated_pr_opened audit entry
// (system actor) when the orchestrator opens the parent's PR (#714).
// Best-effort, mirroring emitChildrenSettled: nil-Audit guard,
// WARN-on-error, never unwinds the settle.
func (o *Orchestrator) emitConsolidatedPROpened(ctx context.Context, runID, stageID uuid.UUID, prURL string) {
	if o.Audit == nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: Audit not configured; skipping consolidated_pr_opened entry",
			slog.String("run_id", runID.String()))
		return
	}
	payload, err := json.Marshal(map[string]any{"pull_request_url": prURL})
	if err != nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: marshal consolidated_pr_opened payload failed",
			slog.String("error", err.Error()))
		return
	}
	systemKind := audit.ActorSystem
	if _, err := o.Audit.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  "consolidated_pr_opened",
		ActorKind: &systemKind,
		Payload:   payload,
	}); err != nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: append consolidated_pr_opened failed",
			slog.String("error", err.Error()))
	}
}

// emitAcceptanceDispatched writes an acceptance_dispatched audit entry
// (system actor) when the orchestrator dispatches an acceptance stage (E31.6 /
// #1534, ADR-049). Best-effort, mirroring emitConsolidatedPROpened: nil-Audit
// guard, WARN-on-error, never unwinds the dispatch. The rendered payload
// carries stage_id/sequence/executor so a downstream surface can correlate the
// dispatch with the later acceptance_outcome_recorded entry.
func (o *Orchestrator) emitAcceptanceDispatched(ctx context.Context, runID, stageID uuid.UUID, sequence int, executor string) {
	if o.Audit == nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: Audit not configured; skipping acceptance_dispatched entry",
			slog.String("run_id", runID.String()))
		return
	}
	payload, err := json.Marshal(map[string]any{
		"stage_id": stageID.String(),
		"sequence": sequence,
		"executor": executor,
	})
	if err != nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: marshal acceptance_dispatched payload failed",
			slog.String("error", err.Error()))
		return
	}
	systemKind := audit.ActorSystem
	if _, err := o.Audit.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  "acceptance_dispatched",
		ActorKind: &systemKind,
		Payload:   payload,
	}); err != nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: append acceptance_dispatched failed",
			slog.String("error", err.Error()))
	}
}

// emitAcceptanceSkippedOutOfScope writes an acceptance_skipped_out_of_scope
// audit entry (system actor) when the orchestrator auto-terminates a degenerate
// acceptance stage — an approved plan that declares verification.out_of_scope
// with zero acceptance_criteria (E38.3 / #1657). Best-effort, mirroring
// emitAcceptanceDispatched: nil-Audit guard, WARN-on-error, never unwinds the
// walk. The category literal is byte-identical to
// server.CategoryAcceptanceSkippedOutOfScope — auditcomplete reads it to exempt
// the skipped stage from the trace-required rule and the MCP next_actions surface
// reads it to label the succeeded_acceptance_skipped_out_of_scope state. Appended
// with AppendChained so Rule 4 chain-verify stays intact. The payload carries
// stage_id/sequence/out_of_scope_count and the skip reason.
func (o *Orchestrator) emitAcceptanceSkippedOutOfScope(ctx context.Context, runID, stageID uuid.UUID, sequence, outOfScopeCount int) {
	if o.Audit == nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: Audit not configured; skipping acceptance_skipped_out_of_scope entry",
			slog.String("run_id", runID.String()))
		return
	}
	payload, err := json.Marshal(map[string]any{
		"stage_id":           stageID.String(),
		"sequence":           sequence,
		"out_of_scope_count": outOfScopeCount,
		"reason":             "approved plan declares verification.out_of_scope with zero acceptance_criteria; acceptance stage auto-terminated with no observable-change validation",
	})
	if err != nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: marshal acceptance_skipped_out_of_scope payload failed",
			slog.String("error", err.Error()))
		return
	}
	systemKind := audit.ActorSystem
	if _, err := o.Audit.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  "acceptance_skipped_out_of_scope",
		ActorKind: &systemKind,
		Payload:   payload,
	}); err != nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: append acceptance_skipped_out_of_scope failed",
			slog.String("error", err.Error()))
	}
}

// emitAcceptanceOutcomeShortCircuit writes the acceptance_outcome_recorded
// verdict the orchestrator records when it short-circuits a no-surface
// acceptance stage — either an approved plan with ZERO acceptance_criteria AND
// ZERO out_of_scope (basis empty-criteria, #1728 / E41.5) or a plan whose every
// criterion is skip_expected-with-basis (basis all-skip-with-basis, #1748 /
// E41.6). The basis and the criteria total are parametrized: empty-criteria
// passes total=0 (no criterion existed); all-skip-with-basis passes total=N and
// records all N as skipped.
//
// Unlike emitAcceptanceSkippedOutOfScope (which records a skip MARKER), this
// records a real VERDICT — but a NOT-VALIDATED one (#2347), never a passed one.
// Both bases verified exactly zero criteria: no runner, no preview, no
// observation. Emitting the same `passed`/`accepted` words a validator-shipped
// pass emits made an ABSENCE of verification render as certification everywhere
// downstream (the merge gate, the operator's status comment, release evidence).
// plan.AcceptanceVerdictNotValidated is merge-ELIGIBLE — a change with no live
// target must not be stranded — but it is a distinct word at every consumer, so
// the outcome is honest end to end. Best-effort, mirroring the other emit
// helpers: nil-Audit guard with a WARN log, WARN-on-error, never unwinds the
// walk.
//
// The category literal is byte-identical to server.CategoryAcceptanceOutcomeRecorded
// so the same audit shape the validator ships is what auditcomplete and the MCP
// next_actions classifier read. The payload mirrors the server's
// buildOutcomePayload verdict/outcome/criteria_* render contract (no criterion
// was actually validated — passed/failed stay zero) and additionally carries the
// basis field (plan.AcceptanceBasisKey → the short-circuit basis) plus
// criteria_live_validation, the count of criteria marked
// requires_live_validation, so a skip carrying a TRACKED operator-validation
// walk (#2338 / #2345) is distinguishable from one skipped on any other basis. A
// normal server-recorded verdict never sets basis, so its presence cleanly marks
// this entry as the pre-spawn short-circuit — the discriminator auditcomplete
// reads to exempt the no-trace acceptance stage from the trace-required rule
// (auditcomplete keys on BASIS, not on the verdict, so the exemption is
// unaffected by the verdict change). Appended with AppendChained (ActorKind
// system) so Rule 4 chain-verify stays intact.
//
// headSHA (#4846) is the consolidated head a decomposed parent's fan-in verify
// hold judged before releasing; a non-empty one is recorded as head_sha so the
// verdict names the head it covers. Every other caller passes "" and the key is
// omitted, so an ordinary run's payload is byte-identical to the pre-#4846 one.
func (o *Orchestrator) emitAcceptanceOutcomeShortCircuit(ctx context.Context, runID, stageID uuid.UUID, sequence int, basis string, criteriaTotal, liveValidationCount int, headSHA string) {
	if o.Audit == nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: Audit not configured; skipping acceptance_outcome_recorded short-circuit entry",
			slog.String("run_id", runID.String()))
		return
	}
	reason := "approved plan declares zero acceptance_criteria and zero verification.out_of_scope; acceptance stage short-circuited to a NOT-VALIDATED verdict with no runner spawn and no preview — zero criteria were verified"
	if basis == plan.AcceptanceBasisAllSkipWithBasis {
		reason = "approved plan's acceptance criteria are all skip_expected with an expectation_basis; acceptance stage short-circuited to a NOT-VALIDATED verdict with no runner spawn and no preview — zero criteria were verified"
	}
	fields := map[string]any{
		"stage_id":                               stageID.String(),
		"sequence":                               sequence,
		"verdict":                                plan.AcceptanceVerdictNotValidated,
		"outcome":                                plan.AcceptanceOutcomeNotValidated,
		"criteria_passed":                        0,
		"criteria_failed":                        0,
		"criteria_skipped":                       criteriaTotal,
		"criteria_total":                         criteriaTotal,
		plan.AcceptanceCriteriaLiveValidationKey: liveValidationCount,
		plan.AcceptanceBasisKey:                  basis,
		"reason":                                 reason,
	}
	if headSHA != "" {
		fields["head_sha"] = headSHA
	}
	payload, err := json.Marshal(fields)
	if err != nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: marshal acceptance_outcome_recorded short-circuit payload failed",
			slog.String("error", err.Error()))
		return
	}
	systemKind := audit.ActorSystem
	if _, err := o.Audit.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  "acceptance_outcome_recorded",
		ActorKind: &systemKind,
		Payload:   payload,
	}); err != nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: append acceptance_outcome_recorded short-circuit failed",
			slog.String("error", err.Error()))
	}
}

// AcceptanceShortCircuit describes a fired pre-spawn acceptance short-circuit
// (#1928). It is the return value of TryShortCircuitAcceptance and the inline
// Advance arm's shared core: a non-nil value means the acceptance stage was
// walked straight to succeeded with the matching audit emitted and NO runner
// dispatched. Kind names which of the three disjoint predicates fired; Basis is
// the acceptance_outcome_recorded basis value for the two verdict-recording
// predicates (empty for the out-of-scope skip, which records a marker rather
// than a verdict); CriteriaTotal is the acceptance-criteria count carried into
// the verdict payload.
type AcceptanceShortCircuit struct {
	Kind          string
	Basis         string
	CriteriaTotal int
}

// Acceptance short-circuit Kind values (#1928). Distinct from the plan-package
// Basis constants: Kind labels the predicate that fired, Basis is the audit
// payload discriminator.
const (
	AcceptanceShortCircuitOutOfScope       = "out_of_scope_skip"
	AcceptanceShortCircuitEmptyCriteria    = "empty_criteria"
	AcceptanceShortCircuitAllSkipWithBasis = "all_skip_with_basis"
)

// acceptanceStateWalkOrder is the ordered pending → succeeded state walk the
// short-circuit follows. The state machine forbids skipping straight to
// succeeded, and it also forbids re-issuing an already-passed transition, so
// walkAcceptanceToSucceededFrom starts from the stage's CURRENT state: Advance
// always finds the stage pending, and a local operator host dispatch may find it
// parked at 'awaiting_host_dispatch' (#1912, was the conflated 'dispatched'
// park pre-#1928). awaiting_host_dispatch is inserted between pending and
// dispatched so a park walks awaiting_host_dispatch → dispatched → running →
// succeeded.
//
// 'dispatched' REMAINS an intermediate state the walk passes THROUGH, but post-
// #1936 it is no longer an admissible START state for TryShortCircuitAcceptance:
// post-#1912 a 'dispatched' acceptance stage means the host-dispatch marker
// already stamped a spawn attempt, so short-circuiting it under a live runner is
// exactly the double-drive #1936 closes. A migration-missed legacy 'dispatched'
// park therefore degrades to the normal operator-dispatched spawn path (pre-#1928
// behavior) rather than short-circuiting.
var acceptanceStateWalkOrder = []run.StageState{
	run.StageStatePending,
	run.StageStateAwaitingHostDispatch,
	run.StageStateDispatched,
	run.StageStateRunning,
	run.StageStateSucceeded,
}

// walkAcceptanceToSucceededFrom transitions the acceptance stage from its
// current state through the remaining suffix of acceptanceStateWalkOrder up to
// succeeded. Starting from pending walks dispatched → running → succeeded
// (byte-identical to the pre-#1928 inline walk); starting from dispatched walks
// running → succeeded. An unknown current state falls back to walking the full
// suffix after pending.
func (o *Orchestrator) walkAcceptanceToSucceededFrom(ctx context.Context, stageID uuid.UUID, current run.StageState, kind string) error {
	startIdx := 0
	for i, s := range acceptanceStateWalkOrder {
		if s == current {
			startIdx = i
			break
		}
	}
	for _, to := range acceptanceStateWalkOrder[startIdx+1:] {
		if _, err := o.Runs.TransitionStage(ctx, stageID, to, nil); err != nil {
			return fmt.Errorf("orchestrator: walk acceptance stage to %s for %s: %w", to, kind, err)
		}
	}
	return nil
}

// tryShortCircuitAcceptanceCore is the shared acceptance short-circuit arm
// (#1928): it evaluates the three disjoint acceptance predicates
// (out-of-scope skip, empty-criteria, all-skip-with-basis), and on a hit walks
// the target acceptance stage straight to succeeded and emits the matching audit
// (the skip marker for out-of-scope, a NOT-VALIDATED verdict for the other two —
// both verified zero criteria, so neither records a pass, #2347). It
// does NOT re-enter Advance — the caller owns that so the retry-path inline arm
// stays byte-identical. Returns a non-nil *AcceptanceShortCircuit on a hit, and
// (nil, _, nil) for a nil approved plan, a false predicate, a non-acceptance
// stage, or an un-wired Artifacts repo (no state change). Only o.Artifacts != nil
// and a non-nil approved plan reach the predicates, mirroring the pre-refactor
// guard.
//
// The approved plan is resolved via loadApprovedPlanWalkingParents (#2028): a
// plan-stageless recovery child resolves its ancestor's plan by walking
// ParentRunID, so BOTH the predicates AND liveValidationRequired evaluate
// against the ancestor plan rather than falling through to nil.
//
// The predicates evaluate the EFFECTIVE verification (#3181), resolved once via
// the nil-safe EffectiveAcceptance hook: the approved plan's verification with
// acceptance_criteria replaced by the run's effective live set. Without it an
// all-skip-with-basis plan carrying an operator-added drivable criterion would
// still short-circuit to not_validated and the added criterion would never be
// driven. The predicate SET is unchanged; a nil hook or a resolver error
// evaluates the approved plan verbatim (the pre-#3181 behaviour).
//
// liveValidationRequired (E48.6 / #1953) is true ONLY when the target is an
// admissible acceptance stage, the approved plan loaded, and NONE of the three
// short-circuit predicates matched — i.e. at least one acceptance criterion
// needs a LIVE target the runner would validate against. It is false on every
// (nil, false, nil) no-op path (nil plan, non-acceptance stage, un-wired
// Artifacts) and false on every short-circuit hit (the stage settled server-
// side; no live target is needed). The admission endpoint reads it to report
// needs_target so a dispatch verb probes the target BEFORE spawning a runner
// doomed to fail category-C acceptance_target_unreachable.
//
// headSHA (#4846) is the decomposed parent's fan-in-judged consolidated head,
// carried onto the two verdict-recording predicates' payload as head_sha (the
// out-of-scope marker carries none); "" omits it. beforeSettle (#4846 R9), when
// non-nil, runs inside a MATCHED predicate case only, before the walk's first
// transition: the admission walk records a fail-open release there, so the row
// precedes the verdict and a non-matching plan records nothing. The no-plan,
// nil-Artifacts, non-acceptance and no-predicate-matched paths never call it.
func (o *Orchestrator) tryShortCircuitAcceptanceCore(ctx context.Context, r *run.Run, stages []*run.Stage, target *run.Stage, headSHA string, beforeSettle func(context.Context)) (*AcceptanceShortCircuit, bool, error) {
	if target.Type != run.StageTypeAcceptance || o.Artifacts == nil {
		return nil, false, nil
	}
	// Walk ParentRunID as a fallback when the run's OWN stages carry no plan
	// stage: a plan-stageless recovery child (#2028) must resolve its ancestor's
	// approved plan here so BOTH the three short-circuit predicates AND
	// liveValidationRequired evaluate against it — otherwise the child falls
	// through to approvedPlan==nil -> liveValidationRequired=false and its
	// acceptance dispatch spawns a doomed category-C runner. A run whose own
	// stages carry a plan resolves byte-identically (the walk never engages).
	approvedPlan, _, err := o.loadApprovedPlanWalkingParents(ctx, r, stages)
	if err != nil {
		return nil, false, fmt.Errorf("orchestrator: load approved plan for acceptance skip: %w", err)
	}
	if approvedPlan == nil {
		return nil, false, nil
	}
	// Evaluate the predicates against the EFFECTIVE verification (#3181), so
	// an operator-added drivable criterion counts and a retired one does not.
	v := o.effectiveAcceptanceVerification(ctx, r.ID, approvedPlan)
	switch {
	case plan.AcceptanceSkippableOutOfScope(v):
		runBeforeSettle(ctx, beforeSettle)
		if err := o.walkAcceptanceToSucceededFrom(ctx, target.ID, target.State, "out-of-scope skip"); err != nil {
			return nil, false, err
		}
		o.emitAcceptanceSkippedOutOfScope(ctx, r.ID, target.ID, target.Sequence, len(v.OutOfScope))
		o.logger().LogAttrs(ctx, slog.LevelInfo, "orchestrator auto-terminated acceptance stage (out_of_scope, zero acceptance_criteria)",
			slog.String("run_id", r.ID.String()),
			slog.String("stage_id", target.ID.String()),
			slog.Int("sequence", target.Sequence),
			slog.Int("out_of_scope_count", len(v.OutOfScope)),
		)
		return &AcceptanceShortCircuit{Kind: AcceptanceShortCircuitOutOfScope, CriteriaTotal: 0}, false, nil
	case plan.AcceptanceSkippableEmptyCriteria(v):
		runBeforeSettle(ctx, beforeSettle)
		if err := o.walkAcceptanceToSucceededFrom(ctx, target.ID, target.State, "empty-criteria short-circuit"); err != nil {
			return nil, false, err
		}
		o.emitAcceptanceOutcomeShortCircuit(ctx, r.ID, target.ID, target.Sequence, plan.AcceptanceBasisEmptyCriteria, 0,
			plan.LiveValidationCriteriaCount(v), headSHA)
		o.logger().LogAttrs(ctx, slog.LevelInfo, "orchestrator short-circuited acceptance stage (zero acceptance_criteria, zero out_of_scope) to a NOT-VALIDATED verdict",
			slog.String("run_id", r.ID.String()),
			slog.String("stage_id", target.ID.String()),
			slog.Int("sequence", target.Sequence),
			slog.String("basis", plan.AcceptanceBasisEmptyCriteria),
		)
		return &AcceptanceShortCircuit{Kind: AcceptanceShortCircuitEmptyCriteria, Basis: plan.AcceptanceBasisEmptyCriteria, CriteriaTotal: 0}, false, nil
	case plan.AcceptanceSkippableAllSkipWithBasis(v):
		runBeforeSettle(ctx, beforeSettle)
		if err := o.walkAcceptanceToSucceededFrom(ctx, target.ID, target.State, "all-skip-with-basis short-circuit"); err != nil {
			return nil, false, err
		}
		total := len(v.AcceptanceCriteria)
		o.emitAcceptanceOutcomeShortCircuit(ctx, r.ID, target.ID, target.Sequence, plan.AcceptanceBasisAllSkipWithBasis, total,
			plan.LiveValidationCriteriaCount(v), headSHA)
		o.logger().LogAttrs(ctx, slog.LevelInfo, "orchestrator short-circuited acceptance stage (every acceptance criterion skip_expected with basis) to a NOT-VALIDATED verdict",
			slog.String("run_id", r.ID.String()),
			slog.String("stage_id", target.ID.String()),
			slog.Int("sequence", target.Sequence),
			slog.Int("criteria_total", total),
			slog.String("basis", plan.AcceptanceBasisAllSkipWithBasis),
		)
		return &AcceptanceShortCircuit{Kind: AcceptanceShortCircuitAllSkipWithBasis, Basis: plan.AcceptanceBasisAllSkipWithBasis, CriteriaTotal: total}, false, nil
	}
	// The plan loaded and no short-circuit predicate matched: at least one
	// acceptance criterion needs a live target. No state change here — the
	// admission endpoint reports needs_target and the dispatch verb probes.
	return nil, true, nil
}

// runBeforeSettle invokes a short-circuit before-settle callback when one is
// set (#4846 R9). Nil-safe so Advance can pass nil.
func runBeforeSettle(ctx context.Context, f func(context.Context)) {
	if f != nil {
		f(ctx)
	}
}

// effectiveAcceptanceVerification returns the verification the acceptance
// short-circuit predicates evaluate (#3181): the EffectiveAcceptance hook's
// result when wired and readable, else the approved plan's verification
// verbatim. The fallback (nil hook, or a resolver error — WARN-logged naming the
// run) is byte-identical to the pre-#3181 behaviour, the same fail-open
// direction the server takes on an unreadable approval chain elsewhere.
func (o *Orchestrator) effectiveAcceptanceVerification(ctx context.Context, runID uuid.UUID, p *plan.Plan) plan.Verification {
	if o.EffectiveAcceptance == nil {
		return p.Verification
	}
	v, err := o.EffectiveAcceptance.EffectiveAcceptanceVerification(ctx, runID, p)
	if err != nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn,
			"orchestrator: effective acceptance verification unresolvable; evaluating the short-circuit against the approved plan verbatim",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()))
		return p.Verification
	}
	return v
}

// readAcceptance refreshes the admission snapshot under LockStageAdmission.
// A missing or moved target (including a marker that won the CAS) is a no-op.
func (o *Orchestrator) readAcceptance(ctx context.Context, runID, stageID uuid.UUID) (*run.Run, []*run.Stage, *run.Stage, error) {
	r, err := o.Runs.GetRun(ctx, runID)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("orchestrator: get run for acceptance admission: %w", err)
	}
	stages, err := o.Runs.ListStagesForRun(ctx, runID)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("orchestrator: list stages for acceptance admission: %w", err)
	}
	var target *run.Stage
	for _, s := range stages {
		if s.ID == stageID {
			target = s
			break
		}
	}
	if r.State.IsTerminal() || target == nil || target.Type != run.StageTypeAcceptance || !run.AcceptanceIsDispatchable(target.State) {
		return nil, nil, nil, nil
	}
	return r, stages, target, nil
}

// TryShortCircuitAcceptance is the exported entry point (#1928) the acceptance-
// admission endpoint calls BEFORE a local host dispatch spawns a runner. It
// evaluates the same three short-circuit predicates the Advance arm does, but
// keyed on an explicit (runID, stageID) rather than the earliest pending stage,
// so a run whose every acceptance criterion is skip_expected-with-basis (or
// whose plan is out-of-scope / empty-criteria) settles server-side WITHOUT
// spawning a runner that would fail category-C acceptance_target_unreachable.
//
// The target must be an acceptance stage in a dispatch-admissible state — post-
// #1936 that set is exactly {pending, awaiting_host_dispatch}. 'dispatched' is NO
// LONGER admissible: post-#1912 a 'dispatched' acceptance stage means the host-
// dispatch marker already stamped a spawn attempt, so short-circuiting it under a
// live runner is the double-drive this closes (a migration-missed legacy
// 'dispatched' park degrades to the normal operator-dispatched spawn path
// instead). Every other state — already-settled, non-acceptance, an unknown stage
// id — returns (nil, false, nil) as a no-op, which the endpoint renders
// short_circuited:false and the caller's own spawn path handles as today. On a hit
// it walks the stage to succeeded, emits the matching audit, then re-enters
// Advance so the run rolls forward (completeRun or later stages) exactly as the
// inline arm does, and returns the fired short-circuit.
//
// CONCURRENCY FENCE (#1936): the whole read -> admissibility-check -> walk runs
// under the per-stage admission lock (LockStageAdmission) that the host-dispatch
// spawn marker (server.handleHostDispatchStage) also takes, serializing the two
// within one fishhawkd process. The marker therefore either waits for the walk to
// finish (then observes the settled stage and 409s, spawning nothing) or wins the
// CAS first (then this admission re-reads 'dispatched' UNDER the lock and no-ops
// per the narrowed admissible set). The lock is released BEFORE the Advance
// re-entry: the double-drive race is over once the stage is terminal, and Advance
// must not run under the lock (it re-enters this package's advance loop and would
// otherwise widen the critical section for no benefit).
//
// POINT OF NO RETURN (binding condition 1, #1936): the caller MAY bound the
// pre-mutation phase (the GetRun/ListStagesForRun admissibility reads) with a
// timeout, but once the walk's FIRST state transition is reachable the remaining
// walk (all transitions + verdict audit + settle + the Advance re-entry) runs on
// context.WithoutCancel(ctx) — a context with NO deadline that neither a client
// disconnect nor the handler's own timeout can cancel. So an admission that
// starts either fully settles or never starts. The timeout does NOT bound the
// LockStageAdmission acquisition that precedes those reads: it is a plain,
// non-context-aware sync.Mutex.Lock(), so a goroutine parked behind a long-held
// lock waits past the deadline. That degrades safely — the lock hold is bounded
// by the holder's own walk, whose repo calls remain bounded by their DB/statement
// timeouts (the honest liveness backstop), and on release the by-then-expired
// context fails the first read fast so nothing mutates.
//
// The second return value, liveValidationRequired (E48.6 / #1953), is true ONLY on
// the admissible-acceptance, plan-loaded, no-predicate-matched path (the short
// circuit did NOT fire and the stage still needs a live target). It is false on
// every no-op path — a non-admissible state, an unknown/non-acceptance stage, a nil
// plan, an un-wired orchestrator — and false alongside a fired short-circuit. The
// admission endpoint reads it to add needs_target + the target hosts / expected head
// SHA to its short_circuited:false response.
//
// FAN-IN VERIFY HOLD (#4846): on a PENDING target the walk first consults the
// read-only DecomposedParentFanInHold predicate Advance shares. A held top-level
// decomposed parent returns (nil, false, nil) with nothing mutated, and a
// predicate error returns with nothing mutated. A released parent's verdict
// carries the judged head as head_sha. A fail-open release is recorded through
// the before-settle callback only when a short-circuit predicate matched, so its
// fan_in_verify_unavailable row precedes the verdict (when the best-effort append
// succeeds) and a non-matching plan records nothing here. An awaiting_host_dispatch
// target checks only first-round recovery (#5920), retaining R1 otherwise.
func (o *Orchestrator) TryShortCircuitAcceptance(ctx context.Context, runID, stageID uuid.UUID) (*AcceptanceShortCircuit, bool, error) {
	if o.Runs == nil {
		return nil, false, errors.New("orchestrator: Runs is nil")
	}

	// Acquire the per-stage admission fence BEFORE the admissibility reads so the
	// concurrent host-dispatch marker cannot observe a walk-intermediate state
	// (#1936). Released explicitly before the Advance re-entry (see below); the
	// deferred unlock is the safety net for every early-return / error path.
	unlock := o.LockStageAdmission(stageID)
	unlocked := false
	releaseLock := func() {
		if !unlocked {
			unlocked = true
			unlock()
		}
	}
	defer releaseLock()

	r, stages, target, err := o.readAcceptance(ctx, runID, stageID)
	if err != nil || target == nil {
		return nil, false, err
	}
	// The host-dispatch marker, called next, refuses the same stage and says why.
	if PlanAheadNotSucceeded(stages, target) != nil {
		return nil, false, nil
	}

	hold, err := o.AcceptanceFanInHold(ctx, r, stages, target)
	if err != nil {
		return nil, false, fmt.Errorf("orchestrator: fan-in verify hold for acceptance admission: %w", err)
	}
	if hold.Held {
		o.logger().LogAttrs(ctx, slog.LevelInfo, "orchestrator: acceptance admission held: see the orchestrator README (Consolidation before acceptance) for the remedy",
			slog.String("run_id", r.ID.String()),
			slog.String("stage_id", target.ID.String()),
			slog.String("hold_cause", hold.HoldCause),
			slog.String("remedy", hold.Remedy),
			slog.String("consolidated_branch", hold.ConsolidatedBranch),
			slog.String("head_sha", hold.HeadSHA),
		)
		return nil, false, nil
	}

	// After the fan-in hold, whose remedy is the more exact one. The marker, called
	// next, refuses the same stage and says why.
	if run.UnfinishedImplementAhead(stages, target) != nil {
		return nil, false, nil
	}

	// POINT OF NO RETURN (binding condition 1, #1936): from here the walk may
	// mutate stage state, so it runs on a context that a client disconnect or the
	// handler's own timeout can no longer cancel. context.WithoutCancel keeps the
	// parent's values but drops its deadline and cancellation, so an admission that
	// starts its walk always runs to completion — settle + audit + Advance — rather
	// than wedging the stage at an intermediate state.
	mutationCtx := context.WithoutCancel(ctx)
	// A fail-open release (#4792) is recorded only when a predicate matched,
	// before the walk's first transition and so before the verdict (R3/R9). A
	// non-matching plan records nothing here; the marker or Advance records it
	// when it actually releases the spawn.
	recordRelease := func(c context.Context) {
		o.RecordFanInHoldRelease(c, r, target, hold)
	}
	sc, liveValidationRequired, err := o.tryShortCircuitAcceptanceCore(mutationCtx, r, stages, target, hold.HeadSHA, recordRelease)
	if errors.As(err, new(run.ImplementNotFinishedError)) { // reopened since the read above
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if sc == nil {
		return nil, liveValidationRequired, nil
	}
	// The race is over once the stage is terminal: release the fence BEFORE the
	// Advance re-entry so Advance never runs under the admission lock.
	releaseLock()
	// Re-enter Advance so the now-terminal acceptance stage rolls the run
	// forward (completeRun / later stages) in the same request — identical to
	// the inline Advance arm's re-entry. Runs on the detached mutationCtx so a
	// disconnect between the walk and this re-entry cannot strand the run.
	if _, err := o.Advance(mutationCtx, runID); err != nil {
		return nil, false, fmt.Errorf("orchestrator: advance after acceptance short-circuit: %w", err)
	}
	return sc, false, nil
}

// SliceConflict carries the structured provenance of a slice-branch
// merge conflict during fan-in (ADR-041 / #1142). integrateSlices
// returns it (non-nil) instead of string-parsing the free-form failure
// reason: the conflicting slice's index AND its owning child run id are
// the machine resume target the next_actions arm reads back from the
// slice_integration_conflict audit payload. Detail is the human-display
// message (stable "slice integration conflict: ..." prefix); the resume
// target is the structured fields, never parsed from Detail.
//
// Because the base tip is folded in AFTER the slice merges (#4343), a slice
// merge meets only the consolidated tip its slice was built on plus the
// slices merged before it in this pass, so a SliceConflict is a slice-vs-slice
// conflict, or a consolidated branch CREATED at a newer base tip than a
// wave-0 slice was built on. A slice-vs-main conflict on a pre-existing
// consolidated branch is a base-fold conflict instead (slices_integrated
// base_fold_conflict), never a SliceConflict.
//
// BaseSHA, ConflictingBasePaths, BaseAttribution and CompareTruncated are the
// best-effort attribution of the conflict to base paths (ADR-096 D4 / #4294):
// the base tip the pass integrated against, the files both the base delta and
// the slice delta touch (sorted, never nil), how that was decided
// (paths_overlap | no_base_overlap | unavailable:<reason>), and whether a
// compare was truncated. They never change routing.
type SliceConflict struct {
	SliceIndex           int
	ChildRunID           uuid.UUID
	Detail               string
	BaseSHA              string
	ConflictingBasePaths []string
	BaseAttribution      string
	CompareTruncated     bool
}

// ErrSliceHeadMissing is the sentinel a *SliceHeadMissingError matches under
// errors.Is (#4079): a succeeded decomposed child's slice branch does not
// exist on the forge, so the fan-in cannot merge it.
var ErrSliceHeadMissing = errors.New("orchestrator: slice head missing")

// SliceHeadMissingError is the typed fan-in failure for a CONFIRMED-absent
// slice branch (#4079): MergeBranch answered 404 for the slice head AND a
// GetBranchSHA probe confirmed the head does not exist. It is the shape a
// child that reached succeeded without ever pushing its slice leaves behind.
// The child-completion sweeper keeps the parent parked on it (never a
// category-B give-up), so the next tick's idempotent merge integrates the
// slice once its branch exists — a resumed child push, or an operator push of
// the runner's pinned checkpoint ref. Callers that park on ANY integration
// error (the event-driven maybeAdvanceDecomposedParent arm and
// IntegrateCompletedWave, which returns the error unwrapped) need no change.
type SliceHeadMissingError struct {
	SliceIndex int
	ChildRunID uuid.UUID
	Branch     string
}

func (e *SliceHeadMissingError) Error() string {
	return fmt.Sprintf("slice head missing: slice %d (child run %s) branch %q does not exist; the child never pushed its slice",
		e.SliceIndex, e.ChildRunID, e.Branch)
}

// Is makes errors.Is(err, ErrSliceHeadMissing) true for the typed error.
func (*SliceHeadMissingError) Is(target error) bool { return target == ErrSliceHeadMissing }

// integrateSlicesPageSize bounds each ListRuns page the fan-in
// children-listing walk fetches. Decompositions are small (a handful of
// slices), so this is far above any realistic child count — but the walk
// PAGINATES TO COMPLETION (#1142 partial-integration safety) so a future
// large fan-out can never silently integrate only the first page. A var
// (not a const) only so the pagination test can shrink it to exercise the
// multi-page walk without seeding 100+ child rows.
var integrateSlicesPageSize = 100

// IntegrateSlices is the exported wrapper the child-completion sweeper's
// adapter calls: it loads the parent run then delegates to integrateSlices
// (ADR-041 / #1142). A non-nil *SliceConflict means a slice branch failed
// to merge (the parent must fail recoverable); a nil conflict + nil error
// means a clean integration (or a graceful skip).
func (o *Orchestrator) IntegrateSlices(ctx context.Context, parentRunID uuid.UUID) (*SliceConflict, error) {
	if o.Runs == nil {
		return nil, errors.New("orchestrator: Runs is nil")
	}
	r, err := o.Runs.GetRun(ctx, parentRunID)
	if err != nil {
		return nil, fmt.Errorf("get parent run: %w", err)
	}
	return o.integrateSlices(ctx, r)
}

// SliceIntegrationUnavailable reports why integrateSlices cannot integrate
// parent's slices at all, or "" when it can. It is the ONE predicate behind
// integrateSlices' graceful skip — no GitHub client wired, or a parent with no
// GitHub installation id (a GitHub-less or GitLab-forge deployment) — exported
// so the server's decomposed-parent acceptance gate (#4080) can tell "no
// integration authority exists, so no slices_integrated record will ever be
// written" from "integration exists but has not covered every child yet". The
// gate stands down on the former (approval condition C3: a deployment that
// cannot integrate must never be wedged waiting for a record nobody writes)
// and refuses on the latter. A nil receiver reports unavailable too, so a
// caller holding a nil *Orchestrator needs no separate nil check.
func (o *Orchestrator) SliceIntegrationUnavailable(parent *run.Run) string {
	if o == nil || o.GitHub == nil {
		return "GitHub not configured"
	}
	if parent.InstallationID == nil || *parent.InstallationID == 0 {
		return "run has no installation_id"
	}
	return ""
}

// integrateSlices is the fan-in step (ADR-041 / E24.2 / #1142): once every
// decomposed child has succeeded, it sequentially merges each succeeded
// slice branch fishhawk/run-<parent>/slice-<n> onto the consolidated
// branch fishhawk/run-<parent> in ascending slice-index order via
// server-side git merges, creating the consolidated branch from the run's
// base ref first (under E24.1/#1141 nobody else creates it). A merge
// conflict returns a non-nil *SliceConflict (the caller fails the parent
// implement stage category-B recoverable); a clean run emits a
// slices_integrated audit and returns (nil, nil).
//
// When the consolidated branch already exists, a succeeded slice was pending
// and the fan-out has settled (every child succeeded), the resolved base tip
// is folded in AFTER the slice merges (ADR-096 D4 / #4294, fold-last since
// #4343, fanin_basetip.go), so the consolidated head is built on the current
// base tip. Folding last means every pending slice merges onto the
// consolidated tip it was built on, so a slice-vs-main conflict surfaces as a
// base-fold conflict: the fold is skipped, the head stays clean on the slices'
// own base, slices_integrated.base_fold_conflict attributes it, and the
// merge-time rebase verb's conflict-resolution pass (#3202 / #4304) resolves
// it. A pass whose fan-out has not settled records deferred_children_in_flight
// and does not fold.
//
// Graceful-skip (nil, nil — same posture as maybeOpenConsolidatedPR /
// fireDispatch) when GitHub/installation isn't wired or there are zero
// succeeded children: the CLI/dev posture must never regress.
func (o *Orchestrator) integrateSlices(ctx context.Context, parent *run.Run) (*SliceConflict, error) {
	// Graceful-skip when GitHub can't be reached (no client / no
	// installation) — the consolidated branch is simply not produced, the
	// same posture maybeOpenConsolidatedPR takes. The predicate is
	// SliceIntegrationUnavailable, shared with the server's decomposed-parent
	// acceptance gate (#4080) so the gate stands down on EXACTLY the
	// deployments where this skip fires.
	if reason := o.SliceIntegrationUnavailable(parent); reason != "" {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: "+reason+"; skipping slice integration",
			slog.String("run_id", parent.ID.String()))
		return nil, nil
	}
	scope := forge.FromGitHubInstallationID(*parent.InstallationID)

	children, err := o.listAllDecomposedChildren(ctx, parent.ID)
	if err != nil {
		return nil, fmt.Errorf("list decomposed children: %w", err)
	}

	// Keep succeeded children, ascending by slice index. A SUCCEEDED child
	// missing SliceIndex FAILS CLOSED (#4080): it has no derivable slice
	// branch, and skipping it would emit a slices_integrated whose
	// child_run_ids silently omits a slice — a partial fan-in every caller
	// would then advance on toward review and acceptance. Refusing BEFORE any
	// CreateRef / MergeBranch keeps slices_integrated.child_run_ids equal to
	// the FULL succeeded set on every pass. The invariant this rests on: the
	// ONLY site that mints a decomposition child is fanoutDecomposition, which
	// sets DecomposedFrom and SliceIndex together (run.ChildParamsFrom
	// inherits neither), so a minted child can never lack slice_index — only a
	// malformed legacy row reaches this branch. Non-succeeded children are
	// filtered out as before; whether the PARENT may advance with them is the
	// caller's decision.
	succeeded := make([]*run.Run, 0, len(children))
	for _, c := range children {
		if c.State != run.StateSucceeded {
			continue
		}
		if c.SliceIndex == nil {
			o.logger().LogAttrs(ctx, slog.LevelError, "orchestrator: succeeded decomposed child missing slice_index; refusing the fan-in",
				slog.String("parent_run_id", parent.ID.String()),
				slog.String("child_run_id", c.ID.String()))
			return nil, fmt.Errorf("succeeded decomposed child %s has no slice_index; refusing a fan-in that would drop its slice", c.ID)
		}
		succeeded = append(succeeded, c)
	}
	if len(succeeded) == 0 {
		// Zero children to integrate — an ordinary non-decomposed run, or a
		// decomposition with no succeeded child yet. Same skip posture as
		// maybeOpenConsolidatedPR's zero-children branch.
		return nil, nil
	}
	sort.SliceStable(succeeded, func(i, j int) bool {
		return *succeeded[i].SliceIndex < *succeeded[j].SliceIndex
	})

	repo, err := parseRepo(parent.Repo)
	if err != nil {
		return nil, fmt.Errorf("parse repo %q: %w", parent.Repo, err)
	}

	base, err := o.baseBranch(ctx, scope, repo)
	if err != nil {
		return nil, fmt.Errorf("resolve base ref: %w", err)
	}
	baseSHA, exists, err := o.GitHub.GetBranchSHA(ctx, scope, repo, base)
	if err != nil {
		return nil, fmt.Errorf("resolve base ref %q: %w", base, err)
	}
	if !exists {
		return nil, fmt.Errorf("base ref %q does not exist on %s", base, repo)
	}

	// Ensure the consolidated branch exists, creating it from the base sha
	// when absent. CreateRef's 422 "already exists" no-op makes a
	// re-entrant settle (sweeper + event-driven race) safe. The pending set
	// is read BEFORE any merge: the fold below folds only a pass that
	// integrates something new, and this pass's own slice merges must not
	// make its slices look already covered.
	consolidated := consolidatedBranch(parent.ID)
	integrationCommitSHAs := make([]string, 0, len(succeeded)+1)
	fold := baseFoldRecord{baseRef: base, baseSHA: baseSHA, outcome: baseFoldNotAttempted}
	consolidatedTip, cexists, err := o.GitHub.GetBranchSHA(ctx, scope, repo, consolidated)
	if err != nil {
		return nil, fmt.Errorf("resolve consolidated branch %q: %w", consolidated, err)
	}
	var pending []*run.Run
	if !cexists {
		if err := o.GitHub.CreateRef(ctx, scope, repo, consolidated, baseSHA); err != nil {
			return nil, fmt.Errorf("create consolidated branch %q: %w", consolidated, err)
		}
		fold.outcome = baseFoldCreatedAtTip
	} else {
		pending = pendingSlices(succeeded, o.integratedChildRunIDs(ctx, parent.ID))
	}

	// Merge each succeeded slice in ascending order. A 204 (already merged)
	// is an idempotent no-op so a resumed pass is clean. Each 201 returns the
	// integration merge commit SHA, accumulated so slices_integrated records
	// them for the ADR-035 lineage guard (#1459); a 204 returns "" and is
	// skipped — the SHA was recorded on the original 201 pass.
	childIDs := make([]string, 0, len(succeeded))
	for _, c := range succeeded {
		head := sliceBranch(parent.ID, *c.SliceIndex)
		msg := fmt.Sprintf("Integrate slice %d (run %s) into %s", *c.SliceIndex, shortRunID(c.ID), consolidated)
		mergeSHA, err := o.GitHub.MergeBranch(ctx, scope, repo, consolidated, head, msg)
		switch {
		case err == nil:
			childIDs = append(childIDs, c.ID.String())
			if mergeSHA != "" {
				integrationCommitSHAs = append(integrationCommitSHAs, mergeSHA)
				// Record the merge SHA on the parent chain the INSTANT the
				// commit is created — durable across a later slice's
				// conflict/error early return and a re-entrant 204 no-op pass,
				// both of which never reach the terminal emitSlicesIntegrated
				// (#1806). buildReportedHeadLedger unions this alongside
				// slices_integrated.integration_commit_shas.
				o.emitIntegrationCommitRecorded(ctx, parent.ID, mergeSHA, *c.SliceIndex, c.ID.String(), consolidated)
			}
		case errors.Is(err, forge.ErrMergeConflict):
			// Best-effort attribution to base paths (ADR-096 D4); it never
			// changes routing — the conflict still names this slice.
			attr := o.attributeSliceConflict(ctx, scope, repo, baseSHA, head, o.sliceScopeFiles(ctx, parent.ID)[*c.SliceIndex])
			o.logger().LogAttrs(ctx, slog.LevelInfo, "orchestrator: slice integration conflict",
				slog.String("parent_run_id", parent.ID.String()),
				slog.String("conflicting_child_run_id", c.ID.String()),
				slog.Int("conflicting_slice_index", *c.SliceIndex),
				slog.String("base_attribution", attr.attribution))
			return &SliceConflict{
				SliceIndex:           *c.SliceIndex,
				ChildRunID:           c.ID,
				Detail:               sliceConflictDetail(*c.SliceIndex, c.ID, consolidated, attr.paths),
				BaseSHA:              baseSHA,
				ConflictingBasePaths: attr.paths,
				BaseAttribution:      attr.attribution,
				CompareTruncated:     attr.compareTruncated,
			}, nil
		case errors.Is(err, forge.ErrNotFound) && o.sliceHeadAbsent(ctx, scope, repo, head):
			// #4079: the merge endpoint 404s when the base OR the head is
			// missing. The consolidated base was created or confirmed just
			// above, so probe the head; only a CONFIRMED-absent head (exists
			// false, nil probe error) is classified. A probe error or an
			// existing head falls through to the generic wrap below, so an
			// unrelated 404 is never misread as a missing slice. Merge SHAs
			// already recorded for earlier slices are unaffected.
			o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: slice head missing; a succeeded child never pushed its slice branch",
				slog.String("parent_run_id", parent.ID.String()),
				slog.String("child_run_id", c.ID.String()),
				slog.Int("slice_index", *c.SliceIndex),
				slog.String("branch", head))
			return nil, &SliceHeadMissingError{SliceIndex: *c.SliceIndex, ChildRunID: c.ID, Branch: head}
		default:
			return nil, fmt.Errorf("merge slice %d (child %s) onto %s: %w", *c.SliceIndex, c.ID, consolidated, err)
		}
	}

	// Base fold (ADR-096 D4 / #4294, fold-last since #4343): the branch
	// pre-exists (an earlier wave boundary or a partial pass created it,
	// possibly on an older base) and this pass integrated a pending slice, so
	// merge the base tip in AFTER the slices. Every pending slice then merged
	// onto the consolidated tip it was built on, and a slice-vs-main conflict
	// surfaces HERE as a fold conflict rather than as an unroutable
	// slice_integration_conflict. A pass with no pending slice never folds: it
	// must not move a head the D5 merge-candidate pass may already have
	// verified. A pass whose fan-out has not settled (a child that is not
	// succeeded) never folds either: that child was built on the pre-fold tip
	// and may yet be integrated or re-driven onto it.
	if cexists && len(pending) > 0 {
		if !fanOutSettled(children) {
			fold.outcome = baseFoldDeferredInFlight
		} else {
			outcome, foldSHA, ferr := o.foldBaseTip(ctx, scope, repo, consolidated, base, baseSHA)
			if ferr != nil {
				// A non-conflict forge failure parks the parent. The slice merge
				// commits are already durable as integration_commit_recorded
				// rows; slices_integrated is not written, so the next pass
				// re-runs the slice merges as 204 no-ops and retries the fold.
				return nil, fmt.Errorf("fold base %s@%s into %q: %w", base, shortSHA(baseSHA), consolidated, ferr)
			}
			switch outcome {
			case baseFoldMerged:
				// Appended LAST, so the newest integration_commit_recorded row
				// (and the last integration_commit_shas entry) is the tip.
				integrationCommitSHAs = append(integrationCommitSHAs, foldSHA)
				o.emitBaseFoldRecorded(ctx, parent.ID, foldSHA, consolidated, base, baseSHA)
			case baseFoldConflict:
				// A slice (pending or earlier) conflicts with the new base.
				// Degrade: skip the fold and keep the clean head on the slices'
				// own base; the merge-time rebase verb's conflict-resolution
				// pass (#3202 / #4304) owns it. Every succeeded slice is now
				// integrated, so attribution spans all of them.
				fold.conflict = o.attributeFoldConflict(ctx, scope, repo, parent.ID, consolidatedTip, baseSHA, succeeded, o.sliceScopeFiles(ctx, parent.ID))
				o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: base fold conflicted; keeping the consolidated head on its existing base",
					slog.String("parent_run_id", parent.ID.String()),
					slog.String("consolidated_branch", consolidated),
					slog.String("base_sha", baseSHA),
					slog.String("base_attribution", fold.conflict.attribution))
			}
			fold.outcome = outcome
		}
	}

	// Import the succeeded children's open HIGH/MEDIUM concerns into the
	// parent's ledger BEFORE slices_integrated (E94.1 / #4692, ADR-117 D2).
	// Every fan-in reaches this point — the consolidate / integrate-wave
	// verbs, the child-completion sweeper and the event-driven arm — and the
	// import is idempotent, so a between-wave pass imports the newly
	// succeeded children and re-imports nothing. Fail-closed: an import error
	// writes no slices_integrated row and the parent stays parked for the
	// next pass, because integrating without the import is the defect.
	if err := o.importSliceConcerns(ctx, parent.ID, succeeded); err != nil {
		return nil, fmt.Errorf("import slice concerns into parent %s: %w", parent.ID, err)
	}
	o.emitSlicesIntegrated(ctx, parent.ID, childIDs, consolidated, integrationCommitSHAs, fold)
	o.logger().LogAttrs(ctx, slog.LevelInfo, "orchestrator integrated decomposed slices",
		slog.String("parent_run_id", parent.ID.String()),
		slog.String("consolidated_branch", consolidated),
		slog.Int("slice_count", len(childIDs)))
	return nil, nil
}

// importSliceConcerns hands the succeeded children's ids to the wired
// SliceConcernImporter (E94.1 / #4692). Nil importer = nothing imported.
func (o *Orchestrator) importSliceConcerns(ctx context.Context, parentID uuid.UUID, succeeded []*run.Run) error {
	if o.SliceConcerns == nil {
		return nil
	}
	ids := make([]uuid.UUID, 0, len(succeeded))
	for _, c := range succeeded {
		ids = append(ids, c.ID)
	}
	return o.SliceConcerns.ImportSliceConcerns(ctx, parentID, ids)
}

// sliceHeadAbsent reports whether the slice head branch is CONFIRMED absent:
// GetBranchSHA answered (_, false, nil). A probe error is NOT confirmation —
// it returns false so the caller keeps the generic error (#4079).
func (o *Orchestrator) sliceHeadAbsent(ctx context.Context, scope forge.CredentialScope, repo forge.RepoRef, head string) bool {
	_, exists, err := o.GitHub.GetBranchSHA(ctx, scope, repo, head)
	if err != nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: slice head probe failed after a merge 404; keeping the generic integration error",
			slog.String("branch", head),
			slog.String("error", err.Error()))
		return false
	}
	return !exists
}

// listAllDecomposedChildren pages ListRuns(DecomposedFrom=parent) to
// COMPLETION (#1142 partial-integration safety): a full page is NOT
// silently treated as the whole set — the walk advances the offset until
// a short page proves the listing is exhausted. Never integrating only
// the first page is the fail-closed requirement; without it a fan-out
// exceeding one page would consolidate a PR silently missing later slices.
func (o *Orchestrator) listAllDecomposedChildren(ctx context.Context, parentID uuid.UUID) ([]*run.Run, error) {
	var out []*run.Run
	offset := 0
	for {
		page, err := o.Runs.ListRuns(ctx, run.ListRunsFilter{
			DecomposedFrom: &parentID,
			Limit:          integrateSlicesPageSize,
			Offset:         offset,
		})
		if err != nil {
			return nil, err
		}
		out = append(out, page...)
		if len(page) < integrateSlicesPageSize {
			break
		}
		offset += len(page)
	}
	return out, nil
}

// sliceBranch is the sole-writer slice branch the decomposed child at
// sliceIndex pushed to (E24.1 / #1141 / ADR-041):
// fishhawk/run-<shortParent>/slice-<n>. It derives from runBranchPrefix
// (NOT consolidatedBranch — the consolidated branch is the non-nesting
// "-consolidated" sibling, see runBranchPrefix's D/F-conflict note) and
// MUST stay byte-identical to the runner's childSliceBranch
// (runner/cmd/fishhawk-runner/main.go), which derives the same name; a
// divergence orphans a slice's commits from the fan-in merge (surfaces as
// a 404 ErrNotFound on MergeBranch).
func sliceBranch(parentID uuid.UUID, sliceIndex int) string {
	return runBranchPrefix(parentID) + "/slice-" + strconv.Itoa(sliceIndex)
}

// SliceBranch is the canonical, exported derivation of a decomposed child's
// per-slice sole-writer branch (ADR-041 / E24.1 / #1141):
// fishhawk/run-<short-parent>/slice-<n>. It delegates to the single
// unexported sliceBranch formula so there is exactly one source of truth for
// the name. Out-of-package consumers (e.g. server.fixupBranchFor, #1246) MUST
// call this rather than re-hardcoding the slice-branch literal — the same
// duplicated-reconstruction drift that orphaned parent fix-up commits on the
// #1243 consolidated rename (#1245). It MUST stay byte-identical to the
// runner's childSliceBranch (runner/cmd/fishhawk-runner/main.go), which
// derives the same name in the separate runner module that cannot import this
// package.
func SliceBranch(parentID uuid.UUID, sliceIndex int) string {
	return sliceBranch(parentID, sliceIndex)
}

// emitSlicesIntegrated writes a slices_integrated audit entry (system
// actor) once every succeeded slice merged cleanly onto the consolidated
// branch (#1142). Consumed by E24.7. Best-effort, mirroring
// emitChildrenSettled: nil-Audit guard, WARN-on-error, never unwinds the
// settle.
//
// integrationCommitSHAs are the merge commit SHAs the fan-in created on the
// consolidated branch (one per 201 merge). Recorded additively as
// integration_commit_shas so the server-side ADR-035 lineage guard can
// attribute the "Integrate slice N" merges instead of flagging them foreign
// at a later report boundary (#1459). The existing child_run_ids /
// consolidated_branch / slice_count fields are unchanged so downstream
// consumers (children_status, consolidatedBranchFromAudit) are unaffected.
//
// fold adds the ADR-096 D4 (#4294) base fields additively: base_ref, base_sha,
// base_fold_outcome (created_at_tip | merged | already_contained | conflict |
// deferred_children_in_flight | not_attempted) and, on a conflict outcome,
// base_fold_conflict with the attributed slice and base paths. The fold runs
// after the slice merges (#4343), so a merged fold's SHA trails
// integration_commit_shas.
func (o *Orchestrator) emitSlicesIntegrated(ctx context.Context, parentRunID uuid.UUID, childIDs []string, consolidatedBranch string, integrationCommitSHAs []string, fold baseFoldRecord) {
	if o.Audit == nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: Audit not configured; skipping slices_integrated entry",
			slog.String("parent_run_id", parentRunID.String()))
		return
	}
	fields := map[string]any{
		"child_run_ids":           childIDs,
		"consolidated_branch":     consolidatedBranch,
		"slice_count":             len(childIDs),
		"integration_commit_shas": integrationCommitSHAs,
		"base_ref":                fold.baseRef,
		"base_sha":                fold.baseSHA,
		"base_fold_outcome":       fold.outcome,
	}
	if fold.conflict != nil {
		fields["base_fold_conflict"] = fold.conflict.payload()
	}
	payload, err := json.Marshal(fields)
	if err != nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: marshal slices_integrated payload failed",
			slog.String("error", err.Error()))
		return
	}
	systemKind := audit.ActorSystem
	if _, err := o.Audit.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     parentRunID,
		Timestamp: time.Now().UTC(),
		Category:  "slices_integrated",
		ActorKind: &systemKind,
		Payload:   payload,
	}); err != nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: append slices_integrated failed",
			slog.String("error", err.Error()))
	}
}

// emitIntegrationCommitRecorded writes an integration_commit_recorded audit
// entry (system actor) immediately after each successful 201 slice merge, so
// the merge SHA is durable the instant the commit is created — BEFORE the
// merge loop reaches a slice that may conflict or error (#1806). The terminal
// emitSlicesIntegrated fires only on a fully-clean pass, so a partial pass
// that merges some slices then bails early, or a re-entrant pass that sees
// those merges as 204 no-ops, would otherwise lose the SHA from the reported-
// head ledger forever and flag it foreign at the parent fix-up boundary.
// buildReportedHeadLedger unions merge_sha in alongside
// slices_integrated.integration_commit_shas. Best-effort, mirroring
// emitSlicesIntegrated: nil-Audit guard, WARN-on-error, never unwinds the
// settle.
func (o *Orchestrator) emitIntegrationCommitRecorded(ctx context.Context, parentRunID uuid.UUID, mergeSHA string, sliceIndex int, childRunID, consolidatedBranch string) {
	if o.Audit == nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: Audit not configured; skipping integration_commit_recorded entry",
			slog.String("parent_run_id", parentRunID.String()))
		return
	}
	payload, err := json.Marshal(map[string]any{
		"merge_sha":           mergeSHA,
		"slice_index":         sliceIndex,
		"child_run_id":        childRunID,
		"consolidated_branch": consolidatedBranch,
	})
	if err != nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: marshal integration_commit_recorded payload failed",
			slog.String("error", err.Error()))
		return
	}
	systemKind := audit.ActorSystem
	if _, err := o.Audit.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     parentRunID,
		Timestamp: time.Now().UTC(),
		Category:  "integration_commit_recorded",
		ActorKind: &systemKind,
		Payload:   payload,
	}); err != nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: append integration_commit_recorded failed",
			slog.String("error", err.Error()))
	}
}

// emitSliceIntegrationConflict writes a slice_integration_conflict audit
// entry (system actor) when a slice branch fails to merge during fan-in
// (#1142). The payload carries the STRUCTURED conflict provenance —
// conflicting_slice_index + conflicting_child_run_id — so the next_actions
// arm sources the resume target from this entry rather than parsing the
// stage's free-form failure reason. Best-effort.
//
// base_sha, conflicting_base_paths (always an array), base_attribution and
// compare_truncated carry the best-effort base attribution (ADR-096 D4 /
// #4294); they are informational and never the resume target.
func (o *Orchestrator) emitSliceIntegrationConflict(ctx context.Context, parentRunID, stageID uuid.UUID, conflict *SliceConflict) {
	if o.Audit == nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: Audit not configured; skipping slice_integration_conflict entry",
			slog.String("parent_run_id", parentRunID.String()))
		return
	}
	basePaths := conflict.ConflictingBasePaths
	if basePaths == nil {
		basePaths = []string{}
	}
	payload, err := json.Marshal(map[string]any{
		"parent_stage_id":          stageID.String(),
		"conflicting_slice_index":  conflict.SliceIndex,
		"conflicting_child_run_id": conflict.ChildRunID.String(),
		"base_sha":                 conflict.BaseSHA,
		"conflicting_base_paths":   basePaths,
		"base_attribution":         conflict.BaseAttribution,
		"compare_truncated":        conflict.CompareTruncated,
	})
	if err != nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: marshal slice_integration_conflict payload failed",
			slog.String("error", err.Error()))
		return
	}
	systemKind := audit.ActorSystem
	if _, err := o.Audit.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     parentRunID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  "slice_integration_conflict",
		ActorKind: &systemKind,
		Payload:   payload,
	}); err != nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: append slice_integration_conflict failed",
			slog.String("error", err.Error()))
	}
}

// sliceIntegrationConflictReasonPrefix is the STABLE prefix the fan-in
// conflict stamps on the parent implement stage's failure reason for human
// display. The next_actions arm keys on it to recognize the conflict
// state, but the machine resume target is sourced from the structured
// slice_integration_conflict audit payload, never parsed from this string.
const sliceIntegrationConflictReasonPrefix = "slice integration conflict"

// fanoutIfDecomposed inspects the run's approved plan for a
// decomposition.sub_plans block. When present, it mints one child
// run per sub_plan (inheriting parent's workflow + trigger +
// installation context) and parks the parent's implement stage in
// awaiting_children. Returns true when fanout happened, false when
// the plan had no decomposition, carries a non-empty split_proposal
// (#5222), or the parent already has children (caller falls through to
// dispatch).
//
// Each child carries:
//   - parent_run_id = parent.ID (CI-retry-chain semantic; preserved
//     for compatibility with existing retry walkers).
//   - decomposed_from = parent.ID (NEW; disambiguates "decomposition
//     child" from "CI-retry follow-up").
//   - issue_context derived from the parent's issue title + the
//     sub_plan's scope_hint as the body, so the child's plan stage
//     gets the narrowed context.
func (o *Orchestrator) fanoutIfDecomposed(ctx context.Context, parent *run.Run, stages []*run.Stage, parentImplement *run.Stage) (bool, error) {
	approvedPlan, planStageID, err := o.loadApprovedPlan(ctx, stages)
	if err != nil {
		return false, fmt.Errorf("load approved plan: %w", err)
	}
	if approvedPlan == nil || approvedPlan.Decomposition == nil || len(approvedPlan.Decomposition.SubPlans) == 0 {
		return false, nil
	}

	// #5222: an over-cap plan that ALSO carries a split_proposal is split, not
	// fanned out. On approval the split phases are filed as their own issues
	// (fileSplitProposalChildren), but Advance runs first, so fanning out the
	// decomposition here would mint over-cap children beside them. Key on the
	// APPROVED PLAN, not on split_children_filed, because that record does
	// not exist yet when this runs. Returning (false, nil) falls through to
	// dispatchStage, so the parent implement still dispatches at its
	// approved scope — including when split filing is refused or fails
	// (split_filing_refused): then there are no split children and no
	// fan-out.
	//
	// After #5392 this guard is a BACKSTOP: decomposition and split_proposal
	// are mutually exclusive, so it fires only for a plan artifact stored AND
	// approved, or settled on a gateless stage, before that rule. That holds
	// because handleShipPlan (server/plan.go), the sole SERVING-path writer of
	// a plan artifact, refuses the pairing before storing it (pinned by
	// TestPlanArtifactCreate_SoleWriterIsGuarded; the dev-only fixture seeder
	// devfixtures/apply.go is that test's one allow-listed exclusion), and
	// every plan-approval channel refuses a stored plan carrying both. So
	// checkPlanBudget's decomposition credit can no longer admit an
	// over-budget plan whose fan-out this guard then skips.
	if approvedPlan.SplitProposal != nil && len(approvedPlan.SplitProposal.Phases) > 0 {
		o.logger().LogAttrs(ctx, slog.LevelInfo, "fanout skipped: approved plan carries a split_proposal",
			slog.String("parent_run_id", parent.ID.String()),
			slog.Int("split_phases", len(approvedPlan.SplitProposal.Phases)),
		)
		return false, nil
	}

	// #1063: existing-children idempotency guard. A fix-up on a decomposed
	// parent's implement stage re-opens that stage to pending; without this
	// guard the re-entry through Advance would re-mint a fresh fan-out from
	// the same approved plan instead of routing the consolidated-review
	// concern back onto the shared branch. When the parent already has minted
	// children (DecomposedFrom == parent.ID), this is a fix-up re-open (or a
	// sweeper double-advance), NOT a fresh decomposition: skip the fanout and
	// return (false, nil) so Advance falls through to dispatchStage and re-
	// invokes the parent's implement stage against the existing shared branch.
	// A ListRuns error returns a wrapped err so a transient store failure does
	// not silently re-mint a second fan-out. Only the first fanout (zero
	// children) proceeds to mint.
	existing, err := o.Runs.ListRuns(ctx, run.ListRunsFilter{
		DecomposedFrom: &parent.ID,
		Limit:          1,
	})
	if err != nil {
		return false, fmt.Errorf("list existing children: %w", err)
	}
	if len(existing) > 0 {
		o.logger().LogAttrs(ctx, slog.LevelInfo, "fanout skipped: parent already has children",
			slog.String("parent_run_id", parent.ID.String()),
		)
		return false, nil
	}

	childIDs := make([]string, 0, len(approvedPlan.Decomposition.SubPlans))
	for i, sub := range approvedPlan.Decomposition.SubPlans {
		parentID := parent.ID
		// Capture the loop index into a local: each child is routed by
		// the runner onto its own sole-writer slice branch
		// fishhawk/run-<parent>/slice-<idx> (E24.1 / #1141 / ADR-041).
		// The index is the sub_plan's position in dependency order.
		idx := i
		childCtx := childIssueContextFromSubPlan(parent, sub)
		// Every parent field a fan-out child shares — repo, workflow,
		// trigger, runner_kind, working_dir, workflow_spec, and the
		// required-checks / max-retries snapshots — arrives from
		// run.ChildParamsFrom (E67.17 / #2589), so this site states only
		// what makes a decomposition child distinct.
		params := run.ChildParamsFrom(parent)
		params.DecomposedFrom = &parentID
		params.SliceIndex = &idx
		// The narrowed per-slice context OVERRIDES the inherited one: the
		// child's plan-less implement prompt needs the sub_plan's scope
		// hint as its body, not the parent issue's full text.
		params.IssueContext = childCtx
		child, err := o.Runs.CreateRun(ctx, params)
		if err != nil {
			return false, fmt.Errorf("create child run for sub_plan %q: %w", sub.Title, err)
		}
		// Each child gets a single implement stage. We skip plan +
		// review because the parent's plan is the contract (the
		// child's prompt builder walks parent_run_id to load it),
		// and review on a sub-PR is the parent's review concern.
		// Mirror the parent implement stage's executor so the child
		// dispatches to the same agent runtime.
		childImpl, err := o.Runs.CreateStage(ctx, run.CreateStageParams{
			RunID:        child.ID,
			Sequence:     0,
			Type:         run.StageTypeImplement,
			ExecutorKind: parentImplement.ExecutorKind,
			ExecutorRef:  parentImplement.ExecutorRef,
		})
		if err != nil {
			return false, fmt.Errorf("create child implement stage for sub_plan %q: %w", sub.Title, err)
		}
		childIDs = append(childIDs, child.ID.String())
		o.logger().LogAttrs(ctx, slog.LevelInfo, "orchestrator minted decomposed child run",
			slog.String("parent_run_id", parent.ID.String()),
			slog.String("child_run_id", child.ID.String()),
			slog.String("child_implement_stage_id", childImpl.ID.String()),
			slog.String("sub_plan_title", sub.Title),
			slog.Int("slice_index", idx),
		)
	}

	// Park the parent's implement stage in awaiting_children. The
	// child-completion sweeper transitions it to succeeded/failed
	// once every child has reached a terminal run state.
	if _, err := o.Runs.TransitionStage(ctx, parentImplement.ID, run.StageStateAwaitingChildren, nil); err != nil {
		return false, fmt.Errorf("transition parent implement to awaiting_children: %w", err)
	}

	// Resolve the effective concurrency cap from the run's cached workflow
	// spec (E24.6 / #1146): the per-workflow decomposition.max_parallel knob
	// wins, else the global FISHHAWKD_MAX_PARALLEL_CHILDREN default (0 =
	// unlimited). We RESOLVE and SURFACE it here (log + plan_decomposed
	// payload) so E24.3 (#1143) can consume it; this does NOT throttle
	// minting — every child above was already created.
	effectiveMaxParallel := o.resolveEffectiveMaxParallel(ctx, parent)

	// Topological dispatch order (#1258 slice B): plan.Waves derives the
	// dependency-ordered waves of sub-plan indices from the depends_on edges.
	// The indices are POSITIONAL into childIDs (childIDs[i] is the child minted
	// for sub_plan i — both are built in sub_plan order), so the MCP can map a
	// wave's indices back to child run ids. Waves() is pure and was wired into
	// the plan semantic check in slice A, so an error here is should-be-
	// impossible post-validation — fall back to a single all-indices wave
	// (back-compat: one concurrent wave) with a WARN rather than dropping the
	// payload.
	waves, werr := plan.Waves(approvedPlan.Decomposition)
	if werr != nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: plan.Waves failed post-validation; falling back to a single all-indices wave",
			slog.String("parent_run_id", parent.ID.String()),
			slog.String("error", werr.Error()),
		)
		waves = singleAllIndicesWave(len(childIDs))
	}

	o.emitPlanDecomposed(ctx, parent.ID, planStageID, childIDs, approvedPlan.Decomposition.Rationale, effectiveMaxParallel, waves)
	o.logger().LogAttrs(ctx, slog.LevelInfo, "orchestrator parent parked awaiting children",
		slog.String("parent_run_id", parent.ID.String()),
		slog.String("parent_stage_id", parentImplement.ID.String()),
		slog.Int("child_count", len(childIDs)),
		slog.Int("effective_max_parallel", effectiveMaxParallel),
	)

	// Initial concurrent dispatch (E24.3 / #1143): dispatch the freshly
	// minted children up to the resolved cap rather than leaving them
	// pending for serial operator drive. Best-effort — a dispatch error
	// does NOT unwind the fanout (the children are already minted and the
	// parent is parked; the event-driven refill and the sweeper backstop
	// will retry the undispatched ones).
	if _, err := o.DispatchDecomposedChildren(ctx, parent.ID); err != nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: initial decomposed-child dispatch failed; sweeper backstop will retry",
			slog.String("parent_run_id", parent.ID.String()),
			slog.String("error", err.Error()),
		)
	}
	return true, nil
}

// resolveEffectiveMaxParallel computes the decomposition concurrency cap
// for the parent run (E24.6 / #1146) by parsing the run's cached workflow
// spec, looking up the run's workflow, and resolving the per-workflow
// decomposition.max_parallel knob against the global
// MaxParallelChildren default (0 = unlimited). Best-effort: an absent
// spec, a parse failure, or a workflow not found in the spec degrades to
// the global default with a WARN — never blocking the fanout that has
// already minted the children.
func (o *Orchestrator) resolveEffectiveMaxParallel(ctx context.Context, parent *run.Run) int {
	if len(parent.WorkflowSpec) == 0 {
		return o.MaxParallelChildren
	}
	parsed, err := spec.ParseBytes(parent.WorkflowSpec)
	if err != nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn,
			"orchestrator: parse cached workflow spec for max_parallel failed — using global default",
			slog.String("parent_run_id", parent.ID.String()),
			slog.String("error", err.Error()))
		return o.MaxParallelChildren
	}
	wf, ok := parsed.Workflows[parent.WorkflowID]
	if !ok {
		o.logger().LogAttrs(ctx, slog.LevelWarn,
			"orchestrator: workflow not in cached spec for max_parallel — using global default",
			slog.String("parent_run_id", parent.ID.String()),
			slog.String("workflow_id", parent.WorkflowID))
		return o.MaxParallelChildren
	}
	return wf.EffectiveMaxParallel(o.MaxParallelChildren)
}

// DispatchDecomposedChildren dispatches a decomposed parent's pending
// child runs concurrently, up to the resolved concurrency cap (E24.3 /
// ADR-041 / #1143). It is the backend-agnostic orchestration seam: the
// per-backend dispatch mechanics (local host-spawn vs Actions
// workflow_dispatch) stay owned by the existing runner-kind-aware
// Advance/fireDispatch path (E24.4 / E24.5).
//
// It lists ALL children, partitions them into pending / in-flight /
// terminal, resolves the cap, and consumes budget.ParallelDecision with
// requested = the active (pending+in-flight) fan-out width. Headroom is
// Allowed - in-flight, so as in-flight children settle the next pending
// children dispatch to hold the active count at the cap. Pending
// children dispatch in ascending SliceIndex order via o.Advance (the
// same edge plan-approval dispatch uses). Returns the count dispatched.
//
// Best-effort + idempotent: in-flight children are counted from current
// run state, so re-entrant/concurrent calls (fanout + the event-driven
// refill + the sweeper backstop can overlap) bound to the cap, and
// Advance same-state transitions no-op. The cap is a soft target — a
// benign one-slot overshoot in a tight race is acceptable and never
// strands or double-runs a child. A per-child Advance error is
// WARN-logged and skipped so one undispatchable child cannot block the
// others; only a parent-load or child-listing failure is returned.
func (o *Orchestrator) DispatchDecomposedChildren(ctx context.Context, parentRunID uuid.UUID) (int, error) {
	if o.Runs == nil {
		return 0, errors.New("orchestrator: Runs is nil")
	}
	parent, err := o.Runs.GetRun(ctx, parentRunID)
	if err != nil {
		return 0, fmt.Errorf("orchestrator: get parent run: %w", err)
	}
	children, err := o.listAllDecomposedChildren(ctx, parentRunID)
	if err != nil {
		return 0, fmt.Errorf("orchestrator: list decomposed children: %w", err)
	}

	var pending, inFlight []*run.Run
	for _, c := range children {
		switch {
		case c.State == run.StatePending:
			pending = append(pending, c)
		case !c.State.IsTerminal():
			inFlight = append(inFlight, c)
		}
	}
	if len(pending) == 0 {
		return 0, nil
	}

	cap := o.resolveEffectiveMaxParallel(ctx, parent)
	decision := budget.ParallelDecision(len(pending)+len(inFlight), cap)
	headroom := decision.Allowed - len(inFlight)
	if headroom <= 0 {
		o.logger().LogAttrs(ctx, slog.LevelInfo, "orchestrator: decomposed children at concurrency cap; no dispatch headroom",
			slog.String("parent_run_id", parentRunID.String()),
			slog.Int("pending", len(pending)),
			slog.Int("in_flight", len(inFlight)),
			slog.Int("allowed", decision.Allowed),
			slog.Int("cap", cap),
		)
		return 0, nil
	}

	// Dispatch pending children in ascending slice-index order so the
	// cap admits the earliest slices first (a nil SliceIndex sorts last).
	sort.SliceStable(pending, func(i, j int) bool {
		si, sj := pending[i].SliceIndex, pending[j].SliceIndex
		switch {
		case si == nil && sj == nil:
			return pending[i].ID.String() < pending[j].ID.String()
		case si == nil:
			return false
		case sj == nil:
			return true
		default:
			return *si < *sj
		}
	})

	dispatched := 0
	for _, child := range pending {
		if dispatched >= headroom {
			break
		}
		if _, err := o.Advance(ctx, child.ID); err != nil {
			o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: dispatch decomposed child failed",
				slog.String("parent_run_id", parentRunID.String()),
				slog.String("child_run_id", child.ID.String()),
				slog.String("error", err.Error()),
			)
			continue
		}
		dispatched++
		o.recordChildDispatch(ctx, child)
	}

	o.logger().LogAttrs(ctx, slog.LevelInfo, "orchestrator dispatched decomposed children",
		slog.String("parent_run_id", parentRunID.String()),
		slog.Int("dispatched", dispatched),
		slog.Int("pending_before", len(pending)),
		slog.Int("in_flight_before", len(inFlight)),
		slog.Int("allowed", decision.Allowed),
		slog.Bool("capped", decision.Capped),
		slog.Int("cap", cap),
	)
	return dispatched, nil
}

// IntegrateCompletedWave is the BETWEEN-WAVE fan-in (#2363): it merges a
// decomposed parent's already-succeeded slice branches onto the consolidated
// branch WHILE the fan-out is still in flight, so a dependent wave's children
// can spawn against a base that carries their predecessors' commits. Before
// this existed the re-base was the client's job — the blocking run_children
// driver POSTed /integrate-wave between waves — which meant a fan-out with no
// client alive never advanced past a wave boundary.
//
// It NEVER transitions a stage and NEVER calls Advance: it is the non-settling
// per-wave fan-in, identical in posture to handleIntegrateWave. Settling a
// decomposed parent stays owned by the all-terminal paths (the sweeper's and
// maybeAdvanceDecomposedParent's).
//
// The predicate is pure and total. It attempts an integration only when ALL
// THREE hold:
//
//  1. at least one child is in run state succeeded (there is something to
//     merge);
//  2. at least one NON-TERMINAL child's slice declares a non-empty depends_on
//     whose EVERY dependency slice has a minted sibling in state succeeded (a
//     dependent wave is actually unblocked and waiting); and
//  3. that dependent child's dependencies are NOT ALREADY COVERED by the
//     parent's newest slices_integrated entry — the STEADY-STATE SHORT-CIRCUIT.
//
// Without (3) the predicate would stay true for the whole time a dependent
// child runs and the sweeper would re-merge on EVERY tick for the rest of the
// fan-out. Idempotency makes that safe but the remote git load is real and
// unnecessary. (3) is evaluated with the SAME wavecoverage.Covered function the
// host-dispatch marker admits on — not a second reconstruction — against the
// child_run_ids of the newest slices_integrated entry.
//
// Degrades (false, nil, nil) with a WARN and NEVER an error on ABSENT input: a
// nil plan or a nil Decomposition. Malformed CHILD metadata — ANY child with a
// nil SliceIndex, or a SliceIndex out of range for sub_plans — is now a
// WHOLE-CALL fail-closed degrade (#2695 item 3), NOT a per-child skip: the slice
// map is provably incomplete, so the call integrates nothing this tick rather
// than let a valid sibling drive a merge against a map missing a child. It stays
// a no-op (never an error), so the sweeper keeps the parent parked and the next
// tick re-enters once the metadata is fixed. A plan-LOAD error or a child-listing
// error propagates as err (retryable). An AUDIT-READ failure degrades to
// NOT-covered, i.e. it integrates: the merge is idempotent, so a spurious extra
// pass costs one round trip whereas a spuriously skipped integration would
// strand the next wave behind the host-dispatch 409 until the following tick.
//
// Returns (true, nil, nil) on a clean integration, (false, conflict, nil) when
// a slice failed to merge, and (false, nil, nil) when no integration was
// attempted.
func (o *Orchestrator) IntegrateCompletedWave(ctx context.Context, parentRunID uuid.UUID) (bool, *SliceConflict, error) {
	if o.Runs == nil {
		return false, nil, errors.New("orchestrator: Runs is nil")
	}
	stages, err := o.Runs.ListStagesForRun(ctx, parentRunID)
	if err != nil {
		return false, nil, fmt.Errorf("orchestrator: list parent stages for wave integration: %w", err)
	}
	p, _, err := o.loadApprovedPlan(ctx, stages)
	if err != nil {
		return false, nil, fmt.Errorf("orchestrator: load approved plan for wave integration: %w", err)
	}
	if p == nil || p.Decomposition == nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: no decomposition plan; skipping between-wave integration",
			slog.String("parent_run_id", parentRunID.String()))
		return false, nil, nil
	}
	children, err := o.listAllDecomposedChildren(ctx, parentRunID)
	if err != nil {
		return false, nil, fmt.Errorf("orchestrator: list decomposed children for wave integration: %w", err)
	}

	// slice index → child run id, plus the set of slices whose child has
	// succeeded. Malformed child metadata — a nil slice index, or one out of
	// range for sub_plans — FAILS THE WHOLE CALL CLOSED (#2695 item 3), it is NOT
	// a per-child skip. The classification is hoisted into this FIRST pass, which
	// walks EVERY child (terminal or not), so the check is TOTAL rather than
	// reachable only for a non-terminal dependent below. Skipping a malformed
	// child while a VALID sibling still drove an integration would merge against a
	// slice map provably missing a child; the safe direction is to integrate
	// NOTHING this call. The per-child WARN keeps its original message/keys as the
	// diagnostic pointer; a summarising WARN records the fail-closed decision. The
	// degrade stays a no-op (never an error): the sweeper reads a no-op as
	// non-failing, so the parent stays parked and the next tick re-enters once the
	// metadata is fixed.
	sliceRunID := make(map[int]string, len(children))
	succeededSlice := make(map[int]bool, len(children))
	anySucceeded := false
	malformed := false
	for _, c := range children {
		if c.SliceIndex == nil {
			o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: decomposed child missing slice_index; excluded from wave-integration predicate",
				slog.String("parent_run_id", parentRunID.String()),
				slog.String("child_run_id", c.ID.String()))
			malformed = true
			continue
		}
		idx := *c.SliceIndex
		if idx < 0 || idx >= len(p.Decomposition.SubPlans) {
			o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: decomposed child slice_index out of range for sub_plans; excluded from wave-integration predicate",
				slog.String("parent_run_id", parentRunID.String()),
				slog.String("child_run_id", c.ID.String()),
				slog.Int("slice_index", idx),
				slog.Int("sub_plans", len(p.Decomposition.SubPlans)))
			malformed = true
			continue
		}
		sliceRunID[idx] = c.ID.String()
		if c.State == run.StateSucceeded {
			succeededSlice[idx] = true
			anySucceeded = true
		}
	}
	if malformed {
		// One or more children carry malformed metadata: the slice map is provably
		// incomplete, so wavecoverage.Covered cannot be trusted. Fail the whole
		// call closed rather than let a valid sibling drive a merge.
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: malformed decomposed child metadata; failing between-wave integration closed for the whole call (no merge this tick)",
			slog.String("parent_run_id", parentRunID.String()))
		return false, nil, nil
	}
	if !anySucceeded {
		return false, nil, nil
	}

	integratedIDs := o.integratedChildRunIDs(ctx, parentRunID)
	needsIntegration := false
	for _, c := range children {
		if c.State.IsTerminal() {
			continue
		}
		// SliceIndex is non-nil and in range here: the first pass returned closed
		// on any malformed child, so every child reaching this loop is well-formed.
		idx := *c.SliceIndex
		deps := p.Decomposition.SubPlans[idx].DependsOn
		if len(deps) == 0 {
			continue
		}
		unblocked := true
		for _, dep := range deps {
			if !succeededSlice[dep] {
				unblocked = false
				break
			}
		}
		if !unblocked {
			continue
		}
		if covered, _ := wavecoverage.Covered(deps, sliceRunID, integratedIDs); covered {
			// Steady state: this dependent's predecessors are already on the
			// consolidated branch. Re-merging every tick would buy nothing.
			continue
		}
		needsIntegration = true
		break
	}
	if !needsIntegration {
		return false, nil, nil
	}

	conflict, err := o.IntegrateSlices(ctx, parentRunID)
	if err != nil {
		return false, nil, err
	}
	if conflict != nil {
		return false, conflict, nil
	}
	o.logger().LogAttrs(ctx, slog.LevelInfo, "orchestrator integrated a completed wave mid-fan-out",
		slog.String("parent_run_id", parentRunID.String()))
	return true, nil, nil
}

// integratedChildRunIDs reads child_run_ids back from the parent's NEWEST
// slices_integrated audit entry — the complete set of child runs merged onto
// the consolidated branch at that moment, because integrateSlices always merges
// EVERY succeeded slice ascending on each pass. It is the same reader
// server.consolidatedBranchFromAudit uses over the same entry, differing only
// in which field it decodes.
//
// Returns nil on every absent/unreadable/undecodable path (nil Audit, list
// error, no entry, malformed payload). nil means "nothing is covered", which
// makes the caller INTEGRATE — deliberately the safe direction, see
// IntegrateCompletedWave's audit-read note.
func (o *Orchestrator) integratedChildRunIDs(ctx context.Context, parentRunID uuid.UUID) []string {
	if o.Audit == nil {
		return nil
	}
	entries, err := o.Audit.ListForRunByCategory(ctx, parentRunID, "slices_integrated")
	if err != nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: read slices_integrated for wave coverage failed; treating the wave as un-integrated",
			slog.String("parent_run_id", parentRunID.String()),
			slog.String("error", err.Error()))
		return nil
	}
	if len(entries) == 0 {
		return nil
	}
	var payload struct {
		ChildRunIDs []string `json:"child_run_ids"`
	}
	if err := json.Unmarshal(entries[len(entries)-1].Payload, &payload); err != nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: decode slices_integrated payload for wave coverage failed; treating the wave as un-integrated",
			slog.String("parent_run_id", parentRunID.String()),
			slog.String("error", err.Error()))
		return nil
	}
	return payload.ChildRunIDs
}

// recordChildDispatch emits the RuleChildrenDispatch run_auto_advanced
// entry for one dispatched child (E24.3 / #1143), anchored to the
// child's implement stage. Best-effort + idempotent: a nil Drive engine
// no-ops, Engine.Recorded dedups a re-dispatch, and the entry's
// Parked/NextAction shape comes from drive.EvaluateChildrenDispatch
// (local parks for a host-side dispatch; github_actions advances).
func (o *Orchestrator) recordChildDispatch(ctx context.Context, child *run.Run) {
	if o.Drive == nil {
		return
	}
	var implStageID *uuid.UUID
	if stages, err := o.Runs.ListStagesForRun(ctx, child.ID); err == nil {
		for _, s := range stages {
			if s.Type == run.StageTypeImplement {
				id := s.ID
				implStageID = &id
				break
			}
		}
	}
	if o.Drive.Recorded(ctx, child.ID, implStageID, drive.RuleChildrenDispatch) {
		return
	}
	out := drive.EvaluateChildrenDispatch(child.RunnerKind)
	adv := drive.Advance{
		Rule: drive.RuleChildrenDispatch,
		From: "implement:awaiting_children_child",
	}
	if out.Advance {
		adv.To = "implement:dispatched"
		adv.Event = "decomposed parent dispatched child run via the runner-kind-aware Advance edge"
	} else {
		adv.To = "implement:ready"
		adv.Event = "decomposed parent: runner_kind local parks the child for a host-side dispatch"
		adv.Parked = true
		adv.NextAction = out.NextAction
	}
	o.Drive.Record(ctx, child.ID, implStageID, adv)
}

// loadApprovedPlan returns the parsed standard_v1 plan from the
// run's most recent plan-stage artifact, plus the plan stage's ID
// (used as the audit anchor when fanout fires). (nil, _, nil) means
// no plan artifact is available — caller falls through to dispatch.
func (o *Orchestrator) loadApprovedPlan(ctx context.Context, stages []*run.Stage) (*plan.Plan, uuid.UUID, error) {
	var planStageID uuid.UUID
	for _, s := range stages {
		if s.Type == run.StageTypePlan {
			planStageID = s.ID
			break
		}
	}
	if planStageID == uuid.Nil {
		return nil, uuid.Nil, nil
	}

	arts, err := o.Artifacts.ListForStage(ctx, planStageID)
	if err != nil {
		return nil, planStageID, fmt.Errorf("list plan artifacts: %w", err)
	}
	var picked *artifact.Artifact
	for _, a := range arts {
		if a.Kind != artifact.KindPlan {
			continue
		}
		if a.SchemaVersion == nil || *a.SchemaVersion != "standard_v1" {
			continue
		}
		if picked == nil || a.CreatedAt.After(picked.CreatedAt) {
			picked = a
		}
	}
	if picked == nil {
		return nil, planStageID, nil
	}
	var p plan.Plan
	if err := json.Unmarshal(picked.Content, &p); err != nil {
		return nil, planStageID, fmt.Errorf("decode plan artifact %s: %w", picked.ID, err)
	}
	return &p, planStageID, nil
}

// acceptancePlanChainDepth caps the ParentRunID walk in
// loadApprovedPlanWalkingParents. It echoes server.retryPlanChainDepth (8): an
// auto-retry / recovery chain is at most a handful of links, so 8 is generous
// and bounds a corrupt parent_run_id cycle without imposing on legitimate
// workflows.
const acceptancePlanChainDepth = 8

// loadApprovedPlanWalkingParents resolves the approved standard_v1 plan for a
// run, falling back to its ParentRunID ancestry when the run's OWN stages carry
// no plan stage. It first tries loadApprovedPlan against the given stages; on a
// nil plan with no error it walks r.ParentRunID upward — fetching each parent's
// stages via o.Runs.ListStagesForRun and re-running loadApprovedPlan — until a
// plan resolves, ParentRunID is nil, or acceptancePlanChainDepth is hit.
//
// It mirrors server.loadApprovedPlanForRun (prompt.go) so a plan-stageless
// recovery child (e.g. a #279 CI-retry or a #2013 recovery run) sees its
// ancestor's approved plan for acceptance admission. Without the walk
// loadApprovedPlan yields nil for such a child, liveValidationRequired stays
// false, and the admission never reports needs_target — a dispatch verb then
// spawns a runner straight into category-C acceptance_target_unreachable
// (#2028).
//
// Returns (nil, uuid.Nil, nil) when no ancestor carries a plan; propagates repo
// IO errors. The returned plan stage ID is discarded by the acceptance caller.
func (o *Orchestrator) loadApprovedPlanWalkingParents(ctx context.Context, r *run.Run, stages []*run.Stage) (*plan.Plan, uuid.UUID, error) {
	p, planStageID, err := o.loadApprovedPlan(ctx, stages)
	if err != nil {
		return nil, uuid.Nil, err
	}
	if p != nil {
		return p, planStageID, nil
	}
	if r == nil || r.ParentRunID == nil {
		return nil, uuid.Nil, nil
	}
	current := *r.ParentRunID
	for depth := 0; depth < acceptancePlanChainDepth; depth++ {
		parentStages, err := o.Runs.ListStagesForRun(ctx, current)
		if err != nil {
			return nil, uuid.Nil, fmt.Errorf("orchestrator: list stages for acceptance plan parent-walk: %w", err)
		}
		p, planStageID, err := o.loadApprovedPlan(ctx, parentStages)
		if err != nil {
			return nil, uuid.Nil, err
		}
		if p != nil {
			return p, planStageID, nil
		}
		parent, err := o.Runs.GetRun(ctx, current)
		if err != nil {
			return nil, uuid.Nil, fmt.Errorf("orchestrator: get run for acceptance plan parent-walk: %w", err)
		}
		if parent.ParentRunID == nil {
			return nil, uuid.Nil, nil
		}
		current = *parent.ParentRunID
	}
	o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: acceptance plan parent-walk hit depth cap",
		slog.String("run_id", r.ID.String()),
		slog.Int("max_depth", acceptancePlanChainDepth))
	return nil, uuid.Nil, nil
}

// childIssueContextFromSubPlan derives a child run's issue context
// from the parent run + sub_plan. The parent's title is reused (so
// the child's plan stage knows what feature it belongs to); the body
// is replaced with the sub_plan's title + scope_hint so the agent's
// narrowed context surfaces in the planning prompt.
func childIssueContextFromSubPlan(parent *run.Run, sub plan.SubPlanSummary) *run.IssueContext {
	if parent.IssueContext == nil {
		return &run.IssueContext{
			Title: sub.Title,
			Body:  sub.ScopeHint,
		}
	}
	out := *parent.IssueContext
	out.Body = fmt.Sprintf("## %s\n\n%s\n\n---\n*Decomposed sub-plan of [%s](%s).*",
		sub.Title, sub.ScopeHint, parent.IssueContext.Title, parent.IssueContext.URL)
	return &out
}

// singleAllIndicesWave returns a single wave [[0,1,...,n-1]] — the back-compat
// collapse a no-depends_on decomposition layers to, and the should-be-
// impossible plan.Waves error fallback. Returns nil for n<=0 so the
// plan_decomposed payload carries no waves rather than an empty wave.
func singleAllIndicesWave(n int) [][]int {
	if n <= 0 {
		return nil
	}
	wave := make([]int, n)
	for i := range wave {
		wave[i] = i
	}
	return [][]int{wave}
}

// emitPlanDecomposed writes a plan_decomposed audit entry naming the
// child run IDs, the rationale string, and the resolved
// effective_max_parallel concurrency cap (E24.6 / #1146 — 0 = unlimited).
// Best-effort: a failure here logs and returns; the fanout has already
// taken effect at the data layer.
func (o *Orchestrator) emitPlanDecomposed(ctx context.Context, parentRunID, parentStageID uuid.UUID, childIDs []string, rationale string, effectiveMaxParallel int, waves [][]int) {
	if o.Audit == nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: Audit not configured; skipping plan_decomposed entry",
			slog.String("parent_run_id", parentRunID.String()))
		return
	}
	payload, err := json.Marshal(map[string]any{
		"child_run_ids":          childIDs,
		"rationale":              rationale,
		"parent_stage_id":        parentStageID.String(),
		"effective_max_parallel": effectiveMaxParallel,
		// waves carries the topological dispatch order as ordered waves of
		// slice indices into child_run_ids (#1258 slice B). The MCP wave loop
		// maps each wave's indices back to child run ids and integrates between
		// waves. A nil/absent waves decodes back-compat as a single all-indices
		// wave on the consumer side.
		"waves": waves,
	})
	if err != nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: marshal plan_decomposed payload failed",
			slog.String("error", err.Error()))
		return
	}
	systemKind := audit.ActorSystem
	if _, err := o.Audit.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     parentRunID,
		StageID:   &parentStageID,
		Timestamp: time.Now().UTC(),
		Category:  "plan_decomposed",
		ActorKind: &systemKind,
		Payload:   payload,
	}); err != nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: append plan_decomposed failed",
			slog.String("error", err.Error()))
	}
}

// classifyInfraFailurePark reads the failed stage's park history from the
// run's audit log and classifies it (#4356, #4426). The audit read happens
// only for a category-C acceptance or implement failure, the shapes the
// predicate can park, so every other failure keeps its zero-I/O path. With no
// Audit wired the park cannot be bounded, so the failure takes today's
// completeRun path. A failed audit read on an IMPLEMENT failure counts as a
// re-opened pass (run.InfraParkHistoryOnReadError, #4426 approval condition
// C1), so the run fails as it did before #4426 — a failed read never parks,
// not even an operator-reaped live merge-candidate verify pass (#4816), whose
// override is derived only from a successful read. On an ACCEPTANCE failure
// it surfaces as an error with NO transition: the run stays as it is and the
// next Advance re-decides. The empty-history pre-check admits every
// category-C implement failure, so the #4816 arm needs no change here.
func (o *Orchestrator) classifyInfraFailurePark(ctx context.Context, r *run.Run, stages []*run.Stage, failed *run.Stage) (run.InfraParkDecision, run.InfraParkHistory, error) {
	if run.ClassifyInfraFailurePark(stages, failed, run.InfraParkHistory{}) == run.InfraParkNotApplicable {
		return run.InfraParkNotApplicable, run.InfraParkHistory{}, nil
	}
	if o.Audit == nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: Audit not configured; category-C acceptance / implement failure not parked",
			slog.String("run_id", r.ID.String()),
			slog.String("stage_id", failed.ID.String()),
			slog.String("stage_type", string(failed.Type)))
		return run.InfraParkNotApplicable, run.InfraParkHistory{}, nil
	}
	entries, err := o.Audit.ListForRun(ctx, r.ID)
	if err != nil {
		if history, ok := run.InfraParkHistoryOnReadError(stages, failed); ok {
			o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: infra-park history read failed; category-C implement failure treated as a re-opened pass and not parked",
				slog.String("run_id", r.ID.String()),
				slog.String("stage_id", failed.ID.String()),
				slog.String("error", err.Error()))
			return run.ClassifyInfraFailurePark(stages, failed, history), history, nil
		}
		return run.InfraParkNotApplicable, run.InfraParkHistory{}, fmt.Errorf("orchestrator: read infra-park history: %w", err)
	}
	history := run.ReadInfraParkHistory(entries, failed)
	return run.ClassifyInfraFailurePark(stages, failed, history), history, nil
}

// completeRunInfraParkExhausted fails the run for a category-C acceptance or
// implement failure past run.InfraFailureParkRetryBudget and, only once completeRun
// actually terminalized the run, records why.
func (o *Orchestrator) completeRunInfraParkExhausted(ctx context.Context, r *run.Run, stages []*run.Stage, failed *run.Stage, history run.InfraParkHistory) (Outcome, error) {
	outcome, err := o.completeRun(ctx, r, stages)
	if err == nil && outcome == OutcomeRunCompleted {
		o.emitInfraParkBudgetExhausted(ctx, r, failed, history)
	}
	return outcome, err
}

// emitInfraParked writes the stage-scoped stage_infra_parked row for one
// parked failure episode (#4356) — the record the park budget counts.
// Best-effort, mirroring emitAcceptanceDispatched: a lost row under-counts
// the budget by one episode and never unwinds the park. A park of an
// operator-reaped live merge-candidate verify-only pass (#4816) adds
// reopened_pass = run.InfraParkReopenedPassMergeCandidateVerify; every other
// park row's key set is unchanged and carries no reopened_pass key.
func (o *Orchestrator) emitInfraParked(ctx context.Context, r *run.Run, failed *run.Stage, history run.InfraParkHistory) {
	failedAt, retryOrdinal := run.InfraParkEpisode(failed)
	fields := map[string]any{
		"run_id":           r.ID.String(),
		"stage_id":         failed.ID.String(),
		"stage_type":       string(failed.Type),
		"failure_category": string(run.FailureC),
		"failure_reason":   derefString(failed.FailureReason),
		"failed_at":        failedAt,
		"retry_ordinal":    retryOrdinal,
		"park_ordinal":     history.PriorParks + 1,
		"retry_budget":     run.InfraFailureParkRetryBudget,
		"run_state":        string(run.StateRunning),
	}
	if history.ReapedLiveMergeCandidatePass {
		fields["reopened_pass"] = run.InfraParkReopenedPassMergeCandidateVerify
	}
	o.emitInfraParkRow(ctx, r, failed, run.CategoryStageInfraParked, fields)
}

// emitInfraParkBudgetExhausted writes the stage-scoped
// stage_infra_park_budget_exhausted row stating that the spent park budget is
// why the run failed (#4356). Best-effort; never unwinds the transition.
func (o *Orchestrator) emitInfraParkBudgetExhausted(ctx context.Context, r *run.Run, failed *run.Stage, history run.InfraParkHistory) {
	o.emitInfraParkRow(ctx, r, failed, run.CategoryStageInfraParkBudgetExhausted, map[string]any{
		"run_id":           r.ID.String(),
		"stage_id":         failed.ID.String(),
		"stage_type":       string(failed.Type),
		"failure_category": string(run.FailureC),
		"failure_reason":   derefString(failed.FailureReason),
		"prior_parks":      history.PriorParks,
		"retry_budget":     run.InfraFailureParkRetryBudget,
		"run_state":        string(run.StateFailed),
	})
}

// derefString returns *p, or "" for nil.
func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func (o *Orchestrator) emitInfraParkRow(ctx context.Context, r *run.Run, failed *run.Stage, category string, fields map[string]any) {
	if o.Audit == nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: Audit not configured; skipping "+category+" entry",
			slog.String("run_id", r.ID.String()))
		return
	}
	payload, err := json.Marshal(fields)
	if err != nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: marshal "+category+" payload failed",
			slog.String("error", err.Error()))
		return
	}
	systemKind := audit.ActorSystem
	stageID := failed.ID
	if _, err := o.Audit.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     r.ID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  category,
		ActorKind: &systemKind,
		Payload:   payload,
	}); err != nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: append "+category+" failed",
			slog.String("run_id", r.ID.String()),
			slog.String("error", err.Error()))
	}
}

// completeRun transitions the run to a terminal state when every
// stage has terminated. Same-state re-application is fine —
// state-machine treats it as idempotent.
func (o *Orchestrator) completeRun(ctx context.Context, r *run.Run, stages []*run.Stage) (Outcome, error) {
	target := run.StateSucceeded
	for _, s := range stages {
		if s.State == run.StageStateFailed {
			target = run.StateFailed
			break
		}
		if s.State == run.StageStateCancelled {
			target = run.StateCancelled
		}
	}
	// #968 belt-and-suspenders: refuse to stamp a run succeeded while ANY
	// stage is non-terminal (awaiting_approval, awaiting_children,
	// dispatched, running) — the single chokepoint covering every caller.
	// Applies ONLY to the succeeded target: a failed/cancelled run
	// legitimately completes with downstream stages still pending.
	if target == run.StateSucceeded {
		for _, s := range stages {
			if !s.State.IsTerminal() {
				o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator refused run completion: stage non-terminal",
					slog.String("run_id", r.ID.String()),
					slog.String("stage_id", s.ID.String()),
					slog.String("stage_state", string(s.State)),
				)
				return OutcomeNoOp, nil
			}
		}
	}
	if _, err := o.Runs.TransitionRun(ctx, r.ID, target); err != nil {
		return OutcomeNoOp, fmt.Errorf("orchestrator: transition run to %s: %w", target, err)
	}
	o.logger().LogAttrs(ctx, slog.LevelInfo, "orchestrator run completed",
		slog.String("run_id", r.ID.String()),
		slog.String("state", string(target)),
	)
	if target == run.StateCancelled && o.RunCancelled != nil {
		o.RunCancelled.OnRunCancelled(ctx, r.ID, "stage_cancelled")
	}
	if r.DecomposedFrom != nil {
		o.maybeAdvanceDecomposedParent(ctx, *r.DecomposedFrom)
	}
	return OutcomeRunCompleted, nil
}

// maybeAdvanceDecomposedParent is called after a child run reaches a
// terminal state. When all siblings are also terminal, it transitions
// the parent's awaiting_children stage (to succeeded or failed-C) and
// calls Advance so the next parent stage — typically the review gate —
// is dispatched inline rather than waiting for the periodic sweeper.
// Best-effort: failures are logged at WARN and never surface to callers.
func (o *Orchestrator) maybeAdvanceDecomposedParent(ctx context.Context, parentRunID uuid.UUID) {
	children, err := o.Runs.ListRuns(ctx, run.ListRunsFilter{
		DecomposedFrom: &parentRunID,
		Limit:          100,
	})
	if err != nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: list decomposed children failed",
			slog.String("parent_run_id", parentRunID.String()),
			slog.String("error", err.Error()),
		)
		return
	}
	if len(children) == 0 {
		return
	}
	var failedChildren []*run.Run
	for _, c := range children {
		if !c.State.IsTerminal() {
			// #2548 SIBLING-SETTLE parent signal. A child parked in
			// awaiting_scope_decision for a build-required shortfall is SETTLED
			// but NOT terminal, so it lands here and the parent stays in
			// awaiting_children — correctly (resolving the parent to failed-C
			// while a live child holds an undecided park would terminate the run
			// out from under the decision the park exists to offer, the #698/#1081
			// recoverable-park shape) but, before this, SILENTLY. Surface every
			// such child on the parent's chain, de-duplicated per child stage.
			// This runs BEFORE the dispatch top-up and the return, both of which
			// are otherwise unchanged.
			//
			// #4426: a child whose implement stage failed category C on its
			// first execution is PARKED too (run.ClassifyInfraFailurePark) — it
			// stays running with a failed, retry-eligible implement stage — so
			// it is a third non-terminal-but-settled shape beside
			// awaiting_scope_decision. It also lands here: the parent keeps
			// waiting in awaiting_children, and settles on the event-driven
			// re-entry once the retried child succeeds (or fails terminally).
			o.surfaceParkedChildren(ctx, parentRunID, children)
			// Event-driven refill (E24.3 / #1143): not all children are
			// terminal yet, so the parent stays parked — but a child just
			// settled, which may have freed a concurrency slot. Top up the
			// dispatch to the cap before returning so the next pending
			// children start as in-flight ones finish. Best-effort
			// WARN-on-error; the sweeper backstop covers a miss.
			if _, derr := o.DispatchDecomposedChildren(ctx, parentRunID); derr != nil {
				o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: event-driven decomposed-child refill failed",
					slog.String("parent_run_id", parentRunID.String()),
					slog.String("error", derr.Error()),
				)
			}
			return
		}
		if c.State == run.StateFailed {
			failedChildren = append(failedChildren, c)
		}
	}

	// #4610: serialize the settle with the sweeper and the /consolidate
	// handler. The ListStagesForRun below is the IN-LOCK re-read, so a parent
	// another settler already resolved has no awaiting_children stage and this
	// call returns writing nothing. The lock is released (guarded, so every
	// early return unlocks) after the settle transition + audit and BEFORE
	// Advance — it is never held across Advance.
	unlock := o.LockFanInSettle(parentRunID)
	locked := true
	defer func() {
		if locked {
			unlock()
		}
	}()

	stages, err := o.Runs.ListStagesForRun(ctx, parentRunID)
	if err != nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: list parent stages for children_settled failed",
			slog.String("parent_run_id", parentRunID.String()),
			slog.String("error", err.Error()),
		)
		return
	}

	var awaitingStage *run.Stage
	for _, s := range stages {
		if s.State == run.StageStateAwaitingChildren {
			awaitingStage = s
			break
		}
	}
	if awaitingStage == nil {
		return
	}

	// #698 / #1081: when children failed but EVERY failed child's
	// implement failure is recoverable in decomposition (A/C/D-timeout,
	// or category B via the in-place recover path), park the parent in
	// awaiting_children rather than resolving it to failed-C. This
	// closes the race where a near-instant event-driven resolution
	// would terminate the parent before an operator can re-drive the
	// recoverable child. The parent stays parked until a re-drive
	// re-runs the child and this path fires again on its next
	// terminal transition. Only a non-recoverable failed child
	// (D-rejection or an unclassifiable failure) resolves the parent to
	// failed-C; a genuine category-B child is now recoverable in place.
	if len(failedChildren) > 0 && o.failedChildrenAllRecoverable(ctx, failedChildren) {
		o.emitParentAwaitingRedrive(ctx, parentRunID, awaitingStage.ID, failedChildren)
		o.logger().LogAttrs(ctx, slog.LevelInfo, "orchestrator parked parent awaiting re-drive",
			slog.String("parent_run_id", parentRunID.String()),
			slog.String("parent_stage_id", awaitingStage.ID.String()),
			slog.Int("failed_child_count", len(failedChildren)),
		)
		return
	}

	anyFailed := len(failedChildren) > 0
	target := run.StageStateSucceeded
	var completion *run.StageCompletion
	if anyFailed {
		target = run.StageStateFailed
		cat := run.FailureC
		reason := "one or more decomposed child runs failed"
		completion = &run.StageCompletion{
			FailureCategory: &cat,
			FailureReason:   &reason,
		}
	}

	// Fan-in (ADR-041 / #1142): on the happy path (all children succeeded),
	// integrate each succeeded slice branch onto the consolidated branch
	// BEFORE stamping the awaiting_children stage succeeded, so a merge
	// conflict can fail the parent implement stage recoverable (category-B)
	// — the issue's requirement. A non-conflict error leaves the stage
	// parked (next tick/retry re-enters; merges are idempotent). On success
	// we fall through to the existing succeeded transition + Advance, which
	// opens the consolidated PR from the now-integrated branch. A
	// *SliceHeadMissingError (#4079) parks the same way as any other error —
	// no change is needed here; the sweeper owns its dedup'd audit row.
	if !anyFailed {
		conflict, err := o.IntegrateSlices(ctx, parentRunID)
		switch {
		case err != nil:
			o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: slice integration error; leaving parent parked",
				slog.String("parent_run_id", parentRunID.String()),
				slog.String("error", err.Error()),
			)
			return
		case conflict != nil:
			cat := run.FailureB
			reason := conflict.Detail
			if _, terr := run.SettleAwaitingChildrenStage(ctx, o.Runs, awaitingStage.ID, run.StageStateFailed, &run.StageCompletion{
				FailureCategory: &cat,
				FailureReason:   &reason,
			}); terr != nil {
				if o.logSettleRaceLost(ctx, parentRunID, awaitingStage.ID, terr) {
					return
				}
				o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: transition awaiting_children to failed-B on slice conflict failed",
					slog.String("parent_run_id", parentRunID.String()),
					slog.String("stage_id", awaitingStage.ID.String()),
					slog.String("error", terr.Error()),
				)
				return
			}
			o.emitSliceIntegrationConflict(ctx, parentRunID, awaitingStage.ID, conflict)
			return
		}
	}

	if _, err := run.SettleAwaitingChildrenStage(ctx, o.Runs, awaitingStage.ID, target, completion); err != nil {
		if o.logSettleRaceLost(ctx, parentRunID, awaitingStage.ID, err) {
			return
		}
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: transition awaiting_children stage failed",
			slog.String("parent_run_id", parentRunID.String()),
			slog.String("stage_id", awaitingStage.ID.String()),
			slog.String("error", err.Error()),
		)
		return
	}

	o.emitChildrenSettled(ctx, parentRunID, awaitingStage.ID, anyFailed)

	// Release the settle lock BEFORE Advance (#4610 lock order): Advance takes
	// the consolidated-PR-open locks, which must never nest inside it. Only
	// the winning settler reaches here.
	locked = false
	unlock()

	if _, err := o.Advance(ctx, parentRunID); err != nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: advance parent after children settled failed",
			slog.String("parent_run_id", parentRunID.String()),
			slog.String("error", err.Error()),
		)
	}
}

// logSettleRaceLost reports whether err is the awaiting_children CAS refusal
// (run.StageStateChangedError) a fan-in settler gets when a concurrent settler
// already moved the parent stage (#4610). On true it logs at INFO; the caller
// returns WITHOUT its audit row and WITHOUT Advance — the winner owns both.
func (o *Orchestrator) logSettleRaceLost(ctx context.Context, parentRunID, stageID uuid.UUID, err error) bool {
	var changed run.StageStateChangedError
	if !errors.As(err, &changed) {
		return false
	}
	o.logger().LogAttrs(ctx, slog.LevelInfo, "orchestrator: parent already settled by a concurrent settler",
		slog.String("parent_run_id", parentRunID.String()),
		slog.String("stage_id", stageID.String()),
		slog.String("actual_state", string(changed.Actual)),
	)
	return true
}

// categoryParentAwaitingChildScopeDecision is the parent-side signal for a
// child parked awaiting a scope-completeness decision (#2548). WIRE VALUE:
// byte-identical to server.CategoryParentAwaitingChildScopeDecision, which
// emits the same category at PARK time. The two emitters are deliberately
// duplicated rather than shared — package server already imports this package's
// siblings, and the audit-category registry (backend/internal/audit) hardcodes
// its strings for the same import-cycle reason. The no-duplicate property across
// both emitters is enforced by migration 0067's partial unique index on
// (run_id, child_stage_id), recognized via
// audit.IsParentAwaitingChildScopeDecisionDuplicate.
const categoryParentAwaitingChildScopeDecision = "parent_awaiting_child_scope_decision"

// shortfallClassBuildRequired mirrors server.ShortfallClassBuildRequired — see
// the note above.
const shortfallClassBuildRequired = "build_required"

// surfaceParkedChildren emits one parent_awaiting_child_scope_decision entry per
// non-terminal child whose implement stage is parked in awaiting_scope_decision
// for a build-required shortfall.
//
// The no-duplicate property — at most one entry per (parent run, child stage) —
// is enforced at the store layer by migration 0067's partial unique index,
// across BOTH this emitter and the park-time one in
// server/build_required_park.go. The pre-read of ListForRunByCategory below is
// now a best-effort FAST PATH that avoids a doomed insert in the common case, no
// longer the correctness mechanism: on a genuine race the loser's insert hits
// the index and is treated as the benign already-recorded outcome.
//
// It is the sibling-settle half of the dual emission (#2548); the park-time half
// lives in server/build_required_park.go and is what covers the case where the
// parked child is the LAST non-terminal sibling, since this function is only ever
// reached from maybeAdvanceDecomposedParent, i.e. from completeRun on some
// child's TERMINAL transition.
//
// The payload is the FULL attribution — shortfall_class, build_required_paths
// and owning_slices, read from the child stage's persisted
// ScopeCompletenessPark — not merely "a child is parked". Best-effort
// throughout: every read/append failure WARN-logs and skips, never unwinding the
// dispatch top-up or the parent's parked state.
func (o *Orchestrator) surfaceParkedChildren(ctx context.Context, parentRunID uuid.UUID, children []*run.Run) {
	if o.Audit == nil {
		return
	}
	// Collect the parked children first so the (single) de-dup read of the
	// parent's existing entries is paid only when there is something to emit.
	type parked struct {
		child *run.Run
		stage *run.Stage
	}
	var pending []parked
	for _, c := range children {
		if c.State.IsTerminal() {
			continue
		}
		stages, err := o.Runs.ListStagesForRun(ctx, c.ID)
		if err != nil {
			o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: list child stages for parked-child signal failed",
				slog.String("child_run_id", c.ID.String()),
				slog.String("error", err.Error()),
			)
			continue
		}
		for _, st := range stages {
			if st.Type != run.StageTypeImplement || st.State != run.StageStateAwaitingScopeDecision {
				continue
			}
			if st.ScopeCompletenessPark == nil || len(st.ScopeCompletenessPark.BuildRequiredPaths) == 0 {
				continue
			}
			pending = append(pending, parked{child: c, stage: st})
		}
	}
	if len(pending) == 0 {
		return
	}

	// De-dup: walk the parent's existing entries of this category and skip any
	// child stage already recorded. A read failure fails CLOSED on emission
	// (skip rather than risk a duplicate) — the park-time emission already put
	// this signal on the chain, so a skipped repeat costs the operator nothing.
	existing, err := o.Audit.ListForRunByCategory(ctx, parentRunID, categoryParentAwaitingChildScopeDecision)
	if err != nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: list parent_awaiting_child_scope_decision entries failed; skipping parked-child signal",
			slog.String("parent_run_id", parentRunID.String()),
			slog.String("error", err.Error()),
		)
		return
	}
	recorded := make(map[string]struct{}, len(existing))
	for _, e := range existing {
		var p struct {
			ChildStageID string `json:"child_stage_id"`
		}
		if err := json.Unmarshal(e.Payload, &p); err != nil || p.ChildStageID == "" {
			continue
		}
		recorded[p.ChildStageID] = struct{}{}
	}

	var parentStageID *uuid.UUID
	if stages, err := o.Runs.ListStagesForRun(ctx, parentRunID); err == nil {
		for _, st := range stages {
			if st.State == run.StageStateAwaitingChildren {
				id := st.ID
				parentStageID = &id
				break
			}
		}
	}

	systemKind := audit.ActorSystem
	for _, p := range pending {
		if _, dup := recorded[p.stage.ID.String()]; dup {
			continue
		}
		payloadMap := map[string]any{
			"child_run_id":         p.child.ID.String(),
			"child_stage_id":       p.stage.ID.String(),
			"shortfall_class":      shortfallClassBuildRequired,
			"build_required_paths": p.stage.ScopeCompletenessPark.BuildRequiredPaths,
			"owning_slices":        p.stage.ScopeCompletenessPark.OwningSlices,
		}
		if parentStageID != nil {
			payloadMap["parent_stage_id"] = parentStageID.String()
		}
		if p.child.SliceIndex != nil {
			payloadMap["child_slice_index"] = *p.child.SliceIndex
		}
		payload, merr := json.Marshal(payloadMap)
		if merr != nil {
			o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: marshal parent_awaiting_child_scope_decision payload failed",
				slog.String("error", merr.Error()))
			continue
		}
		if _, aerr := o.Audit.AppendChained(ctx, audit.ChainAppendParams{
			RunID:     parentRunID,
			StageID:   parentStageID,
			Timestamp: time.Now().UTC(),
			Category:  categoryParentAwaitingChildScopeDecision,
			ActorKind: &systemKind,
			Payload:   payload,
		}); aerr != nil {
			// The 0067 partial unique index (run_id, child_stage_id) is what
			// makes the no-duplicate property TRUE across BOTH emitters; the
			// pre-read above is now only a fast path that skips a doomed insert
			// in the common case. When the park-time emitter (or a concurrent
			// sibling settle) already recorded this child stage, our insert is
			// the deterministic race-loser and surfaces as a unique_violation on
			// that index — the benign already-recorded outcome. Mark it recorded
			// (so a second pending entry for the same stage in this call is
			// skipped) and CONTINUE to the next pending child; every other
			// append error keeps the WARN and also continues, never unwinding
			// the dispatch top-up or the parent's parked state.
			if audit.IsParentAwaitingChildScopeDecisionDuplicate(aerr) {
				recorded[p.stage.ID.String()] = struct{}{}
				o.logger().LogAttrs(ctx, slog.LevelInfo, "parent already carries the awaiting-child-scope-decision signal for this child stage",
					slog.String("parent_run_id", parentRunID.String()),
					slog.String("child_run_id", p.child.ID.String()),
					slog.String("child_stage_id", p.stage.ID.String()),
				)
				continue
			}
			o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: append parent_awaiting_child_scope_decision failed",
				slog.String("parent_run_id", parentRunID.String()),
				slog.String("child_run_id", p.child.ID.String()),
				slog.String("error", aerr.Error()),
			)
			continue
		}
		recorded[p.stage.ID.String()] = struct{}{}
		o.logger().LogAttrs(ctx, slog.LevelInfo, "orchestrator parent awaiting a child's scope decision",
			slog.String("parent_run_id", parentRunID.String()),
			slog.String("child_run_id", p.child.ID.String()),
			slog.String("child_stage_id", p.stage.ID.String()),
		)
	}
}

// failedChildrenAllRecoverable reports whether every failed child run's
// implement-stage failure is recoverable in decomposition (A/C/D-timeout,
// or category B via the in-place recover path). Used by
// maybeAdvanceDecomposedParent to decide whether to park the parent
// awaiting re-drive. A failed child whose stages can't be listed, or
// whose implement stage carries no failure category, is treated as NOT
// recoverable — parking is only safe when every failure is positively
// confirmed recoverable, so an unclassifiable child resolves the parent
// rather than parking it indefinitely.
func (o *Orchestrator) failedChildrenAllRecoverable(ctx context.Context, failed []*run.Run) bool {
	for _, c := range failed {
		stages, err := o.Runs.ListStagesForRun(ctx, c.ID)
		if err != nil {
			o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: list child stages for recoverability check failed",
				slog.String("child_run_id", c.ID.String()),
				slog.String("error", err.Error()),
			)
			return false
		}
		if !run.ImplementFailureRecoverable(stages) {
			return false
		}
	}
	return true
}

// emitParentAwaitingRedrive writes a parent_awaiting_redrive audit
// entry (system actor) when a parent is parked because every failed
// child is retryable. It is the one-time, operator-discoverable
// signal that the parent needs a re-drive; the parked state is
// otherwise silent. Best-effort: a failure here logs and returns.
func (o *Orchestrator) emitParentAwaitingRedrive(ctx context.Context, parentRunID, stageID uuid.UUID, failed []*run.Run) {
	if o.Audit == nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: Audit not configured; skipping parent_awaiting_redrive entry",
			slog.String("parent_run_id", parentRunID.String()))
		return
	}
	ids := make([]string, 0, len(failed))
	for _, c := range failed {
		ids = append(ids, c.ID.String())
	}
	payload, err := json.Marshal(map[string]any{
		"parent_stage_id":         stageID.String(),
		"retryable_child_run_ids": ids,
	})
	if err != nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: marshal parent_awaiting_redrive payload failed",
			slog.String("error", err.Error()))
		return
	}
	systemKind := audit.ActorSystem
	if _, err := o.Audit.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     parentRunID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  "parent_awaiting_redrive",
		ActorKind: &systemKind,
		Payload:   payload,
	}); err != nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: append parent_awaiting_redrive failed",
			slog.String("error", err.Error()))
	}
}

// emitChildrenSettled writes a children_settled audit entry once all
// decomposed children have reached terminal states. Best-effort: a
// failure here logs and returns; the stage transition has already landed.
func (o *Orchestrator) emitChildrenSettled(ctx context.Context, parentRunID, stageID uuid.UUID, anyFailed bool) {
	if o.Audit == nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: Audit not configured; skipping children_settled entry",
			slog.String("parent_run_id", parentRunID.String()))
		return
	}
	outcome := "succeeded"
	if anyFailed {
		outcome = "failed"
	}
	payload, err := json.Marshal(map[string]any{"outcome": outcome})
	if err != nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: marshal children_settled payload failed",
			slog.String("error", err.Error()))
		return
	}
	systemKind := audit.ActorSystem
	if _, err := o.Audit.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     parentRunID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  "children_settled",
		ActorKind: &systemKind,
		Payload:   payload,
	}); err != nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: append children_settled failed",
			slog.String("error", err.Error()))
	}
}

// backends builds the default dispatcher seam (E45.7 / ADR-058) from the
// Orchestrator's existing fields: a runnerbackend.Resolver over a Registry
// holding the github_actions and local backends. It is lazily constructed on
// each call (cheap, allocation-only) so direct struct construction in tests and
// the GitHub==nil dev posture stay unchanged — the github_actions backend's
// Client is o.GitHub, which its TriggerStage nil-checks exactly as fireDispatch
// did. The Resolver owns the runLockedLocal lineage semantics (resolved lock
// authoritative; un-resolved top-level -> github_actions; un-resolved
// decomposed local-kind child -> parent lineage, failing toward the recoverable
// local park, #1980), so no inline runner_kind comparison remains in the
// dispatch path.
func (o *Orchestrator) backends() *runnerbackend.Resolver {
	reg := runnerbackend.Registry{
		run.RunnerKindGitHubActions: &runnerbackend.GitHubActions{
			Client:              o.GitHub,
			ActionsWorkflowFile: o.ActionsWorkflowFile,
			Logger:              o.Logger,
		},
		run.RunnerKindLocal: &runnerbackend.Local{Logger: o.Logger},
		// gitlab_ci (#1861): DORMANT — no gitlab_ci run is created until go-live
		// enablement (#2043), so this backend fires only under test. Its pipeline
		// trigger resolves through forge.Get("gitlab") (nil-safe when GitLab is
		// unconfigured), so no authenticated GitLab client is wired here.
		run.RunnerKindGitLabCI: &runnerbackend.GitLabCI{
			Trigger: runnerbackend.GitLabPipelineTrigger(),
			Logger:  o.Logger,
		},
	}
	return &runnerbackend.Resolver{
		Runs:     o.Runs,
		Registry: reg,
		Logger:   o.Logger,
	}
}

// triggerParams maps a run + its next stage onto the forge-neutral
// runnerbackend.TriggerParams the resolved backend fires. It carries the same
// values fireDispatch built its DispatchInputs from: Scope is the zero
// (unwired) scope when the run names no credential at all, matching
// fireDispatch's skip-when-unwired guard (Scope.IsZero() is the direct
// analogue of the pre-flip InstallationID == 0 sentinel, #2013). Ref is the
// run's ADR-035 sole-writer branch (runBranchRef) — the branch the gitlab_ci
// backend creates its pipeline against; the github_actions backend ignores it.
//
// Scope resolves through runCredentialScope, a LADDER, not a switch (E45.22 /
// #2043, HIGH 1): the run's forge-neutral installation_ref wins when it is
// present and non-empty, and only its absence falls back to the legacy GitHub
// installation id. Without the ref arm a gitlab_ci run — which has no GitHub
// installation id to fall back to — resolved the zero scope and every one of
// its stages warn-skipped.
func (*Orchestrator) triggerParams(r *run.Run, next *run.Stage) runnerbackend.TriggerParams {
	return runnerbackend.TriggerParams{
		RunID:            r.ID,
		StageID:          next.ID,
		WorkflowID:       r.WorkflowID,
		StageExecutorRef: next.ExecutorRef,
		Repo:             r.Repo,
		Ref:              runBranchRef(r),
		DecomposedFrom:   r.DecomposedFrom,
		SliceIndex:       r.SliceIndex,
		Scope:            runCredentialScope(r),
	}
}

// runCredentialScope resolves the credential a run's stages authenticate with,
// preferring the ADR-057 / ADR-058 forge-neutral installation_ref over the
// legacy GitHub installation id (E45.22 / #2043, migration 0076).
//
// The ladder, in order:
//
//  1. A non-nil, NON-EMPTY InstallationRef wraps verbatim via forge.FromRef.
//     This is the only arm that can produce a GitLab scope
//     ("gitlab:<project_id>"); it also covers a BACKFILLED GitHub row, whose
//     ref is the bare base-10 decimal and therefore yields a scope byte-equal
//     to what arm 2 would have produced.
//  2. A nil ref — or a ref recorded as the EMPTY STRING, which is a distinct
//     persisted state but names no credential — falls back to the run's
//     InstallationID. This keeps every legacy pre-0076 GitHub row on exactly
//     today's behaviour.
//  3. Neither present → the zero scope, which fireDispatch's Scope.IsZero()
//     guard reads as "unwired" and warn-skips. Unchanged.
//
// Arm 2's empty-string case matters because an empty ref would otherwise reach
// forge.FromRef and produce a scope that IsZero() reports as zero anyway — but
// only by coincidence of representation. Falling back explicitly means a row
// carrying both an empty ref and a real installation id still authenticates.
func runCredentialScope(r *run.Run) forge.CredentialScope {
	if r.InstallationRef != nil && *r.InstallationRef != "" {
		return forge.FromRef(*r.InstallationRef)
	}
	if r.InstallationID != nil {
		return forge.FromGitHubInstallationID(*r.InstallationID)
	}
	return forge.CredentialScope{}
}

// runBranchRef derives the ADR-035 sole-writer branch a run's stages execute on
// — the ref a pipeline/dispatch trigger targets. A decomposed child executes on
// its per-slice branch fishhawk/run-<shortParent>/slice-<n> (sliceBranch); every
// other run executes on its own fishhawk/run-<short> namespace (runBranchPrefix).
// It is the single derivation the gitlab_ci backend's p.Ref flows from.
func runBranchRef(r *run.Run) string {
	if r.DecomposedFrom != nil && r.SliceIndex != nil {
		return sliceBranch(*r.DecomposedFrom, *r.SliceIndex)
	}
	return runBranchPrefix(r.ID)
}

// RunBranchRef is the exported, read-only seam onto the SAME derivation
// triggerParams dispatches against (runBranchRef above) — the equivalence
// seam for out-of-package consumers that must agree with it byte for byte.
//
// It exists because backend/internal/webhook's GitLab CI-retry correlation
// re-derives the run branch locally (webhook.gitLabRunBranch): the correlation
// matches a failing pipeline's ref against the branch the orchestrator
// actually targeted, so a drift between the two would make EVERY correlation
// miss silently. Exporting the orchestrator's own derivation lets that
// package's test compare against the real thing instead of against a
// hand-copied string table, which would stay green through exactly the drift
// it is supposed to catch. TestRunBranchRef_IsTheRefTriggerParamsDispatches
// pins this delegate to the dispatch path; the webhook side pins equivalence.
//
// Exported as a FUNCTION, not by exporting runBranchRef itself, so the
// dispatch path keeps its single unexported call site (mirroring SliceBranch's
// delegation to sliceBranch).
func RunBranchRef(r *run.Run) string { return runBranchRef(r) }

// dispatchStage transitions the next stage to dispatched and (for
// agent stages) fires workflow_dispatch. Human stages transition
// to awaiting_approval directly — there's no runner to wake up.
// Auto-merge stages (review with a check-only gate, ADR-017 / #255)
// take a third path: queue gh pr merge --auto and transition
// straight to succeeded — there's no runner work to do, and GitHub
// owns the merge gate.
//
// It also reports whether the stage was PARKED rather than spawned. parked is
// true ONLY on the backend.HostDispatched() branch below, which transitions a
// runner_kind-locked-local agent stage to awaiting_host_dispatch and returns
// (OutcomeDispatched, nil) without any spawn having happened. Every other
// return — auto-merge stage, human walk, agent dispatched + TriggerStage, and
// every error path — reports parked=false. Advance reads it to keep the
// acceptance_dispatched anchor on the site that actually marks a spawn
// (E64.53 / #3174).
func (o *Orchestrator) dispatchStage(ctx context.Context, r *run.Run, next *run.Stage) (Outcome, bool, error) {
	if isAutoMergeStage(next) {
		out, err := o.dispatchAutoMergeStage(ctx, r, next)
		return out, false, err
	}
	if next.ExecutorKind == run.ExecutorHuman {
		// Resume at the persisted state after an interrupted human-stage walk.
		// No runner is dispatched and no approval is supplied by these steps.
		steps := []run.StageState{run.StageStateDispatched, run.StageStateRunning, run.StageStateAwaitingApproval}
		start := 0
		switch next.State {
		case run.StageStatePending:
		case run.StageStateDispatched:
			start = 1
		case run.StageStateRunning:
			start = 2
		case run.StageStateAwaitingApproval:
			return OutcomeNoOp, false, nil
		default:
			return OutcomeNoOp, false, fmt.Errorf("orchestrator: cannot initialize human stage from %s", next.State)
		}
		for _, to := range steps[start:] {
			if _, err := o.Runs.TransitionStage(ctx, next.ID, to, nil); err != nil {
				return OutcomeNoOp, false, fmt.Errorf("orchestrator: transition human stage to %s: %w", to, err)
			}
		}
		o.logger().LogAttrs(ctx, slog.LevelInfo, "orchestrator advanced to human stage",
			slog.String("run_id", r.ID.String()),
			slog.String("stage_id", next.ID.String()),
			slog.Int("sequence", next.Sequence),
		)
		return OutcomeDispatched, false, nil
	}

	// #1912: a runner_kind-locked-local agent stage cannot be spawned by the
	// backend (the runner is host-spawned per ADR-024). Park it in
	// awaiting_host_dispatch instead of dispatched. Post-#1912 'dispatched'
	// unambiguously means a spawn attempt EXISTS; the host-dispatch marker
	// endpoint (or an MCP spawn verb calling it) flips awaiting_host_dispatch →
	// dispatched at the moment of the spawn. This is the SINGLE write site for
	// the park: every local park — plan-approved dispatch, retry_reopen, fixup
	// re-open, revise replan, children dispatch — flows through Advance →
	// dispatchStage, so this one branch covers every drive rule. The resolved
	// backend's HostDispatched() keys the park: it engages on the RESOLVED local
	// lock and, per #1980, on a decomposed child whose inherited local kind +
	// parent lineage make it locked-local even though the child row itself is
	// minted runner_kind-unresolved (see runnerbackend.Resolver). An un-resolved
	// top-level run resolves to the github_actions backend and falls through to
	// the normal dispatched + TriggerStage path, whose own locked-local skip
	// (runnerbackend.Local.TriggerStage) remains the defensive backstop.
	backend := o.backends().Resolve(ctx, r)
	if backend.HostDispatched() {
		if _, err := o.Runs.TransitionStage(ctx, next.ID, run.StageStateAwaitingHostDispatch, nil); err != nil {
			return OutcomeNoOp, false, fmt.Errorf("orchestrator: park stage awaiting host dispatch: %w", err)
		}
		attrs := []slog.Attr{
			slog.String("run_id", r.ID.String()),
			slog.String("stage_id", next.ID.String()),
			slog.Int("sequence", next.Sequence),
			slog.String("executor", string(next.ExecutorKind)),
			slog.Bool("runner_kind_resolved", r.RunnerKindResolved),
		}
		// #1980 observability: a decomposed child parks via the parent-lineage
		// lock, so surface its provenance.
		if r.DecomposedFrom != nil {
			attrs = append(attrs, slog.String("decomposed_from", r.DecomposedFrom.String()))
		}
		o.logger().LogAttrs(ctx, slog.LevelInfo, "orchestrator parked agent stage awaiting host dispatch (runner_kind=local)", attrs...)
		return OutcomeDispatched, true, nil
	}

	// Agent stage: transition to dispatched, then fire via the resolved backend.
	if _, err := o.Runs.TransitionStage(ctx, next.ID, run.StageStateDispatched, nil); err != nil {
		return OutcomeNoOp, false, fmt.Errorf("orchestrator: transition stage to dispatched: %w", err)
	}

	if err := backend.TriggerStage(ctx, o.triggerParams(r, next)); err != nil {
		// We've already moved the stage forward; failing here
		// leaves it in dispatched without an actual GitHub
		// trigger. Surface the error so the caller can audit it,
		// but don't roll back — the runner CAN be triggered
		// manually if needed, and a fresh Advance call will hit
		// the same-state idempotency path.
		return OutcomeDispatched, false, err
	}

	o.logger().LogAttrs(ctx, slog.LevelInfo, "orchestrator dispatched next stage",
		slog.String("run_id", r.ID.String()),
		slog.String("stage_id", next.ID.String()),
		slog.Int("sequence", next.Sequence),
		slog.String("executor", string(next.ExecutorKind)),
	)
	return OutcomeDispatched, false, nil
}

// isAutoMergeStage returns true when a stage's role is "queue auto-
// merge and step out of the way" — review stages with a check-only
// gate (#255 / ADR-017). The routine_change workflow is the
// canonical case: agent implements, GitHub branch protection +
// auto-merge handle the rest. The dispatcher persists the gate's
// kind on the stage row at create time (#213); we read that here
// rather than re-parsing the spec.
//
// Returns false for stages with no gate (implement) and for
// approval-typed gates (feature_change review). Falls open for
// pre-#213 rows that don't have a persisted gate — they fall
// through to the standard agent / human dispatch paths.
func isAutoMergeStage(s *run.Stage) bool {
	return s.Type == run.StageTypeReview && s.Gate != nil && s.Gate.Kind == run.GateKindCheck
}

// dispatchAutoMergeStage queues GitHub auto-merge and transitions
// the stage to succeeded (#255 / ADR-017). The merge happens later
// when branch protection clears; Fishhawk's run is logically done
// once auto-merge is enqueued. State machine walk: pending →
// dispatched → running → succeeded.
//
// Best-effort on the GitHub side: a failure to enable auto-merge
// (e.g., the customer hasn't enabled the feature on the repo,
// branch protection is misconfigured, the PR's already merged
// synchronously) leaves the stage in dispatched and surfaces the
// error to the caller. The stage doesn't fail — re-running Advance
// retries the auto-merge enable, and an operator can flip the PR
// manually.
func (o *Orchestrator) dispatchAutoMergeStage(ctx context.Context, r *run.Run, next *run.Stage) (Outcome, error) {
	if _, err := o.Runs.TransitionStage(ctx, next.ID, run.StageStateDispatched, nil); err != nil {
		return OutcomeNoOp, fmt.Errorf("orchestrator: transition auto-merge stage to dispatched: %w", err)
	}

	if err := o.enableAutoMerge(ctx, r); err != nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn,
			"orchestrator: enable auto-merge failed",
			slog.String("run_id", r.ID.String()),
			slog.String("stage_id", next.ID.String()),
			slog.String("error", err.Error()),
		)
		return OutcomeDispatched, err
	}

	for _, to := range []run.StageState{
		run.StageStateRunning,
		run.StageStateSucceeded,
	} {
		if _, err := o.Runs.TransitionStage(ctx, next.ID, to, nil); err != nil {
			return OutcomeNoOp, fmt.Errorf("orchestrator: transition auto-merge stage to %s: %w", to, err)
		}
	}

	o.logger().LogAttrs(ctx, slog.LevelInfo, "orchestrator queued auto-merge",
		slog.String("run_id", r.ID.String()),
		slog.String("stage_id", next.ID.String()),
		slog.Int("sequence", next.Sequence),
	)
	return OutcomeDispatched, nil
}

// enableAutoMerge calls GitHub's enablePullRequestAutoMerge
// mutation via the client. Skips silently when the GitHub client
// is unwired (CLI runs, dev posture). Requires the run's
// pull_request_url to be backfilled — that happens when the
// implement stage's PR artifact lands (#216), which is upstream of
// the review stage.
//
// The merge method is the run's declared one (E93.2 / #4658): the
// workflow-v2 `merge_method` read from the run's cached admission spec
// (spec.ResolveMergeMethod over r.WorkflowSpec), absent = squash. An
// unparseable admission spec is an error, and a method the run's forge
// family cannot apply per merge request (forge.MergeMethodsForFamily over
// forge.FamilyOfInstallationRef — gitlab x rebase) is refused with
// forge.ErrMergeMethodUnsupported; both BEFORE the merge call. This path
// holds no merge-dispatch claim, so "pre-claim" here is "before the merge
// call".
func (o *Orchestrator) enableAutoMerge(ctx context.Context, r *run.Run) error {
	if o.GitHub == nil {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: GitHub not configured; skipping auto-merge",
			slog.String("run_id", r.ID.String()),
		)
		return nil
	}
	if r.InstallationID == nil || *r.InstallationID == 0 {
		o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: run has no installation_id; skipping auto-merge",
			slog.String("run_id", r.ID.String()),
		)
		return nil
	}
	method, err := autoMergeMethod(r)
	if err != nil {
		return err
	}
	if r.PullRequestURL == nil || *r.PullRequestURL == "" {
		return errors.New("orchestrator: run missing pull_request_url; cannot enable auto-merge")
	}

	repo, err := parseRepo(r.Repo)
	if err != nil {
		return fmt.Errorf("orchestrator: parse repo %q: %w", r.Repo, err)
	}
	prNumber, err := pullRequestNumberFromURL(*r.PullRequestURL)
	if err != nil {
		return fmt.Errorf("orchestrator: parse pr url %q: %w", *r.PullRequestURL, err)
	}

	if o.AutoMergeHold != nil {
		if err := o.AutoMergeHold.AutoMergeHeld(ctx, r); err != nil {
			return fmt.Errorf("orchestrator: auto-merge held: %w", err)
		}
	}
	return o.GitHub.EnableAutoMerge(ctx, forge.FromGitHubInstallationID(*r.InstallationID), repo, prNumber, method)
}

// autoMergeMethod resolves the run's merge method for enableAutoMerge and
// refuses a statically unsupported forge family x method, naming only the
// method and the family.
func autoMergeMethod(r *run.Run) (forge.MergeMethod, error) {
	d, err := spec.ResolveMergeMethod(r.WorkflowSpec)
	if err != nil {
		return "", fmt.Errorf("orchestrator: merge method undeterminable: the run's admission spec does not parse: %w", err)
	}
	method, err := forge.MergeMethodFromDeclaration(d.Method)
	if err != nil {
		return "", fmt.Errorf("orchestrator: merge method undeterminable: %w", err)
	}
	family := forge.FamilyOfInstallationRef(r.InstallationRef)
	if !forge.MergeMethodsForFamily(family).Allows(method) {
		return "", fmt.Errorf("%w: orchestrator: merge method %s cannot be applied per merge request on forge family %q; nothing was merged",
			forge.ErrMergeMethodUnsupported, d.Method, family)
	}
	return method, nil
}

// pullRequestNumberFromURL parses the trailing /pull/<n> segment
// from a GitHub PR URL. The runner stores the canonical
// `https://github.com/<owner>/<repo>/pull/<n>` form when it opens
// the PR (#206); this helper round-trips it back to <n>.
func pullRequestNumberFromURL(u string) (int, error) {
	const segment = "/pull/"
	idx := strings.LastIndex(u, segment)
	if idx < 0 {
		return 0, fmt.Errorf("missing %q segment", segment)
	}
	tail := u[idx+len(segment):]
	if i := strings.IndexAny(tail, "/?#"); i >= 0 {
		tail = tail[:i]
	}
	n, err := strconv.Atoi(tail)
	if err != nil {
		return 0, fmt.Errorf("parse pr number from %q: %w", tail, err)
	}
	if n <= 0 {
		return 0, fmt.Errorf("pr number must be > 0, got %d", n)
	}
	return n, nil
}

func (o *Orchestrator) logger() *slog.Logger {
	if o.Logger != nil {
		return o.Logger
	}
	return slog.Default()
}

// baseBranch resolves repo's base branch through o.DefaultBranch (#4660):
// the forge default_branch, or a typed *defaultbranch.UnresolvedError naming
// why not. It is the ONE base read for the consolidated PR, the fan-in base
// and the consolidated-review trigger; none of them falls back to a literal
// branch.
func (o *Orchestrator) baseBranch(ctx context.Context, scope forge.CredentialScope, repo forge.RepoRef) (string, error) {
	return defaultbranch.Resolve(ctx, o.DefaultBranch, scope, repo)
}

// runBaseBranch is baseBranch for a run row: scope from the run's
// installation id (nil -> the zero scope -> no_installation) and repo from
// its owner/name (unparseable -> repository_invalid).
func (o *Orchestrator) runBaseBranch(ctx context.Context, r *run.Run) (string, error) {
	var scope forge.CredentialScope
	if r.InstallationID != nil {
		scope = forge.FromGitHubInstallationID(*r.InstallationID)
	}
	repo, err := parseRepo(r.Repo)
	if err != nil {
		return "", defaultbranch.Unresolved(forge.RepoRef{}, defaultbranch.ReasonRepositoryInvalid, err)
	}
	return o.baseBranch(ctx, scope, repo)
}

// parseRepo splits "owner/name" — duplicated from
// internal/webhook/dispatcher.go to keep the orchestrator package
// dependency-light. A shared helper is a v0.x cleanup.
func parseRepo(s string) (forge.RepoRef, error) {
	for i := 0; i < len(s); i++ {
		if s[i] == '/' {
			if i == 0 || i == len(s)-1 {
				return forge.RepoRef{}, fmt.Errorf("malformed repo %q", s)
			}
			return forge.RepoRef{Owner: s[:i], Name: s[i+1:]}, nil
		}
	}
	return forge.RepoRef{}, fmt.Errorf("malformed repo %q", s)
}
