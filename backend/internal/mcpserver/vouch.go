package mcpserver

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// VouchCommitInput is the fishhawk_vouch_commit tool's input schema
// (ADR-035 remediation, #1044). Mirrors
// `POST /v0/runs/{run_id}/vouch-commit`. Both sha and reason are required
// — the vouch is an audited operator declaration.
type VouchCommitInput struct {
	RunID  string `json:"run_id" jsonschema:"the Fishhawk run UUID whose branch carries the commit being vouched; resolved like the other run-keyed verbs"`
	SHA    string `json:"sha" jsonschema:"the FULL commit SHA (40 hex, or 64 for a SHA-256 repository) on the run branch to declare as run-authored lineage; an abbreviated sha is refused (expand it with git rev-parse)"`
	Reason string `json:"reason" jsonschema:"required operator rationale — why this foreign commit is legitimate run-authored lineage; recorded verbatim on the operator_commit_vouched audit entry"`
}

// VouchCommitOutput surfaces the recorded declaration.
type VouchCommitOutput struct {
	Result VouchCommitResult `json:"result"`
	// ApprovalNote is the constant vouchApprovalNote on every successful vouch
	// (E106.28 / #5213, rules 3 and 5). MCP-side only: the backend result is
	// unchanged.
	ApprovalNote string `json:"approval_note" jsonschema:"set on every successful vouch to one constant: if this pull request is headed for merge, the vouched commit moves its head, so CI restarts and, where the repository's branch protection dismisses stale approvals, the existing approval is dismissed. Reread fishhawk_get_gate_view for fixup_warning and fixup_routes. Queued or running fix-ups can move the head. Wait for any fix-up to settle, refresh and verify the PR head, then recheck the gate. Re-approve the vouched head only if still current and checks are green, then call fishhawk_merge_run (order: push, vouch, checks green, approve, merge). A vouch also serves a fix-up head advance, so the note does not apply to a run that is not headed for merge"`
}

// vouchApprovalNote is the one constant every successful vouch carries as
// approval_note. Its wording is conditional ("if this pull request is headed
// for merge") because a vouch also serves fix-up head advance, where no
// approval is involved; the handler does not read the run to decide.
const vouchApprovalNote = "If this pull request is headed for merge, the vouched commit moves its head: CI restarts and, where the repository's branch protection dismisses stale approvals, the existing approval is dismissed. " + fixupPreApprovalAdvice + "Re-approve the vouched head only if it is still current and checks are green at it, then call fishhawk_merge_run (fishhawk_merge_run answers forge_approval_required on an approval-gated run until you do). The waste-free order is push, vouch, wait for checks green, approve, merge."

// registerVouchCommit wires the fishhawk_vouch_commit tool (ADR-035
// remediation, #1044).
//
// Auth: operator-only write tool — the backend requires write:stages and
// rejects any run-bound agent token outright (403 run_token_forbidden),
// preserving the ADR-035 sole-writer invariant.
func registerVouchCommit(srv *mcp.Server, resolver *runResolver) {
	mcp.AddTool(srv, &mcp.Tool{
		Name: "fishhawk_vouch_commit",
		Description: strings.TrimSpace(`
Operator-gated ADR-035 provenance path: declare a foreign commit on a run
branch to be run-authored lineage so the branch-lineage check stops
wedging the run it fixed (#1044).

Use this when an operator's mechanical remediation commit (e.g. a
sync-schemas / formatter output) was pushed onto a run branch — typically a
decomposition fan-out branch whose children are all terminal with zero open
concerns — so no loop-native remediation (fix-up, child redrive) can route
it, and the lineage check is therefore flagging it as foreign and blocking
the merge reconciler. The vouch:

  - records an operator_commit_vouched audit entry (operator-authored,
    distinct from agent pushes);
  - unions the vouched SHA into the run's reported-head ledger on the run's
    own chain AND its decomposition children, so the commit attributes
    cleanly and the merge reconciler can resolve the run.

Distinct from fishhawk_reset_run_branch: reset DROPS an on-top foreign
commit; vouch KEEPS the operator commit and attributes it. Use vouch when
the commit is a legitimate remediation you want to retain.

The declaration alone does not prove the commit is on the branch. An
unvouched foreign commit still fails category-B at the report boundary
and blocks merge resolution.

The backend can re-post fishhawk_audit_complete only at the run's own
live PR head (#3129). A mismatch or unresolvable head skips publication.
The warning names both SHAs or the resolution failure.

Vouching while the acceptance stage is still running re-posts the check as
pending (the stage is not terminal). You do not need to re-vouch: when the
acceptance verdict ships, the backend re-posts the check at the run's live
pull-request head (#5217), and it heals only once the stage has settled.

The sha MUST be the FULL commit id (40 hex, or 64 for a SHA-256 repository;
upper-case is accepted and recorded lowercase). An ABBREVIATED sha is REFUSED
before anything is recorded (#4435): fishhawk_audit_complete matches the PR
head against the recorded vouches by full sha and never by prefix, so a
recorded abbreviation would never clear foreign_commit. Expand it with
git rev-parse <abbreviated-sha>.

Inputs:
  - run_id : the run whose branch carries the commit.
  - sha    : the FULL commit SHA to vouch.
  - reason : required operator rationale, recorded on the audit entry.

APPROVAL AND ORDER. The commit you vouch was pushed to the run's pull request,
so the push moves the PR head: CI restarts and, where the repository's branch
protection dismisses stale approvals, the existing PR approval is dismissed.
If this pull request is headed for merge, follow the gate checklist.
` + fixupPreApprovalAdvice + `
For a dismissed approval, fishhawk_get_gate_view merge_readiness reports
approval_dismissed (with dismissing_cause vouch_commit), and fishhawk_merge_run answers
forge_approval_required on an approval-gated run until you re-approve the
vouched head. The waste-free order is: push, vouch, wait for checks green at the
vouched head, approve, then fishhawk_merge_run. Every successful vouch carries
this as approval_note, one constant worded for a pull request headed for merge:
a vouch also serves a fix-up head advance, and the note does not apply to a run
that is not headed for merge.

CONSOLIDATED BRANCHES (#5215). Do not hand-push a union merge of slice
branches onto a decomposed parent's consolidated branch and vouch it. A
vouched head that brings in no base commit takes the vouch exemption, which
the merge gate checks before its fan-in rule, so it asks for no fan-in verify
at that head. The vouch itself starts no review round and dispatches no
acceptance stage, so the merged tree reaches the merge gate unverified,
unreviewed and unaccepted. Route slice work through the loop instead: re-drive
or resume the child, or run fishhawk_fixup_stage on the parent.

Returns the recorded declaration (run_id, vouched_sha, reason) plus two
independent outcomes. A 200 means the declaration is durable.

RECORDED HEAD ADVANCE (#4856, #5951). The five-second probe checks a
fast-forward from recorded P to distinct live PR head V. Both seeded walks
must agree. Normally every intermediate must be a reported push, clean
recorded merge, fan-in merge or earlier verified vouch. A membership-only
vouch cannot close a gap. An intermediate can only be verified while live.

HAND BASE MERGE. Only a decomposed parent's system fan-in can independently
name the base for a gap (slices_integrated or integration_commit_recorded
with kind=base_fold). V must have exactly the ordered parents [P, B].
The second parent B must occur in P...V. The tracked URL path fixes the
repository and PR number. Both reads of the same tracked PR must match V,
the head repository, consolidated branch and target including case.
The server pins current base tip T, proves B and every gap in P...T and
rechecks T. Never infer ancestry from missing history or the PR target.
Incomplete evidence, a retarget or a forward comparison of 250 or more
commits can prevent advancement even for a legitimate merge. Standalone
runs have no fallback.

Prefer fishhawk_rebase_run_branch for future updates. Resolve conflicts
manually and vouch only if the bounded resolution pass was refused or
could not start. For a legitimate consolidated base merge already pushed,
follow these steps.
  1. Pause writes. Read fishhawk_get_gate_view, wait for delegated fix-ups
     to settle, refresh the gate and confirm P and live V. Inspect the exact
     tree for arbitrary edits and conflict resolutions. Vouch V before
     another push or server rebase.
  2. Require recorded_head_advanced=true for V and the matching
     operator_commit_vouched row with prior_head_sha=P, vouched_sha=V and
     head_advance_verified=true. Confirm the recorded head. The gate view
     alone cannot confirm the edge. The pair binds only the observed P and V.
     Acceptance and fix-up can follow it from P through later clean rebases.
     Fan-in alone seeds only acceptance. If V is already recorded, check
     the original response and row.
  3. If recorded_head_advanced=false, read recorded_head_advance_note.
     Retry proof only after transient recovery at unchanged P and V.
     On missing proof, a suspect stamp, disagreement, foreign history
     or any head change, hold dispatch, approval and merge. Preserve
     evidence and escalate for reviewed recovery or a fresh run. Reset can
     refuse an attributed tip. Later vouches and rebases cannot repair
     missed edges or past pins or revoke a stamp.

Check audit_check_republished separately. With a publisher, every fallback
or unverified probe requires a fresh live head read after append. Inspect
audit_check_republish_warning on failure. Retry a failed post only at the
same confirmed, authorized live V, even if the edge already exists.
Without a publisher, expect false with no warning.

Only after confirming the edge, use an up-to-date rebase to request
verification. Require applicable ADR-090 D8 Amendment 1 and ADR-093 queue
passes for the actual candidate SHA. Stop if the head changes. The voucher
is a change author and the vouch breaks ADR-112 approval carry-forward.
After green checks, recheck the gate and head and obtain fresh independent
approval before merge.

Tool errors:
  - invalid UUID (caught before the HTTP hop)
  - sha that is not a full 40/64-hex commit id (caught before the HTTP hop;
    the backend refuses it too with validation_failed, 400)
  - validation_failed (empty sha or reason, 400)
  - run_token_forbidden (a run-bound agent token attempted the vouch, 403)
  - insufficient_scope (token lacks write:stages, 403)
  - run_not_found (404)
  - vouch_unconfigured (run/audit repositories not wired, 503)
`),
	}, resolver.vouchCommit)
}

// vouchCommit is the tool handler. It validates run_id/sha/reason locally
// (a fast fail before the HTTP hop) and delegates the auth + audit append
// + ledger union to the backend (server/vouch.go).
func (r *runResolver) vouchCommit(ctx context.Context, _ *mcp.CallToolRequest, in VouchCommitInput) (*mcp.CallToolResult, VouchCommitOutput, error) {
	runID, err := uuid.Parse(in.RunID)
	if err != nil {
		return nil, VouchCommitOutput{}, fmt.Errorf("run_id %q is not a valid UUID: %w", in.RunID, err)
	}
	sha := strings.TrimSpace(in.SHA)
	if sha == "" {
		return nil, VouchCommitOutput{}, fmt.Errorf("sha is required: name the commit to vouch as run-authored lineage")
	}
	if strings.TrimSpace(in.Reason) == "" {
		return nil, VouchCommitOutput{}, fmt.Errorf("reason is required: the vouch is an audited operator declaration")
	}
	if !isFullObjectName(sha) {
		return nil, VouchCommitOutput{}, fmt.Errorf("sha %q is not a full commit id: it must be 40 hex characters (64 for a SHA-256 repository); an abbreviated sha is refused because fishhawk_audit_complete matches the pull-request head by full sha and never by prefix — expand it with `git rev-parse <abbreviated-sha>`", sha)
	}
	res, err := r.api.VouchCommit(ctx, runID, sha, strings.TrimSpace(in.Reason))
	if err != nil {
		return nil, VouchCommitOutput{}, fmt.Errorf("vouch commit: %w", err)
	}
	return nil, VouchCommitOutput{Result: *res, ApprovalNote: vouchApprovalNote}, nil
}

// isFullObjectName reports whether s is a full git object name: exactly 40
// (SHA-1) or 64 (SHA-256) hex characters, case-insensitive. It mirrors the
// backend's isDeployCommitSHA predicate (package server, which this package
// cannot import) purely as a fast fail before the HTTP hop; the backend
// refusal is authoritative, so drift here can only reject early or defer to
// the backend, never admit an abbreviated sha into the record.
func isFullObjectName(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, c := range s {
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'f', c >= 'A' && c <= 'F':
		default:
			return false
		}
	}
	return true
}
