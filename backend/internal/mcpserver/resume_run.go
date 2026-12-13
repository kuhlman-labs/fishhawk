package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ResumeRunInput is the fishhawk_resume_run tool's input schema
// (E22.X / #978). parent_run_id is the failed run; the backend mints
// a NEW plan-stage-less child run executing against the parent's
// approved plan.
type ResumeRunInput struct {
	ParentRunID string `json:"parent_run_id" jsonschema:"UUID of the failed run to recover: a top-level category-B-failed run (mints a new plan-stage-less child against its approved plan) OR a failed decomposition CHILD (re-drives that child in place on the shared parent branch). A top-level DECOMPOSED run (its approved plan carries decomposition.sub_plans, or it has decomposition children) is refused with resume_unsupported_decomposed — restart it instead"`
	// AddScopeFiles are operator-named paths folded into the recovery
	// run's effective scope as a pre-approved scope amendment.
	AddScopeFiles []RecoverScopePath `json:"add_scope_files,omitempty" jsonschema:"paths to fold into the recovery run's effective scope; each entry is {path, operation} with operation 'modify' (default) or 'create' for net-new files the #818 gate would otherwise fail"`
	// ExemptScopeFiles are operator-justified-unchanged paths — the inverse
	// of AddScopeFiles. Each marks a DECLARED scope.files path the runner's
	// #1151 shortfall gate should subtract, so a category-B run that failed
	// SOLELY on a declared-but-unchanged file recovers in ONE resume call
	// with no replan. Unlike AddScopeFiles, an exemption does NOT widen
	// scope (no amendment row) — it subtracts from the gate.
	ExemptScopeFiles []RecoverExemptPath `json:"exempt_scope_files,omitempty" jsonschema:"DECLARED scope.files paths to mark operator-justified-unchanged so the runner's shortfall gate subtracts them; each entry is {path, reason} and both are required. The inverse of add_scope_files: it subtracts from the gate, it does NOT widen scope"`
	Reason           string              `json:"reason,omitempty" jsonschema:"why the recovery (and each added path) is needed; recorded on the amendment row and the plan_reused_from audit entry, and injected into the recovery agent's binding conditions"`
	// BudgetOverride forces the recovery past a blocking periodic cost
	// budget that is over its limit for the current period.
	BudgetOverride bool   `json:"budget_override,omitempty" jsonschema:"force the recovery past a blocking periodic cost budget that is over its limit; ignored when no blocking budget is over"`
	IdempotencyKey string `json:"idempotency_key,omitempty" jsonschema:"Retry a flat recovery in the same repository for the same immediate parent with this key for Idempotent=true. A start or another parent causes 409 idempotency_key_conflict. Use a fresh key for a new recovery. An in-place decomposition child re-drive neither checks nor stores this key."`
}

// ResumeRunOutput mirrors StartRunOutput: the canonical child Run row
// plus the idempotent-replay flag.
type ResumeRunOutput struct {
	Run        Run  `json:"run"`
	Idempotent bool `json:"idempotent" jsonschema:"true when this call replayed against an existing recovery run via idempotency_key; false on fresh create"`
	// Elisions is the ADR-077 byte-bound block (#2510): present ONLY when the
	// shared run-row ladder had to reduce the row. Resume is a mutating verb —
	// the recovery run is already minted when this renders.
	Elisions *Elisions `json:"elisions,omitempty" jsonschema:"present only when the run row was reduced to fit the tool-result byte budget: the effective budget, the deepest tier applied, and one entry per omission with its class and the retrieval surface that returns AT LEAST the omitted content"`
}

// registerResumeRun wires the fishhawk_resume_run tool (E22.X / #978).
//
// Auth: a write tool — operator-side fhk_* tokens with scope
// `write:runs`, same path as fishhawk_start_run.
func registerResumeRun(srv *mcp.Server, resolver *runResolver) {
	mcp.AddTool(srv, &mcp.Tool{
		Name: "fishhawk_resume_run",
		Description: strings.TrimSpace(`
Recover a category-B-failed run without replanning. Use this when a
run's implement stage failed category-B (scope/constraint violation)
after its plan was approved, optionally folding operator-named
add_scope_files into the effective scope as a pre-approved scope
amendment — the recovery counterpart to fishhawk_retry_stage (which
refuses category B) and fishhawk_start_run (which replans from scratch).

Two target shapes, auto-detected from parent_run_id:

  - A top-level failed run: mints a NEW plan-stage-less child run that
    re-executes against the parent's approved plan. Eligibility: the
    parent's plan stage SUCCEEDED and its implement stage FAILED
    category-B. The child carries parent_run_id (provenance + plan
    resolution via the parent walk) and the parent's retry_attempt
    UNCHANGED (the on_ci_failure auto-retry budget is not consumed).

  - A failed DECOMPOSITION CHILD (a run minted by a parent fan-out):
    re-drives THAT child IN PLACE on the shared parent branch — the same
    run id, NOT a freshly minted run — so the parked parent fan-out can
    still consolidate. Eligibility: the child's own implement stage
    FAILED category-B and its plan resolves via the parent walk. Point
    parent_run_id at the failed child's own id (next_actions surfaces
    it). The decomposed parent itself is refused as described below.

A top-level DECOMPOSED run is refused, never flattened: when its
approved plan (resolved through the parent walk, so a recovery of a
recovery counts) carries decomposition.sub_plans, or it has
decomposition children, the backend answers 422
resume_unsupported_decomposed and mints nothing. A flat recovery run
cannot re-fan-out, so one implement stage would carry the whole
decomposition against one implement timeout. Restart instead:
fishhawk_start_campaign_item_run for a campaign item, otherwise
fishhawk_start_run, re-stating the prior plan approval's conditions —
or re-drive ONE failed slice in place by pointing parent_run_id at that
decomposition child's own id.

On a decomposition child, add_scope_files passes the slice-ownership rule
BEFORE the child is re-opened, so a refusal leaves it failed with no amendment
row. A path a slice that is not a depends_on ancestor declares is refused 409
amendment_path_owned_by_sibling_slice, with no override; details name the owner
and the remedy. A plan the guard cannot read answers 500
slice_ownership_check_failed with details.retryable true, and a plan declaring
no decomposition for this slice the same code with retryable false. This is the
structural rule only: resume does NOT check delivery, so on Actions or GitLab a
path of an undelivered ancestor can still conflict at fan-in.

Either way an ineligible target returns a recovery_not_eligible error
naming which leg failed the gate, and a plan_reused_from audit entry
records the recovery. Parents without a cached workflow spec (legacy
rows) cannot recover — start a fresh run instead. Drive the recovered
run like any local run: fishhawk_run_stage executes the implement stage
directly — no plan stage exists, no plan approval is needed.

Retry a flat recovery with the same repository, idempotency_key and
immediate parent_run_id to get the original child with Idempotent=true,
even if the reason changed. A key used for a start or a different
immediate parent returns 409 idempotency_key_conflict. Use a fresh key
for a new recovery. An in-place decomposition child re-drive neither
checks nor stores this key.
`),
	}, resolver.resumeRun)
}

// resumeRun is the tool handler.
func (r *runResolver) resumeRun(ctx context.Context, req *mcp.CallToolRequest, in ResumeRunInput) (*mcp.CallToolResult, ResumeRunOutput, error) {
	parentID, err := uuid.Parse(in.ParentRunID)
	if err != nil {
		return nil, ResumeRunOutput{}, fmt.Errorf("parent_run_id %q is not a valid UUID: %w", in.ParentRunID, err)
	}

	created, idempotent, err := r.api.RecoverRun(ctx, RecoverRunParams{
		ParentRunID:      parentID,
		AddScopeFiles:    in.AddScopeFiles,
		ExemptScopeFiles: in.ExemptScopeFiles,
		Reason:           in.Reason,
		BudgetOverride:   in.BudgetOverride,
		IdempotencyKey:   in.IdempotencyKey,
	})
	if err != nil {
		// Map the backend's gate codes onto operator-actionable tool
		// errors rather than a generic wrap.
		var ae *apiError
		if errors.As(err, &ae) {
			switch ae.Code {
			case "run_not_found":
				return nil, ResumeRunOutput{}, fmt.Errorf(
					"run_not_found: no run with id %s — pass the FAILED run's id as parent_run_id (fishhawk_list_runs to find it)", parentID)
			case "recovery_not_eligible":
				// A decomposition child whose OWN implement SUCCEEDED is a
				// distinct disposition from the child-failed-category-B path the
				// generic message describes: the slice built cleanly but its
				// branch could not merge onto the consolidated branch at fan-in
				// (a parent slice_integration_conflict). In-place re-drive is
				// correctly ineligible — there is nothing failed to re-drive —
				// but the generic "requires the CHILD's implement FAILED
				// category-B" text dead-ends the operator. Name the working
				// recovery instead (#1669).
				if implState, _ := ae.Details["implement_state"].(string); implState == "succeeded" {
					return nil, ResumeRunOutput{}, fmt.Errorf(
						"recovery_not_eligible: %s (implement_state=%v). This decomposition child's OWN implement stage SUCCEEDED, so there is nothing to re-drive in place — the failure is a parent slice_integration_conflict: the slice built cleanly but its branch could not merge onto the consolidated branch at fan-in. To recover: reset the conflicting slice branch onto the consolidated branch with fishhawk_reset_run_branch and re-drive that slice, or abandon this run and start a fresh run with fishhawk_start_run",
						ae.Message, ae.Details["implement_state"])
				}
				return nil, ResumeRunOutput{}, fmt.Errorf(
					"recovery_not_eligible: %s (plan_state=%v implement_state=%v failure_category=%v plan_resolved=%v). A top-level recovery requires the run's plan stage SUCCEEDED and its implement stage FAILED category-B; an in-place decomposition-child recovery requires the CHILD's own implement stage FAILED category-B and a plan resolvable via the parent walk. For category A/C/D use fishhawk_retry_stage instead",
					ae.Message, ae.Details["plan_state"], ae.Details["implement_state"], ae.Details["failure_category"], ae.Details["plan_resolved"])
			case "recovery_unsupported":
				return nil, ResumeRunOutput{}, fmt.Errorf(
					"recovery_unsupported: %s — start a fresh run with fishhawk_start_run", ae.Message)
			case "resume_unsupported_decomposed":
				// E72.62 / #4081: the target is a decomposed parent (or a flat
				// recovery of one). A flat, plan-stage-less recovery run can
				// never re-fan-out, so the backend refuses and mints nothing.
				// Name the restart verbs here rather than relying on the
				// backend's message carrying them.
				return nil, ResumeRunOutput{}, fmt.Errorf(
					"resume_unsupported_decomposed: %s (sub_plan_count=%v decomposed_child_count=%v). fishhawk_resume_run never mints a flat recovery run for a decomposed plan — it could not re-fan-out, so one implement stage would carry the whole decomposition against one implement timeout. Restart instead: if this run belongs to a campaign, restart the item with fishhawk_start_campaign_item_run; otherwise start a fresh run for the same issue with fishhawk_start_run (its plan stage re-decomposes and approving it fans the slices out again), and re-state the prior plan approval's conditions at the new plan gate. To re-drive ONE failed slice in place instead, point fishhawk_resume_run at that decomposition child's own run id (failed_child_run_ids)",
					ae.Message, ae.Details["sub_plan_count"], ae.Details["decomposed_child_count"])
			}
		}
		return nil, ResumeRunOutput{}, fmt.Errorf("recover run: %w", err)
	}
	bounded, berr := boundRunRowOutput(
		ResumeRunOutput{Run: *created, Idempotent: idempotent}, created.ID, r.responseBudget(req),
		func(o *ResumeRunOutput) []*Run { return []*Run{&o.Run} },
		func(o *ResumeRunOutput, e *Elisions) { o.Elisions = e })
	if berr != nil {
		return nil, ResumeRunOutput{}, fmt.Errorf("bound resume_run response: %w", berr)
	}
	return nil, bounded, nil
}
