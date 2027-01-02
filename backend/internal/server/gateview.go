package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/approval"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concern"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/diffsecrets"
	"github.com/kuhlman-labs/fishhawk/backend/internal/issuecomment"
	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	"github.com/kuhlman-labs/fishhawk/backend/internal/prompt"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
	"github.com/kuhlman-labs/fishhawk/backend/internal/specialistjob"
	"github.com/kuhlman-labs/fishhawk/redaction"
)

// gateViewResponse is GET /v0/runs/{run_id}/gate-view (#1960): the
// gate-scoped decision read that answers "what is still open at this gate
// and why" in ONE call. It carries each OPEN concern with its FULL note
// prose (unlike the run-status concerns block, which elides the note), the
// per-concern cross-round history reconstructed from the immutable audit
// payloads (fix-up routing claims + re-review confirmations), the settled
// ledger, and the run's suppressed relitigations.
//
// Concern history is reconstructed from audit payloads because concern.StateReason
// is OVERWRITTEN on every transition (MarkAddressedPending writes the
// routing reason, then applyConcernResolutions overwrites it with the
// re-review note). Failed concern joins set HistoryIncomplete and name
// their sources in HistoryGaps. ReviewHistory reports its own read status.
type gateViewResponse struct {
	fixupReadView
	RunID uuid.UUID `json:"run_id"`
	// StageKind echoes the optional stage_kind filter (plan|implement). Empty
	// when the caller asked for the whole run.
	StageKind               string                      `json:"stage_kind,omitempty"`
	Open                    []gateViewConcern           `json:"open"`
	Settled                 []gateViewSettledConcern    `json:"settled"`
	SuppressedRelitigations []gateViewSuppressedRelitig `json:"suppressed_relitigations"`
	ReviewHistory           *gateReviewHistory          `json:"review_history,omitempty"`
	// HistoryIncomplete is true when one or more audit-derived history joins
	// could not be built (AuditRepo unconfigured, or a per-category read
	// error). The concerns themselves are always intact — only the fixups[]
	// / resolutions[] / suppressed_relitigations[] cross-references may be
	// missing. HistoryGaps names each category that failed.
	HistoryIncomplete bool     `json:"history_incomplete"`
	HistoryGaps       []string `json:"history_gaps,omitempty"`
	// LiveValidation mirrors the run-status surface (#2045, E48.35): the run's
	// pending operator live-validation walk (count of requires_live_validation
	// criteria + the filed walk ref, or a file-manually signal). Distilled from
	// the newest live_validation walk marker; omitted (nil) when the run carried
	// no marked criterion. Same best-effort read as the run-status surface.
	LiveValidation *runLiveValidationPayload `json:"live_validation,omitempty"`
	// ReviewDiffTruncated surfaces, adjacent to the verdict, that an implement
	// review ran on a TRUNCATED diff (#2875): the runner cut the patch at 256 KiB
	// or the forge capped a compare, so the reviewer saw only a prefix. Distilled
	// from the newest implement_review_diff_truncated audit entry; omitted (nil)
	// when the run carried none. Carries the COMPLETE omitted-file list (unlike the
	// prompt, which is capped). Same best-effort read as LiveValidation.
	ReviewDiffTruncated *gateViewReviewDiffTruncated `json:"review_diff_truncated,omitempty"`
	// DiffSecretsSuppressed is what the reviewed diff-secrets allowlist
	// suppressed on this run (ADR-084 A2, #5230): the totals, the per-rule
	// attribution (SafeRuleID plus fingerprint, never a glob) and every
	// marker-suppressed location, folded across every diff_secrets_detected
	// entry exactly as the sticky PR status comment folds them. Omitted (nil)
	// when nothing was suppressed or rejected; omitted with a
	// diff_secrets_suppressed history_gaps entry when the read fails.
	DiffSecretsSuppressed *gateViewDiffSecretsSuppressed `json:"diff_secrets_suppressed,omitempty"`
	// ReviewHeadMismatch surfaces that the open implement-review round judged a
	// tree the PR does not carry (#3655): the newest review_head_mismatch audit
	// entry, recorded by the success PR ship when the round's reviewed tree
	// differs from the gate-certified tree the runner pushed. Omitted (nil) when
	// the run carried none, when a NEWER same-stage implement_review_started
	// round has since superseded it, or the read fails. Same best-effort read as
	// ReviewDiffTruncated.
	ReviewHeadMismatch *gateViewReviewHeadMismatch `json:"review_head_mismatch,omitempty"`
	// GateIsolation is which ADR-063 isolation path the run's gates ran under
	// (E51.2 / #2135), distilled from the gate_isolation_recorded rows: the
	// newest row, plus worst_class / worst_stage_id naming the most severe
	// class recorded on ANY stage so an earlier fallback or refusal is not
	// masked by a later container stage. Run-level — the stage_kind filter does
	// not apply. Omitted (nil) when no row was recorded (an older runner, or no
	// gate reached the runner's exec seam); omitted with a
	// gate_isolation_recorded history_gaps entry when the read or a decode
	// fails. See gateIsolationForRun.
	GateIsolation *gateViewGateIsolation `json:"gate_isolation,omitempty"`
	// Captain is ADR-083 rule 4's non-captain approval note (E76.3 / #3766):
	// the repository's current captain and every human approver on this run
	// who is not that captain. It is INFORMATIONAL — an approval by someone
	// other than the captain stays valid and counted; nothing here reaches
	// eligibility, quorum or the advance decision (ADR-083 rule 1). Omitted
	// (nil) when the captain record is not wired; omitted with a
	// history_gaps entry when the captain read or the approval read fails,
	// so the block is never built from a partial read.
	Captain *gateViewCaptain `json:"captain,omitempty"`
	// Precedent is the bounded precedent block for the run's open human gate
	// (E75.4 / #3732, ADR-082 decision (c)): how this class of gate was decided
	// before in this repository, computed through the same query as GET
	// /v0/precedent and recorded once on the chain as precedent_surfaced.
	// DISPLAY-ONLY — never authority, never a gate input, never an agent input;
	// Open / Settled and every gate outcome are identical with or without it.
	// Omitted (nil) for a run-bound mcp:run: caller (the agent-input half of
	// ADR-082 rule 6, enforced HERE and not only at prompt render: this surface
	// authorizes a run-bound token by the cross-run subject guard alone), when
	// no human gate is open, or when the computation degrades — see
	// gatePrecedentFor, leaving the response byte-identical.
	Precedent *gatePrecedentBlock `json:"precedent,omitempty"`
	// Divergence is the newest unanswered divergence question on the run
	// (E75.5 / #3733, ADR-082 decision (d)) — the same block, from the same
	// helper (openDivergenceFor), as GET /v0/runs/{id}. OPTIONAL and
	// DISPLAY-ONLY: Open / Settled and every gate outcome are identical with
	// or without it. Omitted (nil) under the shipped default (divergence
	// disabled), for a run-bound mcp:run: caller (ADR-082 rule 6), when no
	// question is open, or when a read fails.
	Divergence *divergenceQuestion `json:"divergence,omitempty"`
	// CrewMessages lists every OPEN crew `finding` / `notice` thread root
	// anchored on this run, whatever its recipient role (E77.7 / #3741, ADR-081
	// D1 option 3) — a finding addressed to the architect, security or
	// historian has no stage to read it, so the gate is its only surface. It is
	// ADVISORY: a finding is a crew_messages row, never a concern, so it is
	// absent from Open and from every merge-gate read. Each entry's text leaves
	// only as Rendered, the prompt.RenderCrewMessages quarantine envelope.
	// Omitted (nil) for EVERY run-bound mcp:run: caller: this surface
	// authorizes one by the cross-run subject guard alone, and an
	// implement-stage token is such a token, so without the omission the gate
	// view would be an un-gated read path into crew text (ARCHITECTURE.md §6
	// invariant #8). Omitted with no gap when the mailbox is not wired, and
	// with a crew_messages history_gaps entry when the read fails, so a partial
	// read is never rendered as absence.
	CrewMessages []gateViewCrewMessage `json:"crew_messages,omitempty"`
	// Consults is the run's crew consults (E77.8 / #3742, ADR-081 #3727):
	// what a plan or review stage ASKED another crew role and what came back.
	// ALWAYS PRESENT — an empty array when the run sent none, the
	// SuppressedRelitigations posture, so an absent block is never confused
	// with "asked nothing". A read failure yields an EMPTY array plus a
	// history_gaps entry and history_incomplete, never a partially-built
	// block and never a failed request.
	Consults []gateViewConsult `json:"consults"`
	// MergeReadiness names what would make POST /v0/runs/{run_id}/merge refuse
	// fast or queue a merge that never fires (#4086), computed by the SAME
	// helpers the merge endpoint calls (acceptanceStaleRefusal and
	// reviewCoverageRefusal (#4219)), so those legs cannot drift. Its
	// approvalDismissedCheck leg is ADVISORY: since ADR-112 (#4619) the merge
	// endpoint's approval refusal comes from the in-lock forge-approval fold
	// (forge_approval_required), so the two surfaces deliberately differ on
	// that leg (ADR-112 R3). Computed only
	// by handleGetRunGateView — never by buildGateView, which the attention
	// scan calls once per run — because the approval half costs forge reads.
	// Omitted (nil) when the run has no pull request url or is failed /
	// cancelled (the merge endpoint refuses those with run_not_mergeable
	// first). See gateViewMergeReadinessFor.
	MergeReadiness *gateViewMergeReadiness `json:"merge_readiness,omitempty"`
	// MergeCandidateQueue is the run's ACTIVE ADR-092 held-pass queue entry
	// (E83.85 / #4200) — the same projection GET /v0/runs/{id} carries
	// (mergeCandidateQueuePayloadForCaller), so the gate the operator merges from
	// shows whether the pass is held (and behind whom) or live. Computed only
	// by handleGetRunGateView. Omitted (nil) when the queue is unwired or the
	// run has no active entry; omitted with a merge_candidate_queue
	// history_gaps entry when the store read fails.
	MergeCandidateQueue *runMergeCandidateQueuePayload `json:"merge_candidate_queue,omitempty"`
	// MergeQueueEjection is the run's UNRESOLVED merge-queue ejection
	// (ADR-093 D4, E87.6 / #4297) — the same projection GET /v0/runs/{id}
	// carries (mergeQueueEjectionFor), so the gate the operator merges from
	// names why the run left the queue and how it re-enters. Computed only by
	// handleGetRunGateView. Omitted (nil) when the run's newest queue row is
	// not ejected, the queue is unwired or the store lacks the capability;
	// omitted with a merge_queue_ejection history_gaps entry when the store
	// read fails.
	MergeQueueEjection *mergeQueueEjectionView `json:"merge_queue_ejection,omitempty"`
	// MergeCandidateVerdict is the ADR-096 verdict-transfer block (E87.2 /
	// #4293, ADR-098 D3): the transfer mode, the merge-candidate verdict of the
	// run's CURRENT head (newest Fishhawk-recorded head on the chain) with its
	// source (recorded | transferred), the newest refused transfer and the
	// shadow decisions paired at read time with the real pass outcome. ALWAYS
	// PRESENT on handleGetRunGateView; omitted only when a read fails, which
	// records a merge_candidate_verdict history_gaps entry instead. Computed
	// only by handleGetRunGateView. See gateViewMergeCandidateVerdictFor.
	MergeCandidateVerdict *gateViewMergeCandidateVerdict `json:"merge_candidate_verdict,omitempty"`
	// SpecialistJobs lists the run's COMPLETED specialist jobs (E85.15 /
	// #4363) in completed_sequence order, each with its provenance and
	// blocking_eligible (specialistjob.BlockingEligible). DISPLAY-ONLY: it
	// feeds no gate, merge or advance decision. Enum and id members only, so
	// no job-authored text reaches a caller — a run-bound mcp:run: caller
	// included. Computed only by handleGetRunGateView (never buildGateView,
	// which the attention scan calls per run), from the run row's account.
	// Omitted (nil) when the specialist-job store is not wired or the run has
	// no completed job; omitted with a specialist_jobs history_gaps entry when
	// the run's account id is unparseable or the read fails.
	SpecialistJobs []gateViewSpecialistJob `json:"specialist_jobs,omitempty"`
	// FanInConflict is a decomposed parent's UNRESOLVED fan-in conflict
	// (#4343): its base attribution and the remedy that actually works.
	// Run-level — the stage_kind filter does not apply. Computed only by
	// handleGetRunGateView. Omitted (nil) when the run has no unresolved
	// conflict or no AuditRepo; omitted with a fan_in history_gaps entry when
	// a read or a payload decode fails. See fanInConflictForRun.
	FanInConflict *gateViewFanInConflict `json:"fan_in_conflict,omitempty"`
	// ScopeOverlap is the LIVE cross-run scope overlap (E83.60 / #4118): every
	// other non-terminal run in the repo and tenant whose effective scope
	// shares files with this run's. Advisory; run-level. Computed only by
	// handleGetRunGateView. Omitted (nil) for a run-bound mcp:run: caller (it
	// names other runs) and when the ListRuns scan fails. See
	// computeScopeOverlap.
	ScopeOverlap *scopeOverlapPayload `json:"scope_overlap,omitempty"`
	// MergeCandidateStaleness is the read-time staleness of an open
	// decomposed parent's consolidated PR head against its base tip (E85.4 /
	// #4147): fresh | stale | undetermined, with next_step
	// fishhawk_rebase_run_branch on stale. The same block GET /v0/runs/{id}
	// carries. Computed only by handleGetRunGateView — never by
	// buildGateView, which the attention scan calls per run — because it
	// costs up to three forge GETs per (run, recorded head) per 60s cache
	// entry. Omitted (nil) for a run that is not an open, non-terminal
	// decomposed parent with a pull request; omitted with a
	// merge_candidate_staleness history_gaps entry when the children list or
	// the chain-head read fails, so an unreadable state is never shown as
	// fresh. See mergeCandidateStalenessFor.
	MergeCandidateStaleness *mergeCandidateStalenessPayload `json:"merge_candidate_staleness,omitempty"`
	// SliceReviewsLost names each SUCCEEDED slice child of a decomposed parent
	// whose latest implement-review round is lost (ADR-140 D6, #5047): the round
	// settled with no verdict, the child has no round, or the round is still
	// unsettled past its review budget. A read-time projection: the coverage hold
	// (review_coverage_incomplete) is unchanged and independent of it. An action
	// is advertised only when the verb's own ladder passed and the round's
	// recorded inputs loaded and parsed at read time; a later loss can still draw
	// the verb's 502. Computed only by handleGetRunGateView. Omitted (nil) when
	// no slice review is lost or the coverage guards do not apply; omitted with a
	// slice_reviews history_gaps entry when a coverage read fails, and an entry
	// whose recovery read fails, or whose round moved between the two reads,
	// reports rerun_eligibility unknown with the same gap. See
	// sliceReviewsLostForRun.
	SliceReviewsLost []gateViewSliceReviewLost `json:"slice_reviews_lost,omitempty"`
	// DemandSources is where each migrated repository demand field came from
	// on each stage (ADR-161 D6 / #5996): the NEWEST demand_sources_recorded
	// row per stage, in sequence order, each source spec (stage | workflow),
	// host_fallback (naming the deprecated variable, never its value), default
	// or unreported (a registered runner field the runner did not report or
	// reported outside the vocabulary — never read as honoured). Run-level —
	// the stage_kind filter does not apply. Omitted (nil) when no row was
	// recorded; omitted with a demand_sources_recorded history_gaps entry when
	// the read or ANY row's decode fails. See demandSourcesForRun.
	DemandSources *gateViewDemandSources `json:"demand_sources,omitempty"`
}

// gateViewFanInConflict is the gate view's fan_in_conflict block (#4343).
// Kind is base_fold_conflict (the consolidated head is clean but behind
// base_ref: the base-tip fold conflicted with an integrated slice) or
// slice_conflict (a slice failed to merge into the consolidated branch and
// failed the parent implement stage category B). The slice, child and base
// fields are the system-written attribution from the slices_integrated
// base_fold_conflict member or the slice_integration_conflict payload;
// ConflictingBasePaths is always an array. Remedy names the verb that resolves
// the kind.
type gateViewFanInConflict struct {
	Kind                  string   `json:"kind"`
	Sequence              int64    `json:"sequence"`
	ConflictingSliceIndex *int     `json:"conflicting_slice_index,omitempty"`
	ConflictingChildRunID string   `json:"conflicting_child_run_id,omitempty"`
	BaseRef               string   `json:"base_ref,omitempty"`
	BaseSHA               string   `json:"base_sha,omitempty"`
	BaseAttribution       string   `json:"base_attribution,omitempty"`
	ConflictingBasePaths  []string `json:"conflicting_base_paths"`
	CompareTruncated      bool     `json:"compare_truncated"`
	Remedy                string   `json:"remedy"`
}

const (
	// gateViewGapFanIn names a failed fan_in_conflict read or decode (#4343).
	gateViewGapFanIn = "fan_in"

	fanInConflictKindBaseFold = "base_fold_conflict"
	fanInConflictKindSlice    = "slice_conflict"

	// fanInBaseAttributionMeaning explains base_attribution in both remedies.
	fanInBaseAttributionMeaning = "base_attribution reads: paths_overlap = the attributed slice and the base delta share conflicting_base_paths; no_base_overlap = complete compares share no path (a slice-vs-slice conflict); unavailable:<reason> = attribution could not be decided (compare_unsupported, compare_failed or compare_truncated)."

	fanInRemedyBaseFold = "The consolidated head is clean but behind base_ref: the base-tip fold conflicted with an integrated slice. No manual resolution is needed. At merge, call fishhawk_rebase_run_branch: on this conflict it authorizes the bounded conflict-resolution pass (ceiling 1, #3202 / #4304), an agent that merges the base into the branch and pushes the result. " + fanInBaseAttributionMeaning

	fanInRemedySlice = "A slice failed to merge into the consolidated branch, so the parent implement stage failed category B. The conflicting child SUCCEEDED, so fishhawk_resume_run refuses it (recovery_not_eligible). Restart instead: fishhawk_start_campaign_item_run for a campaign item, otherwise fishhawk_start_run. Carry the conflicting paths into the new plan gate so they land in one slice. " + fanInBaseAttributionMeaning
)

// fanInSlicesIntegratedPayload is the subset of the orchestrator's
// slices_integrated payload the fan_in_conflict block reads.
type fanInSlicesIntegratedPayload struct {
	BaseRef          string                    `json:"base_ref"`
	BaseSHA          string                    `json:"base_sha"`
	BaseFoldOutcome  string                    `json:"base_fold_outcome"`
	BaseFoldConflict *fanInConflictAttribution `json:"base_fold_conflict"`
}

// fanInConflictAttribution is the attribution member shared by
// slices_integrated.base_fold_conflict and the slice_integration_conflict
// payload.
type fanInConflictAttribution struct {
	ConflictingSliceIndex *int     `json:"conflicting_slice_index"`
	ConflictingChildRunID string   `json:"conflicting_child_run_id"`
	BaseSHA               string   `json:"base_sha"`
	ConflictingBasePaths  []string `json:"conflicting_base_paths"`
	BaseAttribution       string   `json:"base_attribution"`
	CompareTruncated      bool     `json:"compare_truncated"`
}

// fanInConflictForRun builds the fan_in_conflict block (#4343) from the run's
// slices_integrated and slice_integration_conflict rows. Selection:
//
//   - a slice_integration_conflict newer than the newest slices_integrated (or
//     with none present) -> kind slice_conflict. A slices_integrated row is
//     written only by a clean pass, so a newer one means every slice merged.
//   - otherwise the newest slices_integrated whose base_fold_outcome is
//     conflict -> kind base_fold_conflict, UNTIL it is actually superseded
//     (#4343 approval condition C1): by a newer slices_integrated whose fold
//     landed (merged or created_at_tip), by a newer branch_rebased or
//     conflict_resolution_pushed, or by the run's PR merging. A newer
//     not_attempted or deferred_children_in_flight row does NOT supersede it:
//     a no-op pass (a repeated consolidate or /integrate-wave) writes one
//     without folding, so the head is still behind.
//   - otherwise -> nil.
//
// No AuditRepo -> nil, no gap. A list error or an undecodable payload -> nil
// plus a fan_in history_gaps entry, never a block built from a partial read.
func (s *Server) fanInConflictForRun(ctx context.Context, runID uuid.UUID, resp *gateViewResponse) *gateViewFanInConflict {
	if s.cfg.AuditRepo == nil {
		return nil
	}
	gap := func(what string, err error) *gateViewFanInConflict {
		s.cfg.Logger.Warn("gate-view: "+what+"; omitting fan_in_conflict block",
			"run_id", runID.String(), "error", err.Error())
		resp.HistoryIncomplete = true
		resp.HistoryGaps = append(resp.HistoryGaps, gateViewGapFanIn)
		return nil
	}
	integrated, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, "slices_integrated")
	if err != nil {
		return gap("list slices_integrated failed", err)
	}
	conflicts, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, "slice_integration_conflict")
	if err != nil {
		return gap("list slice_integration_conflict failed", err)
	}
	if len(integrated) == 0 && len(conflicts) == 0 {
		return nil
	}

	// ListForRunByCategory is sequence-ascending, so the last row is the newest.
	if n := len(conflicts); n > 0 {
		sc := conflicts[n-1]
		if len(integrated) == 0 || sc.Sequence > integrated[len(integrated)-1].Sequence {
			var p fanInConflictAttribution
			if uerr := json.Unmarshal(sc.Payload, &p); uerr != nil {
				return gap("decode slice_integration_conflict payload failed", uerr)
			}
			return newFanInConflictBlock(fanInConflictKindSlice, sc.Sequence, "", p.BaseSHA, &p, fanInRemedySlice)
		}
	}

	// Decode every slices_integrated row: the conflict row and each newer row
	// that may supersede it are all read, so a row that does not decode could
	// be either and the block is not built around it.
	payloads := make([]fanInSlicesIntegratedPayload, len(integrated))
	for i, e := range integrated {
		if uerr := json.Unmarshal(e.Payload, &payloads[i]); uerr != nil {
			return gap("decode slices_integrated payload failed", uerr)
		}
	}
	idx := -1
	for i := len(payloads) - 1; i >= 0; i-- {
		if payloads[i].BaseFoldOutcome == "conflict" {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil
	}
	conflictSeq := integrated[idx].Sequence
	for i := idx + 1; i < len(payloads); i++ {
		if o := payloads[i].BaseFoldOutcome; o == "merged" || o == "created_at_tip" {
			return nil
		}
	}
	for _, category := range []string{CategoryBranchRebased, CategoryConflictResolutionPushed} {
		rows, lerr := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, category)
		if lerr != nil {
			return gap("list "+category+" failed", lerr)
		}
		if n := len(rows); n > 0 && rows[n-1].Sequence > conflictSeq {
			return nil
		}
	}
	merged, err := s.runPRObservablyMerged(ctx, runID)
	if err != nil {
		return gap("read pr merged state failed", err)
	}
	if merged {
		return nil
	}
	p := payloads[idx]
	return newFanInConflictBlock(fanInConflictKindBaseFold, conflictSeq, p.BaseRef, p.BaseSHA, p.BaseFoldConflict, fanInRemedyBaseFold)
}

// newFanInConflictBlock assembles the block from an attribution member (nil
// when the row carried none) with conflicting_base_paths always an array.
func newFanInConflictBlock(kind string, seq int64, baseRef, baseSHA string, a *fanInConflictAttribution, remedy string) *gateViewFanInConflict {
	b := &gateViewFanInConflict{
		Kind: kind, Sequence: seq, BaseRef: baseRef, BaseSHA: baseSHA,
		ConflictingBasePaths: []string{}, Remedy: remedy,
	}
	if a != nil {
		b.ConflictingSliceIndex = a.ConflictingSliceIndex
		b.ConflictingChildRunID = a.ConflictingChildRunID
		b.BaseAttribution = a.BaseAttribution
		b.CompareTruncated = a.CompareTruncated
		if a.ConflictingBasePaths != nil {
			b.ConflictingBasePaths = a.ConflictingBasePaths
		}
	}
	return b
}

// gateViewSpecialistJob is one completed specialist job in the gate view's
// display-only specialist_jobs block (E85.15 / #4363).
type gateViewSpecialistJob struct {
	JobID             string `json:"job_id"`
	Kind              string `json:"kind"`
	Verdict           string `json:"verdict"`
	Provenance        string `json:"provenance"`
	BlockingEligible  bool   `json:"blocking_eligible"`
	CompletedSequence int64  `json:"completed_sequence"`
}

// gateViewGapSpecialistJobs names a failed specialist_jobs read (#4363).
const gateViewGapSpecialistJobs = "specialist_jobs"

// gateViewMergeReadiness is the gate view's merge-readiness block (#4086).
// Blockers carries each determined refusal the merge endpoint would return
// (acceptance_stale, review_coverage_incomplete, first_officer_finding_open)
// with the endpoint's own message and details, plus the ADVISORY
// approval_dismissed blocker the endpoint no longer returns (ADR-112 /
// #4619: its approval refusal is the in-lock forge-approval fold).
// Undetermined names every check that could not reach a verdict — the approval
// check's fail-open reasons, or an acceptance-history, review-coverage or
// first-officer concern read failure — so an empty Blockers list is never read as "nothing blocks" when a check did
// not run. Both arrays are always present (possibly empty) when the block is.
type gateViewMergeReadiness struct {
	fixupReadView
	Blockers     []gateViewMergeBlocker `json:"blockers"`
	Undetermined []string               `json:"undetermined"`
}

// gateViewMergeBlocker is one merge-readiness blocker: the 409 code the merge
// endpoint would return, its message and its details object. The advisory
// dismissal remedy also carries the read-side pre-approval check.
type gateViewMergeBlocker struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitempty"`
}

// gateViewGapMergeReadiness is the history_gaps entry recorded when the
// merge-readiness block's audit-chain half (the run's stages, its acceptance
// re-open / outcome history, or its review-coverage history) could not be
// read. Recorded once however many of those reads fail.
const gateViewGapMergeReadiness = "merge_readiness"

// gateViewGapMergeCandidateQueue names a failed ADR-092 queue read (#4200).
const gateViewGapMergeCandidateQueue = "merge_candidate_queue"

// gateViewGapMergeQueueEjection names a failed merge_queue_ejection store
// read (ADR-093 D4 / #4297).
const gateViewGapMergeQueueEjection = "merge_queue_ejection"

// gateViewGapMergeCandidateVerdict names a failed merge_candidate_verdict
// read (E87.2 / #4293).
const gateViewGapMergeCandidateVerdict = "merge_candidate_verdict"

// gateViewGapMergeCandidateStaleness names a failed merge_candidate_staleness
// read (the children list or the chain head; E85.4 / #4147).
const gateViewGapMergeCandidateStaleness = "merge_candidate_staleness"

// gateViewMergeCandidateStalenessFor builds the gate view's
// merge_candidate_staleness block, or nil plus a history_gaps entry when a
// read fails, so an unreadable state is named rather than read as fresh.
func (s *Server) gateViewMergeCandidateStalenessFor(ctx context.Context, runRow *run.Run, resp *gateViewResponse) *mergeCandidateStalenessPayload {
	block, err := s.mergeCandidateStalenessFor(ctx, runRow)
	if err != nil {
		s.cfg.Logger.Warn("gate view: merge-candidate staleness read failed; omitting merge_candidate_staleness",
			"run_id", runRow.ID.String(), "error", err.Error())
		resp.HistoryIncomplete = true
		resp.HistoryGaps = append(resp.HistoryGaps, gateViewGapMergeCandidateStaleness)
		return nil
	}
	return block
}

// gateViewMergeCandidateVerdict is the gate view's merge_candidate_verdict
// block (E87.2 / #4293, ADR-096 D1/D2/D5 under ADR-098 D3).
//
// HeadSHA is the run's CURRENT head as the chain records it
// (gateViewCurrentHead), and State / Cause / Source / TransferredFrom /
// RootHead are mergeCandidateVerifyState for EXACTLY that head — the
// predicate the merge gate reads — so a fix-up or conflict-resolution push
// landing after a transferred base-advance head reports the NEW head's state,
// never the older transferred verdict. Source is set only for a passed or
// failed state; outside enforce a transferred row is ignored there (the
// rollback contract), so the block never shows source transferred in off or
// shadow. Shadow and FalseTransfers are always present (possibly empty).
type gateViewMergeCandidateVerdict struct {
	TransferMode        string                   `json:"transfer_mode"`
	HeadSHA             string                   `json:"head_sha,omitempty"`
	State               string                   `json:"state,omitempty"`
	Cause               string                   `json:"cause,omitempty"`
	Source              string                   `json:"source,omitempty"`
	TransferredFrom     string                   `json:"transferred_from,omitempty"`
	RootHead            string                   `json:"root_head,omitempty"`
	LastTransferRefusal *gateViewTransferRefusal `json:"last_transfer_refusal,omitempty"`
	Shadow              []gateViewTransferShadow `json:"shadow"`
	// FalseTransfers names the to_head of every shadow would_transfer whose
	// newest recorded pass FAILED — the named finding.
	FalseTransfers []string `json:"false_transfers"`
}

// gateViewTransferRefusal is the newest merge_candidate_verdict_transfer_refused
// row. ReasonDetail is UNTRUSTED (classifier text naming repository paths),
// neutralized by issuecomment.NeutralizeUntrustedInline; ReasonUntrusted is
// always true.
type gateViewTransferRefusal struct {
	ToHead          string `json:"to_head"`
	FromHead        string `json:"from_head"`
	ReasonCode      string `json:"reason_code"`
	ReasonDetail    string `json:"reason_detail,omitempty"`
	ReasonUntrusted bool   `json:"reason_untrusted"`
	Mode            string `json:"mode,omitempty"`
	Sequence        int64  `json:"sequence"`
}

// gateViewTransferShadow is one shadow decision paired with the newest
// RECORDED merge_candidate_verified result for its to_head (PassResult, empty
// while none landed). FalseTransfer = WouldTransfer && PassResult == failed.
// ReasonDetail is UNTRUSTED and neutralized like gateViewTransferRefusal's.
type gateViewTransferShadow struct {
	ToHead          string `json:"to_head"`
	FromHead        string `json:"from_head"`
	WouldTransfer   bool   `json:"would_transfer"`
	ReasonCode      string `json:"reason_code"`
	ReasonDetail    string `json:"reason_detail,omitempty"`
	ReasonUntrusted bool   `json:"reason_untrusted"`
	DurationMS      int64  `json:"duration_ms"`
	Sequence        int64  `json:"sequence"`
	PassResult      string `json:"pass_result,omitempty"`
	FalseTransfer   bool   `json:"false_transfer"`
}

// gateViewTransferReasonCodeMax bounds a rendered reason_code. Codes are a
// closed Fishhawk-written enum; the bound and the neutralizer are defence in
// depth against a hand-written chain row.
const gateViewTransferReasonCodeMax = 64

// gateViewMergeCandidateVerdictFor builds the merge_candidate_verdict block.
// Any read failure (no audit repository, the head read, the verify-state read,
// or the refused / shadow / verified category reads) returns nil plus a
// merge_candidate_verdict history_gaps entry: the block is never built from a
// partial read, and an unreadable state is never shown as "unverified".
// Pairing is computed here, at read time, from durable rows, so it has no
// write race with the async shadow append.
func (s *Server) gateViewMergeCandidateVerdictFor(ctx context.Context, runRow *run.Run, resp *gateViewResponse) *gateViewMergeCandidateVerdict {
	gap := func(err error) *gateViewMergeCandidateVerdict {
		s.cfg.Logger.Warn("gate view: merge-candidate verdict read failed; omitting merge_candidate_verdict",
			"run_id", runRow.ID.String(), "error", err.Error())
		resp.HistoryIncomplete = true
		resp.HistoryGaps = append(resp.HistoryGaps, gateViewGapMergeCandidateVerdict)
		return nil
	}
	if s.cfg.AuditRepo == nil {
		return gap(errors.New("no audit repository is wired"))
	}
	block := &gateViewMergeCandidateVerdict{
		TransferMode:   string(s.mergeCandidateTransferMode()),
		Shadow:         []gateViewTransferShadow{},
		FalseTransfers: []string{},
	}
	head, err := s.gateViewCurrentHead(ctx, runRow.ID)
	if err != nil {
		return gap(err)
	}
	if head != "" {
		st, err := s.mergeCandidateVerifyState(ctx, runRow, head)
		if err != nil {
			return gap(err)
		}
		block.HeadSHA, block.State, block.Cause = head, st.State, st.Cause
		if st.State == mergeCandidateStatePassed || st.State == mergeCandidateStateFailed {
			block.Source, block.TransferredFrom, block.RootHead = st.Source, st.TransferredFrom, st.RootHead
		}
	}

	refused, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runRow.ID, CategoryMergeCandidateVerdictTransferRefused)
	if err != nil {
		return gap(err)
	}
	for i := len(refused) - 1; i >= 0; i-- {
		var p mergeCandidateTransferPayload
		if json.Unmarshal(refused[i].Payload, &p) != nil {
			continue
		}
		block.LastTransferRefusal = &gateViewTransferRefusal{
			ToHead: p.ToHead, FromHead: p.FromHead,
			ReasonCode:      neutralizeTransferReasonCode(p.ReasonCode),
			ReasonDetail:    issuecomment.NeutralizeUntrustedInline(p.ReasonDetail, mergeCandidateTransferDetailMax),
			ReasonUntrusted: true,
			Mode:            p.Mode,
			Sequence:        refused[i].Sequence,
		}
		break
	}

	shadows, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runRow.ID, CategoryMergeCandidateVerdictTransferShadow)
	if err != nil {
		return gap(err)
	}
	if len(shadows) == 0 {
		return block
	}
	verified, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runRow.ID, CategoryMergeCandidateVerified)
	if err != nil {
		return gap(err)
	}
	passResult := map[string]string{}
	for _, e := range verified {
		var p mergeCandidateVerifiedPayload
		// A train row (ADR-150 D3) names a candidate commit, never a
		// transferred-to run head: excluded (#5648).
		if json.Unmarshal(e.Payload, &p) == nil && p.HeadSHA != "" && !mergeCandidateTrainRow(p) {
			passResult[p.HeadSHA] = p.Result
		}
	}
	listed := map[string]bool{}
	for _, e := range shadows {
		var p mergeCandidateTransferPayload
		if json.Unmarshal(e.Payload, &p) != nil {
			continue
		}
		would := p.WouldTransfer != nil && *p.WouldTransfer
		entry := gateViewTransferShadow{
			ToHead: p.ToHead, FromHead: p.FromHead, WouldTransfer: would,
			ReasonCode:      neutralizeTransferReasonCode(p.ReasonCode),
			ReasonDetail:    issuecomment.NeutralizeUntrustedInline(p.ReasonDetail, mergeCandidateTransferDetailMax),
			ReasonUntrusted: true,
			DurationMS:      p.DurationMS,
			Sequence:        e.Sequence,
			PassResult:      passResult[p.ToHead],
		}
		entry.FalseTransfer = would && entry.PassResult == mergeCandidateResultFailed
		if entry.FalseTransfer && !listed[p.ToHead] {
			listed[p.ToHead] = true
			block.FalseTransfers = append(block.FalseTransfers, p.ToHead)
		}
		block.Shadow = append(block.Shadow, entry)
	}
	return block
}

// neutralizeTransferReasonCode renders a stored reason_code inert and bounded.
func neutralizeTransferReasonCode(code string) string {
	return issuecomment.NeutralizeUntrustedInline(code, gateViewTransferReasonCodeMax)
}

// gateViewCurrentHeadSources are the chain rows that record a new run head,
// with the payload field naming it. A performed branch_rebased names
// new_head_sha (merge_commit_sha as a fallback); an already-up-to-date one
// moves no head and is skipped.
var gateViewCurrentHeadSources = []struct{ category, field string }{
	{"pull_request_opened", "head_sha"},
	{"child_pushed", "head_sha"},
	{"fixup_pushed", "head_sha"},
	{"acceptance_scenarios_pushed", "head_sha"},
	{CategoryConflictResolutionPushed, "head_sha"},
	{CategoryOperatorCommitVouched, "vouched_sha"},
	{CategoryBranchRebased, "new_head_sha"},
}

// gateViewCurrentHead returns the run's newest recorded head: the head named
// by the highest-sequence row across gateViewCurrentHeadSources, or "" when
// the chain records none. A read error is returned (the caller records a gap).
// A push Fishhawk did not record (an out-of-band operator push the operator
// never vouched) is not seen; the merge gate itself reads the forge head. It
// delegates to recordedRunHead, the ONE head derivation the waive-proposal
// fold also binds to (ADR-143 A1, #5229).
func (s *Server) gateViewCurrentHead(ctx context.Context, runID uuid.UUID) (string, error) {
	return recordedRunHead(ctx, s.cfg.AuditRepo, runID)
}

// gateViewMergeCandidateQueueFor builds the gate view's merge_candidate_queue
// block: the run-read projection, or nil plus a history_gaps entry when the
// store read fails, so an unreadable queue is named rather than read as "not
// queued".
func (s *Server) gateViewMergeCandidateQueueFor(ctx context.Context, runID uuid.UUID, resp *gateViewResponse) *runMergeCandidateQueuePayload {
	block, err := s.mergeCandidateQueuePayloadForCaller(ctx, runID, headOfLineWireRefusalVisible(IdentityFrom(ctx)))
	if err != nil {
		s.cfg.Logger.Warn("gate view: read merge-candidate queue entry failed; omitting merge_candidate_queue",
			"run_id", runID.String(), "error", err.Error())
		resp.HistoryIncomplete = true
		resp.HistoryGaps = append(resp.HistoryGaps, gateViewGapMergeCandidateQueue)
		return nil
	}
	return block
}

// gateViewMergeQueueEjectionFor builds the gate view's merge_queue_ejection
// block: the run-read projection, or nil plus a history_gaps entry when the
// store read fails, so an unreadable ejection is named rather than read as
// "not ejected".
func (s *Server) gateViewMergeQueueEjectionFor(ctx context.Context, runID uuid.UUID, resp *gateViewResponse) *mergeQueueEjectionView {
	block, err := s.mergeQueueEjectionFor(ctx, runID)
	if err != nil {
		s.cfg.Logger.Warn("gate view: read merge-queue ejection failed; omitting merge_queue_ejection",
			"run_id", runID.String(), "error", err.Error())
		resp.HistoryIncomplete = true
		resp.HistoryGaps = append(resp.HistoryGaps, gateViewGapMergeQueueEjection)
		return nil
	}
	return block
}

// gateViewMergeReadinessFor builds the merge_readiness block (#4086) from
// slice-1's two merge-endpoint helpers. The acceptance half is the
// endpoint's FAIL-CLOSED read: here a read failure (of the stages or of the
// acceptance history) cannot fail the request, so it records the
// merge_readiness history gap, sets history_incomplete and names the check in
// Undetermined — never a silent "no blocker". The approval half is FAIL-OPEN
// exactly as at the endpoint: an undetermined result names its reason.
func (s *Server) gateViewMergeReadinessFor(ctx context.Context, runRow *run.Run, resp *gateViewResponse) *gateViewMergeReadiness {
	if runRow.PullRequestURL == nil || *runRow.PullRequestURL == "" {
		return nil
	}
	if runRow.State == run.StateFailed || runRow.State == run.StateCancelled {
		return nil
	}
	block := &gateViewMergeReadiness{
		Blockers:     []gateViewMergeBlocker{},
		Undetermined: []string{},
	}
	recordGap := func() {
		resp.HistoryIncomplete = true
		for _, g := range resp.HistoryGaps {
			if g == gateViewGapMergeReadiness {
				return
			}
		}
		resp.HistoryGaps = append(resp.HistoryGaps, gateViewGapMergeReadiness)
	}
	accUndetermined := func(why string) {
		recordGap()
		block.Undetermined = append(block.Undetermined, "acceptance staleness: "+why)
	}
	stages, err := s.cfg.RunRepo.ListStagesForRun(ctx, runRow.ID)
	if err != nil {
		accUndetermined("the run's stages could not be read: " + err.Error())
	} else if stale, serr := s.acceptanceStaleRefusal(ctx, runRow, stages); serr != nil {
		accUndetermined("the acceptance history could not be read: " + serr.Error())
	} else if stale != nil {
		block.Blockers = append(block.Blockers, gateViewMergeBlockerOf(stale))
	}

	// Review-coverage hold (#4219): the merge endpoint's fail-closed read. A
	// read failure cannot fail this request, so it records the history gap
	// and names the check in Undetermined instead of a silent "no blocker".
	if coverage, cerr := s.reviewCoverageRefusal(ctx, runRow); cerr != nil {
		recordGap()
		block.Undetermined = append(block.Undetermined, "review coverage: the review history could not be read: "+cerr.Error())
	} else if coverage != nil {
		block.Blockers = append(block.Blockers, gateViewMergeBlockerOf(coverage))
	}

	// First-officer hold (ADR-089 D4, E85.6 / #4148): the merge endpoint's
	// firstOfficerHoldRefusal. A read failure records the history gap and
	// names the check in Undetermined, never a silent "no blocker".
	if fo, ferr := s.firstOfficerHoldRefusal(ctx, runRow.ID, ""); ferr != nil {
		recordGap()
		block.Undetermined = append(block.Undetermined, "first-officer findings: the open concerns could not be read: "+ferr.Error())
	} else if fo != nil {
		block.Blockers = append(block.Blockers, gateViewMergeBlockerOf(fo))
	}

	// Blocking-concern hold (#5045): the merge endpoint's in-lock leg (d),
	// READ-ONLY here. This is a GET, so it never runs the child-slice
	// reconcile: it reads the run's own ledger (already-copied concerns
	// only), and an uncopied succeeded-child HIGH appears only when the
	// POST reconciles it. A read failure records the history gap and names
	// the check in Undetermined, never a silent "no blocker".
	if s.cfg.ConcernRepo != nil {
		if ids, berr := s.ledgerBlockingConcernIDs(ctx, runRow.ID); berr != nil {
			recordGap()
			block.Undetermined = append(block.Undetermined, "blocking concerns: the open concerns could not be read: "+berr.Error())
		} else if len(ids) > 0 {
			block.Blockers = append(block.Blockers, gateViewMergeBlockerOf(blockingConcernHoldRefusal(ids)))
		}
	}

	// ADVISORY (ADR-112 / #4619): the merge endpoint no longer runs this
	// check; its approval refusal is the forge-approval fold.
	approval := s.approvalDismissedCheck(ctx, runRow)
	switch {
	case approval.Refusal != nil:
		dismissal := gateViewMergeBlockerOf(approval.Refusal)
		dismissal.Message = fixupReadApprovalAdvice + dismissal.Message
		block.Blockers = append(block.Blockers, dismissal)
	case !approval.Determined:
		block.Undetermined = append(block.Undetermined, "approval dismissal: "+approval.Undetermined)
	}
	// Attach the observation after the verdicts, even on an undetermined read.
	block.fixupReadView = resp.fixupReadView
	return block
}

func gateViewMergeBlockerOf(r *mergeReadinessRefusal) gateViewMergeBlocker {
	return gateViewMergeBlocker{Code: r.Code, Message: r.Message, Details: r.Details}
}

// gateViewCrewMessage is one gate-view crew entry: contract-closed metadata
// plus the quarantined rendering. There is deliberately no payload field.
type gateViewCrewMessage struct {
	SentSequence  int64  `json:"sent_sequence"`
	MessageType   string `json:"message_type"`
	SenderRole    string `json:"sender_role"`
	RecipientRole string `json:"recipient_role"`
	// Severity is a finding's schema-enumerated severity (low|medium|high),
	// empty when the sender set none.
	Severity string    `json:"severity,omitempty"`
	State    string    `json:"state"`
	SentAt   time.Time `json:"sent_at"`
	// Rendered is prompt.RenderCrewMessages over this one message — the same
	// rule renderCrewRow follows for GET /v0/crew-messages/{sequence}.
	Rendered string `json:"rendered"`
}

// gateViewGapCrewMessages is the history_gaps entry the crew block records.
const gateViewGapCrewMessages = "crew_messages"

// gateViewConsult is one crew consult this run sent, joined to its answer.
// The question and answer are agent-authored prose and are EXCERPTED
// (gateViewConsultTextCap); the full text stays on the chain and in the
// crew-message read.
type gateViewConsult struct {
	SentSequence  int64  `json:"sent_sequence"`
	StageID       string `json:"stage_id,omitempty"`
	StageKind     string `json:"stage_kind,omitempty"`
	SenderRole    string `json:"sender_role"`
	RecipientRole string `json:"recipient_role"`
	// State is the derived crew_messages row state (open | accepted |
	// rejected | expired).
	State string `json:"state"`
	// Answered is true when a threaded reply exists for the consult.
	Answered bool `json:"answered"`
	// Question is the consult's `payload.question`, excerpted.
	Question string `json:"question,omitempty"`
	// AnswerSummary is the answer document's `payload.summary`, excerpted.
	AnswerSummary string `json:"answer_summary,omitempty"`
	// CitedEntryRefs are the answer's evidence references, rendered
	// "<kind>:<ref>" — for the historian, the audit sequences of the prior
	// decisions it cited.
	CitedEntryRefs []string `json:"cited_entry_refs,omitempty"`
	AskedAt        string   `json:"asked_at,omitempty"`
}

// gateViewConsultTextCap bounds ONE excerpted consult prose field.
const gateViewConsultTextCap = 400

// gateViewGapCrewConsults is the history_gaps entry the consults block records
// when any of its reads fails.
const gateViewGapCrewConsults = "crew_consults"

// gateViewCaptain is the gate-view captain block (E76.3 / #3766).
type gateViewCaptain struct {
	// Subject is the seated captain's subject; empty when Vacant.
	Subject          string `json:"subject,omitempty"`
	IdentityVerified bool   `json:"identity_verified"`
	// Vacant is true when the repository has no captain (stated, never
	// implied by an absent block).
	Vacant bool `json:"vacant"`
	// NonCaptainApprovers lists, in chain order and de-duplicated, each human
	// subject that recorded an approve on this run and is not the captain.
	// Agent-kind subjects are excluded. Always empty when Vacant.
	NonCaptainApprovers []string `json:"non_captain_approvers"`
	// Note is "approved by X; captain is Y", composed only when a captain is
	// seated AND NonCaptainApprovers is non-empty.
	Note string `json:"note,omitempty"`
}

// The history_gaps entries the captain block can record.
const (
	gateViewGapCaptainRecord     = "captain_record"
	gateViewGapApprovalSubmitted = "approval_submitted"
)

// gateViewReviewHeadMismatch is the gate-view / run-status distillation of the
// newest review_head_mismatch audit entry (#3655). It mirrors the audit
// payload's field set: the two trees are the machine-decidable evidence, the
// two head SHAs are human-correlatable coordinates (reviewed_head_sha is the
// throwaway WIP commit, so it never equals pushed_head_sha on its own), and
// ReviewRoundSequence names the implement_review_started round judged stale.
type gateViewReviewHeadMismatch struct {
	StageID             string `json:"stage_id"`
	ReviewedTreeSHA     string `json:"reviewed_tree_sha"`
	PushedTreeSHA       string `json:"pushed_tree_sha"`
	ReviewRoundSequence int64  `json:"review_round_sequence"`
	ReviewedHeadSHA     string `json:"reviewed_head_sha,omitempty"`
	PushedHeadSHA       string `json:"pushed_head_sha,omitempty"`
}

// gateViewReviewDiffTruncated is the gate-view distillation of the newest
// implement_review_diff_truncated audit entry (#2875). It mirrors the audit
// payload's field set; OmittedFiles is the COMPLETE list (the operator surface
// the issue asks to make complete) while OmittedFilesResidual reports how many
// the reviewer's capped PROMPT list dropped. BestEffort marks a forge truncation
// whose file inventory is itself capped, so the list may itself be incomplete.
type gateViewReviewDiffTruncated struct {
	Reason               string   `json:"reason"`
	ChangedFileCount     int      `json:"changed_file_count"`
	OmittedFileCount     int      `json:"omitted_file_count"`
	OmittedFiles         []string `json:"omitted_files,omitempty"`
	OmittedFilesResidual int      `json:"omitted_files_residual,omitempty"`
	DeltaReReview        bool     `json:"delta_re_review,omitempty"`
	BestEffort           bool     `json:"best_effort,omitempty"`
}

// gateViewConcern is one OPEN concern with its full decision context.
type gateViewConcern struct {
	ID        uuid.UUID `json:"id"`
	StageKind string    `json:"stage_kind"`
	// Round is the round-of-origin for an implement concern: 1 + the count of
	// same-stage stage_fixup_triggered entries below the origin review
	// sequence (the latestRoundConcerns convention). Omitted for plan
	// concerns, which have no fix-up rounds.
	Round                int    `json:"round,omitempty"`
	OriginReviewSequence int64  `json:"origin_review_sequence"`
	ReviewerModel        string `json:"reviewer_model,omitempty"`
	Severity             string `json:"severity"`
	Category             string `json:"category"`
	openConcernState
	StateReason string `json:"state_reason,omitempty"`
	// Note is the FULL reviewer prose — deliberately NOT elided (the whole
	// point of this surface). The MCP tool passes it through with none of the
	// compaction levers applied.
	Note string `json:"note"`
	// NewEvidence is the reviewer's supporting evidence for the concern
	// (E60.8 / #2353), rendered in full alongside the note — without it a
	// well-evidenced rejection reads as an unsupported assertion. omitempty:
	// the (common) no-evidence concern leaves the payload byte-identical, and
	// every row minted before migration 0069 carries ''.
	NewEvidence string `json:"new_evidence,omitempty"`
	// SettledRef is the stable id of the settled concern this one re-raises
	// (#1913), so the operator can follow the re-raise lineage. Omitted when
	// the concern re-raises nothing.
	SettledRef string `json:"settled_ref,omitempty"`
	// ReviewerRole / QuoteUnverified / SeverityClampedFrom are the persona
	// concern ingest markers (E55.10 / #3755), read from the row: which
	// reviewer raised the concern (a persona name, "standard", or omitted for
	// an unattributed legacy row), whether its quoted document passage failed
	// verification against the injected text (demoting it to low), and the
	// reviewer's original severity when ingest lowered it. All omitempty, so a
	// legacy row's payload is byte-identical.
	ReviewerRole        string               `json:"reviewer_role,omitempty"`
	QuoteUnverified     bool                 `json:"quote_unverified,omitempty"`
	SeverityClampedFrom string               `json:"severity_clamped_from,omitempty"`
	HasSuggestedPatch   bool                 `json:"has_suggested_patch"`
	Fixups              []gateViewFixup      `json:"fixups,omitempty"`
	Resolutions         []gateViewResolution `json:"resolutions,omitempty"`
	// Disputed reports that a reviewer recorded a `confirmed` resolution on
	// this concern and the concern is STILL OPEN (E48.103 / #2551) — the
	// split resolve/reject the merge gate must not settle silently.
	//
	// It is derived from the DURABLE evidence: this row's own open state plus
	// the authoritative implement_reviewed / plan_reviewed payload that carries
	// the confirmation. That derivation is deliberately independent of the
	// best-effort concern_resolution_vetoed audit entry, so a failed veto
	// append degrades the dispute's DETAIL (an empty Disputes) and never its
	// visibility. A concern confirmed and then reopened by a later round also
	// reads as disputed, which is the same operator-visible fact: a
	// confirmation is on record that did not settle it.
	Disputed bool `json:"disputed"`
	// Disputes carries the recorded veto detail — why the confirmation was
	// refused, and by/against which reviewer. Enrichment over Disputed: it can
	// be empty on a disputed concern when the (best-effort) veto append failed.
	// Since #3319 it ALSO carries refused `reopened` resolutions
	// (reopen_without_named_concern), which do NOT set Disputed — a refused
	// reopen is not a confirmation that failed to settle the concern.
	Disputes []gateViewDispute `json:"disputes,omitempty"`
	// WaiveProposal is the PENDING agent waive proposal on an open
	// server_check concern (ADR-143 A1, #5229): present only when the
	// proposal is live and bound to the current RECORDED run head, so a stale
	// proposal shows nowhere. Its reason, evidence and tradeoff cost are
	// agent-authored (agent_authored: true) and a client renders them as
	// text. Omitted, with a waive_proposals history_gaps entry, when the read
	// fails, so no Confirm is offered on an unreadable state.
	WaiveProposal *waiveProposalView `json:"waive_proposal,omitempty"`
	concernJudgementView
}

// concernJudgementView is a concern's outcome and human judgement as every
// read surface reports them (E94.2 / #4693, ADR-117 D1), embedded (so its keys
// flatten) in gateViewConcern, gateViewSettledConcern and runConcernListItem.
// Outcome is concern.Concern.EffectiveOutcome (duplicate_of:<id> for a
// duplicate), omitted when none is recorded. Judgement is ALWAYS present: the
// row's normalized judgement, or for a duplicate its chain root's
// (concern.ResolveJudgements, resolved over ONE run's rows), with
// JudgementInheritedFrom naming that root; a never-judged row reads
// unlabelled. The remaining keys are the stored judgement record, omitted at
// their zero value. None of it is ever rendered into a review prompt.
type concernJudgementView struct {
	Outcome                string     `json:"outcome,omitempty"`
	Judgement              string     `json:"judgement"`
	JudgementInheritedFrom *uuid.UUID `json:"judgement_inherited_from,omitempty"`
	DuplicateOf            *uuid.UUID `json:"duplicate_of,omitempty"`
	JudgementActorKind     string     `json:"judgement_actor_kind,omitempty"`
	JudgementDelegated     bool       `json:"judgement_delegated,omitempty"`
	JudgementBulk          bool       `json:"judgement_bulk,omitempty"`
	JudgementBackfill      bool       `json:"judgement_backfill,omitempty"`
	TradeoffCost           string     `json:"tradeoff_cost,omitempty"`
}

// newConcernJudgementView renders c's outcome and judgement. resolved is
// concern.ResolveJudgements over c's own run's rows; a row absent from it
// (never expected) falls back to its own normalized judgement.
func newConcernJudgementView(c *concern.Concern, resolved map[uuid.UUID]concern.EffectiveJudgement) concernJudgementView {
	eff, ok := resolved[c.ID]
	if !ok {
		eff = concern.EffectiveJudgement{Judgement: concern.NormalizeJudgement(string(c.Judgement))}
	}
	var dup *uuid.UUID
	if c.DuplicateOf != nil {
		d := *c.DuplicateOf
		dup = &d
	}
	return concernJudgementView{
		Outcome:                c.EffectiveOutcome(),
		Judgement:              string(eff.Judgement),
		JudgementInheritedFrom: eff.InheritedFrom,
		DuplicateOf:            dup,
		JudgementActorKind:     c.JudgementActorKind,
		JudgementDelegated:     c.JudgementDelegated,
		JudgementBulk:          c.JudgementBulk,
		JudgementBackfill:      c.JudgementBackfill,
		TradeoffCost:           c.TradeoffCost,
	}
}

// gateViewDispute is one refused resolution, reconstructed from a
// concern_resolution_vetoed audit entry (E48.103 / #2551). Originally always a
// refused `confirmed`; since #3319 a refused `reopened` is carried here too —
// read Resolution to tell them apart. Only a refused confirm sets Disputed.
type gateViewDispute struct {
	Sequence int64 `json:"sequence"`
	// Round is derived as for gateViewResolution.Round (the veto is recorded on
	// the implement stage, so the fix-up-round convention applies).
	Round int `json:"round,omitempty"`
	// VetoReason is one of raiser_rejected_same_round | operator_evidence_routed
	// | fixup_pass_no_changes | evidence_lookup_failed |
	// reopen_without_named_concern (#3319, the one reason that refuses a
	// `reopened` rather than a `confirmed`) | server_check_requires_human
	// (E80.3 / #3760: a server-synthesized concern no reviewer verdict may
	// retire).
	VetoReason string `json:"veto_reason"`
	// Resolution is the refused resolution: "confirmed" for the four
	// round-level veto reasons, "reopened" for reopen_without_named_concern,
	// "auto_close" for a refused clean-round auto-close (#3619), and — with
	// server_check_requires_human only — "confirmed", "superseded" or
	// "auto_close". Empty on a legacy pre-#3319 entry, which was always a
	// confirm.
	Resolution              string `json:"resolution,omitempty"`
	ConfirmingReviewerModel string `json:"confirming_reviewer_model,omitempty"`
	RaisingReviewerModel    string `json:"raising_reviewer_model,omitempty"`
	Note                    string `json:"note,omitempty"`
}

// gateViewFixup is one fix-up routing claim reconstructed from the
// stage_fixup_triggered audit entry that named this concern, joined to the
// outcome from the earliest following fixup_pushed / fixup_no_changes /
// stage_fixup_recovered entry.
type gateViewFixup struct {
	Sequence int64  `json:"sequence"`
	Reason   string `json:"reason,omitempty"`
	// Outcome is "pushed" (a fix-up commit landed), "no_changes" (the pass
	// produced nothing), "recovered" (#3395: the pass FAILED and the stage was
	// restored to its pre-fix-up gate — delivered-nothing when the audit entry
	// carries delivered_nothing:true; a pushed-then-recovered pass still reads
	// pushed because the earliest following outcome wins), "superseded" (E86.54
	// / #4391: the operator's verify-only re-run superseded this queued,
	// never-dispatched fix-up in place — a stage_fixup_superseded marker naming
	// this trigger, CONFIRMED by a following conversion trigger, with no
	// outcome sequenced before the marker; an inert marker is never read as
	// superseded), or "pending" (the trigger has no following outcome entry
	// yet).
	Outcome   string `json:"outcome"`
	ApplyPath string `json:"apply_path,omitempty"`
	HeadSHA   string `json:"head_sha,omitempty"`
}

// gateViewResolution is one re-review verdict on this concern, reconstructed
// from an implement_reviewed / plan_reviewed entry's concern_resolutions.
type gateViewResolution struct {
	Sequence int64 `json:"sequence"`
	// Round is derived for an implement re-review (as for gateViewConcern.Round);
	// omitted for a plan re-review.
	Round      int    `json:"round,omitempty"`
	Resolution string `json:"resolution"`
	Note       string `json:"note,omitempty"`
}

// gateViewSettledConcern is one row of the settled ledger (#1913): a concern
// in a CLOSED state (addressed / waived / superseded / deferred /
// addressed_by_condition) with its state_reason. Closed rather than terminal:
// E45.83 / #3618 gave superseded one outgoing edge
// (superseded -> addressed_pending), so a retry-discarded concern listed here
// can be routed back by an operator fix-up. The classification below is
// deliberately unchanged — it keys on concern.State.IsOpen(), which still
// reports false for superseded — because this ledger is exactly where an
// operator reads the discarded rows' ids, reviewers, severities and notes.
type gateViewSettledConcern struct {
	// A live reroute can outlast a failed best-effort ledger update.
	RoutingState  string     `json:"routing_state,omitempty"`
	RoutedBy      *fixupLink `json:"routed_by,omitempty"`
	ID            uuid.UUID  `json:"id"`
	StageKind     string     `json:"stage_kind"`
	State         string     `json:"state"`
	Severity      string     `json:"severity"`
	Category      string     `json:"category"`
	ReviewerModel string     `json:"reviewer_model,omitempty"`
	Note          string     `json:"note"`
	StateReason   string     `json:"state_reason,omitempty"`
	// NewEvidence / SettledRef mirror gateViewConcern's fields (E60.8 /
	// #2353): the settled ledger is the surface the operator re-reads when
	// deciding whether a re-raise is legitimate, so the evidence that backed
	// the original concern must survive into it. Both omitempty.
	NewEvidence string `json:"new_evidence,omitempty"`
	SettledRef  string `json:"settled_ref,omitempty"`
	// ReviewerRole / QuoteUnverified / SeverityClampedFrom mirror
	// gateViewConcern's persona ingest markers (E55.10 / #3755) so a settled
	// persona concern keeps its attribution and demotion record. All omitempty.
	ReviewerRole        string `json:"reviewer_role,omitempty"`
	QuoteUnverified     bool   `json:"quote_unverified,omitempty"`
	SeverityClampedFrom string `json:"severity_clamped_from,omitempty"`
	// ResolutionBasis distinguishes HOW an `addressed` concern was settled
	// (#4086). "operator_evidence" when a human operator resolved it with
	// fishhawk_resolve_concerns (POST /v0/runs/{run_id}/concerns/resolve): the
	// row's current state_reason carries the resolve verb's "operator
	// evidence: " prefix AND the chain holds a concern_resolved_with_evidence
	// entry for it. Omitted for every other settled row — a reviewer-confirmed
	// `addressed` (including one re-confirmed by a review AFTER an operator
	// resolution, whose state_reason the review overwrote), a waiver, a
	// deferral — and when the concern_resolved_with_evidence read failed (that
	// failure is a history_gaps entry).
	ResolutionBasis string `json:"resolution_basis,omitempty"`
	concernJudgementView
}

// gateViewResolutionBasisOperatorEvidence is the settled ledger's
// resolution_basis for a concern resolved by fishhawk_resolve_concerns.
const gateViewResolutionBasisOperatorEvidence = "operator_evidence"

// gateViewSuppressedRelitig mirrors concernRelitigationSuppressedPayload on
// the wire: a re-raise of a settled concern the reviewer would have relitigated,
// suppressed and recorded (#1913).
type gateViewSuppressedRelitig struct {
	SettledRef           string `json:"settled_ref"`
	SettledState         string `json:"settled_state"`
	Severity             string `json:"severity"`
	Category             string `json:"category"`
	Note                 string `json:"note"`
	ReviewerModel        string `json:"reviewer_model,omitempty"`
	OriginReviewSequence int64  `json:"origin_review_sequence"`
}

// gateViewFixupTriggerPayload is the subset of a stage_fixup_triggered audit
// payload the join reads: which concerns were routed and the operator/driver
// reason. See handleFixupStage's fields map (fixup.go).
type gateViewFixupTriggerPayload struct {
	ConcernIDs []string `json:"concern_ids"`
	Reason     string   `json:"reason"`
}

// gateViewFixupOutcomePayload is the subset of a fixup_pushed / fixup_no_changes
// audit payload the join reads. apply_path is present only on fixup_pushed.
type gateViewFixupOutcomePayload struct {
	HeadSHA   string `json:"head_sha"`
	ApplyPath string `json:"apply_path"`
}

// gateViewResolutionsPayload is the subset of an implement_reviewed /
// plan_reviewed audit payload the join reads: the reviewer's delta-verification
// verdicts on prior concerns (planreview.ConcernResolution shape).
type gateViewResolutionsPayload struct {
	ConcernResolutions []struct {
		ID         string `json:"id"`
		Resolution string `json:"resolution"`
		Note       string `json:"note"`
	} `json:"concern_resolutions"`
}

// gateViewHistoryCategories is the set of audit categories the history join
// reads, in a stable order. A read failure on any one degrades visibly
// (history_incomplete + a gap naming it) rather than failing the response.
var gateViewHistoryCategories = []string{
	CategoryStageFixupTriggered,
	"fixup_pushed",
	"fixup_no_changes",
	CategoryStageFixupRecovered,
	"implement_reviewed",
	"plan_reviewed",
	concernRelitigationSuppressedCategory,
	concernResolutionVetoedCategory,
	CategoryConcernResolvedWithEvidence,
	CategoryStageFixupSuperseded,
	CategoryStageMergeCandidateVerifyTriggered,
}

// scopeGateViewRead is the read scope a non-mcp caller must hold to read the
// gate view (#1960). It mirrors handleListRunAudit's audit-read posture: the
// gate view is reconstructed from the run's immutable audit history, and its
// FULL reviewer prose — which can carry sensitive repository context under
// Fishhawk's code-execution threat model — must not be anonymously readable.
// Operator tokens carry it via operatorDefaultScopes; cookie-session operators
// bypass scope enforcement (requireWriteScope's contract); an mcp:run token is
// authorized instead by the cross-run subject guard below.
const scopeGateViewRead = "read:audit"

// handleGetRunGateView implements GET /v0/runs/{run_id}/gate-view (#1960).
//
// Auth mirrors handleListRunAudit's read posture: a read scope for ordinary
// callers PLUS the fixup handler's mcp:run cross-run subject guard.
func (s *Server) handleGetRunGateView(w http.ResponseWriter, r *http.Request) {
	if s.cfg.ConcernRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "gate_view_unconfigured",
			"gate-view endpoint requires a configured concern repository", nil)
		return
	}
	runID, err := uuid.Parse(r.PathValue("run_id"))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"run_id must be a valid UUID",
			map[string]any{"field": "run_id", "got": r.PathValue("run_id")})
		return
	}

	// Optional stage_kind filter — plan|implement only. Validated before any
	// DB read so a malformed value fails cheap.
	stageKind := r.URL.Query().Get("stage_kind")
	if stageKind != "" && stageKind != concern.StageKindPlan && stageKind != concern.StageKindImplement {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"stage_kind must be 'plan' or 'implement' when set",
			map[string]any{"field": "stage_kind", "got": stageKind})
		return
	}

	// Read authorization. An mcp:run:<uuid> run-bound token is authorized by
	// the cross-run subject guard alone — it is inherently scoped to its own
	// run (and structurally cannot carry the read scope), mirroring
	// handleFixupStage's cross_run_fixup guard. Every OTHER caller (operator
	// token, cookie session, anonymous) must clear the read scope:
	// requireWriteScope 401s an anonymous caller, 403s a token missing the
	// scope, and bypasses cookie-session operators. Full reviewer prose must
	// not be anonymously readable (#1960 authz).
	id := IdentityFrom(r.Context())
	if strings.HasPrefix(id.Subject, "mcp:run:") {
		subjectRunID, parseErr := uuid.Parse(strings.TrimPrefix(id.Subject, "mcp:run:"))
		if parseErr != nil {
			s.writeError(w, r, http.StatusUnauthorized, "authentication_required",
				"mcp token subject is malformed", nil)
			return
		}
		if subjectRunID != runID {
			s.writeError(w, r, http.StatusForbidden, "cross_run_gate_view",
				"mcp token may only read the gate view of its own run",
				map[string]any{
					"token_run_id": subjectRunID.String(),
					"path_run_id":  runID.String(),
				})
			return
		}
	} else if !s.requireWriteScope(w, r, scopeGateViewRead) {
		return
	}

	// Authoritative existence check: an unknown run is a 404, distinct from a
	// known run with zero concerns (which ListByRun cannot distinguish).
	if s.cfg.RunRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "run_repo_unconfigured",
			"gate-view endpoint requires a configured run repository", nil)
		return
	}
	runRow, err := s.cfg.RunRepo.GetRun(r.Context(), runID)
	if err != nil {
		if errors.Is(err, run.ErrNotFound) {
			s.writeError(w, r, http.StatusNotFound, "run_not_found",
				"no run with that id", map[string]any{"run_id": runID.String()})
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"get run failed", map[string]any{"error": err.Error()})
		return
	}

	rows, err := s.cfg.ConcernRepo.ListByRun(r.Context(), runID)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"list concerns failed", map[string]any{"error": err.Error()})
		return
	}

	viewer := s.newRunLineageViewer(r.Context())
	resp := s.buildGateViewForRead(r.Context(), runID, stageKind, rows, runRow)
	// The lookups go in the order in which a decision needs the texts: the
	// review points, the precedents, the crew messages and, last, the consults,
	// which the agent under review writes.
	viewer.projectGateView(&resp)
	resp.Captain = s.gateViewCaptainFor(r.Context(), runRow, &resp)
	// After the concern read, so the concern-gate arm has its signals.
	resp.Precedent = s.gatePrecedentFor(r.Context(), runRow, rows, true, viewer)
	resp.Divergence = s.openDivergenceFor(r.Context(), runRow)
	resp.CrewMessages = s.gateViewCrewMessagesFor(r.Context(), runID, &resp, viewer)
	viewer.projectConsults(resp.Consults, runID)
	// Merge readiness (#4086) HERE and not in buildGateView: the approval half
	// costs forge reads, and the attention scan calls buildGateView per run.
	resp.MergeReadiness = s.gateViewMergeReadinessFor(r.Context(), runRow, &resp)
	resp.MergeCandidateQueue = s.gateViewMergeCandidateQueueFor(r.Context(), runID, &resp)
	resp.MergeQueueEjection = s.gateViewMergeQueueEjectionFor(r.Context(), runID, &resp)
	resp.MergeCandidateVerdict = s.gateViewMergeCandidateVerdictFor(r.Context(), runRow, &resp)
	// HERE and not in buildGateView (E85.4 / #4147): up to three forge GETs
	// per cache entry, which the attention scan must not pay per run.
	resp.MergeCandidateStaleness = s.gateViewMergeCandidateStalenessFor(r.Context(), runRow, &resp)
	// HERE and not in buildGateView (approval condition C2, #4363): the
	// attention scan must not pay the extra read.
	resp.SpecialistJobs = s.gateViewSpecialistJobsFor(r.Context(), runRow, &resp)
	// HERE and not in buildGateView: up to six category reads, which the
	// attention scan must not pay per run.
	resp.FanInConflict = s.fanInConflictForRun(r.Context(), runID, &resp)
	// HERE and not in buildGateView (E83.60 / #4118): a cross-run ListRuns
	// scan the attention scan must not pay per run. Omitted for a run-bound
	// caller and on a compute error.
	resp.ScopeOverlap = s.gateViewScopeOverlapFor(r.Context(), runRow)
	// HERE and not in buildGateView (ADR-140 D6): per-child audit reads plus a
	// trace bundle read per zero-verdict round, which the attention scan must
	// not pay per run.
	resp.SliceReviewsLost = s.sliceReviewsLostForRun(r.Context(), runRow, &resp)
	s.writeJSON(w, r, http.StatusOK, resp)
}

// gateViewGapSliceReviews is the history_gaps entry the slice_reviews_lost block
// records when a coverage or recovery read fails, or the round moved between
// them.
const gateViewGapSliceReviews = "slice_reviews"

// reviewCoverageNextReconcile is the next_step of a stale prior-process round:
// fishhawk_reconcile_reviews (POST /v0/runs/{run_id}/reviews/reconcile) closes
// it, after which the re-run verb can take it.
const reviewCoverageNextReconcile = "fishhawk_reconcile_reviews"

// sliceReviewReasonStale is the slice_reviews_lost reason of a round still
// unsettled past planReviewBackstop.
const sliceReviewReasonStale = "review_round_stale"

// The slice_reviews_lost rerun_eligibility values.
const (
	sliceRerunEligible   = "eligible"
	sliceRerunIneligible = "ineligible"
	sliceRerunUnknown    = "unknown"
)

// gateViewSliceReviewLost is one slice_reviews_lost entry. RerunRefusal names
// the slug POST /v0/runs/{child}/reviews/rerun answers for the round (or
// no_review_round, or the in-flight reason it carries); NextStep is omitted
// whenever no verb is proven to act on the round at read time.
type gateViewSliceReviewLost struct {
	ChildRunID       string `json:"child_run_id"`
	SliceIndex       *int   `json:"slice_index,omitempty"`
	RoundSequence    int64  `json:"round_sequence"`
	Reason           string `json:"reason"`
	Authority        string `json:"authority,omitempty"`
	RerunEligibility string `json:"rerun_eligibility,omitempty"`
	RerunRefusal     string `json:"rerun_refusal,omitempty"`
	NextStep         string `json:"next_step,omitempty"`
}

// sliceCoverageGap is one succeeded child no verdict covers: the reduction
// reviewCoverageRefusal's uncovered_slices loop makes.
type sliceCoverageGap struct {
	child    *run.Run
	coverage implementRoundCoverage
	reason   string
}

// sliceCoverageGaps reads each SUCCEEDED child's latest implement round and
// returns those carrying no verdict, in slice order, with the same reason
// constants the coverage refusal uses. Coverage itself stays with
// reviewCoverageRefusal; TestSliceCoverageGaps_Reasons compares the two on every
// fixture so this reader cannot drift from it. Any read error is returned.
func (s *Server) sliceCoverageGaps(ctx context.Context, children []*run.Run) ([]sliceCoverageGap, error) {
	ordered := append([]*run.Run(nil), children...)
	sort.SliceStable(ordered, func(i, j int) bool {
		return sliceOrderKey(ordered[i]) < sliceOrderKey(ordered[j])
	})
	var gaps []sliceCoverageGap
	for _, ch := range ordered {
		if ch.State != run.StateSucceeded {
			continue
		}
		cov, err := s.latestImplementRoundCoverage(ctx, ch)
		if err != nil {
			return nil, err
		}
		if cov.Verdicts > 0 {
			continue
		}
		reason := reviewCoverageReasonNoVerdict
		switch {
		case !cov.Started:
			reason = reviewCoverageReasonNoRound
		case cov.inFlight():
			reason = reviewCoverageReasonInFlight
		}
		gaps = append(gaps, sliceCoverageGap{child: ch, coverage: cov, reason: reason})
	}
	return gaps, nil
}

// sliceReviewsLostForRun builds the slice_reviews_lost block (ADR-140 D6, #5047),
// under reviewCoverageRefusal's applicability guards. A coverage read failure
// omits the block and records the gap: a partial read is never shown as "no
// slice review was lost". A round in flight inside its budget is not lost and is
// omitted.
func (s *Server) sliceReviewsLostForRun(ctx context.Context, runRow *run.Run, resp *gateViewResponse) []gateViewSliceReviewLost {
	if s.cfg.AuditRepo == nil || s.cfg.RunRepo == nil || runRow == nil || runRow.DecomposedFrom != nil {
		return nil
	}
	if s.defaultPlanReviewer() == nil {
		return nil
	}
	cfg := s.resolveStageReviewers(ctx, runRow, spec.StageTypeImplement)
	if cfg == nil || cfg.AgentCount() == 0 {
		return nil
	}
	gap := func(err error) {
		s.cfg.Logger.Warn("gate view: slice review read failed", "run_id", runRow.ID.String(), "error", err.Error())
		resp.HistoryIncomplete = true
		if !slices.Contains(resp.HistoryGaps, gateViewGapSliceReviews) {
			resp.HistoryGaps = append(resp.HistoryGaps, gateViewGapSliceReviews)
		}
	}
	children, err := s.listAllDecomposedChildren(ctx, runRow.ID)
	if err != nil {
		gap(fmt.Errorf("list decomposed children: %w", err))
		return nil
	}
	gaps, err := s.sliceCoverageGaps(ctx, children)
	if err != nil {
		gap(err)
		return nil
	}
	var lost []gateViewSliceReviewLost
	for _, g := range gaps {
		entry, ok, rerr := s.sliceRoundRecovery(ctx, g)
		if rerr != nil {
			gap(rerr)
		}
		if ok {
			lost = append(lost, entry)
		}
	}
	return lost
}

// sliceRoundRecovery reduces one coverage gap to its entry from the ACTUAL latest
// round, including its start time, which must be the round the coverage read
// reduced. ok is false for a round still in flight inside its budget. A returned
// error, including a round that moved between the two reads, means the entry
// reports rerun_eligibility unknown with no next_step and the caller records the
// gap; the raw cause never reaches the body.
//
// For a settled zero-verdict round it walks the re-run verb's own ladder, then
// proves the inputs that verb would load. next_step therefore means that at read
// time the ladder passed and the inputs loaded and parsed; a later loss or a
// failed compare can still draw 502 review_rerun_not_started with no round
// started. An interrupted gating round is refused gating_authority here, so the
// advisory-only verb is never offered for it.
func (s *Server) sliceRoundRecovery(ctx context.Context, g sliceCoverageGap) (gateViewSliceReviewLost, bool, error) {
	ch := g.child
	entry := gateViewSliceReviewLost{ChildRunID: ch.ID.String(), SliceIndex: ch.SliceIndex, RoundSequence: g.coverage.Sequence, Reason: g.reason}
	unknown := func(err error) (gateViewSliceReviewLost, bool, error) {
		entry.RerunEligibility = sliceRerunUnknown
		return entry, true, err
	}
	refused := func(slug string) (gateViewSliceReviewLost, bool, error) {
		entry.RerunEligibility = sliceRerunIneligible
		entry.RerunRefusal = slug
		return entry, true, nil
	}
	if g.reason == reviewCoverageReasonNoRound {
		return refused(rerunCodeNoReviewRound)
	}
	stage := orphanedReviewStages[1]
	latest, payload, ok, err := s.latestReviewStarted(ctx, ch.ID, stage)
	if err != nil {
		return unknown(err)
	}
	if !ok {
		return unknown(fmt.Errorf("run %s: the implement round disappeared between reads", ch.ID))
	}
	// The advice is bound to the round the coverage read reduced. A newer round
	// (a concurrent re-run) carries completion evidence g.reason never saw, so no
	// action is proven for it: unknown, never the old round's reason on the new one.
	if latest.Sequence != g.coverage.Sequence {
		return unknown(fmt.Errorf("run %s: the implement round moved between reads (covered %d, latest %d)", ch.ID, g.coverage.Sequence, latest.Sequence))
	}
	entry.Authority = string(payload.Authority)
	handingOff := reviewRedispatchPending(ch.ID, stage.label, latest.Sequence)

	if g.reason == reviewCoverageReasonInFlight {
		if time.Since(latest.Timestamp) < s.planReviewBackstop(g.coverage.Configured) {
			return entry, false, nil
		}
		entry.Reason = sliceReviewReasonStale
		// The reconcile verb's own gates: it closes only a round with a
		// configured count and a stage anchor, predating this process's boot
		// marker and not mid-handoff to a boot re-dispatch.
		if payload.ConfiguredAgents > 0 && latest.StageID != nil && latest.Timestamp.Before(s.processStart) && !handingOff {
			entry.NextStep = reviewCoverageNextReconcile
		}
		return refused(rerunInFlightUnsettled)
	}

	if sliceRerunPending(ch.ID) {
		return refused(rerunInFlightRerunPending)
	}
	if handingOff {
		return refused(rerunInFlightRedispatching)
	}
	slug, err := s.rerunIneligibleSlug(ctx, ch.ID, latest, payload)
	if err != nil {
		return unknown(err)
	}
	if slug != "" {
		return refused(slug)
	}
	proofSlug, proofErr := s.rerunInputsProofSlug(ctx, ch.ID, *latest.StageID, payload)
	if proofErr != nil {
		return unknown(proofErr)
	}
	if proofSlug != "" {
		return refused(proofSlug)
	}
	entry.RerunEligibility = sliceRerunEligible
	entry.NextStep = reviewCoverageNextRerun
	return entry, true, nil
}

// sliceRerunPending reports a re-run of runID between its refusal checks and its
// dispatch's return, the verb's first in-flight refusal.
func sliceRerunPending(runID uuid.UUID) bool {
	pendingRerunMu.Lock()
	defer pendingRerunMu.Unlock()
	_, ok := pendingReruns[runID]
	return ok
}

// rerunInputsProofSlug makes the calls redispatchImplementRound makes for a trace
// round, because a configured trace store alone does not establish that the
// recorded bundle exists and can be decoded (ADR-140 D6): a miss or a parse
// failure is trace_bundle_unavailable, and a read failure is returned. A compare
// round (fixup_push, consolidated) needs no proof here: implementRoundRebuildSlug
// has already established that its base and head are recorded and that a forge
// compare is wired, and this read makes no forge call.
func (s *Server) rerunInputsProofSlug(ctx context.Context, runID, stageID uuid.UUID, payload planreview.ReviewStartedPayload) (string, error) {
	if payload.RoundOrigin != reviewRoundOriginTrace {
		return "", nil
	}
	body, ok, err := s.loadRedactedBundleForHead(ctx, runID, stageID, payload.HeadSHA)
	if err != nil {
		return "", err
	}
	if !ok {
		return redispatchSlugTraceBundleUnavail, nil
	}
	if _, parsed := implementReviewInputsFromBundle(body); !parsed {
		return redispatchSlugTraceBundleUnavail, nil
	}
	return "", nil
}

// gateViewSpecialistJobsFor builds the display-only specialist_jobs block
// (E85.15 / #4363) from the run row's account:
//
//   - store not wired -> nil, no gap, no read;
//   - the run's account id is not a UUID -> nil plus a specialist_jobs gap,
//     never a read of the untenanted partition;
//   - the read fails -> nil plus a specialist_jobs gap, never a failed request.
func (s *Server) gateViewSpecialistJobsFor(ctx context.Context, ru *run.Run, resp *gateViewResponse) []gateViewSpecialistJob {
	if ru == nil || s.cfg.SpecialistJobs == nil {
		return nil
	}
	gap := func(msg string, err error) []gateViewSpecialistJob {
		s.cfg.Logger.Warn(msg, "run_id", ru.ID.String(), "error", err.Error())
		resp.HistoryIncomplete = true
		resp.HistoryGaps = append(resp.HistoryGaps, gateViewGapSpecialistJobs)
		return nil
	}
	var acct *uuid.UUID
	if ru.AccountID != "" {
		u, err := uuid.Parse(ru.AccountID)
		if err != nil {
			return gap("gate-view: run account id is not a UUID; omitting specialist_jobs", err)
		}
		acct = &u
	}
	jobs, err := s.cfg.SpecialistJobs.ListCompletedForRun(ctx, acct, ru.ID)
	if err != nil {
		return gap("gate-view: list completed specialist jobs failed; omitting specialist_jobs", err)
	}
	var out []gateViewSpecialistJob
	for _, j := range jobs {
		item := gateViewSpecialistJob{
			JobID: j.ID.String(), Kind: string(j.Kind), Verdict: string(j.Verdict),
			Provenance: j.Provenance, BlockingEligible: specialistjob.BlockingEligible(j.Provenance),
		}
		if j.CompletedSequence != nil {
			item.CompletedSequence = *j.CompletedSequence
		}
		out = append(out, item)
	}
	return out
}

// gateViewCrewMessagesFor builds the crew block (E77.7 / #3741) with the
// captain block's posture:
//
//   - a run-bound mcp:run: caller -> nil, no gap, no read: the block is
//     captain-facing, and a run-bound token (an implement-stage one included)
//     reaches this surface by the cross-run guard alone;
//   - mailbox or audit repository not wired -> nil, no gap (the pre-E77.7
//     response, byte-for-byte);
//   - the row list or any one message's chain document fails to read -> nil
//     plus a crew_messages gap: the block is never built from a partial read.
func (s *Server) gateViewCrewMessagesFor(ctx context.Context, runID uuid.UUID, resp *gateViewResponse, viewer *runLineageViewer) []gateViewCrewMessage {
	if strings.HasPrefix(IdentityFrom(ctx).Subject, "mcp:run:") {
		return nil
	}
	if s.cfg.CrewMailbox == nil || s.cfg.AuditRepo == nil {
		return nil
	}
	gap := func(err error) []gateViewCrewMessage {
		s.cfg.Logger.Warn("gate-view: crew message read failed; omitting crew block",
			"run_id", runID.String(), "error", err.Error())
		resp.HistoryIncomplete = true
		resp.HistoryGaps = append(resp.HistoryGaps, gateViewGapCrewMessages)
		return nil
	}
	rows, err := s.cfg.CrewMailbox.Store().ListByAnchor(ctx, crewmessage.AnchorFilter{RunID: &runID})
	if err != nil {
		return gap(err)
	}
	// Every document is read before the first lookup, so that a block which is
	// given up costs none.
	type message struct {
		row crewmessage.Row
		doc *crewmessage.Message
	}
	var open []message
	for _, row := range rows {
		if !crewDeliveryTypes[row.MessageType] || row.State != crewmessage.StateOpen ||
			row.ThreadRootSequence != row.SentSequence {
			continue
		}
		msg, err := s.crewSentDocument(ctx, row)
		if err != nil {
			return gap(err)
		}
		open = append(open, message{row, msg})
	}
	var out []gateViewCrewMessage
	for _, m := range open {
		row, msg := m.row, m.doc
		// Before the rendering, which shortens the text and leaves out the
		// references past its limit.
		text := crewMessageForPrompt(msg)
		text.MessageText = viewer.projectRunIDs(text.MessageText, runID)
		for i := range min(len(text.EvidenceRefs), prompt.MaxCrewMessageEvidenceRefs) {
			text.EvidenceRefs[i] = viewer.projectRunIDs(text.EvidenceRefs[i], runID)
		}
		out = append(out, gateViewCrewMessage{
			SentSequence:  row.SentSequence,
			MessageType:   string(row.MessageType),
			SenderRole:    string(row.SenderRole),
			RecipientRole: string(row.RecipientRole),
			Severity:      msg.Payload.Severity,
			State:         string(row.State),
			SentAt:        row.SentAt,
			Rendered:      prompt.RenderCrewMessages([]prompt.CrewMessage{text}),
		})
	}
	return out
}

// gateViewCaptainFor builds the captain block (E76.3 / #3766, ADR-083 rule
// 4) for ru, resolved in the RUN's account partition. The resolution
// trichotomy maps as:
//
//   - CaptainStore not wired -> nil, no gap (the pre-E76.3 response,
//     byte-for-byte).
//   - unavailable (the read failed, or the run's account id is not a UUID)
//     -> nil plus a captain_record gap: an unreadable record is never
//     reported as a vacancy.
//   - vacant -> {vacant: true}, no approval read, no note.
//   - captain -> the run's approval_submitted rows are read; a read failure
//     omits the block with an approval_submitted gap. The note is composed
//     only when a human approver differs from the captain.
//
// It never fails the gate view and never touches eligibility or counting.
func (s *Server) gateViewCaptainFor(ctx context.Context, ru *run.Run, resp *gateViewResponse) *gateViewCaptain {
	if ru == nil || s.cfg.CaptainStore == nil {
		return nil
	}
	gap := func(name string) *gateViewCaptain {
		resp.HistoryIncomplete = true
		resp.HistoryGaps = append(resp.HistoryGaps, name)
		return nil
	}
	var acct *uuid.UUID
	if ru.AccountID != "" {
		u, err := uuid.Parse(ru.AccountID)
		if err != nil {
			s.cfg.Logger.Warn("gate-view: run account id is not a UUID; omitting captain block",
				"run_id", ru.ID.String(), "error", err.Error())
			return gap(gateViewGapCaptainRecord)
		}
		acct = &u
	}
	subject, verified, basis := s.currentCaptain(ctx, acct, ru.Repo)
	switch basis {
	case captainBasisVacant:
		return &gateViewCaptain{Vacant: true, NonCaptainApprovers: []string{}}
	case captainBasisCaptain:
	default:
		return gap(gateViewGapCaptainRecord)
	}
	if s.cfg.AuditRepo == nil {
		return gap(gateViewGapApprovalSubmitted)
	}
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, ru.ID, "approval_submitted")
	if err != nil {
		s.cfg.Logger.Warn("gate-view: list approval_submitted failed; omitting captain block",
			"run_id", ru.ID.String(), "error", err.Error())
		return gap(gateViewGapApprovalSubmitted)
	}
	block := &gateViewCaptain{Subject: subject, IdentityVerified: verified, NonCaptainApprovers: []string{}}
	seen := map[string]bool{}
	for _, e := range entries {
		var p struct {
			Decision string `json:"decision"`
			Approver string `json:"approver"`
		}
		if uerr := json.Unmarshal(e.Payload, &p); uerr != nil {
			s.cfg.Logger.Warn("gate-view: decode approval_submitted payload failed; omitting captain block",
				"run_id", ru.ID.String(), "error", uerr.Error())
			return gap(gateViewGapApprovalSubmitted)
		}
		if p.Decision != string(approval.DecisionApprove) || p.Approver == "" || seen[p.Approver] {
			continue
		}
		seen[p.Approver] = true
		if p.Approver == subject || actorKindForSubject(p.Approver) == audit.ActorAgent {
			continue
		}
		block.NonCaptainApprovers = append(block.NonCaptainApprovers, p.Approver)
	}
	if len(block.NonCaptainApprovers) > 0 {
		block.Note = "approved by " + strings.Join(block.NonCaptainApprovers, ", ") + "; captain is " + subject
	}
	return block
}

// The same snapshot accompanies both reads and the optional readiness block.
// A filter on the displayed concerns must never narrow this run-wide warning.
type fixupReadView struct {
	FixupWarning string       `json:"fixup_warning,omitempty"`
	FixupRoutes  []fixupRoute `json:"fixup_routes,omitempty"`
}

func (a fixupAdvisory) readView(rows []*concern.Concern) fixupReadView {
	view := fixupReadView{FixupWarning: a.warning(), FixupRoutes: a.Routes}
	if slices.ContainsFunc(rows, func(c *concern.Concern) bool {
		return c.State == concern.StateSuperseded && a.match(c) != nil
	}) {
		view.FixupWarning += " Routing mismatch. A routed concern is still superseded in the ledger."
	}
	return view
}

// fixupLink identifies one actor-bearing route without repeating its payload.
type fixupLink struct {
	StageID         uuid.UUID `json:"stage_id"`
	TriggerSequence int64     `json:"trigger_sequence"`
}

type openConcernState struct {
	State       string     `json:"state"`
	StoredState string     `json:"stored_state,omitempty"`
	RoutedBy    *fixupLink `json:"routed_by,omitempty"`
}

// Call only for rows already selected by IsOpen. Never change the ledger
// inputs to judgements, gate decisions, or the open/settled partition.
func (a fixupAdvisory) openState(c *concern.Concern) openConcernState {
	out := openConcernState{State: string(c.State)}
	if ref := a.match(c); ref != nil {
		out.RoutedBy = &fixupLink{ref.StageID, ref.TriggerSequence}
		if c.State != concern.StateAddressedPending {
			out.StoredState, out.State = out.State, string(concern.StateAddressedPending)
		}
	}
	return out
}

// buildGateView assembles the gate-view response from the run's concern rows
// plus the audit-reconstructed history. It never fails: an unreadable audit
// history degrades visibly (HistoryIncomplete + HistoryGaps) with the concerns
// intact.
func (s *Server) buildGateView(ctx context.Context, runID uuid.UUID, stageKind string, rows []*concern.Concern) gateViewResponse {
	return s.buildGateViewForRead(ctx, runID, stageKind, rows, nil)
}

// The attention scan supplies no run row and pays no advisory reads. The
// run ids in the texts are still unfiltered and the consults' texts uncut, which
// the caller does.
func (s *Server) buildGateViewForRead(ctx context.Context, runID uuid.UUID, stageKind string, rows []*concern.Concern, rn *run.Run) gateViewResponse {
	resp := gateViewResponse{
		RunID:     runID,
		StageKind: stageKind,
		Open:      []gateViewConcern{},
		Settled:   []gateViewSettledConcern{},
		Consults:  []gateViewConsult{},
	}

	// Fetch the audit history, category by category, so a single-category read
	// failure names that gap while the rest of the joins still build.
	history := s.loadGateViewHistory(ctx, runID, &resp)
	var advisory fixupAdvisory
	if rn != nil {
		advisory = s.resolveFixupAdvisory(ctx, rn, history.byCategory, resp.HistoryGaps)
		resp.fixupReadView = advisory.readView(rows)
	}
	// Judgements resolve ONCE over the run's FULL ledger, before the
	// stage_kind filter, so a duplicate whose root is a concern of the other
	// stage kind still inherits (E94.2 / #4693).
	judgements := concern.ResolveJudgements(rows)
	// Pending waive proposals (ADR-143 A1, #5229): one fold over the run's
	// chain, read only when an open server_check row exists.
	proposals := s.gateViewWaiveProposals(ctx, runID, rows, &resp)

	for _, c := range rows {
		if stageKind != "" && c.StageKind != stageKind {
			continue
		}
		if c.State.IsOpen() {
			open := gateViewOpenConcern(c, history, advisory)
			open.concernJudgementView = newConcernJudgementView(c, judgements)
			if p := proposals[c.ID]; p != nil {
				v := p.view()
				open.WaiveProposal = &v
			}
			resp.Open = append(resp.Open, open)
			continue
		}
		settled := gateViewSettledConcern{
			ID:            c.ID,
			StageKind:     c.StageKind,
			State:         string(c.State),
			Severity:      c.Severity,
			Category:      c.Category,
			ReviewerModel: derefStr(c.ReviewerModel),
			Note:          c.Note,
			StateReason:   c.StateReason,
			NewEvidence:   c.NewEvidence,
			SettledRef:    c.SettledRef,
			// Persona ingest markers (E55.10 / #3755).
			ReviewerRole:         c.ReviewerRole,
			QuoteUnverified:      c.QuoteUnverified,
			SeverityClampedFrom:  c.SeverityClampedFrom,
			ResolutionBasis:      gateViewResolutionBasis(c, history),
			concernJudgementView: newConcernJudgementView(c, judgements),
		}
		if c.State == concern.StateSuperseded {
			if ref := advisory.match(c); ref != nil {
				settled.RoutingState = string(concern.StateAddressedPending)
				settled.RoutedBy = &fixupLink{ref.StageID, ref.TriggerSequence}
			}
		}
		resp.Settled = append(resp.Settled, settled)
	}

	resp.SuppressedRelitigations = nonNilSlice(history.suppressed)
	if rn != nil && !isRunBoundSubject(IdentityFrom(ctx).Subject) {
		resp.ReviewHistory = s.gateReviewHistoryFor(ctx, runID, history.byCategory)
	}
	// Live-validation walk surface (#2045): same best-effort single-read as the
	// run-status surface, so the gate view answers "is a live-validation walk
	// still pending at this gate" in the one call. Omitted (nil) when the run
	// carried no marked criterion or the read fails.
	resp.LiveValidation = s.liveValidationForRun(ctx, runID)
	// Diff-truncation surface (#2875): the same best-effort single-read as
	// LiveValidation, so the gate view answers "did a review run on a partial
	// diff" in the one call. Omitted (nil) when the run carried no truncation
	// entry or the read fails.
	resp.ReviewDiffTruncated = s.reviewDiffTruncatedForRun(ctx, runID)
	// Diff-secrets suppression surface (ADR-084 A2, #5230): what the reviewed
	// allowlist suppressed, so a human sees every suppression at the gate.
	resp.DiffSecretsSuppressed = s.diffSecretsSuppressedForRun(ctx, runID, &resp)
	// Stale-review surface (#3655): the same best-effort single-read, so the
	// gate view answers "did the open review judge the tree the PR carries" in
	// the one call. Omitted (nil) when no un-superseded mismatch was recorded.
	resp.ReviewHeadMismatch = s.reviewHeadMismatchForRun(ctx, runID)
	// Gate-isolation surface (#2135): which isolation path the run's gates ran
	// under, without reading runner logs. Degrades to nil plus a history_gaps
	// entry on a read or decode failure.
	resp.GateIsolation = s.gateIsolationForRun(ctx, runID, &resp)
	// Demand-source surface (ADR-161 D6 / #5996): where each migrated demand
	// field came from per stage. Degrades to nil plus a history_gaps entry on
	// a read or decode failure.
	resp.DemandSources = s.demandSourcesForRun(ctx, runID, &resp)
	// Crew-consult surface (E77.8 / #3742): what this run ASKED and what came
	// back, so the captain reads the consult beside the gate it shaped. Reads
	// only existing chain and derived rows; degrades to an empty array plus a
	// history_gaps entry.
	resp.Consults = s.gateViewConsultsForRun(ctx, runID, stageKind, &resp)
	return resp
}

// gateViewConsultsForRun builds the consults block (E77.8 / #3742).
//
// SELECTION mirrors crewConsultBudgetUsed and resolveAnsweredCrewConsults
// exactly — a crew_message_sent chain entry stamped with a stage id, with
// thread_root_sequence nil, type `consult` and response_required true — so the
// three surfaces can never disagree about what a consult is. Unlike the prompt
// fold, an OPEN or EXPIRED consult is included: the captain's question is "what
// did this run ask", and an expiry is part of that answer.
//
// DEGRADATION IS VISIBLE AND WHOLESALE. Any read failure records the
// gateViewGapCrewConsults gap, sets history_incomplete and returns an EMPTY
// array — never a partially-built block, whose silence would read as "asked
// nothing". An UNCONFIGURED AUDIT REPOSITORY is not a failure: there is no
// chain to read consults from, so the surface simply does not exist and the
// pre-E77.8 response is returned byte-for-byte. An unconfigured MAILBOX is
// different, and only reachable once the chain already records consults: the
// questions exist and their state cannot be read, which IS a gap.
func (s *Server) gateViewConsultsForRun(ctx context.Context, runID uuid.UUID, stageKind string, resp *gateViewResponse) []gateViewConsult {
	empty := []gateViewConsult{}
	if s.cfg.AuditRepo == nil {
		return empty
	}
	gap := func(what string, err error) []gateViewConsult {
		s.cfg.Logger.Warn("gate-view: "+what+"; omitting consults block",
			"run_id", runID.String(), "error", err.Error())
		resp.HistoryIncomplete = true
		resp.HistoryGaps = append(resp.HistoryGaps, gateViewGapCrewConsults)
		return empty
	}
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, crewmessage.CategorySent)
	if err != nil {
		return gap("list crew_message_sent failed", err)
	}
	type root struct {
		seq     int64
		stageID *uuid.UUID
		askedAt time.Time
	}
	var roots []root
	for _, e := range entries {
		if e.StageID == nil {
			continue
		}
		var p struct {
			Message struct {
				Type             crewmessage.MessageType `json:"type"`
				ResponseRequired bool                    `json:"response_required"`
			} `json:"message"`
			ThreadRootSequence *int64 `json:"thread_root_sequence"`
		}
		if uerr := json.Unmarshal(e.Payload, &p); uerr != nil {
			continue
		}
		if p.ThreadRootSequence == nil && p.Message.Type == crewmessage.TypeConsult && p.Message.ResponseRequired {
			roots = append(roots, root{seq: e.Sequence, stageID: e.StageID, askedAt: e.Timestamp})
		}
	}
	if len(roots) == 0 {
		return empty
	}
	if s.cfg.CrewMailbox == nil {
		return gap("crew mailbox is unconfigured while the chain records consults",
			errors.New("crew_message_unconfigured"))
	}
	rows, err := s.cfg.CrewMailbox.Store().ListByAnchor(ctx, crewmessage.AnchorFilter{RunID: &runID})
	if err != nil {
		return gap("list crew messages failed", err)
	}
	bySeq := make(map[int64]crewmessage.Row, len(rows))
	for _, r := range rows {
		bySeq[r.SentSequence] = r
	}
	// Stage kinds come from the run's own stage rows, so the stage_kind filter
	// keys on the CONSULT's stage rather than on the gate being read.
	kinds := map[uuid.UUID]string{}
	if s.cfg.RunRepo != nil {
		stages, serr := s.cfg.RunRepo.ListStagesForRun(ctx, runID)
		if serr != nil {
			return gap("list stages failed", serr)
		}
		for _, st := range stages {
			kinds[st.ID] = string(st.Type)
		}
	}
	out := make([]gateViewConsult, 0, len(roots))
	for _, rt := range roots {
		row, ok := bySeq[rt.seq]
		if !ok {
			return gap("crew consult has no derived row",
				fmt.Errorf("sent_sequence %d", rt.seq))
		}
		kind := ""
		if rt.stageID != nil {
			kind = kinds[*rt.stageID]
		}
		if stageKind != "" && kind != stageKind {
			continue
		}
		question, qerr := s.crewSentDocument(ctx, row)
		if qerr != nil {
			return gap("resolve crew consult document failed", qerr)
		}
		c := gateViewConsult{
			SentSequence:   rt.seq,
			StageKind:      kind,
			SenderRole:     string(question.SenderRole),
			RecipientRole:  string(question.RecipientRole),
			State:          string(row.State),
			Question:       question.Payload.Question,
			CitedEntryRefs: []string{},
			AskedAt:        rt.askedAt.UTC().Format(time.RFC3339),
		}
		if rt.stageID != nil {
			c.StageID = rt.stageID.String()
		}
		for i := range rows {
			if rows[i].ThreadRootSequence == row.ThreadRootSequence && rows[i].SentSequence > row.SentSequence {
				answer, aerr := s.crewSentDocument(ctx, rows[i])
				if aerr != nil {
					return gap("resolve crew consult answer failed", aerr)
				}
				c.Answered = true
				c.AnswerSummary = answer.Payload.Summary
				for _, ev := range answer.Evidence {
					c.CitedEntryRefs = append(c.CitedEntryRefs, string(ev.Kind)+":"+ev.Ref)
				}
				break
			}
		}
		out = append(out, c)
	}
	return out
}

// gateViewExcerpt caps one agent-authored prose field for the consults block.
func gateViewExcerpt(s string) string {
	out, _ := prompt.CapText(s, gateViewConsultTextCap)
	return out
}

// reviewHeadMismatchForRun distills the newest review_head_mismatch audit entry
// for the run into the gate-view / run-status surface (#3655), mirroring
// reviewDiffTruncatedForRun's best-effort posture exactly: nil AuditRepo -> nil,
// list error -> WARN + nil, no entry -> nil, undecodable payload -> WARN + nil.
// It never fails the read.
//
// One addition over that model: a mismatch is SUPERSEDED — and omitted — when a
// same-stage implement_review_started round was recorded AFTER it (a fix-up
// forced a fresh round on the pushed tree), so a resolved mismatch does not
// keep advising a re-review forever. That supersession read degrades toward
// SHOWING the mismatch: a list error on implement_review_started WARN-logs and
// keeps the block, because the surface is advisory and a false "stale" hint
// costs one re-review while a false "fresh" one ships an unreviewed tree.
func (s *Server) reviewHeadMismatchForRun(ctx context.Context, runID uuid.UUID) *gateViewReviewHeadMismatch {
	if s.cfg.AuditRepo == nil {
		return nil
	}
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryReviewHeadMismatch)
	if err != nil {
		s.cfg.Logger.Warn("gate-view: list review_head_mismatch failed; omitting review_head_mismatch block",
			"run_id", runID.String(), "error", err.Error())
		return nil
	}
	if len(entries) == 0 {
		return nil
	}
	// Newest wins: ListForRunByCategory is sequence-ascending.
	newest := entries[len(entries)-1]
	var p reviewHeadMismatchPayload
	if uerr := json.Unmarshal(newest.Payload, &p); uerr != nil {
		s.cfg.Logger.Warn("gate-view: decode review_head_mismatch payload failed; omitting review_head_mismatch block",
			"run_id", runID.String(), "error", uerr.Error())
		return nil
	}
	started, serr := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, "implement_review_started")
	if serr != nil {
		s.cfg.Logger.Warn("gate-view: list implement_review_started failed; keeping review_head_mismatch block unsuperseded",
			"run_id", runID.String(), "error", serr.Error())
	}
	for _, e := range started {
		if e.Sequence > newest.Sequence && strictSameStage(e.StageID, newest.StageID) {
			return nil
		}
	}
	return &gateViewReviewHeadMismatch{
		StageID:             p.StageID,
		ReviewedTreeSHA:     p.ReviewedTreeSHA,
		PushedTreeSHA:       p.PushedTreeSHA,
		ReviewRoundSequence: p.ReviewRoundSequence,
		ReviewedHeadSHA:     p.ReviewedHeadSHA,
		PushedHeadSHA:       p.PushedHeadSHA,
	}
}

// strictSameStage reports whether two audit-entry stage ids name the same
// stage. Unlike sameStage, a nil id on either side (a legacy / run-scoped row)
// never matches, so it can never supersede a mismatch it cannot be attributed
// to.
func strictSameStage(a, b *uuid.UUID) bool {
	return a != nil && b != nil && *a == *b
}

// reviewDiffTruncatedForRun distills the newest implement_review_diff_truncated
// audit entry for the run into the gate-view surface (#2875), mirroring
// liveValidationForRun's best-effort posture exactly: nil AuditRepo -> nil, list
// error -> WARN + nil, no entry -> nil, undecodable payload -> WARN + nil. It
// never fails the gate view.
func (s *Server) reviewDiffTruncatedForRun(ctx context.Context, runID uuid.UUID) *gateViewReviewDiffTruncated {
	if s.cfg.AuditRepo == nil {
		return nil
	}
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, reviewDiffTruncatedCategory)
	if err != nil {
		s.cfg.Logger.Warn("gate-view: list implement_review_diff_truncated failed; omitting review_diff_truncated block",
			"run_id", runID.String(), "error", err.Error())
		return nil
	}
	if len(entries) == 0 {
		return nil
	}
	// Newest wins: ListForRunByCategory is sequence-ascending.
	newest := entries[len(entries)-1]
	var p reviewDiffTruncatedPayload
	if uerr := json.Unmarshal(newest.Payload, &p); uerr != nil {
		s.cfg.Logger.Warn("gate-view: decode implement_review_diff_truncated payload failed; omitting review_diff_truncated block",
			"run_id", runID.String(), "error", uerr.Error())
		return nil
	}
	return &gateViewReviewDiffTruncated{
		Reason:               p.Reason,
		ChangedFileCount:     p.ChangedFileCount,
		OmittedFileCount:     p.OmittedFileCount,
		OmittedFiles:         p.OmittedFiles,
		OmittedFilesResidual: p.OmittedFilesResidual,
		DeltaReReview:        p.DeltaReReview,
		BestEffort:           p.BestEffort,
	}
}

// gateViewGapWaiveProposals is the history_gaps entry recorded when the
// pending waive-proposal read fails (ADR-143 A1, #5229).
const gateViewGapWaiveProposals = "waive_proposals"

// gateViewWaiveProposals returns the pending waive proposal per open
// server_check row, or nil plus a waive_proposals history_gaps entry when the
// read fails: the blocks are omitted rather than built from a partial fold.
func (s *Server) gateViewWaiveProposals(ctx context.Context, runID uuid.UUID, rows []*concern.Concern, resp *gateViewResponse) map[uuid.UUID]*waiveProposal {
	proposals, err := s.pendingWaiveProposals(ctx, runID, rows)
	if err != nil {
		s.cfg.Logger.WarnContext(ctx, "gate view: waive proposal read failed; omitting waive_proposal blocks",
			"run_id", runID, "err", err)
		resp.HistoryIncomplete = true
		resp.HistoryGaps = append(resp.HistoryGaps, gateViewGapWaiveProposals)
		return nil
	}
	return proposals
}

// gateViewGapDiffSecretsSuppressed is the history_gaps entry the
// diff_secrets_suppressed block records when its read or a decode fails.
const gateViewGapDiffSecretsSuppressed = "diff_secrets_suppressed"

// gateViewDiffSecretsMarkerCap bounds marker_locations; the remainder is
// flagged by marker_locations_truncated and still counted in the totals.
const gateViewDiffSecretsMarkerCap = 50

// gateViewDiffSecretsSuppressed is the gate-view diff_secrets_suppressed block
// (ADR-084 A2, #5230). Counts are folded lines per suppression kind; by_rule
// attributes them by SafeRuleID and SafeFingerprint (re-validated on READ, so
// a corrupted row renders "(invalid id)"); marker_locations lists every
// marker-suppressed hit (each raised a low, human-only concern), capped at
// gateViewDiffSecretsMarkerCap. allowlist_status / allowlist_ref /
// rejected_count come from the newest entry carrying an allowlist status;
// newest_sequence is the newest diff_secrets_detected entry folded.
type gateViewDiffSecretsSuppressed struct {
	SuppressedHitCount       int                                 `json:"suppressed_hit_count"`
	EntrySuppressedHitCount  int                                 `json:"entry_suppressed_hit_count"`
	MarkerSuppressedHitCount int                                 `json:"marker_suppressed_hit_count"`
	ByRule                   []gateViewDiffSecretsRule           `json:"by_rule"`
	MarkerLocations          []gateViewDiffSecretsMarkerLocation `json:"marker_locations"`
	MarkerLocationsTruncated bool                                `json:"marker_locations_truncated,omitempty"`
	AllowlistStatus          string                              `json:"allowlist_status,omitempty"`
	AllowlistRef             string                              `json:"allowlist_ref,omitempty"`
	RejectedCount            int                                 `json:"rejected_count"`
	NewestSequence           int64                               `json:"newest_sequence"`
}

// gateViewDiffSecretsRule is one rule's suppression attribution.
type gateViewDiffSecretsRule struct {
	By              string `json:"by"`
	RuleID          string `json:"rule_id"`
	RuleFingerprint string `json:"rule_fingerprint"`
	HitCount        int    `json:"hit_count"`
}

// gateViewDiffSecretsMarkerLocation is one marker-suppressed hit. CheckKey is
// the low concern's check key, omitted when the persisted value fails the
// read-side redaction check.
type gateViewDiffSecretsMarkerLocation struct {
	Path     string `json:"path"`
	Lines    []int  `json:"lines"`
	Pattern  string `json:"pattern"`
	RuleID   string `json:"rule_id"`
	CheckKey string `json:"check_key,omitempty"`
}

// diffSecretsSuppressedForRun builds the diff_secrets_suppressed block from
// every diff_secrets_detected entry, in the reviewDiffTruncatedForRun posture:
// nil AuditRepo -> nil; a list error -> nil plus a history_gaps entry; an
// undecodable entry is skipped and records the same gap while the others
// still render. Records fold by (path, pattern, by, rule id, fingerprint,
// check key), lines from the NEWEST entry — the PR status comment's fold.
// Present iff something was suppressed or a rule was rejected.
func (s *Server) diffSecretsSuppressedForRun(ctx context.Context, runID uuid.UUID, resp *gateViewResponse) *gateViewDiffSecretsSuppressed {
	if s.cfg.AuditRepo == nil {
		return nil
	}
	gap := func() {
		resp.HistoryIncomplete = true
		if !slices.Contains(resp.HistoryGaps, gateViewGapDiffSecretsSuppressed) {
			resp.HistoryGaps = append(resp.HistoryGaps, gateViewGapDiffSecretsSuppressed)
		}
	}
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, diffSecretsDetectedCategory)
	if err != nil {
		s.cfg.Logger.Warn("gate-view: list diff_secrets_detected failed; omitting diff_secrets_suppressed block",
			"run_id", runID.String(), "error", err.Error())
		gap()
		return nil
	}
	type foldKey struct{ path, pattern, by, id, fp, check string }
	folded := map[foldKey]diffsecrets.SuppressionRecord{}
	var order []foldKey
	var status *diffsecrets.AllowlistStatusRecord
	var newest int64
	for _, e := range entries { // sequence-ascending
		if e == nil {
			continue
		}
		var sum diffsecrets.SuppressionSummary
		if len(e.Payload) == 0 || json.Unmarshal(e.Payload, &sum) != nil {
			s.cfg.Logger.Warn("gate-view: decode diff_secrets_detected payload failed; skipping the entry",
				"run_id", runID.String(), "sequence", e.Sequence)
			gap()
			continue
		}
		newest = e.Sequence
		if sum.Allowlist != nil {
			status = sum.Allowlist
		}
		for _, x := range sum.Suppressed {
			k := foldKey{x.Path, x.Pattern, x.By, x.RuleID, x.RuleFingerprint, x.CheckKey}
			if _, ok := folded[k]; !ok {
				order = append(order, k)
			}
			folded[k] = x // newest entry wins
		}
	}
	rejected := 0
	if status != nil {
		rejected = status.RejectedCount
	}
	if len(folded) == 0 && rejected == 0 {
		return nil
	}
	out := &gateViewDiffSecretsSuppressed{
		ByRule:          []gateViewDiffSecretsRule{},
		MarkerLocations: []gateViewDiffSecretsMarkerLocation{},
		RejectedCount:   rejected,
		NewestSequence:  newest,
	}
	if status != nil {
		out.AllowlistStatus = status.Status
		if isHexSHA(status.Ref, diffSecretsAllowlistAdmissionCommit) {
			out.AllowlistRef = status.Ref
		}
	}
	ruleIdx := map[[3]string]int{}
	for _, k := range order {
		x := folded[k]
		n := len(x.Lines)
		id, fp := diffsecrets.SafeRuleID(x.RuleID), diffsecrets.SafeFingerprint(x.RuleFingerprint)
		by := diffsecrets.ByEntry
		if x.By == diffsecrets.ByMarker {
			by = diffsecrets.ByMarker
			out.MarkerSuppressedHitCount += n
			if len(out.MarkerLocations) == gateViewDiffSecretsMarkerCap {
				out.MarkerLocationsTruncated = true
			} else {
				loc := gateViewDiffSecretsMarkerLocation{
					Path: gateViewSafeText(x.Path), Lines: x.Lines, Pattern: gateViewSafeText(x.Pattern), RuleID: id,
				}
				if strings.HasPrefix(x.CheckKey, diffsecrets.MarkerCheckName+"|") && gateViewSafeText(x.CheckKey) == x.CheckKey {
					loc.CheckKey = x.CheckKey
				}
				out.MarkerLocations = append(out.MarkerLocations, loc)
			}
		} else {
			out.EntrySuppressedHitCount += n
		}
		rk := [3]string{by, id, fp}
		i, ok := ruleIdx[rk]
		if !ok {
			i = len(out.ByRule)
			ruleIdx[rk] = i
			out.ByRule = append(out.ByRule, gateViewDiffSecretsRule{By: by, RuleID: id, RuleFingerprint: fp})
		}
		out.ByRule[i].HitCount += n
	}
	out.SuppressedHitCount = out.EntrySuppressedHitCount + out.MarkerSuppressedHitCount
	sort.SliceStable(out.ByRule, func(i, j int) bool {
		a, b := out.ByRule[i], out.ByRule[j]
		if a.By != b.By {
			return a.By < b.By
		}
		if a.RuleID != b.RuleID {
			return a.RuleID < b.RuleID
		}
		return a.RuleFingerprint < b.RuleFingerprint
	})
	return out
}

// gateViewSafeText passes a persisted, scan-derived string (a path, a pattern
// name, a check key) back through redaction.RedactDefault on READ: defence in
// depth against a corrupted row, so the block never echoes credential bytes.
func gateViewSafeText(v string) string {
	out, hits := redaction.RedactDefault([]byte(v))
	if len(hits) == 0 {
		return v
	}
	return string(out)
}

// gateViewHistory holds the sorted, decoded audit joins the concern loop reads.
type gateViewHistory struct {
	byCategory  map[string][]*audit.Entry // includes successful empty reads
	triggers    []gateViewTrigger
	outcomes    []gateViewOutcome
	resolutions []gateViewReviewResolution
	suppressed  []gateViewSuppressedRelitig
	vetoes      []gateViewVeto
	// evidenceResolved is the set of concern ids carrying a
	// concern_resolved_with_evidence entry (#4086).
	evidenceResolved map[string]struct{}
	// supersessions is confirmedFixupSupersessions over the run's markers and
	// conversion triggers (E86.54 / #4391): stage + fix-up trigger sequence ->
	// the confirmed marker's sequence.
	supersessions map[fixupSupersessionKey]int64
}

type gateViewVeto struct {
	sequence  int64
	concernID string
	payload   concernResolutionVetoedPayload
}

type gateViewTrigger struct {
	sequence   int64
	stageID    *uuid.UUID
	concernIDs []string
	reason     string
}

type gateViewOutcome struct {
	sequence  int64
	stageID   *uuid.UUID
	outcome   string // "pushed" | "no_changes" | "recovered"
	applyPath string
	headSHA   string
}

type gateViewReviewResolution struct {
	sequence   int64
	implement  bool // true for implement_reviewed (round derivable), false for plan_reviewed
	concernID  string
	resolution string
	note       string
}

// loadGateViewHistory reads and decodes the audit categories the joins need.
// AuditRepo nil, or a per-category read error, sets HistoryIncomplete and
// appends the gap — the concerns are still returned. A malformed payload in a
// single entry is skipped warn-only while its siblings still decode.
func (s *Server) loadGateViewHistory(ctx context.Context, runID uuid.UUID, resp *gateViewResponse) gateViewHistory {
	var h gateViewHistory
	if s.cfg.AuditRepo == nil {
		resp.HistoryIncomplete = true
		resp.HistoryGaps = append(resp.HistoryGaps, gateViewHistoryCategories...)
		return h
	}

	byCategory := make(map[string][]*audit.Entry, len(gateViewHistoryCategories))
	h.byCategory = byCategory
	for _, cat := range gateViewHistoryCategories {
		entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, cat)
		if err != nil {
			resp.HistoryIncomplete = true
			resp.HistoryGaps = append(resp.HistoryGaps, cat)
			s.cfg.Logger.Warn("gate-view: list audit by category failed; history gap recorded",
				"run_id", runID.String(), "category", cat, "error", err.Error())
			continue
		}
		// Defensive sort: the join derives rounds and earliest-following
		// outcomes by Sequence and must not depend on the repo's return order.
		sort.SliceStable(entries, func(i, j int) bool { return entries[i].Sequence < entries[j].Sequence })
		byCategory[cat] = entries
	}

	for _, e := range byCategory[CategoryStageFixupTriggered] {
		var p gateViewFixupTriggerPayload
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			s.warnGateViewPayload(runID, CategoryStageFixupTriggered, e.Sequence, err)
			continue
		}
		h.triggers = append(h.triggers, gateViewTrigger{
			sequence:   e.Sequence,
			stageID:    e.StageID,
			concernIDs: p.ConcernIDs,
			reason:     p.Reason,
		})
	}
	for _, cat := range []string{"fixup_pushed", "fixup_no_changes"} {
		outcome := "pushed"
		if cat == "fixup_no_changes" {
			outcome = "no_changes"
		}
		for _, e := range byCategory[cat] {
			var p gateViewFixupOutcomePayload
			if err := json.Unmarshal(e.Payload, &p); err != nil {
				s.warnGateViewPayload(runID, cat, e.Sequence, err)
				continue
			}
			h.outcomes = append(h.outcomes, gateViewOutcome{
				sequence:  e.Sequence,
				stageID:   e.StageID,
				outcome:   outcome,
				applyPath: p.ApplyPath,
				headSHA:   p.HeadSHA,
			})
		}
	}
	// #3395: a recovered (failed, restored) pass is a third outcome. Only the
	// entry's own sequence/stage are read — nothing is decoded from the
	// payload — so a malformed payload cannot drop a recovered pass back to
	// "pending" forever.
	for _, e := range byCategory[CategoryStageFixupRecovered] {
		h.outcomes = append(h.outcomes, gateViewOutcome{
			sequence: e.Sequence,
			stageID:  e.StageID,
			outcome:  "recovered",
		})
	}
	for _, cat := range []string{"implement_reviewed", "plan_reviewed"} {
		implement := cat == "implement_reviewed"
		for _, e := range byCategory[cat] {
			var p gateViewResolutionsPayload
			if err := json.Unmarshal(e.Payload, &p); err != nil {
				s.warnGateViewPayload(runID, cat, e.Sequence, err)
				continue
			}
			for _, res := range p.ConcernResolutions {
				h.resolutions = append(h.resolutions, gateViewReviewResolution{
					sequence:   e.Sequence,
					implement:  implement,
					concernID:  res.ID,
					resolution: res.Resolution,
					note:       res.Note,
				})
			}
		}
	}
	for _, e := range byCategory[concernRelitigationSuppressedCategory] {
		var p concernRelitigationSuppressedPayload
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			s.warnGateViewPayload(runID, concernRelitigationSuppressedCategory, e.Sequence, err)
			continue
		}
		h.suppressed = append(h.suppressed, gateViewSuppressedRelitig(p))
	}
	for _, e := range byCategory[concernResolutionVetoedCategory] {
		var p concernResolutionVetoedPayload
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			s.warnGateViewPayload(runID, concernResolutionVetoedCategory, e.Sequence, err)
			continue
		}
		h.vetoes = append(h.vetoes, gateViewVeto{
			sequence:  e.Sequence,
			concernID: p.ConcernID,
			payload:   p,
		})
	}
	for _, e := range byCategory[CategoryConcernResolvedWithEvidence] {
		var p struct {
			ConcernID string `json:"concern_id"`
		}
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			s.warnGateViewPayload(runID, CategoryConcernResolvedWithEvidence, e.Sequence, err)
			continue
		}
		if h.evidenceResolved == nil {
			h.evidenceResolved = map[string]struct{}{}
		}
		h.evidenceResolved[p.ConcernID] = struct{}{}
	}
	// E86.54 / #4391: a marker reads as a supersession only when a conversion
	// trigger confirms it. A read gap on either category leaves the map empty
	// for that category's rows, so a trigger stays pending (never a false
	// superseded).
	h.supersessions = confirmedFixupSupersessions(
		byCategory[CategoryStageFixupSuperseded], byCategory[CategoryStageMergeCandidateVerifyTriggered])
	return h
}

// gateViewResolutionBasis returns the settled ledger's resolution_basis for c
// (#4086): operator_evidence only when c is `addressed`, its CURRENT
// state_reason carries the resolve verb's prefix (so the last transition was
// the operator resolve, not a later review re-confirmation), and the chain
// corroborates it with a concern_resolved_with_evidence entry. The intent
// entry alone is not enough: it is appended BEFORE the transition, so a
// resolve whose transition failed (concern_resolve_failed) or was later
// overtaken still has one.
func gateViewResolutionBasis(c *concern.Concern, h gateViewHistory) string {
	if c.State != concern.StateAddressed || !strings.HasPrefix(c.StateReason, resolveConcernsReasonPrefix) {
		return ""
	}
	if _, ok := h.evidenceResolved[c.ID.String()]; !ok {
		return ""
	}
	return gateViewResolutionBasisOperatorEvidence
}

func (s *Server) warnGateViewPayload(runID uuid.UUID, category string, seq int64, err error) {
	s.cfg.Logger.Warn("gate-view: skipping malformed audit payload",
		"run_id", runID.String(), "category", category, "sequence", seq, "error", err.Error())
}

// gateViewOpenConcern renders one open concern with its full note plus the
// per-concern fix-up and resolution joins.
func gateViewOpenConcern(c *concern.Concern, h gateViewHistory, advisory fixupAdvisory) gateViewConcern {
	out := gateViewConcern{
		ID:                   c.ID,
		StageKind:            c.StageKind,
		OriginReviewSequence: c.OriginReviewSequence,
		ReviewerModel:        derefStr(c.ReviewerModel),
		Severity:             c.Severity,
		Category:             c.Category,
		openConcernState:     advisory.openState(c),
		StateReason:          c.StateReason,
		// DisplayNote, not the raw field (#2555): a legacy blank-note row would
		// otherwise render an empty note at the gate the operator decides from.
		Note:              c.DisplayNote(),
		NewEvidence:       c.NewEvidence,
		SettledRef:        c.SettledRef,
		HasSuggestedPatch: c.SuggestedPatch != "",
		// Persona ingest markers (E55.10 / #3755).
		ReviewerRole:        c.ReviewerRole,
		QuoteUnverified:     c.QuoteUnverified,
		SeverityClampedFrom: c.SeverityClampedFrom,
	}
	if c.StageKind == concern.StageKindImplement {
		out.Round = gateViewRound(h.triggers, c.StageID, c.OriginReviewSequence)
	}

	idStr := c.ID.String()
	for _, t := range h.triggers {
		if !gateViewHasID(t.concernIDs, idStr) {
			continue
		}
		fx := gateViewFixup{
			Sequence: t.sequence,
			Reason:   t.reason,
			Outcome:  "pending",
		}
		o, ok := earliestOutcomeAfter(h.outcomes, t.stageID, t.sequence)
		if markerSeq, superseded := supersededFixupMarker(h.supersessions, t); superseded && (!ok || o.sequence > markerSeq) {
			fx.Outcome = "superseded"
		} else if ok {
			fx.Outcome = o.outcome
			fx.ApplyPath = o.applyPath
			fx.HeadSHA = o.headSHA
		}
		out.Fixups = append(out.Fixups, fx)
	}

	for _, res := range h.resolutions {
		if res.concernID != idStr {
			continue
		}
		gr := gateViewResolution{
			Sequence:   res.sequence,
			Resolution: res.resolution,
			Note:       res.note,
		}
		if res.implement {
			gr.Round = gateViewRound(h.triggers, c.StageID, res.sequence)
		}
		out.Resolutions = append(out.Resolutions, gr)
		// A recorded confirmation on a concern that is STILL OPEN is the
		// dispute (E48.103 / #2551) — derived here from the durable row plus
		// the authoritative review payload, NOT from the best-effort veto
		// entry, so the merge gate can never render a confident no-dispute
		// view because a bookkeeping append failed.
		if res.resolution == "confirmed" {
			out.Disputed = true
		}
	}

	for _, v := range h.vetoes {
		if v.concernID != idStr {
			continue
		}
		// SCOPED to refused CONFIRMS (#3319). A refused `reopened` resolution
		// leaves the concern in its current open state — reporting it as
		// `disputed` would tell the operator a confirmation failed to settle
		// the concern when the opposite happened. An EMPTY resolution string is
		// a legacy pre-#3319 payload, which was always a confirm veto. The
		// refused reopen still appends its disputes[] row below, so the refusal
		// stays visible as DETAIL.
		if v.payload.Resolution == "confirmed" || v.payload.Resolution == "" {
			out.Disputed = true
		}
		out.Disputes = append(out.Disputes, gateViewDispute{
			Sequence:                v.sequence,
			Round:                   gateViewRound(h.triggers, c.StageID, v.sequence),
			VetoReason:              v.payload.VetoReason,
			Resolution:              v.payload.Resolution,
			ConfirmingReviewerModel: v.payload.ConfirmingReviewerModel,
			RaisingReviewerModel:    v.payload.RaisingReviewerModel,
			Note:                    v.payload.Note,
		})
	}
	return out
}

// gateViewRound derives the round of a review at reviewSeq for a given stage:
// 1 + the count of same-stage stage_fixup_triggered entries strictly below
// reviewSeq (the latestRoundConcerns convention, review_action_hint.go).
func gateViewRound(triggers []gateViewTrigger, stageID uuid.UUID, reviewSeq int64) int {
	n := 0
	for _, t := range triggers {
		if t.stageID == nil || *t.stageID != stageID {
			continue
		}
		if t.sequence < reviewSeq {
			n++
		}
	}
	return n + 1
}

// earliestOutcomeAfter returns the earliest fixup_pushed / fixup_no_changes
// outcome for triggerStage strictly after triggerSeq — the outcome of that
// fix-up pass. false when none has landed yet (a pending pass).
func earliestOutcomeAfter(outcomes []gateViewOutcome, triggerStage *uuid.UUID, triggerSeq int64) (gateViewOutcome, bool) {
	var best gateViewOutcome
	found := false
	for _, o := range outcomes {
		if o.sequence <= triggerSeq {
			continue
		}
		if !sameStage(o.stageID, triggerStage) {
			continue
		}
		if !found || o.sequence < best.sequence {
			best = o
			found = true
		}
	}
	return best, found
}

// supersededFixupMarker returns the confirmed stage_fixup_superseded marker's
// sequence for trigger t (E86.54 / #4391), keyed to t's exact stage and
// sequence so an older pending trigger never picks up a later trigger's
// supersession. A trigger without a stage id is never superseded.
func supersededFixupMarker(supersessions map[fixupSupersessionKey]int64, t gateViewTrigger) (int64, bool) {
	if t.stageID == nil {
		return 0, false
	}
	seq, ok := supersessions[fixupSupersessionKey{StageID: *t.stageID, TriggerSequence: t.sequence}]
	return seq, ok
}

// sameStage reports whether two optional stage ids match. Two nil ids are
// treated as matching so a legacy entry without a stage id still joins.
func sameStage(a, b *uuid.UUID) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func gateViewHasID(ss []string, want string) bool {
	for _, s := range ss {
		if s == want {
			return true
		}
	}
	return false
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
