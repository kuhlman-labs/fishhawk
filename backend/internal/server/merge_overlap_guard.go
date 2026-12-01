package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// Merge overlap guard (E83.61 / #4119): POST /v0/runs/{run_id}/merge refuses
// while ANOTHER live run in the same repository and tenant, outside this run's
// lineage, has a conflict-resolution pass live (ADR-115 A2) whose effective
// scope intersects the paths THIS pull request changes at the head being
// merged. Merging then moves the base under that pass and leaves its resolution
// stale. Unlike the advisory #4118 surfaces it FAILS CLOSED: every
// undeterminable state refuses once a live pass exists elsewhere. allow_overlap + overlap_reason overrides any refusal and is
// recorded record-before-commit as a merge_overlap_overridden audit row.
// Contract: backend/internal/server/README.md § "Merge overlap guard".
//
// #4582: the delegated may_merge arm of AutoDriveRunGate runs the SAME guard
// (mergeOverlapAutoDriveHold) with no override, and a 409 refusal names other
// runs only to a caller that may read cross-run overlap (overlapDetailsVisible).
//
// #5604: an overlap whose shared paths are ALL documentation
// (mergeOverlapPathsDocsOnly: docs/** or *.md) is not a blocker, a partial
// relaxation of ADR-115 D4. Such an overlap surfaces at the other run's rebase
// as a mechanical union conflict instead of holding this merge. Any shared
// code path still blocks, and a docs-only overlap on an INCOMPLETE changed set
// is still undetermined (fail closed). Inline merge_run, merge-on-pass and the
// delegated may_merge arm all call this one guard, so all three exempt alike.
//
// ADR-115 A2 (#5751): only a live conflict-resolution pass blocks, meaning an
// implement row dispatched or running with an unconsumed
// stage_conflict_resolution_triggered row. An ordinary implement, a fix-up and a
// verify-only pass of any cause do not block. The stage stays LIVE (fail closed,
// A2 item 2) with no audit repository, a failed trigger or consumption read, an
// unconsumed newest trigger that is malformed or lacks anchors, and a stage
// where a merge-candidate trigger and a conflict-resolution trigger are both
// live. Inline merge_run, merge-on-pass and the delegated may_merge arm share
// this one guard, so all three change together.
//
// Residuals (A2 Risks):
//   - the unpinned implement arms (advance skip, a child without a wave base,
//     the held-commit resume) fetch the base at commit and cannot be told apart
//     server-side, so they are admitted (#4651 pins them);
//   - the guard reads trigger state at MERGE time. After a pushed resolution the
//     trigger is consumed, so that run's conflict-resolution verify pass no
//     longer blocks, and an overlapping merge in that window can need a second
//     resolution beyond the budget of one.

// CategoryDelegatedMergeOverlapRefused is the chained audit row the delegated
// may_merge arm appends when the merge overlap guard refuses it (#4582,
// approval condition C5). The payload carries counts plus code, reason and
// head only, NEVER another run's id, stage id, issue ref or path, so it needs
// no run-bound withholding. One row per distinct decision: a refusal equal to
// the latest row (same code, reason, head and counts) appends nothing, so a
// polling campaign driver does not write a row per tick. INTERNAL: registered
// in audit/categories.go, not an issue-comment surface.
const CategoryDelegatedMergeOverlapRefused = "delegated_merge_overlap_refused"

// CategoryMergeOverlapOverridden is the chained audit row handleMergeRun
// appends when an operator overrides a refusing merge overlap guard. It names
// other runs' ids, issue refs and paths, so it is withheld from run-bound
// subjects (withholdScopeOverlapFromRunBound). INTERNAL: registered in
// audit/categories.go, not an issue-comment surface.
const CategoryMergeOverlapOverridden = "merge_overlap_overridden"

// Merge overlap guard error codes. The two 409s are operator-visible
// preconditions; the 502 is a retryable read failure; the 503 is a failed
// record-before-commit override append.
const (
	mergeCodeOverlappingImplement      = "overlapping_implement_in_flight"
	mergeCodeOverlapUndetermined       = "overlap_undetermined"
	mergeCodeOverlapCheckFailed        = "overlap_check_failed"
	mergeCodeOverlapOverrideUnrecorded = "overlap_override_unrecorded"
)

// Reason tokens carried under the allow-listed `reason` detail key. The first
// three ride the 502 overlap_check_failed; the rest the 409
// overlap_undetermined.
const (
	overlapReasonForgeRead               = "forge_read"
	overlapReasonRunList                 = "run_list"
	overlapReasonStageRead               = "stage_read"
	overlapReasonChangedFilesCapped      = "changed_files_capped"
	overlapReasonRenameSourceUnknown     = "rename_source_unknown"
	overlapReasonRunListTruncated        = "run_list_truncated"
	overlapReasonChangedPathsUnavailable = "changed_paths_unavailable"
	overlapReasonScopeUnresolved         = "scope_unresolved"
)

// mergeOverlapReasonMaxBytes caps overlap_reason (approval condition C4): the
// value is stored verbatim on the audit chain, so an unbounded body is refused
// 400 before anything is read.
const mergeOverlapReasonMaxBytes = 2000

// overlapBlockingStageState is the stage-state filter of the guard: only a
// dispatched or running implement-type stage row can block. pending,
// awaiting_host_dispatch, awaiting_approval, awaiting_scope_decision and every
// terminal state do not — a planned or parked run is not writing files. A row
// in a blocking state counts only while it serves a conflict-resolution pass
// (overlapStageIsConflictResolutionPass).
func overlapBlockingStageState(st run.StageState) bool {
	return st == run.StageStateDispatched || st == run.StageStateRunning
}

// overlapStageIsConflictResolutionPass reports whether the dispatched or running
// implement stage st counts as a live candidate: ADR-115 A2 item 1 counts it
// only while it has an unconsumed stage_conflict_resolution_triggered row. The
// trigger is appended before the stage re-opens
// (conflictresolution_trigger.go), so no conflict-resolution pass runs without
// one. An ordinary implement, a fix-up and a verify-only pass of any cause have
// none, and do not block.
//
// A2 item 2 fails closed (the stage stays LIVE) when the state cannot be
// determined: no audit repository; a failed read of the triggers or of either
// consumption category; an unconsumed newest trigger that is malformed or lacks
// anchors; and a stage whose merge-candidate and conflict-resolution triggers
// are both live (the merge-candidate trigger is never read here, so it cannot
// mask the conflict pass).
//
// It reads overlapConflictTriggerUnconsumed, not liveConflictResolutionTrigger:
// the latter answers nil for an unconsumed malformed or half-populated trigger
// too, and A2 item 2 says that nil alone does not establish absence.
//
// Residuals: the unpinned implement arms (advance skip, a child without a wave
// base, the held-commit resume) cannot be told apart server-side and are
// admitted (#4651 pins them); and the state is read at MERGE time, so after a
// pushed resolution the trigger is consumed and that run's conflict-resolution
// verify pass no longer blocks (an overlapping merge in that window can need a
// second resolution beyond the budget of one). A trigger left unconsumed after a
// failed stage re-open counts as live.
func (s *Server) overlapStageIsConflictResolutionPass(ctx context.Context, st *run.Stage) bool {
	if s.cfg.AuditRepo == nil {
		return true // fail closed (ADR-115 A2 item 2): no audit access
	}
	unconsumed, err := s.overlapConflictTriggerUnconsumed(ctx, st.RunID, st.ID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"merge overlap guard: conflict-resolution trigger state unreadable; counting the stage as a live candidate",
			slog.String("run_id", st.RunID.String()),
			slog.String("stage_id", st.ID.String()),
			slog.String("error", err.Error()))
		return true // fail closed (ADR-115 A2 item 2): trigger state undeterminable
	}
	return unconsumed // ADR-115 A2 item 1: only a live conflict-resolution pass blocks
}

// overlapConflictTriggerUnconsumed reports whether the stage's newest
// stage_conflict_resolution_triggered row has no consumption row at or after
// it. It deliberately does not use liveConflictResolutionTrigger, whose nil
// result also covers an unconsumed trigger that is malformed or half-populated:
// the payload is never read here, so such a row is unconsumed like any other.
// A failed read of the triggers or of either consumption category is returned,
// even when no trigger exists.
func (s *Server) overlapConflictTriggerUnconsumed(ctx context.Context, runID, stageID uuid.UUID) (bool, error) {
	triggers, err := s.stageEntriesStrict(ctx, runID, stageID, CategoryStageConflictResolutionTriggered)
	if err != nil {
		return false, fmt.Errorf("read %s: %w", CategoryStageConflictResolutionTriggered, err)
	}
	unconsumed := len(triggers) > 0
	for _, category := range []string{CategoryStageConflictResolutionFailed, CategoryConflictResolutionPushed} {
		settled, err := s.stageEntriesStrict(ctx, runID, stageID, category)
		if err != nil {
			return false, fmt.Errorf("read %s: %w", category, err)
		}
		if unconsumed && len(settled) > 0 && settled[len(settled)-1].Sequence >= triggers[len(triggers)-1].Sequence {
			unconsumed = false
		}
	}
	return unconsumed, nil
}

// isMergeOverlapDocumentationPath reports whether p is documentation for the
// merge overlap guard's docs-only exemption (#5604): under docs/ (which covers
// docs/api/v0.openapi.yaml, docs/spec and docs/adr) or ending in .md. Both
// matches are case-SENSITIVE, because an inclusion that admits a merge must
// not widen under case folding: docs/x.go qualifies, Docs/x.go and NOTES.MD do
// not. The path is canonicalised first (path.Clean over slash form), so
// docs/../backend/x.go classifies as backend/x.go; an absolute path, ".",
// ".." and a "../" escape are never documentation. Deliberately NOT
// isDocumentationPath: that rule is the conflict-resolution review-skip rule
// and the campaign preview's docs_only class (#5221), and it would admit
// .mdx / .markdown / .rst / .adoc outside docs/, which still block here.
func isMergeOverlapDocumentationPath(p string) bool {
	p = path.Clean(toSlashPath(p))
	if p == "." || p == ".." || strings.HasPrefix(p, "/") || strings.HasPrefix(p, "../") {
		return false
	}
	return strings.HasPrefix(p, "docs/") || strings.HasSuffix(p, ".md")
}

// mergeOverlapPathsDocsOnly reports whether a NON-EMPTY shared-path list is
// entirely documentation (isMergeOverlapDocumentationPath). An empty list is
// not docs-only: it is no overlap at all, and the guard never reads it as an
// exemption.
func mergeOverlapPathsDocsOnly(paths []string) bool {
	if len(paths) == 0 {
		return false
	}
	for _, p := range paths {
		if !isMergeOverlapDocumentationPath(p) {
			return false
		}
	}
	return true
}

// mergeOverlapBlocker is one other run in a refusal: a confirmed blocker
// (Paths = the shared paths) or an undetermined candidate (Paths empty).
type mergeOverlapBlocker struct {
	RunID          string   `json:"run_id"`
	IssueRef       string   `json:"issue_ref,omitempty"`
	DecomposedFrom string   `json:"decomposed_from,omitempty"`
	StageID        string   `json:"stage_id"`
	StageType      string   `json:"stage_type"`
	StageState     string   `json:"stage_state"`
	Paths          []string `json:"paths"`
}

// mergeOverlapResult is mergeOverlapGuard's answer. Its ZERO VALUE ADMITS.
// Cause is the raw read error on overlap_check_failed: logged, never shipped.
type mergeOverlapResult struct {
	Status       int
	Code         string
	Reason       string
	Message      string
	Details      map[string]any
	Cause        error
	HeadSHA      string
	Blockers     []mergeOverlapBlocker
	Undetermined []mergeOverlapBlocker
}

func (o mergeOverlapResult) refused() bool { return o.Code != "" }

// overlapDetailsVisible reports whether a refusal may name other runs to id
// (#4582). It mirrors GET /v0/runs/{run_id}/scope-overlap's read posture — a
// run-bound subject is refused, and every other caller needs read:audit
// through requireWriteScope's cookie-session bypass — so the merge refusal
// never shows a caller more of other runs than the #4118 surfaces do.
func overlapDetailsVisible(id Identity) bool {
	return !isRunBoundSubject(id.Subject) && (id.TokenID == "" || hasScope(id, scopeGateViewRead))
}

// withheld returns the refusal a caller WITHOUT cross-run read access sees
// (#4582): for the two 409 codes the Details are rebuilt as counts, the head,
// the reason token (overlap_undetermined) or next_step
// (overlapping_implement_in_flight), details_withheld and required_scope, with
// no blocking / undetermined / blocking_run_id / stage_id key, and the
// overlapping_implement_in_flight Message is re-rendered naming no run, stage
// or path (the overlap_undetermined Message already names only a count). A
// 502 overlap_check_failed and an admitting zero value are returned unchanged:
// their details are already only reason / retryable. Blockers, Undetermined,
// HeadSHA, Code, Reason and Status are copied unchanged — the override
// fingerprint and the merge_overlap_overridden payload still read them.
func (o mergeOverlapResult) withheld() mergeOverlapResult {
	if o.Code != mergeCodeOverlappingImplement && o.Code != mergeCodeOverlapUndetermined {
		return o
	}
	out := o
	details := map[string]any{
		"blocking_count":     len(o.Blockers),
		"undetermined_count": len(o.Undetermined),
		"details_withheld":   true,
		"required_scope":     scopeGateViewRead,
	}
	if o.HeadSHA != "" {
		details["head_sha"] = o.HeadSHA
	}
	if o.Code == mergeCodeOverlapUndetermined {
		details["reason"] = o.Reason
	} else {
		details["next_step"] = "fishhawk_await_stage"
		out.Message = fmt.Sprintf("%d live run(s) elsewhere have a conflict-resolution pass dispatched or running on path(s) this pull request changes at head %s. Merging now moves the base under that pass and leaves its resolution stale (ADR-115 A2). The blocking runs, their stages and the shared paths are withheld: reading them requires read:audit (GET /v0/runs/{run_id}/scope-overlap). Wait for the stage to settle with fishhawk_await_stage, then re-invoke the merge; or pass allow_overlap:true with an overlap_reason to merge deliberately (audited as merge_overlap_overridden). No new merge verdict was recorded.",
			len(o.Blockers), o.HeadSHA)
	}
	out.Details = details
	return out
}

// liveOverlapCandidate is a candidate run with a blocking implement stage.
type liveOverlapCandidate struct {
	run   *run.Run
	stage *run.Stage
}

func (c liveOverlapCandidate) blocker(paths []string) mergeOverlapBlocker {
	b := mergeOverlapBlocker{
		RunID:      c.run.ID.String(),
		StageID:    c.stage.ID.String(),
		StageType:  string(c.stage.Type),
		StageState: string(c.stage.State),
		Paths:      paths,
	}
	if b.Paths == nil {
		b.Paths = []string{}
	}
	if c.run.TriggerRef != nil {
		b.IssueRef = *c.run.TriggerRef
	}
	if c.run.DecomposedFrom != nil {
		b.DecomposedFrom = c.run.DecomposedFrom.String()
	}
	return b
}

// overlapCheckFailed builds the 502 refusal. The message is static per
// reason; the raw cause rides Cause (logged) and never reaches the caller.
func overlapCheckFailed(reason string, cause error) mergeOverlapResult {
	what := "the pull request from the forge"
	switch reason {
	case overlapReasonRunList:
		what = "the repository's live runs"
	case overlapReasonStageRead:
		what = "another live run's stages"
	}
	return mergeOverlapResult{
		Status: http.StatusBadGateway,
		Code:   mergeCodeOverlapCheckFailed,
		Reason: reason,
		Message: "the merge overlap guard could not read " + what +
			", so the merge is refused (fail closed). No new merge verdict was recorded and the call is retryable; re-invoke the merge, or pass allow_overlap:true with an overlap_reason to merge deliberately (audited as merge_overlap_overridden).",
		Details: map[string]any{"reason": reason, "retryable": true},
		Cause:   cause,
	}
}

// overlapUndetermined builds the 409 overlap_undetermined refusal.
func overlapUndetermined(reason, headSHA string, undetermined []mergeOverlapBlocker) mergeOverlapResult {
	why := map[string]string{
		overlapReasonChangedFilesCapped:      "the forge truncated this pull request's comparison (the changed-file list reached GitHub's compare cap, or a patch body was omitted), so its changed-path set may be incomplete",
		overlapReasonRenameSourceUnknown:     "the forge reported a renamed file without its source path, so a changed path is unknown",
		overlapReasonRunListTruncated:        fmt.Sprintf("the live-run listing reached its %d-row cap, so a live run may have gone unscanned", scopeOverlapListLimit),
		overlapReasonChangedPathsUnavailable: "this deployment cannot read this run's changed paths (no GitHub client, no installation, an unparseable repo or no pull request number; GitLab runs land here)",
		overlapReasonScopeUnresolved:         "a live run's effective scope could not be resolved (no readable plan, or a read failed)",
	}[reason]
	if undetermined == nil {
		undetermined = []mergeOverlapBlocker{}
	}
	details := map[string]any{
		"reason":       reason,
		"blocking":     []mergeOverlapBlocker{},
		"undetermined": undetermined,
	}
	if headSHA != "" {
		details["head_sha"] = headSHA
	}
	return mergeOverlapResult{
		Status: http.StatusConflict,
		Code:   mergeCodeOverlapUndetermined,
		Reason: reason,
		Message: fmt.Sprintf("the merge overlap guard cannot rule out that this pull request overlaps a conflict-resolution pass live on another run (%d undetermined): %s. It fails closed. Clear the cause and re-invoke the merge, or pass allow_overlap:true with an overlap_reason to merge deliberately (an audited operator judgement, recorded as merge_overlap_overridden). No new merge verdict was recorded.",
			len(undetermined), why),
		Details:      details,
		HeadSHA:      headSHA,
		Undetermined: undetermined,
	}
}

// mergeOverlapGuard decides whether runRow's merge must be refused because
// another live run's conflict-resolution pass overlaps the PR's changed paths.
// Order:
//
//	(a) overlapCandidates (the #4118 enumeration): a ListRuns error → 502
//	    run_list; a truncated listing → 409 run_list_truncated;
//	(b) every candidate's stages: a read error → 502 stage_read; a candidate
//	    is LIVE when an implement-type stage is overlapBlockingStageState AND
//	    serving a conflict-resolution pass (ADR-115 A2,
//	    overlapStageIsConflictResolutionPass; an undeterminable trigger state
//	    counts as live);
//	(c) no live candidate → admit with NO forge read;
//	(d) the PR's changed paths: GitHub anchors unresolved → 409
//	    changed_paths_unavailable; GetPullRequest error, empty head/base or a
//	    ComparePatch(base_ref, head) error → 502 forge_read; a merged PR
//	    admits (the #3622 already_merged resume); every file Path plus every
//	    rename PreviousPath; a truncated comparison or a rename with no
//	    source leaves the set INCOMPLETE;
//	(e) each live candidate's effective scope (resolveOverlapScope):
//	    unresolved → undetermined; a non-empty intersection with at least
//	    one non-documentation path → blocker (its Paths keep the FULL
//	    intersection, docs included); an all-documentation intersection
//	    (mergeOverlapPathsDocsOnly, #5604) or an empty one → not a blocker,
//	    but undetermined on an incomplete changed set (fail closed);
//	(f) blockers → 409 overlapping_implement_in_flight (wins; undetermined is
//	    still carried); else an incomplete changed set (every non-blocking
//	    live candidate undetermined) → 409 changed_files_capped /
//	    rename_source_unknown; else any unresolved scope → 409
//	    scope_unresolved; else admit.
func (s *Server) mergeOverlapGuard(ctx context.Context, runRow *run.Run) mergeOverlapResult {
	cands, truncated, err := s.overlapCandidates(ctx, runRow)
	if err != nil {
		return overlapCheckFailed(overlapReasonRunList, err)
	}
	if truncated {
		return overlapUndetermined(overlapReasonRunListTruncated, "", nil)
	}

	var live []liveOverlapCandidate
	for _, cand := range cands {
		stages, err := s.cfg.RunRepo.ListStagesForRun(ctx, cand.ID)
		if err != nil {
			return overlapCheckFailed(overlapReasonStageRead, err)
		}
		var blocking *run.Stage
		for _, st := range stages {
			if st == nil || st.Type != run.StageTypeImplement || !overlapBlockingStageState(st.State) {
				continue
			}
			if !s.overlapStageIsConflictResolutionPass(ctx, st) {
				continue // ADR-115 A2: an ordinary implement, a fix-up or a verify-only pass never blocks
			}
			if blocking == nil || st.Sequence < blocking.Sequence {
				blocking = st
			}
		}
		if blocking != nil {
			live = append(live, liveOverlapCandidate{run: cand, stage: blocking})
		}
	}
	if len(live) == 0 {
		return mergeOverlapResult{}
	}
	sort.Slice(live, func(i, j int) bool {
		ri, rj := "", ""
		if live[i].run.TriggerRef != nil {
			ri = *live[i].run.TriggerRef
		}
		if live[j].run.TriggerRef != nil {
			rj = *live[j].run.TriggerRef
		}
		if ri != rj {
			return ri < rj
		}
		return live[i].run.ID.String() < live[j].run.ID.String()
	})

	unavailable := func() mergeOverlapResult {
		und := make([]mergeOverlapBlocker, 0, len(live))
		for _, c := range live {
			und = append(und, c.blocker(nil))
		}
		return overlapUndetermined(overlapReasonChangedPathsUnavailable, "", und)
	}
	if s.cfg.GitHub == nil || runRow.InstallationID == nil || *runRow.InstallationID == 0 {
		return unavailable()
	}
	repo, err := parseRepoOwnerName(runRow.Repo)
	if err != nil {
		return unavailable()
	}
	prNumber := parsePRNumberFromURL(runRow.PullRequestURL)
	if prNumber <= 0 {
		return unavailable()
	}
	scope := forge.FromGitHubInstallationID(*runRow.InstallationID)
	pr, err := s.cfg.GitHub.GetPullRequest(ctx, scope, repo, prNumber)
	if err != nil {
		return overlapCheckFailed(overlapReasonForgeRead, err)
	}
	if pr.Merged {
		return mergeOverlapResult{}
	}
	if pr.HeadSHA == "" || pr.BaseRef == "" {
		return overlapCheckFailed(overlapReasonForgeRead, errors.New("the forge returned an empty head sha or base ref"))
	}
	cmp, err := s.cfg.GitHub.ComparePatch(ctx, scope, repo, pr.BaseRef, pr.HeadSHA)
	if err != nil {
		return overlapCheckFailed(overlapReasonForgeRead, err)
	}
	changed := map[string]struct{}{}
	incomplete := ""
	if cmp.Truncated {
		incomplete = overlapReasonChangedFilesCapped
	}
	for _, f := range cmp.Files {
		changed[f.Path] = struct{}{}
		if f.PreviousPath != "" {
			changed[f.PreviousPath] = struct{}{}
		} else if f.Status == "renamed" && incomplete == "" {
			// An empty rename source is "source unknown", not "no source"
			// (githubclient/README.md): fail closed (approval condition C2).
			incomplete = overlapReasonRenameSourceUnknown
		}
	}

	out := mergeOverlapResult{HeadSHA: pr.HeadSHA}
	for _, c := range live {
		otherScope, ok := s.resolveOverlapScope(ctx, c.run)
		if !ok {
			out.Undetermined = append(out.Undetermined, c.blocker(nil))
			continue
		}
		var paths []string
		for p := range otherScope {
			if _, hit := changed[p]; hit {
				paths = append(paths, p)
			}
		}
		sort.Strings(paths)
		if len(paths) > 0 && !mergeOverlapPathsDocsOnly(paths) {
			out.Blockers = append(out.Blockers, c.blocker(paths))
		} else if incomplete != "" {
			out.Undetermined = append(out.Undetermined, c.blocker(nil))
		}
	}

	switch {
	case len(out.Blockers) > 0:
		first := out.Blockers[0]
		und := out.Undetermined
		if und == nil {
			und = []mergeOverlapBlocker{}
		}
		more := ""
		if n := len(out.Blockers) - 1; n > 0 {
			more = fmt.Sprintf(" (and %d more overlapping run(s))", n)
		}
		out.Status = http.StatusConflict
		out.Code = mergeCodeOverlappingImplement
		out.Message = fmt.Sprintf("run %s has a conflict-resolution pass %s on its %s stage %s, sharing %d path(s) this pull request changes at head %s%s. Merging now moves the base under that pass and leaves its resolution stale (ADR-115 A2). Wait for the stage to settle with fishhawk_await_stage, then re-invoke the merge; or pass allow_overlap:true with an overlap_reason to merge deliberately (audited as merge_overlap_overridden). No new merge verdict was recorded.",
			first.RunID, first.StageState, first.StageType, first.StageID, len(first.Paths), pr.HeadSHA, more)
		out.Details = map[string]any{
			"blocking":        out.Blockers,
			"undetermined":    und,
			"head_sha":        pr.HeadSHA,
			"next_step":       "fishhawk_await_stage",
			"blocking_run_id": first.RunID,
			"stage_id":        first.StageID,
		}
		return out
	case len(out.Undetermined) > 0:
		// An incomplete changed set is the broader gap, so it names the reason
		// even when a scope also failed to resolve.
		reason := overlapReasonScopeUnresolved
		if incomplete != "" {
			reason = incomplete
		}
		return overlapUndetermined(reason, pr.HeadSHA, out.Undetermined)
	}
	return mergeOverlapResult{}
}

// writeMergeOverlapRefusal renders a refusing guard: 502 for
// overlap_check_failed (only the allow-listed reason/retryable details plus
// run_id; the raw cause is logged), 409 otherwise, with run_id and pr_url
// merged into the details (mirroring writeMergeCandidateRefusal).
func (s *Server) writeMergeOverlapRefusal(w http.ResponseWriter, r *http.Request, runID uuid.UUID, prURL string, o mergeOverlapResult) {
	details := map[string]any{"run_id": runID.String(), "pr_url": prURL}
	for k, v := range o.Details {
		details[k] = v
	}
	attrs := []slog.Attr{slog.String("run_id", runID.String()), slog.String("code", o.Code), slog.String("reason", o.Reason)}
	if o.Cause != nil {
		attrs = append(attrs, slog.String("error", o.Cause.Error()))
	}
	s.cfg.Logger.LogAttrs(r.Context(), slog.LevelInfo, "merge: overlap guard refused before verdict", attrs...)
	status := o.Status
	if status == 0 {
		status = http.StatusConflict
	}
	s.writeError(w, r, status, o.Code, o.Message, details)
}

// mergeOverlapFingerprint keys override dedupe: the overridden code and
// reason, the head, the sorted run_id:stage_id pairs of every blocking and
// undetermined run, and the operator's reason. A changed blocker set, head or
// reason is a new judgement and gets a new row.
func mergeOverlapFingerprint(o mergeOverlapResult, overlapReason string) string {
	pairs := make([]string, 0, len(o.Blockers)+len(o.Undetermined))
	for _, b := range o.Blockers {
		pairs = append(pairs, "b:"+b.RunID+":"+b.StageID)
	}
	for _, u := range o.Undetermined {
		pairs = append(pairs, "u:"+u.RunID+":"+u.StageID)
	}
	sort.Strings(pairs)
	raw, _ := json.Marshal([]any{o.Code, o.Reason, o.HeadSHA, pairs, overlapReason})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// recordMergeOverlapOverride appends the merge_overlap_overridden row for an
// operator override of a refusing guard, RECORD-BEFORE-COMMIT: the caller
// invokes it before any verdict or merge-intent append and treats an error as
// 503 with nothing merged. overlapReason is stored VERBATIM (approval
// condition C3) as JSON data — never interpolated into a message, prompt or
// log line. A row already carrying the same fingerprint returns nil without
// appending, so fishhawk_merge_run's re-POST loop writes one row per distinct
// judgement; a read error is returned (fail closed).
func (s *Server) recordMergeOverlapOverride(ctx context.Context, runID uuid.UUID, prURL, subject string, o mergeOverlapResult, overlapReason string) error {
	fp := mergeOverlapFingerprint(o, overlapReason)
	rows, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryMergeOverlapOverridden)
	if err != nil {
		return err
	}
	for _, row := range rows {
		var p struct {
			Fingerprint string `json:"fingerprint"`
		}
		if row != nil && json.Unmarshal(row.Payload, &p) == nil && p.Fingerprint == fp {
			return nil
		}
	}
	blocking, undetermined := o.Blockers, o.Undetermined
	if blocking == nil {
		blocking = []mergeOverlapBlocker{}
	}
	if undetermined == nil {
		undetermined = []mergeOverlapBlocker{}
	}
	payload, err := json.Marshal(map[string]any{
		"run_id":            runID.String(),
		"pr_url":            prURL,
		"head_sha":          o.HeadSHA,
		"overridden_code":   o.Code,
		"overridden_reason": o.Reason,
		"blocking":          blocking,
		"undetermined":      undetermined,
		"overlap_reason":    overlapReason,
		"fingerprint":       fp,
	})
	if err != nil {
		return err
	}
	actorKind := audit.ActorUser
	params := audit.ChainAppendParams{
		RunID:        runID,
		Timestamp:    time.Now().UTC(),
		Category:     CategoryMergeOverlapOverridden,
		ActorKind:    &actorKind,
		ActorSubject: &subject,
		Payload:      payload,
	}
	if _, appendErr := s.cfg.AuditRepo.AppendChained(ctx, params); appendErr != nil {
		return appendErr
	}
	return nil
}

// delegatedOverlapDecision is the decision a delegated_merge_overlap_refused
// row records: counts plus code, reason and head, never another run's id or
// path (#4582, approval condition C5).
type delegatedOverlapDecision struct {
	HeadSHA           string `json:"head_sha"`
	RefusedCode       string `json:"refused_code"`
	RefusedReason     string `json:"refused_reason"`
	BlockingCount     int    `json:"blocking_count"`
	UndeterminedCount int    `json:"undetermined_count"`
}

// recordDelegatedMergeOverlapRefusal appends the delegated_merge_overlap_refused
// row for a delegated may_merge the guard refused (#4582, approval condition
// C5), unless the run's LATEST such row records the same decision: the
// campaign driver re-evaluates a parked run every tick, so one row per
// distinct decision, not per poll. A read or append error is returned; the
// caller logs it and still refuses (the refusal, not the record, is the
// control).
func (s *Server) recordDelegatedMergeOverlapRefusal(ctx context.Context, runRow *run.Run, subject string, o mergeOverlapResult) error {
	decision := delegatedOverlapDecision{
		HeadSHA:           o.HeadSHA,
		RefusedCode:       o.Code,
		RefusedReason:     o.Reason,
		BlockingCount:     len(o.Blockers),
		UndeterminedCount: len(o.Undetermined),
	}
	rows, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runRow.ID, CategoryDelegatedMergeOverlapRefused)
	if err != nil {
		return err
	}
	var latest *audit.Entry
	for _, row := range rows {
		if row != nil && (latest == nil || row.Sequence >= latest.Sequence) {
			latest = row
		}
	}
	if latest != nil {
		var prior delegatedOverlapDecision
		if json.Unmarshal(latest.Payload, &prior) == nil && prior == decision {
			return nil
		}
	}
	prURL := ""
	if runRow.PullRequestURL != nil {
		prURL = *runRow.PullRequestURL
	}
	payload, err := json.Marshal(map[string]any{
		"run_id":             runRow.ID.String(),
		"pr_url":             prURL,
		"head_sha":           decision.HeadSHA,
		"refused_code":       decision.RefusedCode,
		"refused_reason":     decision.RefusedReason,
		"blocking_count":     decision.BlockingCount,
		"undetermined_count": decision.UndeterminedCount,
	})
	if err != nil {
		return err
	}
	kind := actorKindForSubject(subject)
	_, err = s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:        runRow.ID,
		Timestamp:    time.Now().UTC(),
		Category:     CategoryDelegatedMergeOverlapRefused,
		ActorKind:    &kind,
		ActorSubject: &subject,
		Payload:      payload,
	})
	return err
}

// writeMergeOverlapOverrideUnrecorded renders the 503 for a failed override
// record: static message, the cause logged only.
func (s *Server) writeMergeOverlapOverrideUnrecorded(w http.ResponseWriter, r *http.Request, runID uuid.UUID, prURL string, cause error) {
	s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn, "merge: merge_overlap_overridden could not be recorded; refusing (record before commit)",
		slog.String("run_id", runID.String()), slog.String("error", cause.Error()))
	s.writeError(w, r, http.StatusServiceUnavailable, mergeCodeOverlapOverrideUnrecorded,
		"the merge overlap override could not be recorded on the audit chain, so nothing was merged or enqueued and no new merge verdict was recorded (record before commit); re-invoke the merge to retry.",
		map[string]any{"run_id": runID.String(), "pr_url": prURL, "retryable": true})
}
