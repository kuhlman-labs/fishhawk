package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concern"
	"github.com/kuhlman-labs/fishhawk/backend/internal/delegation"
	"github.com/kuhlman-labs/fishhawk/backend/internal/drive"
	"github.com/kuhlman-labs/fishhawk/backend/internal/fixupobligation"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	"github.com/kuhlman-labs/fishhawk/backend/internal/prompt"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// CategoryStageFixupTriggered is the audit-log category for the entry
// the fix-up handler writes when an implement stage is re-opened to
// route advisory implement-review concerns back to the agent (E22.X /
// #762). The payload carries the operator-selected concern indices and
// the resolved concern objects so the prompt renderer can deliver them
// as binding instructions, plus the bounded-pass receipt fields. This
// entry IS the durable record of the fix-up bound: the handler counts
// prior entries of this category for the stage to enforce the
// configured max-passes ceiling — there is no dedicated column.
const CategoryStageFixupTriggered = "stage_fixup_triggered"

// CategoryStageFixupRecovered is the audit-log category for the entry
// maybeRecoverFixupFailure writes when a FAILED fix-up re-dispatch is
// recovered back to the run's pre-fix-up review gate (E22.X / #788).
// A fix-up re-opens an implement stage from a HEALTHY gate (the PR is
// open and mergeable); if the re-dispatched implement run fails, the
// stage would land terminal `failed` and destroy the intact original
// work. This entry records the restoration — the implement stage's
// restored prior state, the re-parked review stage id (when any), and
// the source failure category/reason the re-dispatch failed with. It is
// a system-actor, internal audit kind — NOT an issue-comment surface.
const CategoryStageFixupRecovered = "stage_fixup_recovered"

// CategoryFixupNoChanges is the audit-log category succeedFixupNoChangesStage
// (pullrequest.go) writes when a fix-up re-dispatch reports NO commit (#856).
// It is the #967 delivered-nothing refund signal fixupRefundedPasses reads.
const CategoryFixupNoChanges = "fixup_no_changes"

// CategoryFixupPushed is the audit-log category the fix-up push report writes
// when a fix-up re-dispatch DID land a commit on the PR branch (pullrequest.go).
// It is the PUSH VETO signal fixupRefundedPasses reads: a trigger window holding
// one of these delivered something, so it is never refunded (#3085).
const CategoryFixupPushed = "fixup_pushed"

// defaultMaxFixupPasses bounds the number of fix-up passes a single
// implement stage may consume. Default 1 — a fix-up is a bounded,
// operator-gated single pass, never an unbounded auto-loop. Making
// this spec-configurable is deferred (it needs a workflow-spec field;
// out of scope for the trigger surface).
const defaultMaxFixupPasses = 1

// defaultFixupCeiling is the absolute hard cap on total fix-up passes a
// single implement stage may consume, INCLUDING any operator-forced
// override pass (#860). The normal budget is defaultMaxFixupPasses (1);
// once spent, an operator may grant ONE additional pass via
// force_additional_pass, but never past this ceiling. At the ceiling the
// handler refuses with the distinct fixup_ceiling_reached error (a hard
// stop: merge-with-follow-up or a fresh run), not fixup_budget_exhausted.
const defaultFixupCeiling = 3

// maxCeilingRefundCredits is the RUNAWAY-COST GUARD (#3335). A fix-up pass that
// delivered NOTHING is refunded against the HARD CEILING as well as the normal
// budget (run.FixupOptions.CeilingRefundedPasses), so two harness loop-detector
// kills that pushed nothing no longer exhaust a run's whole remediation budget.
// This bounds that credit: the absolute ceiling stays defaultFixupCeiling +
// maxCeilingRefundCredits = 6 triggered passes, so a pathologically crashing
// agent can never loop unbounded.
//
// RATIFIED POLICY NUMBER (operator condition 4): keep this a single named
// constant here AND on the MCP mirror side (mcpserver.maxCeilingRefundCredits)
// — each carrying this KEEP-IN-SYNC warning — so the number stays cheap to
// change later. If the two drift, the review_action_hint would announce ceiling
// headroom the backend refuses (or vice versa), the #968 hint-vs-backend
// disagreement class.
const maxCeilingRefundCredits = 3

// operatorConcernCategory / operatorConcernSeverity classify the concern the
// handler builds from a free-text operator_concern (#1311). The category is
// "operator" (it is operator-authored, not reviewer-emitted) and the severity
// is high so it renders as a binding instruction — the approval-gate steer is
// MANDATORY, not advisory. Since #2623 the instruction is ALSO minted as a
// DURABLE concern row (mintOperatorConcern) carrying this same category/severity
// and tracked to closure exactly like an id-routed concern — so an agent that
// silently skips it leaves an OPEN concern the operator sees at the gate. The
// mint is best-effort (a nil store or insert failure degrades to the pre-#2623
// untracked delivery); the audit payload remains authoritative.
const (
	operatorConcernCategory                            = "operator"
	operatorConcernSeverity planreview.ConcernSeverity = planreview.SeverityHigh
)

// maxOperatorConcernBytes caps the free-text operator_concern (#1311) so an
// over-length operator instruction fails LOUD (400) here. It used to equal the
// renderer's single shared 4000-byte block cap, which let a maximum-size
// operator_concern fill the block and silently push every routed concern off
// it (#4284 / #4354). The renderer budget is now prompt.MaxFixupConcernBytes
// (12000) and an operator concern is never trimmed, so this cap only has to
// stay AT MOST that budget: a lone operator concern then always fits, and one
// sharing the block with reviewer concerns is either admitted (their bodies
// trimmed, never dropped) or refused before the transition with 422
// fixup_concerns_overflow. TestFixupStage_OperatorConcernCapWithinRendererBudget
// pins the relationship.
const maxOperatorConcernBytes = 4000

// reparkedAcceptanceFailureReasonMax bounds the parked acceptance stage's
// failure_reason as copied onto stage_fixup_triggered
// (reparked_acceptance_failure_reason, #5249). The text can derive from
// runner or agent output, so the audit copy is byte-bounded (UTF-8-safe
// truncate) rather than unbounded. It is NOT structure-neutralized: the
// delivered-nothing recovery writes it back as the stage's failure_reason,
// which must read as the text the stage carried before the re-park (the
// stage_infra_parked row of that episode records the same text). A reason
// past the bound is restored as its truncated prefix.
const reparkedAcceptanceFailureReasonMax = 4000

// fixupConcernsOverflowRemedy is the remedy every fixup_concerns_overflow
// refusal names (#4284 C3).
const fixupConcernsOverflowRemedy = "shorten operator_concern, split the concerns across more than one fix-up pass, or route fewer concern_ids"

// maxOverflowDetailConcernIDs bounds the concern_ids echoed on a
// fixup_concerns_overflow refusal's details (#4284 C3); concern_count still
// reports the full routed count.
const maxOverflowDetailConcernIDs = 50

// fixupConcernsOverflowError is fixupStageAs' refusal when a pass's routed
// concerns cannot be listed within the fix-up prompt's per-block budget even
// at their minimum render — every summary line plus operator concerns in full
// (#4284). It is returned BEFORE run.FixupStage, so the refusal leaves the
// stage state, the pass budget, the audit log (no stage_fixup_triggered, no
// minted operator concern) and every routed concern row untouched. The HTTP
// handler maps it to 422 fixup_concerns_overflow; the auto-drive route_fixup
// arm maps it to a decision_required outcome.
type fixupConcernsOverflowError struct {
	RequiredBytes int
	MaxBytes      int
	OverflowBytes int
	ConcernCount  int
	// ConcernIDs are the caller-routed concern ids (the operator concern is
	// not minted on a refusal, so it has none).
	ConcernIDs []string
}

func (e *fixupConcernsOverflowError) Error() string {
	return fmt.Sprintf("the %d routed fix-up concern(s) need %d bytes of the fix-up prompt's %d-byte concern block even with every note cut to its summary line and operator concerns in full (%d bytes over); the pass was NOT routed and no budget was spent: %s",
		e.ConcernCount, e.RequiredBytes, e.MaxBytes, e.OverflowBytes, fixupConcernsOverflowRemedy)
}

// details is the 422 fixup_concerns_overflow details map, keyed like the
// sibling binding-channel refusals (bytes / max_bytes / overflow_bytes).
func (e *fixupConcernsOverflowError) details() map[string]any {
	ids := e.ConcernIDs
	if len(ids) > maxOverflowDetailConcernIDs {
		ids = ids[:maxOverflowDetailConcernIDs]
	}
	if ids == nil {
		ids = []string{}
	}
	return map[string]any{
		"bytes":          e.RequiredBytes,
		"max_bytes":      e.MaxBytes,
		"overflow_bytes": e.OverflowBytes,
		"concern_count":  e.ConcernCount,
		"concern_ids":    ids,
		"remedy":         fixupConcernsOverflowRemedy,
	}
}

// fixupRouteFit is the route-time measurement of a pass's concern set (#4284),
// rendered by the SAME prompt code the agent is later served
// (prompt.FixupConcernsFit over fixupPromptConcerns). Every concern carries
// prompt.FixupConcernIDPlaceholder: the operator concern's id is minted only
// after the transition, and a rendered block never shrinks as an id grows, so
// a set that fits here fits at serve time with its real (or absent) ids.
//
//   - enforced measures the TRUSTED block only (non-acceptance concerns); it is
//     the refusal input. Acceptance-derived concerns are exempt (#4284 C9): an
//     acceptance triage pass must not newly page, and the no-drop renderer
//     lists every acceptance failure even past the budget.
//   - full measures both blocks; its TruncatedIndexes (into selected) feed the
//     concern_bodies_truncated / truncated_concern_ids record on an admitted
//     pass. Because the placeholder is the longest id the serve-time render
//     can carry, the trimmed set it reports is a conservative superset.
func fixupRouteFit(selected []planreview.Concern) (enforced, full prompt.FixupConcernFit) {
	all := fixupPromptConcerns(selected, nil)
	trusted := make([]prompt.FixupConcern, 0, len(all))
	for i := range all {
		all[i].ID = prompt.FixupConcernIDPlaceholder
		if !all[i].AcceptanceDerived {
			trusted = append(trusted, all[i])
		}
	}
	return prompt.FixupConcernsFit(trusted), prompt.FixupConcernsFit(all)
}

// fixupTruncatedConcernIDs names the routed concern ids whose note body the
// route-time fit trimmed (#4284 C4). When the routed ids pair with the
// concerns by position (the rule fixupPromptConcerns applies at serve time)
// the trimmed indexes map exactly. Otherwise the ids cannot be attributed by
// position, so when any trimmed concern is a non-acceptance, non-operator one
// — the only kind a caller-routed id can name — every caller-routed id is
// listed: a superset, never an omission. The minted operator id is excluded
// there because an operator concern is never trimmed.
func fixupTruncatedConcernIDs(fit prompt.FixupConcernFit, selected []planreview.Concern, routedIDs, callerIDs []uuid.UUID) []string {
	if !fit.BodiesTruncated {
		return nil
	}
	out := []string{}
	if len(routedIDs) == len(selected) {
		for _, i := range fit.TruncatedIndexes {
			out = append(out, routedIDs[i].String())
		}
		return out
	}
	for _, i := range fit.TruncatedIndexes {
		c := selected[i]
		if c.Provenance == planreview.ConcernProvenanceAcceptance || c.Category == operatorConcernCategory {
			continue
		}
		for _, id := range callerIDs {
			out = append(out, id.String())
		}
		break
	}
	return out
}

// fixupRequest is the JSON body of POST /v0/stages/{stage_id}/fixup.
// ConcernIDs is the PRIMARY addressing scheme (#964): the stable
// concern UUIDs (surfaced by GET /v0/runs/{run_id}'s concerns block) to
// route back to the agent. Concerns (positional indices into the
// stage's flattened resolved concern set) is DEPRECATED — with multiple
// heterogeneous review entries per stage the flattened index is
// ambiguous (the run-73456dc8 mis-route) — and remains only as a
// fallback when ConcernIDs is absent; supplying both is rejected.
// Reason is an optional operator AUDIT NOTE: recorded on the
// stage_fixup_triggered entry and as the routed concerns' state_reason, never
// rendered into the fix-up prompt, and neither a reporting-obligation source
// nor an instruction target (#5561). Anything the agent must act on goes in
// OperatorConcern.
// AllowCreate declares net-new files this fix-up pass will create
// (#823); the paths are folded into the effective scope.files for THAT
// dispatch only so the runner's #818 created-out-of-scope gate stages
// them rather than failing category-B. Any created file NOT declared
// here still trips the gate.
type fixupRequest struct {
	ConcernIDs  []string `json:"concern_ids"`
	Concerns    []int    `json:"concerns"`
	Reason      string   `json:"reason"`
	AllowCreate []string `json:"allow_create"`
	// OperatorConcern is a free-text operator instruction routed back to the
	// agent with NO pre-existing review concern (#1311 Option 1). It is the
	// sanctioned escape hatch for a required-check failure with no Fishhawk
	// review concern — a CodeQL/SAST alert on a clean approve-with-zero-concerns
	// diff — or any operator steer that is not an implement-review concern.
	// When supplied it is converted server-side into a synthetic
	// [high/operator] planreview.Concern folded into the routed `selected` set,
	// so it rides the unchanged budget/applicability/audit/prompt-render path
	// and reaches the implement agent as a binding instruction (#558 framing)
	// on the run branch — keeping lineage sole-writer (no foreign hand-commit
	// that would trip ADR-035). At least one of concern_ids, concerns, or
	// operator_concern is required; operator_concern alone is admitted on a
	// zero-concern gate-open stage (it does NOT require a recorded
	// approve_with_concerns verdict). Since #2623 it is ALSO minted as a durable
	// concern (mintOperatorConcern) and tracked to closure exactly like an
	// id-routed one: it is marked addressed_pending, threaded into the re-review's
	// delta-verification section, and surfaces as an OPEN concern at the gate if
	// the agent does not address it. The mint is best-effort — a nil store or an
	// insert failure degrades to the pre-#2623 untracked delivery. Since #4284
	// the fix-up prompt lists it FIRST and in full, never trimmed; a pass whose
	// concerns cannot all be listed within the concern block is refused (422
	// fixup_concerns_overflow) before anything is minted or spent.
	OperatorConcern string `json:"operator_concern"`
	// OperatorEvidence declares that the OPERATOR executed a reproduction of
	// the concern(s) this pass routes back (E48.103 / #2551). Its meaning is
	// AUTHORITY, not prose delivery: reproduction text the agent must see goes
	// in `operator_concern` (`reason` never reaches it, #5561); this field
	// records that the
	// operator — who can execute the code, which a reviewer reading a diff
	// cannot — stands behind the finding. Every concern routed by a pass
	// carrying it is therefore exempt from reviewer-confirmation auto-resolve:
	// a later `confirmed` delta-verification verdict is VETOED
	// (operator_evidence_routed) and the concern stays open until the operator
	// waives, defers, or a fix-up genuinely resolves it. It is NOT a selection
	// input — supplying it alone does not satisfy the at-least-one-of rule
	// above. Empty (the default) leaves every path byte-identical.
	OperatorEvidence string `json:"operator_evidence"`
	// ForceAdditionalPass is the bounded operator override (#860): when
	// true it grants ONE fix-up pass beyond the normal budget
	// (defaultMaxFixupPasses), hard-capped at defaultFixupCeiling total
	// passes per stage. The forced pass is audited (a `forced` flag plus
	// the operator reason). Default false preserves the prior behaviour.
	ForceAdditionalPass bool `json:"force_additional_pass"`
	// Delegated opts the fix-up into the ADR-040 delegated-action path
	// (#1026): checkDelegation re-evaluates the operator_agent
	// may_route_fixup condition server-side at action time — 403
	// delegation_not_configured / delegation_condition_unmet on refusal,
	// `delegated: "<rule>"` on the stage_fixup_triggered payload when
	// met. Absent → behavior byte-identical to today. A delegated request
	// whose concern_ids name a server_check concern of the run is refused
	// first, 422 fixup_server_check_requires_human (#5477): those rows are
	// human-only (ADR-084 rule 5, ADR-143), so only a non-delegated route
	// may name them.
	Delegated bool `json:"delegated"`
	// ImplementModel is the optional operator/driver model override for
	// THIS fix-up pass (#1164, the #1013 operator rung applied to the
	// fix-up path). Empty == today's behavior: the fix-up inherits the
	// run's already-resolved implement model (byte-identical default).
	// A non-empty value is validated against the deployment's per-adapter
	// allow-list exactly as the plan gate validates it (422
	// fixup_invalid_model on reject). The effective model — override or
	// inherited — is pinned on the stage_fixup_triggered audit entry at
	// trigger time and read back when the runner fetches the fix-up prompt.
	ImplementModel string `json:"implement_model"`
	// InstructionTargets declares, per routed instruction, the surface the
	// router asks the pass to change (E83.37 / #4022): a key is a routed
	// concern id (from concern_ids) or `operator_concern`; a value is `code`,
	// `pr_body`, or `docs`. An instruction with no key is `code`. A `reason`
	// key is refused: reason is not an instruction (#5561).
	// The value alone decides whether the instruction is unsatisfiable on a
	// fix-up pass (`pr_body` — the pass cannot write the PR body, #2782); the
	// instruction's prose is never classified for that. Index-routed
	// (deprecated positional) concerns cannot be targeted. Validated before
	// any state change (400 validation_failed); recorded on the
	// stage_fixup_triggered entry as concern_targets / operator_concern_target
	// (each omitted when every target is code).
	InstructionTargets map[string]string `json:"instruction_targets"`
}

// Instruction-target keys naming the two free-text fields (E83.37 / #4022).
// operator_concern is a routed instruction; reason is recognised only so it can
// be refused with a remedy (#5561). Every other key must be a routed concern id.
const (
	instructionTargetKeyOperatorConcern = "operator_concern"
	instructionTargetKeyReason          = "reason"
)

// fixupInstructionTargets is the router-declared target of every routed
// instruction on one fix-up pass (E83.37 / #4022). It is BOTH the routing-time
// carrier (fixupActionParams.Targets) and the persisted shape: its json tags
// are the stage_fixup_triggered payload keys, so the prompt-serve and
// review-time re-derivation decode the same struct the trigger wrote. Concerns
// is aligned positionally with the payload's `concerns` array. The zero value
// (and every absent key) means fixupobligation.TargetCode, so a payload written
// before #4022, or by a caller that declares nothing (campaign auto-driver,
// acceptance triage), re-derives as all-code.
type fixupInstructionTargets struct {
	Concerns        []fixupobligation.Target `json:"concern_targets,omitempty"`
	OperatorConcern fixupobligation.Target   `json:"operator_concern_target,omitempty"`
}

// concern returns the declared target of the i-th routed concern ("" — code —
// when out of range).
func (t fixupInstructionTargets) concern(i int) fixupobligation.Target {
	if i < 0 || i >= len(t.Concerns) {
		return ""
	}
	return t.Concerns[i]
}

// persisted collapses every code target to absent, so a pass that declares
// nothing but code writes a payload byte-identical to the pre-#4022 shape.
// Concerns is kept whole (with explicit "code" entries) when ANY concern
// carries a non-code target, so the positional alignment survives.
func (t fixupInstructionTargets) persisted() fixupInstructionTargets {
	isCode := func(x fixupobligation.Target) bool { return x == "" || x == fixupobligation.TargetCode }
	out := fixupInstructionTargets{}
	for _, c := range t.Concerns {
		if !isCode(c) {
			out.Concerns = make([]fixupobligation.Target, len(t.Concerns))
			for i, c := range t.Concerns {
				if isCode(c) {
					c = fixupobligation.TargetCode
				}
				out.Concerns[i] = c
			}
			break
		}
	}
	if !isCode(t.OperatorConcern) {
		out.OperatorConcern = t.OperatorConcern
	}
	return out
}

// parsedInstructionTargets is the validated instruction_targets request field.
type parsedInstructionTargets struct {
	byConcernID     map[uuid.UUID]fixupobligation.Target
	operatorConcern fixupobligation.Target
}

// validateInstructionTargets validates the instruction_targets request field
// (E83.37 / #4022) BEFORE any state change. Every VALUE is checked first (one
// of code / pr_body / docs), then every KEY must name an instruction this
// request actually routes: `operator_concern` needs a non-empty
// operator_concern, and any other key must be one of the request's concern_ids
// — so an index-routed concern, or a typo, is refused rather than silently
// defaulting to code. A `reason` key is ALWAYS refused, with the
// operator_concern remedy: reason never reaches the fix-up agent, so it cannot
// carry a target (#5561). Keys are visited in sorted
// order so the refusal is deterministic. Returns the (message, got) of the
// first problem for a 400 validation_failed envelope, or "" on success.
func validateInstructionTargets(raw map[string]string, concernIDs []uuid.UUID, operatorConcern string) (parsedInstructionTargets, string, string) {
	out := parsedInstructionTargets{byConcernID: map[uuid.UUID]fixupobligation.Target{}}
	if len(raw) == 0 {
		return out, "", ""
	}
	keys := make([]string, 0, len(raw))
	for k := range raw {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	parsed := make(map[string]fixupobligation.Target, len(raw))
	for _, k := range keys {
		t, ok := fixupobligation.ParseTarget(raw[k])
		if !ok {
			return out, fmt.Sprintf("instruction_targets[%q] is %q; the target must be one of code, pr_body, docs", k, raw[k]), raw[k]
		}
		parsed[k] = t
	}
	routed := make(map[uuid.UUID]struct{}, len(concernIDs))
	for _, cid := range concernIDs {
		routed[cid] = struct{}{}
	}
	for _, k := range keys {
		switch k {
		case instructionTargetKeyOperatorConcern:
			if operatorConcern == "" {
				return out, "instruction_targets names operator_concern, but this request routes no operator_concern", k
			}
			out.operatorConcern = parsed[k]
		case instructionTargetKeyReason:
			return out, "instruction_targets key \"reason\" is not accepted: reason is an audit note (recorded on the stage_fixup_triggered entry and as the routed concerns' state_reason) and never reaches the fix-up agent; put the instruction in operator_concern and target the operator_concern key", k
		default:
			cid, err := uuid.Parse(k)
			if err != nil {
				return out, fmt.Sprintf("instruction_targets key %q is not a routed concern id or operator_concern", k), k
			}
			if _, ok := routed[cid]; !ok {
				return out, fmt.Sprintf("instruction_targets key %s is not one of this request's concern_ids (an index-routed concern cannot be targeted)", k), k
			}
			if _, dup := out.byConcernID[cid]; dup {
				return out, fmt.Sprintf("instruction_targets names concern %s more than once", cid), k
			}
			out.byConcernID[cid] = parsed[k]
		}
	}
	return out, "", ""
}

// validateAllowCreate normalizes and validates the fix-up allow-create
// paths (#823). Each entry is trimmed; empty/whitespace-only, absolute,
// and ".."-containing entries are rejected so the allow-list stays
// repo-relative and contained (it cannot widen scope outside the tree).
// Returns the trimmed paths on success, or a (field, message) describing
// the first bad entry for a 400 validation_failed envelope.
func validateAllowCreate(paths []string) ([]string, string, string) {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			return nil, "allow_create", "allow_create entries must be non-empty repo-relative paths"
		}
		if strings.HasPrefix(trimmed, "/") {
			return nil, "allow_create", fmt.Sprintf("allow_create entry %q must be repo-relative, not absolute", trimmed)
		}
		if strings.Contains(trimmed, "..") {
			return nil, "allow_create", fmt.Sprintf("allow_create entry %q must not contain '..'", trimmed)
		}
		out = append(out, trimmed)
	}
	return out, "", ""
}

// handleFixupStage implements POST /v0/stages/{stage_id}/fixup.
//
// The implement-review fix-up (E22.X / #762, #780) routes one or more
// advisory implement-review concerns (ADR-027 approve_with_concerns)
// back to the implement agent for a bounded, operator-gated fix-up
// pass, instead of the operator hand-editing the PR branch. It re-opens
// the implement stage to pending and hands off to the orchestrator,
// which re-dispatches it. Two flows are admitted by run.FixupStage:
//
//   - commit-yourself: the implement stage is its own gate
//     (awaiting_approval → pending);
//   - push_and_open_pr (#780): the implement stage SUCCEEDED (PR opened)
//     and the human gate is a SEPARATE review stage at awaiting_approval.
//     The implement stage re-opens succeeded → pending AND the review
//     stage is re-parked awaiting_approval → pending so the re-dispatched
//     implement flows back into a fresh review. The re-parked review
//     stage id is recorded on the audit entry (reparked_review_stage_id).
//
// The selected concerns are delivered to the agent as binding
// instructions by the prompt renderer (reading them back from the audit
// entry this handler writes).
//
// Distinct from POST /v0/stages/{stage_id}/retry: retry re-opens a
// FAILED stage and regenerates a fresh diff; fix-up re-opens a HEALTHY
// gate, commits onto the SAME PR branch, and is bounded
// (defaultMaxFixupPasses) by counting prior stage_fixup_triggered
// audit entries.
func (s *Server) handleFixupStage(w http.ResponseWriter, r *http.Request) {
	id := IdentityFrom(r.Context())
	if id.IsAnonymous() {
		s.writeError(w, r, http.StatusUnauthorized, "authentication_required",
			"an authenticated token is required", nil)
		return
	}
	if id.TokenID != "" && !hasScope(id, "write:stages") && !hasScope(id, "write:fixups") {
		s.writeError(w, r, http.StatusForbidden, "insufficient_scope",
			"token is missing required scope: write:stages or write:fixups",
			map[string]any{"required_scope": "write:stages or write:fixups"})
		return
	}

	if s.cfg.RunRepo == nil || s.cfg.AuditRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "fixup_unconfigured",
			"fixup endpoint requires run + audit repositories", nil)
		return
	}

	stageID, err := uuid.Parse(r.PathValue("stage_id"))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"stage_id must be a valid UUID",
			map[string]any{"field": "stage_id", "got": r.PathValue("stage_id")})
		return
	}

	var reqBody fixupRequest
	if r.Body != nil {
		if decErr := json.NewDecoder(r.Body).Decode(&reqBody); decErr != nil && !errors.Is(decErr, io.EOF) {
			s.writeError(w, r, http.StatusBadRequest, "validation_failed",
				"request body must be valid JSON {concerns, reason}",
				map[string]any{"error": decErr.Error()})
			return
		}
	}
	if len(reqBody.ConcernIDs) > 0 && len(reqBody.Concerns) > 0 {
		// Mixed addressing is rejected outright: the two schemes can
		// disagree about which concern they name, and silently preferring
		// one would reintroduce the ambiguity stable IDs exist to remove.
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"supply concern_ids (stable concern UUIDs) OR the deprecated positional concerns indices, not both",
			map[string]any{"field": "concern_ids"})
		return
	}
	// Validate the optional free-text operator concern (#1311) when the field
	// was provided, BEFORE the at-least-one guard so a whitespace-only value
	// surfaces field=operator_concern rather than the generic at-least-one
	// message. Both modes fail LOUD (400) — a binding instruction must never be
	// silently dropped (whitespace) or truncated (over-length).
	operatorConcern := strings.TrimSpace(reqBody.OperatorConcern)
	if reqBody.OperatorConcern != "" {
		if operatorConcern == "" {
			s.writeError(w, r, http.StatusBadRequest, "validation_failed",
				"operator_concern must not be whitespace-only",
				map[string]any{"field": "operator_concern"})
			return
		}
		if len(operatorConcern) > maxOperatorConcernBytes {
			s.writeError(w, r, http.StatusBadRequest, "validation_failed",
				fmt.Sprintf("operator_concern is %d bytes; the maximum is %d (it must not be silently truncated as a binding instruction)", len(operatorConcern), maxOperatorConcernBytes),
				map[string]any{"field": "operator_concern"})
			return
		}
	}
	// Validate the optional operator-evidence declaration (E48.103 / #2551) the
	// same way and for the same reason: it changes whether a reviewer
	// confirmation can retire the routed concerns, so a whitespace-only or
	// over-length value fails LOUD rather than being silently dropped or
	// truncated. It is NOT a selection input, so it is validated BEFORE — and
	// deliberately not counted by — the at-least-one guard below.
	operatorEvidence := strings.TrimSpace(reqBody.OperatorEvidence)
	if reqBody.OperatorEvidence != "" {
		if operatorEvidence == "" {
			s.writeError(w, r, http.StatusBadRequest, "validation_failed",
				"operator_evidence must not be whitespace-only",
				map[string]any{"field": "operator_evidence"})
			return
		}
		if len(operatorEvidence) > maxOperatorConcernBytes {
			s.writeError(w, r, http.StatusBadRequest, "validation_failed",
				fmt.Sprintf("operator_evidence is %d bytes; the maximum is %d (it must not be silently truncated as a binding authority declaration)", len(operatorEvidence), maxOperatorConcernBytes),
				map[string]any{"field": "operator_evidence"})
			return
		}
	}
	if len(reqBody.ConcernIDs) == 0 && len(reqBody.Concerns) == 0 && operatorConcern == "" {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"select at least one of: concern_ids (stable concern UUIDs from the run's concerns block), the deprecated positional concerns indices, or a free-text operator_concern (#1311)",
			map[string]any{"field": "concern_ids"})
		return
	}
	concernIDs := make([]uuid.UUID, 0, len(reqBody.ConcernIDs))
	for _, raw := range reqBody.ConcernIDs {
		cid, perr := uuid.Parse(raw)
		if perr != nil {
			s.writeError(w, r, http.StatusBadRequest, "validation_failed",
				fmt.Sprintf("concern_ids entry %q is not a valid UUID", raw),
				map[string]any{"field": "concern_ids", "got": raw})
			return
		}
		concernIDs = append(concernIDs, cid)
	}

	// Validate the optional router-declared instruction targets (E83.37 /
	// #4022) before any state change — and before the stage lookup — so a bad
	// target never reaches a transition and is refused the same way whether or
	// not the stage exists.
	instructionTargets, targetMsg, targetGot := validateInstructionTargets(reqBody.InstructionTargets, concernIDs, operatorConcern)
	if targetMsg != "" {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			targetMsg, map[string]any{"field": "instruction_targets", "got": targetGot})
		return
	}

	// Validate the optional allow-create paths (#823) before any state
	// change: trim, reject empty/absolute/".."-containing entries.
	allowCreate, badField, badMsg := validateAllowCreate(reqBody.AllowCreate)
	if badField != "" {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			badMsg, map[string]any{"field": badField})
		return
	}

	// Pre-fetch the stage to get the RunID for the subject-binding guard
	// and the audit lookups below.
	stage, err := s.cfg.RunRepo.GetStage(r.Context(), stageID)
	if err != nil {
		if errors.Is(err, run.ErrNotFound) {
			s.writeError(w, r, http.StatusNotFound, "stage_not_found",
				"no stage with that id", nil)
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"get stage failed", map[string]any{"error": err.Error()})
		return
	}

	// Subject-binding guard: an MCP run-bound token may only fix up
	// stages within its own run. Subject format is "mcp:run:<uuid>"
	// (set by bearerAuth middleware). Mirrors the retry handler.
	if strings.HasPrefix(id.Subject, "mcp:run:") {
		runIDStr := strings.TrimPrefix(id.Subject, "mcp:run:")
		subjectRunID, parseErr := uuid.Parse(runIDStr)
		if parseErr != nil {
			s.writeError(w, r, http.StatusUnauthorized, "authentication_required",
				"mcp token subject is malformed", nil)
			return
		}
		if subjectRunID != stage.RunID {
			s.writeError(w, r, http.StatusForbidden, "cross_run_fixup",
				"mcp token may only fix up stages within its own run",
				map[string]any{
					"token_run_id": subjectRunID.String(),
					"stage_run_id": stage.RunID.String(),
				})
			return
		}
	}

	// Delegated-action enforcement (ADR-040 / #1026): a delegated:true
	// fix-up must hold the may_route_fixup condition against CURRENT run
	// state, re-evaluated server-side before any state change.
	var delegatedRule string
	if reqBody.Delegated {
		// A delegated route never names a human-only server-check concern
		// (ADR-084 rule 5, ADR-143 / #5477). Refused before checkDelegation,
		// resolveConcernsByID and any state change.
		if len(concernIDs) > 0 && s.cfg.ConcernRepo != nil && s.refuseDelegatedServerCheckFixup(w, r, stage.RunID, concernIDs) {
			return
		}
		rule, ok := s.checkDelegation(w, r, stage.RunID, delegation.ActionRouteFixup)
		if !ok {
			return
		}
		delegatedRule = rule
	}

	// Resolve the selected concerns. The primary path addresses them by
	// stable ID against the durable concern store (#964); the deprecated
	// fallback resolves positional indices against the flattened
	// implement_reviewed audit-entry concern set.
	var selected []planreview.Concern
	var targets fixupInstructionTargets
	switch {
	case len(concernIDs) > 0:
		if s.cfg.ConcernRepo == nil {
			s.writeError(w, r, http.StatusServiceUnavailable, "fixup_unconfigured",
				"concern_ids addressing requires a configured concern repository; use the deprecated positional concerns field or configure the store",
				nil)
			return
		}
		rows, rowIDs, rerr := s.resolveConcernsByID(r.Context(), stage.RunID, stageID, concernIDs)
		if rerr != nil {
			var bad *concernSelectionError
			if errors.As(rerr, &bad) {
				s.writeError(w, r, http.StatusBadRequest, "validation_failed",
					bad.Error(), map[string]any{"field": "concern_ids"})
				return
			}
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"resolve concern_ids failed", map[string]any{"error": rerr.Error()})
			return
		}
		selected = rows
		// Align the declared targets with the resolved rows (E83.37 / #4022):
		// concern_targets is positional over the payload's `concerns`, so it is
		// keyed by the row each concern resolved from, not by request order.
		if len(instructionTargets.byConcernID) > 0 {
			targets.Concerns = make([]fixupobligation.Target, len(rowIDs))
			for i, cid := range rowIDs {
				targets.Concerns[i] = instructionTargets.byConcernID[cid]
			}
		}
	case len(reqBody.Concerns) > 0:
		// DEPRECATED positional-index path. Flattened across every
		// reviewer entry, so with multiple heterogeneous reviews per
		// stage the index is ambiguous — prefer concern_ids. This path —
		// and ONLY this path — enforces the fixup_not_applicable 422 when no
		// approve_with_concerns verdict is recorded.
		concerns, err := s.resolveImplementConcerns(r.Context(), stage.RunID, stageID)
		if err != nil {
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"resolve implement-review concerns failed", map[string]any{"error": err.Error()})
			return
		}
		if len(concerns) == 0 {
			s.writeError(w, r, http.StatusUnprocessableEntity, "fixup_not_applicable",
				"stage has no recorded approve_with_concerns implement-review concerns to route back to the agent",
				nil)
			return
		}

		// Validate the selected indices against the resolved set and collect
		// the selected concern objects (deduped, in selection order).
		selected, err = selectConcerns(concerns, reqBody.Concerns)
		if err != nil {
			s.writeError(w, r, http.StatusBadRequest, "validation_failed",
				err.Error(),
				map[string]any{"field": "concerns", "available": len(concerns)})
			return
		}
	default:
		// operator_concern is the SOLE selection (concern_ids and concerns
		// both empty — the #1311 CodeQL case: a zero-concern gate-open stage
		// with no recorded implement-review concern). Skip BOTH resolvers —
		// there is nothing to resolve — and deliberately DO NOT enforce the
		// deprecated positional path's fixup_not_applicable precondition: an
		// operator-authored concern needs no recorded approve_with_concerns
		// verdict. The synthetic concern appended below is the entire routed
		// set; run.FixupStage admits the gate-open implement stage on stage
		// type/state alone.
	}

	// Fold the synthetic operator concern (#1311) onto the routed set when a
	// free-text operator_concern was supplied. It rides the same `selected`
	// slice the existing budget/applicability/audit/prompt-render machinery
	// already carries, so it reaches the implement agent as a binding
	// instruction with no further special-casing. Carrying no SuggestedPatch,
	// it correctly makes fixupApplyEligible(selected) false (free text is not a
	// deterministic git-apply).
	if operatorConcern != "" {
		selected = append(selected, planreview.Concern{
			Severity: operatorConcernSeverity,
			Category: operatorConcernCategory,
			Note:     operatorConcern,
		})
		// Keep concern_targets aligned with `selected` when it is populated:
		// the synthetic concern carries the operator_concern target
		// (buildFixupObligationSources skips it in favour of the explicit
		// operator_concern source, so the entry is alignment only).
		if targets.Concerns != nil {
			targets.Concerns = append(targets.Concerns, instructionTargets.operatorConcern)
		}
	}
	targets.OperatorConcern = instructionTargets.operatorConcern

	// Count prior fix-up passes for this stage to enforce the bound.
	priorPasses, err := s.countFixupPasses(r.Context(), stage.RunID, stageID)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"count prior fix-up passes failed", map[string]any{"error": err.Error()})
		return
	}

	// Delivered-nothing refund (#967 + #1957 + #3085 + #4391): a fix-up pass
	// that landed NOTHING on the PR branch is refunded against the NORMAL budget
	// — it consumed a stage_fixup_triggered entry but changed nothing. The
	// decision is ONE unioned per-window evaluation in fixupRefundedPasses, NOT a
	// sum of independent counters: each stage_fixup_triggered entry opens a
	// window and the chokepoint asks a single question per window — does it hold
	// at least one delivered-nothing signal (fixup_no_changes; a
	// dispatch_reaper_failed with failure_category C; a stage_fixup_recovered
	// with source_failure_category C or A; a confirmed stage_fixup_superseded)
	// and NO fixup_pushed entry? A window refunds AT MOST ONCE however many
	// signals of however many kinds land in it, and the PUSH VETO applies
	// uniformly across all five shapes — a pass
	// that pushed delivered something and consumes budget regardless of how it
	// later died (the deliberate category-C correction, see the chokepoint's doc
	// comment). Category B (policy) still consumes a pass.
	//
	// Implemented by widening MaxPasses by the refund count, equivalent to
	// subtracting the refunds from the budget comparison
	// (raw >= max+refunded ⟺ raw-refunded >= max). Since #3335 the HARD CEILING
	// is ALSO credited for delivered-nothing refunds, but BOUNDED by
	// maxCeilingRefundCredits (min() below), so the ABSOLUTE cap stays
	// defaultFixupCeiling + maxCeilingRefundCredits = 6 triggered passes — a
	// pathologically no-op'ing agent is still hard-stopped, and a pass that
	// PUSHED is vetoed from crediting either budget or ceiling.
	refundedPasses, crashedWithoutPush, err := s.fixupRefundedPasses(r.Context(), stage.RunID, stageID)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"count refunded fix-up passes failed", map[string]any{"error": err.Error()})
		return
	}
	if refundedPasses > priorPasses {
		// Defensive clamp: a refund can never exceed the passes actually
		// triggered (would widen the budget past the configured max). It is now
		// a genuine LAST line rather than the thing hiding a double count — the
		// per-window evaluation bounds refunds at len(triggerSeqs) upstream.
		refundedPasses = priorPasses
	}
	if crashedWithoutPush > refundedPasses {
		crashedWithoutPush = refundedPasses
	}

	// Fix-up model resolution + gate (#1164). Resolve the model this pass
	// will run under — the operator's implement_model override when supplied,
	// else the run's already-resolved implement model (byte-identical default)
	// — and validate it against the run adapter's allow-list BEFORE the
	// transition, so a disallowed override is refused (422 fixup_invalid_model)
	// with NO state change and NO audit entry. The resolved model is pinned on
	// the stage_fixup_triggered entry below so the prompt-fetch read-back rides
	// the live #1013 implement_model wire channel. Fail-OPEN on a run read
	// failure, mirroring checkPlanModelAllowed: pin the operator override (if
	// any) so the audit still records intent, but skip allow-list validation
	// (no adapter without the run) and let the transition below own the
	// applicability verdict.
	// pinModel carries the resolved fix-up model to writeFixupAudit when — and
	// ONLY when — a model was actually resolved. A nil pinModel means "do NOT
	// pin": writeFixupAudit omits the fixup_model key so the prompt-fetch
	// read-back (fixupResolvedModelFromAudit) returns ok=false and falls
	// through to live resolution. The sole nil case is a run-read failure with
	// no operator override: pinning the zero ResolvedModel would write a
	// present-but-empty fixup_model, which the PRESENCE-based read-back honors
	// as a deliberate empty-ladder pin — forcing the fix-up to spawn with an
	// EMPTY model instead of the run's already-resolved implement model. That
	// would violate the byte-identical default, so we leave it unpinned.
	var pinModel *ResolvedModel
	if runRow, runErr := s.cfg.RunRepo.GetRun(r.Context(), stage.RunID); runErr == nil {
		rm := s.resolveFixupImplementModel(r.Context(), runRow, reqBody.ImplementModel)
		// Model validity gate (#1339): BEFORE the allow-list (validity →
		// policy), reject a resolved fix-up model that is definitively not a
		// real, currently-served model for the run adapter. Fail-OPEN
		// everywhere so the wired no-data oracle never hard-fails prod; a 422
		// here precedes the transition + audit write, mirroring
		// checkFixupModelAllowed.
		adapter := adapterForImplementAgent(specImplementExecutorAgent(runRow.WorkflowSpec, runRow.WorkflowID))
		if !s.checkModelValidityGate(w, r, stage, rm.Value, adapter) {
			return
		}
		if !s.checkFixupModelAllowed(w, r, stage, runRow, rm) {
			return
		}
		pinModel = &rm
	} else {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn, "fixup model gate: get run failed; proceeding fail-open",
			slog.String("stage_id", stage.ID.String()),
			slog.String("error", runErr.Error()))
		// Fail-open pins the operator override (if any) so the audit records
		// intent; allow-list validation is intentionally skipped (no adapter
		// without the run). With NO override there is nothing to pin — leave
		// pinModel nil so the read-back re-resolves the run's implement model
		// rather than pinning an empty one over it.
		if ov := strings.TrimSpace(reqBody.ImplementModel); ov != "" {
			pinModel = &ResolvedModel{Value: ov, Source: ModelSourceOperator}
		}
	}

	// Gate-action core (E25.6 / ADR-047): the transition + audit + concern
	// marking + orchestrator handoff + drive stamp + status notify is
	// factored into fixupStageAs, an identity-parameterised service method
	// the in-process campaign auto-driver also calls. The HTTP handler owns
	// the request validation, the model/budget gates above, and the sentinel
	// error → HTTP mapping below; run.FixupStage's errors are returned
	// verbatim and mapped here exactly as before.
	// Credit the HARD CEILING for delivered-nothing refunds (#3335), bounded
	// by maxCeilingRefundCredits so the absolute cap survives. refundedPasses
	// is already clamped to priorPasses above; min() with the runaway-cost
	// guard keeps the absolute ceiling at defaultFixupCeiling +
	// maxCeilingRefundCredits.
	ceilingCredits := refundedPasses
	if ceilingCredits > maxCeilingRefundCredits {
		ceilingCredits = maxCeilingRefundCredits
	}

	// Delegation shadow stamp (E82.1 / #3778): captured on the PRE-decision
	// state, recorded below only after the fix-up succeeded.
	shadow := s.captureDelegationShadow(r.Context(), stage.RunID, delegation.ActionRouteFixup, id.Subject, reqBody.Delegated)
	dec, prBodyObligations, err := s.fixupStageAs(r.Context(), id, fixupActionParams{
		firstFanInOperator: !reqBody.Delegated && !isAgentSubject(id.Subject),
		StageID:            stageID,
		Options: run.FixupOptions{
			PriorPassCount:        priorPasses,
			MaxPasses:             defaultMaxFixupPasses + refundedPasses,
			ForceAdditionalPass:   reqBody.ForceAdditionalPass,
			HardCeiling:           defaultFixupCeiling,
			CeilingRefundedPasses: ceilingCredits,
			// #5249: the operator route ALONE admits a fix-up over an
			// acceptance stage parked failed/category C with review pending
			// (the change itself broke the preview; only a fix-up cures it).
			// Route-keyed: every caller this handler admits (operator, a
			// run-bound token on its own run, a delegated may_route_fixup
			// caller) gets the arm, matching retry.go's category-C self-retry.
			AdmitInfraParkedAcceptance: true,
		},
		Selected:         selected,
		ConcernIDs:       concernIDs,
		Indices:          reqBody.Concerns,
		Reason:           reqBody.Reason,
		AllowCreate:      allowCreate,
		PriorPasses:      priorPasses,
		RefundedPasses:   refundedPasses,
		DelegatedRule:    delegatedRule,
		PinModel:         pinModel,
		OperatorConcern:  operatorConcern,
		OperatorEvidence: operatorEvidence,
		Targets:          targets,
	})
	if err != nil {
		switch {
		case errors.Is(err, run.ErrNotFound):
			s.writeError(w, r, http.StatusNotFound, "stage_not_found",
				"no stage with that id", nil)
			return
		case errors.Is(err, run.ErrFixupCeilingReached):
			// Placed BEFORE the budget-exhausted arm so the distinct
			// hard-stop error is not masked (the override cannot push past
			// this — #860).
			//
			// #1097: the ceiling is a hard stop for AGENT-routed fix-up, but a
			// late CI/SAST finding can still be remedied in-loop without
			// breaking ADR-035 sole-writer lineage — commit the one-line fix on
			// the run branch, then fishhawk_vouch_commit it (the #1068/#1044
			// operator-vouched patch path). Surface that as a stable
			// remediation pointer alongside the existing ceiling/used keys so
			// the path is discoverable at the exact error where it is needed.
			// Operator/operator-agent token only: fishhawk_vouch_commit rejects
			// a run-bound mcp:run:<uuid> token (run_token_forbidden).
			s.writeError(w, r, http.StatusUnprocessableEntity, "fixup_ceiling_reached",
				err.Error(), map[string]any{
					"ceiling": defaultFixupCeiling,
					"used":    priorPasses,
					// #3335: the delivered-nothing refunds credited against the
					// ceiling, and the surviving slots (0 — the ceiling is the hard
					// stop). The message from run.FixupStage names the absolute bound
					// (ceiling + credit).
					"ceiling_refunded_passes": ceilingCredits,
					"remaining_ceiling_slots": 0,
					"absolute_ceiling":        defaultFixupCeiling + maxCeilingRefundCredits,
					"remediation":             "fix-up ceiling reached; for a late CI/SAST finding, commit the fix on the run branch then fishhawk_vouch_commit it (operator/operator-agent token, NOT the run's fhm_ token) so the operator commit clears the run's sole-writer lineage gate without breaking ADR-035 (#1068/#1044). Otherwise merge with a follow-up or start a fresh run.",
				})
			return
		case errors.Is(err, run.ErrFixupBudgetExhausted):
			// remaining_ceiling_slots (#3335): the ceiling headroom an operator
			// reaching for force_additional_pass has BEFORE spending it — the
			// ceiling arm above did not fire, so priorPasses-ceilingCredits <
			// defaultFixupCeiling and this is >= 1.
			budgetCeilingSlots := defaultFixupCeiling - (priorPasses - ceilingCredits)
			if budgetCeilingSlots < 0 {
				budgetCeilingSlots = 0
			}
			s.writeError(w, r, http.StatusUnprocessableEntity, "fixup_budget_exhausted",
				err.Error(), map[string]any{
					"max_passes":              defaultMaxFixupPasses,
					"used":                    priorPasses,
					"refunded_passes":         refundedPasses,
					"ceiling_refunded_passes": ceilingCredits,
					"remaining_ceiling_slots": budgetCeilingSlots,
					// crashed_without_push (#3085): of the refunding windows,
					// how many refunded on a DEATH (a category-A or category-C
					// crash that pushed nothing) rather than merely on a
					// no-change pass. It lets an operator reaching for
					// force_additional_pass see whether they are overriding a
					// real limit or a crash. A window that refunded only on
					// fixup_no_changes reports 0 here — that pass did not
					// crash, the agent ran and produced nothing.
					"crashed_without_push": crashedWithoutPush,
				})
			return
		case errors.Is(err, run.ErrFixupNotApplicable):
			s.writeError(w, r, http.StatusUnprocessableEntity, "fixup_not_applicable",
				err.Error(), nil)
			return
		}
		// #4284: the routed concerns cannot be listed within the fix-up
		// prompt's concern block even at their minimum render. Refused BEFORE
		// the transition, so nothing was committed; ordered before the 500.
		var overflow *fixupConcernsOverflowError
		if errors.As(err, &overflow) {
			s.writeError(w, r, http.StatusUnprocessableEntity, "fixup_concerns_overflow",
				err.Error(), overflow.details())
			return
		}
		// #4815: the stage_fixup_triggered append failed, so the fix-up was
		// REFUSED before any stage moved. Still a 500 internal_error (the cause
		// is an audit-store failure, logged as the internal cause), but the
		// message tells the operator nothing was re-opened or spent.
		if errors.Is(err, errFixupTriggerNotRecorded) {
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				fixupTriggerNotRecordedMessage, map[string]any{"error": err.Error()})
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"fixup failed", map[string]any{"error": err.Error()})
		return
	}

	s.recordDelegationShadow(r.Context(), shadow, &stageID, "route_fixup", CategoryStageFixupTriggered, concernIDs)
	s.writeJSON(w, r, http.StatusOK, toFixupResponse(dec.Stage, prBodyObligations))
}

// CategoryFixupPRBodyUnsatisfiable is the audit-log category for the advisory
// routing-time signal (#2782) fixupStageAs appends when a routed instruction's
// router TARGETED the PULL-REQUEST BODY (instruction_targets value pr_body,
// E83.37 / #4022 — never inferred from prose) — a surface a fix-up pass has NO
// mechanism to write (the slim fix-up prompt renders no PR-description block
// and the pass pushes commits only). It records, at ROUTING time, that the operator's
// instruction is structurally unsatisfiable so the operator learns it without
// waiting for the review. Internal advisory kind — NOT an issue-comment surface
// (nothing in issuecomment posts it) — written on EVERY routing path including
// the in-process campaign auto-driver and acceptance triage, although those
// two declare no targets and so never raise it. EVIDENCE ONLY: it
// never fails, re-opens, or re-budgets the pass; a nil AuditRepo or an append
// error is best-effort/fail-open.
const CategoryFixupPRBodyUnsatisfiable = "fixup_pr_body_unsatisfiable"

// fixupPRBodyObligation is one routed instruction whose router targeted the PR
// body — a surface a fix-up pass cannot write (#2782, E83.37 / #4022). It is BOTH the shape returned on
// the fix-up HTTP response (pr_body_obligations, omitempty) — so the MCP verb
// renders its operator warning FROM the server-minted set rather than
// re-deriving anything locally, which keeps the ids the operator sees at
// routing time identical to the ids the reviewer sees later — AND the shape
// recorded on the fixup_pr_body_unsatisfiable audit payload.
type fixupPRBodyObligation struct {
	ID          string `json:"id"`
	Source      string `json:"source"`
	TextExcerpt string `json:"text_excerpt"`
	// Untrusted marks an excerpt drawn from an acceptance-derived concern note
	// (attacker-influenceable validator text). omitempty keeps the common
	// operator-authored payload byte-identical. The MCP verb deliberately never
	// renders the excerpt into its warning, so this field is inert DATA on the
	// wire and cannot become an injection path — the reviewer-facing render
	// (writeGateEvidence) is the only site that prints an excerpt and it
	// quarantines an untrusted one.
	Untrusted bool `json:"untrusted,omitempty"`
}

// fixupPRBodyUnsatisfiablePayload is the advisory audit payload (#2782): the
// stage the pass re-opened, the count, and the PR-body obligations.
type fixupPRBodyUnsatisfiablePayload struct {
	StageID         string                  `json:"stage_id"`
	ObligationCount int                     `json:"obligation_count"`
	Obligations     []fixupPRBodyObligation `json:"obligations"`
}

// fixupResponse is the fix-up endpoint's 200 body: the re-opened Stage with an
// OPTIONAL pr_body_obligations field (#2782, operator condition 1). stageResponse
// is embedded so its fields promote to the top level exactly as before, and the
// obligations field is omitempty — so a fix-up that routed no PR-body
// instruction serves a byte-identical response to the pre-#2782 shape.
type fixupResponse struct {
	stageResponse
	PRBodyObligations []fixupPRBodyObligation `json:"pr_body_obligations,omitempty"`
}

// toFixupResponse builds the fix-up 200 body from the re-opened stage and the
// server-minted PR-body obligation set (nil for the overwhelmingly common
// non-PR-body pass).
func toFixupResponse(s *run.Stage, obligations []fixupPRBodyObligation) fixupResponse {
	return fixupResponse{stageResponse: toStageResponse(s), PRBodyObligations: obligations}
}

// fixupActionParams carries the resolved inputs for fixupStageAs. The HTTP
// handler computes them from the request (concern resolution, pass-budget
// accounting, model gate); the in-process campaign auto-driver (E25.6)
// supplies them directly.
type fixupActionParams struct {
	// Only the authorized, nondelegated HTTP route can request this proof.
	// An internal caller's system identity does not imply operator intent.
	firstFanInOperator bool

	StageID         uuid.UUID
	Options         run.FixupOptions
	Selected        []planreview.Concern
	ConcernIDs      []uuid.UUID
	Indices         []int
	Reason          string
	AllowCreate     []string
	PriorPasses     int
	RefundedPasses  int
	DelegatedRule   string
	PinModel        *ResolvedModel
	OperatorConcern string
	// OperatorEvidence is the operator's reproduction-executed declaration for
	// THIS pass (E48.103 / #2551), recorded on the stage_fixup_triggered
	// payload so the later re-review's veto pass can read it back. Empty for
	// every non-HTTP caller (acceptance triage, campaign auto-drive), keeping
	// their payloads byte-identical.
	OperatorEvidence string
	// Targets is the router-declared target of each routed instruction
	// (E83.37 / #4022), Concerns aligned with Selected. The zero value — every
	// non-HTTP caller (acceptance triage, campaign auto-drive, the merge-
	// candidate re-route) — means every instruction is a code instruction, so
	// those callers never raise the PR-body advisory on prose alone.
	Targets fixupInstructionTargets
}

// fixupStageAs performs the gate-action core of POST /v0/stages/{id}/fixup
// under the given identity: the route-time concern fit check (#4284), the
// append-then-reopen sequence (triggerThenReopenFixup, #4815: pre-flight,
// operator-concern mint, stage_fixup_triggered append, run.FixupStage), the
// durable-concern addressed_pending marking, the orchestrator handoff, the
// drive re-park stamp, and the status notify. It is
// identity-parameterised so the HTTP handler and the in-process campaign
// auto-driver (E25.6 / ADR-047) drive the identical path and stamp identical
// audit. run.FixupStage's sentinel errors (from the pre-flight or the re-open)
// are returned verbatim for the caller to map (HTTP status with budget/ceiling
// detail in the handler); an unrecorded trigger is a non-sentinel refusal
// (fixupTriggerNotRecorded). Every post-re-open step is best-effort exactly as
// in the prior inline handler.
func (s *Server) fixupStageAs(ctx context.Context, id Identity, p fixupActionParams) (*run.FixupDecision, []fixupPRBodyObligation, error) {
	// Enforce the fixup gate's write scope on the acting identity (write:stages
	// OR write:fixups, matching the handler's inline check). A no-op on the HTTP
	// path that already gated; the authz check for the in-process campaign
	// auto-driver, which reaches this method directly (#1445).
	if !identityHasGateScope(id, "write:stages", "write:fixups") {
		return nil, nil, &gateActionScopeError{scope: "write:stages or write:fixups"}
	}
	// Route-time concern fit (#4284), BEFORE the pre-flight: a pass whose
	// concerns cannot all be listed in the fix-up prompt is refused here, so it
	// spends no budget, writes no audit entry, mints no operator concern, and
	// marks no concern addressed_pending — a concern the agent would not see
	// can never be recorded as routed. An acceptance triage pass
	// (AcceptanceStageID set) is EXEMPT (#4284 C9): it must not newly page, and
	// the no-drop renderer lists every concern even past the budget.
	enforcedFit, fullFit := fixupRouteFit(p.Selected)
	if !enforcedFit.Fits && p.Options.AcceptanceStageID == nil {
		ids := make([]string, 0, len(p.ConcernIDs))
		for _, cid := range p.ConcernIDs {
			ids = append(ids, cid.String())
		}
		return nil, nil, &fixupConcernsOverflowError{
			RequiredBytes: enforcedFit.RequiredBytes,
			MaxBytes:      enforcedFit.MaxBytes,
			OverflowBytes: enforcedFit.OverflowBytes,
			ConcernCount:  enforcedFit.ConcernCount,
			ConcernIDs:    ids,
		}
	}
	// Append-then-reopen (#4815): the trigger is recorded BEFORE the implement
	// stage is re-opened, under the stage admission fence, for the reason the
	// conflict-resolution pass's ORDERING comment gives
	// (conflictresolution_trigger.go): a re-open cannot be walked back, so a
	// trigger that cannot be recorded must refuse the pass with every stage
	// untouched. triggerThenReopenFixup releases the fence before it returns,
	// so nothing below (in particular Advance) runs under it. Every step below
	// runs only after a successful re-open and stays best-effort.
	dec, routedIDs, err := s.triggerThenReopenFixup(ctx, id, p, fullFit)
	if err != nil {
		return nil, nil, err
	}

	// PR-body-unsatisfiable signal (#2782): a routed instruction whose router
	// TARGETED the PR body (E83.37 / #4022 — the declared target, never the
	// prose) cannot take effect — a fix-up pass has no mechanism to write the
	// PR title/body. Derive the FULL PR-body obligation set here, across both
	// routed channels (the SAME single derivation the routing-time warning
	// and the review-time join share via buildFixupObligationSources + Detect),
	// record the advisory audit entry on every routing path, and RETURN the set
	// so the HTTP handler can put it on the response for the MCP verb to warn
	// FROM. AFTER the trigger append and the re-open so the trigger entry stays
	// the durable record; best-effort and fail-open, and it never unwinds the
	// committed re-open or changes the HTTP status. Deliberately NOT gated on a zero-concern skip:
	// an operator_concern-only pass whose instruction targets the PR body is
	// unsatisfiable either way.
	prBodyObligations := s.recordFixupPRBodyUnsatisfiable(ctx, dec, p.Selected, p.OperatorConcern, p.Targets)

	// Mark the routed concerns addressed_pending in the durable store
	// (#964), recording the operator's fix-up reason as state_reason. AFTER the
	// trigger append and the re-open, so a refused pass marks nothing;
	// best-effort — a failure warn-logs and never unwinds the committed
	// re-open. The guard keys on the WIDENED routedIDs (relaxed from
	// p.ConcernIDs, #2623), so an operator-concern-only pass whose sole routed id
	// is the freshly minted one still transitions it raised -> addressed_pending.
	// The state_reason is deliberately p.Reason (the operator's fix-up `reason`),
	// identical to how an id-routed concern is stamped and empty when the operator
	// supplied no reason — decided rather than left to fall out of whatever is
	// non-nil (#2623 condition 3).
	// A routed SUPERSEDED id re-enters the OPEN set right here (E45.83 /
	// #3618), through concern's single superseded -> addressed_pending edge,
	// keeping its reviewer, origin round and severity; from that point the
	// existing delta-verification machinery tracks it to closure exactly like
	// any other routed concern, and the run-status block's
	// superseded_implement count drops by one as open_implement rises.
	if len(routedIDs) > 0 && s.cfg.ConcernRepo != nil {
		if merr := s.cfg.ConcernRepo.MarkAddressedPending(ctx, routedIDs, p.Reason); merr != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"fixup: mark concerns addressed_pending failed",
				slog.String("run_id", dec.Stage.RunID.String()),
				slog.String("stage_id", dec.Stage.ID.String()),
				slog.String("error", merr.Error()))
		}
	}

	// Release the ADR-092 merge-candidate line (#4352): the re-opened run's
	// head is about to move, so its entry (live or held) stops blocking the
	// base and the run re-enters at the TAIL on its next pass (ADR-093 Q2).
	s.releaseMergeCandidateQueueOnReopen(context.WithoutCancel(ctx), dec.Stage.RunID, mergeCandidateQueueReasonReopenedForFixup, true)

	// The fix-up re-open lands the stage in pending; hand off to the
	// orchestrator to walk pending → dispatched and fire
	// workflow_dispatch. Orchestrator failures are logged but don't fail
	// the request: the audit row recorded the intent and the stage is in
	// pending, so an operator can re-fire Advance manually.
	if dec.Stage.State == run.StageStatePending && s.cfg.Orchestrator != nil {
		if _, err := s.cfg.Orchestrator.Advance(ctx, dec.Stage.RunID); err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelError,
				"orchestrator advance failed for fixup",
				slog.String("run_id", dec.Stage.RunID.String()),
				slog.String("stage_id", dec.Stage.ID.String()),
				slog.String("error", err.Error()))
		}
		if updated, err := s.cfg.RunRepo.GetStage(ctx, dec.Stage.ID); err == nil {
			dec.Stage = updated
		}
	}

	// Drive (#1023): the push_and_open_pr re-park (review gate
	// awaiting_approval → pending, #780) is the fixup_rereview_repark
	// transition point on a drive-enabled run — stamp it so the
	// re-review round the re-park triggers is attributable to a named
	// rule. Keyed to the re-parked REVIEW stage (the stage whose state
	// changed), not the implement stage being re-opened.
	if dec.ReparkedReview != nil {
		s.recordDriveFixupRepark(ctx, dec)
	}

	// Sticky status comment (E20.4 / #330): a fix-up flips the stage back
	// to pending / dispatched; the status comment should reflect that.
	s.notifyStatusUpdate(ctx, dec.Stage.RunID, "stage_fixup")

	return dec, prBodyObligations, nil
}

// holdFixupAdmission uses the ordinary implement lock except when a
// first-round repair could be needed. The initial read selects locks only.
// Reuse D5's bounded implement → acceptance fences through compensation.
func (s *Server) holdFixupAdmission(ctx context.Context, p *fixupActionParams) (context.Context, func(), error) {
	stage, err := s.cfg.RunRepo.GetStage(ctx, p.StageID)
	if err != nil {
		return ctx, nil, err
	}
	if stage.State == run.StageStateSucceeded {
		stages, err := s.cfg.RunRepo.ListStagesForRun(ctx, stage.RunID)
		if err != nil {
			return ctx, nil, err
		}
		if impl, acc := run.FirstFanInStages(stages); impl != nil && impl.ID == stage.ID {
			prep, refusal := s.prepareMergeCandidateVerify(ctx, stage.RunID, stage.ID, acc)
			if refusal != nil {
				return ctx, nil, fmt.Errorf("%w: cannot fence first fan-in repair, retry after checking implement and acceptance", run.ErrFixupNotApplicable)
			}
			first, err := orchestrator.FirstConsolidatedReviewPending(prep.ctx, s.cfg.RunRepo, s.cfg.AuditRepo, prep.run, prep.stages)
			if err == nil && first {
				err = s.authorizeFirstFanInRepair(prep, p)
			}
			if err != nil {
				prep.release()
				return ctx, nil, err
			}
			return prep.ctx, prep.release, nil
		}
	}
	held, unlock := s.holdStageAdmission(ctx, p.StageID)
	return held, unlock, nil
}

// authorizeFirstFanInRepair checks the execution cause on the exact
// effective failure. Classification may independently say base_advance.
// No output from the verify run becomes an instruction.
func (s *Server) authorizeFirstFanInRepair(prep *mergeCandidatePreparation, p *fixupActionParams) error {
	if !p.firstFanInOperator {
		return fmt.Errorf("%w: a non-agent operator credential is required for a nondelegated first fan-in repair", run.ErrFixupNotApplicable)
	}
	ctx, r := prep.ctx, prep.run
	decl, err := firstFanInSpec(r)
	if err != nil {
		return err
	}
	_, head, unavailable, err := s.firstFanInTip(ctx, r)
	if err != nil {
		return err
	}
	if unavailable != "" {
		return fmt.Errorf("%w: restore forge access to check the consolidated tip before repair", run.ErrFixupNotApplicable)
	}
	state, err := s.mergeCandidateVerifyStateForCommand(ctx, r, head, fanInCommand(decl))
	if err != nil {
		return err
	}
	row, verdict, err := s.newestRecordedVerdict(ctx, r.ID, head)
	if err != nil {
		return err
	}
	if state.State != mergeCandidateStateFailed || row == nil || row.Sequence <= 0 || row.StageID == nil || *row.StageID != p.StageID ||
		row.Sequence != state.VerdictSequence || verdict.Result != mergeCandidateResultFailed ||
		verdict.Cause != mergeCandidateCauseFanIn || verdict.DiffBaseSHA != "" {
		return fmt.Errorf("%w: first repair requires a failed fan_in verification on this implement stage at the live consolidated tip", run.ErrFixupNotApplicable)
	}
	live, err := s.liveMergeCandidateTrigger(ctx, r.ID, p.StageID)
	if err != nil {
		return err
	}
	if live != nil {
		return fmt.Errorf("%w: await the outstanding verification report before repair", run.ErrFixupNotApplicable)
	}
	// Refuse a stale budget snapshot so both the preview and audit use the
	// exact same counts, refund credits and force choice as the mutation.
	prior, err := s.countFixupPasses(ctx, r.ID, p.StageID)
	if err != nil {
		return err
	}
	refunded, _, err := s.fixupRefundedPasses(ctx, r.ID, p.StageID)
	if err != nil {
		return err
	}
	if prior != p.PriorPasses || min(prior, refunded) != p.RefundedPasses {
		return fmt.Errorf("%w: fix-up budget changed, refresh and retry", run.ErrFixupNotApplicable)
	}
	p.Options.AdmitFirstFanIn = true
	return nil
}

// triggerThenReopenFixup is fixupStageAs' append-then-reopen core (#4815). It
// holds the stage admission fence for its own scope only — the fence and its
// context marker end at this function's return, so the caller's Advance never
// runs under it — and performs, in order:
//
//  1. run.PreviewFixupStage: the read-only pre-flight. A refusal (sentinel or
//     read failure) is returned verbatim with nothing minted or appended, so a
//     deterministic refusal still spends no pass.
//  2. mintOperatorConcern, folding the minted id into the routed-id set.
//  3. The stage_fixup_triggered append, built from the preview's receipt
//     fields. A failed append retires the minted concern
//     (retireUnroutedOperatorConcern) and refuses with
//     fixupTriggerNotRecorded: no stage was re-opened and no pass was spent.
//  4. run.FixupStage. Its own admission re-decides the call, so a state change
//     that landed after the preview refuses here. Any error settles the
//     already-recorded trigger (settleUnopenedFixupTrigger) and is returned
//     verbatim, so every caller's errors.Is sentinel mapping still works.
//
// Lock order: no fixupStageAs caller holds a stage admission fence (the HTTP
// handler, AutoDrive's route_fixup arm, acceptance triage — whose outcome
// append releases its own narrow hold before triage — and the merge-candidate
// verdict route). Ordinary calls can wait for implement. First fan-in calls
// bound both waits and release acceptance before implement.
func (s *Server) triggerThenReopenFixup(ctx context.Context, id Identity, p fixupActionParams, fullFit prompt.FixupConcernFit) (*run.FixupDecision, []uuid.UUID, error) {
	ctx, unlock, err := s.holdFixupAdmission(ctx, &p)
	if err != nil {
		return nil, nil, err
	}
	defer unlock()

	preview, err := run.PreviewFixupStage(ctx, s.cfg.RunRepo, p.StageID, p.Options)
	if err != nil {
		return nil, nil, err
	}

	// Mint the free-text operator instruction into the durable concern store
	// (#2623) AFTER the pre-flight admitted the pass, so a budget/ceiling/
	// not-applicable refusal never mints a row (there is no delete verb to
	// unwind one). The minted id folds into the routed-id set below so it
	// inherits addressed_pending, delta-verification resolution, and the
	// gate-view fixups[] join for free. A later refusal (unrecorded trigger or
	// failed re-open) retires it to superseded.
	operatorConcernID, minted := s.mintOperatorConcern(ctx, preview.Stage.RunID, preview.Stage.ID, p.OperatorConcern)
	// Clone the routed-id set before appending: `routedIDs := p.ConcernIDs` would
	// ALIAS the caller's backing array and write the minted id through into it
	// whenever cap exceeds len — and fixupActionParams is shared with the
	// non-HTTP auto-drive and acceptance-triage callers. slices.Clone makes the
	// non-mutation guarantee true regardless of the caller slice's capacity.
	routedIDs := slices.Clone(p.ConcernIDs)
	if minted {
		routedIDs = append(routedIDs, operatorConcernID)
	}

	// The trigger is the durable record of the pass: the routed-id set (now
	// including any minted operator-concern id) rides `concern_ids`, and the
	// minted id is ALSO recorded on its own `operator_concern_id` key so the
	// gate-view fixups[] join attributes the pass to the operator concern.
	truncatedIDs := fixupTruncatedConcernIDs(fullFit, p.Selected, routedIDs, p.ConcernIDs)
	if aerr := s.writeFixupAudit(ctx, id, preview, p.Selected, routedIDs, p.Indices, p.Reason, p.AllowCreate, p.PriorPasses, p.RefundedPasses, p.DelegatedRule, p.PinModel, p.OperatorConcern, operatorConcernID, p.OperatorEvidence, fullFit.BodiesTruncated, truncatedIDs, p.Targets); aerr != nil {
		s.retireUnroutedOperatorConcern(context.WithoutCancel(ctx), operatorConcernID,
			"fix-up refused before any stage was re-opened: its stage_fixup_triggered audit entry could not be recorded, so this operator concern was never routed to a pass; re-invoke the fix-up to route the instruction")
		return nil, nil, fixupTriggerNotRecorded(aerr)
	}

	dec, ferr := run.FixupStage(ctx, s.cfg.RunRepo, p.StageID, p.Options)
	if ferr != nil {
		s.settleUnopenedFixupTrigger(ctx, preview, operatorConcernID, ferr)
		return nil, nil, ferr
	}
	return dec, routedIDs, nil
}

// errFixupTriggerNotRecorded marks fixupTriggerNotRecorded's refusal so the
// HTTP handler can name it on the 500 (#4815).
var errFixupTriggerNotRecorded = errors.New("fix-up trigger not recorded")

// fixupTriggerNotRecordedMessage is the refusal's operator-facing text, used
// both in the wrapped error and as the 500's message.
const fixupTriggerNotRecordedMessage = "fix-up REFUSED: the stage_fixup_triggered audit entry could not be recorded, so the implement stage was not re-opened and no fix-up pass was spent; re-invoke the fix-up once the audit store is healthy"

// fixupTriggerNotRecorded is the refusal when the stage_fixup_triggered append
// fails (#4815). It wraps the cause with %w and carries no run sentinel, so the
// HTTP handler maps it to a 500 naming the refusal and the in-process callers
// see a genuine (non-sentinel) error.
func fixupTriggerNotRecorded(cause error) error {
	return fmt.Errorf("%s: %w", fixupTriggerNotRecordedMessage, errors.Join(errFixupTriggerNotRecorded, cause))
}

// settleUnopenedFixupTrigger settles a stage_fixup_triggered entry whose
// re-open then failed (#4815): the trigger is on the chain but no pass will
// run. It retires any minted operator concern and appends a
// stage_fixup_recovered row with delivered_nothing:true and
// source_failure_category C, which the refund (fixupRefundedPasses), the MCP
// review-floor void and the gate-view outcome readers already honour, so the
// trigger refunds its budget slot and voids its review floor.
//
// The row records the implement stage's ACTUAL state: restored_state is read
// back from the repository, because a failed re-open moved nothing it can be
// trusted to name (and a concurrent writer may have moved the stage). Only
// when that read fails does it fall back to the preview's pre-trigger state,
// saying so in source_failure_reason and a WARN log. No transition is made
// here, so the row claims no restoration; on the push_and_open_pr flow a
// review stage FixupStage re-parked before the implement re-open failed stays
// pending and the row carries no restored_review_* keys (residual, #5043).
//
// It runs on a context detached from cancellation, so a request that ended
// mid-flight still settles. A failed settle append is the existing WARN log in
// writeFixupRecoveredAudit; the caller still returns the re-open error. A
// process death before the settle leaves an unsettled trigger (residual,
// #5042).
func (s *Server) settleUnopenedFixupTrigger(ctx context.Context, preview *run.FixupDecision, operatorConcernID uuid.UUID, ferr error) {
	settleCtx := context.WithoutCancel(ctx)
	cause := stripFixupSentinel(ferr)
	s.retireUnroutedOperatorConcern(settleCtx, operatorConcernID,
		"fix-up refused: its stage_fixup_triggered audit entry was recorded but the implement stage could not be re-opened ("+cause+"), so this operator concern was never routed to a pass; re-invoke the fix-up to route the instruction")

	reason := "fix-up re-open failed after its stage_fixup_triggered entry was recorded; no pass ran: " + cause
	var settled run.Stage
	if cur, gerr := s.cfg.RunRepo.GetStage(settleCtx, preview.Stage.ID); gerr == nil && cur != nil {
		settled = *cur
	} else {
		// A COPY of the preview row: a fake repository may alias the stored row,
		// and the settle must never mutate it.
		settled = *preview.Stage
		settled.State = preview.PriorState
		readErr := "no row returned"
		if gerr != nil {
			readErr = gerr.Error()
		}
		reason += "; the implement stage could not be re-read (" + readErr + "), so restored_state records its pre-trigger state, not an observed one"
		s.cfg.Logger.LogAttrs(settleCtx, slog.LevelWarn,
			"fixup: settle unopened trigger: implement stage re-read failed; recording the pre-trigger state",
			slog.String("run_id", preview.Stage.RunID.String()),
			slog.String("stage_id", preview.Stage.ID.String()),
			slog.String("error", readErr))
	}
	category := run.FailureC
	deliveredNothing := true
	s.writeFixupRecoveredAudit(settleCtx, preview.Stage.RunID, &run.FixupRecovery{
		Stage:                &settled,
		PriorFailureCategory: &category,
		PriorFailureReason:   &reason,
	}, fixupRoundClosure{DeliveredNothing: &deliveredNothing})
}

// retireUnroutedOperatorConcern moves an operator concern minted for a fix-up
// that was then refused raised -> superseded (#4815), so the refused pass
// leaves no OPEN row wedging the open-concern gate (there is no delete verb).
// The row stays in the concern ledger and its history and can still be routed
// by id. A no-op on uuid.Nil (nothing minted) or a nil ConcernRepo; a failure
// WARN-logs and the caller still refuses.
func (s *Server) retireUnroutedOperatorConcern(ctx context.Context, concernID uuid.UUID, reason string) {
	if concernID == uuid.Nil || s.cfg.ConcernRepo == nil {
		return
	}
	if _, rerr := s.cfg.ConcernRepo.ApplyResolution(ctx, concernID, concern.StateSuperseded, reason); rerr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"fixup: retire unrouted operator concern failed — the row stays raised",
			slog.String("concern_id", concernID.String()),
			slog.String("error", rerr.Error()))
	}
}

// buildFixupObligationSources assembles the ordered fixupobligation.Source
// slice for a fix-up pass's routed instructions, so the routing-time PR-body
// detection in recordFixupPRBodyUnsatisfiable and the prompt-serve/review
// re-derivation in resolveFixupReportObligations mint IDENTICAL ob-N ids for
// the same (concerns, operator_concern) pair (#2782). One SourceConcern per
// concern note carrying its acceptance-trust provenance, then the
// operator_concern — the fixed order Detect assigns ids by. The fix-up `reason`
// is NOT a source: it is an audit note the agent never sees, and a source's
// text is echoed into the fix-up prompt (#5561). The operator_concern text that already appears as a minted concern note
// is deduped inside Detect, exactly as on the prompt-serve path. Each source
// carries its router-declared target from targets (E83.37 / #4022; absent =
// code), which alone decides PRBody — so both sites agree on satisfiability
// because both read the targets the trigger recorded.
func buildFixupObligationSources(concerns []planreview.Concern, operatorConcern string, targets fixupInstructionTargets) []fixupobligation.Source {
	sources := make([]fixupobligation.Source, 0, len(concerns)+1)
	trimmedOperator := strings.TrimSpace(operatorConcern)
	for i, c := range concerns {
		// Skip the SYNTHETIC [high/operator] concern that handleFixupStage folds
		// into `selected` from the free-text operator_concern (#1311): it carries
		// the SAME note text as the operator_concern arg below, so if it were
		// emitted as a SourceConcern, Detect's text-dedupe would retain the
		// concern channel and mis-report the instruction as having ARRIVED via
		// "concern" — the #2782 fix-up defect: an operator_concern-only pass's
		// warning then names the wrong arrival channel. Excluding it here lets the
		// explicit SourceOperatorConcern below carry the instruction, so the
		// server-minted obligation preserves the TRUE operator_concern channel and
		// the routing-time warning names it. Identified by BOTH the operator
		// category AND the matching note, so a real review concern (never both) is
		// never dropped. The exclusion is applied at this single shared site, so
		// the routing-time warning and the review-time re-derivation stay
		// id-identical (they both call buildFixupObligationSources).
		if trimmedOperator != "" && c.Category == operatorConcernCategory && strings.TrimSpace(c.Note) == trimmedOperator {
			continue
		}
		// The RAW note, not the "[severity/category] note" render — the
		// operator_concern dedupe compares against the minted concern's note
		// text (#2623), so the channels must be comparable. Carry the concern's
		// trust provenance so an obligation detected inside an acceptance-
		// synthesized note stays marked untrusted at every render site.
		sources = append(sources, fixupobligation.Source{
			Kind:      fixupobligation.SourceConcern,
			Text:      c.Note,
			Target:    targets.concern(i),
			Untrusted: c.Provenance == planreview.ConcernProvenanceAcceptance,
		})
	}
	// operator_concern is operator-authored by construction, so it carries no
	// untrusted marking.
	sources = append(sources,
		fixupobligation.Source{Kind: fixupobligation.SourceOperatorConcern, Text: operatorConcern, Target: targets.OperatorConcern},
	)
	return sources
}

// recordFixupPRBodyUnsatisfiable derives the PR-body obligation set from the
// pass's routed instructions (#2782), appends the advisory
// fixup_pr_body_unsatisfiable audit entry when the set is non-empty, and
// returns the set for the HTTP response. Since E83.37 / #4022 an instruction
// joins the set only when its router declared the pr_body target; prose that
// merely mentions the PR body is an ordinary instruction. Returns nil when
// nothing targeted the PR body — the common case, keeping the pre-#2782
// response byte-identical.
//
// Best-effort and fail-open: a nil AuditRepo skips the append, an append error
// WARN-logs, and neither ever unwinds the already-committed fix-up transition
// or changes the HTTP status. The returned set is independent of the audit
// write, so a fail-open append still returns the obligations for the warning.
func (s *Server) recordFixupPRBodyUnsatisfiable(ctx context.Context, dec *run.FixupDecision, selected []planreview.Concern, operatorConcern string, targets fixupInstructionTargets) []fixupPRBodyObligation {
	obligations := fixupobligation.Detect(buildFixupObligationSources(selected, operatorConcern, targets))
	var prBody []fixupPRBodyObligation
	for _, ob := range obligations {
		if !ob.PRBody {
			continue
		}
		prBody = append(prBody, fixupPRBodyObligation{
			ID:          ob.ID,
			Source:      string(ob.Source),
			TextExcerpt: ob.Text,
			Untrusted:   ob.Untrusted,
		})
	}
	if len(prBody) == 0 {
		return nil
	}
	if s.cfg.AuditRepo != nil {
		payload, _ := json.Marshal(fixupPRBodyUnsatisfiablePayload{
			StageID:         dec.Stage.ID.String(),
			ObligationCount: len(prBody),
			Obligations:     prBody,
		})
		systemKind := audit.ActorKind("system")
		if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
			RunID:     dec.Stage.RunID,
			StageID:   &dec.Stage.ID,
			Timestamp: time.Now().UTC(),
			Category:  CategoryFixupPRBodyUnsatisfiable,
			ActorKind: &systemKind,
			Payload:   payload,
		}); err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"fixup: append fixup_pr_body_unsatisfiable audit entry failed",
				slog.String("run_id", dec.Stage.RunID.String()),
				slog.String("stage_id", dec.Stage.ID.String()),
				slog.String("error", err.Error()))
		}
	}
	return prBody
}

// mintOperatorConcern persists a free-text operator instruction as a durable
// concern row (#2623) so its non-compliance becomes detectable: the minted row
// inherits the open-concern surfaces, the addressed_pending transition, the
// re-review delta-verification resolution, and the gate-view fixups[] join that
// every id-routed concern already has — an agent that skips it leaves an OPEN
// concern the operator sees at the gate instead of silence.
//
// Returns (uuid.Nil, false) when there is nothing to mint (empty text) or no
// store is wired (nil ConcernRepo). Best-effort like persistReviewConcerns: an
// insert error (or an empty/nil result row) warn-logs and returns false, so the
// fix-up — which run.PreviewFixupStage has already admitted — degrades to
// exactly the pre-#2623 untracked delivery rather than failing. The mint runs
// AFTER that pre-flight and BEFORE the trigger append and the re-open (#4815);
// if either then fails, triggerThenReopenFixup retires the minted row to
// superseded. The concern store is a derived index over the authoritative audit
// payload.
func (s *Server) mintOperatorConcern(ctx context.Context, runID, stageID uuid.UUID, text string) (uuid.UUID, bool) {
	if text == "" || s.cfg.ConcernRepo == nil {
		return uuid.Nil, false
	}
	// OriginReviewSequence is a PREDICTION of the sequence the
	// stage_fixup_triggered append (written just after this mint) will take:
	// LastForRun + 1. The mint precedes that append so the minted id can ride the
	// trigger payload's concern_ids, which is what the gate view's fixups[] join
	// reads. This field drives ListByRun display ordering and gateViewRound's
	// strict `t.sequence < reviewSeq` round grouping ONLY — never routing, state,
	// or resolution matching — so the 0 fallback (nil AuditRepo or ANY read
	// failure, including audit.ErrNotFound on a run with no entries) and any
	// concurrent-append skew are cosmetic. +1 places the row immediately before
	// its own trigger and makes gateViewRound count exactly the PRIOR passes'
	// triggers (this pass's own trigger, at the same sequence, is excluded).
	var originSeq int64
	if s.cfg.AuditRepo != nil {
		if last, lerr := s.cfg.AuditRepo.LastForRun(ctx, runID); lerr == nil && last != nil {
			originSeq = last.Sequence + 1
		}
	}
	rows, err := s.cfg.ConcernRepo.InsertRaised(ctx, concern.InsertRaisedParams{
		RunID:                runID,
		StageID:              stageID,
		StageKind:            concern.StageKindImplement,
		ReviewerModel:        "", // an operator concern has no reviewer -> stored NULL
		OriginReviewSequence: originSeq,
		Concerns: []concern.RaisedConcern{{
			Severity: string(operatorConcernSeverity),
			Category: operatorConcernCategory,
			Note:     text,
		}},
	})
	if err != nil || len(rows) == 0 || rows[0] == nil {
		errStr := "insert returned no rows"
		if err != nil {
			errStr = err.Error()
		}
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"fixup: mint operator concern failed — degrading to pre-#2623 untracked delivery",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", errStr))
		return uuid.Nil, false
	}
	return rows[0].ID, true
}

// recordDriveFixupRepark stamps the drive engine's
// fixup_rereview_repark rule (#1023) after a fix-up re-parked the
// review gate. No-ops for non-drive runs, when no engine is wired, or
// on a run read failure — best-effort like every drive stamp: the
// re-park already happened, a missing entry degrades attribution only.
func (s *Server) recordDriveFixupRepark(ctx context.Context, dec *run.FixupDecision) {
	if s.drive == nil || s.cfg.RunRepo == nil || dec.ReparkedReview == nil {
		return
	}
	runRow, err := s.cfg.RunRepo.GetRun(ctx, dec.Stage.RunID)
	if err != nil || !runRow.Drive {
		return
	}
	s.drive.Record(ctx, dec.Stage.RunID, &dec.ReparkedReview.ID, drive.Advance{
		Rule:  drive.RuleFixupRereviewRepark,
		From:  "review:awaiting_approval",
		To:    "review:pending",
		Event: fmt.Sprintf("fix-up re-opened implement stage %s; review gate re-parked for a fresh round", dec.Stage.ID),
	})
}

// concernSelectionError marks a concern_ids selection problem the
// handler maps to 400 validation_failed (unknown ID, a concern from a
// different run/stage, a plan-stage concern, or a non-open state) as
// opposed to an infrastructure failure (500).
type concernSelectionError struct{ msg string }

func (e *concernSelectionError) Error() string { return e.msg }

// concernRoutable reports whether a concern in this state may be named in a
// fix-up's concern_ids (E45.83 / #3618). It is deliberately an EXPLICIT
// admitted-state check rather than the blanket !State.IsOpen() refusal it
// replaced: superseded is CLOSED (concern.State.IsOpen() is unchanged and
// still false for it, so no open-concern surface, merge-gate count or
// auto-resolve path moved) yet ROUTABLE, because a retry-discarded concern was
// never answered — only discarded. Every other closed state (addressed,
// waived, deferred, addressed_by_condition) is a settled disposition and stays
// refused.
func concernRoutable(st concern.State) bool {
	return st.IsOpen() || st == concern.StateSuperseded
}

// conventionsOverrideAttemptRefusal is the 400 validation_failed message for a
// fix-up that selects a conventions_override_attempt concern (E55.3 / #2244),
// on either addressing path. Such a concern reports an instruction inside a
// repository review-conventions file, which the review read at the run's
// pinned base commit — not a defect in this run's change. Routing it would
// hand the implement agent a "code obligation" it can only satisfy by editing
// the very file whose instruction was flagged, which this run must not do (the
// edit would not even change what this run's reviews read). It is therefore
// NEVER routable — whether or not any convention was rendered for the round —
// and the operator waives or defers it and fixes the conventions file in a
// separate change. ref names the selected concern ("concern_id <uuid>" or
// "concern index <n>").
func conventionsOverrideAttemptRefusal(ref string) string {
	return fmt.Sprintf(
		"%s is a %s concern: it reports an instruction in a repository review-conventions file read at the run's pinned base commit, which this run must not edit, so it is not a code obligation a fix-up can address; waive or defer it and fix the conventions file in a separate change",
		ref, planreview.ConventionsOverrideAttemptConcernCategory)
}

// errCodeFixupServerCheckRequiresHuman is the 422 a delegated fix-up gets when
// its concern_ids name a server_check concern of the run (#5477).
const errCodeFixupServerCheckRequiresHuman = "fixup_server_check_requires_human"

// refuseDelegatedServerCheckFixup is the delegated-route guard over
// human-only server-check concerns (#5477). A concern minted by a server
// check (provenance server_check: diff secrets, permission drift, an unpinned
// control) is human-only (ADR-084 rule 5, ADR-143), so a delegated:true
// fix-up must never hand it to the implement agent as an instruction. The
// guard keys on the request's delegated field, exactly as checkDelegation
// does, and on the row's provenance; it never reads the caller's subject. It
// covers concern_ids only: the deprecated positional path resolves
// implement_reviewed reviewer-verdict concerns, which never carry a
// server_check row, because the server checks mint theirs with InsertRaised.
//
// It returns true when it has written a response and the handler must stop:
//   - any requested row is a server_check concern of runID → 422
//     fixup_server_check_requires_human, naming only those requested ids;
//   - a read error other than concern.ErrNotFound → 500 internal_error (fail
//     closed: nothing transitions).
//
// It returns false and writes nothing when no requested row is a server_check
// concern of the run. An unknown id (ErrNotFound) and a row of another run
// therefore fall through to resolveConcernsByID, which answers its existing
// 400s, so no provenance is disclosed across runs. It appends no audit row,
// evaluates no delegation and makes no transition.
func (s *Server) refuseDelegatedServerCheckFixup(w http.ResponseWriter, r *http.Request, runID uuid.UUID, ids []uuid.UUID) bool {
	rows, err := s.cfg.ConcernRepo.GetByIDs(r.Context(), ids)
	if err != nil {
		if errors.Is(err, concern.ErrNotFound) {
			return false
		}
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"read concern_ids for the delegated server-check guard failed", map[string]any{"error": err.Error()})
		return true
	}
	offending := make([]string, 0, len(rows))
	seen := make(map[uuid.UUID]struct{}, len(rows))
	for _, c := range rows {
		if c.IsServerCheck() && c.RunID == runID { // a delegated route never names a server-check concern (#5477)
			if _, dup := seen[c.ID]; !dup {
				seen[c.ID] = struct{}{}
				offending = append(offending, c.ID.String())
			}
		}
	}
	if len(offending) == 0 {
		return false
	}
	s.writeError(w, r, http.StatusUnprocessableEntity, errCodeFixupServerCheckRequiresHuman,
		fmt.Sprintf("%d concern(s) %s were raised by a server check (provenance %s), not a model reviewer; a delegated fix-up cannot route them (ADR-084 rule 5, ADR-143). Drop them from concern_ids to route the reviewer concerns, or have a human waive or defer them from the Fishhawk Web UI attention queue, or route them in a non-delegated fix-up.",
			len(offending), strings.Join(offending, ", "), concern.ProvenanceServerCheck),
		map[string]any{
			"concern_ids": offending,
			"provenance":  concern.ProvenanceServerCheck,
			"delegated":   true,
			"remedy":      "human_decision",
		})
	return true
}

// resolveConcernsByID resolves stable concern UUIDs against the durable
// concern store, scoped to the implement stage being fixed up (#964).
// Every ID must name an implement-stage concern of THIS stage in a
// ROUTABLE state — a plan-stage concern ID (surfaced by the same run-status
// block) is rejected explicitly so it can never route into an implement
// fix-up. Returns the selected concerns in selection order as the
// planreview shape the audit payload and prompt renderer consume.
//
// Routable is the three OPEN states (raised / addressed_pending / reopened)
// PLUS superseded (E45.83 / #3618): a retry discards the prior attempt's open
// implement-review concerns by superseding them, and the operator must be able
// to route a discarded concern back against the new tree with its reviewer,
// round and severity intact — the provenance the free-text operator_concern
// fallback destroys. addressed / waived / deferred / addressed_by_condition
// stay refused: each is a settled disposition, not an unanswered defect. The
// stage-kind and run/stage-ownership refusals are ORDERED AHEAD of this check,
// so a plan-stage or cross-run superseded id is still refused for its own
// reason.
//
// A conventions_override_attempt concern (E55.3 / #2244) is refused in ANY
// state, after the routability check: it is not a code obligation
// (conventionsOverrideAttemptRefusal).
func (s *Server) resolveConcernsByID(ctx context.Context, runID, stageID uuid.UUID, ids []uuid.UUID) ([]planreview.Concern, []uuid.UUID, error) {
	seen := make(map[uuid.UUID]struct{}, len(ids))
	for _, id := range ids {
		if _, dup := seen[id]; dup {
			return nil, nil, &concernSelectionError{msg: fmt.Sprintf("concern_id %s selected more than once", id)}
		}
		seen[id] = struct{}{}
	}
	rows, err := s.cfg.ConcernRepo.GetByIDs(ctx, ids)
	if err != nil {
		if errors.Is(err, concern.ErrNotFound) {
			return nil, nil, &concernSelectionError{msg: fmt.Sprintf("unknown concern_id: %s", err.Error())}
		}
		return nil, nil, fmt.Errorf("get concerns by id: %w", err)
	}
	out := make([]planreview.Concern, 0, len(rows))
	// outIDs[i] is the id out[i] resolved from, so a caller can align
	// per-concern data (the E83.37 / #4022 instruction targets) with the
	// resolved order without relying on the repository's ordering contract.
	outIDs := make([]uuid.UUID, 0, len(rows))
	for _, c := range rows {
		if c.StageKind != concern.StageKindImplement {
			return nil, nil, &concernSelectionError{msg: fmt.Sprintf(
				"concern_id %s is a %s-stage concern; only implement-stage concerns can be routed into an implement fix-up", c.ID, c.StageKind)}
		}
		if c.RunID != runID || c.StageID != stageID {
			return nil, nil, &concernSelectionError{msg: fmt.Sprintf(
				"concern_id %s belongs to a different run/stage than the fix-up target", c.ID)}
		}
		if !concernRoutable(c.State) {
			return nil, nil, &concernSelectionError{msg: fmt.Sprintf(
				"concern_id %s is not routable (state %s); only raised/addressed_pending/reopened or superseded (a retry-discarded) concerns can be routed", c.ID, c.State)}
		}
		if planreview.IsConventionsOverrideAttempt(c.Category) {
			return nil, nil, &concernSelectionError{msg: conventionsOverrideAttemptRefusal(fmt.Sprintf("concern_id %s", c.ID))}
		}
		outIDs = append(outIDs, c.ID)
		out = append(out, planreview.Concern{
			Severity: planreview.ConcernSeverity(c.Severity),
			Category: c.Category,
			Note:     c.Note,
			// Carry the reviewer-emitted suggested_patch (#1165 slice 1) through
			// to the routed concern set so the trigger audit's `concerns` field
			// retains it. The prompt-serve path (resolveFixupApplyPatches) reads
			// it back and, when EVERY routed concern carries one, serves the
			// deterministic apply-list to the runner; without this copy the
			// store's patch would be dropped here and the apply path could never
			// engage for concern_ids-addressed fix-ups.
			SuggestedPatch: c.SuggestedPatch,
			// Carry the persona ingest attribution (E55.10 / #3755) so the
			// stage_fixup_triggered `concerns` payload — and the fix-up prompt
			// line rendered from it (resolveFixupConcerns) — name WHICH reviewer
			// raised the routed concern and whether its quote failed
			// verification. Both are omitempty on the planreview shape, so a
			// legacy (unattributed) row's routed concern is byte-identical.
			ReviewerRole:    c.ReviewerRole,
			QuoteUnverified: c.QuoteUnverified,
		})
	}
	return out, outIDs, nil
}

// resolveImplementConcerns gathers the stage's recorded implement-
// review concerns from implement_reviewed audit entries with an
// approve_with_concerns verdict, in append order, flattened across
// every reviewer. This is the ordered set the operator's selected
// indices address.
func (s *Server) resolveImplementConcerns(ctx context.Context, runID, stageID uuid.UUID) ([]planreview.Concern, error) {
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, "implement_reviewed")
	if err != nil {
		return nil, fmt.Errorf("list implement_reviewed audit entries: %w", err)
	}
	var concerns []planreview.Concern
	for _, e := range entries {
		if e.StageID == nil || *e.StageID != stageID {
			continue
		}
		var p planreview.ImplementReviewedPayload
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			// Tolerate a malformed payload rather than failing the whole
			// resolve — skip the entry; the audit log is append-only and a
			// corrupt blob shouldn't wedge the fix-up surface.
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"fixup: skipping malformed implement_reviewed payload",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
				slog.String("error", err.Error()))
			continue
		}
		if p.Verdict != planreview.VerdictApproveWithConcerns {
			continue
		}
		concerns = append(concerns, p.Concerns...)
	}
	return concerns, nil
}

// countFixupPasses returns the number of prior stage_fixup_triggered
// audit entries recorded for the stage — the durable fix-up-pass
// counter the bound is enforced against. This RAW count always feeds
// the hard-ceiling check; the no-change refund (#967) never reduces it.
func (s *Server) countFixupPasses(ctx context.Context, runID, stageID uuid.UUID) (int, error) {
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryStageFixupTriggered)
	if err != nil {
		return 0, fmt.Errorf("list %s audit entries: %w", CategoryStageFixupTriggered, err)
	}
	n := 0
	for _, e := range entries {
		if e.StageID != nil && *e.StageID == stageID {
			n++
		}
	}
	return n, nil
}

// fixupRefundedPasses is the SINGLE chokepoint for the fix-up delivered-nothing
// refund. It returns (refunded, crashedWithoutPush): the number of fix-up passes
// for the stage that landed NOTHING on the PR branch — and are therefore refunded
// against the NORMAL budget — and, of those, how many died rather than merely
// producing no commit.
//
// It replaces the earlier countFixupNoChangeRefunds + countFixupInfraRefunds
// pair, whose independently SUMMED counts double-counted a window holding more
// than one delivered-nothing signal. Their contracts are folded in here.
//
// Each stage_fixup_triggered entry opens a window (trigger[i].Sequence,
// trigger[i+1].Sequence) — open-ended (math.MaxInt64) for the newest trigger.
// Exactly ONE question is asked per window: does it contain at least one
// DELIVERED-NOTHING signal and NO fixup_pushed entry? A window refunds AT MOST
// ONCE regardless of how many signals of how many kinds land inside it.
//
// Five signal shapes qualify, unioned:
//
//   - fixup_no_changes (#967) — the re-dispatch ran and produced NO commit. Not
//     a crash: the agent ran, it just delivered nothing. (This signal carries no
//     failure category.)
//   - dispatch_reaper_failed with failure_category "C" (#1957) — the #1747
//     pre-agent spawn-phase reaper death: the runner died on infrastructure
//     BEFORE the agent ran (run ff203d6e's fixup_base_checkout — 13s, zero agent
//     work). A crash.
//   - stage_fixup_recovered with source_failure_category "C" (#1957) — the #788
//     post-agent-work recovery: the pass burned agent work but died category-C
//     on the push/report, so nothing landed on the PR branch. A crash.
//   - stage_fixup_recovered with source_failure_category "A" (#3085) — the NEW
//     harness-death arm: the fix-up agent's harness died (a 400, a zero-token
//     hang) having pushed nothing. Under the delivered-nothing invariant this is
//     exactly the #1957 shape with a different cause, so it refunds too. A crash.
//   - a CONFIRMED stage_fixup_superseded marker (E86.54 / #4391) — the operator's
//     verify-only re-run superseded a queued, never-dispatched ADR-090 D6 fix-up
//     in place, so the pass never ran at all. Not a crash. A marker counts ONLY
//     when confirmedFixupSupersessions confirms it (a conversion trigger naming
//     its fix-up trigger follows it); an inert marker, followed by a dispatch,
//     push or settle instead, is never a supersession. The conversion-trigger
//     read happens only when at least one marker exists, so a run that never
//     superseded a fix-up pays one extra read, not two.
//
// Category B (policy) still CONSUMES a pass: a policy failure is a real verdict
// on delivered work, not a delivery failure.
//
// PUSH VETO — APPLIED UNIFORMLY, AND THIS IS A DELIBERATE BEHAVIOUR CORRECTION
// (#3085). A window containing a fixup_pushed entry contributes NOTHING: that
// pass DID land a commit on the PR branch, so it did not deliver nothing, and a
// later death does not undo the push. countFixupInfraRefunds documented exactly
// this invariant ("a category-C death that landed no commit on the PR branch")
// but never read fixup_pushed at all, so it did not enforce what it documented.
// Applying the veto here makes the code match its own contract, and TIGHTENS an
// operator-visible limit: a category-C pass that pushed and THEN died now
// consumes budget where it previously did not. Pinned by
// TestFixupStage_InfraRefund_CategoryCAfterPushNotRefunded.
//
// Window matching is STRICT on both sides (sig > lo && sig < hi), so a signal
// sequenced BEFORE the first trigger — an original-dispatch death, not a fix-up
// — matches no window and never refunds.
//
// Folding fixup_no_changes into the windowed evaluation is BEHAVIOUR-PRESERVING
// for the #967 path: a fixup_no_changes entry is written only by
// succeedFixupNoChangesStage on a fix-up re-dispatch report (pullrequest.go), so
// it is always sequenced AFTER its trigger, and the pathological zero-trigger
// case was already clamped to 0 by the caller's refundedPasses > priorPasses
// clamp.
//
// Every audit read error is returned wrapped (FAIL-CLOSED): a read failure must
// never silently produce a smaller refund and wrongly refuse an admissible pass.
// A per-entry StageID double-check keeps another stage's signal from counting
// against this one, and an entry whose payload fails to unmarshal is SKIPPED
// (never counted). Entries are sequence-ascending per ListForRunByCategory, so
// the collected trigger sequences form the window bounds directly.
//
// crashedWithoutPush counts the refunding windows whose delivered-nothing signal
// was a DEATH (category A or category C). A window that refunded only on
// fixup_no_changes or a confirmed supersession is deliberately EXCLUDED — that
// pass did not crash: the agent ran and produced nothing, or the pass never ran
// at all. It is surfaced on the 422 fixup_budget_exhausted
// details so an operator reaching for force_additional_pass can see whether they
// are overriding a real limit or a crash.
func (s *Server) fixupRefundedPasses(ctx context.Context, runID, stageID uuid.UUID) (int, int, error) {
	triggers, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryStageFixupTriggered)
	if err != nil {
		return 0, 0, fmt.Errorf("list %s audit entries: %w", CategoryStageFixupTriggered, err)
	}
	var triggerSeqs []int64
	for _, e := range triggers {
		if e.StageID != nil && *e.StageID == stageID {
			triggerSeqs = append(triggerSeqs, e.Sequence)
		}
	}
	if len(triggerSeqs) == 0 {
		return 0, 0, nil
	}

	// The unioned delivered-nothing signal set. crash distinguishes a DEATH
	// (category A or C) from a no-change pass, which is what crashedWithoutPush
	// reports on.
	type deliveredNothingSignal struct {
		seq   int64
		crash bool
	}
	var signals []deliveredNothingSignal

	// #967: the re-dispatch produced no commit. Not a crash.
	noChanges, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryFixupNoChanges)
	if err != nil {
		return 0, 0, fmt.Errorf("list %s audit entries: %w", CategoryFixupNoChanges, err)
	}
	for _, e := range noChanges {
		if e.StageID == nil || *e.StageID != stageID {
			continue
		}
		signals = append(signals, deliveredNothingSignal{seq: e.Sequence, crash: false})
	}

	// #1957 pre-agent: a category-C spawn-phase reaper death.
	reapers, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryDispatchReaperFailed)
	if err != nil {
		return 0, 0, fmt.Errorf("list %s audit entries: %w", CategoryDispatchReaperFailed, err)
	}
	for _, e := range reapers {
		if e.StageID == nil || *e.StageID != stageID {
			continue
		}
		var p struct {
			FailureCategory string `json:"failure_category"`
		}
		if json.Unmarshal(e.Payload, &p) != nil {
			continue
		}
		if p.FailureCategory == string(run.FailureC) {
			signals = append(signals, deliveredNothingSignal{seq: e.Sequence, crash: true})
		}
	}

	// #1957 post-agent (category C) and #3085 harness death (category A): a
	// recovery back to the review gate having pushed nothing.
	recovered, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryStageFixupRecovered)
	if err != nil {
		return 0, 0, fmt.Errorf("list %s audit entries: %w", CategoryStageFixupRecovered, err)
	}
	for _, e := range recovered {
		if e.StageID == nil || *e.StageID != stageID {
			continue
		}
		var p struct {
			SourceFailureCategory string `json:"source_failure_category"`
		}
		if json.Unmarshal(e.Payload, &p) != nil {
			continue
		}
		if p.SourceFailureCategory == string(run.FailureC) || p.SourceFailureCategory == string(run.FailureA) {
			signals = append(signals, deliveredNothingSignal{seq: e.Sequence, crash: true})
		}
	}

	// E86.54 / #4391: a confirmed in-place supersession of a queued D6 fix-up.
	// Not a crash: the pass never ran. The conversion triggers are read only
	// when a marker exists; both reads are fail-closed like the others.
	markers, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryStageFixupSuperseded)
	if err != nil {
		return 0, 0, fmt.Errorf("list %s audit entries: %w", CategoryStageFixupSuperseded, err)
	}
	if len(markers) > 0 {
		conversions, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryStageMergeCandidateVerifyTriggered)
		if err != nil {
			return 0, 0, fmt.Errorf("list %s audit entries: %w", CategoryStageMergeCandidateVerifyTriggered, err)
		}
		for key, markerSeq := range confirmedFixupSupersessions(markers, conversions) {
			if key.StageID != stageID {
				continue
			}
			signals = append(signals, deliveredNothingSignal{seq: markerSeq, crash: false})
		}
	}

	// The push veto set. Read UNCONDITIONALLY even when no signal matched, so a
	// fixup_pushed read failure is never masked by an early return — the read is
	// fail-closed and its failure must surface.
	pushed, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryFixupPushed)
	if err != nil {
		return 0, 0, fmt.Errorf("list %s audit entries: %w", CategoryFixupPushed, err)
	}
	var pushSeqs []int64
	for _, e := range pushed {
		if e.StageID != nil && *e.StageID == stageID {
			pushSeqs = append(pushSeqs, e.Sequence)
		}
	}

	// ONE question per window.
	refunded, crashedWithoutPush := 0, 0
	for i, lo := range triggerSeqs {
		hi := int64(math.MaxInt64)
		if i+1 < len(triggerSeqs) {
			hi = triggerSeqs[i+1]
		}
		inWindow := func(seq int64) bool { return seq > lo && seq < hi }

		vetoed := false
		for _, ps := range pushSeqs {
			if inWindow(ps) {
				vetoed = true
				break
			}
		}
		if vetoed {
			continue
		}

		matched, crashed := false, false
		for _, sig := range signals {
			if !inWindow(sig.seq) {
				continue
			}
			matched = true
			if sig.crash {
				crashed = true
			}
		}
		if matched {
			refunded++
			if crashed {
				crashedWithoutPush++
			}
		}
	}
	return refunded, crashedWithoutPush, nil
}

// selectConcerns validates the operator-selected indices against the
// resolved concern set and returns the selected concern objects in
// selection order, de-duplicated. An out-of-range or duplicate index
// is rejected so the prompt renderer never sees a phantom concern. A
// selected conventions_override_attempt concern is rejected too (E55.3 /
// #2244) — the positional twin of resolveConcernsByID's refusal, so neither
// addressing path routes one (conventionsOverrideAttemptRefusal).
func selectConcerns(all []planreview.Concern, indices []int) ([]planreview.Concern, error) {
	seen := map[int]struct{}{}
	out := make([]planreview.Concern, 0, len(indices))
	for _, i := range indices {
		if i < 0 || i >= len(all) {
			return nil, fmt.Errorf("concern index %d out of range [0,%d)", i, len(all))
		}
		if _, dup := seen[i]; dup {
			return nil, fmt.Errorf("concern index %d selected more than once", i)
		}
		seen[i] = struct{}{}
		if planreview.IsConventionsOverrideAttempt(all[i].Category) {
			return nil, errors.New(conventionsOverrideAttemptRefusal(fmt.Sprintf("concern index %d", i)))
		}
		out = append(out, all[i])
	}
	return out, nil
}

// writeFixupAudit appends a stage_fixup_triggered entry capturing the
// routed stable concern IDs (#964, the primary addressing scheme) or
// the deprecated selected indices, the resolved concern objects (so the
// prompt renderer delivers them as binding instructions), the operator
// reason, the declared allow-create paths (#823, folded into the
// effective scope.files for the fix-up dispatch), and the bounded-pass
// receipt fields. When pinModel is non-nil it pins the resolved fix-up model
// (#1164) as fixup_model / fixup_model_source so the prompt-fetch read-back
// rides the #1013 implement_model wire deterministically; a nil pinModel —
// the run-read-failure / no-override fail-open path — OMITS those keys so the
// presence-based read-back falls through to live resolution rather than pinning
// an empty model over the run's already-resolved one. When delegatedRule is
// non-empty the fix-up landed via the ADR-040 delegated path (#1026) and
// the payload records `delegated: "<rule>"`. When operatorConcern is non-empty
// the fix-up carried a free-text operator instruction (#1311); the raw trimmed
// text is recorded as `operator_concern` for audit clarity. Since #2623 that
// instruction is ALSO minted as a durable concern tracked to closure exactly
// like an id-routed one: its minted id rides `concern_ids` (folded in by the
// caller) AND is recorded on its own `operator_concern_id` key (when non-nil)
// so the gate-view fixups[] join attributes the routing pass to the operator
// concern; the synthetic concern the prompt renderer reads back still rides the
// `concerns` field. The mint is best-effort, so operatorConcernID is uuid.Nil
// (and the key omitted) when the mint degraded. When bodiesTruncated is true
// the route-time fit (#4284) trimmed at least one concern's note body in the
// fix-up prompt, and the payload records `concern_bodies_truncated: true` plus
// `truncated_concern_ids` (a conservative superset — see
// fixupTruncatedConcernIDs); both keys are omitted otherwise. targets is the
// router-declared target of each routed instruction (E83.37 / #4022), recorded
// as concern_targets (aligned with `concerns`) / operator_concern_target,
// each omitted when every target is code — the prompt-serve and
// review-time re-derivation read them back, so routing, serve and review agree
// on which obligation is unsatisfiable.
//
// FAIL-CLOSED since #4815: the append runs BEFORE the implement stage is
// re-opened (triggerThenReopenFixup), so dec is the run.PreviewFixupStage
// decision and only its Stage ids, PriorState, RemainingBudget,
// RemainingCeilingSlots, Forced and ReparkedReview id are read — the fields a
// preview shares with the post-transition decision. A marshal or append error
// is RETURNED, and the caller refuses the fix-up with no stage re-opened.
func (s *Server) writeFixupAudit(ctx context.Context, id Identity, dec *run.FixupDecision, selected []planreview.Concern, concernIDs []uuid.UUID, indices []int, reason string, allowCreate []string, priorPasses, refundedPasses int, delegatedRule string, pinModel *ResolvedModel, operatorConcern string, operatorConcernID uuid.UUID, operatorEvidence string, bodiesTruncated bool, truncatedConcernIDs []string, targets fixupInstructionTargets) error {
	subject := id.Subject
	if subject == "" {
		subject = "anonymous"
	}
	actorKind := actorKindForSubject(subject)

	payload, err := fixupTriggerPayload(id, dec, selected, concernIDs, indices, reason, allowCreate, priorPasses, refundedPasses, delegatedRule, pinModel, operatorConcern, operatorConcernID, operatorEvidence, bodiesTruncated, truncatedConcernIDs, targets)
	if err != nil {
		return err
	}

	if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:        dec.Stage.RunID,
		StageID:      &dec.Stage.ID,
		Timestamp:    time.Now().UTC(),
		Category:     CategoryStageFixupTriggered,
		ActorKind:    &actorKind,
		ActorSubject: &subject,
		Payload:      payload,
	}); err != nil {
		return fmt.Errorf("append %s: %w", CategoryStageFixupTriggered, err)
	}
	return nil
}

// fixupTriggerPayload builds the stage_fixup_triggered payload writeFixupAudit
// appends (see its doc for every key). It reads only the decision fields a
// run.PreviewFixupStage decision shares with the post-transition one (#4815),
// so the payload built from either is byte-identical. The only error is a
// json.Marshal failure, which the payload's static types cannot produce.
func fixupTriggerPayload(id Identity, dec *run.FixupDecision, selected []planreview.Concern, concernIDs []uuid.UUID, indices []int, reason string, allowCreate []string, priorPasses, refundedPasses int, delegatedRule string, pinModel *ResolvedModel, operatorConcern string, operatorConcernID uuid.UUID, operatorEvidence string, bodiesTruncated bool, truncatedConcernIDs []string, targets fixupInstructionTargets) ([]byte, error) {
	passOrdinal := priorPasses + 1
	admissibilityReason := fmt.Sprintf("fix-up pass %d of %d; %d concern(s) routed back; via %s",
		passOrdinal, defaultMaxFixupPasses, len(selected), fixupScopeUsed(id))
	// Ceiling refund credit (#3335): the delivered-nothing refunds credited
	// against the HARD CEILING, bounded by the runaway-cost guard. min() with
	// maxCeilingRefundCredits mirrors handleFixupStage exactly.
	ceilingCredits := refundedPasses
	if ceilingCredits > maxCeilingRefundCredits {
		ceilingCredits = maxCeilingRefundCredits
	}
	if refundedPasses > 0 {
		// Generalised for #3085: the refund is no longer no-change-only — a
		// delivered-nothing crash (category A or C) refunds too, so naming the
		// kind here would be false for a crash refund.
		admissibilityReason += fmt.Sprintf("; %d delivered-nothing pass(es) refunded", refundedPasses)
		if ceilingCredits > 0 {
			// #3335: when a refund credited the ceiling, name the surviving
			// slots so the receipt shows the ceiling headroom this pass leaves.
			admissibilityReason += fmt.Sprintf("; %d ceiling slot(s) remain (credited %d)", dec.RemainingCeilingSlots, ceilingCredits)
		}
	}
	if dec.Forced {
		// Durably record that this pass ran past the normal budget only
		// because the operator forced it (#860).
		admissibilityReason += "; operator-forced override"
	}
	if dec.ReparkedAcceptance != nil {
		// #5249: the pass was admitted over a category-C acceptance park.
		admissibilityReason += "; admitted over a category-C acceptance park (acceptance re-parked failed → pending)"
	}
	routedIDs := make([]string, 0, len(concernIDs))
	for _, id := range concernIDs {
		routedIDs = append(routedIDs, id.String())
	}
	// Apply-eligibility provenance (#1165 slice 2): a fix-up is eligible for the
	// near-deterministic apply path ONLY when it routed at least one concern AND
	// every routed concern carries a non-empty suggested_patch. Recorded on the
	// trigger entry so an operator can see — at trigger time, before the runner
	// dispatch — whether this pass COULD collapse to a git-apply. The RUNTIME
	// outcome (applied | agent | apply_failed_fellback) rides the runner's
	// fixup_pushed report and lands on that entry (succeedFixupPushStage); this
	// boolean is the server-side eligibility half of the same provenance.
	applyEligible := fixupApplyEligible(selected)
	fields := map[string]any{
		"stage_id":         dec.Stage.ID.String(),
		"prior_state":      string(dec.PriorState),
		"concern_ids":      routedIDs,
		"selected_indices": indices,
		"concerns":         selected,
		"reason":           reason,
		"allow_create":     allowCreate,
		"pass_ordinal":     passOrdinal,
		"max_passes":       defaultMaxFixupPasses,
		"hard_ceiling":     defaultFixupCeiling,
		"remaining_budget": dec.RemainingBudget,
		"refunded_passes":  refundedPasses,
		// #3335: the delivered-nothing refunds credited against the hard
		// ceiling and the ceiling slots surviving THIS admission, so an
		// operator reading the receipt sees the absolute-cap headroom.
		"ceiling_refunded_passes": ceilingCredits,
		"remaining_ceiling_slots": dec.RemainingCeilingSlots,
		"forced":                  dec.Forced,
		"admissibility_reason":    admissibilityReason,
		"apply_eligible":          applyEligible,
	}
	// Fix-up model pin (#1164): the source-tagged model this pass will run
	// under (operator override or the run's inherited resolution). Present
	// whenever a model was resolved — fixupResolvedModelFromAudit reads it back
	// at prompt-fetch by key PRESENCE, so an empty value (the empty-ladder
	// default spawn the gate deliberately resolved) is a deliberate pin, not
	// "absent". A nil pinModel — the run-read-failure / no-override fail-open
	// path — omits the keys so the read-back returns ok=false and falls through
	// to live resolution (the run's already-resolved implement model) rather
	// than forcing an empty model.
	if pinModel != nil {
		fields["fixup_model"] = pinModel.Value
		fields["fixup_model_source"] = string(pinModel.Source)
	}
	// push_and_open_pr flow (#780): record the review stage re-parked
	// alongside the implement re-open, so the audit trail captures the
	// full state change (and downstream tooling can correlate the gate).
	if dec.ReparkedReview != nil {
		fields["reparked_review_stage_id"] = dec.ReparkedReview.ID.String()
	}
	// #5249: the acceptance stage re-parked failed/category C → pending, and
	// its pre-re-park failure_reason, so a delivered-nothing recovery
	// (maybeRecoverFixupFailure → run.RestoreReparkedAcceptance) can put the
	// park back. Emitted ONLY on that arm; every other payload is unchanged.
	// The keys ride THIS entry, which triggerThenReopenFixup appends BEFORE
	// run.FixupStage moves any stage, so a failed append aborts the fix-up
	// with acceptance still parked.
	if dec.ReparkedAcceptance != nil {
		fields["reparked_acceptance_stage_id"] = dec.ReparkedAcceptance.ID.String()
		fields["acceptance_reparked_from"] = run.AcceptanceReparkedFromFailedC
		if dec.ReparkedAcceptanceFailureReason != nil {
			fields["reparked_acceptance_failure_reason"] = truncate(*dec.ReparkedAcceptanceFailureReason, reparkedAcceptanceFailureReasonMax)
		}
	}
	if delegatedRule != "" {
		fields["delegated"] = delegatedRule
	}
	// #1311: record the raw operator instruction for audit clarity. The
	// synthetic concern it became is already in `concerns` (read back by the
	// prompt renderer); this key surfaces the operator's verbatim text on the
	// trigger entry for the audit trail.
	if operatorConcern != "" {
		fields["operator_concern"] = operatorConcern
	}
	// #2623: the durable concern minted from the operator instruction. Recorded
	// on its own key (in ADDITION to riding `concern_ids`) so the gate-view
	// fixups[] join can attribute this routing pass to the operator concern.
	// Omitted when the mint degraded (uuid.Nil), keeping the pre-#2623 payload
	// byte-identical on the nil-store / insert-failure path.
	if operatorConcernID != uuid.Nil {
		fields["operator_concern_id"] = operatorConcernID.String()
	}
	// E48.103 / #2551: the operator's reproduction-executed declaration for this
	// pass. Recorded ONLY when non-empty so every pre-#2551 payload stays
	// byte-identical; the implement re-review's veto pass reads this key back to
	// refuse a reviewer `confirmed` on the concerns this pass routed.
	if operatorEvidence != "" {
		fields["operator_evidence"] = operatorEvidence
	}
	// #4284 C4: an ADMITTED pass whose concern note bodies the prompt trims.
	// Recorded only when a body was trimmed, so every other payload stays
	// byte-identical. truncated_concern_ids is a conservative superset (the
	// route-time fit renders with the longest id the serve-time render can
	// carry) and may be empty when the trimmed concerns carry no id.
	if bodiesTruncated {
		if truncatedConcernIDs == nil {
			truncatedConcernIDs = []string{}
		}
		fields["concern_bodies_truncated"] = true
		fields["truncated_concern_ids"] = truncatedConcernIDs
	}
	// E83.37 / #4022: the router-declared instruction targets, written only
	// when some target is not code so every other payload stays byte-identical.
	if pt := targets.persisted(); pt.Concerns != nil || pt.OperatorConcern != "" {
		if pt.Concerns != nil {
			fields["concern_targets"] = pt.Concerns
		}
		if pt.OperatorConcern != "" {
			fields["operator_concern_target"] = pt.OperatorConcern
		}
	}

	payload, err := json.Marshal(fields)
	if err != nil {
		return nil, fmt.Errorf("marshal %s payload: %w", CategoryStageFixupTriggered, err)
	}
	return payload, nil
}

// maybeRecoverFixupFailure detects a failed fix-up re-dispatch and, when
// it is one, restores the run to its pre-fix-up review gate instead of
// letting the run fail (E22.X / #788). It returns true ONLY when it
// recovered the run — the caller then SKIPS the run-failing orchestrator
// advance so the run stays `running` at its gate. On any miss (not an
// implement stage, no prior fix-up entry, payload unparseable, restore
// not applicable) it returns false and the normal failure path proceeds.
//
// The recovery signal is the durable stage_fixup_triggered audit entry:
// a fix-up re-opens an implement stage from a HEALTHY gate, so the only
// way the stage is `failed` AFTER such an entry exists is a re-dispatch
// failure. With the bounded budget plus operator-forced override (#860)
// up to defaultFixupCeiling such entries may exist per stage; the loop
// below keeps the LAST (most-recent) one via append order, so {an entry
// present + stage failed} still unambiguously identifies the latest
// fix-up re-dispatch failure (not an earlier unrelated failure).
//
// Best-effort and self-contained: it owns the recovery transition, the
// audit emission, and the status-comment refresh; a failure in any step
// returns false so the caller's normal Advance-to-failed path runs.
func (s *Server) maybeRecoverFixupFailure(ctx context.Context, runID, stageID uuid.UUID) bool {
	if s.cfg.RunRepo == nil || s.cfg.AuditRepo == nil {
		return false
	}

	stage, err := s.cfg.RunRepo.GetStage(ctx, stageID)
	if err != nil || stage.Type != run.StageTypeImplement {
		return false
	}

	// Find the most-recent stage_fixup_triggered entry for this stage.
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryStageFixupTriggered)
	if err != nil {
		return false
	}
	var triggered *audit.Entry
	for _, e := range entries {
		if e.StageID != nil && *e.StageID == stageID {
			triggered = e // entries are append-ordered; keep the last
		}
	}
	if triggered == nil {
		return false
	}

	var payload struct {
		PriorState                      string   `json:"prior_state"`
		ReparkedReviewStageID           string   `json:"reparked_review_stage_id"`
		ConcernIDs                      []string `json:"concern_ids"`
		PassOrdinal                     int      `json:"pass_ordinal"`
		ReparkedAcceptanceStageID       string   `json:"reparked_acceptance_stage_id"`
		ReparkedAcceptanceFailureReason *string  `json:"reparked_acceptance_failure_reason"`
	}
	if err := json.Unmarshal(triggered.Payload, &payload); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"fixup recovery: malformed stage_fixup_triggered payload — leaving failure path in force",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
		return false
	}

	var reviewStageID *uuid.UUID
	if payload.ReparkedReviewStageID != "" {
		rid, perr := uuid.Parse(payload.ReparkedReviewStageID)
		if perr != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"fixup recovery: unparseable reparked_review_stage_id — leaving failure path in force",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
				slog.String("error", perr.Error()))
			return false
		}
		reviewStageID = &rid
	}

	recovery, err := run.RestoreFixupStage(ctx, s.cfg.RunRepo, stageID,
		run.StageState(payload.PriorState), reviewStageID)
	if err != nil {
		// ErrFixupRecoveryNotApplicable (the stage was not failed) is the
		// benign no-op; any other error means the restore didn't land.
		// Either way the normal failure path must proceed, so return false.
		if !errors.Is(err, run.ErrFixupRecoveryNotApplicable) {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"fixup recovery: restore failed — leaving failure path in force",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
				slog.String("error", err.Error()))
		}
		return false
	}

	// #5249: the pass was admitted over a category-C acceptance park and
	// re-parked acceptance to pending. Put the park back (failed/C with the
	// original reason) so the run returns to a category-C park whose operator
	// exits (retry / fix-up / cancel) next_actions offers. The restored park
	// is a FRESH #4356 park episode (run.RestoreReparkedAcceptance): the next
	// Advance spends one more park, or fails the run when the original park
	// was the last one in budget. Best-effort: the implement restore already
	// committed, so a failure here is a WARN and leaves acceptance pending
	// (implement succeeded / acceptance pending / review pending — the
	// documented operator exit in run/README.md). Either outcome is recorded
	// on the stage_fixup_recovered entry below.
	closure := fixupRoundClosure{}
	if payload.ReparkedAcceptanceStageID != "" {
		if aid, perr := uuid.Parse(payload.ReparkedAcceptanceStageID); perr == nil {
			closure.ReparkedAcceptanceStageID = aid.String()
			if _, rerr := run.RestoreReparkedAcceptance(ctx, s.cfg.RunRepo, aid, payload.ReparkedAcceptanceFailureReason); rerr != nil {
				closure.AcceptanceRestoreError = rerr.Error()
				s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
					"fixup recovery: re-parked acceptance not restored to its category-C park",
					slog.String("run_id", runID.String()),
					slog.String("stage_id", aid.String()),
					slog.String("error", rerr.Error()))
			} else {
				closure.AcceptanceRestored = true
			}
		}
	}

	// #3395: close the round the fix-up opened. A fix-up trigger writes no
	// implement_review_started entry — the "round" it opens is purely the
	// floor the MCP status derivation applies at the trigger's sequence — so a
	// pass that pushed NOTHING leaves the prior round's verdicts below that
	// floor and the status pending forever, while its routed concerns sit in
	// addressed_pending looking addressed. The recovery already knows the
	// pass delivered nothing (the same fixup_pushed veto fixupRefundedPasses
	// applies) and already restores two states; the orphaned round is the
	// third. It stamps delivered_nothing on the recovery entry (the MCP floor
	// reads it to void the trigger) and rolls the routed concerns back to the
	// open state `reopened`. Every step is best-effort and runs AFTER the
	// restore committed, so the return value is unchanged: true iff the
	// restore landed.
	deliveredNothing, known := s.fixupDeliveredNothing(ctx, runID, stageID, triggered.Sequence)
	if known {
		closure.DeliveredNothing = &deliveredNothing
		if deliveredNothing {
			reason := fmt.Sprintf("fix-up pass %d delivered nothing (recovered after category %s failure: %s); re-opened, not addressed",
				payload.PassOrdinal, fixupRecoveryCategoryLabel(recovery.PriorFailureCategory),
				fixupRecoveryReasonLabel(recovery.PriorFailureReason))
			closure.ReopenedConcernIDs, closure.ReopenError = s.reopenRoutedConcernsAfterDeliveredNothing(ctx, runID, stageID, payload.ConcernIDs, reason)
		}
	}

	s.writeFixupRecoveredAudit(ctx, runID, recovery, closure)
	s.notifyStatusUpdate(ctx, runID, "stage_fixup_recovered")
	return true
}

// fixupRoundClosure carries the #3395 delivered-nothing round-closure
// outcome onto the stage_fixup_recovered payload. DeliveredNothing is nil
// when the fixup_pushed read failed (the key is then OMITTED, so a reader
// falls back to pre-#3395 behaviour rather than trusting a guess).
// ReopenedConcernIDs lists the routed concerns actually transitioned
// addressed_pending → reopened. ReopenError is non-empty when the reopen
// could not be attempted or partially failed — it is what lets a reader
// distinguish "no concern needed reopening" from "reopening did not happen",
// so an empty ReopenedConcernIDs is never read as a clean ledger on the
// failure paths.
type fixupRoundClosure struct {
	DeliveredNothing   *bool
	ReopenedConcernIDs []string
	ReopenError        string
	// #5249: the acceptance stage the trigger re-parked failed/C → pending
	// (empty when the trigger carried none), whether the recovery put it
	// back to failed/C, and the restore error when it did not. Recorded so an
	// acceptance pending → failed move made by recovery is attributable.
	ReparkedAcceptanceStageID string
	AcceptanceRestored        bool
	AcceptanceRestoreError    string
}

// fixupRecoveryCategoryLabel / fixupRecoveryReasonLabel render the source
// failure metadata for the concern state_reason, tolerating the nil case
// (a failed stage that carried no metadata).
func fixupRecoveryCategoryLabel(c *run.FailureCategory) string {
	if c == nil {
		return "unknown"
	}
	return string(*c)
}

// The reason is UNTRUSTED: it was produced while an agent ran commands
// against an untrusted repository, and from here it lands in the durable
// concern ledger's state_reason, which the gate view returns and issue-comment
// surfaces may render. So it is structure-neutralized BEFORE it is bounded
// (neutralize first so the cap bounds the bytes that actually ship), the same
// discipline the MCP choke point applies to the recovery marker
// (mcpserver.neutralizeUntrustedFailureText).
func fixupRecoveryReasonLabel(r *string) string {
	if r == nil || strings.TrimSpace(*r) == "" {
		return "no reason recorded"
	}
	return truncate(neutralizeUntrustedFixupText(*r), 200)
}

// neutralizeUntrustedFixupText defangs the injection-shaped STRUCTURE of an
// untrusted fix-up failure string while preserving every word of it, before
// the text is written into a concern's state_reason (#3395 fix-up). Two
// transforms, neither of which deletes a word:
//
//   - every control character (newline, carriage return, tab, any other
//     unicode.IsControl rune) becomes a single space, so injected line
//     structure cannot let the text pose as a new section, a new speaker turn
//     or a fresh set of rules on whichever surface renders the reason;
//   - runs of three or more of ANY structural rune — '<', '>', '`' or '~' —
//     are RUN-SPLIT into chunks of two separated by a space, so the text can
//     neither emit a live `<<<BEGIN …>>>` / `<<<END …>>>` quarantine
//     delimiter nor open or close a fenced block around surrounding prose.
//
// It is a byte-for-byte duplicate of mcpserver.neutralizeUntrustedFailureText
// (and mirrors prompt.neutralizeEnvelopeDelimiters); both are unexported in
// other packages and the server must not import the MCP tool library for one
// helper. The run-splitter is deliberately NOT a pairwise strings.ReplaceAll,
// which is non-overlapping and leaves ">>>>" as a live "> >>>". Pure,
// deterministic and idempotent.
func neutralizeUntrustedFixupText(s string) string {
	var out strings.Builder
	out.Grow(len(s) + len(s)/2 + 1)
	runes := []rune(s)
	for i := 0; i < len(runes); {
		c := runes[i]
		if !isUntrustedFixupStructuralRune(c) {
			if unicode.IsControl(c) {
				out.WriteByte(' ')
			} else {
				out.WriteRune(c)
			}
			i++
			continue
		}
		j := i
		for j < len(runes) && runes[j] == c {
			j++
		}
		run := j - i
		if run < 3 {
			out.WriteString(string(runes[i:j]))
			i = j
			continue
		}
		for k := 0; k < run; k += 2 {
			if k > 0 {
				out.WriteByte(' ')
			}
			out.WriteRune(c)
			if k+1 < run {
				out.WriteRune(c)
			}
		}
		i = j
	}
	return out.String()
}

// isUntrustedFixupStructuralRune names the runes neutralizeUntrustedFixupText
// run-splits: the two envelope-delimiter halves and the two fence characters.
func isUntrustedFixupStructuralRune(c rune) bool {
	return c == '<' || c == '>' || c == '`' || c == '~'
}

// fixupDeliveredNothing reports whether the fix-up pass opened by the
// trigger at triggerSeq pushed nothing: true iff NO fixup_pushed entry for
// the stage is sequenced after the trigger. This is the identical push veto
// fixupRefundedPasses applies per trigger window, so the refund, the
// recovery marker and the round closure can never disagree about whether a
// pass delivered. known is false when the fixup_pushed read failed — the
// caller then omits the key rather than guessing.
func (s *Server) fixupDeliveredNothing(ctx context.Context, runID, stageID uuid.UUID, triggerSeq int64) (deliveredNothing bool, known bool) {
	pushed, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryFixupPushed)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"fixup recovery: fixup_pushed read failed — delivered_nothing left undecided",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
		return false, false
	}
	for _, e := range pushed {
		if e.StageID != nil && *e.StageID == stageID && e.Sequence > triggerSeq {
			return false, true
		}
	}
	return true, true
}

// reopenRoutedConcernsAfterDeliveredNothing rolls the trigger's routed
// concerns that are still addressed_pending back to the open state
// `reopened`, with reason as the state_reason. Rows in any other state
// (waived / deferred / addressed during the pass) are left untouched. It
// returns the ids actually transitioned and a non-empty error string when
// the reopen could not be attempted (no concern store) or any row failed —
// best-effort, mirroring MarkAddressedPending's posture: per-row failures
// WARN-log and continue, and the recovery itself is never unwound.
func (s *Server) reopenRoutedConcernsAfterDeliveredNothing(ctx context.Context, runID, stageID uuid.UUID, rawIDs []string, reason string) ([]string, string) {
	if len(rawIDs) == 0 {
		return nil, ""
	}
	if s.cfg.ConcernRepo == nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"fixup recovery: routed concerns not re-opened — no concern repository configured",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()))
		return nil, fmt.Sprintf("%d routed concern(s) not re-opened: no concern repository configured", len(rawIDs))
	}
	var ids []uuid.UUID
	var failures []string
	for _, raw := range rawIDs {
		id, err := uuid.Parse(raw)
		if err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"fixup recovery: unparseable routed concern id skipped",
				slog.String("run_id", runID.String()),
				slog.String("concern_id", raw))
			failures = append(failures, fmt.Sprintf("concern id %q is not a UUID", raw))
			continue
		}
		ids = append(ids, id)
	}
	var reopened []string
	if len(ids) > 0 {
		rows, err := s.cfg.ConcernRepo.GetByIDs(ctx, ids)
		if err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"fixup recovery: resolve routed concerns failed — not re-opened",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
				slog.String("error", err.Error()))
			failures = append(failures, fmt.Sprintf("resolve %d routed concern(s): %s", len(ids), err.Error()))
			rows = nil
		}
		for _, row := range rows {
			if row.State != concern.StateAddressedPending {
				continue
			}
			if _, err := s.cfg.ConcernRepo.ApplyResolution(ctx, row.ID, concern.StateReopened, reason); err != nil {
				s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
					"fixup recovery: re-open routed concern failed — left addressed_pending",
					slog.String("run_id", runID.String()),
					slog.String("concern_id", row.ID.String()),
					slog.String("error", err.Error()))
				failures = append(failures, fmt.Sprintf("concern %s: %s", row.ID, err.Error()))
				continue
			}
			reopened = append(reopened, row.ID.String())
		}
	}
	return reopened, strings.Join(failures, "; ")
}

// writeFixupRecoveredAudit appends a stage_fixup_recovered entry capturing
// the restored implement state, the re-parked review stage id (when any),
// the source failure category/reason the fix-up re-dispatch failed with,
// and (#3395) the round-closure outcome: delivered_nothing (present only
// when the fixup_pushed read succeeded), reopened_concern_ids (present only
// when non-empty) and concern_reopen_error (present only when the reopen
// could not be attempted or partially failed). Best-effort: on the #788
// recovery the restore transition is already committed, and on the #4815
// settle of an unopened trigger (settleUnopenedFixupTrigger) no transition was
// made and the caller is already returning its re-open error, so a failure
// here logs but doesn't unwind.
func (s *Server) writeFixupRecoveredAudit(ctx context.Context, runID uuid.UUID, rec *run.FixupRecovery, closure fixupRoundClosure) {
	fields := map[string]any{
		"stage_id":       rec.Stage.ID.String(),
		"restored_state": string(rec.Stage.State),
	}
	if closure.DeliveredNothing != nil {
		fields["delivered_nothing"] = *closure.DeliveredNothing
	}
	if len(closure.ReopenedConcernIDs) > 0 {
		fields["reopened_concern_ids"] = closure.ReopenedConcernIDs
	}
	if closure.ReopenError != "" {
		fields["concern_reopen_error"] = closure.ReopenError
	}
	if closure.ReparkedAcceptanceStageID != "" {
		fields["reparked_acceptance_stage_id"] = closure.ReparkedAcceptanceStageID
		fields["acceptance_restored"] = closure.AcceptanceRestored
		if closure.AcceptanceRestoreError != "" {
			fields["acceptance_restore_error"] = closure.AcceptanceRestoreError
		}
	}
	if rec.RestoredReview != nil {
		fields["restored_review_stage_id"] = rec.RestoredReview.ID.String()
		fields["restored_review_state"] = string(rec.RestoredReview.State)
	}
	if rec.PriorFailureCategory != nil {
		fields["source_failure_category"] = string(*rec.PriorFailureCategory)
	}
	if rec.PriorFailureReason != nil {
		fields["source_failure_reason"] = *rec.PriorFailureReason
	}
	payload, _ := json.Marshal(fields)

	systemKind := audit.ActorSystem
	if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &rec.Stage.ID,
		Timestamp: time.Now().UTC(),
		Category:  CategoryStageFixupRecovered,
		ActorKind: &systemKind,
		Payload:   payload,
	}); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"fixup recovery: append stage_fixup_recovered audit entry failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", rec.Stage.ID.String()),
			slog.String("error", err.Error()))
	}
}

// fixupApplyEligible reports whether a routed concern set qualifies for the
// near-deterministic apply path (#1165): at least one concern AND every routed
// concern carries a non-empty suggested_patch. A single patch-less concern
// (non-mechanical, or a reviewer that declined to emit a diff) makes the whole
// pass ineligible — the runner must re-derive the mixed change with the agent,
// so a partial apply is never attempted. Mirrors resolveFixupApplyPatches's
// all-or-nothing gate on the prompt-serve side.
func fixupApplyEligible(selected []planreview.Concern) bool {
	if len(selected) == 0 {
		return false
	}
	for _, c := range selected {
		if strings.TrimSpace(c.SuggestedPatch) == "" {
			return false
		}
	}
	return true
}

// Fix-up apply provenance values (#1165/#1213). The runner reports one of
// these on the fixup_pushed report's apply_path field to record whether the
// near-deterministic apply path resolved the fix-up or it fell back to the
// agent. They are the runtime sibling of fixupApplyEligible (the eligibility
// half of the same provenance): eligibility is decided at prompt-serve time,
// the realized path is reported at push time.
const (
	// fixupApplyPathApplied: every routed concern's suggested_patch git-applied
	// cleanly and the committed-tree verify gate passed; the agent was skipped.
	fixupApplyPathApplied = "applied"
	// fixupApplyPathAgent: no apply-list was served (a non-mechanical / mixed
	// fix-up) or no verify gate was configured, so the agent re-derived the change.
	fixupApplyPathAgent = "agent"
	// fixupApplyPathFailedFellback: an apply-list was served but the apply or its
	// verify gate failed; the worktree reset cleanly and the agent re-derived.
	fixupApplyPathFailedFellback = "apply_failed_fellback"
	// fixupApplyPathFailedResetFailed: an apply failed AND the post-failure
	// worktree reset also failed; the runner failed the stage loud rather than
	// run the agent on a possibly half-applied tree (so this value normally
	// never reaches a fixup_pushed report, but is recognized for completeness).
	fixupApplyPathFailedResetFailed = "apply_failed_reset_failed"
)

// normalizeFixupApplyPath returns the reported fix-up apply provenance value
// when it is one of the four recognized discriminators, else "" (which the
// caller treats as "omit the apply_path key"). It guards the fixup_pushed audit
// entry from persisting an absent or runner-bug value as if it were meaningful.
func normalizeFixupApplyPath(s string) string {
	switch s {
	case fixupApplyPathApplied, fixupApplyPathAgent,
		fixupApplyPathFailedFellback, fixupApplyPathFailedResetFailed:
		return s
	default:
		return ""
	}
}

// fixupScopeUsed returns the scope string that authorized the fix-up
// for the admissibility_reason receipt field.
func fixupScopeUsed(id Identity) string {
	if hasScope(id, "write:fixups") {
		return "write:fixups"
	}
	if hasScope(id, "write:stages") {
		return "write:stages"
	}
	return "session"
}
