package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/auditcomplete"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/issuecomment"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
)

// mergeReconcilerActor is the audit ActorSubject recorded when the
// review gate is resolved by the merge-status reconciler poll
// (ADR-031 Phase 1) rather than the pull_request.closed webhook. The
// poll path lacks the merger/closer login the webhook payload carries,
// so it records this system marker; the audit category stays
// pr_merged / pr_closed_without_merge so consumers + the SPA render
// identically regardless of which surface resolved the gate.
const mergeReconcilerActor = "merge-reconciler"

// Audit-log categories for the GitHub-side actions ADR-018 / #312
// pulls into the chain. Distinct from the in-Fishhawk
// `approval_submitted` category so consumers can tell which surface
// produced the row.
const (
	// CategoryPRMerged records that a Fishhawk-managed PR merged on
	// GitHub. Payload carries the merger's login + the head/base
	// SHAs. The webhook handler also transitions the run's review
	// stage to succeeded after writing this row.
	CategoryPRMerged = "pr_merged"
	// CategoryPRApprovedOnGitHub records an approving
	// pull_request_review.submitted event on a Fishhawk-managed PR.
	// Audit-only — no state transition; the merge event is what
	// drives the stage forward per ADR-018.
	CategoryPRApprovedOnGitHub = "pr_approved_on_github"
	// CategoryPRReviewSubmitted is the catch-all for non-approve
	// review submissions (commented, changes_requested,
	// dismissed). Same audit-only posture as the approve case;
	// distinct category lets the SPA render the right verb.
	CategoryPRReviewSubmitted = "pr_review_submitted"
	// CategoryPRClosedWithoutMerge records that a Fishhawk-managed
	// PR was closed without merging (#316). The webhook handler
	// also cancels the run's review stage after writing this row,
	// per ADR-018's "closed without merge = abandoned work"
	// stance — the alternative (leave the stage in awaiting_approval
	// indefinitely) clutters the dashboard with stale state and
	// the existing state machine has a clean target (`cancelled`)
	// reachable from `awaiting_approval`.
	CategoryPRClosedWithoutMerge = "pr_closed_without_merge"
	// CategoryPostMergeObserved records that the run lifecycle observed
	// its PR merge resolve to terminal state (#1370). Emitted best-effort
	// from the shared resolveReviewStageOnMerge path alongside the
	// pr_merged / run_merged board move, so it fires for every actually-
	// resolved merge regardless of which surface (webhook or reconciler
	// poll) drove the resolution. Internal lifecycle audit only (not an
	// issue-comment surface); the fishhawk-mcp next_actions classifier
	// consumes it to surface the succeeded_merged state so a merged run's
	// tail state is owned and observable in get_run_status rather than
	// implicit in whether the operator ran scripts/dev post-merge.
	CategoryPostMergeObserved = "post_merge_observed"
)

// pullRequestClosedPayload is the subset of the GitHub
// `pull_request.closed` webhook payload Fishhawk reads. The merger's
// login lives on `pull_request.merged_by` when `merged: true`; when
// `merged: false` (PR closed without merging) `merged_by` is absent.
type pullRequestClosedPayload struct {
	PullRequest struct {
		HTMLURL  string `json:"html_url"`
		Number   int    `json:"number"`
		Merged   bool   `json:"merged"`
		MergedBy *struct {
			Login string `json:"login"`
		} `json:"merged_by"`
		Head struct {
			SHA string `json:"sha"`
		} `json:"head"`
		Base struct {
			SHA string `json:"sha"`
		} `json:"base"`
	} `json:"pull_request"`
	Sender struct {
		Login string `json:"login"`
	} `json:"sender"`
}

// pullRequestReviewPayload is the subset of the GitHub
// `pull_request_review.submitted` webhook payload Fishhawk reads.
// `review.state` is one of approved / commented / changes_requested
// / dismissed (post-event; "pending" reviews don't fire submitted).
type pullRequestReviewPayload struct {
	Review struct {
		User struct {
			Login string `json:"login"`
		} `json:"user"`
		State string `json:"state"`
		Body  string `json:"body"`
		// CommitID is the head the review was submitted at: the ADR-112
		// yield re-probe trigger fires only when it is the yielded entry's
		// anchored head (approval condition C9).
		CommitID string `json:"commit_id"`
	} `json:"review"`
	PullRequest struct {
		HTMLURL string `json:"html_url"`
		Number  int    `json:"number"`
	} `json:"pull_request"`
}

// reviewBodyExcerptMax bounds the review body we copy into the
// audit payload. Full bodies can be paragraphs of prose; storing
// them inline bloats the audit chain without adding much auditable
// signal beyond "they said something here." Truncate to a snippet;
// reviewers wanting the full text click through to GitHub.
const reviewBodyExcerptMax = 280

// handlePullRequestClosed handles `pull_request.closed` events.
// When merged=true, transitions the matching Fishhawk run's review
// stage to succeeded (ADR-018 / #311) and writes a pr_merged audit
// row naming the merger. When merged=false (closed without merging,
// #316), transitions the review stage to cancelled and writes a
// pr_closed_without_merge row naming the closer.
//
// Best-effort throughout: a parse failure, a missing run, or a
// non-Fishhawk-managed PR all log and return without surfacing as
// a 5xx. Idempotent on redeliveries: TransitionStage is a no-op on
// an already-terminal stage.
func (s *Server) handlePullRequestClosed(ctx context.Context, raw []byte) {
	if s.cfg.RunRepo == nil || s.cfg.AuditRepo == nil {
		return
	}
	var p pullRequestClosedPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"pull_request.closed: parse failed",
			slog.String("error", err.Error()))
		return
	}
	prURL := p.PullRequest.HTMLURL
	if prURL == "" {
		return
	}
	target := s.findRunByPullRequestURL(ctx, prURL, "pull_request.closed")
	if target == nil {
		return
	}

	// Build the resolution metadata from the webhook payload and hand
	// off to the shared resolver. actorLogin is the merger when merged,
	// the closer (sender) otherwise; the webhook carries the head/base
	// SHAs the poll path lacks.
	meta := reviewMergeMeta{
		prURL:     prURL,
		headSHA:   p.PullRequest.Head.SHA,
		baseSHA:   p.PullRequest.Base.SHA,
		actorKind: audit.ActorKind("user"),
	}
	if p.PullRequest.Merged {
		meta.actorLogin = mergerLogin(p)
	} else {
		meta.actorLogin = p.Sender.Login
	}
	s.resolveReviewStageOnMerge(ctx, target, p.PullRequest.Merged, meta)
}

// reviewMergeMeta carries the PR-identifying detail recorded when the
// review gate is resolved on a terminal PR state, decoupled from the
// signal source. The pull_request.closed webhook populates every field
// (actorLogin = merger/closer, head/base SHAs, actorKind = user); the
// merge-status reconciler poll (ResolveReviewFromPollState) populates
// only prURL and sets actorLogin = mergeReconcilerActor + a system
// actorKind, leaving the SHAs empty.
//
// The members check (mergeSettledMembersAdmit, #4132) reads the merger from
// the FORGE; actorLogin is consulted there only as a fallback, and only when
// actorKind is user (a webhook), so the poll's system marker is never treated
// as an identity.
//
// runStateAtClose and reviewStateAtClose are set by resolveReviewStageOnMerge
// itself on the closed-without-merge arm (never by a caller), so every surface
// that shares that resolver — webhook, poll, GitLab MR — records them on the
// pr_closed_without_merge row. The PR-reopen revive (pullrequest_reopen.go,
// #4082) reads them back to prove the close is what cancelled a running run
// whose review was parked at its gate.
type reviewMergeMeta struct {
	prURL      string
	headSHA    string
	baseSHA    string
	actorLogin string
	actorKind  audit.ActorKind

	// runStateAtClose is the run row's state when the close was handled
	// (before the close's Advance cancels it).
	runStateAtClose string
	// reviewStateAtClose is the review stage's state before the cancel
	// transition; empty when the run has no review stage.
	reviewStateAtClose string
}

// resolveReviewStageOnMerge is the shared review-gate resolution path
// for a terminal PR state, invoked from BOTH the pull_request.closed
// webhook (handlePullRequestClosed) and the merge-status reconciler
// poll (ResolveReviewFromPollState). merged=true resolves the review
// stage to succeeded and writes a pr_merged audit row; merged=false
// (closed without merging, #316 / ADR-018) resolves to cancelled and
// writes a pr_closed_without_merge row — change not accepted is
// terminal, and `cancelled` is the existing reachable target from
// awaiting_approval.
//
// Idempotent by construction: the webhook and poll route through this
// one method, and TransitionStage short-circuits when from == to (the
// same-state allowance in ValidStageTransition), so a webhook close
// followed by a reconciler poll (or vice versa, or a redelivery) on the
// same review stage converge on a single effective transition.
//
// On a MERGE (and only on a merge), both resolution paths additionally
// run the merge-supersede sweep (E64.2 / #3083) before the run is
// advanced: a merge can leave a fix-up-re-parked acceptance stage
// permanently unreachable, and completeRun's #968 guard then correctly
// refuses to complete the run around it. (The sweep's table also admits
// a review stage at awaiting_approval, which is not reachable for the
// stage THIS path resolved — it is already succeeded by then — but is
// reachable for a review stage the lookup did not return: a second
// review stage on the run. That is the right outcome: the human gate on an
// already-merged change can no longer alter it. A transient stage-list read
// failure no longer reaches the sweep on a merge — the merged arm HOLDS on
// it (#4132 C1) and the next redelivery or poll retries.) The sweep
// terminalizes exactly the default-deny-table-admissible parked stages
// as `superseded` so the Advance completes the run on the same pass.
// Nothing is swept on the closed-without-merge path: a change that was
// not accepted leaves no stage unreachable-because-merged, and the run
// resolves to cancelled.
//
// MEMBERS (E39.17 / #4132): all three callers — the GitHub
// pull_request webhook, the merge-status poll (ResolveReviewFromPollState,
// for GitHub and, through forge.Get, every other family) and the GitLab
// merge_request webhook — share ONE approvals.members check,
// mergeSettledMembersAdmit (merge_members.go), placed after the ADR-036 hold
// and before the pr_merged row. On both forges the merger is read from the
// forge; meta.actorLogin is consulted only as the user-kind fallback, so the
// poll's mergeReconcilerActor is never an identity. A members hold leaves the
// review stage parked with no pr_merged row. A stage-list read failure on a
// merge also HOLDS (C1) rather than taking the no-review-stage tail.
//
// Best-effort throughout: a missing run shape (routine_change-style
// implement-only workflows) still records the audit row; a
// state-machine transition reject logs without rolling back the audit;
// a sweep failure logs and never unwinds the merge resolution.
func (s *Server) resolveReviewStageOnMerge(ctx context.Context, target *run.Run, merged bool, meta reviewMergeMeta) {
	if s.foreignPullRequestLink(ctx, target, meta.prURL) {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"pull_request closed: the link does not name the run's repository on its forge; run not settled. After a repository rename, cancel this run and start a new one under the current name",
			slog.String("run_id", target.ID.String()),
			slog.String("repo", target.Repo),
			slog.String("pr_url", meta.prURL))
		return
	}

	// The STRICT lookup (#4132 approval condition C1): a stage-list read
	// failure must stay distinguishable from "the run has no review stage",
	// because the merged arm below would otherwise take the no-review-stage
	// tail and settle the merge without the members check. The
	// closed-without-merge arm keeps the best-effort nil-on-error posture.
	reviewStage, stageLookupErr := s.findReviewStageStrict(ctx, target.ID)
	if stageLookupErr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"list stages failed",
			slog.String("run_id", target.ID.String()),
			slog.String("error", stageLookupErr.Error()))
	}
	var stageID *uuid.UUID
	if reviewStage != nil {
		stageID = &reviewStage.ID
	}

	// ADR-092 D4 (#4200): hand the base's merge-candidate line on BEFORE any
	// review bookkeeping. A forge-side merge (or close) is a fact whatever
	// the ADR-036 gate below decides, so a held implement review must never
	// keep the next held pass waiting on a PR that already merged.
	s.endMergeBaseOccupancyOnPRResolved(ctx, target.ID, merged) // ADR-152 D2: a forge merge or close ends the base occupancy
	s.mergeCandidateQueueOnPRResolved(ctx, target.ID, merged)

	if merged {
		// #4132 approval condition C1: a review-stage LOOKUP FAILURE never
		// settles a merge without members evaluation. HOLD — no pr_merged row,
		// no no-review-stage tail, no merge-supersede sweep — and return so
		// the next webhook redelivery or reconciler poll retries the lookup.
		if stageLookupErr != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"pull_request merged: review-stage lookup failed; merge held for retry",
				slog.String("pr_url", meta.prURL),
				slog.String("run_id", target.ID.String()),
				slog.String("error", stageLookupErr.Error()),
			)
			return
		}
		// A linked PR cannot supply the decision of a non-PR human gate
		// (ADR-018/031 Amendment A1). Its own operator confirmation still owns it.
		if reviewStage != nil && reviewGateAdmissionForRun(reviewStage, target) == reviewGateAdmitOK {
			s.cfg.Logger.Info("pull_request merged: operator confirmation gate remains open", "run_id", target.ID.String(), "stage_id", reviewStage.ID.String())
			return
		}
		// ADR-036 (#876) implement-review / merge completion gate. When
		// the run has a review stage AND a configured agent implement
		// review (ADR-027) is still in-flight, refuse to resolve the
		// merge to succeeded: leave the review stage parked in
		// awaiting_approval so the merge reconciler re-polls and routes
		// back through here once the review settles (or the backstop
		// elapses). Composes with the #862 lineage re-check already on
		// the tick path — both must pass for the stage to resolve.
		//
		// The gate is placed BEFORE writePRMergedAudit deliberately: it
		// DEFERS the pr_merged audit row from merge-observation time to
		// resolution time so a held run does not write a duplicate
		// pr_merged row on every reconciler re-poll tick. This is a
		// behavioral change from the prior audit-first contract — a
		// GitHub-merged run that is held by this gate has NO pr_merged
		// row until the re-poll clears the gate. The backstop guarantees
		// the run always eventually resolves, so pr_merged is always
		// eventually recorded.
		if reviewStage != nil && !s.checkImplementReviewSettled(ctx, target, reviewStage) {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
				"pull_request merged: held pending implement review; review stage left parked",
				slog.String("pr_url", meta.prURL),
				slog.String("run_id", target.ID.String()),
				slog.String("stage_id", reviewStage.ID.String()),
			)
			return
		}
		// approvals.members at a merge-settled review gate (E39.17 / #4132).
		// AFTER the ADR-036 hold (a held review re-polls through here anyway)
		// and BEFORE writePRMergedAudit, for the same reason that gate sits
		// there: a held merge writes no pr_merged row, so the reconciler's
		// re-poll cannot duplicate one. mergeSettledMembersAdmit records its
		// own deduplicated merge_settle_members_refused row on a hold.
		if reviewStage != nil && !s.mergeSettledMembersAdmit(ctx, target, reviewStage, meta) {
			return
		}
		// Older review-first runs may still be pending despite a recorded PR.
		// Only after the forge/member checks above may they take the ordinary
		// human-stage walk; completion below still requires the observed merge.
		if humanReviewFirstUninitialized(reviewStage) {
			if err := s.initializeHumanReviewAfterPR(ctx, target.ID, reviewStage, meta.prURL); err != nil {
				s.cfg.Logger.Warn("merged review-first initialization failed", "run_id", target.ID.String(), "error", err.Error())
				return
			}
		}

		// Audit row first — if the transition fails (state-machine
		// reject) we still want the merge recorded.
		s.writePRMergedAudit(ctx, target.ID, stageID, meta)
		// until_merged (#4762): release every live hold waiting on this
		// run's merge now, not on the held run's next read. Right after
		// the pr_merged row it reads; best-effort, never unwinds the merge.
		s.sweepUntilMergedHolds(ctx, target)
		// ADR-117 D1 (E94.1 / #4692): record open_at_merge on every concern
		// of the run and its decomposition children still open (or
		// superseded) with no outcome. Beside pr_merged, so the holds above
		// defer it exactly as they defer that row; best-effort, never unwinds
		// the merge, idempotent across redeliveries.
		s.stampConcernsOpenAtMerge(ctx, target.ID)
		if reviewStage == nil {
			// No review stage on this run shape (routine_change-style
			// workflows are implement-only). The merge still happened.
			s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
				"pull_request merged: no review stage on run; audit-only",
				slog.String("pr_url", meta.prURL),
				slog.String("run_id", target.ID.String()))
			// E64.2 / #3083 — the same merge-supersede sweep on the
			// implement-only shape. This run has no review stage, but it
			// CAN still hold an acceptance stage re-parked at
			// awaiting_host_dispatch by a fix-up pass, which strands the
			// run in `running` for exactly the same reason. skipStageID is
			// nil: there is no stage this path owns.
			//
			// The Advance is CONDITIONAL on the run holding a superseded
			// stage. Unlike the review path above, this branch has never
			// driven the orchestrator — an implement-only run completes when
			// its last stage settles — so calling Advance unconditionally
			// would be a behavior change for every implement-only merge.
			//
			// It is gated on `moved > 0 OR the run already has a superseded
			// stage`, NOT on `moved > 0` alone (#3083 fix-up). An earlier
			// invocation could have committed the awaiting_host_dispatch →
			// superseded transition and then stopped before advancing (a crash
			// or an Advance error); a merge redelivery then sweeps NOTHING
			// (superseded is not a pair-table state), and gating on moved
			// alone would skip the advance again and strand the run in
			// `running` forever. Re-evaluating whenever a superseded stage is
			// present drives that stranded run to completion on the retry,
			// while still keeping the untouched implement-only shape (no
			// superseded stage ever) byte-identical: moved is empty AND there
			// is no superseded stage, so Advance is not called. The
			// short-circuit keeps the extra stage list off the common path.
			moved := s.supersedeParkedStagesOnMerge(ctx, target.ID, nil, supersedeReasonMergeObserved)
			if len(moved) > 0 || s.runHasSupersededStage(ctx, target.ID) {
				s.advanceRunAfterReviewResolve(ctx, target.ID)
			}
			// E64.42 / #3159 — republish fishhawk_audit_complete now the run
			// has reached its terminal state. Merging removes the run from the
			// merge reconciler's heal sweep (it enumerates only review stages
			// parked at awaiting_approval), so a check a fix-up push left at
			// `in_progress` would stay in_progress on the merged head forever.
			// AFTER the Advance, deliberately: ComputeResult reports pending
			// while any non-review stage is non-terminal, so a hoist above it
			// recomputes to pending. Since E64.59 / #3190 this republish FORCES
			// past the publisher's state dedup, so the hoist's observed failure
			// is that a PENDING check run IS posted — the stale in_progress is
			// replaced by a fresh in_progress and the terminal green never
			// lands. (Before #3190 it was dedup-suppressed and nothing was
			// posted at all.) BEFORE the notify / audit / economics tail so a
			// failure in one of those cannot skip it. Best-effort; never
			// unwinds the merge.
			s.republishAuditCheckOnRunTerminal(ctx, target.ID)
			// Sticky status comment (E20.4 / #330) — the audit row
			// reflects the merge; the comment should too.
			s.notifyStatusUpdate(ctx, target.ID, "pr_merged_no_review")
			// Board-state sync (#1012 / #1815): an implement-only merge
			// advances the work item to Done exactly like the review-path
			// sibling. Without this the card stays off Done for every
			// implement-only workflow. Best-effort; never unwinds the merge.
			s.notifyBoardTransition(ctx, target.ID, lifecycleRunMerged)
			// Lifecycle owns its post-merge tail (#1370): record the
			// merge observation alongside the run_merged board move so
			// next_actions can surface succeeded_merged. No review stage
			// on this shape, so the entry carries no stage id.
			s.writePostMergeObservedAudit(ctx, target.ID, nil, meta)
			// Partial delivery (E83.52 / #4085): post the approved plan's
			// remaining scope on the triggering issue. A no-op unless the plan
			// declares delivery: partial. Best-effort; never unwinds the merge.
			s.postPartialDeliveryRemainingScope(ctx, target, meta)
			// Stamp the per-change economics into the PR body (#1702).
			// Best-effort; never unwinds the merge resolution above.
			s.stampEconomicsIntoPRBody(ctx, target)
			// Delete the run's Fishhawk-owned branches now the PR merged
			// (E68.67 / #3562). LAST, after every operator-visible tail, so a
			// sweep failure cannot skip one. Best-effort; never unwinds.
			s.sweepRunBranches(ctx, target, sweepTriggerPRMerged)
			return
		}
		if _, err := s.cfg.RunRepo.TransitionStage(ctx,
			reviewStage.ID, run.StageStateSucceeded, nil); err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"pull_request merged: review-stage transition failed",
				slog.String("run_id", target.ID.String()),
				slog.String("stage_id", reviewStage.ID.String()),
				slog.String("error", err.Error()))
			return
		}
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
			"pull_request merged: review stage transitioned to succeeded",
			slog.String("pr_url", meta.prURL),
			slog.String("run_id", target.ID.String()),
			slog.String("stage_id", reviewStage.ID.String()),
			slog.String("merger", meta.actorLogin),
		)
		// E64.2 / #3083 — THE AUTOMATIC HALF of the merge-supersede fix.
		// The review stage is terminal now, but a fix-up pass may have
		// re-parked the ACCEPTANCE stage at awaiting_host_dispatch. Once
		// the PR has merged nothing will ever re-dispatch it, and
		// dispatching it anyway would run the acceptance agent against a
		// preview bound to a commit that is no longer the change — so
		// Advance below would find a non-terminal stage and completeRun's
		// #968 guard would correctly refuse, stranding the run in
		// `running` with a merged PR (the four live stranded runs the
		// issue names). The sweep terminalizes exactly the pair-table-
		// admissible parked stages FIRST, so the Advance immediately
		// after sees an all-terminal stage set and completes the run on
		// this same pass rather than leaving it for an operator verb.
		//
		// skipStageID is nil here, DELIBERATELY. The obvious thing to pass
		// is the review stage this path owns, but that argument would be a
		// dead control: by this point the stage is already `succeeded`, and
		// the default-deny table admits review only at
		// `awaiting_approval`, so the sweep's classification denies it
		// whether or not it was skipped. That was not reasoned — it was
		// RUN: passing &reviewStage.ID and then deleting it left
		// TestResolveReviewStageOnMerge_ReviewStageSucceededNotSuperseded
		// observably GREEN, so the argument proves nothing and is not
		// shipped (#3083 approval condition 2(b)).
		//
		// What actually pins the outcome is that test, and it pins it
		// independently of the mechanism: it asserts the review stage ends
		// `succeeded`, so hoisting this call ABOVE the transition —
		// the one reordering that WOULD make the stage classifiable —
		// turns it RED. The skipStageID parameter itself stays exercised
		// by the primitive's own unit test in merge_supersede_test.go.
		//
		// Best-effort, matching every other tail on this path: the sweep
		// never returns an error and never unwinds the merge resolution
		// or its audit row.
		s.supersedeParkedStagesOnMerge(ctx, target.ID, nil, supersedeReasonMergeObserved)
		// The review stage is now terminal but the RUN is still
		// running — Advance walks the now-all-terminal stages to
		// completeRun, which yields succeeded on merge. Mirror the
		// approval handler (approvals.go): best-effort, log an Advance
		// error but never roll back the stage transition or audit row.
		s.advanceRunAfterReviewResolve(ctx, target.ID)
		// E64.42 / #3159 — republish fishhawk_audit_complete now the run has
		// reached its terminal state. Merging removes the run from the merge
		// reconciler's heal sweep (it enumerates only review stages parked at
		// awaiting_approval, and this one is now succeeded), so a check a
		// fix-up push left at `in_progress` would stay in_progress on the
		// merged head forever. AFTER the Advance, deliberately: ComputeResult
		// reports pending while any non-review stage is non-terminal, so a
		// hoist above it recomputes to pending. Observed, not argued — and
		// RE-observed after E64.59 / #3190 made this republish FORCE past the
		// publisher's state dedup: the hoist still turns
		// TestResolveReviewStageOnMerge_RepublishesAuditCheckOnTermination RED,
		// but now because the forced republish DOES post a pending check run
		// ("terminal publish status = in_progress, want completed"), replacing
		// the stale in_progress with a fresh one so the green never lands.
		// Before #3190 the same hoist was dedup-suppressed and posted NOTHING.
		// BEFORE the notify / audit / economics tail so a failure in one
		// of those cannot skip it. Best-effort; never unwinds the merge.
		s.republishAuditCheckOnRunTerminal(ctx, target.ID)
		// Sticky status comment (E20.4 / #330). The PR merging is the
		// terminal state for review-gated workflows; this is one of the
		// most operator-visible moments of the run lifecycle.
		s.notifyOperatorVisible(ctx, target.ID, CategoryPRMerged)
		// Board-state sync (#1012): the PR merging advances the work item to
		// the done canonical state. Best-effort; never unwinds the merge.
		s.notifyBoardTransition(ctx, target.ID, lifecycleRunMerged)
		// Lifecycle owns its post-merge tail (#1370): record the merge
		// observation alongside the run_merged board move so next_actions
		// can surface succeeded_merged. Carries the resolved review stage id.
		s.writePostMergeObservedAudit(ctx, target.ID, stageID, meta)
		// Partial delivery (E83.52 / #4085): post the approved plan's remaining
		// scope on the triggering issue. A no-op unless the plan declares
		// delivery: partial; never on the closed-without-merge arm below.
		// Best-effort; never unwinds the merge.
		s.postPartialDeliveryRemainingScope(ctx, target, meta)
		// Stamp the per-change economics into the PR body (#1702).
		// Best-effort; never unwinds the merge resolution above.
		s.stampEconomicsIntoPRBody(ctx, target)
		// Delete the run's Fishhawk-owned branches now the PR merged
		// (E68.67 / #3562). LAST, after every operator-visible tail, so a
		// sweep failure cannot skip one. Deliberately NOT on the
		// closed-without-merge arm below: that PR's head may be reopened.
		s.sweepRunBranches(ctx, target, sweepTriggerPRMerged)
		return
	}

	// Closed without merging (ADR-018's "closed without merge =
	// abandoned work" stance). Audit row first, stamped with the run and
	// review states the close found (#4082): the reopen-revive guards read
	// them to tell a close that cancelled a running run parked at its review
	// gate from a close of an already-cancelled run.
	meta.runStateAtClose = string(target.State)
	if reviewStage != nil {
		meta.reviewStateAtClose = string(reviewStage.State)
	}
	s.writePRClosedWithoutMergeAudit(ctx, target.ID, stageID, meta)
	// until_merged (#4762): a hold waiting on this run now names it
	// unsatisfiable (notice + detached page). BEFORE the review-less early
	// return below, so an implement-only run and a failed advance are both
	// covered; best-effort, never unwinds the close.
	s.sweepUntilMergedHolds(ctx, target)
	if reviewStage == nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
			"pull_request closed without merge: no review stage on run; audit-only",
			slog.String("pr_url", meta.prURL),
			slog.String("run_id", target.ID.String()),
			slog.String("closer", meta.actorLogin))
		// Sticky status comment (E20.4 / #330) — audit row is in;
		// surface the close in the issue thread.
		s.notifyStatusUpdate(ctx, target.ID, "pr_closed_no_review")
		return
	}
	if _, err := s.cfg.RunRepo.TransitionStage(ctx,
		reviewStage.ID, run.StageStateCancelled, nil); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"pull_request closed without merge: review-stage cancel transition failed",
			slog.String("run_id", target.ID.String()),
			slog.String("stage_id", reviewStage.ID.String()),
			slog.String("error", err.Error()))
		return
	}
	s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
		"pull_request closed without merge: review stage cancelled",
		slog.String("pr_url", meta.prURL),
		slog.String("run_id", target.ID.String()),
		slog.String("stage_id", reviewStage.ID.String()),
		slog.String("closer", meta.actorLogin),
	)
	// The review stage is terminal (cancelled) but the RUN is still
	// running — Advance walks the now-all-terminal stages to
	// completeRun, which yields cancelled on a closed-unmerged PR.
	s.advanceRunAfterReviewResolve(ctx, target.ID)
	// Sticky status comment (E20.4 / #330). Review stage cancelled
	// is a terminal-ish surface state — the user should see the
	// run's review row flip to cancelled in the comment.
	s.notifyOperatorVisible(ctx, target.ID, CategoryPRClosedWithoutMerge)
}

// advanceRunAfterReviewResolve drives the run to its terminal state
// after resolveReviewStageOnMerge transitions the review stage to a
// terminal state. Without this the run is left {review terminal, run
// running} forever (#727) — the stage transition alone never completes
// the run; the orchestrator's Advance does (it routes the now-all-
// terminal stages through completeRun → succeeded/cancelled). Mirrors
// the approval handler (approvals.go): best-effort, nil-guarded, logs an
// Advance error at error level but never rolls back the stage transition
// or audit row (the gate has already resolved).
func (s *Server) advanceRunAfterReviewResolve(ctx context.Context, runID uuid.UUID) {
	if s.cfg.Orchestrator == nil {
		return
	}
	if _, err := s.cfg.Orchestrator.Advance(ctx, runID); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelError,
			"resolve review on merge: orchestrator advance failed",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()),
		)
	}
}

// ResolveReviewFromPollState resolves a run's review stage from the
// merge-status reconciler's live PR poll (ADR-031 Phase 1), routing
// through the SAME resolveReviewStageOnMerge path the
// pull_request.closed webhook uses. merged=true -> succeeded;
// merged=false (closed without merge) -> cancelled. Because both
// surfaces share the resolver, the poll is idempotent against the
// webhook and produces identical terminal state.
//
// The poll lacks the merger/SHA detail the webhook payload carries, so
// the audit row records the mergeReconcilerActor system marker with
// empty SHAs; the category is unchanged so audit consumers render
// identically regardless of source. The approvals.members check (#4132)
// still runs on this path: it reads the merger from the forge, and the
// system actor is never a fallback identity.
func (s *Server) ResolveReviewFromPollState(ctx context.Context, runID uuid.UUID, merged bool, prURL string) error {
	if s.cfg.RunRepo == nil || s.cfg.AuditRepo == nil {
		return errors.New("server: ResolveReviewFromPollState requires RunRepo and AuditRepo")
	}
	target, err := s.cfg.RunRepo.GetRun(ctx, runID)
	if err != nil {
		return fmt.Errorf("resolve review from poll: get run %s: %w", runID, err)
	}
	s.resolveReviewStageOnMerge(ctx, target, merged, reviewMergeMeta{
		prURL:      prURL,
		actorLogin: mergeReconcilerActor,
		actorKind:  audit.ActorSystem,
	})
	return nil
}

// handlePullRequestReviewSubmitted handles
// `pull_request_review.submitted` events. Audit-only per ADR-018:
// the merge event is what advances the stage, but the review
// itself is auditable (who approved, who requested changes, when).
//
// Best-effort: parse failures and unknown PRs log + return; an
// audit-append failure logs at error but doesn't surface as 5xx.
func (s *Server) handlePullRequestReviewSubmitted(ctx context.Context, raw []byte) {
	if s.cfg.RunRepo == nil || s.cfg.AuditRepo == nil {
		return
	}
	var p pullRequestReviewPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"pull_request_review.submitted: parse failed",
			slog.String("error", err.Error()))
		return
	}
	prURL := p.PullRequest.HTMLURL
	if prURL == "" {
		return
	}
	target := s.findRunByPullRequestURL(ctx, prURL, "pull_request_review.submitted")
	if target == nil {
		return
	}
	reviewStage := s.findReviewStage(ctx, target.ID)
	var stageID *uuid.UUID
	if reviewStage != nil {
		stageID = &reviewStage.ID
	}

	category := CategoryPRReviewSubmitted
	if p.Review.State == "approved" {
		category = CategoryPRApprovedOnGitHub
	}
	payload, _ := json.Marshal(map[string]any{
		"pr_url":   prURL,
		"reviewer": p.Review.User.Login,
		"state":    p.Review.State,
		"body":     truncate(p.Review.Body, reviewBodyExcerptMax),
	})
	systemKind := audit.ActorKind("user")
	subject := p.Review.User.Login
	if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:        target.ID,
		StageID:      stageID,
		Timestamp:    time.Now().UTC(),
		Category:     category,
		ActorKind:    &systemKind,
		ActorSubject: &subject,
		Payload:      payload,
	}); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelError,
			"pull_request_review.submitted: audit append failed",
			slog.String("run_id", target.ID.String()),
			slog.String("error", err.Error()))
		return
	}
	s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
		"pull_request_review.submitted: audit row appended",
		slog.String("pr_url", prURL),
		slog.String("run_id", target.ID.String()),
		slog.String("reviewer", p.Review.User.Login),
		slog.String("state", p.Review.State),
	)
	if p.Review.State == "approved" {
		s.reprobeMergeQueueYieldOnApproval(ctx, target.ID, p.Review.CommitID)
	}
}

// reprobeMergeQueueYieldOnApproval is the approval webhook's ADR-112 R3
// trigger (#4632): an approved review re-probes the run's YIELDED queue entry
// at once instead of on the backoff schedule. Approval condition C9 bounds the
// amplification: it fires ONLY when the review's commit_id equals the entry's
// anchored_head_sha, and at most once per run per pump interval
// (mergeQueueYieldApprovalTriggers). The payload is a trigger only: the
// re-probe's fold re-reads the forge and is the sole decision. Best-effort: a
// queue read error, no entry, an entry that is not yielded or a review at
// another head (an absent commit_id included: an anchored head is never
// empty) does nothing (the sweep still re-probes on its schedule).
func (s *Server) reprobeMergeQueueYieldOnApproval(ctx context.Context, runID uuid.UUID, commitID string) {
	if s.cfg.MergeQueue == nil {
		return
	}
	st, found, err := s.cfg.MergeQueue.ActiveForRun(ctx, runID)
	if err != nil || !found || !st.Entry.Yielded() || st.Entry.AnchoredHeadSHA != commitID {
		return
	}
	if !mergeQueueYieldApprovalTriggers.allow(runID, time.Now(), MergeCandidateQueuePumpInterval) {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
			"pull_request_review.submitted: yield re-probe already triggered for this run within the pump interval; the sweep re-probes on its schedule",
			slog.String("run_id", runID.String()))
		return
	}
	s.reprobeMergeQueueYieldDetached(ctx, runID, false)
}

// mergeQueueYieldApprovalTriggers is the approval webhook's per-run re-probe
// limiter (approval condition C9). It is process-local: each replica bounds
// its own triggers, and the sweep's schedule is the shared fallback.
var mergeQueueYieldApprovalTriggers = &runTriggerLimiter{last: map[uuid.UUID]time.Time{}}

// runTriggerLimiter admits at most one trigger per run per interval.
type runTriggerLimiter struct {
	mu   sync.Mutex
	last map[uuid.UUID]time.Time
}

// allow reports whether runID may trigger at now, recording the trigger when
// it may; entries older than interval are pruned so the map stays bounded by
// the triggers of one interval.
func (l *runTriggerLimiter) allow(runID uuid.UUID, now time.Time, interval time.Duration) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for id, at := range l.last {
		if now.Sub(at) >= interval {
			delete(l.last, id)
		}
	}
	if _, recent := l.last[runID]; recent {
		return false
	}
	l.last[runID] = now
	return true
}

// findRunByPullRequestURL looks up the most-recent Fishhawk run on
// a PR via the `runs.pull_request_url` index (#216). Used by both
// PR-event handlers; the lookup shape matches what
// pullrequest_synchronize.go does. Returns nil + a log line when
// the PR isn't Fishhawk-managed or the query fails.
func (s *Server) findRunByPullRequestURL(ctx context.Context, prURL, eventLabel string) *run.Run {
	runs, err := s.cfg.RunRepo.ListRuns(ctx, run.ListRunsFilter{
		PullRequestURL: &prURL,
		Limit:          5,
	})
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			eventLabel+": run lookup failed",
			slog.String("pr_url", prURL),
			slog.String("error", err.Error()))
		return nil
	}
	if len(runs) == 0 {
		return nil
	}
	return runs[0]
}

// findReviewStage returns the run's review stage, or nil when the
// workflow shape doesn't have one (routine_change is implement-only).
// Best-effort: a list failure logs and yields nil so the caller can
// keep going with audit-only handling.
func (s *Server) findReviewStage(ctx context.Context, runID uuid.UUID) *run.Stage {
	st, err := s.findReviewStageStrict(ctx, runID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"list stages failed",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()))
		return nil
	}
	return st
}

// findReviewStageStrict is findReviewStage without the best-effort
// collapse (#4132 C1): (nil, nil) means the run has no review stage, and a
// stage-list read failure is returned as (nil, err) so a caller that must
// not mistake the two — resolveReviewStageOnMerge's merged arm — can hold.
func (s *Server) findReviewStageStrict(ctx context.Context, runID uuid.UUID) (*run.Stage, error) {
	stages, err := s.cfg.RunRepo.ListStagesForRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	for _, st := range stages {
		if st.Type == run.StageTypeReview {
			return st, nil
		}
	}
	return nil, nil
}

// writePRClosedWithoutMergeAudit appends a pr_closed_without_merge
// audit row naming the closer (meta.actorLogin = the webhook
// `sender.login`, or the mergeReconcilerActor marker on the poll path;
// closed-without-merge events don't populate `merged_by`).
//
// The payload's run_state_at_close / review_state_at_close (#4082, additive)
// record what the close found. A GitHub reopen of the PR within
// reopenReviveWindow, at the same head, revives the run to its review gate
// (handlePullRequestReopened, pullrequest_reopen.go) — but only when this row
// shows the close cancelled a RUNNING run whose review was parked at
// awaiting_approval. Past the window, at a moved head, or on any refused
// guard, the cancelled run stays terminal and the recovery is a fresh run
// (fishhawk_start_run), which threads off the cancelled parent via the
// `parent_run_id` lineage primitive (#216).
func (s *Server) writePRClosedWithoutMergeAudit(ctx context.Context, runID uuid.UUID, stageID *uuid.UUID, meta reviewMergeMeta) {
	closer := meta.actorLogin
	actorKind := meta.actorKind
	payload, _ := json.Marshal(map[string]any{
		"pr_url":                meta.prURL,
		"closer":                closer,
		"head_sha":              meta.headSHA,
		"base_sha":              meta.baseSHA,
		"run_state_at_close":    meta.runStateAtClose,
		"review_state_at_close": meta.reviewStateAtClose,
	})
	if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:        runID,
		StageID:      stageID,
		Timestamp:    time.Now().UTC(),
		Category:     CategoryPRClosedWithoutMerge,
		ActorKind:    &actorKind,
		ActorSubject: &closer,
		Payload:      payload,
	}); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelError,
			"pull_request.closed: pr_closed_without_merge audit append failed",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()))
	}
}

// sweepUntilMergedHolds re-evaluates every live until_merged hold that names
// target, on target's merge or close-without-merge (#4762). It lists
// target's repository runs (same account, newest-first, bounded at
// untilMergedPRScanBound), skips terminal ones, and for each run whose OWN
// active episode's until_merged names target.ID runs the write-capable
// evaluation (evaluateOwnUntilMerged): the guarded auto-clear when every
// target merged, else one guarded notice per newly unsatisfiable target with
// its page fired detached. Only the latest set row is read first: an older
// set is never the active episode. Best-effort: every error is logged and
// the merge or close is never unwound. A held run past the scan bound, and
// every merge path that writes no pr_merged row here (the ADR-036 and
// members holds until their re-poll, record-merge-observation), is covered
// by the read backstop (the host-dispatch marker and GET /v0/runs/{id}).
func (s *Server) sweepUntilMergedHolds(ctx context.Context, target *run.Run) {
	if s.cfg.RunRepo == nil || s.cfg.AuditRepo == nil || target == nil {
		return
	}
	warn := func(msg string, attrs ...slog.Attr) {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "dispatch hold: until_merged sweep: "+msg,
			append([]slog.Attr{slog.String("target_run_id", target.ID.String())}, attrs...)...)
	}
	runs, err := s.cfg.RunRepo.ListRuns(ctx, run.ListRunsFilter{Repo: target.Repo, AccountID: target.AccountID, Limit: untilMergedPRScanBound})
	if err != nil {
		warn("repository run list failed; the read backstop covers the held runs", slog.String("error", err.Error()))
		return
	}
	for _, held := range runs {
		// The list's empty AccountID is no constraint, so re-apply the
		// account and repository predicate the set-time resolution used.
		if held == nil || held.ID == target.ID || held.State.IsTerminal() || !untilMergedSameScope(held, target) {
			continue
		}
		sets, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, held.ID, CategoryRunDispatchHoldSet)
		if err != nil {
			warn("held run set read failed", slog.String("held_run_id", held.ID.String()), slog.String("error", err.Error()))
			continue
		}
		latest := latestBySequence(sets)
		if latest == nil || !untilMergedSetNames(latest, target.ID) {
			continue
		}
		if _, err := s.evaluateOwnUntilMerged(ctx, held.ID, true); err != nil {
			warn("held run evaluation failed", slog.String("held_run_id", held.ID.String()), slog.String("error", err.Error()))
		}
	}
}

// untilMergedSetNames reports whether set's recorded until_merged list names
// targetID. A malformed payload names nothing (it never auto-clears).
func untilMergedSetNames(set *audit.Entry, targetID uuid.UUID) bool {
	var p runDispatchHoldAuditPayload
	if json.Unmarshal(set.Payload, &p) != nil {
		return false
	}
	for _, t := range p.UntilMerged {
		if id, err := uuid.Parse(t.RunID); err == nil && id == targetID {
			return true
		}
	}
	return false
}

// writePRMergedAudit appends a pr_merged audit row. Called from the
// shared resolver both with a review-stage ID (the common case) and
// without (routine_change-style runs that lack a review stage but still
// merge). meta.actorLogin is the merger (webhook) or the
// mergeReconcilerActor marker (poll path).
func (s *Server) writePRMergedAudit(ctx context.Context, runID uuid.UUID, stageID *uuid.UUID, meta reviewMergeMeta) {
	merger := meta.actorLogin
	actorKind := meta.actorKind
	payload, _ := json.Marshal(map[string]any{
		"pr_url":   meta.prURL,
		"merger":   merger,
		"head_sha": meta.headSHA,
		"base_sha": meta.baseSHA,
	})
	if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:        runID,
		StageID:      stageID,
		Timestamp:    time.Now().UTC(),
		Category:     CategoryPRMerged,
		ActorKind:    &actorKind,
		ActorSubject: &merger,
		Payload:      payload,
	}); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelError,
			"pull_request.closed: pr_merged audit append failed",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()))
		return
	}
	s.notifyMergeEvidence(ctx, runID)
}

// writePostMergeObservedAudit appends a post_merge_observed audit row
// recording that the run lifecycle observed its PR merge resolve (#1370).
// Called from the two merge-RESOLUTION success paths inside
// resolveReviewStageOnMerge — once per actually-resolved merge, from both
// the webhook handler and the reconciler poll (both route through that
// method) — and never for a held or closed-unmerged run. The payload
// reuses the fields writePRMergedAudit serializes (pr_url, merger,
// head/base SHAs). ActorKind is the system marker: this is a lifecycle
// observation, not a user action.
//
// Best-effort, mirroring the run_merged board move's never-unwind
// contract: a logged append failure never rolls back the merge or its
// pr_merged row.
func (s *Server) writePostMergeObservedAudit(ctx context.Context, runID uuid.UUID, stageID *uuid.UUID, meta reviewMergeMeta) {
	if s.cfg.AuditRepo == nil {
		return
	}
	systemKind := audit.ActorSystem
	payload, _ := json.Marshal(map[string]any{
		"pr_url":   meta.prURL,
		"merger":   meta.actorLogin,
		"head_sha": meta.headSHA,
		"base_sha": meta.baseSHA,
	})
	if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   stageID,
		Timestamp: time.Now().UTC(),
		Category:  CategoryPostMergeObserved,
		ActorKind: &systemKind,
		Payload:   payload,
	}); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"resolve review on merge: post_merge_observed audit append failed",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()))
		return
	}
	s.notifyMergeEvidence(ctx, runID)
}

// economicsMarkerBegin / economicsMarkerEnd delimit the idempotent economics
// section spliced into a merged PR's body (#1702). A re-observed merge
// replaces the content between the markers rather than appending a duplicate,
// so redelivered pull_request.closed events and reconciler re-polls converge
// on a single section.
const (
	economicsMarkerBegin = "<!-- fishhawk:economics -->"
	economicsMarkerEnd   = "<!-- /fishhawk:economics -->"
)

// stampEconomicsIntoPRBody splices the per-change economics block into the
// merged PR's description (#1702). Best-effort throughout: EVERY failure — no
// GitHub client / audit repo, a missing installation id / PR URL / repo, an
// unparseable PR number, an empty block, or a GitHub read/write error —
// warn-logs and returns without touching the merge-gate resolution that
// already completed. It NEVER blocks or unwinds the merge (mirrors
// writePRMergedAudit's best-effort posture).
//
// Idempotent by construction: the block is written between delimited markers,
// so a re-observed merge replaces the section in place; when the derived block
// matches the one already in the body the PATCH is skipped entirely.
func (s *Server) stampEconomicsIntoPRBody(ctx context.Context, target *run.Run) {
	if s.cfg.GitHub == nil || s.cfg.AuditRepo == nil {
		return
	}
	if target.InstallationID == nil || target.PullRequestURL == nil || *target.PullRequestURL == "" {
		return
	}
	repo, err := parseRepoOwnerName(target.Repo)
	if err != nil {
		return
	}
	prNumber := parsePRNumberFromURL(target.PullRequestURL)
	if prNumber <= 0 {
		return
	}

	block := s.deriveEconomicsBlock(ctx, target)
	if block == "" {
		return
	}

	pr, err := s.cfg.GitHub.GetPullRequest(ctx, forge.FromGitHubInstallationID(*target.InstallationID), repo, prNumber)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"economics stamp: get pr failed",
			slog.String("run_id", target.ID.String()),
			slog.Int("pr_number", prNumber),
			slog.String("error", err.Error()))
		return
	}
	updated := spliceEconomicsSection(pr.Body, block)
	if updated == pr.Body {
		// The same block already sits in the body — a re-observed merge.
		// Skip the PATCH so a redelivery is a true no-op.
		return
	}
	if err := s.cfg.GitHub.EditPullRequest(ctx, forge.FromGitHubInstallationID(*target.InstallationID), repo, prNumber, updated); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"economics stamp: edit pr body failed",
			slog.String("run_id", target.ID.String()),
			slog.Int("pr_number", prNumber),
			slog.String("error", err.Error()))
		return
	}
	s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
		"economics stamp: pr body updated",
		slog.String("run_id", target.ID.String()),
		slog.Int("pr_number", prNumber))
}

// deriveEconomicsBlock loads the run's audit chain and renders the economics
// block from it, reusing the SAME fold the living anchor uses
// (issuecomment.BuildRunEconomics) so the PR-body stamp and the anchor never
// diverge. Returns "" on a list failure (warn-logged) or when the run carries
// no economics signal (all-zero rollup).
func (s *Server) deriveEconomicsBlock(ctx context.Context, target *run.Run) string {
	entries, err := s.cfg.AuditRepo.ListForRun(ctx, target.ID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"economics stamp: list audit failed",
			slog.String("run_id", target.ID.String()),
			slog.String("error", err.Error()))
		return ""
	}
	// Roll the full decomposition lineage in from the SAME walk the anchor uses
	// (#2100), so the merge-time PR-body stamp and the living anchor render the
	// identical figures. A failure to enumerate children warn-logs and falls
	// back to the single-run block (children=nil).
	children, err := issuecomment.LoadChildRunEconomics(ctx, s.cfg.RunRepo, s.cfg.AuditRepo, target.ID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"economics stamp: load lineage children failed",
			slog.String("run_id", target.ID.String()),
			slog.String("error", err.Error()))
		children = nil
	}
	return issuecomment.RenderEconomicsBlock(*issuecomment.BuildRunEconomics(target, entries, children))
}

// spliceEconomicsSection returns body with the delimited fishhawk:economics
// section set to block. If the markers already exist it replaces the content
// between them (idempotent); a begin marker with no matching end (corrupted
// prior write) is truncated from the begin marker onward so the section stays
// single; otherwise the section is appended. When the resulting body equals
// the input (block unchanged), the caller skips the PATCH.
func spliceEconomicsSection(body, block string) string {
	section := economicsMarkerBegin + "\n" + block + "\n" + economicsMarkerEnd
	if begin := strings.Index(body, economicsMarkerBegin); begin >= 0 {
		rest := body[begin:]
		if endRel := strings.Index(rest, economicsMarkerEnd); endRel >= 0 {
			after := body[begin+endRel+len(economicsMarkerEnd):]
			return body[:begin] + section + after
		}
		// Begin marker without a matching end: replace from the begin marker
		// onward so a corrupted prior write can't accumulate duplicates.
		return strings.TrimRight(body[:begin], "\n") + "\n\n" + section
	}
	if strings.TrimSpace(body) == "" {
		return section
	}
	return strings.TrimRight(body, "\n") + "\n\n" + section
}

// checkImplementReviewSettled enforces the ADR-036 (#876) implement-review /
// merge completion gate, the internal-resolution mirror of
// checkPlanReviewSettled (approvals.go). It returns true to allow the merge to
// resolve the review stage to succeeded, false to hold the run parked for the
// merge reconciler to re-poll. Unlike the plan-gate handler it writes no HTTP
// response — this is the webhook/poll resolution path, not a request handler.
//
// Posture mirrors checkPlanReviewSettled: every read failure fails OPEN
// (WARN-log, return true) so a transient backend hiccup can never strand a
// merge that GitHub already performed. The gate holds only when ALL of:
//   - the run's IMPLEMENT stage declares reviewers.agent > 0, AND
//   - at least one implement_review_started entry exists (dispatched), AND
//   - fewer than reviewers.agent TERMINAL review entries
//     (implement_reviewed | implement_review_failed | implement_review_skipped)
//     have landed, AND
//   - the elapsed time since the earliest implement_review_started is within
//     the backstop bound.
//
// ANY terminal review kind counts toward the unblock, so a budget-killed
// reviewer (trace.go emits a terminal implement_review_failed on timeout)
// never strands the gate. The backstop is the belt for a reviewer that dies
// emitting NO terminal entry: past the bound the merge is ALLOWED to resolve
// and an implement_review_backstop_elapsed audit entry records the degrade.
// The backstop emits exactly once — once it returns true the resolve completes
// the run and the reconciler stops re-polling, so no idempotency guard is
// needed.
func (s *Server) checkImplementReviewSettled(ctx context.Context, target *run.Run, reviewStage *run.Stage) bool {
	reviewersCfg := s.resolveStageReviewers(ctx, target, spec.StageTypeImplement)
	if reviewersCfg == nil || reviewersCfg.Agent == 0 {
		// No agent reviewer configured — byte-for-byte the pre-ADR-036
		// merge resolution (routine_change / check-gate auto-merge flow).
		return true
	}

	started, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, target.ID, "implement_review_started")
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "implement-review gate: list implement_review_started failed",
			slog.String("run_id", target.ID.String()),
			slog.String("stage_id", reviewStage.ID.String()),
			slog.String("error", err.Error()),
		)
		return true
	}
	if len(started) == 0 {
		// Configured but never dispatched — nothing to wait for.
		return true
	}

	terminalCount := 0
	for _, cat := range auditcomplete.TerminalImplementReviewCategories {
		entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, target.ID, cat)
		if err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "implement-review gate: list terminal review entries failed",
				slog.String("run_id", target.ID.String()),
				slog.String("stage_id", reviewStage.ID.String()),
				slog.String("category", cat),
				slog.String("error", err.Error()),
			)
			return true
		}
		terminalCount += len(entries)
	}

	// Delegate the present/in-flight decision to auditcomplete.ReviewPresent
	// (#947) — the single source of truth shared with the audit-complete
	// pre-merge presence gate so the two can never diverge. The backstop
	// (reused planReviewBackstop, approvals.go) belts a reviewer that died
	// emitting no terminal entry; ReviewPresent reports backstopElapsed
	// exactly when the merge is allowed BECAUSE the bound elapsed, so the
	// degrade audit emits exactly once.
	now := time.Now().UTC()
	present, backstopElapsed := auditcomplete.ReviewPresent(auditcomplete.ReviewPresenceInputs{
		ReviewersAgent: reviewersCfg.Agent,
		Started:        started,
		TerminalCount:  terminalCount,
		Backstop:       s.planReviewBackstop(reviewersCfg.Agent),
		Now:            now,
	})
	if backstopElapsed {
		earliest := started[0].Timestamp
		for _, e := range started {
			if e.Timestamp.Before(earliest) {
				earliest = e.Timestamp
			}
		}
		s.appendImplementReviewBackstopElapsed(ctx, reviewStage, reviewersCfg.Agent, terminalCount, earliest, now.Sub(earliest))
	}
	if !present {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo, "implement-review gate: holding merge resolution; review in-flight",
			slog.String("run_id", target.ID.String()),
			slog.String("stage_id", reviewStage.ID.String()),
			slog.Int("configured_agents", reviewersCfg.Agent),
			slog.Int("landed_terminal", terminalCount),
		)
	}
	return present
}

// appendImplementReviewBackstopElapsed records the ADR-036 backstop degrade:
// the implement-review completion gate allowed a merge to resolve because the
// hard bound elapsed before the configured agent reviews all reached a
// terminal state. Best-effort — a logged audit failure never holds the merge.
// Mirrors appendPlanReviewBackstopElapsed (approvals.go).
func (s *Server) appendImplementReviewBackstopElapsed(ctx context.Context, stage *run.Stage, configuredAgents, landedTerminal int, startedAt time.Time, elapsed time.Duration) {
	systemKind := audit.ActorSystem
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
		Category:  "implement_review_backstop_elapsed",
		ActorKind: &systemKind,
		Payload:   payload,
	}); err != nil {
		s.cfg.Logger.Error("audit append failed for implement_review_backstop_elapsed",
			"run_id", stage.RunID, "stage_id", stage.ID, "error", err.Error())
	}
}

// mergerLogin extracts the merger's GitHub login from the closed
// payload. Falls back to the sender when merged_by is absent
// (rare — GitHub usually fills it).
func mergerLogin(p pullRequestClosedPayload) string {
	if p.PullRequest.MergedBy != nil && p.PullRequest.MergedBy.Login != "" {
		return p.PullRequest.MergedBy.Login
	}
	return p.Sender.Login
}

// truncate snips s near a max byte count and tacks on an ellipsis;
// returns s unchanged when short enough. Mirrors the helper in the
// issuecomment package — duplicated here to keep this file from
// importing issuecomment for one helper.
func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut] + "..."
}
