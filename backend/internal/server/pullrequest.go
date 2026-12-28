package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	auditdb "github.com/kuhlman-labs/fishhawk/backend/internal/audit/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	"github.com/kuhlman-labs/fishhawk/backend/internal/prompt"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/signing"
	"github.com/kuhlman-labs/fishhawk/redaction"
)

// maxPullRequestBundleBytes caps the request body. PR artifacts are
// small structured JSON (a handful of fields, no embedded diff), so
// 32 KB is well above any realistic payload and well below trace's
// 64 MiB cap.
const maxPullRequestBundleBytes = 32 * 1024

// CategoryScopeFilesExempted is the supplemental post-seal audit row the
// success pull-request handler writes on a base-rebase re-invoke ship (#1218):
// the re-invoked agent's freshly-validated scope self-exemptions were reloaded
// AFTER the trace bundle (which folds the FIRST attempt's exemptions into its
// own scope_files_exempted gate_evidence event) already sealed and shipped under
// #742 forward gating, so this row re-surfaces the re-invoke exemption delta the
// sealed bundle could not carry. Payload carries {run_id, stage_id,
// exemptions:[{path, reason}], origin:"base_rebase_reinvoke", auth_method} — the
// origin marker distinguishes it from the bundle-sealed first-attempt event. NOT
// an issue-comment surface: it has no Notifier method and nothing in
// `issuecomment` posts it; see docs/issue-comment-surfaces.md.
const CategoryScopeFilesExempted = "scope_files_exempted"

// pullRequestBody is the wire shape the runner POSTs. Required
// fields are validated structurally below — there's no JSON Schema
// for v0; v1+ can graduate this to `pull_request_v1.schema.json`.
// prBodyFallbackReasons is the closed set of pr_body_fallback_reason values
// this backend recognizes. MIRRORED from the runner's prBodyReason constants
// (runner/cmd/fishhawk-runner/main.go) — the runner is a separate Go module and
// cannot be imported (the #1774/#2501 mirrored-literal pattern). The shared
// testdata/wire goldens are what make a drift fail a test rather than ship.
//
// "unknown" is a member because it is what this backend RECORDS for a
// non-member, so the recorded set is closed even though the accepted set is not.
var prBodyFallbackReasons = map[string]struct{}{
	"handoff_absent":     {},
	"handoff_unreadable": {},
	"empty_file":         {},
	"empty_title":        {},
	"body_absent":        {},
	"unknown":            {},
}

// normalizePRBodyFallbackReason maps the wire value onto the recorded set: ""
// for absent, the value itself when recognized, "unknown" for anything else.
//
// FAIL-OPEN BY DESIGN. A pull-request artifact arrives AFTER the pull request
// already exists on the forge, so rejecting it 400 over an advisory diagnostic
// would strand the stage in `running` — the failure this field's declaration
// exists to prevent. Normalizing loses fidelity across a runner/backend version
// skew (a sixth runner reason collapses to "unknown"), which is the right trade
// against echoing an arbitrary agent-adjacent string into an append-only chained
// audit log; an operator reading "unknown" should check the runner version.
func normalizePRBodyFallbackReason(v string) string {
	if v == "" {
		return ""
	}
	if _, ok := prBodyFallbackReasons[v]; ok {
		return v
	}
	return "unknown"
}

// Patch-coverage outcomes (#5825, ADR-157 D2(b)): the closed set a
// pull_request_opened, fixup_pushed or executed merge_candidate_verified row
// records as patch_coverage_outcome. The runner reads it from the
// nonce-attested `fishhawk-verify-patchcov-attest` line of the deciding full
// verify (runner/cmd/fishhawk-runner/verifypatchcov.go).
const (
	patchCoverageOutcomePassed        = "passed"
	patchCoverageOutcomeNotApplicable = "not_applicable"
	patchCoverageOutcomeSkipped       = "skipped"
	patchCoverageOutcomeFailed        = "failed"
)

// normalizePatchCoverageOutcome maps the wire value onto the recorded set: ""
// for absent (the key is then omitted from the row, so an old runner's report
// stays byte-identical), the value itself when it is in the closed set, and
// skipped for anything else.
//
// FAIL CLOSED, NEVER REJECTED. An unrecognized value is recorded as skipped,
// the outcome ADR-157 D2(b) never accepts, so a runner/backend skew can only
// cost a local merge-candidate pass, never satisfy the gate. It is not a 400:
// the success report arrives AFTER the pull request exists on the forge, and
// rejecting it over this field would strand the stage in `running`.
func normalizePatchCoverageOutcome(v string) string {
	switch v {
	case "":
		return ""
	case patchCoverageOutcomePassed, patchCoverageOutcomeNotApplicable,
		patchCoverageOutcomeSkipped, patchCoverageOutcomeFailed:
		return v
	}
	return patchCoverageOutcomeSkipped
}

// stampPatchCoverageOutcome records the normalized outcome on an audit row's
// fields, leaving the key OFF when the report carried none.
func stampPatchCoverageOutcome(fields map[string]any, v string) {
	if o := normalizePatchCoverageOutcome(v); o != "" {
		fields["patch_coverage_outcome"] = o
	}
}

type pullRequestBody struct {
	requestBytes      int    // authenticated envelope size for held-text fitting
	PRNumber          int    `json:"pr_number"`
	PRURL             string `json:"pr_url"`
	Branch            string `json:"branch"`
	HeadSHA           string `json:"head_sha"`
	BaseSHA           string `json:"base_sha"`
	Title             string `json:"title"`
	Body              string `json:"body,omitempty"`
	FilesChangedCount int    `json:"files_changed_count"`

	// PRBodyFallbackReason names WHY the shipped PR body is not the
	// agent-composed one (#3012) — handoff_absent, handoff_unreadable,
	// empty_file, empty_title or body_absent. It must be DECLARED here, not
	// merely tolerated: the handler decodes with DisallowUnknownFields, so an
	// undeclared runner key is a 400 AFTER the real pull request already exists
	// on the forge — the #2562/#2563 stranding shape, strictly worse than the
	// diagnostic it carries.
	//
	// OPTIONAL and absent on every composed ship (the runner omits the key
	// entirely), so every pre-#3012 body, content hash and signature is
	// byte-identical. Advisory only: normalizePRBodyFallbackReason maps an
	// unrecognized value to "unknown" and validate() never rejects on it.
	PRBodyFallbackReason string `json:"pr_body_fallback_reason,omitempty"`

	// ResumeKind DISCRIMINATES the checkpoint an Outcome=="failed" report carries
	// (E45.86 / #3621). It MUST be declared here, not merely tolerated: the
	// handler decodes with DisallowUnknownFields, so an undeclared runner key is
	// a 400 AFTER the push already failed — the #2562/#2563 stranding shape.
	//
	// Four values, and only the three non-empty ones are ever emitted:
	//   - ABSENT (the legacy value) — no checkpoint, or the #2169 PR-OPEN one.
	//     Recorded exactly as before, so every pre-#3621 payload is byte-identical.
	//   - "push" — the gate-verified commit exists LOCALLY and was never
	//     published. Recorded under its OWN audit category
	//     (CategoryPushResumeCheckpoint) and DELIBERATELY NOT as this entry's
	//     push_checkpoint, so a reverted backend's resolver — which knows only
	//     pull_request_failed — cannot read it as a pr_open checkpoint and send a
	//     retry to open a PR on a branch that was never pushed.
	//   - "push_discarded" — a preserved push checkpoint was PERMANENTLY refused
	//     at consume time. No checkpoint is recorded; a verified_tree_discarded
	//     row accounts for the tree being thrown away.
	//   - "reverify" (E83.80 / #4190) — the agent succeeded but the committed
	//     verify gate failed category C; the head names the runner's pinned
	//     `fishhawk verify wip` commit and the base its parent. Recorded under
	//     its OWN category (CategoryVerifyResumeCheckpoint) for the same
	//     rollback property as "push", and WITHOUT a verified tree: the held
	//     tree is the one that failed verify.
	//
	// Deliberately NOT enforced in validate(): a 400 there would strand the
	// implement stage in `running`. An unrecognized value instead records NO
	// checkpoint of any kind — the retry fails safe to a full agent re-run.
	// It cannot be laundered onto the legacy pull_request_failed payload, which
	// carries no kind discriminator and would be served as pr_open.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag (resume_kind) MUST stay
	// byte-identical to the runner's upload.pullRequestFailureBody.ResumeKind.
	ResumeKind string `json:"resume_kind,omitempty"`

	// Outcome, Category, and Reason form the optional failure-report
	// variant (#742). When Outcome=="failed" the body is a runner-reported
	// commit/push/PR-open failure — no PR was opened, so the PR fields above
	// are absent. The handler then fails the implement stage its trace gate
	// left in `running` (category C is retryable, B parks for re-scope)
	// instead of creating a PR artifact, so the run never strands at
	// review:awaiting_approval with a null PR.
	//
	// A "failed" report MAY additionally carry the PR-open checkpoint (#2169) on
	// the already-declared Branch / HeadSHA / BaseSHA / VerifiedTreeSHA fields
	// above: the coordinates of a gate-verified commit CommitAndPush already
	// pushed before the failure (a PR-open or artifact-ship failure). No new
	// decode field is needed — the runner simply populates the existing ones —
	// and failPullRequestStage records them as the pull_request_failed payload's
	// push_checkpoint so a retry_stage can resume the PR open with no agent
	// re-run. All four stay absent on a PRE-push failure.
	//
	// When Outcome=="pushed" the body is a decomposed-child push-success
	// report (#771): the child committed + pushed onto the shared parent
	// branch but opened no PR (the parent run opens one consolidated PR after
	// all children settle, per ADR-032). The PR fields (pr_number/pr_url) are
	// absent; branch/head_sha/base_sha carry the pushed commit. The handler
	// drives the child stage's terminal transition its push_to_shared_branch
	// trace gate left in `running` without creating a PR artifact. It may
	// carry the optional Body (#5192): the slice agent's footer-free PR text,
	// persisted (bounded to orchestrator.MaxChildPushedPRBodyBytes) as pr_body
	// on the child_pushed entry and spliced into the consolidated PR body.
	// Absent stays absent; no validate() rule, since a 400 would strand the
	// child stage in `running` over optional text.
	//
	// When Outcome=="fixup_pushed" the body is a fix-up re-dispatch
	// push-success report (#794): the fix-up committed + pushed onto the
	// EXISTING PR branch (no new PR — the open PR already tracks the branch).
	// The PR fields are absent; branch/head_sha/base_sha carry the pushed
	// commit. The handler drives the fix-up stage's terminal transition its
	// push_fixup trace gate left in `running` without creating a PR artifact.
	//
	// When Outcome=="fixup_no_changes" the body is a fix-up re-dispatch that
	// produced NO changes (#856): the fix-up pass committed nothing, so no new
	// commit landed on the EXISTING PR branch (head_sha is absent — the branch
	// tip is unchanged). branch/base_sha pin the unchanged tip. The handler
	// drives the fix-up stage's terminal transition its push_fixup trace gate
	// left in `running` and re-parks the review gate, without creating a PR
	// artifact — otherwise the stage hangs in `running` until the SLA watchdog.
	//
	// On the success body Outcome is empty and the PR fields are required.
	// These are declared directly on the struct (with omitempty) so the
	// handler's DisallowUnknownFields decoder accepts ALL shapes without a
	// separate discriminator struct.
	Outcome  string `json:"outcome,omitempty"`
	Category string `json:"category,omitempty"`
	Reason   string `json:"reason,omitempty"`

	// VerifiedTreeSHA and MissingPaths form the scope-completeness park
	// report variant (#1231), present only when Outcome=="scope_park".
	// The runner's committed-tree gate's ONLY failure was the
	// scope-completeness "missing declared scope file(s)" check; it
	// pushed the gate-verified commit to the run branch (branch/head_sha,
	// no PR) and reports the tree it verified plus the declared scope.files
	// the agent never touched. The handler records a ScopeCompletenessPark
	// and parks the implement stage in awaiting_scope_decision for an
	// operator exempt-or-fail decision — no PR artifact.
	//
	// These mirror run.ScopeCompletenessPark's wire tags byte-for-byte and
	// the runner's park-report upload struct (runner/internal/upload —
	// sibling slice), the established ScopeExemption duplication pattern.
	// The runner omits MissingPaths on every other variant. VerifiedTreeSHA
	// additionally rides the failed variant's #2169 push checkpoint and, since
	// #3655, the SUCCESS variant (the gate-certified tree the ship pushed,
	// omitted when no verify gate ran) — where recordReviewHeadMismatch
	// compares it against the implement-review round's recorded tree.
	VerifiedTreeSHA string   `json:"verified_tree_sha,omitempty"`
	MissingPaths    []string `json:"missing_paths,omitempty"`

	// VerifiedChangeID is the SUCCESS variant's PUSHED-CHANGE identity (#3665):
	// the `git patch-id --stable` sum over the diff the pushed commit introduces
	// against its OWN parent, computed by the runner's openPRAndShipArtifact.
	// recordReviewHeadMismatch compares it against the change the
	// implement-review round judged — replacing the #3655 whole-TREE comparison,
	// which false-positived on every routine commit-time base advance (the same
	// change re-staged onto a different tree). The runner omits the key on every
	// other variant and whenever it cannot produce an id, so those bodies stay
	// byte-identical and an absent value is read as undecidable (no row).
	VerifiedChangeID string `json:"verified_change_id,omitempty"`

	// UnsatisfiedAssertions is the SECOND scope_park shortfall class (#2501):
	// the operator-declared binding assertions (#1171) the held commit did not
	// satisfy. Exactly one of MissingPaths / UnsatisfiedAssertions is present on
	// a park report — a compound failure never parks, it keeps the runner's
	// category-B abort. Declared here (with omitempty) so the
	// DisallowUnknownFields decoder ACCEPTS the assertion-class body at all; the
	// runner omits it on every other variant so those bodies stay byte-identical.
	// The json tags (type/path/literal) mirror run.UnsatisfiedAssertion and the
	// runner's upload.BindingAssertionReport byte-for-byte.
	UnsatisfiedAssertions []unsatisfiedAssertion `json:"unsatisfied_assertions,omitempty"`

	// BuildRequiredPaths is the THIRD scope_park shortfall class (#2548): the
	// scope-EXCLUDED paths a DECOMPOSED CHILD's committed tree needed to build,
	// i.e. the files a sibling slice owns that the decomposition boundary cut
	// away. Exactly one of MissingPaths / UnsatisfiedAssertions /
	// BuildRequiredPaths is present on a park report — a compound failure never
	// parks, it keeps the runner's category-B abort. Declared here (with
	// omitempty) so the DisallowUnknownFields decoder ACCEPTS the build-required
	// body at all; the runner omits it on every other variant so those bodies
	// stay byte-identical. Tag mirrors run.ScopeCompletenessPark and the runner's
	// upload.pullRequestScopeParkBody byte-for-byte.
	BuildRequiredPaths []string `json:"build_required_paths,omitempty"`

	// ApplyPath is the near-deterministic fix-up apply provenance (#1165/#1213),
	// present only on the Outcome=="fixup_pushed" report: "applied" (a clean
	// git-apply of every routed concern's suggested_patch, no agent), "agent"
	// (no apply-list served / agent re-derived), "apply_failed_fellback" (an
	// apply-list was served, the apply or its verify gate failed, the worktree
	// reset cleanly, and the agent re-derived). succeedFixupPushStage records it
	// onto the fixup_pushed audit entry so an operator can see whether the fix-up
	// collapsed to deterministic apply or fell back to the agent. Declared here
	// (with omitempty) so the DisallowUnknownFields decoder accepts the
	// fixup_pushed body that carries it; the runner omits it on every other
	// variant, so the field stays absent there.
	ApplyPath string `json:"apply_path,omitempty"`

	// SupplementalScopeExemptions is the base-rebase re-invoke exemption delta
	// (#1218), present ONLY on a success ship that followed a base-rebase
	// re-invoke. On that path the runner reloads the re-invoked agent's
	// freshly-validated scope self-exemptions AFTER the trace bundle (and its
	// scope_files_exempted gate_evidence event) already sealed and shipped under
	// #742 forward gating, so any exemption the final scope-completeness gate
	// honored that the sealed event did not carry is invisible to the audit/
	// review. The runner computes that delta and rides it here; the success
	// handler re-emits it as a supplemental scope_files_exempted audit row (the
	// visibility surface for the re-invoke branch). Optional + omitempty: absent
	// on the first ship and every non-re-invoke ship, so the
	// DisallowUnknownFields decoder accepts those byte-identical bodies. The json
	// tags (path/reason) on scopeExemption match the runner's
	// scopeExemptionEvidence marshal — the cross-boundary seam.
	SupplementalScopeExemptions []scopeExemption `json:"supplemental_scope_exemptions,omitempty"`

	// ReviewObligation is a required supplemental review's recovery state
	// (ADR-140 (#5047) D9), present on a failure or scope_park report from a runner
	// the backend advertised the capability to. Absent, null and empty are three
	// states (reviewObligationKnowledge). Declared here so the
	// DisallowUnknownFields decoder accepts the body; an absent key keeps every
	// older report byte-identical.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag MUST stay byte-identical to the
	// runner's upload.pullRequestFailureBody and upload.pullRequestScopeParkBody
	// ReviewObligation fields.
	ReviewObligation *reviewObligation `json:"review_obligation,omitempty"`

	// ScenarioIDs and RetiredScenarios form the acceptance-stage scenario-corpus
	// report variants (E72.4 / #3328). Outcome=="acceptance_scenarios_pushed":
	// the acceptance runner committed + pushed its scenario-corpus commit
	// (new scenarios and/or the merged retirement ledger) to the run branch —
	// branch/head_sha/base_sha carry the commit, ScenarioIDs the persisted
	// scenario ids, RetiredScenarios the FULL served retirement entries merged
	// into retired.yaml. Outcome=="acceptance_scenario_retirement_dropped": the
	// runner exited after the prompt fetch on a path that pushed no ledger
	// commit while served retirements existed — RetiredScenarios carries the
	// dropped entries and Reason names the exit path; no head fields. Both are
	// accepted ONLY on an acceptance stage, transition nothing, and never
	// re-open the settled verdict. Declared here (with omitempty) so the
	// DisallowUnknownFields decoder accepts them; absent on every other variant.
	// The retired element tags mirror runner/internal/scenario.RetiredEntry.
	ScenarioIDs      []string               `json:"scenario_ids,omitempty"`
	RetiredScenarios []retiredScenarioEntry `json:"retired,omitempty"`

	// PersistOutcome and PushAttempted form the acceptance-stage not-pushed
	// persist report (#5307), present only when
	// Outcome=="acceptance_scenarios_not_pushed": the runner's NON-push persist
	// outcome (persist_skipped | persist_refused | persist_failed) and whether
	// its PushCommittedBranch call ran and errored, so the push may have
	// landed (only with persist_failed). Reason carries the runner-redacted
	// persist reason (UNTRUSTED: agent-choosable file names and git stderr,
	// re-stripped, re-redacted and re-bounded here) and Branch the run branch.
	// Declared here (with omitempty) so the DisallowUnknownFields decoder
	// accepts the body; absent on every other variant.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tags MUST stay byte-identical to the
	// runner's upload.pullRequestAcceptanceScenariosNotPushedBody (the
	// ship_acceptance_scenarios_not_pushed pair in backend/internal/wirecontract).
	PersistOutcome string `json:"persist_outcome,omitempty"`
	// CROSS-MODULE WIRE CONTRACT: see PersistOutcome.
	PushAttempted bool `json:"push_attempted,omitempty"`

	// MergeCandidateResult, MergeCandidateReason and MergeCandidateOutputTail
	// form the verify-only merge-candidate pass report (ADR-090 D3 / #4018),
	// present only when Outcome=="merge_candidate_verified": the result
	// (passed | failed | not_executed), why the pass reached no verdict, and the
	// verify output's tail. branch/head_sha carry the verified run-branch tip;
	// there is no base_sha and no PR (the pass pushed nothing). The tail is
	// runner-redacted, re-bounded server-side and UNTRUSTED: it is recorded as
	// data and is never embedded in a routed fix-up CONCERN (ADR-090 D6).
	// Declared here (with omitempty) so the DisallowUnknownFields decoder
	// accepts the body; absent on every other variant.
	//
	// MergeCandidateFailures and MergeCandidateFailureSummary (#4250) carry a
	// non-passed pass's failure evidence from the WHOLE output: the
	// failure-signal excerpt (every go-test failure-signal line with context,
	// runner-redacted, head-bounded, re-bounded server-side, UNTRUSTED) and the
	// parsed failing package / test / build-failed names. Both are recorded on
	// the merge_candidate_verified row (failures / failure_summary) under the
	// same output_untrusted framing; an older runner omits both.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tags MUST stay byte-identical to the
	// runner's upload.pullRequestMergeCandidateBody (the ship_merge_candidate
	// pair in backend/internal/wirecontract).
	MergeCandidateResult         string                        `json:"merge_candidate_result,omitempty"`
	MergeCandidateReason         string                        `json:"merge_candidate_reason,omitempty"`
	MergeCandidateOutputTail     string                        `json:"merge_candidate_output_tail,omitempty"`
	MergeCandidateFailures       string                        `json:"merge_candidate_failures,omitempty"`
	MergeCandidateFailureSummary *mergeCandidateFailureSummary `json:"merge_candidate_failure_summary,omitempty"`
	// MergeCandidateCandidateID and MergeCandidateDiffBaseSHA are the train
	// anchors (ADR-150 D3, #5647) a train pass ships on every report: the
	// served candidate identity and diff base. A report whose anchors are
	// missing, differ from the live trigger's, or appear on a depth-1 pass is
	// recorded not_executed (train_anchor_missing / train_anchor_mismatch), so
	// no verdict binds. Absent on a depth-1 report.
	MergeCandidateCandidateID string `json:"merge_candidate_candidate_id,omitempty"`
	MergeCandidateDiffBaseSHA string `json:"merge_candidate_diff_base_sha,omitempty"`

	// The six conflict-resolution SUMMARY fields (#4795), present only on a
	// conflict_resolution_pushed report from a runner the backend advertised
	// conflict_resolution_summary to: the conflicted paths the pass resolved
	// (capped server-side at 200, setting the truncated flag), the merge
	// commit's remerge-diff, and a reason/detail when the patch is absent.
	// validateConflictResolutionSummary bounds them; the patch is secret-scanned
	// raw, stored REDACTED as a conflict_resolution_diff artifact, and never
	// reaches the audit row or a log line. A pre-change runner sends none of
	// them and is admitted exactly as before.
	//
	// CROSS-MODULE WIRE CONTRACT: each json tag MUST stay byte-identical to
	// the runner's upload.pullRequestChildPushBody field of the same name (the
	// ship_child_push pair in backend/internal/wirecontract).
	ResolvedPaths []string `json:"resolved_paths,omitempty"`
	// CROSS-MODULE WIRE CONTRACT: see ResolvedPaths.
	ResolvedPathsTruncated bool `json:"resolved_paths_truncated,omitempty"`
	// CROSS-MODULE WIRE CONTRACT: see ResolvedPaths.
	ResolutionPatch string `json:"resolution_patch,omitempty"`
	// CROSS-MODULE WIRE CONTRACT: see ResolvedPaths.
	ResolutionPatchTruncated bool `json:"resolution_patch_truncated,omitempty"`
	// CROSS-MODULE WIRE CONTRACT: see ResolvedPaths.
	ResolutionPatchUnavailableReason string `json:"resolution_patch_unavailable_reason,omitempty"`
	// CROSS-MODULE WIRE CONTRACT: see ResolvedPaths.
	ResolutionPatchUnavailableDetail string `json:"resolution_patch_unavailable_detail,omitempty"`

	// PendingAmendmentIDs, CheckpointRef and CheckpointSHA form the
	// amendment-pending park report (#5412), present only when
	// Outcome=="amendment_park": the implement agent phase ended with a
	// mid-stage scope amendment still pending, the runner skipped the committed
	// gates and shipped a flagged trace, and now asks the backend to park the
	// stage in awaiting_scope_decision instead of failing it. PendingAmendmentIDs
	// is the RUNNER's view, recorded only as reported_amendment_ids: the parked
	// set is re-derived from the database (parkAmendmentPendingStage).
	// CheckpointRef/CheckpointSHA name the runner's fail-open pin of the parked
	// working tree; both are optional but, when present, must be a 40-hex object
	// id and exactly refs/fishhawk/checkpoints/<run>/<stage>-amendment-park-<n>.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tags MUST stay byte-identical to the
	// runner's upload.pullRequestAmendmentParkBody (the ship_amendment_park pair
	// in backend/internal/wirecontract; testdata/wire/amendment_park_report.json).
	PendingAmendmentIDs []string `json:"pending_amendment_ids,omitempty"`
	// CROSS-MODULE WIRE CONTRACT: see PendingAmendmentIDs.
	CheckpointRef string `json:"checkpoint_ref,omitempty"`
	// CROSS-MODULE WIRE CONTRACT: see PendingAmendmentIDs.
	CheckpointSHA string `json:"checkpoint_sha,omitempty"`

	// PatchCoverageOutcome is the runner's nonce-attested patch-coverage
	// outcome (#5825, ADR-157 D2(b)) of the deciding full verify: passed |
	// not_applicable | skipped | failed. It rides the success PR artifact,
	// the fixup_pushed report and the merge_candidate_verified report, and is
	// sent only by a runner the prompt response advertised
	// supports_patch_coverage_outcome to, so an older runner's body is
	// byte-identical. It must be DECLARED here: the handler decodes with
	// DisallowUnknownFields. normalizePatchCoverageOutcome records an
	// unrecognized value as skipped; validate() never rejects on it. It is
	// PRODUCER-ATTESTED (the head tree's own scripts/test printed it), not a
	// backend observation.
	//
	// CROSS-MODULE WIRE CONTRACT: the json tag MUST stay byte-identical to the
	// runner's upload.pullRequestChildPushBody and
	// upload.pullRequestMergeCandidateBody PatchCoverageOutcome fields (the
	// ship_child_push and ship_merge_candidate pairs in
	// backend/internal/wirecontract) and to the success artifact key
	// (testdata/wire/patch_coverage_pr_artifact.json).
	PatchCoverageOutcome string `json:"patch_coverage_outcome,omitempty"`

	// CROSS-MODULE WIRE CONTRACT: flat ADR-174 fields shared by ship_child_push
	// and ship_failure with the server pullRequestBody union.
	PRBodyStatus        string `json:"pr_body_status,omitempty"`
	PRBodyRawBytes      *int   `json:"pr_body_raw_bytes,omitempty"`
	PRBodyCopy          string `json:"pr_body_copy,omitempty"`
	PRBodyPriorStatus   string `json:"pr_body_prior_status,omitempty"`
	PRBodyPriorBytes    *int   `json:"pr_body_prior_bytes,omitempty"`
	PRBodyRunID         string `json:"pr_body_run_id,omitempty"`
	PRBodyStageID       string `json:"pr_body_stage_id,omitempty"`
	PRBodyReportAttempt string `json:"pr_body_report_attempt,omitempty"`
	PRBodyTraceAttempt  string `json:"pr_body_trace_attempt,omitempty"`
	PRBodyBundleSHA256  string `json:"pr_body_bundle_sha256,omitempty"`
	PRBodySHA256        string `json:"pr_body_sha256,omitempty"`
	PRBodyResumed       bool   `json:"pr_body_resumed,omitempty"`
}

// mergeCandidateFailureSummary is the structured failing-name summary of a
// non-passed merge-candidate pass (#4250 approval condition C2): failing
// package import paths, `--- FAIL:` test names, and the packages whose FAIL
// line carried `[build failed]`/`[setup failed]`, parsed by the runner over
// the WHOLE redacted output so the names survive the excerpt's byte budget.
// Lossy is set when any list dropped or cut an entry. Runner-parsed from
// UNTRUSTED output, re-bounded server-side (boundMergeCandidateFailureSummary)
// and stored as the merge_candidate_verified row's failure_summary.
//
// CROSS-MODULE WIRE CONTRACT: the json tags MUST stay byte-identical to the
// runner's upload.MergeCandidateFailureSummary (the
// merge_candidate_failure_summary pair in backend/internal/wirecontract).
type mergeCandidateFailureSummary struct {
	Packages    []string `json:"packages,omitempty"`
	Tests       []string `json:"tests,omitempty"`
	BuildFailed []string `json:"build_failed,omitempty"`
	Lossy       bool     `json:"lossy"`
}

// Acceptance-stage scenario-corpus report outcomes (E72.4 / #3328).
const (
	outcomeAcceptanceScenariosPushed           = "acceptance_scenarios_pushed"
	outcomeAcceptanceScenarioRetirementDropped = "acceptance_scenario_retirement_dropped"
	// outcomeAcceptanceScenariosNotPushed (#5307) MIRRORS the runner's
	// upload.OutcomeAcceptanceScenariosNotPushed. It is NOT a push report:
	// it writes no reported-head row and never reaches
	// refuseUnverifiedReportedHead.
	outcomeAcceptanceScenariosNotPushed = "acceptance_scenarios_not_pushed"
)

// outcomeMergeCandidateVerified is the verify-only merge-candidate pass report
// (ADR-090 D3). It MIRRORS the runner's upload.OutcomeMergeCandidateVerified.
const outcomeMergeCandidateVerified = "merge_candidate_verified"

func (p *pullRequestBody) hasChildHandoff() bool {
	return p.PRBodyStatus != "" || p.PRBodyRawBytes != nil || p.PRBodyCopy != "" ||
		p.PRBodyPriorStatus != "" || p.PRBodyPriorBytes != nil || p.PRBodyResumed ||
		p.PRBodyRunID != "" || p.PRBodyStageID != "" || p.PRBodyReportAttempt != "" ||
		p.PRBodyTraceAttempt != "" || p.PRBodyBundleSHA256 != "" || p.PRBodySHA256 != ""
}

// validate returns a human-readable error if any required field is
// missing. PR upload is irreversible (real PR exists on GitHub by
// the time this fires), so a 400 here means the runner shipped the
// wrong shape — the operator's audit log will need to be reconciled
// by hand.
func (p *pullRequestBody) validate() error {
	// Keep transport-only associations off every other artifact and event.
	if p.Outcome != "pushed" && (p.Outcome != "failed" || p.ResumeKind != resumeKindPush) && p.hasChildHandoff() {
		return errors.New("child PR metadata requires a child push or push checkpoint")
	}
	// The conflict-resolution summary fields (#4795) ride ONLY the
	// conflict_resolution_pushed variant.
	if p.Outcome != "conflict_resolution_pushed" && p.hasConflictResolutionSummaryField() {
		return errors.New("resolved_paths and resolution_* fields are accepted only on a conflict_resolution_pushed outcome")
	}
	// The amendment-park fields (#5412) ride ONLY the amendment_park variant, so
	// no other outcome can be read as carrying a park.
	if p.Outcome != outcomeAmendmentPark &&
		(len(p.PendingAmendmentIDs) > 0 || p.CheckpointRef != "" || p.CheckpointSHA != "") {
		return errors.New("pending_amendment_ids, checkpoint_ref and checkpoint_sha are accepted only on an amendment_park outcome")
	}
	// Amendment-pending park report (#5412): at least one reported pending
	// amendment id, each a UUID. The checkpoint fields are optional (the
	// runner's pin is fail-open); their exact shape is checked against the URL's
	// run and stage ids in parkAmendmentPendingStage.
	if p.Outcome == outcomeAmendmentPark {
		if len(p.PendingAmendmentIDs) == 0 {
			return errors.New("pending_amendment_ids must name at least one amendment for an amendment_park outcome")
		}
		for _, id := range p.PendingAmendmentIDs {
			if _, err := uuid.Parse(id); err != nil {
				return fmt.Errorf("pending_amendment_ids entry %q is not a UUID", id)
			}
		}
		return nil
	}
	// Failure-report variant (#742): no PR was opened, so the PR fields are
	// absent. Require the outcome marker, a valid failure category, and a
	// reason; the PR-field checks below don't apply.
	if p.Outcome == "failed" {
		if p.Category != "B" && p.Category != "C" {
			return fmt.Errorf("category must be \"B\" or \"C\" for a failed outcome, got %q", p.Category)
		}
		if p.Reason == "" {
			return errors.New("reason is required for a failed outcome")
		}
		return nil
	}
	// Child-push success variant (#771): a decomposed child pushed onto the
	// shared parent branch without opening a PR. No pr_number/pr_url; require
	// the shared-branch commit coordinates so the audit entry pins what
	// landed.
	if p.Outcome == "pushed" {
		switch {
		case p.Branch == "":
			return errors.New("branch is required for a pushed outcome")
		case p.HeadSHA == "":
			return errors.New("head_sha is required for a pushed outcome")
		case p.BaseSHA == "":
			return errors.New("base_sha is required for a pushed outcome")
		}
		return nil
	}
	// Fix-up push success variant (#794): a fix-up re-dispatch committed onto
	// the EXISTING PR branch without opening a new PR. Same shape as the
	// child-push "pushed" variant — no pr_number/pr_url; require the
	// existing-branch commit coordinates so the audit entry pins what landed.
	if p.Outcome == "fixup_pushed" {
		switch {
		case p.Branch == "":
			return errors.New("branch is required for a fixup_pushed outcome")
		case p.HeadSHA == "":
			return errors.New("head_sha is required for a fixup_pushed outcome")
		case p.BaseSHA == "":
			return errors.New("base_sha is required for a fixup_pushed outcome")
		}
		return nil
	}
	// Fix-up no-changes variant (#856): a fix-up re-dispatch produced no
	// changes, so no new commit landed on the EXISTING PR branch. No
	// pr_number/pr_url and no head_sha (the branch tip is unchanged); require
	// branch + base_sha so the audit entry pins the unchanged tip.
	if p.Outcome == "fixup_no_changes" {
		switch {
		case p.Branch == "":
			return errors.New("branch is required for a fixup_no_changes outcome")
		case p.BaseSHA == "":
			return errors.New("base_sha is required for a fixup_no_changes outcome")
		}
		return nil
	}
	// Scope-completeness park variant (#1231, second class added by #2501, third
	// by #2548): the implement stage's ONLY committed-tree gate failure was the
	// missing-declared-scope-file check, the binding-assertion check, or — on a
	// decomposed child — the build-required-drift check. The runner pushed the
	// verified commit to the run branch (no PR); require the commit coordinates,
	// the verified tree, and AT LEAST ONE shortfall so the park payload pins
	// exactly what is held. A park carrying NONE is a runner bug, not a
	// legitimate state, so it is still rejected — the control is relaxed to "at
	// least one of the three", not removed.
	if p.Outcome == "scope_park" {
		switch {
		case p.Branch == "":
			return errors.New("branch is required for a scope_park outcome")
		case p.HeadSHA == "":
			return errors.New("head_sha is required for a scope_park outcome")
		case p.BaseSHA == "":
			return errors.New("base_sha is required for a scope_park outcome")
		case p.VerifiedTreeSHA == "":
			return errors.New("verified_tree_sha is required for a scope_park outcome")
		case len(p.MissingPaths) == 0 && len(p.UnsatisfiedAssertions) == 0 && len(p.BuildRequiredPaths) == 0:
			return errors.New("at least one of missing_paths / unsatisfied_assertions / build_required_paths must be non-empty for a scope_park outcome")
		}
		return nil
	}
	// Conflict-resolution push success variant (E64.62 / #3202): a bounded
	// conflict-resolution pass merged the advanced base locally, passed the
	// confinement gate, committed the single merge commit and PUSHED it to the
	// EXISTING PR branch. Same shape as the fixup_pushed variant — no
	// pr_number/pr_url; require the commit coordinates so the audit entry pins
	// what landed. This arm is what makes the pass TERMINAL: without it the
	// closed allow-list below rejects the report, the stage never leaves
	// `running`, and the run strands — precisely the failure the pass exists to
	// remove.
	if p.Outcome == "conflict_resolution_pushed" {
		switch {
		case p.Branch == "":
			return errors.New("branch is required for a conflict_resolution_pushed outcome")
		case p.HeadSHA == "":
			return errors.New("head_sha is required for a conflict_resolution_pushed outcome")
		case p.BaseSHA == "":
			return errors.New("base_sha is required for a conflict_resolution_pushed outcome")
		}
		return p.validateConflictResolutionSummary()
	}
	// Scenario-corpus push report (E72.4 / #3328): require the commit
	// coordinates so the audit entry (a reported-head ledger row) pins what
	// landed.
	if p.Outcome == outcomeAcceptanceScenariosPushed {
		switch {
		case p.Branch == "":
			return errors.New("branch is required for an acceptance_scenarios_pushed outcome")
		case p.HeadSHA == "":
			return errors.New("head_sha is required for an acceptance_scenarios_pushed outcome")
		case p.BaseSHA == "":
			return errors.New("base_sha is required for an acceptance_scenarios_pushed outcome")
		}
		return nil
	}
	// Dropped-retirement report (E72.4 / #3328): no head fields; require the
	// dropped entries and the exit-path reason so the audit row is actionable.
	if p.Outcome == outcomeAcceptanceScenarioRetirementDropped {
		switch {
		case len(p.RetiredScenarios) == 0:
			return errors.New("retired is required (non-empty) for an acceptance_scenario_retirement_dropped outcome")
		case p.Reason == "":
			return errors.New("reason is required for an acceptance_scenario_retirement_dropped outcome")
		}
		return nil
	}
	// Not-pushed persist report (#5307): persist_outcome in the closed non-push
	// set, a non-empty reason, push_attempted only with persist_failed (the
	// only outcome reached after PushCommittedBranch ran), and a branch, when
	// present, that is a plain ref name with nothing the reason strip removes.
	if p.Outcome == outcomeAcceptanceScenariosNotPushed {
		switch {
		case !validNotPushedPersistOutcome(p.PersistOutcome):
			return fmt.Errorf("persist_outcome must be \"persist_skipped\", \"persist_refused\" or \"persist_failed\" for an acceptance_scenarios_not_pushed outcome, got %q", p.PersistOutcome)
		case strings.TrimSpace(p.Reason) == "":
			return errors.New("reason is required for an acceptance_scenarios_not_pushed outcome")
		case p.PushAttempted && p.PersistOutcome != "persist_failed":
			return fmt.Errorf("push_attempted is valid only with persist_outcome \"persist_failed\", got %q", p.PersistOutcome)
		case p.Branch != "" && !validPersistBranch(p.Branch):
			return errors.New("branch must be a valid git branch name (at most 255 bytes, no control, format or separator characters) for an acceptance_scenarios_not_pushed outcome")
		}
		return nil
	}
	// Merge-candidate verify report (ADR-090 D3): require the verified head and
	// a result in the closed set, so the recorded verdict binds to a named head
	// and a typo can never read as a pass.
	if p.Outcome == outcomeMergeCandidateVerified {
		switch {
		case p.Branch == "":
			return errors.New("branch is required for a merge_candidate_verified outcome")
		case p.HeadSHA == "":
			return errors.New("head_sha is required for a merge_candidate_verified outcome")
		case !validMergeCandidateResult(p.MergeCandidateResult):
			return fmt.Errorf("merge_candidate_result must be \"passed\", \"failed\" or \"not_executed\" for a merge_candidate_verified outcome, got %q", p.MergeCandidateResult)
		}
		return nil
	}
	if p.Outcome != "" {
		return fmt.Errorf("outcome must be \"failed\", \"pushed\", \"fixup_pushed\", \"fixup_no_changes\", \"scope_park\", \"amendment_park\", \"conflict_resolution_pushed\", \"merge_candidate_verified\", \"acceptance_scenarios_pushed\", \"acceptance_scenario_retirement_dropped\", or \"acceptance_scenarios_not_pushed\" when set, got %q", p.Outcome)
	}
	switch {
	case p.PRNumber <= 0:
		return errors.New("pr_number must be a positive integer")
	case p.PRURL == "" || !strings.HasPrefix(p.PRURL, "http"):
		return errors.New("pr_url must be a non-empty http(s) URL")
	case p.Branch == "":
		return errors.New("branch is required")
	case p.HeadSHA == "":
		return errors.New("head_sha is required")
	case p.BaseSHA == "":
		return errors.New("base_sha is required")
	case p.Title == "":
		return errors.New("title is required")
	}
	return nil
}

// hasScope reports whether id contains the exact scope string.
func hasScope(id Identity, scope string) bool {
	for _, s := range id.Scopes {
		if s == scope {
			return true
		}
	}
	return false
}

// handleShipPullRequest implements POST /v0/runs/{run_id}/pull-request.
//
// Accepts either an Ed25519 X-Fishhawk-Signature (runner path) or a
// bearer token with write:runs scope (operator path). When neither is
// present the handler returns 401 signature_or_bearer_required.
func (s *Server) handleShipPullRequest(w http.ResponseWriter, r *http.Request) {
	if s.cfg.SigningRepo == nil || s.cfg.ArtifactRepo == nil ||
		s.cfg.AuditRepo == nil || s.cfg.RunRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "pull_request_upload_unconfigured",
			"pull-request upload requires signing, artifact, audit, and run repositories", nil)
		return
	}

	runID, err := uuid.Parse(r.PathValue("run_id"))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"run_id must be a valid UUID",
			map[string]any{"field": "run_id", "got": r.PathValue("run_id")})
		return
	}

	stageID, err := uuid.Parse(r.URL.Query().Get("stage_id"))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"stage_id query parameter must be a valid UUID",
			map[string]any{"field": "stage_id", "got": r.URL.Query().Get("stage_id")})
		return
	}

	stage, err := s.cfg.RunRepo.GetStage(r.Context(), stageID)
	if err != nil {
		s.writeError(w, r, http.StatusNotFound, "stage_not_found",
			"stage does not exist",
			map[string]any{"stage_id": stageID.String()})
		return
	}
	if stage.RunID != runID {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"stage does not belong to the supplied run",
			map[string]any{"stage_id": stageID.String(), "run_id": runID.String()})
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxPullRequestBundleBytes+1))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"could not read request body", map[string]any{"error": err.Error()})
		return
	}
	if len(body) > maxPullRequestBundleBytes {
		s.writeError(w, r, http.StatusRequestEntityTooLarge, "body_too_large",
			"pull-request body exceeds size cap",
			map[string]any{"limit_bytes": maxPullRequestBundleBytes})
		return
	}

	var authMethod string
	var actorKind audit.ActorKind
	var actorSubject *string

	sigHeader := r.Header.Get("X-Fishhawk-Signature")
	id := IdentityFrom(r.Context())
	switch {
	case sigHeader != "":
		signature, err := hex.DecodeString(sigHeader)
		if err != nil {
			s.writeError(w, r, http.StatusUnauthorized, "signature_invalid",
				"X-Fishhawk-Signature is not valid hex",
				map[string]any{"error": err.Error()})
			return
		}
		message := signing.ComputeMessage(body)
		if err := s.cfg.SigningRepo.Verify(r.Context(), runID, message, signature); err != nil {
			switch {
			case errors.Is(err, signing.ErrNotFound):
				s.writeError(w, r, http.StatusNotFound, "signing_key_not_found",
					"no signing key issued for this run", map[string]any{"run_id": runID.String()})
			case errors.Is(err, signing.ErrExpired):
				s.writeError(w, r, http.StatusUnauthorized, "signing_key_expired",
					"signing key TTL has passed", map[string]any{"run_id": runID.String()})
			case errors.Is(err, signing.ErrSignatureInvalid):
				s.writeError(w, r, http.StatusUnauthorized, "signature_invalid",
					"signature does not match the run's stored public key", nil)
			default:
				s.writeError(w, r, http.StatusInternalServerError, "internal_error",
					"signature verification failed", map[string]any{"error": err.Error()})
			}
			return
		}
		authMethod = "ed25519"
		actorKind = audit.ActorKind("system")
	case !id.IsAnonymous() && hasScope(id, "write:runs"):
		authMethod = "bearer"
		// ADR-040 D4 (#1027): kind from the token subject — user or agent,
		// both within the DB CHECK and OpenAPI enum. The previous literal
		// "operator" was outside the closed set {agent,user,system}.
		actorKind = actorKindForSubject(id.Subject)
		subj := id.Subject
		actorSubject = &subj
	default:
		s.writeError(w, r, http.StatusUnauthorized, "signature_or_bearer_required",
			"request must include X-Fishhawk-Signature or an authenticated bearer token with write:runs scope", nil)
		return
	}

	var pr pullRequestBody
	pr.requestBytes = len(body)
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&pr); err != nil {
		s.writeError(w, r, http.StatusBadRequest, "pull_request_invalid",
			"pull-request body could not be decoded",
			map[string]any{"error": err.Error()})
		return
	}
	if err := pr.validate(); err != nil {
		s.writeError(w, r, http.StatusBadRequest, "pull_request_invalid",
			"pull-request body missing required fields",
			map[string]any{"error": err.Error()})
		return
	}

	// Failure-report variant (#742): the runner's commit/push/PR-open step
	// failed after the trace gate left the implement stage in `running`.
	// Fail the stage (category C is retryable) and advance the run so it
	// never strands at review:awaiting_approval with a null PR. No artifact
	// and no pull_request_url backfill — there is no PR.
	if pr.Outcome == "failed" {
		// #5412 approval condition 2: a failed report never targets a stage an
		// amendment park already moved out of running (parked, or resumed to
		// pending, before or after the resume's re-dispatch). The runner sends
		// its category-C fallback only after a refused park, but a park whose
		// 200 was lost reads as a failure on the runner; failing the parked stage
		// would discard the park the backend recorded.
		if s.refuseFailedReportOnAmendmentPark(w, r, runID, stage) {
			return
		}
		s.failPullRequestStage(w, r, runID, stage, &pr, authMethod, actorKind, actorSubject)
		return
	}

	// #5412: a trace held for an amendment park skipped policy re-evaluation and
	// the implement review. While the implement stage is still running on that
	// trace, only the amendment_park report (or a failed one, above) may move it.
	if pr.Outcome != outcomeAmendmentPark && s.refuseReportOnHeldAmendmentParkTrace(w, r, runID, stage, pr.Outcome) {
		return
	}

	// Child-push success variant (#771): a decomposed child pushed its commit
	// onto the shared parent branch (no PR). Drive the child stage's terminal
	// transition its push_to_shared_branch trace gate left in `running`, write
	// a child_pushed audit entry, and respond 200. No PR artifact and no
	// pull_request_url backfill — the parent run opens the consolidated PR.
	if pr.Outcome == "pushed" {
		s.succeedChildPushStage(w, r, runID, stage, &pr, authMethod, actorKind, actorSubject)
		return
	}

	// Fix-up push success variant (#794): a fix-up re-dispatch committed +
	// pushed onto the EXISTING PR branch (no new PR). Drive the fix-up stage's
	// terminal transition its push_fixup trace gate left in `running`, write a
	// fixup_pushed audit entry, and respond 200. No PR artifact and no
	// pull_request_url backfill — the PR already exists and tracks this branch.
	if pr.Outcome == "fixup_pushed" {
		s.succeedFixupPushStage(w, r, runID, stage, &pr, authMethod, actorKind, actorSubject)
		return
	}

	// Fix-up no-changes variant (#856): a fix-up re-dispatch produced no changes,
	// so no new commit landed on the EXISTING PR branch. Drive the fix-up stage's
	// terminal transition its push_fixup trace gate left in `running`, re-park the
	// review gate, write a fixup_no_changes audit entry, and respond 200. No PR
	// artifact and no pull_request_url backfill — the PR already exists and its
	// branch tip is unchanged.
	if pr.Outcome == "fixup_no_changes" {
		s.succeedFixupNoChangesStage(w, r, runID, stage, &pr, authMethod, actorKind, actorSubject)
		return
	}

	// Scope-completeness park variant (#1231): the implement stage's ONLY
	// committed-tree gate failure was the missing-declared-scope-file
	// check, and the runner pushed its verified commit to the run branch
	// (no PR). Record the held-commit park payload, transition the
	// implement stage to awaiting_scope_decision, and write a
	// scope_completeness_parked audit entry — leaving the run parked for an
	// in-band operator exempt-or-fail decision. No PR artifact.
	if pr.Outcome == "scope_park" {
		s.parkScopeCompletenessStage(w, r, runID, stage, &pr, authMethod, actorKind, actorSubject)
		return
	}

	// Amendment-pending park variant (#5412): the implement agent phase ended
	// with a mid-stage scope amendment still pending. Re-derive the pending set
	// from the database, park the stage in awaiting_scope_decision with a
	// stage_amendment_parked entry, and resume it at once if the amendments were
	// decided in the meantime. Never answers 2xx for a park that did not land.
	if pr.Outcome == outcomeAmendmentPark {
		s.parkAmendmentPendingStage(w, r, runID, stage, &pr, authMethod, actorKind, actorSubject)
		return
	}

	// Conflict-resolution push success variant (#3202): a bounded
	// conflict-resolution pass pushed its single merge commit to the EXISTING
	// PR branch. Drive the stage's terminal transition, re-park the review gate
	// (the merge commit is new code that must be reviewed), write a
	// conflict_resolution_pushed audit entry, and respond 200. No PR artifact
	// and no pull_request_url backfill — the PR already exists and tracks this
	// branch.
	if pr.Outcome == "conflict_resolution_pushed" {
		s.succeedConflictResolutionPushStage(w, r, runID, stage, &pr, authMethod, actorKind, actorSubject)
		return
	}

	// Merge-candidate verify report (ADR-090 D3 / #4018): a verify-only pass
	// ran the declared verify command against a Fishhawk-written head and
	// pushed nothing. Record the head-bound result, return the implement stage
	// to the gate it held before the pass, and route a red result per D6. No
	// PR artifact, no pull_request_url backfill and no permission-drift check —
	// the pass wrote nothing.
	if pr.Outcome == outcomeMergeCandidateVerified {
		s.succeedMergeCandidateVerifiedStage(w, r, runID, stage, &pr, actorKind, actorSubject)
		return
	}

	// Acceptance scenario-corpus reports (E72.4 / #3328): the run-authored
	// scenario commit (a reported-head ledger row, no transition, no acceptance
	// reopen), the dropped-retirement marker (audit entry + a status comment
	// refresh that rebuilds the anchor, rendering the drop — see the handler
	// doc) and the not-pushed persist outcome (#5307, chain-only). All three
	// are refused off an acceptance stage.
	if pr.Outcome == outcomeAcceptanceScenariosPushed || pr.Outcome == outcomeAcceptanceScenarioRetirementDropped ||
		pr.Outcome == outcomeAcceptanceScenariosNotPushed {
		if stage.Type != run.StageTypeAcceptance {
			s.writeError(w, r, http.StatusBadRequest, "validation_failed",
				pr.Outcome+" is accepted only on an acceptance stage",
				map[string]any{"stage_id": stageID.String(), "stage_type": string(stage.Type), "outcome": pr.Outcome})
			return
		}
		switch pr.Outcome {
		case outcomeAcceptanceScenariosPushed:
			s.recordAcceptanceScenariosPushed(w, r, runID, stage, &pr, authMethod, actorKind, actorSubject)
		case outcomeAcceptanceScenarioRetirementDropped:
			s.recordAcceptanceScenarioRetirementDropped(w, r, runID, stage, &pr, authMethod, actorKind, actorSubject)
		default:
			s.recordAcceptanceScenariosNotPushed(w, r, runID, stage, &pr, authMethod, actorKind, actorSubject)
		}
		return
	}

	contentHash := sha256Hex(body)

	// The link must name this run's own repository before anything is stored.
	if s.refusePullRequestTarget(w, r, runID, stageID, contentHash, &pr) {
		return
	}

	// Admission on a running implement stage (ADR-140 (#5047) D8, D9), before
	// anything is persisted. The terminal edge cannot be taken without its guarded
	// capability, and an upload missing a recorded required path is refused unless
	// recorded rows prove the pass completed. A discharged omission still takes the
	// pass's ownership below, so it cannot apply a second edge while the owner lives.
	forceClaim := false
	if stage.Type == run.StageTypeImplement && stage.State == run.StageStateRunning {
		if !s.guardedEdgeAvailable() {
			s.writeSupplementalEdgeError(w, r, errSupplementalAttemptCASAbsent)
			return
		}
		obligationCheck, merr := s.requiredReviewObligationMissing(r.Context(), runID, stage, pr.HeadSHA, pr.SupplementalScopeExemptions)
		if merr != nil {
			s.writeSupplementalEdgeError(w, r, merr)
			return
		}
		if len(obligationCheck.missing) > 0 && !obligationCheck.discharged {
			s.writeReviewObligationMissing(w, r, runID, stageID, "", len(obligationCheck.missing))
			return
		}
		forceClaim = len(obligationCheck.missing) > 0 && obligationCheck.discharged
	}

	// Current-attempt, process-local ownership of a required gating pass (D8). It
	// covers the artifact-visibility-to-pass-completion interval, releases on every
	// exit and tells a live pass from a lost one without counting partial verdicts.
	passClaim := s.claimSupplementalGatingPass(r.Context(), runID, stage, &pr, forceClaim)
	defer passClaim.release()
	if passClaim.unknown {
		s.writeSupplementalEdgeError(w, r, errors.New("supplemental pass requirement or capability unavailable"))
		return
	}
	if passClaim.busy {
		s.writeSupplementalPassBusy(w, r, runID, stageID, passClaim.holderDeadline)
		return
	}
	if passClaim.claimed {
		// A caller disconnect does not revoke the pass; its deadline and shutdown do.
		passCtx, releasePass := s.boundSupplementalPassContext(r.Context(), passClaim.deadline)
		defer releasePass()
		r = r.WithContext(passCtx)
		// The first read may predate the previous owner's edge.
		freshStage, err := s.cfg.RunRepo.GetStage(r.Context(), stageID)
		if err != nil {
			s.writeSupplementalEdgeError(w, r, err)
			return
		}
		stage = freshStage
	}

	// Idempotency: dedup on (stage_id, content_hash). The runner
	// computes content_hash over the canonical bytes it shipped, so
	// re-running an identical job returns the same artifact rather
	// than creating a duplicate.
	if existing, err := s.cfg.ArtifactRepo.GetByHash(r.Context(), stageID, contentHash); err == nil {
		// Self-heal the chained governance audit entry (#1396). A prior
		// attempt may have persisted the artifact (Create succeeded) but
		// failed its pull_request_opened append (AppendChained failed →
		// 500); this identical retry short-circuits here. Verify the
		// pull_request_opened entry exists for this artifact and append it
		// idempotently if missing, so a retry-after-partial-failure ends
		// with BOTH the artifact and its governance record. The helper
		// fails closed on a read error (caller 500s; a further retry can
		// re-heal) rather than returning a possibly-gapped 200. Only the
		// primary governance entry is healed. Supplemental rows remain create-path-
		// only; review-first replays also heal URL backfill and initialization below.
		if _, herr := s.ensureGovernanceAuditEntry(r.Context(), runID,
			"pull_request_opened", existing.ID.String(), func() error {
				healFields := map[string]any{
					"run_id":              runID.String(),
					"stage_id":            stageID.String(),
					"artifact_id":         existing.ID.String(),
					"content_hash":        contentHash,
					"pr_number":           pr.PRNumber,
					"pr_url":              pr.PRURL,
					"branch":              pr.Branch,
					"head_sha":            pr.HeadSHA,
					"base_sha":            pr.BaseSHA,
					"files_changed_count": pr.FilesChangedCount,
					"size_bytes":          len(body),
					"auth_method":         authMethod,
				}
				// #5825: the healed row carries the same outcome the create
				// path would have (the retry's bytes hash to the stored
				// artifact, so pr is that artifact's decode).
				stampPatchCoverageOutcome(healFields, pr.PatchCoverageOutcome)
				auditPayload, _ := json.Marshal(healFields)
				_, aerr := s.cfg.AuditRepo.AppendChained(r.Context(), audit.ChainAppendParams{
					RunID:        runID,
					StageID:      &stageID,
					Timestamp:    time.Now().UTC(),
					Category:     "pull_request_opened",
					ActorKind:    &actorKind,
					ActorSubject: actorSubject,
					Payload:      auditPayload,
				})
				return aerr
			}); herr != nil {
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"heal governance audit entry failed", map[string]any{"error": herr.Error()})
			return
		}
		respondIdempotent := func() {
			s.writeJSON(w, r, http.StatusOK, pullRequestResponse{
				ID:          existing.ID,
				StageID:     existing.StageID,
				ContentHash: existing.ContentHash,
				PRNumber:    pr.PRNumber,
				PRURL:       pr.PRURL,
				HeadSHA:     pr.HeadSHA,
				Idempotent:  true,
			})
		}
		// Re-entry (D8): a stage retry's resumed upload can hit an earlier attempt's
		// artifact. Recorded rows decide: a reject blocks, a complete set on this
		// attempt skips, no start on this attempt is the one allowed pass, and a start
		// with an incomplete set is lost. A same-attempt artifact never takes this arm,
		// so no same-attempt replay ever dispatches a reviewer. A settled pass also
		// reconciles the issue reference (II2, #5381): the resumed upload of a stage
		// retry never reaches the create path, so this is its only guard call. The
		// claim covers only a running implement stage; a false settle has already
		// written its response.
		if passClaim.claimed && supplementalArtifactPrecedesAttempt(stage, existing) {
			if s.settleClaimedUpload(w, r, runID, stage, &pr, passClaim, existing.ID, respondIdempotent) {
				s.reconcileShipIssueReference(r.Context(), runID, stage.ID, pr.PRNumber)
				respondIdempotent()
			}
			return
		}
		// A retried gating upload must not read a lost pass as no rejection. A closing
		// process answers 503, an open one 409; nothing advances either way.
		if s.supplementalPassLost(r.Context(), runID, stage, &pr) {
			s.writeReviewRoundInterrupted(w, r, runID, stageID, "implement")
			return
		}
		// Terminalise on the idempotent replay (#2630). #1396 self-healed the
		// governance audit entry on this short-circuit but never drove the stage
		// transition, so a re-ship of an already-persisted artifact left a still-
		// `running` implement stage un-terminalised — the amplifier that turned
		// the #2630 sticky re-entry into a permanently stranded stage: the terminal
		// transition rode ONLY on the create-path PR-open event, so an idempotent-
		// suppressed upload settled nothing. Drive it here under EXACTLY the create
		// path's guard: implement && running. A replay against an already-terminal
		// stage (a prior ship having advanced it) fails the running guard and is an
		// unchanged no-op — no double transition, no second orchestrator advance. The
		// heal shares the create path's guarded edge, so recorded evidence decides here
		// too and a store fault answers 500 for a further replay to decide. The response
		// body stays byte-unchanged (still idempotent:true).
		if stage.Type == run.StageTypeImplement && stage.State == run.StageStateRunning {
			if passClaim.claimed {
				// The guard above proved this pass; a same-attempt replay never dispatches.
				if !s.applySupplementalOutcome(w, r, runID, stage, &pr, passClaim, reviewDispatchOutcome{}, existing.ID, respondIdempotent) {
					return
				}
			} else {
				edgeKey := supplementalPassKey{stageID: stage.ID, attempt: run.StageAttemptToken(stage.DispatchedAt), headSHA: pr.HeadSHA}
				healErr := s.advanceImplementStageAfterPRAtAttempt(r, runID, stage, edgeKey, pr.SupplementalScopeExemptions)
				if !s.applyEdgeResult(w, r, runID, stage, &pr, edgeKey, healErr, existing.ID, respondIdempotent) {
					return
				}
			}
		}
		if humanReviewFirstUninitialized(stage) {
			if !s.verifyBranchLineage(r.Context(), runID, stage, pr.HeadSHA, pr.PRNumber) {
				respondIdempotent()
				return
			}
			if err := s.initializeHumanReviewAfterPR(r.Context(), runID, stage, pr.PRURL); err != nil {
				s.writeError(w, r, http.StatusInternalServerError, "review_initialization_failed", "initialize human review failed", map[string]any{"error": err.Error()})
				return
			}
		}
		// Replay reconcile (EE3, #5381): a first ship that 500'd after its artifact
		// persisted (e.g. at the pull_request_opened append) never reached the
		// create-path guard, so the identical retry reconciles the issue reference
		// here, after every heal. A failed stage is skipped; the guard itself also
		// refuses an append on a cancelled or superseded stage, a failed or
		// cancelled run, or a PR that is not open. Idempotent: a body that already
		// carries the line costs one GET and no edit.
		if stage.Type == run.StageTypeImplement && stage.State != run.StageStateFailed {
			s.reconcileShipIssueReference(r.Context(), runID, existing.StageID, pr.PRNumber)
		}
		respondIdempotent()
		return
	} else if !errors.Is(err, artifact.ErrNotFound) {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"check existing pull-request failed", map[string]any{"error": err.Error()})
		return
	}

	created, err := s.cfg.ArtifactRepo.Create(r.Context(), artifact.CreateParams{
		StageID:     stageID,
		Kind:        artifact.KindPullRequest,
		Content:     json.RawMessage(body),
		ContentHash: contentHash,
		// SchemaVersion intentionally nil for v0 — graduate to
		// pull_request_v1 in v0.x once the field shape settles.
	})
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"create pull-request artifact failed", map[string]any{"error": err.Error()})
		return
	}

	respondCreated := func() {
		s.writeJSON(w, r, http.StatusCreated, pullRequestResponse{
			ID:          created.ID,
			StageID:     created.StageID,
			ContentHash: created.ContentHash,
			PRNumber:    pr.PRNumber,
			PRURL:       pr.PRURL,
			HeadSHA:     pr.HeadSHA,
			Idempotent:  false,
		})
	}

	auditFields := map[string]any{
		"run_id":              runID.String(),
		"stage_id":            stageID.String(),
		"artifact_id":         created.ID.String(),
		"content_hash":        contentHash,
		"pr_number":           pr.PRNumber,
		"pr_url":              pr.PRURL,
		"branch":              pr.Branch,
		"head_sha":            pr.HeadSHA,
		"base_sha":            pr.BaseSHA,
		"files_changed_count": pr.FilesChangedCount,
		"size_bytes":          len(body),
		"auth_method":         authMethod,
	}
	// #3012: surface the composition-failure classification on the audit entry,
	// OMITTING the key when there is none so every pre-#3012 payload stays
	// byte-identical.
	if reason := normalizePRBodyFallbackReason(pr.PRBodyFallbackReason); reason != "" {
		auditFields["pr_body_fallback_reason"] = reason
	}
	// #5825: the head report's attested patch-coverage outcome, key omitted
	// when the runner sent none.
	stampPatchCoverageOutcome(auditFields, pr.PatchCoverageOutcome)
	auditPayload, _ := json.Marshal(auditFields)
	if _, err := s.cfg.AuditRepo.AppendChained(r.Context(), audit.ChainAppendParams{
		RunID:        runID,
		StageID:      &stageID,
		Timestamp:    time.Now().UTC(),
		Category:     "pull_request_opened",
		ActorKind:    &actorKind,
		ActorSubject: actorSubject,
		Payload:      auditPayload,
	}); err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"append audit entry failed", map[string]any{"error": err.Error()})
		return
	}

	// Supplemental scope-files-exempted audit row (#1218). On a base-rebase
	// re-invoke ship the runner reloads the re-invoked agent's freshly-validated
	// scope self-exemptions AFTER the trace bundle already sealed and shipped
	// (#742 forward gating), so the delta the final scope-completeness gate
	// honored that the bundle's scope_files_exempted gate_evidence event did NOT
	// carry is invisible to the audit/review. The runner rides that delta in
	// SupplementalScopeExemptions; re-emit it here as a standalone
	// scope_files_exempted audit row with an origin marker so it is queryable via
	// the audit endpoint — the visibility surface for the re-invoke branch.
	//
	// This row exists because the sealed bundle (#742) cannot carry the
	// re-invoke's exemptions: the bundle ships at push time, before the runner
	// re-invokes the agent on the fresh base (runner main.go base-rebase block).
	// The first implement review is dispatched at trace-upload time (trace.go
	// runImplementReviews), strictly BEFORE the re-invoke, so its gate_evidence
	// could not carry the delta either. #1250 closes that gate_evidence half
	// WITHOUT re-sealing the bundle or re-running the first review: the
	// terminal-drive branch below (option (b), ADR-042) dispatches a bounded,
	// ADDITIVE supplemental implement-review pass anchored to this PR-upload —
	// the exact point the re-landed tree becomes durable. This audit row and
	// that supplemental review verdict are COMPLEMENTARY surfaces; both ride the
	// same SupplementalScopeExemptions delta.
	//
	// Best-effort: a nil AuditRepo or an append error WARN-logs and does NOT
	// unwind the upload — the pull_request_opened row + PR artifact are the
	// authoritative record of the terminal transition, so an observability row
	// must never wedge the forward-gated stage.
	if len(pr.SupplementalScopeExemptions) > 0 {
		supPayload, _ := json.Marshal(map[string]any{
			"run_id":      runID.String(),
			"stage_id":    stageID.String(),
			"exemptions":  pr.SupplementalScopeExemptions,
			"origin":      "base_rebase_reinvoke",
			"auth_method": authMethod,
		})
		if _, err := s.cfg.AuditRepo.AppendChained(r.Context(), audit.ChainAppendParams{
			RunID:        runID,
			StageID:      &stageID,
			Timestamp:    time.Now().UTC(),
			Category:     CategoryScopeFilesExempted,
			ActorKind:    &actorKind,
			ActorSubject: actorSubject,
			Payload:      supPayload,
		}); err != nil {
			s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
				"pull-request upload: append supplemental scope_files_exempted audit entry failed",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
				slog.String("error", err.Error()))
		}
	}

	// Stale-review detection (#3655, comparison rewritten by #3665). A
	// base-rebase re-invoke seals and ships its trace bundle BEFORE the agent is
	// re-invoked (#742 forward gating), so the implement-review round dispatched
	// from that bundle may have judged a CHANGE this PR does not carry. Compare
	// the round's recorded change identity against the one the runner pushed and
	// record review_head_mismatch when they differ. Best-effort and non-gating:
	// it only appends an audit row, never alters the response or the stage
	// transition below.
	if stage.Type == run.StageTypeImplement {
		s.recordReviewHeadMismatch(r.Context(), runID, stageID, &pr)
		// Permission-drift check (E80.4 / #3761): the head is on the forge
		// now, so read each changed permission surface at base and head. A
		// background goroutine; it never alters this response. The idempotent
		// GetByHash replay above does not re-run it — the check's own
		// de-duplication would cover a repeat anyway.
		s.checkPermissionDrift(r.Context(), permissionDriftRequest{
			RunID: runID, StageID: stageID, Base: pr.BaseSHA, Head: pr.HeadSHA,
			Trigger: permissionDriftTriggerPROpened,
		})
	}

	// Backfill the run's pull_request_url so the threaded-runs view
	// (#216) can group every run on this PR with a single equality
	// query. Best-effort: a write failure logs but doesn't unwind
	// the upload — the PR artifact + audit row are already in
	// place, and a cron-style backfill could reconcile later.
	if _, err := s.cfg.RunRepo.SetRunPullRequestURL(r.Context(), runID, pr.PRURL); err != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"backfill pull_request_url failed",
			slog.String("run_id", runID.String()),
			slog.String("pr_url", pr.PRURL),
			slog.String("error", err.Error()),
		)
	}

	// Dangling-PR close on a gating implement-review reject (#877). The
	// gating agent implement-review runs synchronously during the raw-trace
	// upload (advanceStageAfterTrace) and fails the implement stage
	// category-B BEFORE the runner — which has no view of that verdict —
	// opens its PR and POSTs here. By now the stage is terminally failed, so
	// the PR artifact + pull_request_opened audit + URL backfill above stay
	// honestly recorded but the terminal drive below is skipped
	// (the stage is not running), leaving the rejected change with an open
	// PR that will never merge. Detect that exact already-failed state
	// (implement + failed + category-B + the gating-reject reason prefix,
	// the same source of truth as the trace.go failure site) and close the
	// just-opened PR. Other category-B sources (lineage, spec-config, policy)
	// don't carry this prefix and are correctly excluded. Return the success
	// response without falling through to the lineage/advance path — the
	// stage is already failed, so there is nothing to advance.
	if stage.Type == run.StageTypeImplement && stage.State == run.StageStateFailed &&
		stage.FailureCategory != nil && *stage.FailureCategory == run.FailureB &&
		stage.FailureReason != nil && strings.HasPrefix(*stage.FailureReason, implementReviewGatingRejectPrefix) {
		s.closePRAfterGatingReject(r, runID, stage, &pr, created.ID)
		respondCreated()
		return
	}

	// Branch lineage guard (ADR-035, #858). Before opening the clean
	// review gate, verify every commit on the run branch is attributable
	// to this run's own reported head SHAs. A foreign commit (#797) fails
	// the stage category-B here instead of riding into the PR diff. The
	// PR number is in the report body, so the anchor resolves directly to
	// the PR's base ref. On a violation the helper already failed the
	// stage + emitted the audit + notified; respond and RETURN without
	// advancing to the review gate.
	if !s.verifyBranchLineage(r.Context(), runID, stage, pr.HeadSHA, pr.PRNumber) {
		respondCreated()
		return
	}

	if err := s.initializeHumanReviewAfterPR(r.Context(), runID, stage, pr.PRURL); err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "review_initialization_failed", "initialize human review failed", map[string]any{"error": err.Error()})
		return
	}

	// Ship-time issue-reference guard (E83.52 / #4085, widened by #5381). On the
	// live PR body: a PARTIAL plan's closing references to the trigger issue are
	// rewritten to `Refs #N` (and `Refs #N` is appended when absent); a FULL or
	// legacy plan's body with no closing reference gains `Closes #N`, so the
	// runner's stub body still closes the issue on merge. It edits only a PR whose
	// forge head.ref is this run's server-derived branch. Deliberately OUTSIDE the
	// running-stage drive below: every successful implement ship runs it,
	// including the non-gated flow whose stage the trace handler already advanced.
	// Best-effort; it never alters this response. Residuals: see
	// partial_delivery_pr.go.
	if stage.Type == run.StageTypeImplement {
		s.reconcileShipIssueReference(r.Context(), runID, stageID, pr.PRNumber)
	}

	// Push-and-open-pr terminal drive (#742). When the implement stage was
	// left in `running` by the trace gate (the runner stamped
	// push_and_open_pr), THIS upload is the authoritative driver of the
	// stage's terminal transition — the PR is now durably recorded, so open
	// the review gate. When the stage already advanced (the non-gated flow
	// where the trace handler transitioned it), it isn't in `running` and
	// this block is skipped — byte-identical to the prior behavior.
	if stage.Type == run.StageTypeImplement && stage.State == run.StageStateRunning {
		if passClaim.claimed {
			// A required gating pass (#1250, option (b) / ADR-042; ADR-140 (#5047) D8):
			// the pushed re-landed tree is the durable anchor, and the pass's recorded
			// outcome decides the attempt-pinned edge.
			if !s.settleClaimedUpload(w, r, runID, stage, &pr, passClaim, created.ID, respondCreated) {
				return
			}
		} else {
			// An advisory pass runs detached and decides nothing; a non-re-invoke ship
			// has an empty delta and dispatches nothing. Any other outcome means the
			// requirement changed since the claim, so nothing moves and a replay decides.
			advisoryOutcome := s.dispatchSupplementalReinvokeReview(r.Context(), runID, stageID, pr.HeadSHA, "", gateScopeExemptions(pr.SupplementalScopeExemptions))
			if advisoryOutcome != (reviewDispatchOutcome{}) {
				s.writeSupplementalEdgeError(w, r, errors.New("supplemental pass requirement changed after the claim"))
				return
			}
			// The ordinary edge (D8, D9): one stage-then-run-locked transaction re-reads
			// recorded evidence, so a reject or a start committed after every read above
			// still binds. The empty token of a nil-dispatched legacy stage matches only
			// that exact identity; it is never a wildcard.
			edgeKey := supplementalPassKey{stageID: stage.ID, attempt: run.StageAttemptToken(stage.DispatchedAt), headSHA: pr.HeadSHA}
			ordinaryErr := s.advanceImplementStageAfterPRAtAttempt(r, runID, stage, edgeKey, pr.SupplementalScopeExemptions)
			if !s.applyEdgeResult(w, r, runID, stage, &pr, edgeKey, ordinaryErr, created.ID, respondCreated) {
				return
			}
		}
	}

	// A settled stage whose head holds a recorded binding reject must not announce
	// an opened PR. A read error stays silent too; the artifact and its row stand.
	if stage.Type == run.StageTypeImplement && s.headRejectBlocksNotify(r.Context(), runID, stageID, pr.HeadSHA) {
		respondCreated()
		return
	}

	// Sticky status comment (E20.4 / #330). The PR-opened transition
	// adds the PR URL to the run; the status comment's footer now
	// surfaces the "Pull request →" link, so an update here is the
	// signal that lets operators jump to the PR from the issue thread.
	s.notifyStatusUpdate(r.Context(), runID, "pr_opened")

	// Board-state sync (#1012): the PR-opened edge advances the work item to
	// the in_review canonical state. Best-effort; never unwinds the response.
	s.notifyBoardTransition(r.Context(), runID, lifecyclePROpened)

	respondCreated()
}

// gateScopeExemptions converts an upload's exemption delta to the review prompt's
// shape. An empty delta dispatches nothing.
func gateScopeExemptions(exemptions []scopeExemption) []prompt.GateScopeExemption {
	out := make([]prompt.GateScopeExemption, 0, len(exemptions))
	for _, ex := range exemptions {
		out = append(out, prompt.GateScopeExemption{Path: ex.Path, Reason: ex.Reason})
	}
	return out
}

// guardedEdgeAvailable reports whether the guarded terminal edge exists. Without
// it an implement stage's success edge cannot be taken, so an upload is refused
// before any artifact is written.
func (s *Server) guardedEdgeAvailable() bool {
	_, ok := supplementalGuardedEdge(s)
	return ok
}

// writeSupplementalEdgeError answers a fault deciding an upload's stage edge: a
// static 500 with the cause kept off the client, nothing moved, and a replay decides.
func (s *Server) writeSupplementalEdgeError(w http.ResponseWriter, r *http.Request, cause error) {
	s.writeError(w, r, http.StatusInternalServerError, "internal_error",
		"the pull-request upload could not be decided; nothing advanced, and a retry of the same upload decides",
		map[string]any{internalCauseKey: cause.Error()})
}

// writeReviewObligationMissing refuses an upload or report that would skip a
// recorded required review: nothing is created, moved, closed or notified.
func (s *Server) writeReviewObligationMissing(w http.ResponseWriter, r *http.Request, runID, stageID uuid.UUID, outcome string, missingCount int) {
	details := map[string]any{
		"run_id":        runID.String(),
		"stage_id":      stageID.String(),
		"missing_count": missingCount,
	}
	if outcome != "" {
		details["outcome"] = outcome
	}
	s.writeError(w, r, http.StatusConflict, "review_obligation_missing",
		"this head has a recorded required supplemental review with no completed pass; re-upload with the recorded paths or retry the stage with fishhawk_retry_stage",
		details)
}

// supplementalArtifactPrecedesAttempt reports whether an artifact predates the
// running stage's current attempt: the one case a replayed upload may start a pass.
// A nil DispatchedAt has no attempt to precede.
func supplementalArtifactPrecedesAttempt(stage *run.Stage, existing *artifact.Artifact) bool {
	return stage.State == run.StageStateRunning && stage.DispatchedAt != nil && existing.CreatedAt.Before(*stage.DispatchedAt)
}

// supplementalEdgeRefused reports the compare-and-swap's own refusal: the stage
// left running or moved to another attempt, so this request owns no edge.
func supplementalEdgeRefused(err error) bool {
	var stateChanged run.StageStateChangedError
	var attemptChanged run.StageAttemptChangedError
	return errors.As(err, &stateChanged) || errors.As(err, &attemptChanged)
}

// headRejectBlocksNotify reports a recorded binding reject at this head, failing
// closed to silence on a read or decode fault.
func (s *Server) headRejectBlocksNotify(ctx context.Context, runID, stageID uuid.UUID, headSHA string) bool {
	rows, err := s.listGuardRows(ctx, runID, []string{implementReviewedCategory})
	if err == nil {
		err = recordedRejectAtHead(rows, stageID, headSHA)
	}
	if err == nil {
		return false
	}
	var headRejected *supplementalHeadRejectedError
	if !errors.As(err, &headRejected) {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "pull-request upload: recorded verdicts unreadable; skipping the pr_opened notification",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
	}
	return true
}

// settleClaimedUpload runs a claimed upload's required pass and applies its edge.
// Create and re-entry share it. true means the success edge was
// applied and the caller answers normally; false means a response is written. The
// checks run in the dispatcher's documented order and none of the no-decision
// outcomes moves the stage. The context check comes before the write failure, so a
// deadline or shutdown stays interrupted.
func (s *Server) settleClaimedUpload(w http.ResponseWriter, r *http.Request, runID uuid.UUID, stage *run.Stage, pr *pullRequestBody, passClaim supplementalPassClaim, artifactID uuid.UUID, respond func()) bool {
	stageID := stage.ID
	exemptions := gateScopeExemptions(pr.SupplementalScopeExemptions)
	supplementalOutcome := s.dispatchSupplementalReinvokeReview(r.Context(), runID, stageID, pr.HeadSHA, passClaim.key.attempt, exemptions)
	if supplementalOutcome.interrupted {
		s.writeReviewRoundInterrupted(w, r, runID, stageID, "implement")
		return false
	}
	if supplementalOutcome.undecided {
		s.writeSupplementalEdgeError(w, r, errors.New("the supplemental pass could not be proved or built"))
		return false
	}
	if supplementalCtxErr := r.Context().Err(); supplementalCtxErr != nil {
		s.writeReviewRoundInterrupted(w, r, runID, stageID, "implement")
		return false
	}
	if supplementalOutcome.evidenceWriteFailed {
		s.writeSupplementalEdgeError(w, r, errors.New("a supplemental verdict's terminal write was lost"))
		return false
	}
	return s.applySupplementalOutcome(w, r, runID, stage, pr, passClaim, supplementalOutcome, artifactID, respond)
}

// applySupplementalOutcome is the edge for every claimed path: create, re-entry,
// healed replay and discharged omission. A recorded block or a reject found under
// the lock fails the claim's attempt category B and closes the PR only after that
// edge wins. Only a nil edge error reports true, which is what notifies.
func (s *Server) applySupplementalOutcome(w http.ResponseWriter, r *http.Request, runID uuid.UUID, stage *run.Stage, pr *pullRequestBody, passClaim supplementalPassClaim, outcome reviewDispatchOutcome, artifactID uuid.UUID, respond func()) bool {
	if outcome.blocked() {
		s.failClaimedStage(r, runID, stage, pr, passClaim, outcome.blockReason, artifactID)
		respond()
		return false
	}
	advanceErr := s.advanceImplementStageAfterPRAtAttempt(r, runID, stage, passClaim.key, pr.SupplementalScopeExemptions)
	var passIncomplete *supplementalPassIncompleteError
	if errors.As(advanceErr, &passIncomplete) {
		s.writeReviewRoundInterrupted(w, r, runID, stage.ID, "implement")
		return false
	}
	var headRejected *supplementalHeadRejectedError
	if errors.As(advanceErr, &headRejected) {
		s.failClaimedStage(r, runID, stage, pr, passClaim, implementReviewGatingRejectReason, artifactID)
		respond()
		return false
	}
	if supplementalEdgeRefused(advanceErr) {
		respond()
		return false
	}
	if advanceErr != nil {
		s.writeSupplementalEdgeError(w, r, advanceErr)
		return false
	}
	return true
}

// failClaimedStage takes the attempt-pinned failed edge. A refused edge means a
// newer attempt or a settled stage owns the row, so no PR closes after it.
func (s *Server) failClaimedStage(r *http.Request, runID uuid.UUID, stage *run.Stage, pr *pullRequestBody, passClaim supplementalPassClaim, reason string, artifactID uuid.UUID) {
	stageID := stage.ID
	rejectCompletion := gatingRejectCompletion(reason)
	failed, ferr := s.transitionStageAtAttempt(r.Context(), stageID, passClaim.key.attempt, run.StageStateFailed, &rejectCompletion)
	if ferr != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"pull-request upload: transition to failed-B after supplemental reinvoke review gating reject failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", ferr.Error()),
		)
		return
	}
	stage = failed
	s.closePRAfterGatingReject(r, runID, stage, pr, artifactID)
}

// gatingRejectCompletion is a gating reject's category-B completion.
func gatingRejectCompletion(reason string) run.StageCompletion {
	category := run.FailureB
	return run.StageCompletion{FailureCategory: &category, FailureReason: &reason}
}

// transitionStageAtIdentity is the unclaimed path's failed edge, pinned to the
// handler's read identity. A token takes the attempt-pinned edge. An empty token
// takes the guarded capability's exact legacy comparison, because
// TransitionStageFromAttempt treats an empty token as no comparison at all.
func (s *Server) transitionStageAtIdentity(ctx context.Context, stageID uuid.UUID, attempt string, to run.StageState, completion *run.StageCompletion) (*run.Stage, error) {
	if attempt != "" {
		return s.transitionStageAtAttempt(ctx, stageID, attempt, to, completion)
	}
	g, ok := supplementalGuardedEdge(s)
	if !ok {
		return nil, errSupplementalAttemptCASAbsent
	}
	return g.TransitionStageFromAttemptGuarded(ctx, stageID, run.StageStateRunning, to, "", completion, run.StageEdgeGuard{
		Categories:     []string{implementReviewedCategory},
		Decide:         func([]run.StageEdgeGuardRow) error { return nil },
		LegacyIdentity: true,
	})
}

// applyEdgeResult maps an unclaimed upload's terminal edge error to its response.
// true means the edge was applied. A recorded reject takes the existing category-B
// treatment on this request's identity; an unmet obligation and a lost pass move
// nothing; drift means this request owns no edge; any other fault answers 500 and
// a replay decides.
func (s *Server) applyEdgeResult(w http.ResponseWriter, r *http.Request, runID uuid.UUID, stage *run.Stage, pr *pullRequestBody, edgeKey supplementalPassKey, ordinaryErr error, artifactID uuid.UUID, respond func()) bool {
	var passIncomplete *supplementalPassIncompleteError
	if errors.As(ordinaryErr, &passIncomplete) {
		s.writeReviewRoundInterrupted(w, r, runID, stage.ID, "implement")
		return false
	}
	var headRejected *supplementalHeadRejectedError
	if errors.As(ordinaryErr, &headRejected) {
		rejectCompletion := gatingRejectCompletion(implementReviewGatingRejectReason)
		failed, ierr := s.transitionStageAtIdentity(r.Context(), stage.ID, edgeKey.attempt, run.StageStateFailed, &rejectCompletion)
		if ierr != nil {
			s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
				"pull-request upload: transition to failed-B over a recorded gating reject failed",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stage.ID.String()),
				slog.String("error", ierr.Error()))
		} else {
			s.closePRAfterGatingReject(r, runID, failed, pr, artifactID)
		}
		respond()
		return false
	}
	var obligationUnmet *reviewObligationUnmetError
	if errors.As(ordinaryErr, &obligationUnmet) {
		s.writeReviewObligationMissing(w, r, runID, stage.ID, "", len(obligationUnmet.missing))
		return false
	}
	if supplementalEdgeRefused(ordinaryErr) {
		respond()
		return false
	}
	if ordinaryErr != nil {
		s.writeSupplementalEdgeError(w, r, ordinaryErr)
		return false
	}
	return true
}

// pullRequestResponse echoes the persisted artifact's identity back
// to the runner. PRNumber and HeadSHA are surfaced explicitly even
// though they're in the artifact body — they're the most operator-
// useful fields for log correlation, and including them avoids a
// second round-trip to read the artifact back.
type pullRequestResponse struct {
	ID          uuid.UUID `json:"id"`
	StageID     uuid.UUID `json:"stage_id"`
	ContentHash string    `json:"content_hash"`
	PRNumber    int       `json:"pr_number"`
	PRURL       string    `json:"pr_url"`
	HeadSHA     string    `json:"head_sha"`
	Idempotent  bool      `json:"idempotent"`
}

// pullRequestFailureResponse is the 200 body for the failure-report
// variant (#742): the runner-reported commit/push/PR-open failure was
// recorded and the implement stage transitioned to failed.
type pullRequestFailureResponse struct {
	StageID  uuid.UUID `json:"stage_id"`
	Outcome  string    `json:"outcome"`
	Category string    `json:"category"`
}

// pullRequestChildPushResponse is the 200 body for the child-push success
// variant (#771): a decomposed child pushed onto the shared parent branch and
// the child stage transitioned terminally. HeadSHA echoes the pushed commit.
type pullRequestChildPushResponse struct {
	StageID uuid.UUID `json:"stage_id"`
	Outcome string    `json:"outcome"`
	Branch  string    `json:"branch"`
	HeadSHA string    `json:"head_sha"`
}

// implementStageTerminalState is the terminal state an implement stage's success
// edge takes: its approval gate, or succeeded on a gateless stage.
func implementStageTerminalState(stage *run.Stage) run.StageState {
	if stage.RequiresApproval {
		return run.StageStateAwaitingApproval
	}
	return run.StageStateSucceeded
}

// advanceImplementStageAfterPR is the unguarded generic edge (#742). No upload
// route takes it since ADR-140 (#5047): each takes a guarded edge below, so
// recorded evidence decides. It shares driveImplementStageTerminal with them and
// keeps the original contract: an error is WARN-logged and never returned.
func (s *Server) advanceImplementStageAfterPR(r *http.Request, runID uuid.UUID, stage *run.Stage) {
	err := s.driveImplementStageTerminal(r, runID, stage, func(terminal run.StageState) error {
		_, terr := s.cfg.RunRepo.TransitionStage(r.Context(), stage.ID, terminal, nil)
		return terr
	})
	if err != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"pull-request upload: transition implement stage to terminal failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stage.ID.String()),
			slog.String("target", string(implementStageTerminalState(stage))),
			slog.String("error", err.Error()))
	}
}

// advanceImplementStageAfterPRAtAttempt is every plain upload's success edge
// (ADR-140 (#5047) D8, D9). supplementalEdgeGuard re-reads recorded evidence after
// the run lock and commits before release, so evidence committed after this
// request's last read still binds. key.attempt is read once from the handler's
// stage; empty serves only an unclaimed legacy stage's exact identity.
func (s *Server) advanceImplementStageAfterPRAtAttempt(r *http.Request, runID uuid.UUID, stage *run.Stage, key supplementalPassKey, bodyExemptions []scopeExemption) error {
	guard := supplementalEdgeGuard(stage.ID, key.headSHA, key.attempt, bodyExemptions)
	guard.LegacyIdentity = key.attempt == ""
	return s.driveImplementStageTerminal(r, runID, stage, func(terminal run.StageState) error {
		return s.transitionStageAtAttemptGuarded(r.Context(), stage.ID, key.attempt, terminal, guard)
	})
}

// driveImplementStageTerminal applies transition to the stage's terminal state,
// mirroring advancePlanStageTerminal (#603). The trace handler's push-and-open-pr
// gate leaves the stage in `running` until the /pull-request upload arrives. Only
// after the write wins does a gateless stage, which gets no approval submission to
// drive the next dispatch, fire the orchestrator; that is best-effort.
func (s *Server) driveImplementStageTerminal(r *http.Request, runID uuid.UUID, stage *run.Stage, transition func(run.StageState) error) error {
	terminal := implementStageTerminalState(stage)
	if err := transition(terminal); err != nil {
		return err
	}
	s.advanceOrchestratorAfterImplementTerminal(r, runID, stage, terminal)
	return nil
}

// advanceOrchestratorAfterImplementTerminal fires the orchestrator for a gateless
// stage whose terminal edge was just won.
func (s *Server) advanceOrchestratorAfterImplementTerminal(r *http.Request, runID uuid.UUID, stage *run.Stage, terminal run.StageState) {
	if terminal != run.StageStateSucceeded || s.cfg.Orchestrator == nil {
		return
	}
	if _, err := s.cfg.Orchestrator.Advance(r.Context(), runID); err != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"pull-request upload: orchestrator advance after gateless implement stage failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stage.ID.String()),
			slog.String("error", err.Error()))
	}
}

// variantRefused reports recorded binding evidence refusing an alternative outcome.
func variantRefused(err error) bool {
	var headRejected *supplementalHeadRejectedError
	var obligationUnmet *reviewObligationUnmetError
	return errors.As(err, &headRejected) || errors.As(err, &obligationUnmet)
}

// variantMissingCount is the refusal's missing_count: a reject has no missing path.
func variantMissingCount(err error) int {
	var obligationUnmet *reviewObligationUnmetError
	if errors.As(err, &obligationUnmet) {
		return len(obligationUnmet.missing)
	}
	return 0
}

// advanceVariantStageAfterReport is the terminal edge for the four alternative
// success outcomes (ADR-140 (#5047) D8, D9). The handler selects its variant from a
// runner-supplied spelling, so server evidence decides: variantEdgeGuard reads mode
// rows, rejects and starts after the run lock, and the attempt or legacy identity is
// compared before commit. true means the caller writes its normal row, notifications
// and response. false means a response is written with no row: a row would consume a
// newer attempt's trigger, or record a refused claim as landed. Called after a
// handler's dedup and lineage checks, so replays stay byte-identical.
//
// It is decideVariantStageAfterReport with the orchestrator advance fired at once.
func (s *Server) advanceVariantStageAfterReport(w http.ResponseWriter, r *http.Request, runID uuid.UUID, stage *run.Stage, pr *pullRequestBody, respond func()) bool {
	proceed, advance := s.decideVariantStageAfterReport(w, r, runID, stage, pr, respond)
	if proceed {
		advance()
	}
	return proceed
}

// noopVariantAdvance is the advance returned when no edge was won.
func noopVariantAdvance() {}

// decideVariantStageAfterReport decides and commits the variant edge, with the
// same refusals and responses as advanceVariantStageAfterReport, but returns the
// orchestrator advance instead of firing it, so a caller can order work between
// the committed edge and the advance (#4804). advance is never nil: it is a no-op
// unless this call won the running → terminal edge, and then it fires the
// orchestrator for a gateless stage only. proceed is false on every refusal or
// error, with the response already written.
func (s *Server) decideVariantStageAfterReport(w http.ResponseWriter, r *http.Request, runID uuid.UUID, stage *run.Stage, pr *pullRequestBody, respond func()) (proceed bool, advance func()) {
	if stage.Type != run.StageTypeImplement {
		return true, noopVariantAdvance
	}
	if stage.State != run.StageStateRunning {
		settledRefused, missingCount, settledErr := s.variantRefusedOnSettledStage(r.Context(), runID, stage, pr)
		if settledErr != nil {
			s.writeSupplementalEdgeError(w, r, settledErr)
			return false, noopVariantAdvance
		}
		if settledRefused {
			s.writeReviewObligationMissing(w, r, runID, stage.ID, pr.Outcome, missingCount)
			return false, noopVariantAdvance
		}
		return true, noopVariantAdvance
	}
	runRow, err := s.cfg.RunRepo.GetRun(r.Context(), runID)
	if err != nil {
		s.writeSupplementalEdgeError(w, r, err)
		return false, noopVariantAdvance
	}
	isChild := runRow.DecomposedFrom != nil
	if !s.guardedEdgeAvailable() {
		s.writeSupplementalEdgeError(w, r, errSupplementalAttemptCASAbsent)
		return false, noopVariantAdvance
	}
	attempt := run.StageAttemptToken(stage.DispatchedAt)
	terminal := implementStageTerminalState(stage)
	variantErr := s.transitionStageAtAttemptGuarded(r.Context(), stage.ID, attempt, terminal, variantEdgeGuard(pr.Outcome, stage.ID, pr.HeadSHA, attempt, isChild))
	var passIncomplete *supplementalPassIncompleteError
	if errors.As(variantErr, &passIncomplete) {
		s.writeReviewRoundInterrupted(w, r, runID, stage.ID, "implement")
		return false, noopVariantAdvance
	}
	if variantRefused(variantErr) {
		s.writeReviewObligationMissing(w, r, runID, stage.ID, pr.Outcome, variantMissingCount(variantErr))
		return false, noopVariantAdvance
	}
	if supplementalEdgeRefused(variantErr) {
		respond()
		return false, noopVariantAdvance
	}
	if variantErr != nil {
		s.writeSupplementalEdgeError(w, r, variantErr)
		return false, noopVariantAdvance
	}
	return true, func() { s.advanceOrchestratorAfterImplementTerminal(r, runID, stage, terminal) }
}

// variantRefusedOnSettledStage applies the variant guard's reducer over an outside
// read when the stage already left running and so takes no edge. A wrong claim
// writes no row, reopens no acceptance, republishes nothing and notifies nothing. A
// read or decode fault is returned, never read as no evidence.
func (s *Server) variantRefusedOnSettledStage(ctx context.Context, runID uuid.UUID, stage *run.Stage, pr *pullRequestBody) (refused bool, missingCount int, err error) {
	runRow, err := s.cfg.RunRepo.GetRun(ctx, runID)
	if err != nil {
		return false, 0, err
	}
	guard := variantEdgeGuard(pr.Outcome, stage.ID, pr.HeadSHA, run.StageAttemptToken(stage.DispatchedAt), runRow.DecomposedFrom != nil)
	rows, err := s.listGuardRows(ctx, runID, guard.Categories)
	if err != nil {
		return false, 0, err
	}
	decided := guard.Decide(rows)
	var passIncomplete *supplementalPassIncompleteError
	if variantRefused(decided) || errors.As(decided, &passIncomplete) {
		return true, variantMissingCount(decided), nil
	}
	return false, 0, decided
}

// Keep independently usable facts, but never describe recorded text as
// absent (or vice versa). The count precedes fitting and excludes cut markers.
func (pr *pullRequestBody) childDisposition() (string, *int) {
	status, count := pr.PRBodyStatus, pr.PRBodyRawBytes
	retained := status == orchestrator.ChildPRRecorded || status == orchestrator.ChildPRTruncated
	if retained != (pr.Body != "") {
		status = ""
	}
	if count != nil {
		prefix, _ := orchestrator.StripChildPRCut(pr.Body)
		switch {
		case *count < len(prefix),
			status == orchestrator.ChildPRRecorded && *count != len(pr.Body),
			status == orchestrator.ChildPRTruncated && *count <= len(prefix),
			status == orchestrator.ChildPRAbsent && *count != 0,
			status == orchestrator.ChildPRDropped && *count == 0,
			status == orchestrator.ChildPRWithheld:
			count = nil
		}
	}
	return status, count
}

// childHandoff separates the public allow-list from private association
// inputs. Resolve a re-arm BEFORE pull_request_failed supersedes its source.
type childHandoff struct {
	fields map[string]any
	report childPRReport
}

func (s *Server) childHandoff(ctx context.Context, stage *run.Stage, pr *pullRequestBody, auth string) childHandoff {
	if !pr.hasChildHandoff() || stage.Type != run.StageTypeImplement {
		return childHandoff{}
	}
	owner, err := s.cfg.RunRepo.GetRun(ctx, stage.RunID)
	if err != nil || owner == nil || owner.ID != stage.RunID || owner.DecomposedFrom == nil {
		return childHandoff{}
	}
	// Only an admitted checkpoint can supply prior loss.
	status, count := pr.childDisposition()
	copyState := pr.PRBodyCopy
	var prior string
	var priorBytes *int
	report := childPRReport{
		Signed: auth == "ed25519", Attempt: pr.PRBodyReportAttempt, TraceAttempt: pr.PRBodyTraceAttempt,
		Branch: pr.Branch, HeadSHA: pr.HeadSHA, BaseSHA: pr.BaseSHA, VerifiedTreeSHA: pr.VerifiedTreeSHA,
		Copy: copyState, BundleSHA256: pr.PRBodyBundleSHA256, BodySHA256: pr.PRBodySHA256,
	}
	report.RunID, _ = uuid.Parse(pr.PRBodyRunID)
	report.StageID, _ = uuid.Parse(pr.PRBodyStageID)
	if pr.PRBodyResumed {
		cp, ok := s.servedChildCheckpoint(ctx, stage, pr, report)
		if !ok {
			// A current fit says nothing about completeness of an unknown input.
			return childHandoff{}
		}
		report.Served, report.VerifiedTreeSHA = cp.entry, cp.VerifiedTreeSHA
		prior, priorBytes = cp.status, cp.rawBytes
		if cp.unavailable {
			copyState = orchestrator.ChildPRCopyUnavailable
		}
		report.Copy = copyState
		if pr.Outcome == "failed" {
			// A re-arm is the next source. Preserve original loss even when
			// the fragment now fits or a previous drop left nothing to fit.
			if status == orchestrator.ChildPRRecorded || status == orchestrator.ChildPRAbsent {
				status = prior
			}
			count = priorBytes
			prior, priorBytes = "", nil
		}
	} else if copyState == orchestrator.ChildPRCopyMatched {
		// A signed expectation for a complete handoff cannot attest empty
		// input or substitute the digest of another uncut body.
		switch status {
		case orchestrator.ChildPRRecorded:
			report.Signed = report.Signed && sha256Hex([]byte(pr.Body)) == report.BodySHA256
		case orchestrator.ChildPRDropped:
			report.Signed = report.Signed && pr.Body == ""
		case orchestrator.ChildPRTruncated:
			report.Signed = report.Signed && pr.Body != ""
		default:
			report.Signed = false
		}
	}
	if len(pr.Body) > orchestrator.MaxChildPushedPRBodyBytes {
		status = orchestrator.ChildPRTruncated
	}
	return childHandoff{fields: orchestrator.ChildPRAuditMetadata(status, count, prior, priorBytes, copyState), report: report}
}

func (s *Server) servedChildCheckpoint(ctx context.Context, stage *run.Stage, pr *pullRequestBody, p childPRReport) (pushCheckpointPayload, bool) {
	pool := s.childPRPool()
	if pool == nil || !p.Signed || p.RunID != stage.RunID || p.StageID != stage.ID || p.Attempt != run.StageAttemptToken(stage.DispatchedAt) ||
		p.Copy != orchestrator.ChildPRCopyUnknown || p.TraceAttempt != "" || p.BundleSHA256 != "" || p.BodySHA256 != "" {
		return pushCheckpointPayload{}, false
	}
	cp, verdict := s.newestPushCheckpoint(ctx, stage.RunID, stage.ID)
	if verdict != checkpointResumable || cp.ResumeKind != resumeKindPush || !orchestrator.ValidChildPRStatus(cp.status) ||
		cp.Branch != p.Branch || cp.HeadSHA != p.HeadSHA || cp.BaseSHA != p.BaseSHA ||
		(pr.Outcome == "failed" && cp.VerifiedTreeSHA != p.VerifiedTreeSHA) || !pr.fitsHeldBody(cp.PRBody) {
		return pushCheckpointPayload{}, false
	}
	_, err := childPRQuery(ctx, pool, cp.entry, (*auditdb.Queries).GetChildPREvidence, childPRKey(stage, cp.entry, "served"))
	return cp, err == nil
}

// fitsHeldBody verifies the exact served text or the runner's deterministic
// budget cut. The authenticated envelope fixes the available escaped bytes.
// Never compare a prefix against an unrelated upload.
func (pr *pullRequestBody) fitsHeldBody(held string) bool {
	if pr.PRBodyRawBytes != nil && *pr.PRBodyRawBytes != len(held) {
		return false
	}
	switch pr.PRBodyStatus {
	case orchestrator.ChildPRAbsent:
		return held == "" && pr.Body == ""
	case orchestrator.ChildPRRecorded:
		return held != "" && pr.Body == held
	case orchestrator.ChildPRDropped:
		// An aggressive failure retry drops the text regardless of space.
		if pr.Outcome == "failed" {
			return held != "" && pr.Body == ""
		}
	case orchestrator.ChildPRTruncated:
	default:
		return false
	}
	// Strip just the variable fields' encoded sizes. The rest of the signed
	// envelope stays fixed, including all optional comparison metadata.
	const field = `,"body":`
	base := pr.requestBytes - len(pr.PRBodyStatus)
	if pr.Body != "" {
		quoted, _ := json.Marshal(pr.Body)
		base -= len(field) + len(quoted)
	}
	fits := func(status, body string) bool {
		quoted, _ := json.Marshal(body)
		return base+len(status)+len(field)+len(quoted) <= maxPullRequestBundleBytes
	}
	if fits(orchestrator.ChildPRRecorded, held) {
		return false
	}
	// Mirror the runner's two marker policies and search intervals. A
	// newline backoff can make a larger prefix fit when a smaller one did not.
	suffix := orchestrator.ChildPRCutSuffix
	hi := min(len(held)-1, orchestrator.MaxChildPushedPRBodyBytes-len(suffix))
	if pr.Outcome == "failed" {
		suffix = "\n\n_[truncated by the runner to fit the report size cap]_"
		hi = len(held)
	}
	candidate := func(end int) string {
		for end < len(held) && !utf8.RuneStart(held[end]) {
			end--
		}
		cut := held[:end]
		if pr.Outcome == "pushed" {
			if i := strings.LastIndexByte(cut, '\n'); i >= 0 && len(cut)-i <= 512 {
				cut = cut[:i]
			} else if digits := strings.TrimRight(cut, "0123456789"); strings.HasSuffix(digits, "#") {
				cut = digits[:len(digits)-1]
			}
		}
		return cut + suffix
	}
	const floor = 512
	best := -1
	if pr.Outcome == "pushed" && hi >= floor {
		if fits(orchestrator.ChildPRTruncated, candidate(hi)) {
			best = hi
		}
		hi--
	}
	if best < 0 {
		for lo := floor; lo <= hi; {
			mid := lo + (hi-lo)/2
			if fits(orchestrator.ChildPRTruncated, candidate(mid)) {
				best = mid
				lo = mid + 1
			} else {
				hi = mid - 1
			}
		}
	}
	if best < 0 {
		return held != "" && pr.PRBodyStatus == orchestrator.ChildPRDropped && pr.Body == ""
	}
	best = min(best, orchestrator.MaxChildPushedPRBodyBytes-len(suffix))
	return pr.PRBodyStatus == orchestrator.ChildPRTruncated && pr.Body == candidate(best)
}

// succeedChildPushStage handles the child-push success variant (#771): a
// decomposed child committed + pushed onto the shared parent branch (no PR)
// after the trace gate left the child implement stage in `running`. It drives
// the running → terminal transition via decideVariantStageAfterReport (a no-op
// if the stage already advanced — e.g. an older runner that never gated),
// writes a child_pushed audit entry pinning the shared-branch commit (and the
// slice agent's PR text, #5192) into the chain, fires the sticky status
// comment, and responds 200. No PR artifact, no pull_request_url backfill — the
// parent run opens the consolidated PR after all children settle.
//
// Order (#5192, the #4804 split succeedFixupPushStage uses): idempotency guard
// → lineage guard → edge → child_pushed row → orchestrator advance → notify →
// respond. The edge is decided and committed first, so a refused claim writes
// no row and fires no advance. Only the advance is deferred past the row: the
// last-settling child's synchronous Advance cascades through
// maybeAdvanceDecomposedParent into the parent's consolidated-PR open, which
// reads this row's pr_body, so advancing first would open the consolidated PR
// without this slice's Test plan and Notes. An append failure WARNs and the
// advance still fires — the edge is already committed, and a stranded child
// is worse than a consolidated PR missing one slice's text. A re-delivery after
// such a failure finds no row, takes decideVariantStageAfterReport's
// settled-stage branch (no second edge, a no-op advance) and backfills the row.
func (s *Server) succeedChildPushStage(w http.ResponseWriter, r *http.Request, runID uuid.UUID,
	stage *run.Stage, pr *pullRequestBody, authMethod string, actorKind audit.ActorKind, actorSubject *string) {
	stageID := stage.ID

	// Idempotency (#776): a runner retry after a 5xx — or a duplicate delivery —
	// must not append a second child_pushed audit entry or fire a redundant
	// status-comment update. Dedup on (stage_id, head_sha): an identical re-push
	// of the SAME commit is suppressed, but a genuine push of NEW work to the
	// shared parent branch carries a different head_sha and is still recorded.
	// Guard first, before advance/audit/notify, so the duplicate is a clean
	// no-op. Fail-open on a read error: a transient failure must never silently
	// drop a legitimate child-push report, so we WARN and fall through.
	if entries, err := s.cfg.AuditRepo.ListForRunByCategory(r.Context(), runID, "child_pushed"); err != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"child-push report: list child_pushed audit entries failed; proceeding without idempotency guard",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
	} else if childPushAlreadyRecorded(entries, stageID, pr.HeadSHA) {
		s.writeJSON(w, r, http.StatusOK, pullRequestChildPushResponse{
			StageID: stageID,
			Outcome: "pushed",
			Branch:  pr.Branch,
			HeadSHA: pr.HeadSHA,
		})
		return
	}

	// Branch lineage guard (ADR-035, #858). No PR number in the body — the
	// parent run opens the consolidated PR later — so the anchor resolves
	// from the run's tracked pull_request_url (0 = unknown → fail open). A
	// foreign commit on the shared branch fails the stage category-B here.
	respondPushed := func() {
		s.writeJSON(w, r, http.StatusOK, pullRequestChildPushResponse{
			StageID: stageID,
			Outcome: "pushed",
			Branch:  pr.Branch,
			HeadSHA: pr.HeadSHA,
		})
	}
	if !s.verifyBranchLineage(r.Context(), runID, stage, pr.HeadSHA, 0) {
		respondPushed()
		return
	}

	proceed, advance := s.decideVariantStageAfterReport(w, r, runID, stage, pr, respondPushed)
	if !proceed {
		return
	}

	handoff := s.childHandoff(r.Context(), stage, pr, authMethod)
	auditFields := map[string]any{
		"run_id":              runID.String(),
		"stage_id":            stageID.String(),
		"branch":              pr.Branch,
		"head_sha":            pr.HeadSHA,
		"base_sha":            pr.BaseSHA,
		"files_changed_count": pr.FilesChangedCount,
		"auth_method":         authMethod,
	}
	// #5192: the slice agent's footer-free PR text, bounded for the chain and
	// spliced into the parent's consolidated PR body. Only a non-empty body is
	// written, so "no text" stays an ABSENT key rather than an empty string.
	if pr.Body != "" {
		auditFields[orchestrator.ChildPushedPRBodyKey] = orchestrator.ClampChildPushedPRBody(pr.Body)
	}
	maps.Copy(auditFields, handoff.fields)
	auditPayload, _ := json.Marshal(auditFields)
	if entry, err := s.cfg.AuditRepo.AppendChained(r.Context(), audit.ChainAppendParams{
		RunID:        runID,
		StageID:      &stageID,
		Timestamp:    time.Now().UTC(),
		Category:     "child_pushed",
		ActorKind:    &actorKind,
		ActorSubject: actorSubject,
		Payload:      auditPayload,
	}); err != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"child-push report: append audit entry failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
	} else if handoff.report.Signed {
		s.recordChildPRReport(r.Context(), stage, entry, handoff.report)
	}

	// #5192: the deferred advance fires only AFTER the row, so the cascade into
	// the parent's consolidated-PR open reads this slice's pr_body. Fired
	// unconditionally: the edge is already committed, so an append failure must
	// not strand the child. A no-op unless this report won a gateless edge.
	advance()

	s.notifyStatusUpdate(r.Context(), runID, "child_pushed")

	respondPushed()
}

// pullRequestFixupPushResponse is the 200 body for the fix-up push success
// variant (#794): a fix-up re-dispatch pushed onto the EXISTING PR branch and
// the fix-up stage transitioned terminally. HeadSHA echoes the pushed commit.
type pullRequestFixupPushResponse struct {
	StageID uuid.UUID `json:"stage_id"`
	Outcome string    `json:"outcome"`
	Branch  string    `json:"branch"`
	HeadSHA string    `json:"head_sha"`
}

// succeedFixupPushStage handles the fix-up push success variant (#794): a
// fix-up re-dispatch committed + pushed onto the EXISTING PR branch (no new PR)
// after the trace gate left the fix-up implement stage in `running`. It drives
// the running → terminal transition via decideVariantStageAfterReport (a no-op
// if the stage already advanced — e.g. an older runner that never gated), writes
// a fixup_pushed audit entry pinning the pushed commit into the chain, fires the
// sticky status comment, and responds 200. No PR artifact, no pull_request_url
// backfill — the PR already exists and tracks this branch. The terminal
// transition is what the advisory implement re-review (fired at trace time)
// keys off; deferring it here is the #794 fix.
//
// Order (#4804): edge → fixup_pushed row → acceptance re-open → orchestrator
// advance. The edge is decided and committed first, so a refused claim re-opens
// nothing; only the advance is deferred, for two reasons. (1) With the re-open
// before the advance, the walk sees the re-opened acceptance as the next pending
// stage: a local run parks it at awaiting_host_dispatch (no anchor; the
// host-dispatch marker writes one at the spawn), a github_actions run dispatches
// it as a first-time acceptance, and, when Orchestrator.Artifacts is wired and
// the approved plan is empty-criteria or all-skip-with-basis, the walk
// re-short-circuits it straight to succeeded with a fresh not_validated verdict
// and opens the review gate, with no park. Advancing first instead walked a
// later review to awaiting_approval past the still-succeeded acceptance, and the
// re-open then stranded it pending. (2) With the advance after the fixup_pushed
// row, a github_actions acceptance_dispatched anchor lands at a higher sequence
// than the fix-up head, so the re-run verdict binds the new head. A gated
// implement stage takes no advance, so its re-opened acceptance stays pending
// behind the gate.
//
// It also calls maybeBackstopFixupReReview (#1932) as the SECOND implement
// re-review dispatch path: when the trace-time hook (#793) never fired for this
// pushed head — the fix-up's raw trace was routed to failStageCategoryB by a
// policy re-evaluation (a stale-base diff) before reaching the hook, then #788
// recovery restored the stage — the backstop re-arms the re-review off this
// report so implement_review_status reaches 'complete' and the audit-complete
// merge gate does not wedge on a 'pending' review that no trace dispatched. On
// the normal path (the trace-time hook already dispatched for this head) the
// backstop is a no-op, so review cost is unchanged.
//
// Idempotency-guarded on (stage_id, head_sha) mirroring succeedChildPushStage
// (#776): a runner retry after a 5xx — or a duplicate delivery — must not append
// a second fixup_pushed audit entry or fire a redundant status-comment update.
//
// A new report is admitted only when the forge confirms its head (ADR-141, see
// refuseUnverifiedReportedHead): a refusal writes no fixup_pushed entry and
// answers 200 outcome failed, 409 or 503 instead of the path described above.
func (s *Server) succeedFixupPushStage(w http.ResponseWriter, r *http.Request, runID uuid.UUID,
	stage *run.Stage, pr *pullRequestBody, authMethod string, actorKind audit.ActorKind, actorSubject *string) {
	stageID := stage.ID

	// Dedup on (stage_id, head_sha): an identical re-push of the SAME commit is
	// suppressed, but a genuine push of NEW work carries a different head_sha
	// and is still recorded. Guard first, before advance/audit/notify. Fail-open
	// on a read error: WARN and fall through so a transient failure never drops a
	// legitimate fix-up-push report.
	if entries, err := s.cfg.AuditRepo.ListForRunByCategory(r.Context(), runID, "fixup_pushed"); err != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"fix-up push report: list fixup_pushed audit entries failed; proceeding without idempotency guard",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
	} else if childPushAlreadyRecorded(entries, stageID, pr.HeadSHA) {
		s.writeJSON(w, r, http.StatusOK, pullRequestFixupPushResponse{
			StageID: stageID,
			Outcome: "fixup_pushed",
			Branch:  pr.Branch,
			HeadSHA: pr.HeadSHA,
		})
		return
	}

	// Forge-confirmed report admission (ADR-141): after the dedup so a replay
	// stays a 200, before the lineage guard and every later effect.
	if s.refuseUnverifiedReportedHead(w, r, runID, stage, pr, authMethod, actorKind, actorSubject, reportedHeadFixupPush) {
		return
	}

	// Branch lineage guard (ADR-035, #858). The PR already exists and the
	// run tracks its pull_request_url, so the anchor resolves to the PR's
	// base ref (0 = no body PR number → resolved from the run). A foreign
	// commit on the PR branch fails the stage category-B here instead of
	// advancing the fix-up review gate.
	respondFixupPushed := func() {
		s.writeJSON(w, r, http.StatusOK, pullRequestFixupPushResponse{
			StageID: stageID,
			Outcome: "fixup_pushed",
			Branch:  pr.Branch,
			HeadSHA: pr.HeadSHA,
		})
	}
	if !s.verifyBranchLineage(r.Context(), runID, stage, pr.HeadSHA, 0) {
		respondFixupPushed()
		return
	}

	proceed, advance := s.decideVariantStageAfterReport(w, r, runID, stage, pr, respondFixupPushed)
	if !proceed {
		return
	}

	auditFields := map[string]any{
		"run_id":              runID.String(),
		"stage_id":            stageID.String(),
		"branch":              pr.Branch,
		"head_sha":            pr.HeadSHA,
		"base_sha":            pr.BaseSHA,
		"files_changed_count": pr.FilesChangedCount,
		"auth_method":         authMethod,
	}
	// Near-deterministic fix-up apply provenance (#1165/#1213): record whether the
	// fix-up collapsed to a deterministic git-apply or fell back to the agent.
	// Only the fixup_pushed variant carries it, and only when the runner reports a
	// recognized value — an absent or unknown apply_path leaves the key off the
	// entry rather than persisting a bogus discriminator.
	if ap := normalizeFixupApplyPath(pr.ApplyPath); ap != "" {
		auditFields["apply_path"] = ap
	}
	// #5825: the fix-up head's attested patch-coverage outcome, key omitted
	// when the runner sent none.
	stampPatchCoverageOutcome(auditFields, pr.PatchCoverageOutcome)
	auditPayload, _ := json.Marshal(auditFields)
	if _, err := s.cfg.AuditRepo.AppendChained(r.Context(), audit.ChainAppendParams{
		RunID:        runID,
		StageID:      &stageID,
		Timestamp:    time.Now().UTC(),
		Category:     "fixup_pushed",
		ActorKind:    &actorKind,
		ActorSubject: actorSubject,
		Payload:      auditPayload,
	}); err != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"fix-up push report: append audit entry failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
	}

	// #1682 Option A: a fix-up routed AFTER acceptance already settled pushes a
	// new head, so the recorded acceptance verdict now corresponds to a stale
	// commit. Invalidate + re-open the settled acceptance stage so the operator
	// re-validates against the final commit rather than merging with stale
	// evidence. No-op for a pre-acceptance fix-up (guarded inside).
	reopenedStageID, reopened := s.reopenAcceptanceOnFixupPush(r.Context(), runID, pr.HeadSHA)
	// #4804: the deferred orchestrator advance fires only AFTER the re-open, so
	// the walk reaches the re-opened acceptance as the next pending stage instead
	// of walking a later review past it and stranding it pending. A no-op unless
	// this report won a gateless edge.
	advance()
	// #5308: page the operator when the re-opened acceptance is left waiting on a
	// dispatch no dispatcher will perform. The check runs AFTER the #4804 advance
	// because only the post-advance stage state tells parked from dispatched from
	// re-short-circuited. Idempotent: a re-delivered report is short-circuited by
	// the (stage_id, head_sha) dedup, and a second re-open is refused, so reopened
	// is false.
	if reopened {
		s.pageAcceptanceReopenAwaitingOperator(r.Context(), runID, reopenedStageID, pr.HeadSHA)
	}

	// #1682 AC3: re-post fishhawk_audit_complete for the NEW head. The local
	// runner does not round-trip a GitHub `synchronize` webhook, so without
	// this the required Check Run stays pinned to the stale PR-open head. The
	// publisher's head resolver now prefers the newest fixup_pushed head.
	s.recomputeAndPublishAuditComplete(r.Context(), runID)

	// #1932: re-arm the post-fix-up implement re-review when the trace-time hook
	// (#793) never fired for this pushed head (a category-B raw trace routed past
	// the review hook, then #788 recovery restored the stage). Placed after the
	// fixup_pushed audit entry so a fishhawk_await_audit anchored on fixup_pushed
	// observes the backstop's implement_review_started strictly after its anchor;
	// the (stage_id, head_sha) dedup early-return above structurally prevents this
	// from running twice on a redelivered report. A no-op on the normal path where
	// the trace-time hook already dispatched for this head.
	s.maybeBackstopFixupReReview(r.Context(), runID, stage, pr.HeadSHA, pr.BaseSHA)

	// Permission-drift check over this pass's delta (E80.4 / #3761): base is
	// the previous branch head, head the pushed fix-up commit.
	s.checkPermissionDrift(r.Context(), permissionDriftRequest{
		RunID: runID, StageID: stageID, Base: pr.BaseSHA, Head: pr.HeadSHA,
		Trigger: permissionDriftTriggerFixupPushed,
	})

	s.notifyOperatorVisible(r.Context(), runID, CategoryFixupPushed)

	respondFixupPushed()
}

// pullRequestFixupNoChangesResponse is the 200 body for the fix-up no-changes
// variant (#856): a fix-up re-dispatch produced no changes and the fix-up stage
// transitioned terminally. No head_sha — the branch tip is unchanged.
type pullRequestFixupNoChangesResponse struct {
	StageID uuid.UUID `json:"stage_id"`
	Outcome string    `json:"outcome"`
	Branch  string    `json:"branch"`
}

// succeedFixupNoChangesStage handles the fix-up no-changes variant (#856): a
// fix-up re-dispatch produced no changes (the fix-up pass committed nothing)
// after the trace gate left the fix-up implement stage in `running`. It drives
// the running → terminal transition via advanceVariantStageAfterReport (which
// re-parks the review gate pending → awaiting_approval), writes a
// fixup_no_changes audit entry, fires the sticky status comment, and responds
// 200. No PR artifact, no pull_request_url backfill — the PR already exists and
// its branch tip is unchanged. Without this the stage hangs in `running` until
// the SLA watchdog reaps it, stranding the review stage in `pending`.
//
// This mirrors succeedFixupPushStage minus the head-keyed dedup and the
// verifyBranchLineage guard. Both are skipped DELIBERATELY: no new commit
// landed, so there is no head_sha to key on (the idempotency guard is therefore
// keyed on the fix-up routing window, fixupNoChangesReplay, #5496) and the
// branch tip is unchanged from the last vouched head (the pull_request_opened
// or a prior fixup_pushed audit entry already vouched it).
// A foreign commit on the branch is still caught by the next real push's lineage
// guard and the merge gate (ADR-036). This is a documented trade-off, not a
// verified claim; a reviewer can challenge it here.
func (s *Server) succeedFixupNoChangesStage(w http.ResponseWriter, r *http.Request, runID uuid.UUID,
	stage *run.Stage, pr *pullRequestBody, authMethod string, actorKind audit.ActorKind, actorSubject *string) {
	stageID := stage.ID

	// Window-keyed idempotency (#5496): a runner retry after a 5xx — or a
	// duplicate delivery — must not append a second fixup_no_changes audit entry
	// or fire a redundant status-comment update. Unlike the fixup_pushed path
	// there is no head_sha to key on (no commit landed), so dedup on the fix-up
	// routing window: fixupNoChangesReplay answers whether this window's row (or,
	// on a stage that is not running, any row) already landed. A later no-change
	// window on the same stage records its own row. Guard first, before
	// advance/audit/notify. Fail-open on either read error: WARN and fall through
	// so a transient failure never drops a legitimate report.
	if s.fixupNoChangesAlreadyRecorded(r.Context(), runID, stage) {
		s.writeJSON(w, r, http.StatusOK, pullRequestFixupNoChangesResponse{
			StageID: stageID,
			Outcome: "fixup_no_changes",
			Branch:  pr.Branch,
		})
		return
	}

	if !s.advanceVariantStageAfterReport(w, r, runID, stage, pr, func() {
		s.writeJSON(w, r, http.StatusOK, pullRequestFixupNoChangesResponse{
			StageID: stageID,
			Outcome: "fixup_no_changes",
			Branch:  pr.Branch,
		})
	}) {
		return
	}

	auditPayload, _ := json.Marshal(map[string]any{
		"run_id":              runID.String(),
		"stage_id":            stageID.String(),
		"branch":              pr.Branch,
		"base_sha":            pr.BaseSHA,
		"files_changed_count": pr.FilesChangedCount,
		"auth_method":         authMethod,
	})
	if _, err := s.cfg.AuditRepo.AppendChained(r.Context(), audit.ChainAppendParams{
		RunID:        runID,
		StageID:      &stageID,
		Timestamp:    time.Now().UTC(),
		Category:     "fixup_no_changes",
		ActorKind:    &actorKind,
		ActorSubject: actorSubject,
		Payload:      auditPayload,
	}); err != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"fix-up no-changes report: append audit entry failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
	}

	s.notifyStatusUpdate(r.Context(), runID, "fixup_no_changes")

	s.writeJSON(w, r, http.StatusOK, pullRequestFixupNoChangesResponse{
		StageID: stageID,
		Outcome: "fixup_no_changes",
		Branch:  pr.Branch,
	})
}

// pullRequestScopeParkResponse is the 200 body for the scope-completeness
// park variant (#1231): the implement stage parked in
// awaiting_scope_decision with its verified commit held on the run branch.
// HeadSHA echoes the held commit; the operator decides exempt-or-fail.
type pullRequestScopeParkResponse struct {
	StageID uuid.UUID `json:"stage_id"`
	Outcome string    `json:"outcome"`
	Branch  string    `json:"branch"`
	HeadSHA string    `json:"head_sha"`
}

// scopeCompletenessParker is the OPTIONAL concrete-repo capability the
// park handler type-asserts (postgresRepo.ParkScopeCompletenessAndAppend):
// it atomically transitions the implement stage running →
// awaiting_scope_decision, writes the held-commit park payload, and
// appends the scope_completeness_parked audit entry in one transaction.
// In-memory fakes that don't implement it fall back to the two-step path.
type scopeCompletenessParker interface {
	ParkScopeCompletenessAndAppend(ctx context.Context, stageID uuid.UUID, park run.ScopeCompletenessPark, p audit.ChainAppendParams) (*run.Stage, bool, error)
}

// parkScopeCompletenessStage handles the scope-completeness park variant
// (#1231): the runner reports {outcome:"scope_park"} after its committed-
// tree gate failed ONLY on the missing-declared-scope-file check and it
// pushed the gate-verified commit to the run branch (no PR). It records
// the held-commit ScopeCompletenessPark payload, transitions the implement
// stage running → awaiting_scope_decision, and appends a
// scope_completeness_parked audit entry — leaving the run parked for an
// in-band operator exempt-or-fail decision (no PR artifact, no
// pull_request_url backfill — there is no PR).
//
// Atomicity + idempotency live in the parker capability's compare-and-set:
// a duplicate runner delivery that arrives after the stage already left
// running observes won=false and is a clean idempotent no-op. A repo that
// doesn't implement the capability (in-memory fakes) degrades to a two-
// step transition + best-effort audit append.
func (s *Server) parkScopeCompletenessStage(w http.ResponseWriter, r *http.Request, runID uuid.UUID,
	stage *run.Stage, pr *pullRequestBody, authMethod string, actorKind audit.ActorKind, actorSubject *string) {
	stageID := stage.ID
	park := run.ScopeCompletenessPark{
		HeldCommitSHA:   pr.HeadSHA,
		RunBranch:       pr.Branch,
		VerifiedTreeSHA: pr.VerifiedTreeSHA,
		// #2563: persist the base commit the held commit was built on so the
		// exempt resume ships it as the artifact's base_sha. The scope_park
		// validate() arm already requires pr.BaseSHA to be non-empty, so every
		// park recorded from now on carries it; pre-#2563 rows fall back to the
		// scope_completeness_parked audit payload's base_sha.
		BaseSHA:      pr.BaseSHA,
		MissingPaths: pr.MissingPaths,
		// #2501: the assertion-class shortfall rides the same JSONB payload.
		UnsatisfiedAssertions: toRunUnsatisfiedAssertions(pr.UnsatisfiedAssertions),
		// #2548: so does the build-required class, plus its sibling-slice
		// attribution resolved just below.
		BuildRequiredPaths: pr.BuildRequiredPaths,
		// #2570: the agent-authored PR text, so an EXEMPT resume opens a real
		// pull request instead of the placeholder. Decoded off the SUCCESS
		// artifact's existing title/body fields — no new decode field — and empty
		// on a pre-#2570 runner, where the resume takes the issue-context
		// fallback. PRBody is footer-free by wire contract.
		PRTitle: pr.Title,
		PRBody:  pr.Body,
	}

	// #2548: attribute each build-required path to the sibling slice that owns
	// it, from the parent's approved decomposition. A best-effort read whose
	// every degrade yields an unattributed park — never a lost one. Resolved
	// BEFORE the park write so the persisted payload, the parked audit entry,
	// and the parent-side signal all carry byte-identical attribution.
	var childRun *run.Run
	if len(pr.BuildRequiredPaths) > 0 {
		if rr, err := s.cfg.RunRepo.GetRun(r.Context(), runID); err != nil {
			s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
				"scope-completeness park report: load run for build-required attribution failed",
				slog.String("run_id", runID.String()),
				slog.String("error", err.Error()))
		} else {
			childRun = rr
		}
		park.OwningSlices = s.attributeBuildRequiredPaths(r.Context(), childRun, pr.BuildRequiredPaths)
	}

	payloadMap := map[string]any{
		"run_id":                 runID.String(),
		"stage_id":               stageID.String(),
		"branch":                 pr.Branch,
		"head_sha":               pr.HeadSHA,
		"base_sha":               pr.BaseSHA,
		"verified_tree_sha":      pr.VerifiedTreeSHA,
		"missing_paths":          pr.MissingPaths,
		"unsatisfied_assertions": pr.UnsatisfiedAssertions,
		"auth_method":            authMethod,
	}
	// #2548: GATED on a non-empty class, mirroring
	// writeScopeCompletenessDecisionAudit, so the two OLDER park classes' PARKED
	// entries stay BYTE-IDENTICAL. This payload is a raw map, not the omitempty
	// park struct, so writing the two keys unconditionally emitted two JSON nulls
	// onto every missing-paths / binding-assertion parked entry — a wire-visible
	// change on paths #2548 promised not to touch.
	if len(pr.BuildRequiredPaths) > 0 {
		payloadMap["build_required_paths"] = pr.BuildRequiredPaths
		payloadMap["owning_slices"] = park.OwningSlices
	}
	// #2570: the agent-authored PR text, each key GATED on non-empty for the same
	// reason as build_required_paths above — this payload is a raw map, not the
	// omitempty park struct, so writing them unconditionally would stamp two JSON
	// nulls onto every pre-#2570-shaped parked entry. The park ROW is the primary
	// carrier; these keys are the legacy-row ladder's fallback (mirroring the
	// #2563 base_sha ladder), read by resolveHeldCommitExemption when a park row
	// predates the struct fields.
	if pr.Title != "" {
		payloadMap["pr_title"] = pr.Title
	}
	if pr.Body != "" {
		payloadMap["pr_body"] = pr.Body
	}
	// A required review known at park time survives the exempt resume (ADR-140
	// (#5047) D9). A park reporting a non-empty obligation withholds base_sha from
	// the two places an older resolver reads, so its exempt retry takes its existing
	// no-base refusal and re-runs the agent rather than dropping the review; only the
	// current resolver reads the true value, under its own key. No field holds a false
	// value. An invalid report is left out, but still withholds the base.
	parkObligationValid := false
	if pr.ReviewObligation != nil && validateReviewObligationReport(pr.ReviewObligation, resumeKindPROpen, pr.HeadSHA, stage) == nil {
		parkObligationValid = true
		payloadMap["review_obligation"] = pr.ReviewObligation
	}
	if parkObligationWithholdsBase(pr.ReviewObligation) {
		park.BaseSHA = ""
		delete(payloadMap, "base_sha")
		if parkObligationValid {
			payloadMap["required_review_base_sha"] = pr.BaseSHA
		}
	}
	auditPayload, _ := json.Marshal(payloadMap)
	appendParams := audit.ChainAppendParams{
		RunID:        runID,
		StageID:      &stageID,
		Timestamp:    time.Now().UTC(),
		Category:     CategoryScopeCompletenessParked,
		ActorKind:    &actorKind,
		ActorSubject: actorSubject,
		Payload:      auditPayload,
	}

	if parker, ok := s.cfg.RunRepo.(scopeCompletenessParker); ok {
		if _, _, err := parker.ParkScopeCompletenessAndAppend(r.Context(), stageID, park, appendParams); err != nil {
			s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
				"scope-completeness park report: park stage failed",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
				slog.String("error", err.Error()))
		}
		// #2548 PARK-TIME parent signal: emitted here, not only from the
		// orchestrator, because maybeAdvanceDecomposedParent is reached ONLY from
		// completeRun on a child's TERMINAL transition. A parked child does not
		// complete, so if this child is the LAST non-terminal sibling that hook
		// never fires again and an orchestrator-only emission would leave the
		// parent waiting with nothing on its chain.
		s.emitParentAwaitingChildScopeDecision(r.Context(), childRun, stageID, park)
		s.notifyStatusUpdate(r.Context(), runID, "scope_parked")
		s.writeJSON(w, r, http.StatusOK, pullRequestScopeParkResponse{
			StageID: stageID,
			Outcome: "scope_park",
			Branch:  pr.Branch,
			HeadSHA: pr.HeadSHA,
		})
		return
	}

	// Fallback (in-memory fakes): two-step transition + best-effort audit.
	if stage.Type == run.StageTypeImplement && stage.State == run.StageStateRunning {
		if _, err := s.cfg.RunRepo.TransitionStage(r.Context(), stageID, run.StageStateAwaitingScopeDecision, nil); err != nil {
			s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
				"scope-completeness park report: transition to awaiting_scope_decision failed",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
				slog.String("error", err.Error()))
		}
	}
	if _, err := s.cfg.AuditRepo.AppendChained(r.Context(), appendParams); err != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"scope-completeness park report: append audit entry failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
	}

	// #2548 PARK-TIME parent signal — see the parker branch above.
	s.emitParentAwaitingChildScopeDecision(r.Context(), childRun, stageID, park)
	s.notifyStatusUpdate(r.Context(), runID, "scope_parked")
	s.writeJSON(w, r, http.StatusOK, pullRequestScopeParkResponse{
		StageID: stageID,
		Outcome: "scope_park",
		Branch:  pr.Branch,
		HeadSHA: pr.HeadSHA,
	})
}

// parkObligationWithholdsBase reports a park whose base_sha an older resolver must
// not read. Validity does not matter: a non-empty set is never resumed unreviewed.
func parkObligationWithholdsBase(o *reviewObligation) bool {
	return o != nil && len(o.SupplementalScopeExemptions) > 0
}

// auditEntryForStage reports whether any of the entries belongs to the given
// stage. It is the stage-keyed idempotency primitive for
// conflict_resolution_pushed, an outcome with a ceiling of one whose report is
// stage-unique: a single prior entry for the stage means the report already
// landed. fixup_no_changes is window-keyed instead (fixupNoChangesReplay,
// #5496). Entries are sequence-ascending per ListForRunByCategory's contract;
// nil/mismatched StageIDs are skipped.
func auditEntryForStage(entries []*audit.Entry, stageID uuid.UUID) bool {
	for _, e := range entries {
		if e.StageID != nil && *e.StageID == stageID {
			return true
		}
	}
	return false
}

// fixupNoChangesAlreadyRecorded reads the two categories fixupNoChangesReplay
// needs and reports a replay. Either read failing is FAIL-OPEN, the dedupe's
// long-standing policy: it WARNs naming the category and reports false, so a
// transient read failure never drops a legitimate report. The cost is a possible
// duplicate row, which every reader already tolerates per window.
func (s *Server) fixupNoChangesAlreadyRecorded(ctx context.Context, runID uuid.UUID, stage *run.Stage) bool {
	var lists [2][]*audit.Entry
	for i, category := range []string{CategoryFixupNoChanges, CategoryStageFixupTriggered} {
		entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, category)
		if err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"fix-up no-changes report: list "+category+" audit entries failed; proceeding without idempotency guard",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stage.ID.String()),
				slog.String("error", err.Error()))
			return false
		}
		lists[i] = entries
	}
	return fixupNoChangesReplay(lists[0], lists[1], stage)
}

// fixupNoChangesReplay reports whether a fixup_no_changes report for stage is a
// replay of a report that already landed (#856), keyed on the fix-up routing
// window (#5496). The newest same-stage stage_fixup_triggered entry opens the
// live window. A same-stage fixup_no_changes row sequenced after it is this
// window's report, so a retry is a replay. A stage with no trigger at all keeps
// the legacy stage-keyed rule: any same-stage row is a replay.
//
// The staleWindow arm: on a stage that is NOT running, any same-stage row is a
// replay, which preserves the pre-#5496 stage-keyed answer for every
// non-running stage. It covers pending AND the terminal states (succeeded,
// failed, cancelled), and the parked awaiting_* states too. Pending is the
// delayed retry of window N's report after window N+1's trigger re-opened the
// stage (run.FixupStage leaves it pending until dispatch): admitting it would
// write a row inside window N+1 and spend that trigger before its pass runs. A
// terminal or parked stage has no running pass for the report to settle, so a
// late report there keeps the no-op answer rather than writing a row the
// settled-stage path would record against a pass that never ran. Only a
// RUNNING stage whose rows all belong to earlier windows is a new report.
//
// noChanges and triggers are ListForRunByCategory results; nil or mismatched
// StageIDs are skipped.
func fixupNoChangesReplay(noChanges, triggers []*audit.Entry, stage *run.Stage) bool {
	var newest int64
	found := false
	for _, e := range triggers {
		if e.StageID != nil && *e.StageID == stage.ID && (!found || e.Sequence > newest) {
			newest, found = e.Sequence, true
		}
	}
	for _, e := range noChanges {
		if e.StageID == nil || *e.StageID != stage.ID {
			continue
		}
		if inWindow := !found || e.Sequence > newest; inWindow {
			return true
		}
		if staleWindow := stage.State != run.StageStateRunning; staleWindow {
			return true
		}
	}
	return false
}

// childPushAlreadyRecorded reports whether a child_pushed audit entry for the
// given stage with the same head_sha already exists, so a runner retry or a
// duplicate delivery can be suppressed (#776). It mirrors pickRedactedTraceHash
// (trace.go): the entries are sequence-ascending per ListForRunByCategory's
// contract, and we skip any whose StageID is nil or mismatched. The keying is
// (stage_id, head_sha) — a NEW push to the shared parent branch carries a
// different head_sha and is not suppressed.
func childPushAlreadyRecorded(entries []*audit.Entry, stageID uuid.UUID, headSHA string) bool {
	for _, e := range entries {
		if e.StageID == nil || *e.StageID != stageID {
			continue
		}
		var payload struct {
			HeadSHA string `json:"head_sha"`
		}
		if err := json.Unmarshal(e.Payload, &payload); err != nil {
			continue
		}
		if payload.HeadSHA == headSHA {
			return true
		}
	}
	return false
}

// failPullRequestStage handles the failure-report variant (#742): the
// runner's commit/push/PR-open step failed after the trace gate left the
// implement stage in `running`. It fails the stage with the reported
// category (C is retryable via the failed → pending path; B parks for
// re-scope), advances the run so the orchestrator walks it forward, records
// a pull_request_failed audit entry pinning the runner's reason into the
// chain, and responds 200. The stage row carries the canonical category +
// reason; this never reaches review:awaiting_approval with a null PR.
func (s *Server) failPullRequestStage(w http.ResponseWriter, r *http.Request, runID uuid.UUID,
	stage *run.Stage, pr *pullRequestBody, authMethod string, actorKind audit.ActorKind, actorSubject *string) {
	s.failPullRequestStageWith(w, r, runID, stage, pr, authMethod, actorKind, actorSubject, failPullRequestOpts{})
}

// failPullRequestOpts are the two adjustments a reported-head refusal
// (reported_head.go, ADR-141) makes to the failure path. The zero value is the
// runner's own failure report, byte-identical to failPullRequestStage.
type failPullRequestOpts struct {
	// skipFixupRecovery gates the fix-up recovery arm alone.
	// maybeRecoverFixupFailure restores from the newest trigger without asking
	// whether that pass settled, so a category-C refusal on a spent trigger
	// would otherwise be undone from a stale anchor. The merge-candidate and
	// conflict arms keep their order and still run.
	skipFixupRecovery bool
	// appendFailureAttrs, when set, replaces the run and stage attributes on the
	// WARN for a pull_request_failed append failure, so that evidence failure
	// still names the run, the stage and both heads.
	appendFailureAttrs []slog.Attr
}

// failPullRequestStageWith is failPullRequestStage's body; see that function.
func (s *Server) failPullRequestStageWith(w http.ResponseWriter, r *http.Request, runID uuid.UUID,
	stage *run.Stage, pr *pullRequestBody, authMethod string, actorKind audit.ActorKind, actorSubject *string, opts failPullRequestOpts) {
	handoff := s.childHandoff(r.Context(), stage, pr, authMethod)
	cat := run.FailureC
	if pr.Category == "B" {
		cat = run.FailureB
	}
	// newlyFailedC: THIS report moved the stage to failed category C. Only such
	// a report may arm a reverify checkpoint (#4190): a stage the trace upload
	// already failed (a category-B policy violation or a gating-review reject)
	// must never be served its rejected tree on a later override retry.
	// FailStage's success alone does NOT prove "newly": a same-state re-apply
	// is an idempotent no-op that returns nil (run.ValidStageTransition), so
	// the stage's state as the handler loaded it decides. The runner ships its
	// trace and awaits the response before sending this report, so a trace-time
	// failure is already visible at that load. Read before FailStage, which may
	// update the same *Stage in place.
	wasFailed := stage.State == run.StageStateFailed
	newlyFailedC := false
	// A required review reported with the held commit (ADR-140 (#5047) D9) is read
	// here, before FailStage may update the same *Stage. An invalid report cannot bind
	// this stage and is never laundered onto any carrier.
	obligationInvalid := false
	if pr.ReviewObligation != nil && pr.Branch != "" && pr.HeadSHA != "" {
		if verr := validateReviewObligationReport(pr.ReviewObligation, pr.ResumeKind, pr.HeadSHA, stage); verr != nil {
			obligationInvalid = true
			s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
				"pull-request failure report: review obligation refused; recording no checkpoint",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stage.ID.String()),
				slog.String("error", verr.Error()))
		}
	}
	obligatedCheckpoint := !obligationInvalid && pr.Branch != "" && pr.HeadSHA != "" &&
		reviewObligationKnowledge(pr.ReviewObligation) == obligationKnownRequired &&
		(pr.ResumeKind == "" || pr.ResumeKind == resumeKindPush)
	if _, err := run.FailStage(r.Context(), s.cfg.RunRepo, stage.ID, cat, pr.Reason); err != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"pull-request failure report: fail stage failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stage.ID.String()),
			slog.String("error", err.Error()))
	} else {
		newlyFailedC = cat == run.FailureC && !wasFailed
	}

	// Fix-up recovery (#788): a push_fixup fix-up re-dispatch whose
	// commit/push/compile-gate step fails reaches here after FailStage lands the
	// implement stage in `failed`. If this is a failed fix-up re-dispatch,
	// maybeRecoverFixupFailure restores the run to its pre-fix-up review gate
	// (implement → succeeded, review → awaiting_approval) and we SKIP the
	// run-failing Advance below so the run stays `running` and the original
	// mergeable PR is not orphaned. A non-fix-up PR-open failure (the common
	// case) returns false and the orchestrator Advance runs unchanged. The
	// pull_request_failed audit entry is still written either way — it is the
	// honest record that the commit/push/PR-open step failed.
	// Conflict-resolution recovery (#3202) runs FIRST, ahead of the fix-up
	// recovery. A stage can carry BOTH trigger categories (an ordinary fix-up
	// earlier, a conflict-resolution pass now), and the two read DIFFERENT
	// restore anchors from their own trigger payloads. Consulting the fix-up
	// anchor first would restore this failed pass from the STALE fix-up
	// trigger's prior_state and re-parked review stage. maybeRecover-
	// ConflictResolutionFailure returns false whenever there is no LIVE
	// conflict-resolution trigger (including one a prior failure already
	// consumed), so an ordinary fix-up failure falls through unchanged.
	// Merge-candidate verify recovery (ADR-090 D3) runs ahead of both: a
	// crashed verify-only pass writes merge_candidate_verified{not_executed}
	// (so its head is re-triggerable rather than read as in flight forever)
	// and restores the pre-pass gate from ITS OWN trigger's anchors. It keys
	// on a LIVE merge-candidate trigger for this stage, so every other failure
	// — a decomposition child's pull_request_failed (#4079) included — falls
	// through unchanged.
	recovered := s.maybeRecoverMergeCandidateVerifyFailure(r.Context(), runID, stage.ID, pr.Reason)
	if !recovered {
		recovered = s.maybeRecoverConflictResolutionFailure(r.Context(), runID, stage.ID, pr.Reason)
	}
	if !recovered && !opts.skipFixupRecovery {
		recovered = s.maybeRecoverFixupFailure(r.Context(), runID, stage.ID)
	}

	// Advance the run so the orchestrator walks it forward — without this the
	// run stays pending/running after the stage fails. Best-effort, mirroring
	// the trace handler's advanceAfterFailure. Skipped on recovery: the stage
	// is no longer failed, so advancing would not fail the run, but skipping
	// keeps the intent explicit and avoids a redundant walk.
	if !recovered && s.cfg.Orchestrator != nil {
		if _, err := s.cfg.Orchestrator.Advance(r.Context(), runID); err != nil {
			s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
				"pull-request failure report: orchestrator advance failed",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stage.ID.String()),
				slog.String("error", err.Error()))
		}
	}

	stageID := stage.ID
	payloadFields := map[string]any{
		"run_id":      runID.String(),
		"stage_id":    stageID.String(),
		"category":    pr.Category,
		"reason":      pr.Reason,
		"auth_method": authMethod,
	}
	// PR-OPEN CHECKPOINT (#2169). A failure the runner reported AFTER
	// CommitAndPush already landed the gate-verified commit carries the pushed
	// coordinates, so record them into this entry. resolvePushCheckpointResume
	// reads them back at the next dispatch and re-dispatches the stage to
	// re-attempt only the idempotent OpenPR — no agent re-invocation.
	//
	// BOTH branch AND head_sha are required. A half-populated report is a runner
	// bug, and a checkpoint missing either coordinate cannot be resumed (there is
	// nothing to probe, or nothing to compare the tip against), so record NOTHING
	// rather than a partial one the gate would have to re-validate. Deliberately
	// NOT enforced in validate(): a 400 there would strand the implement stage in
	// `running` until the SLA watchdog reaps it, converting a runner bug into a
	// hung run. Recording nothing degrades to today's full agent re-run instead.
	//
	// E45.86 / #3621 splits this by kind. A "push" report's coordinates go to a
	// SEPARATE audit category instead of this payload (see recordPushResume-
	// Checkpoint), as do a "reverify" report's (E83.80 / #4190, under
	// CategoryVerifyResumeCheckpoint), and a "push_discarded" report records no
	// checkpoint at all — only the verified_tree_discarded accounting row. All
	// three are handled below,
	// AFTER this entry is appended, so this payload keeps exactly the shape it
	// had before #3621 on every legacy path.
	//
	// THE GUARD IS AN ALLOW-LIST ON THE EMPTY KIND, not a deny-list of the two
	// known ones. This payload carries NO kind discriminator, so anything
	// recorded here is served as pr_open by newestPushCheckpoint, which derives
	// the kind from the CATEGORY alone. A deny-list would therefore LAUNDER any
	// FUTURE/unknown non-empty kind — emitted by a runner NEWER than this
	// backend — into a pr_open resume, and the prompt-side unknown-kind arm
	// could never fire to refuse it: it only ever sees a category-derived kind. An
	// unrecognized kind records NOTHING here and no checkpoint anywhere, so the
	// retry fails SAFE to a full agent re-run rather than opening a PR on a
	// branch whose push this backend cannot vouch for.
	//
	// A known-required report skips this payload too and is stored under its own
	// category below (the rollback property of ADR-140 (#5047) D9), and an invalid
	// obligation records no checkpoint of any kind.
	if pr.Outcome == "failed" && pr.Branch != "" && pr.HeadSHA != "" &&
		pr.ResumeKind == "" && !obligationInvalid && !obligatedCheckpoint {
		checkpoint := map[string]any{
			"branch":            pr.Branch,
			"head_sha":          pr.HeadSHA,
			"base_sha":          pr.BaseSHA,
			"verified_tree_sha": pr.VerifiedTreeSHA,
		}
		// #2570: the agent-authored PR text rides the checkpoint so the resume
		// opens a real pull request. Each key is GATED on non-empty so a
		// pre-#2570 checkpoint payload is BYTE-IDENTICAL (this is a raw map, not
		// an omitempty struct — writing them unconditionally would add two JSON
		// nulls to every existing checkpoint entry). Like the coordinates, NOT
		// enforced in validate(): a 400 would strand the stage in `running`.
		if pr.Title != "" {
			checkpoint["pr_title"] = pr.Title
		}
		if pr.Body != "" {
			checkpoint["pr_body"] = pr.Body
		}
		stampReviewObligation(checkpoint, pr)
		payloadFields["push_checkpoint"] = checkpoint
	}
	auditPayload, _ := json.Marshal(payloadFields)
	if _, err := s.cfg.AuditRepo.AppendChained(r.Context(), audit.ChainAppendParams{
		RunID:        runID,
		StageID:      &stageID,
		Timestamp:    time.Now().UTC(),
		Category:     "pull_request_failed",
		ActorKind:    &actorKind,
		ActorSubject: actorSubject,
		Payload:      auditPayload,
	}); err != nil {
		attrs := opts.appendFailureAttrs
		if len(attrs) == 0 {
			attrs = []slog.Attr{slog.String("run_id", runID.String()), slog.String("stage_id", stageID.String())}
		}
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"pull-request failure report: append audit entry failed",
			append(attrs[:len(attrs):len(attrs)], slog.String("error", err.Error()))...)
	}

	// ADR-140 (#5047) D9, AFTER the pull_request_failed entry so the carrier is
	// strictly NEWER. A reverify kind cannot reach it: its report validates only with
	// an empty set.
	if obligatedCheckpoint {
		kind := resumeKindPROpen
		if pr.ResumeKind == resumeKindPush {
			kind = resumeKindPush
		}
		s.recordReviewObligationCheckpoint(r.Context(), runID, stageID, kind, pushCheckpointPayload{
			Branch:          pr.Branch,
			HeadSHA:         pr.HeadSHA,
			BaseSHA:         pr.BaseSHA,
			VerifiedTreeSHA: pr.VerifiedTreeSHA,
			PRTitle:         pr.Title,
			PRBody:          pr.Body,
		}, pr.ReviewObligation, actorKind, actorSubject)
	}
	if obligationInvalid {
		s.appendVerifiedTreeDiscarded(r.Context(), runID, stageID, pushCheckpointPayload{
			Branch:          pr.Branch,
			HeadSHA:         pr.HeadSHA,
			BaseSHA:         pr.BaseSHA,
			VerifiedTreeSHA: pr.VerifiedTreeSHA,
		}, "review_obligation_invalid")
	}

	// E45.86 / #3621, AFTER the pull_request_failed entry so the checkpoint row
	// is strictly NEWER and wins the resolver's newest-wins comparison.
	resumeKind := pr.ResumeKind
	if obligationInvalid || obligatedCheckpoint {
		resumeKind = ""
	}
	switch resumeKind {
	case resumeKindPush:
		s.recordPushResumeCheckpoint(r.Context(), stage, handoff, CategoryPushResumeCheckpoint, resumeKindPush, pr, actorKind, actorSubject)
	case resumeKindReverify:
		// E83.80 / #4190: a verify-failed held commit. Its own category keeps a
		// reverted backend blind to it, exactly as for the push kind above.
		// Recorded ONLY when this report newly failed the stage category C
		// (newlyFailedC above); an already-failed stage or a FailStage error
		// records nothing, so the next retry is a full agent re-run.
		if newlyFailedC {
			s.recordPushResumeCheckpoint(r.Context(), stage, handoff, CategoryVerifyResumeCheckpoint, resumeKindReverify, pr, actorKind, actorSubject)
		}
	case resumeKindPushDiscarded:
		// A PERMANENT consume-side refusal: the runner declined to publish the
		// held commit and the recorded verified tree is being thrown away. Audit
		// the discard at the decline point (operator condition 2) and record NO
		// checkpoint, so the next retry is an honest full agent re-run.
		s.appendVerifiedTreeDiscarded(r.Context(), runID, stageID, pushCheckpointPayload{
			Branch:          pr.Branch,
			HeadSHA:         pr.HeadSHA,
			BaseSHA:         pr.BaseSHA,
			VerifiedTreeSHA: pr.VerifiedTreeSHA,
		}, "consume_refused_permanent")
	}

	s.notifyStatusUpdate(r.Context(), runID, "pr_failed")

	s.writeJSON(w, r, http.StatusOK, pullRequestFailureResponse{
		StageID:  stageID,
		Outcome:  "failed",
		Category: pr.Category,
	})
}

// recordPushResumeCheckpoint records a PUSH-KIND checkpoint (E45.86 / #3621)
// — or, with (CategoryVerifyResumeCheckpoint, resumeKindReverify), a
// REVERIFY-KIND one (E83.80 / #4190) — under its own audit category rather
// than on the pull_request_failed payload. The push call's payload is
// byte-identical to its pre-#4190 shape.
//
// THE SEPARATE CATEGORY IS THE ROLLBACK PROPERTY. A pre-#3621 backend's
// resolver walks pull_request_failed and reads push_checkpoint off it; it does
// not know CategoryPushResumeCheckpoint exists and never queries it. Because
// the sibling pull_request_failed entry carries NO push_checkpoint for this
// kind, a reverted backend sees no checkpoint at all and falls back to a full
// agent re-run — it can never read a never-pushed commit as a pr_open
// checkpoint and open a PR from it.
//
// Best-effort / warn-only, exactly like the pull_request_failed append above:
// the stage is already failed, and a missing checkpoint degrades to today's
// agent re-run rather than failing the report the recovery depends on.
func (s *Server) recordPushResumeCheckpoint(ctx context.Context, stage *run.Stage, handoff childHandoff,
	category, kind string, pr *pullRequestBody, actorKind audit.ActorKind, actorSubject *string) {
	if s.cfg.AuditRepo == nil || pr.Branch == "" || pr.HeadSHA == "" {
		return
	}
	runID, stageID := stage.RunID, stage.ID
	checkpoint := map[string]any{
		"branch":   pr.Branch,
		"head_sha": pr.HeadSHA,
		"base_sha": pr.BaseSHA,
	}
	// A reverify checkpoint records NO verified tree even when the report
	// carries one: its held tree FAILED verify, and a recorded tree would be
	// named as "verified" by any later verified_tree_discarded row.
	if kind != resumeKindReverify {
		checkpoint["verified_tree_sha"] = pr.VerifiedTreeSHA
	}
	// Same non-empty gating as the #2570 pr_open payload, so the two carriers
	// decode through one shared envelope.
	if pr.Title != "" {
		checkpoint["pr_title"] = pr.Title
	}
	if pr.Body != "" {
		checkpoint["pr_body"] = pr.Body
		if handoff.fields != nil {
			checkpoint["pr_body"] = orchestrator.ClampChildPushedPRBody(pr.Body)
		}
	}
	maps.Copy(checkpoint, handoff.fields)
	stampReviewObligation(checkpoint, pr)
	payload, err := json.Marshal(map[string]any{
		"run_id":          runID.String(),
		"stage_id":        stageID.String(),
		"resume_kind":     kind,
		"push_checkpoint": checkpoint,
	})
	if err != nil {
		return
	}
	sid := stageID
	if entry, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:        runID,
		StageID:      &sid,
		Timestamp:    time.Now().UTC(),
		Category:     category,
		ActorKind:    &actorKind,
		ActorSubject: actorSubject,
		Payload:      payload,
	}); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"pull-request failure report: append resume checkpoint failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("category", category),
			slog.String("error", err.Error()))
	} else if handoff.report.Signed {
		s.recordChildPRReport(ctx, stage, entry, handoff.report)
	}
}

// stampReviewObligation adds the known-none marker to an existing carrier. Only
// that state reaches a carrier: known-required has its own category, and an absent
// or null list stays absent, keeping every older checkpoint byte-identical.
func stampReviewObligation(checkpoint map[string]any, pr *pullRequestBody) {
	if reviewObligationKnowledge(pr.ReviewObligation) != obligationKnownNone {
		return
	}
	checkpoint["review_obligation"] = pr.ReviewObligation
}

// closePRAfterGatingReject closes the dangling PR the runner just opened
// for an implement stage that a gating implement-review reject already
// failed category-B (#877). The PR artifact + pull_request_opened audit
// are intentionally left in place by the caller (the honest record that a
// PR was momentarily opened); this best-effort step closes the PR on
// GitHub so a rejected change isn't left with an open PR that will never
// merge, posts a short explanatory comment, and writes a
// pull_request_closed_after_review_reject audit entry.
//
// Fail-open throughout: GitHub unconfigured, a nil InstallationID, an
// unparseable repo, or a close error all WARN and return — the stage is
// already failed, so a failed close must never 500 the handler.
func (s *Server) closePRAfterGatingReject(r *http.Request, runID uuid.UUID,
	stage *run.Stage, pr *pullRequestBody, artifactID uuid.UUID) {
	ctx := r.Context()
	reason := ""
	if stage.FailureReason != nil {
		reason = *stage.FailureReason
	}

	if s.cfg.GitHub == nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"gating-reject PR close: GitHub client not configured; skipping close",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stage.ID.String()),
			slog.Int("pr_number", pr.PRNumber))
		return
	}

	runRow, err := s.cfg.RunRepo.GetRun(ctx, runID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"gating-reject PR close: load run failed; skipping close",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stage.ID.String()),
			slog.String("error", err.Error()))
		return
	}
	if runRow.InstallationID == nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"gating-reject PR close: run has no installation id; skipping close",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stage.ID.String()),
			slog.Int("pr_number", pr.PRNumber))
		return
	}
	repo, err := parseRepoOwnerName(runRow.Repo)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"gating-reject PR close: unparseable repo; skipping close",
			slog.String("run_id", runID.String()),
			slog.String("repo", runRow.Repo),
			slog.String("error", err.Error()))
		return
	}

	// Best-effort explanatory comment first, so the close has context in the
	// thread even if a reader only sees the closed PR. PR comments use the
	// issues endpoint. A failure here WARNs and never blocks the close.
	comment := fmt.Sprintf(
		"Fishhawk closed this pull request: the implement stage was rejected by a gating agent review before the PR opened, so the change will not merge.\n\nReason: %s",
		reason)
	if _, cerr := s.cfg.GitHub.CreateIssueComment(ctx, forge.FromGitHubInstallationID(*runRow.InstallationID), repo, pr.PRNumber, comment); cerr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"gating-reject PR close: post explanatory comment failed; proceeding to close",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stage.ID.String()),
			slog.Int("pr_number", pr.PRNumber),
			slog.String("error", cerr.Error()))
	}

	if cerr := s.cfg.GitHub.ClosePullRequest(ctx, forge.FromGitHubInstallationID(*runRow.InstallationID), repo, pr.PRNumber); cerr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"gating-reject PR close: close pull request failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stage.ID.String()),
			slog.Int("pr_number", pr.PRNumber),
			slog.String("error", cerr.Error()))
		// Fall through: still record the audit attempt below? No — the close
		// did not happen, so do not claim it. Return without the audit entry.
		return
	}

	stageID := stage.ID
	systemActor := audit.ActorKind("system")
	auditPayload, _ := json.Marshal(map[string]any{
		"run_id":         runID.String(),
		"stage_id":       stageID.String(),
		"artifact_id":    artifactID.String(),
		"pr_number":      pr.PRNumber,
		"pr_url":         pr.PRURL,
		"failure_reason": reason,
	})
	if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  "pull_request_closed_after_review_reject",
		ActorKind: &systemActor,
		Payload:   auditPayload,
	}); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"gating-reject PR close: append audit entry failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
	}
}

// pullRequestConflictResolutionResponse is the 200 body for the
// conflict-resolution push variant (E64.62 / #3202): the pass's single merge
// commit landed on the existing PR branch and the stage transitioned
// terminally.
type pullRequestConflictResolutionResponse struct {
	StageID uuid.UUID `json:"stage_id"`
	Outcome string    `json:"outcome"`
	Branch  string    `json:"branch"`
	HeadSHA string    `json:"head_sha"`
}

// succeedConflictResolutionPushStage handles the conflict-resolution push
// success variant (#3202): a bounded conflict-resolution pass merged the
// advanced base locally, passed the confinement gate, committed one merge
// commit and pushed it to the EXISTING PR branch after the trace gate left the
// stage in `running`.
//
// It drives the running → terminal transition via advanceVariantStageAfterReport
// (which re-parks the review gate pending → awaiting_approval — the merge
// commit is new code and a mechanical resolution is not a substitute for
// review), writes a conflict_resolution_pushed audit entry, fires the sticky
// status comment and responds 200. No PR artifact and no pull_request_url
// backfill: the PR already exists and tracks this branch.
//
// That audit entry is also the trigger's CONSUMPTION marker (#3202 round-3):
// resolveConflictResolutionTrigger treats CategoryConflictResolutionPushed
// exactly as it treats the failure category, so a successful pass leaves no
// live instruction behind for the next ordinary fix-up on this stage to be
// hijacked by. The category constant is shared with the resolver for that
// reason — a literal here could drift out of the consumption set silently.
//
// Structurally this uses the stage-keyed auditEntryForStage primitive rather
// than succeedFixupPushStage's head-keyed dedup, because the
// pass has a ceiling of one and its report is stage-unique: a runner retry
// after a 5xx must not append a second entry or re-fire the status comment.
//
// The order is replay dedup, forge check (ADR-141 D2 and D3), live-trigger
// guard (#3806), effects. A failed dedup lookup no longer implies a write: it
// only skips the replay answer. A report the forge cannot confirm writes no
// entry (ADR-141, see refuseUnverifiedReportedHead), and a verified head still
// needs the guard's own strict reads of the trigger and both consumption
// categories, so a consumed row refuses new admission and an unreadable one
// answers the retryable 503 (refuseConflictResolutionWithoutLiveTrigger).
func (s *Server) succeedConflictResolutionPushStage(w http.ResponseWriter, r *http.Request, runID uuid.UUID,
	stage *run.Stage, pr *pullRequestBody, authMethod string, actorKind audit.ActorKind, actorSubject *string) {
	stageID := stage.ID

	if entries, err := s.cfg.AuditRepo.ListForRunByCategory(r.Context(), runID, CategoryConflictResolutionPushed); err != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"conflict-resolution push report: list conflict_resolution_pushed audit entries failed; proceeding without idempotency guard",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
	} else if auditEntryForStage(entries, stageID) {
		s.writeJSON(w, r, http.StatusOK, pullRequestConflictResolutionResponse{
			StageID: stageID,
			Outcome: "conflict_resolution_pushed",
			Branch:  pr.Branch,
			HeadSHA: pr.HeadSHA,
		})
		return
	}

	// Forge-confirmed report admission (ADR-141): after the dedup so a replay
	// stays a 200, before the stage advance and every later effect. The
	// live-trigger guard (#3806) follows it directly, so a confirmed mismatch
	// settles through ADR-141 D3 first and only an admitted head is refused.
	if s.refuseUnverifiedReportedHead(w, r, runID, stage, pr, authMethod, actorKind, actorSubject, reportedHeadConflictResolutionPush) {
		return
	}
	if s.refuseConflictResolutionWithoutLiveTrigger(w, r, runID, stage, pr.HeadSHA) {
		return
	}

	if !s.advanceVariantStageAfterReport(w, r, runID, stage, pr, func() {
		s.writeJSON(w, r, http.StatusOK, pullRequestConflictResolutionResponse{
			StageID: stageID,
			Outcome: "conflict_resolution_pushed",
			Branch:  pr.Branch,
			HeadSHA: pr.HeadSHA,
		})
	}) {
		return
	}

	// The resolution summary (#4795): secret-scanned raw, stored redacted as an
	// artifact, and folded into the row as paths + artifact id/sha256/bytes
	// only. A report with no summary adds no key.
	summary := s.recordConflictResolutionSummary(r.Context(), runID, stage, pr)
	rowPayload := map[string]any{
		"run_id":              runID.String(),
		"stage_id":            stageID.String(),
		"branch":              pr.Branch,
		"head_sha":            pr.HeadSHA,
		"base_sha":            pr.BaseSHA,
		"files_changed_count": pr.FilesChangedCount,
		"auth_method":         authMethod,
	}
	for k, v := range summary.payload {
		rowPayload[k] = v
	}
	auditPayload, _ := json.Marshal(rowPayload)
	if _, err := s.cfg.AuditRepo.AppendChained(r.Context(), audit.ChainAppendParams{
		RunID:        runID,
		StageID:      &stageID,
		Timestamp:    time.Now().UTC(),
		Category:     CategoryConflictResolutionPushed,
		ActorKind:    &actorKind,
		ActorSubject: actorSubject,
		Payload:      auditPayload,
	}); err != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"conflict-resolution push report: append audit entry failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
	}

	s.notifyStatusUpdate(r.Context(), runID, CategoryConflictResolutionPushed)

	// The conflict-resolved head's implement review (#4795): a full-diff
	// conflict_resolution round, or a named skip row. After the replay dedup,
	// the forge check and the live-trigger guard, so a replay never re-fires it.
	s.maybeDispatchConflictResolutionReview(r.Context(), runID, stage, pr, summary.secretGroups, summary.suppressedHitCount)

	// Permission-drift check (E80.4 / #3761): a conflict-resolution merge
	// commit is agent-authored, so it is checked like any other push. Its
	// previous-head → pushed-head delta also carries the base branch's own
	// changes, so the check intersects with base-branch-tip → pushed-head.
	s.checkPermissionDrift(r.Context(), s.conflictResolutionDriftRequest(r.Context(), runID, stageID, pr))

	s.writeJSON(w, r, http.StatusOK, pullRequestConflictResolutionResponse{
		StageID: stageID,
		Outcome: "conflict_resolution_pushed",
		Branch:  pr.Branch,
		HeadSHA: pr.HeadSHA,
	})
}

// pullRequestMergeCandidateResponse is the 200 body for the merge-candidate
// verify report (ADR-090 D3). Result is the result IN FORCE for the trigger
// (on an idempotent replay, the one first recorded); HeadSHA is the head it is
// bound to. FixupRouted / FixupRefusal report the D6 route of a failed result.
type pullRequestMergeCandidateResponse struct {
	StageID      uuid.UUID `json:"stage_id"`
	Outcome      string    `json:"outcome"`
	Branch       string    `json:"branch"`
	HeadSHA      string    `json:"head_sha"`
	Result       string    `json:"merge_candidate_result"`
	Idempotent   bool      `json:"idempotent"`
	FixupRouted  bool      `json:"fixup_routed,omitempty"`
	FixupRefusal string    `json:"fixup_refusal,omitempty"`
}

// trainVerdictPumpLaunch launches the base's queue pump (which runs the train
// cycle) after a train verdict's stage restore (#5648 S3). A variable only so
// a test can observe the implement stage's state at the launch.
var trainVerdictPumpLaunch = func(s *Server, ctx context.Context, base mergequeue.Base) {
	s.pumpMergeCandidateQueueDetached(ctx, base)
}

// mergeCandidateRunnerSubject is the actor subject recorded for a
// signature-authenticated (runner) merge-candidate report, which carries no
// token subject.
const mergeCandidateRunnerSubject = "runner"

// succeedMergeCandidateVerifiedStage handles the merge-candidate verify report
// (ADR-090 D3 / #4018). In order:
//
//  1. HEAD BINDING (D2): a passed/failed result whose reported head is not the
//     trigger's expected head is recorded as not_executed (head_mismatch), so a
//     verdict can never bind to a head the runner did not verify.
//  2. recordMergeCandidateVerified writes the head-bound row and CONSUMES the
//     trigger. It is idempotent per (stage, trigger sequence): a runner retry
//     after a 5xx appends nothing, settles nothing and routes nothing.
//  3. settleMergeCandidateVerifyStage returns a `running` implement stage to
//     the gate it held BEFORE the pass and calls Orchestrator.Advance.
//  4. On `passed` only, republishAuditCheckOnMergeCandidateVerdict force-
//     publishes fishhawk_audit_complete AT the verified head (#4397).
//  5. On `failed` only, routeMergeCandidateFailure applies D6; when the
//     verdict ejected the run's queue entry, its merge_queue_ejected row is
//     written after the route, carrying fixup_routed and the refusal.
//
// A TRAIN pass (ADR-150 D3, #5647) adds: before step 1, ANCHOR BINDING
// (mergeCandidateTrainAnchorRefusal) records a report whose train anchors are
// missing or differ from the live trigger's as not_executed; the row stamps
// runner_train_capability present when the request advertised
// capabilityMergeCandidateTrainVerify (any pass, depth 1 included; a
// SELF-ASSERTED observation); the queue verdict hook is skipped for a train
// trigger (#5648); and after step 3 a train verdict launches the base's train
// pump (pumpMergeCandidateQueueDetached) and returns: no audit-check
// republish and no fix-up route here. ADR-150 D6 acts on the train result in
// the pump, which ejects, binds the candidate and routes the fix-up
// (routeTrainCandidateFailure).
func (s *Server) succeedMergeCandidateVerifiedStage(w http.ResponseWriter, r *http.Request, runID uuid.UUID,
	stage *run.Stage, pr *pullRequestBody, actorKind audit.ActorKind, actorSubject *string) {
	ctx := r.Context()
	stageID := stage.ID
	if stage.Type != run.StageTypeImplement {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"merge_candidate_verified is accepted only on an implement stage",
			map[string]any{"stage_id": stageID.String(), "stage_type": string(stage.Type)})
		return
	}

	result, reason := pr.MergeCandidateResult, pr.MergeCandidateReason
	live, err := s.liveMergeCandidateTrigger(ctx, runID, stageID)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"the merge-candidate verify trigger could not be read; retry the report",
			map[string]any{"stage_id": stageID.String(), "error": err.Error()})
		return
	}
	// ANCHOR BINDING (ADR-150 D3, #5647), before the head check: a report that
	// does not name exactly the live trigger's train anchors binds no verdict.
	if live != nil {
		if anchorReason := mergeCandidateTrainAnchorRefusal(&live.payload,
			pr.MergeCandidateCandidateID, pr.MergeCandidateDiffBaseSHA); anchorReason != "" {
			reason, result = anchorReason, mergeCandidateResultNotExecuted
		}
	}
	if live != nil && result != mergeCandidateResultNotExecuted && pr.HeadSHA != live.payload.ExpectedHeadSHA {
		reason = fmt.Sprintf("head_mismatch: the pass reported %s for head %s but the trigger expected %s; no verdict is bound",
			result, pr.HeadSHA, live.payload.ExpectedHeadSHA)
		result = mergeCandidateResultNotExecuted
	}

	subject := mergeCandidateRunnerSubject
	if actorSubject != nil && *actorSubject != "" {
		subject = *actorSubject
	}
	// CAPABILITY OBSERVATION (#5647): a report request advertising the train
	// token stamps runner_train_capability present on the row, for ANY pass.
	// It is the runner's SELF-ASSERTED claim, not proof; absent otherwise.
	trainCapability := ""
	if runnerAdvertises(r, capabilityMergeCandidateTrainVerify) {
		trainCapability = mergeCandidateTrainCapabilityPresent
	}
	rec, err := s.recordMergeCandidateVerifiedEvidence(ctx, runID, stageID, result, reason, mergeCandidateOutputEvidence{
		Tail:            pr.MergeCandidateOutputTail,
		Failures:        pr.MergeCandidateFailures,
		Summary:         pr.MergeCandidateFailureSummary,
		TrainCapability: trainCapability,
		// #5825: recorded on executed rows only (mergeCandidatePatchCoverage).
		PatchCoverageOutcome: pr.PatchCoverageOutcome,
	}, actorKind, subject)
	if err != nil {
		if errors.Is(err, errMergeCandidateNoLiveTrigger) || errors.Is(err, errMergeCandidateTriggerPayload) {
			s.writeError(w, r, http.StatusConflict, "merge_candidate_verify_not_live",
				"no live merge-candidate verify pass is recorded for this stage, so the report cannot be bound to a head",
				map[string]any{"stage_id": stageID.String(), "error": err.Error()})
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"recording the merge-candidate verify result failed; retry the report",
			map[string]any{"stage_id": stageID.String(), "error": err.Error()})
		return
	}
	resp := pullRequestMergeCandidateResponse{
		StageID:    stageID,
		Outcome:    outcomeMergeCandidateVerified,
		Branch:     pr.Branch,
		HeadSHA:    rec.Trigger.ExpectedHeadSHA,
		Result:     rec.Result,
		Idempotent: rec.Duplicate,
	}
	if rec.Duplicate {
		s.writeJSON(w, r, http.StatusOK, resp)
		return
	}

	if stage.State == run.StageStateRunning {
		s.settleMergeCandidateVerifyStage(ctx, runID, stage, rec.Trigger)
	}

	// TRAIN VERDICT (ADR-150 D3/D6, #5648). A train verdict is recorded (the
	// queue verdict hook is skipped for it) and the stage restored above. It
	// publishes no audit check (the head is the candidate commit C(k), not the
	// run head) and routes no fix-up here: the train pump reads the verdict by
	// candidate_id and D6 acts on it there. ORDERING IS LOAD-BEARING (S3): the
	// pump is launched only AFTER settleMergeCandidateVerifyStage returned the
	// implement stage to its gate, because FixupStage refuses a running stage.
	if rec.Trigger.isTrain() {
		if runRow, gerr := s.cfg.RunRepo.GetRun(ctx, runID); gerr == nil {
			trainVerdictPumpLaunch(s, ctx, mergequeue.Base{AccountID: runRow.AccountID, Repo: runRow.Repo, BaseRef: rec.Trigger.BaseRef})
		} else {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"merge train: the run could not be read, so the train pump was not launched; the periodic pump acts on the verdict",
				slog.String("run_id", runID.String()), slog.String("error", gerr.Error()))
		}
		s.writeJSON(w, r, http.StatusOK, resp)
		return
	}

	// E86.57 / #4397 (and the #4440 variant): a PASSED pass force-publishes
	// fishhawk_audit_complete AT the verified head, which findHeadSHA cannot
	// resolve for a conflict-resolution, base-advance or vouched head. It sits
	// after the rec.Duplicate return, so an idempotent runner replay publishes
	// nothing new. ORDERING IS LOAD-BEARING: the recompute must observe the
	// implement stage already returned to its prior gate. Observed with the
	// call hoisted above the settle: the recompute sees the implement stage
	// `running` and posts status in_progress at the head with a
	// stage_not_terminal item in its output, where in place it posts a
	// completed check (TestConflictResolutionPushed_VerifyPassedPostsAuditCheckAtMergeHead
	// goes RED on both its status and its stage_not_terminal assertion).
	s.republishAuditCheckOnMergeCandidateVerdict(ctx, runID, rec.Trigger.ExpectedHeadSHA, rec.Result)

	if rec.Result == mergeCandidateResultFailed {
		runRow, gerr := s.cfg.RunRepo.GetRun(ctx, runID)
		if gerr != nil {
			resp.FixupRefusal = "the run could not be read (" + gerr.Error() + "), so no fix-up was routed. " + mergeCandidateFixupRoute
		} else {
			resp.FixupRouted, resp.FixupRefusal = s.routeMergeCandidateFailure(ctx, runRow, stageID, &rec.Trigger)
		}
		if rec.Ejected != nil {
			// ADR-093 D4 (#4297): the verdict hook ejected the live entry and
			// deferred its ONE merge_queue_ejected row to here, AFTER the D6
			// route, so the row states what D6 actually did.
			routed := resp.FixupRouted
			s.writeMergeQueueEjected(ctx, *rec.Ejected, mergeQueueEjection{FixupRouted: &routed, Refusal: resp.FixupRefusal})
		}
		if !resp.FixupRouted {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"merge-candidate verify FAILED and no fix-up was routed",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
				slog.String("head_sha", rec.Trigger.ExpectedHeadSHA),
				slog.String("refusal", resp.FixupRefusal))
		}
	}
	s.writeJSON(w, r, http.StatusOK, resp)
}

// settleMergeCandidateVerifyStage returns the re-opened implement stage from
// `running` to the gate it held BEFORE the pass — the trigger's recorded
// PriorState — and then calls Orchestrator.Advance explicitly (approval
// condition C1 on #4018). It deliberately does NOT go through
// advanceImplementStageAfterPR: that settles by stage.RequiresApproval and
// advances only on succeeded, so an approval-gated implement stage that had
// already SUCCEEDED would re-park at awaiting_approval, the re-parked review
// stage would never be re-walked, and a decomposed parent's consolidated-
// review hold would never release. Advance re-walks the pending review stage
// (re-entering DispatchConsolidatedReview on a parent) and is a no-op when
// the implement stage is its own gate.
//
// A trigger whose PriorState is not a restorable gate (no producer writes
// one) falls back to the approval-gate settle, so the stage never strands in
// `running`. Best-effort like advanceImplementStageAfterPR: errors are
// WARN-logged and never unwind the recorded result.
func (s *Server) settleMergeCandidateVerifyStage(ctx context.Context, runID uuid.UUID, stage *run.Stage, trigger mergeCandidateVerifyTrigger) {
	target := run.StageState(trigger.PriorState)
	if target != run.StageStateSucceeded && target != run.StageStateAwaitingApproval {
		fallback := run.StageStateSucceeded
		if stage.RequiresApproval {
			fallback = run.StageStateAwaitingApproval
		}
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"merge-candidate verify: trigger carries no restorable prior state; settling by the stage's approval gate",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stage.ID.String()),
			slog.String("prior_state", trigger.PriorState),
			slog.String("target", string(fallback)))
		target = fallback
	}
	if _, err := s.cfg.RunRepo.TransitionStage(ctx, stage.ID, target, nil); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"merge-candidate verify: settling the implement stage to its prior gate failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stage.ID.String()),
			slog.String("target", string(target)),
			slog.String("error", err.Error()))
		return
	}
	if s.cfg.Orchestrator == nil {
		return
	}
	if _, err := s.cfg.Orchestrator.Advance(ctx, runID); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"merge-candidate verify: orchestrator advance after settling the implement stage failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stage.ID.String()),
			slog.String("error", err.Error()))
	}
}

// pullRequestAcceptanceScenarioResponse is the 200 body for both acceptance
// scenario-corpus report variants (E72.4 / #3328). HeadSHA is empty on the
// dropped-retirement variant, which carries no head.
type pullRequestAcceptanceScenarioResponse struct {
	StageID uuid.UUID `json:"stage_id"`
	Outcome string    `json:"outcome"`
	Branch  string    `json:"branch,omitempty"`
	HeadSHA string    `json:"head_sha,omitempty"`
}

// recordAcceptanceScenariosPushed handles Outcome=="acceptance_scenarios_pushed"
// (E72.4 / #3328): the acceptance runner pushed its scenario-corpus commit to
// the run branch AFTER the verdict was recorded. It appends ONE
// acceptance_scenarios_pushed chained entry {branch, head_sha, base_sha,
// scenario_ids, scenario_count, retired: [full entries with reason]},
// idempotent on (stage_id, head_sha), refreshes the status comment, and
// responds 200. It performs NO stage transition and NO acceptance reopen: the
// verdict stays bound to the pre-scenario head (acceptanceValidatedHeadSHA is
// dispatch-anchored) while the commit attributes as run lineage through
// auditcomplete.HeadReportCategoriesByPrecedence + lineageLedgerCategories. A
// report the forge does not confirm writes no entry and answers 409 or 503
// instead (ADR-141, see refuseUnverifiedReportedHead).
func (s *Server) recordAcceptanceScenariosPushed(w http.ResponseWriter, r *http.Request, runID uuid.UUID,
	stage *run.Stage, pr *pullRequestBody, authMethod string, actorKind audit.ActorKind, actorSubject *string) {
	stageID := stage.ID
	respond := func() {
		s.writeJSON(w, r, http.StatusOK, pullRequestAcceptanceScenarioResponse{
			StageID: stageID, Outcome: outcomeAcceptanceScenariosPushed, Branch: pr.Branch, HeadSHA: pr.HeadSHA,
		})
	}
	// Dedup on (stage_id, head_sha), fail-open on a read error like the sibling
	// push reports.
	if entries, err := s.cfg.AuditRepo.ListForRunByCategory(r.Context(), runID, CategoryAcceptanceScenariosPushed); err != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"acceptance scenario push report: list audit entries failed; proceeding without idempotency guard",
			slog.String("run_id", runID.String()), slog.String("stage_id", stageID.String()), slog.String("error", err.Error()))
	} else if childPushAlreadyRecorded(entries, stageID, pr.HeadSHA) {
		respond()
		return
	}
	// Forge-confirmed report admission (ADR-141): after the dedup so a replay
	// stays a 200, before the row. A refusal here transitions nothing.
	if s.refuseUnverifiedReportedHead(w, r, runID, stage, pr, authMethod, actorKind, actorSubject, reportedHeadAcceptanceScenariosPush) {
		return
	}
	scenarioIDs := pr.ScenarioIDs
	if scenarioIDs == nil {
		scenarioIDs = []string{}
	}
	retired := pr.RetiredScenarios
	if retired == nil {
		retired = []retiredScenarioEntry{}
	}
	payload, _ := json.Marshal(map[string]any{
		"run_id":         runID.String(),
		"stage_id":       stageID.String(),
		"branch":         pr.Branch,
		"head_sha":       pr.HeadSHA,
		"base_sha":       pr.BaseSHA,
		"scenario_ids":   scenarioIDs,
		"scenario_count": len(scenarioIDs),
		"retired":        retired,
		"auth_method":    authMethod,
	})
	if _, err := s.cfg.AuditRepo.AppendChained(r.Context(), audit.ChainAppendParams{
		RunID:        runID,
		StageID:      &stageID,
		Timestamp:    time.Now().UTC(),
		Category:     CategoryAcceptanceScenariosPushed,
		ActorKind:    &actorKind,
		ActorSubject: actorSubject,
		Payload:      payload,
	}); err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"append audit entry failed", map[string]any{"error": err.Error()})
		return
	}
	s.notifyStatusUpdate(r.Context(), runID, outcomeAcceptanceScenariosPushed)
	respond()
}

// recordAcceptanceScenarioRetirementDropped handles
// Outcome=="acceptance_scenario_retirement_dropped" (E72.4 / #3328): the
// acceptance runner fetched served retirements and then exited on a path that
// pushed no ledger commit (persist_failed, persist_refused, no_run_branch, a
// pre-spawn guard, a verdict validation failure). It appends ONE
// acceptance_scenario_retirement_dropped chained entry {retired: [full
// entries], reason}, idempotent per (stage_id, reason), triggers a status
// comment refresh, and responds 200 with no transition. The refresh rebuilds
// the anchor, which renders the drop through issuecomment's activityCategories
// + renderAcceptanceRetirementDroppedLine (#3392), naming every dropped
// scenario id and reason so the operator sees the anchor/status comment as a
// live surface for this category, not only the durable audit chain (see
// docs/issue-comment-surfaces.md).
func (s *Server) recordAcceptanceScenarioRetirementDropped(w http.ResponseWriter, r *http.Request, runID uuid.UUID,
	stage *run.Stage, pr *pullRequestBody, authMethod string, actorKind audit.ActorKind, actorSubject *string) {
	stageID := stage.ID
	respond := func() {
		s.writeJSON(w, r, http.StatusOK, pullRequestAcceptanceScenarioResponse{
			StageID: stageID, Outcome: outcomeAcceptanceScenarioRetirementDropped,
		})
	}
	ids := make([]string, 0, len(pr.RetiredScenarios))
	for _, e := range pr.RetiredScenarios {
		ids = append(ids, e.ID)
	}
	payload, _ := json.Marshal(map[string]any{
		"run_id":       runID.String(),
		"stage_id":     stageID.String(),
		"retired":      pr.RetiredScenarios,
		"scenario_ids": ids,
		"reason":       pr.Reason,
		"auth_method":  authMethod,
	})
	// Idempotent per (stage_id, reason); atomic on the Postgres repo via
	// appendRetirementDropOnce's DedupedChainAppender path (#3439). A replay
	// is 200 with no refresh, exactly as before.
	appended, err := s.appendRetirementDropOnce(r.Context(), runID, stageID, pr.Reason,
		"acceptance retirement-drop report", audit.ChainAppendParams{
			RunID:        runID,
			StageID:      &stageID,
			Timestamp:    time.Now().UTC(),
			Category:     CategoryAcceptanceScenarioRetirementDropped,
			ActorKind:    &actorKind,
			ActorSubject: actorSubject,
			Payload:      payload,
		})
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"append audit entry failed", map[string]any{"error": err.Error()})
		return
	}
	if !appended {
		respond()
		return
	}
	s.notifyOperatorVisible(r.Context(), runID, outcomeAcceptanceScenarioRetirementDropped)
	respond()
}

// maxPersistReasonBytes bounds the stored not-pushed persist reason (#5307),
// the same 1 KiB the runner's boundPersistReason applies before it ships.
const maxPersistReasonBytes = 1024

// maxPersistBranchBytes bounds the not-pushed report's branch (#5307 TT7),
// the conventional 255-byte ref-name ceiling.
const maxPersistBranchBytes = 255

// validNotPushedPersistOutcome reports whether outcome is one of the three
// non-push persist outcomes the runner reports. persist_pushed is refused:
// a push travels as acceptance_scenarios_pushed with forge confirmation.
func validNotPushedPersistOutcome(outcome string) bool {
	switch outcome {
	case "persist_skipped", "persist_refused", "persist_failed":
		return true
	}
	return false
}

// persistStripRune reports whether r is removed from an UNTRUSTED persist
// reason or branch before it is stored (#5307 SS5, TT7): every Unicode Cc
// control (C0 including \n, \t and ESC, DEL, and C1), every Cf format
// character (the bidi embeddings, overrides and isolates U+202A-U+202E and
// U+2066-U+2069, the marks U+200E/U+200F/U+061C, the zero-width characters
// and U+FEFF), the line and paragraph separators Zl/Zp (U+2028/U+2029), and
// the whole tag block U+E0000-U+E007F (including its unassigned points).
func persistStripRune(r rune) bool {
	return unicode.Is(unicode.Cc, r) || unicode.Is(unicode.Cf, r) ||
		unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) ||
		(r >= 0xE0000 && r <= 0xE007F)
}

// stripPersistRunes removes every persistStripRune rune from s. Invalid UTF-8
// decodes to U+FFFD, which is kept, so the result is always valid UTF-8.
func stripPersistRunes(s string) string {
	return strings.Map(func(r rune) rune {
		if persistStripRune(r) {
			return -1
		}
		return r
	}, s)
}

// sanitizePersistReason prepares the runner's UNTRUSTED persist reason for the
// acceptance_scenarios_not_pushed row (#5307 SS5): strip control, format and
// separator runes, apply the default secret patterns as defense in depth (the
// runner already redacted with the stage's known values), then bound to
// maxPersistReasonBytes on a rune boundary.
func sanitizePersistReason(reason string) string {
	out := stripPersistRunes(reason)
	red, _ := redaction.RedactDefault([]byte(out))
	out = string(red)
	if len(out) > maxPersistReasonBytes {
		cut := maxPersistReasonBytes
		for cut > 0 && !utf8.RuneStart(out[cut]) {
			cut--
		}
		out = out[:cut]
	}
	return out
}

// validPersistBranch is the not-pushed report's branch check (#5307 TT7): at
// most maxPersistBranchBytes, nothing stripPersistRunes would remove, and a
// name git check-ref-format --branch accepts (no space or ~^:?*[\ , no "..",
// "@{", "//", leading "-" or "/", trailing "/" or ".", a component starting
// with "." or ending ".lock", and not the lone "@").
func validPersistBranch(branch string) bool {
	if branch == "" || len(branch) > maxPersistBranchBytes || !utf8.ValidString(branch) ||
		stripPersistRunes(branch) != branch || branch == "@" {
		return false
	}
	if strings.ContainsAny(branch, " ~^:?*[\\\x7f") ||
		strings.Contains(branch, "..") || strings.Contains(branch, "@{") || strings.Contains(branch, "//") ||
		strings.HasPrefix(branch, "-") || strings.HasPrefix(branch, "/") ||
		strings.HasSuffix(branch, "/") || strings.HasSuffix(branch, ".") {
		return false
	}
	for _, comp := range strings.Split(branch, "/") {
		if strings.HasPrefix(comp, ".") || strings.HasSuffix(comp, ".lock") {
			return false
		}
	}
	return true
}

// recordAcceptanceScenariosNotPushed handles
// Outcome=="acceptance_scenarios_not_pushed" (#5307): the acceptance runner's
// post-verdict persist step exited WITHOUT a push (persist_skipped,
// persist_refused or persist_failed; push_attempted when its push ran and
// errored, so the run-branch tip is unconfirmed). It is the outcome the
// fishhawk_await_stage acceptance verdict hold waits for.
//
// Only the runner's ed25519 signature is admitted (TT4): a bearer caller is
// refused 403 runner_signature_required and writes nothing, so every
// acceptance_scenarios_not_pushed row on the chain is runner-authored and its
// auth_method is always "ed25519".
//
// The reason is UNTRUSTED (agent-choosable file names and git stderr): it is
// stripped, redacted and bounded by sanitizePersistReason before it is
// stored. The handler appends ONE stage-scoped chained entry {run_id,
// stage_id, persist_outcome, push_attempted, reason, branch, auth_method,
// attempt_sequence, report_key} per attempt through
// appendAcceptanceNotPushedOnce, keyed on report_key
// "<attempt_sequence>|<persist_outcome>|<push_attempted>|<sha256(reason)[:16]>"
// where attempt_sequence is the stage's newest acceptance_outcome_recorded
// sequence (0 when there is none). A replay inside one attempt is a 200
// no-op; a newer verdict starts a new attempt and appends again. The
// attempt_sequence read precedes the append's transaction: a new attempt's
// verdict landing in between is an accepted residual (the runner ships the
// verdict before this report). A list error fails open (WARN). There is no
// transition, no acceptance reopen and no status-comment refresh: the row is
// chain-only and withheld from run-bound reads
// (withholdScopeOverlapFromRunBound).
func (s *Server) recordAcceptanceScenariosNotPushed(w http.ResponseWriter, r *http.Request, runID uuid.UUID,
	stage *run.Stage, pr *pullRequestBody, authMethod string, actorKind audit.ActorKind, actorSubject *string) {
	stageID := stage.ID
	if authMethod != "ed25519" {
		s.writeError(w, r, http.StatusForbidden, "runner_signature_required",
			outcomeAcceptanceScenariosNotPushed+" is accepted only with the runner's X-Fishhawk-Signature; a bearer token cannot report a persist outcome",
			map[string]any{"stage_id": stageID.String(), "outcome": pr.Outcome, "auth_method": authMethod})
		return
	}
	reason := sanitizePersistReason(pr.Reason)
	if strings.TrimSpace(reason) == "" {
		reason = pr.PersistOutcome
	}
	var attemptSequence int64
	if entries, err := s.cfg.AuditRepo.ListForRunByCategory(r.Context(), runID, CategoryAcceptanceOutcomeRecorded); err != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"acceptance scenarios not-pushed report: list acceptance outcomes failed; keying the report to attempt 0",
			slog.String("run_id", runID.String()), slog.String("stage_id", stageID.String()), slog.String("error", err.Error()))
	} else {
		for _, e := range entries {
			if e != nil && e.StageID != nil && *e.StageID == stageID && e.Sequence > attemptSequence {
				attemptSequence = e.Sequence
			}
		}
	}
	sum := sha256.Sum256([]byte(reason))
	reportKey := fmt.Sprintf("%d|%s|%t|%s", attemptSequence, pr.PersistOutcome, pr.PushAttempted, hex.EncodeToString(sum[:])[:16])
	payload, _ := json.Marshal(map[string]any{
		"run_id":           runID.String(),
		"stage_id":         stageID.String(),
		"persist_outcome":  pr.PersistOutcome,
		"push_attempted":   pr.PushAttempted,
		"reason":           reason,
		"branch":           pr.Branch,
		"auth_method":      authMethod,
		"attempt_sequence": attemptSequence,
		"report_key":       reportKey,
	})
	if _, err := s.appendAcceptanceNotPushedOnce(r.Context(), runID, stageID, reportKey, audit.ChainAppendParams{
		RunID:        runID,
		StageID:      &stageID,
		Timestamp:    time.Now().UTC(),
		Category:     CategoryAcceptanceScenariosNotPushed,
		ActorKind:    &actorKind,
		ActorSubject: actorSubject,
		Payload:      payload,
	}); err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"append audit entry failed", map[string]any{"error": err.Error()})
		return
	}
	s.writeJSON(w, r, http.StatusOK, pullRequestAcceptanceScenarioResponse{
		StageID: stageID, Outcome: outcomeAcceptanceScenariosNotPushed, Branch: pr.Branch,
	})
}

// appendAcceptanceNotPushedOnce appends p unless an
// acceptance_scenarios_not_pushed entry for stageID already carries
// reportKey (#5307), modelled on appendRetirementDropOnce. On a repository
// implementing audit.DedupedChainAppender (Postgres) the duplicate check and
// the append run atomically under the run-row lock; otherwise it falls back
// to a non-atomic list plus audit.CheckDedupeSpec, failing open on a list
// error. It reports whether a row was appended.
func (s *Server) appendAcceptanceNotPushedOnce(ctx context.Context, runID, stageID uuid.UUID, reportKey string,
	p audit.ChainAppendParams) (bool, error) {
	spec := audit.DedupeSpec{StageID: &stageID, PayloadKey: "report_key", PayloadValue: reportKey}
	if d, ok := s.cfg.AuditRepo.(audit.DedupedChainAppender); ok {
		_, err := d.AppendChainedDeduped(ctx, p, spec)
		var dup *audit.DedupedDuplicateError
		if errors.As(err, &dup) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return true, nil
	}
	if entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryAcceptanceScenariosNotPushed); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"acceptance scenarios not-pushed report: list audit entries failed; proceeding without idempotency guard",
			slog.String("run_id", runID.String()), slog.String("stage_id", stageID.String()), slog.String("error", err.Error()))
	} else if err := audit.CheckDedupeSpec(entries, &p, spec); err != nil {
		var dup *audit.DedupedDuplicateError
		if errors.As(err, &dup) {
			return false, nil
		}
		return false, err
	}
	if _, err := s.cfg.AuditRepo.AppendChained(ctx, p); err != nil {
		return false, err
	}
	return true, nil
}

// CategoryReviewHeadMismatch is the audit category recorded when the
// implement-review round judged a CHANGE other than the one the success PR
// ship pushed (#3655; change-identity comparison since #3665).
const CategoryReviewHeadMismatch = "review_head_mismatch"

// reviewHeadMismatchPayload is the review_head_mismatch audit payload
// (#3655, decision rewritten by #3665). The two CHANGE IDS are the
// machine-decidable evidence; the two trees and the two head SHAs are
// human-correlatable coordinates (reviewed_head_sha is the throwaway WIP commit
// the runner soft-reset away, so it never equals pushed_head_sha, and the trees
// legitimately differ on any base advance — neither is itself evidence of
// staleness any more). ReviewRoundSequence is the audit sequence of the
// implement_review_started row judged stale — the #3593
// recorded-round-identity convention.
type reviewHeadMismatchPayload struct {
	RunID               string `json:"run_id"`
	StageID             string `json:"stage_id"`
	ReviewedTreeSHA     string `json:"reviewed_tree_sha"`
	PushedTreeSHA       string `json:"pushed_tree_sha"`
	ReviewRoundSequence int64  `json:"review_round_sequence"`
	ReviewedHeadSHA     string `json:"reviewed_head_sha"`
	PushedHeadSHA       string `json:"pushed_head_sha"`

	// ReviewedChangeID / PushedChangeID are the two CHANGE identities the
	// decision now rests on (#3665): `git patch-id --stable` sums over the diff
	// each side's commit introduces against its OWN parent. They are the
	// machine-decidable evidence; the trees above are retained as human
	// coordinates (and because the gate-view / run-status / next_actions
	// distillations read them unchanged). omitempty so an already-persisted
	// #3655 row and a re-decode of one stay structurally compatible.
	ReviewedChangeID string `json:"reviewed_change_id,omitempty"`
	PushedChangeID   string `json:"pushed_change_id,omitempty"`
}

// recordReviewHeadMismatch compares the newest same-stage
// implement_review_started round's reviewed CHANGE against the change the
// runner pushed (pr.VerifiedChangeID) and appends a review_head_mismatch row
// when both are known and differ (#3655, decision rewritten by #3665).
//
// CHANGES, not trees, and not commits. The round's head_sha is the throwaway
// committed-tree WIP commit (bundle.ExtractHeadSHA) the runner soft-resets away
// before the real push, so the pushed commit SHA differs on EVERY ship — which
// is why #3655 compared trees instead. But a routine commit-time base advance
// re-stages the SAME change onto a different base, so the two trees differ on
// every such ship while no reviewed change was actually superseded: comparing
// trees false-positived exactly there (#3665). Both sides now carry a
// `git patch-id --stable` sum over the diff their commit introduces against its
// OWN parent. patch-id ignores line numbers and both sides use the commit's own
// parent as the base, so a change re-staged onto an advanced base yields an
// IDENTICAL id (no row) while a genuinely different re-landed change yields a
// different one (row still fires).
//
// Fail-closed to silence, WIDENED: an empty change id on EITHER side (an older
// runner shipping none, a no-verify stage, a held-commit resume, a legacy or
// pre-#3665 started row, an extraction or git degrade) makes the comparison
// undecidable and records nothing. The TREE comparison is deliberately NOT kept
// as a fallback — keeping it would keep the reported false positive on exactly
// the runs the issue says it fires on most, and the audit trail recording
// nothing is better than recording something wrong. Every other degrade (nil
// AuditRepo, list error, no started row, undecodable newest payload, append
// error) WARN-logs or returns silently and records nothing, mirroring
// reviewDiffTruncatedForRun. It DETECTS the stale round; it does not supersede
// or re-dispatch it.
func (s *Server) recordReviewHeadMismatch(ctx context.Context, runID, stageID uuid.UUID, pr *pullRequestBody) {
	if s.cfg.AuditRepo == nil || pr.VerifiedChangeID == "" {
		return
	}
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, "implement_review_started")
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"pull-request upload: list implement_review_started failed; skipping review_head_mismatch check",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
		return
	}
	// Newest same-stage round wins: ListForRunByCategory is sequence-ascending.
	var newest *audit.Entry
	for _, e := range entries {
		if e.StageID != nil && *e.StageID == stageID {
			newest = e
		}
	}
	if newest == nil {
		return
	}
	var started planreview.ReviewStartedPayload
	if uerr := json.Unmarshal(newest.Payload, &started); uerr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"pull-request upload: decode implement_review_started payload failed; skipping review_head_mismatch check",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", uerr.Error()))
		return
	}
	// Both change ids must be known for the comparison to be decidable, and
	// only DIFFERING ids fire. The trees are NOT consulted: see the widened
	// fail-closed-to-silence rule above.
	if started.ChangeID == "" || started.ChangeID == pr.VerifiedChangeID {
		return
	}
	payload, _ := json.Marshal(reviewHeadMismatchPayload{
		RunID:               runID.String(),
		StageID:             stageID.String(),
		ReviewedTreeSHA:     started.TreeSHA,
		PushedTreeSHA:       pr.VerifiedTreeSHA,
		ReviewRoundSequence: newest.Sequence,
		ReviewedHeadSHA:     started.HeadSHA,
		PushedHeadSHA:       pr.HeadSHA,
		ReviewedChangeID:    started.ChangeID,
		PushedChangeID:      pr.VerifiedChangeID,
	})
	systemKind := audit.ActorKind("system")
	if _, aerr := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  CategoryReviewHeadMismatch,
		ActorKind: &systemKind,
		Payload:   payload,
	}); aerr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"pull-request upload: append review_head_mismatch audit entry failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", aerr.Error()))
	}
}
