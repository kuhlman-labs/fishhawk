package server

import (
	"context"
	"encoding/json"
	"log/slog"
	"sort"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/policy"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
)

// categoryPlanScopePrecheck is the audit-log category for the entry
// runScopePrecheck writes when it evaluates a plan's scope.files against
// the run's implement-stage path constraints (#658). The entry is the
// MCP-readable proxy for "the plan gate ran the scope pre-check": it is
// written even on a clean scope (empty violations) so a reader can
// distinguish "checked and clean" from "never checked" (an older run
// predating this feature).
const categoryPlanScopePrecheck = "plan_scope_precheck"

// categoryPlanAdvisorySweepSkipped is the audit-log category for the note a
// plan-gate advisory sweep appends when it SKIPPED because plan.Parse failed
// (#5392 HH6). The four sweeps (runScopePrecheck, runSurfaceSweep,
// runTestSweep, runScopeRegression) stay fail-open on a parse failure and
// write NO row of their own category, so an absent plan_scope_precheck /
// plan_surface_sweep / plan_test_sweep / plan_scope_regression row still
// means "never checked"; this separate row puts the skip, and why, in the
// audit trail without a zero-valued payload under the sweep's own category
// that could read as "checked and clean".
const categoryPlanAdvisorySweepSkipped = "plan_advisory_sweep_skipped"

// Sweep tokens of a plan_advisory_sweep_skipped payload: a closed set, one per
// advisory sweep.
const (
	advisorySweepScopePrecheck   = "scope_precheck"
	advisorySweepSurfaceSweep    = "surface_sweep"
	advisorySweepTestSweep       = "test_sweep"
	advisorySweepScopeRegression = "scope_regression"
)

// maxAdvisorySweepSkipErrorBytes caps the parse error a
// plan_advisory_sweep_skipped payload carries.
const maxAdvisorySweepSkipErrorBytes = 1024

// recordAdvisorySweepSkipped appends one chained plan_advisory_sweep_skipped
// row {sweep, skipped: "parse_error", error} (actor system) for a plan-gate
// advisory sweep that skipped because plan.Parse failed (#5392 HH6). error is
// err.Error() truncated to maxAdvisorySweepSkipErrorBytes on a UTF-8 rune
// boundary. Best-effort: a nil AuditRepo writes nothing, and an append failure
// WARN-logs and continues, so the sweep's fail-open contract is unchanged.
func (s *Server) recordAdvisorySweepSkipped(ctx context.Context, runID, stageID uuid.UUID, sweep string, err error) {
	if s.cfg.AuditRepo == nil || err == nil {
		return
	}
	msg := err.Error()
	if len(msg) > maxAdvisorySweepSkipErrorBytes {
		cut := maxAdvisorySweepSkipErrorBytes
		for cut > 0 && !utf8.RuneStart(msg[cut]) {
			cut--
		}
		msg = msg[:cut]
	}
	payload, _ := json.Marshal(map[string]any{
		"sweep":   sweep,
		"skipped": "parse_error",
		"error":   msg,
	})
	systemKind := audit.ActorKind("system")
	if _, aerr := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  categoryPlanAdvisorySweepSkipped,
		ActorKind: &systemKind,
		Payload:   payload,
	}); aerr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "advisory sweep: append skipped note failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("sweep", sweep),
			slog.String("error", aerr.Error()),
		)
	}
}

// ScopePrecheckPayload is the audit-payload shape for a
// plan_scope_precheck entry (#658). Violations reuses policy.Violation
// so the plan-gate pre-check payload matches the post-implement
// policy_evaluated gate's shape exactly — the MCP read side decodes the
// same JSON contract. ScannedFiles is the count of scope.files the
// pre-check evaluated toward the max_files_changed cap — the exempted
// count from policy.CountedFileCount, so generated/vendored paths
// (sqlc */db/*.go, vendor/) are excluded exactly as they are at the
// post-implement policy gate (a db-only scope reports scanned_files ==
// 0). MaxFilesChanged is the resolved implement-stage
// cap (#983; 0 = no cap configured) so downstream surfaces can render
// headroom (scanned_files vs cap) even when violations is empty — the
// 29/30 near-miss a violations-only payload makes invisible.
//
// MinChangedFiles is the minimum PHYSICAL changed-file count the
// post-implement max_files_changed gate measures (#2415), estimated by
// minPhysicalFileCount over scope.files. It is reported ALWAYS (not
// omitempty) alongside scanned_files so an operator reading headroom knows
// WHICH number the hard gate uses even when the two coincide: scanned_files
// is the declared entry count (generated/vendored paths exempted), while
// min_changed_files collapses each declared delete+create PAIR git could
// detect as a rename into one physical file. The two differ mainly because
// the plan schema has no rename operation, so a byte-preserving rename must
// be declared as a delete plus a create.
type ScopePrecheckPayload struct {
	WorkflowID       string             `json:"workflow_id"`
	ImplementStageID string             `json:"implement_stage_id"`
	Violations       []policy.Violation `json:"violations"`
	ScannedFiles     int                `json:"scanned_files"`
	MaxFilesChanged  int                `json:"max_files_changed"`
	MinChangedFiles  int                `json:"min_changed_files"`
}

// runScopePrecheck evaluates an uploaded plan's scope.files against the
// run's implement-stage path constraints and records the result as an
// advisory plan_scope_precheck audit entry (#658). It shifts a
// deterministic implement-stage category-B path failure left to the plan
// gate: e.g. a feature_change plan listing .github/workflows/** (which
// feature_change forbids by design) is flagged before the human approves,
// so the operator sees "this plan's scope hits forbidden_paths — wrong
// workflow?" rather than discovering it after the implement stage runs.
//
// It reuses backend/internal/policy — the same matcher the post-implement
// gate runs — so the plan-time verdict is identical to the verdict the
// implement stage would produce for the same files.
//
// Advisory-only and fail-open: a missing/unparseable workflow spec or a
// run whose workflow has no implement stage produces NO entry and NO
// block (the upload is never unwound). Only the path/scope-knowable
// constraints are evaluated — forbidden_paths, allowed_paths,
// max_files_changed, and the built-in agent_instruction_paths (E80.12 /
// #3942); required_outcomes is deliberately excluded (see
// resolveImplementConstraints) because tests_added_or_updated and
// ci_green have no reliable signal from scope.files at plan time.
//
// Best-effort throughout: every failure path WARN-logs and returns
// without unwinding the upload, matching runPlanReviews' degradation
// contract.
//
// Returns the computed result payload so handleShipPlan can thread it
// into the plan-review prompt's gate-evidence section (#963); nil on
// every fail-open path (no result was computed). An audit-append failure
// still returns the computed result — the entry is observability, the
// evaluation itself succeeded.
func (s *Server) runScopePrecheck(ctx context.Context, runID, stageID uuid.UUID, planBody []byte) *ScopePrecheckPayload {
	if s.cfg.RunRepo == nil || s.cfg.AuditRepo == nil {
		return nil
	}

	runRow, err := s.cfg.RunRepo.GetRun(ctx, runID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "scope precheck: get run failed",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()),
		)
		return nil
	}

	constraints, implStageID, ok := s.resolveImplementConstraints(ctx, runRow)
	if !ok {
		// Fail-open: no spec, unparseable spec, or no implement stage —
		// nothing to check against, so write nothing and never block.
		return nil
	}

	// handleShipPlan validates SCHEMA only, so a semanticCheck rule plan.Parse
	// adds (e.g. a file scoped into two slices) fails here: log, record the
	// skip note (#5392 HH6) and skip rather than block. No plan_scope_precheck
	// row is written, so "absent means never checked" keeps holding.
	parsedPlan, err := plan.Parse(planBody)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "scope precheck: parse plan failed",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()),
		)
		s.recordAdvisorySweepSkipped(ctx, runID, stageID, advisorySweepScopePrecheck, err)
		return nil
	}

	diff := policy.Diff{}
	for _, f := range parsedPlan.Scope.Files {
		diff.ChangedFiles = append(diff.ChangedFiles, policy.ChangedFile{
			Path:   f.Path,
			Status: mapFileOperation(f.Operation),
		})
	}

	violations := policy.Evaluate(diff, constraints)
	if violations == nil {
		// Marshal an empty array rather than null so the audit payload's
		// "checked and clean" state is explicit (a missing entry means
		// "never checked").
		violations = []policy.Violation{}
	}

	result := &ScopePrecheckPayload{
		WorkflowID:       runRow.WorkflowID,
		ImplementStageID: implStageID,
		Violations:       violations,
		ScannedFiles:     policy.CountedFileCount(diff),
		MaxFilesChanged:  constraints.MaxFilesChanged,
		MinChangedFiles:  planMinChangedFiles(parsedPlan),
	}
	payload, _ := json.Marshal(result)
	systemKind := audit.ActorKind("system")
	if _, aerr := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  categoryPlanScopePrecheck,
		ActorKind: &systemKind,
		Payload:   payload,
	}); aerr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "scope precheck: append audit entry failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", aerr.Error()),
		)
	}
	return result
}

// resolveImplementConstraints reads the run's workflow spec, finds the
// first implement stage in the active workflow, and flattens its
// []spec.Constraint into a single policy.Constraints. It mirrors
// resolveStageReviewers' spec-read contract: returns ok=false (fail-open)
// when the spec is absent, unparseable, the workflow is missing, or it has
// no implement stage.
//
// Only the path/scope-knowable constraints survive the flatten:
// forbidden_paths, allowed_paths, and max_files_changed — read from the
// FIRST implement stage (a documented limitation; keyed per stage by #4345),
// whose ID is also the one returned — plus the built-in
// agent_instruction_paths, folded STRICTEST across every implement stage by
// strictestAgentInstructionPolicy (#4311), so a plan scoping an
// agent-instruction path is flagged at the plan gate whenever some implement
// stage's post-implement gate would flag it. RequiredOutcomes
// is deliberately dropped — at plan time tests_added_or_updated run
// against scope.files would flag any plan that doesn't enumerate a test
// file (the implement agent routinely adds tests beyond scope), and
// ci_green has no signal before the implement stage runs. Both would
// produce noisy plan-gate advisories that muddy the clear "scope hits
// forbidden_paths — wrong workflow?" signal this pre-check exists to give.
func (s *Server) resolveImplementConstraints(ctx context.Context, runRow *run.Run) (policy.Constraints, string, bool) {
	if runRow.WorkflowSpec == nil {
		return policy.Constraints{}, "", false
	}
	parsed, err := spec.ParseBytes(runRow.WorkflowSpec)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "scope precheck: parse workflow spec failed",
			slog.String("run_id", runRow.ID.String()),
			slog.String("error", err.Error()),
		)
		return policy.Constraints{}, "", false
	}
	wf, ok := parsed.Workflows[runRow.WorkflowID]
	if !ok {
		return policy.Constraints{}, "", false
	}
	var implStages []spec.Stage
	for _, st := range wf.Stages {
		if st.Type == spec.StageTypeImplement {
			implStages = append(implStages, st)
		}
	}
	if len(implStages) == 0 {
		return policy.Constraints{}, "", false
	}
	first := implStages[0]
	c := flattenPathConstraints(first.Constraints)
	c.AgentInstructionPaths = strictestAgentInstructionPolicy(implStages)
	return c, first.ID, true
}

// strictestAgentInstructionPolicy folds the built-in agent_instruction_paths
// rule across every implement stage into the STRICTEST one (#4311). A plan
// does not say which implement stage writes which file, so the advisory
// flags path p iff SOME implement stage's post-implement gate would flag it:
// enforced when any stage enforces, with Writable the sorted INTERSECTION of
// the ENFORCING stages' lists (nil when that intersection is empty, so the
// default shape stays {}). An opted-out stage flags nothing, so it narrows
// nothing: counting it as an empty list would flag paths no gate flags.
// Returns nil when no implement stage enforces. Each stage is mapped through
// applyAgentInstructionPolicy, so the one spec->policy mapping stays the only
// one.
func strictestAgentInstructionPolicy(stages []spec.Stage) *policy.AgentInstructionPathsConfig {
	var (
		enforcing int
		common    map[string]bool
	)
	for _, st := range stages {
		var c policy.Constraints
		applyAgentInstructionPolicy(st, &c)
		if c.AgentInstructionPaths == nil {
			continue
		}
		enforcing++
		w := map[string]bool{}
		for _, p := range c.AgentInstructionPaths.Writable {
			w[p] = true
		}
		if common == nil {
			common = w
			continue
		}
		for p := range common {
			if !w[p] {
				delete(common, p)
			}
		}
	}
	if enforcing == 0 {
		return nil
	}
	out := &policy.AgentInstructionPathsConfig{}
	for p := range common {
		out.Writable = append(out.Writable, p)
	}
	sort.Strings(out.Writable)
	return out
}

// applyAgentInstructionPolicy maps the stage's resolved built-in
// agent-instruction-path rule (spec.Stage.AgentInstructionPathsRule,
// E80.12 / #3942) onto c: an enforced stage gets a non-nil config carrying
// its exact writable exemptions, and an unenforced one (a non-implement
// stage, or an implement stage that opted out with enforce: false) is left
// nil, i.e. not applied. It is the ONE mapping both gates call, so the two
// cannot disagree: the post-implement gate (loadStageConstraintsFromCache)
// per EVALUATED stage, and the plan-gate scope precheck
// (resolveImplementConstraints) per implement stage, folded strictest by
// strictestAgentInstructionPolicy (#4311).
func applyAgentInstructionPolicy(st spec.Stage, c *policy.Constraints) {
	enforced, writable := st.AgentInstructionPathsRule()
	if !enforced {
		c.AgentInstructionPaths = nil
		return
	}
	c.AgentInstructionPaths = &policy.AgentInstructionPathsConfig{Writable: writable}
}

// resolveImplementRequiredOutcomes returns the first implement stage's
// flattened `required_outcomes` for the run's cached workflow spec (#2660).
// It performs the SAME spec walk as resolveImplementConstraints and shares
// its fail-open contract: ok=false when the spec is absent, unparseable, the
// workflow is missing, or it has no implement stage.
//
// This is deliberately a SEPARATE reader rather than a loosening of
// flattenPathConstraints: that helper feeds the ADVISORY plan_scope_precheck,
// which drops required_outcomes on purpose (see resolveImplementConstraints),
// and the required-tests gate below is a distinct, BLOCKING check. Keeping
// them apart leaves the advisory pre-check byte-identical.
func (s *Server) resolveImplementRequiredOutcomes(ctx context.Context, runRow *run.Run) ([]string, bool) {
	if runRow == nil || runRow.WorkflowSpec == nil {
		return nil, false
	}
	parsed, err := spec.ParseBytes(runRow.WorkflowSpec)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "required-tests gate: parse workflow spec failed",
			slog.String("run_id", runRow.ID.String()),
			slog.String("error", err.Error()),
		)
		return nil, false
	}
	wf, ok := parsed.Workflows[runRow.WorkflowID]
	if !ok {
		return nil, false
	}
	for _, st := range wf.Stages {
		if st.Type != spec.StageTypeImplement {
			continue
		}
		var outcomes []string
		for _, c := range st.Constraints {
			outcomes = append(outcomes, c.RequiredOutcomes...)
		}
		return outcomes, true
	}
	return nil, false
}

// flattenPathConstraints collapses the implement stage's []spec.Constraint
// (each carries exactly one non-zero field per the schema's
// maxProperties:1) into a single policy.Constraints, keeping only the
// constraints determinable from scope.files at plan time. RequiredOutcomes
// is intentionally not copied (see resolveImplementConstraints).
func flattenPathConstraints(cs []spec.Constraint) policy.Constraints {
	var out policy.Constraints
	for _, c := range cs {
		if len(c.ForbiddenPaths) > 0 {
			out.ForbiddenPaths = append(out.ForbiddenPaths, c.ForbiddenPaths...)
		}
		if len(c.AllowedPaths) > 0 {
			out.AllowedPaths = append(out.AllowedPaths, c.AllowedPaths...)
		}
		// Min-wins when more than one constraint sets the cap, matching
		// the post-implement gate's mergeConstraints (trace.go) so the
		// plan-time verdict equals the verdict the implement stage
		// produces for the same spec.
		if c.MaxFilesChanged > 0 {
			if out.MaxFilesChanged == 0 || c.MaxFilesChanged < out.MaxFilesChanged {
				out.MaxFilesChanged = c.MaxFilesChanged
			}
		}
		// c.RequiredOutcomes deliberately dropped — see the doc comment
		// on resolveImplementConstraints.
	}
	return out
}

// mapFileOperation maps a plan FileOperation to the policy.Status the
// post-implement gate uses. The mapping is for fidelity only: policy's
// path checks (forbidden_paths / allowed_paths / max_files_changed) match
// on ChangedFile.Path and ignore Status, so the value is not load-bearing
// for the pre-check. plan.FileOperation has only create/modify/delete —
// there is no rename — so the closed set maps to A/M/D with a defensive
// modified fallback.
func mapFileOperation(op plan.FileOperation) policy.Status {
	switch op {
	case plan.FileOpCreate:
		return policy.StatusAdded
	case plan.FileOpDelete:
		return policy.StatusDeleted
	default:
		return policy.StatusModified
	}
}
