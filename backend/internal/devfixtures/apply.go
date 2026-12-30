package devfixtures

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/approval"
	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/devfixtures/catalog"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// This file owns MATERIALIZATION (E72.2 / #3326): Apply turns a validated
// Scenario into committed rows by driving the SAME repositories the
// product writes through — run.Repository for runs and stages (so every
// stage state is reached by a real TransitionStage walk and the
// transition tables, not a raw INSERT, decide what is legal),
// artifact.Repository, approval.Repository and audit.Repository (so the
// per-run hash chain links backdated rows exactly as it links live
// ones). Nothing here bypasses an invariant the product enforces.
//
// The four store interfaces below are deliberately NARROW: each names
// only the method Apply calls, so a fake-driven test can arm every
// error branch without a database (apply_test.go) while the real
// repositories satisfy them unchanged (apply_pg_test.go).

// RunStore is the run/stage slice of run.Repository Apply needs.
type RunStore interface {
	CreateRun(ctx context.Context, p run.CreateRunParams) (*run.Run, error)
	TransitionRun(ctx context.Context, id uuid.UUID, to run.State) (*run.Run, error)
	CreateStage(ctx context.Context, p run.CreateStageParams) (*run.Stage, error)
	TransitionStage(ctx context.Context, id uuid.UUID, to run.StageState, completion *run.StageCompletion) (*run.Stage, error)
}

// ArtifactStore is the slice of artifact.Repository Apply needs.
type ArtifactStore interface {
	Create(ctx context.Context, p artifact.CreateParams) (*artifact.Artifact, error)
}

// AuditStore is the slice of audit.Repository Apply needs.
type AuditStore interface {
	AppendChained(ctx context.Context, p audit.ChainAppendParams) (*audit.Entry, error)
}

// ApprovalStore is the slice of approval.Repository Apply needs.
type ApprovalStore interface {
	Submit(ctx context.Context, p approval.SubmitParams) (*approval.SubmitResult, error)
}

// Deps carries the stores Apply writes through and the clock it reads.
// Now is the ONE clock every audit row is dated from: a row's Timestamp
// is Now() − age, so a test that injects a pinned clock can assert the
// exact backdate. Nil Now means time.Now.
type Deps struct {
	Runs      RunStore
	Artifacts ArtifactStore
	Audit     AuditStore
	Approvals ApprovalStore
	Now       func() time.Time
}

// validate fails closed on a missing store so a half-wired Deps is
// refused before the first row is written, naming the field.
func (d Deps) validate() error {
	switch {
	case d.Runs == nil:
		return errors.New("devfixtures: Deps.Runs is nil")
	case d.Artifacts == nil:
		return errors.New("devfixtures: Deps.Artifacts is nil")
	case d.Audit == nil:
		return errors.New("devfixtures: Deps.Audit is nil")
	case d.Approvals == nil:
		return errors.New("devfixtures: Deps.Approvals is nil")
	}
	return nil
}

func (d Deps) now() time.Time {
	if d.Now == nil {
		return time.Now()
	}
	return d.Now()
}

// Result maps every scenario handle to the fresh id Apply minted for it.
type Result struct {
	Scenario string               `json:"scenario"`
	Runs     map[string]RunResult `json:"runs"`
}

// RunResult is one run's minted id plus its stages' ids keyed by handle.
type RunResult struct {
	ID     uuid.UUID            `json:"run_id"`
	Stages map[string]uuid.UUID `json:"stages"`
}

// stageWalk is the canonical path Apply walks from the freshly-created
// pending stage to each declared state. Validate has already refused
// every state absent from this table, so the walk cannot dead-end.
var stageWalk = map[run.StageState][]run.StageState{
	run.StageStatePending:          {},
	run.StageStateDispatched:       {run.StageStateDispatched},
	run.StageStateRunning:          {run.StageStateDispatched, run.StageStateRunning},
	run.StageStateSucceeded:        {run.StageStateDispatched, run.StageStateRunning, run.StageStateSucceeded},
	run.StageStateAwaitingApproval: {run.StageStateDispatched, run.StageStateRunning, run.StageStateAwaitingApproval},
	run.StageStateFailed:           {run.StageStateDispatched, run.StageStateRunning, run.StageStateFailed},
}

// runWalk is the canonical path from the freshly-created pending run to
// each declared run state. pending → cancelled and pending → failed are
// direct edges in run.ValidRunTransition, but a seeded run that ended
// is more useful having RUN first (its stages did), so every terminal
// state is reached through running.
var runWalk = map[run.State][]run.State{
	run.StatePending:   {},
	run.StateRunning:   {run.StateRunning},
	run.StateSucceeded: {run.StateRunning, run.StateSucceeded},
	run.StateFailed:    {run.StateRunning, run.StateFailed},
	run.StateCancelled: {run.StateRunning, run.StateCancelled},
}

// Apply materializes s through deps and returns the minted ids. Rows are
// created in dependency order — runs, then stages in sequence order,
// then artifacts, approvals and audit rows. Only plan-defect-ready needs
// its plan rows before implement dispatch. In both walks every foreign key
// resolves. Every call mints FRESH rows: nothing is looked up or
// deduplicated, which is what lets a preview be re-seeded and an
// acceptance criterion reference "the run this apply returned".
//
// Apply re-runs Validate first, so a hand-built Scenario that skipped
// Load is refused before any write. There is no rollback: a store error
// leaves the rows written so far in place and the returned error names
// the handle that failed, which is the right posture for a dev-only
// fixture surface (the preview database is disposable).
func Apply(ctx context.Context, deps Deps, s *Scenario) (Result, error) {
	if err := deps.validate(); err != nil {
		return Result{}, err
	}
	if s == nil {
		return Result{}, errors.New("devfixtures: nil scenario")
	}
	if err := s.Validate(); err != nil {
		return Result{}, fmt.Errorf("devfixtures: scenario %q: %w", s.Name, err)
	}
	res := Result{Scenario: s.Name, Runs: make(map[string]RunResult, len(s.Runs))}
	stageIDs := make(map[string]uuid.UUID, len(s.Stages))

	for _, r := range s.Runs {
		id, err := applyRun(ctx, deps.Runs, r)
		if err != nil {
			return Result{}, err
		}
		res.Runs[r.Key] = RunResult{ID: id, Stages: map[string]uuid.UUID{}}
	}

	// Sequence order within a run is what a reader of GET
	// /v0/runs/{id}/stages sees; a stable sort keeps declaration order
	// for equal sequences and never reorders across runs' interleaving.
	stages := append([]Stage(nil), s.Stages...)
	sort.SliceStable(stages, func(i, j int) bool { return stages[i].Sequence < stages[j].Sequence })
	// This fixture needs database timestamps inside each plan dispatch.
	// Split out its declarations locally so a Scenario can be reused.
	artifacts, approvals := s.Artifacts, s.Approvals
	var plans map[string]Artifact
	var votes map[string]Approval
	if s.Name == "plan-defect-ready" {
		plans = make(map[string]Artifact)
		votes = make(map[string]Approval)
		for _, a := range artifacts {
			plans[a.Stage] = a
		}
		for _, v := range approvals {
			votes[v.Stage] = v
		}
		artifacts, approvals = nil, nil
	}
	for _, st := range stages {
		rr := res.Runs[st.Run]
		plan, interleave := plans[st.Key]
		if interleave {
			st.State = string(run.StageStateRunning)
		}
		id, err := applyStage(ctx, deps.Runs, rr.ID, st)
		if err != nil {
			return Result{}, err
		}
		if interleave {
			if err := finishSeedPlan(ctx, deps, rr.ID, id, plan, votes[st.Key]); err != nil {
				return Result{}, fmt.Errorf("devfixtures: stage %q: %w", st.Key, err)
			}
		}
		stageIDs[st.Key] = id
		rr.Stages[st.Key] = id
	}

	for _, a := range artifacts {
		if _, err := deps.Artifacts.Create(ctx, a.params(stageIDs[a.Stage])); err != nil {
			return Result{}, fmt.Errorf("devfixtures: artifact %q: %w", a.Key, err)
		}
	}

	for i, ap := range approvals {
		if _, err := deps.Approvals.Submit(ctx, ap.params(stageIDs[ap.Stage])); err != nil {
			return Result{}, fmt.Errorf("devfixtures: approvals[%d] on stage %q: %w", i, ap.Stage, err)
		}
	}

	now := deps.now()
	for i, row := range s.Audit {
		age, _ := row.AgeDuration() // Validate already refused an unparseable age.
		var stageID *uuid.UUID
		if row.Stage != "" {
			id := stageIDs[row.Stage]
			stageID = &id
		}
		kind := audit.ActorKind(row.ActorKind)
		var subject *string
		if row.ActorSubject != "" {
			subject = &row.ActorSubject
		}
		if _, err := deps.Audit.AppendChained(ctx, audit.ChainAppendParams{
			RunID:        res.Runs[row.Run].ID,
			StageID:      stageID,
			Timestamp:    now.Add(-age),
			Category:     row.Category,
			ActorKind:    &kind,
			ActorSubject: subject,
			Payload:      json.RawMessage(row.Payload),
		}); err != nil {
			return Result{}, fmt.Errorf("devfixtures: audit[%d] (%s) on run %q: %w", i, row.Category, row.Run, err)
		}
	}
	return res, nil
}

func (a Artifact) params(id uuid.UUID) artifact.CreateParams {
	content := []byte(a.Content)
	sum := sha256.Sum256(content)
	p := artifact.CreateParams{StageID: id, Kind: artifact.Kind(a.Kind), Content: content, ContentHash: hex.EncodeToString(sum[:])}
	if a.SchemaVersion != "" {
		p.SchemaVersion = &a.SchemaVersion
	}
	if p.Kind == artifact.KindPlan {
		p.Execution = new(1) // a seeded stage is never reopened, so it is in its first attempt
	}
	return p
}

func (a Approval) params(id uuid.UUID) approval.SubmitParams {
	p := approval.SubmitParams{StageID: id, ApproverSubject: a.ApproverSubject,
		Decision: approval.Decision(a.Decision), Surface: approval.Surface(a.Surface)}
	if a.Comment != "" {
		p.Comment = &a.Comment
	}
	return p
}

// finishSeedPlan mirrors the plan upload while the stage is running.
// The digest and byte count describe the upload, before JSONB normalization.
func finishSeedPlan(ctx context.Context, deps Deps, runID, stageID uuid.UUID, plan Artifact, vote Approval) error {
	p := plan.params(stageID)
	row, err := deps.Artifacts.Create(ctx, p)
	if err != nil {
		return fmt.Errorf("create artifact %q: %w", plan.Key, err)
	}
	if row == nil || row.ID == uuid.Nil || row.StageID != stageID {
		return fmt.Errorf("create artifact %q: missing or mismatched artifact", plan.Key)
	}
	generation, _ := json.Marshal(map[string]any{
		"run_id": runID, "stage_id": stageID, "artifact_id": row.ID,
		"schema_version": plan.SchemaVersion, "content_hash": p.ContentHash, "size_bytes": len(p.Content),
	})
	if _, err := deps.Audit.AppendChained(ctx, audit.ChainAppendParams{
		RunID: runID, StageID: &stageID, Timestamp: deps.now(), Category: "plan_generated",
		ActorKind: new(audit.ActorSystem), Payload: generation,
	}); err != nil {
		return fmt.Errorf("plan_generated: %w", err)
	}
	if vote.Stage != "" {
		if _, err := deps.Runs.TransitionStage(ctx, stageID, run.StageStateAwaitingApproval, nil); err != nil {
			return fmt.Errorf("awaiting_approval: %w", err)
		}
		if err := submitSeedVote(ctx, deps, runID, vote.params(stageID)); err != nil {
			return err
		}
	}
	if _, err := deps.Runs.TransitionStage(ctx, stageID, run.StageStateSucceeded, nil); err != nil {
		return fmt.Errorf("succeeded: %w", err)
	}
	return nil
}

// Only the inserted API decision can witness this fixture's one-human gate.
func submitSeedVote(ctx context.Context, deps Deps, runID uuid.UUID, p approval.SubmitParams) error {
	result, err := deps.Approvals.Submit(ctx, p)
	if err != nil {
		return fmt.Errorf("submit approval: %w", err)
	}
	if result == nil || !result.Inserted || result.Approval == nil {
		return errors.New("submit approval: missing inserted vote")
	}
	v := *result.Approval
	if v.ID == uuid.Nil || v.StageID != p.StageID || v.ApproverSubject != p.ApproverSubject ||
		v.Decision != p.Decision || v.Surface != p.Surface {
		return errors.New("submit approval: inconsistent returned vote")
	}
	provider, _, _ := strings.Cut(v.ApproverSubject, ":")
	identity := map[string]string{"provider": provider, "subject": v.ApproverSubject}
	decision, _ := json.Marshal(map[string]any{
		"stage_id": v.StageID, "decision": v.Decision, "surface": v.Surface,
		"approver": v.ApproverSubject, "identity": identity, "channel": v.Surface,
		"predicate_snapshot": map[string]any{
			"identity": identity, "channel": v.Surface, "submitter_class": "eligible",
			"count_required": 1, "count_eligible": 1, "quorum_reached": true,
		},
	})
	if _, err := deps.Audit.AppendChained(ctx, audit.ChainAppendParams{
		RunID: runID, StageID: &v.StageID, Timestamp: deps.now(), Category: "approval_submitted",
		ActorKind: new(audit.ActorUser), ActorSubject: &v.ApproverSubject, Payload: decision,
	}); err != nil {
		return fmt.Errorf("approval_submitted: %w", err)
	}
	return nil
}

// applyRun creates one untenanted run pinned to the scenario's inline
// workflow spec and walks it to its declared state.
func applyRun(ctx context.Context, runs RunStore, r Run) (uuid.UUID, error) {
	specBytes := []byte(r.WorkflowSpec)
	specSum := sha256.Sum256(specBytes)
	triggerRef := r.TriggerRef
	created, err := runs.CreateRun(ctx, run.CreateRunParams{
		Repo:          r.Repo,
		WorkflowID:    r.WorkflowID,
		WorkflowSHA:   hex.EncodeToString(specSum[:]),
		TriggerSource: run.TriggerGitHubIssue,
		TriggerRef:    &triggerRef,
		WorkflowSpec:  specBytes,
	})
	if err != nil {
		return uuid.Nil, fmt.Errorf("devfixtures: run %q: create: %w", r.Key, err)
	}
	for _, to := range runWalk[run.State(r.State)] {
		if _, err := runs.TransitionRun(ctx, created.ID, to); err != nil {
			return uuid.Nil, fmt.Errorf("devfixtures: run %q: transition to %s: %w", r.Key, to, err)
		}
	}
	return created.ID, nil
}

// applyStage creates one stage on runID and walks TransitionStage along
// the canonical path to its declared state; a failed stage carries its
// declared category and reason as the StageCompletion.
func applyStage(ctx context.Context, runs RunStore, runID uuid.UUID, st Stage) (uuid.UUID, error) {
	created, err := runs.CreateStage(ctx, run.CreateStageParams{
		RunID:            runID,
		Sequence:         st.Sequence,
		Type:             run.StageType(st.Type),
		ExecutorKind:     run.ExecutorKind(st.ExecutorKind),
		ExecutorRef:      st.ExecutorRef,
		RequiresApproval: st.RequiresApproval,
	})
	if err != nil {
		return uuid.Nil, fmt.Errorf("devfixtures: stage %q: create: %w", st.Key, err)
	}
	for _, to := range stageWalk[run.StageState(st.State)] {
		var completion *run.StageCompletion
		if to == run.StageStateFailed {
			category := run.FailureCategory(st.FailureCategory)
			reason := st.FailureReason
			if reason == "" {
				reason = "seeded fixture failure"
			}
			completion = &run.StageCompletion{FailureCategory: &category, FailureReason: &reason}
		}
		if _, err := runs.TransitionStage(ctx, created.ID, to, completion); err != nil {
			return uuid.Nil, fmt.Errorf("devfixtures: stage %q: transition to %s: %w", st.Key, to, err)
		}
	}
	return created.ID, nil
}

// Applier binds Deps to the catalog so a caller holding only a scenario
// NAME can list, describe and apply. It is the shape the dev-only
// fixtures route consumes (server.DevFixtureApplier, a sibling slice).
type Applier struct {
	deps Deps
}

// NewApplier returns an Applier over deps.
func NewApplier(deps Deps) *Applier { return &Applier{deps: deps} }

// Names returns the catalog's sorted scenario names.
func (*Applier) Names() []string { return catalog.Names() }

// Describe returns the catalog's one-line description of name ("" when
// unknown).
func (*Applier) Describe(name string) string { return catalog.Description(name) }

// Apply loads name from the catalog and materializes it. An unknown name
// wraps ErrUnknownScenario so the route can answer 404 with the known set.
func (a *Applier) Apply(ctx context.Context, name string) (Result, error) {
	s, err := Load(name)
	if err != nil {
		return Result{}, err
	}
	return Apply(ctx, a.deps, s)
}
