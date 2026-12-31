package devfixtures_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/approval"
	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/auth"
	"github.com/kuhlman-labs/fishhawk/backend/internal/devfixtures"
	"github.com/kuhlman-labs/fishhawk/backend/internal/devfixtures/catalog"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mcptoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan/planfixture"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/scopeamendment"
	"github.com/kuhlman-labs/fishhawk/backend/internal/server"
	"github.com/kuhlman-labs/fishhawk/backend/internal/signing"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// --- fakes ---------------------------------------------------------------
//
// One armory is shared by every fake so a table row can arm "the Nth call
// of method M fails with errArmed" and the test asserts the returned
// error names the handle that call was materializing. The run fake
// embeds run.BaseFake and the audit fake audit.BaseFake, so the two
// broad repository interfaces stay satisfied if they grow; the
// artifact/approval stores are one-method interfaces and need no base.

var errArmed = errors.New("armed store failure")

type armory struct {
	trace []string
	now   time.Time

	counts     map[string]int
	failMethod string
	failCall   int // 1-based ordinal of the failing call
}

func (a *armory) hit(method, detail string) error {
	a.trace = append(a.trace, method+" "+detail)
	a.now = a.now.Add(time.Second)
	if a.counts == nil {
		a.counts = map[string]int{}
	}
	a.counts[method]++
	if method == a.failMethod && a.counts[method] == a.failCall {
		return errArmed
	}
	return nil
}

type runTransition struct {
	ID uuid.UUID
	To run.State
}

type stageTransition struct {
	ID         uuid.UUID
	To         run.StageState
	Completion *run.StageCompletion
}

type fakeRuns struct {
	run.BaseFake
	arm              *armory
	createdRuns      []run.CreateRunParams
	runIDs           []uuid.UUID
	runTransitions   []runTransition
	createdStages    []run.CreateStageParams
	stageIDs         []uuid.UUID
	stageTransitions []stageTransition
}

func (f *fakeRuns) CreateRun(_ context.Context, p run.CreateRunParams) (*run.Run, error) {
	if err := f.arm.hit("CreateRun", string(p.TriggerSource)); err != nil {
		return nil, err
	}
	id := uuid.New()
	f.createdRuns = append(f.createdRuns, p)
	f.runIDs = append(f.runIDs, id)
	return &run.Run{ID: id, State: run.StatePending}, nil
}

func (f *fakeRuns) TransitionRun(_ context.Context, id uuid.UUID, to run.State) (*run.Run, error) {
	if err := f.arm.hit("TransitionRun", string(to)); err != nil {
		return nil, err
	}
	f.runTransitions = append(f.runTransitions, runTransition{ID: id, To: to})
	return &run.Run{ID: id, State: to}, nil
}

func (f *fakeRuns) CreateStage(_ context.Context, p run.CreateStageParams) (*run.Stage, error) {
	if err := f.arm.hit("CreateStage", string(p.Type)); err != nil {
		return nil, err
	}
	id := uuid.New()
	f.createdStages = append(f.createdStages, p)
	f.stageIDs = append(f.stageIDs, id)
	return &run.Stage{ID: id, RunID: p.RunID, State: run.StageStatePending}, nil
}

func (f *fakeRuns) TransitionStage(_ context.Context, id uuid.UUID, to run.StageState, completion *run.StageCompletion) (*run.Stage, error) {
	if err := f.arm.hit("TransitionStage", string(to)); err != nil {
		return nil, err
	}
	f.stageTransitions = append(f.stageTransitions, stageTransition{ID: id, To: to, Completion: completion})
	return &run.Stage{ID: id, State: to}, nil
}

// transitionsFor returns the ordered TransitionStage targets recorded
// for one stage id.
func (f *fakeRuns) transitionsFor(id uuid.UUID) []stageTransition {
	var out []stageTransition
	for _, tr := range f.stageTransitions {
		if tr.ID == id {
			out = append(out, tr)
		}
	}
	return out
}

type fakeArtifacts struct {
	arm     *armory
	created []artifact.CreateParams
	rows    []*artifact.Artifact
	alter   func(*artifact.Artifact) *artifact.Artifact
}

func (f *fakeArtifacts) Create(_ context.Context, p artifact.CreateParams) (*artifact.Artifact, error) {
	if err := f.arm.hit("ArtifactCreate", string(p.Kind)); err != nil {
		return nil, err
	}
	f.created = append(f.created, p)
	row := &artifact.Artifact{ID: uuid.New(), StageID: p.StageID, Kind: p.Kind, Content: p.Content,
		ContentHash: p.ContentHash, SchemaVersion: p.SchemaVersion, CreatedAt: f.arm.now}
	if f.alter != nil {
		row = f.alter(row)
	}
	f.rows = append(f.rows, row)
	return row, nil
}

type fakeAudit struct {
	audit.BaseFake
	arm      *armory
	appended []audit.ChainAppendParams
}

func (f *fakeAudit) AppendChained(_ context.Context, p audit.ChainAppendParams) (*audit.Entry, error) {
	if err := f.arm.hit("AppendChained", p.Category); err != nil {
		return nil, err
	}
	f.appended = append(f.appended, p)
	return &audit.Entry{ID: uuid.New(), Category: p.Category, Timestamp: p.Timestamp}, nil
}

type fakeApprovals struct {
	arm       *armory
	submitted []approval.SubmitParams
	results   []*approval.SubmitResult
	alter     func(*approval.SubmitResult) *approval.SubmitResult
}

func (f *fakeApprovals) Submit(_ context.Context, p approval.SubmitParams) (*approval.SubmitResult, error) {
	if err := f.arm.hit("Submit", string(p.Decision)); err != nil {
		return nil, err
	}
	f.submitted = append(f.submitted, p)
	res := &approval.SubmitResult{Inserted: true, Approval: &approval.Approval{
		ID: uuid.New(), StageID: p.StageID, ApproverSubject: p.ApproverSubject, Decision: p.Decision,
		Surface: p.Surface, Comment: p.Comment, SubmittedAt: f.arm.now,
	}}
	if f.alter != nil {
		res = f.alter(res)
	}
	f.results = append(f.results, res)
	return res, nil
}

type fakes struct {
	arm       *armory
	runs      *fakeRuns
	artifacts *fakeArtifacts
	audit     *fakeAudit
	approvals *fakeApprovals
}

func newFakes(now time.Time) (fakes, devfixtures.Deps) {
	arm := &armory{now: now}
	f := fakes{
		arm:       arm,
		runs:      &fakeRuns{arm: arm},
		artifacts: &fakeArtifacts{arm: arm},
		audit:     &fakeAudit{arm: arm},
		approvals: &fakeApprovals{arm: arm},
	}
	deps := devfixtures.Deps{
		Runs:      f.runs,
		Artifacts: f.artifacts,
		Audit:     f.audit,
		Approvals: f.approvals,
		Now:       func() time.Time { return now },
	}
	return f, deps
}

// The real repositories must satisfy the narrow stores unchanged; the
// fakes must too. A widened store method surfaces here as a compile
// error, not as a pg test failing to build.
var (
	_ devfixtures.RunStore      = run.BaseFake{}
	_ devfixtures.AuditStore    = audit.BaseFake{}
	_ devfixtures.RunStore      = (*fakeRuns)(nil)
	_ devfixtures.ArtifactStore = (*fakeArtifacts)(nil)
	_ devfixtures.AuditStore    = (*fakeAudit)(nil)
	_ devfixtures.ApprovalStore = (*fakeApprovals)(nil)
)

// walkScenario is a hand-built scenario carrying one stage per reachable
// declared state, declared OUT of sequence order so the sequence-order
// create is observable. It borrows grooming-confirm-gate's validated
// workflow spec so Validate admits it.
func walkScenario(t *testing.T) *devfixtures.Scenario {
	t.Helper()
	base := mustLoad(t, "grooming-confirm-gate")
	s := &devfixtures.Scenario{
		Name: "walk",
		Runs: []devfixtures.Run{{
			Key: "r", Repo: "kuhlman-labs/fishhawk", WorkflowID: "backlog_grooming",
			WorkflowSpec: base.Runs[0].WorkflowSpec, TriggerRef: "issue:9", State: "running",
		}},
		Stages: []devfixtures.Stage{
			{Key: "s-failed", Run: "r", Sequence: 6, Type: "review", ExecutorKind: "human", ExecutorRef: "human", State: "failed", FailureCategory: "A", FailureReason: "seeded"},
			{Key: "s-pending", Run: "r", Sequence: 1, Type: "plan", ExecutorKind: "agent", ExecutorRef: "claude-code", State: "pending"},
			{Key: "s-dispatched", Run: "r", Sequence: 2, Type: "plan", ExecutorKind: "agent", ExecutorRef: "claude-code", State: "dispatched"},
			{Key: "s-running", Run: "r", Sequence: 3, Type: "implement", ExecutorKind: "agent", ExecutorRef: "claude-code", State: "running"},
			{Key: "s-succeeded", Run: "r", Sequence: 4, Type: "plan", ExecutorKind: "agent", ExecutorRef: "claude-code", RequiresApproval: true, State: "succeeded"},
			{Key: "s-awaiting", Run: "r", Sequence: 5, Type: "review", ExecutorKind: "human", ExecutorRef: "human", RequiresApproval: true, State: "awaiting_approval"},
		},
	}
	if err := s.Validate(); err != nil {
		t.Fatalf("control: walkScenario does not validate: %v", err)
	}
	return s
}

// TestApply_WalksCanonicalStagePath asserts the EXACT TransitionStage
// sequence Apply records for every reachable declared state, that only
// the failed transition carries a StageCompletion (with the declared
// category and reason), that stages are created in sequence order
// regardless of declaration order, and that the Result maps each handle
// to the id the store minted for it.
func TestApply_WalksCanonicalStagePath(t *testing.T) {
	f, deps := newFakes(time.Date(2026, 1, 1, 10, 59, 59, 0, time.UTC))
	s := walkScenario(t)

	res, err := devfixtures.Apply(context.Background(), deps, s)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if res.Scenario != "walk" {
		t.Errorf("Result.Scenario = %q, want walk", res.Scenario)
	}
	rr, ok := res.Runs["r"]
	if !ok || rr.ID != f.runs.runIDs[0] {
		t.Fatalf("Result.Runs[r] = %+v, want the minted run id %s", rr, f.runs.runIDs[0])
	}

	// Stages created in sequence order 1..6 even though "s-failed" (6)
	// was declared first.
	wantOrder := []string{"s-pending", "s-dispatched", "s-running", "s-succeeded", "s-awaiting", "s-failed"}
	if len(f.runs.createdStages) != len(wantOrder) {
		t.Fatalf("created %d stages, want %d", len(f.runs.createdStages), len(wantOrder))
	}
	for i, key := range wantOrder {
		if f.runs.createdStages[i].Sequence != i+1 {
			t.Errorf("createdStages[%d].Sequence = %d, want %d", i, f.runs.createdStages[i].Sequence, i+1)
		}
		if rr.Stages[key] != f.runs.stageIDs[i] {
			t.Errorf("Result stage %q = %s, want minted id %s (create ordinal %d)", key, rr.Stages[key], f.runs.stageIDs[i], i)
		}
		if f.runs.createdStages[i].RunID != rr.ID {
			t.Errorf("createdStages[%d].RunID = %s, want %s", i, f.runs.createdStages[i].RunID, rr.ID)
		}
	}
	// The create params carry the declared shape verbatim.
	succeededParams := f.runs.createdStages[3]
	if succeededParams.Type != run.StageTypePlan || succeededParams.ExecutorKind != run.ExecutorAgent ||
		succeededParams.ExecutorRef != "claude-code" || !succeededParams.RequiresApproval {
		t.Errorf("s-succeeded create params = %+v, want plan/agent/claude-code/requires_approval", succeededParams)
	}

	walks := map[string][]run.StageState{
		"s-pending":    nil,
		"s-dispatched": {run.StageStateDispatched},
		"s-running":    {run.StageStateDispatched, run.StageStateRunning},
		"s-succeeded":  {run.StageStateDispatched, run.StageStateRunning, run.StageStateSucceeded},
		"s-awaiting":   {run.StageStateDispatched, run.StageStateRunning, run.StageStateAwaitingApproval},
		"s-failed":     {run.StageStateDispatched, run.StageStateRunning, run.StageStateFailed},
	}
	for key, want := range walks {
		got := f.runs.transitionsFor(rr.Stages[key])
		var gotStates []run.StageState
		for _, tr := range got {
			gotStates = append(gotStates, tr.To)
			if tr.To != run.StageStateFailed && tr.Completion != nil {
				t.Errorf("stage %q: transition to %s carried a completion %+v, want nil", key, tr.To, tr.Completion)
			}
		}
		if !reflect.DeepEqual(gotStates, want) {
			t.Errorf("stage %q: TransitionStage sequence = %v, want %v", key, gotStates, want)
		}
	}
	failedWalk := f.runs.transitionsFor(rr.Stages["s-failed"])
	last := failedWalk[len(failedWalk)-1]
	if last.Completion == nil || last.Completion.FailureCategory == nil || *last.Completion.FailureCategory != run.FailureA ||
		last.Completion.FailureReason == nil || *last.Completion.FailureReason != "seeded" {
		t.Errorf("failed transition completion = %+v, want category A reason \"seeded\"", last.Completion)
	}
	// Total transition count pins that no stage received an extra step.
	if got, want := len(f.runs.stageTransitions), 0+1+2+3+3+3; got != want {
		t.Errorf("total TransitionStage calls = %d, want %d", got, want)
	}
}

// TestApply_FailedStageDefaultsReason pins the fallback reason for a
// failed stage declared without failure_reason (Validate only requires
// the category).
func TestApply_FailedStageDefaultsReason(t *testing.T) {
	f, deps := newFakes(time.Now())
	s := walkScenario(t)
	s.Stages = s.Stages[:1] // just s-failed
	s.Stages[0].FailureReason = ""
	if _, err := devfixtures.Apply(context.Background(), deps, s); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	last := f.runs.stageTransitions[len(f.runs.stageTransitions)-1]
	if last.To != run.StageStateFailed || last.Completion == nil || last.Completion.FailureReason == nil || *last.Completion.FailureReason == "" {
		t.Fatalf("failed transition = %+v, want a non-empty default reason", last)
	}
}

// TestApply_WalksCanonicalRunPath asserts the TransitionRun sequence per
// declared run state: pending writes nothing, every terminal state is
// reached THROUGH running.
func TestApply_WalksCanonicalRunPath(t *testing.T) {
	cases := map[string][]run.State{
		"pending":   nil,
		"running":   {run.StateRunning},
		"succeeded": {run.StateRunning, run.StateSucceeded},
		"failed":    {run.StateRunning, run.StateFailed},
		"cancelled": {run.StateRunning, run.StateCancelled},
	}
	for state, want := range cases {
		t.Run(state, func(t *testing.T) {
			f, deps := newFakes(time.Now())
			s := mustLoad(t, "plan-gate-parked")
			s.Runs[0].State = state
			res, err := devfixtures.Apply(context.Background(), deps, s)
			if err != nil {
				t.Fatalf("Apply: %v", err)
			}
			var got []run.State
			for _, tr := range f.runs.runTransitions {
				if tr.ID != res.Runs["parked-run"].ID {
					t.Errorf("TransitionRun on unexpected id %s", tr.ID)
				}
				got = append(got, tr.To)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("TransitionRun sequence = %v, want %v", got, want)
			}
		})
	}
}

// TestApply_RunParams pins what CreateRun receives: an untenanted
// github_issue-triggered run carrying the inline spec bytes, the
// declared trigger ref, and a WorkflowSHA that is the sha256 of the spec.
func TestApply_RunParams(t *testing.T) {
	f, deps := newFakes(time.Now())
	s := mustLoad(t, "trace-upload-target")
	if _, err := devfixtures.Apply(context.Background(), deps, s); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(f.runs.createdRuns) != 1 {
		t.Fatalf("CreateRun calls = %d, want 1", len(f.runs.createdRuns))
	}
	p := f.runs.createdRuns[0]
	sum := sha256.Sum256([]byte(s.Runs[0].WorkflowSpec))
	if p.Repo != "kuhlman-labs/fishhawk" || p.WorkflowID != "feature_change" ||
		p.TriggerSource != run.TriggerGitHubIssue || p.TriggerRef == nil || *p.TriggerRef != "issue:3" ||
		string(p.WorkflowSpec) != s.Runs[0].WorkflowSpec || p.WorkflowSHA != hex.EncodeToString(sum[:]) {
		t.Errorf("CreateRunParams = %+v, want repo/workflow/github_issue/issue:3/spec bytes/sha256(spec)", p)
	}
	if p.InstallationID != nil || p.InstallationRef != nil || p.IdempotencyKey != nil || p.ParentRunID != nil {
		t.Errorf("CreateRunParams carries tenancy/lineage fields it must not: %+v", p)
	}
}

// TestApply_BackdatesAuditRowsByAge pins Timestamp == Now − age for every
// aged row and Timestamp == Now for a row without age, with the stage
// handle resolved to the minted stage id and the actor fields threaded.
// Counterfactual: delete the `now.Add(-age)` subtraction in apply.go →
// every aged row lands at Now → RED.
func TestApply_BackdatesAuditRowsByAge(t *testing.T) {
	now := time.Date(2026, 1, 1, 10, 59, 59, 0, time.UTC)
	f, deps := newFakes(now)
	s := mustLoad(t, "trace-upload-target")
	// One un-aged, stage-less row with no subject so the nil branches
	// are observed alongside the aged rows.
	s.Audit = append(s.Audit, devfixtures.AuditRow{
		Run: "target-run", Category: "run_auto_driven", ActorKind: "agent", Payload: `{}`,
	})
	if err := s.Validate(); err != nil {
		t.Fatalf("control: scenario does not validate: %v", err)
	}

	res, err := devfixtures.Apply(context.Background(), deps, s)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(f.audit.appended) != len(s.Audit) {
		t.Fatalf("AppendChained calls = %d, want %d", len(f.audit.appended), len(s.Audit))
	}
	runID := res.Runs["target-run"].ID
	planID := res.Runs["target-run"].Stages["plan"]
	wantAges := []time.Duration{65 * time.Minute, 2 * time.Hour, 3 * time.Hour, 4 * time.Hour, 0}
	for i, p := range f.audit.appended {
		want := now.Add(-wantAges[i])
		if !p.Timestamp.Equal(want) {
			t.Errorf("audit[%d] Timestamp = %s, want Now−%s = %s", i, p.Timestamp, wantAges[i], want)
		}
		if p.RunID != runID {
			t.Errorf("audit[%d] RunID = %s, want %s", i, p.RunID, runID)
		}
		if p.Category != s.Audit[i].Category {
			t.Errorf("audit[%d] Category = %q, want %q", i, p.Category, s.Audit[i].Category)
		}
		if p.ActorKind == nil || string(*p.ActorKind) != s.Audit[i].ActorKind {
			t.Errorf("audit[%d] ActorKind = %v, want %q", i, p.ActorKind, s.Audit[i].ActorKind)
		}
		if string(p.Payload) != s.Audit[i].Payload {
			t.Errorf("audit[%d] Payload = %s, want %s", i, p.Payload, s.Audit[i].Payload)
		}
	}
	aged := f.audit.appended[0]
	if aged.StageID == nil || *aged.StageID != planID {
		t.Errorf("aged row StageID = %v, want plan stage %s", aged.StageID, planID)
	}
	if aged.ActorSubject == nil || *aged.ActorSubject != "devfixtures" {
		t.Errorf("aged row ActorSubject = %v, want devfixtures", aged.ActorSubject)
	}
	bare := f.audit.appended[4]
	if bare.StageID != nil {
		t.Errorf("stage-less row StageID = %v, want nil", bare.StageID)
	}
	if bare.ActorSubject != nil {
		t.Errorf("subject-less row ActorSubject = %v, want nil", bare.ActorSubject)
	}
}

// TestApply_ArtifactsAndApprovals pins the artifact create params (kind,
// sha256 content hash over the content bytes, schema pointer) and the
// approval submit params (decision, surface, comment pointer) against
// the grooming-confirm-gate scenario, plus the nil branches for an empty
// schema_version and comment.
func TestApply_ArtifactsAndApprovals(t *testing.T) {
	f, deps := newFakes(time.Now())
	s := mustLoad(t, "grooming-confirm-gate")
	s.Artifacts = append(s.Artifacts, devfixtures.Artifact{Key: "bare", Stage: "confirm", Kind: "plan", Content: `{}`})
	s.Approvals = append(s.Approvals, devfixtures.Approval{Stage: "confirm", ApproverSubject: "other", Decision: "reject", Surface: "cli"})
	if err := s.Validate(); err != nil {
		t.Fatalf("control: scenario does not validate: %v", err)
	}

	res, err := devfixtures.Apply(context.Background(), deps, s)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	stages := res.Runs["groom-run"].Stages
	if len(f.artifacts.created) != 2 {
		t.Fatalf("artifact Create calls = %d, want 2", len(f.artifacts.created))
	}
	report := f.artifacts.created[0]
	sum := sha256.Sum256([]byte(s.Artifacts[0].Content))
	if report.StageID != stages["groom"] || report.Kind != artifact.KindGroomingReport ||
		report.SchemaVersion == nil || *report.SchemaVersion != "grooming_report_v1" ||
		string(report.Content) != s.Artifacts[0].Content || report.ContentHash != hex.EncodeToString(sum[:]) {
		t.Errorf("report artifact params = %+v, want groom stage / grooming_report / grooming_report_v1 / sha256(content)", report)
	}
	if bare := f.artifacts.created[1]; bare.StageID != stages["confirm"] || bare.SchemaVersion != nil {
		t.Errorf("bare artifact params = %+v, want confirm stage with nil SchemaVersion", bare)
	}

	if len(f.approvals.submitted) != 2 {
		t.Fatalf("approval Submit calls = %d, want 2", len(f.approvals.submitted))
	}
	first := f.approvals.submitted[0]
	if first.StageID != stages["groom"] || first.ApproverSubject != "fixture-operator" ||
		first.Decision != approval.DecisionApprove || first.Surface != approval.SurfaceAPI ||
		first.Comment == nil || *first.Comment != s.Approvals[0].Comment {
		t.Errorf("first approval params = %+v, want groom / fixture-operator / approve / api / comment", first)
	}
	second := f.approvals.submitted[1]
	if second.StageID != stages["confirm"] || second.Decision != approval.DecisionReject ||
		second.Surface != approval.SurfaceCLI || second.Comment != nil {
		t.Errorf("second approval params = %+v, want confirm / reject / cli / nil comment", second)
	}
}

// TestApply_ErrorBranches arms every store call Apply makes to fail and
// asserts the returned error wraps the armed sentinel AND names the
// handle (or index) being materialized. The Deps/scenario refusals that
// precede any write are in the same table so the whole fail-closed
// surface is enumerated in one place.
func TestApply_ErrorBranches(t *testing.T) {
	type tc struct {
		name     string
		deps     func(devfixtures.Deps) devfixtures.Deps
		scenario func(t *testing.T) *devfixtures.Scenario
		arm      string
		call     int
		wantSub  []string
		wantArm  bool
		wantNone bool // no store call at all must have been recorded
	}
	ident := func(d devfixtures.Deps) devfixtures.Deps { return d }
	grooming := func(t *testing.T) *devfixtures.Scenario {
		return goodScenario(t) // grooming-confirm-gate + one aged audit row
	}
	cases := []tc{
		{name: "nil Runs", deps: func(d devfixtures.Deps) devfixtures.Deps { d.Runs = nil; return d }, scenario: grooming, wantSub: []string{"Deps.Runs is nil"}, wantNone: true},
		{name: "nil Artifacts", deps: func(d devfixtures.Deps) devfixtures.Deps { d.Artifacts = nil; return d }, scenario: grooming, wantSub: []string{"Deps.Artifacts is nil"}, wantNone: true},
		{name: "nil Audit", deps: func(d devfixtures.Deps) devfixtures.Deps { d.Audit = nil; return d }, scenario: grooming, wantSub: []string{"Deps.Audit is nil"}, wantNone: true},
		{name: "nil Approvals", deps: func(d devfixtures.Deps) devfixtures.Deps { d.Approvals = nil; return d }, scenario: grooming, wantSub: []string{"Deps.Approvals is nil"}, wantNone: true},
		{name: "nil scenario", deps: ident, scenario: func(*testing.T) *devfixtures.Scenario { return nil }, wantSub: []string{"nil scenario"}, wantNone: true},
		{name: "invalid scenario refused before any write", deps: ident, scenario: func(t *testing.T) *devfixtures.Scenario {
			s := grooming(t)
			s.Stages[1].Run = "ghost-run"
			return s
		}, wantSub: []string{`scenario "grooming-confirm-gate"`, `stage "confirm"`, `unknown run handle "ghost-run"`}, wantNone: true},
		{name: "CreateRun fails", deps: ident, scenario: grooming, arm: "CreateRun", call: 1, wantSub: []string{`run "groom-run"`, "create"}, wantArm: true},
		{name: "TransitionRun fails", deps: ident, scenario: grooming, arm: "TransitionRun", call: 1, wantSub: []string{`run "groom-run"`, "transition to running"}, wantArm: true},
		{name: "CreateStage fails on second stage", deps: ident, scenario: grooming, arm: "CreateStage", call: 2, wantSub: []string{`stage "confirm"`, "create"}, wantArm: true},
		{name: "TransitionStage fails on first stage's terminal step", deps: ident, scenario: grooming, arm: "TransitionStage", call: 3, wantSub: []string{`stage "groom"`, "transition to succeeded"}, wantArm: true},
		{name: "TransitionStage fails on second stage's park", deps: ident, scenario: grooming, arm: "TransitionStage", call: 6, wantSub: []string{`stage "confirm"`, "transition to awaiting_approval"}, wantArm: true},
		{name: "artifact Create fails", deps: ident, scenario: grooming, arm: "ArtifactCreate", call: 1, wantSub: []string{`artifact "report"`}, wantArm: true},
		{name: "approval Submit fails", deps: ident, scenario: grooming, arm: "Submit", call: 1, wantSub: []string{"approvals[0]", `stage "groom"`}, wantArm: true},
		{name: "AppendChained fails", deps: ident, scenario: grooming, arm: "AppendChained", call: 1, wantSub: []string{"audit[0]", "cost_recorded", `run "groom-run"`}, wantArm: true},
		{name: "AppendChained fails on the fourth baseline row", deps: ident, scenario: func(t *testing.T) *devfixtures.Scenario { return mustLoad(t, "trace-upload-target") }, arm: "AppendChained", call: 4, wantSub: []string{"audit[3]", "cost_recorded", `run "target-run"`}, wantArm: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, deps := newFakes(time.Now())
			f.arm.failMethod, f.arm.failCall = c.arm, c.call
			deps = c.deps(deps)
			res, err := devfixtures.Apply(context.Background(), deps, c.scenario(t))
			if err == nil {
				t.Fatalf("Apply succeeded, want an error; result %+v", res)
			}
			if res.Runs != nil {
				t.Errorf("failed Apply returned a populated Result %+v, want zero", res)
			}
			for _, sub := range c.wantSub {
				if !strings.Contains(err.Error(), sub) {
					t.Errorf("error %q does not contain %q", err, sub)
				}
			}
			if c.wantArm && !errors.Is(err, errArmed) {
				t.Errorf("error %q does not wrap the armed sentinel", err)
			}
			if c.wantNone && len(f.arm.counts) != 0 {
				t.Errorf("a pre-write refusal still reached the stores: %v", f.arm.counts)
			}
		})
	}
}

// TestApply_DefaultsClock pins the nil-Now branch: with Deps.Now unset a
// row without age is dated close to wall-clock now, not the zero time.
func TestApply_DefaultsClock(t *testing.T) {
	f, deps := newFakes(time.Time{})
	deps.Now = nil
	s := mustLoad(t, "trace-upload-target")
	before := time.Now()
	if _, err := devfixtures.Apply(context.Background(), deps, s); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	after := time.Now()
	// The 1h5m row must land at wall-clock-now − 1h5m, bracketed by the
	// call window.
	got := f.audit.appended[0].Timestamp
	if got.Before(before.Add(-65*time.Minute)) || got.After(after.Add(-65*time.Minute)) {
		t.Errorf("Timestamp with nil Now = %s, want within [%s, %s]", got, before.Add(-65*time.Minute), after.Add(-65*time.Minute))
	}
}

// TestApplier_LoadsByCatalogName pins the name-keyed wrapper the dev
// route consumes: Names/Describe mirror the catalog, Apply on a known
// name materializes it (Result.Scenario echoes the name), and an unknown
// name wraps ErrUnknownScenario naming the known set WITHOUT touching a
// store.
func TestApplier_LoadsByCatalogName(t *testing.T) {
	f, deps := newFakes(time.Now())
	a := devfixtures.NewApplier(deps)

	if !reflect.DeepEqual(a.Names(), catalog.Names()) {
		t.Errorf("Names() = %v, want catalog %v", a.Names(), catalog.Names())
	}
	for _, n := range catalog.Names() {
		if a.Describe(n) != catalog.Description(n) || a.Describe(n) == "" {
			t.Errorf("Describe(%q) = %q, want catalog description", n, a.Describe(n))
		}
	}
	if a.Describe("nope") != "" {
		t.Errorf("Describe(nope) = %q, want empty", a.Describe("nope"))
	}

	_, err := a.Apply(context.Background(), "not-a-scenario")
	if !errors.Is(err, devfixtures.ErrUnknownScenario) {
		t.Fatalf("Apply(unknown) error = %v, want ErrUnknownScenario", err)
	}
	for _, n := range catalog.Names() {
		if !strings.Contains(err.Error(), n) {
			t.Errorf("unknown-name error %q does not list %q", err, n)
		}
	}
	if len(f.arm.counts) != 0 {
		t.Errorf("unknown name reached the stores: %v", f.arm.counts)
	}

	res, err := a.Apply(context.Background(), "plan-gate-parked")
	if err != nil {
		t.Fatalf("Apply(plan-gate-parked): %v", err)
	}
	if res.Scenario != "plan-gate-parked" || len(res.Runs) != 1 || len(res.Runs["parked-run"].Stages) != 1 {
		t.Errorf("Result = %+v, want scenario plan-gate-parked with one run carrying one stage", res)
	}
	if len(f.artifacts.created) != 1 || f.artifacts.created[0].Kind != artifact.KindPlan {
		t.Errorf("artifacts created = %+v, want one plan artifact", f.artifacts.created)
	}
}

const seedName = "plan-defect-ready"
const seedGuides = "backend/internal/devfixtures/README.md and docs/acceptance-preview.md"

func previewOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func previewObject(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var obj map[string]any
	previewOK(t, json.Unmarshal(raw, &obj))
	return obj
}

func TestPlanDefectSeedHintMembership(t *testing.T) {
	for _, name := range []string{seedName, seedName + "-extra", "x" + seedName} {
		t.Run(name, func(t *testing.T) {
			v := plan.Verification{AcceptanceCriteria: []plan.AcceptanceCriterion{{
				ID: "read", Statement: "A live MCP client reads the seeded run.",
				Source: plan.CriterionSourceExplicit, SourceRef: "#6241", VerifyHint: "POST /v0/dev/fixtures to seed " + name + ", then read the run.",
			}}}
			undecidable := slices.ContainsFunc(plan.EvaluateAcceptanceCriteria(v), func(f plan.AcceptanceFinding) bool { return f.Rule == plan.RuleUndecidableCriterion })
			if undecidable != (name != seedName) || catalog.Known(name) != (name == seedName) {
				t.Fatalf("seed hint %q undecidable=%v, check %s", name, undecidable, seedGuides)
			}
		})
	}
}

func TestPlanDefectReadyShape(t *testing.T) {
	s := mustLoad(t, seedName)
	want := map[string]string{
		"plan": "target-run/plan/succeeded", "implement": "target-run/implement/running",
		"review": "review-run/review/running", "ungated-plan": "gateless-run/plan/succeeded",
		"ungated-implement": "gateless-run/implement/running",
	}
	vote := devfixtures.Approval{Stage: "plan", ApproverSubject: "github:preview-reviewer", Decision: "approve", Surface: "api"}
	if len(s.Runs) != 3 || len(s.Stages) != len(want) || len(s.Artifacts) != 2 || len(s.Audit) != 0 ||
		!slices.Equal(s.Approvals, []devfixtures.Approval{vote}) {
		t.Fatal("wrong declaration counts or vote, check " + seedGuides)
	}
	for _, r := range s.Runs {
		doc, err := spec.ParseBytes([]byte(r.WorkflowSpec))
		previewOK(t, err)
		stages := doc.Workflows[r.WorkflowID].Stages
		if doc.Version != "2" || r.WorkflowID != "feature_change" || r.State != "running" {
			t.Fatal("expected running v2 feature_change, check " + seedGuides)
		}
		n := 0
		for _, st := range s.Stages {
			if st.Run != r.Key {
				continue
			}
			n++
			if want[st.Key] != r.Key+"/"+st.Type+"/"+st.State || st.ExecutorKind != "agent" || st.RequiresApproval != (st.Key == "plan") || st.Sequence < 1 || st.Sequence > len(stages) {
				t.Fatalf("wrong stage %q, check %s", st.Key, seedGuides)
			}
			delete(want, st.Key)
			ws := stages[st.Sequence-1]
			if ws.ID != st.Type || string(ws.Type) != st.Type || ws.Executor.Agent != st.ExecutorRef {
				t.Fatal("stage differs from cached workflow, check " + seedGuides)
			}
			if st.RequiresApproval {
				if len(ws.Gates) != 1 || ws.Gates[0].Type != spec.GateTypeApproval || !reflect.DeepEqual(ws.Gates[0].Approvals, &spec.Approvals{Count: new(1), Not: []string{"agent"}}) {
					t.Fatal("missing one-human gate, check " + seedGuides)
				}
			} else if len(ws.Gates) != 0 {
				t.Fatal("unexpected gate, check " + seedGuides)
			}
		}
		if n != len(stages) {
			t.Fatal("workflow stage count differs, check " + seedGuides)
		}
	}
	for i, a := range s.Artifacts {
		p, err := plan.Parse([]byte(a.Content))
		previewOK(t, err)
		c := p.Verification.AcceptanceCriteria
		if a.Stage != []string{"plan", "ungated-plan"}[i] || a.Kind != "plan" || a.SchemaVersion != "standard_v1" || a.Content != s.Artifacts[0].Content ||
			len(p.Approach) != 1 || p.Approach[0].Step != 1 || len(c) != 1 || c[0].ID != "run-readable" || c[0].SkipExpected {
			t.Fatal("missing live plan target, check " + seedGuides)
		}
	}
}

// Each row names a store call, its fault selector and the required error context.
// Sequence ties retain declaration order, so both plans finish before either implement.
var seedCalls = []struct{ name, call, handle, detail string }{
	{"create-run", "CreateRun github_issue", "target-run", "create"},
	{"transition-run", "TransitionRun running", "target-run", "running"},
	{"review/create-run", "CreateRun github_issue", "review-run", "create"},
	{"review/transition-run", "TransitionRun running", "review-run", "running"},
	{"ungated/create-run", "CreateRun github_issue", "gateless-run", "create"},
	{"ungated/transition-run", "TransitionRun running", "gateless-run", "running"},
	{"create-stage", "CreateStage plan", "plan", "create"},
	{"dispatch", "TransitionStage dispatched", "plan", "dispatched"},
	{"start", "TransitionStage running", "plan", "running"},
	{"artifact", "ArtifactCreate plan", "plan", "approved"},
	{"generated", "AppendChained plan_generated", "plan", "plan_generated"},
	{"park", "TransitionStage awaiting_approval", "plan", "awaiting_approval"},
	{"submit", "Submit approve", "plan", "submit approval"},
	{"approval-audit", "AppendChained approval_submitted", "plan", "approval_submitted"},
	{"succeed", "TransitionStage succeeded", "plan", "succeeded"},
	{"review/create-stage", "CreateStage review", "review", "create"},
	{"review/dispatch", "TransitionStage dispatched", "review", "dispatched"},
	{"review/start", "TransitionStage running", "review", "running"},
	{"ungated/create-stage", "CreateStage plan", "ungated-plan", "create"},
	{"ungated/dispatch", "TransitionStage dispatched", "ungated-plan", "dispatched"},
	{"ungated/start", "TransitionStage running", "ungated-plan", "running"},
	{"ungated/artifact", "ArtifactCreate plan", "ungated-plan", "ungated"},
	{"ungated/generated", "AppendChained plan_generated", "ungated-plan", "plan_generated"},
	{"ungated/succeed", "TransitionStage succeeded", "ungated-plan", "succeeded"},
	{"implement/create-stage", "CreateStage implement", "implement", "create"},
	{"implement/dispatch", "TransitionStage dispatched", "implement", "dispatched"},
	{"implement/start", "TransitionStage running", "implement", "running"},
	{"ungated/implement/create-stage", "CreateStage implement", "ungated-implement", "create"},
	{"ungated/implement/dispatch", "TransitionStage dispatched", "ungated-implement", "dispatched"},
	{"ungated/implement/start", "TransitionStage running", "ungated-implement", "running"},
}

func checkSeedCalls(t *testing.T, f fakes, stop string) {
	t.Helper()
	var want []string
	for _, op := range seedCalls {
		want = append(want, op.call)
		if op.name == stop {
			break
		}
	}
	if !slices.Equal(f.arm.trace, want) {
		t.Fatalf("wrong store order through %q: got %v, want %v", stop, f.arm.trace, want)
	}
}

func TestApply_PlanDefectReadyFaults(t *testing.T) {
	counts := map[string]int{}
	for _, op := range seedCalls {
		method, _, _ := strings.Cut(op.call, " ")
		counts[method]++
		t.Run(op.name, func(t *testing.T) {
			f, deps := newFakes(time.Now())
			f.arm.failMethod, f.arm.failCall = method, counts[method]
			got, err := devfixtures.NewApplier(deps).Apply(t.Context(), seedName)
			if !errors.Is(err, errArmed) || got.Runs != nil || !strings.Contains(err.Error(), fmt.Sprintf("%q", op.handle)) || !strings.Contains(err.Error(), op.detail) {
				t.Fatalf("expected contextual abort at %s, got %v", op.name, err)
			}
			checkSeedCalls(t, f, op.name)
		})
	}
	for _, tc := range []struct{ name, stop, reason string }{
		{"nil-artifact", "artifact", "missing or mismatched artifact"},
		{"zero-artifact", "artifact", "missing or mismatched artifact"},
		{"wrong-artifact-stage", "artifact", "missing or mismatched artifact"},
		{"nil-result", "submit", "missing inserted vote"},
		{"not-inserted", "submit", "missing inserted vote"},
		{"nil-row", "submit", "missing inserted vote"},
		{"zero-vote", "submit", "inconsistent returned vote"},
		{"wrong-stage", "submit", "inconsistent returned vote"},
		{"wrong-subject", "submit", "inconsistent returned vote"},
		{"wrong-decision", "submit", "inconsistent returned vote"},
		{"wrong-surface", "submit", "inconsistent returned vote"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, deps := newFakes(time.Now())
			f.artifacts.alter = func(a *artifact.Artifact) *artifact.Artifact {
				switch tc.name {
				case "nil-artifact":
					return nil
				case "zero-artifact":
					a.ID = uuid.Nil
				case "wrong-artifact-stage":
					a.StageID = uuid.New()
				}
				return a
			}
			f.approvals.alter = func(v *approval.SubmitResult) *approval.SubmitResult {
				switch tc.name {
				case "nil-result":
					return nil
				case "not-inserted":
					v.Inserted = false
				case "nil-row":
					v.Approval = nil
				case "zero-vote":
					v.Approval.ID = uuid.Nil
				case "wrong-stage":
					v.Approval.StageID = uuid.New()
				case "wrong-subject":
					v.Approval.ApproverSubject = "github:other"
				case "wrong-decision":
					v.Approval.Decision = "reject"
				case "wrong-surface":
					v.Approval.Surface = "cli"
				}
				return v
			}
			res, err := devfixtures.NewApplier(deps).Apply(t.Context(), seedName)
			if err == nil || res.Runs != nil || !strings.Contains(err.Error(), tc.reason) || !strings.Contains(err.Error(), `stage "plan"`) {
				t.Fatalf("expected plan abort for %s, got %v", tc.name, err)
			}
			checkSeedCalls(t, f, tc.stop)
		})
	}
}

// Check the same evidence on both sides of JSONB normalization.
func checkSeedEvidence(t *testing.T, rr devfixtures.RunResult, decl devfixtures.Artifact, a *artifact.Artifact, votes []*approval.Approval, events []audit.ChainAppendParams) {
	t.Helper()
	id := rr.Stages[decl.Stage]
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(decl.Content)))
	if id == uuid.Nil || a.ID == uuid.Nil || a.StageID != id || a.Kind != artifact.KindPlan || a.SchemaVersion == nil || *a.SchemaVersion != "standard_v1" || a.ContentHash != hash ||
		!reflect.DeepEqual(previewObject(t, a.Content), previewObject(t, []byte(decl.Content))) {
		t.Fatal("artifact differs from declared upload")
	}
	if len(events) != 1+len(votes) || len(votes) > 1 || (len(votes) == 1) != (decl.Stage == "plan") {
		t.Fatal("wrong generation or vote count")
	}
	for _, e := range events {
		if e.RunID != rr.ID || e.StageID == nil || *e.StageID != id || e.ActorKind == nil || e.Timestamp.IsZero() {
			t.Fatal("wrong plan event envelope")
		}
	}
	g := events[0]
	want := map[string]any{"run_id": rr.ID.String(), "stage_id": id.String(), "artifact_id": a.ID.String(),
		"content_hash": hash, "schema_version": "standard_v1", "size_bytes": float64(len(decl.Content))}
	if g.Category != "plan_generated" || *g.ActorKind != audit.ActorSystem || g.ActorSubject != nil || !reflect.DeepEqual(previewObject(t, g.Payload), want) {
		t.Fatal("plan_generated differs from uploaded bytes or fresh IDs")
	}
	if len(votes) == 0 {
		return
	}
	v, e := votes[0], events[1]
	if v.ID == uuid.Nil || v.StageID != id || v.Decision != "approve" || v.Surface != "api" || v.ApproverSubject != "github:preview-reviewer" || !a.CreatedAt.Before(v.SubmittedAt) {
		t.Fatal("wrong inserted vote or submission order")
	}
	who := map[string]any{"provider": "github", "subject": v.ApproverSubject}
	want = map[string]any{
		"stage_id": v.StageID.String(), "decision": string(v.Decision), "surface": string(v.Surface), "approver": v.ApproverSubject,
		"channel": "api", "identity": who, "predicate_snapshot": map[string]any{
			"channel": "api", "identity": who, "submitter_class": "eligible", "count_required": float64(1), "count_eligible": float64(1), "quorum_reached": true,
		},
	}
	if e.Category != "approval_submitted" || *e.ActorKind != audit.ActorUser || e.ActorSubject == nil || *e.ActorSubject != v.ApproverSubject || !reflect.DeepEqual(previewObject(t, e.Payload), want) {
		t.Fatal("approval_submitted differs from inserted API decision")
	}
}

func TestApply_PlanDefectReadyApprovalOrder(t *testing.T) {
	s := mustLoad(t, seedName)
	for _, name := range []string{"interleaved", "ungated"} {
		t.Run(name, func(t *testing.T) {
			f, deps := newFakes(time.Now())
			res, err := devfixtures.Apply(t.Context(), deps, s)
			previewOK(t, err)
			checkSeedCalls(t, f, "")
			if len(f.artifacts.rows) != 2 || len(f.approvals.results) != 1 || !f.approvals.results[0].Inserted || len(f.audit.appended) != 3 {
				t.Fatal("declaration missing or applied twice")
			}
			for i, a := range f.artifacts.created {
				if string(a.Content) != s.Artifacts[i].Content {
					t.Fatal("upload bytes changed")
				}
			}
			if name == "ungated" {
				checkSeedEvidence(t, res.Runs["gateless-run"], s.Artifacts[1], f.artifacts.rows[1], nil, f.audit.appended[2:])
			} else {
				checkSeedEvidence(t, res.Runs["target-run"], s.Artifacts[0], f.artifacts.rows[0], []*approval.Approval{f.approvals.results[0].Approval}, f.audit.appended[:2])
			}
			for key, rr := range res.Runs {
				for h, id := range rr.Stages {
					var states []run.StageState
					for _, tr := range f.runs.transitionsFor(id) {
						states = append(states, tr.To)
					}
					want := []run.StageState{run.StageStateDispatched, run.StageStateRunning}
					if h == "plan" {
						want = append(want, run.StageStateAwaitingApproval)
					}
					if strings.HasSuffix(h, "plan") {
						want = append(want, run.StageStateSucceeded)
					}
					if !slices.Equal(states, want) {
						t.Fatalf("%s/%s transitions %v", key, h, states)
					}
				}
			}
		})
	}
	t.Run("existing", func(t *testing.T) {
		for _, name := range catalog.Names() {
			decl := mustLoad(t, name)
			if name == seedName {
				decl.Name = ""
			} // identical rows without the opt-in
			f, deps := newFakes(time.Now())
			_, err := devfixtures.Apply(t.Context(), deps, decl)
			previewOK(t, err)
			var want []string
			for _, a := range decl.Artifacts {
				want = append(want, "ArtifactCreate "+a.Kind)
			}
			for _, v := range decl.Approvals {
				want = append(want, "Submit "+v.Decision)
			}
			for _, e := range decl.Audit {
				want = append(want, "AppendChained "+e.Category)
			}
			if len(f.audit.appended) != len(decl.Audit) || len(f.artifacts.created) != len(decl.Artifacts) || len(f.approvals.submitted) != len(decl.Approvals) ||
				!slices.Equal(f.arm.trace[len(f.arm.trace)-len(want):], want) {
				t.Fatalf("%s lost the ordinary post-stage batches", name)
			}
		}
	})
	t.Run("ordinary", func(t *testing.T) {
		repos := newPGRepos(pgtest.NewPool(t))
		unnamed := *s
		unnamed.Name = ""
		res, err := devfixtures.Apply(t.Context(), repos.deps(time.Now), &unnamed)
		previewOK(t, err)
		rr := res.Runs["target-run"]
		rows, err := repos.audit.ListForRun(t.Context(), rr.ID)
		previewOK(t, err)
		arts, err := repos.artifacts.ListForStage(t.Context(), rr.Stages["plan"])
		previewOK(t, err)
		impl := stagesByKey(t, repos, rr)["implement"]
		if len(rows) != 0 || len(arts) != 1 || !impl.DispatchedAt.Before(arts[0].CreatedAt) {
			t.Fatal("ordinary walk acquired interleaved plan evidence")
		}
	})
	t.Run("twice", func(t *testing.T) {
		repos := newPGRepos(pgtest.NewPool(t))
		seen := map[uuid.UUID]bool{}
		fresh := func(id uuid.UUID) {
			t.Helper()
			if id == uuid.Nil || seen[id] {
				t.Fatal("missing or reused ID")
			}
			seen[id] = true
		}
		for range 2 {
			res, err := devfixtures.Apply(t.Context(), repos.deps(time.Now), s)
			previewOK(t, err)
			for _, r := range s.Runs {
				rr := res.Runs[r.Key]
				fresh(rr.ID)
				row, err := repos.runs.GetRun(t.Context(), rr.ID)
				previewOK(t, err)
				if row.AccountID != "" || row.State != run.StateRunning || row.WorkflowID != r.WorkflowID || string(row.WorkflowSpec) != r.WorkflowSpec {
					t.Fatal("wrong stored run or cached workflow")
				}
				stages := stagesByKey(t, repos, rr)
				for _, decl := range s.Stages {
					if decl.Run != r.Key {
						continue
					}
					st := stages[decl.Key]
					if st == nil || st.RunID != rr.ID || st.Sequence != decl.Sequence || string(st.Type) != decl.Type || string(st.State) != decl.State ||
						st.RequiresApproval != decl.RequiresApproval || st.ExecutorKind != run.ExecutorAgent || run.StageAttemptToken(st.DispatchedAt) == "" {
						t.Fatalf("wrong stored stage %s", decl.Key)
					}
					fresh(st.ID)
				}
				entries, err := repos.audit.ListForRun(t.Context(), rr.ID)
				previewOK(t, err)
				var events []audit.ChainAppendParams
				for i, e := range entries {
					fresh(e.ID)
					if e.RunID == nil || i > 0 && (e.Sequence <= entries[i-1].Sequence || e.PrevHash == nil || *e.PrevHash != entries[i-1].EntryHash) {
						t.Fatal("unlinked plan history")
					}
					events = append(events, audit.ChainAppendParams{RunID: *e.RunID, StageID: e.StageID, Timestamp: e.Timestamp, Category: e.Category, ActorKind: e.ActorKind, ActorSubject: e.ActorSubject, Payload: e.Payload})
				}
				if r.Key == "review-run" {
					if len(events) != 0 || len(stages) != 1 {
						t.Fatal("review control acquired plan history")
					}
					continue
				}
				a, impl := s.Artifacts[0], stages["implement"]
				if r.Key == "gateless-run" {
					a, impl = s.Artifacts[1], stages["ungated-implement"]
				}
				gate := stages[a.Stage]
				arts, err := repos.artifacts.ListForStage(t.Context(), gate.ID)
				previewOK(t, err)
				votes, err := repos.approvals.ListForStage(t.Context(), gate.ID)
				previewOK(t, err)
				if len(arts) != 1 || !gate.DispatchedAt.Before(arts[0].CreatedAt) || !arts[0].CreatedAt.Before(*impl.DispatchedAt) {
					t.Fatal("wrong upload epoch")
				}
				fresh(arts[0].ID)
				for _, v := range votes {
					fresh(v.ID)
					if !v.SubmittedAt.Before(*impl.DispatchedAt) {
						t.Fatal("implement dispatched before vote")
					}
				}
				checkSeedEvidence(t, rr, a, arts[0], votes, events)
			}
		}
		if !reflect.DeepEqual(s, mustLoad(t, seedName)) {
			t.Fatal("Apply changed its input")
		}
	})
}

// The forge is available for real gate decisions. Reporting must rely on
// those recorded decisions even when the workflow requires membership.
type seedForge struct {
	identity.NoOpIdentityProvider
	reads atomic.Int32
}

func (f *seedForge) ResolveMembership(_ context.Context, ref, subject string) (bool, error) {
	f.reads.Add(1)
	return ref == "preview/leads" && strings.HasPrefix(subject, "github:"), nil
}

type previewDB struct {
	pgRepos
	pool  *pgxpool.Pool
	cfg   server.Config
	dev   *httptest.Server
	forge *seedForge
}

func setupPreviewDB(t *testing.T) *previewDB {
	t.Helper()
	pool := pgtest.NewPool(t)
	r := newPGRepos(pool)
	f := new(seedForge)
	cfg := server.Config{
		Addr: "127.0.0.1:0", Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		DevFixtures: devfixtures.NewApplier(r.deps(time.Now)), RunRepo: r.runs, AuditRepo: r.audit,
		ArtifactRepo: r.artifacts, ApprovalRepo: r.approvals, SigningRepo: signing.NewPostgresRepository(pool),
		AuthRepo: auth.NewPostgresRepository(pool), APITokenRepo: apitoken.NewPostgresRepository(pool),
		MCPTokenRepo: mcptoken.NewPostgresRepository(pool), ScopeAmendmentRepo: scopeamendment.NewPostgresRepository(pool),
		IdentityProvider: f,
	}
	dev := httptest.NewServer(server.New(cfg).Handler())
	t.Cleanup(dev.Close)
	return &previewDB{pgRepos: r, pool: pool, dev: dev, cfg: cfg, forge: f}
}

const previewReport = `{"step":1,"criterion_id":"run-readable","assumption":"The example exists","remedy":"contract","evidence":[{"kind":"path","path":"README.md","start_line":1,"end_line":1,"lines":"Widget"}]}`

func runURL(id uuid.UUID) string { return "/v0/runs/" + id.String() }

// Never include request credentials, response bodies or report data in failures.
func (p *previewDB) request(t *testing.T, path, body, header, value string, status int, code string, more ...string) []byte {
	t.Helper()
	method := "GET"
	if body != "" {
		method = "POST"
	}
	req, err := http.NewRequestWithContext(t.Context(), method, p.dev.URL+path, strings.NewReader(body))
	previewOK(t, err)
	req.Header.Set("Content-Type", "application/json")
	if header != "" {
		req.Header.Set(header, value)
	}
	for i := 0; i < len(more); i += 2 {
		req.Header.Set(more[i], more[i+1])
	}
	resp, err := p.dev.Client().Do(req)
	if err != nil {
		t.Fatalf("loopback request failed: %s %s", method, path)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	previewOK(t, err)
	checkPreviewResponse(t, path, data, resp.StatusCode, status, code)
	return data
}

func checkPreviewResponse(t *testing.T, path string, data []byte, got, status int, code string) {
	t.Helper()
	var out struct{ Error struct{ Code string } }
	if got != status || json.Unmarshal(data, &out) != nil || out.Error.Code != code {
		t.Fatalf("%s HTTP %d %s, want %d %s", path, got, out.Error.Code, status, code)
	}
	if status >= 400 && (bytes.Contains(data, []byte(`"sequence"`)) || bytes.Contains(data, []byte("The example exists")) || bytes.Contains(data, []byte("fhm_"))) {
		t.Fatal("refusal disclosed receipt, report or credential")
	}
}

func (p *previewDB) seed(t *testing.T, name, key string) devfixtures.RunResult {
	t.Helper()
	var res devfixtures.Result
	raw := p.request(t, "/v0/dev/fixtures", `{"scenario":"`+name+`"}`, "", "", 201, "")
	previewOK(t, json.Unmarshal(raw, &res))
	if res.Scenario != name || res.Runs[key].ID == uuid.Nil {
		t.Fatal("missing seeded run")
	}
	return res.Runs[key]
}

func (p *previewDB) signed(t *testing.T, id uuid.UUID, route, body string, status int, code string, more ...string) []byte {
	t.Helper()
	var key struct {
		Private string `json:"private_key"`
	}
	var sig struct{ Signature string }
	previewOK(t, json.Unmarshal(p.request(t, runURL(id)+"/signing-key", "{}", "", "", 201, ""), &key))
	previewOK(t, json.Unmarshal(p.request(t, "/v0/dev/sign", body, "X-Fishhawk-Dev-Private-Key", key.Private, 200, ""), &sig))
	return p.request(t, runURL(id)+route, body, "X-Fishhawk-Signature", sig.Signature, status, code, more...)
}

func (p *previewDB) binding(t *testing.T, rr devfixtures.RunResult, key string) mcptoken.Binding {
	t.Helper()
	id := rr.Stages[key]
	var stage struct {
		ID           uuid.UUID
		RunID        uuid.UUID `json:"run_id"`
		Type, State  string
		DispatchedAt *time.Time `json:"dispatched_at"`
	}
	previewOK(t, json.Unmarshal(p.request(t, "/v0/stages/"+id.String(), "", "", "", 200, ""), &stage))
	state := "running"
	if key == "plan" {
		state = "dispatched"
	}
	if stage.ID != id || stage.RunID != rr.ID || stage.Type != strings.TrimPrefix(key, "ungated-") || stage.State != state || stage.DispatchedAt == nil || stage.DispatchedAt.IsZero() {
		t.Fatal("stage lookup did not identify the executing attempt")
	}
	return mcptoken.Binding{StageID: id, StageAttempt: stage.DispatchedAt.UTC().Format(time.RFC3339Nano), BaseSHA: "0123456789abcdef0123456789abcdef01234567"}
}

func mintBody(b mcptoken.Binding) string {
	return fmt.Sprintf(`{"stage_id":%q,"stage_attempt":%q,"base_sha":%q}`, b.StageID, b.StageAttempt, b.BaseSHA)
}

func (p *previewDB) checkGrant(t *testing.T, id, tokenID uuid.UUID, b *mcptoken.Binding, bearer, ordinaryScope string) {
	t.Helper()
	tok, err := p.cfg.MCPTokenRepo.Authenticate(t.Context(), bearer)
	previewOK(t, err)
	if tok.ID != tokenID || tok.RunID != id || !reflect.DeepEqual(tok.Binding, b) ||
		!slices.Contains(tok.Scopes, "mcp:read") || !slices.Contains(tok.Scopes, ordinaryScope) ||
		slices.Contains(tok.Scopes, "write:plan-defects") != (b != nil) {
		t.Fatal("authenticated grants or attempt differ from signed mint")
	}
}

func (p *previewDB) mint(t *testing.T, id uuid.UUID, b *mcptoken.Binding) string {
	t.Helper()
	body, scope := "{}", "write:messages"
	if b != nil {
		body, scope = mintBody(*b), "write:scope-amendments"
	}
	var reply struct {
		Token string
		ID    uuid.UUID `json:"token_id"`
	}
	previewOK(t, json.Unmarshal(p.signed(t, id, "/mcp-token", body, 201, ""), &reply))
	p.checkGrant(t, id, reply.ID, b, reply.Token, scope)
	return reply.Token
}

func (p *previewDB) refuseMint(t *testing.T, id uuid.UUID, b mcptoken.Binding) {
	t.Helper()
	counts := func() [2]int {
		var n [2]int
		previewOK(t, p.pool.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM mcp_tokens WHERE run_id=$1),
			(SELECT count(*) FROM audit_entries WHERE run_id=$1 AND category='mcp_token_issued')`, id).Scan(&n[0], &n[1]))
		return n
	}
	before := counts()
	p.signed(t, id, "/mcp-token", mintBody(b), 409, "plan_defect_attempt_mismatch")
	if counts() != before {
		t.Fatal("refused mint wrote token or issuance audit")
	}
}

func (p *previewDB) post(t *testing.T, id uuid.UUID, bearer string, status int, code string) []byte {
	t.Helper()
	before := p.forge.reads.Load()
	raw := p.request(t, runURL(id)+"/plan-defects", previewReport, "Authorization", "Bearer "+bearer, status, code)
	if p.forge.reads.Load() != before {
		t.Fatal("report consulted live membership")
	}
	if status >= 400 && status != 422 {
		p.checkChain(t, id, 0)
	}
	return raw
}

func (p *previewDB) checkChain(t *testing.T, id uuid.UUID, want int) *audit.Entry {
	t.Helper()
	rows, err := p.audit.ListForRun(t.Context(), id)
	previewOK(t, err)
	var last *string
	var source *audit.Entry
	n := 0
	for _, row := range rows {
		hash, err := audit.ComputeEntryHash(audit.HashInputs{RunID: row.RunID, StageID: row.StageID, Timestamp: row.Timestamp,
			ActorKind: row.ActorKind, ActorSubject: row.ActorSubject, Category: row.Category, Payload: row.Payload, PrevHash: last})
		previewOK(t, err)
		if !reflect.DeepEqual(row.PrevHash, last) || hash != row.EntryHash {
			t.Fatal("broken preview chain")
		}
		last = &row.EntryHash
		if row.Category == "plan_defect" {
			source = row
			n++
		}
	}
	var projections int
	previewOK(t, p.pool.QueryRow(t.Context(), "SELECT count(*) FROM plan_defects WHERE run_id=$1", id).Scan(&projections))
	if n != want || projections != want {
		t.Fatalf("reports=%d projections=%d, want %d each", n, projections, want)
	}
	return source
}

func (p *previewDB) approvedID(t *testing.T, rr devfixtures.RunResult) uuid.UUID {
	t.Helper()
	rows, err := p.artifacts.ListForStage(t.Context(), rr.Stages["plan"])
	previewOK(t, err)
	if len(rows) != 1 || rows[0].Kind != artifact.KindPlan {
		t.Fatal("missing seeded plan")
	}
	return rows[0].ID
}

func (p *previewDB) accepted(t *testing.T, id, planID uuid.UUID, b mcptoken.Binding, receipt []byte) {
	t.Helper()
	e := p.checkChain(t, id, 1)
	if e.RunID == nil || *e.RunID != id || e.StageID == nil || *e.StageID != b.StageID || e.ActorKind == nil ||
		*e.ActorKind != audit.ActorAgent || e.ActorSubject == nil || *e.ActorSubject != "mcp:run:"+id.String() {
		t.Fatal("wrong report envelope")
	}
	pins := map[string]any{"stage_id": b.StageID.String(), "stage_attempt": b.StageAttempt, "base_sha": b.BaseSHA,
		"plan_artifact_id": planID.String(), "sequence": float64(e.Sequence)}
	if !reflect.DeepEqual(previewObject(t, receipt), pins) {
		t.Fatal("receipt differs from approved plan or signed attempt")
	}
	delete(pins, "sequence")
	pins["run_id"] = id.String()
	pins["report"] = previewObject(t, []byte(previewReport))
	if !reflect.DeepEqual(previewObject(t, e.Payload), pins) {
		t.Fatal("chain differs from submitted report or receipt")
	}
	var matches bool
	previewOK(t, p.pool.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM plan_defects WHERE run_id=$1 AND stage_id=$2
		AND stage_attempt=$3 AND base_sha=$4 AND plan_artifact_id=$5 AND account_id IS NULL
		AND source_sequence=$6 AND source_entry_hash=$7)`, id, b.StageID, b.StageAttempt, b.BaseSHA, planID, e.Sequence, e.EntryHash).Scan(&matches))
	if !matches {
		t.Fatal("projection differs from source")
	}
	stage := p.stage(t, b.StageID, run.StageStateRunning)
	if run.StageAttemptToken(stage.DispatchedAt) != b.StageAttempt {
		t.Fatal("report changed dispatch")
	}
}

func (p *previewDB) checkReads(t *testing.T, id uuid.UUID) {
	t.Helper()
	path := runURL(id) + "/audit"
	var public struct{ Items []json.RawMessage }
	previewOK(t, json.Unmarshal(p.request(t, path+"?category=plan_defect", "", "", "", 200, ""), &public))
	if public.Items == nil || len(public.Items) != 0 {
		t.Fatal("anonymous feed exposed report")
	}
	reader, err := p.cfg.APITokenRepo.Issue(t.Context(), "github:preview-auditor", []string{"read:audit"})
	previewOK(t, err)
	var chain struct {
		Items []struct {
			Sequence  int64
			Category  string
			EntryHash string `json:"entry_hash"`
			Payload   json.RawMessage
		}
	}
	previewOK(t, json.Unmarshal(p.request(t, path+"?chain=true", "", "Authorization", "Bearer "+reader.PlainText, 200, ""), &chain))
	source := p.checkChain(t, id, 1)
	for _, item := range chain.Items {
		if item.Sequence == source.Sequence && item.Category == source.Category && item.EntryHash == source.EntryHash &&
			reflect.DeepEqual(previewObject(t, item.Payload), previewObject(t, source.Payload)) {
			return
		}
	}
	t.Fatal("authorized chain omitted committed report")
}

func TestPlanDefectPreviewPostgres(t *testing.T) {
	p := setupPreviewDB(t)
	// Build only when the selector includes a runner walk.
	dir := t.TempDir()
	build := sync.OnceValues(func() (string, error) {
		ctx, cancel := context.WithTimeout(t.Context(), timescale.D(2*time.Minute))
		defer cancel()
		binary := filepath.Join(dir, "fishhawk-runner")
		cmd := exec.CommandContext(ctx, "go", "build", "-o", binary, "github.com/kuhlman-labs/fishhawk/runner/cmd/fishhawk-runner")
		cmd.Dir = pkgSrcDir
		return binary, cmd.Run()
	})
	t.Run("runner", func(t *testing.T) {
		binary, err := build()
		previewOK(t, err)
		p.walkRunner(t, binary, 0)
	})
	for _, status := range []int{400, 409, 503} {
		t.Run(fmt.Sprintf("fallback/%d", status), func(t *testing.T) {
			binary, err := build()
			previewOK(t, err)
			p.walkRunner(t, binary, status)
		})
	}
	t.Run("target-run", func(t *testing.T) {
		rr := p.seed(t, seedName, "target-run")
		b := p.binding(t, rr, "implement")
		token := p.mint(t, rr.ID, &b)
		id := p.approvedID(t, rr)
		receipt := p.post(t, rr.ID, token, 201, "")
		p.accepted(t, rr.ID, id, b, receipt)
		p.post(t, rr.ID, token, 422, "plan_defect_budget_exhausted")
		p.accepted(t, rr.ID, id, b, receipt)
		p.checkReads(t, rr.ID)
	})
	t.Run("redispatch", func(t *testing.T) {
		rr := p.seed(t, seedName, "target-run")
		old := p.binding(t, rr, "implement")
		bearer := p.mint(t, rr.ID, &old)
		p.move(t, old.StageID, run.StageStateAwaitingInput, run.StageStatePending, run.StageStateDispatched, run.StageStateRunning)
		current := p.binding(t, rr, "implement")
		if current.StageAttempt == old.StageAttempt {
			t.Fatal("expected new dispatch")
		}
		p.refuseMint(t, rr.ID, old)
		p.post(t, rr.ID, bearer, 409, "plan_defect_attempt_mismatch")
		p.accepted(t, rr.ID, p.approvedID(t, rr), current, p.post(t, rr.ID, p.mint(t, rr.ID, &current), 201, ""))
	})
	t.Run("cross-run", func(t *testing.T) {
		a, b := p.seed(t, seedName, "target-run"), p.seed(t, seedName, "target-run")
		binding := p.binding(t, a, "implement")
		p.post(t, b.ID, p.mint(t, a.ID, &binding), 403, "cross_run_plan_defect")
		p.checkChain(t, a.ID, 0)
	})
	for _, tc := range []struct{ stage, name, handle string }{
		{"review", seedName, "review-run"}, {"plan", "trace-upload-target", "target-run"},
	} {
		t.Run(tc.stage, func(t *testing.T) {
			rr := p.seed(t, tc.name, tc.handle)
			p.refuseMint(t, rr.ID, p.binding(t, rr, tc.stage))
			p.post(t, rr.ID, p.mint(t, rr.ID, nil), 403, "insufficient_scope")
		})
	}
	t.Run("gateless", func(t *testing.T) {
		rr := p.seed(t, seedName, "gateless-run")
		b := p.binding(t, rr, "ungated-implement")
		p.post(t, rr.ID, p.mint(t, rr.ID, &b), 409, "plan_defect_plan_unavailable")
	})
	for _, mode := range []string{"approved", "revised", "retry", "child", "legacy", "quorum", "membership"} {
		for _, clock := range []string{"early", "late"} {
			t.Run(mode+"/"+clock, func(t *testing.T) { p.walkGate(t, mode, clock) })
		}
	}
	for _, mode := range []string{"marked", "old-vote", "mixed"} {
		t.Run(mode, func(t *testing.T) { p.walkGate(t, mode, "") })
	}
}

func (p *previewDB) stage(t *testing.T, id uuid.UUID, want run.StageState) *run.Stage {
	t.Helper()
	st, err := p.runs.GetStage(t.Context(), id)
	previewOK(t, err)
	if st.State != want {
		t.Fatalf("stage %s, want %s", st.State, want)
	}
	return st
}

func (p *previewDB) move(t *testing.T, id uuid.UUID, states ...run.StageState) {
	t.Helper()
	for _, state := range states {
		_, err := p.runs.TransitionStage(t.Context(), id, state, nil)
		previewOK(t, err)
	}
}

// Start with an empty pending plan. Only production routes emit the
// generations, revisions and votes in this walk.
func (p *previewDB) walkGate(t *testing.T, mode, clock string) {
	ctx := t.Context()
	s := mustLoad(t, seedName)
	r, st, body := s.Runs[0], s.Stages[0], s.Artifacts[0].Content
	st.State = "pending"
	switch mode {
	case "legacy":
		r.WorkflowSpec = strings.NewReplacer(`version: "2"`, "version: \"0.3\"\nroles:\n  reviewer:\n    members: [\"@preview/leads\"]",
			"autonomy: low", "", "approvals: {count: 1, not: [agent]}", "approvers: {any_of: [reviewer]}").Replace(r.WorkflowSpec)
	case "quorum", "old-vote", "mixed":
		r.WorkflowSpec = strings.Replace(r.WorkflowSpec, "count: 1", "count: 2", 1)
	case "membership":
		r.WorkflowSpec = strings.Replace(r.WorkflowSpec, "count: 1", "count: 2, member_of: preview/leads", 1)
	case "child":
		obj := previewObject(t, []byte(body))
		obj["decomposition"] = planfixture.Decomposed()["decomposition"]
		raw, err := json.Marshal(obj)
		previewOK(t, err)
		body = string(raw)
	}
	res, err := devfixtures.Apply(ctx, p.deps(time.Now), &devfixtures.Scenario{Runs: []devfixtures.Run{r}, Stages: []devfixtures.Stage{st}})
	previewOK(t, err)
	rr := res.Runs["target-run"]
	owner, gate := rr.ID, rr.Stages["plan"]
	path := "/v0/stages/" + gate.String()
	attempt := 0
	generate := func(upload string) uuid.UUID {
		t.Helper()
		attempt++
		p.move(t, gate, run.StageStateDispatched, run.StageStateRunning)
		var out struct {
			ID         uuid.UUID
			Idempotent bool
		}
		previewOK(t, json.Unmarshal(p.signed(t, owner, "/plan?stage_id="+gate.String(), upload, 201, "",
			"X-Fishhawk-Stage-Execution", strconv.Itoa(attempt)), &out))
		if out.ID == uuid.Nil || out.Idempotent {
			t.Fatal("plan upload did not create a new artifact")
		}
		p.stage(t, gate, run.StageStateAwaitingApproval)
		return out.ID
	}
	authz := func(subject string) string {
		t.Helper()
		token, err := p.cfg.APITokenRepo.Issue(ctx, "github:"+subject, []string{"write:approvals"})
		previewOK(t, err)
		return "Bearer " + token.PlainText
	}
	named := "" // the plan a vote names, if any
	vote := func(header string) {
		t.Helper()
		p.request(t, path+"/approvals", `{"decision":"approve"`+named+`}`, "Authorization", header, 200, "")
	}
	operator := authz("preview-reviewer")
	var history []string
	if mode == "revised" || mode == "old-vote" || mode == "mixed" {
		generate(strings.Replace(body, "Explain the run", "Describe the run", 1))
		history = append(history, "plan_generated")
		if mode != "revised" {
			vote(authz("discarded"))
			p.stage(t, gate, run.StageStateAwaitingApproval)
			history = append(history, "approval_submitted")
		}
		p.request(t, path+"/revise", `{"constraint":"Keep the existing example and clarify the run ID."}`, "Authorization", operator, 200, "")
		p.stage(t, gate, run.StageStatePending)
		history = append(history, "plan_revised")
	}
	planID := generate(body)
	history = append(history, "plan_generated")
	if mode == "approved" {
		named = `,"plan_artifact_id":"` + planID.String() + `"`
	}
	before := p.forge.reads.Load()
	two := mode == "quorum" || mode == "membership"
	if two {
		vote(authz("second"))
		p.stage(t, gate, run.StageStateAwaitingApproval)
		history = append(history, "approval_submitted")
	}
	if mode == "marked" || mode == "old-vote" {
		p.move(t, gate, run.StageStateSucceeded)
	} else {
		vote(operator)
		history = append(history, "approval_submitted")
	}
	if mode == "membership" && p.forge.reads.Load()-before < 2 {
		t.Fatal("gate did not check both memberships")
	}
	done := p.stage(t, gate, run.StageStateSucceeded)
	rows, err := p.audit.ListForRun(ctx, owner)
	previewOK(t, err)
	var got []string
	var last map[string]any
	for _, e := range rows {
		switch e.Category {
		case "plan_generated", "plan_revised", "approval_submitted":
			got = append(got, e.Category)
			last = previewObject(t, e.Payload)
		}
	}
	if !slices.Equal(got, history) {
		t.Fatalf("history %v, want %v", got, history)
	}
	if mode != "marked" && mode != "old-vote" {
		if last["plan_artifact_id"] != planID.String() {
			t.Fatal("the final approval does not name the plan")
		}
		snapshot, present := last["predicate_snapshot"].(map[string]any)
		if last["approver"] != "github:preview-reviewer" || present != (mode != "legacy") || present && snapshot["quorum_reached"] != true {
			t.Fatal("wrong final approval or predicate")
		}
		if (two || mode == "mixed") && (snapshot["count_required"] != float64(2) || snapshot["count_eligible"] != float64(2)) {
			t.Fatal("expected two counted votes")
		}
	}

	if mode == "retry" || mode == "child" {
		parent, err := p.runs.TransitionRun(ctx, owner, run.StateFailed)
		previewOK(t, err)
		params := run.ChildParamsFrom(parent)
		if mode == "child" {
			params.DecomposedFrom = &owner
			params.SliceIndex = new(1)
		}
		child, err := p.runs.CreateRun(ctx, params)
		previewOK(t, err)
		_, err = p.runs.TransitionRun(ctx, child.ID, run.StateRunning)
		previewOK(t, err)
		rr = devfixtures.RunResult{ID: child.ID, Stages: map[string]uuid.UUID{}}
	}
	impl, err := p.runs.CreateStage(ctx, run.CreateStageParams{RunID: rr.ID, Sequence: 2, Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code"})
	previewOK(t, err)
	rr.Stages["implement"] = impl.ID
	p.move(t, impl.ID, run.StageStateDispatched, run.StageStateRunning)
	impl = p.stage(t, impl.ID, run.StageStateRunning)
	a, err := p.artifacts.Get(ctx, planID)
	previewOK(t, err)
	votes, err := p.approvals.ListForStage(ctx, gate)
	previewOK(t, err)
	if a.StageID != gate || !done.DispatchedAt.Before(a.CreatedAt) || !a.CreatedAt.Before(*impl.DispatchedAt) {
		t.Fatal("wrong final generation time")
	}
	fresh := 0
	for _, v := range votes {
		if !v.SubmittedAt.Before(*impl.DispatchedAt) {
			t.Fatal("approval too late")
		}
		if a.CreatedAt.Before(v.SubmittedAt) {
			fresh++
		}
	}
	wantFresh := 1
	if two {
		wantFresh = 2
	}
	if mode == "marked" || mode == "old-vote" {
		wantFresh = 0
	}
	if fresh != wantFresh {
		t.Fatalf("fresh votes=%d want %d", fresh, wantFresh)
	}
	b := p.binding(t, rr, "implement")
	token := p.mint(t, rr.ID, &b)
	if clock == "" {
		p.post(t, rr.ID, token, 409, "plan_defect_plan_unavailable")
		return
	}
	// Offset just the terminal stamp, in both directions, from DB time.
	end := done.DispatchedAt.Add(-time.Hour)
	if clock == "late" {
		end = impl.DispatchedAt.Add(time.Hour)
	}
	tag, err := p.pool.Exec(ctx, "UPDATE stages SET ended_at=$2 WHERE id=$1", gate, end)
	previewOK(t, err)
	if tag.RowsAffected() != 1 {
		t.Fatal("gate clock unchanged")
	}
	p.accepted(t, rr.ID, planID, b, p.post(t, rr.ID, token, 201, ""))
	if rr.ID != owner {
		p.checkChain(t, owner, 0)
	}
}

var pkgSrcDir = mustGetwd()

func mustGetwd() string {
	dir, err := os.Getwd()
	if err != nil {
		panic(err)
	}
	return dir
}

// Create both tips directly in a private bare origin. No push, external
// remotes, inherited signing settings or automatic maintenance.
func previewOrigin(t *testing.T, ctx context.Context, dir string, env []string) (string, string) {
	t.Helper()
	git := func(input string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir, cmd.Env, cmd.Stdin = dir, env, strings.NewReader(input)
		out, err := cmd.Output()
		previewOK(t, err)
		return strings.TrimSpace(string(out))
	}
	git("", "init", "--bare", "--initial-branch=main", "origin")
	git(`commit refs/heads/stale
mark :1
committer Seed <seed@example.invalid> 1710000000 +0000
data 5
stale
M 100644 inline README.md
data 3
Old
commit refs/heads/main
committer Seed <seed@example.invalid> 1710000001 +0000
data 4
main
from :1
M 100644 inline README.md
data 6
Widget
done
`, "-C", "origin", "fast-import", "--quiet")
	git("", "clone", "--branch", "stale", "origin", "operator")
	main := git("", "-C", "origin", "rev-parse", "main")
	if git("", "-C", "operator", "rev-parse", "HEAD") == main {
		t.Fatal("operator checkout must differ from prepared main")
	}
	return filepath.Join(dir, "operator"), main
}

// The model learns the server and its only credential from the invocation.
// curl reads the header on stdin. Neither the key nor the bearer enters argv,
// the model script, a transcript, or a failure message.
func seedModel(t *testing.T, dir string, rr devfixtures.RunResult, fallback bool) string {
	t.Helper()
	script := `#!/bin/sh
set -eu
if [ "$1" = --version ]; then echo 2.1.5; exit 0; fi
git rev-parse HEAD > "$0.head"
call() {
  expected=$1
  route=$2
  shift 2
  status=$(printf 'Authorization: Bearer %s\n' "$FISHHAWK_API_TOKEN" |
    curl -q -s -H @- -H 'Content-Type: application/json' -o /dev/null -w '%{http_code}' \
    "$FISHHAWK_BACKEND_URL/v0/runs/` + rr.ID.String() + `/$route" "$@")
  test "$status" = "$expected"
}
`
	status := 201
	if fallback {
		status = 403
		script += `call 204 stages/` + rr.Stages["implement"].String() + `/progress --data-binary '{"last_event":"seed-check","tokens_this_attempt":17,"turns_this_attempt":3}'
call 204 stages/` + rr.Stages["implement"].String() + `/progress --data-binary '{"last_event":"seed-check","tokens_this_attempt":17,"turns_this_attempt":3,"phase":"gate"}'
call 200 scope-amendments
call 201 scope-amendments --data-binary '{"paths":[{"path":"extra.go","operation":"create"}],"reason":"Include the companion file"}'
`
	}
	script += fmt.Sprintf("call %d plan-defects --data-binary '%s'\n", status, previewReport) + `echo '{"type":"result"}'
`
	model := filepath.Join(dir, "claude")
	previewOK(t, os.WriteFile(model, []byte(script), 0700))
	return model
}

// Keep the real mux, including authentication and signature verification.
// Only the optional mint can be refused by the scripted peer.
type runnerTrace struct {
	sync.Mutex
	calls           []string
	stamp           string
	mints           []string
	validSignatures bool
	tokenID         uuid.UUID
	bearer          string
	status          int
	report          []byte
	progress        []string
}

func (p *previewDB) runnerPeer(t *testing.T, id, stageID uuid.UUID, refusal int, trace *runnerTrace) string {
	t.Helper()
	cfg := p.cfg
	cfg.DevFixtures = nil
	handler := server.New(cfg).Handler()
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		op := filepath.Base(r.URL.Path)
		switch op {
		case "prompt", "mcp-token", "plan-defects", "progress", "scope-amendments":
		default:
			handler.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		var wire []byte
		valid := true
		if op == "mcp-token" {
			raw, err := io.ReadAll(r.Body)
			wire = raw
			r.Body = io.NopCloser(bytes.NewReader(raw))
			sig, decodeErr := hex.DecodeString(r.Header.Get("X-Fishhawk-Signature"))
			valid = err == nil && decodeErr == nil && cfg.SigningRepo.Verify(r.Context(), id, signing.ComputeMessage(raw), sig) == nil
		}
		if op == "mcp-token" && len(wire) > 0 && refusal != 0 {
			rec.WriteHeader(refusal)
		} else {
			handler.ServeHTTP(rec, r)
		}
		trace.Lock()
		switch op {
		case "prompt":
			var prompt struct {
				Stamp string `json:"stage_attempt"`
			}
			_ = json.Unmarshal(rec.Body.Bytes(), &prompt)
			trace.stamp = prompt.Stamp
		case "mcp-token":
			trace.validSignatures = trace.validSignatures && valid
			trace.mints = append(trace.mints, string(wire))
			var reply struct {
				ID uuid.UUID `json:"token_id"`
			}
			_ = json.Unmarshal(rec.Body.Bytes(), &reply)
			trace.tokenID = reply.ID
		case "plan-defects":
			trace.bearer = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			trace.status = rec.Code
			trace.report = bytes.Clone(rec.Body.Bytes())
		case "progress":
			got, err := p.runs.(run.StageProgressStore).StageProgressByID(r.Context(), stageID)
			if err == nil && got != nil && got.LastEvent == "seed-check" && got.TokensThisAttempt == 17 && got.TurnsThisAttempt == 3 {
				trace.progress = append(trace.progress, got.Phase)
			}
		}
		if op != "progress" && op != "scope-amendments" {
			trace.calls = append(trace.calls, fmt.Sprintf("%s/%d", op, rec.Code))
		}
		trace.Unlock()
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	}))
	t.Cleanup(peer.Close)
	return peer.URL
}

func (p *previewDB) walkRunner(t *testing.T, binary string, refusal int) {
	rr := p.seed(t, seedName, "target-run")
	b := p.binding(t, rr, "implement")
	planID := p.approvedID(t, rr)
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(time.Minute))
	defer cancel()
	global := filepath.Join(dir, "gitconfig")
	previewOK(t, os.WriteFile(global, []byte("[maintenance]\n auto = false\n"), 0600))
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "TMPDIR=" + dir, "GIT_CONFIG_SYSTEM=" + os.DevNull,
		"GIT_CONFIG_GLOBAL=" + global, "GIT_ALLOW_PROTOCOL=file"}
	checkout, head := previewOrigin(t, ctx, dir, env)
	b.BaseSHA = head
	model := seedModel(t, dir, rr, refusal != 0)
	trace := &runnerTrace{validSignatures: true}
	url := p.runnerPeer(t, rr.ID, b.StageID, refusal, trace)
	cmd := exec.CommandContext(ctx, binary, "--backend-url", url, "--run-id", rr.ID.String(), "--workflow", "feature_change",
		"--stage", "implement", "--stage-id", b.StageID.String(), "--working-dir", checkout, "--fetch-prompt", "--no-pr")
	cmd.Dir, cmd.Env = dir, append(env, "FISHHAWK_AGENT_BIN="+model)
	err := cmd.Run()
	trace.Lock()
	defer trace.Unlock()
	calls := []string{"prompt/200", "mcp-token/201", "plan-defects/201"}
	wire := []string{mintBody(b)}
	if refusal != 0 {
		calls = []string{"prompt/200", fmt.Sprintf("mcp-token/%d", refusal), "mcp-token/201", "plan-defects/403"}
		wire = append(wire, "")
	}
	if err != nil || !slices.Equal(trace.calls, calls) {
		var sources, projections int
		previewOK(t, p.pool.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM audit_entries WHERE run_id=$1 AND category='plan_defect'),
			(SELECT count(*) FROM plan_defects WHERE run_id=$1)`, rr.ID).Scan(&sources, &projections))
		t.Fatalf("runner %v, observed %v, want %v, sources=%d projections=%d", err, trace.calls, calls, sources, projections)
	}
	actual, err := os.ReadFile(model + ".head")
	previewOK(t, err)
	if strings.TrimSpace(string(actual)) != head || trace.stamp != b.StageAttempt || !trace.validSignatures || !slices.Equal(trace.mints, wire) {
		t.Fatal("signed request differs from prompt attempt, observed checkout or expected fallback")
	}
	if refusal == 0 {
		p.checkGrant(t, rr.ID, trace.tokenID, &b, trace.bearer, "write:scope-amendments")
		p.accepted(t, rr.ID, planID, b, trace.report)
		p.checkReads(t, rr.ID)
		return
	}
	p.checkGrant(t, rr.ID, trace.tokenID, nil, trace.bearer, "write:scope-amendments")
	checkPreviewResponse(t, "plan-defects", trace.report, trace.status, 403, "insufficient_scope")
	p.checkChain(t, rr.ID, 0)
	asks, err := p.cfg.ScopeAmendmentRepo.ListByRun(t.Context(), rr.ID)
	previewOK(t, err)
	if len(asks) != 1 || asks[0].Status != "pending" || asks[0].StageID != b.StageID || len(asks[0].Paths) != 1 || asks[0].Paths[0].Path != "extra.go" {
		t.Fatal("ordinary bearer did not persist the amendment request")
	}
	if !slices.Equal(trace.progress, []string{"", "gate"}) {
		t.Fatalf("missing persisted progress phases %q", trace.progress)
	}
}
