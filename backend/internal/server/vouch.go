package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/auditcomplete"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// CategoryOperatorCommitVouched is the audit-log category for the entry
// the vouch handler writes when an operator declares a foreign commit on
// a run branch to be run-authored lineage (ADR-035 remediation, #1044).
// It is a durable, operator-authored declaration: the payload names the
// run, the vouched SHA, and the operator's reason. The entry has two
// membership readers, and both must union it: the ADR-035 reported-head ledger
// (lineage.go, addVouchedSHAs) unions vouched SHAs alongside the run's own
// pull_request_opened / child_pushed / fixup_pushed provenance so an
// operator's mechanical remediation commit no longer wedges the run it
// fixed; and rule 5 of fishhawk_audit_complete (auditcomplete
// gatherForeignCommitInputs) unions them into its foreign_commit known set
// so the re-post at the vouched head recomputes as Fishhawk-recorded rather
// than foreign (#3415 — the second reader was added without the union, so
// the lineage ledger honored a vouch the audit check still flagged). The
// value is aliased from auditcomplete, which owns it because that package
// cannot import server. Internal audit kind — NOT an issue-comment surface
// (the living anchor comment #1067 projects it via the audit chain).
const CategoryOperatorCommitVouched = auditcomplete.CategoryOperatorCommitVouched

// lineageVouchedSHAField is the payload field carrying the vouched commit
// SHA on an operator_commit_vouched entry. It is the write→read seam: the
// vouch handler writes it (handleVouchCommit) and BOTH readers — the
// reported-head ledger (lineage.go addVouchedSHAs) and rule 5's known set
// (auditcomplete addVouchedSHAs) — read it. Aliased from auditcomplete so
// the seam cannot drift on a literal typo.
const lineageVouchedSHAField = auditcomplete.VouchedSHAField

// vouchShaEchoLimit bounds how many bytes of a refused sha the 400 details echo
// back (#4435), so a pathological request body cannot inflate the error body.
const vouchShaEchoLimit = 80

// vouchCommitRequest is the JSON body of POST
// /v0/runs/{run_id}/vouch-commit. Both fields are required: the vouch is
// an audited operator declaration, so it must name the commit and carry a
// rationale.
type vouchCommitRequest struct {
	SHA    string `json:"sha"`
	Reason string `json:"reason"`
}

// vouchCommitResponse echoes the recorded declaration and reports whether the
// vouch's audit-complete Check Run re-post landed (E64.14 / #3109).
type vouchCommitResponse struct {
	RunID      string `json:"run_id"`
	VouchedSHA string `json:"vouched_sha"`
	Reason     string `json:"reason"`
	// AuditCheckRepublished reports whether the fishhawk_audit_complete Check
	// Run was successfully re-posted at the vouched head (E64.14 / #3109).
	// FALSE when the re-post did not land — it errored (see
	// AuditCheckRepublishWarning), no publisher is wired (dev/CLI posture, no
	// check to post), or the PUBLISH BOUND declined to stamp the check (E64.26
	// / #3129: the vouched sha is not the run's own live pull-request head, or
	// that head could not be resolved at all). The vouch itself always succeeds
	// regardless — the declaration is recorded verbatim for ANY sha; this field
	// makes a swallowed re-post failure VISIBLE (binding condition 1b) so the
	// operator learns the required check is missing HERE rather than at a later
	// blocked merge. The reconciler heal does NOT retry it (normal head
	// resolution excludes operator-vouched commits), so re-invoking
	// fishhawk_vouch_commit is the first-class idempotent retry (condition 1c):
	// the publisher's dedup cache records only successes, so a re-vouch re-posts
	// exactly the dropped check and no-ops once it is live.
	AuditCheckRepublished bool `json:"audit_check_republished"`
	// AuditCheckRepublishWarning, when non-empty, names why the re-post did not
	// land, so the failure is legible in the response body rather than only in
	// the daemon log (E64.14 / #3109, binding condition 1b). It carries THREE
	// kinds of non-landing: a publish that errored, a vouched sha that is not
	// the run's own live PR head (naming BOTH shas), and a live head that could
	// not be resolved (naming the resolution failure) — the latter two are the
	// E64.26 / #3129 publish bound. Empty when the re-post succeeded or when no
	// publisher is wired.
	AuditCheckRepublishWarning string `json:"audit_check_republish_warning,omitempty"`
	// RecordedHeadAdvanced reports whether this vouch ADVANCED the run's
	// recorded head to the vouched commit (#4856): the handler verified that
	// the vouched commit is the run's live pull-request head, that it
	// fast-forwards the recorded head through ledger or proven base history,
	// and stamped prior_head_sha + head_advance_verified on
	// the row. For a decomposed parent whose only head is a fan-in integration
	// commit the stamp is recorded for the acceptance walk and no fix-up
	// expectation exists yet. FALSE for every other vouch, which stays
	// membership-only; RecordedHeadAdvanceNote says why.
	RecordedHeadAdvanced bool `json:"recorded_head_advanced"`
	// RecordedHeadAdvanceNote, when non-empty, names why the recorded head did
	// not advance and how to proceed. Absent on a verified advance.
	RecordedHeadAdvanceNote string `json:"recorded_head_advance_note,omitempty"`
}

// handleVouchCommit implements POST /v0/runs/{run_id}/vouch-commit.
//
// It is the operator-gated, audited ADR-035 provenance path (#1044) for a
// foreign commit on a run branch that no loop-native remediation can route
// — an operator's mechanical remediation commit (e.g. a sync-schemas
// output pushed onto a fan-out branch whose children are all terminal with
// zero open concerns). The operator declares the commit run-authored
// lineage; the declaration is recorded as an operator_commit_vouched audit
// entry and unioned into the reported-head ledger, un-wedging the merge
// reconciler. It is distinct from reset-branch (which DROPS an on-top
// foreign commit): vouch KEEPS the operator commit and attributes it.
//
// Auth is operator-token-only by design (ADR-035 sole-writer invariant):
//
//   - anonymous → 401 authentication_required;
//   - a run-bound MCP token ("mcp:run:<uuid>" subject) is REJECTED OUTRIGHT
//     (403 run_token_forbidden), even for its own run. A run-bound agent
//     token self-declaring lineage for a foreign commit on its own branch
//     would defeat the sole-writer invariant the vouch must preserve (the
//     #797/#856 cross-write protection). Mirrors the #961
//     decide_scope_amendment run-bound rejection. Only an operator fhk_*
//     token carrying write:stages may vouch;
//   - any identity without write:stages → 403 insufficient_scope. This is
//     enforced UNCONDITIONALLY (no cookie-session bypass): a non-token
//     operator identity must not be able to append vouch lineage either.
//
// The handler records the operator's declaration as the canonical (lowercase)
// FULL sha — it does NOT verify the SHA exists on the branch or in the compare
// set. A sha that is not a full 40-hex (SHA-1) or 64-hex (SHA-256) object name
// is REFUSED with 400 validation_failed and nothing is written or published
// (#4435): rule 5 of fishhawk_audit_complete matches the PR head against the
// recorded vouches by exact full-string equality, so a recorded abbreviation
// would answer 200 yet never clear foreign_commit. Vouching a well-formed but
// non-existent or wrong full SHA remains safe: it simply adds an unreachable
// ledger entry and un-wedges nothing (the real foreign commit still flags), so
// the fail-closed property (an unvouched foreign commit still fails category-B)
// holds.
//
// The vouch is ALSO the re-post trigger for the fishhawk_audit_complete Check
// Run on the operator's head (E64.14 / #3109). After the declaration is
// durable the handler recomputes audit-complete and republishes the Check Run
// via the head override, because an operator-pushed commit is in no
// head-report audit category and the publisher's normal head resolution would
// otherwise re-post against a stale sha — leaving the required check absent
// from the live merge head. The re-post is best-effort for the vouch's success
// but its outcome is REPORTED on the response (audit_check_republished /
// audit_check_republish_warning) rather than swallowed, and re-invoking the
// vouch idempotently retries the re-post.
//
// THE PUBLISH IS BOUND TO THE RUN'S OWN LIVE PR HEAD (E64.26 / #3129). The
// re-post used to be stamped at WHATEVER sha the operator named, so an
// operator carrying write:stages could recompute this run's check state onto
// any commit in the repository — including the head of an unrelated pull
// request. The bound narrows only WHERE the check is stamped: before
// republishing, the handler resolves the run's live pull-request head through
// the same determinability ladder rebase-branch uses
// (resolveVouchPublishHead) and publishes ONLY when the vouched sha equals
// that head. On a mismatch it SKIPS the publish and names BOTH shas on
// audit_check_republish_warning; when the head cannot be resolved at all it
// fails closed the way the rebase verb does — skip the publish, never stamp
// the check at an unverified sha.
//
// The declaration alone attributes the full SHA. A failed proof leaves
// that membership intact and cannot repair a missed edge or past pin.
//
// THE VERIFIED HEAD ADVANCE (#4856, recorded against ADR-035). Before the
// append the handler runs the read-only probeVouchHeadAdvance, bounded by its
// own vouchHeadAdvanceProbeTimeout: when the server verifies that the vouched
// commit IS the run's live pull-request head (read through the publish bound's
// ladder before the compares and re-read after them), the forge proves it is a
// fast-forward of the run's recorded head, and every intermediate is in
// the closure ledger or proved on a decomposed parent's independently
// established base, the row ALSO carries prior_head_sha and
// head_advance_verified:true (auditcomplete.VouchPriorHeadSHAField /
// VouchHeadAdvanceVerifiedField). Those two keys are what the recorded head
// walk (walkRecordedBaseMerges) reads, so a later fix-up's
// fixup_expected_head_sha names the vouched commit, the same commit
// fishhawk_reset_run_branch calls the last run-authored HEAD. (A decomposed
// parent whose only head is a fan-in integration commit has no fix-up
// expectation at all; its stamp is recorded for the acceptance walk.) A
// server-verified fast-forward vouch is an ADR-112-style step in the recorded
// walk; any other vouch stays membership-only and keeps the {run_id,
// vouched_sha, reason} key set. Trust is closed transitively: the closure check
// counts only run-reported pushes, recorded clean merges and EARLIER VERIFIED
// vouches, so a commit present only through an unverified vouch never lets a
// later vouch verify (vouchClosureLedger). The outcome is reported on
// recorded_head_advanced / recorded_head_advance_note. The probe never fails
// the vouch. Expiry yields a non-advance note. Only a verified ledger-only
// advance can supply the publish bound without a post-append refresh.
func (s *Server) handleVouchCommit(w http.ResponseWriter, r *http.Request) {
	id := IdentityFrom(r.Context())
	if id.IsAnonymous() {
		s.writeError(w, r, http.StatusUnauthorized, "authentication_required",
			"an authenticated token is required", nil)
		return
	}
	// Operator-token-only: a run-bound agent token may NEVER vouch — not
	// even for its own run. Vouch declares git lineage, and an agent
	// self-declaring lineage for a commit on its own branch defeats the
	// ADR-035 sole-writer invariant. Rejected outright, mirroring the #961
	// decide_scope_amendment guard. Defense in depth: implement-stage
	// tokens are never issued write:stages either.
	if _, runBound := runBoundTokenRunID(id); runBound {
		s.writeError(w, r, http.StatusForbidden, "run_token_forbidden",
			"a run-bound agent token may not vouch a commit; vouching git lineage is an operator action (ADR-035 sole-writer invariant)",
			nil)
		return
	}
	// write:stages is enforced UNCONDITIONALLY here — the binding approval
	// condition made vouch operator-fhk-token-only, so this deliberately
	// does NOT mirror the sibling `id.TokenID != ""` guard (reset-branch,
	// waive, retry, …) that waves operator cookie-session identities (empty
	// TokenID, no scopes) past the scope gate. A cookie session, a future
	// non-token credential, or any authenticated-but-unscoped identity must
	// NOT be able to append operator_commit_vouched lineage and unblock the
	// branch-lineage check: vouching git lineage is a scoped operator action
	// (ADR-035 sole-writer invariant).
	if !hasScope(id, "write:stages") {
		s.writeError(w, r, http.StatusForbidden, "insufficient_scope",
			"token is missing required scope: write:stages",
			map[string]any{"required_scope": "write:stages"})
		return
	}

	if s.cfg.RunRepo == nil || s.cfg.AuditRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "vouch_unconfigured",
			"vouch-commit endpoint requires run + audit repositories", nil)
		return
	}

	runID, err := uuid.Parse(r.PathValue("run_id"))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"run_id must be a valid UUID",
			map[string]any{"field": "run_id", "got": r.PathValue("run_id")})
		return
	}

	var reqBody vouchCommitRequest
	if r.Body != nil {
		if decErr := json.NewDecoder(r.Body).Decode(&reqBody); decErr != nil && !errors.Is(decErr, io.EOF) {
			s.writeError(w, r, http.StatusBadRequest, "validation_failed",
				"request body must be valid JSON {sha, reason}",
				map[string]any{"error": decErr.Error()})
			return
		}
	}
	sha := strings.TrimSpace(reqBody.SHA)
	if sha == "" {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"sha is required: name the commit to vouch as run-authored lineage",
			map[string]any{"field": "sha"})
		return
	}
	// Refuse anything that is not a FULL object name BEFORE any write or publish
	// (#4435): fishhawk_audit_complete rule 5 matches the PR head against the
	// recorded vouches by exact full-string equality, so a recorded abbreviated
	// sha would return 200 here yet never clear foreign_commit.
	if !isDeployCommitSHA(sha) {
		got := sha
		if len(got) > vouchShaEchoLimit {
			got = got[:vouchShaEchoLimit]
		}
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"sha must be the full 40-character (SHA-1) or 64-character (SHA-256) hex commit id: an abbreviated sha is refused because fishhawk_audit_complete matches the pull-request head by full sha and never by prefix; expand it with `git rev-parse <abbreviated-sha>`",
			map[string]any{"field": "sha", "got": got, "got_length": len(sha)})
		return
	}
	// Canonicalize to lowercase so the recorded vouched_sha exact-matches the
	// forge's lowercase head in rule 5's known set (#4435). Upper-case hex names
	// the same object (#3129 keeps the case-insensitive acceptance).
	sha = strings.ToLower(sha)
	reason := strings.TrimSpace(reqBody.Reason)
	if reason == "" {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"reason is required: the vouch is an audited operator declaration; state why this commit is run-authored lineage",
			map[string]any{"field": "reason"})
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

	subject := id.Subject
	if subject == "" {
		subject = "anonymous"
	}
	actorKind := audit.ActorUser
	// Probe BEFORE the append (#4856): read-only, never an error, and bounded
	// by its own deadline so a slow or hanging forge can never hold the request
	// past the caller's deadline and keep the row from being appended. Only a
	// forge-verified fast-forward of the live head adds the two advance keys;
	// every other row keeps today's {run_id, vouched_sha, reason} key set.
	probeCtx, cancelProbe := context.WithTimeout(r.Context(), vouchHeadAdvanceProbeTimeout)
	adv := s.probeVouchHeadAdvance(probeCtx, runRow, sha)
	cancelProbe()
	payloadFields := map[string]any{
		"run_id":               runID.String(),
		lineageVouchedSHAField: sha,
		"reason":               reason,
	}
	if adv.Verified {
		payloadFields[auditcomplete.VouchPriorHeadSHAField] = adv.proof.Prior
		payloadFields[auditcomplete.VouchHeadAdvanceVerifiedField] = true
	}
	payload, _ := json.Marshal(payloadFields)
	if _, err := s.cfg.AuditRepo.AppendChained(r.Context(), audit.ChainAppendParams{
		RunID:        runID,
		Timestamp:    time.Now().UTC(),
		Category:     CategoryOperatorCommitVouched,
		ActorKind:    &actorKind,
		ActorSubject: &subject,
		Payload:      payload,
	}); err != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"vouch-commit: append operator_commit_vouched audit entry failed",
			slog.String("run_id", runID.String()),
			slog.String("vouched_sha", sha),
			slog.String("error", err.Error()))
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"record vouch failed", map[string]any{"error": err.Error()})
		return
	}

	// Re-post the fishhawk_audit_complete Check Run AT the vouched sha (E64.14 /
	// #3109). This runs ONLY after the operator_commit_vouched entry is durably
	// appended, so the recompute observes the vouch in BOTH readers of it: the
	// ADR-035 reported-head ledger (lineage.go) AND rule 5's foreign_commit
	// known set (auditcomplete gatherForeignCommitInputs). #3415 was the second
	// reader missing the union — the ledger attributed the vouched commit
	// cleanly while this very re-post recomputed it as foreign_commit and
	// stamped a FAILURE at the vouched head. A vouch is a
	// separate ledger entry. The newest eligible report by audit sequence
	// can still name a stale SHA, leaving the live merge head without its
	// required check. The head override targets the vouched sha directly —
	// but ONLY once the publish bound below has confirmed that sha IS the
	// run's own live pull-request head.
	//
	// A re-post failure does NOT fail the vouch — the declaration is already
	// durable. But it is NOT swallowed either (binding condition 1b): the
	// outcome is surfaced on the response so the operator knows the required
	// check is missing rather than discovering it at a blocked merge. The
	// reconciler heal cannot recover it (it uses the same operator-vouched-blind
	// head resolution), so re-invoking fishhawk_vouch_commit is the sanctioned
	// idempotent retry (condition 1c): the publisher dedups on success, so a
	// repeat at the same authorized head retries the dropped check and
	// no-ops once it is live.
	//
	// THE PUBLISH BOUND (E64.26 / #3129). The re-post is stamped ONLY at the
	// run's OWN live pull-request head. Without it an operator carrying
	// write:stages could name any commit in the repository — including the head
	// of an unrelated PR — and have this run's recomputed check state stamped
	// there. Publication runs after the append and cannot change the edge.
	if adv.Verified {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelInfo,
			"vouch-commit: verified fast-forward vouch advanced the recorded head",
			vouchAdvanceLogAttrs(runID, sha, adv)...)
	} else {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"vouch-commit: vouch recorded membership-only; the recorded head did not advance",
			vouchAdvanceLogAttrs(runID, sha, adv)...)
	}
	resp := vouchCommitResponse{
		RunID:                   runID.String(),
		VouchedSHA:              sha,
		Reason:                  reason,
		RecordedHeadAdvanced:    adv.Verified,
		RecordedHeadAdvanceNote: adv.Note,
	}
	// ARM (a): no publisher wired (dev/CLI posture). Checked FIRST so this
	// posture keeps its documented silent, warning-free skip — resolving a live
	// PR head we would never publish to would newly warn on every dev vouch.
	// publishAuditCheckWithOptions already returns (false, nil) here.
	if s.auditCheckPublisher != nil {
		// Only a completed ledger-only proof can supply the publish bound.
		// A failed probe or a base proof requires a new observation AFTER
		// append, with its own deadline independent of the probe's.
		liveHead := adv.proof.LastPR.HeadSHA
		var headErr error
		if !adv.Verified || adv.proof.Base.Decision != "" {
			refresh, cancel := context.WithTimeout(r.Context(), vouchHeadAdvanceProbeTimeout)
			liveHead, headErr = s.vouchPublishHead(refresh, adv.lookup)
			if refresh.Err() != nil {
				headErr = errors.New("the pull request refresh expired or was cancelled")
			}
			cancel()
		}
		const skipped = "The vouch is recorded, but the fishhawk_audit_complete check was NOT re-posted. "
		switch {
		case r.Context().Err() != nil:
			resp.AuditCheckRepublishWarning = skipped + "The request ended before publication. Confirm the same authorized live head before retrying."
		case headErr != nil:
			resp.AuditCheckRepublishWarning = skipped + "The live pull-request head could not be resolved (" + headErr.Error() + "). Confirm the same authorized live head before retrying."
		case !shaEqualsHead(sha, liveHead):
			resp.AuditCheckRepublishWarning = skipped + "The vouched commit " + sha + " differs from the live pull-request head " + liveHead + ". Stop and review the head change before proceeding."
		default:
			republished, pubErr := s.recomputeAndPublishAuditCompleteAtHead(r.Context(), runID, sha)
			resp.AuditCheckRepublished = republished
			if pubErr != nil {
				resp.AuditCheckRepublishWarning = skipped + "Publication failed. Retry fishhawk_vouch_commit only after confirming the same authorized live head."
			}
		}
	}
	s.writeJSON(w, r, http.StatusOK, resp)
}

// Both inputs are full object IDs. Only operator input is ever trimmed.
func shaEqualsHead(vouched, liveHead string) bool {
	return strings.EqualFold(vouched, liveHead)
}

// Pin the installation, repository and PR number once for both proof
// snapshots and publication. A number in a query or fragment cannot select
// a different PR from the one named by the path.
type vouchPRLookup struct {
	target  vouchProofTarget
	failure vouchProofDecision
}

func (s *Server) vouchLookup(row *run.Run) vouchPRLookup {
	if row == nil || row.InstallationID == nil || *row.InstallationID == 0 {
		return vouchPRLookup{failure: vouchNoInstallation}
	}
	repo, err := parseRepoOwnerName(row.Repo)
	if err != nil {
		return vouchPRLookup{failure: vouchBadRepo}
	}
	number := parsePRNumberFromURL(row.PullRequestURL)
	// GitHub preserves repository case but ignores it for ledger and publish lookups.
	urlRepo, ok := vouchTrackedPRRepo(row.PullRequestURL, number)
	if !ok || !strings.EqualFold(urlRepo, row.Repo) {
		return vouchPRLookup{failure: vouchPRMismatch}
	}
	target := vouchProofTarget{Scope: forge.FromGitHubInstallationID(*row.InstallationID), Repo: repo, Number: number}
	if s.cfg.GitHub == nil {
		return vouchPRLookup{target: target, failure: vouchNoClient}
	}
	return vouchPRLookup{target: target}
}

func (s *Server) readVouchPR(ctx context.Context, target vouchProofTarget) (*forge.PullRequest, error) {
	return vouchPRResult(s.cfg.GitHub.GetPullRequest(ctx, target.Scope, target.Repo, target.Number))
}

// Only fixed resolution errors may appear in a publication warning.
func vouchPRResult(pr *forge.PullRequest, err error) (*forge.PullRequest, error) {
	if err != nil || pr == nil {
		return nil, errors.New("read live pull request head failed")
	}
	if strings.TrimSpace(pr.HeadSHA) == "" {
		return nil, errors.New("the pull request returned an empty head sha")
	}
	return pr, nil
}

// resolveVouchPublishHead is also the live-head bound for settlement (#5217).
func (s *Server) resolveVouchPublishHead(ctx context.Context, row *run.Run) (string, error) {
	return s.vouchPublishHead(ctx, s.vouchLookup(row))
}

func (s *Server) vouchPublishHead(ctx context.Context, lookup vouchPRLookup) (string, error) {
	if lookup.failure == vouchPRMismatch {
		return "", errors.New("run has no tracked pull request with a consistent identity")
	}
	if lookup.failure != "" {
		return "", errors.New(vouchReasons[lookup.failure])
	}
	pr, err := s.readVouchPR(ctx, lookup.target)
	if err != nil {
		return "", err
	}
	if !isDeployCommitSHA(pr.HeadSHA) {
		return "", errors.New("the pull request returned a malformed head sha")
	}
	return pr.HeadSHA, nil
}
