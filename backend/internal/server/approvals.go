package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.yaml.in/yaml/v3"

	"github.com/kuhlman-labs/fishhawk/backend/internal/approval"
	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/budget"
	"github.com/kuhlman-labs/fishhawk/backend/internal/decisionindex"
	"github.com/kuhlman-labs/fishhawk/backend/internal/delegation"
	"github.com/kuhlman-labs/fishhawk/backend/internal/drive"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/operatorrole"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	"github.com/kuhlman-labs/fishhawk/backend/internal/policy"
	"github.com/kuhlman-labs/fishhawk/backend/internal/prompt"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
	"github.com/kuhlman-labs/fishhawk/backend/internal/stagecheck"
)

// AuditCompleteCheckName is the reserved name for the
// `fishhawk_audit_complete` check Fishhawk publishes (#229). Stage
// gates declare it like any other check; the backend self-derives
// its state from artifact + audit-log presence rather than pulling
// it from the stage_checks table.
//
// It is NOT a "blocking" check by construction (E64.44 / #3161): it
// blocks a merge only where the repository's branch protection makes
// it a required status check, which Fishhawk does not configure and
// did not read until the merge_gate readiness rung landed.
const AuditCompleteCheckName = "fishhawk_audit_complete"

// approvalRequest mirrors POST /v0/stages/{stage_id}/approvals's
// request body in docs/api/v0.openapi.yaml.
type approvalRequest struct {
	Decision string `json:"decision"`
	Comment  string `json:"comment,omitempty"`
	// RejectClass is the OPTIONAL structured classification of a plan
	// rejection (E75.1 / #3729): the closed set scope | approach |
	// verification | other. It is a RECORDING dimension only — it is
	// validated as a pure input check ahead of the stage fetch and recorded
	// verbatim on the approval_submitted audit payload under `reject_class`,
	// and it changes no gate behaviour and triggers no replan hint.
	//
	// It is deliberately ORTHOGONAL to the existing `reject_reason:
	// decompose_required` key, which the `--decompose` comment marker sets and
	// prompt.go reads back as the decomposed-replan hint. Decomposition is
	// requested with that marker, NOT with reject_class — a class named
	// decompose_required that did not actually trigger a decomposed replan
	// would be a trap, so it is NOT in the closed set and is refused 400 like
	// any other unknown value.
	//
	// Absent, and the explicitly-empty string, both record NO key, so every
	// existing row and every existing caller's body stay byte-identical and an
	// unclassified rejection indexes as unclassified. Declared here so the
	// DisallowUnknownFields decode accepts it; callers omit it (omitempty).
	RejectClass string `json:"reject_class,omitempty"`
	// PlanArtifactID is the plan the caller read and decided on. When it is not
	// the plan stage's newest plan the decision is refused 409 plan_changed and
	// nothing is recorded. See bindPlanDecision for a caller that omits it.
	PlanArtifactID *uuid.UUID `json:"plan_artifact_id,omitempty"`
	// ApproverGithubLogin is the resolved GitHub login of the acting
	// operator, threaded through by the MCP approve/reject tools (#751)
	// so the issue-thread status footer `@`-mentions the real login
	// rather than the raw token subject (e.g. brett@local-mcp). Optional
	// and supplementary for rendering only: the audit `approver` field
	// stays the token subject (provenance). Declared here so the
	// DisallowUnknownFields decode accepts it; SPA/CLI callers omit it
	// (omitempty) and are unaffected.
	ApproverGithubLogin string `json:"approver_github_login,omitempty"`
	// AddScopeFiles is an explicit, authoritative list of repo-relative
	// paths to fold into the implement stage's effective scope.files on
	// approve (#824). It replaces the brittle regex-scrape of the free-text
	// reason (#730), which silently misses directories, extensionless or
	// repo-root files, and described-but-not-spelled paths. A trailing
	// slash marks a directory whose created files stage under it. Recorded
	// on the approval audit payload and consumed by the prompt builder;
	// the #730 prose fold remains as a fallback. Declared here so the
	// DisallowUnknownFields decode accepts it; callers omit it (omitempty).
	AddScopeFiles []string `json:"add_scope_files,omitempty"`
	// RemoveScopeFiles is an explicit list of repo-relative paths to REMOVE
	// from the implement stage's effective scope.files on approve (#1726). It
	// is the inverse of AddScopeFiles: combined with it in the same approve
	// call, an operator expresses a scope REPLACE (remove old + add new) at
	// the plan gate with zero planner invocations. Removal subtracts from the
	// effective scope the prompt builder hands the runner, so every runner
	// gate (created-out-of-scope, category-B, scope-cap) honors it. Recorded
	// on the approval audit payload with before/after effective-scope lists.
	// Validated pre-Submit: each path must be repo-relative, present in the
	// current effective scope, and a removal that would empty a non-empty
	// scope is refused (an empty scope re-enables the runner's `git add -A`
	// fallback, disabling enforcement). Declared here so the
	// DisallowUnknownFields decode accepts it; callers omit it (omitempty) and
	// stay byte-identical to today.
	RemoveScopeFiles []string `json:"remove_scope_files,omitempty"`
	// AddScopeFilesToSlice is the per-slice counterpart of AddScopeFiles for a
	// DECOMPOSED plan (#2515). Flat add_scope_files is refused outright on a
	// decomposed plan (#2103) because a folded path fans into EVERY slice; this
	// map targets exactly ONE slice per path, keyed by the sub-plan TITLE or its
	// 0-based decimal index. The gate (checkSliceAddScopeFiles) canonicalises it
	// to index-keyed form and refuses — pre-Submit, before any approval row is
	// inserted — an unresolvable/ambiguous key, two keys naming one slice, a path
	// under two slices, a path whose ownership overlaps a DIFFERENT slice's
	// declared scope.files, an invalid path, and (fail-closed) a plan not
	// positively confirmed decomposed. Recorded on the approval_submitted audit
	// payload in canonical form and folded at implement-prompt-build time into
	// ONLY the requesting child's own slice. The gate runs on the PLAN stage
	// alone, so this field is recordable from the plan stage alone: an approve
	// of any other stage type ignores it entirely rather than recording an
	// ungated raw map (see the sliceAddScopeFiles local in
	// handleSubmitApproval). Declared here so the
	// DisallowUnknownFields decode accepts it; callers omit it (omitempty) and
	// stay byte-identical to today.
	AddScopeFilesToSlice map[string][]string `json:"add_scope_files_to_slice,omitempty"`
	// MoveScopeFilesToSlice is the slice-boundary MOVE channel for a DECOMPOSED
	// plan (#2596), the narrower cut the per-slice ADD channel deliberately
	// refuses (path_owned_by_another_slice). It is keyed EXACTLY like
	// AddScopeFilesToSlice — sub-plan TITLE (exact match wins) or 0-based decimal
	// index — but the key names the DESTINATION slice, and each value must ALREADY
	// be declared in the plan's decomposition scope. The SOURCE slice is DERIVED
	// from ownership (single-owner-file guarantees exactly one owner), so a move
	// leaves the file with one owner before and after — it cannot create the
	// add/add fan-in the add channel's refusal exists to prevent. The move changes
	// no total file count, so it does NOT ride in unionScopeAdds and consumes no
	// max_files_changed headroom. The gate (checkSliceMoveScopeFiles) canonicalises
	// it to index-keyed form and refuses — pre-Submit, before any approval row is
	// inserted — an unresolvable/ambiguous/duplicate key, a path under two
	// destination keys, a path also in add_scope_files_to_slice (the fields compose
	// in one call but must name disjoint paths), a path not declared in any slice's
	// scope (pointing at the add channel), a containment-only overlap
	// (move_requires_exact_owned_path), a no-op move to the owning slice, a move
	// that would empty the source slice, a plan not positively decomposed
	// (fail-closed), and a move ordering after a source/destination fan-out child
	// has left `pending` (409, fail-closed). Recorded on the approval_submitted
	// audit payload in canonical form (plus the resolved [{path,from_slice,to_slice}]
	// list) and folded at implement-prompt-build time onto BOTH sides of the move.
	// The gate runs on the PLAN stage alone, so this field is recordable from the
	// plan stage alone (see the sliceMoveScopeFiles local in handleSubmitApproval).
	// Declared here so the DisallowUnknownFields decode accepts it; callers omit it
	// (omitempty) and stay byte-identical to today.
	MoveScopeFilesToSlice map[string][]string `json:"move_scope_files_to_slice,omitempty"`
	// BindingAssertions is an OPTIONAL list of operator-declared,
	// deterministic binding-assertion checks (#1171). Each is a typed
	// substring assertion (file_contains | test_asserts) the operator
	// attaches at approval time so an explicit approval condition becomes
	// machine-checkable post-implement. Recorded on the approval audit
	// payload alongside add_scope_files and echoed on the implement
	// prompt-response; the runner decodes and evaluates them (slice 2).
	// Declared here so the DisallowUnknownFields decode accepts it; callers
	// omit it (omitempty) and stay byte-identical to today. Validated
	// pre-Submit via validateBindingAssertions — no enforcement happens at
	// approve time, only declaration validation.
	BindingAssertions []bindingAssertion `json:"binding_assertions,omitempty"`
	// ClaimsConcernIDs is an OPTIONAL list of plan-stage concern ids this
	// approval's binding condition answers (E48.9 / #1956). It is the
	// operator-confirmed, explicit lineage link (no NLP/heuristic matching):
	// each claimed concern auto-resolves to the terminal
	// addressed_by_condition state once ONE implement review returns a
	// confirming (non-reject) verdict — the operator's condition is the
	// authority, the reviewer the witness. Validated pre-Submit via
	// validateClaimsConcernIDs (approve-only, plan-stage-only, each id an OPEN
	// plan-stage concern of THIS run), so a malformed claim inserts no approval
	// row. Recorded on the approval_submitted audit payload alongside
	// binding_assertions and loaded back by loadApprovalConcernClaims. Declared
	// here so the DisallowUnknownFields decode accepts it; callers omit it
	// (omitempty) and stay byte-identical to today.
	ClaimsConcernIDs []string `json:"claims_concern_ids,omitempty"`
	// ClaimsAllOpenPlanConcerns is the OPTIONAL shorthand for the
	// read-both-reviews-then-approve case (E64.77 / #3318): instead of
	// hand-copying every open plan-stage concern id into ClaimsConcernIDs, set
	// this and the backend EXPANDS it at approve time into the run's full open
	// plan-stage concern id set, recording THOSE ids under the same
	// claims_concern_ids audit key — so the downstream #1956 resolution path is
	// byte-identical. The expansion is a SNAPSHOT taken during this request, not
	// a continuously-evaluated set: a concern raised after the approval is not
	// claimed. MUTUALLY EXCLUSIVE with ClaimsConcernIDs (400), approve-only and
	// plan-stage-only, validated pre-Submit by expandAllOpenPlanConcernClaims so
	// a malformed shorthand inserts no approval row. Declared here so the
	// DisallowUnknownFields decode accepts it; callers omit it (omitempty) and
	// stay byte-identical to today.
	ClaimsAllOpenPlanConcerns bool `json:"claims_all_open_plan_concerns,omitempty"`
	// AmendAcceptanceCriteria is the OPTIONAL operator channel for RETIRING,
	// RESTATING, or ADDING (#3181) an approved plan's acceptance criteria by id
	// at the plan gate (#2581). Plan-approval conditions reshape the design but never rewrite the
	// criteria, so the acceptance stage can validate the shipped behaviour
	// against a superseded contract and fail a correct implementation; this is
	// the explicit channel that fixes the contract at the same gate that
	// reshaped it. Each entry requires a reason (the reconstructable why), and a
	// restate or add additionally requires the statement. Validated pre-Submit
	// by checkAmendAcceptanceCriteria — named refusals including the
	// anti-silencing all-retired gate and the anti-substitution
	// all-operator-authored gate — so a malformed, contract-emptying or
	// contract-replacing amendment inserts no approval row. Recorded on the SAME approval_submitted
	// payload as the reason/add_scope_files/remove_scope_files that motivated it.
	// Declared here so the DisallowUnknownFields decode accepts it; callers omit
	// it (omitempty) and stay byte-identical to today.
	AmendAcceptanceCriteria []acceptanceCriteriaAmendment `json:"amend_acceptance_criteria,omitempty"`
	// ImplementModel is the OPTIONAL operator override for the implement
	// stage's model (#1013) — the highest rung of the implement-model
	// resolution ladder (deployment default < spec executor.model < plan
	// model_recommendation < this operator override). On a plan-stage
	// approve the gate resolves the full ladder with this as the operator
	// rung, validates the RESOLVED non-empty value against
	// ImplementAllowedModels.IsAllowed for the run's adapter (rejecting 422
	// plan_invalid_model, naming the resolved source, on an unknown model),
	// and emits the source-tagged model_resolved audit the runner spawn
	// routes through. Empty (the default) leaves resolution to the lower
	// rungs and stays byte-identical to today. Declared here so the
	// DisallowUnknownFields decode accepts it; callers omit it (omitempty).
	ImplementModel string `json:"implement_model,omitempty"`
	// PlanModel is the OPTIONAL operator override for the PLAN stage's model
	// (#1416) — the highest rung of the plan-model ladder (deployment default <
	// spec executor.model (plan stage) < this operator override). On a
	// plan-stage approve the gate resolves the plan ladder with this as the
	// operator rung and emits the plan stage's model_resolved audit; a
	// re-dispatched plan stage then spawns under the resolved value
	// (resolvePlanModelForRun reads the gate entry). Empty (the default) leaves
	// resolution to the lower rungs and stays byte-identical to today. Declared
	// here so the DisallowUnknownFields decode accepts it; callers omit it
	// (omitempty).
	PlanModel string `json:"plan_model,omitempty"`
	// ReviewModel is the OPTIONAL operator override for the REVIEW stage's model
	// (#1416) — the highest rung of the review-model ladder (deployment default
	// < spec executor.model (review stage) < this operator override). On a
	// plan-stage approve the gate resolves the review ladder with this as the
	// operator rung and emits the review stage's model_resolved audit; the
	// post-plan-gate implement review (and any post-gate re-review) then invokes
	// each reviewer under the resolved value (resolveReviewerInvocations reads
	// gateResolvedReviewModel). Per the operator's binding approval condition it
	// governs the implement review, NOT the already-completed plan review. Empty
	// (the default) leaves the reviewer on its spec model, byte-identical to
	// today. Declared here so the DisallowUnknownFields decode accepts it;
	// callers omit it (omitempty).
	ReviewModel string `json:"review_model,omitempty"`
	// Delegated opts the submission into the ADR-040 delegated-action
	// path (#1026): the operator agent asserts it acts under the
	// workflow's operator_agent.may_approve knob. The server NEVER
	// trusts that assertion — checkDelegation re-evaluates the named
	// condition against current run state at action time, refusing with
	// 403 delegation_not_configured (no effective block / knob,
	// fail-closed) or delegation_condition_unmet (named failed
	// predicate). When met, the approval's audit payload records
	// `delegated: "<condition>"`. Requests without the field are
	// byte-identical to today.
	Delegated bool `json:"delegated,omitempty"`
}

// approvalSubmitResponse is the 200 body for POST /v0/stages/{stage_id}/
// approvals (#986). On a first submission the three duplicate fields are
// omitted and the body is the bare Stage shape existing clients decode plus
// the additive acting-identity echo below. On a duplicate submission — same
// (stage, subject) pair — they label the no-op honestly: the prior decision
// stands, the stage state is unchanged, and no gates re-ran.
// prior_decision/prior_submitted_at come from the EXISTING approval row, so
// they are authentic provenance, not echoes of the new request.
//
// The acting-identity echo (#5227) names who the decision was recorded as,
// without any credential value:
//
//   - ApproverSubject is the RECORDED approval row's subject — the same value
//     the approval_submitted audit row carries as actor_subject. A delegated
//     approve therefore echoes operatorrole.DelegatedApprovalActorSubject, not
//     the caller's own subject. On a duplicate it is the PRIOR row's subject.
//   - CredentialKind classifies the credential that produced the recorded row
//     (identity.CredentialKind: session, static, oauth, oauth_as, mcp_run,
//     unrecorded, unknown). On a first submission that is this request's
//     credential. On a duplicate it is OMITTED: the approval row does not
//     record the credential that wrote it, and this request's credential would
//     describe the wrong row.
//   - OnBehalfOf names the caller's own subject when a delegated approve was
//     recorded under the delegated identity. It is OMITTED on a duplicate for
//     the same reason: the shared delegated row does not record which caller
//     wrote it.
type approvalSubmitResponse struct {
	stageResponse
	DuplicateSubmission bool   `json:"duplicate_submission,omitempty"`
	PriorDecision       string `json:"prior_decision,omitempty"`
	PriorSubmittedAt    string `json:"prior_submitted_at,omitempty"`
	ApproverSubject     string `json:"approver_subject,omitempty"`
	CredentialKind      string `json:"credential_kind,omitempty"`
	OnBehalfOf          string `json:"on_behalf_of,omitempty"`
}

// duplicateApprovalResponse labels a duplicate submission's 200 body with
// the prior approval row's decision, timestamp and recorded subject. It sets
// no credential_kind or on_behalf_of: the prior row records neither, and the
// current request's values would describe a different submission.
func duplicateApprovalResponse(stage *run.Stage, prior *approval.Approval) approvalSubmitResponse {
	return approvalSubmitResponse{
		stageResponse:       toStageResponse(stage),
		DuplicateSubmission: true,
		PriorDecision:       string(prior.Decision),
		PriorSubmittedAt:    prior.SubmittedAt.UTC().Format(time.RFC3339),
		ApproverSubject:     prior.ApproverSubject,
	}
}

// firstApprovalResponse is the first-submission 200 body: the advanced (or
// unchanged, below quorum) stage plus the acting-identity echo taken from the
// RECORDED approval row (#5227). credentialKind is the classification of the
// request identity that wrote that row.
func firstApprovalResponse(result *approveActionResult, credentialKind string) approvalSubmitResponse {
	out := approvalSubmitResponse{
		stageResponse:  toStageResponse(result.Stage),
		CredentialKind: credentialKind,
		OnBehalfOf:     result.OnBehalfOf,
	}
	if result.Recorded != nil {
		out.ApproverSubject = result.Recorded.ApproverSubject
	}
	return out
}

// validateApprovalComment enforces the approve-only binding-conditions byte cap
// (#2583). It refuses ONLY when decision == approve and the comment exceeds
// prompt.MaxApprovalConditionBytes, returning an actionable message naming the
// actual byte count, the cap, and the overflow — mirroring fixup.go's
// operator_concern refusal wording ("must not be silently truncated as a
// binding instruction"). The cap is measured in BYTES (len), matching the
// prompt builder's byte-based CapText, not characters. A reject is never
// refused: its comment feeds the advisory PriorRejectionFeedback channel, not
// binding conditions. Returns (true, "", nil) when the comment is admissible.
func validateApprovalComment(decision approval.Decision, comment string) (ok bool, message string, details map[string]any) {
	if decision != approval.DecisionApprove {
		return true, "", nil
	}
	if len(comment) <= prompt.MaxApprovalConditionBytes {
		return true, "", nil
	}
	msg := fmt.Sprintf(
		"approve comment is %d bytes; the maximum is %d (it is injected verbatim as a binding approval condition and must not be silently truncated as a binding instruction). Shorten the text, split it across multiple conditions, or move machine-checkable clauses into binding_assertions",
		len(comment), prompt.MaxApprovalConditionBytes)
	return false, msg, map[string]any{
		"field":          "comment",
		"bytes":          len(comment),
		"max_bytes":      prompt.MaxApprovalConditionBytes,
		"overflow_bytes": len(comment) - prompt.MaxApprovalConditionBytes,
	}
}

// rejectClasses is the CLOSED set a `reject_class` must name (E75.1 / #3729).
//
// `decompose_required` is deliberately ABSENT (operator binding condition 2):
// decomposition is requested with the existing `--decompose` comment marker,
// which writes `reject_reason: decompose_required` and is what actually
// injects the decomposed-replan hint into the next plan prompt. A reject_class
// of the same name would record the intent WITHOUT triggering the replan — a
// trap for the operator — so it is refused 400 like any other unknown value.
var rejectClasses = []string{"scope", "approach", "verification", "other"}

// validateRejectClass is a PURE input check on the optional `reject_class`
// field. It has no side effects and reads no state, which is why
// handleSubmitApproval calls it ahead of the stage fetch: a refusal inserts no
// approval row and advances nothing.
//
// Three outcomes:
//   - empty (absent, or an explicit "") is ALWAYS admissible — it records no
//     key, so a classless reject stays byte-identical to today;
//   - non-empty on a decision other than reject is refused
//     (rule=reject_class_requires_reject): an approve has no rejection to
//     classify, so accepting one would record a meaningless dimension;
//   - non-empty and outside rejectClasses is refused with a message NAMING
//     every allowed value, so the operator can correct it without reading the
//     source or the OpenAPI document.
func validateRejectClass(decision approval.Decision, rejectClass string) (ok bool, message string, details map[string]any) {
	if rejectClass == "" {
		return true, "", nil
	}
	if decision != approval.DecisionReject {
		return false, fmt.Sprintf(
				"reject_class is only meaningful on a reject decision; got decision=%q. Drop reject_class, or submit the decision as a reject",
				string(decision)),
			map[string]any{
				"field": "reject_class",
				"rule":  "reject_class_requires_reject",
				"got":   rejectClass,
			}
	}
	for _, allowed := range rejectClasses {
		if rejectClass == allowed {
			return true, "", nil
		}
	}
	return false, fmt.Sprintf(
			"reject_class %q is not one of the allowed values: %s. Decomposition is NOT requested with reject_class — include the --decompose marker in the comment, which sets reject_reason=decompose_required and injects the decomposed-replan hint",
			rejectClass, strings.Join(rejectClasses, ", ")),
		map[string]any{
			"field":   "reject_class",
			"got":     rejectClass,
			"allowed": rejectClasses,
		}
}

// handleSubmitApproval implements POST /v0/stages/{stage_id}/approvals.
//
// Per the OpenAPI contract:
//   - approve transitions the stage to succeeded
//   - reject fails the stage as category D (gate didn't pass —
//     same category SLA timeout uses, since both mean "no human
//     approval")
//
// Idempotency: a re-submission from the same authenticated subject
// returns the current stage state with a 200 labeled
// duplicate_submission (#986) — prior_decision/prior_submitted_at
// carry the existing row's provenance, no gates re-run, and no audit
// entries are emitted. The first decision wins for any_of-style gates.
func (s *Server) handleSubmitApproval(w http.ResponseWriter, r *http.Request) {
	// Human-executor review-gate actor refusal (E54.53 / #3041), placed AHEAD
	// of the write-scope check on purpose: a real run-bound fhm_ token does NOT
	// carry write:approvals, so behind requireWriteScope the message an
	// operator sees in production is insufficient_scope, which names nothing
	// about the executor constraint. See refuseAgentOnHumanReviewGate. It
	// no-ops (false) for every non-agent identity and for every stage that is
	// not an ADMITTED human-executor review gate, so the ladder below is
	// unchanged for every other caller.
	if s.refuseAgentOnHumanReviewGate(w, r) {
		return
	}
	if !s.requireWriteScope(w, r, "write:approvals") {
		return
	}
	if s.cfg.ApprovalRepo == nil || s.cfg.RunRepo == nil || s.cfg.AuditRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "approvals_unconfigured",
			"approvals endpoint requires approval, run, and audit repositories", nil)
		return
	}

	stageID, err := uuid.Parse(r.PathValue("stage_id"))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"stage_id must be a valid UUID",
			map[string]any{"field": "stage_id", "got": r.PathValue("stage_id")})
		return
	}

	var req approvalRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"request body is not valid JSON or contains unknown fields",
			map[string]any{"error": err.Error()})
		return
	}

	decision := approval.Decision(req.Decision)
	if !decision.Valid() {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"decision must be 'approve' or 'reject'",
			map[string]any{"field": "decision", "got": req.Decision})
		return
	}

	// Over-cap approve-comment refusal (#2583). An approve comment is injected
	// verbatim as BINDING approval conditions (#558) and capped at
	// prompt.MaxApprovalConditionBytes when the implement prompt is built. Refuse
	// an over-cap approve HERE — a pure input validation with no side effects,
	// placed before commentPtr is built and the stage is fetched — so the
	// operator sees the refusal (byte count, cap, overflow, how to shorten)
	// rather than having the tail of a binding instruction silently dropped at
	// prompt-build time, mirroring fixup.go's operator_concern refusal. A REJECT
	// is deliberately NOT refused: its comment feeds the advisory
	// PriorRejectionFeedback channel, not binding conditions, so an over-cap
	// reject stays admissible.
	if ok, msg, details := validateApprovalComment(decision, req.Comment); !ok {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed", msg, details)
		return
	}

	// Structured plan-rejection class (E75.1 / #3729). A PURE input check with
	// no side effects, placed here — beside validateApprovalComment and AHEAD
	// of the stage fetch — so an unknown or misplaced value never inserts an
	// approval row and never advances the gate.
	if ok, msg, details := validateRejectClass(decision, req.RejectClass); !ok {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed", msg, details)
		return
	}

	// Identity is set by the bearerAuth middleware (E4.5).
	// Anonymous callers can't approve once the demo loop is past
	// the bootstrap phase; in v0 we still accept anonymous
	// submissions and tag them so the audit trail is honest about
	// who acted (or didn't).
	ident := IdentityFrom(r.Context())
	subject := ident.Subject
	if subject == "" {
		subject = "anonymous"
	}

	var commentPtr *string
	if req.Comment != "" {
		commentPtr = &req.Comment
	}

	// Confirm the stage exists before recording. Lets us 404 cleanly
	// rather than INSERTing an approval against a non-existent
	// foreign key.
	stage, err := s.cfg.RunRepo.GetStage(r.Context(), stageID)
	if err != nil {
		if errors.Is(err, run.ErrNotFound) {
			s.writeError(w, r, http.StatusNotFound, "stage_not_found",
				"no stage with that id", map[string]any{"stage_id": stageID.String()})
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"get stage failed", map[string]any{"error": err.Error()})
		return
	}

	// ADR-018 (#311, #313): review-stage approval is owned by GitHub.
	// The PR merge event (#312) transitions the stage to succeeded;
	// branch protection's required-reviewers enforces the approver
	// list. Refuse the in-Fishhawk submission with a 409 + the PR
	// URL so the caller knows where the merge gate actually lives.
	// Plan-stage approvals are unaffected — Fishhawk's vote at plan
	// time is independent and has no GitHub-side equivalent.
	// ...but NOT every review stage: a review stage whose PERSISTED executor
	// is human, whose sole review spec stage also declares executor.human, and
	// which declares NO pull_request input is not GitHub-managed at all — it is
	// backlog_grooming's `confirm` gate, which had no approvable surface
	// anywhere (E54.53 / #3041). Admit exactly that shape; every other review
	// stage, and every resolution failure, keeps today's 409 (fail closed).
	if stage.Type == run.StageTypeReview {
		if reason := s.resolveReviewGateAdmission(r.Context(), stage); reason != reviewGateAdmitOK {
			s.rejectReviewStageApproval(w, r, stage, reason)
			return
		}
		if !s.requireReviewGateAttestation(w, r, stage, decision, req.Comment) {
			return
		}
	}

	// Authorization: when a RoleResolver is wired, the subject
	// must be in the gate's approvers list. Without the resolver,
	// any authenticated subject can approve — the v0 demo posture
	// before role resolution lands. See E4.4 (#50).
	if !s.checkApproverAuthorization(w, r, stage, subject) {
		return
	}

	// Duplicate pre-check (#986): a re-submission from the same subject
	// is answered BEFORE any plan gate runs — the labeled duplicate 200
	// below — so a duplicate can never re-emit gate audit entries
	// (e.g. plan_violates_budget) or 422 against a decision that already
	// stands. Authoritative read of the approval row for (stage,
	// subject); fail-open on a read error because Submit's
	// Inserted=false path is the race-safe second layer producing the
	// identical labeled response.
	//
	// A DELEGATED submission is recorded under the distinct
	// operatorrole.DelegatedApprovalActorSubject identity (#2381), so its
	// duplicate pre-check must look up THAT subject — otherwise a repeated
	// delegated submission would miss the pre-check (finding no row for the real
	// subject) and re-run the pre-Submit gates before Submit's Inserted=false
	// layer caught it. effectiveApprovalSubject is a read-only lookup, so running
	// it here BEFORE checkDelegation re-evaluates the rule is safe. A
	// non-delegated approve keeps looking up the real subject, byte-identical to
	// today.
	dupSubject := effectiveApprovalSubject(subject, req.Delegated)
	if prior := s.findPriorApproval(r.Context(), stageID, dupSubject); prior != nil {
		s.writeJSON(w, r, http.StatusOK, duplicateApprovalResponse(stage, prior))
		return
	}

	// Name the plan BEFORE any gate reads it: each gate loads the newest plan,
	// and Submit compares this id with the newest one under the stage lock.
	planArtifactID, refusal := s.bindPlanDecision(r.Context(), stage, decision, req.PlanArtifactID)
	if refusal != nil {
		s.writeError(w, r, refusal.status, refusal.code, refusal.message, refusal.details)
		return
	}

	// First-officer hold (ADR-089 D4, E85.6 / #4148): an APPROVE on a plan
	// stage (plan-kind) or a review stage (implement-kind) refuses 409
	// first_officer_finding_open while a first_officer concern is open — a
	// seat finding backed by a runner-attested failing specialist job. After
	// approver authorization and PRE-Submit like its sibling gates, so a
	// refused approve inserts no row; a read error is 500 (fail closed). A
	// reject is never held.
	if !s.refuseFirstOfficerApprovalHold(w, r, stage, decision) {
		return
	}

	// Delegated-action enforcement (ADR-040 / #1026): a delegated:true
	// submission must hold the may_approve condition against CURRENT run
	// state, re-evaluated server-side — never trusted from the client's
	// read of GET /v0/runs/{id}'s advisory delegation block. Placed
	// PRE-Submit like the plan gates so a refusal inserts no approval
	// row. Delegation covers the approve verb only: a reject is the
	// reviewer_reject judgment that always pages the human.
	//
	// Architectural-decision hold (#5507): AFTER checkDelegation (so
	// delegation_not_configured / delegation_condition_unmet still win
	// first) and still PRE-Submit, a delegated approve of a plan gate whose
	// newest standard_v1 plan declares a new_architectural_decision is
	// refused 403 architectural_decision_awaiting_captain — the same
	// predicate the #5265 auto-drive arm declines on. A non-delegated
	// approve never reaches this block.
	var delegatedRule string
	if req.Delegated {
		if decision != approval.DecisionApprove {
			s.writeError(w, r, http.StatusBadRequest, "validation_failed",
				"delegated submissions support decision 'approve' only; rejection is a human judgment (reviewer_reject pages the human)",
				map[string]any{"field": "delegated", "decision": req.Decision})
			return
		}
		// Read before the rule: the rule reads the run's latest round, so the
		// verdicts it accepts are this plan's when this plan's round is already
		// complete. A plan stored later is refused by Submit.
		ownRound := stage.Type != run.StageTypePlan || s.planReviewSettled(r.Context(), stage).delegable()
		rule, ok := s.checkDelegation(w, r, stage.RunID, delegation.ActionApprove)
		if !ok {
			return
		}
		delegatedRule = rule
		if !s.refuseDelegatedArchitecturalDecision(w, r, stage) {
			return
		}
		if !ownRound {
			s.writeError(w, r, http.StatusForbidden, "delegation_condition_unmet",
				"the newest plan has no complete review round of its own; a human decides this plan",
				delegationRefusalDetails(delegation.ActionApprove, map[string]any{
					"action": delegation.ActionApprove, "stage_id": stageID.String()}))
			return
		}
	}

	// Binding-assertion declaration validation (#1171): when an approve
	// carries binding_assertions, validate the typed open enum BEFORE
	// ApprovalRepo.Submit — like the other pre-Submit gates, a malformed
	// declaration inserts no approval row, so a retry with a corrected
	// declaration flows normally. No enforcement runs here; the runner
	// evaluates the assertions post-implement (slice 2). Reject/empty
	// approves skip this and stay byte-identical to today.
	if decision == approval.DecisionApprove && len(req.BindingAssertions) > 0 {
		if err := validateBindingAssertions(req.BindingAssertions); err != nil {
			s.writeError(w, r, http.StatusBadRequest, "validation_failed",
				err.Error(), map[string]any{"field": "binding_assertions"})
			return
		}
	}

	// Condition-claim declaration validation (E48.9 / #1956): when an approve
	// carries claims_concern_ids, validate each claimed id resolves to an OPEN
	// plan-stage concern of THIS run BEFORE ApprovalRepo.Submit — like the
	// binding_assertions gate, a malformed claim inserts no approval row so a
	// corrected retry flows normally. No resolution runs here; the confirming
	// implement-review hook resolves the claims post-implement. Reject / empty
	// approves skip this and stay byte-identical to today.
	if !s.validateClaimsConcernIDs(w, r, stage, req.Decision, req.ClaimsConcernIDs) {
		return
	}

	// Condition-claim SHORTHAND expansion (E64.77 / #3318): claims_all_open_plan_concerns
	// resolves to the run's open plan-stage concern ids HERE, pre-Submit, so a
	// malformed shorthand inserts no approval row (the same posture as
	// binding_assertions and claims_concern_ids) and the expanded ids ride the
	// existing claims_concern_ids channel from this point on. An approve that
	// omits the shorthand leaves effectiveClaimsConcernIDs at req.ClaimsConcernIDs
	// and is byte-identical to today.
	expandedClaims, claimsOK := s.expandAllOpenPlanConcernClaims(w, r, stage, req.Decision, req.ClaimsAllOpenPlanConcerns, req.ClaimsConcernIDs)
	if !claimsOK {
		return
	}
	effectiveClaimsConcernIDs := req.ClaimsConcernIDs
	if len(expandedClaims) > 0 {
		effectiveClaimsConcernIDs = expandedClaims
	}

	// Check author separation before the other predicates (#2358). No author
	// on record skips this rule. A failed read must leave the vote retryable.
	var checkedAuthor *string
	if decision == approval.DecisionApprove {
		if approvals, err := s.fetchApprovalsForStage(r.Context(), stage); err == nil && approvalsExcludeAuthor(approvals) {
			author, ok, err := s.resolveChangeAuthor(r.Context(), stage.RunID)
			if err != nil {
				s.writeChangeAuthorUnreadable(w, r, stageID, err)
				return
			}
			checkedAuthor = &author
			if ok && author == subject {
				s.writeError(w, r, http.StatusForbidden, "approver_is_change_author",
					"the change author cannot approve their own change on a quorum gate",
					map[string]any{"stage_id": stageID.String(), "subject": subject})
				return
			}
		}
	}

	// Approval-gate predicate resolution (E39.5 / #1710): when the stage's
	// gate carries an approvals block that sets min_permission and/or
	// member_of, and the submitter is a real human (not a delegated / agent
	// submission), resolve the predicate against the forge PRE-Submit. A
	// non-empty approvals.members list (#4116) is checked first, for EVERY
	// submission including delegated / agent ones, against the principal
	// (approvalPrincipal); an unlisted principal is refused 403. An
	// insufficient permission or non-membership rejects the approver (403,
	// no row inserted); an unresolvable forge (error / rate-limit / empty
	// repo) fails the gate closed with a retryable 503. On success the
	// resolved values thread into the approval_submitted row's
	// predicate_snapshot. Reject / legacy-gate / count-only paths skip this
	// entirely (predicateRes stays nil), byte-identical to today.
	var predicateRes *predicateResolution
	if decision == approval.DecisionApprove {
		res, ok := s.checkApprovalPredicates(w, r, stage, subject, req.Delegated)
		if !ok {
			return
		}
		predicateRes = res
	}

	// ADR-036 (#875): refuse a plan-stage approve while a configured
	// agent plan review is still in-flight. Placed BEFORE
	// ApprovalRepo.Submit (not in the res.Inserted block) so a refused
	// approval inserts no row — a retry once the review lands flows
	// normally through Submit → advanceStage. A post-Submit gate would
	// strand the stage on the idempotent-first-wins retry (Submit would
	// return Inserted=false and skip the advance block).
	//
	// resolvedModel, when non-nil, carries the source-tagged implement
	// model the model gate resolved on this plan-stage approve. It is
	// emitted as the model_resolved audit AFTER Submit+advance succeed
	// (the slice-1 reader routes it to the runner spawn). nil means no
	// emission — either a non-plan/reject path, or the gate read the run
	// row failed (fail-open: proceed, but emit nothing so the prompt path
	// falls through to live resolution rather than a shadowing empty
	// audit).
	var resolvedModel *ResolvedModel
	// sliceAddScopeFiles carries the CANONICAL per-slice add map
	// checkSliceAddScopeFiles produced, or nil. It is declared HERE, outside
	// the plan block, and assigned ONLY inside it, so the per-slice channel is
	// recordable from the PLAN STAGE ALONE — the one stage whose approve runs
	// the gate (#2515 fixup).
	//
	// This is deliberately NOT the write-back-onto-req threading
	// remove_scope_files uses: req outlives this block and feeds
	// approveActionParams unconditionally, so threading req.AddScopeFilesToSlice
	// would let a direct HTTP approve of a NON-plan stage (implement, review,
	// deploy) on the same run record a RAW, un-canonicalised, un-validated map
	// on its approval_submitted row — including the non-repo-relative paths
	// ("/etc/passwd", "../x") isRepoRelativePath refuses at the plan gate.
	// loadApprovalSliceAddScopeFiles scans by run + category with NO stage-type
	// filter, so numeric-keyed entries from such a row would then fold into a
	// decomposed child's implement scope, bypassing every enumerated refusal.
	// A local assigned only under the gate makes that unreachable by
	// construction rather than by a second check.
	var sliceAddScopeFiles map[string][]string
	// sliceMoveScopeFiles and sliceMovesResolved carry the CANONICAL per-slice
	// move map and its resolved [{path,from_slice,to_slice}] list
	// checkSliceMoveScopeFiles produced, or nil (#2596). Declared HERE, outside the
	// plan block, and assigned ONLY inside it — the identical #2598 plan-block-local
	// discipline sliceAddScopeFiles rests on: req outlives this block and feeds
	// approveActionParams unconditionally, so threading req.MoveScopeFilesToSlice
	// would let a direct HTTP approve of a NON-plan stage record a raw, ungated,
	// un-canonicalised move map, which the prompt-side loader (no stage-type filter
	// of its own beyond approvalEntryStageIsPlan) would then fold. A local assigned
	// only under the gate makes that unreachable by construction.
	var sliceMoveScopeFiles map[string][]string
	var sliceMovesResolved []movedPath
	// addScopeFiles and removeScopeFiles are the FLAT siblings of the per-slice
	// channel above, re-homed onto plan-block locals for the identical reason
	// (#2598). Both were previously threaded to approveActionParams straight off
	// req — add_scope_files verbatim, and remove_scope_files via a write-back
	// onto req.RemoveScopeFiles — and req outlives this block and feeds
	// approveActionParams UNCONDITIONALLY. So a direct HTTP approve of a NON-plan
	// stage (implement, review) on the same run recorded raw, un-trimmed,
	// un-validated lists on its approval_submitted row, because every gate that
	// validates them (checkRemoveScopeFiles, checkDecomposedAddScopeFiles) runs
	// only inside this block. loadApprovalAddScopeFiles /
	// loadApprovalRemoveScopeFiles then fold those lists into implement scope and
	// into the cap arithmetic. The removal channel is the sharper of the two:
	// validateRemoveScopeFiles' would-empty-a-non-empty-scope refusal is
	// plan-block-only, so an approve naming every scope path off the plan stage
	// would empty the effective scope and re-enable the runner's `git add -A`
	// fallback. Declared HERE and assigned ONLY inside the block, so non-plan
	// recording is unreachable by construction rather than by a second check.
	var addScopeFiles []string
	var removeScopeFiles []string
	// Acceptance-criteria amendment channel (#2581). Validated PRE-Submit like
	// every sibling gate — a refusal inserts no approval row, so a corrected
	// retry flows normally. Deliberately called OUTSIDE the approve+plan block:
	// the gate must REFUSE an amendment supplied on a reject or a non-plan stage
	// (R5) rather than silently dropping it, and a silent drop is exactly the
	// divergence between what the operator believes they retired and what the
	// chain records that this channel exists to prevent. Because the gate refuses
	// every non-plan/non-approve call, the returned slice can only be non-empty
	// for a plan-stage approve — so recording it is safe by construction, the
	// same property the #2598 plan-block locals give the scope channels. The
	// slash-command approval channel (issue_approval.go) passes no amendments and
	// is deliberately unchanged.
	amendAcceptanceCriteria, ok := s.checkAmendAcceptanceCriteria(w, r, stage, decision, req.AmendAcceptanceCriteria)
	if !ok {
		return
	}
	if decision == approval.DecisionApprove && stage.Type == run.StageTypePlan {
		if !s.checkPlanReviewSettled(w, r, stage) {
			return
		}
		// Decomposition / split_proposal exclusivity gate (#5392): refuse a
		// plan carrying BOTH, and fail closed when the plan cannot be read.
		// Placed FIRST among the plan gates after review-settled because it is
		// categorical (no override) and must precede every override-able gate.
		// PRE-Submit for the ADR-036 reason its siblings share: a refused
		// approve inserts no row. Before checkRemoveScopeFiles so a
		// remove_scope_files trim cannot launder the shape past the cap gate,
		// and before checkPlanBudget so the budget gate's decomposition credit
		// is granted only to a decomposition that WILL fan out (fan-out is
		// skipped for a plan carrying a split_proposal).
		if !s.checkPlanDecompositionSplitExclusive(w, r, stage) {
			return
		}
		// Gate-time scope removal (#1726): validate the remove_scope_files
		// shape and the two semantic fail-closed modes (path not in the
		// current effective scope; a removal that would empty a non-empty
		// scope) PRE-Submit, before the cap gate reads the post-removal count.
		// A refused approval inserts no row, so a corrected retry flows
		// normally. No-removal approves skip this entirely (empty slice).
		trimmedRemove, ok := s.checkRemoveScopeFiles(w, r, stage, req.AddScopeFiles, req.RemoveScopeFiles)
		if !ok {
			return
		}
		// Carry the trimmed removal paths to every downstream consumer
		// (checkPlanScopeCap, writeApprovalAudit, the prompt-builder subtraction)
		// so each subtracts the normalized scope path rather than the raw
		// whitespace-padded input (#1726). Without this a value like
		// " backend/b.go " passes the trimmed presence/empty checks yet fails to
		// subtract the actual scope entry backend/b.go downstream. Assigned to the
		// plan-block local (see its declaration above), never written back onto
		// req, so no non-plan-stage approve can carry this channel (#2598).
		removeScopeFiles = trimmedRemove
		// Single-owner-file gate (#2103): refuse an approve that supplies
		// add_scope_files on a DECOMPOSED plan, because an added path fans into
		// EVERY slice's effective scope (no per-slice add channel), guaranteeing
		// an add/add fan-in conflict. PRE-Submit for the same ADR-036 reason as
		// its siblings — a refused approve records no row, so a corrected retry
		// after re-planning the decomposition flows normally. Placed BEFORE the
		// scope-cap gate so this categorical (no-override) error precedes the
		// override-able cap error. Only add_scope_files is gated; a subtractive
		// remove_scope_files fan-out is harmless (removing an absent path no-ops).
		if !s.checkDecomposedAddScopeFiles(w, r, stage, req.AddScopeFiles) {
			return
		}
		// Carry the gate-cleared flat adds to the downstream consumers via the
		// plan-block local, never written back onto req, for the same reason as
		// the removal above and the per-slice map below (#2598).
		addScopeFiles = req.AddScopeFiles
		// Per-slice add channel (#2515): the decomposed-plan counterpart of the
		// flat add refused just above. Every ownership violation is enumerated
		// and refused PRE-Submit — before any approval row is inserted — for the
		// same ADR-036 reason as its siblings, and placed here so this
		// categorical (no-override) gate precedes the override-able cap error.
		sliceAdds, ok := s.checkSliceAddScopeFiles(w, r, stage, req.AddScopeFilesToSlice)
		if !ok {
			return
		}
		// Carry the CANONICAL (index-keyed, trimmed, sorted, deduped) map to the
		// downstream consumers — writeApprovalAudit and the prompt-side fold that
		// reads it back — so both see one canonical form regardless of whether
		// the operator keyed by title or by index. Assigned to the plan-block
		// local (see its declaration above), never written back onto req, so no
		// non-plan-stage approve can carry this channel.
		sliceAddScopeFiles = sliceAdds
		// Per-slice MOVE channel (#2596): the slice-boundary move the per-slice
		// add refuses (path_owned_by_another_slice). Called immediately AFTER
		// checkSliceAddScopeFiles so the add's canonical map is available for the
		// cross-channel disjointness check, and BEFORE checkPlanScopeCap so this
		// categorical (no-override) gate precedes the override-able cap error.
		// Every ownership/ordering violation is enumerated and refused PRE-Submit
		// for the same ADR-036 reason as its siblings. Deliberately NOT threaded
		// into unionScopeAdds below: a move changes neither the effective scope
		// union nor its count, so it consumes no cap or required-tests headroom.
		moves, movesResolved, ok := s.checkSliceMoveScopeFiles(w, r, stage, req.MoveScopeFilesToSlice, sliceAdds)
		if !ok {
			return
		}
		// Carry the CANONICAL (index-keyed, trimmed, sorted, deduped) move map
		// and its resolved [{path,from_slice,to_slice}] list to the downstream
		// consumers — writeApprovalAudit and the prompt-side two-sided fold that
		// reads them back. Assigned to the plan-block locals (see their
		// declaration above), never written back onto req.
		sliceMoveScopeFiles = moves
		sliceMovesResolved = movesResolved
		// Scope-cap gate (#983): refuse an approve whose effective scope
		// (plan scope.files ∪ add_scope_files ∖ remove_scope_files) exceeds
		// the implement stage's max_files_changed, unless the comment carries
		// --override-scope-cap. PRE-Submit for the same ADR-036 reason as
		// checkPlanReviewSettled: a refused approval must insert no row so
		// a retry after re-scope or with the override flows normally
		// (post-Submit, the idempotent-first-wins retry would skip gates).
		//
		// A per-slice add consumes cap headroom exactly like a flat add (#2515):
		// the flattened union rides in alongside add_scope_files so the number
		// the gate reports stays equal to the scope the prompt builder assembles.
		if !s.checkPlanScopeCap(w, r, stage, req.Comment,
			unionScopeAdds(addScopeFiles, sliceAdds), removeScopeFiles) {
			return
		}
		// Required-tests gate (#2660): refuse an approve whose effective
		// scope declares no test-shaped path while the implement stage
		// requires `tests_added_or_updated` and the scope carries testable
		// source — the deterministic category-B failure this shifts left.
		// Placed AFTER the cap gate (whose message is the more specific one
		// when a plan trips both) and BEFORE the budget gate. PRE-Submit for
		// the same ADR-036 reason as every sibling: a refused approve
		// inserts no row, so a corrected retry flows normally.
		if !s.checkPlanRequiredTests(w, r, stage, req.Comment,
			unionScopeAdds(addScopeFiles, sliceAdds), removeScopeFiles) {
			return
		}
		// Budget gate (#986): refuse an approve whose plan predicts a
		// runtime over the implement-stage budget, unless decomposition
		// or --override-budget satisfies it. PRE-Submit for the same
		// ADR-036 reason as its two siblings: a refused approval must
		// insert no row so a retry with the override flows normally
		// through Submit → advanceStage. Post-Submit (where this check
		// used to live), the 422 left a row behind and the documented
		// --override-budget retry dead-ended as an idempotent-first-wins
		// duplicate, silently stranding the stage.
		if !s.checkPlanBudget(w, r, stage, req.Comment) {
			return
		}
		// Periodic-budget escalation gate (#1371): refuse an approve once
		// the run's advisory periodic budget has escalated to the
		// ack_required/page tier, unless the comment carries --ack-budget.
		// PRE-Submit for the same ADR-036 reason as its siblings: a 422
		// must insert no row so an --ack-budget retry flows normally.
		if !s.checkPeriodicBudgetTier(w, r, stage, req.Comment) {
			return
		}
		// Model validity gate (#1339): BEFORE the allow-list, reject a
		// resolved model that is definitively not a real, currently-served
		// model for the run adapter (validity → policy → pricing layering).
		// Pre-Submit for the same ADR-036 reason as its siblings: a 422
		// inserts no row. Fail-OPEN everywhere (nil oracle, no/stale snapshot,
		// empty model) so the wired no-data oracle can never hard-fail prod.
		if runRow, rerr := s.cfg.RunRepo.GetRun(r.Context(), stage.RunID); rerr == nil {
			rmv := s.gateResolveImplementModel(r.Context(), runRow, req.ImplementModel)
			adapter := adapterForImplementAgent(specImplementExecutorAgent(runRow.WorkflowSpec, runRow.WorkflowID))
			if !s.checkModelValidityGate(w, r, stage, rmv.Value, adapter) {
				return
			}
		}
		// Model gate (#1013): resolve the implement-model ladder with the
		// operator override as the highest rung, then validate the RESOLVED
		// non-empty value against the per-adapter allow-list. PRE-Submit for
		// the same ADR-036 reason as its siblings: a 422 must insert no row
		// so a corrected re-approval flows normally. Fail-OPEN: an
		// empty/unconfigured allow-list accepts any model (IsAllowed). On a
		// pass, rm carries the resolution to emit post-advance.
		rm, ok := s.checkPlanModelAllowed(w, r, stage, req.ImplementModel)
		if !ok {
			return
		}
		resolvedModel = rm

		// Plan/review allow-list parity (#1416): the implement gate above
		// validates only the implement model. Validate the RESOLVED plan and
		// review models (the same ladders writeStageModelResolutions emits) against
		// their per-adapter allow-lists too, PRE-Submit for the same ADR-036 reason:
		// a 422 inserts no row so a corrected re-approval flows normally. Fail-OPEN
		// when a policy is unset (byte-identical to today).
		if !s.checkStageModelsAllowed(w, r, stage, req.PlanModel, req.ReviewModel) {
			return
		}
	}

	// Deploy gate (#1384 / E23.4 / ADR-038): the deploy stage's PRE-execution
	// approval gate. Unlike the post-hoc plan/review gates, a deploy stage's
	// effect IS the side effect, so the gate evaluates the deploy's pre-flight
	// constraints (allowed_environments / change_freeze / required_upstream)
	// BEFORE the approval advances the stage off the gate to dispatch.
	// PRE-Submit for the same ADR-036 ordering reason as the plan gates: a
	// refused approval inserts no row, so a corrected retry (e.g. with
	// --environment / --override-freeze) flows normally. Unlike the plan
	// gates' fail-open posture, checkDeployPreflight FAILS CLOSED (#1384,
	// operator binding condition 1): an unverifiable deploy is denied.
	if decision == approval.DecisionApprove && stage.Type == run.StageTypeDeploy {
		// write:deploy scope (ADR-038 / #1390): the deploy gate is an
		// operator bearer path, so it requires the deploy-specific scope on
		// top of the write:approvals the handler already enforced at entry.
		// requireWriteScope 401s anonymous, 403s a token missing the scope,
		// and exempts cookie sessions (OAuth callers carry no scope list).
		// Placed before checkDeployPreflight so an unauthorized caller never
		// reaches the pre-flight evaluation. The reject path is unaffected: a
		// deploy reject routes through advanceStage (not this approve-only
		// block), so a rejection still pages the human without write:deploy.
		if !s.requireWriteScope(w, r, "write:deploy") {
			return
		}
		// Plan hold: approving a deploy starts it.
		if !s.refuseDeployOutOfOrder(w, r, stage) {
			return
		}
		if !s.checkDeployPreflight(w, r, stage, req.Comment) {
			return
		}
	}

	// ADR-017 (#249, #253): the approval handler no longer gates on
	// stage_check state. Reviewers approve based on plan + diff;
	// GitHub branch protection blocks the merge until the repo's
	// required checks report green. fishhawk_audit_complete is
	// PUBLISHED as a Check Run (#231), but whether it is one of
	// those required checks is the repository's own configuration —
	// the merge_gate readiness rung reports it (E64.44 / #3161).
	// The live check state is still rendered on the review page via
	// GET /v0/stages/{id}/checks — it's informational, not a gate.

	// Gate-action core (E25.6 / ADR-047): the approval Submit + audit +
	// model-resolution emission + state advance + orchestrator handoff +
	// drive stamp + notifications are factored into approveStageAs, an
	// identity-parameterised service method the in-process campaign
	// auto-driver also calls. The HTTP handler owns every pre-Submit gate
	// above; the result/error it returns is rendered to HTTP here exactly as
	// the prior inline core did (duplicate 200, InvalidTransition 409, and
	// the two distinct submit/advance 500 messages).
	//
	// Delegation shadow stamp (ADR-085 rule 4 / E82.1 / #3778): captured
	// HERE — after every refusal gate, immediately before the decision — so it
	// evaluates the PRE-decision state, and recorded below only on a fresh
	// decision. Hooked in the handler, NOT inside approveStageAs, which the
	// campaign auto-driver also calls. Nil (never stamped) for a delegated
	// or agent submission.
	var shadow *pendingDelegationShadow
	if stage.State == run.StageStateAwaitingApproval {
		shadow = s.captureDelegationShadow(r.Context(), stage.RunID, delegation.ActionApprove, subject, req.Delegated)
	}
	result, err := s.approveStageAs(r.Context(), ident, approveActionParams{
		Stage:                     stage,
		Decision:                  decision,
		Comment:                   req.Comment,
		CommentPtr:                commentPtr,
		ApproverGithubLogin:       req.ApproverGithubLogin,
		AddScopeFiles:             addScopeFiles,
		RemoveScopeFiles:          removeScopeFiles,
		SliceAddScopeFiles:        sliceAddScopeFiles,
		SliceMoveScopeFiles:       sliceMoveScopeFiles,
		SliceMovesResolved:        sliceMovesResolved,
		BindingAssertions:         req.BindingAssertions,
		ClaimsConcernIDs:          effectiveClaimsConcernIDs,
		ClaimsAllOpenPlanConcerns: req.ClaimsAllOpenPlanConcerns,
		AmendAcceptanceCriteria:   amendAcceptanceCriteria,
		RejectClass:               req.RejectClass,
		DelegatedRule:             delegatedRule,
		ResolvedModel:             resolvedModel,
		PlanModel:                 req.PlanModel,
		ReviewModel:               req.ReviewModel,
		PredicateResolution:       predicateRes,
		CheckedAuthor:             checkedAuthor,
		PlanArtifactID:            planArtifactID,
	})
	if err != nil {
		var unreadable *changeAuthorUnreadableError
		if errors.As(err, &unreadable) {
			s.writeChangeAuthorUnreadable(w, r, stageID, unreadable.cause)
			return
		}
		var changed *approval.PlanChangedError
		if errors.As(err, &changed) {
			ref := planChangedRefusal(stageID, changed.Expected, changed.Newest)
			s.writeError(w, r, ref.status, ref.code, ref.message, ref.details)
			return
		}
		var changedStage *approval.StageMovedError
		if errors.As(err, &changedStage) {
			s.writeError(w, r, http.StatusConflict, "invalid_state_transition",
				"the plan stage changed while this decision was made and nothing was recorded; read the newest plan and decide again",
				map[string]any{"stage_id": stageID.String(), "from": string(stage.State), "state": changedStage.State})
			return
		}
		var aerr *approveActionError
		var behind run.ImplementNotFinishedError
		if !errors.As(err, &aerr) && errors.As(err, &behind) {
			s.writeDeployBehindImplement(w, r, stage, behind.ImplementStageID, behind.ImplementState)
			return
		}
		if errors.As(err, &aerr) && aerr.failedAt == gateActionAdvance {
			// Raced second approval (E50.15 / #2656): the approve advance is a
			// compare-and-swap anchored on the state this request observed, so a
			// concurrent approval that already advanced the stage refuses here
			// instead of silently re-running the post-approval hooks. Rendered
			// as the endpoint's ALREADY-DOCUMENTED 409 invalid_state_transition
			// — the losing approval is recorded, but it did not advance the run.
			var held run.ImplementNotFinishedError
			if errors.As(aerr.err, &held) {
				s.writeError(w, r, http.StatusConflict, "implement_not_finished",
					"the approval is recorded, but the implement stage was reopened in the same moment, so the deploy did not start; a recorded approval cannot be given again, so once that stage has finished, another approver has to approve, or cancel this run and start a new one",
					map[string]any{"stage_id": stageID.String(), "implement_stage_id": held.ImplementStageID.String(), "implement_state": string(held.ImplementState)})
				return
			}
			if overtakenDecision(aerr.err) {
				s.writeError(w, r, http.StatusConflict, "invalid_state_transition", overtakenDecisionMessage,
					map[string]any{"stage_id": stageID.String()})
				return
			}
			var sce run.StageStateChangedError
			if errors.As(aerr.err, &sce) {
				s.writeError(w, r, http.StatusConflict, "invalid_state_transition",
					aerr.err.Error(),
					map[string]any{"stage_id": stageID.String(),
						"from": sce.Expected, "state": sce.Actual})
				return
			}
			var inv run.InvalidTransitionError
			if errors.As(aerr.err, &inv) {
				s.writeError(w, r, http.StatusConflict, "invalid_state_transition",
					aerr.err.Error(),
					map[string]any{"stage_id": stageID.String(),
						"from": inv.From, "to": inv.To})
				return
			}
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"transition stage failed", map[string]any{"error": aerr.err.Error()})
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"submit approval failed", map[string]any{"error": err.Error()})
		return
	}

	if result.Duplicate != nil {
		s.writeJSON(w, r, http.StatusOK, duplicateApprovalResponse(stage, result.Duplicate))
		return
	}

	s.recordDelegationShadow(r.Context(), shadow, &stage.ID, string(decision), "approval_submitted", nil)
	s.writeJSON(w, r, http.StatusOK, firstApprovalResponse(result, approvalCredentialKind(ident)))
}

// gateActionStage names where in approveStageAs a failure occurred, so the
// HTTP handler can reproduce the two distinct 500 messages (Submit vs
// advance) plus the advance-only InvalidTransition → 409 mapping.
type gateActionStage int

const (
	gateActionSubmit gateActionStage = iota
	gateActionAdvance
)

// approveActionError wraps a failure from the advance step of approveStageAs
// so the caller can distinguish it from a Submit failure (the two map to
// different HTTP responses). A Submit failure is returned UNWRAPPED, so
// errors.As against *approveActionError is the discriminator.
type approveActionError struct {
	failedAt gateActionStage
	err      error
}

func (e *approveActionError) Error() string { return e.err.Error() }
func (e *approveActionError) Unwrap() error { return e.err }

type changeAuthorUnreadableError struct{ cause error }

func (*changeAuthorUnreadableError) Error() string { return "could not read the change author" }

func (s *Server) writeChangeAuthorUnreadable(w http.ResponseWriter, r *http.Request, stageID uuid.UUID, cause error) {
	s.writeError(w, r, http.StatusServiceUnavailable, "change_author_unreadable",
		"The change author could not be checked. This request recorded no vote. Try again.",
		map[string]any{
			"stage_id":       stageID.String(),
			"retryable":      true,
			"next_actions":   []string{"Retry the approval. If it still fails, check access to the run's audit log."},
			internalCauseKey: cause.Error(),
		})
}

// gateActionScopeError is returned by the extracted gate-action service
// methods (approveStageAs / fixupStageAs / retryStageAs) when the acting
// identity lacks the write scope the matching HTTP handler enforces. The
// HTTP path never produces it — the handler's requireWriteScope / inline
// hasScope check runs first and 401/403s before the service method is
// reached — but the in-process campaign auto-driver (E25.6 / ADR-047) calls
// the service methods directly, so the authz check must also live here or
// the auto-driver would act with an under-scoped identity (the authz
// regression #1445 flagged). The error is non-nil and surfaces to the
// driver as a dispatch failure; the actor never silently acts unauthorized.
type gateActionScopeError struct {
	scope string
}

func (e *gateActionScopeError) Error() string {
	return "identity is missing required scope: " + e.scope
}

// identityHasGateScope reports whether id is authorized for a gate action
// gated on any of scopes, mirroring the handler scope checks exactly: an
// anonymous identity is never authorized; a cookie-session identity
// (TokenID == "") is exempt from scope enforcement (OAuth callers carry no
// scope list, matching requireWriteScope and the fixup/retry inline checks);
// a token identity must carry at least one of scopes.
func identityHasGateScope(id Identity, scopes ...string) bool {
	if id.IsAnonymous() {
		return false
	}
	if id.TokenID == "" {
		return true
	}
	for _, sc := range scopes {
		if hasScope(id, sc) {
			return true
		}
	}
	return false
}

// approveActionParams carries the resolved inputs for approveStageAs. The
// HTTP handler computes them from the request body + every pre-Submit gate;
// the in-process campaign auto-driver (E25.6) supplies them directly.
type approveActionParams struct {
	Stage               *run.Stage
	Decision            approval.Decision
	Comment             string
	CommentPtr          *string
	ApproverGithubLogin string
	// PlanArtifactID is the plan the decision applies to, or nil for a stage or
	// decision that is not bound to one (bindPlanDecision).
	PlanArtifactID   *uuid.UUID
	AddScopeFiles    []string
	RemoveScopeFiles []string
	// SliceAddScopeFiles is the CANONICAL (index-keyed) per-slice add map the
	// #2515 gate produced, or nil when the approve carried none. Recorded on the
	// approval_submitted payload; the in-process campaign auto-driver leaves it
	// nil (it never targets a single slice). Only the HTTP handler's PLAN-stage
	// branch ever sets it — the gate that canonicalises and validates the map
	// runs there and nowhere else, so a non-plan-stage approve passes nil and
	// records nothing on this channel.
	SliceAddScopeFiles map[string][]string
	// SliceMoveScopeFiles is the CANONICAL (index-keyed) per-slice move map the
	// #2596 gate produced, or nil when the approve carried none. SliceMovesResolved
	// is its resolved [{path,from_slice,to_slice}] list. Both are recorded on the
	// approval_submitted payload; the in-process campaign auto-driver leaves them
	// nil (it never targets a slice). Only the HTTP handler's PLAN-stage branch
	// ever sets them — the gate that canonicalises and validates the map runs there
	// and nowhere else, so a non-plan-stage approve passes nil and records nothing.
	SliceMoveScopeFiles map[string][]string
	SliceMovesResolved  []movedPath
	BindingAssertions   []bindingAssertion
	ClaimsConcernIDs    []string
	// ClaimsAllOpenPlanConcerns records that the operator used the #3318
	// SHORTHAND rather than naming ids: ClaimsConcernIDs above already carries
	// the EXPANDED set, so this flag exists only so the approval_submitted
	// payload can reconstruct the operator's INTENT (including an expansion that
	// legitimately resolved to zero concerns). The in-process campaign
	// auto-driver leaves it false.
	ClaimsAllOpenPlanConcerns bool
	// AmendAcceptanceCriteria is the canonical amendment slice
	// checkAmendAcceptanceCriteria produced, or nil when the approve carried
	// none (#2581). Recorded on the approval_submitted payload; the in-process
	// campaign auto-driver leaves it nil. Only a PLAN-stage approve can carry a
	// non-empty value — the gate refuses the channel everywhere else.
	AmendAcceptanceCriteria []acceptanceCriteriaAmendment
	// RejectClass is the validated structured rejection class (E75.1 / #3729),
	// or "" when the request carried none. Recorded verbatim on the
	// approval_submitted payload for a REJECT only; the in-process campaign
	// auto-driver leaves it empty, so its rows stay byte-identical.
	RejectClass   string
	DelegatedRule string
	ResolvedModel *ResolvedModel
	PlanModel     string
	ReviewModel   string
	// PredicateResolution, when non-nil, carries the forge-resolved
	// min_permission / member_of values a satisfied approval-gate predicate
	// resolution produced (E39.5 / #1710). The HTTP handler stashes it from
	// checkApprovalPredicates; the in-process campaign auto-driver leaves it
	// nil (its snapshot records only the required values). Threaded into the
	// quorum-path predicate_snapshot's resolved fields.
	PredicateResolution *predicateResolution
	// CheckedAuthor is the author the handler read for its own check, empty
	// when none is on record. Nil means the check is still due.
	CheckedAuthor *string
}

// approveActionResult is approveStageAs's success outcome: either the
// advanced stage, or — when the (stage, subject) approval already existed —
// the prior approval row labelling a duplicate submission (no audit, no
// advance; the first decision stands).
//
// On a first submission Recorded is the approval row this call inserted and
// OnBehalfOf the caller's real subject when a delegated approve was remapped
// to the delegated identity (#2381); the HTTP handler echoes both in the 200
// (#5227). Both are unset on the duplicate outcome.
type approveActionResult struct {
	Stage      *run.Stage
	Duplicate  *approval.Approval
	Recorded   *approval.Approval
	OnBehalfOf string
}

// recorded stamps a first-submission result with the inserted approval row
// and the on-behalf-of subject, so every non-duplicate return of
// approveStageAs carries the recorded identity. A nil result (an error
// return) passes through.
func (r *approveActionResult) recorded(app *approval.Approval, onBehalfOf string) *approveActionResult {
	if r != nil {
		r.Recorded = app
		r.OnBehalfOf = onBehalfOf
	}
	return r
}

// approveStageAs performs the gate-action core of POST
// /v0/stages/{id}/approvals under the given identity: ApprovalRepo.Submit,
// the approval_submitted audit write, the model_resolved emissions
// (#1013/#1416), the state advance (advanceForDecision, which special-cases
// the deploy pre-execution gate), the orchestrator handoff on approve AND
// reject, the drive plan-approved stamp, and the plan-comment + sticky-status
// notifications. It is identity-parameterised so the HTTP handler and the
// in-process campaign auto-driver (E25.6 / ADR-047) drive the identical path
// and stamp identical audit.
//
// Ordering is preserved from the prior inline core: the audit + model writes
// precede advance (#1351) so a dispatch racing the transition observes them;
// the pre-advance Stage row is used for those writes (advance mutates only
// State, not the ID/RunID they read), and the advanced row drives the
// orchestrator/drive/notify steps. A Submit failure is returned unwrapped; an
// advance failure is wrapped in *approveActionError so the caller maps
// InvalidTransition → 409 and the two distinct 500 messages.
func (s *Server) approveStageAs(ctx context.Context, id Identity, p approveActionParams) (*approveActionResult, error) {
	// Enforce the approve gate's write scope on the acting identity. The HTTP
	// handler already gated via requireWriteScope, so this is a no-op on that
	// path; it is the authz check for the in-process campaign auto-driver,
	// which reaches this method directly (#1445).
	if !identityHasGateScope(id, "write:approvals") {
		return nil, &gateActionScopeError{scope: "write:approvals"}
	}
	// Resolve the acting subject from the identity with the same
	// "anonymous" fallback the handler applies, so the recorded
	// ApproverSubject (and the actor kind derived from it) is byte-identical
	// to the HTTP path.
	realSubject := id.Subject
	if realSubject == "" {
		realSubject = "anonymous"
	}
	// FIX 3 (#2381): a DELEGATED approval is recorded under the distinct
	// operatorrole.DelegatedApprovalActorSubject identity so #1709's
	// recorded-but-never-counted vote never occupies the operator's own approver
	// slot — leaving their later real approve free to insert a fresh counting row
	// instead of colliding as a #986 duplicate. effectiveApprovalSubject is the
	// single mapping (an already-agent / non-delegated subject is unchanged);
	// onBehalfOf preserves the real operator's subject on the audit row whenever
	// the remap fired.
	subject := effectiveApprovalSubject(realSubject, p.DelegatedRule != "")
	onBehalfOf := ""
	if subject != realSubject {
		onBehalfOf = realSubject
	}
	submit := approval.SubmitParams{
		StageID:         p.Stage.ID,
		ApproverSubject: subject,
		Decision:        p.Decision,
		Comment:         p.CommentPtr,
		Surface:         approval.SurfaceAPI,
		Observed:        observedPlanStage(p.Stage, p.PlanArtifactID),
	}
	if p.Stage.Type == run.StageTypeDeploy && p.Decision == approval.DecisionApprove {
		// Approving a deploy starts it, so the vote is recorded only when it may start.
		submit.Admit = func(ctx context.Context, tx pgx.Tx) error { return run.AdmitStart(ctx, tx, p.Stage.ID) }
	}
	// Resolve the author before Submit. A failure after insertion would
	// strand the vote because a retry is a duplicate. Keep fetchErr for the
	// post-Submit escalation check (#2374), distinct from a legacy nil block.
	var approvals *spec.Approvals
	var fetchErr error
	var changeAuthor string
	if p.Decision == approval.DecisionApprove {
		approvals, fetchErr = s.fetchApprovalsForStage(ctx, p.Stage)
		if p.CheckedAuthor != nil {
			changeAuthor = *p.CheckedAuthor
		} else if approvalsExcludeAuthor(approvals) {
			author, _, err := s.resolveChangeAuthor(ctx, p.Stage.RunID)
			if err != nil {
				return nil, &changeAuthorUnreadableError{cause: err}
			}
			changeAuthor = author
		}
	}
	res, err := s.cfg.ApprovalRepo.Submit(ctx, submit)
	if err != nil {
		return nil, err
	}

	// Only the FIRST submission for this approver triggers a stage
	// transition. A concurrent second submission that lost the race past the
	// duplicate pre-check gets the same labeled duplicate 200 the pre-check
	// produces.
	if !res.Inserted {
		return &approveActionResult{Duplicate: res.Approval}, nil
	}

	// Channel is recorded on every approval row (ADR-055 additive
	// enrichment), independent of whether quorum applies.
	channel := approvalChannel(id, p.DelegatedRule != "")

	if approvals == nil {
		// The two situations a nil block conflates (#2374): "this gate
		// declares no approvals block" (nil, no error) and "we could not read
		// the spec" (nil after a fetch ERROR). Only the first is a gate whose
		// requirement is KNOWN to be the legacy first-vote one. On the second
		// the baseline is unknown, and falling through to first-vote-advances
		// would clear an ESCALATED gate on a single vote — skipping both the
		// escalated count and the baseline predicates. That path is reachable
		// WITHOUT the pre-Submit gate checkApprovalPredicates hardens: the
		// campaign auto-driver calls this method directly (autodrive.go), and
		// the legacy path advances on a first vote regardless of the agent
		// floor that would otherwise keep it uncounted.
		//
		// So on a fetch error, resolve the escalations and fail toward NOT
		// ADVANCING when one is firing — or when the resolver itself errored,
		// which leaves us unable to tell whether one is. Same rule and same
		// words as the post-Submit escErr branch below: the escalated
		// requirement is unknown, so an advance could clear a gate an
		// escalation had raised. A true no-approvals gate (nil block, NO fetch
		// error) keeps first-vote-advances byte for byte.
		if fetchErr != nil {
			escReq, escErr := s.resolveStageEscalations(ctx, p.Stage)
			if escErr != nil || !escReq.IsZero() {
				s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
					"approval: gate approvals block unreadable while an escalation is firing; not advancing the gate",
					slog.String("stage_id", p.Stage.ID.String()),
					slog.String("error", fetchErr.Error()),
					slog.Bool("escalation_unevaluable", escErr != nil),
				)
				// Recorded but not counted toward an unknown requirement: the
				// row stands (a corrected retry is a duplicate, not a second
				// vote), and the stage stays awaiting_approval until the
				// baseline is readable again. No predicate_snapshot — nothing
				// about the effective requirement is known to snapshot.
				s.writeApprovalAudit(ctx, p.Stage, res.Approval, p.Comment, p.ApproverGithubLogin, p.AddScopeFiles, p.RemoveScopeFiles, p.SliceAddScopeFiles, p.SliceMoveScopeFiles, p.SliceMovesResolved, p.BindingAssertions, p.ClaimsConcernIDs, p.ClaimsAllOpenPlanConcerns, p.AmendAcceptanceCriteria, p.DelegatedRule, id.AuthMethod, channel, onBehalfOf, p.RejectClass, nil)
				s.notifyStatusUpdate(ctx, p.Stage.RunID, "approval_submit")
				return (&approveActionResult{Stage: p.Stage}).recorded(res.Approval, onBehalfOf), nil
			}
		}
		// Legacy / no-approvals path: first vote advances, unchanged from
		// today except the additive identity{provider,subject}/channel
		// enrichment (ADR-055 record leg) on the approval_submitted row. No
		// predicate_snapshot — the gate declares no approvals block
		// (operator binding condition 2).
		s.writeApprovalAudit(ctx, p.Stage, res.Approval, p.Comment, p.ApproverGithubLogin, p.AddScopeFiles, p.RemoveScopeFiles, p.SliceAddScopeFiles, p.SliceMoveScopeFiles, p.SliceMovesResolved, p.BindingAssertions, p.ClaimsConcernIDs, p.ClaimsAllOpenPlanConcerns, p.AmendAcceptanceCriteria, p.DelegatedRule, id.AuthMethod, channel, onBehalfOf, p.RejectClass, nil)
		out, err := s.finishApprovalAdvance(ctx, p, res)
		return out.recorded(res.Approval, onBehalfOf), err
	}

	// Read the author again: one can be recorded between the check and the
	// vote. If this read fails the checked answer stands, because the stored
	// vote could not be retried. Gates that allow the author need it only for
	// submitter_class.
	if author, _, err := s.resolveChangeAuthor(ctx, p.Stage.RunID); err == nil {
		changeAuthor = author
	}
	// A delegated or agent-kind vote is recorded but never counts toward
	// the human quorum.
	submitterAgent := actorKindForSubject(res.Approval.ApproverSubject) == audit.ActorAgent
	delegated := submitterAgent || p.DelegatedRule != ""
	if delegated {
		channel = "delegated"
	}

	// Threading `not:` through the COUNT as well as the pre-Submit 403 is
	// load-bearing, not belt-and-braces (#2358): gating only the 403 would
	// RECORD a permitted author's approval and then decline to COUNT it,
	// leaving quorum permanently one short — the same wedge presenting as a
	// stuck gate rather than a clean 403, and strictly harder to diagnose
	// than the bug being fixed. Both reads parse the same immutable cached
	// spec bytes off the same run row within one request, so the 403 gate
	// and the count can never disagree on `not:`.
	excludeAuthor := approvalsExcludeAuthor(approvals)
	// Enumerate (not just count) the distinct eligible approvers: the plain
	// count feeds the common path, and the SUBJECT list feeds the escalation
	// re-validation below (#2227).
	subjects := s.distinctEligibleApproverSubjects(ctx, p.Stage.RunID, p.Stage.ID, changeAuthor, excludeAuthor)
	eligibleCount := len(subjects)

	// The escalation raise is applied at the COUNT as well as at the
	// pre-Submit 403 (E53.4 / #2227), for the same #2358 reason `not:` had to
	// be: raising only the 403 would record an approval the gate then declines
	// to count, wedging it one short — a stuck gate is strictly harder to
	// diagnose than a clean refusal. Both reads resolve from the same
	// immutable cached spec bytes on the same run row within one request, so
	// the two can never disagree about what fired.
	//
	// A resolver ERROR here is not a 503: this is the post-Submit path, where
	// the approval row is already inserted, and the pre-Submit gate
	// (checkApprovalPredicates) has already refused an unevaluable escalation
	// with a retryable 503. Fail toward NOT ADVANCING — the escalated
	// requirement is unknown, so an advance could clear a gate an escalation
	// had raised.
	escReq, escErr := s.resolveStageEscalations(ctx, p.Stage)
	if escErr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"approval: escalation resolution failed; not advancing the gate",
			slog.String("stage_id", p.Stage.ID.String()),
			slog.String("error", escErr.Error()),
		)
	}
	effective := effectiveApprovals(approvals, escReq)
	required := effective.count
	gateUnreachable := escErr != nil

	// approvals.members COUNT-TIME filter (#4116). The pre-Submit members leg
	// (checkApprovalPredicates) refuses an unlisted principal before any row
	// is inserted, but two paths reach this method without it: the
	// in-process campaign auto-driver, and a row recorded before members was
	// enforced. So the distinct eligible approvers are filtered through the
	// same identity.SubjectListed rule here, BEFORE the escalated forge
	// re-validation below (which then iterates the filtered set). Delegated
	// rows are untouched by this: they are recorded under the synthetic
	// subject, which the agent floor and the delegated set already exclude.
	//
	// The run row is read for its forge (a plain member is qualified with
	// it) with a DIRECT s.cfg.RunRepo.GetRun call in this function's own body
	// — the T12 fixture (callerScopedGetRunFailRepo) matches on the immediate
	// caller. A read failure fails toward NOT ADVANCING (the post-Submit
	// posture; there is no 503 here), never toward a guessed github forge.
	if len(effective.members) > 0 {
		runRow, rerr := s.cfg.RunRepo.GetRun(ctx, p.Stage.RunID)
		if rerr != nil || runRow == nil {
			gateUnreachable = true
			errMsg := "run row missing"
			if rerr != nil {
				errMsg = rerr.Error()
			}
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"approval: run row unreadable for the approvals.members count-time filter; not advancing the gate",
				slog.String("stage_id", p.Stage.ID.String()),
				slog.String("error", errMsg),
			)
		} else {
			subjects = filterListedSubjects(subjects, effective.members, observationForgeID(runRow.InstallationRef))
			eligibleCount = len(subjects)
		}
	}

	// Cross-request TOCTOU closure (#2227). The plan scope the escalation
	// matches against is MUTABLE (a scope amendment can move the plan into an
	// escalated path between two approvals), so an approval recorded while the
	// escalation was NOT firing was never membership-checked at Submit
	// (checkApprovalPredicates enforces the forge predicate at INSERT time) — yet
	// the plain distinct-approver count would still credit it toward a quorum the
	// escalation has since RAISED to require member_of / min_permission. That
	// would let a matching change clear on an approval that never satisfied its
	// current membership constraint. So when the fired escalation carries a forge
	// predicate, re-resolve it against the forge for every counted approver and
	// keep only those who satisfy it NOW. It runs ONLY when the ESCALATION raised
	// a forge predicate, so a run with no escalation, a count-only escalation, or
	// a purely BASELINE forge predicate (already enforced at every Submit, no
	// TOCTOU) pays no count-time forge calls — the E39.5 native member_of path is
	// byte-identical to today. A forge that cannot resolve a counted approver
	// makes the gate unreachable this pass (fail closed), the same not-advancing
	// posture the escErr branch takes, since the post-Submit path has no 503.
	if !gateUnreachable && (escReq.MinPermission != "" || len(escReq.MemberOf) > 0) {
		if satisfied, ok := s.countEscalatedForgeApprovers(ctx, p.Stage, subjects, effective); ok {
			eligibleCount = satisfied
		} else {
			gateUnreachable = true
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"approval: escalated forge predicate unresolved for a counted approver; not advancing the gate",
				slog.String("stage_id", p.Stage.ID.String()),
			)
		}
	}

	if gateUnreachable {
		// Unknown or unverifiable requirement: make the gate unreachable this
		// pass rather than advance it at a possibly-unescalated or unverified
		// count.
		required = eligibleCount + 1
	}
	// A delegated/agent submission never advances the gate even if the count
	// otherwise suffices — it does not itself count and no human vote is
	// implied by it.
	reached := !delegated && eligibleCount >= required

	snapshot := &predicateSnapshot{
		CountRequired:  required,
		CountEligible:  eligibleCount,
		Identity:       snapshotIdentityFor(res.Approval.ApproverSubject),
		SubmitterClass: submitterClass(res.Approval.ApproverSubject, changeAuthor, submitterAgent),
		AuthMethod:     id.AuthMethod,
		Channel:        channel,
		MinPermission:  effective.minPermission,
		MemberOf:       approvals.MemberOf,
		QuorumReached:  reached,
	}
	// Record that an escalation is what made this gate stricter, and the full
	// membership conjunction it enforced, so the raise is explainable from the
	// audit row alone. Additive + omitempty — a run with no fired escalation
	// serialises byte-identically to today.
	if !escReq.IsZero() {
		snapshot.Escalated = true
		snapshot.EscalatedMemberOf = effective.memberOf
	}
	// The gate's approvals.members allow-list (#4116), recorded as declared.
	// Additive + omitempty: a gate without members is byte-identical.
	if len(effective.members) > 0 {
		snapshot.Members = effective.members
	}
	// Record the forge-resolved predicate outcome on the counted-approver
	// row when the handler resolved it (E39.5 / #1710). The campaign
	// auto-driver / agent path leaves PredicateResolution nil, so its
	// snapshot records only the required values — byte-identical to today.
	if p.PredicateResolution != nil {
		snapshot.ResolvedPermission = p.PredicateResolution.ResolvedPermission
		snapshot.MemberResolved = p.PredicateResolution.MemberResolved
		snapshot.PredicateResult = "satisfied"
		snapshot.MembersPrincipal = p.PredicateResolution.MembersPrincipal
		snapshot.MembersListed = p.PredicateResolution.MembersListed
		snapshot.MembersCredential = p.PredicateResolution.MembersCredential
	}
	// Persist the enriched approval audit BEFORE any advance (#1351) so a
	// dispatch racing the transition observes it. Best-effort append.
	s.writeApprovalAudit(ctx, p.Stage, res.Approval, p.Comment, p.ApproverGithubLogin, p.AddScopeFiles, p.RemoveScopeFiles, p.SliceAddScopeFiles, p.SliceMoveScopeFiles, p.SliceMovesResolved, p.BindingAssertions, p.ClaimsConcernIDs, p.ClaimsAllOpenPlanConcerns, p.AmendAcceptanceCriteria, p.DelegatedRule, id.AuthMethod, channel, onBehalfOf, p.RejectClass, snapshot)

	if !reached {
		// Recorded but below quorum (or a delegated/agent submission that
		// never counts): surface the state change but do NOT advance — the
		// stage stays awaiting_approval until approvals.count distinct
		// eligible approvers vote.
		s.notifyStatusUpdate(ctx, p.Stage.RunID, "approval_submit")
		return (&approveActionResult{Stage: p.Stage}).recorded(res.Approval, onBehalfOf), nil
	}
	out, err := s.finishApprovalAdvance(ctx, p, res)
	return out.recorded(res.Approval, onBehalfOf), err
}

// finishApprovalAdvance performs the post-audit tail shared by the legacy
// first-vote path and the quorum-reached path: the model_resolved emissions
// (#1013/#1416), the state advance (advanceForDecision, which special-cases
// the deploy pre-execution gate), the orchestrator handoff on approve AND
// reject, the drive plan-approved stamp, and the plan-comment + sticky-status
// notifications. The approval_submitted audit row is already written by the
// caller. An advance failure is wrapped in *approveActionError so the caller
// maps InvalidTransition → 409 and the two distinct 500 messages.
func (s *Server) finishApprovalAdvance(ctx context.Context, p approveActionParams, res *approval.SubmitResult) (*approveActionResult, error) {
	// Model resolution (#1013, extended #1416): emit the source-tagged
	// model_resolved audit entries the gate computed on this plan-stage
	// approve. Emitted even when a resolution is empty (the readers treat it
	// as a deliberate default spawn); must precede advance for the same race
	// reason as the approval audit. A nil ResolvedModel (GetRun fail-open, or
	// a non-plan/reject path) emits NOTHING.
	if p.ResolvedModel != nil {
		s.writeStageModelResolutions(ctx, p.Stage, res.Approval, *p.ResolvedModel, p.PlanModel, p.ReviewModel)
	}

	// Split-filing single-flight claim (#3925), plan-stage approve only, taken
	// BEFORE the advance so a concurrent resume sees it no later than the stage
	// commit. A caller that OBSERVED the stage already succeeded is a same-state
	// re-approval and claims exclusively; every other caller is a first approval.
	// E50.16 coexistence: same-stage first approvals may co-hold and are
	// serialized only by the approve CAS below (its loser never reaches the
	// launch); re-approvals and the resume verb are refused by the registry. A
	// refused claim leaves hold nil and never fails or refuses the approval. The
	// defer releases the hold on every path the launch does not take it over
	// (the advance-error return, the CAS loser, a non-launch outcome).
	var splitHold *splitFilingHold
	if p.Decision == approval.DecisionApprove && p.Stage.Type == run.StageTypePlan && s.splitFiling != nil {
		kind := splitHoldFirstApproval
		if p.Stage.State == run.StageStateSucceeded {
			kind = splitHoldReapproval
		}
		splitHold = s.splitFiling.claim(kind, p.Stage.RunID, p.Stage.ID)
	}
	splitHoldOwned := false
	defer func() {
		if !splitHoldOwned {
			splitHold.release()
		}
	}()

	advanced, err := s.advanceForDecision(ctx, p.Stage, p.Decision, p.PlanArtifactID)
	if err != nil {
		return nil, &approveActionError{failedAt: gateActionAdvance, err: err}
	}

	// Acceptance-stage omission (E72.1 / #3325): when the approved plan
	// declares verification.acceptance_surface: none, record the
	// acceptance_stage_omitted marker and THEN delete the run's pending
	// acceptance stage. It runs HERE — after the approve-advance CAS admitted
	// exactly this approval, and BEFORE the Orchestrator.Advance block — so
	// the orchestrator never observes a stage the plan declared moot (it
	// would otherwise dispatch or short-circuit it). Marker-first ordering
	// makes the stage-less-and-marker-less state unreachable: a failure
	// between the two writes leaves the run with its stage and is repaired by
	// the next approval. Best-effort like the sibling hooks below — it never
	// unwinds the approval; a plan without the declaration is a no-op with no
	// audit read at all.
	if p.Decision == approval.DecisionApprove && advanced.Type == run.StageTypePlan {
		s.omitAcceptanceStageForSurfaceNone(ctx, advanced)
	}

	// Hand off to the orchestrator on both approve AND reject — approve
	// dispatches the next stage; reject walks the run's state machine to
	// terminal. Best-effort: the gate already passed/rejected and the audit
	// row is in place, so an orchestration failure logs and lets a follow-up
	// call recover.
	if s.cfg.Orchestrator != nil {
		if _, err := s.cfg.Orchestrator.Advance(ctx, advanced.RunID); err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelError,
				"orchestrator advance failed",
				slog.String("run_id", advanced.RunID.String()),
				slog.String("stage_id", advanced.ID.String()),
				slog.String("error", err.Error()),
			)
		}
	}

	// Drive (#1023): a plan-gate approval on a drive-enabled run is the
	// plan_approved_dispatch transition point — stamp it after the
	// orchestrator block so the entry documents an advance that was actually
	// attempted.
	if p.Decision == approval.DecisionApprove && advanced.Type == run.StageTypePlan {
		s.recordDrivePlanApproved(ctx, advanced)
		// On-approval split-proposal child filing (#2057, E50.5), DETACHED
		// (#3925): when the approved stage's own plan artifact carries a
		// split_proposal, file the phased children on a bounded goroutine that
		// survives the request (split_filing_detach.go). Best-effort like
		// recordDrivePlanApproved above — no outcome here ever fails or unwinds
		// the approval the gate already recorded; a plan without a
		// split_proposal no-ops silently.
		if s.splitFilingPreLaunch != nil {
			s.splitFilingPreLaunch(advanced)
		}
		splitHoldOwned = true // startSplitFilingDetached releases or hands it off
		switch s.startSplitFilingDetached(ctx, advanced, splitHold) {
		case splitFilingBusy:
			s.logSplitFilingWarn(ctx, advanced.RunID,
				"skipped; another split filing for this run holds the single-flight registry",
				"once the in-flight filing settles (at most its budget_seconds), if fishhawk_get_plan shows no split_filing, "+
					"call POST /v0/runs/"+advanced.RunID.String()+"/split-filing/resume; a missing split_children_filed is not "+
					"proof of progress, and that call answers 409 split_filing_in_progress while a filing still runs")
		}
		// On-approval live-validation walk filing (#2045, E48.35): when the
		// approved plan carries any requires_live_validation acceptance
		// criterion, auto-file (or, on a re-approval, idempotently no-op on) a
		// chore-type operator-validation walk and record a durable marker so the
		// pending live check is surfaced rather than shipped silently
		// unvalidated. Best-effort like the split filing above — a
		// failure logs and never unwinds the approval; a plan with no marked
		// criterion no-ops.
		s.fileOrLinkLiveValidationWalk(ctx, advanced)
		// On-approval predicted-runtime stamp (E48.62 / #2489): cache the
		// approved plan's predicted_runtime_minutes onto the run row so the
		// MCP surface can derive its advertised stage-wait poll cadence from
		// a plain column instead of an artifact fetch per status read.
		// Best-effort like the three above — a failure logs and never unwinds
		// the approval the gate already recorded; a plan with no prediction
		// (or a RunRepo that does not implement the setter) no-ops.
		s.recordPlanPredictedRuntime(ctx, advanced)
	}

	// Plan-comment re-render (#377): a plan-stage approve or reject re-fires
	// the plan-on-issue hook. Best-effort: notifyPlanReady logs but never
	// unwinds the approval.
	if advanced.Type == run.StageTypePlan {
		s.notifyPlanReady(ctx, advanced.RunID, advanced)
		// On-approval grooming apply (E54.19 / #2822): when the approved plan
		// stage carries a grooming_report, apply its HYGIENE-class mutations
		// through workmgmt.ApplyGrooming — the production caller that seam was
		// reserved for. Best-effort like the block above: the gate already
		// passed and its approval row is in place, so a failure logs and never
		// unwinds the approval.
		//
		// THE PLACEMENT IS DELIBERATE AND IS ITSELF PART OF THE CONTROL. This
		// is the TYPE-only plan block, not the DecisionApprove block above, and
		// the decision is PASSED rather than implied — so "a rejected report
		// applies nothing" lives in applyApprovedGrooming as a guard whose
		// deletion is observable on the reject path. Nesting the call inside the
		// approve-only block would make that governance property structurally
		// untestable, and therefore unproven.
		s.applyApprovedGrooming(ctx, advanced, p.Decision)
		// On-approval upkeep apply (#3924): when the decided plan stage carries
		// the run's recorded upkeep_report, settle its capture window and, on
		// approve only, file the captain-approved non-duplicate findings
		// through the work-item core. It NEVER creates a run. Best-effort like
		// the grooming hook above — a failure degrades to a named audit row and
		// never unwinds the approval.
		//
		// THE PLACEMENT IS PART OF THE CONTROL, exactly as for grooming: this is
		// the TYPE-only block and the decision is PASSED, so "a rejected upkeep
		// report files nothing and settles its window rejected" lives in
		// applyApprovedUpkeep as a guard whose deletion is observable on the
		// reject path.
		s.applyApprovedUpkeep(ctx, advanced, p.Decision)
		// On-approval comms apply (#4017): when the decided plan stage carries
		// the run's recorded comms_report, settle its capture window and, on a
		// ratified approve only, file the captain-approved drafts through the
		// work-item core, record suppressions and advance the user-report
		// cursor. It NEVER creates a run and never touches a source report.
		// Best-effort like the hooks above.
		//
		// THE PLACEMENT IS PART OF THE CONTROL, exactly as for upkeep: this is
		// the TYPE-only block and the decision is PASSED, so "a rejected comms
		// report files nothing, settles its window rejected and records its
		// rejected suppressions" lives in applyApprovedComms as a guard whose
		// deletion is observable on the reject path.
		s.applyApprovedComms(ctx, advanced, p.Decision)
	}

	// Sticky status comment (E20.4 / #330). Every approval changes the run's
	// surface state and is worth surfacing in the issue thread.
	s.notifyStatusUpdate(ctx, advanced.RunID, "approval_submit")

	return &approveActionResult{Stage: advanced}, nil
}

// checkApprovalPredicates resolves the stage gate's forge predicates
// (min_permission / member_of) and its approvals.members allow-list (#4116)
// against the submitter PRE-Submit (E39.5 / #1710). It returns
// (resolution, true) to continue to Submit — the resolution is non-nil and
// carries the resolved values ONLY when a predicate was actually evaluated
// and satisfied; it is nil when the gate is not predicate-guarded (no
// approvals block, no predicate fields, no members) or the submission is a
// delegated / agent one on a gate WITHOUT members, which is
// recorded-but-never-counted and so not forge-gated.
//
// The members leg runs first, against approvalPrincipal (the subject, or a
// delegated submission's on_behalf_of — the real operator or the seated
// captain — never the synthetic operator-agent/delegated subject), using
// identity.SubjectListed with the run's forge. RETURN SHAPE when members is
// declared and the principal is listed: if there is NO forge predicate, or
// the submission is delegated / agent-kind (never forge-gated), it returns
// (&predicateResolution{MembersPrincipal, MembersListed: &true}, true)
// BEFORE resolvePredicates runs — no forge call; otherwise the forge leg runs
// and its satisfied resolution carries the same members fields. An
// unlisted principal is refused 403 approver_predicate_unmet
// (details.predicate:"members") with an approval_predicate_rejected audit
// row and no approval row.
//
// The members leg carries a CREDENTIAL leg (#4633; ADR-123, #4750, RATIFIED
// 2026-10-27): when the principal IS the presenting credential's own
// subject (a direct submission, or a delegated human-kind one), a listed
// principal whose credential is not a forge-verified kind
// (identity.ForgeVerifiedCredential over identity.CredentialKind: a static
// or unrecorded api token, an unknown auth_method, no credential marker) is
// refused 403 approver_predicate_unmet with details.reason
// credential_not_forge_verified, the same rejection audit and no row. It
// covers every approval-row gate (plan, deploy, approval-row review,
// grooming/upkeep/comms), all of which reach this function through POST
// /v0/stages/{stage_id}/approvals. A delegated agent-kind submission
// (principal = the seated captain) is not credential-evaluated, the
// in-process campaign auto-driver path never reaches this function, and the
// count-time half (approveStageAs) does not re-check the credential. A listed
// delegated / agent submission is ADMITTED and still never COUNTED (the
// #1709 agent floor). This function enforces
// members at APPROVAL-ROW gates: a merge-settled review gate
// (resolveReviewStageOnMerge) records no approval row and never reaches it,
// and is members-checked at merge time by mergeSettledMembersAdmit
// (merge_members.go, #4132) against the forge's merger and latest-APPROVED
// reviewers instead; approveStageAs is the count-time half.
//
// It returns (nil, false) after writing the response
// on a rejection (403 approver_predicate_unmet), an unresolvable forge (503
// forge_unavailable, details.retryable:true), a run forge with no configured
// identity provider (503 forge_unavailable with
// details.reason:identity_provider_unconfigured and details.retryable:false,
// #3466 — the predicate was never evaluated, so no
// approval_predicate_rejected audit entry is written), or a run row that
// could not be read (503 forge_unavailable with
// details.reason:run_row_unreadable and details.retryable:true, #3502 — the
// run's forge and repository are unknown, so the predicate cannot be
// evaluated and no approval_predicate_rejected audit entry is written) — in
// all four cases no approval row is inserted, so a corrected retry (or a
// retry once the forge is reachable / the provider is configured) flows
// normally.
//
// Fail-open on the gate READ: a nil approvals block or a spec-read error
// falls through to today's path (matching checkApproverAuthorization's
// best-effort posture), NOT on the forge RESOLUTION, which fails closed. The
// one exception is a spec-read error while an escalation IS firing (#2374):
// the effective requirement is then unknowable, so the gate returns the
// retryable 503 rather than enforcing a baseline-less approximation of it.
func (s *Server) checkApprovalPredicates(w http.ResponseWriter, r *http.Request, stage *run.Stage, subject string, delegated bool) (*predicateResolution, bool) {
	approvals, ferr := s.fetchApprovalsForStage(r.Context(), stage)

	// The escalation raise is resolved BEFORE the "is this gate predicate-
	// guarded" test (E53.4 / #2227): an escalation can add a `member_of` or a
	// `min_permission` to a gate that declares NEITHER, so testing the raw
	// block first would skip the forge gate on exactly the gate an escalation
	// just tightened. It is also resolved on a gate with no approvals block at
	// all — a `paths`-matched escalation raises membership there too.
	//
	// It is resolved BEFORE short-circuiting on a gate-fetch error too (#2227
	// fixup): a TRANSIENT fetchApprovalsForStage failure must not skip an
	// escalated member_of / min_permission predicate on a run whose spec
	// declares one — otherwise an out-of-group approval recorded during the
	// error window counts toward the escalated quorum at count time (the count
	// path counts distinct approvers, not group membership, so membership is
	// never re-checked there). resolveStageEscalations reads the run row
	// itself and fails closed on a transient run-row error (degrading only on
	// a missing/legacy row), so the two failure surfaces stay consistent.
	//
	// FAIL CLOSED on a resolver error: a Match error (a malformed glob reaching
	// the gate) or an unreadable plan while a paths-bearing escalation is
	// declared returns a retryable 503, never an unescalated advance.
	escReq, escErr := s.resolveStageEscalations(r.Context(), stage)
	if escErr != nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "escalation_unevaluable",
			"the workflow's escalations declaration could not be evaluated for this change; the approval gate failed closed rather than proceeding unescalated",
			map[string]any{
				"stage_id":  stage.ID.String(),
				"retryable": true,
				"error":     escErr.Error(),
				"next_actions": []string{
					"Retry the approval; if it persists, check the workflow's escalations `match` globs and that the run's plan artifact is readable",
				},
			})
		return nil, false
	}

	// A gate-fetch error with NOTHING escalated keeps the pre-existing
	// fail-open posture for the baseline predicates — they were always
	// best-effort on this read, matching checkApproverAuthorization.
	//
	// But when an escalation IS firing (escReq non-zero), the effective
	// requirement is UNKNOWABLE, not merely partially known (#2374). The
	// earlier posture here — enforce the escalated requirement against a nil
	// baseline, on the reasoning that an escalation only ever RAISES — is the
	// defect: an escalation raises RELATIVE to the baseline, so composing it
	// against a nil baseline DISCARDS the baseline's own member_of /
	// min_permission. The concrete bypass is a gate whose baseline declares
	// `member_of` with a firing COUNT-ONLY escalation: effectiveApprovals(nil,
	// escReq) is then "the raised count, no membership at all", which falls
	// straight through the not-predicate-guarded early return below and admits
	// an out-of-group approver on the escalated count alone. The count-time
	// forge re-validation does not cover that shape either — a count-only
	// escalation carries no escalated forge predicate for
	// countEscalatedForgeApprovers to re-resolve. So refuse with the same
	// retryable 503 every other unreadable-input branch in this file uses: a
	// control must not enforce a requirement it cannot compute.
	if ferr != nil {
		if escReq.IsZero() {
			return nil, true
		}
		s.writeError(w, r, http.StatusServiceUnavailable, "escalation_unevaluable",
			"the gate's baseline approvals block could not be read while an escalation is firing, so the effective (baseline plus escalation) requirement is unknowable; the approval gate failed closed rather than enforcing a partially-known requirement",
			map[string]any{
				"stage_id":  stage.ID.String(),
				"retryable": true,
				"reason":    "baseline_unreadable",
				"error":     ferr.Error(),
				"next_actions": []string{
					"Retry the approval; if it persists, check that the run's cached workflow spec declares this stage type",
				},
			})
		return nil, false
	}
	effective := effectiveApprovals(approvals, escReq)

	// Only the two forge predicates and the approvals.members allow-list
	// (#4116) gate here. A count-only requirement keeps the pure-quorum path.
	forgeGuarded := effective.minPermission != "" || len(effective.memberOf) > 0
	membersGuarded := len(effective.members) > 0
	if !forgeGuarded && !membersGuarded {
		return nil, true
	}
	// A delegated / agent-kind submission is recorded but never counted
	// toward the human quorum, so it is not forge-gated. It IS members-
	// checked (below), against its principal — so it skips here only when
	// the gate declares no members list.
	agentOrDelegated := delegated || actorKindForSubject(subject) == audit.ActorAgent
	if !membersGuarded && agentOrDelegated {
		return nil, true
	}

	// Resolve the run's target repo ("owner/name") and its forge family
	// (InstallationRef → observationForgeID; github for a nil ref on a
	// SUCCESSFUL read). A read FAILURE is refused here, before the forge is
	// derived at all (#3502): defaulting forge to github on an unreadable row
	// would resolve a member_of-only gate on a GitLab run against the GitHub
	// provider during a transient store hiccup — the #3466 misdiagnosis
	// class, surfacing as a misleading 403 approver_predicate_unmet instead
	// of a retryable 503. This read is the THIRD read of the same run row in
	// this request (after fetchApprovalsForStage and
	// resolveStageEscalations), so any error here is transient by
	// construction — run.ErrNotFound is not special-cased. It is read ONCE
	// and shared by the members leg and the forge leg, and it stays a DIRECT
	// s.cfg.RunRepo.GetRun call in this function's own body: the T10
	// fixture (callerScopedGetRunFailRepo) matches on its immediate caller,
	// so a helper frame would make that fault injection never fire.
	runRow, rerr := s.cfg.RunRepo.GetRun(r.Context(), stage.RunID)
	if rerr != nil {
		predicate := "member_of"
		message := "the run row could not be read, so the run's forge and repository are unknown and the gate's permission/membership predicate could not be evaluated; the approval gate failed closed"
		switch {
		case membersGuarded:
			// The members leg runs FIRST and needs the run's forge to
			// qualify a plain member (#4116): it fails closed here exactly
			// like the forge leg, never on a guessed github default.
			predicate = "members"
			message = "the run row could not be read, so the run's forge is unknown and the gate's approvals.members allow-list could not be evaluated; the approval gate failed closed"
		case effective.minPermission != "":
			predicate = "min_permission"
		}
		details := map[string]any{
			"stage_id":  stage.ID.String(),
			"retryable": true,
			"reason":    "run_row_unreadable",
			"error":     rerr.Error(),
			"predicate": predicate,
			"ref":       renderMemberOf(effective.memberOf),
			"next_actions": []string{
				"Retry the approval; the run row read failed transiently, so the run's forge could not be determined",
			},
		}
		if membersGuarded {
			details["members"] = effective.members
		}
		s.writeError(w, r, http.StatusServiceUnavailable, "forge_unavailable", message, details)
		return nil, false
	}
	repo := runRow.Repo
	installationRef := runRow.InstallationRef
	forge := observationForgeID(installationRef)

	// The approvals.members leg (#4116) runs BEFORE the delegated/agent forge
	// skip and before any forge call: a local, byte-exact allow-list check
	// against the PRINCIPAL (approvalPrincipal — the authenticated subject,
	// or a delegated submission's on_behalf_of, never the synthetic
	// operator-agent/delegated subject), with plain members qualified by the
	// run's forge. An unlisted principal is refused 403 with no approval row.
	//
	// The credential leg (#4633) applies whenever the principal IS the
	// presenting credential's own subject — a direct submission, or a
	// delegated human-kind one (#2381 remap). A delegated agent-kind
	// submission's principal is the seated captain, not its credential's
	// subject, so it is not credential-evaluated here.
	var membersRes *predicateResolution
	if membersGuarded {
		principal := s.approvalPrincipal(r.Context(), stage, subject, delegated)
		listed := s.evaluateApprover(r.Context(), forge, repo, principal, approverInput{
			escalatedApprovals: effective, Legs: approverMembers,
		}).Admitted()
		membersRes = &predicateResolution{MembersPrincipal: principal, MembersListed: &listed}
		credentialBound := principal == subject // the principal IS the presenting credential's own subject
		if credentialBound {
			membersRes.MembersCredential = approvalCredentialKind(IdentityFrom(r.Context()))
		}
		if !listed {
			s.writePredicateRejectionAudit(r.Context(), stage, subject, effective, membersRes)
			s.writeError(w, r, http.StatusForbidden, "approver_predicate_unmet",
				"the approver is not on the gate's approvals.members allow-list",
				map[string]any{
					"stage_id":          stage.ID.String(),
					"subject":           subject,
					"members":           effective.members,
					"members_principal": principal,
					"predicate":         "members",
					"escalated":         !escReq.IsZero(),
					"result":            "rejected",
					"next_actions": []string{
						"Approve with a listed forge identity through a forge-verified credential (a `fishhawk token login` device-flow token, an OAuth authorization-server token, or a browser session from the forge sign-in); a static API token cannot satisfy a members leg even when its subject is listed, and an agent subject is never listed",
						"Or ask the workflow owner to add the principal to the gate's approvals.members list",
					},
				})
			return nil, false
		}
		// Listed, but the presenting credential is not a forge-verified kind
		// (#4633): SubjectListed is a subject-SHAPE rule, so a static API
		// token whose subject is spelled github:<login> would otherwise pass.
		if credentialBound && !identity.ForgeVerifiedCredential(membersRes.MembersCredential) {
			s.writePredicateRejectionAudit(r.Context(), stage, subject, effective, membersRes)
			s.writeError(w, r, http.StatusForbidden, "approver_predicate_unmet",
				"the approver is on the gate's approvals.members allow-list, but the credential that authenticated this request is not forge-verified",
				map[string]any{
					"stage_id":             stage.ID.String(),
					"subject":              subject,
					"members":              effective.members,
					"members_principal":    principal,
					"predicate":            "members",
					"reason":               "credential_not_forge_verified",
					"credential_kind":      membersRes.MembersCredential,
					"forge_verified_kinds": identity.ForgeVerifiedKinds,
					"escalated":            !escReq.IsZero(),
					"result":               "rejected",
					"next_actions": []string{
						"Re-approve as the same principal with a forge-verified credential: a `fishhawk token login` device-flow token (oauth), an OAuth authorization-server token (oauth_as), or a browser session from the forge sign-in (session)",
						"A static API token, whether minted by `fishhawkd token issue` or as a child token through POST /v0/tokens, cannot satisfy a members leg; it keeps working for non-approval calls",
					},
				})
			return nil, false
		}
		// Listed, and nothing further to evaluate (no forge predicate, or a
		// delegated / agent-kind submission, which is never forge-gated):
		// return BEFORE resolvePredicates with the members verdict so
		// approveStageAs records it on the predicate_snapshot.
		if !forgeGuarded || agentOrDelegated {
			return membersRes, true
		}
	}

	evaluation := s.evaluateApprover(r.Context(), forge, repo, subject, approverInput{
		escalatedApprovals: effective, Legs: approverPredicates,
	})
	outcome, resolution, predicate := outcomeForVerdict(evaluation.Verdict), evaluation.Resolution, evaluation.Leg
	if membersRes != nil && resolution != nil {
		resolution.MembersPrincipal = membersRes.MembersPrincipal
		resolution.MembersListed = membersRes.MembersListed
		resolution.MembersCredential = membersRes.MembersCredential
	}
	switch outcome {
	case predicateSatisfied:
		return resolution, true
	case predicateRejected:
		// Durably record the rejection in a predicate_snapshot audit entry
		// even though no approval row is inserted.
		s.writePredicateRejectionAudit(r.Context(), stage, subject, effective, resolution)
		s.writeError(w, r, http.StatusForbidden, "approver_predicate_unmet",
			"the approver does not meet the gate's forge predicate (permission tier or membership)",
			map[string]any{
				"stage_id":            stage.ID.String(),
				"subject":             subject,
				"required_permission": effective.minPermission,
				"resolved_permission": resolution.ResolvedPermission,
				"member_of":           renderMemberOf(effective.memberOf),
				"member_resolved":     resolution.MemberResolved,
				"escalated":           !escReq.IsZero(),
				"result":              "rejected",
			})
		return nil, false
	case predicateUnconfigured:
		// No identity provider is configured for the run's forge (#3466):
		// the predicate was never evaluated, so NO approval_predicate_rejected
		// audit entry is written and the shape is the non-retryable 503 —
		// clients must key retry on details.retryable, not the code alone.
		s.writeError(w, r, http.StatusServiceUnavailable, "forge_unavailable",
			"no identity provider is configured for the run's forge, so the gate's permission/membership predicate cannot be evaluated; the approval gate failed closed",
			map[string]any{
				"stage_id":     stage.ID.String(),
				"retryable":    false,
				"reason":       "identity_provider_unconfigured",
				"forge":        forge,
				"predicate":    predicate,
				"ref":          renderMemberOf(effective.memberOf),
				"next_actions": []string{identityProviderConfigHint(forge)},
			})
		return nil, false
	default: // predicateUnavailable
		s.writeError(w, r, http.StatusServiceUnavailable, "forge_unavailable",
			"the forge permission/membership API was unavailable; the approval gate failed closed",
			map[string]any{
				"stage_id":  stage.ID.String(),
				"retryable": true,
				"predicate": predicate,
				"ref":       renderMemberOf(effective.memberOf),
				"next_actions": []string{
					"Retry the approval once the forge is reachable; the forge permission/membership API was unavailable",
				},
			})
		return nil, false
	}
}

// identityProviderConfigHint names the operator action that makes an
// identity provider available for the given forge, rendered into the
// identity_provider_unconfigured 503's next_actions (#3466).
func identityProviderConfigHint(forge string) string {
	switch forge {
	case identity.ProviderGitHub:
		return "Set FISHHAWKD_OAUTH_CLIENT_ID (plus GitHub App credentials for authenticated permission reads) so fishhawkd constructs the GitHub identity provider"
	case identity.ProviderGitLab:
		return "Set FISHHAWKD_GITLAB_BASE_URL, FISHHAWKD_GITLAB_DEVICE_CLIENT_ID and FISHHAWKD_GITLAB_TOKEN so fishhawkd constructs the GitLab identity provider"
	default:
		return "Configure an identity provider for forge " + forge + " so fishhawkd can evaluate the gate's permission/membership predicate"
	}
}

// writePredicateRejectionAudit appends a best-effort audit entry recording a
// rejected forge-predicate evaluation (E39.5 / #1710) so the rejection is
// durably captured in a predicate_snapshot even though no approval row is
// inserted. The category "approval_predicate_rejected" is a new string value
// (no closed-set category validator exists in package server) and posts no
// issue comment. Best-effort: a failure logs but never unwinds the 403.
func (s *Server) writePredicateRejectionAudit(ctx context.Context, stage *run.Stage, subject string, approvals escalatedApprovals, resolution *predicateResolution) {
	if s.cfg.AuditRepo == nil {
		return
	}
	snapshot := map[string]any{
		"result": "rejected",
	}
	if approvals.minPermission != "" {
		snapshot["min_permission"] = approvals.minPermission
		snapshot["resolved_permission"] = resolution.ResolvedPermission
	}
	if len(approvals.memberOf) > 0 {
		snapshot["member_of"] = renderMemberOf(approvals.memberOf)
		snapshot["member_resolved"] = resolution.MemberResolved
	}
	// The approvals.members leg's evaluation (#4116), when the gate declares
	// a non-empty list: the declared list, the principal it was evaluated
	// against, and the verdict (false on a members rejection).
	if len(approvals.members) > 0 {
		snapshot["members"] = approvals.members
		snapshot["members_principal"] = resolution.MembersPrincipal
		snapshot["members_listed"] = resolution.MembersListed
		if resolution.MembersCredential != "" {
			snapshot["members_credential"] = resolution.MembersCredential
		}
	}
	actorKind := actorKindForSubject(subject)
	subj := subject
	payload, _ := json.Marshal(map[string]any{
		"stage_id":           stage.ID.String(),
		"subject":            subject,
		"predicate_snapshot": snapshot,
	})
	if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:        stage.RunID,
		StageID:      &stage.ID,
		Timestamp:    time.Now().UTC(),
		Category:     "approval_predicate_rejected",
		ActorKind:    &actorKind,
		ActorSubject: &subj,
		Payload:      payload,
	}); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"approval: predicate rejection audit append failed",
			slog.String("stage_id", stage.ID.String()),
			slog.String("subject", subject),
			slog.String("error", err.Error()),
		)
	}
}

// campaignOperatorIdentity builds the in-process Identity the campaign
// auto-driver (E25.6 / ADR-047) acts under when it takes a delegated gate
// action via the extracted approveStageAs/fixupStageAs/retryStageAs methods.
// The subject is the stable operator-agent attribution
// (operatorrole.CampaignActorSubject), which actorKindForSubject stamps as
// audit.ActorAgent, and the scope set is the gate-action write scopes the
// handlers enforce. TokenID is set NON-empty so requireWriteScope applies the
// same scope check it applies to an HTTP bearer token (scope-acceptance
// parity) rather than the cookie-session bypass — the in-process actor must
// hold the scopes, not be waved through.
func campaignOperatorIdentity() Identity {
	return Identity{
		Subject: operatorrole.CampaignActorSubject,
		TokenID: "operator-agent-campaign",
		Scopes:  operatorrole.CampaignActorScopes(),
	}
}

// runPredictionRecorder is the narrow OPTIONAL capability the on-approval
// predicted-runtime stamp (E48.62 / #2489) needs from the wired RunRepo. It is
// declared here, at the CONSUMER, and type-asserted at runtime — the exact
// pattern runCostRecorder (trace.go) already uses for AddRunCost.
//
// Deliberately NOT a method on run.Repository. The interface is implemented by
// two dozen test doubles across webhook, childcompletion, dispatchwatchdog,
// reactionpoller, orchestrator and internal/server, none of which stamp or read
// a prediction; widening it would force a no-op stub into every one of them for
// a value nothing gates on. The concrete *postgresRepo carries the setter and
// the assertion finds it; a Config wired with a repo that lacks it silently
// records nothing and the advertised cadence falls back to the elapsed-based
// branch.
type runPredictionRecorder interface {
	SetRunPredictedRuntimeMinutes(ctx context.Context, runID uuid.UUID, minutes int) (*run.Run, error)
}

// recordPlanPredictedRuntime caches the approved plan's
// predicted_runtime_minutes onto the run row after a plan-gate approval
// (E48.62 / #2489), so the MCP stage-wait poll cadence derives from a plain
// column instead of an artifact fetch per status read.
//
// Best-effort throughout — it runs in the same post-advance neighbourhood as
// recordDrivePlanApproved / fileSplitProposalChildren, so it must never unwind
// an approval the gate already recorded. It no-ops when: no RunRepo is wired,
// the wired RunRepo does not satisfy runPredictionRecorder, the approved plan
// cannot be loaded (or the artifact subsystem is unwired, which yields a nil
// plan), or the plan carries a non-positive prediction. A setter failure logs
// at WARN and returns.
func (s *Server) recordPlanPredictedRuntime(ctx context.Context, stage *run.Stage) {
	if s.cfg.RunRepo == nil {
		return
	}
	recorder, ok := s.cfg.RunRepo.(runPredictionRecorder)
	if !ok {
		return
	}
	approvedPlan, err := s.loadApprovedPlanForRun(ctx, stage.RunID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"predicted-runtime stamp: load approved plan failed",
			slog.String("run_id", stage.RunID.String()),
			slog.String("error", err.Error()),
		)
		return
	}
	if approvedPlan == nil || approvedPlan.PredictedRuntimeMinutes <= 0 {
		return
	}
	if _, err := recorder.SetRunPredictedRuntimeMinutes(ctx, stage.RunID, approvedPlan.PredictedRuntimeMinutes); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"predicted-runtime stamp failed",
			slog.String("run_id", stage.RunID.String()),
			slog.Int("predicted_runtime_minutes", approvedPlan.PredictedRuntimeMinutes),
			slog.String("error", err.Error()),
		)
	}
}

// planSuccessor names which stage the plan gate's approval actually hands
// off to on THIS run, resolved from the run's stage rows (#3014).
type planSuccessor int

const (
	// planSuccessorImplement: the run declares an implement stage — the
	// feature_change / routine_change shape, and the ONLY shape that stamps
	// drive.RulePlanApprovedDispatch.
	planSuccessorImplement planSuccessor = iota
	// planSuccessorHumanReviewGate: no implement stage, but a review stage
	// whose executor is HUMAN — the backlog_grooming confirm-gate shape.
	planSuccessorHumanReviewGate
	// planSuccessorUnknown: neither — nothing is stamped rather than
	// synthesizing a transition to a stage the run does not have.
	planSuccessorUnknown
)

// planApprovedSuccessor resolves the plan gate's declared successor from the
// run's stage ROWS (#3014). It is pure and total: it never reads the workflow
// spec, because webhook.CreateStagesFromSpec materializes one row per declared
// spec stage at run-create time and mapExecutor writes executor_kind straight
// from that spec stage's own executor — so the ROW IS the cached spec's
// declaration. That is the same leg reviewGateAdmitNotHumanRow trusts.
//
// An implement-typed row ANYWHERE in the list wins, unconditionally and
// regardless of its state: that is what keeps every implement-declaring
// workflow byte-identical to pre-#3014 behaviour (the founder's regression
// guard, TestRecordDrivePlanApproved_FeatureChangeShape_Unchanged).
func planApprovedSuccessor(stages []*run.Stage) planSuccessor {
	var humanReview bool
	for _, st := range stages {
		if st == nil {
			continue
		}
		if st.Type == run.StageTypeImplement {
			return planSuccessorImplement
		}
		if st.Type == run.StageTypeReview && st.ExecutorKind == run.ExecutorHuman {
			humanReview = true
		}
	}
	if humanReview {
		return planSuccessorHumanReviewGate
	}
	return planSuccessorUnknown
}

// recordDrivePlanApproved stamps the drive engine's plan-approved successor
// rule (#1023) after a plan-gate approval. No-ops for non-drive runs, when no
// engine is wired, or on a run read failure (best-effort: the approval already
// landed; a missing stamp degrades attribution, never the run). The entry is
// keyed to the approved plan stage.
//
// WHICH rule is stamped depends on the run's DECLARED successor (#3014), not
// on the runner kind alone:
//
//   - planSuccessorImplement → drive.RulePlanApprovedDispatch, exactly as
//     before: EvaluatePlanApproved(runner_kind) picks the executed
//     implement:dispatched advance (github_actions) or the parked
//     implement:awaiting_host_dispatch + run_implement_stage next action
//     (local, ADR-024).
//   - planSuccessorHumanReviewGate → drive.RulePlanApprovedHumanGate naming
//     the real review:awaiting_approval edge, parked, with NO next action (the
//     gate is approved by a human-held credential via the CLI verb; the MCP
//     classifier owns the operator-facing entry).
//   - planSuccessorUnknown → NOTHING is recorded. Stamping an
//     implement:awaiting_host_dispatch transition on a run that declares no
//     implement stage is what pointed two grooming runs at a nonexistent stage
//     (#3014); a rule that cannot name a real edge stays inert.
func (s *Server) recordDrivePlanApproved(ctx context.Context, stage *run.Stage) {
	if s.drive == nil || s.cfg.RunRepo == nil {
		return
	}
	runRow, err := s.cfg.RunRepo.GetRun(ctx, stage.RunID)
	if err != nil || !runRow.Drive {
		return
	}
	// FAIL OPEN on a degraded stage read, and ONLY on a degraded stage read.
	// run.Repository.ListStagesForRun returns (nil, error) on a read failure —
	// the Postgres adapter wraps the query error and returns a nil slice, and
	// never an empty list standing in for one — and returns a non-nil EMPTY
	// slice only for a run with genuinely zero rows, which a created run never
	// has. So nil/empty is read as "no evidence about this run's shape" and
	// keeps today's plan_approved_dispatch stamp: this surface is display-only
	// attribution, and it must not go silent because a read failed. The
	// fail-open is deliberately NOT widened past those two cases — a
	// successfully read, non-empty list is TRUSTED and decides the rule.
	stages, listErr := s.cfg.RunRepo.ListStagesForRun(ctx, stage.RunID)
	if listErr != nil || len(stages) == 0 {
		if listErr != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"drive plan-approved stamp: list stages failed, falling back to the implement-dispatch rule",
				slog.String("run_id", stage.RunID.String()),
				slog.String("error", listErr.Error()),
			)
		}
		s.recordDrivePlanApprovedDispatch(ctx, stage, runRow)
		return
	}

	switch planApprovedSuccessor(stages) {
	case planSuccessorImplement:
		s.recordDrivePlanApprovedDispatch(ctx, stage, runRow)
	case planSuccessorHumanReviewGate:
		s.drive.Record(ctx, stage.RunID, &stage.ID, drive.Advance{
			Rule:   drive.RulePlanApprovedHumanGate,
			From:   "plan:approved",
			To:     "review:awaiting_approval",
			Event:  "plan gate approved; the workflow declares no implement stage — the run advanced to its human-executor review gate",
			Parked: true,
		})
	default:
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"drive plan-approved stamp: run declares neither an implement stage nor a human review gate — recording nothing",
			slog.String("run_id", stage.RunID.String()),
			slog.Int("stage_rows", len(stages)),
		)
	}
}

// recordDrivePlanApprovedDispatch stamps the pre-#3014 plan_approved_dispatch
// rule for a run that declares an implement stage. Extracted verbatim so the
// implement-declaring path is BYTE-IDENTICAL to what it was before the
// successor resolution above was introduced.
func (s *Server) recordDrivePlanApprovedDispatch(ctx context.Context, stage *run.Stage, runRow *run.Run) {
	out := drive.EvaluatePlanApproved(runRow.RunnerKind)
	adv := drive.Advance{
		Rule: drive.RulePlanApprovedDispatch,
		From: "plan:approved",
	}
	if out.Advance {
		adv.To = "implement:dispatched"
		adv.Event = "plan gate approved; orchestrator dispatched implement via workflow_dispatch"
	} else {
		// #1912: the local park is now an explicit stage state
		// (awaiting_host_dispatch), not the conflated 'dispatched'. Compose the
		// drive-audit To string as implement:awaiting_host_dispatch so the audit
		// trail names the exact parked state the orchestrator wrote, and the
		// MCP host-dispatch marker (or an auto-dispatching drive loop) flips it
		// to dispatched at spawn time.
		adv.To = "implement:awaiting_host_dispatch"
		adv.Event = "plan gate approved; runner_kind local parks the implement stage at awaiting_host_dispatch for a host-side dispatch"
		adv.Parked = true
		adv.NextAction = out.NextAction
	}
	s.drive.Record(ctx, stage.RunID, &stage.ID, adv)
}

// findPriorApproval returns the existing approval row for (stageID,
// subject), or nil when none exists. Read-only — the #986 duplicate
// pre-check uses it to answer re-submissions before any plan gate
// runs. Fail-open on a read error (WARN-log, return nil): the caller
// falls through to Submit, whose Inserted=false result is the
// race-safe second layer for the duplicate path.
func (s *Server) findPriorApproval(ctx context.Context, stageID uuid.UUID, subject string) *approval.Approval {
	existing, err := s.cfg.ApprovalRepo.ListForStage(ctx, stageID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"approval duplicate pre-check: list approvals failed",
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()),
		)
		return nil
	}
	for _, a := range existing {
		if a.ApproverSubject == subject {
			return a
		}
	}
	return nil
}

// advanceStage applies the state-machine transition for the
// decision: approve → succeeded, reject → failed-D. The reject
// path delegates to run.RejectStage, whose failure pattern is the one of
// run.FailStage: identical to the SLA path and the trace-time policy path
// (E8.1 #39).
//
// NOTE (ADR-038 / #1384): a DEPLOY-stage approve does NOT route through here.
// Its pre-execution gate advances awaiting_deploy_approval → dispatched (the
// delegating executor still has to fire — the work is NOT done), so the
// caller special-cases it BEFORE calling advanceStage rather than threading a
// stage-type parameter through every call site (see handleSubmitApproval's
// advanceForDecision). advanceStage keeps the generic approve → succeeded
// semantics every non-deploy gated stage relies on.
//
// APPROVE IS A COMPARE-AND-SWAP (E50.15 / #2656). The approve leg anchors the
// transition on the state the CALLER ALREADY OBSERVED (stage.State), so it
// means "nothing changed since I looked" rather than "the stage must be
// parked". A concurrent approval that flipped the stage between this caller's
// load and this call refuses atomically with run.StageStateChangedError instead
// of falling into transitionStage's `from == to` short-circuit, which returns a
// SILENT SUCCESS and would walk the loser straight into finishApprovalAdvance's
// post-approval hooks (fileSplitProposalChildren / fileOrLinkLiveValidationWalk)
// a second time. Anchoring on the observed state — not on the literal
// awaiting_approval — keeps every transition the endpoint admits today
// admissible: an approve of a non-parked stage that succeeds now still
// succeeds. A plan stage is the exception: bindPlanDecision and Submit refuse an
// approve there unless the gate is open, the stage has succeeded, or it is running
// with a plan of its current attempt.
//
// The REJECT leg is not anchored on the observed state: run.RejectStage ends the
// stage by the state it has locked, and refuses a finished stage and a fan-in park
// like run.FailStage.
//
// So a recorded reject stops a plan stage whatever arrives after the vote, unless
// the stage has already finished.
//
// An APPROVE of a plan stage that has not succeeded is also pinned to the attempt
// the caller observed and to planArtifactID, under the same lock: a revision or
// another plan after the vote was not approved, and implement works from the
// newest plan.
func (s *Server) advanceStage(ctx context.Context, stage *run.Stage, decision approval.Decision, planArtifactID *uuid.UUID) (*run.Stage, error) {
	if decision == approval.DecisionApprove && stage.Type == run.StageTypePlan && stage.State != run.StageStateSucceeded {
		out, pinned, err := s.advancePlanApprove(ctx, stage, planArtifactID)
		if overtakenDecision(err) {
			// Callers that know only the state error treat it as a lost race.
			return nil, errors.Join(err, run.StageStateChangedError{StageID: stage.ID, Expected: stage.State, Actual: stage.State})
		}
		if pinned {
			return out, err
		}
	}
	switch decision {
	case approval.DecisionApprove:
		return s.casTransitionFromObserved(ctx, stage, run.StageStateSucceeded)
	case approval.DecisionReject:
		// run.FailureReasonGateRejected is the shared constant the campaign
		// settle classifier (run.PlanRejected, #5379) keys on: a plan stage
		// failed with it settles its campaign item `replanning`, not failed.
		return run.RejectStage(ctx, s.cfg.RunRepo, stage.ID, run.FailureReasonGateRejected)
	}
	// Unreachable — decision was validated earlier.
	return nil, errors.New("approval: unknown decision (programmer error)")
}

// casTransitionFromObserved moves stage to `to`, anchored under the repository
// row lock on the state the caller observed when it loaded the stage. It is the
// same runtime capability-assert convention markStageRunningOnPromptFetch
// (prompt.go) and handleHostDispatch (host_dispatch.go) already use: the
// production postgresRepo implements run.StageCASTransitioner and gets the
// atomic compare-and-swap; an in-memory RunRepo that does NOT implement it
// degrades to the plain table-validated TransitionStage — today's behavior
// exactly, no panic.
func (s *Server) casTransitionFromObserved(ctx context.Context, stage *run.Stage, to run.StageState) (*run.Stage, error) {
	if cas, ok := s.cfg.RunRepo.(run.StageCASTransitioner); ok {
		return cas.TransitionStageFrom(ctx, stage.ID, stage.State, to, nil)
	}
	return s.cfg.RunRepo.TransitionStage(ctx, stage.ID, to, nil)
}

// advancePlanApprove is advanceStage's pinned transition for an approved plan
// stage. pinned is false when the repository cannot pin (an in-memory one) or the
// stage has no dispatch time.
func (s *Server) advancePlanApprove(ctx context.Context, stage *run.Stage, planArtifactID *uuid.UUID) (out *run.Stage, pinned bool, err error) {
	attempt := run.StageAttemptToken(stage.DispatchedAt)
	if byPlan, ok := s.cfg.RunRepo.(run.StagePlanCASTransitioner); ok && planArtifactID != nil {
		out, err = byPlan.TransitionStageFromPlan(ctx, stage.ID, stage.State, run.StageStateSucceeded, attempt, *planArtifactID)
		return out, true, err
	}
	cas, ok := s.cfg.RunRepo.(run.StageAttemptCASTransitioner)
	if !ok || attempt == "" {
		return nil, false, nil
	}
	out, err = cas.TransitionStageFromAttempt(ctx, stage.ID, stage.State, run.StageStateSucceeded, attempt, nil)
	return out, true, err
}

// overtakenDecision reports whether err means that another plan or another
// planning attempt came between a recorded approve and its advance.
func overtakenDecision(err error) bool {
	var attempt run.StageAttemptChangedError
	var plan run.StagePlanChangedError
	return errors.As(err, &attempt) || errors.As(err, &plan)
}

// advanceForDecision applies the gate decision for a stage, special-casing
// the DEPLOY pre-execution gate (ADR-038 / #1384): an approved deploy advances
// awaiting_deploy_approval → dispatched, then IMMEDIATELY fires the external
// delegating pipeline and parks at awaiting_deployment (E23.6 / #1386) — NOT the
// generic approve → succeeded. Every other stage and the reject path delegate to
// advanceStage unchanged. The full stage is already in the caller's hand, so
// this needs no extra read.
//
// triggerDeploy owns the dispatch → running → awaiting_deployment walk and, on a
// trigger error, fails the stage category C (returning the failed stage) rather
// than silently parking at dispatched. A nil error from triggerDeploy means the
// approval response should reflect the returned stage state.
//
// The deploy pre-execution advance is the SHARPER of the two approve legs and
// gets the same observed-state compare-and-swap (E50.15 / #2656): the hook it
// guards is an EXTERNAL delegating-pipeline fire, so a silently-succeeding
// second advance means a duplicate release trigger.
func (s *Server) advanceForDecision(ctx context.Context, stage *run.Stage, decision approval.Decision, planArtifactID *uuid.UUID) (*run.Stage, error) {
	if decision == approval.DecisionApprove && stage.Type == run.StageTypeDeploy {
		dispatched, err := s.casTransitionFromObserved(ctx, stage, run.StageStateDispatched)
		if err != nil {
			return nil, err
		}
		return s.triggerDeploy(ctx, dispatched)
	}
	return s.advanceStage(ctx, stage, decision, planArtifactID)
}

// refuseDeployOutOfOrder answers the approval of a deploy stage that waits
// behind an unfinished plan or implement stage, before the vote is recorded. The
// repository refuses the start as well (run.PlanNotSucceededError,
// run.ImplementNotFinishedError).
func (s *Server) refuseDeployOutOfOrder(w http.ResponseWriter, r *http.Request, stage *run.Stage) bool {
	stages, err := s.cfg.RunRepo.ListStagesForRun(r.Context(), stage.RunID)
	if err != nil {
		s.refuseDeploy(w, r, stage, "deploy_preflight_unevaluable",
			"deploy pre-flight cannot be evaluated: the run's stages could not be listed; an unverifiable deploy is denied (fail-closed)",
			map[string]any{"error": err.Error()})
		return false
	}
	if held := orchestrator.PlanAheadNotSucceeded(stages, stage); held != nil {
		s.writeError(w, r, http.StatusConflict, "plan_not_succeeded",
			"the deploy is held until the plan stage has succeeded; finish the plan stage and its approval first",
			map[string]any{"stage_id": stage.ID.String(), "plan_stage_id": held.ID.String(), "plan_state": string(held.State)})
		return false
	}
	if held := run.UnfinishedImplementAhead(stages, stage); held != nil {
		s.writeDeployBehindImplement(w, r, stage, held.ID, held.State)
		return false
	}
	return true
}

func (s *Server) writeDeployBehindImplement(w http.ResponseWriter, r *http.Request, deploy *run.Stage, implementID uuid.UUID, state run.StageState) {
	s.writeError(w, r, http.StatusConflict, "implement_not_finished",
		"the implement stage before this deploy is open again or not finished; no approval was recorded, approve once it has finished",
		map[string]any{"stage_id": deploy.ID.String(), "implement_stage_id": implementID.String(), "implement_state": string(state)})
}

// checkApproverAuthorization returns true when subject is allowed
// to act on the stage's gate. Returns false (and writes a 403 / 500
// response) on denial. With no RoleResolver configured the function
// returns true — any authenticated caller can approve. That's the
// v0 demo posture; production deployments wire a Resolver and a
// real subject (GitHub login).
//
// "Allowed" means: the stage's first approval gate's approvers
// resolve (via spec roles + GitHub teams) to a set that includes
// subject. For all_of-style approvers, every named role must
// contain subject.

// Lookups (spec fetch, team fetch) happen on the request path.
// Spec fetch is one GitHub API call; team membership is cached by
// the resolver. Acceptable for v0 traffic; a follow-up can move
// the spec parse into a per-run cache.
func (s *Server) checkApproverAuthorization(w http.ResponseWriter, r *http.Request, stage *run.Stage, subject string) bool {
	if s.cfg.RoleResolver == nil {
		return true
	}
	if s.cfg.RunRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "approver_check_unconfigured",
			"role-based approver check requires RunRepo", nil)
		return false
	}

	gate, err := s.fetchGateForStage(r.Context(), stage)
	if err != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"approval: fetch gate failed",
			slog.String("stage_id", stage.ID.String()),
			slog.String("error", err.Error()),
		)
		// Best-effort: a spec fetch failure shouldn't black-hole
		// approvals during a GitHub flap. Allow the submission
		// and let the trail through writeApprovalAudit reflect
		// reality. Operators with stricter budgets can flip a
		// follow-up flag once the spec-cache work lands.
		return true
	}
	if gate == nil || gate.approvers == nil {
		// Stage isn't gated by approval (gate type=check or no
		// gates). Submit-anyway is consistent with the v0 demo
		// where every agent stage carries an implicit approval.
		return true
	}

	allowed, err := s.cfg.RoleResolver.CanApprove(r.Context(), gate.scope, gate.approvers, gate.roles, subject)
	if err != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"approval: role resolution failed",
			slog.String("stage_id", stage.ID.String()),
			slog.String("subject", subject),
			slog.String("error", err.Error()),
		)
		// Same best-effort posture: don't lock up the gate when
		// upstream is flaky.
		return true
	}
	if !allowed {
		s.writeError(w, r, http.StatusForbidden, "approver_not_authorized",
			"subject is not in the gate's approvers list",
			map[string]any{"subject": subject})
		return false
	}
	return true
}

// gateContext carries the bits of the workflow spec the role
// check needs: the gate's approvers, the spec's roles map, and
// the run's credential scope (so the resolver can reach the forge).
//
// LEGACY v0/v1 PATH (E52.2 / #2214). The `approvers` role allow-list and the
// top-level `roles` map it resolves against were removed from workflow-v2, so
// for a cached v2 spec fetchGateForStage's gate.Approvers != nil branch is
// structurally UNREACHABLE — a v2 run always returns the no-approvers context,
// and eligibility is decided solely by fetchApprovalsForStage + the quorum /
// resolvePredicates path. The role-check plumbing is retained for v0/v1 runs,
// whose gates still carry both surfaces.
type gateContext struct {
	approvers *spec.Approvers
	roles     map[string]spec.Role
	scope     forge.CredentialScope
}

// fetchGateForStage loads the workflow spec from the run row's
// cached bytes (#283) and returns the gate context. Returns
// (nil, nil) when the stage exists in the spec but has no
// approval gate.
//
// For a cached workflow-v2 spec the gate.Approvers != nil branch below never
// fires (E52.2 / #2214 removed the gate `approvers` allow-list), so a v2 run
// always returns the no-approvers context and the legacy role check is never
// consulted — v2 eligibility flows entirely through fetchApprovalsForStage +
// resolvePredicates.
//
// Pre-#283 this called GitHub directly using `runRow.WorkflowSHA`
// as the contents-API ref, but that's a blob SHA, not a commit
// ref — every call 404'd in production. checkApproverAuthorization
// falls open on fetch failure, so the role check was being silently
// bypassed for every approval. The cache fixes both call sites
// (this one + the trace handler's policy re-eval).
func (s *Server) fetchGateForStage(ctx context.Context, stage *run.Stage) (*gateContext, error) {
	runRow, err := s.cfg.RunRepo.GetRun(ctx, stage.RunID)
	if err != nil {
		return nil, fmt.Errorf("get run: %w", err)
	}
	if runRow.InstallationID == nil {
		return nil, errors.New("run missing installation_id")
	}
	if len(runRow.WorkflowSpec) == 0 {
		return nil, errors.New("run has no cached workflow spec (legacy or non-dispatcher run)")
	}
	parsed, err := spec.ParseBytes(runRow.WorkflowSpec)
	if err != nil {
		return nil, fmt.Errorf("parse workflow spec: %w", err)
	}
	wf, ok := parsed.Workflows[runRow.WorkflowID]
	if !ok {
		return nil, fmt.Errorf("workflow %q not in spec", runRow.WorkflowID)
	}
	for _, stg := range wf.Stages {
		if string(stg.Type) != string(stage.Type) {
			continue
		}
		for _, gate := range stg.Gates {
			if gate.Type == spec.GateTypeApproval && gate.Approvers != nil {
				return &gateContext{
					approvers: gate.Approvers,
					roles:     parsed.Roles,
					scope:     forge.FromGitHubInstallationID(*runRow.InstallationID),
				}, nil
			}
		}
		// Stage exists but has no approval gate.
		return &gateContext{roles: parsed.Roles, scope: forge.FromGitHubInstallationID(*runRow.InstallationID)}, nil
	}
	return nil, fmt.Errorf("stage_type %q not in workflow %q", stage.Type, runRow.WorkflowID)
}

// rejectReviewStageApproval returns a 409 explaining that review-
// stage approval moved to GitHub per ADR-018 (#311). The error
// body carries the PR URL when the run row has one stamped so the
// caller can point a misbehaving client at the right surface.
//
// 409 (not 410) because the resource still exists — only the
// action against this stage type is no longer valid. Plan-stage
// approvals continue to use the same endpoint.
//
// Since #3041 this is the NOT-ADMITTED arm of resolveReviewGateAdmission
// rather than an unconditional refusal, and `reason` names WHICH leg failed
// under details.admission_reason so a refused caller can tell a
// PR-merge-managed gate from an unparseable cached spec. The code, message and
// pull_request_url detail are byte-identical to pre-#3041 for every reason, so
// the ADR-018 contract existing clients match on is unchanged.
func (s *Server) rejectReviewStageApproval(w http.ResponseWriter, r *http.Request, stage *run.Stage, reason reviewGateAdmitReason) {
	details := map[string]any{
		"stage_id":         stage.ID.String(),
		"stage_type":       string(stage.Type),
		"admission_reason": reason.String(),
	}
	if s.cfg.RunRepo != nil {
		if runRow, err := s.cfg.RunRepo.GetRun(r.Context(), stage.RunID); err == nil &&
			runRow.PullRequestURL != nil {
			details["pull_request_url"] = *runRow.PullRequestURL
		}
	}
	s.writeError(w, r, http.StatusConflict, "review_stage_managed_by_github",
		"review-stage approval is recorded from PR-side events (ADR-018); merge or review the PR on GitHub",
		details)
}

// writeApprovalAudit appends an entry tying the decision to the
// run. Best-effort: a failure logs but doesn't unwind, since the
// approval is already recorded.
// When decision is reject and the comment contains "--decompose",
// reject_reason=decompose_required is added to the payload so the
// next plan-stage prompt can inject a decompose-required hint.
//
// rejectClass, when non-empty on a REJECT, is recorded verbatim under
// reject_class (E75.1 / #3729) — the validated closed set scope | approach |
// verification | other. It is orthogonal to reject_reason above and injects no
// prompt hint; an empty value records no key.
//
// When approverGithubLogin is non-empty (the MCP loop resolved the
// operator's real GitHub login, #751), it is recorded under
// approver_github_login for issue-thread `@`-mention rendering. The
// `approver` field is left as the token subject so the audit row keeps
// the true acting identity — the resolved login never overwrites
// provenance.
//
// When delegatedRule is non-empty the approval landed via the ADR-040
// delegated path (#1026) and the payload records `delegated: "<rule>"`
// — the condition checkDelegation re-evaluated and found met. Token-
// subject attribution for the operator agent is #1027's scope.
// authMethod records how the acting bearer api_token was authenticated
// (E39.3 / #1708): "static" for operator-minted tokens, "oauth" for
// device-flow tokens. Recorded under auth_method when non-empty so a
// decision's audit provenance names the credential kind; empty for
// cookie-session / MCP-token / operator-agent-driver identities, where
// the key is omitted (byte-identical to pre-#1708 payloads).
//
// ADR-055 additive enrichment (E39.4 / #1709): EVERY approval_submitted row
// — legacy gates included — additionally records identity{provider,subject}
// (the submitter's provider-qualified identity) and channel
// (interactive|api|delegated). snapshot, when non-nil, records the quorum
// predicate evaluation under predicate_snapshot; it is nil (key omitted) for
// gates with no approvals block. All new keys ride INSIDE the existing
// hashed payload JSONB — no new top-level audit.Entry / Export v1 field — so
// the hash chain and the E9 verifier's strict decode are unaffected.
func (s *Server) writeApprovalAudit(ctx context.Context, stage *run.Stage, app *approval.Approval, comment, approverGithubLogin string, addScopeFiles, removeScopeFiles []string, sliceAddScopeFiles map[string][]string, sliceMoveScopeFiles map[string][]string, sliceMovesResolved []movedPath, bindingAssertions []bindingAssertion, claimsConcernIDs []string, claimsAllOpenPlanConcerns bool, amendAcceptanceCriteria []acceptanceCriteriaAmendment, delegatedRule, authMethod, channel, onBehalfOf, rejectClass string, snapshot *predicateSnapshot) {
	// ADR-040 D4 (#1027): the acting subject selects the kind — an
	// operator-agent token records agent, every other subject (human
	// tokens, GitHub logins from the PR-review-event path) stays user.
	actorKind := actorKindForSubject(app.ApproverSubject)
	auditPayload := map[string]any{
		"stage_id": stage.ID.String(),
		"decision": string(app.Decision),
		"surface":  string(app.Surface),
		"approver": app.ApproverSubject,
	}
	if app.PlanArtifactID != nil {
		auditPayload["plan_artifact_id"] = app.PlanArtifactID.String()
	}
	if authMethod != "" {
		auditPayload["auth_method"] = authMethod
	}
	// ADR-055 additive identity enrichment (#1709): recorded on every
	// approval_submitted row, legacy gates included. The subject stays the
	// full provider-qualified subject (provenance); provider is the parsed
	// prefix ("" for a bare / prefixless subject).
	provider, _ := splitProviderSubject(app.ApproverSubject)
	auditPayload["identity"] = map[string]any{
		"provider": provider,
		"subject":  app.ApproverSubject,
	}
	if channel != "" {
		auditPayload["channel"] = channel
	}
	// predicate_snapshot is present IFF the gate declares an approvals block
	// (operator binding condition 2); legacy-gate rows pass a nil snapshot.
	if snapshot != nil {
		auditPayload["predicate_snapshot"] = snapshot
	}
	if approverGithubLogin != "" {
		auditPayload["approver_github_login"] = approverGithubLogin
	}
	if app.Decision == approval.DecisionReject && strings.Contains(comment, "--decompose") {
		auditPayload["reject_reason"] = "decompose_required"
	}
	// Structured rejection class (E75.1 / #3729), recorded VERBATIM on a
	// reject that declared one. Deliberately ORTHOGONAL to the reject_reason
	// key just above: that key is the `--decompose` marker's replan TRIGGER,
	// which prompt.go reads back to inject the decompose hint; this one is a
	// pure recording dimension the decision index reads and no prompt
	// consumes. The emptiness half of the guard is what keeps a classless
	// reject — and every approve — byte-identical to today.
	if app.Decision == approval.DecisionReject && rejectClass != "" {
		auditPayload["reject_class"] = rejectClass
	}
	if app.Decision == approval.DecisionReject && comment != "" {
		auditPayload["rejection_comment"] = comment
	}
	if app.Decision == approval.DecisionApprove && comment != "" {
		auditPayload["comment"] = comment
	}
	// Structured scope amendment (#824): record the authoritative paths to
	// fold into the implement scope. Only on approve with a non-empty slice;
	// the prompt builder reads this back via loadApprovalAddScopeFiles.
	if app.Decision == approval.DecisionApprove && len(addScopeFiles) > 0 {
		auditPayload["add_scope_files"] = addScopeFiles
	}
	// Per-slice scope add (#2515): record the CANONICAL index-keyed map the gate
	// produced, so the prompt builder reads it back via
	// loadApprovalSliceAddScopeFiles and folds only the entry keyed to the
	// requesting child's own slice_index. The index — not the title — is the
	// durable join key: it matches the runs.slice_index column the fan-out
	// children carry, and a title-keyed request records byte-identically to the
	// equivalent index-keyed one. The key is omitted on a no-add approve so
	// prompt-hash replay stays byte-identical to today.
	if app.Decision == approval.DecisionApprove && len(sliceAddScopeFiles) > 0 {
		auditPayload["add_scope_files_to_slice"] = sliceAddScopeFiles
	}
	// Per-slice scope MOVE (#2596): record the CANONICAL index-keyed
	// DESTINATION map the gate produced (the prompt builder reads it back via
	// loadApprovalSliceMoveScopeFiles and folds BOTH sides onto the relevant
	// children), plus move_scope_files_resolved — the ordered
	// [{path,from_slice,to_slice}] list. The resolved list is the ONLY place the
	// true MOVE provenance survives: the destination side inherits the SAME
	// add-scope-files fold consumers use (resolveApprovalAddScopeFiles), so
	// trace.go/gate-view label a moved-IN path identically to a genuinely ADDED
	// one — the resolved list disambiguates. Both keys are OMITTED on a no-move
	// approve so prompt-hash replay stays byte-identical to today.
	if app.Decision == approval.DecisionApprove && len(sliceMoveScopeFiles) > 0 {
		auditPayload["move_scope_files_to_slice"] = sliceMoveScopeFiles
		if len(sliceMovesResolved) > 0 {
			auditPayload["move_scope_files_resolved"] = sliceMovesResolved
		}
	}
	// Gate-time scope removal (#1726): record the authoritative paths removed
	// from the implement scope, plus the before/after effective-scope file
	// lists so the removal is durably auditable. Only on approve with a
	// non-empty removal set; the prompt builder reads remove_scope_files back
	// via loadApprovalRemoveScopeFiles. The before/after lists come from the
	// single-source effectiveScopePathSet helper (remove=nil vs
	// remove=removeScopeFiles), the same set the cap gate counts and the
	// prompt builder assembles. A fail-open unresolved set (ok=false) omits
	// the before/after keys but still records remove_scope_files.
	if app.Decision == approval.DecisionApprove && len(removeScopeFiles) > 0 {
		auditPayload["remove_scope_files"] = removeScopeFiles
		if before, _, ok := s.effectiveScopePathSet(ctx, stage.RunID, addScopeFiles, nil); ok {
			auditPayload["scope_files_before"] = before
			if after, _, ok := s.effectiveScopePathSet(ctx, stage.RunID, addScopeFiles, removeScopeFiles); ok {
				auditPayload["scope_files_after"] = after
			}
		}
	}
	// Binding-assertion declaration (#1171): record the operator's declared
	// assertions so the prompt builder reads them back via
	// loadApprovalBindingAssertions. Only on approve with a non-empty slice;
	// the key is omitted otherwise so a no-declaration approve is
	// byte-identical to today.
	if app.Decision == approval.DecisionApprove && len(bindingAssertions) > 0 {
		auditPayload["binding_assertions"] = bindingAssertions
	}
	// Condition-claim declaration (E48.9 / #1956): record the plan-stage
	// concern ids this approval's binding condition answers, so the confirming
	// implement-review hook reads them back via loadApprovalConcernClaims. Only
	// on approve with a non-empty slice; the key is omitted otherwise so a
	// no-claim approve is byte-identical to today.
	// Acceptance-criteria amendment (#2581): record the operator's retirements /
	// restatements / additions (#3181) on the SAME row as the reason and the scope channels that
	// motivated them, so each retirement's id, reason and source are
	// reconstructable from the chain alone. Only on approve with a non-empty
	// slice — the key is omitted otherwise, so an approve that does not use the
	// channel marshals byte-identically to today.
	if app.Decision == approval.DecisionApprove && len(amendAcceptanceCriteria) > 0 {
		auditPayload["amend_acceptance_criteria"] = amendAcceptanceCriteria
		// Scenario retirements (E72.4 / #3328): the FULL entry {id, reason,
		// run_id, pr, retired_at} rides the same row so the reason is carried
		// intact to the served prompt field and the retirement ledger. Omitted
		// when the approve retired no scenario.
		if retired := retiredScenarioEntriesFor(stage.RunID, amendAcceptanceCriteria, time.Now()); len(retired) > 0 {
			auditPayload["retired_scenarios"] = retired
		}
	}
	if app.Decision == approval.DecisionApprove && len(claimsConcernIDs) > 0 {
		auditPayload["claims_concern_ids"] = claimsConcernIDs
	}
	// Shorthand INTENT (E64.77 / #3318): the EXPANDED ids ride claims_concern_ids
	// above, so the resolution path needs nothing here — but without these two
	// keys an approve that used claims_all_open_plan_concerns is indistinguishable
	// from one that hand-listed the same ids, and an expansion that legitimately
	// resolved to ZERO concerns would leave no trace of the operator's declared
	// intent at all. Both keys are omitted otherwise, so a non-shorthand approve
	// marshals byte-identically to today.
	if app.Decision == approval.DecisionApprove && claimsAllOpenPlanConcerns {
		auditPayload["claims_all_open_plan_concerns"] = true
		auditPayload["claims_all_open_plan_concerns_expanded"] = len(claimsConcernIDs)
	}
	if delegatedRule != "" {
		auditPayload["delegated"] = delegatedRule
	}
	// on_behalf_of names the REAL operator whose driver recorded a DELEGATED
	// approval (#2381) when the row's subject was remapped to the distinct
	// operator-agent delegated identity — so actor_subject/actor_kind become the
	// agent identity while the row still names which operator acted. Additive key
	// inside the existing hashed payload JSONB: no strict decoder reads audit
	// payloads and the hash chain covers each row's own payload, so the E9 Export
	// v1 chain and its verifier are unaffected.
	if onBehalfOf != "" {
		auditPayload["on_behalf_of"] = onBehalfOf
	}
	// ADR-083 rule 6's delegation leg (E76.3 / #3766): a DELEGATED approve
	// additionally names the repository's seated captain. Resolved HERE rather
	// than threaded in from approveStageAs so this function's signature — and
	// every existing positional call site — is preserved (approval condition
	// 6). A non-delegated approve never reads the record.
	if delegatedRule != "" {
		principal := s.delegatedCaptainPrincipal(ctx, stage, onBehalfOf)
		if principal.OnBehalfOf != "" {
			auditPayload["on_behalf_of"] = principal.OnBehalfOf
			auditPayload["on_behalf_of_basis"] = principal.OnBehalfOfBasis
		}
		if principal.CaptainSubject != "" {
			auditPayload["captain_subject"] = principal.CaptainSubject
		}
	}
	payload, _ := json.Marshal(auditPayload)

	approver := app.ApproverSubject
	entry, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:        stage.RunID,
		StageID:      &stage.ID,
		Timestamp:    time.Now().UTC(),
		Category:     "approval_submitted",
		ActorKind:    &actorKind,
		ActorSubject: &approver,
		Payload:      payload,
	})
	if err != nil {
		s.cfg.Logger.Error("audit append failed for approval",
			"run_id", stage.RunID,
			"stage_id", stage.ID,
			"error", err.Error(),
		)
		return
	}
	// Divergence (E75.5 / #3733): a PLAN REJECT is the one approval outcome
	// on the allow-list. It runs here — after the approval_submitted entry is
	// on the chain, the tail every reject path (legacy first-vote, quorum,
	// escalation-unreadable) shares — so it can never ask about a decision
	// that was not recorded. Best-effort; it cannot fail or alter the vote.
	if app.Decision == approval.DecisionReject && stage.Type == run.StageTypePlan {
		s.noteGateDivergence(ctx, gateDivergenceDecision{
			RunID: stage.RunID, StageID: stage.ID, Class: decisionindex.ClassPlanApproval,
			Outcome: string(app.Decision), StageKind: string(run.StageTypePlan),
			RejectClass: rejectClass, DecisionSequence: entrySequence(entry),
		})
	}
}

// onBehalfOfBasisCaptain is the on_behalf_of_basis value recorded when a
// delegated approval's on_behalf_of names the seated captain because no human
// principal drove it (E76.3 / #3766, ADR-083 rule 6).
const onBehalfOfBasisCaptain = "captain"

// captainPrincipal is the captain enrichment a DELEGATED approval_submitted
// row carries (E76.3 / #3766). Every field empty = no key is written.
type captainPrincipal struct {
	// OnBehalfOf / OnBehalfOfBasis are set ONLY when the remap named no human
	// principal (the acting identity was already agent-kind): the seated
	// captain becomes the principal, with basis "captain".
	OnBehalfOf      string
	OnBehalfOfBasis string
	// CaptainSubject is set when a human principal DID drive the approve
	// (onBehalfOf non-empty) and is not the captain, so both are recorded.
	CaptainSubject string
}

// delegatedCaptainPrincipal resolves the captain enrichment for a delegated
// approval whose (pre-existing) on_behalf_of is onBehalfOf. The captain is
// read in the RUN's account partition. A vacant seat, an unwired store, a
// failed read, an unreadable run row or a non-UUID account all return the
// zero value — no key invented, the row byte-identical to before E76.3.
// Nothing here reaches quorum or eligibility (ADR-083 rule 1): it runs after
// the vote is recorded and only decorates the audit payload.
func (s *Server) delegatedCaptainPrincipal(ctx context.Context, stage *run.Stage, onBehalfOf string) captainPrincipal {
	if s.cfg.CaptainStore == nil || s.cfg.RunRepo == nil {
		return captainPrincipal{}
	}
	ru, err := s.cfg.RunRepo.GetRun(ctx, stage.RunID)
	if err != nil || ru == nil {
		return captainPrincipal{}
	}
	var acct *uuid.UUID
	if ru.AccountID != "" {
		u, perr := uuid.Parse(ru.AccountID)
		if perr != nil {
			return captainPrincipal{}
		}
		acct = &u
	}
	captainSubject, _, basis := s.currentCaptain(ctx, acct, ru.Repo)
	if basis != captainBasisCaptain || captainSubject == "" {
		return captainPrincipal{}
	}
	if onBehalfOf == "" {
		return captainPrincipal{OnBehalfOf: captainSubject, OnBehalfOfBasis: onBehalfOfBasisCaptain}
	}
	if onBehalfOf != captainSubject {
		return captainPrincipal{CaptainSubject: captainSubject}
	}
	return captainPrincipal{}
}

// checkPlanModelAllowed is the plan-stage model gate (#1013). It resolves the
// implement-model ladder with req.ImplementModel as the operator rung, then
// validates the RESOLVED non-empty value against the run adapter's allow-list.
// Returns (*ResolvedModel, true) to proceed — the pointer is the resolution to
// emit as model_resolved after Submit+advance. Returns (nil, false) after
// writing a 422 plan_invalid_model when the resolved model is non-empty and the
// adapter's configured allow-set omits it; the message names the resolved
// SOURCE (default|spec|plan|operator), so an unknown plan- or spec-recommended
// model — not just the operator field — is caught here rather than at runner
// spawn. A deployment default outside its own allow-list is likewise a config
// error surfaced as 422 source=default (the gate validates the resolved value
// regardless of which rung supplied it).
//
// Fail-OPEN, matching the sibling plan gates:
//   - GetRun failure returns (nil, true): proceed, but emit NOTHING (a nil
//     pointer), so the prompt path falls through to live resolution rather
//     than a shadowing empty model_resolved audit.
//   - An empty/unconfigured allow-list (or an adapter with no set) accepts any
//     model via IsAllowed — byte-identical to today.
//   - An empty resolved model (ModelSourceNone) skips the allow-list check and
//     proceeds; the emitted entry records the deliberate default spawn.
func (s *Server) checkPlanModelAllowed(w http.ResponseWriter, r *http.Request, stage *run.Stage, operatorModel string) (*ResolvedModel, bool) {
	runRow, err := s.cfg.RunRepo.GetRun(r.Context(), stage.RunID)
	if err != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn, "model gate: get run failed",
			slog.String("stage_id", stage.ID.String()),
			slog.String("error", err.Error()),
		)
		return nil, true
	}
	rm := s.gateResolveImplementModel(r.Context(), runRow, operatorModel)
	if rm.Value == "" {
		// Empty resolution: today's default spawn. Nothing to validate.
		return &rm, true
	}
	adapter := adapterForImplementAgent(specImplementExecutorAgent(runRow.WorkflowSpec, runRow.WorkflowID))
	if s.cfg.ImplementAllowedModels.IsAllowed(adapter, rm.Value) {
		return &rm, true
	}
	s.writeError(w, r, http.StatusUnprocessableEntity, "plan_invalid_model",
		fmt.Sprintf("resolved implement model %q (source %s) is not in the configured allow-list for adapter %q; choose an allowed model via the spec executor.model, the plan model_recommendation, or the implement_model approval override, or widen the deployment allow-list",
			rm.Value, rm.Source, adapter),
		map[string]any{
			"stage_id":     stage.ID.String(),
			"model":        rm.Value,
			"model_source": string(rm.Source),
			"adapter":      adapter,
		})
	return nil, false
}

// checkStageModelsAllowed is the plan/review allow-list gate (#1416), the
// plan-stage parity of checkPlanModelAllowed. It validates the RESOLVED plan and
// review models — the very ladders writeStageModelResolutions re-resolves and
// emits — against PlanAllowedModels / ReviewAllowedModels. Returns true to
// proceed; returns false after writing a 422 (plan_model_not_allowed /
// review_model_not_allowed, naming the resolved SOURCE) on the first disallowed
// model.
//
// Fail-OPEN throughout, matching the sibling implement gate:
//   - GetRun failure returns true: proceed, leaving the resolution to the
//     post-advance writeStageModelResolutions, rather than blocking on a read
//     error.
//   - An empty resolved model (ModelSourceNone, today's default spawn) skips its
//     check — there is nothing to validate.
//   - An empty/unconfigured allow-list — or an adapter/provider with no set —
//     accepts any model via IsAllowed, byte-identical to today.
//
// The plan model is keyed by the plan stage's executor.agent adapter
// (specPlanExecutorAgent → adapterForImplementAgent, the same agent→adapter map
// the implement gate uses). The review model is validated against EACH distinct
// implement-review reviewer provider, because the review_model override is
// applied to every heterogeneous reviewer (resolveReviewerInvocationsWithReviewModel);
// a run with no agent reviewers has no provider to validate against and so
// fails open.
func (s *Server) checkStageModelsAllowed(w http.ResponseWriter, r *http.Request, stage *run.Stage, planOverride, reviewOverride string) bool {
	runRow, err := s.cfg.RunRepo.GetRun(r.Context(), stage.RunID)
	if err != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn, "plan/review model gate: get run failed",
			slog.String("stage_id", stage.ID.String()),
			slog.String("error", err.Error()),
		)
		return true
	}

	if planRM := s.gateResolvePlanModel(runRow, planOverride); planRM.Value != "" {
		adapter := adapterForImplementAgent(specPlanExecutorAgent(runRow.WorkflowSpec, runRow.WorkflowID))
		if !s.cfg.PlanAllowedModels.IsAllowed(adapter, planRM.Value) {
			s.writeError(w, r, http.StatusUnprocessableEntity, "plan_model_not_allowed",
				fmt.Sprintf("resolved plan model %q (source %s) is not in the configured allow-list for adapter %q; choose an allowed model via the plan stage executor.model or the plan_model approval override, or widen the deployment allow-list",
					planRM.Value, planRM.Source, adapter),
				map[string]any{
					"stage_id":     stage.ID.String(),
					"model":        planRM.Value,
					"model_source": string(planRM.Source),
					"adapter":      adapter,
				})
			return false
		}
	}

	if reviewRM := s.gateResolveReviewModel(runRow, reviewOverride); reviewRM.Value != "" {
		for _, provider := range s.reviewProvidersForRun(r.Context(), runRow) {
			if s.cfg.ReviewAllowedModels.IsAllowed(provider, reviewRM.Value) {
				continue
			}
			s.writeError(w, r, http.StatusUnprocessableEntity, "review_model_not_allowed",
				fmt.Sprintf("resolved review model %q (source %s) is not in the configured allow-list for reviewer provider %q; choose an allowed model via the review stage executor.model or the review_model approval override, or widen the deployment allow-list",
					reviewRM.Value, reviewRM.Source, provider),
				map[string]any{
					"stage_id":     stage.ID.String(),
					"model":        reviewRM.Value,
					"model_source": string(reviewRM.Source),
					"provider":     provider,
				})
			return false
		}
	}

	return true
}

// reviewProvidersForRun returns the distinct agent reviewer providers the
// review_model override would be applied to — the implement stage's reviewers
// (#1416), where the heterogeneous agent reviewers live and which the
// post-plan-gate (implement) review runs. Order is deterministic (config order,
// first occurrence wins) so the gate rejects on a stable provider. An absent
// reviewers config — or a bare-count form with no declared providers — yields an
// empty slice, so the review allow-list check fails open (nothing to validate).
func (s *Server) reviewProvidersForRun(ctx context.Context, runRow *run.Run) []string {
	reviewersCfg := s.resolveStageReviewers(ctx, runRow, spec.StageTypeImplement)
	if reviewersCfg == nil {
		return nil
	}
	var providers []string
	seen := map[string]bool{}
	for _, a := range reviewersCfg.Agents {
		p := strings.TrimSpace(a.Provider)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		providers = append(providers, p)
	}
	return providers
}

// specPlanExecutorAgent reads executor.agent on the plan stage of the given
// workflow from the reuse-resolved spec (specStageExecutor), falling back to a
// local raw YAML probe when the document does not parse. It returns "" when the
// spec is empty, malformed, or declares no executor.agent. It mirrors
// specImplementExecutorAgent exactly but targets the PLAN stage (prefer a stage
// whose id == "plan", else the first stage whose type == "plan"). The gate maps
// the returned id to the allow-list adapter key via adapterForImplementAgent,
// so an empty/absent agent keys the default-spawn adapter ("claudecode").
func specPlanExecutorAgent(specBytes []byte, workflowID string) string {
	if len(specBytes) == 0 {
		return ""
	}
	if ex, ok := specStageExecutor(specBytes, workflowID, run.StageTypePlan); ok {
		return strings.TrimSpace(ex.Agent)
	}
	var probe struct {
		Workflows map[string]struct {
			Stages []struct {
				ID       string `yaml:"id"`
				Type     string `yaml:"type"`
				Executor struct {
					Agent string `yaml:"agent"`
				} `yaml:"executor"`
			} `yaml:"stages"`
		} `yaml:"workflows"`
	}
	if err := yaml.Unmarshal(specBytes, &probe); err != nil {
		return ""
	}
	wf, ok := probe.Workflows[workflowID]
	if !ok {
		return ""
	}
	for _, st := range wf.Stages {
		if st.ID == "plan" {
			return strings.TrimSpace(st.Executor.Agent)
		}
	}
	for _, st := range wf.Stages {
		if st.Type == "plan" {
			return strings.TrimSpace(st.Executor.Agent)
		}
	}
	return ""
}

// writeStageModelResolutions emits the per-stage model_resolved audit entries on
// a valid plan-stage approve (#1416), extending the implement-only emission of
// #1013. It writes one entry per stamped stage, each keyed to its TARGET stage's
// StageID (so the observability slice reads a stage's model by StageID) and
// tagged with the stage_type discriminator (so the implement runner-spawn reader
// filters to the implement entry regardless of write order):
//
//   - implement: the already-resolved, allow-list-validated value the model gate
//     produced (implementRM), keyed to the implement stage. ALWAYS emitted.
//   - plan: gateResolvePlanModel(planOverride), keyed to the approved plan stage —
//     only when the plan ladder resolves to a non-empty model.
//   - review: gateResolveReviewModel(reviewOverride), keyed to the review stage —
//     only when the workflow has a review stage, the review ladder resolves to a
//     non-empty model, AND at least one agent reviewer provider exists
//     (reviewProvidersForRun > 0) — the same condition checkStageModelsAllowed
//     validates the review model against, so an entry is recorded only when the
//     resolved review model would actually have been allow-list-validated (#1427).
//
// The plan/review entries are suppressed when their resolution is empty: their
// readers (resolvePlanModelForRun, gateResolvedReviewModel) fall back to the
// spec-only / empty resolution when no entry exists, so an empty entry would be
// byte-identical to none — and emitting one would shadow the #1013 single-entry
// surface for a run with no plan/review pin or override. The implement entry is
// NOT suppressed: the runner-spawn reader needs the explicit empty "default
// spawn" decision.
//
// planStage is the approved plan stage. Fail-OPEN throughout, matching the
// sibling gates: a GetRun/ListStagesForRun failure degrades to the legacy
// keying (the implement entry on the plan stage) or skips the per-stage entries
// rather than unwinding the approval. The implement entry is ALWAYS emitted
// (even on a stage-lookup miss) so the runner-spawn route is never starved.
func (s *Server) writeStageModelResolutions(ctx context.Context, planStage *run.Stage, app *approval.Approval, implementRM ResolvedModel, planOverride, reviewOverride string) {
	// Default the implement entry's key to the plan stage (the legacy #1013
	// keying) so a stage-lookup failure still routes the runner spawn; upgrade
	// to the implement stage's id when the lookup succeeds.
	implStageID := planStage.ID
	var stages []*run.Stage
	if runStages, err := s.cfg.RunRepo.ListStagesForRun(ctx, planStage.RunID); err == nil {
		stages = runStages
		if id, ok := findStageIDByType(stages, run.StageTypeImplement); ok {
			implStageID = id
		}
	} else {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "model resolution: list stages failed; falling back to legacy keying",
			slog.String("run_id", planStage.RunID.String()),
			slog.String("error", err.Error()),
		)
	}

	// The run row is read BEFORE the implement entry so the implement stage's
	// executor reasoning effort (#3896) rides on the entry the gate already
	// writes. A GetRun failure leaves the effort empty (both keys omitted) and
	// the implement entry is still emitted below — the runner-spawn route is
	// never starved by the effort lookup.
	runRow, err := s.cfg.RunRepo.GetRun(ctx, planStage.RunID)
	implementEffort := resolveExecutorReasoningEffort("")
	if err == nil {
		implementEffort = s.resolveStageReasoningEffort(ctx, runRow, run.StageTypeImplement)
	}
	s.writeModelResolvedAudit(ctx, planStage.RunID, implStageID, app, implementRM, implementEffort, string(run.StageTypeImplement))

	if err != nil {
		// Implement entry already landed; without the run row the plan/review
		// ladders cannot be resolved, so degrade to implement-only (the #1013
		// surface) rather than unwinding the approval.
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "model resolution: get run failed; skipping plan/review entries",
			slog.String("run_id", planStage.RunID.String()),
			slog.String("error", err.Error()),
		)
		return
	}

	// The plan and review entries are emitted ONLY when their ladder resolves to
	// a NON-EMPTY model. Unlike the implement entry — which the runner-spawn
	// reader (gateResolvedModel) must see even as an explicit empty "default
	// spawn" decision — the plan and review readers (resolvePlanModelForRun,
	// gateResolvedReviewModel) already fall back to the spec-only / empty
	// resolution when no entry exists, so an empty entry is byte-identical to no
	// entry. Suppressing it keeps a run with no plan/review pin or override
	// carrying exactly the single implement entry (#1013's surface), rather than
	// shadow plan/review rows the readers would resolve identically.
	if planRM := s.gateResolvePlanModel(runRow, planOverride); planRM.Value != "" {
		s.writeModelResolvedAudit(ctx, planStage.RunID, planStage.ID, app, planRM, s.resolveStageReasoningEffort(ctx, runRow, run.StageTypePlan), string(run.StageTypePlan))
	}

	// Gate the review entry on the SAME condition checkStageModelsAllowed
	// validates against — at least one agent reviewer provider
	// (reviewProvidersForRun, empty for a review stage with no declared agent
	// reviewers, #1427). Without this, a workflow with a review stage + a
	// non-empty review ladder but NO agent reviewers would record a
	// review_model that the allow-list gate never validated (the validate side
	// only loops over reviewProvidersForRun). Aligning emit with validate keeps
	// the recorded review resolution to runs where the override would actually
	// have been allow-list-checked. Fail-open and best-effort like the rest of
	// this function: no approval unwind.
	if reviewStageID, ok := findStageIDByType(stages, run.StageTypeReview); ok {
		if reviewRM := s.gateResolveReviewModel(runRow, reviewOverride); reviewRM.Value != "" {
			if len(s.reviewProvidersForRun(ctx, runRow)) > 0 {
				s.writeModelResolvedAudit(ctx, planStage.RunID, reviewStageID, app, reviewRM, s.resolveStageReasoningEffort(ctx, runRow, run.StageTypeReview), string(run.StageTypeReview))
			}
		}
	}
}

// findStageIDByType returns the id of the first stage of the given type in the
// run's materialized stage list, or ok=false when none exists (e.g. a workflow
// with no review stage). All stages are materialized at run creation
// (CreateStagesFromSpec), so the implement and review rows exist at plan-approve
// time.
func findStageIDByType(stages []*run.Stage, t run.StageType) (uuid.UUID, bool) {
	for _, st := range stages {
		if st.Type == t {
			return st.ID, true
		}
	}
	return uuid.Nil, false
}

// writeModelResolvedAudit emits one source-tagged model_resolved audit entry
// (CategoryModelResolved, #1013/#1416) for a target stage. The payload is the
// ResolvedModel's {model, model_source} json shape plus a stage_type
// discriminator (modelResolvedPayload): the per-stage readers
// (gateResolvedModelForStage) filter by stage_type, and the observability slice
// reads a stage's model by the entry's StageID. Actor attribution mirrors
// writeApprovalAudit (the acting subject selects agent vs user). Best-effort: a
// logged append failure never unwinds the approval the gate already recorded.
//
// re is the target stage's resolved executor reasoning effort (#3896), stamped
// additively as reasoning_effort / reasoning_effort_source. Both tags are
// omitempty and an empty resolution is {"", ModelSourceNone==""}, so an
// effort-less entry is byte-identical to the pre-#3896 payload. This function
// never decides WHETHER an entry is written — the caller's existing
// conditions do, so an effort alone never mints a plan/review entry.
func (s *Server) writeModelResolvedAudit(ctx context.Context, runID, targetStageID uuid.UUID, app *approval.Approval, rm ResolvedModel, re ResolvedEffort, stageType string) {
	actorKind := actorKindForSubject(app.ApproverSubject)
	approver := app.ApproverSubject
	payload, _ := json.Marshal(modelResolvedPayload{
		ResolvedModel:         rm,
		StageType:             stageType,
		ReasoningEffort:       re.Value,
		ReasoningEffortSource: string(re.Source),
	})
	if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:        runID,
		StageID:      &targetStageID,
		Timestamp:    time.Now().UTC(),
		Category:     CategoryModelResolved,
		ActorKind:    &actorKind,
		ActorSubject: &approver,
		Payload:      payload,
	}); err != nil {
		s.cfg.Logger.Error("audit append failed for model_resolved",
			"run_id", runID,
			"stage_id", targetStageID,
			"stage_type", stageType,
			"error", err.Error(),
		)
	}
}

// resolveSpecStageForRun parses the run's cached WorkflowSpec and
// finds the spec.Stage whose ID or Type matches stageType. Returns
// the parent Workflow, the matched Stage, and the timeout source
// string used for audit payloads. When WorkflowSpec is absent the
// function returns zero values with timeoutSource="backend_default"
// and nil error — callers fall through to spec.DefaultStageTimeout.
func resolveSpecStageForRun(runRow *run.Run, stageType run.StageType) (spec.Workflow, spec.Stage, string, error) {
	if len(runRow.WorkflowSpec) == 0 {
		return spec.Workflow{}, spec.Stage{}, "backend_default", nil
	}
	parsed, err := spec.ParseBytes(runRow.WorkflowSpec)
	if err != nil {
		return spec.Workflow{}, spec.Stage{}, "", fmt.Errorf("parse workflow spec: %w", err)
	}
	wf, ok := parsed.Workflows[runRow.WorkflowID]
	if !ok {
		return spec.Workflow{}, spec.Stage{}, "", fmt.Errorf("workflow %q not in spec", runRow.WorkflowID)
	}

	// Primary match: spec stage ID == string(stageType).
	var specStage spec.Stage
	for _, st := range wf.Stages {
		if st.ID == string(stageType) {
			specStage = st
			break
		}
	}
	// Fallback: spec stage Type == stageType.
	if specStage.ID == "" {
		for _, st := range wf.Stages {
			if string(st.Type) == string(stageType) {
				specStage = st
				break
			}
		}
	}

	timeoutSource := "backend_default"
	if specStage.Executor.Timeout.Duration != 0 {
		timeoutSource = "stage_executor_timeout"
	} else if wf.Policy != nil && wf.Policy.MaxStageRuntime.Duration != 0 {
		timeoutSource = "workflow_policy_max_stage_runtime"
	}
	return wf, specStage, timeoutSource, nil
}

// checkPlanBudget enforces the budget gate on plan-stage approvals.
// Returns true when the approval should proceed; returns false (and
// writes the error response) when the plan's runtime estimate
// exceeds the resolved implement-stage budget and neither
// decomposition nor --override-budget is present in the comment.
//
// The estimate the gate reads is plan.GateRuntimeMinutes() —
// max(predicted_runtime_minutes, raw_predicted_runtime_minutes) — NOT the
// calibrated predicted value alone (#2862). Calibration may only ADD
// structure: a fleet factor above 1.0 can still push a plan over the budget,
// but a factor below 1.0 can no longer pull one under it and dissolve a
// required decomposition. When the two estimates STRADDLE the budget the gate
// also records a plan_budget_calibration_crossing audit entry on every outcome
// branch — including the two that let the approval proceed — so a decision the
// factor influenced is reconstructable from the trail.
//
// The budget is the IMPLEMENT stage's spec-resolved timeout widened by
// resolvePlanGateBudget (#994) — max(spec, calibration p95×1.5) clamped
// to spec×2 — the same base the dynamic kill cap builds on, so the gate
// and the runtime the stage actually gets cannot drift apart. Fail-open:
// any spec-parse or calibration unavailability leaves the budget at the
// spec-resolved floor.
//
// When ArtifactRepo is nil or no plan is found (race / manual run),
// the check is skipped and the approval proceeds. On the HTTP approve route
// those cases never reach this gate: checkPlanDecompositionSplitExclusive
// runs first and fails closed on them (#5392).
//
// A plan reaching this gate never carries BOTH a decomposition and a
// split_proposal (#5392): checkPlanDecompositionSplitExclusive refuses that
// shape first, so the decomposition credit below is granted only to a
// decomposition that will fan out. A split plan over budget is therefore
// cleared only by --override-budget.
// planGateVerdict is the channel-independent result of a plan-approval gate
// (scope cap or budget, #5684). The HTTP approve route, the auto-drive
// may_approve arm, and the legacy issue-comment approval channel all call the
// same evaluate* classifier so thresholds, override rules, and refusal codes
// cannot drift across channels.
type planGateVerdict struct {
	refused bool
	code    string
	message string
	details map[string]any
}

// evaluatePlanBudget runs the plan-stage runtime-budget gate (#986, #2862,
// #5684) for any plan-approval channel. Non-plan stages always pass. When
// recordAudit is true (HTTP and issue-comment channels), it records the
// calibration-crossing and violation/override-acknowledged audit rows; the
// polling auto-drive channel passes recordAudit=false so repeated passes do
// not append duplicate rows.
func (s *Server) evaluatePlanBudget(ctx context.Context, stage *run.Stage, comment string, recordAudit bool) planGateVerdict {
	if stage == nil || stage.Type != run.StageTypePlan {
		return planGateVerdict{}
	}
	if s.cfg.ArtifactRepo == nil || s.cfg.RunRepo == nil {
		return planGateVerdict{}
	}

	runRow, err := s.cfg.RunRepo.GetRun(ctx, stage.RunID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "budget check: get run failed",
			slog.String("stage_id", stage.ID.String()),
			slog.String("error", err.Error()),
		)
		return planGateVerdict{}
	}

	// Resolve the IMPLEMENT stage's spec budget explicitly — the gate
	// compares the plan's prediction against the implement budget, not
	// the plan stage under approval (stage.Type), which this code used
	// to resolve.
	wf, specStage, timeoutSource, err := resolveSpecStageForRun(runRow, run.StageTypeImplement)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "budget check: resolve spec stage failed",
			slog.String("stage_id", stage.ID.String()),
			slog.String("error", err.Error()),
		)
		return planGateVerdict{}
	}

	specBudget := spec.ResolveStageTimeout(wf, specStage, spec.DefaultStageTimeout)
	budget, budgetSource := s.resolvePlanGateBudget(ctx, runRow.WorkflowID, specBudget)
	budgetMinutes := int(budget.Minutes())
	specBudgetMinutes := int(specBudget.Minutes())

	approvedPlan, err := s.loadApprovedPlanForRun(ctx, stage.RunID)
	if err != nil || approvedPlan == nil {
		return planGateVerdict{}
	}

	// #2862: the gate reads max(predicted, raw), NOT predicted alone. The
	// plan-stage calibration hint tells the planner to fold the fleet factor
	// into predicted_runtime_minutes, so with a sub-1.0 factor a raw 90
	// lands at ~50 and a required decomposition dissolves silently.
	// GateRuntimeMinutes (backend/internal/plan) is the ONE place the
	// structure-ADDING-direction rule lives: an absent or zero raw estimate
	// returns PredictedRuntimeMinutes unchanged, so every legacy plan is
	// gated byte-for-byte as before, while a factor ABOVE 1.0 can still push
	// a plan over. The gate can only evaluate a raw estimate the planner
	// actually REPORTS; an unreported one is made conspicuous to the
	// approver by the plan_warnings unreported-raw advisory instead
	// (server/plan_warnings.go), not silently trusted.
	predictedMinutes := approvedPlan.PredictedRuntimeMinutes
	rawMinutes := approvedPlan.RawPredictedRuntimeMinutes
	gateMinutes := approvedPlan.GateRuntimeMinutes()

	// crossed is true exactly when calibration moved the estimate ACROSS the
	// budget threshold in either direction: one of the two values is over
	// budget and the other is not. A crossing therefore ALWAYS implies
	// gateMinutes > budgetMinutes (the gate takes the maximum, and one side
	// is over), so the entry is never written on a within-budget approval —
	// gate_outcome is one of the three over-budget branches and never
	// within_budget. A plan that omits the raw estimate (rawMinutes == 0)
	// can never cross: there is no second number to straddle with.
	crossed := rawMinutes > 0 &&
		((rawMinutes > budgetMinutes) != (predictedMinutes > budgetMinutes))
	if recordAudit && crossed && s.cfg.AuditRepo != nil {
		s.appendBudgetCalibrationCrossing(ctx, runRow, stage,
			budgetCrossingFacts{
				RawMinutes:        rawMinutes,
				PredictedMinutes:  predictedMinutes,
				GateMinutes:       gateMinutes,
				BudgetMinutes:     budgetMinutes,
				BudgetSource:      budgetSource,
				SpecBudgetMinutes: specBudgetMinutes,
				Outcome:           planBudgetOutcome(approvedPlan, comment),
			})
	}

	if gateMinutes <= budgetMinutes {
		return planGateVerdict{}
	}

	// Over budget: decomposition satisfies the gate without override. Such a
	// decomposition never rides alongside a split_proposal: the exclusivity
	// gate refused that shape before this one (#5392), so it will fan out.
	if approvedPlan.Decomposition != nil {
		return planGateVerdict{}
	}

	// budget_minutes is the resolved (p95-aware) value the gate enforces;
	// spec_budget_minutes records the raw spec-resolved floor so historical
	// pre-#994 entries (where budget_minutes WAS the spec value) stay
	// interpretable. timeout_source keeps describing the spec value's
	// provenance; budget_source says which term won the resolution.
	// raw_predicted_minutes and gate_predicted_minutes (#2862) say which
	// number the gate actually read: gate_predicted_minutes is
	// max(predicted, raw), and a zero raw_predicted_minutes means the plan
	// reported no pre-calibration estimate (the legacy shape, gated on
	// predicted alone).
	details := map[string]any{
		"stage_id":               stage.ID.String(),
		"predicted_minutes":      approvedPlan.PredictedRuntimeMinutes,
		"raw_predicted_minutes":  rawMinutes,
		"gate_predicted_minutes": gateMinutes,
		"budget_minutes":         budgetMinutes,
		"budget_source":          budgetSource,
		"spec_budget_minutes":    specBudgetMinutes,
		"timeout_source":         timeoutSource,
	}
	auditPayload, _ := json.Marshal(details)
	systemKind := audit.ActorKind("system")

	if strings.Contains(comment, "--override-budget") {
		if recordAudit && s.cfg.AuditRepo != nil {
			if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
				RunID:     stage.RunID,
				StageID:   &stage.ID,
				Timestamp: time.Now().UTC(),
				Category:  "plan_budget_override_acknowledged",
				ActorKind: &systemKind,
				Payload:   auditPayload,
			}); err != nil {
				s.cfg.Logger.Error("audit append failed for budget override",
					"run_id", stage.RunID, "stage_id", stage.ID, "error", err.Error())
			}
		}
		return planGateVerdict{}
	}

	if recordAudit && s.cfg.AuditRepo != nil {
		if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
			RunID:     stage.RunID,
			StageID:   &stage.ID,
			Timestamp: time.Now().UTC(),
			Category:  "plan_violates_budget",
			ActorKind: &systemKind,
			Payload:   auditPayload,
		}); err != nil {
			s.cfg.Logger.Error("audit append failed for budget violation",
				"run_id", stage.RunID, "stage_id", stage.ID, "error", err.Error())
		}
	}

	return planGateVerdict{
		refused: true,
		code:    "plan_violates_budget",
		message: "plan runtime estimate exceeds the resolved implement-stage budget; the gate reads max(predicted_runtime_minutes, raw_predicted_runtime_minutes) — add decomposition.sub_plans or include --override-budget in the comment. A plan carrying a split_proposal must use --override-budget and never add a decomposition: the two are mutually exclusive (#5392)",
		details: details,
	}
}

func (s *Server) checkPlanBudget(w http.ResponseWriter, r *http.Request, stage *run.Stage, comment string) bool {
	v := s.evaluatePlanBudget(r.Context(), stage, comment, true)
	if !v.refused {
		return true
	}
	s.writeError(w, r, http.StatusUnprocessableEntity, v.code, v.message, v.details)
	return false
}

// planBudgetOutcome names the branch checkPlanBudget takes for an OVER-budget
// plan (#2862). It is called only from the calibration-crossing emit, which
// fires only when the two estimates straddle the budget — and a crossing
// implies the gate maximum is over budget — so the within_budget branch is
// unreachable here BY CONSTRUCTION and is deliberately not enumerated: the
// three returns below are the complete set of outcomes a crossing entry can
// carry. The precedence mirrors checkPlanBudget's own short-circuit order
// (decomposition, then --override-budget, then refusal). As there, a plan
// reaching this point never carries both a decomposition and a split_proposal
// (#5392), so decomposition_satisfied always names a plan that fans out.
func planBudgetOutcome(p *plan.Plan, comment string) string {
	if p.Decomposition != nil {
		return "decomposition_satisfied"
	}
	if strings.Contains(comment, "--override-budget") {
		return "override_acknowledged"
	}
	return "refused"
}

// budgetCrossingFacts carries the numbers a plan_budget_calibration_crossing
// entry records. Grouped into a struct so the emit helper's signature stays
// readable and the payload keys have one definition site.
type budgetCrossingFacts struct {
	RawMinutes        int
	PredictedMinutes  int
	GateMinutes       int
	BudgetMinutes     int
	BudgetSource      string
	SpecBudgetMinutes int
	Outcome           string
}

// appendBudgetCalibrationCrossing writes the plan_budget_calibration_crossing
// audit entry (#2862): the marker that the fleet calibration factor moved the
// plan's runtime estimate ACROSS the resolved implement budget. It is emitted
// on EVERY outcome branch — the two that let the approval proceed
// (decomposition_satisfied, override_acknowledged) as well as the refusal — so
// the trail records the crossing even where the gate did not stop the run.
//
// implied_factor is predicted/raw, the factor the planner actually applied,
// reported as a float so an operator can compare it against the fleet ratio.
// It is written only when RawMinutes > 0; every caller already guards on that
// (a crossing requires a non-zero raw estimate), so the check here is the
// division's own domain guard.
//
// fleet_calibration_ratio is best-effort: resolveCalibrationHint needs a
// workflow's runtime_observed history, so a nil hint (too few samples) or a
// resolution error simply OMITS the key rather than blocking. Like every
// sibling emit in this gate, an append failure logs and never blocks the
// approval — the audit entry is a record of the decision, not part of it.
func (s *Server) appendBudgetCalibrationCrossing(ctx context.Context, runRow *run.Run, stage *run.Stage, f budgetCrossingFacts) {
	payload := map[string]any{
		"stage_id":               stage.ID.String(),
		"raw_predicted_minutes":  f.RawMinutes,
		"predicted_minutes":      f.PredictedMinutes,
		"gate_predicted_minutes": f.GateMinutes,
		"budget_minutes":         f.BudgetMinutes,
		"budget_source":          f.BudgetSource,
		"spec_budget_minutes":    f.SpecBudgetMinutes,
		"gate_outcome":           f.Outcome,
	}
	if f.RawMinutes > 0 {
		payload["implied_factor"] = float64(f.PredictedMinutes) / float64(f.RawMinutes)
	}
	if runRow != nil {
		if hint, err := s.resolveCalibrationHint(ctx, runRow.WorkflowID); err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "budget crossing: resolve calibration hint failed",
				slog.String("stage_id", stage.ID.String()),
				slog.String("error", err.Error()),
			)
		} else if hint != nil {
			payload["fleet_calibration_ratio"] = hint.CalibrationRatio
		}
	}
	body, _ := json.Marshal(payload)
	systemKind := audit.ActorKind("system")
	if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     stage.RunID,
		StageID:   &stage.ID,
		Timestamp: time.Now().UTC(),
		Category:  "plan_budget_calibration_crossing",
		ActorKind: &systemKind,
		Payload:   body,
	}); err != nil {
		s.cfg.Logger.Error("audit append failed for budget calibration crossing",
			"run_id", stage.RunID, "stage_id", stage.ID, "error", err.Error())
	}
}

// checkDecomposedAddScopeFiles enforces the single-owner-file invariant on a
// plan-stage approve's add_scope_files (#2103). An operator-added path is
// persisted as a flat []string and folded into the effective scope at
// implement-prompt-build time by resolveApprovalAddScopeFiles, which returns
// the SAME parent-approval paths to EVERY decomposition child with no per-slice
// filtering — so an added path lands in every slice's effective scope,
// violating the single-owner-file rule checkCrossSliceSharedFiles already
// enforces for PLANNED files and producing a guaranteed add/add fan-in conflict
// (run bc47d2c4). There is no per-slice targeting channel for add_scope_files,
// so the gate fails CLOSED at approval time, before any row is recorded.
//
// Returns true (proceed) ONLY when add_scope_files is empty, OR the plan
// positively loads AND is confirmed non-decomposed (Decomposition == nil).
// Every other state with a NON-EMPTY add_scope_files FAILS CLOSED (writes a 422
// and returns false):
//   - a positively decomposed plan → the guaranteed-conflict case, naming every
//     slice that would inherit each added path;
//   - a load error or a nil/indeterminate plan whose decomposition status cannot
//     be positively determined → refused rather than let through, because an
//     add_scope_files approve must never be recorded without positive
//     confirmation the plan is flat.
//
// This deliberately DIVERGES from checkPlanBudget's fail-open posture on a
// per-request load failure: that gate is an override-able upper-bound heuristic,
// so a transient blip fails open; this gate is categorical (guaranteed conflict,
// no override), so a transient blip must not let the offending approval through.
// With the artifact subsystem wired, loadApprovedPlanForRun returns a non-nil
// *plan.Plan for every real flat plan (a nil/error return means no plan was
// found or a read failed, never a valid flat state), so failing closed on nil
// does not over-block a legitimate flat-plan approve.
//
// The fail-closed guarantee is UNIVERSAL — there is NO config-absence carve-out
// (binding condition 2 / gpt-5.6-sol's HIGH internal-inconsistency,
// claude-fable-5's authz bypass). If ArtifactRepo or RunRepo is unset,
// loadApprovedPlanForRun returns (nil, nil), which this gate treats as
// indeterminate and fails CLOSED rather than passing an unconfirmed add through:
// a non-empty add_scope_files approve must never be recorded without POSITIVE
// confirmation the plan is non-decomposed. Diverging here from
// checkPlanBudget/checkPlanScopeCap's ArtifactRepo==nil fail-open is correct
// because those gates are override-able upper-bound heuristics while this one is
// categorical (guaranteed conflict, no override). Production always wires both
// repos, so the config-absent branch is unreachable there; the divergence only
// tightens a test/misconfiguration path.
func (s *Server) checkDecomposedAddScopeFiles(w http.ResponseWriter, r *http.Request, stage *run.Stage, addScopeFiles []string) bool {
	// Empty add is always safe — nothing to fan out.
	if len(addScopeFiles) == 0 {
		return true
	}

	approvedPlan, err := s.loadApprovedPlanForRun(r.Context(), stage.RunID)
	if err != nil || approvedPlan == nil {
		// Indeterminate: the plan's decomposition status cannot be positively
		// determined, so a non-empty add fails closed (see the doc comment).
		if err != nil {
			s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn, "add-scope-files gate: load plan failed",
				slog.String("stage_id", stage.ID.String()),
				slog.String("error", err.Error()),
			)
		}
		s.writeError(w, r, http.StatusUnprocessableEntity, "plan_add_scope_files_fans_into_slices",
			"add_scope_files was supplied but the run's plan could not be confirmed non-decomposed; the approve is refused so an added path cannot silently fan into every decomposition slice (single-owner-file). Retry once the plan is loadable, or re-plan the decomposition so each added file is declared in exactly one slice's scope.files",
			map[string]any{
				"stage_id":        stage.ID.String(),
				"add_scope_files": addScopeFiles,
				"reason":          "plan_indeterminate",
			})
		return false
	}

	// Positively flat — the safe case, proceed.
	if approvedPlan.Decomposition == nil {
		return true
	}

	// Positively decomposed with a non-empty add: the guaranteed-conflict case.
	// Every slice inherits every added path today, so name them all, in declared
	// order, so the reject surfaces exactly which slices would collide.
	subPlans := approvedPlan.Decomposition.SubPlans
	slices := make([]map[string]any, 0, len(subPlans))
	for i, sp := range subPlans {
		slices = append(slices, map[string]any{
			"index": i,
			"title": sp.Title,
		})
	}
	details := map[string]any{
		"stage_id":        stage.ID.String(),
		"add_scope_files": addScopeFiles,
		"slice_count":     len(subPlans),
		"slices":          slices,
	}

	if s.cfg.AuditRepo != nil {
		auditPayload, _ := json.Marshal(details)
		systemKind := audit.ActorKind("system")
		if _, err := s.cfg.AuditRepo.AppendChained(r.Context(), audit.ChainAppendParams{
			RunID:     stage.RunID,
			StageID:   &stage.ID,
			Timestamp: time.Now().UTC(),
			Category:  "plan_add_scope_files_fans_into_slices",
			ActorKind: &systemKind,
			Payload:   auditPayload,
		}); err != nil {
			s.cfg.Logger.Error("audit append failed for add-scope-files fan-in",
				"run_id", stage.RunID, "stage_id", stage.ID, "error", err.Error())
		}
	}

	s.writeError(w, r, http.StatusUnprocessableEntity, "plan_add_scope_files_fans_into_slices",
		"add_scope_files on a decomposed plan fans into EVERY sub-plan slice, violating single-owner-file and guaranteeing an add/add fan-in conflict; there is no per-slice add channel and no override. Re-plan the decomposition so each added file is declared in exactly one slice's scope.files",
		details)
	return false
}

// errCodeSliceAddRequiresDecomposed is the ONE new error code the per-slice
// add channel introduces (#2515). Every other refusal on this channel is a
// shape/ownership violation and reuses the existing 400 validation_failed code
// with details.field = add_scope_files_to_slice — so the channel adds exactly
// one code, not two, and the API docs enumerate the same single addition.
const errCodeSliceAddRequiresDecomposed = "plan_slice_add_scope_files_requires_decomposed_plan"

// normalizeOwnershipPath renders a scope path in the form ownership containment
// is compared on: whitespace-trimmed with every trailing '/' removed. A
// trailing slash marks a DIRECTORY on this channel (the #824 add_scope_files
// convention the request body inherits), so "pkg/foo/" and "pkg/foo" name the
// same owned subtree and must compare equal.
func normalizeOwnershipPath(p string) string {
	return strings.TrimRight(strings.TrimSpace(p), "/")
}

// scopePathsOverlap reports whether two scope paths overlap in OWNERSHIP —
// identical, or one an ANCESTOR of the other (binding condition 1). String
// equality is NOT sufficient here: a slice may own a DIRECTORY (trailing
// slash), so handing a file INSIDE that directory to a different slice passes
// every equality check while both slices stage the same file at fan-in —
// exactly the add/add conflict single-owner-file exists to prevent.
//
// Containment is compared on path SEGMENT boundaries, so "pkg/foo" does not
// spuriously conflict with the sibling "pkg/foobar". Two paths that both
// normalize to empty (degenerate) compare equal; an empty against a non-empty
// never overlaps.
func scopePathsOverlap(a, b string) bool {
	na, nb := normalizeOwnershipPath(a), normalizeOwnershipPath(b)
	if na == "" || nb == "" {
		return na == nb
	}
	if na == nb {
		return true
	}
	return strings.HasPrefix(nb, na+"/") || strings.HasPrefix(na, nb+"/")
}

// unionScopeAdds flattens a canonical per-slice add map into flat and returns
// the deduped union, so a slice-targeted add consumes scope-cap headroom
// exactly like a flat add (#2515). flat is never mutated; the per-slice paths
// are appended in canonical (index, then path) order so the result is
// deterministic across runs despite Go's randomized map iteration.
func unionScopeAdds(flat []string, perSlice map[string][]string) []string {
	if len(perSlice) == 0 {
		return flat
	}
	out := make([]string, 0, len(flat)+len(perSlice))
	seen := make(map[string]struct{}, len(flat)+len(perSlice))
	for _, p := range flat {
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	keys := make([]string, 0, len(perSlice))
	for k := range perSlice {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		ni, erri := strconv.Atoi(keys[i])
		nj, errj := strconv.Atoi(keys[j])
		if erri == nil && errj == nil {
			return ni < nj
		}
		return keys[i] < keys[j]
	})
	for _, k := range keys {
		for _, p := range perSlice[k] {
			if _, dup := seen[p]; dup {
				continue
			}
			seen[p] = struct{}{}
			out = append(out, p)
		}
	}
	return out
}

// sliceScopeChannelError is the typed refusal SHARED by both per-slice scope
// channels — the #2515 add (validateSliceAddScopeFiles) and the #2596 move
// (validateSliceMoveScopeFiles): a human-readable message plus the `details` map
// the 400 response carries. It is a value type rather than a bare error so the
// gate renders the offending key/path and the resolvable slice list without
// re-deriving them.
type sliceScopeChannelError struct {
	msg     string
	details map[string]any
}

func (e *sliceScopeChannelError) Error() string { return e.msg }

// sliceKeyTarget is one resolved key -> slice-index pairing produced by
// resolveSliceKeys, shared by the add and move per-slice scope channels.
type sliceKeyTarget struct {
	key string
	idx int
}

// resolveSliceKeys resolves each key of a per-slice scope-channel request map to
// a slice index, shared by the #2515 add and #2596 move channels. Resolution is
// deterministic and title-first: a key that exactly matches ONE sub-plan TITLE
// (after trimming) resolves to that slice; otherwise it must parse as a 0-based
// decimal index within range. Explicit intent beats positional coincidence, so a
// plan whose sub-plan title is literally "0" resolves a "0" key by TITLE.
//
// It refuses an AMBIGUOUS key (a duplicate title), an UNRESOLVABLE key (no title
// match and not an in-range index), and two keys resolving to the SAME slice.
// `field` names the request field in every message + details so each channel
// reports its own. Keys are iterated sorted so the first refusal a given input
// produces is stable across runs (Go map order is randomized). Returns the
// targets sorted ascending by slice index.
func resolveSliceKeys(m map[string][]string, subPlans []plan.SubPlanSummary, field string) ([]sliceKeyTarget, *sliceScopeChannelError) {
	titleIdx := make(map[string][]int, len(subPlans))
	for i, sp := range subPlans {
		t := strings.TrimSpace(sp.Title)
		if t == "" {
			continue
		}
		titleIdx[t] = append(titleIdx[t], i)
	}

	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	claimedBy := make(map[int]string, len(keys))
	targets := make([]sliceKeyTarget, 0, len(keys))
	for _, k := range keys {
		trimmed := strings.TrimSpace(k)
		var idx int
		switch matches := titleIdx[trimmed]; {
		case len(matches) > 1:
			return nil, &sliceScopeChannelError{
				msg: fmt.Sprintf("%s key %q is AMBIGUOUS: %d sub-plans share that title, so the target slice cannot be resolved; key by the 0-based slice index instead",
					field, k, len(matches)),
				details: map[string]any{
					"field":  field,
					"key":    k,
					"reason": "slice_key_ambiguous",
					"slices": sliceIndexTitles(subPlans),
				},
			}
		case len(matches) == 1:
			idx = matches[0]
		default:
			n, err := strconv.Atoi(trimmed)
			if err != nil || n < 0 || n >= len(subPlans) {
				return nil, &sliceScopeChannelError{
					msg: fmt.Sprintf("%s key %q resolves to no slice: it matches no sub-plan title and is not a 0-based index in [0,%d); key by an exact sub-plan title or its index",
						field, k, len(subPlans)),
					details: map[string]any{
						"field":  field,
						"key":    k,
						"reason": "slice_key_unresolvable",
						"slices": sliceIndexTitles(subPlans),
					},
				}
			}
			idx = n
		}
		if prior, dup := claimedBy[idx]; dup {
			return nil, &sliceScopeChannelError{
				msg: fmt.Sprintf("%s keys %q and %q both resolve to slice %d (%q); name each slice at most once",
					field, prior, k, idx, subPlans[idx].Title),
				details: map[string]any{
					"field":       field,
					"keys":        []string{prior, k},
					"slice_index": idx,
					"reason":      "duplicate_slice_key",
					"slices":      sliceIndexTitles(subPlans),
				},
			}
		}
		claimedBy[idx] = k
		targets = append(targets, sliceKeyTarget{key: k, idx: idx})
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].idx < targets[j].idx })
	return targets, nil
}

// canonicalizeSlicePaths trims, validates, dedupes and SORTS the path list for
// one resolved key of a per-slice scope channel, shared by the add and move
// channels. It refuses an empty/whitespace path, a non-repo-relative path, and
// an empty list (after trimming). `field` names the request field in the
// messages. Sorting (rather than preserving input order) is what makes two
// requests naming the same paths in different orders canonicalise identically —
// the byte-identical recording prompt-hash replay stability depends on.
func canonicalizeSlicePaths(key string, idx int, raw []string, field string) ([]string, *sliceScopeChannelError) {
	seen := make(map[string]struct{}, len(raw))
	paths := make([]string, 0, len(raw))
	for _, r := range raw {
		p := strings.TrimSpace(r)
		if p == "" {
			return nil, &sliceScopeChannelError{
				msg: fmt.Sprintf("%s key %q lists an empty path; every entry must name a non-empty repo-relative path", field, key),
				details: map[string]any{
					"field":       field,
					"key":         key,
					"slice_index": idx,
					"reason":      "empty_path",
				},
			}
		}
		if !isRepoRelativePath(p) {
			return nil, &sliceScopeChannelError{
				msg: fmt.Sprintf("%s path %q (key %q) must be repo-relative (no leading '/' or '..')", field, p, key),
				details: map[string]any{
					"field":       field,
					"key":         key,
					"path":        p,
					"slice_index": idx,
					"reason":      "path_not_repo_relative",
				},
			}
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		paths = append(paths, p)
	}
	if len(paths) == 0 {
		return nil, &sliceScopeChannelError{
			msg: fmt.Sprintf("%s key %q carries no paths; omit the key or name at least one path", field, key),
			details: map[string]any{
				"field":       field,
				"key":         key,
				"slice_index": idx,
				"reason":      "empty_path_list",
			},
		}
	}
	sort.Strings(paths)
	return paths, nil
}

// sliceIndexTitles renders the decomposition's slices as an ordered
// [{index,title}] list for an error's details, in DECLARED index order (never
// Go map order) so the message is byte-stable across runs.
func sliceIndexTitles(subPlans []plan.SubPlanSummary) []map[string]any {
	out := make([]map[string]any, 0, len(subPlans))
	for i, sp := range subPlans {
		out = append(out, map[string]any{"index": i, "title": sp.Title})
	}
	return out
}

// validateSliceAddScopeFiles resolves an add_scope_files_to_slice request map
// against the plan's decomposition and returns the CANONICAL index-keyed map
// (#2515), or a typed refusal naming the offending key/path.
//
// Key resolution is deterministic and title-first: a key that exactly matches
// one sub-plan TITLE (after trimming) resolves to that slice; otherwise it must
// parse as a 0-based decimal index within range. Explicit intent beats
// positional coincidence, so a plan whose sub-plan title is literally "0"
// resolves a "0" key by TITLE, not by index.
//
// CANONICAL FORM (one rule, pinned by test — the byte-identical
// title-vs-index recording and prompt-hash replay stability both depend on
// exactly one): each key becomes strconv.Itoa(index), and each path list is
// trimmed, deduped, then SORTED lexicographically. Sorting (rather than
// preserving input order) is what makes two requests naming the same paths in
// different orders record byte-identically.
//
// Refusals, each with its own test:
//
//	(a) a key resolving to no slice (unresolvable), or matching a DUPLICATE
//	    title (ambiguous — refused rather than silently first-wins);
//	(b) two keys resolving to the SAME slice;
//	(c) a path whose ownership OVERLAPS a path under a DIFFERENT key in this
//	    same request (containment, not equality — binding condition 1);
//	(d) a path whose ownership OVERLAPS a DIFFERENT slice's declared
//	    scope.files (single-owner-file against the plan itself);
//	(e) an empty/whitespace or non-repo-relative path;
//	(f) a key whose path list is empty after trimming.
//
// Every scan iterates slices by INDEX, never the request map directly, so the
// first refusal a given input produces is stable across runs.
func validateSliceAddScopeFiles(m map[string][]string, subPlans []plan.SubPlanSummary) (map[string][]string, *sliceScopeChannelError) {
	if len(m) == 0 {
		return nil, nil
	}

	targets, kerr := resolveSliceKeys(m, subPlans, "add_scope_files_to_slice")
	if kerr != nil {
		return nil, kerr
	}

	cleaned := make(map[int][]string, len(targets))
	out := make(map[string][]string, len(targets))
	for _, tg := range targets {
		paths, perr := canonicalizeSlicePaths(tg.key, tg.idx, m[tg.key], "add_scope_files_to_slice")
		if perr != nil {
			return nil, perr
		}
		cleaned[tg.idx] = paths
		out[strconv.Itoa(tg.idx)] = paths
	}

	// (c) Cross-key ownership overlap WITHIN this request. Containment, not
	// equality: one key naming a directory and another a file inside it is the
	// same add/add fan-in as naming the identical path twice.
	for a := 0; a < len(targets); a++ {
		for b := a + 1; b < len(targets); b++ {
			ia, ib := targets[a].idx, targets[b].idx
			for _, pa := range cleaned[ia] {
				for _, pb := range cleaned[ib] {
					if !scopePathsOverlap(pa, pb) {
						continue
					}
					return nil, &sliceScopeChannelError{
						msg: fmt.Sprintf("add_scope_files_to_slice paths %q (slice %d, %q) and %q (slice %d, %q) overlap in ownership; a path may be added to exactly ONE slice (single-owner-file)",
							pa, ia, subPlans[ia].Title, pb, ib, subPlans[ib].Title),
						details: map[string]any{
							"field":        "add_scope_files_to_slice",
							"path":         pa,
							"other_path":   pb,
							"slice_index":  ia,
							"other_slice":  ib,
							"reason":       "path_under_two_slices",
							"slices":       sliceIndexTitles(subPlans),
							"overlap_kind": overlapKind(pa, pb),
						},
					}
				}
			}
		}
	}

	// (d) Ownership against the plan's OWN per-slice scopes. This is the
	// refusal the motivating incident (#2515) lands on: a file already declared
	// in slice A that the operator wants alongside slice B's files. The channel
	// ADDS, it does not MOVE — so the message names the owning slice and the
	// remedy rather than leaving an operator to discover it at the gate.
	for _, tg := range targets {
		for _, p := range cleaned[tg.idx] {
			for j, sp := range subPlans {
				if j == tg.idx || sp.Scope == nil {
					continue
				}
				for _, f := range sp.Scope.Files {
					if !scopePathsOverlap(p, f.Path) {
						continue
					}
					return nil, &sliceScopeChannelError{
						msg: fmt.Sprintf("add_scope_files_to_slice path %q (requested for slice %d, %q) is already owned by slice %d (%q), whose declared scope.files carries %q. This channel ADDS a path to one slice; it does NOT MOVE a path between slices, so the add is refused rather than leaving two slices staging the same file. Remedy: re-plan the decomposition (fishhawk_revise_plan, or reject the plan with a re-plan) so %q is declared in the slice that needs it",
							p, tg.idx, subPlans[tg.idx].Title, j, sp.Title, f.Path, p),
						details: map[string]any{
							"field":            "add_scope_files_to_slice",
							"path":             p,
							"requested_slice":  tg.idx,
							"owning_slice":     j,
							"owning_title":     sp.Title,
							"owning_path":      f.Path,
							"reason":           "path_owned_by_another_slice",
							"channel_semantic": "add_not_move",
							"remedy":           "re-plan the decomposition so the path is declared in the slice that needs it; this channel does not move a path between slices",
							"slices":           sliceIndexTitles(subPlans),
							"overlap_kind":     overlapKind(p, f.Path),
						},
					}
				}
			}
		}
	}

	return out, nil
}

// overlapKind labels HOW two overlapping paths overlap, so an operator reading
// the refusal can tell an exact duplicate from a directory-containment
// conflict (the case string equality would have missed).
func overlapKind(a, b string) string {
	na, nb := normalizeOwnershipPath(a), normalizeOwnershipPath(b)
	switch {
	case na == nb:
		return "identical"
	case strings.HasPrefix(nb, na+"/"):
		return "ancestor_directory"
	default:
		return "descendant_path"
	}
}

// checkSliceAddScopeFiles enforces the per-slice add channel's contract on a
// plan-stage approve (#2515), PRE-Submit — before any approval row is inserted,
// for the same ADR-036 reason as its siblings: a refused approve records no row
// so a corrected retry flows normally.
//
// Returns (nil, true) — byte-identical to today — when the map is absent or
// empty. Otherwise it loads the run's plan and:
//
//   - a load error or a nil/indeterminate plan → 422
//     plan_slice_add_scope_files_requires_decomposed_plan with
//     details.reason = plan_indeterminate. FAIL CLOSED, mirroring
//     checkDecomposedAddScopeFiles' divergence from the fail-open sibling
//     gates: the single-owner-file invariant this channel upholds is
//     categorical, so a slice-targeted add must never be recorded without
//     POSITIVE confirmation the plan is decomposed (there would otherwise be no
//     slice to target and the recorded map would be unresolvable at fold time).
//     The fail-closed guarantee is universal — an unwired ArtifactRepo/RunRepo
//     makes loadApprovedPlanForRun return (nil, nil), which is treated as
//     indeterminate, not as a carve-out.
//   - a positively FLAT plan (Decomposition == nil) → the same 422 with
//     details.reason = plan_not_decomposed and a message pointing at plain
//     add_scope_files, which is the correct channel there.
//   - a decomposed plan → validateSliceAddScopeFiles; a refusal renders 400
//     validation_failed carrying the offending key/path plus the ordered
//     {index,title} slice list, so the operator can retry with a resolvable key
//     in one shot.
//
// No audit entry is appended on refusal: the 400-class validation refusals
// elsewhere on this handler (remove_scope_files) do not audit either, and no
// approval row is inserted, so there is nothing to reconcile.
func (s *Server) checkSliceAddScopeFiles(w http.ResponseWriter, r *http.Request, stage *run.Stage, addScopeFilesToSlice map[string][]string) (map[string][]string, bool) {
	if len(addScopeFilesToSlice) == 0 {
		return nil, true
	}

	approvedPlan, err := s.loadApprovedPlanForRun(r.Context(), stage.RunID)
	if err != nil || approvedPlan == nil {
		if err != nil {
			s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn, "slice-add-scope-files gate: load plan failed",
				slog.String("stage_id", stage.ID.String()),
				slog.String("error", err.Error()),
			)
		}
		s.writeError(w, r, http.StatusUnprocessableEntity, errCodeSliceAddRequiresDecomposed,
			"add_scope_files_to_slice was supplied but the run's plan could not be confirmed DECOMPOSED; the approve is refused so a slice-targeted add cannot be recorded against a plan with no resolvable slices. Retry once the plan is loadable",
			map[string]any{
				"stage_id": stage.ID.String(),
				"reason":   "plan_indeterminate",
			})
		return nil, false
	}

	if approvedPlan.Decomposition == nil {
		s.writeError(w, r, http.StatusUnprocessableEntity, errCodeSliceAddRequiresDecomposed,
			"add_scope_files_to_slice targets one slice of a DECOMPOSED plan, but this run's plan is flat (no decomposition); use the plain add_scope_files field instead",
			map[string]any{
				"stage_id": stage.ID.String(),
				"reason":   "plan_not_decomposed",
			})
		return nil, false
	}

	canonical, verr := validateSliceAddScopeFiles(addScopeFilesToSlice, approvedPlan.Decomposition.SubPlans)
	if verr != nil {
		details := verr.details
		if details == nil {
			details = map[string]any{"field": "add_scope_files_to_slice"}
		}
		details["stage_id"] = stage.ID.String()
		s.writeError(w, r, http.StatusBadRequest, "validation_failed", verr.Error(), details)
		return nil, false
	}
	return canonical, true
}

// errCodeSliceMoveRequiresDecomposed and errCodeSliceMoveAfterDispatch are the
// TWO new error codes the per-slice move channel introduces (#2596). Every other
// refusal on this channel is a shape/ownership violation and reuses the existing
// 400 validation_failed code with details.field = move_scope_files_to_slice.
const (
	errCodeSliceMoveRequiresDecomposed = "plan_slice_move_scope_files_requires_decomposed_plan"
	errCodeSliceMoveAfterDispatch      = "plan_slice_move_after_dispatch"
)

// moveFieldName is the request-field name every move-channel refusal reports, so
// the shared helpers (resolveSliceKeys / canonicalizeSlicePaths) and the
// move-specific ownership rules all name one field.
const moveFieldName = "move_scope_files_to_slice"

// movedPath is the durable, human-legible resolution of ONE moved path recorded
// on the approval_submitted audit as move_scope_files_resolved (#2596). It is
// the only surface on which the true MOVE provenance survives — every scope
// consumer folds the destination side identically to a genuine add — so it names
// the SOURCE slice (derived from ownership) and DESTINATION slice explicitly.
type movedPath struct {
	Path      string `json:"path"`
	FromSlice int    `json:"from_slice"`
	ToSlice   int    `json:"to_slice"`
}

// validateSliceMoveScopeFiles resolves a move_scope_files_to_slice request map
// against the plan's decomposition and returns the CANONICAL index-keyed
// DESTINATION map plus the resolved []movedPath list (sorted by ToSlice then
// Path), or a typed refusal (#2596). Keys name the DESTINATION slice and resolve
// exactly like the add channel (resolveSliceKeys); each value must ALREADY be
// declared in the decomposition's scope, and the SOURCE is derived from
// ownership. addCanonical is THIS call's canonical add map, for the cross-channel
// disjointness check.
//
// Rules, in order, each scanning slices by INDEX for stable first-refusal:
//
//	(a) path_under_two_slices — the same path listed under two destination keys;
//	(b) path_in_both_scope_channels — the path also appears in this call's
//	    add_scope_files_to_slice (the fields compose in ONE call but must name
//	    disjoint paths);
//	(c) locate the owner by EXACT ownership identity (normalizeOwnershipPath
//	    equality, not containment); a normalized-equal but NON-byte-exact
//	    request (a trailing-slash alias of a declared directory, e.g. "pkg/dir"
//	    for a declared "pkg/dir/") is refused move_requires_exact_owned_path so
//	    the verbatim destination fold cannot drop the trailing slash and narrow
//	    a directory to a file path;
//	(d) no exact owner but a containment overlap -> move_requires_exact_owned_path
//	    (a directory-valued scope entry must be re-planned, not split by a move);
//	(e) no owner and no overlap -> path_not_in_declared_scope, pointing at
//	    add_scope_files_to_slice as the channel that ADDS a net-new path;
//	(f) owner == destination -> path_already_owned_by_destination (a no-op move);
//	(g) move_would_empty_source_slice — the move would remove the LAST declared
//	    path from a source slice (an empty per-slice scope makes
//	    requireDecomposedScope 409 at dispatch, stranding the child).
func validateSliceMoveScopeFiles(m map[string][]string, subPlans []plan.SubPlanSummary, addCanonical map[string][]string) (map[string][]string, []movedPath, *sliceScopeChannelError) {
	if len(m) == 0 {
		return nil, nil, nil
	}

	targets, kerr := resolveSliceKeys(m, subPlans, moveFieldName)
	if kerr != nil {
		return nil, nil, kerr
	}

	cleaned := make(map[int][]string, len(targets))
	out := make(map[string][]string, len(targets))
	for _, tg := range targets {
		paths, perr := canonicalizeSlicePaths(tg.key, tg.idx, m[tg.key], moveFieldName)
		if perr != nil {
			return nil, nil, perr
		}
		cleaned[tg.idx] = paths
		out[strconv.Itoa(tg.idx)] = paths
	}

	// (a) The same path listed under two DESTINATION keys — an ambiguous move
	// with no single destination. Exact ownership identity (a move names an
	// exact owned path), so "pkg/foo" and "pkg/foo/" collide but a directory and
	// a file within it do not (that is the (d) containment refusal's job).
	for a := 0; a < len(targets); a++ {
		for b := a + 1; b < len(targets); b++ {
			ia, ib := targets[a].idx, targets[b].idx
			for _, pa := range cleaned[ia] {
				for _, pb := range cleaned[ib] {
					if normalizeOwnershipPath(pa) != normalizeOwnershipPath(pb) {
						continue
					}
					return nil, nil, &sliceScopeChannelError{
						msg: fmt.Sprintf("move_scope_files_to_slice path %q is listed under two destination slices (%d %q and %d %q); a path can move to exactly ONE slice",
							pa, ia, subPlans[ia].Title, ib, subPlans[ib].Title),
						details: map[string]any{
							"field":       moveFieldName,
							"path":        pa,
							"slice_index": ia,
							"other_slice": ib,
							"reason":      "path_under_two_slices",
							"slices":      sliceIndexTitles(subPlans),
						},
					}
				}
			}
		}
	}

	// (b) Cross-channel disjointness: a path may not be in BOTH the move map and
	// this call's add map. The two channels compose in one approve, but only over
	// disjoint paths — adding and moving the same path in one call is ambiguous.
	if len(addCanonical) > 0 {
		addByNorm := make(map[string]string, len(addCanonical))
		for _, paths := range addCanonical {
			for _, p := range paths {
				addByNorm[normalizeOwnershipPath(p)] = p
			}
		}
		for _, tg := range targets {
			for _, p := range cleaned[tg.idx] {
				if addPath, ok := addByNorm[normalizeOwnershipPath(p)]; ok {
					return nil, nil, &sliceScopeChannelError{
						msg: fmt.Sprintf("move_scope_files_to_slice path %q also appears in add_scope_files_to_slice (as %q); the two channels compose in one approve but must name DISJOINT paths — move OR add a given path, not both",
							p, addPath),
						details: map[string]any{
							"field":       moveFieldName,
							"path":        p,
							"add_path":    addPath,
							"slice_index": tg.idx,
							"reason":      "path_in_both_scope_channels",
						},
					}
				}
			}
		}
	}

	// (c)-(f) Per-path ownership resolution. Iterate targets in ascending slice
	// order (resolveSliceKeys sorted them) for a stable first refusal.
	var resolved []movedPath
	for _, tg := range targets {
		for _, p := range cleaned[tg.idx] {
			owner := -1
			var ownerPath string
			for j, sp := range subPlans {
				if sp.Scope == nil {
					continue
				}
				for _, f := range sp.Scope.Files {
					if normalizeOwnershipPath(f.Path) == normalizeOwnershipPath(p) {
						owner = j
						ownerPath = f.Path
						break
					}
				}
				if owner >= 0 {
					break
				}
			}
			if owner >= 0 && ownerPath != p {
				// (c') Normalized-equal but NOT byte-exact: the request is a
				// trailing-slash alias of the declared entry (normalizeOwnershipPath
				// trims "/"), e.g. "pkg/dir" for a declared directory "pkg/dir/".
				// The accepted spelling is folded VERBATIM into the destination
				// slice (out[dest] -> resolveApprovalSliceMoves -> the gained fold in
				// resolveDecomposedScopeConstraint), so admitting the alias would drop
				// the trailing slash that the scope format uses to mark a directory,
				// narrowing the destination to a FILE path while the source directory
				// is removed. A move names the owned path byte-for-byte; point the
				// operator at the exact declared spelling so a directory move keeps
				// its trailing slash.
				return nil, nil, &sliceScopeChannelError{
					msg: fmt.Sprintf("move_scope_files_to_slice path %q is not the EXACT declared spelling of slice %d (%q)'s owned entry %q — it matches only after trailing-slash normalization. A move folds the path verbatim into the destination, so an alias would drop the trailing slash that marks a directory. Retry naming the owned path exactly as %q",
						p, owner, subPlans[owner].Title, ownerPath, ownerPath),
					details: map[string]any{
						"field":         moveFieldName,
						"path":          p,
						"declared_path": ownerPath,
						"owner_slice":   owner,
						"reason":        "move_requires_exact_owned_path",
						"slices":        sliceIndexTitles(subPlans),
					},
				}
			}
			if owner < 0 {
				// (d) No exact owner — but a containment overlap means the operator
				// named half of a directory-valued declared entry, which a move
				// cannot express (neither side can split the entry). Re-plan.
				for j, sp := range subPlans {
					if sp.Scope == nil {
						continue
					}
					for _, f := range sp.Scope.Files {
						if !scopePathsOverlap(p, f.Path) {
							continue
						}
						return nil, nil, &sliceScopeChannelError{
							msg: fmt.Sprintf("move_scope_files_to_slice path %q is not an EXACT declared scope path: it only overlaps slice %d (%q)'s declared entry %q by directory containment (%s). A move names an exact owned path; a directory-valued scope entry must be re-planned rather than split by a move",
								p, j, sp.Title, f.Path, overlapKind(p, f.Path)),
							details: map[string]any{
								"field":           moveFieldName,
								"path":            p,
								"overlap_path":    f.Path,
								"overlap_slice":   j,
								"overlap_kind":    overlapKind(p, f.Path),
								"requested_slice": tg.idx,
								"reason":          "move_requires_exact_owned_path",
								"slices":          sliceIndexTitles(subPlans),
							},
						}
					}
				}
				// (e) No owner and no overlap — the path is not in the declared
				// scope at all, so there is nothing to move. This is the ADD case.
				return nil, nil, &sliceScopeChannelError{
					msg: fmt.Sprintf("move_scope_files_to_slice path %q (requested for slice %d, %q) is not declared in ANY slice's scope.files, so there is nothing to MOVE. This channel moves an already-in-scope path between slices; to add a NET-NEW path to a slice use add_scope_files_to_slice instead",
						p, tg.idx, subPlans[tg.idx].Title),
					details: map[string]any{
						"field":           moveFieldName,
						"path":            p,
						"requested_slice": tg.idx,
						"reason":          "path_not_in_declared_scope",
						"remedy":          "use add_scope_files_to_slice to add a net-new path to a slice; move_scope_files_to_slice only relocates an already-declared path",
						"add_channel":     "add_scope_files_to_slice",
						"slices":          sliceIndexTitles(subPlans),
					},
				}
			}
			if owner == tg.idx {
				// (f) Owner IS the destination — a no-op move, refused rather than
				// silently accepted so an operator typo surfaces.
				return nil, nil, &sliceScopeChannelError{
					msg: fmt.Sprintf("move_scope_files_to_slice path %q is ALREADY owned by destination slice %d (%q); the move is a no-op",
						p, tg.idx, subPlans[tg.idx].Title),
					details: map[string]any{
						"field":       moveFieldName,
						"path":        p,
						"owner_path":  ownerPath,
						"slice_index": tg.idx,
						"reason":      "path_already_owned_by_destination",
						"slices":      sliceIndexTitles(subPlans),
					},
				}
			}
			resolved = append(resolved, movedPath{Path: p, FromSlice: owner, ToSlice: tg.idx})
		}
	}

	// (g) move_would_empty_source_slice: refuse a move that removes the LAST
	// declared path from a source slice, for the same reason validateRemoveScope
	// refuses emptying a non-empty scope — an empty per-slice scope makes
	// requireDecomposedScope 409 decomposed_scope_unresolved at dispatch,
	// stranding the child. Aggregate the moved-away paths per source slice, then
	// scan source slices in ascending order for a stable first refusal.
	movedFrom := make(map[int]map[string]struct{})
	for _, mp := range resolved {
		if movedFrom[mp.FromSlice] == nil {
			movedFrom[mp.FromSlice] = make(map[string]struct{})
		}
		movedFrom[mp.FromSlice][normalizeOwnershipPath(mp.Path)] = struct{}{}
	}
	srcIdxs := make([]int, 0, len(movedFrom))
	for src := range movedFrom {
		srcIdxs = append(srcIdxs, src)
	}
	sort.Ints(srcIdxs)
	for _, src := range srcIdxs {
		declared := make(map[string]struct{})
		if subPlans[src].Scope != nil {
			for _, f := range subPlans[src].Scope.Files {
				declared[normalizeOwnershipPath(f.Path)] = struct{}{}
			}
		}
		if len(declared) == 0 {
			continue
		}
		allMoved := true
		for d := range declared {
			if _, ok := movedFrom[src][d]; !ok {
				allMoved = false
				break
			}
		}
		if allMoved {
			return nil, nil, &sliceScopeChannelError{
				msg: fmt.Sprintf("move_scope_files_to_slice would move EVERY declared path out of source slice %d (%q), emptying it; a slice with no scope.files strands its fan-out child at dispatch. Re-plan the decomposition to drop the slice instead",
					src, subPlans[src].Title),
				details: map[string]any{
					"field":        moveFieldName,
					"source_slice": src,
					"reason":       "move_would_empty_source_slice",
					"slices":       sliceIndexTitles(subPlans),
				},
			}
		}
	}

	sort.Slice(resolved, func(i, j int) bool {
		if resolved[i].ToSlice != resolved[j].ToSlice {
			return resolved[i].ToSlice < resolved[j].ToSlice
		}
		return resolved[i].Path < resolved[j].Path
	})
	return out, resolved, nil
}

// checkSliceMoveScopeFiles enforces the per-slice move channel's contract on a
// plan-stage approve (#2596), PRE-Submit — before any approval row is inserted,
// for the same ADR-036 reason as its siblings: a refused approve records no row
// so a corrected retry flows normally.
//
// Returns (nil, nil, true) — byte-identical to today — when the map is absent or
// empty. Otherwise it loads the run's plan and:
//
//   - a load error or a nil/indeterminate plan -> 422
//     plan_slice_move_scope_files_requires_decomposed_plan, details.reason
//     plan_indeterminate. FAIL CLOSED (universal, including an unwired
//     ArtifactRepo/RunRepo, which yields (nil, nil)): a move must never be
//     recorded without POSITIVE confirmation the plan is decomposed.
//   - a positively FLAT plan -> the same 422, details.reason plan_not_decomposed.
//   - a decomposed plan -> validateSliceMoveScopeFiles; a refusal renders 400
//     validation_failed carrying the offending key/path, the resolved
//     {index,title} slice list, and the remedy.
//
// After validation succeeds it runs the dispatched-sibling ordering guard: a
// minted fan-out child whose SliceIndex is a SOURCE or DESTINATION of any
// resolved move that is past run state 'pending' refuses 409
// plan_slice_move_after_dispatch (its work has begun; un-scoping it retroactively
// is the harm). A ListRuns error refuses the same code with details.reason
// dispatch_state_indeterminate rather than admitting a move whose safety could
// not be confirmed. Blockers are selected in ascending slice order so the named
// child is deterministic.
func (s *Server) checkSliceMoveScopeFiles(w http.ResponseWriter, r *http.Request, stage *run.Stage, moveScopeFilesToSlice, addCanonical map[string][]string) (map[string][]string, []movedPath, bool) {
	if len(moveScopeFilesToSlice) == 0 {
		return nil, nil, true
	}

	approvedPlan, err := s.loadApprovedPlanForRun(r.Context(), stage.RunID)
	if err != nil || approvedPlan == nil {
		if err != nil {
			s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn, "slice-move-scope-files gate: load plan failed",
				slog.String("stage_id", stage.ID.String()),
				slog.String("error", err.Error()),
			)
		}
		s.writeError(w, r, http.StatusUnprocessableEntity, errCodeSliceMoveRequiresDecomposed,
			"move_scope_files_to_slice was supplied but the run's plan could not be confirmed DECOMPOSED; the approve is refused so a slice-boundary move cannot be recorded against a plan with no resolvable slices. Retry once the plan is loadable",
			map[string]any{
				"stage_id": stage.ID.String(),
				"reason":   "plan_indeterminate",
			})
		return nil, nil, false
	}

	if approvedPlan.Decomposition == nil {
		s.writeError(w, r, http.StatusUnprocessableEntity, errCodeSliceMoveRequiresDecomposed,
			"move_scope_files_to_slice moves a path between slices of a DECOMPOSED plan, but this run's plan is flat (no decomposition); there are no slices to move between",
			map[string]any{
				"stage_id": stage.ID.String(),
				"reason":   "plan_not_decomposed",
			})
		return nil, nil, false
	}

	canonical, resolved, verr := validateSliceMoveScopeFiles(moveScopeFilesToSlice, approvedPlan.Decomposition.SubPlans, addCanonical)
	if verr != nil {
		details := verr.details
		if details == nil {
			details = map[string]any{"field": moveFieldName}
		}
		details["stage_id"] = stage.ID.String()
		s.writeError(w, r, http.StatusBadRequest, "validation_failed", verr.Error(), details)
		return nil, nil, false
	}

	// Dispatched-sibling ordering guard. A move re-scopes the source AND
	// destination slices; if a fan-out child of either has already left 'pending'
	// its work has begun and un-scoping it retroactively is the harm. FAIL CLOSED
	// on a ListRuns error.
	//
	// ACCEPTED TOCTOU WINDOW: this is a non-atomic check-then-act — a sibling that
	// transitions pending->running BETWEEN this listing and the approval Submit
	// below is admitted, the exact retroactive un-scoping the guard refuses. The
	// window is narrow and mostly unreachable on the normal flow (dispatch happens
	// only AFTER this approval), so it matters only on a repeat approve racing a
	// concurrent dispatch. The plan did not require a transactional guard; a
	// stronger guarantee (advisory-locked read-then-insert) is left as follow-up.
	affected := make(map[int]struct{}, len(resolved)*2)
	for _, mp := range resolved {
		affected[mp.FromSlice] = struct{}{}
		affected[mp.ToSlice] = struct{}{}
	}
	siblings, lerr := s.listDecomposedSiblings(r.Context(), stage.RunID)
	if lerr != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn, "slice-move-scope-files gate: list siblings failed",
			slog.String("stage_id", stage.ID.String()),
			slog.String("error", lerr.Error()),
		)
		s.writeError(w, r, http.StatusConflict, errCodeSliceMoveAfterDispatch,
			"move_scope_files_to_slice could not confirm no source/destination fan-out child has begun (listing minted children failed); the move is refused rather than admitted against unknown dispatch state. Retry once the backend is reachable",
			map[string]any{
				"stage_id": stage.ID.String(),
				"reason":   "dispatch_state_indeterminate",
			})
		return nil, nil, false
	}
	// Select the blocker in ascending slice order for determinism.
	var blocker *run.Run
	for _, sib := range siblings {
		if sib.SliceIndex == nil {
			continue
		}
		if _, ok := affected[*sib.SliceIndex]; !ok {
			continue
		}
		if sib.State == run.StatePending {
			continue
		}
		if blocker == nil || *sib.SliceIndex < *blocker.SliceIndex {
			blocker = sib
		}
	}
	if blocker != nil {
		// Name the resolved move touching the blocker's slice (as source or dest).
		from, to := -1, -1
		var path string
		for _, mp := range resolved {
			if mp.FromSlice == *blocker.SliceIndex || mp.ToSlice == *blocker.SliceIndex {
				from, to, path = mp.FromSlice, mp.ToSlice, mp.Path
				break
			}
		}
		s.writeError(w, r, http.StatusConflict, errCodeSliceMoveAfterDispatch,
			fmt.Sprintf("move_scope_files_to_slice touches slice %d, whose fan-out child (run %s) has already left 'pending' (state %s); re-scoping a slice whose work has begun is refused. Revise the plan or start a fresh run",
				*blocker.SliceIndex, blocker.ID.String(), blocker.State),
			map[string]any{
				"stage_id":     stage.ID.String(),
				"path":         path,
				"from_slice":   from,
				"to_slice":     to,
				"child_run_id": blocker.ID.String(),
				"child_state":  string(blocker.State),
				"slice_index":  *blocker.SliceIndex,
				"reason":       "slice_already_started",
			})
		return nil, nil, false
	}

	return canonical, resolved, true
}

// checkPeriodicBudgetTier enforces the escalating periodic-budget
// acknowledgment gate on plan-stage approvals (#1371). Returns true when
// the approval should proceed; returns false (and writes a 422
// periodic_budget_requires_ack response) when the run's advisory periodic
// budget has escalated to the ack_required or page tier — period spend has
// reached the configured ack multiple of the (possibly overridden) limit —
// and the comment lacks --ack-budget.
//
// This is the calibrate-OR-escalate other half of #1371: once the limit is
// calibrated, a normal week sits below 1x and never reaches this gate; an
// over-budget signal escalates through tiers requiring an audited
// acknowledgment instead of reading 'over' forever. Mirrors checkPlanBudget's
// --override-budget posture: --ack-budget records a
// plan_periodic_budget_tier_acknowledged audit entry; its absence at the ack
// rung records plan_violates_periodic_budget and refuses.
//
// Fail-OPEN throughout, matching the sibling plan gates — a degraded backend
// can never brick the approval gate. Proceeds (return true) when:
//   - RunRepo is nil or doesn't implement runCostSummer (no period sum
//     available),
//   - the run lookup fails, the cached spec is absent/unparseable, the
//     workflow is absent, or it declares no advisory budget,
//   - the budget's period is unrecognized, or
//   - the period-sum query errors,
//   - the evaluated tier is below the ack rung (ok|warn|over).
func (s *Server) checkPeriodicBudgetTier(w http.ResponseWriter, r *http.Request, stage *run.Stage, comment string) bool {
	ctx := r.Context()
	if s.cfg.RunRepo == nil {
		return true
	}
	summer, ok := s.cfg.RunRepo.(runCostSummer)
	if !ok {
		return true
	}
	runRow, err := s.cfg.RunRepo.GetRun(ctx, stage.RunID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "periodic-budget gate: get run failed",
			slog.String("stage_id", stage.ID.String()),
			slog.String("error", err.Error()),
		)
		return true
	}
	if len(runRow.WorkflowSpec) == 0 {
		return true
	}
	parsed, err := spec.ParseBytes(runRow.WorkflowSpec)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "periodic-budget gate: parse spec failed",
			slog.String("stage_id", stage.ID.String()),
			slog.String("error", err.Error()),
		)
		return true
	}
	wf, ok := parsed.Workflows[runRow.WorkflowID]
	if !ok {
		return true
	}

	// The first advisory budget is the one the dogfood workflows declare;
	// blocking budgets are an admission-time gate, never this plan-approval
	// path. No advisory budget → nothing to gate on.
	var b spec.PeriodicBudget
	found := false
	for _, candidate := range wf.Budgets {
		if candidate.Enforcement == spec.EnforcementBlocking {
			continue
		}
		b = candidate
		found = true
		break
	}
	if !found {
		return true
	}

	loc := s.cfg.BudgetLocation
	if loc == nil {
		loc = time.UTC
	}
	b.LimitUSD = s.effectiveBudgetLimit(b)

	d, ok, err := evaluateWorkflowBudget(ctx, summer, runRow.Repo, runRow.WorkflowID, b, time.Now(), loc)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "periodic-budget gate: sum period spend failed",
			slog.String("stage_id", stage.ID.String()),
			slog.String("error", err.Error()),
		)
		return true
	}
	if !ok {
		// Unrecognized period — schema enum makes this unreachable.
		return true
	}

	tier := budget.Tier(d, s.cfg.BudgetAckMultiple, s.cfg.BudgetPageMultiple)
	if !budget.AckRequired(tier) {
		// ok|warn|over — below the acknowledgment rung; nothing to gate.
		return true
	}

	// Resolve the reported ack multiple through the same defensive
	// fallback budget.Tier applied, so the threshold the 422 message and
	// audit payload advertise matches the rung the gate actually evaluated
	// — including the inverted-pair case (e.g. ack=5/page=3 gates at the 2x
	// default and must report 2x, not the configured 5x) (#1371).
	ackMultiple, _ := budget.EffectiveMultiples(s.cfg.BudgetAckMultiple, s.cfg.BudgetPageMultiple)
	auditPayload, _ := json.Marshal(map[string]any{
		"stage_id":     stage.ID.String(),
		"workflow_id":  runRow.WorkflowID,
		"period":       b.Period,
		"spent":        d.Spent,
		"limit":        d.Limit,
		"fraction":     d.Fraction,
		"tier":         tier,
		"ack_multiple": ackMultiple,
	})
	systemKind := audit.ActorKind("system")

	if strings.Contains(comment, "--ack-budget") {
		if s.cfg.AuditRepo != nil {
			if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
				RunID:     stage.RunID,
				StageID:   &stage.ID,
				Timestamp: time.Now().UTC(),
				Category:  "plan_periodic_budget_tier_acknowledged",
				ActorKind: &systemKind,
				Payload:   auditPayload,
			}); err != nil {
				s.cfg.Logger.Error("audit append failed for periodic-budget ack",
					"run_id", stage.RunID, "stage_id", stage.ID, "error", err.Error())
			}
		}
		return true
	}

	if s.cfg.AuditRepo != nil {
		if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
			RunID:     stage.RunID,
			StageID:   &stage.ID,
			Timestamp: time.Now().UTC(),
			Category:  "plan_violates_periodic_budget",
			ActorKind: &systemKind,
			Payload:   auditPayload,
		}); err != nil {
			s.cfg.Logger.Error("audit append failed for periodic-budget violation",
				"run_id", stage.RunID, "stage_id", stage.ID, "error", err.Error())
		}
	}

	s.writeError(w, r, http.StatusUnprocessableEntity, "periodic_budget_requires_ack",
		fmt.Sprintf("period spend $%.2f has reached %.2gx the effective periodic budget limit $%.2f (tier %s); acknowledge the over-budget state by including --ack-budget in the approval comment, or wait for the calendar period to reset",
			d.Spent, ackMultiple, d.Limit, tier),
		map[string]any{
			"stage_id":     stage.ID.String(),
			"workflow_id":  runRow.WorkflowID,
			"period":       b.Period,
			"spent":        d.Spent,
			"limit":        d.Limit,
			"fraction":     d.Fraction,
			"tier":         tier,
			"ack_multiple": ackMultiple,
		})
	return false
}

// validateRemoveScopeFiles trims and validates the remove_scope_files paths
// (#1726), mirroring recover.go's validateExemptScopeFiles: each must be
// non-empty after trim and repo-relative (no leading '/' or ".." traversal —
// the containment contract isRepoRelativePath enforces). Returns the trimmed
// paths or an error describing the first bad entry; empty input yields nil
// with no error.
func validateRemoveScopeFiles(in []string) ([]string, error) {
	if len(in) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(in))
	for _, raw := range in {
		p := strings.TrimSpace(raw)
		if p == "" {
			return nil, errors.New("remove_scope_files entries must name a non-empty repo-relative path")
		}
		if !isRepoRelativePath(p) {
			return nil, fmt.Errorf("remove_scope_files path %q must be repo-relative (no leading '/' or '..')", p)
		}
		out = append(out, p)
	}
	return out, nil
}

// checkRemoveScopeFiles validates a plan-stage approve's remove_scope_files
// (#1726) PRE-Submit. It enforces three fail-closed modes, each with a
// dedicated test:
//
//	(shape)   a non-repo-relative / empty path → 400 validation_failed
//	          field=remove_scope_files (validateRemoveScopeFiles).
//	(present) a removal path absent from the CURRENT effective scope (plan
//	          scope.files ∪ prior add folds ∪ approved amendments ∪ THIS
//	          call's add_scope_files) → 400 (catches operator typos).
//	(empty)   a removal that would empty a NON-empty effective scope → 400
//	          (an empty scope re-enables the runner's `git add -A` fallback,
//	          disabling enforcement).
//
// Returns (trimmed, true) to proceed — the trimmed slice the caller MUST
// thread back into the request so every downstream consumer (checkPlanScopeCap,
// writeApprovalAudit, the prompt-builder subtraction) subtracts the actual
// normalized path rather than the raw whitespace-padded input. An empty removal
// set returns (nil, true) — byte-identical to today. On any refusal it returns
// (nil, false) after writing the response.
//
// Read-error posture matches the sibling plan gates: if the effective scope
// cannot be computed (fail-open ok=false), the semantic presence/empty checks
// are skipped with a WARN so a transient backend hiccup never bricks the gate;
// the shape check still applies, and the prompt-builder subtraction is a
// no-op on a non-present path regardless.
func (s *Server) checkRemoveScopeFiles(w http.ResponseWriter, r *http.Request, stage *run.Stage, addScopeFiles, removeScopeFiles []string) ([]string, bool) {
	trimmed, err := validateRemoveScopeFiles(removeScopeFiles)
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			err.Error(), map[string]any{"field": "remove_scope_files"})
		return nil, false
	}
	if len(trimmed) == 0 {
		return nil, true
	}

	before, _, ok := s.effectiveScopePathSet(r.Context(), stage.RunID, addScopeFiles, nil)
	if !ok {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"remove-scope gate: effective scope unresolved; skipping presence/empty checks",
			slog.String("stage_id", stage.ID.String()),
		)
		return trimmed, true
	}
	present := make(map[string]struct{}, len(before))
	for _, p := range before {
		present[p] = struct{}{}
	}
	for _, p := range trimmed {
		if _, in := present[p]; !in {
			s.writeError(w, r, http.StatusBadRequest, "validation_failed",
				fmt.Sprintf("remove_scope_files path %q is not in the current effective scope; nothing to remove", p),
				map[string]any{
					"field":           "remove_scope_files",
					"path":            p,
					"effective_scope": before,
				})
			return nil, false
		}
		delete(present, p)
	}
	// A removal that empties a non-empty effective scope is refused: an empty
	// scope silently re-enables the runner's `git add -A` fallback, disabling
	// scope enforcement (foldScopePaths / effectiveFixupScope short-circuit on
	// an empty scope).
	if len(before) > 0 && len(present) == 0 {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"remove_scope_files would empty the effective scope; an empty scope disables scope enforcement — keep at least one path or re-plan",
			map[string]any{
				"field":              "remove_scope_files",
				"remove_scope_files": trimmed,
			})
		return nil, false
	}
	return trimmed, true
}

// checkPlanScopeCap enforces the scope-cap gate on plan-stage approvals
// (#983). Returns true when the approval should proceed; returns false
// (and writes the 422 plan_violates_scope_cap response) when the
// effective scope — the plan's scope.files unioned with the approval's
// add_scope_files, prior add_scope_files folds, and approved scope
// amendments, deduped exactly as the prompt builder's foldScopePaths
// dedupes — exceeds the implement stage's resolved max_files_changed
// and the comment lacks --override-scope-cap.
//
// Override posture is now CONDITIONAL (#2415). Declared scope is an upper
// bound on the eventual diff, not a prediction, so --override-scope-cap still
// clears the DECLARED-scope pre-check when the landing can plausibly fit. But
// the override never reached the implement stage's max_files_changed
// re-evaluation, which counts the REAL physical diff: an over-cap change was
// approved with the override and then failed category-B at implement, after a
// full run. So when the plan PROVABLY cannot land — its minimum physical
// changed-file count (minPhysicalFileCount, the most generous reading of the
// number the hard gate counts) already exceeds the cap — the override is
// REFUSED at the plan gate (422 plan_scope_cap_override_unavailable) instead of
// granting a per-run exception the implement stage will not honor.
//
// The refusal is safe to make CATEGORICAL within a run because the cap is
// IMMUTABLE there: this gate resolves it via resolveImplementConstraints and
// the post-implement gate via loadStageConstraintsFromCache, and BOTH parse the
// same runRow.WorkflowSpec snapshot cached at run creation with the same
// min-wins merge — raising .fishhawk/workflows.yaml cannot change an in-flight
// run's cap, so an override that cannot fit today can never fit later in that
// run. --override-scope-cap otherwise mirrors checkPlanBudget's
// --override-budget posture, acknowledged via a
// plan_scope_cap_override_acknowledged audit entry recording that it covers the
// declared-scope pre-check ONLY.
//
// Fail-open matching checkPlanBudget: any read failure, absent spec, or
// missing plan skips the check (effectiveScopePathSetWithOps WARN-logs), so a
// degraded backend can never brick the approval gate. A cap of 0 means
// no cap is configured — nothing to enforce.
// evaluatePlanScopeCap runs the plan-stage scope-cap gate (#983, #2415, #5684)
// for any plan-approval channel. Non-plan stages always pass. When recordAudit
// is true (HTTP and issue-comment channels), it records the violation or
// override audit row; the polling auto-drive channel passes recordAudit=false.
func (s *Server) evaluatePlanScopeCap(ctx context.Context, stage *run.Stage, comment string, addScopeFiles, removeScopeFiles []string, recordAudit bool) planGateVerdict {
	if stage == nil || stage.Type != run.StageTypePlan {
		return planGateVerdict{}
	}
	// Subtract the gate-time removals (#1726) so a cap overflow can be
	// reconciled entirely at the gate (remove or remove+add-replace) without a
	// re-plan. Use effectiveScopePathSetWithOps so the per-path declared
	// operations are available for the minimum-physical-count estimate (#2415);
	// the three early returns below stay byte-identical to the prior gate.
	paths, ops, maxFiles, ok := s.effectiveScopePathSetWithOps(ctx, stage.RunID, addScopeFiles, removeScopeFiles)
	effectiveCount := len(paths)
	if !ok || maxFiles <= 0 || effectiveCount <= maxFiles {
		return planGateVerdict{}
	}

	// The minimum PHYSICAL changed-file count the hard gate counts (#2415).
	// Reported on every headroom surface below alongside the declared count,
	// unconditionally — an operator reasoning about headroom must always know
	// WHICH number the implement gate uses, even when the two coincide.
	minPhysical := minPhysicalFileCount(paths, ops)

	basePayload := map[string]any{
		"stage_id":                 stage.ID.String(),
		"scoped_files":             effectiveCount,
		"min_changed_files":        minPhysical,
		"max_files_changed":        maxFiles,
		"add_scope_files_count":    len(addScopeFiles),
		"remove_scope_files_count": len(removeScopeFiles),
	}
	systemKind := audit.ActorKind("system")

	if strings.Contains(comment, "--override-scope-cap") {
		// The override PROVABLY cannot authorize the landing: even the most
		// generous physical-count reading is over cap, and the cap is fixed for
		// this run. Refuse instead of granting an exception the implement stage
		// will not honor.
		if minPhysical > maxFiles {
			if recordAudit && s.cfg.AuditRepo != nil {
				refusedPayload, _ := json.Marshal(basePayload)
				if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
					RunID:     stage.RunID,
					StageID:   &stage.ID,
					Timestamp: time.Now().UTC(),
					Category:  "plan_scope_cap_override_refused",
					ActorKind: &systemKind,
					Payload:   refusedPayload,
				}); err != nil {
					s.cfg.Logger.Error("audit append failed for scope-cap override refusal",
						"run_id", stage.RunID, "stage_id", stage.ID, "error", err.Error())
				}
			}
			return planGateVerdict{
				refused: true,
				code:    "plan_scope_cap_override_unavailable",
				message: "--override-scope-cap cannot authorize this landing. The effective declared scope is " +
					strconv.Itoa(effectiveCount) + " files and its minimum physical changed-file count is " +
					strconv.Itoa(minPhysical) + ", both against the implement stage's constraints.max_files_changed cap of " +
					strconv.Itoa(maxFiles) + ". The override clears only the declared-scope pre-check; the implement stage " +
					"re-evaluates constraints.max_files_changed against the REAL diff, and that cap is fixed for this run " +
					"(the run-row spec snapshot), so an override that cannot fit today can never fit later in this run. " +
					"Drop declared paths the change will not touch via remove_scope_files, or raise " +
					"constraints.max_files_changed through a governed spec change and start a fresh run.",
				details: basePayload,
			}
		}
		// Override honored: the declared scope is over cap but the minimum
		// physical count still fits, so the landing can plausibly succeed.
		// Record that the override covers the declared-scope pre-check ONLY.
		if recordAudit && s.cfg.AuditRepo != nil {
			ackPayload := map[string]any{
				"stage_id":                 stage.ID.String(),
				"scoped_files":             effectiveCount,
				"min_changed_files":        minPhysical,
				"max_files_changed":        maxFiles,
				"add_scope_files_count":    len(addScopeFiles),
				"remove_scope_files_count": len(removeScopeFiles),
				"note":                     "override covers the declared-scope pre-check only; the implement stage re-evaluates max_files_changed against the real diff",
			}
			ackJSON, _ := json.Marshal(ackPayload)
			if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
				RunID:     stage.RunID,
				StageID:   &stage.ID,
				Timestamp: time.Now().UTC(),
				Category:  "plan_scope_cap_override_acknowledged",
				ActorKind: &systemKind,
				Payload:   ackJSON,
			}); err != nil {
				s.cfg.Logger.Error("audit append failed for scope-cap override",
					"run_id", stage.RunID, "stage_id", stage.ID, "error", err.Error())
			}
		}
		return planGateVerdict{}
	}

	if recordAudit && s.cfg.AuditRepo != nil {
		violationPayload, _ := json.Marshal(basePayload)
		if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
			RunID:     stage.RunID,
			StageID:   &stage.ID,
			Timestamp: time.Now().UTC(),
			Category:  "plan_violates_scope_cap",
			ActorKind: &systemKind,
			Payload:   violationPayload,
		}); err != nil {
			s.cfg.Logger.Error("audit append failed for scope-cap violation",
				"run_id", stage.RunID, "stage_id", stage.ID, "error", err.Error())
		}
	}

	msg := "effective scope.files (plan scope plus add_scope_files minus remove_scope_files) exceeds the implement " +
		"stage's max_files_changed; re-scope the plan, remove paths via remove_scope_files, or include " +
		"--override-scope-cap in the comment"
	if minPhysical > maxFiles {
		// Tell the operator up front that the override will NOT help here — its
		// minimum physical count already exceeds the cap, so the override path
		// would be refused too.
		msg += ". Note: this scope's minimum physical changed-file count (" + strconv.Itoa(minPhysical) +
			") already exceeds the cap, so --override-scope-cap will be refused — raise constraints.max_files_changed " +
			"through a governed spec change and start a fresh run, or drop declared paths via remove_scope_files"
	}
	return planGateVerdict{
		refused: true,
		code:    "plan_violates_scope_cap",
		message: msg,
		details: basePayload,
	}
}

func (s *Server) checkPlanScopeCap(w http.ResponseWriter, r *http.Request, stage *run.Stage, comment string, addScopeFiles, removeScopeFiles []string) bool {
	v := s.evaluatePlanScopeCap(r.Context(), stage, comment, addScopeFiles, removeScopeFiles, true)
	if !v.refused {
		return true
	}
	s.writeError(w, r, http.StatusUnprocessableEntity, v.code, v.message, v.details)
	return false
}

// checkPlanRequiredTests enforces the required-tests gate on plan-stage
// approvals (#2660). Returns true when the approval should proceed; returns
// false (having written a 422 and appended the matching audit entry) when
// the plan PROVABLY cannot satisfy the implement stage's
// `required_outcomes: [tests_added_or_updated]`.
//
// The gate fires only when ALL of:
//   - the implement stage requires tests_added_or_updated, AND
//   - the effective scope (plan scope.files ∪ add_scope_files ∖
//     remove_scope_files, the same set the cap gate counts) contains at
//     least one testable-source path, AND
//   - NO effective path is test-shaped (policy.IsTestPath).
//
// The second condition is load-bearing: a docs-only scope satisfies the
// outcome at implement via the #610 vacuous branch, so refusing it would be
// wrong.
//
// `--comment-only` in the comment is the escape for the one case the
// envelope admits — a comment-only correction to a .go file (the
// policy.DetectCommentOnlyGo exemption). Its posture is CONDITIONAL, mirroring
// --override-scope-cap (#2415): honored when every testable-source path in
// scope is a .go file, and REFUSED CATEGORICALLY (422
// plan_comment_only_override_unavailable) when any is not, because the
// exemption is Go-only and no override can authorize that landing. The honored
// path records that the override covers the PLAN gate only — the implement
// stage re-derives the verdict from the REAL diff.
//
// Fail-open matching its siblings: an unreadable run, an unresolved spec or
// implement stage, and an unresolved effective scope all skip the check, so a
// degraded backend can never brick the approval path.
func (s *Server) checkPlanRequiredTests(w http.ResponseWriter, r *http.Request, stage *run.Stage, comment string, addScopeFiles, removeScopeFiles []string) bool {
	ctx := r.Context()
	if s.cfg.RunRepo == nil {
		return true
	}
	runRow, err := s.cfg.RunRepo.GetRun(ctx, stage.RunID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "required-tests gate: get run failed",
			slog.String("run_id", stage.RunID.String()),
			slog.String("error", err.Error()))
		return true
	}
	outcomes, ok := s.resolveImplementRequiredOutcomes(ctx, runRow)
	if !ok {
		return true
	}
	required := false
	for _, o := range outcomes {
		if o == "tests_added_or_updated" {
			required = true
			break
		}
	}
	if !required {
		return true
	}

	paths, _, ok := s.effectiveScopePathSet(ctx, stage.RunID, addScopeFiles, removeScopeFiles)
	if !ok {
		return true
	}

	var testable, nonGo []string
	for _, p := range paths {
		if policy.IsTestPath(p) {
			// A declared test path satisfies the outcome by construction.
			return true
		}
		if policy.IsTestableSourcePath(p) {
			testable = append(testable, p)
			if !strings.HasSuffix(strings.ToLower(p), ".go") {
				nonGo = append(nonGo, p)
			}
		}
	}
	if len(testable) == 0 {
		// Docs/scripts/config only: the #610 vacuous branch satisfies the
		// outcome at implement, so refusing here would be wrong.
		return true
	}

	basePayload := map[string]any{
		"stage_id":              stage.ID.String(),
		"required_outcome":      "tests_added_or_updated",
		"scoped_files":          len(paths),
		"testable_source_files": len(testable),
		"non_go_source_files":   nonGo,
		"test_paths_declared":   0,
	}
	systemKind := audit.ActorKind("system")
	appendEntry := func(category string) {
		if s.cfg.AuditRepo == nil {
			return
		}
		payload, _ := json.Marshal(basePayload)
		if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
			RunID:     stage.RunID,
			StageID:   &stage.ID,
			Timestamp: time.Now().UTC(),
			Category:  category,
			ActorKind: &systemKind,
			Payload:   payload,
		}); err != nil {
			s.cfg.Logger.Error("audit append failed for required-tests gate",
				"run_id", stage.RunID, "stage_id", stage.ID, "category", category, "error", err.Error())
		}
	}

	if strings.Contains(comment, "--comment-only") {
		if len(nonGo) > 0 {
			// Categorical: the comment-only exemption is .go-only, so no
			// override can authorize a landing that changes another
			// language's source without a test.
			appendEntry("plan_comment_only_override_refused")
			s.writeError(w, r, http.StatusUnprocessableEntity, "plan_comment_only_override_unavailable",
				"--comment-only cannot authorize this landing. The comment-only exemption for "+
					"required_outcomes: tests_added_or_updated covers .go files ONLY, and this scope declares "+
					"non-.go testable source ("+strings.Join(nonGo, ", ")+"). Declare the test file you intend to "+
					"add via add_scope_files, or re-plan the change so the non-.go source is out of scope.",
				basePayload)
			return false
		}
		basePayload["note"] = "override covers the plan gate only; the implement stage re-derives the comment-only verdict from the real diff"
		appendEntry("plan_comment_only_override_acknowledged")
		return true
	}

	appendEntry("plan_missing_required_tests")
	s.writeError(w, r, http.StatusUnprocessableEntity, "plan_missing_required_tests",
		"the implement stage declares required_outcomes: tests_added_or_updated, but the effective scope "+
			"(plan scope.files plus add_scope_files minus remove_scope_files) declares no test file while it "+
			"does declare testable source. The implement stage would fail this constraint as category-B after a "+
			"full run. Declare the test file you intend to add via add_scope_files, or — for a comment-only "+
			"correction to a .go file — approve with --comment-only in the comment.",
		basePayload)
	return false
}

// checkPlanReviewSettled enforces the ADR-036 (#875) plan-approval
// completion gate: it refuses a plan-stage approve while a configured agent
// plan review is still in-flight. Returns true to proceed; writes a typed
// 409 agent_review_pending and returns false to refuse.
//
// Posture mirrors checkPlanBudget / checkApproverAuthorization: every read
// failure fails OPEN (WARN-log, return true) so a transient backend hiccup
// can never brick the approval gate. planReviewSettled decides: the gate fires
// while fewer than the configured TERMINAL review entries (plan_reviewed |
// plan_review_failed | plan_review_skipped) of the newest plan's own round have
// landed and the backstop bound, measured from that round's latest
// plan_review_started or from the time the plan was stored, has not elapsed.
//
// ANY terminal review kind counts toward the unblock, so a timed-out
// reviewer (the #747 budget kill emits a terminal plan_review_failed) never
// strands the gate. The backstop is the belt for a reviewer that dies
// emitting NO terminal entry at all: past the bound, approval is ALLOWED and
// a plan_review_backstop_elapsed audit entry records the degrade.
func (s *Server) checkPlanReviewSettled(w http.ResponseWriter, r *http.Request, stage *run.Stage) bool {
	st := s.planReviewSettled(r.Context(), stage)
	if st.elapsed > 0 {
		s.appendPlanReviewBackstopElapsed(r.Context(), stage, st.configured, st.landed, st.anchor, st.elapsed)
	}
	if !st.pending {
		return true
	}
	s.writeError(w, r, http.StatusConflict, "agent_review_pending",
		"a configured agent plan review is still in-flight; poll fishhawk_get_plan / fishhawk_await_review until the review reaches a terminal state, then retry the approval",
		map[string]any{
			"stage_id":          stage.ID.String(),
			"configured_agents": st.configured,
			"landed_terminal":   st.landed,
		})
	return false
}

// planExclusivityVerdict is the transport-neutral outcome of the #5392
// decomposition / split_proposal exclusivity check, shared by every
// plan-approval channel: the HTTP approve route (checkPlanDecompositionSplitExclusive
// below), the issue-comment channel (HandleApprovalCommand), the auto-drive
// may_approve arm (planExclusivityAutoDriveHold) and the split-filing resume
// verb. refused=false means the approval may proceed.
//
// A refusal is one of two shapes, told apart by code:
//   - code plan_decomposition_with_split_proposal (status 422): the stage's
//     newest standard_v1 plan carries BOTH a non-empty decomposition and a
//     non-empty split_proposal. subPlans and phases carry the counts.
//   - code plan_exclusivity_unverifiable (status 503/500/409): the check
//     could not establish that the plan carries at most one of the two, so it
//     FAILS CLOSED. reason names the mode (artifact_store_unconfigured,
//     artifact_read_failed, plan_artifact_undecodable, no_plan_artifact) and
//     err carries the underlying error, if any, for the log only.
type planExclusivityVerdict struct {
	refused  bool
	status   int
	code     string
	reason   string
	subPlans int
	phases   int
	err      error
}

// carriesBoth reports whether the verdict is the categorical carries-both
// refusal (as opposed to a fail-closed unverifiable one).
func (v planExclusivityVerdict) carriesBoth() bool {
	return v.refused && v.code == planDecompositionWithSplitProposalCode
}

const (
	// planDecompositionWithSplitProposalCode is the error code and the audit
	// category of the #5392 carries-both refusal.
	planDecompositionWithSplitProposalCode = "plan_decomposition_with_split_proposal"
	// planExclusivityUnverifiableCode is the error code of the fail-closed
	// refusal: the exclusivity check could not read or decode the plan.
	planExclusivityUnverifiableCode = "plan_exclusivity_unverifiable"
	// planExclusivityCarriesBothReason is the verdict reason of the
	// carries-both refusal (the issue-comment channel's breadcrumb cause).
	planExclusivityCarriesBothReason = "carries_both"
)

// planDecompositionSplitExclusivity classifies a plan-stage approval against
// the #5392 rule that a plan carries a decomposition OR a split_proposal,
// never both. plan.Parse rejects the pairing and the plan upload refuses it,
// but a plan stored or approved before that rule still exists, and every
// approved-plan loader decodes with json.Unmarshal rather than plan.Parse, so
// this check is the binding layer at approval time.
//
// It FAILS CLOSED: an approval this check cannot clear is refused, never
// admitted, because the budget gate's decomposition credit (checkPlanBudget)
// and the scope-cap trim channel would otherwise admit the very shape the rule
// exists to stop. The rules, in order:
//   - a nil stage or a non-plan stage passes (the rule is plan-only);
//   - no ArtifactRepo → 503, reason artifact_store_unconfigured;
//   - ArtifactRepo.ListForStage error → 500, reason artifact_read_failed;
//   - the NEWEST standard_v1 KindPlan artifact (the gatedPlanArtifact pick
//     rule) is decoded: a decode error → 500, reason
//     plan_artifact_undecodable; Plan.CarriesDecompositionAndSplit → 422
//     plan_decomposition_with_split_proposal with the counts; otherwise pass;
//   - with no standard_v1 plan, a grooming, upkeep or comms report artifact
//     passes, because report stages cannot carry either field;
//   - with no standard_v1 plan, a HUMAN-executed plan stage
//     (ExecutorKind human) passes: the orchestrator walks it to
//     awaiting_approval with no runner, so it has no channel to ship a plan
//     artifact, and with no plan there is no decomposition to credit and no
//     split_proposal to file. A plan stored on such a stage is still
//     classified first (above);
//   - otherwise → 409, reason no_plan_artifact.
//
// It writes nothing: each channel records its own refusal.
func (s *Server) planDecompositionSplitExclusivity(ctx context.Context, stage *run.Stage) planExclusivityVerdict {
	if stage == nil || stage.Type != run.StageTypePlan {
		return planExclusivityVerdict{}
	}
	unverifiable := func(status int, reason string, err error) planExclusivityVerdict {
		return planExclusivityVerdict{refused: true, status: status, code: planExclusivityUnverifiableCode, reason: reason, err: err}
	}
	if s.cfg.ArtifactRepo == nil {
		return unverifiable(http.StatusServiceUnavailable, "artifact_store_unconfigured", nil)
	}
	arts, err := s.cfg.ArtifactRepo.ListForStage(ctx, stage.ID)
	if err != nil {
		return unverifiable(http.StatusInternalServerError, "artifact_read_failed", err)
	}
	// The pick rule mirrors gatedPlanArtifact (autodrive.go): the newest
	// standard_v1 KindPlan artifact is the plan under approval.
	var picked *artifact.Artifact
	report := false
	for _, a := range arts {
		switch a.Kind {
		case artifact.KindGroomingReport, artifact.KindUpkeepReport, artifact.KindCommsReport:
			report = true
		case artifact.KindPlan:
			if a.SchemaVersion == nil || *a.SchemaVersion != "standard_v1" {
				continue
			}
			if picked == nil || a.CreatedAt.After(picked.CreatedAt) {
				picked = a
			}
		}
	}
	if picked == nil {
		if report || stage.ExecutorKind == run.ExecutorHuman {
			return planExclusivityVerdict{}
		}
		return unverifiable(http.StatusConflict, "no_plan_artifact", nil)
	}
	var p plan.Plan
	if err := json.Unmarshal(picked.Content, &p); err != nil {
		return unverifiable(http.StatusInternalServerError, "plan_artifact_undecodable", err)
	}
	if !p.CarriesDecompositionAndSplit() {
		return planExclusivityVerdict{}
	}
	return planExclusivityVerdict{
		refused:  true,
		status:   http.StatusUnprocessableEntity,
		code:     planDecompositionWithSplitProposalCode,
		reason:   planExclusivityCarriesBothReason,
		subPlans: len(p.Decomposition.SubPlans),
		phases:   len(p.SplitProposal.Phases),
	}
}

// appendPlanExclusivityRefusedRow appends the chained
// plan_decomposition_with_split_proposal audit row for a carries-both verdict
// on the given approval channel ("api" or "issue_comment"; the plan upload
// writes its own row with channel plan_upload). Best-effort: an append
// failure is logged and never changes the refusal. A fail-closed
// (unverifiable) verdict writes no row (#5392 HH2).
func (s *Server) appendPlanExclusivityRefusedRow(ctx context.Context, stage *run.Stage, v planExclusivityVerdict, channel string) {
	if s.cfg.AuditRepo == nil || !v.carriesBoth() {
		return
	}
	payload, _ := json.Marshal(map[string]any{
		"stage_id":          stage.ID.String(),
		"sub_plan_count":    v.subPlans,
		"split_phase_count": v.phases,
		"channel":           channel,
	})
	systemKind := audit.ActorKind("system")
	if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     stage.RunID,
		StageID:   &stage.ID,
		Timestamp: time.Now().UTC(),
		Category:  "plan_decomposition_with_split_proposal",
		ActorKind: &systemKind,
		Payload:   payload,
	}); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "audit append failed for plan_decomposition_with_split_proposal",
			slog.String("run_id", stage.RunID.String()),
			slog.String("stage_id", stage.ID.String()),
			slog.String("channel", channel),
			slog.String("error", err.Error()),
		)
	}
}

// checkPlanDecompositionSplitExclusive is the HTTP approve route's wrapper
// over planDecompositionSplitExclusivity (#5392). Returns true to proceed;
// writes the refusal and returns false otherwise.
//
// A carries-both verdict appends a plan_decomposition_with_split_proposal row
// with channel "api" and writes 422 with the counts. It has NO override: the
// remedy is to reject the plan and re-plan with exactly one of the two. A
// fail-closed verdict writes the named status with code
// plan_exclusivity_unverifiable and details {stage_id, reason}, and records
// NOTHING (no approval row, no transition, no audit row).
func (s *Server) checkPlanDecompositionSplitExclusive(w http.ResponseWriter, r *http.Request, stage *run.Stage) bool {
	v := s.planDecompositionSplitExclusivity(r.Context(), stage)
	if !v.refused {
		return true
	}
	if v.carriesBoth() {
		s.appendPlanExclusivityRefusedRow(r.Context(), stage, v, "api")
		s.writeError(w, r, v.status, v.code,
			"the plan carries both a decomposition and a split_proposal, which are mutually exclusive (#5392): a decomposition fans one run's implement stage out into slices, while a split_proposal files each phase as its own issue and skips fan-out. There is no override; reject the plan and re-plan with exactly one of the two",
			map[string]any{
				"stage_id":          stage.ID.String(),
				"sub_plan_count":    v.subPlans,
				"split_phase_count": v.phases,
			})
		return false
	}
	details := map[string]any{
		"stage_id": stage.ID.String(),
		"reason":   v.reason,
	}
	if v.err != nil {
		details[internalCauseKey] = v.err.Error()
	}
	s.writeError(w, r, v.status, v.code,
		"the decomposition / split_proposal exclusivity check (#5392) could not verify the plan under approval, so the approval is refused (fail-closed); ship or repair the plan artifact, or restore the artifact store, and retry",
		details)
	return false
}

// planReviewBackstop computes the hard max-wait bound for the plan-review
// completion gate (ADR-036). It is ReviewBudget.Cap (the #747 worst-case
// per-invocation ceiling) multiplied by the configured agent count, because
// the per-reviewer loop runs invocations serially under advisory authority —
// two reviewers each legitimately near Cap must not trip a false degrade.
// Falls back to planreview.DefaultReviewBudget.Cap when Cap is unset so the
// helper is correct even when the Server is constructed outside New (which
// already defaults a zero-value ReviewBudget).
func (s *Server) planReviewBackstop(agentCount int) time.Duration {
	capDur := s.cfg.ReviewBudget.Cap
	if capDur <= 0 {
		capDur = planreview.DefaultReviewBudget.Cap
	}
	if agentCount < 1 {
		agentCount = 1
	}
	return capDur * time.Duration(agentCount)
}

// appendPlanReviewBackstopElapsed records the ADR-036 backstop degrade: the
// plan-review completion gate allowed an approval because the hard bound
// elapsed before the configured agent reviews all reached a terminal state.
// Best-effort — a logged audit failure never unwinds the approval.
func (s *Server) appendPlanReviewBackstopElapsed(ctx context.Context, stage *run.Stage, configuredAgents, landedTerminal int, startedAt time.Time, elapsed time.Duration) {
	systemKind := audit.ActorKind("system")
	payload, _ := json.Marshal(map[string]any{
		"stage_id":          stage.ID.String(),
		"configured_agents": configuredAgents,
		"landed_terminal":   landedTerminal,
		"started_at":        startedAt.Format(time.RFC3339Nano),
		"elapsed_seconds":   int(elapsed.Seconds()),
	})
	if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     stage.RunID,
		StageID:   &stage.ID,
		Timestamp: time.Now().UTC(),
		Category:  "plan_review_backstop_elapsed",
		ActorKind: &systemKind,
		Payload:   payload,
	}); err != nil {
		s.cfg.Logger.Error("audit append failed for plan_review_backstop_elapsed",
			"run_id", stage.RunID, "stage_id", stage.ID, "error", err.Error())
	}
}

// operatorAgentTokenSubject is the subject an operator-agent token carries
// (ADR-040 D4): the operatorrole prefix plus the shipped role-spec version,
// built from the operatorrole constants so it tracks the role contract.
var operatorAgentTokenSubject = operatorrole.TokenSubjectPrefix + operatorrole.Default().SpecVersion

// delegationRefusalNextActions is the guidance every delegation_* 403 carries
// (#5227). It separates the two things a refused caller tends to conflate:
// delegation is AUTHORITY granted by the workflow spec, and the operator-agent
// token is only the agent's IDENTITY. The token is issued by a human operator;
// it is never requested or minted by an agent, so none of these steps is an
// agent action.
var delegationRefusalNextActions = []string{
	"Delegation is not issued as a token: it is granted by this run's workflow spec — the workflow-v2 `autonomy` tier or `actions.<class>.mode` (the `operator_agent.may_*` knobs on v0/v1 specs). A human edits .fishhawk/workflows.yaml to change it.",
	"The operator agent's own credential is an operator-agent token (subject " + operatorAgentTokenSubject + "). A human operator issues it with `fishhawkd token issue --subject " + operatorAgentTokenSubject + "` (ADR-040 D4); an agent never requests or mints it.",
	"Without delegation, take the action without delegated:true under a human credential.",
}

// delegationPageNextActions replaces them while a page event is active: no
// spec change or token helps then.
var delegationPageNextActions = []string{
	"Ask a person to decide. Do not repeat the request with delegated:true while the event is active.",
	"The person takes the action without delegated:true under their own credential.",
}

// delegationRefusalDetails adds the #5227 guidance keys to a delegation_*
// 403's details: delegated_identity (the operator-agent token subject),
// next_actions, and — on the approve path, where a delegated approval is
// recorded under a distinct identity (#2381) — recorded_as. The existing keys
// pass through unchanged; checkDelegation's messages are untouched.
func delegationRefusalDetails(action string, details map[string]any) map[string]any {
	details["delegated_identity"] = operatorAgentTokenSubject
	details["next_actions"] = delegationRefusalNextActions
	if action == delegation.ActionApprove {
		details["recorded_as"] = operatorrole.DelegatedApprovalActorSubject
	}
	return details
}

// checkDelegation enforces the ADR-040 delegated-action path (#1026),
// shared by the approval, fix-up, retry, and waive handlers. When a
// request opts in with delegated:true, the named action must be
// delegated by the run's effective operator_agent block AND its
// condition must hold against CURRENT run state — re-evaluated here at
// action time through the same backend/internal/delegation code that
// computes GET /v0/runs/{id}'s advisory block, never trusted from a
// client-supplied verdict.
//
// Fail-closed, unlike the human-path gates' fail-open posture: a spec
// that resolves no effective operator_agent block, a block with no knob
// for this action, a legacy run with no cached spec, or missing
// repository wiring all refuse with 403 delegation_not_configured;
// a configured knob whose condition is unmet refuses with 403
// delegation_condition_unmet, details naming the exact failed
// predicate. A met condition with an active page event refuses with the
// same code and names the event in details.page_event: such an event always
// reaches the human. Repository read failures are 500 internal_error — still a
// refusal, reported honestly. Every delegation_* 403 also carries the
// delegationRefusalDetails guidance keys (#5227): delegated_identity,
// next_actions and, on the approve path, recorded_as. Returns the met
// condition name (the rule the caller stamps into its audit payload as
// `delegated: "<rule>"`) and true to proceed.
func (s *Server) checkDelegation(w http.ResponseWriter, r *http.Request, runID uuid.UUID, action string) (string, bool) {
	if s.cfg.RunRepo == nil || s.cfg.ConcernRepo == nil || s.cfg.AuditRepo == nil {
		s.writeError(w, r, http.StatusForbidden, "delegation_not_configured",
			"delegated actions require run, concern, and audit repositories; nothing is delegated on this deployment (fail-closed)",
			delegationRefusalDetails(action, map[string]any{"action": action}))
		return "", false
	}
	runRow, err := s.cfg.RunRepo.GetRun(r.Context(), runID)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"get run for delegation check failed", map[string]any{"error": err.Error()})
		return "", false
	}
	if len(runRow.WorkflowSpec) == 0 {
		s.writeError(w, r, http.StatusForbidden, "delegation_not_configured",
			"the run carries no cached workflow spec, so no operator_agent block can govern it; nothing is delegated (fail-closed)",
			delegationRefusalDetails(action, map[string]any{"action": action, "run_id": runID.String()}))
		return "", false
	}
	parsed, err := spec.ParseBytes(runRow.WorkflowSpec)
	if err != nil {
		s.writeError(w, r, http.StatusForbidden, "delegation_not_configured",
			"the run's cached workflow spec does not parse, so no operator_agent block can be resolved; nothing is delegated (fail-closed)",
			delegationRefusalDetails(action, map[string]any{"action": action, "error": err.Error()}))
		return "", false
	}
	wf, ok := parsed.Workflows[runRow.WorkflowID]
	if !ok {
		s.writeError(w, r, http.StatusForbidden, "delegation_not_configured",
			"the run's workflow is not in its cached spec, so no operator_agent block can be resolved; nothing is delegated (fail-closed)",
			delegationRefusalDetails(action, map[string]any{"action": action, "workflow_id": runRow.WorkflowID}))
		return "", false
	}
	// The escalation resolver is REQUIRED at construction (E53.4 / #2227): a
	// delegated action must be refused when a fired escalation's
	// `max_autonomy` ceiling clamps its class, and an evaluator without a
	// resolver would act on the unclamped matrix. A constructor error reuses
	// this function's existing fail-closed 500.
	ev, err := delegation.NewEvaluator(s.cfg.RunRepo, s.cfg.ConcernRepo, s.cfg.AuditRepo, s.escalationResolver())
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"delegation evaluator could not be built", map[string]any{"action": action, "error": err.Error()})
		return "", false
	}
	// Delegated-action enforcement runs outside any campaign context: pass a
	// nil campaign override so resolution falls through to the workflow
	// contract (the campaign-level override is applied only by the campaign
	// auto-driver, E25.12).
	res, err := ev.Evaluate(r.Context(), runRow, &wf, nil)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"delegation condition evaluation failed", map[string]any{"action": action, "error": err.Error()})
		return "", false
	}
	if res == nil {
		s.writeError(w, r, http.StatusForbidden, "delegation_not_configured",
			"the run's workflow declares no effective operator_agent block; nothing is delegated (fail-closed)",
			delegationRefusalDetails(action, map[string]any{"action": action}))
		return "", false
	}
	for _, d := range res.Actions {
		if d.Action != action {
			continue
		}
		if !d.Met {
			s.writeError(w, r, http.StatusForbidden, "delegation_condition_unmet",
				"the delegated action's condition is not satisfied by current run state",
				delegationRefusalDetails(action, map[string]any{
					"action":       action,
					"condition":    string(d.Condition),
					"unmet_reason": d.UnmetReason,
				}))
			return "", false
		}
		open, err := s.cfg.ConcernRepo.ListOpenByRun(r.Context(), runID)
		if err != nil {
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"list open concerns for delegation page check failed", map[string]any{"action": action, "error": err.Error()})
			return "", false
		}
		if event := s.activePageEvent(r.Context(), runRow, &wf, res, open); event != "" {
			details := delegationRefusalDetails(action, map[string]any{
				"action":    action,
				"condition": string(d.Condition),
				// The detector also reports an event it could not rule out.
				"unmet_reason": event + " is active or could not be ruled out, so a human must decide.",
				"page_event":   event,
			})
			details["next_actions"] = delegationPageNextActions
			s.writeError(w, r, http.StatusForbidden, "delegation_condition_unmet",
				"an active page event requires a human decision", details)
			return "", false
		}
		return string(d.Condition), true
	}
	s.writeError(w, r, http.StatusForbidden, "delegation_not_configured",
		"the effective operator_agent block does not delegate this action (fail-closed)",
		delegationRefusalDetails(action, map[string]any{"action": action}))
	return "", false
}

// delegatedArchitecturalDecisionNextStep is the static next_step on every
// architectural_decision_awaiting_captain refusal (#5507).
const delegatedArchitecturalDecisionNextStep = "read the declaration on the plan gate's plan_warnings advisory " +
	"(fishhawk_get_gate_view stage_kind plan); if no ADR is needed, approve without delegated:true under a human " +
	"credential, otherwise reject the plan"

// refuseDelegatedArchitecturalDecision is the REST sibling of the #5265
// auto-drive may_approve hold (#5507): a delegated:true approve of a PLAN gate
// whose newest standard_v1 plan artifact declares a new_architectural_decision
// is refused 403 architectural_decision_awaiting_captain, because whether the
// direction needs an ADR is the captain's ruling, not something the delegated
// condition settles. It calls architecturalDecisionHoldFor, the one predicate
// shared with architecturalDecisionAutoDriveHold, so the two arms cannot
// disagree; the error code is the auto-drive decision_state string
// (operatorrole.DecisionStateArchitecturalDecisionAwaitingCaptain).
//
// Fail-closed: a list error or an undecodable newest plan artifact refuses
// with the same code and details.reason plan_artifact_unreadable (logged with
// the raw error, which never reaches the response). Not held (returns true):
// a non-plan stage, a stage with no standard_v1 plan artifact, a plan without
// a Declared() declaration, and an unwired ArtifactRepo — the #5265 arm's
// nil-store convention, kept deliberately so both arms share one predicate
// (production always wires ArtifactRepo). On this REST arm an unwired store
// is then refused 503 plan_exclusivity_unverifiable by the later #5392
// exclusivity gate (checkPlanDecompositionSplitExclusive), so the not-held
// result admits nothing on its own.
//
// Called only for delegated submissions, after checkDelegation and before
// Submit, so a refusal writes no approval row. The message and details never
// echo the planner-authored decision_summary, rationale or related_adrs: the
// response reaches the operator agent, where planner text is an injection
// surface. Returns true to proceed.
func (s *Server) refuseDelegatedArchitecturalDecision(w http.ResponseWriter, r *http.Request, stage *run.Stage) bool {
	hold, err := s.architecturalDecisionHoldFor(r.Context(), stage)
	if hold == architecturalHoldNone {
		return true
	}
	reason := "declared"
	msg := "the plan declares a new architectural decision; the captain decides whether the direction needs an ADR, " +
		"so a delegated approval is refused and no approval was recorded"
	if hold == architecturalHoldUnreadable {
		reason = "plan_artifact_unreadable"
		msg = "the gated plan artifact could not be read, so it cannot be shown to declare no new architectural " +
			"decision (fail-closed); a delegated approval is refused and no approval was recorded"
		errText := ""
		if err != nil {
			errText = err.Error()
		}
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn, "approval: gated plan artifact unreadable; refusing delegated approve",
			slog.String("run_id", stage.RunID.String()), slog.String("stage_id", stage.ID.String()),
			slog.String("error", errText))
	}
	s.writeError(w, r, http.StatusForbidden, operatorrole.DecisionStateArchitecturalDecisionAwaitingCaptain, msg,
		map[string]any{
			"run_id":    stage.RunID.String(),
			"stage_id":  stage.ID.String(),
			"reason":    reason,
			"next_step": delegatedArchitecturalDecisionNextStep,
		})
	return false
}

// checkDeployPreflight is the deploy stage's PRE-execution approval gate
// (ADR-038 / #1384). It resolves the deploy stage from the run's cached
// workflow spec, collects its pre-flight constraints (allowed_environments /
// change_freeze / required_upstream), and refuses the approval (422 + a
// deploy_preflight_refused audit) when any is violated. Returns true to
// proceed; false after writing the error response.
//
// FAIL CLOSED (#1384, operator binding condition 1) — the inverse of
// checkPlanBudget's fail-open posture. A deploy stage's effect IS the side
// effect, so an unverifiable deploy must be DENIED, not waved through. Every
// can't-EVALUATE branch (nil repos, run-read failure, absent/unparseable
// spec, deploy stage not found) refuses with 422 deploy_preflight_unevaluable
// and a deploy_preflight_refused audit.
//
// NUANCE: a deploy stage whose spec parses but declares NO pre-flight
// constraints PASSES — there is nothing to enforce. Fail-closed targets the
// can't-evaluate-due-to-error path only, not the no-constraints-declared
// case.
func (s *Server) checkDeployPreflight(w http.ResponseWriter, r *http.Request, stage *run.Stage, comment string) bool {
	ctx := r.Context()

	if s.cfg.RunRepo == nil {
		s.refuseDeploy(w, r, stage, "deploy_preflight_unevaluable",
			"deploy pre-flight cannot be evaluated: run repository is not configured; an unverifiable deploy is denied (fail-closed)", nil)
		return false
	}
	runRow, err := s.cfg.RunRepo.GetRun(ctx, stage.RunID)
	if err != nil {
		s.refuseDeploy(w, r, stage, "deploy_preflight_unevaluable",
			"deploy pre-flight cannot be evaluated: run lookup failed; an unverifiable deploy is denied (fail-closed)",
			map[string]any{"error": err.Error()})
		return false
	}
	// Resolve the SPEC deploy stage for THIS stage row through the shared
	// selection chokepoint (E23.19 / #2642) — the SAME resolver the record and
	// trigger reach, so the gate cannot admit against one stage while they key
	// on another. On a multi-deploy-stage workflow this keys on the stage
	// actually being approved (by its deploy ordinal), not the first deploy
	// stage. The typed reason preserves each precondition's distinct refusal
	// message (operator binding condition 3).
	deployStage, reason, rerr := s.resolveDeploySpecStage(ctx, runRow, stage)
	if s.refuseDeployForResolveReason(w, r, stage, runRow, reason, rerr) {
		return false
	}

	// Collect the pre-flight constraints. NUANCE (#1384 condition 1): a
	// deploy stage that parses but declares NO pre-flight constraints passes
	// — there is nothing to enforce, and fail-closed targets the
	// can't-evaluate path, not the nothing-declared case.
	var (
		changeFreeze  bool
		requiredUp    []string
		hasConstraint bool
	)
	// allowed_environments uses the shared last-wins fold so the record-side
	// membership re-check (deployApprovedEnvironment) enforces the exact
	// allow-list this gate admits against (E23.18 / #2324). The change_freeze /
	// required_upstream arms stay inline — their folds are gate-only.
	allowedEnvs := lastWinsAllowedEnvironments(deployStage)
	if len(allowedEnvs) > 0 {
		hasConstraint = true
	}
	for _, c := range deployStage.Constraints {
		if c.ChangeFreeze != nil {
			changeFreeze = *c.ChangeFreeze
			hasConstraint = true
		}
		if len(c.RequiredUpstream) > 0 {
			requiredUp = c.RequiredUpstream
			hasConstraint = true
		}
	}
	if !hasConstraint {
		return true
	}

	// (a) allowed_environments — the requested target environment is read
	// from a `--environment=<env>` approval-comment flag (#1384 design
	// default, mirroring --override-budget's comment-flag convention).
	if len(allowedEnvs) > 0 {
		env := parseEnvironmentFlag(comment)
		if env == "" || !sliceContains(allowedEnvs, env) {
			s.refuseDeploy(w, r, stage, "deploy_environment_not_allowed",
				fmt.Sprintf("requested deploy environment %q is not in the deploy stage's allowed_environments %v; pass --environment=<env> with an allowed value in the approval comment", env, allowedEnvs),
				map[string]any{"requested_environment": env, "allowed_environments": allowedEnvs})
			return false
		}
	}

	// (b) change_freeze — a spec-declared `change_freeze: true` gates the
	// deploy. The live freeze-window signal is downstream (E23.5/6/10); in
	// this slice the operator overrides an active freeze with an explicit
	// --override-freeze comment flag (an explicit operator sub-action,
	// consistent with the issue's "never a blind retry" philosophy).
	if changeFreeze && !commentHasFlag(comment, "--override-freeze") {
		s.refuseDeploy(w, r, stage, "deploy_change_freeze_active",
			"the deploy stage declares change_freeze; a deploy during an active change freeze requires an explicit --override-freeze in the approval comment",
			map[string]any{"change_freeze": true})
		return false
	}

	// (c) required_upstream — ci_green and review_merged proxies (#1384
	// design default). A required upstream that is not satisfied refuses.
	for _, up := range requiredUp {
		switch up {
		case "ci_green":
			// The typed verdict (#3465) names WHICH branch refused —
			// upstream unresolvable, no snapshot, repo unwired, no
			// implement stage, read failure, pending or failed contexts
			// — so the 422 is actionable instead of one generic line.
			// required_upstream is merged on top of the branch details
			// so every ci_green refusal keeps the key it always carried.
			if v := s.deployCIGreenVerdict(ctx, runRow); !v.Satisfied {
				details := map[string]any{"required_upstream": up}
				for k, val := range v.Details {
					details[k] = val
				}
				s.refuseDeploy(w, r, stage, "deploy_upstream_not_satisfied", v.Reason, details)
				return false
			}
		case "review_merged":
			if !s.deployReviewMerged(ctx, runRow) {
				s.refuseDeploy(w, r, stage, "deploy_upstream_not_satisfied",
					"required upstream review_merged is not satisfied: the run has no pull_request_url and a succeeded review stage",
					map[string]any{"required_upstream": up})
				return false
			}
		default:
			// Unrecognized required_upstream token: fail closed — an
			// upstream the gate cannot evaluate must not pass an
			// unverifiable deploy.
			s.refuseDeploy(w, r, stage, "deploy_upstream_not_satisfied",
				fmt.Sprintf("required upstream %q is not a recognized pre-flight signal; an unevaluable upstream denies the deploy (fail-closed)", up),
				map[string]any{"required_upstream": up})
			return false
		}
	}

	return true
}

// refuseDeploy emits a deploy_preflight_refused audit (system actor) and
// writes a 422 with the given code/message (#1384). Shared by every
// checkDeployPreflight refusal — both the can't-evaluate (fail-closed) path
// and the constraint-violation paths — so every deploy-gate refusal lands a
// uniform audit receipt carrying the specific reason code. Best-effort audit:
// a logged append failure never suppresses the refusal the gate already
// decided.
func (s *Server) refuseDeploy(w http.ResponseWriter, r *http.Request, stage *run.Stage, code, message string, details map[string]any) {
	if details == nil {
		details = map[string]any{}
	}
	details["stage_id"] = stage.ID.String()

	if s.cfg.AuditRepo != nil {
		payload, _ := json.Marshal(map[string]any{
			"stage_id":      stage.ID.String(),
			"refusal_code":  code,
			"refusal_field": message,
		})
		systemKind := audit.ActorKind("system")
		if _, err := s.cfg.AuditRepo.AppendChained(r.Context(), audit.ChainAppendParams{
			RunID:     stage.RunID,
			StageID:   &stage.ID,
			Timestamp: time.Now().UTC(),
			Category:  "deploy_preflight_refused",
			ActorKind: &systemKind,
			Payload:   payload,
		}); err != nil {
			s.cfg.Logger.Error("audit append failed for deploy_preflight_refused",
				"run_id", stage.RunID, "stage_id", stage.ID, "error", err.Error())
		}
	}

	s.writeError(w, r, http.StatusUnprocessableEntity, code, message, details)
}

// parseEnvironmentFlag extracts the value of a `--environment=<env>` flag
// from an approval comment (#1384). Returns the empty string when absent.
func parseEnvironmentFlag(comment string) string {
	const flag = "--environment="
	for _, tok := range strings.Fields(comment) {
		if strings.HasPrefix(tok, flag) {
			return strings.TrimPrefix(tok, flag)
		}
	}
	return ""
}

// commentHasFlag reports whether flag appears as a standalone,
// whitespace-delimited token in an approval comment (#1384 safety). Unlike
// strings.Contains, it does NOT match an embedded occurrence — so a comment
// like "do not --override-freeze" or "see --override-freeze-docs" does not
// count as the operator invoking the flag. Overriding a change freeze is an
// explicit operator sub-action; an incidental substring must never bypass the
// freeze gate.
func commentHasFlag(comment, flag string) bool {
	for _, tok := range strings.Fields(comment) {
		if tok == flag {
			return true
		}
	}
	return false
}

// sliceContains reports whether want is a member of xs.
func sliceContains(xs []string, want string) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}

// deployStageResolveReason classifies why resolveDeploySpecStage could not
// return a deploy spec stage (E23.19 / #2642). It exists so the deploy GATE
// (checkDeployPreflight) can keep its per-precondition refusal messages while
// the record (deploySpecStageForStage) and trigger (resolveDeployDelegate)
// sides collapse every non-OK reason to one fail-closed outcome. Routing the
// selection through a single chokepoint WITHOUT a typed reason would silently
// coarsen the gate's diagnostics (operator binding condition 3); the typed
// reason keeps one selection implementation AND the gate still tells the
// operator WHICH precondition failed.
type deployStageResolveReason int

const (
	deployStageResolveOK               deployStageResolveReason = iota
	deployStageResolveNoSpec                                    // the run carries no cached workflow spec
	deployStageResolveSpecParse                                 // the cached spec does not parse
	deployStageResolveWorkflowMissing                           // the run's workflow is not in its cached spec
	deployStageResolveRowsUnavailable                           // the run's stage rows could not be listed
	deployStageResolveOrdinalUnmatched                          // no deploy spec stage at the stage row's deploy ordinal
)

// refuseDeployForResolveReason maps a resolveDeploySpecStage reason to the
// deploy gate's fail-closed refusal (E23.19 / #2642). It returns false ONLY for
// deployStageResolveOK — meaning the caller may proceed to constraint
// collection with the resolved spec stage; for every other reason it writes the
// precondition's distinct 422 refusal (operator binding condition 3) and
// returns true so checkDeployPreflight refuses.
//
// The trailing default arm is load-bearing, not decorative: a future reason
// constant added to resolveDeploySpecStage without a matching case here must
// STILL refuse rather than proceed with a zero-value spec.Stage. Deleting it
// stops this function compiling (missing return) — the fail-closed posture is
// STRUCTURAL (ADR-038), not contingent on a future editor extending the switch.
func (s *Server) refuseDeployForResolveReason(w http.ResponseWriter, r *http.Request, stage *run.Stage, runRow *run.Run, reason deployStageResolveReason, rerr error) bool {
	switch reason {
	case deployStageResolveOK:
		return false
	case deployStageResolveNoSpec:
		s.refuseDeploy(w, r, stage, "deploy_preflight_unevaluable",
			"deploy pre-flight cannot be evaluated: the run carries no cached workflow spec; an unverifiable deploy is denied (fail-closed)", nil)
		return true
	case deployStageResolveSpecParse:
		s.refuseDeploy(w, r, stage, "deploy_preflight_unevaluable",
			"deploy pre-flight cannot be evaluated: the cached workflow spec does not parse; an unverifiable deploy is denied (fail-closed)",
			map[string]any{"error": rerr.Error()})
		return true
	case deployStageResolveWorkflowMissing:
		s.refuseDeploy(w, r, stage, "deploy_preflight_unevaluable",
			"deploy pre-flight cannot be evaluated: the run's workflow is not in its cached spec; an unverifiable deploy is denied (fail-closed)",
			map[string]any{"workflow_id": runRow.WorkflowID})
		return true
	case deployStageResolveRowsUnavailable:
		s.refuseDeploy(w, r, stage, "deploy_preflight_unevaluable",
			"deploy pre-flight cannot be evaluated: the run's stage rows could not be listed; an unverifiable deploy is denied (fail-closed)",
			map[string]any{"error": rerr.Error()})
		return true
	case deployStageResolveOrdinalUnmatched:
		s.refuseDeploy(w, r, stage, "deploy_preflight_unevaluable",
			"deploy pre-flight cannot be evaluated: no deploy stage in the run's workflow matches this stage row's deploy position; an unverifiable deploy is denied (fail-closed)", nil)
		return true
	default:
		s.refuseDeploy(w, r, stage, "deploy_preflight_unevaluable",
			fmt.Sprintf("deploy pre-flight cannot be evaluated: unrecognized deploy-stage resolve reason %d; an unverifiable deploy is denied (fail-closed)", reason), nil)
		return true
	}
}

// resolveDeploySpecStage is the ONE deploy-stage selection chokepoint the gate
// (checkDeployPreflight), the record (deploySpecStageForStage), and the trigger
// (resolveDeployDelegate) all reach, so none can key on a different deploy stage
// than the others (E23.19 / #2642). It parses the run's cached spec, looks up
// the run's workflow, lists the run's stage rows, and resolves the SPEC deploy
// stage matching `stage`'s deploy ordinal via deployStageForRunStage.
//
// The returned reason lets the gate keep distinct refusal messages; the record
// and trigger treat any non-OK reason as fail-closed. The error is non-nil only
// for SpecParse and RowsUnavailable, carrying the underlying error for the
// gate's refusal detail.
func (s *Server) resolveDeploySpecStage(ctx context.Context, runRow *run.Run, stage *run.Stage) (spec.Stage, deployStageResolveReason, error) {
	if len(runRow.WorkflowSpec) == 0 {
		return spec.Stage{}, deployStageResolveNoSpec, nil
	}
	parsed, err := spec.ParseBytes(runRow.WorkflowSpec)
	if err != nil {
		return spec.Stage{}, deployStageResolveSpecParse, err
	}
	wf, ok := parsed.Workflows[runRow.WorkflowID]
	if !ok {
		return spec.Stage{}, deployStageResolveWorkflowMissing, nil
	}
	rows, err := s.cfg.RunRepo.ListStagesForRun(ctx, stage.RunID)
	if err != nil {
		return spec.Stage{}, deployStageResolveRowsUnavailable, err
	}
	st, ok := deployStageForRunStage(wf, rows, stage)
	if !ok {
		return spec.Stage{}, deployStageResolveOrdinalUnmatched, nil
	}
	return st, deployStageResolveOK, nil
}

// deployStageForRunStage selects the SPEC deploy stage that corresponds to a
// specific persisted stage ROW, keyed on the row's DEPLOY ORDINAL among the
// run's stage rows (E23.19 / #2642). This replaces the former first-match
// firstDeployStage: a workflow may legally declare more than one deploy stage
// (the stage `type` enum includes deploy and $defs/workflow/properties/stages
// is an unconstrained array), and first-match gated and labelled EVERY deploy
// against the FIRST deploy stage — so a legal second deploy stage was checked
// against the wrong allowed_environments and mislabelled.
//
// The key is the deploy ORDINAL, not stage.Sequence-as-spec-index, because two
// production paths create a run's stages from a plan-FILTERED subset of the
// spec (webhook/dispatcher.go CI-retry children and server/recover.go recovery
// children, both via webhook.FilterOutPlanStages), which renumbers Sequence
// densely from 0 over the subset. FilterOutPlanStages drops ONLY plan stages
// and preserves relative order, so the k-th deploy ROW is always the k-th
// deploy SPEC stage — while an index-keyed lookup would land on a non-deploy
// spec stage and refuse EVERY deploy on a retry/recovery child (fail-closed,
// but a functional regression). webhook.CreateStagesFromSpec creates exactly
// one row per spec stage in spec order, establishing the row↔spec-order
// correspondence the ordinal relies on.
//
// It sorts a COPY of rows by Sequence itself (ties broken by stage ID for a
// total, stable order) rather than trusting the repo's ordering: the in-package
// fake ListStagesForRun iterates a Go map, whose order is randomized, so
// depending on repo order would make selection flaky.
//
// Returns ok=false on: a nil stage; a non-deploy stage; a stage absent from
// rows; or a workflow declaring fewer than k+1 deploy stages (a row/spec
// disagreement the caller must fail closed on).
func deployStageForRunStage(wf spec.Workflow, rows []*run.Stage, stage *run.Stage) (spec.Stage, bool) {
	if stage == nil || stage.Type != run.StageTypeDeploy {
		return spec.Stage{}, false
	}
	sorted := make([]*run.Stage, len(rows))
	copy(sorted, rows)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Sequence != sorted[j].Sequence {
			return sorted[i].Sequence < sorted[j].Sequence
		}
		return sorted[i].ID.String() < sorted[j].ID.String()
	})
	// k = the number of deploy-typed rows preceding this stage in sorted order
	// (its deploy ordinal). The walk also proves the stage is present in rows.
	k := 0
	found := false
	for _, st := range sorted {
		if st.ID == stage.ID {
			found = true
			break
		}
		if st.Type == run.StageTypeDeploy {
			k++
		}
	}
	if !found {
		return spec.Stage{}, false
	}
	// Return the k-th deploy stage in SPEC order.
	seen := 0
	for _, sp := range wf.Stages {
		if sp.Type != spec.StageTypeDeploy {
			continue
		}
		if seen == k {
			return sp, true
		}
		seen++
	}
	return spec.Stage{}, false
}

// lastWinsAllowedEnvironments folds a deploy stage's allowed_environments
// pre-flight constraint the way the approval gate admits an environment: the
// LAST non-empty allowed_environments entry across the stage's constraints wins
// (E23.18 / #2324). This is a literal transcription of checkDeployPreflight's
// in-loop `allowedEnvs = c.AllowedEnvironments` assignment, extracted so the
// record-side membership re-check enforces the SAME allow-list the gate did and
// cannot drift from it. Returns nil when no constraint declares one.
func lastWinsAllowedEnvironments(st spec.Stage) []string {
	var allowed []string
	for _, c := range st.Constraints {
		if len(c.AllowedEnvironments) > 0 {
			allowed = c.AllowedEnvironments
		}
	}
	return allowed
}

// deployEvalRun resolves WHICH run the deploy pre-flight gate evaluates
// (E23.11 / #1417). For an appended-deploy run (UpstreamRunID nil) the gate
// evaluates the run itself — byte-for-byte today's behavior. For a standalone
// deploy-only release run (UpstreamRunID set) the gate evaluates the
// referenced upstream feature_change run's ci_green / review_merged instead:
// such a run has no implement/review stage of its own, so the upstream is the
// only thing the pre-flight can evaluate. Returns nil when a SET upstream
// cannot be resolved (load error / not-found) — the caller fails the gate
// closed (the safe direction for a pre-execution deploy gate). One resolver so
// the self-vs-upstream decision and its fail-closed semantics live in one
// place. NOTE: the cross-run reference is upstream_run_id, NOT parent_run_id
// (#216) — a deploy-gate safety pointer kept off the follow-up/lineage column.
//
// PROVENANCE VALIDATION (#1417 review): the FK guarantees upstream_run_id names
// a real run, but not an APPROPRIATE one. The deploy safety gate keys off this
// run's ci_green / review_merged, so the resolved upstream must be the kind of
// run the plan/docs describe — a feature_change run IN THE SAME REPO ON THE SAME
// FORGE (a GitHub and a GitLab project can share a path). Without
// these checks a release run in repo A could be pointed at an unrelated green/
// merged run in repo B (or a non-feature_change workflow whose ci_green means
// something else), satisfying a safety-critical gate against the wrong run's CI
// state. A mismatch is treated as UNRESOLVED (return nil) so the caller fails
// the gate closed — the safe direction for a pre-execution deploy gate.
func (s *Server) deployEvalRun(ctx context.Context, runRow *run.Run) *run.Run {
	if runRow.UpstreamRunID == nil {
		return runRow
	}
	up, err := s.cfg.RunRepo.GetRun(ctx, *runRow.UpstreamRunID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "deploy gate: resolve upstream run failed",
			slog.String("run_id", runRow.ID.String()),
			slog.String("upstream_run_id", runRow.UpstreamRunID.String()),
			slog.String("error", err.Error()),
		)
		return nil
	}
	if up.Repo != runRow.Repo {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "deploy gate: upstream run is in a different repo; treating as unresolved (fail-closed)",
			slog.String("run_id", runRow.ID.String()),
			slog.String("upstream_run_id", up.ID.String()),
			slog.String("repo", runRow.Repo),
			slog.String("upstream_repo", up.Repo),
		)
		return nil
	}
	// A GitLab deploy needs both project references: a run that is GitLab by
	// its runner kind alone names no project, so it proves nothing.
	if forgeID := runForge(runRow); runForge(up) != forgeID ||
		(forgeID == observationForgeGitLab && (up.InstallationRef == nil || runRow.InstallationRef == nil || *up.InstallationRef != *runRow.InstallationRef)) {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "deploy gate: upstream run is on a different forge or GitLab project; treating as unresolved (fail-closed)",
			slog.String("run_id", runRow.ID.String()),
			slog.String("upstream_run_id", up.ID.String()),
			slog.String("forge", forgeID),
			slog.String("upstream_forge", runForge(up)),
		)
		return nil
	}
	if up.WorkflowID != "feature_change" {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "deploy gate: upstream run is not a feature_change run; treating as unresolved (fail-closed)",
			slog.String("run_id", runRow.ID.String()),
			slog.String("upstream_run_id", up.ID.String()),
			slog.String("upstream_workflow_id", up.WorkflowID),
		)
		return nil
	}
	return up
}

// deployUpstreamVerdict is the typed outcome of a required_upstream
// pre-flight evaluation (#3465). Satisfied=false carries the Reason the 422
// message names and the machine-readable Details the caller merges under
// `required_upstream` — every branch sets `branch` so an operator (or a
// test) can discriminate WHY ci_green refused without parsing prose.
type deployUpstreamVerdict struct {
	Satisfied bool
	Reason    string
	Details   map[string]any
}

// deployCIGreenVerdict evaluates the required_upstream `ci_green` pre-flight
// signal (#1384): every required status check has reported green on the
// evaluated run's REVIEW stage (findCISignalStage — the stage ingestCheckRun
// writes GitHub check_run rows against, #3489), reusing aggregateCIGreen over
// that run's RequiredChecksSnapshot. The evaluated run is resolved by deployEvalRun
// (E23.11 / #1417) — the current run for an appended deploy, or the referenced
// upstream feature_change run for a standalone deploy-only release run.
//
// Every non-satisfied outcome is a NAMED branch (#3465) so the 422 says which
// one refused, in this evaluation order:
//
//  1. upstream_unresolvable — deployEvalRun returned nil (fail-closed).
//  2. snapshot_absent       — the evaluated run carries no
//     RequiredChecksSnapshot. Evaluated BEFORE any stage/check I/O because it
//     is a property of the run row alone and the one branch that is
//     PERMANENT: no retry can clear it until the run carries a snapshot. A
//     snapshot is captured by the GitHub webhook run-creation path (branch
//     protection + rulesets) and by the GitLab webhook run-creation path
//     (the project's only_allow_merge_if_pipeline_succeeds setting, E45.55 /
//     #3490 — nil only when the Projects API read failed or the reader is
//     unwired); POST /v0/runs, the CLI and MCP runs carry none.
//  3. stage_checks_unavailable — StageCheckRepo is unwired.
//  4. no_ci_signal_stage    — the evaluated run has no review stage, and the
//     review stage is where GitHub check_run rows AND GitLab gitlab/pipeline
//     rows are recorded (stagecheck FindRunStagesForCheckRun /
//     FindRunStagesForGitLabPipeline filter stage_type = 'review', #254 / #3490), so there
//     is no stage to read the checks from. #3489 moved the read here from the
//     implement stage, which never receives a row.
//  5. stage_check_read_failed — LatestForStage errored (logged at WARN; the
//     error text is NOT echoed into the response body).
//  6. contexts_failed       — aggregateCIGreen is false; failed_contexts
//     names the required contexts whose latest check is StateFail.
//  7. contexts_pending      — aggregateCIGreen is nil with a present
//     snapshot; pending_contexts names the required contexts that are
//     unreported or non-terminal.
//
// The verdict itself is unchanged from the prior bool form — every branch
// still refuses — only the REASON reported when several conditions hold at
// once is now deterministic and specific. The safe direction for a
// pre-execution deploy gate is preserved throughout.
func (s *Server) deployCIGreenVerdict(ctx context.Context, runRow *run.Run) deployUpstreamVerdict {
	refuse := func(branch, reason string, extra map[string]any) deployUpstreamVerdict {
		details := map[string]any{"branch": branch}
		for k, v := range extra {
			details[k] = v
		}
		return deployUpstreamVerdict{Reason: reason, Details: details}
	}

	evalRun := s.deployEvalRun(ctx, runRow)
	if evalRun == nil {
		return refuse("upstream_unresolvable",
			"required upstream ci_green cannot be evaluated: the referenced upstream run could not be resolved (not found, a different repository or forge, or not a feature_change run); an unevaluable upstream denies the deploy (fail-closed)",
			nil)
	}
	// Branch (2): the permanent one, evaluated before any stage/check I/O.
	// aggregateCIGreen would fold a nil snapshot to nil (unknown, #2497) and
	// report it as contexts_pending — but "pending" implies a later retry
	// can clear it, and for a snapshot-less run nothing ever will.
	if evalRun.RequiredChecksSnapshot == nil {
		return refuse("snapshot_absent",
			fmt.Sprintf("required upstream ci_green is not satisfied: no required-checks snapshot was captured for the evaluated run %s, so there is nothing for ci_green to evaluate against and it cannot clear — retrying this approval will not change the verdict until the run carries a snapshot. A snapshot is captured by the GitHub webhook run-creation path (branch protection + rulesets) and by the GitLab webhook run-creation path (the project's only_allow_merge_if_pipeline_succeeds setting, E45.55 / #3490; a GitLab run has none only when that Projects API read failed or the reader is unwired — see the fishhawkd log at run creation); runs created via POST /v0/runs, the CLI or MCP carry none", evalRun.ID),
			map[string]any{"snapshot_present": false, "evaluated_run_id": evalRun.ID.String()})
	}
	if s.cfg.StageCheckRepo == nil {
		return refuse("stage_checks_unavailable",
			"required upstream ci_green cannot be evaluated: the stage-check store is not wired on this backend, so no required status check can be read; an unevaluable upstream denies the deploy (fail-closed)",
			nil)
	}
	ciStage := s.findCISignalStage(ctx, evalRun.ID)
	if ciStage == nil {
		return refuse("no_ci_signal_stage",
			fmt.Sprintf("required upstream ci_green cannot be evaluated: the evaluated run %s has no review stage, and CI results (GitHub check_run rows and GitLab gitlab/pipeline rows) are recorded against the run's review stage (stagecheck FindRunStagesForCheckRun / FindRunStagesForGitLabPipeline, #254 / #3490); an unevaluable upstream denies the deploy (fail-closed)", evalRun.ID),
			map[string]any{"evaluated_run_id": evalRun.ID.String()})
	}
	checks, err := s.cfg.StageCheckRepo.LatestForStage(ctx, ciStage.ID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "deploy gate: list stage checks failed",
			slog.String("run_id", evalRun.ID.String()),
			slog.String("error", err.Error()),
		)
		return refuse("stage_check_read_failed",
			"required upstream ci_green cannot be evaluated: reading the evaluated run's review-stage checks failed (see the server log); an unevaluable upstream denies the deploy (fail-closed)",
			map[string]any{"evaluated_run_id": evalRun.ID.String()})
	}
	// The verdict is aggregateCIGreen's, unchanged (the single chokepoint,
	// #2497); requiredCheckBuckets only NAMES the contexts behind it.
	g := aggregateCIGreen(evalRun.RequiredChecksSnapshot, checks)
	if g != nil && *g {
		return deployUpstreamVerdict{Satisfied: true}
	}
	pending, failed := requiredCheckBuckets(evalRun.RequiredChecksSnapshot, checks)
	if g != nil && !*g {
		return refuse("contexts_failed",
			fmt.Sprintf("required upstream ci_green is not satisfied: required status check(s) %s reported failure on the evaluated run's review stage", strings.Join(failed, ", ")),
			map[string]any{"snapshot_present": true, "evaluated_run_id": evalRun.ID.String(), "failed_contexts": failed})
	}
	return refuse("contexts_pending",
		fmt.Sprintf("required upstream ci_green is not satisfied: required status check(s) %s have not reported green on the evaluated run's review stage yet (unreported or still running)", strings.Join(pending, ", ")),
		map[string]any{"snapshot_present": true, "evaluated_run_id": evalRun.ID.String(), "pending_contexts": pending})
}

// requiredCheckBuckets names the required contexts behind a non-green
// aggregateCIGreen verdict (#3465): `pending` is every snapshot context whose
// latest check is unreported or non-terminal, `failed` every one whose latest
// check derives to StateFail. It walks snap.Contexts with the SAME rules as
// aggregateCIGreen (skip auditCompleteCheckName; last check per name wins;
// DeriveState decides) — deliberately a second walk rather than a refactor of
// the chokepoint, whose file is outside this change's scope; the agreement
// is pinned by TestRequiredCheckBuckets_AgreesWithAggregate. A nil snapshot
// yields two nil slices (the caller has already refused on snapshot_absent).
func requiredCheckBuckets(snap *run.RequiredChecksSnapshot, checks []*stagecheck.Check) (pending, failed []string) {
	if snap == nil {
		return nil, nil
	}
	latestByName := make(map[string]*stagecheck.Check, len(checks))
	for _, c := range checks {
		latestByName[c.Name] = c
	}
	for _, name := range snap.Contexts {
		if name == auditCompleteCheckName {
			continue
		}
		c, ok := latestByName[name]
		if !ok {
			pending = append(pending, name)
			continue
		}
		switch stagecheck.DeriveState(c.Status, c.Conclusion) {
		case stagecheck.StatePass:
			// keep walking
		case stagecheck.StateFail:
			failed = append(failed, name)
		default:
			pending = append(pending, name)
		}
	}
	return pending, failed
}

// deployReviewMerged evaluates the required_upstream `review_merged`
// pre-flight signal (#1384): the evaluated run carries a pull_request_url AND
// a succeeded review stage — a proxy for "the change merged", since merged
// state is not tracked on the run row today (the precise signal tightens when
// the deploy executor lands, E23.5/6/10). The evaluated run is resolved by
// deployEvalRun (E23.11 / #1417) — the current run for an appended deploy, or
// the referenced upstream feature_change run for a standalone deploy-only
// release run. Returns false when the upstream is unresolvable, the evaluated
// run has no pull_request_url, no succeeded review stage, or the stage-list
// read errors — the safe direction.
func (s *Server) deployReviewMerged(ctx context.Context, runRow *run.Run) bool {
	evalRun := s.deployEvalRun(ctx, runRow)
	if evalRun == nil {
		return false
	}
	if evalRun.PullRequestURL == nil || *evalRun.PullRequestURL == "" {
		return false
	}
	stages, err := s.cfg.RunRepo.ListStagesForRun(ctx, evalRun.ID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "deploy gate: list stages failed",
			slog.String("run_id", evalRun.ID.String()),
			slog.String("error", err.Error()),
		)
		return false
	}
	for _, st := range stages {
		if st.Type == run.StageTypeReview && st.State == run.StageStateSucceeded {
			return true
		}
	}
	return false
}
