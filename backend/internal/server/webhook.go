package server

import (
	"errors"
	"io"
	"log/slog"
	"net/http"

	"github.com/kuhlman-labs/fishhawk/backend/internal/webhook"
)

// maxWebhookBody is a defensive upper bound on the body GitHub will
// send. GitHub's documented max is 25 MiB; we cap at 10 MiB which
// comfortably handles every payload type we care about (issues,
// PRs, pushes, marketplace events) and rejects pathological inputs.
const maxWebhookBody = 10 * 1024 * 1024

// handleWebhook implements POST /webhooks/github per
// docs/api/v0.openapi.yaml. The endpoint is unversioned because
// GitHub controls the request shape; the backend adapts as
// GitHub's webhook schema evolves.
//
// Order of checks: signature → headers → dedup. We verify the
// signature first so a forged body can't influence the dedup
// store. Headers come next so we don't re-process events whose
// payload is malformed; dedup is last because it has a side
// effect (recording the delivery).
func (s *Server) handleWebhook(w http.ResponseWriter, r *http.Request) {
	if len(s.cfg.GitHubWebhookSecret) == 0 {
		s.writeError(w, r, http.StatusServiceUnavailable, "webhook_secret_unconfigured",
			"webhook receiver requires a configured secret", nil)
		return
	}
	if s.cfg.WebhookDeliveries == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "webhook_store_unconfigured",
			"webhook receiver requires a configured delivery store", nil)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxWebhookBody+1))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"could not read request body", map[string]any{"error": err.Error()})
		return
	}
	if len(body) > maxWebhookBody {
		s.writeError(w, r, http.StatusRequestEntityTooLarge, "body_too_large",
			"webhook body exceeds 10 MiB", map[string]any{"limit_bytes": maxWebhookBody})
		return
	}

	sig := r.Header.Get("X-Hub-Signature-256")
	if err := webhook.VerifySignature(s.cfg.GitHubWebhookSecret, body, sig); err != nil {
		s.writeError(w, r, http.StatusUnauthorized, "webhook_signature_invalid",
			"signature did not verify against the configured secret",
			map[string]any{"error": err.Error()})
		return
	}

	eventType := r.Header.Get("X-GitHub-Event")
	deliveryID := r.Header.Get("X-GitHub-Delivery")
	ev, err := webhook.ParseEvent(eventType, deliveryID, body)
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"webhook headers or body invalid", map[string]any{"error": err.Error()})
		return
	}

	if err := s.cfg.WebhookDeliveries.Mark(deliveryID); err != nil {
		if errors.Is(err, webhook.ErrDeliveryDuplicate) {
			// Acknowledge duplicates with 202 — GitHub retries on
			// non-2xx, and we don't want to ask for a retry of an
			// event we've already processed.
			s.cfg.Logger.LogAttrs(r.Context(), slog.LevelInfo, "webhook duplicate delivery",
				slog.String("event", ev.Type),
				slog.String("delivery_id", deliveryID),
			)
			w.WriteHeader(http.StatusAccepted)
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"failed to record delivery", map[string]any{"error": err.Error()})
		return
	}

	s.cfg.Logger.LogAttrs(r.Context(), slog.LevelInfo, "webhook received",
		slog.String("event", ev.Type),
		slog.String("action", ev.Action),
		slog.String("delivery_id", ev.DeliveryID),
		slog.String("repo", ev.Repo),
		slog.String("sender", ev.Sender),
	)

	// Dispatch the event when a dispatcher is configured. Skips
	// (no installation id, unrecognized event, bot author, etc.)
	// are the dispatcher's responsibility — Handle returns nil
	// for the non-transient cases and we acknowledge with 202.
	// A non-nil error here is a transient infrastructure failure;
	// 5xx tells GitHub to retry.
	if s.cfg.WebhookDispatcher != nil {
		if err := s.cfg.WebhookDispatcher.Handle(r.Context(), ev); err != nil {
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"webhook dispatch failed", map[string]any{"error": err.Error()})
			return
		}
	}

	// `check_run` events update the gate's blocking-check states
	// (#228) AND re-fire the implement-stage policy evaluator's
	// `ci_green` signal (#300). The two consumers run sequentially:
	// ingestCheckRun first so the stage_checks row is written; then
	// reevaluateCIPolicy reads the fresh state to compute the
	// aggregate. Distinct from the dispatcher path — those events
	// don't trigger runs, they update existing ones. Best-effort
	// — per-row failures inside either consumer log but don't
	// surface as a 5xx, since the audit log keeps the canonical
	// trail and a missed delivery just leaves the SPA showing
	// stale state until the next event.
	//
	// A third consumer, triggerMergeQueueYieldOnCheckRun (docs/adr/112
	// A3.8, #4780), re-probes a yielded, intent-bearing merge-queue
	// entry when a completed required check lands at its anchored head,
	// through a coalesced, deduped, single-flight per-run trigger (one
	// follow-up per process). The probe runs detached, so the 202 never
	// waits on its forge read; a missed trigger leaves the yield sweep's
	// schedule as the fallback.
	if ev.Type == "check_run" {
		s.ingestCheckRun(r.Context(), ev.RawBody)
		s.reevaluateCIPolicy(r.Context(), ev.RawBody)
		s.triggerMergeQueueYieldOnCheckRun(r.Context(), ev.RawBody)
	}

	// `pull_request.synchronize` fires whenever the PR's head_sha
	// moves (push, force-push, rebase, "Update branch" merge from
	// base). Re-publish the fishhawk_audit_complete Check Run so
	// branch protection re-evaluates against the new HEAD — that's
	// where the foreign-commit drift becomes visible to the
	// reviewer + the merge gate (#282). Best-effort.
	//
	// `opened` and `reopened` are routed too since E64.43 (#3160). A
	// Dependabot PR that is never pushed to after opening emits NO
	// synchronize at all, so under the synchronize-only condition it
	// received no publish whatsoever and — once the check is Required —
	// stayed blocked forever on a context nothing would post. The
	// run-BEARING path is idempotent under the extra events: the
	// publisher's per-(forge, repo, head_sha) dedup cache suppresses a
	// repeat at the same head.
	//
	// No other action is routed. `edited` / `labeled` and friends do not
	// move the head and must not reach the handler; that negative is
	// pinned by TestWebhook_PullRequestActionRouting_NotApplicable.
	//
	// `reopened` FIRST reaches the reopen-revive handler (#4082): a reopen
	// within reopenReviveWindow of the PR close that cancelled the run, at
	// the same head, revives the run to its review gate. It is routed AHEAD
	// of the republish below on purpose, so the audit-complete republish the
	// same delivery triggers recomputes against the revived run rather than
	// the cancelled one. Pinned by TestWebhook_PullRequestReopenedRoutesToRevive.
	if ev.Type == "pull_request" && ev.Action == "reopened" {
		s.handlePullRequestReopened(r.Context(), ev.RawBody)
	}
	if ev.Type == "pull_request" && isAuditRepublishAction(ev.Action) {
		s.republishOnPullRequestEvent(r.Context(), ev)
	}

	// `pull_request.closed` with merged=true is the review-stage
	// success signal per ADR-018 (#311 / #312). Branch protection
	// already gated the merge — Fishhawk just records who merged
	// and transitions the review stage. Closed WITHOUT merging
	// CANCELS the run (#316 / ADR-018: change not accepted is
	// terminal; see resolveReviewStageOnMerge). A reopen undoes it
	// only within reopenReviveWindow and at the same head (the
	// `reopened` route above, #4082); past that the run stays
	// cancelled. Still never close a run's PR to re-trigger CI
	// (#4008): fishhawk_retrigger_ci re-runs the PR's failed CI with
	// no PR-state change. Best-effort.
	if ev.Type == "pull_request" && ev.Action == "closed" {
		s.handlePullRequestClosed(r.Context(), ev.RawBody)
	}

	// `pull_request_review.submitted` records approver / commenter
	// actions on the PR into the audit log per ADR-018. Audit-only
	// — the merge event is what advances the stage. Best-effort.
	if ev.Type == "pull_request_review" && ev.Action == "submitted" {
		s.handlePullRequestReviewSubmitted(r.Context(), ev.RawBody)
	}

	// `code_scanning_alert` carries a CodeQL/SAST finding (#1096). Route
	// it to the ingest, which matches the alert to a run by PR, fetches +
	// filters the repo's open alerts to the high-severity findings on the
	// implement diff, and records one idempotent securityscan audit entry
	// the merge gate reads — so a new finding surfaces at the review gate
	// (routable via fixup_stage), not first as a blocked check at merge.
	// Audit-only; best-effort — never a 5xx.
	if ev.Type == "code_scanning_alert" {
		s.ingestCodeScanningAlert(r.Context(), ev.RawBody)
	}

	// `issues.closed` / `issues.reopened` drive the board-sync reconciler
	// (#1817): a hand-closed, never-run-driven issue (epic/ADR/throwaway)
	// advances to Done, and a reopened card is pulled back — every move and
	// deliberate skip audited on the global chain. The dispatcher already
	// treats closed/reopened as non-trigger skips (only issues.labeled
	// triggers a run), so this consumer doesn't conflict with the trigger
	// path. Best-effort — never influences the 202.
	if ev.Type == "issues" && (ev.Action == "closed" || ev.Action == "reopened") {
		s.handleIssueLifecycleBoardSync(r.Context(), ev)
	}

	// `issues.closed` ALSO drives the E50.6 parent-close watcher (#2062): when
	// the closed issue is the contract-phase child of a filed split proposal,
	// the parent issue is linked and closed automatically, retiring the manual
	// step the #2057 acceptance-carrier comment asks the operator to perform.
	// It is a SIBLING of — not a replacement for — the board-sync reconciler
	// above on the same event: that one moves a card, this one closes a parent.
	// Routed through isIssueClosedDelivery, the forge-neutral predicate the
	// GitLab receiver shares (E50.17 / #2900); on this GitHub receiver it
	// reduces to the `issues` / `closed` pair. Best-effort; it never
	// influences the 202.
	if isIssueClosedDelivery(ev) {
		s.handleContractChildClosed(r.Context(), ev)
	}

	// `push` to the default branch drives revert detection (E82.2 / #3779):
	// a revert signal in a pushed commit is resolved and forge-confirmed
	// against a run's merge, then recorded as run_merge_reverted. Routed
	// LAST and outside the dispatcher's bot-sender skip, so a revert pushed
	// by the GitHub App is still observed; the observation runs detached,
	// so it never delays or influences the 202.
	//
	// The same push also reaches the ADR-152 D4 external-advance observer
	// (#5721; merge_queue_external_advance.go): a base advance the queue did
	// not land is recorded, bot pushes included.
	if ev.Type == "push" {
		s.observeDefaultBranchPush(r.Context(), ev)
		s.observeExternalAdvancePush(r.Context(), ev)
	}

	w.WriteHeader(http.StatusAccepted)
}

// isIssueClosedDelivery reports whether ev is an issue-CLOSED delivery in its
// source forge's vocabulary — the routing predicate for the E50.6 parent-close
// watcher (handleContractChildClosed), shared by both webhook receivers
// (E50.17 / #2900):
//
//   - GitHub: Forge empty (ParseEvent's legacy default) or "github", event
//     `issues`, action `closed`.
//   - GitLab: Forge webhook.ForgeGitLab, object_kind `issue` (SINGULAR — Type
//     is the payload's object_kind), action `close` (GitLab's verb is the
//     bare imperative, not GitHub's past participle).
//
// The literal `issues`/`closed` comparison the GitHub path used could never
// fire for a GitLab delivery. Every other action — GitLab `open`/`update`/
// `reopen`, GitHub `reopened`/`labeled`/… — is refused; the sibling board-sync
// reconciler keeps its OWN routing and is deliberately not widened here.
func isIssueClosedDelivery(ev webhook.Event) bool {
	switch ev.Forge {
	case "", forgeNameGitHub:
		return ev.Type == "issues" && ev.Action == "closed"
	case webhook.ForgeGitLab:
		return ev.Type == "issue" && ev.Action == "close"
	default:
		return false
	}
}

// isAuditRepublishAction reports whether a pull_request action should
// re-drive the audit-complete publish path (E64.43 / #3160). `opened` and
// `reopened` are what make the run-LESS not-applicable publish reachable
// on a PR that is never pushed to; `synchronize` is the pre-#3160
// head-moved trigger.
func isAuditRepublishAction(action string) bool {
	switch action {
	case "opened", "reopened", "synchronize":
		return true
	default:
		return false
	}
}
