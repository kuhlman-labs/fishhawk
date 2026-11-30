package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// Ship-time issue-reference guard (E83.52 / #4085, widened by #5381).
//
// reconcileShipIssueReference keeps the live PR body's reference to the trigger
// issue consistent with the plan's delivery, because an instruction to the agent
// is not a control and the runner's stub body (handoff absent) carries no
// reference at all:
//
//   - PARTIAL delivery (plan.(*Plan).IsPartialDelivery): every active closing
//     reference to the issue is rewritten to `Refs #N`
//     (partial_delivery_closing_reference_neutralized), and a body left with no
//     active `Refs #N` gains one (issue_reference_appended, reference refs).
//   - FULL or legacy delivery: a body with no active closing reference to the
//     issue gains `Closes #N` (issue_reference_appended, reference closes). A
//     body carrying only `Refs #N` gains it too.
//
// The issue number is TriggerRef-first (`issue:N`, the same parse the implement
// prompt renders its `Closes #N` bullet from), falling back to the cached
// IssueContext. A fallback number may neutralize but never append, and neither
// may a scheduled or on_demand (non-diff) run: those write issue_reference_skipped
// reason append_not_allowed. The plan read is strict and three-state
// (loadShipPlan): a run whose plan stage has no usable artifact is NOT read as
// full delivery; it writes reason plan_unreadable and appends nothing. The
// lenient parent-walking read (partialDeliveryPlan) still decides the
// NEUTRALIZE direction there, so an unreadable plan may neutralize and never
// appends (UU8). An append is also refused (reason append_not_allowed) when the
// run is failed or cancelled, the stage is failed, cancelled or superseded, or
// the live PR is not open (UU6); neutralization still runs. The guard edits only
// a PR whose forge head.ref equals the run's server-derived branch
// (fixupBranchFor); a mismatch writes reason pr_not_run_branch and no edit. A
// skipped row is de-duplicated on (stage, reason, pr_number), so an identical
// replay or re-entry writes no second row.
//
// handleShipPullRequest calls it at three sites: the create path, the
// stage-retry re-entry arm after settleClaimedUpload succeeds, and the final
// idempotent replay (an implement stage that is not failed). Every call is
// idempotent: a body that already carries the line costs one GET and no edit.
//
// Named residuals (the guard does NOT cover them):
//
//  1. A later fix-up push, or an operator's hand edit of the PR body, is not
//     re-checked before merge; the guard runs only on an implement ship.
//  2. The guard is GitHub-only (it needs the GitHub client and an installation
//     id). On GitLab nothing edits the body, while the merge-time
//     remaining-scope comment (partial_delivery_merge.go) still posts, which is
//     why that comment is worded to stay true even when the issue closed anyway.
//  3. A body ending inside an unclosed fence withholds the append, because the
//     appended line would be inactive (reason unclosed_fence).
//  4. When the edit succeeded but its audit append failed, the row is never
//     healed: a later call finds the line already present and edits nothing.
//  5. A run with a plan stage but no usable artifact, whose parent carries a
//     plan, gets plan_artifact_missing and never appends from the parent's
//     plan; only the lenient read may still neutralize its Closes line.
//  6. The decomposed consolidated PR (orchestrator consolidatedPRTitleBody,
//     gated on IssueContext) writes NO reference for a nil-IssueContext
//     (webhook) run, and this guard never sees that PR.
//  7. A PR whose base is not the repository's default branch does not
//     auto-close the issue on merge, whatever its body says.
//  8. The binding compares head.ref only, not the head repository, so a fork PR
//     whose branch name equals the run branch passes it (UU7).
//  9. A replay or re-entry re-adds a `Closes` line an operator removed while the
//     PR is still open.
//  10. The replay and re-entry paths do not re-run verifyBranchLineage before an
//     append; only the create path's lineage guard precedes its call.
//
// A closing keyword in an agent-authored COMMIT message is not rewritten (the
// prompt forbids it); after this guard the PR body carries Refs, so a squash
// merge that copies the body is covered.

// categoryPartialDeliveryClosingReferenceNeutralized is the audit category the
// ship-time guard appends after a successful PR-body rewrite. Registered in
// audit.KnownCategories and admitted to issuecomment.activityCategories.
const categoryPartialDeliveryClosingReferenceNeutralized = "partial_delivery_closing_reference_neutralized"

// neutralizeClosingReferences rewrites every ACTIVE GitHub closing reference to
// issue n in body as `Refs #n`. It delegates to the shared definition in
// orchestrator.NeutralizeClosingReferences (#5192), which the consolidated
// PR body applies too; invariant: hasClosingReference(result, n) is false.
func neutralizeClosingReferences(body string, n int) (string, int) {
	return orchestrator.NeutralizeClosingReferences(body, n)
}

// partialDeliveryPlan loads the run's approved plan (loadApprovedPlanForRun,
// which walks a retry chain to its planning ancestor) and reports whether it
// declares a PARTIAL delivery through plan.(*Plan).IsPartialDelivery — the one
// shared definition. A load error WARN-logs and reports false, as does a run
// with no plan (nil). Shared by the ship-time guard and the merge-time
// remaining-scope comment.
func (s *Server) partialDeliveryPlan(ctx context.Context, runID uuid.UUID) (*plan.Plan, bool) {
	p, err := s.loadApprovedPlanForRun(ctx, runID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"partial delivery: load approved plan failed; treating as full delivery",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()))
		return nil, false
	}
	return p, p.IsPartialDelivery()
}

// Internal audit categories of the ship-time guard (#5381). Registered in
// audit.KnownCategories; deliberately NOT in issuecomment.activityCategories and
// never passed to notifyOperatorVisible.
const (
	categoryIssueReferenceAppended = "issue_reference_appended"
	categoryIssueReferenceSkipped  = "issue_reference_skipped"
)

// issue_reference_skipped reasons.
const (
	shipSkipPlanUnreadable   = "plan_unreadable"
	shipSkipPRNotRunBranch   = "pr_not_run_branch"
	shipSkipUnclosedFence    = "unclosed_fence"
	shipSkipAppendNotAllowed = "append_not_allowed"
)

// plan_unreadable causes (loadShipPlan).
const (
	shipPlanCauseRepoUnset       = "repo_unset"
	shipPlanCauseLoadError       = "load_error"
	shipPlanCauseArtifactMissing = "plan_artifact_missing"
	shipPlanCauseUndecodable     = "plan_undecodable"
	shipPlanCauseDepthCap        = "depth_cap"
)

// append_not_allowed causes: the trigger exclusions (shipAppendExclusion) and
// the liveness refusals (UU6).
const (
	shipAppendCauseScheduled            = "trigger_scheduled"
	shipAppendCauseOnDemand             = "trigger_on_demand"
	shipAppendCauseIssueContextFallback = "issue_context_fallback"
	shipAppendCauseRunNotLive           = "run_not_live"
	shipAppendCauseStageNotLive         = "stage_not_live"
	shipAppendCausePRNotOpen            = "pr_not_open"
)

// The appended line's keyword and the issue_reference_appended reference value.
const (
	shipReferenceKeywordCloses  = "Closes"
	shipReferenceKeywordRefs    = "Refs"
	shipReferenceAppendedCloses = "closes"
	shipReferenceAppendedRefs   = "refs"
)

// shipIssueNumber resolves the trigger issue TriggerRef-first: an `issue:N`
// TriggerRef is the number the implement prompt rendered its `Closes #N` bullet
// from (webhook-dispatched runs leave IssueContext nil). Otherwise the cached
// IssueContext number, reported with fromTriggerRef false so the caller may
// neutralize but never append. (0, false) when neither source names an issue.
func shipIssueNumber(runRow *run.Run) (n int, fromTriggerRef bool) {
	if runRow.TriggerRef != nil {
		if n, ok := parseIssueRef(*runRow.TriggerRef); ok {
			return n, true
		}
	}
	if runRow.IssueContext != nil && runRow.IssueContext.Number > 0 {
		return runRow.IssueContext.Number, false
	}
	return 0, false
}

// shipAppendExclusion reports why a run may not gain an appended reference, or
// "" when it may. scheduled and on_demand runs are the issue-anchored non-diff
// forms; an IssueContext-fallback number was never rendered into the prompt.
func shipAppendExclusion(src run.TriggerSource, fromTriggerRef bool) string {
	switch {
	case src == run.TriggerScheduled:
		return shipAppendCauseScheduled
	case src == run.TriggerOnDemand:
		return shipAppendCauseOnDemand
	case !fromTriggerRef:
		return shipAppendCauseIssueContextFallback
	default:
		return ""
	}
}

// shipRunBranch is the server-derived branch an implement ship of stageID
// pushes to (fixupBranchFor reads only the stage id): the per-stage branch, or a
// decomposed child's slice branch. It never reads the caller-supplied branch.
func shipRunBranch(runRow *run.Run, stageID uuid.UUID) string {
	return fixupBranchFor(runRow, &run.Stage{ID: stageID})
}

// shipLivenessExclusion reports why the run or stage state refuses an append
// (UU6), or "". A stage that cannot be read refuses it (fail closed): the
// append direction is the one that can close an issue.
func (s *Server) shipLivenessExclusion(ctx context.Context, runRow *run.Run, stageID uuid.UUID) string {
	switch runRow.State {
	case run.StateFailed, run.StateCancelled:
		return shipAppendCauseRunNotLive
	}
	stage, err := s.cfg.RunRepo.GetStage(ctx, stageID)
	if err != nil || stage == nil {
		return shipAppendCauseStageNotLive
	}
	switch stage.State {
	case run.StageStateFailed, run.StageStateCancelled, run.StageStateSuperseded:
		return shipAppendCauseStageNotLive
	}
	return ""
}

// loadShipPlan is the strict three-state plan read that gates the append:
// (p, "") for a decoded plan; (nil, "") only when no run in the ParentRunID
// chain has a plan stage (legacy); (nil, cause) otherwise. It selects as
// tryLoadPlanForRun does (the first plan-type stage, then the newest kind=plan
// standard_v1 artifact), but a run that HAS a plan stage never walks past a
// missing or undecodable artifact to its parent.
func (s *Server) loadShipPlan(ctx context.Context, runID uuid.UUID) (*plan.Plan, string) {
	if s.cfg.ArtifactRepo == nil || s.cfg.RunRepo == nil {
		return nil, shipPlanCauseRepoUnset
	}
	current := runID
	for depth := 0; depth < retryPlanChainDepth; depth++ {
		stages, err := s.cfg.RunRepo.ListStagesForRun(ctx, current)
		if err != nil {
			return nil, shipPlanCauseLoadError
		}
		var planStageID uuid.UUID
		for _, st := range stages {
			if st.Type == run.StageTypePlan {
				planStageID = st.ID
				break
			}
		}
		if planStageID != uuid.Nil {
			arts, err := s.cfg.ArtifactRepo.ListForStage(ctx, planStageID)
			if err != nil {
				return nil, shipPlanCauseLoadError
			}
			var picked *artifact.Artifact
			for _, a := range arts {
				if a.Kind != artifact.KindPlan || a.SchemaVersion == nil || *a.SchemaVersion != "standard_v1" {
					continue
				}
				if picked == nil || a.CreatedAt.After(picked.CreatedAt) {
					picked = a
				}
			}
			if picked == nil {
				return nil, shipPlanCauseArtifactMissing
			}
			var p plan.Plan
			if err := json.Unmarshal(picked.Content, &p); err != nil {
				return nil, shipPlanCauseUndecodable
			}
			return &p, ""
		}
		runRow, err := s.cfg.RunRepo.GetRun(ctx, current)
		if err != nil || runRow == nil {
			return nil, shipPlanCauseLoadError
		}
		if runRow.ParentRunID == nil {
			return nil, ""
		}
		current = *runRow.ParentRunID
	}
	return nil, shipPlanCauseDepthCap
}

// appendIssueReference appends `keyword #n` as its own trailing paragraph.
func appendIssueReference(body, keyword string, n int) string {
	line := fmt.Sprintf("%s #%d\n", keyword, n)
	if strings.TrimSpace(body) == "" {
		return line
	}
	return strings.TrimRight(body, "\n") + "\n\n" + line
}

// shipReferenceEdit is planShipIssueReferenceEdit's decision: the body to send,
// how many closing references were rewritten, which reference was appended
// ("closes", "refs" or "") and which append was withheld ("", unclosed_fence or
// append_not_allowed).
type shipReferenceEdit struct {
	body      string
	rewritten int
	appended  string
	withheld  string
}

// planShipIssueReferenceEdit decides the edit, purely. PARTIAL: neutralize every
// closing reference; when no active `Refs #n` remains, append one if allowed and
// active, else withhold it — keeping the rewrite (II3). A rewritten body never
// reports append_not_allowed (UU3). FULL: a body without an active closing
// reference gains `Closes #n` when allowed and active; a Refs-only body included.
// Each append is re-checked on the candidate, so an unclosed trailing fence that
// would leave the line inactive withholds it as unclosed_fence.
func planShipIssueReferenceEdit(body string, n int, partial, appendAllowed bool) shipReferenceEdit {
	if partial {
		updated, rewritten := neutralizeClosingReferences(body, n)
		edit := shipReferenceEdit{body: updated, rewritten: rewritten}
		if hasRefsReference(updated, n) {
			return edit
		}
		if !appendAllowed {
			if rewritten == 0 {
				edit.withheld = shipSkipAppendNotAllowed
			}
			return edit
		}
		cand := appendIssueReference(updated, shipReferenceKeywordRefs, n)
		if hasRefsReference(cand, n) {
			edit.body, edit.appended = cand, shipReferenceAppendedRefs
			return edit
		}
		edit.withheld = shipSkipUnclosedFence
		return edit
	}
	edit := shipReferenceEdit{body: body}
	if hasClosingReference(body, n) {
		return edit
	}
	if !appendAllowed {
		edit.withheld = shipSkipAppendNotAllowed
		return edit
	}
	cand := appendIssueReference(body, shipReferenceKeywordCloses, n)
	if hasClosingReference(cand, n) {
		edit.body, edit.appended = cand, shipReferenceAppendedCloses
		return edit
	}
	edit.withheld = shipSkipUnclosedFence
	return edit
}

// shipReferenceSkipMu serializes the skipped row's read-and-append so two
// concurrent ships of one stage cannot both miss each other's row.
var shipReferenceSkipMu sync.Mutex

// appendShipReferenceRow appends one guard row as the system actor on the
// shipped implement stage. A failure WARN-logs; an edit already sent stands.
func (s *Server) appendShipReferenceRow(ctx context.Context, runID, stageID uuid.UUID, category string, payload map[string]any) {
	raw, _ := json.Marshal(payload)
	systemKind := audit.ActorSystem
	if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  category,
		ActorKind: &systemKind,
		Payload:   raw,
	}); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"issue reference guard: append audit entry failed",
			slog.String("run_id", runID.String()),
			slog.String("category", category),
			slog.String("error", err.Error()))
	}
}

// recordShipReferenceSkipped writes one issue_reference_skipped row unless the
// run's chain already holds one for the same (stage, reason, pr_number) (UU5),
// so an identical replay or re-entry adds no row. A chain read failure WARN-logs
// and writes the row: a duplicate is cheaper than a lost record.
func (s *Server) recordShipReferenceSkipped(ctx context.Context, runID, stageID uuid.UUID, issueNumber, prNumber int, reason, cause string) {
	shipReferenceSkipMu.Lock()
	defer shipReferenceSkipMu.Unlock()
	existing, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, categoryIssueReferenceSkipped)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"issue reference guard: read skipped rows failed; writing without de-duplication",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()))
	}
	for _, e := range existing {
		var p struct {
			Reason   string `json:"reason"`
			PRNumber int    `json:"pr_number"`
		}
		if e.StageID != nil && *e.StageID == stageID && json.Unmarshal(e.Payload, &p) == nil &&
			p.Reason == reason && p.PRNumber == prNumber {
			return
		}
	}
	payload := map[string]any{"issue_number": issueNumber, "pr_number": prNumber, "reason": reason}
	if cause != "" {
		payload["cause"] = cause
	}
	s.appendShipReferenceRow(ctx, runID, stageID, categoryIssueReferenceSkipped, payload)
}

// reconcileShipIssueReference is the ship-time guard (see the file comment). It
// makes at most one EditPullRequest per call, never unwinds the ship response,
// and every audit row lands only after the forge took the edit it describes.
//
// Precondition order: the run must load; it must name an issue (checked before
// any plan read, forge call or row); the GitHub client and an installation id
// must be present (else an INFO skip, the GitLab residual); the repo must parse.
// Then the strict plan read: an unreadable plan writes plan_unreadable and only
// a lenient-partial plan continues, neutralize-only. A full-delivery run whose
// append is excluded writes append_not_allowed before the GET. The live PR must
// then be the run branch's (pr_not_run_branch otherwise), and a PR that is not
// open refuses the append.
func (s *Server) reconcileShipIssueReference(ctx context.Context, runID, stageID uuid.UUID, prNumber int) {
	runRow, err := s.cfg.RunRepo.GetRun(ctx, runID)
	if err != nil || runRow == nil {
		attrs := []slog.Attr{slog.String("run_id", runID.String())}
		if err != nil {
			attrs = append(attrs, slog.String("error", err.Error()))
		}
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"issue reference guard: load run failed; skipping the PR body check", attrs...)
		return
	}
	issueNumber, fromTriggerRef := shipIssueNumber(runRow)
	if issueNumber <= 0 {
		return
	}
	if s.cfg.GitHub == nil || runRow.InstallationID == nil || *runRow.InstallationID == 0 {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
			"issue reference guard: no GitHub client or installation; PR body not checked (GitLab residual)",
			slog.String("run_id", runID.String()),
			slog.Int("issue_number", issueNumber))
		return
	}
	repo, err := parseRepoOwnerName(runRow.Repo)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"issue reference guard: unparseable repo; skipping the PR body check",
			slog.String("run_id", runID.String()),
			slog.String("repo", runRow.Repo),
			slog.String("error", err.Error()))
		return
	}
	p, cause := s.loadShipPlan(ctx, runID)
	partial := p.IsPartialDelivery()
	appendCause := shipAppendExclusion(runRow.TriggerSource, fromTriggerRef)
	neutralizeOnly := false
	if cause != "" {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "issue reference guard: plan unreadable; appending nothing",
			slog.String("run_id", runID.String()),
			slog.String("cause", cause))
		s.recordShipReferenceSkipped(ctx, runID, stageID, issueNumber, prNumber, shipSkipPlanUnreadable, cause)
		// UU8: the lenient parent-walking read keeps the NEUTRALIZE direction only.
		if _, lenientPartial := s.partialDeliveryPlan(ctx, runID); !lenientPartial {
			return
		}
		partial, neutralizeOnly = true, true
	}
	if appendCause == "" {
		appendCause = s.shipLivenessExclusion(ctx, runRow, stageID)
	}
	if !partial && appendCause != "" {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
			"issue reference guard: append not allowed for this run; PR body not read",
			slog.String("run_id", runID.String()),
			slog.String("cause", appendCause))
		s.recordShipReferenceSkipped(ctx, runID, stageID, issueNumber, prNumber, shipSkipAppendNotAllowed, appendCause)
		return
	}
	scope := forge.FromGitHubInstallationID(*runRow.InstallationID)
	// A non-positive prNumber needs no guard of its own: GetPullRequest refuses
	// it before any request, which lands on the WARN-and-skip below.
	livePR, err := s.cfg.GitHub.GetPullRequest(ctx, scope, repo, prNumber)
	if err != nil || livePR == nil {
		attrs := []slog.Attr{slog.String("run_id", runID.String()), slog.Int("pr_number", prNumber)}
		if err != nil {
			attrs = append(attrs, slog.String("error", err.Error()))
		}
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"issue reference guard: get pr failed; PR body not checked", attrs...)
		return
	}
	wantBranch := shipRunBranch(runRow, stageID)
	if livePR.HeadRef != wantBranch {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"issue reference guard: PR head is not the run branch; PR body not edited",
			slog.String("run_id", runID.String()),
			slog.Int("pr_number", prNumber),
			slog.String("head_ref", livePR.HeadRef),
			slog.String("want_branch", wantBranch))
		s.recordShipReferenceSkipped(ctx, runID, stageID, issueNumber, prNumber, shipSkipPRNotRunBranch, "")
		return
	}
	if appendCause == "" && (livePR.State != "open" || livePR.Merged) {
		appendCause = shipAppendCausePRNotOpen
	}
	edit := planShipIssueReferenceEdit(livePR.Body, issueNumber, partial, appendCause == "" && !neutralizeOnly)
	if neutralizeOnly {
		// The plan_unreadable row already explains the missing append.
		edit.withheld = ""
	}
	if edit.body != livePR.Body {
		if err := s.cfg.GitHub.EditPullRequest(ctx, scope, repo, prNumber, edit.body); err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"issue reference guard: edit pr body failed; the PR body is unchanged",
				slog.String("run_id", runID.String()),
				slog.Int("pr_number", prNumber),
				slog.Int("issue_number", issueNumber),
				slog.String("error", err.Error()))
			return
		}
		if edit.rewritten > 0 {
			s.recordPartialDeliveryNeutralized(ctx, runID, stageID, issueNumber, prNumber, edit.rewritten)
		}
		if edit.appended != "" {
			s.appendShipReferenceRow(ctx, runID, stageID, categoryIssueReferenceAppended, map[string]any{
				"issue_number": issueNumber, "pr_number": prNumber, "reference": edit.appended,
			})
		}
	}
	if edit.withheld != "" {
		withheldCause := ""
		if edit.withheld == shipSkipAppendNotAllowed {
			withheldCause = appendCause
		}
		s.recordShipReferenceSkipped(ctx, runID, stageID, issueNumber, prNumber, edit.withheld, withheldCause)
	}
}

// recordPartialDeliveryNeutralized appends the operator-visible neutralized row
// (payload unchanged since #4085) and notifies.
func (s *Server) recordPartialDeliveryNeutralized(ctx context.Context, runID, stageID uuid.UUID, issueNumber, prNumber, rewritten int) {
	payload, _ := json.Marshal(map[string]any{
		"issue_number": issueNumber,
		"pr_number":    prNumber,
		"rewritten":    rewritten,
	})
	systemKind := audit.ActorSystem
	if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  categoryPartialDeliveryClosingReferenceNeutralized,
		ActorKind: &systemKind,
		Payload:   payload,
	}); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"issue reference guard: append audit entry failed after the PR body was rewritten",
			slog.String("run_id", runID.String()),
			slog.Int("pr_number", prNumber),
			slog.String("error", err.Error()))
		return
	}
	s.notifyOperatorVisible(ctx, runID, categoryPartialDeliveryClosingReferenceNeutralized)
}
