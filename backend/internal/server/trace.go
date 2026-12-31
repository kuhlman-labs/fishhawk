package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/approval"
	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	auditdb "github.com/kuhlman-labs/fishhawk/backend/internal/audit/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/budget"
	"github.com/kuhlman-labs/fishhawk/backend/internal/bundle"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concern"
	"github.com/kuhlman-labs/fishhawk/backend/internal/cost"
	"github.com/kuhlman-labs/fishhawk/backend/internal/decisionindex"
	"github.com/kuhlman-labs/fishhawk/backend/internal/fixupattempt"
	"github.com/kuhlman-labs/fishhawk/backend/internal/fixupobligation"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/issuecomment"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	"github.com/kuhlman-labs/fishhawk/backend/internal/policy"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
	"github.com/kuhlman-labs/fishhawk/backend/internal/prompt"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/scopeamendment"
	"github.com/kuhlman-labs/fishhawk/backend/internal/signing"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spendalert"
	"github.com/kuhlman-labs/fishhawk/backend/internal/stagepin"
	"github.com/kuhlman-labs/fishhawk/backend/internal/tracestore"
	"github.com/kuhlman-labs/fishhawk/backend/internal/unpricedmodel"
	"github.com/kuhlman-labs/fishhawk/backend/internal/wavecoverage"
	"github.com/kuhlman-labs/fishhawk/pricing"
)

// maxTraceBundleBytes mirrors the runner's bundle.MaxBundleBytes so
// the runner and backend agree on the gzipped payload ceiling. v0
// trace volumes are bounded by token budgets; this is the
// belt-and-suspenders cap that protects backend storage from a
// runaway agent.
const maxTraceBundleBytes = 64 * 1024 * 1024

// implementReviewGatingRejectReason is the category-B failure reason
// stamped on an implement stage when a gating agent implement-review
// (human==0) returns a reject verdict during the raw-trace upload
// (advanceStageAfterTrace). It is hoisted to a const so the
// /pull-request handler's dangling-PR-close detection (#877) keys off
// the same source of truth and cannot drift from the failure site.
const implementReviewGatingRejectReason = "implement_review_rejected: agent review verdict reject under gating authority"

// implementReviewGatingRejectPrefix is the stable prefix of
// implementReviewGatingRejectReason. handleShipPullRequest matches a
// failed stage's FailureReason on this prefix to recognize an
// already-failed gating reject and close the just-opened PR (#877).
const implementReviewGatingRejectPrefix = "implement_review_rejected"

// traceUploadResponse is the 202 body in docs/api/v0.openapi.yaml
// for `POST /v0/runs/{run_id}/trace`. Returns the (run, stage,
// variant, content_hash) tuple so the runner can confirm the
// backend stored the same bytes it sent and stash the hash for
// later cross-reference.
//
// StageState and StageFailureKind (#5535) tell the runner what this upload
// did to its stage: `running` means the stage is held for the runner's
// /pull-request report; `failed` with StageFailureKind trace_rejected means
// the backend refused the stage at trace time (the runner keeps its verify
// pin and does not push); `failed` with implement_review_rejected is the
// gating implement-review reject (the runner still pushes and the PR is
// closed, #877). Both are omitted when the stage does not belong to the URL's
// run, and, unless the bundle was refused, when it cannot be read.
//
// CROSS-MODULE WIRE CONTRACT: the json tags MUST stay byte-identical to
// runner/internal/upload.ShipResult. Pinned by the shared golden
// testdata/wire/trace_upload_response.json and the wirecontract
// trace_upload_response pair.
type traceUploadResponse struct {
	RunID            uuid.UUID `json:"run_id"`
	StageID          uuid.UUID `json:"stage_id"`
	Variant          string    `json:"variant"`
	ContentHash      string    `json:"content_hash"`
	StageState       string    `json:"stage_state,omitempty"`
	StageFailureKind string    `json:"stage_failure_kind,omitempty"`
}

// Closed stage_failure_kind values in the trace 202 body (#5535).
const (
	// traceFailureKindTraceRejected: the trace handler itself failed the
	// stage (bundle_unreadable, no_diff_captured, verify_infra_tempfail,
	// verify_gate_no_verdict, diff_coverage_not_measured or a backend
	// policy re-evaluation violation).
	traceFailureKindTraceRejected = "trace_rejected"
	// traceFailureKindImplementReviewRejected: a gating agent implement
	// review rejected the stage during the raw-trace upload (#877).
	traceFailureKindImplementReviewRejected = "implement_review_rejected"
)

// traceRejectedReasonPrefixes are the stored-reason prefixes of the six
// trace-time failure arms of handleShipTrace. traceStageFailureKind maps a
// failed stage whose reason starts with one of them to trace_rejected.
var traceRejectedReasonPrefixes = []string{
	bundleUnreadableReasonPrefix,
	noDiffCapturedTraceReasonPrefix,
	verifyInfraTempFailTraceReason,
	verifyGateNoVerdictTraceReasonPrefix,
	diffCoverageNotMeasuredTraceReasonPrefix,
	policyViolationsTraceReason,
}

// traceStageFailureKind classifies a FAILED stage's stored failure reason
// by prefix for the trace 202's stage_failure_kind (#5535 W1): one of the
// trace handler's six trace-time arms is trace_rejected, the #877 gating
// implement-review reject (implementReviewGatingRejectPrefix, the same key
// handleShipPullRequest's PR close matches) is implement_review_rejected,
// and anything else, a non-failed stage or a nil reason is "". The kind is
// a positive list, so an unclassified failure keeps the runner's existing
// push behaviour.
func traceStageFailureKind(stage *run.Stage) string {
	if stage == nil || stage.State != run.StageStateFailed || stage.FailureReason == nil {
		return ""
	}
	reason := *stage.FailureReason
	if strings.HasPrefix(reason, implementReviewGatingRejectPrefix) {
		return traceFailureKindImplementReviewRejected
	}
	for _, p := range traceRejectedReasonPrefixes {
		if strings.HasPrefix(reason, p) {
			return traceFailureKindTraceRejected
		}
	}
	return ""
}

// writeTraceAccepted writes the trace upload's 202 body. It re-reads the
// stage best-effort and reports stage_state and stage_failure_kind only
// when the lookup succeeds AND the stage belongs to the URL's run; a lookup
// error, a stage of another run or a nil RunRepo omits both (see #5587).
func (s *Server) writeTraceAccepted(w http.ResponseWriter, r *http.Request, runID, stageID uuid.UUID, variant tracestore.Variant, contentHash string) {
	resp := traceUploadResponse{
		RunID:       runID,
		StageID:     stageID,
		Variant:     string(variant),
		ContentHash: contentHash,
	}
	if s.cfg.RunRepo != nil {
		if stage, err := s.cfg.RunRepo.GetStage(r.Context(), stageID); err == nil && stage != nil && stage.RunID == runID {
			// The state of another attempt would tell this runner to push: recorded in the
			// pin, so that attemptWriter answers 409 instead.
			_ = stagepin.Check(r.Context(), stageID, stage.Attempt())
			resp.StageState = string(stage.State)
			resp.StageFailureKind = traceStageFailureKind(stage)
		}
	}
	s.writeJSON(w, r, http.StatusAccepted, resp)
}

// writeTraceRefused writes the 202 body of an upload whose bundle a trace-time
// arm refused: failed and trace_rejected, whatever state the stage has now. A
// fix-up recovery puts the stage back to its gate inside the same request, so
// the stage row can no longer tell the runner that this pass must not be
// pushed; nor can it when the transition to failed did not land. A stage
// positively read as another run's gets neither field, as in writeTraceAccepted.
func (s *Server) writeTraceRefused(w http.ResponseWriter, r *http.Request, runID, stageID uuid.UUID, variant tracestore.Variant, contentHash string) {
	resp := traceUploadResponse{
		RunID:            runID,
		StageID:          stageID,
		Variant:          string(variant),
		ContentHash:      contentHash,
		StageState:       string(run.StageStateFailed),
		StageFailureKind: traceFailureKindTraceRejected,
	}
	if stage, err := s.cfg.RunRepo.GetStage(r.Context(), stageID); err == nil && stage != nil {
		if stage.RunID != runID {
			resp.StageState, resp.StageFailureKind = "", ""
		}
		// As in writeTraceAccepted: after this answer the runner may still report a
		// failure, which must not reach the next attempt.
		_ = stagepin.Check(r.Context(), stageID, stage.Attempt())
	}
	s.writeJSON(w, r, http.StatusAccepted, resp)
}

// handleShipTrace implements POST /v0/runs/{run_id}/trace.
//
// Auth is the Ed25519 signature itself: the runner produced the
// signature with the per-run private key (issued by the
// signing-key endpoint); the backend looks up the stored public
// half and verifies. A forged or expired signature → 401, no
// audit log entry, no bundle stored.
//
// On success the handler writes a kind=trace_uploaded audit
// entry via AppendChained — the chain hash links the upload event
// to the run's prior audit history, so a tampered or replayed
// trace can't slip into an unrelated run's chain.
func (s *Server) handleShipTrace(w http.ResponseWriter, r *http.Request) {
	if missing := missingTraceUploadDeps(s.cfg); len(missing) > 0 {
		s.writeError(w, r, http.StatusServiceUnavailable, "trace_upload_unconfigured",
			traceUploadUnconfiguredMessage(missing),
			map[string]any{"reason": strings.Join(missing, ",")})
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

	variant := tracestore.Variant(r.URL.Query().Get("variant"))
	if !variant.Valid() {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"variant must be raw or redacted",
			map[string]any{"field": "variant", "got": string(variant)})
		return
	}

	sigHeader := r.Header.Get("X-Fishhawk-Signature")
	if sigHeader == "" {
		s.writeError(w, r, http.StatusUnauthorized, "signature_missing",
			"X-Fishhawk-Signature header is required", nil)
		return
	}
	signature, err := hex.DecodeString(sigHeader)
	if err != nil {
		s.writeError(w, r, http.StatusUnauthorized, "signature_invalid",
			"X-Fishhawk-Signature is not valid hex",
			map[string]any{"error": err.Error()})
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxTraceBundleBytes+1))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"could not read request body", map[string]any{"error": err.Error()})
		return
	}
	if len(body) > maxTraceBundleBytes {
		s.writeError(w, r, http.StatusRequestEntityTooLarge, "body_too_large",
			"trace bundle exceeds size cap",
			map[string]any{"limit_bytes": maxTraceBundleBytes})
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

	// Resolve the stage before any side effect (#5587): a holder of run A's
	// signing key must not store a trace, append audit/cost/isolation/
	// counterfactual records, or transition a stage belonging to run B. When
	// RunRepo is wired, a missing or foreign stage is refused with 404
	// stage_not_found, and an unexpected lookup error fails closed.
	var stage *run.Stage
	if s.cfg.RunRepo != nil {
		stage, err = s.cfg.RunRepo.GetStage(r.Context(), stageID)
		if err != nil {
			if errors.Is(err, run.ErrNotFound) {
				s.writeError(w, r, http.StatusNotFound, "stage_not_found",
					"stage does not exist",
					map[string]any{"stage_id": stageID.String()})
				return
			}
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"load stage failed", map[string]any{"error": err.Error()})
			return
		}
		if stage == nil || stage.RunID != runID {
			s.writeError(w, r, http.StatusNotFound, "stage_not_found",
				"stage does not belong to the supplied run",
				map[string]any{"stage_id": stageID.String(), "run_id": runID.String()})
			return
		}
		// A runner that was given up for lost can still send its trace after the
		// stage was reopened. It must not start, fail or finish the new attempt.
		pinned, pr, ok := s.pinTraceUpload(w, r, runID, stage, variant, body)
		if !ok {
			return
		}
		defer pinned.finish()
		w, r = pinned, pr
	}

	contentHash := sha256Hex(body)
	ref := tracestore.BundleRef{
		RunID:       runID,
		Variant:     variant,
		ContentHash: contentHash,
	}
	if err := s.cfg.TraceStore.Put(r.Context(), ref, bytes.NewReader(body)); err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"store trace bundle failed", map[string]any{"error": err.Error()})
		return
	}

	// Look up the run's recorded runner_kind so the audit payload
	// can attest it (ADR-022 / #388). The dispatcher / handleCreateRun
	// stamps this at run-create time; the trace handler reads and
	// records it. The runner never self-declares — its claim would
	// be unverifiable.
	//
	// Best-effort: when RunRepo isn't wired (legacy / minimal
	// config) or the lookup fails, omit the field from the audit
	// payload. Readers treat missing as legacy per ADR-022's
	// back-compat semantics (default `github_actions`). Surfacing
	// an honest "we don't know" beats stamping a default that
	// might be wrong.
	auditFields := map[string]any{
		"run_id":       runID.String(),
		"stage_id":     stageID.String(),
		"variant":      string(variant),
		"content_hash": contentHash,
		"size_bytes":   len(body),
	}
	var child bool
	if s.cfg.RunRepo != nil {
		if runRow, err := s.cfg.RunRepo.GetRun(r.Context(), runID); err == nil && runRow != nil {
			child = runRow.DecomposedFrom != nil
			if runRow.RunnerKind != "" {
				auditFields["runner_kind"] = runRow.RunnerKind
			}
		}
	}

	// runner_kind reconciliation (#1346 / ADR-045). The runner self-reports
	// its observed execution channel inside the SIGNED manifest; reconcile it
	// against the run's create-time hint and LOCK runner_kind on the first
	// report, closing the #1344 local-loop wedge. Best-effort: the trace is
	// already stored, so any error WARN-logs and never unwinds the upload.
	// Done BEFORE the trace_uploaded audit append so that entry attests the
	// reconciled (locked) kind; the runner_kind_resolved / runner_kind_mismatch
	// entries are chained AFTER trace_uploaded below.
	runnerKindRes := s.reconcileRunnerKind(r.Context(), runID, body)
	if runnerKindRes.Locked != "" {
		auditFields["runner_kind"] = runnerKindRes.Locked
	}

	// Manifest-reported provider (#5095). Additive: older readers ignore it, and
	// it is omitted unless the signed manifest names a known provider.
	if agent := traceManifestAgent(body); agent != "" {
		auditFields["agent"] = agent
	}

	// #5412: record the signed amendment_park_pending flag on trace_uploaded,
	// so the hold below is durable on the chain and /pull-request can bind the
	// held trace to the amendment_park report
	// (refuseReportOnHeldAmendmentParkTrace). Additive and omitted unless set.
	if m, err := bundle.ExtractManifest(body); err == nil && m.AmendmentParkPending {
		auditFields["amendment_park_pending"] = true
	}

	// Audit: append a chained entry tying the upload to this run's
	// prior history, with the plan hold decided under the row-lock on runs.
	// Refused like the check above when the stage was reopened since.
	upload, heldByPlan, err := s.appendTraceUploaded(r.Context(), runID, stageID, variant, tracePass(body, contentHash), auditFields)
	if err != nil {
		if planUploadOvertaken(r.Context(), stageID) {
			s.recordRefusedTraceCost(r.Context(), runID, stageID, variant, body)
		}
		// Bundle is already stored; failing here would leave us
		// with a stored bundle and no audit record. We surface
		// 500 so the runner retries (idempotent at the storage
		// layer) and the audit row eventually lands.
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"append audit entry failed", map[string]any{"error": err.Error()})
		return
	}

	if heldByPlan {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"trace upload: pass is held until the plan stage has succeeded; the trace is stored and the stage does not start",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("variant", string(variant)))
	}

	if child && variant == tracestore.VariantRedacted {
		s.recordChildPRUpload(r.Context(), stage, upload, contentHash, body)
	}

	// Emit the reconciliation guardrail audit (#1346 / ADR-045), chained
	// after trace_uploaded. Changed → runner_kind_resolved (the hint was
	// corrected); Mismatch → runner_kind_mismatch (a later report disagreed
	// with the already-locked kind). Best-effort: a failure WARN-logs.
	s.emitRunnerKindReconcileAudit(r.Context(), runID, stageID, runnerKindRes)

	// Cost rollup (#649). Compute the estimated cost of this bundle's
	// model usage from the SIGNED manifest's token counts (not from a
	// runner-emitted span — a tampered/dropped span can't corrupt the
	// ledger), write a cost_recorded audit entry, and accumulate the
	// per-run total. Best-effort: the trace is already stored + audited,
	// so a manifest-parse / audit-write / rollup failure logs at WARN
	// and never unwinds the upload.
	//
	// Gate on the raw variant so cost is recorded exactly once per stage
	// bundle (#678). The runner POSTs both the raw and the redacted
	// variant of the same bundle with identical signed manifest token
	// counts; recording on every variant double-counted the cost (2x).
	// Raw is the first/authoritative upload and is always shipped in v0
	// (tracestore always stores raw; only its exposure is restricted —
	// see the get-stage-trace handler), so gating on raw records the cost
	// on the bundle's canonical upload.
	if variant == tracestore.VariantRaw {
		s.recordCost(r.Context(), runID, stageID, body)

		// Gate isolation record (E51.2 / #2135). INSIDE the raw guard (once per
		// stage bundle, like cost) and BEFORE the budget short-circuits and the
		// agent-failed branch below, so a refused or red gate's isolation path
		// is on the chain before the stage is failed. Best-effort; absent
		// evidence appends nothing.
		s.recordGateIsolation(r.Context(), runID, stageID, contentHash, body)

		// Demand-source record (ADR-161 D6 / #5996). Same placement and
		// rationale as the isolation record: once per stage bundle, from the
		// runner-signed gate_evidence, with an unreported entry for every
		// registered runner field the runner did not report. Best-effort;
		// nothing to record appends nothing.
		s.recordDemandSources(r.Context(), runID, stageID, contentHash, body)

		// Absorbed outside-only verify flake (#4229). Same placement and
		// rationale as the isolation record: once per stage bundle, from the
		// runner-signed gate_evidence. Best-effort; absent evidence appends
		// nothing.
		s.recordVerifyFlakeAbsorbed(r.Context(), runID, stageID, contentHash, body)

		// Runner-observed counterfactuals (E85.3 / #4143). Same placement and
		// rationale as the isolation record: once per stage bundle, on the chain
		// before any stage failure. A GREEN observation raises a server_check
		// control_unpinned concern. Best-effort; absent evidence appends nothing.
		s.recordCounterfactualObservations(r.Context(), runID, stageID, contentHash, body)

		// Per-run budget tripwire (ADR-030 / #653). After the bundle's cost
		// is rolled into the run total, check it against the operator's
		// per-run ceilings. On breach the run is HALTED (cancelled) and we
		// short-circuit here so the stage-advancement block below never runs
		// — no further stage is dispatched for a run the system has stopped.
		if s.checkRunBudget(r.Context(), runID, stageID) {
			s.writeTraceAccepted(w, r, runID, stageID, variant, contentHash)
			return
		}

		// Per-stage budget tripwire (E48.55 / #2328). INSIDE the raw guard,
		// AFTER the run-budget short-circuit: the runner POSTs a raw AND a
		// redacted variant of the same bundle with identical signed token
		// counts (#678), so evaluating outside this guard would re-sum on the
		// redacted POST and can fire a spurious breach. On a BLOCKING breach the
		// run is HALTED (cancelled) and we short-circuit here so no further
		// stage is dispatched; an ADVISORY breach audits and returns false, so
		// the stage advances normally.
		if s.checkStageBudget(r.Context(), runID, stageID) {
			s.writeTraceAccepted(w, r, runID, stageID, variant, contentHash)
			return
		}
	}

	// Advance the stage so the approval handler can act on it.
	// The state machine requires dispatched → running →
	// awaiting_approval; we walk both transitions here because
	// the runner's trace upload IS the "started executing"
	// signal in v0 (the runner doesn't separately check in).
	//
	// v0 hardcodes every agent stage as gated (per MVP_SPEC
	// §4.2's example); the gateless case (running → succeeded
	// directly) lands when the workflow spec carries a
	// per-stage `gates: []` signal.
	//
	// We only attempt transitions when the RunRepo is wired —
	// trace upload doesn't strictly require it (signing +
	// tracestore are the load-bearing deps), so a deployment
	// that's not yet on Postgres still accepts uploads.
	//
	// Failures here are logged but don't unwind the upload: the
	// trace is already stored + audited; a stuck stage is
	// surface-able via GET /v0/runs/{id}/stages and recoverable
	// via a follow-up call once the orchestrator wraps this.

	// Plan hold: a stage that waits behind an unfinished plan stage does not
	// start. The bundle, its cost and its evidence are recorded above.
	if heldByPlan {
		s.writeTraceRefused(w, r, runID, stageID, variant, contentHash)
		return
	}

	// Re-evaluate policy on the diff carried in the bundle. The
	// runner already evaluated client-side; the backend's verdict
	// is the auditable source of truth (per MVP_SPEC §4.4 +
	// E3.13). On violations the stage transitions to failed-B
	// instead of awaiting_approval.
	// Read the manifest's agent_failed signal (E8.5). When the
	// runner stamped a category-A failure, fail the stage as A and
	// skip both the policy re-evaluation (no plan exists yet, by
	// definition) and the awaiting_approval path (no plan to
	// review). Best-effort: a missing or unparsable manifest falls
	// through to the existing policy + advance flow rather than
	// 500ing the upload — the bundle is already stored, the audit
	// row is already written, and a stuck stage is recoverable.
	if s.cfg.RunRepo != nil {
		if manifest, err := bundle.ExtractManifest(body); err == nil && manifest.AgentFailed {
			reason := manifest.AgentFailureReason
			if reason == "" {
				reason = "agent invocation failed (no reason supplied)"
			}
			// #5412: a runner-stamped agent_failure_category "C" (a
			// scope-amendment wait-expired pass that could not park) fails the
			// stage category C, retryable, for an empty or a non-empty diff
			// alike. Every other value, including "", keeps today's category A.
			if manifest.AgentFailureCategory == agentFailureCategoryC {
				s.failStageCategoryC(r, runID, stageID, reason, body)
				s.writeTraceAccepted(w, r, runID, stageID, variant, contentHash)
				return
			}
			if _, err := run.FailStage(r.Context(), s.cfg.RunRepo, stageID, run.FailureA, reason); err != nil {
				// #968: FailStage rejecting the transition means this is a
				// duplicate/stale failure report (e.g. the stage was already
				// recovered by fix-up recovery). A report that transitioned
				// nothing must not advance the run — doing so once routed a
				// run with its review gate still open to completeRun and
				// stamped it succeeded.
				s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
					"trace upload: transition to failed-A failed",
					slog.String("run_id", runID.String()),
					slog.String("stage_id", stageID.String()),
					slog.String("error", err.Error()))
				s.writeTraceAccepted(w, r, runID, stageID, variant, contentHash)
				return
			}
			// Advance so the orchestrator walks the run to its
			// terminal state — without this the run stays in
			// pending forever once a stage fails. Best-effort:
			// the audit row for the failed stage is the canonical
			// signal; a stuck run is recoverable.
			s.advanceAfterFailure(r, runID, stageID)
			// Best-effort: emit runtime calibration for implement
			// stages that failed agent-side. Errors logged at WARN
			// and do not unwind the upload.
			s.emitRuntimeObserved(r.Context(), runID, stageID, body, "failed")
			s.writeTraceAccepted(w, r, runID, stageID, variant, contentHash)
			return
		}
	}

	// #5412: a park-bound implement stage's flagged trace is HELD at running.
	// This sits ahead of the policy re-evaluation below (which would append
	// policy rows and could fail the stage B) and of advanceStageAfterTrace
	// (implement review, terminal transition). By here the trace is stored,
	// trace_uploaded is chained (carrying amendment_park_pending) and the
	// raw-guarded cost, gate-isolation and budget block has run. An unreadable
	// manifest or a stage positively read as non-implement falls through to
	// today's paths; a failed stage lookup HOLDS (fail closed).
	if s.cfg.RunRepo != nil && s.holdTraceForAmendmentPark(r, runID, stageID, body) {
		s.writeTraceAccepted(w, r, runID, stageID, variant, contentHash)
		return
	}

	// #5535: decide bundle readability ONCE, from the bundle bytes alone,
	// before any repository lookup that can flap. reEvaluatePolicy returns
	// early on a GetStage/GetRun error, so deriving the decision only from
	// its result would let a flapping lookup route an unreadable bundle to
	// the no-violations advance below. Both are the same
	// bundleUnreadableError (a manifest or diff read error).
	var (
		violations    []policy.Violation
		unreadableErr error
	)
	if s.cfg.RunRepo != nil {
		unreadableErr = bundleUnreadableError(body)
		var policyErr error
		violations, policyErr = s.reEvaluatePolicy(r, runID, stageID, body)
		if unreadableErr == nil {
			unreadableErr = policyErr
		}
	}
	if s.cfg.RunRepo != nil {
		switch {
		case unreadableErr != nil && s.failUnreadableImplementBundle(r, runID, stageID, unreadableErr, body):
			// #5535: an implement stage whose bundle could not be read has
			// an undeterminable diff, review and policy verdict. It is
			// failed retryable category C (or left alone when the stage is
			// unknown or already failed) instead of being advanced as a
			// no-changes pass. A non-implement stage falls through to the
			// arms below unchanged; only its policy verdict changed.
		case len(violations) == 0:
			// A gating review round shutdown stopped, or a prior process lost,
			// decides nothing: answer that instead of the ordinary 202.
			if s.advanceStageAfterTrace(r, runID, stageID, variant, body) {
				s.writeReviewRoundInterrupted(w, r, runID, stageID, "implement")
				return
			}
			s.writeTraceAccepted(w, r, runID, stageID, variant, contentHash)
			return
		case s.noDiffCaptured(r.Context(), stageID, body, violations):
			// #691/#692: an implement stage whose bundle carries a
			// present-but-empty diff is a staging/capture miss, not a
			// genuine constraint breach. Route it to retryable
			// category-C so the existing failed → pending retry path
			// gives operators an escape hatch rather than dooming the
			// stage (and any fan-out parent) on an un-redrivable B.
			s.failStageCategoryC(r, runID, stageID, noDiffCapturedTraceReason, body)
		case s.verifyInfraTempFailOnly(r.Context(), stageID, body, violations):
			// #5264: the committed-tree verify's only failing commands
			// exited 75 (EX_TEMPFAIL, ADR-102 / #4022), so the change
			// was never judged, and that verification_reported
			// violation is the SOLE violation. Route it to retryable
			// category C so the orchestrator parks the run
			// retry-eligible instead of failing it on a B.
			s.failStageCategoryC(r, runID, stageID, verifyInfraTempFailTraceReason, body)
		case s.verifyGateNoVerdictOnly(r.Context(), stageID, body, violations):
			// #5812: every non-passing committed-tree verify run declares
			// a closed-set runner no_verdict disposition (the gate never
			// executed, its deadline killed it or it could not take the
			// verify lock), no executed red exists for the same head or
			// tree, and that verification_reported violation is the SOLE
			// violation. The change was never judged, so route it to
			// retryable category C, matching the runner's own category C.
			s.failStageCategoryC(r, runID, stageID, verifyGateNoVerdictTraceReason(declaredVerifyNoVerdict(body)), body)
		case s.diffCoverageNotMeasuredOnly(r.Context(), stageID, body, violations):
			// #5807 (ADR-102 A2): the runner declared the diff-coverage
			// measurement not_measured because the container runtime
			// attested its gate container was OOM-killed, the verification
			// signal is not failed, and every violation is the diff_coverage
			// one. Coverage was never measured, so route it to retryable
			// category C. checkDiffCoverage itself stays fail-closed: the
			// policy_evaluated row still lists the violation.
			s.failStageCategoryC(r, runID, stageID, diffCoverageNotMeasuredTraceReason, body)
		default:
			s.failStageCategoryB(r, runID, stageID, policyViolationsTraceReason, body)
		}
	}

	if s.cfg.RunRepo != nil {
		// Every arm above except the clean one refused the bundle.
		s.writeTraceRefused(w, r, runID, stageID, variant, contentHash)
		return
	}
	s.writeTraceAccepted(w, r, runID, stageID, variant, contentHash)
}

// recordRefusedTraceCost counts what the runner of a refused trace has spent. The
// money is gone whatever becomes of the trace, and the run's budget must see it.
func (s *Server) recordRefusedTraceCost(ctx context.Context, runID, stageID uuid.UUID, variant tracestore.Variant, body []byte) {
	if variant == tracestore.VariantRaw {
		s.recordCost(context.WithoutCancel(ctx), runID, stageID, body)
	}
}

// tracePass identifies the pass a bundle belongs to: the time in its manifest,
// which the runner sets once for the raw and the redacted variant. A manifest
// without a time is recognised by its content only, so just a repeat matches.
func tracePass(body []byte, contentHash string) string {
	if manifest, err := bundle.PeekManifest(body); err == nil && manifest.GeneratedAt != "" {
		return manifest.GeneratedAt
	}
	return contentHash
}

// appendTraceUploaded records the upload and decides, once for each pass, whether
// the plan hold refuses it: the first entry of a pass decides for all its
// uploads, also when the plan stage succeeds in between. Without that the
// redacted trace would finish a stage whose review is only started by the raw
// one. On a stage with a refused pass, a redacted trace that matches no earlier
// upload is refused as well: its raw trace was not accepted.
//
// The entries are read under the row-lock on runs that the append takes, so two
// overlapping uploads of a pass get one decision and can't fork the chain.
// Repositories without that capability (in-memory fakes) read first.
func (s *Server) appendTraceUploaded(ctx context.Context, runID, stageID uuid.UUID, variant tracestore.Variant, pass string, fields map[string]any) (*audit.Entry, bool, error) {
	held, decided := false, false
	if s.cfg.RunRepo != nil {
		held, decided = s.traceHeldByPlan(ctx, runID, stageID)
	}
	stamp := func(ctx context.Context, read audit.ChainReader) (json.RawMessage, error) {
		entries, err := read.ListForRunByCategory(ctx, runID, "trace_uploaded")
		if err != nil {
			return nil, err
		}
		known, anyHeld := false, false
		for _, e := range entries {
			var p struct {
				HeldByPlan bool   `json:"held_by_plan"`
				Pass       string `json:"pass"`
			}
			if e.StageID == nil || *e.StageID != stageID || json.Unmarshal(e.Payload, &p) != nil {
				continue
			}
			anyHeld = anyHeld || p.HeldByPlan
			if p.Pass == pass && !known {
				known, held = true, p.HeldByPlan
			}
		}
		if !known && anyHeld && variant == tracestore.VariantRedacted {
			held = true
		}
		// A pass that could not be decided is not recorded as one, so that its next
		// upload is decided anew.
		if known || held || decided {
			fields["pass"] = pass
		}
		if held {
			fields["held_by_plan"] = true
		}
		return json.Marshal(fields)
	}
	systemKind := audit.ActorKind("system")
	p := forCurrentAttempt(ctx, audit.ChainAppendParams{RunID: runID, StageID: &stageID, Timestamp: time.Now().UTC(), Category: "trace_uploaded", ActorKind: &systemKind})
	if atomic, ok := s.cfg.AuditRepo.(audit.GuardedStampAppender); ok {
		e, err := atomic.AppendChainedGuardedStamped(ctx, p, stamp)
		return e, held, err
	}
	var err error
	if p.Payload, err = stamp(ctx, s.cfg.AuditRepo); err != nil {
		return nil, false, err
	}
	e, err := s.cfg.AuditRepo.AppendChained(ctx, p)
	return e, held, err
}

// traceHeldByPlan reports whether the stage has not started and a plan stage
// before it has not succeeded. Only a plan that has succeeded, which is final, or
// a stage without one clears a pass for good. Every other answer reports decided
// false: a failed read, where the repository refuses the start on its own
// (run.PlanNotSucceededError), and a stage that has ended or moved on although its
// plan is unfinished, which a retry can put back to waiting.
func (s *Server) traceHeldByPlan(ctx context.Context, runID, stageID uuid.UUID) (held, decided bool) {
	stage, err := s.cfg.RunRepo.GetStage(ctx, stageID)
	if err != nil || stage == nil {
		return false, false
	}
	stages, err := s.cfg.RunRepo.ListStagesForRun(ctx, runID)
	if err != nil {
		return false, false
	}
	if orchestrator.PlanAheadNotSucceeded(stages, stage) == nil {
		return false, true
	}
	held = stage.State == run.StageStatePending || stage.State == run.StageStateAwaitingHostDispatch
	return held, held
}

// agentFailureCategoryC is the signed manifest's agent_failure_category value
// that fails an agent_failed stage category C instead of A (#5412).
const agentFailureCategoryC = "C"

// holdTraceForAmendmentPark is the #5412 trace hold arm. When the signed
// manifest reads amendment_park_pending it reports true and the caller answers
// 202 with nothing further: no policy re-evaluation, no implement review, no
// transition past running and no runtime-observed emit, so the runner's
// amendment_park report finds the stage running.
//
// Once the flag is read it FAILS CLOSED: a failed stage lookup (or a nil stage)
// holds too, logging WARN, because the runner skipped every committed gate on
// this pass and a flapping lookup must never route the bundle to the policy and
// advance paths (the #5535 hazard). Only a stage positively read as
// non-implement, or an unreadable manifest, reports false and the caller's
// existing paths run.
//
// The ONLY transition it makes is the liveness walk pending -> dispatched ->
// running or dispatched -> running, and only while the stage's current episode
// carries no amendment park (amendmentParkEpisode; approval condition 3). A
// running stage (the normal path: the prompt fetch already flipped it), an
// awaiting_scope_decision park, a resumed stage before or after the resume's
// re-dispatch, and every other state are left untouched, so a redelivered
// flagged bundle never re-opens or moves a parked or resumed stage.
func (s *Server) holdTraceForAmendmentPark(r *http.Request, runID, stageID uuid.UUID, body []byte) bool {
	manifest, err := bundle.ExtractManifest(body)
	if err != nil || !manifest.AmendmentParkPending {
		return false
	}
	stage, err := s.cfg.RunRepo.GetStage(r.Context(), stageID)
	if err != nil || stage == nil {
		detail := "nil stage"
		if err != nil {
			detail = err.Error()
		}
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"trace upload: get stage for the amendment park hold failed; holding the stage where it is",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", detail))
		return true
	}
	if stage.Type != run.StageTypeImplement {
		return false
	}
	attrs := []slog.Attr{
		slog.String("run_id", runID.String()),
		slog.String("stage_id", stageID.String()),
		slog.String("stage_state", string(stage.State)),
	}
	if stage.State == run.StageStatePending || stage.State == run.StageStateDispatched {
		parked, perr := s.amendmentParkEpisode(r.Context(), runID, stage, nil)
		switch {
		case perr != nil:
			// Fail toward not moving the stage: the park report (or the
			// held-stage backstop) settles it.
			s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
				"trace upload: read amendment park entries failed; holding the stage where it is",
				append(attrs, slog.String("error", perr.Error()))...)
		case parked:
			// A resumed stage awaiting (or just given) its re-dispatch: a
			// redelivered flagged bundle of the parked attempt must not move it.
		default:
			s.walkStageToRunningForPark(r, runID, stage)
		}
	}
	s.cfg.Logger.LogAttrs(r.Context(), slog.LevelInfo, "trace_held_for_amendment_park", attrs...)
	return true
}

// walkStageToRunningForPark brings a pending or dispatched implement stage to
// running so the amendment_park CAS (running only) can win. Best-effort: a
// failed step logs WARN and leaves the stage where it is.
func (s *Server) walkStageToRunningForPark(r *http.Request, runID uuid.UUID, stage *run.Stage) {
	steps := []run.StageState{run.StageStateRunning}
	if stage.State == run.StageStatePending {
		steps = []run.StageState{run.StageStateDispatched, run.StageStateRunning}
	}
	for _, to := range steps {
		if _, err := s.cfg.RunRepo.TransitionStage(r.Context(), stage.ID, to, nil); err != nil {
			s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
				"trace upload: amendment park hold transition failed",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stage.ID.String()),
				slog.String("to", string(to)),
				slog.String("error", err.Error()))
			return
		}
	}
}

// advanceStageAfterTrace walks the stage out of `dispatched`. The
// terminal target depends on the stage's spec:
//
//   - RequiresApproval = true  → dispatched → running → awaiting_approval
//   - RequiresApproval = false → dispatched → running → succeeded; orchestrator picks it up
//
// Each step is idempotent (the state machine allows same-state
// re-application), so a redelivered trace upload or a parallel
// transition path doesn't fault. Errors at any step log but don't
// unwind: the trace is already stored + audited, and the stage's
// state is recoverable via GET /v0/runs/{id}/stages.
//
// bundleBytes is passed through for runtime calibration emit after
// the terminal transition.
//
// It returns true only when a gating implement-review round was interrupted: the
// stage has not moved and the caller answers review_round_interrupted (ADR-140
// (#5047) D8). Every other return is false.
func (s *Server) advanceStageAfterTrace(r *http.Request, runID, stageID uuid.UUID, variant tracestore.Variant, bundleBytes []byte) bool {
	stage, err := s.cfg.RunRepo.GetStage(r.Context(), stageID)
	if err != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"trace upload: get stage for transition failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()),
		)
		return false
	}

	// A legacy trace can arrive after the push report restored implement.
	// Never transition it back to running or review its temporary verify SHA.
	if stage.Type == run.StageTypeImplement && stage.State == run.StageStateSucceeded && variant == tracestore.VariantRaw {
		if m, err := bundle.ExtractManifest(bundleBytes); err == nil && !m.PushFixup && bundleUnreadableError(bundleBytes) == nil {
			s.firstRepairTrace(r.Context(), runID, stageID, bundleBytes)
		}
		return false
	}

	// Local-runner runs skip the GHA dispatcher's
	// pending → dispatched step (there's no workflow_dispatch fire
	// to gate on), so the stage arrives here in `pending`. Walk it
	// through dispatched first so the rest of the chain — which
	// the state machine forbids from pending — stays uniform.
	if stage.State == run.StageStatePending {
		if _, err := s.cfg.RunRepo.TransitionStage(r.Context(), stageID,
			run.StageStateDispatched, nil); err != nil {
			s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
				"trace upload: transition to dispatched failed",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
				slog.String("error", err.Error()),
			)
			return false
		}
	}

	if _, err := s.cfg.RunRepo.TransitionStage(r.Context(), stageID,
		run.StageStateRunning, nil); err != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"trace upload: transition to running failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()),
		)
		return false
	}

	// Implement-review hook (ADR-027 impl 2/2). After the diff has
	// landed (the bundle carries it) and the stage is running, but
	// BEFORE the terminal awaiting_approval/succeeded transition, spawn
	// implement-review agent(s) when this is an implement stage with
	// reviewers.agent>0. A gating reject (human==0) fails the stage as
	// category-B and returns here, so the terminal transition below is
	// blocked by the state machine — mirroring runPlanReviews' contract.
	//
	// Guarded on stage.Type so the default trace path is byte-identical
	// for every non-implement stage; runImplementReviews itself
	// short-circuits when reviewers.agent==0, so reviewer-less implement
	// runs are unaffected too.
	//
	// Gate on the raw variant so the review is dispatched exactly once per
	// stage bundle (#793). The runner POSTs both the raw and the redacted
	// variant of the same bundle, and a push_and_open_pr implement stage
	// stays in `running` across both uploads (the terminal transition is
	// deferred to the /pull-request report), so advanceStageAfterTrace
	// re-enters this block on the redacted upload too — dispatching a SECOND
	// implement review (2x cost, divergent verdicts, and #777's
	// review_action_hint over-firing on the stale first verdict). Gating on
	// raw mirrors the recordCost #678 gate above (trace.go ~line 218): raw is
	// the first/authoritative upload. A push_fixup manifest defers review
	// to the report (#2884). Older bundles may still dispatch here, with
	// #1957 dedup at the push and #1932 coverage on a trace-time miss.
	// Before a parent's first round the legacy path also needs push proof.
	if stage.Type == run.StageTypeImplement && variant == tracestore.VariantRaw {
		// Control 2 (#2884): SKIP the trace-time implement re-review for a
		// fix-up re-dispatch. A fix-up ships its trace BEFORE the push (the #794
		// forward gate), so the only head available here is the throwaway
		// `fishhawk verify wip` verify sha (bundle.ExtractHeadSHA) — a sha that
		// may never reach the branch. Dispatching from it certified fixes
		// against an orphan on run 8ae65577. Fix-up re-reviews are consolidated
		// onto the fixup_pushed /pull-request report (maybeBackstopFixupReReview),
		// which sources its diff from ComparePatch(base, pushedHead) — the commit
		// the PR will merge. A manifest READ error is an unreadable bundle
		// (#5535) and skips the review with a WARN below. This skip
		// falls through to the fixupPushGated deferral below, which keeps the
		// stage in `running` for the push report to drive terminally.
		manifest, merr := bundle.ExtractManifest(bundleBytes)
		if merr == nil && manifest.PushFixup {
			s.cfg.Logger.LogAttrs(r.Context(), slog.LevelInfo,
				"trace upload: fix-up implement re-review deferred to the push report (#2884)",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
			)
		} else if uerr := bundleUnreadableError(bundleBytes); uerr != nil {
			// #5535: an unreadable bundle (manifest or diff) skips the
			// review. Say so: a silently skipped review is how an unreadable
			// bundle once advanced with no review at all. The trace
			// handler's bundle_unreadable arm fails an implement stage
			// before this hook; reaching it means that arm could not.
			s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
				"trace upload: implement review skipped — bundle unreadable (#5535)",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
				slog.String("error", bundleErrDetail(uerr)),
			)
		} else if diff, derr := bundle.ExtractDiff(bundleBytes); derr == nil {
			// Check only when the raw hook would review a diff. A legacy
			// repair without push_fixup must not dispatch a WIP review.
			consumed, unclassified := s.firstRepairTrace(r.Context(), runID, stageID, bundleBytes)
			if consumed {
				return false
			}
			// Surface runner-reported scope_drift to the reviewer so an
			// operator-staged required file in a drifted path is not
			// false-rejected as missing (#695). Best-effort: an extraction
			// error logs at WARN and falls back to nil drift — never blocks
			// the review (the standing anti-false-reject rule in the prompt
			// degrades gracefully when the list is empty).
			scopeDrift, sderr := bundle.ExtractScopeDrift(bundleBytes)
			if sderr != nil {
				s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
					"trace upload: extract scope drift failed — proceeding with no drift list",
					slog.String("run_id", runID.String()),
					slog.String("stage_id", stageID.String()),
					slog.String("error", sderr.Error()),
				)
				scopeDrift = nil
			}
			// Reconcile the PRE-fold scope_drift snapshot against the runner's
			// authoritative per-commit fold record (#1317). When the implement
			// stage folds an operator-approved mid-stage scope amendment, the
			// runner emits scope_drift for the amendment path BEFORE folding it,
			// then later folds it into the pushed HEAD — leaving the drift
			// snapshot stale. The scope_amendments_folded event carries EXACTLY
			// the paths the runner folded for this commit, so subtracting it
			// from the review-presentation surfaces stops the reviewer (and
			// operator agents) reading a landed path as drift-excluded.
			//
			// DELIBERATE Option-A scope (operator decision, #1317): we reconcile
			// ONLY at the REVIEW-presentation surfaces (this Trigger.ScopeDrift
			// list and the gate-evidence ScopeFacts below). The raw scope_drift
			// bundle event / audit entry is intentionally left as the historical
			// PRE-fold record — it is an event log, not a current-state claim.
			//
			// The subtract set is sourced ONLY from the fold record (never from
			// amendment intent), so an approved-but-NOT-folded path is never in
			// the event and stays as real drift — real drift is never hidden.
			// Best-effort, mirroring the ExtractScopeDrift degrade: an extraction
			// error WARN-logs and subtracts nothing, so the review still proceeds.
			folded, fierr := bundle.ExtractScopeAmendmentsFolded(bundleBytes)
			if fierr != nil {
				s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
					"trace upload: extract scope amendments folded failed — proceeding with no fold subtraction",
					slog.String("run_id", runID.String()),
					slog.String("stage_id", stageID.String()),
					slog.String("error", fierr.Error()),
				)
				folded = nil
			}
			scopeDrift = subtractPaths(scopeDrift, folded)
			// Extract the bundle's verify_run head_sha as the #797 dedup key
			// threaded into runImplementReviews. Best-effort: ErrNoHeadSHA
			// (the no-verify / head_sha-less case) leaves headSHA empty
			// without a WARN (the ordinary case); any other error WARN-logs
			// and also degrades to an empty key. An empty key never blocks —
			// the guard fails open and dedup falls back to the retained
			// raw-variant gate (the redacted double is still prevented).
			headSHA, hserr := bundle.ExtractHeadSHA(bundleBytes)
			if hserr != nil {
				if !errors.Is(hserr, bundle.ErrNoHeadSHA) {
					s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
						"trace upload: extract head_sha failed — proceeding with no dedup key",
						slog.String("run_id", runID.String()),
						slog.String("stage_id", stageID.String()),
						slog.String("error", hserr.Error()),
					)
				}
				headSHA = ""
			}
			// The round's reviewed identity (#3655, #3665): the authoritative
			// (LAST) verify_run's tree_sha AND its change_id, read as ONE pair
			// from that same event so they can never describe two different
			// gated commits, and recorded on implement_review_started so the
			// success PR ship can compare the CHANGE it pushed against the
			// change this round judged. Fail-open exactly like head_sha:
			// ErrNoVerifyTreeSHA (no gate ran, older runner) stays silent, any
			// other error WARN-logs, and both degrade BOTH values to "" — an
			// unreadable identity never suppresses the review dispatch, it only
			// disables the mismatch check for the round.
			treeSHA, changeID, tserr := bundle.ExtractVerifyIdentity(bundleBytes)
			if tserr != nil {
				if !errors.Is(tserr, bundle.ErrNoVerifyTreeSHA) {
					s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
						"trace upload: extract verify tree_sha failed — proceeding with no reviewed-tree identity",
						slog.String("run_id", runID.String()),
						slog.String("stage_id", stageID.String()),
						slog.String("error", tserr.Error()),
					)
				}
				treeSHA = ""
				changeID = ""
			}
			// Extract the runner's digested gate results (#963) so the
			// reviewer sees machine-verified build/test/scope truth with
			// outrank guidance instead of assuming gates passed. Best-effort
			// with the same degradation contract as ExtractScopeDrift:
			// ErrNoGateEvidence (older bundles, no gate ran) stays silent —
			// the ordinary case — while any other error WARN-logs; both
			// degrade to nil, which omits the prompt section and never
			// blocks the review.
			var gateEvidence *prompt.GateEvidence
			if ev, geerr := bundle.ExtractGateEvidence(bundleBytes); geerr == nil {
				gateEvidence = gateEvidenceForReview(ev, folded)
			} else if !errors.Is(geerr, bundle.ErrNoGateEvidence) {
				s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
					"trace upload: extract gate evidence failed — proceeding with no evidence",
					slog.String("run_id", runID.String()),
					slog.String("stage_id", stageID.String()),
					slog.String("error", geerr.Error()),
				)
			}
			// The round source (#4077): a trace round's diff is THIS stage's
			// uploaded bundle, so a restart-orphaned round is re-dispatched from
			// the stored bundle. Only the review call carries it.
			//
			// The round's reviewed head (ADR-117 A1.7) is the AUTHORITATIVE
			// verify_run's head_sha — the same event the identity above came
			// from — never the #797 dedup head_sha (the FIRST verify head).
			// Fail-open like the identity: ErrNoVerifyTreeSHA stays silent, any
			// other error WARN-logs, and both degrade to "", which records the
			// round's reviewed_head as head_unknown rather than blocking it.
			verifyHead, vherr := bundle.ExtractVerifyHead(bundleBytes)
			if vherr != nil {
				if !errors.Is(vherr, bundle.ErrNoVerifyTreeSHA) {
					s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
						"trace upload: extract verify head failed — proceeding with an unknown reviewed head",
						slog.String("run_id", runID.String()),
						slog.String("stage_id", stageID.String()),
						slog.String("error", vherr.Error()),
					)
				}
				verifyHead = ""
			}
			reviewCtx := withReviewRoundSource(r.Context(), reviewRoundSource{Origin: reviewRoundOriginTrace, HeadSHA: verifyHead})
			if unclassified {
				reviewCtx = context.WithValue(reviewCtx, unclassifiedTraceKey{}, true)
			}
			// The returned reason is the gating failure (#3913): a reject
			// verdict, a document-injection failure, or an escalation-attached
			// persona that could not run — each under the
			// implement_review_rejected prefix #877's PR close keys on.
			reviewOutcome := s.runImplementReviewsForTree(reviewCtx, runID, stageID, diff, scopeDrift, headSHA, treeSHA, changeID, gateEvidence)
			// A stopped or lost gating round decides nothing: no FailStage, no
			// runtime calibration and no terminal transition.
			if reviewOutcome.interrupted {
				return true
			}
			if reason := reviewOutcome.blockReason; reason != "" {
				cat := run.FailureB
				if _, ferr := run.FailStage(r.Context(), s.cfg.RunRepo, stageID, cat, reason); ferr != nil {
					// #968: a failure report FailStage rejected (duplicate /
					// already-recovered stage) must not advance the run.
					s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
						"trace upload: transition to failed-B after implement-review gating reject failed",
						slog.String("run_id", runID.String()),
						slog.String("stage_id", stageID.String()),
						slog.String("error", ferr.Error()),
					)
					return false
				}
				s.advanceAfterFailure(r, runID, stageID)
				s.emitRuntimeObserved(r.Context(), runID, stageID, bundleBytes, "failed")
				return false
			}
		}
	}

	// Plan-stage advancement gate (#603). A plan stage's terminal
	// transition (→ awaiting_approval, or → succeeded for a gateless
	// stage) is driven by a valid standard_v1 plan artifact landing via
	// the plan-upload handler, not by trace upload alone. The runner
	// ships both trace variants before the plan, so at trace-upload time
	// a plan stage has no plan artifact yet — leave it in running and let
	// handleShipPlan drive the terminal transition once the plan
	// validates. Without this a gated plan stage would reach
	// awaiting_approval with nothing to review when the later plan-ship
	// fails validation, and get_plan would return no_plan_yet.
	//
	// Non-plan stages (implement/review) advance unchanged. When
	// ArtifactRepo is nil (minimal config) planArtifactExists returns
	// true so this gate is a no-op and the prior trace-driven behavior is
	// preserved.
	//
	// Only a plan of this attempt counts: an earlier one was given up, and would
	// open the gate, or without a gate start the next stage, before the runner has
	// sent its own.
	if stage.Type == run.StageTypePlan && !s.planArtifactExists(r.Context(), stage) {
		return false
	}

	// Push-and-open-pr implement gate (#742). When the implement stage will
	// commit + push + open a PR AFTER this trace upload (the runner stamped
	// push_and_open_pr in the manifest) AND the bundle carries a non-empty
	// diff (so a commit + PR-open will actually follow), the terminal
	// transition is driven by the /pull-request upload, NOT by trace upload.
	// The commit/push/PR-open step runs after the trace ships, so advancing
	// to awaiting_approval here would strand the run at the review gate with
	// a null PR if that step fails — the zombie-run bug. Leave the stage in
	// running and let handleShipPullRequest drive the terminal transition:
	// succeeded/awaiting_approval on the success body, failed (category C/B)
	// on the failure body. Mirrors the plan-stage advancement gate (#603).
	//
	// Emit the runtime-calibration row HERE before the early return: the
	// bundle (and its timing) is only available at trace time, and the
	// /pull-request handler never sees it (ADR-030/#649). Outcome is
	// "succeeded" — the agent's work completed; only the PR-open is pending.
	//
	// An empty/absent diff is the no-changes path (agent made no edits → no
	// commit → no PR → the runner's openPRAndShipArtifact short-circuits
	// without a /pull-request POST). pushAndOpenPRGated returns false for it
	// so the terminal transition below advances the stage as before, rather
	// than hanging it in running. Non-push stages are byte-identical: the
	// flag is false → the gate is a no-op.
	//
	// The decomposed-child push (#771) is gated on the FLAG ALONE, with no
	// diff precondition (#4079): a child stamps push_to_shared_branch (not
	// push_and_open_pr) and commits + pushes onto its slice branch after the
	// trace ships, and EVERY child arm after the trace upload sends a
	// /pull-request report — "pushed" on success, "failed" via
	// reportPullRequestFailure on a commit/push failure, and the #1036
	// failed-C report on no-changes. An empty or absent diff is therefore NOT
	// evidence that no report follows; an absent git_diff is exactly the
	// diff-capture-failure shape of #4079, where the trace-time transition
	// moved a gateless child to succeeded and the later failed-C report was
	// refused on the terminal stage. childPushGated leaves the child stage in
	// `running` and lets the /pull-request report drive the terminal
	// transition, so a child commit/push failure lands the stage `failed`
	// instead of reaching terminal succeeded with no code on its slice branch
	// (the childcompletion sweeper would otherwise consolidate the parent into
	// a PR silently missing that child's work).
	// The fix-up re-dispatch push (#794) is gated identically: a fix-up stamps
	// push_fixup (not push_and_open_pr / push_to_shared_branch) and commits onto
	// the EXISTING PR branch after the trace ships. fixupPushGated mirrors
	// childPushGated — leave the fix-up stage in `running` and let the
	// /pull-request "fixup_pushed"/"failed" report drive the terminal
	// transition, so a fix-up commit/push/compile-gate failure lands the stage
	// `failed` (firing #788 fix-up recovery) instead of reaching terminal
	// succeeded with the implement re-review approving an unlanded diff (the
	// #794 swallow). Since #2884 push_fixup defers the review too.
	if stage.Type == run.StageTypeImplement &&
		(s.pushAndOpenPRGated(bundleBytes) || s.childPushGated(bundleBytes) || s.fixupPushGated(bundleBytes)) {
		s.emitRuntimeObserved(r.Context(), runID, stageID, bundleBytes, "succeeded")
		return false
	}

	terminal := run.StageStateAwaitingApproval
	if !stage.RequiresApproval {
		terminal = run.StageStateSucceeded
	}
	if _, err := s.settleStage(r.Context(), stageID, terminal); err != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"trace upload: transition to terminal failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("target", string(terminal)),
			slog.String("error", err.Error()),
		)
		return false
	}

	// Best-effort: emit runtime calibration data for implement stages.
	// The stage's work succeeded regardless of whether it needs approval.
	s.emitRuntimeObserved(r.Context(), runID, stageID, bundleBytes, "succeeded")

	// Gateless stages don't get an approval submission to drive the
	// next dispatch — fire the orchestrator ourselves so the next
	// stage (typically a human-led review) gets picked up. Best-
	// effort: a failure here logs but doesn't unwind the upload.
	if !stage.RequiresApproval && s.cfg.Orchestrator != nil && !s.stageReopened(r.Context(), stageID) {
		if _, err := s.cfg.Orchestrator.Advance(r.Context(), runID); err != nil {
			s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
				"trace upload: orchestrator advance after gateless stage failed",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
				slog.String("error", err.Error()),
			)
		}
	}

	// Plan-ready comment-back (#234). Fires only after a plan stage
	// transitions terminally and only for issue-triggered runs (the
	// notifier itself short-circuits on non-issue triggers + on
	// repeat calls via its audit-log dedup). Best-effort: errors
	// log but don't unwind the upload — the run's plan is already
	// attached, the stage is already advanced.
	if stage.Type == run.StageTypePlan {
		s.notifyPlanReady(r.Context(), runID, stage)
	}

	// Sticky status comment (E20.4 / #330). Every terminal stage
	// transition is a state change worth surfacing — plan terminal,
	// implement terminal, review terminal, etc. The notifier itself
	// short-circuits for non-issue triggers; for issue triggers it
	// edits the seeded comment in place.
	s.notifyStatusUpdate(r.Context(), runID, "trace_handler")
	return false
}

// planArtifactExists reports whether a valid standard_v1 plan artifact
// has been stored in the stage's current attempt (#603). A plan without an
// attempt number is not known to be of it. A stored plan and its number never
// change, and the caller's transition compares the attempt under the stage lock.
// It mirrors the Kind == plan +
// SchemaVersion == standard_v1 filter in prompt.go::tryLoadPlanForRun so
// the trace handler's plan-stage advancement gate and the prompt builder
// agree on what counts as a usable plan.
//
// When ArtifactRepo is nil (minimal config) it returns true so the gate
// is a no-op and the prior trace-driven advancement is preserved. On a
// list error it returns false — leaving the plan stage in running rather
// than advancing it past a human gate with no plan — because the
// plan-upload handler is the authoritative driver of the terminal
// transition and will advance the stage once a valid plan lands.
func (s *Server) planArtifactExists(ctx context.Context, stage *run.Stage) bool {
	if s.cfg.ArtifactRepo == nil {
		return true
	}
	arts, err := s.cfg.ArtifactRepo.ListForStage(ctx, stage.ID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"plan-stage gate: list artifacts failed — leaving stage in running",
			slog.String("stage_id", stage.ID.String()),
			slog.String("error", err.Error()),
		)
		return false
	}
	for _, a := range arts {
		if a.Kind != artifact.KindPlan {
			continue
		}
		if a.SchemaVersion == nil || *a.SchemaVersion != "standard_v1" {
			continue
		}
		if a.Execution == nil || *a.Execution != stage.Attempt() {
			continue
		}
		return true
	}
	return false
}

// pushAndOpenPRGated reports whether an implement-stage trace upload should
// DEFER its terminal transition to the /pull-request upload (#742). True
// only when BOTH hold:
//
//   - the bundle manifest's push_and_open_pr flag is set (the runner will
//     commit + push + open a PR after the trace ships), and
//   - the bundle carries a non-empty git_diff (a commit + PR-open will
//     actually follow, so a /pull-request upload is guaranteed to come).
//
// A false flag — every non-PR-opening stage (plan/review, --no-pr local
// runs, decomposed children) and every older bundle — returns false so the
// prior trace-driven transition is byte-identical. Only a READABLE
// manifest plus a genuine ErrNoDiffEvent (an absent git_diff) or an empty
// diff is the no-changes path: the agent made no edits, so the runner opens
// no PR and never POSTs to /pull-request; gating it would hang the stage in
// running, so it returns false and the caller advances the stage as before.
//
// An unreadable bundle (#5535) fails closed and HOLDS the stage: a
// manifest or git_diff read error is not evidence of no changes, so it
// returns true rather than letting the caller advance the stage to
// terminal with no push, PR or review. The trace handler fails such an
// implement stage category C before this gate runs; holding is the
// backstop when it could not.
func (*Server) pushAndOpenPRGated(bundleBytes []byte) bool {
	manifest, err := bundle.ExtractManifest(bundleBytes)
	if err != nil {
		return bundleDiffUnreadable(err)
	}
	if !manifest.PushAndOpenPR {
		return false
	}
	diff, err := bundle.ExtractDiff(bundleBytes)
	if err != nil {
		return bundleDiffUnreadable(err)
	}
	return len(diff.ChangedFiles) > 0
}

// childPushGated reports whether a decomposed-child implement-stage trace
// upload should DEFER its terminal transition to the /pull-request upload
// (#771). True exactly when the bundle manifest's push_to_shared_branch flag
// is set (the runner is a decomposed child that will commit + push onto its
// slice branch after the trace ships, without opening its own PR).
//
// Unlike pushAndOpenPRGated there is NO non-empty-diff
// precondition (#4079): every child arm after the trace upload sends a
// /pull-request report — "pushed"; "failed" via reportPullRequestFailure on a
// commit/push failure; and the no-changes failed-C report (#1036) — so the
// report always follows and gating never hangs the stage. An empty or absent
// git_diff is not evidence that no report follows: an ABSENT diff is the
// diff-capture-failure shape (the runner's computeAndEmitDiff emitted
// diff_failed), and advancing on it moved a gateless child to terminal
// succeeded before its push failed. A false flag — every non-child stage and
// every older bundle — returns false so the prior trace-driven transition is
// byte-identical. An unreadable bundle (#5535) fails closed and HOLDS the
// stage, exactly like pushAndOpenPRGated: a manifest read error is not
// evidence that no report follows.
func (*Server) childPushGated(bundleBytes []byte) bool {
	manifest, err := bundle.ExtractManifest(bundleBytes)
	if err != nil {
		return bundleDiffUnreadable(err)
	}
	return manifest.PushToSharedBranch
}

// fixupPushGated reports whether a fix-up re-dispatch implement-stage trace
// upload should DEFER its terminal transition to the /pull-request upload
// (#794). True exactly when the manifest's push_fixup flag is set. Like
// childPushGated it asks for no diff (#4079): every fix-up arm after the upload
// reports (fixup_pushed, fixup_no_changes or failed), and an empty or absent
// git_diff does not mean that nothing will be committed: a pass that takes the
// whole change back has an empty diff too. An unreadable bundle (#5535) fails
// closed and HOLDS the stage, exactly like pushAndOpenPRGated.
func (*Server) fixupPushGated(bundleBytes []byte) bool {
	manifest, err := bundle.ExtractManifest(bundleBytes)
	if err != nil {
		return bundleDiffUnreadable(err)
	}
	return manifest.PushFixup
}

// notifyPlanReady fires the plan-ready comment-back hook after a
// plan stage transitions terminally (#234). Pulls the most-recent
// standard_v1 plan artifact for the run and hands it to the
// notifier. Best-effort: errors log but never unwind the
// transition. Skips silently when:
//
//   - The notifier isn't wired (no GitHub client / no ExternalURL).
//   - No standard_v1 plan artifact is attached to the run yet — the
//     runner sends the trace before the plan body.
//   - The notifier itself decides to skip (non-issue-triggered run,
//     dedup hit).
func (s *Server) notifyPlanReady(ctx context.Context, runID uuid.UUID, stage *run.Stage) {
	if s.issueNotifier == nil {
		return
	}
	planArtifact, err := s.loadApprovedPlanForRun(ctx, runID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"plan-ready notify: load plan failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stage.ID.String()),
			slog.String("error", err.Error()),
		)
		return
	}
	if planArtifact == nil {
		// Most-likely cause: the runner ships trace before plan
		// (current order), so the trace-handler hook runs before
		// the plan artifact lands. The plan-upload handler will
		// re-fire this hook when its turn comes (#245). The
		// notifier's audit-log dedup ensures only one comment
		// posts. Logged at debug level so the next time this
		// branch fires for an unexpected reason (e.g. the runner's
		// upload order changed and the plan never lands) the
		// absence is recoverable from logs instead of silent.
		s.cfg.Logger.LogAttrs(ctx, slog.LevelDebug,
			"plan-ready notify: no plan artifact yet — will retry on plan-upload hook",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stage.ID.String()),
		)
		return
	}
	if err := s.issueNotifier.NotifyPlanReady(ctx, runID, stage, planArtifact); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"plan-ready notify: comment-back failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stage.ID.String()),
			slog.String("error", err.Error()),
		)
	}
}

// notifyStatusUpdate is the best-effort sticky-comment hook called
// from every meaningful transition (E20.4 / #330). The notifier
// short-circuits for non-issue triggers + handles its own dedup +
// 404-recovery; here we just call it and log on failure. The state
// machine is authoritative; the comment is a UI mirror.
//
// `source` is a short tag identifying the call-site TRANSITION (e.g.
// "trace_handler", "approval_submit", "scope_parked"). It lands in the
// log line as a slog attribute so operators tailing logs can pinpoint
// which transition tripped a notify failure. It is NOT an audit
// category: a writer whose refresh trigger IS an audit category it
// intends the operator to see on the anchor calls notifyOperatorVisible
// (operator_visible.go, #3406) instead, which checks the category is
// renderable and then delegates here. The gate in
// operator_visible_gate_test.go enforces both halves — every
// notifyOperatorVisible category renders, and no notifyStatusUpdate
// source is an audit category unless auditOnlyStatusRefreshSources
// names it with a reason.
func (s *Server) notifyStatusUpdate(ctx context.Context, runID uuid.UUID, source string) {
	if s.issueNotifier == nil {
		return
	}
	if err := s.issueNotifier.NotifyStatusUpdateForRun(ctx, runID); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"status comment update failed",
			slog.String("source", source),
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()),
		)
	}
}

// notifyPageClass is the best-effort pings-only immediate hook (#1786),
// invoked right after each currently-batched page-class audit append
// (plan-review reject, implement-review reject, scope-amendment request,
// paged acceptance triage) so the page posts within the event's own
// transaction window instead of riding the next stage transition. The
// notifier dedups on the source audit Sequence, so this cannot double-post
// with the per-transition notifyStatusUpdate; here we just call it and log
// on failure. `source` tags the call site in the log line.
func (s *Server) notifyPageClass(ctx context.Context, runID uuid.UUID, source string) {
	if s.issueNotifier == nil {
		return
	}
	if err := s.issueNotifier.NotifyPageClassForRun(ctx, runID); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"page-class ping failed",
			slog.String("source", source),
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()),
		)
	}
}

// reEvaluatePolicy is the backend's source-of-truth re-evaluation
// of the closed-set constraints (E3.13). Returns the policy
// violations found; the caller derives pass/fail from the length and
// inspects the violation set to classify the failure (#692: an
// empty-diff implement failure is reclassified to a retryable
// category-C). Returns nil (treated as a pass) when:
//
//   - the spec lookup fails (best-effort: we don't black-hole a
//     stage because GitHub flapped, just log and proceed)
//   - the stage type isn't in the parsed spec
//   - EmitEvaluation returns no violations (including the cases
//     where the diff is empty and / or no constraints apply —
//     those still emit a passed=true audit entry per #247 so the
//     SPA's policy section can render the pass state instead of
//     "pending")
//
// Always tries to emit a policy_evaluated audit entry when we
// reach a state that has either constraints or a diff — even if
// one is empty. The SPA reads that entry to render the policy
// section (#233); a missing entry is what makes the section
// stuck on "pending" (#247).
//
// The returned error is non-nil only for an unreadable bundle (#5535,
// bundleUnreadableError): it records policy_evaluated passed:false with
// skip_reason bundle_unreadable, never a pass, and returns the read error.
// That check runs before the GetRun lookup so a flapping run read cannot
// drop the not-passed row; the trace handler makes the fail-closed stage
// decision from the bundle bytes itself (bundleUnreadableError).
func (s *Server) reEvaluatePolicy(r *http.Request, runID, stageID uuid.UUID, bundleBytes []byte) ([]policy.Violation, error) {
	ctx := r.Context()
	logger := s.cfg.Logger

	stage, err := s.cfg.RunRepo.GetStage(ctx, stageID)
	if err != nil {
		logger.LogAttrs(ctx, slog.LevelWarn, "policy: get stage failed",
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
		return nil, nil
	}

	stageType := string(stage.Type)

	// Diff extraction: ErrNoDiffEvent is the genuine absent-event case,
	// emit skipped with no_diff_in_bundle so the SPA can render the
	// reason rather than "pending" (#283). Any OTHER ExtractDiff error,
	// or any ExtractManifest error, means the bundle, its manifest or its
	// git_diff could not be read (#5535, bundleUnreadableError): the
	// verdict is undeterminable, so it is recorded passed:false
	// bundle_unreadable and the error is returned, never a skip->pass.
	if readErr := bundleUnreadableError(bundleBytes); readErr != nil {
		s.emitPolicyUndeterminable(ctx, runID, stageID, stageType, readErr)
		return nil, readErr
	}
	diff, diffErr := bundle.ExtractDiff(bundleBytes)
	if diffErr != nil {
		s.emitPolicySkipped(ctx, runID, stageID, stageType, policy.SkipNoDiffInBundle, diffErr.Error())
		return nil, nil
	}

	runRow, err := s.cfg.RunRepo.GetRun(ctx, runID)
	if err != nil {
		logger.LogAttrs(ctx, slog.LevelWarn, "policy: get run failed",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()))
		return nil, nil
	}

	// Constraints: load from the cached spec on the run row (#283).
	// Failures are categorized so the audit signals the right cause.
	constraints, skipReason, skipDetail, ok := s.loadStageConstraintsFromCache(ctx, runRow, stage)
	if !ok {
		logger.LogAttrs(ctx, slog.LevelWarn, "policy: load constraints skipped",
			slog.String("run_id", runID.String()),
			slog.String("stage_type", stageType),
			slog.String("skip_reason", string(skipReason)),
			slog.String("detail", skipDetail))
		s.emitPolicySkipped(ctx, runID, stageID, stageType, skipReason, skipDetail)
		return nil, nil
	}

	// Verification signal (#1886 / ADR-059): derived from the same
	// bundle's gate_evidence event so the `verification_reported`
	// outcome gates on what the stage actually ran. nil when the
	// bundle carried no usable evidence — which that outcome treats
	// as a violation, not a pass.
	constraints.Verification = verificationSignalFromBundle(bundleBytes)

	// Diff-coverage signal (#1888 / ADR-059): same shape — the runner
	// measured, this derives the signal from the same gate_evidence event,
	// and checkDiffCoverage owns the verdict. nil when the bundle carried
	// no diff-coverage record, which a DECLARED constraint treats as a
	// violation (the runner emits a measured-zero result rather than
	// nothing when there is simply nothing to measure).
	constraints.DiffCoverageSignal = diffCoverageSignalFromBundle(bundleBytes)

	// Comment-only-Go verdict (#2660): same discipline as its two
	// siblings above — derived ONCE here at trace-upload time, from the
	// SAME bundle's last git_diff event, then carried on Constraints.
	// The post-CI re-evaluation rebuilds the diff from the audit payload
	// (file names, never the patch), so recomputing it downstream would
	// evaluate an empty patch and flip a satisfied `tests_added_or_updated`
	// into a violation; carrying the verdict makes the round trip
	// lossless. The detector is fail-closed — a nil-ish (CommentOnly
	// false) verdict changes nothing.
	constraints.CommentOnly = policy.DetectCommentOnlyGo(diff)

	// Permanent ci_green deferral (#3465): a run with NO required-checks
	// snapshot still defers ci_green (#297), but the post-CI
	// re-evaluation that would normally resolve that deferral never fires
	// for it — isRequiredCheck is false for every check on a snapshot-less
	// run — so the deferral can never clear. Gated on ci_green being a
	// DECLARED required outcome so every other payload stays byte-identical;
	// EmitEvaluation surfaces it as `deferred_unresolvable`.
	if slices.Contains(constraints.RequiredOutcomes, "ci_green") && runRow.RequiredChecksSnapshot == nil {
		constraints.CIGreenUnresolvable = true
	}

	// Happy path: real evaluation. EmitEvaluation handles the empty-
	// constraints case cleanly — Evaluate returns no violations, the
	// row carries Applied={} and Passed=true. SPA renders "Policy
	// passed · No constraints configured."
	violations, err := policy.EmitEvaluation(ctx, s.cfg.AuditRepo,
		runID, stageID, stageType, diff, constraints, nil)
	if err != nil {
		logger.LogAttrs(ctx, slog.LevelWarn, "policy: emit evaluation failed",
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
		return nil, nil
	}
	return violations, nil
}

// verificationSignalFromBundle derives the policy verification signal
// from the bundle's single pre-redacted `gate_evidence` event (#963),
// which the runner composes from every machine-verified verify result.
// No new runner emission is involved: this only threads existing
// evidence into policy evaluation (#1886 / ADR-059).
//
// Resolution order:
//
//   - verify_summary, when present — the verify-fix loop's terminal,
//     once-per-stage result (#804).
//   - otherwise the LAST verify_run — the single-shot committed-tree
//     gate (#802) path. Only the last run reflects the pushed tree;
//     earlier verify-fix-loop iterations are marked Superseded (#1205)
//     and are skipped.
//
// Returns nil — read by the policy engine as "no verification
// evidence", i.e. a violation — when the bundle carries no
// gate_evidence event, when extraction fails, and when the evidence
// carries neither a summary nor any verify run.
func verificationSignalFromBundle(bundleBytes []byte) *policy.VerificationSignal {
	ev, err := bundle.ExtractGateEvidence(bundleBytes)
	if err != nil {
		// Includes ErrNoGateEvidence (older runner, or a stage that
		// ran no gates at all). Fail closed: no evidence, no signal.
		return nil
	}

	// Commands: the non-superseded runs, machine-checkable facts
	// only — no output tails, so the audit payload stays bounded.
	var cmds []policy.VerificationCommand
	var lastRun *bundle.VerifyRunEvidence
	for i := range ev.VerifyRuns {
		vr := &ev.VerifyRuns[i]
		if vr.Superseded {
			continue
		}
		lastRun = vr
		cmds = append(cmds, policy.VerificationCommand{
			Command:  vr.Command,
			ExitCode: vr.ExitCode,
			Outcome:  vr.Outcome,
		})
	}

	switch {
	case ev.VerifySummary != nil:
		return &policy.VerificationSignal{
			Outcome:  ev.VerifySummary.Outcome,
			Commands: cmds,
		}
	case lastRun != nil:
		return &policy.VerificationSignal{
			Outcome:  lastRun.Outcome,
			Commands: cmds,
		}
	default:
		return nil
	}
}

// diffCoverageSignalFromBundle derives the policy diff-coverage signal
// from the bundle's single pre-redacted `gate_evidence` event, the same
// source verificationSignalFromBundle reads (#1888 / ADR-059). The runner
// MEASURES and emits; this only threads the measurement into policy
// evaluation.
//
// Returns nil — read by the policy engine as "no diff-coverage evidence",
// i.e. a violation for a stage that DECLARED the constraint — when the
// bundle carries no gate_evidence event, when extraction fails, or when
// the evidence carries no diff-coverage record. A stage that did not
// declare the constraint is unaffected: checkDiffCoverage never runs.
func diffCoverageSignalFromBundle(bundleBytes []byte) *policy.DiffCoverageSignal {
	ev, err := bundle.ExtractGateEvidence(bundleBytes)
	if err != nil {
		// Includes ErrNoGateEvidence (older runner, or a stage that ran
		// no gates at all). Fail closed: no evidence, no signal.
		return nil
	}
	if ev.DiffCoverage == nil {
		return nil
	}
	dc := ev.DiffCoverage
	return &policy.DiffCoverageSignal{
		Outcome:         dc.Outcome,
		Command:         dc.Command,
		ExitCode:        dc.ExitCode,
		ReportPath:      dc.ReportPath,
		BaseRef:         dc.BaseRef,
		NewLines:        dc.NewLines,
		CoveredNewLines: dc.CoveredNewLines,
		Percent:         dc.Percent,
		UncoveredFiles:  dc.UncoveredFiles,
		Reason:          dc.Reason,
	}
}

// emitPolicySkipped is a thin wrapper around policy.EmitEvaluationSkipped
// that logs the audit-write failure as WARN rather than returning it.
// The trace upload is already stored at this point; failing the
// handler just for a skipped-emit doesn't help anyone.
func (s *Server) emitPolicySkipped(ctx context.Context, runID, stageID uuid.UUID,
	stageType string, reason policy.SkipReason, detail string) {
	if err := policy.EmitEvaluationSkipped(ctx, s.cfg.AuditRepo,
		runID, stageID, stageType, reason, detail); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "policy: emit skipped audit failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("skip_reason", string(reason)),
			slog.String("error", err.Error()))
	}
}

// loadStageConstraintsFromCache reads constraints from the cached
// workflow spec on the run row (#283). Returns (constraints, "", "",
// true) on success and (zero, reason, detail, false) when the cache
// can't yield constraints — the caller emits a skip audit with the
// reason and treats the stage as policy-pass.
//
// The built-in agent_instruction_paths rule (E80.12 / #3942) is resolved
// from the EVALUATED stage's own spec stage (agentInstructionStage, #4311),
// so a relaxation declared on one implement stage never covers another.
// Every other post-hoc constraint is still read from the FIRST spec stage
// of the evaluated type — a documented limitation (docs/spec/workflow-v2.md)
// whose follow-up is #4345. An IMPLEMENT stage whose type is absent from the
// resolved workflow is evaluated against the built-in alone rather than
// skipped as stage_not_in_spec; only the three spec-level skips (no cached
// spec, unparseable, workflow absent) evaluate nothing, the built-in
// included.
//
// Pre-#283 this called GitHub directly using `runRow.WorkflowSHA` as
// the contents-API `ref`, but that's a blob SHA, not a commit / branch
// ref — GitHub returned 404, the function errored, and the trace
// handler skipped the audit emission, leaving the SPA's <PolicySection>
// stuck on "pending."
func (s *Server) loadStageConstraintsFromCache(ctx context.Context, runRow *run.Run, stage *run.Stage) (
	policy.Constraints, policy.SkipReason, string, bool,
) {
	stageType := string(stage.Type)
	if len(runRow.WorkflowSpec) == 0 {
		// Legacy row created before #283's migration, or a CLI / UI
		// flow that didn't fetch a spec. No constraints to evaluate
		// against; surface the reason in the audit instead of going
		// silent.
		return policy.Constraints{}, policy.SkipSpecUnavailable,
			"run row has no cached workflow spec (legacy or non-dispatcher flow)", false
	}
	parsed, err := spec.ParseBytes(runRow.WorkflowSpec)
	if err != nil {
		return policy.Constraints{}, policy.SkipSpecUnparseable, err.Error(), false
	}
	wf, ok := parsed.Workflows[runRow.WorkflowID]
	if !ok {
		return policy.Constraints{}, policy.SkipWorkflowNotInSpec,
			fmt.Sprintf("workflow %q not in cached spec", runRow.WorkflowID), false
	}
	for _, stg := range wf.Stages {
		if string(stg.Type) == stageType {
			// FIRST-OF-TYPE for every other post-hoc constraint: a later
			// same-type stage's declaration validates but is not read here
			// (documented limitation; keyed per stage by #4345).
			c := mergeConstraints(stg.Constraints)
			applyAgentInstructionPolicy(s.agentInstructionStage(ctx, wf, runRow, stage), &c)
			return c, "", "", true
		}
	}
	if stage.Type == run.StageTypeImplement {
		// No spec stage of this type at all (#4311): never skip an
		// implement stage — evaluate it against the built-in alone,
		// through the same fail-closed fallback.
		var c policy.Constraints
		applyAgentInstructionPolicy(s.agentInstructionStage(ctx, wf, runRow, stage), &c)
		return c, "", "", true
	}
	return policy.Constraints{}, policy.SkipStageNotInSpec,
		fmt.Sprintf("stage_type %q not in workflow %q", stageType, runRow.WorkflowID), false
}

// agentInstructionStage returns the spec stage whose built-in
// agent_instruction_paths rule binds the EVALUATED run stage (#4311): its own
// spec stage by type ordinal (specStageForRunStage), so the k-th implement
// row reads the k-th implement spec stage's opt-out or writable list and
// never the first one's.
//
// A non-implement stage short-circuits to a constraint-free stage of its own
// type (the rule is implement-only, so it resolves to not-enforced) without
// listing the run's stages.
//
// For an implement stage it FAILS CLOSED, unlike specStageForRunStage's other
// callers: on a list error, a stage absent from the rows, an ordinal past the
// workflow's implement stages, or no implement spec stage at all, it WARN-logs
// and returns a constraint-free implement stage, which AgentInstructionPathsRule
// resolves to enforced with no writable list. A missed budget ceiling is a gap,
// but a missed instruction-path guard is the leak #4311 closes. The fallback
// goes through the one rule method so the default lives in one place.
func (s *Server) agentInstructionStage(ctx context.Context, wf spec.Workflow, runRow *run.Run, stage *run.Stage) spec.Stage {
	if stage.Type != run.StageTypeImplement {
		return spec.Stage{Type: spec.StageType(stage.Type)}
	}
	failClosed := func(reason string) spec.Stage {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"policy: evaluated stage has no resolvable spec stage — agent_instruction_paths enforced with no writable list",
			slog.String("run_id", runRow.ID.String()),
			slog.String("stage_id", stage.ID.String()),
			slog.String("stage_type", string(stage.Type)),
			slog.String("reason", reason))
		return spec.Stage{Type: spec.StageTypeImplement}
	}
	rows, err := s.cfg.RunRepo.ListStagesForRun(ctx, runRow.ID)
	if err != nil {
		return failClosed("list stages failed: " + err.Error())
	}
	def, ok := specStageForRunStage(wf, rows, stage)
	if !ok {
		return failClosed("stage absent from the run's rows, or no implement spec stage at its type ordinal")
	}
	return def
}

// mergeConstraints folds the spec's []spec.Constraint (each entry a
// single-rule object per the schema's maxProperties:1) into one
// policy.Constraints. Repeated rules are unioned at the slice level
// (forbidden_paths from multiple entries concatenate); scalar rules
// (max_files_changed) take the most restrictive when more than one
// is set.
func mergeConstraints(in []spec.Constraint) policy.Constraints {
	var out policy.Constraints
	for _, c := range in {
		if len(c.ForbiddenPaths) > 0 {
			out.ForbiddenPaths = append(out.ForbiddenPaths, c.ForbiddenPaths...)
		}
		if len(c.AllowedPaths) > 0 {
			out.AllowedPaths = append(out.AllowedPaths, c.AllowedPaths...)
		}
		if c.MaxFilesChanged > 0 {
			if out.MaxFilesChanged == 0 || c.MaxFilesChanged < out.MaxFilesChanged {
				out.MaxFilesChanged = c.MaxFilesChanged
			}
		}
		if len(c.RequiredOutcomes) > 0 {
			out.RequiredOutcomes = append(out.RequiredOutcomes, c.RequiredOutcomes...)
		}
		// diff_coverage (#1888) is a scalar-ish rule like max_files_changed:
		// a stage declaring it twice is pathological, so the most
		// RESTRICTIVE (highest) threshold wins, keeping the fold
		// order-independent.
		if c.DiffCoverage != nil {
			if out.DiffCoverage == nil || c.DiffCoverage.MinNewLineCoverage > out.DiffCoverage.MinNewLineCoverage {
				out.DiffCoverage = &policy.DiffCoverageConfig{
					Command:            c.DiffCoverage.Command,
					ReportPath:         c.DiffCoverage.ReportPath,
					Format:             c.DiffCoverage.Format,
					MinNewLineCoverage: c.DiffCoverage.MinNewLineCoverage,
					BaseRef:            c.DiffCoverage.BaseRef,
				}
			}
		}
	}
	return out
}

// isEmptyConstraints reports whether c configures no constraint at all. It
// has no production caller: the post-implement gate evaluates and emits
// policy_evaluated whatever the constraint set, so there is no
// "no-constraints" branch for a constraint to be routed down. It is kept,
// and kept complete over every configurable kind (diff_coverage and the
// built-in agent_instruction_paths included), as a test helper.
func isEmptyConstraints(c policy.Constraints) bool {
	return len(c.ForbiddenPaths) == 0 &&
		len(c.AllowedPaths) == 0 &&
		c.MaxFilesChanged == 0 &&
		len(c.RequiredOutcomes) == 0 &&
		c.DiffCoverage == nil &&
		c.AgentInstructionPaths == nil
}

// failStageCategoryB transitions the stage to failed with category
// B (constraint/policy violation per MVP_SPEC §6). Delegates to the
// shared run.FailStage helper, which walks dispatched → running →
// failed if needed. Failures are logged but don't unwind — the
// policy_evaluated audit entry is the primary signal; a stuck stage
// is recoverable.
//
// After the stage transitions to failed, advance the run so the
// orchestrator walks pending → running → failed. Without this the
// run stays in pending forever once any stage fails.
//
// bundleBytes is used for runtime calibration emit (best-effort).
//
// The reason gains verifyPinClause's `; verified head <sha> pinned at <ref>`
// suffix when the signed manifest declares a verify pin (#5535).
func (s *Server) failStageCategoryB(r *http.Request, runID, stageID uuid.UUID, reason string, bundleBytes []byte) {
	reason += verifyPinClause(bundleBytes, runID, stageID)
	if _, err := run.FailStage(r.Context(), s.cfg.RunRepo, stageID, run.FailureB, reason); err != nil {
		// #968: FailStage rejecting the transition means this report is a
		// duplicate against an already-resolved stage (e.g. fix-up recovery
		// restored it to succeeded with the review gate re-parked). A report
		// that transitioned nothing must not advance the run.
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"trace upload: transition to failed-B failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
		return
	}
	s.advanceAfterFailure(r, runID, stageID)
	// Best-effort: emit runtime calibration for implement stages that
	// failed policy re-evaluation.
	s.emitRuntimeObserved(r.Context(), runID, stageID, bundleBytes, "failed")
}

// failStageCategoryC mirrors failStageCategoryB but stamps category C
// (infrastructure/transient per MVP_SPEC §6), which — unlike B — is
// retryable via the existing failed → pending path
// (run.RetryStage + orchestrator re-dispatch). The trace handler uses
// it for its four category-C reclassification arms: the #691 staging-bug
// signature (an implement stage's present-but-empty diff, noDiffCaptured),
// the #5264 exit-75 verify signature (verifyInfraTempFailOnly), the
// #5812 runner-declared no-verdict verify gate (verifyGateNoVerdictOnly)
// and the #5807 OOM-attested diff-coverage measurement
// (diffCoverageNotMeasuredOnly), so operators get an escape hatch instead
// of an un-redrivable B. Same best-effort posture as the B helper:
// failures log at WARN and never unwind the already-stored upload. Its
// callers are the no_diff_captured, verify_infra_tempfail,
// verify_gate_no_verdict, diff_coverage_not_measured and bundle_unreadable
// arms; like the B helper it appends verifyPinClause.
func (s *Server) failStageCategoryC(r *http.Request, runID, stageID uuid.UUID, reason string, bundleBytes []byte) {
	reason += verifyPinClause(bundleBytes, runID, stageID)
	if _, err := run.FailStage(r.Context(), s.cfg.RunRepo, stageID, run.FailureC, reason); err != nil {
		// #968: same duplicate-report discipline as the B helper — the
		// 68e13183 incident was a duplicate cat-C report arriving after
		// fix-up recovery restored the stage and re-parked the review gate;
		// the fall-through Advance stamped the run succeeded with the gate
		// open. Never advance on a report that transitioned nothing.
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"trace upload: transition to failed-C failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
		return
	}
	s.advanceAfterFailure(r, runID, stageID)
	// Best-effort: emit runtime calibration for implement stages that
	// failed with an empty captured diff or a verify that reached no
	// verdict (exit 75 or a runner-declared no_verdict).
	s.emitRuntimeObserved(r.Context(), runID, stageID, bundleBytes, "failed")
}

// noDiffCapturedTraceReasonPrefix starts the no_diff_captured trace-time
// failure reason (#691/#692); traceStageFailureKind keys on it.
const noDiffCapturedTraceReasonPrefix = "no_diff_captured:"

// noDiffCapturedTraceReason is the category-C reason for an implement
// stage whose bundle carries a present-but-empty diff (#691/#692).
const noDiffCapturedTraceReason = noDiffCapturedTraceReasonPrefix + " implement stage produced an empty diff; nothing was staged or captured (retryable; see #691/#692)"

// policyViolationsTraceReason is the category-B reason for an implement or
// other stage whose backend policy re-evaluation found violations.
// traceStageFailureKind keys on it.
const policyViolationsTraceReason = "policy violations on backend re-evaluation"

// verifyPinRefPattern is the shape a declared verify pin SHA must have to be
// named in a reason: a full SHA-1 (40) or SHA-256 (64) lowercase hex object
// id. Anything else renders no clause.
var verifyPinRefPattern = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// verifyPinClause returns the `; verified head <sha> pinned at
// refs/fishhawk/checkpoints/<run>/<stage>-verify` suffix the trace-time
// failure arms append when the signed manifest declares the verify pin the
// runner took before the trace upload (#5535). It reads ONLY line 1
// (bundle.PeekManifest), so a bundle a later line makes unreadable still
// names its pin. The SHA must match verifyPinRefPattern and the ref is built
// from the URL's run and stage ids, so no other runner-chosen bytes reach
// the reason. It returns "" when the manifest cannot be read, declares no
// pin or an invalid one, or is a fix-up (PushFixup): its stage goes back
// to the gate, and the next pushed pass releases the ref. The clause text is pinned by the `verify` entry of
// testdata/wire/implement_failure_reason_clauses.json.
func verifyPinClause(bundleBytes []byte, runID, stageID uuid.UUID) string {
	m, err := bundle.PeekManifest(bundleBytes)
	if err != nil || m.PushFixup || !verifyPinRefPattern.MatchString(m.VerifyPinHeadSHA) {
		return ""
	}
	return "; verified head " + m.VerifyPinHeadSHA + " pinned at refs/fishhawk/checkpoints/" +
		runID.String() + "/" + stageID.String() + "-verify"
}

// bundleDiffUnreadable reports whether an ExtractDiff (or ExtractManifest)
// error means the bundle could not be READ (#5535): a malformed line, a
// missing or malformed manifest, a malformed git_diff payload, a truncated
// gzip stream, or a line or total size over bundle.MaxLineBytes /
// bundle.MaxDecompressedBytes. Only the genuine bundle.ErrNoDiffEvent (a
// cleanly read bundle with no git_diff event) is the no-changes path;
// every other error fails closed.
func bundleDiffUnreadable(err error) bool {
	return err != nil && !errors.Is(err, bundle.ErrNoDiffEvent)
}

// bundleUnreadableError returns the bundle's read error when the bundle
// is unreadable, and nil otherwise. A bundle is unreadable when ANY
// ExtractManifest error occurs (a whole-bundle read failure,
// bundle.ErrNoManifest, or a `bundle: parse manifest` payload error) or
// when bundleDiffUnreadable holds for its ExtractDiff error. The manifest
// carries the agent_failed and push_and_open_pr / push_to_shared_branch /
// push_fixup signals, so a bundle whose manifest alone is unreadable is as
// undeterminable as one whose diff is: it fails category C with a named
// reason rather than being held in running by the push gates. It reads
// only the bundle bytes, so the trace handler's fail-closed decision
// cannot be skipped by a repository lookup that flaps (#5535).
func bundleUnreadableError(bundleBytes []byte) error {
	if _, err := bundle.ExtractManifest(bundleBytes); err != nil {
		return err
	}
	if _, err := bundle.ExtractDiff(bundleBytes); bundleDiffUnreadable(err) {
		return err
	}
	return nil
}

// maxBundleErrDetailBytes bounds the read error a bundle_unreadable stage
// reason and policy_evaluated skip_detail reflect (#5535).
const maxBundleErrDetailBytes = 512

// bundleParseErrPrefix starts every bundle error that wraps a decode
// error over runner-supplied bytes: `bundle: parse line`, `bundle: parse
// manifest` and `bundle: parse git_diff payload`.
const bundleParseErrPrefix = "bundle: parse "

// bundleDecodeClass reduces a decode error to a fixed class string. A
// decode error quotes the bytes it failed on (encoding/json echoes a
// number literal in UnmarshalTypeError and a character in SyntaxError;
// time.ParseError quotes a whole non-RFC3339 `ts` string), so none of its
// text is reflected (#5535 B5).
func bundleDecodeClass(err error) string {
	var (
		syntaxErr *json.SyntaxError
		typeErr   *json.UnmarshalTypeError
		timeErr   *time.ParseError
	)
	switch {
	case errors.As(err, &syntaxErr):
		return "invalid JSON"
	case errors.As(err, &typeErr):
		return "a JSON value of the wrong type"
	case errors.As(err, &timeErr):
		return "an unparseable timestamp"
	default:
		return "an undecodable value"
	}
}

// bundleErrDetail renders a bundle read error for the stage reason and
// the policy_evaluated skip_detail. A `bundle: parse ...` error keeps its
// own fixed prefix and has EVERY wrapped decode error reduced to a fixed
// class string (bundleDecodeClass), so no runner-chosen bytes are echoed;
// the other bundle read errors (gzip, flate, the size bounds,
// ErrNoManifest) carry only fixed library text. Control characters then
// become '?', invalid UTF-8 is replaced, and the result is cut at
// maxBundleErrDetailBytes on a rune boundary, so the detail is never raw
// or unbounded.
func bundleErrDetail(err error) string {
	msg := err.Error()
	if inner := errors.Unwrap(err); inner != nil && strings.HasPrefix(msg, bundleParseErrPrefix) &&
		strings.HasSuffix(msg, inner.Error()) {
		msg = strings.TrimSuffix(msg, inner.Error()) + bundleDecodeClass(inner)
	}
	msg = strings.ToValidUTF8(msg, "?")
	var b strings.Builder
	for _, r := range msg {
		if unicode.IsControl(r) {
			r = '?'
		}
		if b.Len()+utf8.RuneLen(r) > maxBundleErrDetailBytes {
			break
		}
		b.WriteRune(r)
	}
	return b.String()
}

// bundleUnreadableReasonPrefix starts every stage failure reason the trace
// handler stamps for an unreadable implement bundle (#5535).
const bundleUnreadableReasonPrefix = "bundle_unreadable: "

// bundleUnreadableTraceReason is the category-C failure reason for an
// implement stage whose trace bundle could not be read (#5535). It names
// the bounded read error and the recovery.
func bundleUnreadableTraceReason(err error) string {
	return bundleUnreadableReasonPrefix +
		"the implement trace bundle could not be read (" + bundleErrDetail(err) + "), " +
		"so its diff, the implement review and the policy verdict are undeterminable; " +
		"the stage was failed rather than advanced as a no-changes pass. " +
		"A current runner does not push after this failure: it keeps its verify pin, named at the end of this reason when the manifest declared one; " +
		"otherwise the verified tree survives only as the runner checkout's `fishhawk verify wip` commit, " +
		"and an ephemeral runner's local refs may not outlive its job. " +
		"Inspect it before retrying the stage in place (retryable; see #5535)"
}

// emitPolicyUndeterminable wraps policy.EmitEvaluationUndeterminable with a
// bounded, sanitized detail and logs an append failure at WARN, like
// emitPolicySkipped.
func (s *Server) emitPolicyUndeterminable(ctx context.Context, runID, stageID uuid.UUID, stageType string, readErr error) {
	if err := policy.EmitEvaluationUndeterminable(ctx, s.cfg.AuditRepo,
		runID, stageID, stageType, bundleErrDetail(readErr)); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "policy: emit undeterminable audit failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
	}
}

// failUnreadableImplementBundle is the trace handler's fail-closed arm for
// an unreadable bundle (#5535). It returns true when it handled the upload
// and the handler must not advance the stage:
//
//   - an implement stage that is not yet failed is failed retryable
//     category C with a bundle_unreadable reason;
//   - an implement stage that is ALREADY failed (the redacted re-upload of
//     the same bundle) is left alone: no second transition, no second
//     advanceAfterFailure and no second runtime_observed emission;
//   - a stage that cannot be read is left where it is, because advancing
//     an unknown stage on an unreadable bundle could reach terminal
//     succeeded.
//
// It returns false for a non-implement stage, which keeps its existing
// advancement; only its policy verdict changed.
func (s *Server) failUnreadableImplementBundle(r *http.Request, runID, stageID uuid.UUID, readErr error, bundleBytes []byte) bool {
	stage, err := s.cfg.RunRepo.GetStage(r.Context(), stageID)
	if err != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"trace upload: unreadable bundle and stage lookup failed — leaving the stage unadvanced (#5535)",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("read_error", bundleErrDetail(readErr)),
			slog.String("error", err.Error()))
		return true
	}
	if stage.Type != run.StageTypeImplement {
		return false
	}
	if stage.State == run.StageStateFailed {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelInfo,
			"trace upload: unreadable bundle for an already-failed implement stage — no further transition (#5535)",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()))
		return true
	}
	s.failStageCategoryC(r, runID, stageID, bundleUnreadableTraceReason(readErr), bundleBytes)
	return true
}

// noDiffCaptured reports whether a failed policy re-evaluation is the
// #691 staging-bug signature: an implement stage whose bundle carries
// a PRESENT-but-empty git_diff event, where that empty diff is the
// SOLE cause of the failure. Such a failure is a capture/staging miss
// rather than a genuine constraint breach, so the caller routes it to
// a retryable category-C (#692) instead of an un-redrivable B.
//
// It returns false — preserving the genuine category-B
// classification — when:
//   - the stage isn't an implement stage,
//   - ExtractDiff errors: a bundle with no git_diff event at all
//     (ErrNoDiffEvent) is the no_diff_in_bundle skip→pass path, and an
//     unreadable bundle (#5535) is the handler's earlier
//     bundle_unreadable arm; neither reaches a policy failure here,
//   - the diff is non-empty, or
//   - any violation is something other than the empty-diff
//     required_outcomes case. The load-bearing carve-out is the
//     `invalid pattern` config error: a malformed
//     forbidden_paths/allowed_paths glob emits a violation even
//     against an empty diff (policy.matchAny validates the glob
//     before the per-file loop), and reclassifying that would mask a
//     real spec-config category-B.
func (s *Server) noDiffCaptured(ctx context.Context, stageID uuid.UUID, bundleBytes []byte, violations []policy.Violation) bool {
	stage, err := s.cfg.RunRepo.GetStage(ctx, stageID)
	if err != nil || stage.Type != run.StageTypeImplement {
		return false
	}
	diff, err := bundle.ExtractDiff(bundleBytes)
	if err != nil || len(diff.ChangedFiles) != 0 {
		return false
	}
	// The empty diff must be the sole cause: every violation has to be
	// the tests_added_or_updated empty-diff signature. Any other
	// violation (notably an `invalid pattern` config error) keeps the
	// failure as a genuine category-B.
	for _, v := range violations {
		if v.Constraint != "required_outcomes" || v.Detail != "no test files added or updated" {
			return false
		}
	}
	return len(violations) > 0
}

// verifyExitTempFail is the verify exit-code contract's EX_TEMPFAIL
// (sysexits(3) 75): an infrastructure / temporary failure that did NOT
// judge the change. It mirrors the runner's constant of the same name in
// runner/cmd/fishhawk-runner/verifyexit.go (ADR-102 / #4022); the
// contract is docs/spec/workflow-v2.md § Verify exit-code contract.
const verifyExitTempFail = 75

// verifyInfraTempFailTraceReason is the stage failure reason the trace
// handler stamps when verifyInfraTempFailOnly reclassifies a backend
// policy re-evaluation failure as retryable category C (#5264). It is a
// constant so the reason is stable and greppable across the stage row,
// the audit trail and the tests.
const verifyInfraTempFailTraceReason = "verify_infra_tempfail: the committed-tree verify's only failing command exited 75 (EX_TEMPFAIL, an infrastructure / temporary failure) and backend policy re-evaluation found no other violation; the change was NOT judged. Retry the stage in place (#5264, #4022)"

// verifyInfraTempFailOnly reports whether a failed policy re-evaluation
// is the #5264 exit-75 signature: an implement stage whose committed-tree
// verify reported `failed` because every non-passing, non-superseded
// verify command exited 75 (EX_TEMPFAIL — the change was not judged), and
// where the resulting verification_reported violation is the SOLE cause
// of the failure. The caller routes it to a retryable category C instead
// of an un-redrivable B, matching the runner's own exit-75 → category-C
// contract (ADR-102).
//
// It fails closed — returning false and preserving the genuine
// category-B classification — when:
//   - the stage can't be read or isn't an implement stage,
//   - the bundle carries no verification signal (no or malformed
//     gate_evidence; that violation is "no verification evidence"),
//   - the signal's outcome is anything but `failed` (a `skipped` gate is
//     not an infrastructure failure),
//   - any non-passing command exited with anything other than 75
//     (a real red verify, or a mix of 75 and a real failure),
//   - no command failed at all (a summary-only failure, or a failed
//     summary over passing commands, never reclassifies), or
//   - any violation is not exactly the verification_reported violation
//     for this signal (matched by exact Detail equality against
//     policy.VerificationNotPassedDetail). Every other policy constraint
//     must have passed, so a forbidden path, a missing test file or an
//     `invalid pattern` config error keeps the failure a category B.
func (s *Server) verifyInfraTempFailOnly(ctx context.Context, stageID uuid.UUID, bundleBytes []byte, violations []policy.Violation) bool {
	stage, err := s.cfg.RunRepo.GetStage(ctx, stageID)
	if err != nil || stage.Type != run.StageTypeImplement {
		return false
	}
	sig := verificationSignalFromBundle(bundleBytes)
	if sig == nil || sig.Outcome != "failed" {
		return false
	}
	failing := 0
	for _, c := range sig.Commands {
		if c.Outcome == "passed" {
			continue
		}
		if c.ExitCode != verifyExitTempFail {
			return false
		}
		failing++
	}
	if failing == 0 {
		return false
	}
	want := policy.VerificationNotPassedDetail(sig)
	for _, v := range violations {
		if v.Constraint != "required_outcomes" || v.Detail != want {
			return false
		}
	}
	return len(violations) > 0
}

// The runner-declared no-verdict vocabulary (#5812) of a committed-tree
// verify_run's no_verdict field, mirrored from the runner's constants in
// runner/cmd/fishhawk-runner/verifynoverdict.go. Both sides are pinned to
// the shared golden testdata/wire/verify_no_verdict_values.json
// (TestVerifyNoVerdictValues_MatchSharedWireGolden here); adding a value is
// a lockstep change on both sides plus that file.
const (
	// verifyNoVerdictRefused: gate isolation refused to run the verify.
	verifyNoVerdictRefused = "refused"
	// verifyNoVerdictUnavailable: no gate runtime was available.
	verifyNoVerdictUnavailable = "unavailable"
	// verifyNoVerdictLaunchFailed: the verify process could not be launched.
	verifyNoVerdictLaunchFailed = "launch_failed"
	// verifyNoVerdictTimedOut: the gate budget was spent before the spawn,
	// or the verify was killed at its (clipped or per-exec) deadline.
	verifyNoVerdictTimedOut = "timed_out"
	// verifyNoVerdictLockContended: the verify exited 73 (EX_CANTCREAT),
	// it could not take the verify lock.
	verifyNoVerdictLockContended = "lock_contended"
	// verifyNoVerdictOOMKilled: the ADR-102 A2 runtime-attested OOM kill of
	// a memory-bounded gate or service container, produced by the runner's
	// gateOOMKilled disposition since #5807. verifyGateNoVerdictTraceReason
	// names the FISHHAWK_GATE_MEMORY remedy for it.
	verifyNoVerdictOOMKilled = "oom_killed"
)

// verifyNoVerdictDispositions is the CLOSED set verifyGateNoVerdictOnly
// accepts. An empty or unknown no_verdict is not a declaration and keeps
// the genuine category B.
var verifyNoVerdictDispositions = map[string]struct{}{
	verifyNoVerdictRefused:       {},
	verifyNoVerdictUnavailable:   {},
	verifyNoVerdictLaunchFailed:  {},
	verifyNoVerdictTimedOut:      {},
	verifyNoVerdictLockContended: {},
	verifyNoVerdictOOMKilled:     {},
}

// verifyGateNoVerdictTraceReasonPrefix starts the verify_gate_no_verdict
// trace-time failure reason (#5812); traceStageFailureKind keys on it.
const verifyGateNoVerdictTraceReasonPrefix = "verify_gate_no_verdict:"

// verifyGateNoVerdictTraceReason is the category-C reason the trace handler
// stamps when verifyGateNoVerdictOnly reclassifies a backend policy
// re-evaluation failure (#5812). The caller passes declaredVerifyNoVerdict,
// which returns only closed-set values, so no runner free text reaches the
// stored reason. For oom_killed alone (#5807, ADR-102 A2) it appends
// verifyGateOOMKilledHint, a constant naming the runner's
// FISHHAWK_GATE_MEMORY bound and its remedy.
func verifyGateNoVerdictTraceReason(disposition string) string {
	reason := verifyGateNoVerdictTraceReasonPrefix +
		" the committed-tree verify gate reached no verdict (runner-declared disposition " + disposition +
		": it never executed, the runner's deadline or memory bound killed it, or it could not take the verify lock)" +
		" and backend policy re-evaluation found no other violation; the change was NOT judged. Retry the stage in place (#5812)"
	if disposition == verifyNoVerdictOOMKilled {
		reason += verifyGateOOMKilledHint
	}
	return reason
}

// verifyGateOOMKilledHint is the clause verifyGateNoVerdictTraceReason
// appends for the oom_killed disposition (#5807, ADR-102 A2): the remedy an
// operator needs before the in-place retry can reach a verdict.
const verifyGateOOMKilledHint = "; the gate container was OOM-killed under the runner's FISHHAWK_GATE_MEMORY bound (ADR-102 A2): raise or unset FISHHAWK_GATE_MEMORY on the runner host before retrying"

// diffCoverageNotMeasuredOutcome is the runner-declared diff-coverage
// outcome of a measurement whose gate container the runtime attested was
// OOM-killed (#5807, ADR-102 A2). It mirrors the runner's
// diffCoverageNotMeasuredOutcome (runner/cmd/fishhawk-runner/verifyoom.go);
// the shared golden is testdata/wire/diff_coverage_not_measured_evidence.json.
const diffCoverageNotMeasuredOutcome = "not_measured"

// diffCoverageNotMeasuredTraceReasonPrefix starts the
// diff_coverage_not_measured trace-time failure reason (#5807);
// traceStageFailureKind keys on it.
const diffCoverageNotMeasuredTraceReasonPrefix = "diff_coverage_not_measured:"

// diffCoverageNotMeasuredTraceReason is the category-C reason the trace
// handler stamps when diffCoverageNotMeasuredOnly reclassifies a backend
// policy re-evaluation failure (#5807). It is a constant: the runner's
// free-text reason stays in the policy_evaluated violation detail and never
// reaches the stored stage reason.
const diffCoverageNotMeasuredTraceReason = diffCoverageNotMeasuredTraceReasonPrefix +
	" the runner declared the diff-coverage measurement not_measured because the container runtime attested its gate container was OOM-killed" +
	" under the runner's FISHHAWK_GATE_MEMORY bound (ADR-102 A2), and backend policy re-evaluation found no other violation; coverage was NOT measured." +
	" Raise or unset FISHHAWK_GATE_MEMORY on the runner host, then retry the stage in place (#5807)"

// diffCoverageNotMeasuredOnly reports whether a failed policy re-evaluation
// is the #5807 OOM-attested diff-coverage signature: an implement stage
// whose diff-coverage record reads exactly not_measured (the runner
// declares it only from the runtime's OOM attestation, never from output),
// whose verification signal is NOT failed, and whose every violation is a
// diff_coverage one. The caller routes it to a retryable category C instead
// of an un-redrivable B. policy.checkDiffCoverage is unchanged: a
// not_measured record is still a violation.
//
// It fails closed — returning false and preserving the category B — when:
//   - the stage can't be read or isn't an implement stage,
//   - the bundle carries no diff-coverage record, or its outcome is anything
//     but not_measured (a measured shortfall or a failed measurement is a
//     genuine B),
//   - the verification signal is failed: a red or no-verdict verify beside an
//     unmeasured coverage is not coverage-only, so the combined case stays B
//     (a combined predicate is a follow-up), or
//   - there is no violation, or any violation's Constraint is not
//     diff_coverage.
func (s *Server) diffCoverageNotMeasuredOnly(ctx context.Context, stageID uuid.UUID, bundleBytes []byte, violations []policy.Violation) bool {
	stage, err := s.cfg.RunRepo.GetStage(ctx, stageID)
	if err != nil || stage.Type != run.StageTypeImplement {
		return false
	}
	dc := diffCoverageSignalFromBundle(bundleBytes)
	if dc == nil || dc.Outcome != diffCoverageNotMeasuredOutcome {
		return false
	}
	if sig := verificationSignalFromBundle(bundleBytes); sig != nil && sig.Outcome == "failed" {
		return false
	}
	for _, v := range violations {
		if v.Constraint != "diff_coverage" {
			return false
		}
	}
	return len(violations) > 0
}

// declaredVerifyNoVerdict returns the closed-set no_verdict of the LAST
// non-superseded, non-passing verify run in the bundle's gate_evidence, or
// "" when there is none or its value is outside the closed set. The trace
// handler calls it only after verifyGateNoVerdictOnly returned true.
func declaredVerifyNoVerdict(bundleBytes []byte) string {
	ev, err := bundle.ExtractGateEvidence(bundleBytes)
	if err != nil {
		return ""
	}
	out := ""
	for _, vr := range ev.VerifyRuns {
		if vr.Superseded || vr.Outcome == "passed" {
			continue
		}
		if _, known := verifyNoVerdictDispositions[vr.NoVerdict]; known {
			out = vr.NoVerdict
		} else {
			out = ""
		}
	}
	return out
}

// verifyRunExecutedRed reports whether a verify run is an EXECUTED red for
// verifyGateNoVerdictOnly's guard (#5812, binding condition C1): a failed
// run that is NOT a known no-verdict. An undeclared run judged the tree
// unless it exited 75 (EX_TEMPFAIL, itself no-verdict under the ADR-102
// exit-code contract). A run whose no_verdict is outside the closed set is
// counted as an executed red, so an unknown value fails closed.
func verifyRunExecutedRed(vr bundle.VerifyRunEvidence) bool {
	if vr.Outcome != "failed" {
		return false
	}
	if vr.NoVerdict == "" {
		return vr.ExitCode != verifyExitTempFail
	}
	_, known := verifyNoVerdictDispositions[vr.NoVerdict]
	return !known
}

// verifyGateNoVerdictOnly reports whether a failed policy re-evaluation is
// the #5812 runner-declared no-verdict signature: an implement stage whose
// committed-tree verify reported `failed` because every non-passing,
// non-superseded verify run declares a closed-set no_verdict (the gate
// never executed, its deadline killed it, or it could not take the verify
// lock), and where the resulting verification_reported violation is the
// SOLE cause of the failure. The caller routes it to a retryable category C
// instead of an un-redrivable B, agreeing with the runner's own category C.
//
// It fails closed — returning false and preserving the category B — when:
//   - the stage can't be read or isn't an implement stage,
//   - the bundle carries no verification signal, or its outcome is anything
//     but `failed`,
//   - gate_evidence can't be extracted,
//   - any non-passing, non-superseded run has an empty or unknown
//     no_verdict (an undeclared exit -1 stays B),
//   - any such declared run has an empty head_sha,
//   - no run declared at all,
//   - an EXECUTED red (verifyRunExecutedRed; superseded runs included)
//     shares a declared run's head_sha, or its non-empty tree_sha equals a
//     declared run's tree_sha (binding condition C1): that tree was judged
//     red, so the later no-verdict does not make it unjudged, or
//   - any violation is not exactly the verification_reported violation for
//     this signal (exact Detail equality against
//     policy.VerificationNotPassedDetail), or there is none.
func (s *Server) verifyGateNoVerdictOnly(ctx context.Context, stageID uuid.UUID, bundleBytes []byte, violations []policy.Violation) bool {
	stage, err := s.cfg.RunRepo.GetStage(ctx, stageID)
	if err != nil || stage.Type != run.StageTypeImplement {
		return false
	}
	sig := verificationSignalFromBundle(bundleBytes)
	if sig == nil || sig.Outcome != "failed" {
		return false
	}
	ev, err := bundle.ExtractGateEvidence(bundleBytes)
	if err != nil {
		return false
	}
	heads := map[string]struct{}{}
	trees := map[string]struct{}{}
	for _, vr := range ev.VerifyRuns {
		if vr.Superseded || vr.Outcome == "passed" {
			continue
		}
		if _, known := verifyNoVerdictDispositions[vr.NoVerdict]; !known {
			return false
		}
		if vr.HeadSHA == "" {
			return false
		}
		heads[vr.HeadSHA] = struct{}{}
		if vr.TreeSHA != "" {
			trees[vr.TreeSHA] = struct{}{}
		}
	}
	if len(heads) == 0 {
		return false
	}
	for _, vr := range ev.VerifyRuns {
		if !verifyRunExecutedRed(vr) {
			continue
		}
		if _, same := heads[vr.HeadSHA]; same {
			return false
		}
		// trees never holds "": an empty tree_sha matches nothing.
		if _, same := trees[vr.TreeSHA]; same {
			return false
		}
	}
	want := policy.VerificationNotPassedDetail(sig)
	for _, v := range violations {
		if v.Constraint != "required_outcomes" || v.Detail != want {
			return false
		}
	}
	return len(violations) > 0
}

// advanceAfterFailure invokes the orchestrator to walk the run's
// state machine after a stage has transitioned terminally. Errors
// are logged but never unwind the caller — the audit log is the
// canonical signal that the stage failed; a stuck run is the kind
// of bug we want surfaced via /v0/runs (state != pending) rather
// than via a 500 on the upload that already wrote the audit row.
func (s *Server) advanceAfterFailure(r *http.Request, runID, stageID uuid.UUID) {
	// Fix-up recovery (#788): if this terminal failure is a failed fix-up
	// re-dispatch, restore the run to its pre-fix-up review gate instead
	// of failing it. maybeRecoverFixupFailure un-fails the implement stage
	// + re-parks the review stage and returns true; we then SKIP the
	// run-failing Advance so the run stays `running` at its gate. This is
	// the single chokepoint for the cat-A agent-fail path, the cat-B
	// implement-review gating-reject path, and failStageCategoryB/C — all
	// funnel through here. A non-recovery failure (the common case) returns
	// false and the orchestrator Advance below runs unchanged.
	//
	// ORDERING (#3202): conflict-resolution recovery is consulted FIRST, and
	// this call site must agree with failPullRequestStage's, which is the
	// other chokepoint the same failure can arrive at. A stage can carry BOTH
	// trigger categories — an ordinary fix-up earlier in its life, a
	// conflict-resolution pass now — and each recovery reads a DIFFERENT set
	// of restore anchors out of its OWN trigger payload. Consulting the fix-up
	// anchor first would restore a failed conflict-resolution pass from the
	// STALE fix-up trigger's prior_state and re-parked review stage.
	// maybeRecoverConflictResolutionFailure returns false whenever there is no
	// LIVE conflict-resolution trigger (including one an earlier failure
	// already consumed), so an ordinary fix-up failure falls through
	// unchanged.
	//
	// Unlike the PR-report path there is no runner-supplied refusal reason
	// here — this chokepoint carries a cat-A/B/C stage failure — so the stage's
	// own recorded failure category and reason are passed through instead,
	// which is what the stage_conflict_resolution_failed entry records.
	//
	// The stage is in another attempt: this failure decides nothing about the run
	// any more, and Advance would start what comes after the stage.
	if s.stageReopened(r.Context(), stageID) {
		return
	}
	if s.maybeRecoverConflictResolutionFailure(r.Context(), runID, stageID,
		s.stageFailureReason(r.Context(), stageID)) {
		return
	}
	if s.maybeRecoverFixupFailure(r.Context(), runID, stageID) {
		return
	}
	if s.cfg.Orchestrator == nil {
		return
	}
	if _, err := s.cfg.Orchestrator.Advance(r.Context(), runID); err != nil {
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
			"trace upload: orchestrator advance after stage failure failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()),
		)
		return
	}

	// Board-state sync (#1012): when the Advance drove the RUN itself to a
	// terminal failed state, move the work item to the blocked canonical state.
	// Guarded on the run being failed — a stage failure that leaves sibling
	// stages running must not park the card in Blocked. Best-effort; the run is
	// already failed, so a board miss never changes the outcome.
	if rn, err := s.cfg.RunRepo.GetRun(r.Context(), runID); err == nil && rn.State == run.StateFailed {
		s.boardTransitionForRun(r.Context(), rn, lifecycleRunFailed)
	}
}

// stageFailureReason renders the stage's recorded failure category + reason
// into the sentence the conflict-resolution failure entry records, so a
// budget-spent 422 on the NEXT rebase invocation can name what the pass
// actually failed with (#3202). Falls back to a NAMED unavailable-reason
// sentence rather than an empty string: a refusal that names no reason at all
// reads as a missing field, whereas "the stage failed with no recorded reason"
// is the honest answer.
func (s *Server) stageFailureReason(ctx context.Context, stageID uuid.UUID) string {
	const unknown = "the conflict-resolution pass stage failed with no recorded failure reason"
	if s.cfg.RunRepo == nil {
		return unknown
	}
	stage, err := s.cfg.RunRepo.GetStage(ctx, stageID)
	if err != nil || stage == nil {
		return unknown
	}
	cat, reason := "", ""
	if stage.FailureCategory != nil {
		cat = string(*stage.FailureCategory)
	}
	if stage.FailureReason != nil {
		reason = *stage.FailureReason
	}
	switch {
	case cat != "" && reason != "":
		return "the conflict-resolution pass stage failed (category " + cat + "): " + reason
	case reason != "":
		return "the conflict-resolution pass stage failed: " + reason
	case cat != "":
		return "the conflict-resolution pass stage failed (category " + cat + ") with no recorded reason"
	default:
		return unknown
	}
}

// emitRuntimeObserved appends a runtime_observed audit entry after an
// implement stage's trace upload. It extracts actual timing from the bundle
// and compares to the plan's predicted_runtime_minutes to build calibration
// data operators and agents can consume via GET /v0/calibration.
//
// All errors are logged at WARN; the helper never unwinds the caller because
// the trace is already stored and audited. Exits early when:
//   - RunRepo or AuditRepo is not wired
//   - stage lookup fails or stage.Type != implement
//   - bundle has fewer than two intermediate events (timing unavailable)
//   - no approved plan exists for the run (plan-less or mid-flight race)
func (s *Server) emitRuntimeObserved(ctx context.Context, runID, stageID uuid.UUID, bundleBytes []byte, outcome string) {
	if s.cfg.RunRepo == nil || s.cfg.AuditRepo == nil {
		return
	}
	stage, err := s.cfg.RunRepo.GetStage(ctx, stageID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"runtime calibration: get stage failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
		return
	}
	if stage.Type != run.StageTypeImplement {
		return
	}
	startedAt, endedAt, ok := bundle.ExtractTiming(bundleBytes)
	if !ok {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"runtime calibration: insufficient timing events in bundle",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()))
		return
	}
	planArtifact, err := s.loadApprovedPlanForRun(ctx, runID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"runtime calibration: load plan failed",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()))
		return
	}
	if planArtifact == nil {
		return
	}

	actualDuration := endedAt.Sub(startedAt)
	actualSeconds := actualDuration.Seconds()
	actualMinutes := actualDuration.Minutes()
	predictedMinutes := float64(planArtifact.PredictedRuntimeMinutes)
	deltaMinutes := actualMinutes - predictedMinutes

	// Stamp the resolved implement model {value, source} (#1013) onto the
	// EXISTING runtime_observed kind so per-model-per-complexity calibration
	// history accumulates without a new audit surface. Empty value/source means
	// today's default spawn — the keys are still emitted (omitempty-free) so the
	// calibration reader can distinguish "default spawn" from a missing field.
	rm := s.resolvedImplementModelForRunID(ctx, runID)

	payload, _ := json.Marshal(map[string]any{
		"stage_type":            string(stage.Type),
		"predicted_minutes":     predictedMinutes,
		"confidence":            string(planArtifact.PredictedRuntimeConfidence),
		"actual_seconds":        actualSeconds,
		"actual_minutes":        actualMinutes,
		"delta_minutes":         deltaMinutes,
		"outcome":               outcome,
		"resolved_model":        rm.Value,
		"resolved_model_source": string(rm.Source),
	})

	systemKind := audit.ActorKind("system")
	if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  "runtime_observed",
		ActorKind: &systemKind,
		Payload:   payload,
	}); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"runtime calibration: append audit entry failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
	}
}

// traceManifestAgent returns the provider the bundle's signed manifest reports,
// for the trace_uploaded audit (#5095), or "" when the audit should omit it. It
// is an exact match on the closed provider set the runner's selectInvoker
// accepts, so an unreadable bundle and an absent, empty, oversized or
// unrecognized value all omit the key and leave trace ingest unchanged. Whoever
// holds a run's signing key writes this value, so nothing else from it reaches
// the audit chain.
//
// This is manifest-reported metadata, not independent proof of which binary ran.
// Read it with the stage's executor.ref and the runner_started event's
// agent_kind, agent_binary and agent_version; together they make a direct
// `fishhawk-runner --agent` override visible.
func traceManifestAgent(body []byte) string {
	manifest, err := bundle.ExtractManifest(body)
	if err != nil {
		return ""
	}
	switch manifest.Agent {
	case "claude-code", "codex", "antigravity":
		return manifest.Agent
	default:
		return ""
	}
}

// runnerKindResolver locks the channel observed at host admission or in a
// signed trace. Trace ingestion treats reconciliation as best effort. A host
// marker must confirm the channel before authorizing a spawn.
type runnerKindResolver interface {
	ResolveRunnerKind(ctx context.Context, runID uuid.UUID, observed string) (run.RunnerKindResolution, error)
}

// reconcileRunnerKind reads the bundle manifest's self-reported execution
// channel and reconciles it against the run's persisted runner_kind
// (#1346 / ADR-045), returning the resolution so the caller can stamp the
// trace_uploaded audit and emit the guardrail audit entry.
//
// Best-effort throughout — the trace is already stored by the time this
// runs, so every degradation returns the zero RunnerKindResolution (a
// no-op the caller treats as "nothing to reconcile") rather than failing
// the upload:
//   - RunRepo nil, or it doesn't implement runnerKindResolver → no-op.
//   - manifest unparsable, or it carries no runner_kind (legacy bundle) →
//     no-op (no WARN for the ordinary no-report case).
//   - ResolveRunnerKind errors → WARN-log, no-op.
func (s *Server) reconcileRunnerKind(ctx context.Context, runID uuid.UUID, body []byte) run.RunnerKindResolution {
	if s.cfg.RunRepo == nil {
		return run.RunnerKindResolution{}
	}
	resolver, ok := s.cfg.RunRepo.(runnerKindResolver)
	if !ok {
		return run.RunnerKindResolution{}
	}
	manifest, err := bundle.ExtractManifest(body)
	if err != nil || manifest.RunnerKind == "" {
		// A legacy / channel-less bundle carries no self-report; that is the
		// ordinary back-compat case, not an error worth a WARN.
		return run.RunnerKindResolution{}
	}
	res, err := resolver.ResolveRunnerKind(ctx, runID, manifest.RunnerKind)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"trace upload: resolve runner_kind failed — leaving runner_kind unreconciled",
			slog.String("run_id", runID.String()),
			slog.String("observed", manifest.RunnerKind),
			slog.String("error", err.Error()))
		return run.RunnerKindResolution{}
	}
	return res
}

// emitRunnerKindReconcileAudit records a corrected hint or a conflict with
// a locked channel. A matching observation leaves the audit chain unchanged.
func (s *Server) emitRunnerKindReconcileAudit(ctx context.Context, runID, stageID uuid.UUID, res run.RunnerKindResolution) {
	if s.cfg.AuditRepo == nil {
		return
	}
	var category string
	var fields map[string]any
	switch {
	case res.Mismatch:
		category = "runner_kind_mismatch"
		fields = map[string]any{
			"run_id":   runID.String(),
			"stage_id": stageID.String(),
			"declared": res.Prior,
			"observed": res.Observed,
		}
	case res.Changed:
		category = "runner_kind_resolved"
		fields = map[string]any{
			"run_id":   runID.String(),
			"stage_id": stageID.String(),
			"from":     res.Prior,
			"to":       res.Locked,
		}
	default:
		return
	}
	payload, _ := json.Marshal(fields)
	systemKind := audit.ActorKind("system")
	if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  category,
		ActorKind: &systemKind,
		Payload:   payload,
	}); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"append runner_kind reconciliation audit failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("category", category),
			slog.String("error", err.Error()))
	}
}

// runCostRecorder is the optional capability the trace handler uses to
// accumulate the per-run cost rollup + pin the resolved model id
// (#649). The Postgres run repository implements it; it is deliberately
// NOT part of run.Repository so the many test fakes that don't roll
// cost need no stub. The trace handler asserts for it at runtime and
// skips the rollup (warn-only) when the wired RunRepo doesn't satisfy
// it — consistent with the rest of this handler's best-effort posture.
type runCostRecorder interface {
	AddRunCost(ctx context.Context, runID uuid.UUID, deltaUSD float64, resolvedModel string) (*run.Run, error)
}

// recordCost reads the trace bundle's manifest, computes the estimated
// cost of its model usage via the shared pricing table, writes a
// cost_recorded audit entry tying the figure to the run, and
// accumulates the per-run total (pinning the resolved model id) when
// the RunRepo supports it (#649).
//
// This MUST be invoked once per stage bundle, not once per variant
// upload (#678). The caller gates it on the raw variant; the runner
// ships both the raw and redacted variant of the same bundle with
// identical manifest token counts, so calling this on every variant
// double-counts the cost. Do not move this call out from under the
// raw-variant guard without re-introducing the 2x double-count.
//
// Every step is best-effort: the bundle is already stored + audited by
// the time this runs, so a missing/unparsable manifest, a nil
// AuditRepo, an audit-write failure, or a RunRepo that doesn't
// implement runCostRecorder all log at WARN (or silently no-op) and
// never unwind the upload. An unknown model id is recorded at usd=0
// with known_model=false rather than guessed.
//
// Likewise, a manifest that carries no usable token split (a backend
// that did not report usage, leaving both token counts zero) is
// recorded honestly at usd=0 with known_usage=false rather than a
// silent $0 indistinguishable from a real tiny run — symmetric with
// recordReviewerCost's known_usage contract (#682).
func (s *Server) recordCost(ctx context.Context, runID, stageID uuid.UUID, bundleBytes []byte) {
	if s.cfg.AuditRepo == nil {
		return
	}
	manifest, err := bundle.ExtractManifest(bundleBytes)
	if err != nil {
		// Malformed / non-manifest bundle (e.g. legacy fixtures). The
		// agent_failed path logs its own parse miss; here we stay quiet
		// at debug since a bundle with no manifest carries no token
		// counts to price.
		s.cfg.Logger.LogAttrs(ctx, slog.LevelDebug,
			"cost rollup: manifest unavailable — skipping cost record",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
		return
	}

	// Price the agent-stage bundle cache-aware (ADR-044 / #1349): the manifest's
	// InputTokens is the FRESH (cache-exclusive) input, with the cache-served
	// read and cache-creation write portions carried separately. FromManifestWithCache
	// prices fresh input + output at the flat rates plus cache read at the family
	// discount and cache write at the premium; an older bundle without the cache
	// fields decodes them to 0 and prices identically to the flat FromManifest.
	rec := cost.FromManifestWithCache(manifest.Model, manifest.InputTokens,
		manifest.CacheReadInputTokens, manifest.CacheWriteInputTokens, manifest.OutputTokens)

	// Infer whether the backend reported usage from the token split. A
	// real invocation always has >0 tokens, so an all-zero manifest means the
	// backend did not report usage — record it at usd=0 rather than a
	// guessed/priced figure (mirroring recordReviewerCost's usage.Known
	// override and the known_model=false contract). #682. Any of the four
	// token buckets being positive counts as usage reported (#1349): a fully
	// cache-served invocation can have zero fresh input/output yet real spend.
	knownUsage := manifest.InputTokens > 0 || manifest.OutputTokens > 0 ||
		manifest.CacheReadInputTokens > 0 || manifest.CacheWriteInputTokens > 0
	if !knownUsage {
		rec.USD = 0
	}

	// Stamp the resolved implement model {value, source} (#1013) alongside the
	// agent-reported `model` (rec.Model) on the EXISTING cost_recorded kind, so
	// per-model spend calibration can attribute cost to the rung that chose the
	// model. Kept under distinct `resolved_model*` keys so it never clobbers the
	// agent-reported `model`. Empty value/source means today's default spawn.
	rm := s.resolvedImplementModelForRunID(ctx, runID)

	// content_hash is the bundle-identity stamp per-stage cost summation dedups
	// on (E48.55 / #2328). It is sha256Hex over the SAME bundleBytes the upload
	// handler hashes (trace.go's contentHash), so the two values are
	// byte-identical by construction — no signature change, no caller
	// compile-break. A repeated raw POST of the same bundle (a runner retry, an
	// operator re-POST) would otherwise append a SECOND cost_recorded row and
	// let a naive stage sum manufacture a breach that never happened;
	// sumStageCostUSD counts each distinct content_hash at most once.
	ch := sha256Hex(bundleBytes)

	// cache_read_input_tokens / cache_write_input_tokens are added ADDITIVELY
	// (#1349) alongside the unchanged input_tokens (FRESH/cache-exclusive) and
	// output_tokens keys, so the read/write split is on the ledger and
	// sumRunTokens can include the cache buckets. Older readers ignore the new
	// keys; older bundles emit them as 0.
	payload, _ := json.Marshal(map[string]any{
		"model":                    rec.Model,
		"input_tokens":             rec.InputTokens,
		"output_tokens":            rec.OutputTokens,
		"cache_read_input_tokens":  rec.CacheReadInputTokens,
		"cache_write_input_tokens": rec.CacheWriteInputTokens,
		"usd":                      rec.USD,
		"known_model":              rec.KnownModel,
		"known_usage":              knownUsage,
		"pricing_as_of":            rec.PricingAsOf,
		"estimated":                true,
		"resolved_model":           rm.Value,
		"resolved_model_source":    string(rm.Source),
		"content_hash":             ch,
	})
	systemKind := audit.ActorKind("system")
	if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: s.nowFunc().UTC(),
		Category:  "cost_recorded",
		ActorKind: &systemKind,
		Payload:   payload,
	}); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"cost rollup: append cost_recorded audit entry failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
		// Fall through: still try to accumulate the run-record total so
		// the rollup doesn't silently drift from the (failed) audit row.
	}

	// Spend-anomaly check (#649). The cost_recorded entry is now part of
	// the ledger, so re-read the recent cost history (across runs) and
	// warn if the current hour is a multiple above the rolling average.
	// Warn-only: it never gates the upload.
	s.checkSpendAlert(ctx, runID, stageID, rec.Model)

	// Ground-truth pricing-coverage check (#1870). The cost_recorded entry
	// carries known_model/known_usage; re-read the recent ledger and warn
	// (once per window) if any dispatched model is unpriced or reported no
	// usage. Warn-only, best-effort, exactly like checkSpendAlert: it never
	// gates the upload.
	s.checkUnpricedModel(ctx, runID, stageID, rec.Model)

	recorder, ok := s.cfg.RunRepo.(runCostRecorder)
	if !ok {
		return
	}
	if _, err := recorder.AddRunCost(ctx, runID, rec.USD, rec.Model); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"cost rollup: accumulate per-run cost total failed",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()))
	}

	// Advisory periodic-budget check (#688). Placed AFTER AddRunCost so
	// the period sum (SumWorkflowCostInRange over runs.cost_usd_total)
	// already includes this bundle's cost — a check before the increment
	// would miss the very crossing this bundle triggers and fire one
	// bundle late. Warn-only and best-effort, like checkSpendAlert.
	s.checkBudgetAlerts(ctx, runID, stageID)
}

// reviewerInputTokenWarnCeiling is the per-invocation known FRESH
// (cache-exclusive) input-token level above which recordReviewerCost
// WARN-logs (#995). Usage.InputTokens is normalized to cache-exclusive for
// every adapter (#1010), so this ceiling fires on genuine fresh-token
// blowups and is no longer false-tripped by a heavily-cached codex review
// whose raw cache-inclusive total is large. A review invocation reads one
// server-composed prompt (plan/diff + instructions), so a six-figure fresh
// count signals a context-assembly blowup (e.g. an agentic reviewer
// exploring its cwd across many turns), not a big artifact. Observability
// only — the cost is still priced and recorded.
const reviewerInputTokenWarnCeiling = 100_000

// reviewerTotalInputTokenWarnCeiling is the companion ceiling on the TOTAL
// input-side count (fresh + cached, #1010): it catches a runaway total
// context under heavy caching that the fresh ceiling no longer sees. Seeded
// by the observed 689k-total / ~572k-cached codex review (run 0a0765ff) —
// that run still trips it, while a normal cached review does not. Advisory
// (WARN-only), like the fresh ceiling.
const reviewerTotalInputTokenWarnCeiling = 500_000

// recordReviewerCost prices and records the cost of one advisory reviewer
// (plan-review / implement-review) agent invocation (#681). Unlike runner
// stage agents, reviewer agents run server-side inside fishhawkd and never
// ship a trace bundle, so their tokens never reach recordCost — this is the
// single seam that captures them, at the reviewer CONTRACT boundary.
//
// It is called from the per-reviewer review loop at the plan_reviewed /
// implement_reviewed call site with the usage the adapter reported through
// planreview.ReviewVerdict.Usage — never branching on which backend ran.
// source is "plan_review" or "implement_review" so reviewer cost is
// distinguishable from runner stage-agent cost (which carries no source).
//
// Graceful degradation: a backend that could not report usage leaves
// usage.Known false (with zero-value tokens), so the record lands at usd=0
// with known_usage=false rather than a guessed figure — mirroring the
// unknown-model known_model=false contract in recordCost.
//
// Best-effort throughout, like recordCost: the advisory review verdict is
// already recorded by the time this runs, so a nil AuditRepo, an audit-write
// failure, or a RunRepo that doesn't implement runCostRecorder all log at
// WARN (or silently no-op) and never unwind the review. It deliberately does
// NOT call checkSpendAlert — reviewer cost_recorded entries are swept by the
// next runner-triggered checkSpendAlert, which re-reads all cost_recorded
// entries across runs.
//
// It deliberately passes "" as resolvedModel to AddRunCost (#684): the
// reviewer is an auxiliary agent that runs AFTER the stage trace ships, so a
// non-empty model here would make the reviewer the last writer of the G6
// reproducibility pin (runs.resolved_model) and clobber the stage-agent pin.
// The empty string hits the CASE-WHEN-empty ELSE branch in AddRunCost
// (run/queries.sql), folding reviewer cost into cost_usd_total while leaving
// resolved_model untouched. Only recordCost (the stage agent) pins it.
func (s *Server) recordReviewerCost(ctx context.Context, runID, stageID uuid.UUID, model string, usage planreview.Usage, source string) {
	if s.cfg.AuditRepo == nil {
		return
	}

	// cost.FromManifest stays the source for the Record metadata (Model,
	// KnownModel, PricingAsOf) — it is out of scope this slice (the agent
	// path; slice 2). The reviewer USD is then OVERRIDDEN with the
	// cache-aware total (#1343): fresh input + output priced exactly as
	// FromManifest, plus cache-read at the discount and cache-write at the
	// premium. CostWithCache(model, in, 0, 0, out) reduces exactly to the
	// flat Cost FromManifest uses, so a no-cache reviewer is unaffected.
	rec := cost.FromManifest(model, usage.InputTokens, usage.OutputTokens)
	if usage.Known {
		if usd, ok := pricing.CostWithCache(model, usage.InputTokens, usage.CacheReadInputTokens, usage.CacheWriteInputTokens, usage.OutputTokens); ok {
			rec.USD = usd
		}
	} else {
		// The backend could not report usage; record the cost at 0 rather
		// than pricing zero-value tokens that might be wrong.
		rec.USD = 0
	}

	// Context-assembly blowup tripwire (#995): a known FRESH (cache-exclusive,
	// #1010) input-token count past the ceiling is anomalous for a single
	// composed review prompt. WARN so the next ~400k-fresh-token review is
	// loud, not a silent ledger line.
	if usage.Known && usage.InputTokens > reviewerInputTokenWarnCeiling {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"reviewer cost: input tokens exceed warn ceiling — possible context-assembly blowup",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("source", source),
			slog.String("model", model),
			slog.Int("input_tokens", usage.InputTokens),
			slog.Int("turns", usage.Turns),
			slog.Int("ceiling", reviewerInputTokenWarnCeiling))
	}

	// Companion total-context tripwire (#1010): fresh + cached past the
	// higher ceiling means a runaway total context that heavy caching kept
	// off the fresh ceiling — still worth a loud line.
	cachedInputTokens := usage.CachedInputTokens()
	totalInputTokens := usage.InputTokens + cachedInputTokens
	if usage.Known && totalInputTokens > reviewerTotalInputTokenWarnCeiling {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"reviewer cost: total input tokens (fresh + cached) exceed warn ceiling — runaway total context",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("source", source),
			slog.String("model", model),
			slog.Int("total_input_tokens", totalInputTokens),
			slog.Int("input_tokens", usage.InputTokens),
			slog.Int("cached_input_tokens", cachedInputTokens),
			slog.Int("turns", usage.Turns),
			slog.Int("ceiling", reviewerTotalInputTokenWarnCeiling))
	}

	// turns / cached_input_tokens / cache_read_input_tokens /
	// cache_write_input_tokens / total_input_tokens are observability-only
	// (#995/#1010/#1343): turns exposes a multi-turn agentic blowup;
	// input_tokens is the normalized FRESH (cache-exclusive) count for every
	// adapter; cached_input_tokens is the summed cache-served total (= read +
	// write via the CachedInputTokens() accessor) kept for back-compat, with
	// cache_read_input_tokens / cache_write_input_tokens added ADDITIVELY for
	// the read/write split; and total_input_tokens (= fresh + cached)
	// preserves the raw input-side total. USD is now cache-aware (priced via
	// pricing.CostWithCache above).
	payload, _ := json.Marshal(map[string]any{
		"model":                    rec.Model,
		"input_tokens":             rec.InputTokens,
		"output_tokens":            rec.OutputTokens,
		"cached_input_tokens":      cachedInputTokens,
		"cache_read_input_tokens":  usage.CacheReadInputTokens,
		"cache_write_input_tokens": usage.CacheWriteInputTokens,
		"total_input_tokens":       totalInputTokens,
		"turns":                    usage.Turns,
		"usd":                      rec.USD,
		"known_model":              rec.KnownModel,
		"known_usage":              usage.Known,
		"pricing_as_of":            rec.PricingAsOf,
		"source":                   source,
		"estimated":                true,
	})
	systemKind := audit.ActorKind("system")
	if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  "cost_recorded",
		ActorKind: &systemKind,
		Payload:   payload,
	}); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"reviewer cost: append cost_recorded audit entry failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("source", source),
			slog.String("error", err.Error()))
		// Fall through: still try to accumulate the run-record total so the
		// rollup doesn't silently drift from the (failed) audit row.
	}

	recorder, ok := s.cfg.RunRepo.(runCostRecorder)
	if !ok {
		return
	}
	if _, err := recorder.AddRunCost(ctx, runID, rec.USD, ""); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"reviewer cost: accumulate per-run cost total failed",
			slog.String("run_id", runID.String()),
			slog.String("source", source),
			slog.String("error", err.Error()))
	}
}

// checkSpendAlert reads the recent cost_recorded audit history across
// all runs, evaluates the current hour's spend against the rolling
// average of prior hours, and emits a spend_alert audit entry when the
// current hour exceeds the configured multiple (#649).
//
// It is warn-only and best-effort throughout: the trace upload is
// already stored, audited, and cost-recorded by the time this runs, so
// a ListAll failure, an empty/insufficient history, or an audit-write
// failure all log at WARN (or silently no-op) and never unwind the
// upload. The detector itself (spendalert.Evaluate) suppresses alerts
// until a baseline exists, so a fresh deployment stays quiet.
//
// triggeringModel is the resolved model id of the bundle that pushed
// the current hour over the line; it's recorded on the alert so an
// operator can see which agent's usage drove the spike.
func (s *Server) checkSpendAlert(ctx context.Context, runID, stageID uuid.UUID, triggeringModel string) {
	if s.cfg.AuditRepo == nil {
		return
	}

	category := "cost_recorded"
	entries, err := s.cfg.AuditRepo.ListAll(ctx, audit.ListAllParams{Category: &category})
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"spend alert: list cost_recorded entries failed — skipping check",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()))
		return
	}

	samples := make([]spendalert.Sample, 0, len(entries))
	for _, e := range entries {
		var p struct {
			USD float64 `json:"usd"`
		}
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			continue
		}
		samples = append(samples, spendalert.Sample{Time: e.Timestamp, USD: p.USD})
	}

	d := spendalert.Evaluate(samples, s.nowFunc().UTC(), s.cfg.SpendAlertMultiple)
	if !d.Tripped {
		return
	}

	s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
		"spend alert: current hour spend exceeds rolling average",
		slog.String("run_id", runID.String()),
		slog.Float64("latest_hour_usd", d.LatestHourUSD),
		slog.Float64("rolling_avg_usd", d.RollingAvgUSD),
		slog.Float64("ratio", d.Ratio),
		slog.Float64("multiple", d.Multiple))

	payload, _ := json.Marshal(map[string]any{
		"latest_hour_usd":   d.LatestHourUSD,
		"rolling_avg_usd":   d.RollingAvgUSD,
		"ratio":             d.Ratio,
		"multiple":          d.Multiple,
		"prior_hours":       d.PriorHours,
		"latest_hour_start": d.LatestHourStart.Format(time.RFC3339),
		"triggering_model":  triggeringModel,
	})
	systemKind := audit.ActorKind("system")
	if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  "spend_alert",
		ActorKind: &systemKind,
		Payload:   payload,
	}); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"spend alert: append spend_alert audit entry failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
	}
}

// categoryUnpricedModelAlert / categoryAgentRequestFailedAlert are the two
// warn-only alert categories checkUnpricedModel emits. They are DISJOINT by
// construction (#2494): a cost row whose model id is a bracket-wrapped
// placeholder ("<synthetic>") records a request that never reached a model
// and is reported as agent_request_failed_alert with the token-ratio
// evidence, leaving unpriced_model_alert to mean only what it says — a real
// model with no price. Both are registered in audit.KnownCategories, so
// fishhawk_await_audit can be armed on either.
const (
	categoryUnpricedModelAlert      = "unpriced_model_alert"
	categoryAgentRequestFailedAlert = "agent_request_failed_alert"
)

// checkUnpricedModel reads the recent cost_recorded audit history across
// all runs and emits a warn-only unpriced_model_alert when a dispatched
// model recorded a cost row it could not price — either the model id was
// absent from the pricing table (known_model=false) or the backend
// reported no usable usage (known_usage=false) (#1870). Per ADR-044 the
// pricing table stays human-authoritative — this alarms, it never
// auto-prices.
//
// It ALSO emits the sibling agent_request_failed_alert (#2494) when an
// in-window cost row carried a failed-request placeholder model id, with
// the token-ratio evidence (fresh input, cache read/write, output, derived
// cache-read ratio) that makes the diagnosis legible. The two emits are
// INDEPENDENT: either, both, or neither can fire on one call.
//
// It is warn-only and best-effort throughout, identical in posture to
// checkSpendAlert: the trace upload is already stored, audited, and
// cost-recorded by the time this runs, so a ListAll failure (samples OR
// prior-alert read) or an AppendChained failure all log at WARN and
// return — never propagated, never unwinding the cost_recorded append or
// the upload.
//
// The ListAll -> Evaluate -> AppendChained sequence is deliberately NOT
// serialized or locked: the dedup against prior unpriced_model_alert
// entries is noise-reduction, not a correctness invariant, so a rare
// duplicate warn-only alert under two concurrent recordCost calls is
// acceptable noise (mirrors checkSpendAlert's un-serialized best-effort
// shape). triggeringModel is the model of the bundle that drove this
// check; it's recorded on the alert for operator context.
func (s *Server) checkUnpricedModel(ctx context.Context, runID, stageID uuid.UUID, triggeringModel string) {
	if s.cfg.AuditRepo == nil {
		return
	}

	costCategory := "cost_recorded"
	costEntries, err := s.cfg.AuditRepo.ListAll(ctx, audit.ListAllParams{Category: &costCategory})
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"unpriced model: list cost_recorded entries failed — skipping check",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()))
		return
	}

	samples := make([]unpricedmodel.Sample, 0, len(costEntries))
	for _, e := range costEntries {
		var p struct {
			Model                 string `json:"model"`
			KnownModel            bool   `json:"known_model"`
			KnownUsage            bool   `json:"known_usage"`
			InputTokens           int    `json:"input_tokens"`
			CacheReadInputTokens  int    `json:"cache_read_input_tokens"`
			CacheWriteInputTokens int    `json:"cache_write_input_tokens"`
			OutputTokens          int    `json:"output_tokens"`
		}
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			continue
		}
		samples = append(samples, unpricedmodel.Sample{
			Time:                  e.Timestamp,
			Model:                 p.Model,
			KnownModel:            p.KnownModel,
			KnownUsage:            p.KnownUsage,
			InputTokens:           p.InputTokens,
			CacheReadInputTokens:  p.CacheReadInputTokens,
			CacheWriteInputTokens: p.CacheWriteInputTokens,
			OutputTokens:          p.OutputTokens,
		})
	}

	// Prior alerts feed the once-per-window dedup, read from BOTH streams so
	// each class dedups against its OWN history (#2494): a prior
	// unpriced_model_alert payload's unpriced_models / unknown_usage_models
	// arrays expand into unpriced-class Alerts, and a prior
	// agent_request_failed_alert payload's failed_request_models array
	// expands into failed-request-class Alerts. They deliberately do NOT
	// cross-suppress — see unpricedmodel.Evaluate.
	priorAlerts, ok := s.priorUnpricedAlerts(ctx, runID)
	if !ok {
		return
	}

	d := unpricedmodel.Evaluate(samples, priorAlerts, s.nowFunc().UTC(), unpricedmodel.Window)

	if d.Tripped {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"unpriced model: dispatched model(s) recorded uncosted rows",
			slog.String("run_id", runID.String()),
			slog.Any("unpriced_models", d.UnpricedModels),
			slog.Any("unknown_usage_models", d.UnknownUsageModels),
			slog.String("triggering_model", triggeringModel))

		modelCount := len(d.UnpricedModels) + len(d.UnknownUsageModels)
		payload, _ := json.Marshal(map[string]any{
			"unpriced_models":      d.UnpricedModels,
			"unknown_usage_models": d.UnknownUsageModels,
			"model_count":          modelCount,
			"triggering_model":     triggeringModel,
			"window_start":         d.WindowStart.Format(time.RFC3339),
			"window_hours":         d.Window.Hours(),
		})
		systemKind := audit.ActorKind("system")
		if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
			RunID:     runID,
			StageID:   &stageID,
			Timestamp: s.nowFunc().UTC(),
			Category:  categoryUnpricedModelAlert,
			ActorKind: &systemKind,
			Payload:   payload,
		}); err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"unpriced model: append unpriced_model_alert audit entry failed",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
				slog.String("error", err.Error()))
		}
	}

	if !d.FailedRequestTripped {
		return
	}

	ev := d.FailedRequestEvidence
	s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
		"agent request failed: cost row(s) carry a placeholder model id, not a model",
		slog.String("run_id", runID.String()),
		slog.Any("failed_request_models", d.FailedRequestModels),
		slog.Float64("cache_read_ratio", ev.CacheReadRatio),
		slog.String("triggering_model", triggeringModel))

	failedPayload, _ := json.Marshal(map[string]any{
		"failed_request_models":    d.FailedRequestModels,
		"model_count":              len(d.FailedRequestModels),
		"triggering_model":         triggeringModel,
		"input_tokens":             ev.InputTokens,
		"cache_read_input_tokens":  ev.CacheReadInputTokens,
		"cache_write_input_tokens": ev.CacheWriteInputTokens,
		"output_tokens":            ev.OutputTokens,
		"cache_read_ratio":         ev.CacheReadRatio,
		"window_start":             d.WindowStart.Format(time.RFC3339),
		"window_hours":             d.Window.Hours(),
	})
	failedKind := audit.ActorKind("system")
	if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: s.nowFunc().UTC(),
		Category:  categoryAgentRequestFailedAlert,
		ActorKind: &failedKind,
		Payload:   failedPayload,
	}); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"agent request failed: append agent_request_failed_alert audit entry failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
	}
}

// priorUnpricedAlerts reads the once-per-window dedup history for BOTH
// alert streams and returns one unpricedmodel.Alert per (model, class)
// occurrence. The bool is false when either read failed — the caller's
// warn-only skip, matching checkUnpricedModel's best-effort posture (the
// upload is already stored and cost-recorded, so a ListAll failure logs
// and returns rather than unwinding anything).
//
// Each stream expands into its OWN class (Alert.FailedRequest), so a prior
// unpriced_model_alert never suppresses a failed-request alert and vice
// versa — the strict-independence decision recorded on
// unpricedmodel.Evaluate.
func (s *Server) priorUnpricedAlerts(ctx context.Context, runID uuid.UUID) ([]unpricedmodel.Alert, bool) {
	var out []unpricedmodel.Alert

	unpricedCategory := categoryUnpricedModelAlert
	unpricedEntries, err := s.cfg.AuditRepo.ListAll(ctx, audit.ListAllParams{Category: &unpricedCategory})
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"unpriced model: list unpriced_model_alert entries failed — skipping check",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()))
		return nil, false
	}
	for _, e := range unpricedEntries {
		var p struct {
			UnpricedModels     []string `json:"unpriced_models"`
			UnknownUsageModels []string `json:"unknown_usage_models"`
		}
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			continue
		}
		for _, m := range p.UnpricedModels {
			out = append(out, unpricedmodel.Alert{Time: e.Timestamp, Model: m})
		}
		for _, m := range p.UnknownUsageModels {
			out = append(out, unpricedmodel.Alert{Time: e.Timestamp, Model: m})
		}
	}

	failedCategory := categoryAgentRequestFailedAlert
	failedEntries, err := s.cfg.AuditRepo.ListAll(ctx, audit.ListAllParams{Category: &failedCategory})
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"unpriced model: list agent_request_failed_alert entries failed — skipping check",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()))
		return nil, false
	}
	for _, e := range failedEntries {
		var p struct {
			FailedRequestModels []string `json:"failed_request_models"`
		}
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			continue
		}
		for _, m := range p.FailedRequestModels {
			out = append(out, unpricedmodel.Alert{Time: e.Timestamp, Model: m, FailedRequest: true})
		}
	}

	return out, true
}

// runCostSummer is the optional capability checkBudgetAlerts uses to
// total a workflow's spend over a calendar period (#688). The Postgres
// run repository implements it; like runCostRecorder it is deliberately
// NOT part of run.Repository so the many test fakes that don't sum cost
// need no stub. The trace handler asserts for it at runtime and skips
// the advisory budget check (warn-only) when the wired RunRepo doesn't
// satisfy it — consistent with the rest of this handler's best-effort
// posture.
type runCostSummer interface {
	SumWorkflowCostInRange(ctx context.Context, repo, workflowID string, from, to time.Time) (float64, error)
}

// evaluateWorkflowBudget runs the shared period-range -> period-sum ->
// evaluate chain for one periodic budget, against the workflow's spend
// in the calendar period containing now (in loc). It is the single
// source of that sequence for both the alert path (checkBudgetAlerts)
// and the display path (runBudgetStatus, GET /v0/runs/{id}/budget).
//
// The bool reports whether the decision is usable: false (with a nil
// error) means the budget's period was unrecognized and the caller must
// skip it rather than bucket into the wrong window. A SumWorkflowCostInRange
// failure is returned as the error.
func evaluateWorkflowBudget(ctx context.Context, summer runCostSummer, repo, workflowID string, b spec.PeriodicBudget, now time.Time, loc *time.Location) (budget.Decision, bool, error) {
	start, end := budget.PeriodRange(b.Period, now, loc)
	if start.IsZero() {
		return budget.Decision{}, false, nil
	}
	spent, err := summer.SumWorkflowCostInRange(ctx, repo, workflowID, start, end)
	if err != nil {
		return budget.Decision{}, false, err
	}
	return budget.Evaluate(spent, b.LimitUSD, b.WarnAt, b.Period, now, loc), true, nil
}

// checkBudgetAlerts evaluates the run's workflow advisory periodic
// budgets (ADR-030 / #688) after the cost_recorded entry has been
// accumulated into runs.cost_usd_total. For each advisory budget on the
// run's cached workflow spec it sums the workflow's spend over the
// current calendar period (timezone-aware in cfg.BudgetLocation),
// evaluates it via budget.Evaluate, and on a warn_at or 100% crossing
// emits a deduped budget_alert audit entry plus a (non-sticky) issue
// comment.
//
// MUST run after AddRunCost: the period sum includes this bundle's cost
// only once the rollup has been incremented, so a check before the
// increment would fire the crossing one bundle late.
//
// Warn-only and best-effort throughout, mirroring checkSpendAlert: it
// never gates, fails, or blocks a run. It no-ops when RunRepo/AuditRepo
// is nil, the RunRepo doesn't implement runCostSummer, the run lookup or
// spec parse fails, the workflow has no budgets, or every budget is
// blocking (blocking enforcement is an admission-time gate — scope item
// 4, a separate follow-up — never this warn path). Every failure
// WARN-logs and returns without unwinding the already-stored cost.
func (s *Server) checkBudgetAlerts(ctx context.Context, runID, stageID uuid.UUID) {
	if s.cfg.RunRepo == nil || s.cfg.AuditRepo == nil {
		return
	}
	summer, ok := s.cfg.RunRepo.(runCostSummer)
	if !ok {
		return
	}
	runRow, err := s.cfg.RunRepo.GetRun(ctx, runID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"budget alert: get run failed — skipping check",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()))
		return
	}
	if len(runRow.WorkflowSpec) == 0 {
		return
	}
	parsed, err := spec.ParseBytes(runRow.WorkflowSpec)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"budget alert: parse cached workflow spec failed — skipping check",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()))
		return
	}
	wf, ok := parsed.Workflows[runRow.WorkflowID]
	if !ok || len(wf.Budgets) == 0 {
		return
	}

	loc := s.cfg.BudgetLocation
	if loc == nil {
		loc = time.UTC
	}
	now := time.Now()

	for _, b := range wf.Budgets {
		// Only advisory budgets surface here. An empty enforcement value
		// defaults to advisory (the spec's documented zero-value), so the
		// blocking admission gate is the single excluded case.
		if b.Enforcement == spec.EnforcementBlocking {
			continue
		}
		// Apply the operator's calibration override (#1371) centrally on a
		// copy of the budget so the period sum is evaluated against — and the
		// alert payload reports — the effective limit, not the raw spec one.
		b.LimitUSD = s.effectiveBudgetLimit(b)
		d, ok, err := evaluateWorkflowBudget(ctx, summer, runRow.Repo, runRow.WorkflowID, b, now, loc)
		if err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"budget alert: sum period spend failed — skipping budget",
				slog.String("run_id", runID.String()),
				slog.String("workflow_id", runRow.WorkflowID),
				slog.String("period", b.Period),
				slog.String("error", err.Error()))
			continue
		}
		if !ok {
			// Unrecognized period — the schema enum makes this
			// unreachable, but don't bucket into the wrong window.
			continue
		}
		// Decide the tier this crossing represents via the single-source
		// escalating ladder (#1371): page > ack_required > over > warn. Each
		// higher tier fires on the bundle that first reached it, deduped
		// per-(workflow,period,tier) by emitBudgetAlert, so the earlier 'warn'
		// / 'over' crossings still emit on their own bundles. budget.Tier's
		// defensive multiple-fallback means a zero-value Config never
		// classifies an ordinary crossing as 'page'.
		tier := budget.Tier(d, s.cfg.BudgetAckMultiple, s.cfg.BudgetPageMultiple)
		if tier == budget.TierOK {
			continue
		}
		s.emitBudgetAlert(ctx, runID, stageID, runRow, b, d, tier)
	}
}

// effectiveBudgetLimit returns the limit the periodic-budget evaluator
// should use for b: the operator's BudgetLimitOverrideUSD when it is
// configured (> 0), else the spec budget's own limit_usd (#1371). It is
// the single application point of the calibration override, reused by both
// the alert path (checkBudgetAlerts) and the display path
// (runBudgetStatus) so the two surfaces cannot drift on which limit they
// report. A zero or negative override (the default) leaves the spec limit
// untouched, byte-identical to pre-#1371 behavior.
func (s *Server) effectiveBudgetLimit(b spec.PeriodicBudget) float64 {
	if s.cfg.BudgetLimitOverrideUSD > 0 {
		return s.cfg.BudgetLimitOverrideUSD
	}
	return b.LimitUSD
}

// budgetAlertSentCategory is the audit category of the cross-run
// comment-delivery dedup marker (#758). It is NOT an issue-comment
// surface: it is an internal, system-actor bookkeeping row written ONLY
// when the advisory budget comment actually landed on the issue, gating
// the COMMENT independently of the budget_alert crossing record. See
// docs/issue-comment-surfaces.md.
const budgetAlertSentCategory = "budget_alert_sent"

// emitBudgetAlert records one crossed (budget, tier) and posts its
// advisory issue comment. The two dedups are deliberately DECOUPLED
// (#758):
//
//   - The budget_alert AUDIT entry is the canonical once-per-period
//     crossing record. It is gated by budgetAlertAlreadyEmitted and
//     written even when the visible comment is suppressed (non-issue
//     run, nil installation), so the SPA's period-spend view and
//     compliance consumers always see the crossing exactly once per
//     (workflow_id, period_start, tier).
//
//   - The COMMENT is gated separately on a budget_alert_sent marker
//     written ONLY when NotifyBudgetAlert actually posts. A crossing
//     recorded on a run that structurally can't comment leaves no
//     marker, so the next capable run still surfaces the comment for the
//     period — fixing the bug where a comment-less first emission
//     poisoned the dedup for the whole period.
//
// Every step is best-effort: a dedup-read failure, an audit-append
// failure, or a notifier failure all WARN-log and never unwind the
// upload.
func (s *Server) emitBudgetAlert(ctx context.Context, runID, stageID uuid.UUID, runRow *run.Run, b spec.PeriodicBudget, d budget.Decision, tier string) {
	periodStart := d.PeriodStart.Format(time.RFC3339)

	// Canonical crossing record: gated ONLY around the budget_alert
	// append so the once-per-period signal is preserved even for
	// non-issue / comment-less runs.
	already, err := s.budgetAlertAlreadyEmitted(ctx, runRow.WorkflowID, periodStart, tier)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"budget alert: dedup read failed — skipping emission",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()))
		return
	}
	if !already {
		payloadMap := map[string]any{
			"workflow_id":  runRow.WorkflowID,
			"repo":         runRow.Repo,
			"period":       b.Period,
			"period_start": periodStart,
			"spent":        d.Spent,
			"limit":        d.Limit,
			"fraction":     d.Fraction,
			"tier":         tier,
			"enforcement":  "advisory",
		}
		if b.WarnAt != nil {
			payloadMap["warn_at"] = *b.WarnAt
		}
		payload, _ := json.Marshal(payloadMap)
		systemKind := audit.ActorKind("system")
		if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
			RunID:     runID,
			StageID:   &stageID,
			Timestamp: time.Now().UTC(),
			Category:  "budget_alert",
			ActorKind: &systemKind,
			Payload:   payload,
		}); err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"budget alert: append budget_alert audit entry failed",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
				slog.String("error", err.Error()))
			// Fall through: still try the comment so the surface fires
			// even when the audit row didn't land.
		}
	}

	if s.issueNotifier == nil {
		return
	}

	// Comment-delivery dedup, decoupled from the crossing record above.
	// Keyed on the budget_alert_sent marker — written only when a
	// comment actually posted — so a comment-less first emission does
	// not suppress a later capable run.
	commentSent, err := s.budgetAlertCommentSent(ctx, runRow.WorkflowID, periodStart, tier)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"budget alert: comment-dedup read failed — skipping comment",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()))
		return
	}
	if commentSent {
		return
	}

	posted, err := s.issueNotifier.NotifyBudgetAlert(ctx, runID, issuecomment.BudgetAlertPayload{
		WorkflowID:  runRow.WorkflowID,
		Period:      b.Period,
		PeriodStart: periodStart,
		Spent:       d.Spent,
		Limit:       d.Limit,
		Fraction:    d.Fraction,
		WarnAt:      b.WarnAt,
		Tier:        tier,
	})
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"budget alert: post issue comment failed",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()))
	}
	if !posted {
		// Comment was suppressed (non-issue run, nil installation,
		// per-run dedup, or a post error). Leave NO budget_alert_sent
		// marker so the next capable run still surfaces the comment.
		return
	}

	// Comment landed — record the cross-run marker so later capable runs
	// dedup the comment for this (workflow_id, period_start, tier).
	sentPayload, _ := json.Marshal(map[string]any{
		"workflow_id":  runRow.WorkflowID,
		"period_start": periodStart,
		"tier":         tier,
	})
	systemKind := audit.ActorKind("system")
	if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  budgetAlertSentCategory,
		ActorKind: &systemKind,
		Payload:   sentPayload,
	}); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"budget alert: append budget_alert_sent marker failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
	}
}

// budgetAlertAlreadyEmitted reports whether a budget_alert audit entry
// already carries the same (workflow_id, period_start, tier) — the
// per-period/per-tier de-dup key. It scans ListAll(category=budget_alert)
// in memory rather than adding a workflow filter to the audit query
// (accepted v0 approach, #688): the budget_alert volume is tiny (at most
// two rows per workflow per period). The key is intentionally not
// repo-scoped, so two repos sharing a workflow_id could suppress each
// other's alert in the same period — accepted for an advisory,
// best-effort surface in v0.
func (s *Server) budgetAlertAlreadyEmitted(ctx context.Context, workflowID, periodStart, tier string) (bool, error) {
	category := "budget_alert"
	entries, err := s.cfg.AuditRepo.ListAll(ctx, audit.ListAllParams{Category: &category})
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		var p struct {
			WorkflowID  string `json:"workflow_id"`
			PeriodStart string `json:"period_start"`
			Tier        string `json:"tier"`
		}
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			continue
		}
		if p.WorkflowID == workflowID && p.PeriodStart == periodStart && p.Tier == tier {
			return true, nil
		}
	}
	return false, nil
}

// budgetAlertCommentSent reports whether the advisory budget COMMENT has
// already been delivered for this (workflow_id, period_start, tier) — the
// cross-run comment-delivery dedup introduced in #758. It scans
// ListAll(category=budget_alert_sent) in memory, the same cheap
// low-volume pattern as budgetAlertAlreadyEmitted (at most two markers
// per workflow per period). This is DISTINCT from budgetAlertAlreadyEmitted:
// that gates the once-per-period budget_alert crossing record (written
// even for comment-less runs); this gates the visible comment on a marker
// written ONLY when a comment actually landed, so a comment-less first
// emission no longer poisons the period. Like the crossing key it is not
// repo-scoped — mirroring the accepted v0 limitation in #688.
func (s *Server) budgetAlertCommentSent(ctx context.Context, workflowID, periodStart, tier string) (bool, error) {
	category := budgetAlertSentCategory
	entries, err := s.cfg.AuditRepo.ListAll(ctx, audit.ListAllParams{Category: &category})
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		var p struct {
			WorkflowID  string `json:"workflow_id"`
			PeriodStart string `json:"period_start"`
			Tier        string `json:"tier"`
		}
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			continue
		}
		if p.WorkflowID == workflowID && p.PeriodStart == periodStart && p.Tier == tier {
			return true, nil
		}
	}
	return false, nil
}

// checkRunBudget enforces the per-run budget tripwire (ADR-030 / #653): the
// whole-run safety rail that lets "the system stop itself" before a runaway
// run overruns silently. After the bundle's cost has been rolled into
// runs.cost_usd_total (#649), it compares the run's cumulative spend — US$
// (the rolled total) and tokens (summed from the cost_recorded ledger) —
// against the operator-configured per-run ceilings. On breach it HALTS the
// run via the cancel transition (SYSTEM actor) and appends a
// run_budget_exceeded audit entry naming the breached dimension and the
// figures, then returns true so the caller short-circuits stage advancement.
//
// Terminal state is `cancelled` by operator decision: a budget tripwire is a
// protective system HALT, not a work failure, and cancelled is non-retryable
// — a runaway run is deliberately NOT auto-redriven (unlike a failed-A/C).
// The audit kind carries the honest reason. There is no Notifier surface;
// this is an internal audit-only signal (see docs/issue-comment-surfaces.md).
//
// Returns false (the run proceeds) when the tripwire is disabled (both
// ceilings <= 0, the default), the deps aren't wired, the run lookup fails,
// or neither dimension is over. Best-effort throughout, consistent with the
// rest of this handler: the bundle is already stored + audited, so a
// transition or audit-write failure WARN-logs and never unwinds the upload.
// On a transition failure (e.g. the run is already terminal) it still returns
// true — a detected breach must never dispatch further work.
func (s *Server) checkRunBudget(ctx context.Context, runID, stageID uuid.UUID) bool {
	// Fast path: tripwire disabled (operator opt-in; default 0 = off). Skip
	// every read so the default deployment pays nothing for the rail.
	if s.cfg.MaxRunUSD <= 0 && s.cfg.MaxRunTokens <= 0 {
		return false
	}
	if s.cfg.RunRepo == nil || s.cfg.AuditRepo == nil {
		return false
	}
	runRow, err := s.cfg.RunRepo.GetRun(ctx, runID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"run budget: get run failed — skipping tripwire",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()))
		return false
	}

	// Aggregate cost + tokens across the decomposition family (E24.6 /
	// #1146): a wide fan-out can blow the run budget even when no single
	// child is over, so the tripwire sums the parent + every child. A
	// non-decomposed run's family is just itself (familyRuns returns
	// [runRow]), so its figure is byte-identical to the pre-#1146 single-run
	// behavior.
	family := s.familyRuns(ctx, runRow)
	var costUSD float64
	var tokens int64
	for _, m := range family {
		costUSD += m.CostUSDTotal
		tokens += s.sumRunTokens(ctx, m.ID)
	}

	d := budget.EvaluateRun(costUSD, tokens, s.cfg.MaxRunUSD, s.cfg.MaxRunTokens)
	if !d.Over {
		return false
	}

	// Halt: cancel transition (SYSTEM actor) + run_budget_exceeded audit.
	if _, err := s.cfg.RunRepo.TransitionRun(ctx, runID, run.StateCancelled); err != nil {
		// Already terminal or a repo error. The breach is real, so we still
		// short-circuit (return true) — but skip the audit append to avoid a
		// spurious run_budget_exceeded entry on a run we couldn't halt.
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"run budget: cancel transition failed — run already terminal or repo error",
			slog.String("run_id", runID.String()),
			slog.String("dimension", d.Dimension),
			slog.String("error", err.Error()))
		return true
	}
	// #3389: the halt cancelled the run; an approved scenario retirement whose
	// acceptance stage never spawned is dropped by it. Best-effort record.
	s.recordAcceptanceRetirementsDroppedOnCancel(ctx, runID, cancelSourceRunBudget)
	// #4186: the halt cancelled the run; cancel its non-terminal
	// decomposition children too. Best-effort.
	s.cascadeCancelToDecomposedChildren(ctx, runID, cancelSourceRunBudget)

	payload, _ := json.Marshal(map[string]any{
		"dimension":      d.Dimension,
		"cost_usd_total": d.CostUSD,
		"max_run_usd":    d.MaxUSD,
		"tokens_total":   d.Tokens,
		"max_run_tokens": d.MaxTokens,
		"terminal_state": string(run.StateCancelled),
	})
	systemKind := audit.ActorKind("system")
	if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  "run_budget_exceeded",
		ActorKind: &systemKind,
		Payload:   payload,
	}); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"run budget: append run_budget_exceeded audit entry failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
	}

	s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
		"run budget: per-run ceiling breached — run halted (cancelled)",
		slog.String("run_id", runID.String()),
		slog.String("dimension", d.Dimension),
		slog.Float64("cost_usd_total", d.CostUSD),
		slog.Float64("max_run_usd", d.MaxUSD),
		slog.Int64("tokens_total", d.Tokens),
		slog.Int64("max_run_tokens", d.MaxTokens))
	return true
}

// sumRunTokens totals the input+output tokens across the run's cost_recorded
// audit entries — the per-invocation cost ledger (#649) — to give the per-run
// budget tripwire a cumulative token figure without a dedicated runs column.
// Best-effort: a list failure or an unparsable payload contributes 0 rather
// than unwinding the upload, so the token tripwire degrades to "low" rather
// than false-halting on a read error.
func (s *Server) sumRunTokens(ctx context.Context, runID uuid.UUID) int64 {
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, "cost_recorded")
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"run budget: list cost_recorded entries failed — token total may be low",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()))
		return 0
	}
	var total int64
	for _, e := range entries {
		var p struct {
			InputTokens           int64 `json:"input_tokens"`
			OutputTokens          int64 `json:"output_tokens"`
			CacheReadInputTokens  int64 `json:"cache_read_input_tokens"`
			CacheWriteInputTokens int64 `json:"cache_write_input_tokens"`
		}
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			continue
		}
		// Include the cache buckets (#1349): input_tokens is now FRESH
		// (cache-exclusive), so the cache-served read and cache-creation write
		// tokens are real spend that the tripwire must count. Older entries
		// without the keys decode them to 0 — the prior fresh+output figure.
		total += p.InputTokens + p.OutputTokens + p.CacheReadInputTokens + p.CacheWriteInputTokens
	}
	return total
}

// sumStageCostUSD totals the US$ cost of a SINGLE stage's cost_recorded audit
// entries (E48.55 / #2328). It reads the run's cost_recorded ledger via
// ListForRunByCategory (there is no stage-scoped query, so the per-stage filter
// is applied in Go over e.StageID) and accumulates ONLY entries whose StageID
// matches, so one stage's spend never leaks into another's ceiling.
//
// Idempotency: a repeated raw POST of the same bundle appends a second
// cost_recorded row (the upload handler does not dedup), so the sum counts each
// DISTINCT non-empty content_hash AT MOST ONCE. An entry with an EMPTY
// content_hash (a legacy row written before #2328) is counted INDIVIDUALLY —
// legacy rows carry no identity, so we cannot dedup them and we do not pretend
// to; that is the honest degrade.
//
// Best-effort, matching sumRunTokens: a list failure or an unparsable payload
// contributes 0 rather than unwinding the upload, so the stage tripwire fails
// OPEN (a missed ceiling) rather than false-halting a healthy run on a read
// error.
func (s *Server) sumStageCostUSD(ctx context.Context, runID, stageID uuid.UUID) float64 {
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, "cost_recorded")
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"stage budget: list cost_recorded entries failed — stage total may be low",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
		return 0
	}
	var total float64
	seen := map[string]struct{}{}
	for _, e := range entries {
		if e.StageID == nil || *e.StageID != stageID {
			continue
		}
		var p struct {
			USD         float64 `json:"usd"`
			ContentHash string  `json:"content_hash"`
		}
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			continue
		}
		if p.ContentHash != "" {
			if _, dup := seen[p.ContentHash]; dup {
				continue
			}
			seen[p.ContentHash] = struct{}{}
		}
		total += p.USD
	}
	return total
}

// specStageForRunStage resolves a runtime stage row to its workflow-spec stage
// by TYPE ORDINAL: the k-th runtime row of type T resolves to the k-th spec
// stage of type T (E48.55 / #2328). It is a literal generalisation of the
// already-shipped, already-tested deployStageForRunStage (approvals.go) from
// the deploy type to ANY type — see that function's doc comment, which
// documents this exact hazard.
//
// WHY ordinal, not stage.Sequence-as-spec-index: two production paths build a
// run's stages from a plan-FILTERED subset of the spec (webhook/dispatcher.go
// CI-retry children and server/recover.go recovery children, both via
// webhook.FilterOutPlanStages), which renumbers Sequence densely from 0 over
// the subset. FilterOutPlanStages drops ONLY plan stages and PRESERVES relative
// order, and webhook.CreateStagesFromSpec creates exactly one row per spec
// stage in spec order, so the k-th row of a type is ALWAYS the k-th spec stage
// of that type — under a subset filter and with repeated same-type stages,
// which a type comparison alone cannot distinguish. An index-keyed lookup would
// land on the wrong def (a different stage's ceiling) on a retry/recovery child.
//
// It sorts a COPY of rows by Sequence (ties broken by stage ID for a total,
// stable order) rather than trusting repo order: the in-package fake
// ListStagesForRun iterates a Go map, whose order is randomized.
//
// Returns ok=false on: a nil stage; a stage absent from rows; or a workflow
// declaring fewer than k+1 stages of that type. Every ok=false FAILS OPEN at
// the call site (enforce nothing), per the ruling that a missed ceiling is a
// gap while a wrongly-enforced one cancels a healthy run.
func specStageForRunStage(wf spec.Workflow, rows []*run.Stage, stage *run.Stage) (spec.Stage, bool) {
	if stage == nil {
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
	// k = the number of same-type rows preceding this stage in sorted order
	// (its type ordinal). The walk also proves the stage is present in rows.
	k := 0
	found := false
	for _, st := range sorted {
		if st.ID == stage.ID {
			found = true
			break
		}
		if string(st.Type) == string(stage.Type) {
			k++
		}
	}
	if !found {
		return spec.Stage{}, false
	}
	// Return the k-th spec stage of the same type. run.StageType and
	// spec.StageType share identical string values, so compare as strings.
	seen := 0
	for _, sp := range wf.Stages {
		if string(sp.Type) != string(stage.Type) {
			continue
		}
		if seen == k {
			return sp, true
		}
		seen++
	}
	return spec.Stage{}, false
}

// checkStageBudget enforces the per-stage cost ceiling (E48.55 / #2328): the
// stage-scoped sibling of checkRunBudget. On a raw trace upload it resolves the
// stage's spec definition, sums the stage's own cost_recorded ledger, and — for
// a v2 spec with a positive limit_usd — compares the sum against the ceiling.
// In BLOCKING mode a breach cancels the run (SYSTEM actor) and appends a
// stage_budget_exceeded audit entry, then returns true so the caller
// short-circuits stage advancement. In ADVISORY mode (the default, and what
// this repo's own workflows declare on every agent stage) a breach appends the
// audit entry, WARN-logs, and returns FALSE — the run PROCEEDS.
//
// Fail-open ladder (each returns false, the run proceeds): nil deps; GetStage
// error; workflow-def unresolvable; ListStagesForRun error; the row's spec
// stage unresolvable by type ordinal (the recovery-case fail-open); no
// declared budget; spec major below 2 or a non-positive limit_usd (the
// StageEnforcementApplies gate); or the sum under the ceiling. A missed ceiling
// is a gap; a wrongly-enforced one cancels a healthy run, so the whole ladder
// fails open.
//
// On a BLOCKING breach whose cancel transition fails it returns true WITHOUT
// appending — a detected breach must never dispatch further work, but we must
// not leave a stage_budget_exceeded entry for a run we could not halt (the
// same transition-first / append-only-on-success ordering checkRunBudget uses).
func (s *Server) checkStageBudget(ctx context.Context, runID, stageID uuid.UUID) bool {
	// FIRST LINE: the evaluation probe (nil in production). Placed before any
	// guard or read so a test counts EVALUATIONS, not breaches — which is what
	// makes the raw-variant-only placement (#678) observable.
	if s.stageBudgetProbe != nil {
		s.stageBudgetProbe(stageID)
	}
	if s.cfg.RunRepo == nil || s.cfg.AuditRepo == nil {
		return false
	}
	stage, err := s.cfg.RunRepo.GetStage(ctx, stageID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"stage budget: get stage failed — skipping ceiling",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
		return false
	}
	parsed, wf, _, _, ok, err := s.resolveRunWorkflowDef(ctx, runID)
	if err != nil || !ok {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"stage budget: resolve workflow def failed — skipping ceiling",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.Bool("resolved", ok))
		return false
	}
	rows, err := s.cfg.RunRepo.ListStagesForRun(ctx, runID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"stage budget: list stages failed — skipping ceiling",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
		return false
	}
	def, ok := specStageForRunStage(wf, rows, stage)
	if !ok {
		// The recovery-case fail-open: the runtime row has no resolvable spec
		// counterpart (absent from rows, or the workflow declares fewer stages
		// of this type). Enforce nothing.
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"stage budget: stage has no resolvable spec definition — skipping ceiling",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("stage_type", string(stage.Type)))
		return false
	}
	if def.Budget == nil {
		return false
	}
	major := spec.VersionMajor(parsed.Version)
	if !budget.StageEnforcementApplies(major, def.Budget.LimitUSD) {
		return false
	}
	d := budget.EvaluateStage(s.sumStageCostUSD(ctx, runID, stageID), def.Budget.LimitUSD)
	if !d.Over {
		return false
	}

	blocking := def.Budget.Enforcement == spec.EnforcementBlocking
	enforcement := string(spec.EnforcementAdvisory)
	terminalState := ""
	if blocking {
		enforcement = string(spec.EnforcementBlocking)
		terminalState = string(run.StateCancelled)
		// TRANSITION FIRST: cancel the run before recording the breach. On a
		// transition failure (already terminal or repo error) still return true
		// — the breach is real, so no further work dispatches — but skip the
		// append to avoid a stage_budget_exceeded entry for a run we could not
		// halt.
		if _, err := s.cfg.RunRepo.TransitionRun(ctx, runID, run.StateCancelled); err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"stage budget: cancel transition failed — run already terminal or repo error",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
				slog.String("error", err.Error()))
			return true
		}
		// #3389: the blocking halt cancelled the run; record the dropped
		// approved scenario retirements (if any) before the breach audit.
		// An advisory breach never reaches here — it cancels nothing.
		s.recordAcceptanceRetirementsDroppedOnCancel(ctx, runID, cancelSourceStageBudget)
		// #4186: cascade the blocking halt to the run's non-terminal
		// decomposition children. Best-effort.
		s.cascadeCancelToDecomposedChildren(ctx, runID, cancelSourceStageBudget)
	}

	payload, _ := json.Marshal(map[string]any{
		"stage_id":       stageID.String(),
		"stage_type":     string(stage.Type),
		"cost_usd_total": d.CostUSD,
		"max_stage_usd":  d.LimitUSD,
		"enforcement":    enforcement,
		"terminal_state": terminalState,
	})
	systemKind := audit.ActorKind("system")
	if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: s.nowFunc().UTC(),
		Category:  "stage_budget_exceeded",
		ActorKind: &systemKind,
		Payload:   payload,
	}); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"stage budget: append stage_budget_exceeded audit entry failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
	}

	s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
		"stage budget: per-stage ceiling breached",
		slog.String("run_id", runID.String()),
		slog.String("stage_id", stageID.String()),
		slog.String("enforcement", enforcement),
		slog.Float64("cost_usd_total", d.CostUSD),
		slog.Float64("max_stage_usd", d.LimitUSD))
	return blocking
}

// familyAggregationLimit bounds the ListRuns page the family-aggregation
// helper fetches (the Postgres adapter rejects a non-positive limit). A
// decomposition fan-out is small (bounded by the plan's sub_plans), so this
// generous cap never truncates a real family; if a pathological fan-out ever
// exceeded it the aggregate would undercount rather than over-halt — the safe
// direction for a tripwire.
const familyAggregationLimit = 1000

// familyRuns returns the decomposition family the given run belongs to
// (E24.6 / #1146): the family root — runRow itself when it is a parent
// (DecomposedFrom == nil), else the parent named by *DecomposedFrom — plus
// every child minted from that root (ListRuns by DecomposedFrom). The
// returned slice always begins with the root and contains no duplicates
// (the root is a parent, so it never appears in its own children list).
//
// A NON-decomposed run is its own family: DecomposedFrom is nil and the
// root has no children, so the result is exactly [runRow]. This is the
// regression guard that keeps checkRunBudget's figure unchanged for
// ordinary runs.
//
// Best-effort, consistent with the rest of this handler: a root GetRun or
// a children ListRuns failure logs at WARN and degrades to the single run
// ([runRow]) rather than unwinding the upload — the family aggregate just
// falls back to the per-run figure, never false-halting on a read error.
func (s *Server) familyRuns(ctx context.Context, runRow *run.Run) []*run.Run {
	rootID := runRow.ID
	root := runRow
	if runRow.DecomposedFrom != nil {
		rootID = *runRow.DecomposedFrom
		r, err := s.cfg.RunRepo.GetRun(ctx, rootID)
		if err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"family aggregation: get parent run failed — using single run",
				slog.String("run_id", runRow.ID.String()),
				slog.String("parent_run_id", rootID.String()),
				slog.String("error", err.Error()))
			return []*run.Run{runRow}
		}
		root = r
	}

	children, err := s.cfg.RunRepo.ListRuns(ctx, run.ListRunsFilter{
		DecomposedFrom: &rootID,
		Limit:          familyAggregationLimit,
	})
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"family aggregation: list children failed — using single run",
			slog.String("run_id", runRow.ID.String()),
			slog.String("root_run_id", rootID.String()),
			slog.String("error", err.Error()))
		return []*run.Run{runRow}
	}

	family := make([]*run.Run, 0, len(children)+1)
	family = append(family, root)
	family = append(family, children...)
	return family
}

// consolidatedReviewTruncatedCategory records that a decomposed parent's
// consolidated diff was truncated by GitHub before the consolidated review
// ran (#1060): the review saw only a partial diff. Internal audit kind
// (system actor), not an issue-comment surface — it backs the loud
// degradation signal the dispatch is required to emit rather than silently
// under-reviewing.
const consolidatedReviewTruncatedCategory = "consolidated_review_diff_truncated"

// reviewDiffTruncatedCategory records that the diff an implement-review round
// actually reviewed was TRUNCATED before the reviewer saw it (#2875): the
// runner cut the unified patch at its 256 KiB cap, or the forge capped an
// oversized compare. Internal advisory audit kind (system actor), NOT an
// issue-comment surface — it surfaces the condition to the operator next to the
// verdict (distilled onto the gate view as review_diff_truncated) so a review
// that ran on a partial diff is visible without hunting through one low-severity
// concern among twenty. Emitted once per review round, best-effort.
const reviewDiffTruncatedCategory = "implement_review_diff_truncated"

// runnerPatchCapTruncationReason is the SERVER-DERIVED origin for a truncation
// with no forge reason (#2875 condition 1): the runner wire format carries only
// the PatchTruncated boolean, so an ordinary 256 KiB cut arrives with an empty
// PatchTruncationReason and the server fills this rather than leaving a blank
// reason — which on an operator surface reads as "no reason given" rather than
// the true "the runner's patch cap cut it". A non-empty PatchTruncationReason
// therefore always denotes a FORGE truncation (best-effort inventory).
const runnerPatchCapTruncationReason = "runner_patch_cap"

// reviewDiffPromptOmittedCap bounds the omitted-file list rendered INTO THE
// PROMPT (#2875 condition 3): prompt bloat is a real cost and a reviewer does
// not need hundreds of paths inline, so the prompt keeps the cap and a "+N more"
// residual. The AUDIT payload and the GATE VIEW carry the COMPLETE list — those
// are JSON records an operator reads deliberately and are exactly the surface
// the issue asks to make complete.
const reviewDiffPromptOmittedCap = 200

// reviewDiffTruncatedPayload is the audit payload for an
// implement_review_diff_truncated entry (#2875). OmittedFiles is the COMPLETE
// list (each "<path> (<why>)"); OmittedFilesResidual counts how many of them the
// PROMPT list dropped past reviewDiffPromptOmittedCap (so the audit record and
// the reviewer prompt describe the same cap), which is why the audit list is
// authoritative while the residual is a prompt-surface fact. BestEffort marks a
// forge truncation whose inventory is itself capped.
type reviewDiffTruncatedPayload struct {
	Reason               string   `json:"reason"`
	ChangedFileCount     int      `json:"changed_file_count"`
	OmittedFileCount     int      `json:"omitted_file_count"`
	OmittedFiles         []string `json:"omitted_files"`
	OmittedFilesResidual int      `json:"omitted_files_residual,omitempty"`
	DeltaReReview        bool     `json:"delta_re_review,omitempty"`
	BestEffort           bool     `json:"best_effort,omitempty"`
}

// operatorScopeUndeliveredCategory is the audit-log category for the advisory
// pre-review signal (#1407) emitted when an implement commit leaves an
// operator-DELIBERATELY-added scope path (an add_scope_files path folded at
// plan approval, or an approved mid-stage scope amendment) UNTOUCHED. It is an
// internal advisory audit kind written by the trace handler before the reviewer
// verdict — NOT an issue-comment surface (nothing in issuecomment emits it).
const operatorScopeUndeliveredCategory = "operator_scope_path_undelivered"

// operatorScopeUndeliveredPayload is the audit payload for an
// operator_scope_path_undelivered entry (#1407): the operator-added scope paths
// the implement commit left untouched, plus the counts that produced the set.
type operatorScopeUndeliveredPayload struct {
	UndeliveredPaths   []string `json:"undelivered_paths"`
	UndeliveredCount   int      `json:"undelivered_count"`
	OperatorAddedCount int      `json:"operator_added_count"`
	// Indeterminate is true when the committed diff carried a rename row with no
	// source path, so an absent operator-added path cannot be distinguished from
	// a rename source and the undelivered set is NOT determinable (#2398 fixup).
	// omitempty keeps a determinable-diff payload byte-identical to before the
	// field existed and older rows decode to false.
	Indeterminate bool `json:"indeterminate,omitempty"`
	// EvaluatedAgainst names the file set the undelivered decision was made
	// against: "stage-cumulative" (ordinary stage span or net consolidated
	// change including slices) or "this-pass" (this pass's committed
	// diff only). HistoryComplete is its boolean twin and IncompleteReason names
	// the machine reason the cumulative state could not be established. Older
	// rows decode with EvaluatedAgainst "" and HistoryComplete false, which is
	// the honest reading: they were computed per-pass.
	EvaluatedAgainst string `json:"evaluated_against"`
	HistoryComplete  bool   `json:"history_complete"`
	IncompleteReason string `json:"incomplete_reason,omitempty"`
	// CumulativeBaseSHA is the ordinary stage base. Parent comparisons supply
	// no merge-base SHA. HeadSHA identifies the review even on a history gap.
	CumulativeBaseSHA string `json:"cumulative_base_sha,omitempty"`
	HeadSHA           string `json:"head_sha,omitempty"`
}

// fixupReportingObligationUndeliveredCategory is the audit-log category for the
// advisory pre-review signal (#2737) emitted when a fix-up pass leaves a routed
// REPORTING obligation — an operator instruction to RECORD something on a
// report surface — without a valid `met` self-report. It is an internal
// advisory audit kind written by the trace handler before the reviewer verdict
// — NOT an issue-comment surface (nothing in issuecomment emits it). EVIDENCE
// ONLY: it never fails, re-opens, or re-budgets the pass.
const fixupReportingObligationUndeliveredCategory = "fixup_reporting_obligation_undelivered"

// approvalConditionsUnrecordedCategory is the audit-log category for the
// advisory pre-review signal (#3400) emitted when operator approval conditions
// were attached to the run but the implement pass's proposed commit message
// carried no `Approval conditions:` section — so there is no per-condition
// response for the reviewer to verify. It is the durable operator signal that
// distinguishes an agent that declined a condition WITH a reason (a recorded
// `no action required because …`) from one that silently ignored it. Internal
// advisory audit kind written by the trace handler before the reviewer verdict
// — NOT an issue-comment surface (nothing in issuecomment emits it). EVIDENCE
// ONLY: it never fails, re-opens, or re-budgets the pass.
const approvalConditionsUnrecordedCategory = "approval_conditions_unrecorded"

// approvalConditionsUnrecordedPayload is the audit payload for an
// approval_conditions_unrecorded entry (#3400): the head under review and
// which pass kind's commit-message sidecar was expected to carry the section.
type approvalConditionsUnrecordedPayload struct {
	HeadSHA    string `json:"head_sha,omitempty"`
	SourcePass string `json:"source_pass"`
}

// fixupReportingObligationUndeliveredPayload is the audit payload for a
// fixup_reporting_obligation_undelivered entry (#2737).
type fixupReportingObligationUndeliveredPayload struct {
	DeclaredCount    int                              `json:"declared_count"`
	UndeliveredCount int                              `json:"undelivered_count"`
	Obligations      []fixupReportingObligationDetail `json:"obligations"`
}

// fixupReportingObligationDetail is one obligation on the audit payload: its
// stable id, the routed channel it arrived on, its Status — `unreported`,
// `declined`, or `unsatisfiable` (it named the PR body, a surface the pass
// cannot write, so it is recorded regardless of the agent's report, #2782) —
// and the bounded excerpt of the operator's instruction.
type fixupReportingObligationDetail struct {
	ID          string `json:"id"`
	Source      string `json:"source"`
	Status      string `json:"status"`
	TextExcerpt string `json:"text_excerpt"`
	// Untrusted marks an excerpt that came from an acceptance-derived concern
	// note rather than from operator-authored text, so an operator reading the
	// audit row knows the excerpt is quoted validator output and not their own
	// instruction. omitempty keeps the operator-authored (common) payload
	// byte-identical to before the field existed.
	Untrusted bool `json:"untrusted,omitempty"`
}

// fixupConcernUnattemptedCategory is the audit-log category for the advisory
// pre-review signal (#2896) emitted when a fix-up pass leaves the files a routed
// concern's instruction text NAMED entirely untouched. It is an internal
// advisory audit kind written by the trace handler before the reviewer verdict —
// NOT an issue-comment surface (nothing in issuecomment emits it). EVIDENCE
// ONLY: it never fails, re-opens, or re-budgets the pass.
const fixupConcernUnattemptedCategory = "fixup_concern_unattempted"

// fixupConcernUnattemptedPayload is the audit payload for a
// fixup_concern_unattempted entry (#2896).
//
// It is emitted whenever the pass routed at least one concern AND the check
// found something to say — an unattempted concern, an untouched file the routed
// instructions named, or a NON-ZERO undeterminable count. That last disjunct is
// binding condition 3 on #2896: a pass whose every routed concern was
// undeterminable is a total COVERAGE GAP, and emitting nothing there would let
// the operator read silence as "checked and clean". With it, silence from this
// surface means exactly one thing — the pass routed concerns, every one was
// decidable, and every one was attempted.
type fixupConcernUnattemptedPayload struct {
	RoutedCount         int                             `json:"routed_count"`
	UnattemptedCount    int                             `json:"unattempted_count"`
	UndeterminableCount int                             `json:"undeterminable_count"`
	Concerns            []fixupConcernUnattemptedDetail `json:"concerns"`
	// MentionedUntouchedFiles are candidate paths the routed instruction text as
	// a WHOLE MENTIONED (the operator's free-text operator_concern; never the
	// audit-only fix-up reason, #5561) and
	// the pass never touched. The field NAME is the contract: it claims a
	// mention, not an obligation, and never that these paths are evidence of an
	// unattempted concern. Two things are unknowable here and both are withheld
	// rather than guessed — WHICH routed concern a shared-text path belongs to
	// (see resolveRoutedFixupConcerns), and whether the routed text NAMED the
	// path to require it or merely to cite it. An explicit negative instruction
	// ("do not touch X") is filtered out by fixupattempt.Implicated, but a bare
	// citation is not separable from an obligation by any lexical rule, so the
	// durable record claims only what it can prove (#2896 fix-up, item A).
	MentionedUntouchedFiles []string `json:"mentioned_untouched_files,omitempty"`
}

// fixupConcernUnattemptedDetail is one unattempted routed concern on the audit
// payload: its durable concern id when the trigger recorded one, its 1-based
// ROUTING position (populated always — it is what identifies an id-less
// positionally-routed concern in the operator-facing record, binding condition
// 5a), the server-derived severity/category, and the files its routed text named
// that the pass left untouched. The concern NOTE is deliberately absent: it is
// already carried, with its own trust framing, by the routed-concern surfaces.
type fixupConcernUnattemptedDetail struct {
	ID              string   `json:"id,omitempty"`
	Position        int      `json:"position"`
	Severity        string   `json:"severity"`
	Category        string   `json:"category"`
	ImplicatedFiles []string `json:"implicated_files"`
}

// concernRelitigationSuppressedCategory is the audit-log category for the
// deterministic re-litigation guard (#1913): a reviewer concern whose
// settled_ref resolves to a same-run/same-stage WAIVED or DEFERRED concern and
// whose new_evidence is empty is NOT minted as a fresh open concern row — it is
// recorded here instead, so the suppression is visible on the run surface rather
// than silent. It is an internal advisory audit kind written by persistReviewConcerns;
// it posts no issue comment and adds no Notifier method, so it is NOT an
// issue-comment surface.
const concernRelitigationSuppressedCategory = "concern_relitigation_suppressed"

// concernRelitigationSuppressedPayload is the audit payload for a
// concern_relitigation_suppressed entry (#1913). It records the settled concern
// the re-raise targeted (SettledRef + SettledState) and the reviewer's would-be
// concern (severity/category/note) so an operator can see exactly what was
// suppressed and why, keyed back to the review that emitted it
// (ReviewerModel + OriginReviewSequence).
type concernRelitigationSuppressedPayload struct {
	SettledRef           string `json:"settled_ref"`
	SettledState         string `json:"settled_state"`
	Severity             string `json:"severity"`
	Category             string `json:"category"`
	Note                 string `json:"note"`
	ReviewerModel        string `json:"reviewer_model,omitempty"`
	OriginReviewSequence int64  `json:"origin_review_sequence"`
}

// concernNoteBackfilledCategory is the audit-log category for the blank-note
// backfill (#2555): a reviewer concern whose note is empty (or whitespace-only)
// has a non-blank note synthesized before InsertRaised, so the durable row can
// never hold the merge gate open carrying nothing. Like
// concern_relitigation_suppressed it is an internal advisory audit kind written
// by persistReviewConcerns; it posts no issue comment and adds no Notifier
// method, so it is NOT an issue-comment surface.
//
// The audit entry is a TRACEABILITY addition, not the durable record of the
// substitution: the synthesized note itself is that record — persisted on the
// row, rendered at every operator surface, and self-describing about being
// synthesized (it leads with concern.MissingNoteMarker). An append failure
// therefore degrades traceability but never silence. The entry is appended only
// AFTER the batch InsertRaised succeeds, so an entry exists only where the row
// it describes does.
const concernNoteBackfilledCategory = "concern_note_backfilled"

// concernNoteBackfilledPayload is the audit payload for a
// concern_note_backfilled entry (#2555). Source names where the substituted
// text came from (backfillSourceFreeForm | backfillSourceNone), so an operator
// can tell a free_form recovery from a bare audit pointer without re-reading
// the row.
type concernNoteBackfilledPayload struct {
	Source               string `json:"source"`
	Severity             string `json:"severity"`
	Category             string `json:"category"`
	Note                 string `json:"note"`
	FreeFormTruncated    bool   `json:"free_form_truncated"`
	ReviewerModel        string `json:"reviewer_model,omitempty"`
	OriginReviewSequence int64  `json:"origin_review_sequence"`
}

// Backfill sources recorded on a concern_note_backfilled entry (#2555).
const (
	// backfillSourceFreeForm: the substituted note carries prose recovered
	// from the review's free_form commentary.
	backfillSourceFreeForm = "free_form"
	// backfillSourceNone: the review carried no free_form either, so the
	// substituted note is the bare audit-entry pointer.
	backfillSourceNone = "none"
)

// concernNoteFreeFormMaxBytes bounds how much of a review's free_form prose is
// copied into a backfilled note. The note is rendered whole by the gate view
// and quoted into auto-drafted follow-ups, so an unbounded copy of a long
// commentary would swamp both surfaces; the marker below records the cut.
const concernNoteFreeFormMaxBytes = 2000

// concernNoteTruncationMarker terminates a free_form recovery cut at
// concernNoteFreeFormMaxBytes.
const concernNoteTruncationMarker = " […truncated; read the review's full free_form in the audit entry]"

// DispatchConsolidatedReview dispatches the gating agent implement review
// for a decomposed parent run against its consolidated PR diff (#1060),
// satisfying orchestrator.ConsolidatedReviewDispatcher. The orchestrator
// invokes it after Advance dispatches the parent's review stage with the
// consolidated PR present; the dispatch is server-side because the review
// machinery (runImplementReviews) lives here and the server depends on the
// orchestrator, not the reverse.
//
// The diff that actually merges is the consolidated base...head compare —
// the parent has no runner trace bundle of its own — so it is sourced via
// githubclient.ComparePatch and handed to runImplementReviews with the
// stageID of the PARENT'S IMPLEMENT stage (the awaiting_children→succeeded
// stage). That stage id is the load-bearing seam: the implement_reviewed
// concerns attach there, so fishhawk_fixup_stage on that stage resolves
// them and re-invokes the agent over the #1036 shared branch — no new
// fix-up code path. Per-child reviews remain advisory early signal; this
// consolidated review is the gating one (closes #677's parent-merge gap).
//
// FAN-IN HOLD (ADR-090 D5 / #4018). When the workflow declares a verify
// command, the round is not dispatched until the consolidated head (the
// compare's HeadSHA) carries a `passed` merge-candidate verify: an unverified
// head starts the verify-only pass under the system actor, and an in-flight or
// failed one simply holds (holdConsolidatedReviewForFanInVerify). The pass's
// report settles the re-opened parent implement stage and calls
// Orchestrator.Advance, which re-walks the re-parked review stage and re-enters
// this function; the passed result then rides the round as its authoritative
// parent-level verify evidence (fanInVerifyGateRun). No declared verify command
// means no hold and no evidence, exactly as before.
//
// Best-effort and idempotent: every guard that doesn't add up — not a
// decomposed parent, no children, no implement stage, GitHub/installation
// not wired, or a compare failure — logs and returns without dispatching,
// and runImplementReviews' own started-key guard dedups a re-fire across
// the sweeper/event-driven double-advance. The review runs on a detached,
// shutdown-tracked goroutine so the orchestrator's Advance (and the request
// that drove it) never blocks on the compare fetch or the reviewer LLMs. That
// goroutine's body is runConsolidatedReviewRound, which the operator re-run
// verb's first-round path (#4282) also runs, synchronously.
func (s *Server) DispatchConsolidatedReview(ctx context.Context, parentRunID uuid.UUID, base, head string) {
	if s.cfg.RunRepo == nil {
		return
	}
	runRow, err := s.cfg.RunRepo.GetRun(ctx, parentRunID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "consolidated review: get run failed",
			slog.String("run_id", parentRunID.String()), slog.String("error", err.Error()))
		return
	}
	// A child run is never a decomposed parent.
	if runRow.DecomposedFrom != nil {
		return
	}
	// Authoritative parent check: an ordinary feature run (DecomposedFrom
	// nil, a PR present, but no children) must NOT get a consolidated review
	// — its implement review already ran on the trace path. Only a run with
	// decomposed children is a parent.
	children, err := s.cfg.RunRepo.ListRuns(ctx, run.ListRunsFilter{DecomposedFrom: &parentRunID, Limit: 1})
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "consolidated review: list children failed",
			slog.String("run_id", parentRunID.String()), slog.String("error", err.Error()))
		return
	}
	if len(children) == 0 {
		return
	}

	stages, err := s.cfg.RunRepo.ListStagesForRun(ctx, parentRunID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "consolidated review: list stages failed",
			slog.String("run_id", parentRunID.String()), slog.String("error", err.Error()))
		return
	}
	implStage := consolidatedImplementStage(stages)
	if implStage == nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "consolidated review: parent has no implement stage — skipping",
			slog.String("run_id", parentRunID.String()))
		return
	}

	// Per-family diff source (E45.47 / #3464). A github-family run resolves
	// ONLY through cfg.GitHub; any other family resolves the forge through
	// cfg.ForgeResolver (defaulting to forge.Get). CLI/dev posture (no client /
	// no installation / unresolved forge) skips silently — same posture as the
	// consolidated-PR open path; drive parks the review gate until a round
	// dispatches.
	comparer, scope, repo, reason := s.forgeCompareFor(runRow)
	if reason != "" {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo, "consolidated review: forge compare not wired — skipping dispatch",
			slog.String("run_id", parentRunID.String()), slog.String("reason", reason))
		return
	}

	stageID := implStage.ID
	reviewCtx := context.WithoutCancel(ctx)
	s.bgReviews.Add(1)
	go func() {
		defer s.bgReviews.Done()
		// The outcome is discarded: this dispatch is best-effort and the
		// round body logs its own refusals. The operator re-run verb's
		// first-round path (#4282) is the caller that reads it.
		_, _ = s.runConsolidatedReviewRound(reviewCtx, runRow, stageID, base, head, comparer, scope, repo)
	}()
}

// consolidatedImplementStage returns the decomposed parent's implement stage —
// the first implement-type stage in stages, the awaiting_children→succeeded
// stage the consolidated round attaches to — or nil when it has none. Shared by
// DispatchConsolidatedReview and the re-run verb's first-round path (#4282).
func consolidatedImplementStage(stages []*run.Stage) *run.Stage {
	for _, st := range stages {
		if st.Type == run.StageTypeImplement {
			return st
		}
	}
	return nil
}

// A first round is a full consolidated comparison even when a repair
// supplied its head. Only the initial producers carry this marker. Replay
// inherits the recorded source and base, never a right to wake acceptance.
type firstFanInRound struct {
	trigger      int64
	repair       bool
	latestVerify bool
	acceptance   uuid.UUID
	pushed       string
	wake         bool
	evidence     *prompt.GateEvidence
}

type firstFanInRoundKey struct{}

// firstFanInRoundFor returns a non-nil target only after proving a
// never-started parent. On a subsequent error callers must defer review.
// A repair without a matching push must still reach D5 for the live head.
func (s *Server) firstFanInRoundFor(ctx context.Context, r *run.Run, stageID uuid.UUID) (*firstFanInRound, error) {
	if r.DecomposedFrom != nil || r.PullRequestURL == nil {
		return nil, nil
	}
	stages, err := s.cfg.RunRepo.ListStagesForRun(ctx, r.ID)
	if err != nil {
		// An ordinary push review needs no stage list. Only continue on
		// that path if the child lookup positively excludes a parent.
		children, childErr := s.cfg.RunRepo.ListRuns(ctx, run.ListRunsFilter{DecomposedFrom: &r.ID, Limit: 1})
		if childErr == nil && len(children) == 0 {
			s.cfg.Logger.WarnContext(ctx, "first repair: stage list unavailable for ordinary run", "run_id", r.ID, "error", err)
			return nil, nil
		}
		return nil, err
	}
	first, err := orchestrator.FirstConsolidatedReviewPending(ctx, s.cfg.RunRepo, s.cfg.AuditRepo, r, stages)
	if err != nil || !first {
		return nil, err
	}
	impl, acc := run.FirstFanInStages(stages)
	target := &firstFanInRound{acceptance: acc.ID}
	if impl.ID != stageID || impl.State != run.StageStateSucceeded {
		return target, errors.New("first consolidated review awaits succeeded implement")
	}
	rows, err := s.cfg.AuditRepo.ListForRun(ctx, r.ID)
	if err != nil {
		return target, err
	}
	recovering, failed := firstFanInHistory(rows, impl, acc, orchestrator.ConsolidatedBranch(r.ID))
	// As in FanInRecovery, a move off the initial failed head also counts.
	// D5 below still has to release the actual comparison before any append.
	target.wake = acc.State == run.StageStatePending && (recovering || failed != "")
	if target.wake {
		_, reopened, err := s.latestAcceptanceEpisodeRestartSeq(ctx, r.ID, acc.ID)
		if err != nil {
			return target, err
		}
		target.wake = !reopened
	}
	return target, target.readPasses(rows, stageID)
}

// Keep the latest repair push across verify-only retries. Only a latest
// fix-up can supply a receipt for a legacy trace or push backstop.
func (target *firstFanInRound) readPasses(rows []*audit.Entry, stageID uuid.UUID) error {
	var invalid error
	for _, e := range rows {
		if e.StageID == nil || *e.StageID != stageID {
			continue
		}
		switch e.Category {
		case CategoryStageFixupTriggered:
			target.trigger, target.repair, target.latestVerify, target.pushed = e.Sequence, true, false, ""
		case CategoryStageMergeCandidateVerifyTriggered:
			target.trigger, target.latestVerify = e.Sequence, true
		case "fixup_pushed":
			var push struct {
				Head string `json:"head_sha"`
			}
			if json.Unmarshal(e.Payload, &push) != nil || push.Head == "" || !target.repair || target.latestVerify {
				invalid = errors.New("unproven first repair push")
				continue
			}
			target.pushed = push.Head
		}
	}
	return invalid
}

type unclassifiedTraceKey struct{}

// firstRepairTrace consumes only the first-round path. A legacy raw trace
// can supply gate evidence but never the head, base or patch.
func (s *Server) firstRepairTrace(ctx context.Context, runID, stageID uuid.UUID, body []byte) (consumed, unclassified bool) {
	warn := func(cause any) {
		s.cfg.Logger.WarnContext(ctx, "trace upload: first repair review deferred", "run_id", runID, "stage_id", stageID, "cause", cause)
	}
	r, err := s.cfg.RunRepo.GetRun(ctx, runID)
	if err != nil {
		warn(err)
		return false, true
	}
	target, err := s.firstFanInRoundFor(ctx, r, stageID)
	if err != nil {
		warn(err)
		return target != nil, target == nil
	}
	if target == nil {
		return false, false
	}
	if target.latestVerify || target.pushed == "" {
		warn("missing fixup_pushed")
		return true, false
	}
	c, scope, repo, reason := s.forgeCompareFor(r)
	if reason != "" {
		warn(reason)
		return true, false
	}
	if ev, err := bundle.ExtractGateEvidence(body); err == nil {
		folded, _ := bundle.ExtractScopeAmendmentsFolded(body)
		target.evidence = gateEvidenceForReview(ev, folded)
	}
	ctx = context.WithValue(ctx, firstFanInRoundKey{}, target)
	if slug, _ := s.runConsolidatedReviewRound(ctx, r, stageID, "", "", c, scope, repo); slug != "" {
		warn(slug)
	}
	return true, false
}

// Outcome slugs runConsolidatedReviewRound returns when it did NOT reach
// runImplementReviews. compare_failed reuses the re-dispatch slug.
const consolidatedRoundSlugFanInVerifyHeld = "fanin_verify_held"

// runConsolidatedReviewRound is the body of a decomposed parent's consolidated
// implement-review round (#1060), run under ctx: the permission-drift check,
// ComparePatch(base, head), the ADR-090 D5 fan-in hold, the truncation signal,
// then runImplementReviews under the consolidated round source. It spawns no
// goroutine of its own. DispatchConsolidatedReview runs it on its detached,
// shutdown-tracked goroutine and discards the outcome; the operator re-run
// verb's first-round path (handleRerunReview, #4282) runs it synchronously and
// reads it.
//
// Returns ("", head) when it reached runImplementReviews — which may itself
// still dedup (#797) or skip — compare_failed when the compare errored, or
// fanin_verify_held when the D5 hold held the round; head is the compare's
// resolved head SHA ("" on a compare failure).
func (s *Server) runConsolidatedReviewRound(ctx context.Context, runRow *run.Run, stageID uuid.UUID, base, head string, comparer patchComparer, scope forge.CredentialScope, repo forge.RepoRef) (string, string) {
	parentRunID := runRow.ID
	first, _ := ctx.Value(firstFanInRoundKey{}).(*firstFanInRound)
	var cerr error
	if first == nil {
		first, cerr = s.firstFanInRoundFor(ctx, runRow, stageID)
		if cerr != nil {
			s.cfg.Logger.WarnContext(ctx, "consolidated review: first-round proof unavailable", "error", cerr)
			return redispatchSlugCompareFailed, ""
		}
	}
	if first != nil {
		base, cerr = s.resolveRunDefaultBranch(ctx, runRow)
		if cerr != nil || base == "" {
			s.cfg.Logger.WarnContext(ctx, "consolidated review: default branch unavailable", "run_id", parentRunID, "error", cerr)
			return redispatchSlugCompareFailed, ""
		}
		head = orchestrator.ConsolidatedBranch(parentRunID)
		ctx = context.WithValue(ctx, firstFanInRoundKey{}, first)
	}
	// Permission-drift check over the consolidated change (E80.4 / #3761): the
	// run that merges is the parent, so its base → consolidated head is the
	// cumulative delta the children's `pushed` reports are not checked for. It
	// runs first inside this review round (not a goroutine of its own), so it
	// never contends with the review's compare.
	driftReq := permissionDriftRequest{
		RunID: parentRunID, StageID: stageID, Base: base, Head: head,
		Trigger: permissionDriftTriggerConsolidated,
	}
	if s.permissionDriftRunnable(ctx, driftReq) {
		s.runPermissionDriftCheck(ctx, driftReq)
	}
	var cmp *forge.ComparePatchResult
	if first != nil {
		cmp, cerr = firstFanInCompare(ctx, comparer, scope, repo, base, head)
	} else {
		cmp, cerr = comparer.ComparePatch(ctx, scope, repo, base, head)
	}
	if cerr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "consolidated review: compare patch failed — review not dispatched",
			slog.String("run_id", parentRunID.String()),
			slog.String("base", base), slog.String("head", head),
			slog.String("error", cerr.Error()))
		return redispatchSlugCompareFailed, ""
	}
	// ADR-090 D5 (#4018): hold the gating review until the consolidated
	// fan-in head carries a passed merge-candidate verify, triggering the
	// verify-only pass when it has none. Consulted only once the compare has
	// resolved the head, and before anything this round records, so a held
	// round leaves no review trace. A parent with no declared verify command
	// (D4) is never held. Release is the pass's report re-walking the review
	// stage back into DispatchConsolidatedReview (fanin_verify.go).
	if s.holdConsolidatedReviewForFanInVerify(ctx, runRow, base, head, cmp.HeadSHA) {
		return consolidatedRoundSlugFanInVerifyHeld, cmp.HeadSHA
	}
	if cmp.Truncated {
		// Surface loudly + emit a durable degradation signal: the review
		// is about to run on a partial diff (the consolidated fan-out's
		// large-diff case the #1060 amendment calls out). Still dispatch
		// — a partial review beats none — but the gap is now auditable.
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "consolidated review: diff truncated by GitHub — review will under-review",
			slog.String("run_id", parentRunID.String()),
			slog.String("reason", cmp.TruncationReason),
			slog.Int("changed_files", len(cmp.Files)))
		s.emitConsolidatedReviewTruncated(ctx, parentRunID, stageID, cmp.TruncationReason, len(cmp.Files))
	}
	diff := consolidatedReviewDiff(cmp)
	// The returned gating-reject signal is intentionally ignored: the
	// parent implement stage is already succeeded, so there is no
	// terminal transition to fail to category-B. Gating is enforced by
	// the drive gate (which parks until this round dispatches) plus the
	// operator reading the verdicts and routing a fix-up. The
	// implement_review_started/_reviewed round and any concerns attach
	// to the parent implement stage regardless of authority.
	//
	// The round source (#4077) records the compare base so a
	// restart-orphaned round is re-dispatched as ComparePatch(base, head).
	//
	// The first-round compare pins a capped commit list to the actual ref.
	// Other rounds retain ADR-117 A1.7 head_unknown on an unresolved listing.
	src := reviewRoundSource{Origin: reviewRoundOriginConsolidated, BaseSHA: base, FilesComplete: cmp.FilesComplete}
	switch {
	case cmp.HeadSHA == "":
		src.HeadUnresolvedReason = reviewedHeadReasonCompareNoCommits
	case cmp.CommitsTruncated && first == nil:
		src.HeadUnresolvedReason = reviewedHeadReasonCompareCommitsTruncated
	}
	srcCtx := withReviewRoundSource(ctx, src)
	// No stage edge here: the result is discarded, and an interrupted round is the boot sweep's.
	var evidence *prompt.GateEvidence
	if first != nil {
		evidence = first.evidence
	}
	s.runImplementReviews(srcCtx, parentRunID, stageID, diff, nil, cmp.HeadSHA, evidence)
	return "", cmp.HeadSHA
}

// maybeBackstopFixupReReview dispatches the post-fix-up implement re-review
// against the PUSHED head. Since #2884 this is the PRIMARY path for a fix-up
// re-review, not a backstop: advanceStageAfterTrace now SKIPS the trace-time
// review hook (#793) for any push_fixup manifest, precisely because that hook
// keyed on the throwaway `fishhawk verify wip` verify sha (bundle.ExtractHeadSHA)
// — a sha that may never reach the branch, which certified fixes against an
// orphan on run 8ae65577. Called from succeedFixupPushStage after the
// fixup_pushed audit entry lands, it sources the review diff from
// ComparePatch(base, pushedHead) — the commit the PR will merge.
//
// The guards below are retained unchanged. On the normal path the #1957
// same-pass guard (a) simply never fires, because no trace-time started entry
// precedes this call now that the trace-time dispatch is suppressed; it stays as
// the defence against an OLDER-runner bundle whose manifest omits push_fixup, so
// the trace-time hook still dispatched (that older bundle is indistinguishable
// from a non-fix-up one at the hook, the safe over-review direction). The
// original #1932 miss it was written for — a raw trace routed to
// failStageCategoryB before the review hook, so no started entry after the
// trigger — is still handled: implement_review_status would otherwise stay
// 'pending' forever and wedge the audit-complete merge gate.
//
// Guards, in order — each fails closed to no-second-review, because a double
// dispatch is the worse failure (2x review cost, divergent verdicts, and #777's
// review_action_hint over-firing on the stale first verdict):
//
//	(a) AuditRepo nil → skip (the started ledger is unreadable).
//	(a2) same-pass guard (#1957): ANY implement_review_started entry for the
//	    stage recorded AFTER this pass's newest stage_fixup_triggered entry means
//	    the trace-time hook (#793) already dispatched this pass's round — under
//	    its OWN key, the throwaway WIP-commit verify SHA (bundle.ExtractHeadSHA),
//	    a DIFFERENT namespace than the pushed PR head keyed here, so guard (b)
//	    never matches and the backstop would double-dispatch the same content on
//	    EVERY fix-up push. Skip. A list error on stage_fixup_triggered fails
//	    closed to skip (WARN); with NO trigger entry for the stage the guard
//	    passes through unchanged (the non-fix-up caller shape). The genuine #1932
//	    miss (raw trace routed to failStageCategoryB before the review hook, so
//	    no started entry after the trigger) is NOT caught and still dispatches.
//	(b) an implement_review_started entry already exists for (stage, new head)
//	    → the trace-time hook already dispatched for this head, so the backstop
//	    is a no-op and review cost is unchanged (the normal path). A list error
//	    also skips — the backstop must not double-dispatch under an unknown state.
//	(c) the NEWEST implement_review_started entry for THIS stage carries an empty
//	    head_sha → an unkeyed prior round is indistinguishable from a missed one,
//	    so skip (fail closed). Fix-up passes run the committed-tree verify gate,
//	    so bundle heads are present in practice; a residual verify-less miss is
//	    the accepted trade against double-dispatch. WARN-logged so it stays
//	    diagnosable. When NO started entry exists for the stage the trace-time
//	    hook never fired at all, so the backstop proceeds (a genuine miss).
//	(d) GitHub client / run installation not wired → the same CLI/dev posture
//	    DispatchConsolidatedReview carries (INFO-log and skip).
//
// When the guards pass it dispatches on a detached, shutdown-tracked goroutine.
// The first parent round uses the full consolidated comparison (#5920).
// For a re-review ComparePatch(baseSHA, headSHA) IS the fix-up delta — baseSHA is the branch head
// the fix-up committed onto (the fixup_pushed report's base_sha), coherent with
// the #1725 delta re-review framing runImplementReviews applies — mapped through
// consolidatedReviewDiff and handed to runImplementReviews for the new head. That
// call reuses runImplementReviews' own (stage_id, head_sha) idempotency guard
// (#797) as the second line against a double dispatch, and its gating-reject
// return is intentionally ignored: the stage is already terminal/restored at
// push-report time, so there is no in-flight transition to fail (the
// consolidated-review call-site rationale, trace.go ~2687).
//
// Gate evidence (#3042). This path has no bundle in hand at the call site, but
// the fix-up stage ALREADY uploaded one carrying its committed-tree
// gate_evidence (the #794 forward gate ships the trace BEFORE the push), so the
// dispatch LOADS it via resolveStageGateEvidence rather than passing nil. When
// it cannot be loaded the reviewer is handed a GateEvidence carrying only the
// named machine reason, so the round always renders a gate-evidence section —
// populated or explicitly reason-named — and never the silently omitted section
// that let reviewers re-raise the same unresolvable "no evidence attached"
// concern against every new head.
func (s *Server) maybeBackstopFixupReReview(ctx context.Context, runID uuid.UUID, stage *run.Stage, headSHA, baseSHA string) {
	if s.cfg.AuditRepo == nil {
		return
	}
	started, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, "implement_review_started")
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"fixup re-review backstop: list implement_review_started failed — skipping backstop",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stage.ID.String()),
			slog.String("error", err.Error()))
		return
	}
	// Same-pass guard (#1957): a legacy trace-time review hook (#793)
	// can key a later re-review on the throwaway WIP-commit verify SHA
	// (bundle.ExtractHeadSHA). That differs from the pushed PR head, so
	// checking only (stage, head) could dispatch the same content twice.
	// Modern push_fixup manifests wait for the report (#2884). Skip
	// when ANY implement_review_started entry for the stage was recorded AFTER
	// this pass's newest stage_fixup_triggered entry — whatever SHA it keyed on,
	// the trace-time hook already dispatched this pass's round. The genuine #1932
	// miss (raw trace routed to failStageCategoryB before the review hook, so NO
	// started entry after the trigger) still dispatches. A list error fails
	// closed to skip (WARN), matching the backstop's fail-closed posture; when NO
	// stage_fixup_triggered entry exists for the stage the guard passes through
	// unchanged.
	triggered, terr := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryStageFixupTriggered)
	if terr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"fixup re-review backstop: list stage_fixup_triggered failed — skipping backstop",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stage.ID.String()),
			slog.String("error", terr.Error()))
		return
	}
	if triggerSeq, ok := newestFixupTriggeredSequence(triggered, stage.ID); ok &&
		implementReviewStartedAfter(started, stage.ID, triggerSeq) {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
			"fixup re-review backstop: trace-time hook already dispatched this pass's round — skipping to avoid #1957 double-dispatch",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stage.ID.String()),
			slog.String("head_sha", headSHA))
		return
	}
	// (b) Normal path: the trace-time hook already dispatched for this head.
	if implementReviewAlreadyStarted(started, stage.ID, headSHA) {
		return
	}
	// (c) Conservative empty-head skip: an unkeyed prior round cannot be told
	// apart from a missed one, so fail closed rather than risk a double review.
	if newestSHA, found := newestImplementReviewStartedHead(started, stage.ID); found && newestSHA == "" {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"fixup re-review backstop: newest implement_review_started for stage has empty head_sha — skipping to avoid double-dispatch",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stage.ID.String()),
			slog.String("head_sha", headSHA))
		return
	}
	// (d) The diff source needs the run row. CLI/dev posture is decided
	// PER-FAMILY after GetRun via forgeCompareFor (E45.47 / #3464); a nil GitHub
	// client no longer skips here, so a GitLab run with no GitHub client reaches
	// the forge ladder — a github-family run still skips with 'github client not
	// wired'.
	if s.cfg.RunRepo == nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
			"fixup re-review backstop: run repo not wired — skipping dispatch",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stage.ID.String()))
		return
	}
	runRow, err := s.cfg.RunRepo.GetRun(ctx, runID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"fixup re-review backstop: get run failed — skipping dispatch",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stage.ID.String()),
			slog.String("error", err.Error()))
		return
	}
	comparer, scope, repo, reason := s.forgeCompareFor(runRow)
	if reason != "" {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
			"fixup re-review backstop: forge compare not wired — skipping dispatch",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stage.ID.String()),
			slog.String("reason", reason))
		return
	}

	stageID := stage.ID
	reviewCtx := context.WithoutCancel(ctx)
	s.bgReviews.Add(1)
	go func() {
		defer s.bgReviews.Done()
		if len(started) == 0 {
			target, err := s.firstFanInRoundFor(reviewCtx, runRow, stageID)
			if err != nil {
				s.cfg.Logger.WarnContext(reviewCtx, "fixup review: first-round proof unavailable", "error", err)
				return
			}
			if target != nil {
				if target.latestVerify || target.pushed == "" || target.pushed != headSHA {
					return
				}
				firstCtx := context.WithValue(reviewCtx, firstFanInRoundKey{}, target)
				_, _ = s.runConsolidatedReviewRound(firstCtx, runRow, stageID, "", "", comparer, scope, repo)
				return
			}
		}
		cmp, cerr := comparer.ComparePatch(reviewCtx, scope, repo, baseSHA, headSHA)
		if cerr != nil {
			s.cfg.Logger.LogAttrs(reviewCtx, slog.LevelWarn,
				"fixup re-review backstop: compare patch failed — review not dispatched",
				slog.String("run_id", runID.String()),
				slog.String("base", baseSHA), slog.String("head", headSHA),
				slog.String("error", cerr.Error()))
			return
		}
		diff := consolidatedReviewDiff(cmp)
		// The gating-reject return is intentionally ignored: the fix-up stage is
		// already terminal/restored at push-report time, so there is no in-flight
		// transition to fail to category-B (the consolidated-review rationale
		// above). The started/reviewed round and any concerns attach to the
		// implement stage regardless of authority, re-arming the merge gate.
		//
		// Gate evidence (#3042): load the fix-up stage's OWN uploaded bundle so
		// the re-review carries the committed-tree verify tail. On a LOAD degrade
		// (nil evidence + a named reason), allocate a GateEvidence carrying only
		// that reason (the established allocate-if-needed pattern
		// OperatorScopeUndelivered uses) so the section renders as an EXPLICIT
		// named absence instead of being omitted. On the PARTIAL path a NON-nil
		// evidence comes back WITH the reason already stamped onto it — nothing to
		// allocate, the resolver owns the naming — so the guard below is
		// deliberately keyed on `gateEvidence == nil`, not on `reason != ""`.
		gateEvidence, reason := s.resolveStageGateEvidence(reviewCtx, runID, stageID)
		if gateEvidence == nil && reason != "" {
			gateEvidence = &prompt.GateEvidence{VerifyEvidenceUnavailableReason: reason}
		}
		// The round source (#4077) records the compare base so a
		// restart-orphaned round is re-dispatched as ComparePatch(baseSHA, headSHA).
		srcCtx := withReviewRoundSource(reviewCtx, reviewRoundSource{Origin: reviewRoundOriginFixupPush, BaseSHA: baseSHA})
		// No stage edge here: the result is discarded, and an interrupted round is the boot sweep's.
		s.runImplementReviews(srcCtx, runID, stageID, diff, nil, headSHA, gateEvidence)
	}()
}

// consolidatedReviewDiff maps a githubclient compare result onto a
// policy.Diff for the consolidated review: each changed file's GitHub
// word-form status becomes a policy.Status letter, and the reconstructed
// unified diff rides on Patch for the reviewer's content-level lens.
func consolidatedReviewDiff(cmp *githubclient.ComparePatchResult) policy.Diff {
	// Carry the forge truncation through to the review (#2875): a GitHub-capped
	// compare (fix-up delta or consolidated fan-out diff) reaches the reviewer as
	// a PREFIX, and mapping Truncated/TruncationReason here is what fires the
	// truncation notice + operator audit on those paths. Before #2875 both were
	// discarded and the reviewer got no signal at all.
	diff := policy.Diff{
		Patch:                 cmp.Patch,
		PatchTruncated:        cmp.Truncated,
		PatchTruncationReason: cmp.TruncationReason,
	}
	diff.ChangedFiles = make([]policy.ChangedFile, 0, len(cmp.Files))
	for _, f := range cmp.Files {
		diff.ChangedFiles = append(diff.ChangedFiles, policy.ChangedFile{
			Path:    f.Path,
			Status:  githubStatusToPolicy(f.Status),
			OldPath: f.PreviousPath,
		})
	}
	return diff
}

// githubStatusToPolicy maps GitHub's compare word-form file status onto the
// single-letter policy.Status. Unknown / "modified" both fall through to M.
func githubStatusToPolicy(status string) policy.Status {
	switch status {
	case "added":
		return policy.StatusAdded
	case "removed":
		return policy.StatusDeleted
	case "renamed":
		return policy.StatusRenamed
	case "copied":
		return policy.StatusCopied
	case "changed":
		return policy.StatusTypeChg
	default:
		return policy.StatusModified
	}
}

// emitConsolidatedReviewTruncated writes the durable degradation signal
// (#1060) when GitHub truncated the consolidated diff before review.
// Best-effort, system actor; attached to the parent implement stage so it
// sits beside the consolidated review's other entries.
func (s *Server) emitConsolidatedReviewTruncated(ctx context.Context, runID, stageID uuid.UUID, reason string, changedFiles int) {
	if s.cfg.AuditRepo == nil {
		return
	}
	payload, _ := json.Marshal(map[string]any{"reason": reason, "changed_files": changedFiles})
	systemKind := audit.ActorKind("system")
	if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  consolidatedReviewTruncatedCategory,
		ActorKind: &systemKind,
		Payload:   payload,
	}); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "consolidated review: append truncation audit failed",
			slog.String("run_id", runID.String()), slog.String("error", err.Error()))
	}
}

// The winner alone walks still-pending acceptance, after publishing the
// start and releasing reviewDispatchMu. Never re-dispatch a host park.
func (s *Server) wakeFirstFanInAcceptance(ctx context.Context, runID, acceptanceID uuid.UUID) {
	if s.cfg.Orchestrator == nil {
		return
	}
	stages, err := s.cfg.RunRepo.ListStagesForRun(ctx, runID)
	if err == nil {
		impl, acc := run.FirstFanInStages(stages)
		if acc == nil || acc.ID != acceptanceID || acc.State != run.StageStatePending || impl.State != run.StageStateSucceeded {
			return
		}
		_, err = s.cfg.Orchestrator.AdvanceAfterFirstReviewStart(ctx, runID)
	}
	if err != nil {
		s.cfg.Logger.WarnContext(ctx, "first consolidated review: acceptance advance failed", "run_id", runID, "error", err)
	}
}

// reviewDispatchMu serializes the implement-review dispatch dedup critical
// section in runImplementReviews — the #797 (stage_id, head_sha) absence check
// PLUS the implement_review_started emit, held together so the pair is atomic.
// A first fan-in verify start takes this lock last, after both admissions,
// through the implement reopen. Never acquire admission here. D5 runs before
// locking and the acceptance wake runs after unlocking.
//
// The raw trace hook (#793), push backstop (#1932) and consolidated review
// from Advance can converge on the same (stage, new head). The #797 guard is a
// read-then-append across two separate AuditRepo calls; without a lock spanning
// them, a push report arriving while the trace-time dispatch is between its
// absence check and its started-emit lets BOTH observe no started entry, both
// emit, and both dispatch — the double review (2× cost, divergent verdicts, and
// #777's review_action_hint over-firing on the stale first verdict) the backstop
// exists to avoid. The backstop's own pre-goroutine absence check (guard (b)) is
// only a fast no-op path; the load-bearing atomic guarantee is HERE, where both
// dispatchers converge.
//
// Process-global: one backend serves both the trace upload and the pull-request
// report for a run, so a single mutex closes the race for every (stage, head).
// The ordinary check reads one list. A first consolidated round refreshes
// the run, stages, child and audit proof here instead. Both paths include
// the started append and — since #2797 — the
// declared-document and review-convention resolution (resolveReviewDocuments,
// E55.3 / #2244) and the prompt build, which sit between the guard and the emit
// so a duplicate dispatch can never resolve, attribute or fail on documents.
// With no declaration seam and no selected convention the resolution is inert
// and reads nothing (not even the reviewed stage). Otherwise its RESOLVE phase
// — the seam call, the credential scope and every forge read — is bounded by
// reviewDocumentResolveTimeout. Only runs that declare documents or select
// review conventions pay that extra cost. Every exit from the section —
// the duplicate early return, a resolution failure, a prompt-build failure and
// the started emit — unlocks it (pinned by
// TestRunImplementReviews_PromptBuildFailure_ReleasesDispatchLock). The coarse
// scope does not harm throughput at v0 review volumes (mirrors the p95CacheMu
// rationale). A multi-replica deployment where the two reports land on
// different replicas would need a DB-level uniqueness guard for the durable
// dedup; the in-process lock is the proportionate v0 fix and does not regress
// that future work.
var reviewDispatchMu sync.Mutex

// buildImplementReviewPrompt is the prompt builder the implement-review
// dispatch (runImplementReviewsForTree) calls INSIDE the reviewDispatchMu
// section, and the supplemental base-rebase re-invoke pass
// (runSupplementalReinvokeReview) calls after exporting its review tree. It is
// a package-level seam (#2797 item 2) only so a test can make the build fail
// and prove the lock is released, and the exported tree removed (#4160), on
// that exit; production never reassigns it. Server tests do not run in
// parallel, so a test overriding it restores it in t.Cleanup.
var buildImplementReviewPrompt = prompt.Build

// runImplementReviews resolves the implement stage's review config and
// dispatches the review agents after the diff has landed in the trace
// bundle (ADR-027 impl 2/2). It mirrors runPlanReviews' decoupling (#584):
// the cheap request-scoped reads (GetRun, resolveStageReviewers,
// loadApprovedPlanForRun, prompt.Build) run on the caller's context, then
// it branches on authority:
//
//   - gating (reviewers.agent>0 && human==0): runs the review loop
//     SYNCHRONOUSLY and returns true when any verdict is reject — the
//     caller (advanceStageAfterTrace) then fails the stage as category-B
//     so the terminal awaiting_approval advance is blocked. Gating review
//     can't be detached: the failed-B transition has to land before the
//     terminal transition. scope.files drift is flag-only — a
//     {category:"scope"} concern never forces a reject (ADR-027 Decision
//     Q6); only an overall verdict of reject blocks.
//
//   - advisory (reviewers.agent>0 && human>0): dispatches the review loop
//     on a DETACHED context (context.WithoutCancel) in a goroutine tracked
//     by s.bgReviews, and returns false immediately. The terminal
//     awaiting_approval/succeeded transition then proceeds while the
//     review runs to its own FISHHAWKD_PLAN_REVIEW_TIMEOUT budget,
//     decoupled from the runner's upload client timeout — the human gate
//     stays authoritative, so the advisory verdict landing after
//     advancement is fine.
//
// Also returns true WITHOUT running a reviewer when, under gating authority,
// the documents declared for the implement stage — or a REQUIRED review
// convention the workflow selects for it (E55.3 / #2244) — cannot be resolved
// or attributed (#2797); an implement_review_failed entry (reason
// document_injection_failed: …, review_convention_missing: … for a missing
// required convention) names the cause. Under advisory authority the same
// failure records that entry and returns false.
//
// A verdict whose convention-category concerns exceed their severity_cap is
// clamped at ingest, so a reject resting only on clamped highs does NOT gate
// (runImplementReviewInvocationsWithConventions).
//
// Returns false (no gating block) when:
//   - RunRepo is nil
//   - the workflow spec carries no implement stage with reviewers.agent>0
//   - no reviewer backend is configured (emits implement_review_skipped,
//     then proceeds)
//   - no approved plan is available
//   - authority is advisory (review runs detached, never blocks)
//   - all review agents approve (or approve_with_concerns)
//
// Under gating authority it ALSO returns true when a persona a FIRED
// escalation attached cannot run (#3913, escalationPersonaGateBlock); the
// trace-upload caller of runImplementReviewsForTree then fails the stage with
// the named reason. The post-success callers (fix-up push re-review,
// consolidated review) ignore this return, exactly as they ignore a reject.
//
// Per-invocation errors are WARN-logged and skipped so a transient
// reviewer failure doesn't block the stage — the diff is already stored.
func (s *Server) runImplementReviews(ctx context.Context, runID, stageID uuid.UUID, diff policy.Diff, scopeDrift []string, headSHA string, gateEvidence *prompt.GateEvidence) bool {
	return s.runImplementReviewsForTree(ctx, runID, stageID, diff, scopeDrift, headSHA, "", "", gateEvidence).blocked()
}

// implementReviewGatingFailureReason returns the category-B failure reason a
// gating implement-review round records, or "" when it does not fail the
// stage. block is escalationPersonaGateBlock's result (#3913); when non-empty
// it wins over a reject verdict (a fix-up cannot clear it), mirroring
// planReviewGatingFailureReason. Both keep implementReviewGatingRejectPrefix,
// which handleShipPullRequest's dangling-PR close matches (#877).
func implementReviewGatingFailureReason(rejected bool, block string) string {
	if block != "" {
		return implementReviewGatingRejectPrefix + ": " + block
	}
	if rejected {
		return implementReviewGatingRejectReason
	}
	return ""
}

// runImplementReviewsForTree is runImplementReviews plus the round's reviewed
// identity (#3655, #3665): treeSHA and changeID are the tree_sha and change_id
// of the bundle's authoritative verify_run, read as ONE pair from that same
// event (bundle.ExtractVerifyIdentity) and stamped onto the
// implement_review_started payload so the success PR ship can detect a round
// that judged a CHANGE the PR does not carry (review_head_mismatch). changeID
// is the comparison key; treeSHA rides along as a human coordinate. Only the
// trace-time bundle path knows them; every other caller goes through
// runImplementReviews and records neither, which the ship-side check treats as
// undecidable (fail-closed to silence).
//
// Its blockReason is the GATING failure reason, "" meaning not blocked (#3913):
// the reject literal implementReviewGatingRejectReason for a reject verdict or a
// gating document-injection / required-convention failure, or
// implementReviewGatingFailureReason's escalation_persona_unavailable reason
// when an escalation-attached persona could not run. The caller fails the
// stage with it verbatim; every reason carries
// implementReviewGatingRejectPrefix. The post-success rounds (fix-up push
// re-review, consolidated review) ignore it, exactly as for a reject.
//
// interrupted means shutdown stopped this gating round, or a retried upload at
// this head found its gating round lost (ADR-140 (#5047) D8). No stage decision
// exists and the caller moves nothing.
func (s *Server) runImplementReviewsForTree(ctx context.Context, runID, stageID uuid.UUID, diff policy.Diff, scopeDrift []string, headSHA, treeSHA, changeID string, gateEvidence *prompt.GateEvidence) reviewDispatchOutcome {
	// Rebuild repair evidence on either producer and on replay. A pure
	// verify round has no fix-up bundle and retains its D5 evidence below.
	roundSrc, roundSrcOK := reviewRoundSourceFrom(ctx)
	if roundSrc.Origin == reviewRoundOriginConsolidated && gateEvidence == nil {
		if _, pushed := s.fixupPushedSequenceForHead(ctx, runID, stageID, headSHA); pushed {
			var reason string
			gateEvidence, reason = s.resolveStageGateEvidence(ctx, runID, stageID)
			if gateEvidence == nil && reason != "" {
				gateEvidence = &prompt.GateEvidence{VerifyEvidenceUnavailableReason: reason}
			}
		}
	}
	// #3400: decide whether this round's gate evidence came from an uploaded
	// bundle at ENTRY, before any of the allocate-if-nil blocks below
	// (operator-scope-undelivered, per-slice verify, obligations) can conjure a
	// non-nil GateEvidence that no bundle produced.
	bundleDerivedGateEvidence := isBundleDerivedGateEvidence(gateEvidence)
	if s.cfg.RunRepo == nil {
		return reviewDispatchOutcome{}
	}

	runRow, err := s.cfg.RunRepo.GetRun(ctx, runID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "implement review: get run failed",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()),
		)
		return reviewDispatchOutcome{}
	}

	// Diff secrets check (E80.3 / #3760): deterministic, no model call, run
	// over the ADDED lines of THIS round's diff — the bundle diff on a first
	// review, ComparePatch(fixupBase, head) (the pass delta) on the fix-up
	// re-review backstop, and the consolidated compare on a decomposed
	// parent's review, all of which reach this function. Placed BEFORE the
	// reviewer-configuration early return below so it runs even when no model
	// reviewer is configured, and before persona resolution (the seam E80.5 /
	// #3762 will consume). Nothing here auto-clears a raised concern, so a
	// later pass delta that omits an earlier hit can never falsely clear it.
	//
	// A boot re-dispatch of a restart-orphaned round (#4077) SKIPS it: the check
	// ran synchronously, here, before the orphaned round's
	// implement_review_started was appended, and the re-dispatch reviews that
	// same diff. Only the server-internal re-dispatch marker skips it
	// (review_round_context.go); every ordinary round runs it.
	//
	// An operator re-run (#4219) skips it too, for the same reason — the check
	// already ran for the round being re-run — but only when its marker
	// VERIFIES (rerunBypassApplies): a marker naming another stage, another
	// head or a round that is no longer the run's newest runs the check like
	// an ordinary round.
	_, redispatch := reviewRedispatchFrom(ctx)
	if !redispatch && !s.rerunBypassApplies(ctx, runID, stageID, headSHA) {
		_ = s.raiseDiffSecretConcerns(ctx, runID, stageID, diff, headSHA)
	}

	reviewersCfg := s.resolveStageReviewers(ctx, runRow, spec.StageTypeImplement)
	if reviewersCfg == nil || reviewersCfg.AgentCount() == 0 {
		return reviewDispatchOutcome{}
	}

	authority := planreview.ResolveAuthority(*reviewersCfg)

	// No reviewer backend wired but the spec requested agent review.
	// Emit implement_review_skipped so the degradation is auditable,
	// then proceed (in advisory mode the human gate remains
	// authoritative). Mirrors runPlanReviews.
	if s.defaultPlanReviewer() == nil {
		if s.cfg.AuditRepo != nil {
			payload, _ := json.Marshal(planreview.ReviewSkippedPayload{
				Reason:           planreview.ReasonReviewerNotConfigured,
				ConfiguredAgents: reviewersCfg.AgentCount(),
				Authority:        authority,
			})
			systemKind := audit.ActorKind("system")
			if _, aerr := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
				RunID:     runID,
				StageID:   &stageID,
				Timestamp: time.Now().UTC(),
				Category:  "implement_review_skipped",
				ActorKind: &systemKind,
				Payload:   payload,
			}); aerr != nil {
				s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "implement review: append implement_review_skipped audit entry failed",
					slog.String("run_id", runID.String()),
					slog.String("error", aerr.Error()),
				)
			}
		}
		return reviewDispatchOutcome{}
	}

	// Load the approved plan for the self-review guard (GeneratedBy.Model)
	// and the implement_review prompt's scope/approach/verification. No
	// plan → skip review (the diff has nothing to be measured against).
	approvedPlan, err := s.loadApprovedPlanForRun(ctx, runID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "implement review: load plan failed",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()),
		)
		return reviewDispatchOutcome{}
	}
	if approvedPlan == nil {
		return reviewDispatchOutcome{}
	}

	// Paths the operator authorized at approval time via the #730
	// approval-condition prose fold or the #824 add_scope_files structured
	// fold that are NOT already in the raw plan scope.files (#829). The
	// implement-stage prompt folds these into its effective scope, but this
	// review prompt is built directly from approvedPlan, so we recompute the
	// folds here (reusing the same resolvers handleGetStagePrompt uses) and
	// thread the remainder through (trig.AmendedScopeFiles below) so the
	// reviewer treats them as in-scope rather than flagging them as scope drift.
	approvalScopeAdds := s.amendedScopeFilesForReview(ctx, runRow, approvedPlan)
	// A decomposed parent's fan-out scope (#4425): every sub_plan-only path and
	// every slice's add_scope_files_to_slice grant, from the SAME resolver the
	// parent fix-up serve reads (decomposedParentScopeChannels). Nil for every
	// run that is not a decomposed parent.
	parentFanOut := s.parentFanOutScopeForReview(ctx, runRow, approvedPlan)
	trig := prompt.Trigger{
		Repo:         runRow.Repo,
		ApprovedPlan: approvedPlan,
		Diff:         renderDiffForReview(diff),
		// Full unified-diff hunks for content-level review (#585). Empty
		// when the bundle predates the patch field or the runner couldn't
		// compute it — buildImplementReview falls back to the file list.
		DiffPatch: diff.Patch,
		// Runner-reported paths excluded from the scope-bounded diff that
		// the operator may stage into the final commit (#695). Lets the
		// reviewer distinguish an operator-stageable drift path from a
		// genuinely missing file. Empty/nil when there was no drift.
		ScopeDrift: scopeDrift,
		// The operator's binding approve-with-conditions text (#1021), via
		// the same resolver the implement-stage prompt uses (decomposed-
		// child/retry-parent fallback included). The conditions AMEND the
		// plan (#558), so the reviewer must see them or a diff correctly
		// implementing an amendment reads as a plan deviation. Fix-up
		// re-reviews inherit this for free: the post-fixup re-dispatch
		// routes through this same function.
		ApprovalConditions: s.resolveApprovalConditions(ctx, runRow),
		// The stage's previously recorded OPEN implement-review concerns for the
		// delta-verification section (#984): open states the reviewer must
		// resolve via concern_resolutions. A first review finds no rows → empty
		// set → the section is omitted and the prompt stays byte-identical; the
		// post-fixup re-review (same stage_id, new head_sha per #797) finds the
		// addressed_pending rows the fix-up trigger wrote.
		PriorConcerns: s.priorConcernsForReview(ctx, runID, stageID),
		// The stage's SETTLED concerns for the "Settled concerns" ledger
		// (#1913): operator arbitrations (waived, deferred) + prior rounds'
		// resolved rows (addressed, superseded), carried forward so a round-N
		// reviewer has the settled history and does not re-raise a settled
		// finding reworded. Empty on a first review → the ledger is omitted and
		// the prompt stays byte-identical to the pre-#1913 output.
		SettledConcerns: s.settledConcernsForReview(ctx, runID, stageID),
		// Machine-verified gate results from the bundle's gate_evidence
		// event (#963), pre-redacted runner-side. Nil (older bundles,
		// no gate ran, extraction error) keeps the prompt byte-identical.
		GateEvidence: gateEvidence,
	}
	// #4425: a decomposed parent's consolidated branch carries every slice's
	// commit, so its sub_plan-only paths and slice grants must be in the
	// reviewer's approval-amended list or criterion 4 flags an edit to one of
	// them as scope drift (a parent fix-up admitted by the #4338 serve, or the
	// first consolidated round). Approval adds first, fan-out paths after.
	trig.AmendedScopeFiles = appendFanOutPaths(approvalScopeAdds, parentFanOut)
	// Conflict-resolution framing (#4795): an additional prompt section on a
	// conflict_resolution round, read through the one framing loader.
	if fr, ok := conflictResolutionFramingFrom(ctx); ok {
		trig.ConflictResolution = fr.promptContext()
	}
	// Decomposed-parent rollup (#2820): a fan-out CHILD's APPROVED mid-stage scope
	// amendment lives under the CHILD run id, so a path an operator authorized on a
	// slice reaches this parent's consolidated diff with no provenance on the
	// parent and reads as scope drift (#2237, #2239). Resolve the children's
	// approved amendments ONCE here; the value is consumed by BOTH the review
	// section (buildImplementReview) and the provenance fold (scopeProvenanceForReview,
	// which receives trig by value below). nil for every non-decomposed run.
	trig.ChildAmendedScopeFiles = s.childApprovedAmendmentScopePaths(ctx, runID)
	// Decomposed-parent fan-in verify (ADR-090 D5 / #4018): on a consolidated
	// round, the passed merge-candidate verify bound to exactly this head is the
	// AUTHORITATIVE parent-level verify evidence. It is injected HERE, after
	// bundleDerivedGateEvidence was decided at entry, so the approval-conditions
	// branch below reads this round exactly as before — no bundle was uploaded,
	// so there is no commit-message sidecar to call unrecorded — and AHEAD of
	// the per-slice rollup, so the decomposed_parent_no_parent_level_verify
	// marker is never stamped over a real parent-level verify. Nil for every
	// other round (fanInVerifyGateRun keys on the consolidated round origin).
	if fanInRun, fanInSummary := s.fanInVerifyGateRun(ctx, runID, headSHA); fanInRun != nil {
		if gateEvidence == nil {
			gateEvidence = &prompt.GateEvidence{}
			trig.GateEvidence = gateEvidence
		}
		gateEvidence.VerifyRuns = append(gateEvidence.VerifyRuns, *fanInRun)
		if gateEvidence.VerifySummary == nil {
			gateEvidence.VerifySummary = fanInSummary
		}
	}
	// One child walk resolves verify rows (#3132) and the independent index
	// of structured self-reports (#6199) before passing rows are capped.
	// A fan-out parent's implement stage spawns no agent and uploads no
	// bundle, so on the consolidated review
	// gateEvidence carries at most the fan-in merge-candidate verify injected
	// just above (ADR-090 D5) — nil when the workflow declares no verify command
	// — and the reviewer would otherwise judge the LARGEST diff the loop
	// produces with no per-slice compile/test state. Each CHILD did upload a
	// trace carrying its own committed-tree gate; this resolves them per slice.
	//
	// Placed HERE rather than at the DispatchConsolidatedReview call site so it
	// covers BOTH parent review paths — the consolidated first review (which
	// passes nil today) and the parent fix-up re-review dispatched from
	// maybeBackstopFixupReReview. An empty result changes nothing and leaves
	// gateEvidence nil, keeping every ordinary run's prompt byte-identical.
	if children := s.childSliceGateEvidence(ctx, runID); len(children.SliceVerify) > 0 {
		if gateEvidence == nil {
			gateEvidence = &prompt.GateEvidence{}
			trig.GateEvidence = gateEvidence
		}
		gateEvidence.SliceVerify = children.SliceVerify
		gateEvidence.SliceVerifyOmitted = children.SliceVerifyOmitted
		gateEvidence.SliceReports = children.SliceReports
		// Name the STRUCTURAL cause, and only when the parent carries no verify
		// evidence of its own and nothing already named a reason. Reusing one of
		// resolveStageGateEvidence's transport-gap literals would assert the
		// wrong cause: a fan-out parent has no parent-level gate BY
		// CONSTRUCTION, not because an artifact failed to arrive.
		if len(gateEvidence.VerifyRuns) == 0 && gateEvidence.VerifySummary == nil &&
			gateEvidence.VerifyEvidenceUnavailableReason == "" {
			gateEvidence.VerifyEvidenceUnavailableReason = decomposedParentNoParentLevelVerifyReason
		}
	}
	// Mid-stage amendment rollup (#2874): a path the operator APPROVED via
	// fishhawk_decide_scope_amendment WHILE THIS STAGE RAN was folded into the
	// runner's ENFORCED scope, but this review prompt is built from the raw
	// approved plan — so without surfacing it the reviewer flags a correctly-
	// amended file as drift (run bff9a242: two reviewers, two waivers, one
	// spurious medium). The resolver is DELIBERATELY stage-scoped
	// (a.StageID == stageID, the SAME filter the enforced fold
	// resolveApprovedScopeAmendments applies), so the rendered section is a
	// SUBSET of the runner-enforced permission and can never assert in-scope a
	// path the scope gate would have rejected. Consumed by the review section
	// only: the #1407 operatorAdded union and scopeProvenanceForReview already
	// union approvedAmendmentScopePaths, so re-folding here would double-count.
	trig.MidStageAmendedScopeFiles = s.stageApprovedAmendmentScopePaths(ctx, runID, stageID, approvedPlan)
	if runRow.IssueContext != nil {
		trig.IssueTitle = runRow.IssueContext.Title
		trig.IssueBody = runRow.IssueContext.Body
		// Map the cached comments so the implement-review prompt renders the
		// same comment-borne refinements the planner saw (#622) — identical
		// shape to fillIssueContext branch 1.
		for _, c := range runRow.IssueContext.Comments {
			trig.IssueComments = append(trig.IssueComments, prompt.IssueComment{
				Author:    c.Author,
				Body:      c.Body,
				CreatedAt: c.CreatedAt,
			})
		}
	}
	if runRow.TriggerRef != nil {
		if n, ok := parseIssueRef(*runRow.TriggerRef); ok {
			trig.IssueNumber = n
		}
	}

	// Delta re-review (#1725). On a post-fix-up re-review — detected by the
	// presence of an addressed_pending prior concern (the rows the fix-up trigger
	// wrote when it routed concerns back to the agent) — replace the full
	// base..head PR diff with ONLY the fix-up delta since the head the previous
	// review ran against, so the reviewer focuses on whether the routed concerns
	// are resolved and the stable prefix caches across rounds. resolveFixupDeltaDiff
	// fails closed to the full diff on ANY miss (not wired, no PR,
	// unresolvable/degenerate prior head, compare error), so first-review coverage
	// is unchanged. A repair before first review can already have routed
	// concerns and two reported heads. A consolidated source always keeps
	// its full comparison, including on operator rerun and boot replay.
	//
	// The trigger is specifically a ROUTED concern (addressed_pending), NOT any
	// prior concern. Since #1913 waived concerns no longer ride trig.PriorConcerns
	// (they moved to the settled ledger), but the guard still keys on
	// addressed_pending directly, so a run whose only settled context is a waived
	// concern — with no routed round — keeps the full review diff rather than
	// collapsing to a delta with delta framing. The routed concerns and the
	// reviewer's concern_resolutions delta-verification mechanism are preserved
	// either way — they ride on trig.PriorConcerns, which is already set above.
	// reviewedDiff is the diff the round ACTUALLY reviews: the fix-up delta on a
	// delta re-review, else the full diff. The truncation notice + audit derive
	// from it (not from `diff`) so a truncated full diff with a complete delta
	// writes no false record and a complete full diff with a truncated delta
	// writes the true one (#2875 condition 2).
	//
	// A conflict_resolution round (#4795 E3) never takes the delta: its prior
	// reviewed head is not an ancestor-only predecessor of the merge head, so
	// ComparePatch(prior head, merge head) would carry every base commit the
	// merge brought in under delta framing. It reviews the full
	// base...merge-head compare; its addressed_pending concerns still render.
	reviewedDiff := diff
	if hasFixupRoutedConcern(trig.PriorConcerns) && !isConflictResolutionRound(ctx) && roundSrc.Origin != reviewRoundOriginConsolidated {
		if delta, ok := s.resolveFixupDeltaDiff(ctx, runRow, runID, stageID, headSHA); ok {
			trig.Diff = renderDiffForReview(delta)
			trig.DiffPatch = delta.Patch
			trig.DeltaReReview = true
			reviewedDiff = delta
			s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo, "implement review: re-review diff mode",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
				slog.String("mode", "delta"),
			)
		} else {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo, "implement review: re-review diff mode",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
				slog.String("mode", "full"),
			)
		}
	}
	// The round's reviewed-head record (ADR-117 A1.7), built from the diff the
	// round ACTUALLY reviews and the round source the dispatcher set. It rides
	// the implement_review_started entry only; the prompt is unchanged.
	reviewedHead := buildReviewedHead(roundSrc, roundSrcOK, headSHA, treeSHA, changeID, reviewedDiff, trig.DeltaReReview)

	// Diff-truncation notice + operator-facing audit (#2875). The reviewer sees a
	// PREFIX of the change when the runner cut the patch at 256 KiB or the forge
	// capped a compare; today that reaches the prompt with NO signal, so a reviewer
	// that misses the buried marker reports controls it could not see as ABSENT
	// (run bff9a242's two false HIGH findings). Thread the derived fields into the
	// prompt (capped for prompt bloat) and emit one operator-facing audit entry
	// carrying the COMPLETE list. Derived from reviewedDiff so prompt and audit
	// agree; a non-truncated diff leaves every field zero-valued and the prompt
	// byte-identical to today.
	if trunc, ok := deriveReviewDiffTruncation(reviewedDiff); ok {
		trig.DiffPatchTruncated = true
		trig.DiffPatchTruncationReason = trunc.Reason
		trig.DiffPatchTruncationBestEffort = trunc.BestEffort
		promptList := trunc.OmittedFiles
		residual := 0
		if len(promptList) > reviewDiffPromptOmittedCap {
			residual = len(promptList) - reviewDiffPromptOmittedCap
			promptList = promptList[:reviewDiffPromptOmittedCap]
		}
		trig.DiffPatchOmittedFiles = promptList
		trig.DiffPatchOmittedFilesResidual = residual
		s.emitReviewDiffTruncated(ctx, runID, stageID, trunc, residual, trig.DeltaReReview)
	}

	// Operator-scope-undelivered pre-review signal (#1407): the operator may
	// have DELIBERATELY added a scope path — either an add_scope_files path
	// folded at plan approval (already computed as approvalScopeAdds) or
	// an approved mid-stage scope amendment — that the implement commit left
	// UNTOUCHED. Today that is conflated with benign plan-scope under-staging
	// and surfaces only at the implement-review reject → fixup round-trip
	// (E23.9/E23.10). Union both operator-add provenance channels and compute
	// the subset absent from the committed diff. Both channel lookups are
	// best-effort and never block the review (approvedAmendmentScopePaths
	// WARN-logs a nil repo / list error and contributes nothing).
	//
	// #2820 DELIBERATE OMISSION: trig.ChildAmendedScopeFiles (a decomposed
	// parent's children's approved amendments) is NOT unioned here. That set is a
	// PERMISSION granted on a child slice, not a work-order the operator placed on
	// THIS parent; an approved-but-unused child amendment path folded into this
	// signal would surface as an operator-scope-undelivered MISS on the parent,
	// trading the #2820 false drift signal for a false miss signal. It is folded
	// only into the review-facing provenance (scopeProvenanceForReview), never the
	// operator-scope-undelivered union. The #4425 parent fan-out channels
	// (parentFanOut: sub_plan-only paths and slice grants) are likewise a
	// slice's permission, not a work-order on the parent, so they stay out of
	// this signal too: the union reads the UNWIDENED approvalScopeAdds, not
	// trig.AmendedScopeFiles (which now also carries the fan-out paths).
	//
	// #3029: the DELIVERY question is "has this implement STAGE committed the
	// path", not "did THIS PASS touch it" — a fix-up re-review's diff is the
	// fix-up DELTA, so a path delivered by an earlier pass reads as untouched.
	// Resolve the net delivery (including integrated slices on a parent) ONCE here
	// and classify both this signal and the sibling scope-provenance surface
	// against the SAME set, so the two can never contradict each other. Every
	// degrade returns the current pass diff with a named machine reason, and the
	// audit payload + reviewer wording downgrade to the this-pass hedge with it.
	// The reviewed DIFF (reviewedDiff, the #1725 delta framing) is deliberately
	// untouched: this moves the evaluation set only, never what the reviewer reads.
	eval := s.resolveReviewCumulativeEval(ctx, runRow, runID, stageID, headSHA, diff)
	evalDiff := eval.Diff
	operatorAdded := append([]string(nil), approvalScopeAdds...)
	operatorAdded = append(operatorAdded, s.approvedAmendmentScopePaths(ctx, runID)...)
	if undelivered, undeliveredIndeterminate := operatorScopeUndelivered(operatorAdded, evalDiff); len(undelivered) > 0 {
		// Populate the prompt signal so the reviewer sees the miss as a
		// high-priority gate-evidence warning. Allocate gateEvidence if the
		// bundle carried none (mirrors the existing allocate-if-needed
		// pattern), then thread it onto the trigger. Under an indeterminate
		// diff mode (rename rows with no source path) the undelivered status is
		// not determinable — an absent path cannot be distinguished from a
		// rename source — so the flag is threaded through and writeGateEvidence
		// hedges the warning rather than asserting it as fact, matching the
		// scope-provenance surface (#2398 fixup).
		if gateEvidence == nil {
			gateEvidence = &prompt.GateEvidence{}
			trig.GateEvidence = gateEvidence
		}
		gateEvidence.OperatorScopeUndelivered = undelivered
		gateEvidence.OperatorScopeUndeliveredIndeterminate = undeliveredIndeterminate
		// #3029: name the set the decision was made against, so the reviewer is
		// never handed an unqualified "absent from the committed file set".
		gateEvidence.OperatorScopeUndeliveredStageCumulative = eval.StageCumulative
		gateEvidence.OperatorScopeUndeliveredIncompleteReason = eval.IncompleteReason
		gateEvidence.OperatorScopeUndeliveredCumulativeBaseSHA = eval.StageBaseSHA
		gateEvidence.OperatorScopeUndeliveredCumulativeHeadSHA = eval.HeadSHA

		// Append the deterministic advisory audit entry so the miss is
		// visible on the run surface BEFORE any reviewer verdict. Best-effort
		// with a WARN on failure, exactly like the implement_review_skipped
		// emission; a nil AuditRepo skips the entry (mirrors that guard).
		if s.cfg.AuditRepo != nil {
			payload, _ := json.Marshal(operatorScopeUndeliveredPayload{
				UndeliveredPaths:   undelivered,
				UndeliveredCount:   len(undelivered),
				OperatorAddedCount: len(operatorAdded),
				Indeterminate:      undeliveredIndeterminate,
				EvaluatedAgainst:   eval.evaluatedAgainst(),
				HistoryComplete:    eval.StageCumulative,
				IncompleteReason:   eval.IncompleteReason,
				CumulativeBaseSHA:  eval.StageBaseSHA,
				HeadSHA:            eval.HeadSHA,
			})
			systemKind := audit.ActorKind("system")
			if _, aerr := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
				RunID:     runID,
				StageID:   &stageID,
				Timestamp: time.Now().UTC(),
				Category:  operatorScopeUndeliveredCategory,
				ActorKind: &systemKind,
				Payload:   payload,
			}); aerr != nil {
				s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "implement review: append operator_scope_path_undelivered audit entry failed",
					slog.String("run_id", runID.String()),
					slog.String("stage_id", stageID.String()),
					slog.String("error", aerr.Error()),
				)
			}
		}
	}

	// Approval-condition responses signal (#3400). When the trigger carries
	// operator approval conditions AND this round's gate evidence is
	// BUNDLE-DERIVED — non-nil and not the #3042 VerifyEvidenceUnavailableReason
	// placeholder allocated with no bundle in hand — the runner had the chance
	// to peek the commit-message sidecar, so the ABSENCE of a responses section
	// is meaningful. Set ApprovalConditionsAttached so writeGateEvidence renders
	// the unrecorded bullet, and append ONE advisory audit row so the operator
	// can tell "declined with a reason" from "silently ignored" on the run
	// surface. A placeholder-only evidence (no bundle) sets neither: the
	// section may well be in a sidecar this round never saw. The
	// decomposed-parent review path (no bundle) is likewise untouched, even
	// when the ADR-090 fan-in verify above made its gate evidence non-nil:
	// bundleDerivedGateEvidence was decided at entry, before that injection.
	// EVIDENCE ONLY, the #1407/#2737 posture: never touches the
	// review outcome, the stage result, or the fix-up budget.
	if trig.ApprovalConditions != nil && gateEvidence != nil && bundleDerivedGateEvidence {
		gateEvidence.ApprovalConditionsAttached = true
		if gateEvidence.ApprovalConditionResponses == nil && s.cfg.AuditRepo != nil {
			sourcePass := "implement"
			if hasFixupRoutedConcern(trig.PriorConcerns) {
				sourcePass = "fixup"
			}
			payload, _ := json.Marshal(approvalConditionsUnrecordedPayload{HeadSHA: headSHA, SourcePass: sourcePass})
			systemKind := audit.ActorKind("system")
			if _, aerr := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
				RunID:     runID,
				StageID:   &stageID,
				Timestamp: time.Now().UTC(),
				Category:  approvalConditionsUnrecordedCategory,
				ActorKind: &systemKind,
				Payload:   payload,
			}); aerr != nil {
				s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "implement review: append approval_conditions_unrecorded audit entry failed",
					slog.String("run_id", runID.String()),
					slog.String("stage_id", stageID.String()),
					slog.String("error", aerr.Error()),
				)
			}
		}
	}

	// Routed-reporting-obligation undelivered pre-review signal (#2737). A
	// fix-up pass can be routed an instruction that asks the agent to RECORD
	// something on a report surface, and the slim fix-up prompt renders NO
	// PR-description block (the PR already exists), so such an instruction can
	// be declined with nothing marking the omission: the verify gate certifies
	// only the tree and the implement review is diff-only. Re-derive the
	// DECLARED obligation set from the same stage_fixup_triggered audit entry
	// the fix-up prompt rendered from (shared resolver — same entry, same ids),
	// subtract the agent's runner-validated `met` reports carried on
	// gate_evidence, and signal any remainder. Adjacent to the #1407 block and
	// using the same allocate-if-nil gateEvidence pattern.
	//
	// fixupobligation.Undelivered classifies each remainder with a Status the
	// backend derives — `unreported`, `declined`, or `unsatisfiable` — and that
	// string flows verbatim into both prompt.GateFixupReportingObligation.Status
	// and the fixupReportingObligationDetail audit payload here. A PR-body
	// obligation is `unsatisfiable`: it is surfaced EVEN when the agent reported
	// `met`, because the pass could not have written the PR body (#2782), and
	// writeGateEvidence reframes it as a routing-surface limitation rather than
	// an agent omission.
	//
	// EVIDENCE ONLY, byte-for-byte the #1407 posture: this branch appends an
	// advisory audit entry and sets a prompt field. It NEVER touches the review
	// outcome, the stage result, or the fix-up budget — pinned by
	// TestRunImplementReviews_FixupReportingObligation_SignalDoesNotAlterOutcome.
	// A stage with no fix-up trigger derives no obligations and never enters it.
	//
	// The declared set is re-derived from the EXACT stage_fixup_triggered entry
	// the served fix-up prompt pinned (its fixup_report_obligations_declared
	// anchor), NOT from whichever entry is newest now: a second fix-up triggered
	// for this stage between the serve and this review would otherwise make the
	// review report ids the agent never saw. No anchor (no fix-up prompt for this
	// stage ever rendered an obligation block, or the anchor append failed) means
	// no signal — the fail-safe direction for an evidence-only surface.
	var declared []fixupobligation.Obligation
	if anchorSeq := s.resolveFixupReportObligationAnchor(ctx, runID, stageID); anchorSeq > 0 {
		declared, _ = s.resolveFixupReportObligations(ctx, runID, stageID, anchorSeq)
	}
	if len(declared) > 0 {
		var reports []fixupobligation.Report
		if gateEvidence != nil {
			for _, r := range gateEvidence.FixupObligationReports {
				reports = append(reports, fixupobligation.Report{ID: r.ID, Status: r.Status})
			}
		}
		if undelivered := fixupobligation.Undelivered(declared, reports); len(undelivered) > 0 {
			if gateEvidence == nil {
				gateEvidence = &prompt.GateEvidence{}
				trig.GateEvidence = gateEvidence
			}
			details := make([]fixupReportingObligationDetail, 0, len(undelivered))
			for _, f := range undelivered {
				gateEvidence.FixupReportingObligations = append(gateEvidence.FixupReportingObligations,
					prompt.GateFixupReportingObligation{
						ID:     f.ID,
						Source: string(f.Source),
						Status: f.Status,
						Text:   f.Text,
						// Trust provenance rides through from the resolver so
						// an acceptance-derived excerpt reaches the reviewer
						// prompt quarantined rather than inline (#2737 fix-up).
						Untrusted: f.Untrusted,
					})
				details = append(details, fixupReportingObligationDetail{
					ID:          f.ID,
					Source:      string(f.Source),
					Status:      f.Status,
					TextExcerpt: f.Text,
					Untrusted:   f.Untrusted,
				})
			}
			// Best-effort advisory append with a WARN on failure; a nil
			// AuditRepo skips the entry (mirrors the #1407 guard). The resolver
			// above already returned nil under a nil AuditRepo, so this guard is
			// belt-and-braces rather than the sole defense.
			if s.cfg.AuditRepo != nil {
				payload, _ := json.Marshal(fixupReportingObligationUndeliveredPayload{
					DeclaredCount:    len(declared),
					UndeliveredCount: len(undelivered),
					Obligations:      details,
				})
				systemKind := audit.ActorKind("system")
				if _, aerr := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
					RunID:     runID,
					StageID:   &stageID,
					Timestamp: time.Now().UTC(),
					Category:  fixupReportingObligationUndeliveredCategory,
					ActorKind: &systemKind,
					Payload:   payload,
				}); aerr != nil {
					s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "implement review: append fixup_reporting_obligation_undelivered audit entry failed",
						slog.String("run_id", runID.String()),
						slog.String("stage_id", stageID.String()),
						slog.String("error", aerr.Error()),
					)
				}
			}
		}
	}

	// Prior acceptance transcript gate evidence (E72.5 / #3329). When the run's
	// NEWEST acceptance_outcome_recorded entry carries a transcript block, map
	// it onto prompt.GateAcceptanceTranscript so the reviewer sees the bounded,
	// machine-derived per-criterion summary (id / outcome / request count /
	// failing request) — every value grammar-bounded at backend ingest, bodies
	// never carried. The VERDICT is authoritative and the transcript
	// descriptive: the backend already withholds the rows when the transcript
	// disagreed with the verdict (SummarySuppressed), so what is stamped here
	// cannot contradict the verdict headline.
	//
	// EVIDENCE ONLY, byte-for-byte the #1407/#2737 posture: it sets a prompt
	// field and NEVER touches the review outcome, res, the stage result or the
	// fix-up budget. A read error WARN-logs and stamps nothing; no recorded
	// outcome / transcript:null stamps nothing and keeps the prompt
	// byte-identical — pinned by TestRunImplementReviews_AcceptanceTranscript_*.
	if outcome, oerr := s.latestAcceptanceOutcome(ctx, runID); oerr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "implement review: read acceptance outcome for transcript gate evidence failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", oerr.Error()),
		)
	} else if outcome.Recorded && outcome.Transcript != nil {
		if gateEvidence == nil {
			gateEvidence = &prompt.GateEvidence{}
			trig.GateEvidence = gateEvidence
		}
		gateEvidence.AcceptanceTranscript = gateAcceptanceTranscriptFromSummary(outcome.Transcript)
	}

	// Routed-concern NOT-ATTEMPTED pre-review signal (#2896). A fix-up pass
	// reports `succeeded` with no mechanical check that each routed concern was
	// even attempted — the verify gate certifies only the tree and this review is
	// diff-only — so a silently dropped concern is indistinguishable from an
	// addressed one (run 925addab / PR #2895: two concerns routed, only the low's
	// file touched, the medium's file never opened, stage clean). This is the
	// cheapest mechanically-checkable signal: this is the one place holding BOTH
	// the routed concern set (the stage_fixup_triggered payload) and the FIX-UP
	// DELTA diff, so derive each routed concern's implicated files from its
	// routed text, intersect with the committed path set, and surface every
	// concern whose implicated files are ENTIRELY untouched.
	//
	// EVIDENCE ONLY, byte-for-byte the #1407/#2737 posture: an advisory audit
	// entry plus a prompt field. It NEVER touches the review outcome, res, the
	// stage result, or the fix-up budget — pinned by
	// TestRunImplementReviews_UnattemptedConcern_SignalDoesNotAlterOutcome.
	// Untouched implicated files are evidence the concern was NOT ATTEMPTED, and
	// deliberately NOT proof it was not addressed: a concern can be legitimately
	// resolved by editing a different file, or legitimately declined.
	if routed, sharedText, haveTrigger := s.resolveRoutedFixupConcerns(ctx, runID, stageID, headSHA); haveTrigger && len(routed) > 0 {
		// committedPathSet folds rename SOURCES into the touched set so a fix
		// realized as a rename is never a false untouched signal (#2398); a diff
		// whose R rows carry no source path is rename-INDETERMINATE and the
		// untouched label is not determinable at all, so the signal is suppressed.
		// #3029 DELIBERATE OMISSION: this check keeps the PER-PASS `diff`, not the
		// stage-cumulative evalDiff. "Was this routed concern attempted in THIS
		// pass" is genuinely a per-pass question — a concern attempted two passes
		// ago and NOT attempted in this one is exactly what the signal reports —
		// so widening it to the cumulative set would break it.
		committed, _, renameIndeterminate := committedPathSet(diff)
		candidates := fixupAttemptCandidates(approvedPlan, committed)
		if !renameIndeterminate && len(candidates) > 0 {
			classified := make([]fixupattempt.Concern, 0, len(routed))
			for _, rc := range routed {
				classified = append(classified, fixupattempt.Concern{
					ID:       rc.ID,
					Position: rc.Position,
					Severity: rc.Severity,
					Category: rc.Category,
					// Position rides through from routing time; Implicated is the
					// only thing derived here.
					Implicated: fixupattempt.Implicated(rc.Note, candidates),
				})
			}
			findings, undeterminable := fixupattempt.Unattempted(classified, committed)
			// The routed instruction text as a WHOLE (operator_concern; the fix-up
			// reason is audit-only and never read, #5561) routinely names the
			// files a concern's own prose only alludes to — in the #2896
			// incident NEITHER concern note named a path while the operator's
			// free text named both. Those paths cannot be
			// attributed to one concern without guessing, so untouched ones are
			// reported as paths the routed instructions MENTIONED and the pass
			// never touched — no claim about which concern they belong to, and no
			// claim that a mention was an obligation (Implicated drops a path
			// under an explicit "do not touch", but a bare citation is not
			// separable from a requirement lexically).
			mentioned := fixupattempt.Untouched(fixupattempt.Implicated(sharedText, candidates), committed)
			if len(findings) > 0 || len(mentioned) > 0 || undeterminable > 0 {
				details := make([]fixupConcernUnattemptedDetail, 0, len(findings))
				var gateConcerns []prompt.GateFixupUnattemptedConcern
				for _, f := range findings {
					details = append(details, fixupConcernUnattemptedDetail{
						ID:              f.ID,
						Position:        f.Position,
						Severity:        f.Severity,
						Category:        f.Category,
						ImplicatedFiles: f.ImplicatedFiles,
					})
					gateConcerns = append(gateConcerns, prompt.GateFixupUnattemptedConcern{
						ID:              f.ID,
						Position:        f.Position,
						Severity:        f.Severity,
						Category:        f.Category,
						ImplicatedFiles: f.ImplicatedFiles,
					})
				}
				// Only an ACTIONABLE result reaches the reviewer prompt: a
				// pure coverage-gap record (findings and mentioned both
				// empty, undeterminable non-zero) is operator-facing audit
				// only, so a review whose check found nothing to say stays
				// byte-identical.
				if len(gateConcerns) > 0 || len(mentioned) > 0 {
					if gateEvidence == nil {
						gateEvidence = &prompt.GateEvidence{}
						trig.GateEvidence = gateEvidence
					}
					gateEvidence.FixupUnattemptedConcerns = gateConcerns
					gateEvidence.FixupMentionedUntouchedFiles = mentioned
					gateEvidence.FixupUnattemptedUndeterminable = undeterminable
					gateEvidence.FixupRoutedConcernCount = len(routed)
				}
				// Best-effort advisory append with a WARN on failure. The
				// resolver already returned no trigger under a nil AuditRepo, so
				// this guard is belt-and-braces rather than the sole defense.
				if s.cfg.AuditRepo != nil {
					payload, _ := json.Marshal(fixupConcernUnattemptedPayload{
						RoutedCount:             len(routed),
						UnattemptedCount:        len(findings),
						UndeterminableCount:     undeterminable,
						Concerns:                details,
						MentionedUntouchedFiles: mentioned,
					})
					systemKind := audit.ActorKind("system")
					if _, aerr := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
						RunID:     runID,
						StageID:   &stageID,
						Timestamp: time.Now().UTC(),
						Category:  fixupConcernUnattemptedCategory,
						ActorKind: &systemKind,
						Payload:   payload,
					}); aerr != nil {
						s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "implement review: append fixup_concern_unattempted audit entry failed",
							slog.String("run_id", runID.String()),
							slog.String("stage_id", stageID.String()),
							slog.String("error", aerr.Error()),
						)
					}
				}
			}
		}
	}

	// Declared-scope provenance decomposition (#1914): reconstruct the effective
	// scope and decompose the declared-vs-staged count so the reviewer can
	// machine-classify a fold-only divergence as NON-drift. Adjacent to the
	// #1407 block and using the same allocate-if-nil gateEvidence pattern; the
	// #1407 operator_scope_path_undelivered signal is deliberately unchanged.
	// #3029: classify TOUCHED/UNTOUCHED against the SAME stage-cumulative set the
	// operator-scope-undelivered signal used, so the two surfaces can never
	// contradict each other, and carry the set label onto the block so the
	// reviewer is told which set the labels were derived from.
	if eval.ParentScope {
		if gateEvidence == nil && approvedPlan != nil && len(approvedPlan.Scope.Files) > 0 {
			gateEvidence = &prompt.GateEvidence{}
			trig.GateEvidence = gateEvidence
		}
		if gateEvidence != nil {
			gateEvidence.ParentScope = true
		}
	}
	if prov := s.scopeProvenanceForReview(ctx, runID, stageID, approvedPlan, trig, parentFanOut, evalDiff, gateEvidence); prov != nil {
		if gateEvidence == nil {
			gateEvidence = &prompt.GateEvidence{}
			trig.GateEvidence = gateEvidence
		}
		prov.CommittedSetStageCumulative = eval.StageCumulative
		prov.CommittedSetIncompleteReason = eval.IncompleteReason
		gateEvidence.ScopeProvenance = prov
	}

	// Resolve the per-invocation reviewer list (#955) BEFORE building the prompt
	// so the grounding decision (#2486) can key on whether every reviewer in the
	// loop implements the grounding capability. The gate-resolved review_model
	// override (#1416/#1426) is threaded in here so an operator-supplied
	// review_model reaches the adapter; an empty override leaves the spawn
	// byte-identical to today. This is a pure, side-effect-free hoist of the
	// resolution that previously ran after the build.
	reviewModelOverride := s.gateResolvedReviewModel(ctx, runID)
	invocations := s.resolveReviewerInvocationsWithReviewModel(reviewersCfg, reviewModelOverride)

	// Review grounding (#2486): when the whole loop is grounding-capable, export
	// the post-change HEAD under review (the in-scope headSHA — requirement 4) as
	// a read-only tree and name that commit in the prompt. A headSHA absent from
	// the local repository (a decomposed parent's server-pushed consolidated
	// commit) is fetched from origin by reviewsandbox.ExportTree (#4066). An
	// empty headSHA (the no-verify / head_sha-less path) degrades to ungrounded
	// via exportReviewTree's empty-ref guard, as do the kill switch, a reviewer
	// that cannot ground, an absent working dir, and any export failure;
	// groundReview stamps the degrade reason on trig. cleanup ownership is
	// decided at dispatch below (C6).
	treeDir, treeCleanup := s.groundReview(ctx, runRow, headSHA, invocations, &trig)

	// Deferred crew delivery (E77.7 / #3741): the OPEN findings/notices
	// addressed to the reviewer, resolved ONCE per round under the implement
	// stage's id. This is the ONE implement_review render that carries crew
	// text: both the trace-time round and the PR-report re-review backstop
	// reach it through runImplementReviews, while runSupplementalReinvokeReview
	// renders no crew surface (buildImplementReview returns before
	// writeUntrustedCrewMessages), so it resolves and records nothing.
	// Recorded only after the build succeeds.
	crewDeliveries := s.resolveDeliverableCrewMessages(ctx, runID, stageID, run.StageTypeReview)
	trig.CrewMessages = crewDeliveries.Messages

	// Idempotency guard (#797): the outer raw-variant gate (#793) already
	// dedups the raw+redacted pair of one pack, but a retried raw upload (a
	// transient 5xx after the review already dispatched → runner re-POSTs
	// raw) would otherwise dispatch a SECOND review with divergent verdicts
	// and #777 hint over-fire. Skip dispatch when an implement_review_started
	// entry already exists for this stage with the SAME head_sha. Keying on
	// (stage_id, head_sha) preserves the legitimate FixupStage re-review
	// (same stage_id, NEW head_sha). Fails open: implementReviewAlreadyStarted
	// returns false for an empty headSHA (the no-verify / head_sha-less path),
	// and a read error WARN-logs and falls through to dispatch — an absent or
	// unreadable key never suppresses a review.
	//
	// The check and the emit below are held together under reviewDispatchMu so
	// the two concurrent dispatchers for this (stage, head) — the trace-time
	// hook (#793) and the fix-up re-review backstop (#1932) — cannot both
	// observe the started entry absent and double-dispatch. See reviewDispatchMu.
	// Unlocked on every exit from the section (early-return AND after the emit),
	// never held across the reviewer dispatch below.
	//
	// The guard runs BEFORE the declared-document resolution and the prompt
	// build (#2797): a duplicate dispatch is a silent no-op — no forge read, no
	// document_injected append, no crew-delivery record and no new failure path
	// for an already-reviewed stage.
	//
	// A boot re-dispatch of a restart-orphaned round (#4077) BYPASSES the guard:
	// it deliberately reviews the orphaned round's SAME head, which the guard
	// would otherwise find and suppress. Only the server-internal re-dispatch
	// marker bypasses it (review_round_context.go) — no request path can carry
	// that marker, so a retried upload of the same head still dedups.
	//
	// An operator re-run (#4219) is a SECOND, distinct same-head path: its
	// marker (reviewRerun) bypasses the guard only when rerunBypassApplies
	// re-verifies it HERE, inside reviewDispatchMu — the dispatch's (stage,
	// head) equal the marker's and the run's newest implement_review_started is
	// exactly the round being re-run. The first dispatch carrying a marker
	// emits a newer round before it unlocks, so a second dispatch carrying the
	// same marker fails the re-verification and dedups like any other.
	first, _ := ctx.Value(firstFanInRoundKey{}).(*firstFanInRound)
	reviewDispatchMu.Lock()
	// Only a trace whose first read failed needs a second classification.
	// Use the run read for this dispatch. Only proven ordinary runs may
	// start a round on the bundle diff.
	if unclassified, _ := ctx.Value(unclassifiedTraceKey{}).(bool); unclassified {
		target, err := s.firstFanInRoundFor(ctx, runRow, stageID)
		if target != nil || err != nil {
			reviewDispatchMu.Unlock()
			treeCleanup()
			s.cfg.Logger.WarnContext(ctx, "trace upload: deferring bundle review until first repair is resolved", "run_id", runID, "error", err)
			return reviewDispatchOutcome{}
		}
	}
	if first != nil {
		// The other producer can win for any head while we build the
		// prompt. Even a failed reopen supersedes the prior comparison.
		current, err := s.cfg.RunRepo.GetRun(ctx, runID)
		var fresh *firstFanInRound
		if err == nil {
			fresh, err = s.firstFanInRoundFor(ctx, current, stageID)
		}
		if err != nil || fresh == nil || fresh.acceptance != first.acceptance || fresh.pushed != first.pushed || fresh.trigger != first.trigger {
			reviewDispatchMu.Unlock()
			treeCleanup()
			return reviewDispatchOutcome{}
		}
		first = fresh
	} else if headSHA != "" && s.cfg.AuditRepo != nil && !redispatch && !s.rerunBypassApplies(ctx, runID, stageID, headSHA) {
		started, lerr := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, "implement_review_started")
		if lerr != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "implement review: list implement_review_started failed — proceeding with dispatch",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
				slog.String("error", lerr.Error()),
			)
		} else if implementReviewAlreadyStarted(started, stageID, headSHA) {
			reviewDispatchMu.Unlock()
			// A duplicate dispatch: remove the export we just created (#2486) —
			// no reviewer will run against it on this path.
			treeCleanup()
			// A started row at this head is not a settled round (ADR-140 (#5047)
			// D8): a retried upload must not read a lost gating round as no
			// rejection. Read after the unlock and the cleanup, as it touches the
			// audit store and decides no new dispatch.
			if s.sameHeadGatingRoundLost(ctx, runID, stageID, headSHA) {
				return reviewDispatchOutcome{interrupted: true}
			}
			return reviewDispatchOutcome{}
		}
	}

	// Repository documents declared for the IMPLEMENT stage under review
	// (#2797): resolved, attributed and rendered through the same seam the
	// /prompt endpoint uses. This one site covers the trace-time review, the
	// fix-up re-review backstop and the decomposed parent's consolidated
	// review. FAILS CLOSED — when the declared set cannot be resolved or
	// attributed no reviewer runs on a document-less prompt and no
	// implement_review_started is emitted: implement_review_failed (reason
	// document_injection_failed: …) records the cause, and under gating
	// authority this returns true so the caller fails the stage category-B
	// through its existing reject branch (its failure_reason then reads
	// implement_review_rejected although no reviewer ran — the audit entry is
	// the discriminator, backend/internal/server/README.md).
	//
	// Review conventions (E55.3 / #2244) resolve through the SAME call: the
	// workflow's selection for the implement stage is matched against the run's
	// admission change plus implementReviewPaths(diff) — every changed path and
	// every rename/copy OldPath of the FULL diff, not the #1725 fix-up delta,
	// because the conventions govern the change the PR carries — and resolved at
	// the run's admission commit. A missing REQUIRED convention fails closed
	// exactly like an unresolvable document (review_convention_missing). Still
	// AFTER the #797 guard, so a duplicate dispatch selects, fetches and
	// attributes nothing; the resolve phase is bounded by
	// reviewDocumentResolveTimeout (see reviewDispatchMu).
	reviewDocs, err := s.resolveReviewDocuments(ctx, runRow, stageID, spec.StageTypeImplement, implementReviewPaths(diff))
	if err != nil {
		reviewDispatchMu.Unlock()
		treeCleanup()
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "implement review: document injection failed — no reviewer dispatched",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()),
		)
		s.emitPreRoundReviewFailed(ctx, runID, stageID, "implement_review_failed", authority, "", reviewDocumentInjectionFailedReason(err), false)
		if authority == planreview.AuthorityGating {
			return reviewDispatchOutcome{blockReason: implementReviewGatingRejectReason}
		}
		return reviewDispatchOutcome{}
	}
	injected := reviewDocs.Injected
	trig.InjectedDocuments = injected
	// The resolved conventions render as the subordinate supplemental section
	// inside the cache-stable prefix; the declared conventions files this diff
	// modifies render as the per-round notice after ImplementReviewSplitMarker.
	// Both are nil when nothing is selected / modified, keeping the prompt
	// byte-identical.
	trig.ReviewConventions = reviewDocs.Conventions
	trig.ModifiedConventionFiles = reviewDocs.Round.ModifiedFiles
	conventionRound := reviewDocs.Round

	// Prompt redaction (E80.3 / #3760): the diff the reviewer reads passes
	// through redaction.RedactDefault, AFTER the #1725 delta substitution, so
	// the full-diff round, the delta re-review and every persona prompt built
	// from a copy of trig below never carry a credential-shaped string
	// verbatim. A diff with no such string stays byte-identical.
	trig.DiffPatch = s.redactReviewPatch(ctx, runID, stageID, trig.DiffPatch)
	promptText, err := buildImplementReviewPrompt("implement_review", trig)
	if err != nil {
		reviewDispatchMu.Unlock()
		treeCleanup()
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "implement review: build prompt failed",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()),
		)
		return reviewDispatchOutcome{}
	}
	s.recordCrewMessagesDelivered(ctx, runID, stageID, run.StageTypeReview, "implement_review", crewDeliveries.Sequences)

	// Reviewer personas (ADR-084 / E55.8 / #3753), mirroring runPlanReviews:
	// the personas the reviewed implement stage attaches run as EXTRA
	// invocations, each on its OWN prompt built from a value copy of trig with
	// its remit appended to a cloned document slice — AFTER the standard prompt
	// above, which stays byte-identical. Resolved INSIDE the reviewDispatchMu
	// section, after the duplicate-dispatch guard (so a duplicate dispatch
	// never reads the forge or writes an attribution for a persona) and BEFORE
	// implement_review_started (which must count them). A persona whose remit
	// cannot be resolved or attributed is marked degraded and records
	// persona_remit_unavailable in the loop instead of running.
	//
	// Escalation-attached personas (E55.9 / #3754) join the reviewed stage's
	// static set, matched against the APPROVED plan's scope union UNION every
	// path the change touched: the pass, delivery and supplemental reviewer
	// paths, including rename/copy sources. The diff half is what attaches
	// the persona when the implementation drifted into a sensitive path the
	// plan never named.
	personaInvs := s.resolveReviewPersonaInvocations(ctx, runRow, stageID, "implement_review", reviewPaths{
		plan:         planGateScopePaths(approvedPlan),
		diff:         diffReviewPaths(diff, evalDiff),
		supplemental: eval.ReviewerPaths,
		source:       escalationPathSourceApprovedAndDiff,
		headSHA:      headSHA,
	})
	s.buildPersonaPrompts(ctx, runRow, stageID, "implement_review", trig, injected, treeDir, personaInvs)
	invocations = append(invocations, personaInvs...)

	// Pending-signal (#600): emit an implement_review_started audit entry
	// now that a reviewer will actually run. Emitted synchronously before
	// the dispatch loop so started precedes every implement_reviewed entry
	// under both authorities — the MCP review_status proxy reads it to tell
	// 'configured + running' (pending) from 'none configured'. Mirrors the
	// plan path (runPlanReviews). Best-effort: never blocks dispatch.
	//
	// Capture the started row's sequence (#3593): it is the RECORDED round
	// identity threaded into runImplementReviewInvocations as roundSeq and
	// stamped on every implement_reviewed payload's ReviewRoundSequence, so a
	// later stage retry supersedes exactly the verdicts of the round it
	// discarded. roundSeq is 0 when the emit failed (ok=false); the loop then
	// records no round key and marks nothing, and the relay falls back to its
	// legacy below-the-verdict derivation for those rows.
	//
	// configured_agents counts every persona invocation too (#3753): each one
	// produces exactly one terminal entry, so the round settles at this count.
	roundSeq, recorded := s.emitReviewStarted(ctx, runID, stageID, "implement_review_started", authority, reviewersCfg.AgentCount()+len(personaInvs), personaNames(personaInvs), headSHA, treeSHA, changeID, reviewedHead)
	reviewDispatchMu.Unlock()
	// The stage was reopened: a review of the earlier attempt's change is one
	// nobody decides on (see runPlanReviews).
	if planUploadOvertaken(ctx, stageID) {
		treeCleanup()
		return reviewDispatchOutcome{}
	}
	if recorded && roundSeq > 0 && first != nil && first.wake {
		s.wakeFirstFanInAcceptance(context.WithoutCancel(ctx), runID, first.acceptance)
	}

	// invocations were resolved above (before the prompt build) so the grounding
	// decision could key on the loop's capability set.

	// Detach the reviewer context from the request lifecycle (#584); see
	// runPlanReviews for the rationale. The goroutine / loop closes over
	// only already-resolved values (built prompt, IDs, authority, author
	// model) — never r, the bundle, or request-scoped state.
	authorModel := approvedPlan.GeneratedBy.Model
	reviewCtx := context.WithoutCancel(ctx)

	// Per-stage review-budget floor (#1494): the implement stage's
	// reviewers.review_timeout OVERRIDES the FISHHAWKD_PLAN_REVIEW_TIMEOUT
	// deployment default (s.cfg.ReviewBudget.Floor). Only the Floor rung is
	// overridden; PerKB and Cap stay deployment-level.
	stageBudget := s.cfg.ReviewBudget
	stageBudget.Floor = spec.ResolveReviewTimeout(reviewersCfg, s.cfg.ReviewBudget.Floor)

	// Advisory: dispatch detached so the terminal transition can proceed
	// without waiting on the reviewer.
	//
	// Cleanup ownership (#2486, C6): the DETACHED goroutine owns treeCleanup —
	// deferred INSIDE the goroutine, not in this dispatch scope. A defer here
	// would remove the export as soon as runImplementReviews returns (immediately,
	// on the advisory path) while the detached reviewers still hold it as their
	// working directory. Deferring in the goroutine keeps the export alive for the
	// whole detached review and removes it exactly when the loop returns.
	if authority != planreview.AuthorityGating {
		s.bgReviews.Add(1)
		go func() {
			defer s.bgReviews.Done()
			defer treeCleanup()
			// Advisory: nothing reads this outcome. An interrupted round is the boot sweep's.
			// Verdicts and costs stay recordable after the stage is reopened.
			_ = s.runImplementReviewLoopOutcome(stagepin.Without(reviewCtx), runID, stageID, invocations, authority, promptText, authorModel, "", "", "", stageBudget, treeDir, roundSeq, conventionRound)
		}()
		return reviewDispatchOutcome{}
	}

	// Gating: run synchronously so the caller can fail the stage as
	// category-B before the terminal transition. Cleanup is owned by THIS scope
	// because the loop runs to completion before runImplementReviews returns.
	defer treeCleanup()
	gatingLoop := s.runImplementReviewLoopOutcome(reviewCtx, runID, stageID, invocations, authority, promptText, authorModel, "", "", "", stageBudget, treeDir, roundSeq, conventionRound)
	// A round shutdown stopped decides nothing, whatever a landed verdict said
	// and whatever persona could not run.
	if gatingLoop.interrupted {
		return reviewDispatchOutcome{interrupted: true}
	}
	// An escalation-attached persona that could not run blocks the gating
	// round (#3913), decided HERE so the loop's verdict accumulator is
	// unchanged.
	return reviewDispatchOutcome{blockReason: implementReviewGatingFailureReason(gatingLoop.rejected, escalationPersonaGateBlock(personaInvs))}
}

// amendedScopeFilesForReview computes the approval-time scope folds that the
// implement-review prompt must treat as in-scope rather than as scope drift
// (#829). Despite the name it now also feeds the implement-STAGE prompt: both
// handleGetStagePrompt and handleGetStagePromptRender call it to populate
// Trigger.AmendedScopeFiles so the implement agent SEES the operator-added paths
// as in-scope and does not file a redundant mid-stage amendment for paths
// already folded into the enforced scope (#1406). It reuses the SAME single fold
// source handleGetStagePrompt applies to the implement-stage prompt —
// resolveApprovalAddScopeFiles (#824 structured add_scope_files) — so the
// review-side, stage-side, and enforced-scope folds all stay in lockstep (single
// source of truth). The name is retained to avoid churn (the #1225 regression
// test pins it). It is NOT the only amendment channel the review prompt now
// carries: approved MID-STAGE amendments reach the reviewer through the separate
// stageApprovedAmendmentScopePaths resolver (#2874), threaded onto
// Trigger.MidStageAmendedScopeFiles and rendered as its own section — this
// helper deliberately still folds only the approval-time paths. The #730 approve-reason prose fold
// (extractScopePathsFromConditions over resolveApprovalConditions) was removed
// from BOTH sides in #1225: a repo-relative token scraped out of the operator's
// free-text reason no longer mutates scope, so the review side must no longer
// surface one either, or it would flag a prose-named committed path as scope
// drift while the stage no longer scopes it. It returns the structured fold
// paths, deduped and EXCLUDING any path already present in the raw plan
// scope.files (those are already rendered by writePlanForReview, so naming them
// again would only restate the existing scope).
//
// It mirrors the merge helpers' empty-scope philosophy: when the plan declares
// no scope.files the reviewer has no baseline to drift against, so there is
// nothing to amend and it returns nil. Returns nil (not an empty slice) when
// there is no amendment, keeping the review prompt byte-identical to today.
//
// It stays the APPROVAL-ONLY list (it also feeds the #1407
// operator-scope-undelivered union). A decomposed parent's fan-out union
// (parentFanOutScopeForReview, #4425) is appended to Trigger.AmendedScopeFiles
// at the runImplementReviewsForTree call site, never here.
func (s *Server) amendedScopeFilesForReview(ctx context.Context, runRow *run.Run, approvedPlan *plan.Plan) []string {
	if approvedPlan == nil || len(approvedPlan.Scope.Files) == 0 {
		return nil
	}
	inRawScope := make(map[string]struct{}, len(approvedPlan.Scope.Files))
	for _, f := range approvedPlan.Scope.Files {
		inRawScope[f.Path] = struct{}{}
	}

	var amended []string
	seen := make(map[string]struct{})
	add := func(paths []string) {
		for _, p := range paths {
			if _, ok := inRawScope[p]; ok {
				continue
			}
			if _, ok := seen[p]; ok {
				continue
			}
			seen[p] = struct{}{}
			amended = append(amended, p)
		}
	}

	add(s.resolveApprovalAddScopeFiles(ctx, runRow))
	return amended
}

// shownScopeFilesForPrompt returns the paths surfaced in the AGENT-facing
// implement prompt's "Operator-added scope files" section (#2095 gap #2): the
// union of the run-scoped approval-time add_scope_files
// (resolveApprovalAddScopeFiles — exactly the set amendedScopeFilesForReview
// folds) AND the CURRENT stage's APPROVED mid-stage scope amendment paths
// (resolveApprovedScopeAmendments, the SAME stage filter — a.StageID == stageID
// — the ENFORCED fold mergeApprovedScopeAmendments applies).
//
// It is DELIBERATELY separate from amendedScopeFilesForReview: that helper folds
// ONLY resolveApprovalAddScopeFiles, so the agent PROMPT gains the mid-stage
// amendment paths here and a retried/dispatched implement stage does not
// defensively re-file an identical request (which would burn its last amendment
// slot — the #2095 retry_stage incident).
//
// #2874 REVERSED the original rationale for that separation. This comment used
// to record that the review surface must NEVER see approved mid-stage
// amendments because "widening the reviewer's drift baseline would be wrong".
// Field evidence overturned it: on run bff9a242 both implement reviewers flagged
// an operator-approved amended path as scope drift, costing two waivers and a
// spurious medium. The review surface now DOES carry them — through the separate
// stageApprovedAmendmentScopePaths resolver (stage_scope_amendment.go), which
// applies this same stage filter and renders a distinct "Scope amended
// mid-stage" section with the operator's decision reason. The two helpers stay
// separate because they feed different Trigger fields and different sections,
// not because the review side is forbidden the paths.
//
// The shown set is STAGE-SCOPED by construction — it is a SUBSET of what the
// enforced fold permits for THIS stage, never a superset — so it can never
// display a path the runner-side scope gate would reject (category-B). A
// mid-stage amendment approved on a DIFFERENT stage is NOT folded here.
//
// Mirrors amendedScopeFilesForReview's empty-scope philosophy: a nil approvedPlan
// or empty scope.files → nil; paths already in raw scope.files are excluded
// (writeApprovedPlan already renders them); returns nil (not an empty slice)
// when there is nothing to add, keeping the prompt byte-identical when there is
// no operator addition (audit prompt-hash replay stability).
func (s *Server) shownScopeFilesForPrompt(ctx context.Context, runRow *run.Run, approvedPlan *plan.Plan, stageID uuid.UUID) []string {
	if approvedPlan == nil || len(approvedPlan.Scope.Files) == 0 {
		return nil
	}
	inRawScope := make(map[string]struct{}, len(approvedPlan.Scope.Files))
	for _, f := range approvedPlan.Scope.Files {
		inRawScope[f.Path] = struct{}{}
	}

	var shown []string
	seen := make(map[string]struct{})
	add := func(paths []string) {
		for _, p := range paths {
			if _, ok := inRawScope[p]; ok {
				continue
			}
			if _, ok := seen[p]; ok {
				continue
			}
			seen[p] = struct{}{}
			shown = append(shown, p)
		}
	}

	// The same run-scoped add_scope_files fold amendedScopeFilesForReview uses,
	// so the review-facing and agent-facing surfaces agree on this channel.
	add(s.resolveApprovalAddScopeFiles(ctx, runRow))
	// PLUS the current stage's approved mid-stage amendments — the channel the
	// review-facing helper deliberately omits. Stage-scoped via the SAME filter
	// the enforced fold uses (resolveApprovedScopeAmendments, a.StageID ==
	// stageID), so the shown set is a subset of the enforced permission.
	add(s.resolveApprovedScopeAmendments(ctx, runRow.ID, stageID))
	return shown
}

// approvedAmendmentScopePaths returns the paths of every APPROVED mid-stage
// scope amendment on the run (#1407). It is the SECOND operator-add provenance
// channel the operator_scope_path_undelivered signal must union with the
// approval-time add_scope_files folds — amendedScopeFilesForReview folds ONLY
// resolveApprovalAddScopeFiles, never approved mid-stage amendments, so relying
// on it alone would miss the amendment channel that recurred in E23.9/E23.10.
// Best-effort and fail-closed: a nil ScopeAmendmentRepo or a ListByRun error
// WARN-logs and contributes nothing, never blocking the review. Filters to
// StatusApproved (pending/denied confer nothing). Returns order-preserving paths
// (de-dup is performed by the downstream operatorScopeUndelivered set walk).
func (s *Server) approvedAmendmentScopePaths(ctx context.Context, runID uuid.UUID) []string {
	if s.cfg.ScopeAmendmentRepo == nil {
		return nil
	}
	items, err := s.cfg.ScopeAmendmentRepo.ListByRun(ctx, runID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"implement review: list scope amendments failed — operator-scope-undelivered signal contributes nothing for this run",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()),
		)
		return nil
	}
	var out []string
	for _, a := range items {
		if a.Status != scopeamendment.StatusApproved {
			continue
		}
		for _, p := range a.Paths {
			out = append(out, p.Path)
		}
	}
	return out
}

// scopeProvenanceForReview reconstructs the implement stage's effective
// scope.files and decomposes the declared-vs-staged count into its provenance
// (#1914), so the implement reviewer can machine-classify a fold-only count
// divergence as NON-drift instead of waiving it as a false positive (the class
// of six near-identical waivers across the 2026-07-12/13 drives). It runs
// adjacent to the #1407 operator-scope-undelivered block, reusing the same
// resolvers the prompt-serve folds use — so the partition matches the runner's
// served DeclaredFiles by construction, and any residual disagreement surfaces
// honestly as UnexplainedCount rather than being hidden.
//
// The effective set is rebuilt in the SAME fold order handleGetStagePrompt
// applies (server/prompt.go): plan scope.files, then the flat approval
// add_scope_files (approval-add-scope-files: trig.AmendedScopeFiles minus the
// fan-out paths appended to it), approvedAmendmentScopePaths
// (scope-amendment), then a decomposed parent's fan-out union (#4425, fanOut
// from parentFanOutScopeForReview: parent-sub-plan-scope and
// parent-slice-add-scope-files, each with a per-path Detail and its DECLARED
// operation), the decomposed parent's children's approved amendments
// (child-scope-amendment, #2820 — carrying a per-path Detail naming the
// authorizing amendment), and — on a fix-up pass only —
// resolveFixupAllowCreate (fixup-allow-create) and the coupled *_test.go stem
// siblings over the accumulated set (fixup-coupled-test-sibling), deduped by
// path with first-source-wins (plan wins over any fold), matching
// foldScopePaths semantics. The fan-out folds after the flat approval adds,
// exactly as decomposedParentFixupScope runs after the serve's add_scope_files
// fold, so a path in both keeps the flat channel's label and modify operation
// and the coupled-test fold over accum reproduces the served set (a sub_plan
// delete yields no sibling only when nothing earlier declared the path). The
// reconstruction is a set and UnexplainedCount compares sizes, so the fold
// order decides only the label of a path present in two channels — and, through
// the operation it records, its coupled sibling.
//
// Each plan/fold path is marked touched by membership in the committed diff
// using the same set walk + trailing-slash / non-repo-relative skips as
// operatorScopeUndelivered (a directory or absolute/traversal token can never
// name a committed path, so it is treated as touched rather than a false
// untouched-permission signal). UnexplainedCount = max(0, DeclaredFiles - the
// reconstructed size) when ScopeFacts is present (nil ScopeFacts → 0).
//
// Best-effort throughout: any channel lookup WARN-logs inside its resolver and
// contributes nothing; the construction never blocks review dispatch. Returns
// nil for an ordinary all-match with no other evidence to report. Parent
// scope keeps the history label even if all declared paths match.
func (s *Server) scopeProvenanceForReview(ctx context.Context, runID, stageID uuid.UUID, approvedPlan *plan.Plan, trig prompt.Trigger, fanOut []parentFanOutScopePath, diff policy.Diff, ev *prompt.GateEvidence) *prompt.GateScopeProvenance {
	if approvedPlan == nil || len(approvedPlan.Scope.Files) == 0 {
		return nil
	}

	// committedPathSet folds rename SOURCES into the touched set so a
	// declared-deleted path realized as the source side of an R row reads as
	// TOUCHED, not a false untouched signal (#2398). renames carries the
	// (old,new) pairs; renameIndeterminate flags a diff whose R rows lack a
	// source path (legacy/consolidated), making untouched labels non-determinable.
	committed, renames, renameIndeterminate := committedPathSet(diff)
	// touched mirrors operatorScopeUndelivered's skips: a trailing-slash
	// directory prefix or a non-repo-relative token can never match a committed
	// diff path, so it is treated as touched (not a false untouched signal).
	touched := func(p string) bool {
		if strings.HasSuffix(p, "/") || !isRepoRelativePath(p) {
			return true
		}
		_, ok := committed[p]
		return ok
	}

	inScope := make(map[string]struct{}, len(approvedPlan.Scope.Files))
	accum := make([]scopeFile, 0, len(approvedPlan.Scope.Files))
	var planPaths []string
	for _, f := range approvedPlan.Scope.Files {
		if _, ok := inScope[f.Path]; ok {
			continue
		}
		inScope[f.Path] = struct{}{}
		planPaths = append(planPaths, f.Path)
		accum = append(accum, scopeFile{Path: f.Path, Operation: string(f.Operation)})
	}

	var folds []prompt.GateScopeFold
	// foldSource records each folded path's provenance channel so a rename whose
	// SOURCE is a folded (operator-added) path is rendered with its ACTUAL
	// provenance instead of being mislabeled "plan scope" (#2398 fixup). A path
	// absent from this map is a plan-scope entry (inScope is plan ∪ folds).
	foldSource := make(map[string]string)
	addFold := func(paths []string, source string) {
		for _, p := range paths {
			// first-source-wins dedup (plan wins over folds; earlier fold wins
			// over later), matching foldScopePaths' compare-by-Path semantics.
			if _, ok := inScope[p]; ok {
				continue
			}
			inScope[p] = struct{}{}
			foldSource[p] = source
			accum = append(accum, scopeFile{Path: p, Operation: "modify"})
			folds = append(folds, prompt.GateScopeFold{Path: p, Source: source, Touched: touched(p)})
		}
	}
	// addFoldDetailed is addFold's sibling for a fold channel that carries a
	// per-path provenance Detail (#2820). It shares addFold's first-source-wins
	// dedup (a path already in plan scope or an earlier channel is skipped) and
	// touched marking; only the extra Detail suffix differs, so the existing
	// addFold signature and call sites are untouched.
	addFoldDetailed := func(paths []prompt.ChildAmendedScopePath, source string) {
		for _, cp := range paths {
			if _, ok := inScope[cp.Path]; ok {
				continue
			}
			inScope[cp.Path] = struct{}{}
			foldSource[cp.Path] = source
			accum = append(accum, scopeFile{Path: cp.Path, Operation: "modify"})
			detail := "authorized by approved amendment " + cp.AmendmentID
			if cp.SliceIndex != nil {
				detail += fmt.Sprintf(" on child slice %d", *cp.SliceIndex)
			}
			detail += ", child run " + cp.ChildRunID
			folds = append(folds, prompt.GateScopeFold{
				Path: cp.Path, Source: source, Touched: touched(cp.Path), Detail: detail,
			})
		}
	}
	// trig.AmendedScopeFiles also carries the #4425 fan-out paths (appended at
	// the call site), and parentFanOutScopeForReview excludes every flat
	// approval add, so the flat channel is exactly the entries that are not
	// fan-out paths. The fan-out paths fold below under their own labels.
	fanOutPaths := make(map[string]struct{}, len(fanOut))
	for _, entry := range fanOut {
		fanOutPaths[entry.Path] = struct{}{}
	}
	var approvalAdds []string
	for _, p := range trig.AmendedScopeFiles {
		if _, ok := fanOutPaths[p]; !ok {
			approvalAdds = append(approvalAdds, p)
		}
	}
	addFold(approvalAdds, "approval-add-scope-files")
	addFold(s.approvedAmendmentScopePaths(ctx, runID), "scope-amendment")
	// Decomposed-parent fan-out union (#4425): every sub_plan-only path and
	// every slice's add_scope_files_to_slice grant, so an edit to one on the
	// consolidated branch does not read as an unexplained residual. Same
	// first-source-wins dedup and touched marking as addFold; the DECLARED
	// operation rides into accum so the fix-up coupled-test fold reproduces the
	// served set. Nil for every run that is not a decomposed parent.
	for _, fp := range fanOut {
		if _, ok := inScope[fp.Path]; ok {
			continue
		}
		inScope[fp.Path] = struct{}{}
		foldSource[fp.Path] = fp.Source
		op := fp.Operation
		if op == "" {
			op = "modify"
		}
		accum = append(accum, scopeFile{Path: fp.Path, Operation: op})
		folds = append(folds, prompt.GateScopeFold{
			Path: fp.Path, Source: fp.Source, Touched: touched(fp.Path), Detail: fp.Detail,
		})
	}
	// Decomposed-parent children's approved amendments (#2820): a slice's
	// operator-approved amendment path folds in as in-scope so it does not read as
	// an unexplained residual on the parent. Resolved once in runImplementReviews
	// and threaded via trig; nil for every non-decomposed run.
	addFoldDetailed(trig.ChildAmendedScopeFiles, "child-scope-amendment")
	fixupPass := hasFixupRoutedConcern(trig.PriorConcerns)
	if fixupPass {
		addFold(s.resolveFixupAllowCreate(ctx, runID, stageID), "fixup-allow-create")
		// Coupled stem-sibling tests fold over the accumulated set (plan + prior
		// folds), mirroring effectiveFixupScope's final fold so the reconstruction
		// reproduces the served scope.
		addFold(coupledTestSiblings(accum), "fixup-coupled-test-sibling")
	}

	var planUntouched []string
	for _, p := range planPaths {
		if !touched(p) {
			planUntouched = append(planUntouched, p)
		}
	}

	// scopeRenames are the (old,new) pairs whose OLD side is a declared
	// plan/fold path — bounded to the paths the reviewer is reconciling, not
	// every rename in the diff. Each names a declared path that is TOUCHED as a
	// rename source (so it never appears in planUntouched), which the prompt
	// renders as a positive line so the evidence is self-explanatory (#2398).
	// Provenance carries the old path's ACTUAL source (plan scope or the fold
	// channel) so a folded/operator-added rename source is not misrendered as a
	// plan-scope entry (#2398 fixup).
	var scopeRenames []prompt.GateScopeRename
	renameSources := make(map[string]struct{})
	for _, rp := range renames {
		if _, ok := inScope[rp.OldPath]; !ok {
			continue
		}
		provenance := "plan scope"
		if src, ok := foldSource[rp.OldPath]; ok {
			provenance = "folded: " + src
		}
		scopeRenames = append(scopeRenames, prompt.GateScopeRename{
			OldPath: rp.OldPath, NewPath: rp.NewPath, Provenance: provenance,
		})
		renameSources[rp.OldPath] = struct{}{}
	}
	// A rename source already rendered as its own positive rename line must NOT
	// also appear in the folds list, or the reviewer sees the same path twice
	// (#2398 fixup). Drop it from folds; its touch state (TOUCHED as a rename
	// source) is fully conveyed by the rename line.
	if len(renameSources) > 0 {
		kept := folds[:0]
		for _, f := range folds {
			if _, ok := renameSources[f.Path]; ok {
				continue
			}
			kept = append(kept, f)
		}
		folds = kept
	}

	unexplained := 0
	if ev != nil && ev.ScopeFacts != nil {
		if d := ev.ScopeFacts.DeclaredFiles - len(inScope); d > 0 {
			unexplained = d
		}
	}

	// Nothing to report → nil keeps the prompt byte-identical for the common
	// plain-plan-scope case (no folds, every plan file touched, no residual, no
	// declared-path rename, and a determinable diff mode).
	if len(folds) == 0 && len(planUntouched) == 0 && unexplained == 0 && !fixupPass &&
		len(scopeRenames) == 0 && !renameIndeterminate && (ev == nil || !ev.ParentScope) {
		return nil
	}

	return &prompt.GateScopeProvenance{
		PlanFiles:                     len(planPaths),
		PlanUntouched:                 planUntouched,
		Folds:                         folds,
		FixupPass:                     fixupPass,
		UnexplainedCount:              unexplained,
		Renames:                       scopeRenames,
		RenameProvenanceIndeterminate: renameIndeterminate,
	}
}

// runImplementReviewInvocations runs the per-reviewer implement-review loop
// shared by the synchronous (gating) and detached (advisory) dispatch
// paths. For each resolved invocation it calls its reviewer's Review, logs
// WARN on self-review (reviewer model == authorModel), and appends one
// implement_reviewed audit entry. Returns true when at least one verdict
// is reject. It performs no stage transition — the gating caller owns the
// failed-B transition so the advance-blocking edge stays on the
// synchronous path only.
//
// origin and headSHA stamp the verdict's provenance (#1250): the first-review
// and parent-decomposition callers pass "" for both, keeping their
// implement_reviewed payloads byte-identical; the base-rebase re-invoke
// supplemental caller passes Origin="base_rebase_reinvoke" + the re-landed
// head SHA so the additive verdict is labelable and the dispatch idempotent
// on (stage_id, Origin, HeadSHA).
//
// roundSeq is the RECORDED review-round identity (#3593): the audit Sequence of
// the implement_review_started row that opened this round, captured by the
// caller from emitReviewStarted. It is stamped verbatim onto every
// implement_reviewed payload's ReviewRoundSequence and anchors the retry
// supersession predicate below. 0 means the caller emitted no started row (the
// supplemental re-invoke pass) or the emit failed — the loop then records no
// round key and supersedes nothing, and the PR relay uses its legacy
// below-the-verdict derivation for those rows.
func (s *Server) runImplementReviewInvocations(ctx context.Context, runID, stageID uuid.UUID, invocations []reviewerInvocation, authority planreview.AuthorityMode, promptText, authorModel, origin, headSHA string, reviewBudget planreview.ReviewBudget, treeDir string, roundSeq int64) bool {
	return s.runImplementReviewLoopOutcome(ctx, runID, stageID, invocations, authority, promptText, authorModel, origin, headSHA, "", reviewBudget, treeDir, roundSeq, reviewConventionRound{}).rejected
}

// runImplementReviewInvocationsWithConventions is runImplementReviewInvocations
// plus the round's review-convention state (E55.3 / #2244). The zero
// reviewConventionRound — what runImplementReviewInvocations passes, and what
// every round whose workflow selects and modifies no convention carries — is
// today's loop: ingest streams per invocation, in invocation order, with the
// same audit rows in the same order.
//
// Each invocation is split into an INVOKE half (provenance, the reviewer call,
// the timeout discriminator — no audit write) and an INGEST half (the failure
// or skip emit, the self-review warn, the retry-supersession read, the
// implement_reviewed append, concern persistence, the round buffer and the
// cost record), so the two can be separated in time without reordering a
// single audit row.
//
// CLAMP AT INGEST. Every successful verdict passes
// ClampConventionSeveritiesForRound against conv.Caps (and then the E55.10 /
// #3755 persona concern controls, applyPersonaConcernControls) BEFORE its
// payload is built, its gating contribution is read or its concerns are
// persisted: a repo_convention concern above its convention's severity_cap is
// lowered (severity_clamped_from), and with ZERO conventions rendered every
// repo_convention / conventions_override_attempt / conventions_file_modified
// concern a reviewer emits anyway is lowered to low (approval condition 2 of
// #2244) — except a conventions_file_modified concern on a round whose diff
// modifies a declared conventions file, which the server observed itself
// (E55.10 / #3755). A reject resting only on clamped highs
// becomes approve_with_concerns (verdict_clamped_from: reject) and does not
// gate. Each clamp is WARN-logged with the run id and category.
//
// ONCE-PER-ROUND SYNTHESIS. When conv.ModifiedFiles is non-empty — the
// reviewed diff modifies a declared conventions file — the round's ingests are
// HELD until every invocation has returned; synthesis is then decided ONCE:
// unless some verdict of the round already carries a conventions_file_modified
// concern, or the stage already holds one in an open, waived or deferred state
// from an earlier round (conventionsFileModifiedAlreadyRaised), the FIRST
// successful verdict gets the server-authored concern (a plain approve is
// raised to approve_with_concerns, verdict_raised_from: approve;
// conventions_file_modified_synthesized: true); then every held result is
// ingested in invocation order. Holding moves only WHEN the first verdict
// becomes visible, never the audit row order. A round in which every reviewer
// failed synthesizes nothing; the next round re-evaluates.
func (s *Server) runImplementReviewInvocationsWithConventions(ctx context.Context, runID, stageID uuid.UUID, invocations []reviewerInvocation, authority planreview.AuthorityMode, promptText, authorModel, origin, headSHA string, reviewBudget planreview.ReviewBudget, treeDir string, roundSeq int64, conv reviewConventionRound) bool {
	return s.runImplementReviewLoopOutcome(ctx, runID, stageID, invocations, authority, promptText, authorModel, origin, headSHA, "", reviewBudget, treeDir, roundSeq, conv).rejected
}

// runImplementReviewLoopOutcome is the loop's body, reporting interruption and a
// known evidence-write failure as well as the verdict-only rejected flag.
//
// A reviewer stopped by daemon shutdown writes no terminal row and ends the
// round before any later reviewer runs: both arms return before every post-loop
// pass, leaving the round to the next process's boot sweep (ADR-140 (#5047) D8).
//
// stageAttempt is the attempt the caller captured before invoking anyone, stamped
// on each verdict; only the gating supplemental pass passes one. Under the
// bounded-terminal-write mark a lost terminal lets the remaining reviewers run, so
// a later reject still records, then returns before every post-loop pass, as the
// round is incomplete. A marked pass never releases a deferred acceptance fix-up:
// that route's queue release carries no deadline, so the deferral waits for the
// next settled round or boot.
func (s *Server) runImplementReviewLoopOutcome(ctx context.Context, runID, stageID uuid.UUID, invocations []reviewerInvocation, authority planreview.AuthorityMode, promptText, authorModel, origin, headSHA, stageAttempt string, reviewBudget planreview.ReviewBudget, treeDir string, roundSeq int64, conv reviewConventionRound) reviewLoopOutcome {
	st := &implementReviewLoopState{
		runID: runID, stageID: stageID, authority: authority, authorModel: authorModel,
		origin: origin, headSHA: headSHA, stageAttempt: stageAttempt, roundSeq: roundSeq, invocations: len(invocations),
	}
	if len(conv.ModifiedFiles) == 0 {
		// Streaming: each invocation is ingested before the next is invoked,
		// exactly as before E55.3.
		for i, inv := range invocations {
			res := s.invokeImplementReviewer(ctx, i, inv, promptText, treeDir, reviewBudget)
			if res.interrupted() {
				s.logReviewerInterrupted(ctx, runID, stageID, i)
				return reviewLoopOutcome{rejected: st.hasRejection, interrupted: true}
			}
			s.clampImplementReviewVerdict(ctx, runID, stageID, &res, conv)
			s.ingestImplementReview(ctx, st, res)
		}
	} else {
		// Held: invoke every reviewer, clamp, decide synthesis once, then
		// ingest in invocation order.
		results := make([]implementReviewInvocationResult, len(invocations))
		for i, inv := range invocations {
			results[i] = s.invokeImplementReviewer(ctx, i, inv, promptText, treeDir, reviewBudget)
			if results[i].interrupted() {
				s.logReviewerInterrupted(ctx, runID, stageID, i)
				return reviewLoopOutcome{rejected: st.hasRejection, interrupted: true}
			}
		}
		for i := range results {
			s.clampImplementReviewVerdict(ctx, runID, stageID, &results[i], conv)
		}
		s.synthesizeConventionsFileModified(ctx, runID, stageID, results, conv.ModifiedFiles)
		for _, res := range results {
			s.ingestImplementReview(ctx, st, res)
		}
	}
	terminalWrites := reviewTerminalWritesBound(ctx)
	if terminalWrites != nil && terminalWrites.evidenceWriteFailed() {
		return reviewLoopOutcome{rejected: st.hasRejection, evidenceWriteFailed: true}
	}
	round := st.round
	hasRejection := st.hasRejection
	pagedRejectAppended := st.pagedRejectAppended

	// Apply the round's buffered delta-verification resolutions ONCE, through
	// the veto pass (E48.103 / #2551). Placed after the invocation loop and
	// BEFORE recomputeAndPublishAuditComplete so the republished check still
	// reflects post-resolution concern state, exactly as it did when the
	// resolutions were applied inline.
	s.applyRoundConcernResolutions(ctx, runID, stageID, round, headSHA)

	// Auto-close the routed concerns this round RE-JUDGED and said nothing
	// about (E45.84 / #3619). Placed immediately AFTER the explicit
	// resolutions — so a reviewer reopen/confirm has already written its state
	// and this pass reads the FINAL per-row state — and BEFORE
	// recomputeAndPublishAuditComplete, so the republished merge-gate check
	// reflects the post-close open count in this same pass.
	s.autoCloseUnjudgedRoutedConcerns(ctx, runID, stageID, round, len(invocations), headSHA)

	// Release a class-1 acceptance fix-up triage deferred for THIS round
	// (E72.58 / #4075): every invocation has written its terminal entry and
	// concern states are final, so the deferred pass now carries the round's
	// routable concerns too. Placed BEFORE recomputeAndPublishAuditComplete so
	// the republished check reflects the re-opened stages of a routed pass.
	// One audit list on a run with no deferral.
	if terminalWrites == nil {
		s.releaseDeferredAcceptanceFixup(ctx, runID)
	}

	// The implement review has now written its terminal entries
	// (implement_reviewed / implement_review_failed). Re-derive and
	// republish fishhawk_audit_complete so the #947 review-pending presence
	// gate flips green automatically once the advisory review lands — GitHub
	// re-evaluates branch protection on the Check Run conclusion update, so
	// the merge clears with no operator action. Best-effort: never affects
	// the review loop's return (a publish failure recomputes on the next SPA
	// visit or PR webhook).
	s.recomputeAndPublishAuditComplete(ctx, runID)

	// Fire the page-class ping immediately (#1786) so a reviewer reject pages
	// the operator within the review append flow rather than riding the next
	// transition (the operator's own fixup/approve) minutes later — but ONLY
	// when this loop actually appended a reject verdict (the page-class event).
	// An all-approve loop appends no page-class entry, so an unconditional call
	// would flush an OLDER unpinged page-class event at this unrelated moment.
	// Deduped on the source Sequence, so it never double-posts with
	// notifyStatusUpdate.
	if pagedRejectAppended {
		s.notifyPageClass(ctx, runID, "implement_review")
	}

	return reviewLoopOutcome{rejected: hasRejection}
}

// logReviewerInterrupted is the loop's one INFO line for a reviewer shutdown stopped.
func (s *Server) logReviewerInterrupted(ctx context.Context, runID, stageID uuid.UUID, reviewerIndex int) {
	s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo, "implement review: reviewer stopped for shutdown; the round is left to the next boot",
		slog.String("run_id", runID.String()),
		slog.String("stage_id", stageID.String()),
		slog.Int("reviewer_index", reviewerIndex),
	)
}

// implementReviewLoopState is the state one implement-review round's ingests
// share (runImplementReviewLoopOutcome): the round's fixed identity plus the
// accumulators the post-loop passes read.
type implementReviewLoopState struct {
	runID, stageID  uuid.UUID
	authority       planreview.AuthorityMode
	authorModel     string
	origin, headSHA string
	// stageAttempt is stamped on each verdict: the attempt the caller captured
	// before any reviewer ran. Empty on every path but the gating supplemental pass.
	stageAttempt string
	roundSeq     int64
	invocations  int
	// hasRejection is true when at least one ingested verdict (after the
	// ingest clamp) is reject.
	hasRejection bool
	// pagedRejectAppended tracks whether THIS loop appended a page-class audit
	// entry — an implement_reviewed reject verdict (#1786). Gating the
	// immediate hook on this (not on an unconditional call) keeps an
	// all-approve loop from calling NotifyPageClassForRun, which evaluates the
	// full audit history and would otherwise flush an OLDER unpinged
	// page-class event at this unrelated moment.
	pagedRejectAppended bool
	// conditionClaimsResolved tracks whether THIS loop has already fired the
	// condition-claim resolution hook (E48.9 / #1956): ONE confirming (non-reject)
	// implement review resolves the operator's claimed plan-stage concerns, so the
	// hook fires at most once per loop even with heterogeneous reviewers.
	conditionClaimsResolved bool
	// round buffers this loop's reviewer verdicts so the delta-verification
	// resolutions are applied ONCE after every reviewer has spoken (E48.103 /
	// #2551). Applying them inline gave each reviewer no knowledge of what its
	// peers said in the SAME round, so a diff-only peer's `confirmed` retired a
	// concern whose RAISING reviewer was still returning `reject`.
	round []roundReviewVerdict
}

// implementReviewInvocationResult is one reviewer invocation's INVOKE half,
// captured by invokeImplementReviewer and consumed by ingestImplementReview.
type implementReviewInvocationResult struct {
	index int
	inv   reviewerInvocation
	// ran is false when the invocation never reached a reviewer: an
	// unresolvable provider (#1495) or a persona whose remit is unavailable
	// (#3753). Ingest emits the matching terminal skip.
	ran                             bool
	budget                          time.Duration
	reviewerVersion, reviewerBinary string
	// verdict is the server's OWN copy of the reviewer's verdict (a shallow
	// copy, so the ingest clamp and the synthesis never write a value the
	// reviewer adapter still holds).
	verdict  *planreview.ReviewVerdict
	model    string
	err      error
	timedOut bool
	// verdictClampedFrom / verdictRaisedFrom / conventionsFileModifiedSynthesized
	// record the E55.3 ingest-time changes, stamped on the payload.
	verdictClampedFrom                 planreview.Verdict
	verdictRaisedFrom                  planreview.Verdict
	conventionsFileModifiedSynthesized bool
}

// succeeded reports whether the invocation produced a verdict to ingest.
func (r implementReviewInvocationResult) succeeded() bool {
	return r.ran && r.err == nil && r.verdict != nil
}

// interrupted reports whether daemon shutdown stopped this reviewer: its
// invocation has no terminal row of any kind.
func (r implementReviewInvocationResult) interrupted() bool {
	return errors.Is(r.err, errReviewerStoppedForShutdown)
}

// invokeImplementReviewer is the INVOKE half of one implement-review
// invocation: it resolves the reviewer's provenance and runs the reviewer
// under its size-aware budget. It writes NO audit entry.
func (s *Server) invokeImplementReviewer(ctx context.Context, i int, inv reviewerInvocation, promptText, treeDir string, reviewBudget planreview.ReviewBudget) implementReviewInvocationResult {
	res := implementReviewInvocationResult{index: i, inv: inv}
	if inv.cannotRun() {
		return res
	}
	res.ran = true
	// Per-invocation prompt, tree and size-aware budget (#3753): a persona
	// runs on its own prompt; a standard reviewer's values are the shared
	// ones, unchanged.
	invPrompt, invTree := inv.promptFor(promptText, treeDir)
	res.budget = reviewBudget.Budget(len(invPrompt))
	// Resolve the reviewer's CLI version + binary-path provenance once per
	// invocation (#1768) and stamp both onto the implement_reviewed payload
	// at ingest. The implement loop has no agent_version guard, so this is a
	// straight provenance add; empty for the non-codex adapters (omitempty).
	res.reviewerVersion, res.reviewerBinary = s.resolveReviewerProvenance(ctx, inv.reviewer)
	// Apply the size-aware per-invocation budget (#747) as a context
	// deadline. Implement-review inputs (the diff) are larger than plan
	// review, so the size-aware formula naturally grants a larger budget
	// here with no separate per-stage default. cancel() per turn so
	// deadlines don't accumulate across reviewers.
	invocationCtx, cancel := context.WithTimeout(ctx, res.budget)
	verdict, model, err := s.invokeReview(invocationCtx, inv, invPrompt, invTree)
	res.timedOut = errors.Is(invocationCtx.Err(), context.DeadlineExceeded)
	cancel()
	res.model, res.err = model, err
	if err == nil && verdict != nil {
		own := *verdict
		res.verdict = &own
	}
	return res
}

// clampImplementReviewVerdict applies the review-convention severity clamp to
// one successful verdict at ingest (E55.3 / #2244) and WARN-logs every clamp
// with the run id and the concern's category. conv.Caps nil means zero
// conventions were rendered: every convention-category concern is then lowered
// to low — EXCEPT a conventions_file_modified concern on a round whose diff
// modifies a declared conventions file (conv.ModifiedFiles non-empty), which
// keeps its weight because the server observed the modification itself
// (E55.10 / #3755, the #2244 seam).
//
// It then runs applyPersonaConcernControls (E55.10 / #3755): the marker scrub,
// a persona's quote verification and severity_cap clamp, and the reviewer_role
// stamp. The verdict_clamped_from recorded is the first non-empty of the two.
func (s *Server) clampImplementReviewVerdict(ctx context.Context, runID, stageID uuid.UUID, res *implementReviewInvocationResult, conv reviewConventionRound) {
	if !res.succeeded() {
		return
	}
	cr := planreview.ClampConventionSeveritiesForRound(res.verdict, conv.Caps, len(conv.ModifiedFiles) > 0)
	res.verdictClampedFrom = mergeVerdictClampedFrom(cr.VerdictClampedFrom,
		s.applyPersonaConcernControls(ctx, "implement review", runID, stageID, res.inv, res.model, res.verdict))
	for _, c := range cr.Clamped {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "implement review: review-convention concern severity clamped at ingest",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("reviewer_model", res.model),
			slog.String("category", c.Category),
			slog.String("convention", c.Convention),
			slog.String("from", string(c.From)),
			slog.String("to", string(c.To)),
			slog.Bool("no_conventions_rendered", c.NoConventionsRendered),
		)
	}
	if cr.VerdictClampedFrom != "" {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "implement review: verdict downgraded by the review-convention clamp",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("reviewer_model", res.model),
			slog.String("verdict_clamped_from", string(cr.VerdictClampedFrom)),
			slog.String("verdict", string(res.verdict.Verdict)),
		)
	}
}

// synthesizeConventionsFileModified makes the ONCE-per-round
// conventions_file_modified decision over a held round (E55.3 / #2244): with
// every invocation returned and clamped, it picks the carrier via
// conventionsFileModifiedCarrier and appends the server-authored concern to
// that verdict. It never runs on a streaming round.
func (s *Server) synthesizeConventionsFileModified(ctx context.Context, runID, stageID uuid.UUID, results []implementReviewInvocationResult, modified []string) {
	verdicts := make([]*planreview.ReviewVerdict, len(results))
	for i, r := range results {
		if r.succeeded() {
			verdicts[i] = r.verdict
		}
	}
	// An all-failed round has no carrier (-1): nothing is synthesized and the
	// next round re-evaluates.
	carrier := conventionsFileModifiedCarrier(verdicts, s.conventionsFileModifiedAlreadyRaised(ctx, runID, stageID))
	if carrier < 0 {
		return
	}
	before := len(results[carrier].verdict.Concerns)
	results[carrier].verdictRaisedFrom = planreview.AddSynthesizedConventionsFileModifiedConcern(results[carrier].verdict, modified)
	results[carrier].conventionsFileModifiedSynthesized = len(results[carrier].verdict.Concerns) > before
	// The synthesized concern is persisted under the carrier invocation's
	// reviewer_role (E55.10 / #3755); stamp it on the payload concern too so
	// the implement_reviewed payload and the row agree.
	stampReviewerRole(results[carrier].verdict, results[carrier].inv.reviewerRole())
}

// conventionsFileModifiedAlreadyRaised reports whether the stage already holds
// a conventions_file_modified implement concern in an open, waived or deferred
// state — raised (by a reviewer or the server) in an earlier round and not
// since resolved. An addressed or superseded row does not suppress a re-raise.
// A nil ConcernRepo or a read error falls OPEN to false: a duplicate concern is
// noise, a missed flag is silent.
func (s *Server) conventionsFileModifiedAlreadyRaised(ctx context.Context, runID, stageID uuid.UUID) bool {
	if s.cfg.ConcernRepo == nil {
		return false
	}
	rows, err := s.cfg.ConcernRepo.ListByRun(ctx, runID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "implement review: list concerns for conventions_file_modified dedupe failed — synthesizing",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()),
		)
		return false
	}
	for _, c := range rows {
		if c.StageID != stageID || c.StageKind != concern.StageKindImplement {
			continue
		}
		if !isConventionsFileModifiedConcern(planreview.Concern{Category: c.Category}) {
			continue
		}
		if c.State.IsOpen() || c.State == concern.StateWaived || c.State == concern.StateDeferred {
			return true
		}
	}
	return false
}

// ingestImplementReview is the INGEST half of one implement-review invocation:
// every audit write, concern persist and accumulator update the invocation
// contributes, in the order the pre-split loop body performed them.
func (s *Server) ingestImplementReview(ctx context.Context, st *implementReviewLoopState, res implementReviewInvocationResult) {
	runID, stageID, authority, roundSeq := st.runID, st.stageID, st.authority, st.roundSeq
	inv := res.inv
	// An unresolvable provider is a deployment CAPABILITY gap, not a
	// reviewer error (#1495, reframes #955): the spec-declared provider is
	// unavailable on this deployment. Emit a capability-framed terminal
	// implement_review_skipped entry honoring the per-reviewer optional
	// flag (loud for optional:false, quiet for optional:true), continue,
	// hasRejection untouched. implement_review_skipped counts as terminal
	// (planreview.Settled), so the review-settled gate still resolves.
	if inv.resolveErr != nil {
		s.emitReviewerUnavailable(ctx, runID, stageID, "implement_review_skipped", authority, inv.provider, inv.personaName(), inv.optional, inv.escalationAttached(), st.invocations, inv.resolveErr)
		return
	}
	// A reviewer persona whose remit could not be resolved, rendered or
	// attributed never runs on a remit-less prompt (#3753): a terminal
	// persona_remit_unavailable skip, hasRejection untouched.
	if !res.ran {
		s.emitPersonaDegraded(ctx, runID, stageID, "implement_review_skipped", authority, inv, st.invocations)
		return
	}
	model, err := res.model, res.err
	if err == nil && res.verdict == nil {
		err = errors.New("reviewer returned no verdict")
	}
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "implement review: reviewer invocation failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.Int("reviewer_index", res.index),
			slog.Bool("timed_out", res.timedOut),
			slog.Duration("budget", res.budget),
			slog.String("error", err.Error()),
		)
		// Terminal implement_review_failed audit entry (#664), mirroring
		// the plan path: surfaces a timed-out / errored reviewer as a
		// definite 'failed' state, with the #747 timeout discriminator
		// distinguishing a budget-kill from a transport failure.
		// hasRejection untouched (#574).
		s.emitInvocationReviewFailed(ctx, runID, stageID, "implement_review_failed", authority, model, inv, err.Error(), res.timedOut)
		return
	}
	verdict := res.verdict

	// Self-review guard (ADR-027): warn when the reviewer's model
	// matches the plan author's model. Warn-only; verdict still
	// recorded. The approved plan's GeneratedBy.Model is an
	// approximation of the implement-stage author's model — v0 does
	// not record the implement agent's model separately.
	if model != "" && model == st.authorModel {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"implement review: self-review detected — reviewer model matches plan author model",
			slog.String("model", model),
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
		)
	}

	// Retry supersession (#3593): read the latest same-stage retry sequence
	// AT VERDICT TIME (no loop-entry watermark). The predicate is anchored
	// on roundSeq — the round-start sequence fixed when the round opened —
	// so a retry landing anywhere between the started emit and this read is
	// detected. supersededByRetry gates both the payload flag and whether
	// this verdict's resolutions are buffered into `round`. ok is false only
	// on a retry-list read error; a clean "no retry yet" read is (0, true),
	// which correctly yields supersededByRetry=false.
	latestRetry, retryReadOK := s.latestStageRetrySequence(ctx, runID, stageID)
	supersededByRetry := retryReadOK && roundSeq > 0 && latestRetry > roundSeq

	payload := planreview.ImplementReviewedPayload{
		ReviewerKind:  "agent",
		ReviewerModel: model,
		Authority:     authority,
		Verdict:       verdict.Verdict,
		Concerns:      verdict.Concerns,
		FreeForm:      verdict.FreeForm,
		// Recorded review-round identity + retry supersession (#3593).
		ReviewRoundSequence: roundSeq,
		SupersededByRetry:   supersededByRetry,
		// The reviewer's delta-verification verdicts on prior concerns
		// (#984) ride on the authoritative audit payload; the concern
		// store applies them below as a derived index.
		ConcernResolutions: verdict.ConcernResolutions,
		// #3319 display-only advisory: did this reject name NOTHING,
		// ANYWHERE? That is the VERDICT-LEVEL question — deliberately the
		// OTHER predicate from the per-resolution
		// planreview.RejectSubstantiatesResolution the reopen veto in
		// applyConcernResolutions consults. Do not swap them.
		RejectWithoutConcern: planreview.RejectNamesNoConcern(*verdict),
		// Per-invocation token usage on the review surface (#995).
		InputTokens:  verdict.Usage.InputTokens,
		OutputTokens: verdict.Usage.OutputTokens,
		// Provenance markers (#1250): empty for the first review and the
		// parent-decomposition consolidated review (byte-identical via
		// omitempty); set for the base-rebase re-invoke supplemental pass.
		Origin:  st.origin,
		HeadSHA: st.headSHA,
		// Resolved reviewer CLI version + binary-path provenance (#1768),
		// probed once in invokeImplementReviewer. Empty for non-codex
		// reviewers (omitempty).
		ReviewerVersion: res.reviewerVersion,
		ReviewerBinary:  res.reviewerBinary,
		// The reviewer persona (#3753) that produced this verdict; empty
		// for a standard reviewer (omitempty, byte-identical).
		Persona: inv.personaName(),
		// Ingest-time review-convention enforcement (E55.3 / #2244), each
		// omitempty so a convention-free verdict is byte-identical: the
		// clamp's reject downgrade, and the once-per-round
		// conventions_file_modified synthesis with its approve upgrade.
		VerdictClampedFrom:                 res.verdictClampedFrom,
		VerdictRaisedFrom:                  res.verdictRaisedFrom,
		ConventionsFileModifiedSynthesized: res.conventionsFileModifiedSynthesized,
	}
	// The attempt that invoked this reviewer, captured before invocation (ADR-140
	// (#5047) D8). Empty keeps today's bytes.
	evidence := implementReviewedEvidence{ImplementReviewedPayload: payload}
	evidence.StageAttempt = st.stageAttempt
	payloadBytes, _ := json.Marshal(evidence)
	systemKind := audit.ActorKind("system")
	// Durable terminal write (E72.64 / #4106): retried, then a named
	// verdict_write_failed or the lost-terminal registry.
	entry, aerr := s.appendReviewTerminal(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Category:  "implement_reviewed",
		ActorKind: &systemKind,
		Payload:   payloadBytes,
	})
	if aerr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "implement review: append audit entry failed",
			slog.String("run_id", runID.String()),
			slog.String("error", aerr.Error()),
		)
	} else if entry != nil {
		// Persist the verdict's concerns with stable IDs (#964),
		// stamped with the sequence the append returned — the audit
		// chain stays the sole sequence authority, so a failed append
		// (no sequence) skips persistence for this verdict.
		freshRows := s.persistReviewConcernsAs(ctx, runID, stageID, concern.StageKindImplement, model, inv.reviewerRole(), verdict.FreeForm, entry.Sequence, verdict.Concerns)

		// Post-persist retry re-check (#3593). RE-READ the latest same-stage
		// retry sequence AFTER persistReviewConcerns minted this verdict's
		// rows, so a retry that landed BETWEEN the payload write and here —
		// the accepted window where the payload is UNMARKED — still
		// supersedes the concerns it just minted. Combined with the
		// retry-time sweep in retryStageAs, a retry at ANY instant is caught
		// by whichever of {sweep, this re-check} runs second. The match
		// predicate targets ONLY the rows this verdict just minted
		// (OriginReviewSequence == entry.Sequence), so a peer reviewer's
		// concerns in the same round are untouched here.
		latestRetry2, retryReadOK2 := s.latestStageRetrySequence(ctx, runID, stageID)
		supersededPostPersist := retryReadOK2 && roundSeq > 0 && latestRetry2 > roundSeq
		if supersededPostPersist {
			verdictSeq := entry.Sequence
			s.supersedeOpenImplementConcerns(ctx, runID, stageID,
				fmt.Sprintf("superseded by stage retry (retry seq %d): this verdict's review round (opened at seq %d, before the retry) reviewed a discarded tree", latestRetry2, roundSeq),
				func(c *concern.Concern) bool { return c.OriginReviewSequence == verdictSeq })
		}
		// A verdict superseded at EITHER read (verdict-build time or this
		// post-persist re-check) reviewed a tree the retry has discarded;
		// its delta-verification resolutions describe that discarded tree, so
		// do NOT buffer them into `round` and do NOT let it resolve the
		// operator's condition claims. Log at INFO that they were dropped.
		superseded := supersededByRetry || supersededPostPersist
		if superseded {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
				"implement review: verdict superseded by stage retry — dropping its concern resolutions",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
				slog.Int64("review_round_sequence", roundSeq),
				slog.Int64("verdict_sequence", entry.Sequence),
			)
		}
		// Late child-slice import (E94.1 / #4692, ADR-117 D2): a decomposition
		// child's advisory review runs detached and routinely lands AFTER the
		// child succeeded and the parent's fan-in ran, so its new concerns are
		// copied into the parent's ledger here. It runs only AFTER both
		// retry-supersession reads, and never for a verdict superseded at
		// either (approval condition C1(a)): a discarded attempt's concerns
		// must not reach the parent.
		if !superseded && len(freshRows) > 0 {
			s.importLateSliceConcerns(ctx, runID)
		}
		// Buffer the delta-verification resolutions (#984) instead of
		// applying them here (E48.103 / #2551): they are applied once
		// after the loop, through the veto pass that can see what the
		// OTHER reviewers in this same round said. The append-gated
		// posture is unchanged — a failed append (no sequence) buffers
		// nothing, exactly as it previously applied nothing. A
		// retry-superseded verdict (#3593) buffers nothing either.
		if !superseded {
			st.round = append(st.round, roundReviewVerdict{
				model:          model,
				role:           inv.reviewerRole(),
				verdict:        verdict.Verdict,
				resolutions:    verdict.ConcernResolutions,
				reviewSequence: entry.Sequence,
				// The authoritative input to the #3319 per-resolution
				// substantiation predicate.
				review: *verdict,
			})
		}
		// Condition-claim resolution (E48.9 / #1956): ONE confirming
		// (non-reject) implement review resolves the operator's claimed
		// plan-stage concerns to addressed_by_condition — the operator's
		// binding condition is the authority, the reviewer the witness. The
		// hook keys on the reviewed run's OWN approval_submitted entries, so
		// a decomposition parent's consolidated review (parent runID, where
		// the plan gate lives) resolves correctly while implement-only
		// children no-op. Fires at most once per loop; idempotent across
		// later re-review rounds via the already-terminal silent skip. A
		// retry-superseded verdict (#3593) reviewed a discarded tree, so it
		// never witnesses a condition claim.
		if !superseded && !st.conditionClaimsResolved && verdict.Verdict != planreview.VerdictReject {
			// Cross-link this confirming review's OWN fresh implement
			// concerns (#2066): persistReviewConcerns ran earlier in this
			// same iteration for this same verdict, so freshRows are the
			// concerns THIS confirming review minted. A non-empty set
			// qualifies the resolution's state_reason + audit payload so
			// the settled ledger no longer asserts an unqualified
			// "confirmed delivered" when the same review re-raised concerns.
			freshIDs := make([]uuid.UUID, 0, len(freshRows))
			for _, fr := range freshRows {
				if fr != nil {
					freshIDs = append(freshIDs, fr.ID)
				}
			}
			s.resolveConditionClaimedPlanConcerns(ctx, runID, entry.Sequence, model, string(verdict.Verdict), freshIDs)
			st.conditionClaimsResolved = true
		}
	}

	// Capture this reviewer invocation's agent token cost (#681). The
	// usage rode in on the planreview.ReviewVerdict contract; we price
	// and record it here, backend-agnostically.
	s.recordReviewerCost(ctx, runID, stageID, model, verdict.Usage, "implement_review")

	if verdict.Verdict == planreview.VerdictReject {
		st.hasRejection = true
		st.pagedRejectAppended = true
	}
}

// latestStageRetrySequence returns the highest audit Sequence of a
// same-stage stage_retried / stage_override_retried row for the given stage,
// and whether the read succeeded (#3593). It reads BOTH retry categories via
// AuditRepo.ListForRunByCategory and takes the max Sequence whose StageID is
// non-nil and equals stageID.
//
// CONTRACT (constraint C): (0, true) when NO matching row exists — "no retry
// yet" is a SUCCESSFUL read, and the caller's supersession predicate
// (latest > roundSeq) then evaluates false, marking nothing. (0, false) is
// returned ONLY when a list read errors (WARN-logged) or AuditRepo is nil, so
// a bookkeeping outage never over-suppresses: the caller gates on ok before
// concluding supersession. Best-effort: never returns an error.
func (s *Server) latestStageRetrySequence(ctx context.Context, runID, stageID uuid.UUID) (int64, bool) {
	if s.cfg.AuditRepo == nil {
		return 0, false
	}
	var max int64
	for _, cat := range []string{CategoryStageRetried, CategoryStageOverrideRetried} {
		entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, cat)
		if err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"latest stage retry sequence: list audit entries failed",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
				slog.String("category", cat),
				slog.String("error", err.Error()),
			)
			return 0, false
		}
		for _, e := range entries {
			if e.StageID == nil || *e.StageID != stageID {
				continue
			}
			if e.Sequence > max {
				max = e.Sequence
			}
		}
	}
	return max, true
}

// supersedeOpenImplementConcerns transitions every OPEN implement-review
// concern of the given stage that `match` selects to the CLOSED superseded
// state (#3593), mirroring revise.go's supersedeReplanConcerns for the retry
// path. Closed, not terminal: E45.83 / #3618 gave superseded one outgoing edge
// (superseded -> addressed_pending), so a row swept here stays RECOVERABLE — an
// operator may name its id in a fix-up's concern_ids and re-open it against the
// new tree with its reviewer, round and severity intact. State.IsOpen() is
// unchanged, so the sweep still drops these rows out of every open-concern
// surface; the run-status block reports how many were discarded
// (concerns.superseded_implement) and the gate view's settled[] ledger carries
// their full rows. It is the shared best-effort primitive both retryStageAs (at retry
// time, matching ALL open implement concerns of the re-opened stage) and the
// post-persist re-check in ingestImplementReview (matching only the
// just-minted rows) call.
//
// `match` selects rows to SUPERSEDE (a true return supersedes the row) — it is
// deliberately NOT named `keep`, which would read as the opposite of what it
// does. A nil ConcernRepo no-ops; a ListByRun read error WARN-logs and returns;
// a per-concern ApplyResolution failure WARN-logs and continues to the next
// row. The caller's outcome (the retry's HTTP success, the review loop's
// verdict write) is NEVER gated on the supersession.
func (s *Server) supersedeOpenImplementConcerns(ctx context.Context, runID, stageID uuid.UUID, reason string, match func(*concern.Concern) bool) {
	if s.cfg.ConcernRepo == nil {
		return
	}
	rows, err := s.cfg.ConcernRepo.ListByRun(ctx, runID)
	if err != nil {
		s.cfg.Logger.Warn("supersede open implement concerns: list concerns failed",
			"run_id", runID,
			"stage_id", stageID,
			"error", err.Error(),
		)
		return
	}
	var superseded []*concern.Concern
	for _, c := range rows {
		if c.StageID != stageID || c.StageKind != concern.StageKindImplement || !c.State.IsOpen() {
			continue
		}
		if match != nil && !match(c) {
			continue
		}
		if _, err := s.cfg.ConcernRepo.ApplyResolution(ctx, c.ID, concern.StateSuperseded, reason); err != nil {
			s.cfg.Logger.Warn("supersede open implement concern failed",
				"run_id", runID,
				"stage_id", stageID,
				"concern_id", c.ID,
				"error", err.Error(),
			)
			continue
		}
		superseded = append(superseded, c)
	}
	// A decomposition child's superseded concern may already have a parent
	// copy (E94.1 / #4692): supersede it in the same pass, so no parent copy
	// outlives its source (approval condition C1(b)).
	s.supersedeRolledUpCopies(ctx, runID, superseded, reason)
}

// runSupplementalReinvokeReview dispatches the bounded, ADDITIVE supplemental
// implement-review pass for a base-rebase re-invoke ship (#1250). When a
// re-invoke ship carries a non-empty supplemental scope-exemption delta — the
// extra declared-scope-file exemptions the final scope-completeness gate
// honored AFTER the first review's sealed bundle shipped under #742 forward
// gating — this dispatches a second, exemption-scoped review against the
// PUSHED re-landed tree so the delta reaches the implement-review surface, not
// only the #1218 audit row.
//
// It reuses the lower-level implement-review machinery: resolveStageReviewers
// + ResolveAuthority (skip when no agent reviewers), the wired-reviewer check
// (skip when none), loadApprovedPlanForRun (skip on nil — nothing to judge
// soundness against), resolveReviewerInvocations, groundReview, and
// runImplementReviewLoopOutcome, stamping Origin=base_rebase_reinvoke +
// headSHA so the verdict is labelable and the dispatch idempotent.
//
// Grounding (#4160): the pass goes through the shared groundReview decision.
// When every reviewer can ground, it is grounded against the pushed re-landed
// head (headSHA) so the reviewer can read each exempted path at that commit;
// otherwise the round carries the named ReviewUngroundedReason. The export is
// taken after every early exit, and its cleanup is owned exactly as in
// runImplementReviews: deferred inside the detached goroutine (advisory),
// deferred in the synchronous scope (gating), and called on the build-error
// branch.
//
// CRITICAL — it does NOT call emitReviewStarted. The anchor floors
// verdict-counting at the latest implement_review_started Sequence
// (anchor_template.go), so emitting a fresh started would advance the floor
// and BURY the first review's verdict. Skipping it keeps the floor at the
// first review and lets this implement_reviewed entry count ADDITIVELY above
// it. A gating pass records its own start under supplemental_review_started,
// which the anchor does not read.
//
// The bool wrapper returns true ONLY on a recorded gating block: a reject (the
// caller fails the stage category-B), or — with no reviewer run — a gating-authority
// failure to resolve or attribute the implement stage's declared documents (#2797).
// It reads the stage for the attempt the dispatcher pins. The no-decision outcomes
// are not blocks; the handler that owns the edge reads the typed dispatcher.
func (s *Server) runSupplementalReinvokeReview(ctx context.Context, runID, stageID uuid.UUID, headSHA string, exemptions []prompt.GateScopeExemption) bool {
	if s.cfg.RunRepo == nil || len(exemptions) == 0 {
		return false
	}
	attempt := ""
	if stage, err := s.cfg.RunRepo.GetStage(ctx, stageID); err == nil {
		attempt = run.StageAttemptToken(stage.DispatchedAt)
	}
	return s.dispatchSupplementalReinvokeReview(ctx, runID, stageID, headSHA, attempt, exemptions).blocked()
}

// dispatchSupplementalReinvokeReview is the supplemental pass's body, returning
// the typed outcome the caller that owns the stage edge reads. attempt is the
// stage attempt the caller captured before any reviewer runs, stamped on each
// gating verdict.
//
// A required gating pass (ADR-140 (#5047) D8, D9) is decided from recorded rows,
// never from any verdict at this head: unreadable evidence is undecided and runs
// no reviewer; a reject from any attempt blocks; a complete current-attempt set
// skips; a recorded start with an incomplete set is a lost pass, interrupted, and
// is never dispatched again on this attempt. Otherwise the atomic start allocation
// runs after every early exit and before the first invocation, and only its winner
// invokes every configured reviewer fresh. The pass runs under the caller's context
// and its terminal writes keep that bound.
//
// Advisory dispatch keeps today's additive path: detached, any-verdict dedup, no
// start row and no attempt. A skipped dispatch (no reviewers, no backend, no plan,
// or an idempotent duplicate) returns the empty outcome.
func (s *Server) dispatchSupplementalReinvokeReview(ctx context.Context, runID, stageID uuid.UUID, headSHA, attempt string, exemptions []prompt.GateScopeExemption) reviewDispatchOutcome {
	if s.cfg.RunRepo == nil || len(exemptions) == 0 {
		return reviewDispatchOutcome{}
	}

	// The ONE requirement decision: no reviewers, no backend (the first-review
	// path already emitted implement_review_skipped for this stage) and no plan
	// (nothing to measure the exemptions against) are not required, while a read
	// fault is unknown rather than proof that no pass is due.
	req := s.resolveSupplementalPassRequirement(ctx, runID)
	if req.state == passRequirementUnknown {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "supplemental reinvoke review: requirement unreadable — no reviewer dispatched",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", req.err.Error()),
		)
		return reviewDispatchOutcome{undecided: true}
	}
	if req.state != passRequiredGating && req.state != passRequiredAdvisory {
		return reviewDispatchOutcome{}
	}
	runRow, reviewersCfg, authority, approvedPlan := req.runRow, req.reviewers, req.authority, req.plan

	var terminalWrites *reviewTerminalWriteBound
	if req.state == passRequiredGating {
		// The pass is proved only from recorded rows, so no audit store proves nothing.
		if s.cfg.AuditRepo == nil {
			return reviewDispatchOutcome{undecided: true}
		}
		// Every terminal write from here keeps this request's bound. A failure to
		// prove the recorded evidence refuses the edge (ADR-140 (#5047) D8).
		ctx, terminalWrites = withBoundedReviewTerminalWrites(ctx)

		state, stateErr := s.supplementalRoundState(ctx, runID, stageID, headSHA, attempt)
		if stateErr != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "supplemental reinvoke review: round evidence unreadable — no reviewer dispatched",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
				slog.String("error", stateErr.Error()),
			)
			return reviewDispatchOutcome{undecided: true}
		}
		if state.rejected {
			return reviewDispatchOutcome{blockReason: implementReviewGatingRejectReason}
		}
		if supplementalPassDischarged(state) {
			return reviewDispatchOutcome{}
		}
		if state.startedThisAttempt {
			return reviewDispatchOutcome{interrupted: true}
		}
	} else if headSHA != "" && s.cfg.AuditRepo != nil {
		// Idempotency (#1250): a retried advisory PR-upload with the SAME re-landed
		// head SHA must not dispatch a second supplemental review. Dedup on
		// (stage_id, Origin=base_rebase_reinvoke, head_sha). A list error WARN-logs
		// and falls through to dispatch (fail-open, never suppress a review on a
		// read failure). An empty headSHA cannot be deduped, but the caller only
		// invokes this on a success ship that carries pr.HeadSHA.
		reviewed, lerr := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, "implement_reviewed")
		if lerr != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "supplemental reinvoke review: list implement_reviewed failed — proceeding with dispatch",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
				slog.String("error", lerr.Error()),
			)
		} else if supplementalReinvokeReviewAlreadyRecorded(reviewed, stageID, headSHA) {
			return reviewDispatchOutcome{}
		}
	}

	trig := prompt.Trigger{
		Repo:                 runRow.Repo,
		ApprovedPlan:         approvedPlan,
		SupplementalReinvoke: true,
		// The additional exemption delta is the entire subject of this pass;
		// it rides in GateEvidence so buildImplementReview's supplemental
		// branch renders it via the shared ScopeExemptions section.
		GateEvidence: &prompt.GateEvidence{ScopeExemptions: exemptions},
		// The operator's binding approve-with-conditions text (#1021): an
		// exemption may be sound only in light of a condition, so the
		// supplemental reviewer must see the same conditions the first review
		// saw. Same resolver runImplementReviews uses.
		ApprovalConditions: s.resolveApprovalConditions(ctx, runRow),
	}
	if runRow.IssueContext != nil {
		trig.IssueTitle = runRow.IssueContext.Title
		trig.IssueBody = runRow.IssueContext.Body
		for _, c := range runRow.IssueContext.Comments {
			trig.IssueComments = append(trig.IssueComments, prompt.IssueComment{
				Author:    c.Author,
				Body:      c.Body,
				CreatedAt: c.CreatedAt,
			})
		}
	}
	if runRow.TriggerRef != nil {
		if n, ok := parseIssueRef(*runRow.TriggerRef); ok {
			trig.IssueNumber = n
		}
	}
	// Repository documents declared for the implement stage under review
	// (#2797), through the same seam and with the same fail-closed contract as
	// runImplementReviewsForTree: no reviewer runs on a document-less prompt,
	// implement_review_failed (reason document_injection_failed: …) records the
	// cause, and under gating authority this returns the block so the caller fails
	// the stage category-B and closes the PR. If that row itself is lost the failure
	// has no recorded cause, so the known write failure answers instead (§45).
	injected, err := s.resolveReviewInjectedDocuments(ctx, runRow, stageID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "supplemental reinvoke review: document injection failed — no reviewer dispatched",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()),
		)
		s.emitReviewFailed(ctx, runID, stageID, "implement_review_failed", authority, "", reviewDocumentInjectionFailedReason(err), false)
		if authority != planreview.AuthorityGating {
			return reviewDispatchOutcome{}
		}
		if terminalWrites.evidenceWriteFailed() {
			return reviewDispatchOutcome{evidenceWriteFailed: true}
		}
		return reviewDispatchOutcome{blockReason: implementReviewGatingRejectReason}
	}
	trig.InjectedDocuments = injected

	// Resolve the per-invocation reviewer list BEFORE building the prompt
	// (#4160), as runImplementReviews does, so the grounding decision can key
	// on whether every reviewer in the loop implements the grounding
	// capability. The gate-resolved review_model override (#1416/#1426) is
	// threaded in so the supplemental reinvoke verdict runs under the same
	// operator-resolved model as the first review; an empty override leaves
	// the spawn byte-identical to today.
	reviewModelOverride := s.gateResolvedReviewModel(ctx, runID)
	invocations := s.resolveReviewerInvocationsWithReviewModel(reviewersCfg, reviewModelOverride)

	// Review grounding (#4160, via the shared #2486/#4066 helper): when the
	// whole loop is grounding-capable, export the PUSHED re-landed head
	// (headSHA = pr.HeadSHA) as a read-only tree so the reviewer can read each
	// exempted path at that commit; otherwise groundReview stamps the named
	// ReviewUngroundedReason, so the prompt never tells the operator to enable
	// a grounding switch that is already on. Taken AFTER every early exit above
	// (nil repo, get-run failure, no reviewers, no backend, no plan, the
	// idempotency dedup, the document-injection fail-closed), so a skipped
	// dispatch never exports. Cleanup ownership is decided at dispatch below
	// (C6, mirroring runImplementReviews).
	treeDir, treeCleanup := s.groundReview(ctx, runRow, headSHA, invocations, &trig)

	promptText, err := buildImplementReviewPrompt("implement_review", trig)
	if err != nil {
		treeCleanup()
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "supplemental reinvoke review: build prompt failed",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()),
		)
		return reviewDispatchOutcome{undecided: authority == planreview.AuthorityGating}
	}

	authorModel := approvedPlan.GeneratedBy.Model

	// Per-stage review-budget floor (#1494): same resolution as the first
	// implement review — the stage's reviewers.review_timeout overrides the
	// FISHHAWKD_PLAN_REVIEW_TIMEOUT deployment default; PerKB and Cap stay
	// deployment-level.
	stageBudget := s.cfg.ReviewBudget
	stageBudget.Floor = spec.ResolveReviewTimeout(reviewersCfg, s.cfg.ReviewBudget.Floor)

	// Advisory: dispatch detached so the PR-upload response is not blocked on
	// the reviewer. Stamp the provenance markers so the additive verdict is
	// labelable and idempotent. Deliberately no emitReviewStarted (see the
	// function doc): the first review's started entry remains the anchor floor.
	//
	// Cleanup ownership (#4160, C6 — the runImplementReviews contract): the
	// DETACHED goroutine owns treeCleanup, deferred INSIDE it. A defer in this
	// dispatch scope would remove the export as soon as this function returns
	// (immediately, on the advisory path) while the detached reviewers still
	// hold it as their working directory.
	if authority != planreview.AuthorityGating {
		advisoryCtx := context.WithoutCancel(ctx)
		s.bgReviews.Add(1)
		go func() {
			defer s.bgReviews.Done()
			defer treeCleanup()
			// roundSeq 0 (#3593): the supplemental pass emits no
			// implement_review_started row, so it records no round key and marks
			// nothing; the relay's legacy fallback applies to its verdicts.
			// Advisory: nothing reads this outcome, and a stopped pass writes no row.
			_ = s.runImplementReviewLoopOutcome(advisoryCtx, runID, stageID, invocations, authority, promptText, authorModel, planreview.OriginBaseRebaseReinvoke, headSHA, "", stageBudget, treeDir, 0, reviewConventionRound{})
		}()
		return reviewDispatchOutcome{}
	}

	// Gating: run synchronously so the caller can fail the stage category-B
	// before responding. Same no-implement_review_started discipline. Cleanup is
	// owned by THIS scope because the loop runs to completion before this returns.
	defer treeCleanup()

	// The atomic start (ADR-140 (#5047) D8, D9), after every early exit and before
	// the first invocation. Two processes that both read no start cannot both run
	// reviewers: a loser re-reads what the survivor's rows prove and runs nothing.
	allocation, allocErr := s.allocateSupplementalPass(ctx, runID, stageID, headSHA, attempt, req.agentCount, exemptionPaths(exemptions))
	if allocErr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "supplemental reinvoke review: start allocation failed — no reviewer dispatched",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", allocErr.Error()),
		)
		return reviewDispatchOutcome{undecided: true}
	}
	if !allocation.won {
		survivor, survivorErr := s.supplementalRoundState(ctx, runID, stageID, headSHA, attempt)
		switch {
		case survivorErr != nil:
			return reviewDispatchOutcome{undecided: true}
		case survivor.rejected:
			return reviewDispatchOutcome{blockReason: implementReviewGatingRejectReason}
		case supplementalPassDischarged(survivor):
			return reviewDispatchOutcome{}
		}
		return reviewDispatchOutcome{interrupted: true}
	}

	// The gating pass runs under the caller's context: its deadline and shutdown
	// reach reviewers and writes alike. roundSeq 0 (#3593): no
	// implement_review_started row, so no round key is recorded.
	reviewCtx := ctx
	loop := s.runImplementReviewLoopOutcome(reviewCtx, runID, stageID, invocations, authority, promptText, authorModel, planreview.OriginBaseRebaseReinvoke, headSHA, attempt, stageBudget, treeDir, 0, reviewConventionRound{})
	if loop.interrupted {
		return reviewDispatchOutcome{interrupted: true}
	}
	// A known write failure wins over the local reject flag: an unrecorded verdict
	// drives no edge, whichever reviewer's row was lost.
	if loop.evidenceWriteFailed {
		return reviewDispatchOutcome{evidenceWriteFailed: true}
	}
	if loop.rejected {
		return reviewDispatchOutcome{blockReason: implementReviewGatingRejectReason}
	}
	return reviewDispatchOutcome{}
}

// supplementalReinvokeReviewAlreadyRecorded reports whether a base-rebase
// re-invoke supplemental implement_reviewed entry for the given stage with the
// same re-landed head SHA already exists (#1250), so a retried PR-upload is
// deduped before re-dispatching. It mirrors implementReviewAlreadyStarted: the
// entries are sequence-ascending, nil/mismatched StageIDs are skipped, and the
// key is (stage_id, Origin=base_rebase_reinvoke, head_sha) — only the
// supplemental verdict carries Origin, so the first review's origin-less
// entries never match. Fail-open on an empty headSHA (returns false), though
// the caller always supplies pr.HeadSHA.
func supplementalReinvokeReviewAlreadyRecorded(entries []*audit.Entry, stageID uuid.UUID, headSHA string) bool {
	if headSHA == "" {
		return false
	}
	for _, e := range entries {
		if e.StageID == nil || *e.StageID != stageID {
			continue
		}
		var payload struct {
			Origin  string `json:"origin"`
			HeadSHA string `json:"head_sha"`
		}
		if err := json.Unmarshal(e.Payload, &payload); err != nil {
			continue
		}
		if payload.Origin == planreview.OriginBaseRebaseReinvoke && payload.HeadSHA == headSHA {
			return true
		}
	}
	return false
}

// priorConcernsForReview gathers the stage's OPEN implement-review concerns
// for the implement-review prompt's delta-verification section (#984): every
// open-state concern (raised, addressed_pending, reopened) the reviewer must
// explicitly confirm/reopen/supersede via concern_resolutions. It feeds
// Trigger.PriorConcerns and hasFixupRoutedConcern.
//
// The SETTLED rows (waived/deferred + addressed/superseded) are gathered
// separately by settledConcernsForReview (#1913): waived concerns MOVED out of
// this open set into the settled ledger, so a run whose only prior concerns are
// waived no longer carries them here (hasFixupRoutedConcern still keys on
// addressed_pending, so the delta-collapse gate is unaffected).
//
// Best-effort: a nil repo or a list error returns nil (warn-logged) — a store
// outage must never block review dispatch, and an empty set keeps the prompt
// byte-identical to the pre-#984 output.
func (s *Server) priorConcernsForReview(ctx context.Context, runID, stageID uuid.UUID) []prompt.PriorConcern {
	if s.cfg.ConcernRepo == nil {
		return nil
	}
	rows, err := s.cfg.ConcernRepo.ListByRun(ctx, runID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "implement review: list concerns failed — dispatching without the prior-concerns section",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()),
		)
		return nil
	}
	var out []prompt.PriorConcern
	for _, c := range rows {
		if c.StageID != stageID || c.StageKind != concern.StageKindImplement {
			continue
		}
		if !c.State.IsOpen() {
			continue
		}
		// A server_check concern (E80.3 / #3760) is cleared only by a human
		// waive or defer; a reviewer cannot resolve it (vetoServerCheckRequiresHuman),
		// so the delta-verification section must not ask it to.
		if c.IsServerCheck() {
			continue
		}
		out = append(out, prompt.PriorConcern{
			ID:    c.ID.String(),
			State: string(c.State),
			// DisplayNote, not the raw field (#2555): a re-review asked to
			// delta-verify a LEGACY blank-note row (one minted before the
			// write-side backfill landed) otherwise receives an empty note and
			// cannot judge it at all — the exact wall the issue reports. The
			// stand-in names the *_reviewed audit entry to read instead.
			Severity:    c.Severity,
			Category:    c.Category,
			Note:        c.DisplayNote(),
			StateReason: c.StateReason,
		})
	}
	return out
}

// settledConcernsForReview gathers the stage's SETTLED implement-review concerns
// for the implement-review prompt's "Settled concerns" ledger (#1913): the
// operator-arbitrated rows (waived, deferred) plus the prior rounds' resolved
// rows (addressed, superseded), each carrying its audited StateReason. Threading
// these into every post-fixup round closes the two convergence gaps the issue
// measured: DEFERRED arbitrations reach the reviewer at all (they were dropped
// entirely before), and delta rounds N>=2 carry the full settled history instead
// of only the currently-open rows — so a round-N reviewer stops re-raising a
// settled finding reworded.
//
// Same best-effort posture as priorConcernsForReview: a nil repo or a list error
// returns nil (warn-logged), and an empty set keeps the prompt byte-identical to
// the pre-#1913 output.
func (s *Server) settledConcernsForReview(ctx context.Context, runID, stageID uuid.UUID) []prompt.PriorConcern {
	if s.cfg.ConcernRepo == nil {
		return nil
	}
	rows, err := s.cfg.ConcernRepo.ListByRun(ctx, runID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "implement review: list concerns failed — dispatching without the settled-concerns section",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()),
		)
		return nil
	}
	var out []prompt.PriorConcern
	for _, c := range rows {
		if c.StageID != stageID || c.StageKind != concern.StageKindImplement {
			continue
		}
		switch c.State {
		case concern.StateWaived, concern.StateDeferred, concern.StateAddressed, concern.StateSuperseded:
		default:
			continue
		}
		out = append(out, prompt.PriorConcern{
			ID:    c.ID.String(),
			State: string(c.State),
			// Same DisplayNote read as priorConcernsForReview (#2555): the
			// settled ledger's purpose is to stop a reviewer re-raising a
			// settled finding, which a blank ledger row cannot do.
			Severity:    c.Severity,
			Category:    c.Category,
			Note:        c.DisplayNote(),
			StateReason: c.StateReason,
		})
	}
	return out
}

// hasFixupRoutedConcern reports whether any prior concern was actually routed
// back to the agent for fix-up — i.e. transitioned to addressed_pending by the
// fix-up trigger. This is the discriminator for a post-fix-up delta re-review
// (#1725): keying the delta collapse on len(PriorConcerns) alone would be wrong
// — a reopened concern is open but not necessarily fix-up-routed — so requiring
// an addressed_pending concern keeps the full diff when no fix-up round happened.
// (Since #1913 waived concerns no longer appear in PriorConcerns at all; they
// moved to the settled ledger, so they can never spuriously trip this gate.)
func hasFixupRoutedConcern(prior []prompt.PriorConcern) bool {
	for _, c := range prior {
		if c.State == string(concern.StateAddressedPending) {
			return true
		}
	}
	return false
}

// resolveFixupDeltaDiff computes the fix-up delta for a post-fix-up re-review of
// the implement stage (#1725): the base..head compare between the head the
// PREVIOUS review ran against and the current head, via githubclient.ComparePatch
// — the same seam DispatchConsolidatedReview reuses, mapped through
// consolidatedReviewDiff. It returns the delta as a policy.Diff and ok=true ONLY
// when every precondition holds: a GitHub client is wired, the run has an
// installation and an open PR, the current head is present, the prior-reviewed
// head resolves AND differs from the current head, the repo parses, and
// ComparePatch succeeds. On ANY miss it returns ok=false (best-effort
// WARN/degrade, mirroring the other resolvers) so the caller keeps the full
// bundle diff — fail-closed to the pre-#1725 behavior, preserving first-review
// and no-GitHub coverage unchanged.
//
// The "missing PR number" degrade the ticket names maps to runRow.PullRequestURL
// being nil: ComparePatch itself operates on commit SHAs, not a PR number, but a
// fix-up re-review only happens on a run that reached the PR stage, so a nil
// PullRequestURL (no PR opened) is treated as "compare unavailable" alongside the
// no-client / no-installation cases.
func (s *Server) resolveFixupDeltaDiff(ctx context.Context, runRow *run.Run, runID, stageID uuid.UUID, currentHead string) (policy.Diff, bool) {
	// Per-family compare source (E45.47 / #3464): a github-family run resolves
	// ONLY through cfg.GitHub, any other family through cfg.ForgeResolver
	// (defaulting to forge.Get). Any unavailability reason — no client, no
	// installation, unresolved forge, or an unparseable repo — keeps the full
	// bundle diff (fail-closed to the pre-#1725 behavior), preserving
	// first-review and no-forge coverage unchanged.
	comparer, scope, repo, reason := s.forgeCompareFor(runRow)
	if reason != "" {
		return policy.Diff{}, false
	}
	// No PR opened: ComparePatch operates on commit SHAs, but a fix-up delta
	// re-review only happens on a run that reached the PR stage, so a nil
	// PullRequestURL is treated as "compare unavailable".
	if runRow.PullRequestURL == nil {
		return policy.Diff{}, false
	}
	// No current head to diff against (the no-verify / head_sha-less bundle).
	if currentHead == "" {
		return policy.Diff{}, false
	}
	// The head the previous review ran against. Unresolvable ("") — or equal to
	// the current head, a degenerate no-op compare that would starve the reviewer
	// of any diff — keeps the full diff.
	priorHead := s.resolvePriorReviewedHeadSHA(ctx, runID, stageID)
	if priorHead == "" || priorHead == currentHead {
		return policy.Diff{}, false
	}
	cmp, err := comparer.ComparePatch(ctx, scope, repo, priorHead, currentHead)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "implement review: compare patch for fixup delta failed — keeping full diff",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("prior_head", priorHead),
			slog.String("current_head", currentHead),
			slog.String("error", err.Error()),
		)
		return policy.Diff{}, false
	}
	return consolidatedReviewDiff(cmp), true
}

// Machine reasons a stage-CUMULATIVE evaluation could not be established
// (#3029). Each is recorded verbatim on the operator_scope_path_undelivered
// audit payload (incomplete_reason) and named in the reviewer-facing hedge, so
// an operator reading a hedged block can tell WHICH precondition failed rather
// than only that one did.
const (
	// cumulativeReasonLedgerUnreadable: no AuditRepo, or a ListForRunByCategory
	// error over the push ledger.
	cumulativeReasonLedgerUnreadable = "push_ledger_unreadable"
	// cumulativeReasonLedgerEmpty: the ledger read succeeded but carries NO
	// stage-scoped entry. Deliberately INCOMPLETE rather than "this pass is the
	// whole stage" (#3029 binding condition 1): an absent row and a row whose
	// StageID does not match are indistinguishable here, so the empty read does
	// NOT establish that the pass diff spans the stage base.
	cumulativeReasonLedgerEmpty = "stage_push_ledger_empty"
	// cumulativeReasonBaseUnavailable: the oldest stage-scoped entry carries no
	// decodable, non-empty base_sha.
	cumulativeReasonBaseUnavailable = "stage_base_sha_unavailable"
	// cumulativeReasonBaseEqualsHead: the resolved stage base IS the current
	// head, so the cumulative compare would be empty and report every granted
	// path undelivered — the exact false positive this resolver exists to close.
	cumulativeReasonBaseEqualsHead = "stage_base_equals_head"
	// cumulativeReasonForgeUnavailable: no GitHub client, no installation, no
	// current head, or an unparseable repo (the CLI/dev posture).
	cumulativeReasonForgeUnavailable = "forge_compare_unavailable"
	// cumulativeReasonCompareFailed: failed result or unconfirmed parent fix-up head.
	cumulativeReasonCompareFailed = "cumulative_compare_failed"
	// cumulativeReasonCompareTruncated: ordinary patch truncation, unproven
	// parent inventory, or capped commit list on a later parent fix-up.
	cumulativeReasonCompareTruncated = "cumulative_compare_truncated"
)

// evaluatedAgainstStageCumulative / evaluatedAgainstThisPass are the two
// `evaluated_against` labels carried on the operator_scope_path_undelivered
// audit payload (#3029).
const (
	evaluatedAgainstStageCumulative = "stage-cumulative"
	evaluatedAgainstThisPass        = "this-pass"
)

// stageCumulativeEval is the file set the operator-scope-DELIVERY and
// scope-PROVENANCE surfaces classify against (#3029), plus an honest label of
// what that set actually spans.
//
// Diff is ALWAYS usable: on every degrade it is the caller's current-pass diff,
// so the signal keeps working — only the claim it licenses weakens.
// StageCumulative is true ONLY when the cumulative state was actually
// established by a stage or consolidated comparison. Otherwise
// IncompleteReason names the machine reason and both the audit payload and the
// reviewer wording downgrade to the this-pass hedge.
type stageCumulativeEval struct {
	ParentScope      bool     // Includes uncertain parentage. Never infer it from plan declarations.
	ReviewerPaths    []string // Additional paths for personas and governing records only.
	Diff             policy.Diff
	StageBaseSHA     string
	HeadSHA          string
	StageCumulative  bool
	IncompleteReason string
}

// evaluatedAgainst is the machine label for the set Diff spans.
func (e stageCumulativeEval) evaluatedAgainst() string {
	if e.StageCumulative {
		return evaluatedAgainstStageCumulative
	}
	return evaluatedAgainstThisPass
}

// resolveReviewCumulativeEval keeps #3029 for ordinary stages. A parent's
// first push can already be based on all the slices, so that ledger cannot
// establish delivery. Keep it independently for reviewer coverage (#6044).
func (s *Server) resolveReviewCumulativeEval(ctx context.Context, row *run.Run, runID, stageID uuid.UUID, head string, pass policy.Diff) stageCumulativeEval {
	ordinary := func() stageCumulativeEval {
		return s.resolveStageCumulativeEval(ctx, row, runID, stageID, head, pass)
	}
	if row.DecomposedFrom != nil {
		return ordinary()
	}
	children, err := s.listAllDecomposedChildren(ctx, runID)
	src, _ := reviewRoundSourceFrom(ctx)
	if err == nil && len(children) == 0 && src.Origin != reviewRoundOriginConsolidated {
		return ordinary()
	}

	ev := stageCumulativeEval{ParentScope: true, HeadSHA: head, Diff: pass, IncompleteReason: "parentage_unavailable"}
	if err == nil && len(children) > 0 {
		ev = s.parentDelivery(ctx, row, children, src, head, pass)
	}
	wf, _, _, _ := resolveSpecStageForRun(row, run.StageTypeImplement)
	keepStagePaths := escalationsDeclareReviewers(wf.Escalations)
	if !keepStagePaths && workflowAttachesPersonas(wf) {
		// Match staticReviewerPersonas by type ordinal. A plan-only attachment
		// needs no comparison. On lookup failure preserve coverage for a retry.
		rows, err := s.cfg.RunRepo.ListStagesForRun(ctx, runID)
		stage, ok := specStageForRunStage(wf, rows, &run.Stage{ID: stageID, Type: run.StageTypeImplement})
		keepStagePaths = err != nil || !ok || (stage.Reviewers != nil && len(stage.Reviewers.Personas) > 0)
	}
	if keepStagePaths {
		ev.ReviewerPaths = unionPaths(ev.ReviewerPaths, diffReviewPaths(ordinary().Diff))
	}
	return ev
}

// parentDelivery never replaces the pass with a partial result. A full
// round already carries firstFanInCompare's tip proof where applicable.
// For a later push compare the integration target to the exact pushed SHA.
// The forge does not supply a merge-base SHA for either span.
func (s *Server) parentDelivery(ctx context.Context, row *run.Run, children []*run.Run, src reviewRoundSource, head string, pass policy.Diff) stageCumulativeEval {
	ev := stageCumulativeEval{ParentScope: true, HeadSHA: head, Diff: pass}
	gap := func(reason string) stageCumulativeEval {
		ev.IncompleteReason = reason
		return ev
	}
	if strings.TrimSpace(head) == "" || src.HeadUnresolvedReason != "" {
		return gap("parent_round_unresolved")
	}
	net, complete := pass, src.FilesComplete
	switch src.Origin {
	case reviewRoundOriginConsolidated:
		if strings.TrimSpace(src.BaseSHA) == "" {
			return gap("parent_round_unresolved")
		}
	case reviewRoundOriginFixupPush:
		target := s.parentIntegrationTarget(ctx, row.ID, children)
		if target == "" {
			return gap("parent_integration_unavailable")
		}
		comparer, scope, repo, reason := s.forgeCompareFor(row)
		if reason != "" {
			return gap(cumulativeReasonForgeUnavailable)
		}
		cmp, err := comparer.ComparePatch(ctx, scope, repo, target, head)
		if cmp != nil {
			net, complete = consolidatedReviewDiff(cmp), cmp.FilesComplete
			ev.ReviewerPaths = diffReviewPaths(net)
		}
		switch {
		case err != nil || cmp == nil:
			return gap(cumulativeReasonCompareFailed)
		case cmp.CommitsTruncated:
			return gap(cumulativeReasonCompareTruncated)
		case cmp.HeadSHA != head:
			return gap(cumulativeReasonCompareFailed)
		}
	default:
		return gap("parent_round_unresolved")
	}
	if !complete {
		return gap(cumulativeReasonCompareTruncated)
	}
	if len(net.ChangedFiles) == 0 {
		return gap("parent_compare_empty")
	}
	ev.Diff, ev.StageCumulative, ev.ReviewerPaths = net, true, nil
	return ev
}

// Read all three facts from one run-level record. An unusable newest
// integration must never resurrect an older target or child set.
func (s *Server) parentIntegrationTarget(ctx context.Context, id uuid.UUID, children []*run.Run) string {
	if s.cfg.AuditRepo == nil {
		return ""
	}
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, id, lineageIntegrationLedgerCategory)
	if err != nil {
		return ""
	}
	var rows []*audit.Entry
	for _, e := range entries {
		if e != nil && e.StageID == nil {
			rows = append(rows, e)
		}
	}
	newest := latestBySequence(rows)
	var integration struct {
		BaseRef  string   `json:"base_ref"`
		Branch   string   `json:"consolidated_branch"`
		Children []string `json:"child_run_ids"`
	}
	if newest == nil || json.Unmarshal(newest.Payload, &integration) != nil ||
		integration.Branch != orchestrator.ConsolidatedBranch(id) {
		return ""
	}
	ids := make([]string, len(children))
	for i, child := range children {
		ids[i] = child.ID.String()
	}
	if len(wavecoverage.Uncovered(ids, integration.Children)) != 0 {
		return ""
	}
	return strings.TrimSpace(integration.BaseRef)
}

// resolveStageCumulativeEval resolves the implement stage's CUMULATIVE committed
// state — every commit the stage has pushed, stageBase..head — for the
// operator-scope-undelivered (#1407) and scope-provenance (#1914) surfaces
// (#3029).
//
// WHY it exists. Since #2884 a post-fix-up re-review is dispatched from
// maybeBackstopFixupReReview, whose diff is ComparePatch(fixupBase, head) — the
// fix-up DELTA. Feeding that delta straight into committedPathSet made
// both surfaces ask "did THIS PASS touch the path" while
// their evidence text asserted "absent from the committed file set", so every
// operator-granted path delivered by an EARLIER pass of the same stage was
// reported undelivered (#3029: six occurrences, three reject verdicts on correct
// work).
//
// WHY NOT a union of per-pass touched paths. A union is an EVER-TOUCHED set: a
// path delivered in pass 1 and reverted in pass 2 has NO row in stageBase..head
// but DOES have an M row in the pass-2 delta, so no fold of per-pass deltas can
// detect the revert. That trades a false positive for a false NEGATIVE (a silent
// gate), which is strictly worse. There is no forge-free route to the true
// cumulative state, so the second round-trip is taken deliberately.
//
// COMPLETENESS IS FAIL-CLOSED (#3029 binding condition 1). The stage-cumulative
// label is asserted ONLY when the compare actually succeeded over a resolved
// stage base. Every other outcome — including a ledger read that returned no
// stage-scoped entries — returns the caller's PASS diff with StageCumulative
// false and a named IncompleteReason. In particular there is deliberately NO
// "complete by construction" first-review shortcut: an absent row and a row
// whose StageID does not match are indistinguishable to this read, so an empty
// stage-scoped set does not establish that the pass diff spans the stage base.
//
// The oldest push anchors an ordinary stage. A parent ledger can start
// after all the slices landed, so resolveReviewCumulativeEval uses this
// span only for additional reviewer paths on parents (#6044).
// The pull-request report requires base_sha on every pushed / fixup_pushed outcome
// (pullrequest.go, the Outcome validation block) and stamps the entry with the
// stage id, and maybeBackstopFixupReReview is already called with that value as
// the fix-up base.
func (s *Server) resolveStageCumulativeEval(ctx context.Context, runRow *run.Run, runID, stageID uuid.UUID, headSHA string, passDiff policy.Diff) stageCumulativeEval {
	incomplete := func(reason string) stageCumulativeEval {
		return stageCumulativeEval{Diff: passDiff, HeadSHA: headSHA, IncompleteReason: reason}
	}

	// (a) Push ledger unreadable.
	if s.cfg.AuditRepo == nil {
		return incomplete(cumulativeReasonLedgerUnreadable)
	}
	type ledgerEntry struct {
		ts      time.Time
		seq     int64
		baseSHA string
	}
	var entries []ledgerEntry
	for _, cat := range lineageLedgerCategories {
		rows, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, cat)
		if err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"implement review: list push ledger for cumulative evaluation failed — evaluating against this pass only",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
				slog.String("category", cat),
				slog.String("error", err.Error()),
			)
			return incomplete(cumulativeReasonLedgerUnreadable)
		}
		// (b) Filter to THIS stage.
		for _, e := range rows {
			if e.StageID == nil || *e.StageID != stageID {
				continue
			}
			var payload struct {
				BaseSHA string `json:"base_sha"`
			}
			// An undecodable payload still counts as a stage-scoped entry: it is
			// evidence a pass happened, and dropping it would silently shrink the
			// history. It simply carries no base_sha.
			_ = json.Unmarshal(e.Payload, &payload)
			entries = append(entries, ledgerEntry{ts: e.Timestamp, seq: e.Sequence, baseSHA: payload.BaseSHA})
		}
	}
	// (c) No stage-scoped entry — INCOMPLETE, never "complete by construction".
	if len(entries) == 0 {
		return incomplete(cumulativeReasonLedgerEmpty)
	}
	// Oldest-first by (timestamp, sequence) — the mirror of
	// resolveSecondNewestReportedHeadSHA's newest-first sort.
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].ts.Equal(entries[j].ts) {
			return entries[i].seq < entries[j].seq
		}
		return entries[i].ts.Before(entries[j].ts)
	})
	// (d) The stage base is the OLDEST stage-scoped entry's base_sha.
	stageBase := entries[0].baseSHA
	if stageBase == "" {
		return incomplete(cumulativeReasonBaseUnavailable)
	}
	// (d') A degenerate base==head compare returns an EMPTY file inventory, which
	// would report every granted path undelivered under a stage-cumulative label.
	if stageBase == headSHA {
		return incomplete(cumulativeReasonBaseEqualsHead)
	}
	// (e) Forge preconditions — the CLI/dev posture, INFO-logged, no WARN.
	// Per-family compare source (E45.47 / #3464): a github-family run resolves
	// ONLY through cfg.GitHub, any other family through cfg.ForgeResolver
	// (defaulting to forge.Get). A nil runRow or an empty head can't reach the
	// resolver, so they are guarded first.
	if runRow == nil || headSHA == "" {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
			"implement review: forge compare not wired for cumulative evaluation — evaluating against this pass only",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
		)
		return incomplete(cumulativeReasonForgeUnavailable)
	}
	comparer, scope, repo, reason := s.forgeCompareFor(runRow)
	if reason != "" {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
			"implement review: forge compare not wired for cumulative evaluation — evaluating against this pass only",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("reason", reason),
		)
		return incomplete(cumulativeReasonForgeUnavailable)
	}
	// (f) Compare error.
	cmp, err := comparer.ComparePatch(ctx, scope, repo, stageBase, headSHA)
	if err != nil || cmp == nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"implement review: cumulative compare failed — evaluating against this pass only",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("stage_base", stageBase),
			slog.String("head", headSHA),
			slog.Any("error", err),
		)
		return incomplete(cumulativeReasonCompareFailed)
	}
	// (g) A TRUNCATED inventory can omit a delivered path (GitHub caps the
	// compare files array at 300 and paginates beyond it), which would reproduce
	// the exact false positive this resolver closes. Treat it as incomplete.
	if cmp.Truncated {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"implement review: cumulative compare truncated — evaluating against this pass only",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("stage_base", stageBase),
			slog.String("head", headSHA),
		)
		return incomplete(cumulativeReasonCompareTruncated)
	}
	// (h) Established.
	return stageCumulativeEval{
		Diff:            consolidatedReviewDiff(cmp),
		StageBaseSHA:    stageBase,
		HeadSHA:         headSHA,
		StageCumulative: true,
	}
}

// resolvePriorReviewedHeadSHA returns the head_sha the PREVIOUS implement review
// of this stage ran against, for the delta re-review (#1725). It looks, in order:
//
//  1. the newest prior implement_reviewed entry for the stage carrying a head_sha;
//  2. else the newest prior implement_review_started entry for the stage carrying
//     a head_sha (both are stamped with the review round's head_sha per #797/#1250);
//  3. else the second-newest DISTINCT head across the reported-head ledger
//     (pull_request_opened / child_pushed / fixup_pushed) — the head before the
//     current fix-up head — for the head_sha-less prior-review case.
//
// Returns "" on any miss (nil AuditRepo, no entry, read error) — best-effort
// WARN-and-proceed, mirroring resolveNewestReportedHeadSHA. The caller then keeps
// the full diff. This runs BEFORE the current round emits its own
// implement_review_started entry, so every review entry it sees is from a prior
// round.
func (s *Server) resolvePriorReviewedHeadSHA(ctx context.Context, runID, stageID uuid.UUID) string {
	if s.cfg.AuditRepo == nil {
		return ""
	}
	// (1) and (2): the newest review entry for THIS stage that carries a head_sha.
	for _, cat := range []string{"implement_reviewed", "implement_review_started"} {
		entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, cat)
		if err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "implement review: list review entries for prior head failed",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
				slog.String("category", cat),
				slog.String("error", err.Error()),
			)
			continue
		}
		var newest *audit.Entry
		var newestSHA string
		for _, e := range entries {
			if e.StageID == nil || *e.StageID != stageID {
				continue
			}
			var payload struct {
				HeadSHA string `json:"head_sha"`
			}
			if uerr := json.Unmarshal(e.Payload, &payload); uerr != nil || payload.HeadSHA == "" {
				continue
			}
			if newest == nil || e.Timestamp.After(newest.Timestamp) ||
				(e.Timestamp.Equal(newest.Timestamp) && e.Sequence > newest.Sequence) {
				newest = e
				newestSHA = payload.HeadSHA
			}
		}
		if newestSHA != "" {
			return newestSHA
		}
	}
	// (3) second-newest distinct reported-head ledger entry.
	return s.resolveSecondNewestReportedHeadSHA(ctx, runID, stageID)
}

// resolveSecondNewestReportedHeadSHA returns the second-newest DISTINCT head_sha
// across the reported-head ledger (lineageLedgerCategories) — the head before the
// current one. It is the #1725 fallback behind resolvePriorReviewedHeadSHA for
// the case where the prior review recorded no head_sha (a head_sha-less bundle):
// the newest ledger head is the current fix-up head, so the prior head is the
// second-newest. Returns "" (best-effort WARN-and-omit) when the AuditRepo is
// unconfigured, fewer than two distinct heads exist, or on any read error.
func (s *Server) resolveSecondNewestReportedHeadSHA(ctx context.Context, runID, stageID uuid.UUID) string {
	if s.cfg.AuditRepo == nil {
		return ""
	}
	type headEntry struct {
		ts  time.Time
		seq int64
		sha string
	}
	var heads []headEntry
	for _, cat := range lineageLedgerCategories {
		entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, cat)
		if err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "implement review: list reported-head ledger for prior head failed",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
				slog.String("category", cat),
				slog.String("error", err.Error()),
			)
			return ""
		}
		for _, e := range entries {
			var payload struct {
				HeadSHA string `json:"head_sha"`
			}
			if uerr := json.Unmarshal(e.Payload, &payload); uerr != nil || payload.HeadSHA == "" {
				continue
			}
			heads = append(heads, headEntry{ts: e.Timestamp, seq: e.Sequence, sha: payload.HeadSHA})
		}
	}
	// Newest-first by (timestamp, sequence).
	sort.Slice(heads, func(i, j int) bool {
		if heads[i].ts.Equal(heads[j].ts) {
			return heads[i].seq > heads[j].seq
		}
		return heads[i].ts.After(heads[j].ts)
	})
	// Return the second DISTINCT head (dedupe consecutive equal heads so an
	// unchanged head reported twice does not masquerade as the prior head).
	var newestSHA string
	for _, h := range heads {
		if newestSHA == "" {
			newestSHA = h.sha
			continue
		}
		if h.sha != newestSHA {
			return h.sha
		}
	}
	return ""
}

// concernResolutionVetoedCategory is the audit-log category for a `confirmed`
// delta-verification resolution REFUSED by the round-level veto pass (E48.103 /
// #2551). Like concern_relitigation_suppressed it is an internal advisory audit
// kind — it posts no issue comment and adds no Notifier method, so it is NOT an
// issue-comment surface. It is ENRICHMENT, not the authority: the gate view
// derives `disputed` from the durable concern row plus the authoritative
// implement_reviewed payload, so a failed append here degrades the dispute's
// DETAIL, never its visibility.
const concernResolutionVetoedCategory = "concern_resolution_vetoed"

// The deterministic veto reasons, evaluated in this fixed order against a
// `confirmed` resolution only (E48.103 / #2551) — plus, ahead of the four,
// the server_check arm (E80.3 / #3760), which also refuses a reviewer
// `superseded` and the clean-round auto-close of a server-synthesized concern.
const (
	// vetoRaiserRejectedSameRound: a DIFFERENT reviewer confirmed a concern
	// whose RAISING reviewer returned `reject` in this same round. The raiser
	// is the authority on its own finding; a peer cannot retire it over that
	// dissent (the observed run 9bba554d / concern 3b012c1f).
	vetoRaiserRejectedSameRound = "raiser_rejected_same_round"
	// vetoOperatorEvidenceRouted: the concern was routed back by a fix-up pass
	// carrying operator_evidence — the operator executed a reproduction, which
	// a reviewer reading a diff cannot override.
	vetoOperatorEvidenceRouted = "operator_evidence_routed"
	// vetoFixupPassNoChanges: the fix-up pass that routed the concern recorded
	// fixup_no_changes. Nothing landed, so nothing can have been fixed.
	vetoFixupPassNoChanges = "fixup_pass_no_changes"
	// vetoEvidenceLookupFailed: the audit reads backing the two evidence arms
	// failed, so the confirm would be applied on UNKNOWN evidence. Fail closed:
	// a wrongly-vetoed concern stays open and costs one operator waive, while a
	// wrongly-applied confirm is the silent false-GREEN this issue reports.
	vetoEvidenceLookupFailed = "evidence_lookup_failed"
	// vetoServerCheckRequiresHuman (E80.3 / #3760), evaluated FIRST: the
	// concern was synthesized by a server check (provenance server_check), not
	// raised by a reviewer, so no reviewer verdict — confirm, supersede or the
	// clean-round auto-close — may retire it. Only a human waive or defer
	// clears it (refuseNonHumanServerCheckClear).
	vetoServerCheckRequiresHuman = "server_check_requires_human"
)

// vetoReopenWithoutNamedConcern refuses a `reopened` resolution the verdict
// does not substantiate (#3319): the verdict is `reject`, it raises no concern
// of its own, and THIS resolution's own note is blank. Unlike the four reasons
// above — which are decided from ROUND-LEVEL evidence against a `confirmed`
// resolution — this one is decided PER RESOLUTION from the resolution's OWN
// note, via planreview.RejectSubstantiatesResolution. A sibling resolution's
// note is evidence for that sibling; the verdict-level aggregate
// (planreview.RejectNamesNoConcern) is for the display advisory ONLY and must
// never be consulted here.
const vetoReopenWithoutNamedConcern = "reopen_without_named_concern"

// roundReviewVerdict is one buffered reviewer verdict from a single implement-
// review round (E48.103 / #2551), captured under the SAME append-gated posture
// the inline application had: it is buffered only when the implement_reviewed
// append returned a sequence.
type roundReviewVerdict struct {
	model string
	// role is the reviewer_role the verdict's concerns were persisted under (a
	// persona name or concern.ReviewerRoleStandard; E55.10 / #3755). With
	// model it forms the reviewer's veto identity (reviewerIdentity), so a
	// persona sharing the standard reviewer's model is a DIFFERENT reviewer.
	// A legacy literal leaving it "" normalizes to standard.
	role           string
	verdict        planreview.Verdict
	resolutions    []planreview.ConcernResolution
	reviewSequence int64
	// review is the FULL decoded verdict, added additively for #3319: the
	// per-resolution reopen-substantiation predicate needs the verdict's
	// Concerns as well as its Verdict, which the projections above do not
	// carry. The pre-existing `verdict`/`resolutions` projections are kept
	// unchanged for their existing consumers, and the field is purely additive
	// because out-of-scope keyed literals (implement_review_test.go) construct
	// this struct — do NOT rename or remove a field. A legacy literal leaves
	// `review` zero-valued (Verdict ""), so RejectSubstantiatesResolution
	// returns true and the #3319 arm is inert for it.
	review planreview.ReviewVerdict
}

// resolutionVetoContext is the round-level evidence a `confirmed` resolution is
// checked against. Built ONCE per round, before any resolution is applied.
type resolutionVetoContext struct {
	// rejectedBy is the set of reviewer identities that returned `reject` in
	// this round, keyed by the model string persistReviewConcernsAs stamps on a
	// concern row's ReviewerModel AND the normalized reviewer_role it stamps on
	// ReviewerRole (E55.10 / #3755) — model alone conflated a persona with the
	// standard reviewer sharing its model.
	rejectedBy map[reviewerIdentity]bool
	// operatorEvidenced is the set of concern ids (string form) routed by ANY
	// same-stage stage_fixup_triggered entry carrying operator_evidence.
	operatorEvidenced map[string]bool
	// noChangePass is the set of concern ids whose NEWEST same-stage routing
	// trigger was followed by fixup_no_changes with no intervening fixup_pushed.
	noChangePass map[string]bool
	// lookupFailed records that the audit reads behind operatorEvidenced /
	// noChangePass could not be completed, so every `confirmed` in this round
	// is vetoed rather than applied on unknown evidence.
	lookupFailed bool
}

// concernResolutionVetoedPayload is the audit payload for one vetoed
// resolution. Decoded back by the gate view to enrich the dispute it derives
// from the durable rows.
type concernResolutionVetoedPayload struct {
	ConcernID               string `json:"concern_id"`
	Resolution              string `json:"resolution"`
	VetoReason              string `json:"veto_reason"`
	ConfirmingReviewerModel string `json:"confirming_reviewer_model,omitempty"`
	RaisingReviewerModel    string `json:"raising_reviewer_model,omitempty"`
	// ConfirmingReviewerRole / RaisingReviewerRole name the reviewer_role
	// half of each identity (E55.10 / #3755): a persona name or standard.
	// omitempty: absent on the auto-close path (no confirming reviewer).
	ConfirmingReviewerRole string `json:"confirming_reviewer_role,omitempty"`
	RaisingReviewerRole    string `json:"raising_reviewer_role,omitempty"`
	ConcernSeverity        string `json:"concern_severity,omitempty"`
	ConcernCategory        string `json:"concern_category,omitempty"`
	Note                   string `json:"note,omitempty"`
	ReviewSequence         int64  `json:"review_sequence"`
	OriginReviewSequence   int64  `json:"origin_review_sequence"`
}

// concernAutoClosedCategory is the audit-log category for a routed concern
// CLOSED by a clean re-review round that said nothing about it (E45.84 /
// #3619). Like concernResolutionVetoedCategory it is an INTERNAL, advisory
// audit kind — it posts no issue comment and adds no Notifier method, so it is
// NOT an issue-comment surface. It records WHY a row reached `addressed` with
// no reviewer resolution behind it, so an operator reading the settled ledger
// can tell an auto-close from a reviewer `confirmed` without a hand diff.
const concernAutoClosedCategory = "concern_auto_closed"

// autoCloseBasisCleanReReview is the single Basis value concernAutoClosedPayload
// carries today. It is a named constant rather than an inline literal so a
// future second basis is a visibly additive change to the ledger vocabulary.
const autoCloseBasisCleanReReview = "clean_re_review_round"

// concernAutoClosedPayload is the audit payload for one auto-closed concern.
type concernAutoClosedPayload struct {
	ConcernID              string   `json:"concern_id"`
	Severity               string   `json:"severity,omitempty"`
	Category               string   `json:"category,omitempty"`
	RaisingReviewerModel   string   `json:"raising_reviewer_model,omitempty"`
	OriginReviewSequence   int64    `json:"origin_review_sequence"`
	ClosingReviewSequences []int64  `json:"closing_review_sequences"`
	ClosingReviewerModels  []string `json:"closing_reviewer_models"`
	ReviewedHeadSHA        string   `json:"reviewed_head_sha,omitempty"`
	Basis                  string   `json:"basis"`
}

// autoCloseUnjudgedRoutedConcerns closes the routed concerns a COMPLETE,
// UNANIMOUSLY non-reject implement-review round re-judged and said nothing
// about (E45.84 / #3619). Before this pass the ONLY writer of
// concern.StateAddressed was applyConcernResolutions, which needs a reviewer to
// emit an explicit `confirmed` entry — so a reviewer that approves the post-
// fix-up tree without emitting one left the routed concern in
// addressed_pending forever (the run f199dcf1 shape: five reviewer concerns
// fixed by four fix-up passes and still raised at the gate).
//
// It is deliberately a SEPARATE function rather than a new parameter on
// applyRoundConcernResolutions: that function has many keyed call sites across
// the test files, and widening its signature would churn every one of them
// while mixing two distinct decisions into one body.
//
// It derives closure EXCLUSIVELY from the round's own verdicts plus the
// EXISTING resolutionVetoContext evidence, so the issue's item 3 (never close
// on the fix-up's own say-so) holds: a pass that pushed nothing, an
// operator-evidenced routing, or a failed evidence lookup each REFUSE the
// auto-close exactly as they already refuse a reviewer `confirmed`.
//
// dispatchedInvocations is len(invocations) from the caller's loop — the
// round-completeness denominator. `round` gains exactly one entry per
// invocation that produced a buffered verdict, and the loop skips the append
// on a reviewer error, on an append failure (no sequence) and on a
// retry-superseded verdict — the three cases where the round is NOT a complete
// judgment of the new tree.
func (s *Server) autoCloseUnjudgedRoutedConcerns(ctx context.Context, runID, stageID uuid.UUID, round []roundReviewVerdict, dispatchedInvocations int, reviewedHeadSHA string) {
	warn := func(reason string, attrs ...slog.Attr) {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "concern auto-close: "+reason,
			append([]slog.Attr{
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
			}, attrs...)...)
	}
	if s.cfg.ConcernRepo == nil || len(round) == 0 {
		return
	}
	// (b) ROUND INCOMPLETE — some dispatched reviewer invocation failed, timed
	// out, had its append fail, or was dropped as retry-superseded. A partial
	// round is not a complete judgment of the new tree.
	if len(round) != dispatchedInvocations {
		warn("round incomplete — not every dispatched reviewer produced a buffered verdict; closing nothing",
			slog.Int("buffered_verdicts", len(round)),
			slog.Int("dispatched_invocations", dispatchedInvocations),
		)
		return
	}
	// (c) ROUND NOT CLEAN — any reject in the round means the tree was not
	// approved, so silence about a routed concern is not evidence it was fixed.
	for _, rv := range round {
		if rv.verdict == planreview.VerdictReject {
			warn("round carries a reject verdict; closing nothing", slog.String("rejecting_model", rv.model))
			return
		}
	}

	// The round's exclusion sets, built IN MEMORY from the buffered verdicts
	// before the store is touched.
	//
	// judgedIDs records every res.ID VERBATIM and BEFORE any UUID parse, so a
	// malformed, unknown or vetoed entry still excludes its concern: an
	// EXPLICIT reviewer judgment, applied or refused, always wins over this
	// implicit close — which is what keeps the E48.103 / #2551 veto
	// unbypassable by this path.
	judgedIDs := map[string]bool{}
	// reRaisedIDs: a fresh concern whose settled_ref names the routed id IS the
	// round re-raising it.
	reRaisedIDs := map[string]bool{}
	var minReviewSequence int64
	closingModels := make([]string, 0, len(round))
	closingSequences := make([]int64, 0, len(round))
	for i, rv := range round {
		for _, res := range rv.resolutions {
			judgedIDs[res.ID] = true
		}
		for _, c := range rv.review.Concerns {
			if ref := strings.TrimSpace(c.SettledRef); ref != "" {
				reRaisedIDs[ref] = true
			}
		}
		if i == 0 || rv.reviewSequence < minReviewSequence {
			minReviewSequence = rv.reviewSequence
		}
		closingModels = append(closingModels, rv.model)
		closingSequences = append(closingSequences, rv.reviewSequence)
	}

	// Same best-effort posture as priorConcernsForReview: a list error
	// WARN-logs and closes nothing.
	rows, lerr := s.cfg.ConcernRepo.ListByRun(ctx, runID)
	if lerr != nil {
		warn("listing the run's concerns failed; closing nothing", slog.String("error", lerr.Error()))
		return
	}
	var candidates []*concern.Concern
	for _, row := range rows {
		if row == nil {
			continue
		}
		// The same ownership triple applyConcernResolutions enforces.
		if row.RunID != runID || row.StageID != stageID || row.StageKind != concern.StageKindImplement {
			continue
		}
		// EXACTLY addressed_pending — the routed marker. A `raised` row was
		// never routed to the agent and a `reopened` row was routed and then
		// re-raised; a clean round is evidence neither was fixed, and closing
		// them is the over-reach the issue's item 3 warns about.
		if row.State != concern.StateAddressedPending {
			continue
		}
		// A row minted by THIS round cannot be closed by it. Sequence
		// comparison only, never a wall-clock or UpdatedAt comparison: the rows
		// are stamped by Postgres now() while this loop runs in the Go process,
		// and the skew between those clock domains is unbounded (AGENTS.md).
		if row.OriginReviewSequence >= minReviewSequence {
			continue
		}
		id := row.ID.String()
		if judgedIDs[id] || reRaisedIDs[id] {
			continue
		}
		candidates = append(candidates, row)
	}
	if len(candidates) == 0 {
		return
	}

	// Build the round's veto evidence ONCE, reusing the existing derivation
	// rather than forking it. The confirming identity is deliberately the zero
	// reviewerIdentity — there is no confirming reviewer on this path, and the V1
	// raiser-rejected-same-round arm is already subsumed by the reject guard
	// above (a clean round populates no rejectedBy entries). The three arms
	// that DO bite here are the ones the issue's item 3 demands.
	vc := s.buildResolutionVetoContext(ctx, runID, stageID, round)
	reason := autoCloseReason(closingSequences, closingModels, reviewedHeadSHA)
	for _, row := range candidates {
		if veto := vc.vetoReason(row, reviewerIdentity{}); veto != "" {
			warn("auto-close refused: "+veto,
				slog.String("concern_id", row.ID.String()),
			)
			s.appendConcernResolutionVetoed(ctx, runID, stageID, concernResolutionVetoedPayload{
				ConcernID:            row.ID.String(),
				Resolution:           "auto_close",
				VetoReason:           veto,
				RaisingReviewerModel: derefStr(row.ReviewerModel),
				ConcernSeverity:      row.Severity,
				ConcernCategory:      row.Category,
				ReviewSequence:       minReviewSequence,
				OriginReviewSequence: row.OriginReviewSequence,
			})
			continue
		}
		// addressed_pending -> addressed is an EXISTING edge in
		// concern.validTransitions, so no new state and no migration. Per-row
		// failures (including an InvalidTransitionError from a row that changed
		// state under us) WARN-log and continue, mirroring
		// applyConcernResolutions' best-effort posture. A system writer's close:
		// outcome fixed, no judgement column touched (E94.2 / #4693).
		if _, aerr := s.cfg.ConcernRepo.ApplyDisposition(ctx, row.ID, concern.StateAddressed, reason, concern.Disposition{Outcome: concern.OutcomeFixed}); aerr != nil {
			warn("apply resolution failed",
				slog.String("concern_id", row.ID.String()),
				slog.String("error", aerr.Error()),
			)
			continue
		}
		s.appendConcernAutoClosed(ctx, runID, stageID, concernAutoClosedPayload{
			ConcernID:              row.ID.String(),
			Severity:               row.Severity,
			Category:               row.Category,
			RaisingReviewerModel:   derefStr(row.ReviewerModel),
			OriginReviewSequence:   row.OriginReviewSequence,
			ClosingReviewSequences: closingSequences,
			ClosingReviewerModels:  closingModels,
			ReviewedHeadSHA:        reviewedHeadSHA,
			Basis:                  autoCloseBasisCleanReReview,
		})
	}
}

// autoCloseReason renders the operator-visible state_reason an auto-close
// writes: the basis, the closing round's reviewer models and review sequences,
// and — only when the round carried one — the byte-identical
// " [verified at <sha>]" suffix applyConcernResolutions appends for a confirm
// (#2884), so the two closing paths speak ONE provenance vocabulary.
func autoCloseReason(sequences []int64, models []string, reviewedHeadSHA string) string {
	seqs := make([]string, 0, len(sequences))
	for _, sq := range sequences {
		seqs = append(seqs, strconv.FormatInt(sq, 10))
	}
	named := make([]string, 0, len(models))
	for _, m := range models {
		if strings.TrimSpace(m) == "" {
			named = append(named, "(unnamed reviewer)")
			continue
		}
		named = append(named, m)
	}
	reason := "auto-closed (" + autoCloseBasisCleanReReview + "): the re-review round at review sequence(s) " +
		strings.Join(seqs, ", ") + " (" + strings.Join(named, ", ") +
		") judged the post-fix-up tree without rejecting and raised nothing about this concern"
	if reviewedHeadSHA != "" {
		reason += " [verified at " + reviewedHeadSHA + "]"
	}
	return reason
}

// appendConcernAutoClosed records one auto-closed concern. BEST-EFFORT by
// design, exactly as appendConcernResolutionVetoed is: the closure stands
// whether or not the append lands, and the durable concern row (not this entry)
// is the authority on the row's state — so a failed append costs the operator
// the closure's DETAIL, never the closure itself.
func (s *Server) appendConcernAutoClosed(ctx context.Context, runID, stageID uuid.UUID, p concernAutoClosedPayload) {
	if s.cfg.AuditRepo == nil {
		return
	}
	systemKind := audit.ActorKind("system")
	payload, _ := json.Marshal(p)
	if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  concernAutoClosedCategory,
		ActorKind: &systemKind,
		Payload:   payload,
	}); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "concern auto-close: audit append failed — the closure still stands",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("concern_id", p.ConcernID),
			slog.String("error", err.Error()),
		)
	}
}

// applyRoundConcernResolutions applies ONE implement-review round's buffered
// delta-verification resolutions (E48.103 / #2551), after every reviewer in the
// round has spoken. It builds the round's veto context once, then replays the
// buffered verdicts IN LOOP ORDER through applyConcernResolutions — so the
// REOPEN-WINS ordering semantics the state machine encodes are unchanged and
// the only behavioural difference from the previous inline application is that
// a `confirmed` can now be refused by the veto. reviewedHeadSHA is the head the
// round's reviewers read (#2884): it is stamped onto a `confirmed` resolution's
// state_reason so a future PR-head divergence is visible in the ledger.
func (s *Server) applyRoundConcernResolutions(ctx context.Context, runID, stageID uuid.UUID, round []roundReviewVerdict, reviewedHeadSHA string) {
	if s.cfg.ConcernRepo == nil || len(round) == 0 {
		return
	}
	vc := s.buildResolutionVetoContext(ctx, runID, stageID, round)
	for _, rv := range round {
		s.applyConcernResolutions(ctx, runID, stageID, rv, vc, reviewedHeadSHA)
	}
}

// buildResolutionVetoContext assembles the round's veto evidence: the set of
// models that rejected (in-memory, from the buffered verdicts) plus the two
// audit-derived concern sets. The audit reads FAIL CLOSED — a nil repo, a list
// error, or a malformed payload sets lookupFailed, which vetoes every
// `confirmed` in the round rather than applying it on unknown evidence.
func (s *Server) buildResolutionVetoContext(ctx context.Context, runID, stageID uuid.UUID, round []roundReviewVerdict) resolutionVetoContext {
	vc := resolutionVetoContext{
		rejectedBy:        make(map[reviewerIdentity]bool, len(round)),
		operatorEvidenced: map[string]bool{},
		noChangePass:      map[string]bool{},
	}
	for _, rv := range round {
		if rv.model != "" && rv.verdict == planreview.VerdictReject {
			vc.rejectedBy[newReviewerIdentity(rv.model, rv.role)] = true
		}
	}
	if s.cfg.AuditRepo == nil {
		vc.lookupFailed = true
		return vc
	}
	failClosed := func(category string, err error) resolutionVetoContext {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "concern resolutions: veto evidence lookup failed — confirms will be vetoed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("category", category),
			slog.String("error", err.Error()),
		)
		vc.lookupFailed = true
		return vc
	}

	triggers, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryStageFixupTriggered)
	if err != nil {
		return failClosed(CategoryStageFixupTriggered, err)
	}
	// newestTrigger holds each concern's LATEST same-stage routing sequence —
	// the pass whose outcome decides the no-change arm.
	newestTrigger := map[string]int64{}
	for _, e := range triggers {
		if !sameStage(e.StageID, &stageID) {
			continue
		}
		var p struct {
			ConcernIDs       []string `json:"concern_ids"`
			OperatorEvidence string   `json:"operator_evidence"`
		}
		if uerr := json.Unmarshal(e.Payload, &p); uerr != nil {
			return failClosed(CategoryStageFixupTriggered, uerr)
		}
		for _, cid := range p.ConcernIDs {
			if strings.TrimSpace(p.OperatorEvidence) != "" {
				vc.operatorEvidenced[cid] = true
			}
			if seq, ok := newestTrigger[cid]; !ok || e.Sequence > seq {
				newestTrigger[cid] = e.Sequence
			}
		}
	}

	// Outcome entries for this stage, so each concern's newest routing pass can
	// be resolved to the EARLIEST following outcome (pushed beats no_changes
	// only by being earlier — an intervening push means something landed).
	type outcome struct {
		sequence int64
		pushed   bool
	}
	var outcomes []outcome
	for _, cat := range []string{"fixup_pushed", "fixup_no_changes"} {
		entries, oerr := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, cat)
		if oerr != nil {
			return failClosed(cat, oerr)
		}
		for _, e := range entries {
			if !sameStage(e.StageID, &stageID) {
				continue
			}
			outcomes = append(outcomes, outcome{sequence: e.Sequence, pushed: cat == "fixup_pushed"})
		}
	}
	// found==false — the newest routing trigger has NO following outcome entry —
	// leaves the concern un-vetoed by THIS arm. The assumption that makes that
	// safe is ordering: a re-review round only runs after the fix-up pass
	// terminalizes, so by the time this derivation reads the audit the pass's
	// fixup_pushed / fixup_no_changes has landed. The one way to observe
	// found==false in a real round is a best-effort outcome append that failed,
	// which is an audit-durability defect, not a fix-up that landed nothing —
	// and vetoing on it would refuse confirms for a pass that DID push, with no
	// later entry to clear the veto and only an operator waive to close the
	// concern. So the un-vetoed reading is deliberate; the arm fires on positive
	// evidence of a no-change pass, never on the absence of evidence.
	// Pinned by TestImplementReviewRound_V3_NoOutcomeYet_ConfirmApplies.
	for cid, seq := range newestTrigger {
		var best outcome
		found := false
		for _, o := range outcomes {
			if o.sequence <= seq {
				continue
			}
			if !found || o.sequence < best.sequence {
				best = o
				found = true
			}
		}
		if found && !best.pushed {
			vc.noChangePass[cid] = true
		}
	}
	return vc
}

// vetoReason returns the veto that refuses a `confirmed` resolution on this
// concern row, or "" when the confirm may be applied. The arms are evaluated in
// a fixed order so a concern matching several reports the most specific one.
//
// V1 never fires when the CONFIRMING reviewer is the one that RAISED the
// concern: that reviewer IS the authority the veto exists to respect, so it may
// confirm its own finding even while rejecting the pass overall. Identity is
// model + normalized reviewer_role (E55.10 / #3755): a persona on the raising
// standard reviewer's model is NOT the raiser. The auto-close path passes the
// zero identity (no confirming reviewer).
func (vc resolutionVetoContext) vetoReason(row *concern.Concern, confirming reviewerIdentity) string {
	if row.IsServerCheck() {
		return vetoServerCheckRequiresHuman
	}
	raiser := rowReviewerIdentity(row)
	if raiser.model != "" && raiser != confirming && vc.rejectedBy[raiser] {
		return vetoRaiserRejectedSameRound
	}
	id := row.ID.String()
	if vc.operatorEvidenced[id] {
		return vetoOperatorEvidenceRouted
	}
	if vc.noChangePass[id] {
		return vetoFixupPassNoChanges
	}
	if vc.lookupFailed {
		return vetoEvidenceLookupFailed
	}
	return ""
}

// appendConcernResolutionVetoed records one refused resolution. BEST-EFFORT by
// design: the veto stands whether or not the append lands, and the gate view
// derives the dispute from the durable concern row rather than from this entry,
// so a failed append costs the operator the veto's DETAIL, never the dispute
// itself (the alternative — refusing the veto because bookkeeping failed —
// would retire a disputed concern, which is strictly worse).
func (s *Server) appendConcernResolutionVetoed(ctx context.Context, runID, stageID uuid.UUID, p concernResolutionVetoedPayload) {
	if s.cfg.AuditRepo == nil {
		return
	}
	systemKind := audit.ActorKind("system")
	payload, _ := json.Marshal(p)
	if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  concernResolutionVetoedCategory,
		ActorKind: &systemKind,
		Payload:   payload,
	}); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "concern resolutions: veto audit append failed — the veto still stands",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("concern_id", p.ConcernID),
			slog.String("veto_reason", p.VetoReason),
			slog.String("error", err.Error()),
		)
	}
}

// applyConcernResolutions applies one reviewer's delta-verification
// resolutions (#984) to the durable concern store: confirmed →
// addressed, reopened → reopened, superseded → superseded, via
// ApplyResolution's state-machine validation. Every malformed or
// inapplicable entry — unparseable UUID, unknown ID, a concern from a
// different run/stage or a plan stage, an unknown resolution string, or
// an InvalidTransitionError — is WARN-logged and skipped, with valid
// sibling entries still applied: a sloppy reviewer can never wedge the
// gate, and the store stays the best-effort derived index #982
// established (the audit payload already carries the resolutions
// authoritatively). REOPEN WINS over confirm needs no reconciliation
// pass here: the state machine encodes it order-independently
// (addressed → reopened is a valid edge; reopened → addressed is
// absent and surfaces as the warn-logged InvalidTransitionError).
//
// A `confirmed` resolution is additionally checked against the ROUND's veto
// context (E48.103 / #2551) before it is applied: a confirm the evidence
// contradicts leaves the concern in its current OPEN state with its
// state_reason intact and records a concern_resolution_vetoed entry instead.
//
// A `reopened` resolution is additionally checked against the PER-RESOLUTION
// substantiation predicate (#3319): a reopen carrying no note of its own, on a
// `reject` verdict that raises no concern of its own, is REFUSED the same way —
// state and state_reason untouched, one concern_resolution_vetoed entry with
// reason reopen_without_named_concern. `superseded` is never vetoed, and
// sibling resolutions in the SAME verdict still apply normally.
func (s *Server) applyConcernResolutions(ctx context.Context, runID, stageID uuid.UUID, rv roundReviewVerdict, vc resolutionVetoContext, reviewedHeadSHA string) {
	resolutions := rv.resolutions
	if s.cfg.ConcernRepo == nil || len(resolutions) == 0 {
		return
	}
	warn := func(res planreview.ConcernResolution, reason string) {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "concern resolutions: skipping entry",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("concern_id", res.ID),
			slog.String("resolution", res.Resolution),
			slog.String("reason", reason),
		)
	}
	for _, res := range resolutions {
		cid, perr := uuid.Parse(res.ID)
		if perr != nil {
			warn(res, "id is not a valid UUID: "+perr.Error())
			continue
		}
		var to concern.State
		switch res.Resolution {
		case "confirmed":
			to = concern.StateAddressed
		case "reopened":
			to = concern.StateReopened
		case "superseded":
			to = concern.StateSuperseded
		default:
			warn(res, "unknown resolution (want confirmed|reopened|superseded)")
			continue
		}
		rows, gerr := s.cfg.ConcernRepo.GetByIDs(ctx, []uuid.UUID{cid})
		if gerr != nil {
			warn(res, "get concern failed: "+gerr.Error())
			continue
		}
		row := rows[0]
		if row.RunID != runID || row.StageID != stageID || row.StageKind != concern.StageKindImplement {
			// A reviewer can never touch another run's, another stage's,
			// or a plan-stage concern through this path.
			warn(res, "concern belongs to a different run/stage or is not an implement-stage concern")
			continue
		}
		// Round-level veto (E48.103 / #2551), for `confirmed` ONLY: a confirm
		// the round's evidence contradicts is REFUSED — the concern keeps its
		// current open state and state_reason, and the refusal is recorded.
		// A server_check row (E80.3 / #3760) additionally refuses a reviewer
		// `superseded`, which would otherwise close it with no human decision;
		// vetoReason's first arm names it for that row whatever the resolution.
		if to == concern.StateAddressed || (to == concern.StateSuperseded && row.IsServerCheck()) {
			if reason := vc.vetoReason(row, newReviewerIdentity(rv.model, rv.role)); reason != "" {
				warn(res, res.Resolution+" resolution vetoed: "+reason)
				s.appendConcernResolutionVetoed(ctx, runID, stageID, concernResolutionVetoedPayload{
					ConcernID:               cid.String(),
					Resolution:              res.Resolution,
					VetoReason:              reason,
					ConfirmingReviewerModel: rv.model,
					RaisingReviewerModel:    derefStr(row.ReviewerModel),
					ConfirmingReviewerRole:  concern.NormalizedReviewerRole(rv.role),
					RaisingReviewerRole:     concern.NormalizedReviewerRole(row.ReviewerRole),
					ConcernSeverity:         row.Severity,
					ConcernCategory:         row.Category,
					Note:                    res.Note,
					ReviewSequence:          rv.reviewSequence,
					OriginReviewSequence:    row.OriginReviewSequence,
				})
				continue
			}
		}
		// Per-resolution reopen veto (#3319), for `reopened` ONLY: a reopen the
		// verdict does not substantiate FOR THIS CONCERN is REFUSED — the
		// concern keeps its current state AND state_reason (the ledger is left
		// unchanged, which is the issue's done-means) and the refusal is
		// recorded. This asks the PER-RESOLUTION question: only THIS
		// resolution's own note may substantiate it. The verdict-level
		// planreview.RejectNamesNoConcern is for the display advisory stamped
		// on the payload above and must NOT be consulted here — on a verdict
		// mixing a noted `confirmed` for concern A with a blank-note `reopened`
		// for concern B it is false, so a veto keyed on it would apply B's
		// unsubstantiated reopen using A's evidence.
		if to == concern.StateReopened && !planreview.RejectSubstantiatesResolution(rv.review, res) {
			warn(res, "reopened resolution vetoed: "+vetoReopenWithoutNamedConcern)
			s.appendConcernResolutionVetoed(ctx, runID, stageID, concernResolutionVetoedPayload{
				ConcernID:               cid.String(),
				Resolution:              res.Resolution,
				VetoReason:              vetoReopenWithoutNamedConcern,
				ConfirmingReviewerModel: rv.model,
				RaisingReviewerModel:    derefStr(row.ReviewerModel),
				ConcernSeverity:         row.Severity,
				ConcernCategory:         row.Category,
				Note:                    res.Note,
				ReviewSequence:          rv.reviewSequence,
				OriginReviewSequence:    row.OriginReviewSequence,
			})
			continue
		}
		// Ledger provenance (#2884): for a `confirmed` resolution — THIS
		// function's only writer of StateAddressed (since E45.84 / #3619 the
		// clean-round auto-close is a second writer, and it stamps the head
		// through autoCloseReason so both paths speak one vocabulary) — stamp
		// the reviewed head sha into the
		// state_reason so a future divergence between what the confirming review
		// read and the PR head is visible in the ledger instead of requiring a
		// hand diff. Passed through byte-identical when the head is empty, and
		// never applied to `reopened`/`superseded`.
		note := res.Note
		if to == concern.StateAddressed && reviewedHeadSHA != "" {
			note += " [verified at " + reviewedHeadSHA + "]"
		}
		// A confirm is a SYSTEM writer's close (E94.2 / #4693, ADR-117 D1): it
		// records outcome fixed through ApplyDisposition, which never touches a
		// judgement column. reopened / superseded record no outcome.
		var aerr error
		if to == concern.StateAddressed {
			_, aerr = s.cfg.ConcernRepo.ApplyDisposition(ctx, cid, to, note, concern.Disposition{Outcome: concern.OutcomeFixed})
		} else {
			_, aerr = s.cfg.ConcernRepo.ApplyResolution(ctx, cid, to, note)
		}
		if aerr != nil {
			// InvalidTransitionError lands here — including the
			// confirm-after-reopen case across heterogeneous reviewers,
			// satisfying concern.go's never-silently-swallow contract.
			warn(res, "apply resolution failed: "+aerr.Error())
			continue
		}
	}
}

// persistReviewConcerns records one review verdict's concerns into the
// durable concern store with stable server-minted IDs (#964), stamped
// with the audit sequence AppendChained returned for the *_reviewed
// entry. Shared by the implement-review and plan-review loops.
// Best-effort like the append itself: a nil repo or an insert failure
// warn-logs and never fails the review loop — the audit payload remains
// the authoritative record and this store is a derived index over it.
//
// It RETURNS the minted concern rows (#2066) so the implement-review loop
// can cross-link a confirming review's OWN fresh concerns into the
// condition-claim resolution. The returned set is the concerns that
// actually minted an open row — suppressRelitigation (below) drops
// relitigation-suppressed concerns from the batch BEFORE InsertRaised, so
// this can be a strict subset of `concerns`, which is exactly why it (not
// the raw verdict.Concerns) is the correct fresh-concern source. Every
// early-return / error path returns nil.
// The freeForm argument is the emitting verdict's free_form commentary, the
// recovery source for the blank-note backfill below (#2555).
func (s *Server) persistReviewConcerns(ctx context.Context, runID, stageID uuid.UUID, stageKind, reviewerModel, freeForm string, originSequence int64, concerns []planreview.Concern) []*concern.Concern {
	return s.persistReviewConcernsAs(ctx, runID, stageID, stageKind, reviewerModel, concern.ReviewerRoleStandard, freeForm, originSequence, concerns)
}

// persistReviewConcernsAs is persistReviewConcerns attributing every concern to
// reviewerRole (E55.10 / #3755): the raising invocation's persona name or
// concern.ReviewerRoleStandard, stored verbatim on the row. It also carries
// each concern's ingest markers — quote_unverified and severity_clamped_from —
// onto the row, so the gate view reads what the payload records.
func (s *Server) persistReviewConcernsAs(ctx context.Context, runID, stageID uuid.UUID, stageKind, reviewerModel, reviewerRole, freeForm string, originSequence int64, concerns []planreview.Concern) []*concern.Concern {
	if s.cfg.ConcernRepo == nil || len(concerns) == 0 {
		return nil
	}
	raised := make([]concern.RaisedConcern, 0, len(concerns))
	// Advisory backfill entries accumulate here and are appended only AFTER
	// InsertRaised persists the batch (#2555 fix-up): an entry appended inside
	// the loop would describe a substitution onto a row that a subsequent insert
	// failure never minted, leaving the audit chain disagreeing with derived
	// state — the same ordering slip the suppression path guards against.
	var pendingBackfills []pendingNoteBackfill
	for _, c := range concerns {
		// Re-litigation guard (#1913): a concern re-raising an operator-arbitrated
		// (waived/deferred) settled concern with no new evidence is recorded as a
		// suppression audit entry instead of minted as a fresh open row — that
		// durable open row is what wedges the gate and drives repeat rounds. The
		// reviewer's verdict and its audit payload are recorded unchanged upstream;
		// the guard only stops the OPEN concern row from minting. Every other case
		// (unparsable/unknown ref, a ref to another run/stage or a non-waived/
		// deferred state, non-empty new_evidence, any lookup/append error) falls
		// open to the normal insert below, so a sloppy or absent tag can never
		// suppress a genuine finding and a store outage never wedges the loop.
		if s.suppressRelitigation(ctx, runID, stageID, stageKind, reviewerModel, originSequence, c) {
			continue
		}
		// Blank-note backfill (#2555), applied AFTER the suppression check so a
		// suppressed concern is still suppressed and never backfilled: a concern
		// whose note is empty or whitespace-only holds the merge gate open
		// carrying nothing an operator, a fix-up agent, or a later re-review can
		// act on, and its only disposition is a waive of unknown content. A
		// concern that already carries a note passes through byte-identical.
		note, source, truncated := backfillConcernNote(c.Note, freeForm, stageKind, reviewerModel, originSequence)
		if source != "" {
			// Fail direction is deliberately the INVERSE of suppressRelitigation:
			// that guard requires its audit entry to land before it acts, because
			// falling open there merely inserts a concern. Here, refusing to
			// backfill because an append failed would re-persist the blank row
			// this control exists to prevent, so the backfill applies regardless.
			// The synthesized note IS the durable, operator-visible record of the
			// substitution (it is stored on the row, rendered at every operator
			// surface, and self-describing); the audit entry only improves
			// traceability. An append failure degrades traceability, never silence.
			// The append itself is DEFERRED to after the insert (see below), so
			// the entry is never written for a row that was never minted.
			pendingBackfills = append(pendingBackfills, pendingNoteBackfill{
				concern:   c,
				note:      note,
				source:    source,
				truncated: truncated,
			})
		}
		raised = append(raised, concern.RaisedConcern{
			Severity:       string(c.Severity),
			Category:       c.Category,
			Note:           note,
			SuggestedPatch: c.SuggestedPatch,
			// Carry the reviewer's supporting evidence and re-raise lineage
			// into the durable row (E60.8 / #2353). This is the single point
			// where both were being discarded: the audit payload kept them,
			// but the gate view reads THESE rows, so a well-evidenced concern
			// rendered as a bare assertion.
			NewEvidence: c.NewEvidence,
			SettledRef:  c.SettledRef,
			// Persona ingest markers (E55.10 / #3755).
			QuoteUnverified:     c.QuoteUnverified,
			SeverityClampedFrom: string(c.SeverityClampedFrom),
		})
	}
	if len(raised) == 0 {
		return nil
	}
	minted, err := s.cfg.ConcernRepo.InsertRaised(ctx, concern.InsertRaisedParams{
		RunID:                runID,
		StageID:              stageID,
		StageKind:            stageKind,
		ReviewerModel:        reviewerModel,
		ReviewerRole:         reviewerRole,
		OriginReviewSequence: originSequence,
		Concerns:             raised,
	})
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "review concerns: persist failed — audit payload remains authoritative",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("stage_kind", stageKind),
			slog.String("error", err.Error()),
		)
		return nil
	}
	// The batch is durable — now record the advisory backfill entries. Their
	// fail direction is unchanged: the synthesized note is already on the
	// persisted row, so an append failure here degrades traceability, never
	// silence, and never removes the substitution it failed to describe.
	for _, b := range pendingBackfills {
		if err := s.appendConcernNoteBackfilled(ctx, runID, stageID, reviewerModel, originSequence, b.concern, b.note, b.source, b.truncated); err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "review concerns: append concern_note_backfilled failed — note still backfilled onto the row",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
				slog.String("stage_kind", stageKind),
				slog.String("backfill_source", b.source),
				slog.String("error", err.Error()),
			)
		}
	}
	return minted
}

// pendingNoteBackfill is one blank-note substitution awaiting its advisory
// concern_note_backfilled audit entry (#2555). persistReviewConcerns collects
// these while building the InsertRaised batch and appends them only after that
// insert succeeds, so a partial failure can never leave an audit entry
// describing a substitution onto a concern row that was never minted.
type pendingNoteBackfill struct {
	concern   planreview.Concern
	note      string
	source    string
	truncated bool
}

// suppressRelitigation reports whether the concern c is a no-evidence re-raise of
// an operator-arbitrated (waived/deferred) settled concern that must be
// SUPPRESSED — excluded from the InsertRaised batch and recorded as a
// concern_relitigation_suppressed audit entry instead (#1913). It returns true
// ONLY when every condition holds AND the audit entry lands durably; on ANY
// other outcome it returns false so the caller inserts the concern normally:
//
//   - empty SettledRef, or non-empty NewEvidence → not a suppression candidate;
//   - unparsable SettledRef → a sloppy tag never suppresses a finding;
//   - GetByIDs error / no row (unknown ref, store outage) → fail open (WARN);
//   - a ref to another run/stage/stageKind → fail open;
//   - a ref to a non-waived/deferred state (addressed/superseded/open) → fail
//     open: a genuine regression of an addressed fix must reach the operator,
//     tagged with settled_ref+new_evidence for lineage but RECORDED, not discarded;
//   - the audit append fails → fail open (WARN), so a suppression is never silent.
func (s *Server) suppressRelitigation(ctx context.Context, runID, stageID uuid.UUID, stageKind, reviewerModel string, originSequence int64, c planreview.Concern) bool {
	if c.SettledRef == "" || c.NewEvidence != "" {
		return false
	}
	refID, perr := uuid.Parse(c.SettledRef)
	if perr != nil {
		// A malformed tag can never suppress a genuine finding — fall open.
		return false
	}
	rows, gerr := s.cfg.ConcernRepo.GetByIDs(ctx, []uuid.UUID{refID})
	if gerr != nil || len(rows) == 0 || rows[0] == nil {
		if gerr != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "review concerns: settled_ref lookup failed — inserting concern (fail-open)",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
				slog.String("settled_ref", c.SettledRef),
				slog.String("error", gerr.Error()),
			)
		}
		return false
	}
	row := rows[0]
	if row.RunID != runID || row.StageID != stageID || row.StageKind != stageKind {
		// A reviewer can never suppress via a ref to another run's/stage's concern.
		return false
	}
	if row.State != concern.StateWaived && row.State != concern.StateDeferred {
		// addressed/superseded/open: the insertable-regression path — record it.
		return false
	}
	// Suppression candidate: record the audit entry FIRST. Only when it lands
	// durably do we exclude the concern; an append failure (or a nil AuditRepo)
	// falls open to the normal insert so the suppression is never silent.
	if err := s.appendRelitigationSuppressed(ctx, runID, stageID, reviewerModel, originSequence, c, string(row.State)); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "review concerns: append concern_relitigation_suppressed failed — inserting concern (fail-open)",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("settled_ref", c.SettledRef),
			slog.String("error", err.Error()),
		)
		return false
	}
	return true
}

// appendRelitigationSuppressed writes the concern_relitigation_suppressed audit
// entry for a suppressed re-litigation (#1913). Returns an error (so the caller
// falls open) when the AuditRepo is unconfigured or the chained append fails.
func (s *Server) appendRelitigationSuppressed(ctx context.Context, runID, stageID uuid.UUID, reviewerModel string, originSequence int64, c planreview.Concern, settledState string) error {
	if s.cfg.AuditRepo == nil {
		return errors.New("audit repo not configured")
	}
	payload, _ := json.Marshal(concernRelitigationSuppressedPayload{
		SettledRef:           c.SettledRef,
		SettledState:         settledState,
		Severity:             string(c.Severity),
		Category:             c.Category,
		Note:                 c.Note,
		ReviewerModel:        reviewerModel,
		OriginReviewSequence: originSequence,
	})
	systemKind := audit.ActorKind("system")
	_, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  concernRelitigationSuppressedCategory,
		ActorKind: &systemKind,
		Payload:   payload,
	})
	return err
}

// backfillConcernNote returns the note to persist for one decoded concern, the
// backfill source marker, and whether a free_form recovery was truncated
// (#2555). It is pure — no ctx, no I/O — so every branch is unit-testable.
//
// Three branches:
//
//   - a note carrying anything but whitespace is returned UNCHANGED with an
//     empty source marker (the no-op path: a well-formed concern is never
//     rewritten, and no audit entry is emitted for it);
//   - a blank note WITH free_form prose returns a marked recovery: a leading
//     concern.MissingNoteMarker line stating the note was empty and that the
//     text below is recovered from the review's free_form — explicitly warning
//     that the free_form may cover other findings from the same round, so an
//     operator never mistakes it for this concern's authored note — followed by
//     the free_form, bounded at concernNoteFreeFormMaxBytes;
//   - a blank note with NO free_form returns concern.MissingNotePointer, the
//     same text DisplayNote() synthesizes for a legacy blank row, so the write
//     and read paths render one vocabulary.
//
// The backfill NEVER drops a concern: the observed blank one (run 9bba554d) was
// a genuine medium-severity finding whose note the reviewer simply omitted.
func backfillConcernNote(note, freeForm, stageKind, reviewerModel string, originSequence int64) (string, string, bool) {
	if strings.TrimSpace(note) != "" {
		return note, "", false
	}
	prose := strings.TrimSpace(freeForm)
	if prose == "" {
		return concern.MissingNotePointer(stageKind, reviewerModel, originSequence), backfillSourceNone, false
	}
	body, truncated := truncateFreeFormForNote(prose)
	return fmt.Sprintf("%s The reviewer emitted this concern with an empty note. The text below is recovered from "+
			"the review's free_form commentary, which may cover other findings from the same round — treat it as a "+
			"pointer to substance, not as this concern's authored note. Source: the %s-stage review recorded at audit "+
			"sequence %d.\n\n%s", concern.MissingNoteMarker, strings.TrimSpace(stageKind), originSequence, body),
		backfillSourceFreeForm, truncated
}

// truncateFreeFormForNote bounds recovered free_form prose at
// concernNoteFreeFormMaxBytes, cutting on a rune boundary (backtracking off any
// UTF-8 continuation byte, so the cut never emits U+FFFD) and appending
// concernNoteTruncationMarker. Reports whether it cut.
func truncateFreeFormForNote(s string) (string, bool) {
	if len(s) <= concernNoteFreeFormMaxBytes {
		return s, false
	}
	cut := concernNoteFreeFormMaxBytes - len(concernNoteTruncationMarker)
	if cut < 0 {
		cut = 0
	}
	for cut > 0 && s[cut]&0xC0 == 0x80 {
		cut--
	}
	return s[:cut] + concernNoteTruncationMarker, true
}

// appendConcernNoteBackfilled writes the concern_note_backfilled advisory audit
// entry for one backfilled concern (#2555). It returns an error when the
// AuditRepo is unconfigured or the chained append fails; the caller WARN-logs
// and applies the backfill anyway (see the fail-direction comment there).
func (s *Server) appendConcernNoteBackfilled(ctx context.Context, runID, stageID uuid.UUID, reviewerModel string, originSequence int64, c planreview.Concern, note, source string, truncated bool) error {
	if s.cfg.AuditRepo == nil {
		return errors.New("audit repo not configured")
	}
	payload, _ := json.Marshal(concernNoteBackfilledPayload{
		Source:               source,
		Severity:             string(c.Severity),
		Category:             c.Category,
		Note:                 note,
		FreeFormTruncated:    truncated,
		ReviewerModel:        reviewerModel,
		OriginReviewSequence: originSequence,
	})
	systemKind := audit.ActorKind("system")
	_, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  concernNoteBackfilledCategory,
		ActorKind: &systemKind,
		Payload:   payload,
	})
	return err
}

// renderDiffForReview formats a policy.Diff (per-file path + git status)
// into the changed-files summary the implement_review prompt embeds. The
// reviewer compares this list against the plan's scope.files to flag
// drift. Status letters mirror `git diff --name-status` (A/M/D/R/C).
//
// An R/C row carrying a rename/copy SOURCE (OldPath) renders as
// `- R <old> -> <new>` so the changed-file list the reviewer reads no
// longer hides the source path (#2398). Rows without an OldPath — every
// ordinary change and any legacy/consolidated R row with no source —
// render byte-identically to before this field existed, so a diff with no
// renames produces the exact same text (prompt-hash replay stability).
func renderDiffForReview(diff policy.Diff) string {
	var b strings.Builder
	for _, f := range diff.ChangedFiles {
		if f.OldPath != "" {
			fmt.Fprintf(&b, "- %s %s -> %s\n", f.Status, f.OldPath, f.Path)
		} else {
			fmt.Fprintf(&b, "- %s %s\n", f.Status, f.Path)
		}
	}
	return b.String()
}

// reviewDiffTruncation is the derived truncation summary for the diff an
// implement-review round reviewed (#2875), shared by the prompt notice, the
// operator audit entry, and the gate-view distillation so those surfaces can
// never disagree. OmittedFiles is the COMPLETE, uncapped list (each rendered
// "<path> (<why>)"); consumers cap it themselves for the prompt.
type reviewDiffTruncation struct {
	Reason           string
	BestEffort       bool // forge-capped inventory; the omitted set may itself be incomplete
	ChangedFileCount int
	OmittedFiles     []string
}

// deriveReviewDiffTruncation summarizes a reviewed diff's truncation, returning
// ok=false when the diff was not truncated (the byte-identical no-op path). The
// reason is fail-closed and never blank (#2875 condition 1): a forge
// TruncationReason rides through verbatim and marks the summary best-effort; an
// EMPTY reason on a truncated diff is the runner path, filled with
// runnerPatchCapTruncationReason. It is derived from the SAME diff the round
// reviewed (the fix-up delta on a delta re-review, else the full diff), so the
// prompt and the audit can never describe a different diff (condition 2).
func deriveReviewDiffTruncation(diff policy.Diff) (reviewDiffTruncation, bool) {
	if !diff.PatchTruncated {
		return reviewDiffTruncation{}, false
	}
	reason := diff.PatchTruncationReason
	bestEffort := false
	if reason == "" {
		reason = runnerPatchCapTruncationReason
	} else {
		// A forge TruncationReason means the changed-file inventory came from the
		// compare API and is itself subject to GitHub's file cap, so the derived
		// list cannot be presented as authoritative (condition 4).
		bestEffort = true
	}
	return reviewDiffTruncation{
		Reason:           reason,
		BestEffort:       bestEffort,
		ChangedFileCount: len(diff.ChangedFiles),
		OmittedFiles:     truncatedPatchOmittedFiles(diff),
	}, true
}

// truncatedPatchOmittedFiles derives WHICH changed files the truncation hid,
// classifying each ChangedFiles path against the surviving patch text (#2875).
// ChangedFiles is the complete `git diff --name-status` inventory — NEVER
// truncated, only the hunk text is (runner/internal/gitdiff runs --name-status
// and the patch as two separate git invocations) — so it is the authority for
// what changed.
//
// A path is VISIBLE only when the patch carries a `diff --git ... b/<path>`
// header line for it AND that header is not the LAST surviving header (the last
// file is where the cap landed, so its tail may be missing). Every other path —
// no header found, or the final cut header — is reported OMITTED. Two why-shapes
// are distinguished: "no hunks shown" (no header) and "may be cut — its tail may
// be missing" (the final header; said conservatively per condition 6, because a
// cap landing exactly on a file boundary leaves that file complete).
//
// Identification is deliberately FAIL-CLOSED and OVER-REPORTING (conditions 5,
// 6): the match is ANCHORED on the full `diff --git ` line ending in ` b/<path>`
// so one changed path being a prefix/suffix of another (foo.go vs bar/foo.go,
// foo.go vs foo.go.bak) can never mark an omitted file visible — the under-report
// direction that recreates the false-HIGH bug this exists to prevent. Git
// C-quotes a header path containing a quote, backslash, control byte or
// non-ASCII byte, so such a path's exact line never appears and it is classified
// OMITTED rather than assumed visible (an over-reported file costs one file read;
// an under-reported one is the bug). The returned list is COMPLETE (uncapped);
// callers cap it for the prompt.
func truncatedPatchOmittedFiles(diff policy.Diff) []string {
	if !diff.PatchTruncated || len(diff.ChangedFiles) == 0 {
		return nil
	}
	// Rendered FROM the plain-path classifier (ADR-117 A1.7) so the decorated
	// audit/prompt list and the reviewed_head path sets can never disagree. A
	// path's class depends only on the path, so membership lookup in
	// ChangedFiles order reproduces the pre-A1.7 output byte for byte.
	_, partial, omitted := classifyTruncatedPatchFiles(diff)
	partialSet := make(map[string]bool, len(partial))
	for _, p := range partial {
		partialSet[p] = true
	}
	omittedSet := make(map[string]bool, len(omitted))
	for _, p := range omitted {
		omittedSet[p] = true
	}
	var out []string
	for _, f := range diff.ChangedFiles {
		switch {
		case omittedSet[f.Path]:
			out = append(out, f.Path+" (no hunks shown)")
		case partialSet[f.Path]:
			out = append(out, f.Path+" (may be cut — its tail may be missing)")
		default:
			// Header present and not the last one — fully visible; not reported.
		}
	}
	return out
}

// classifyTruncatedPatchFiles is truncatedPatchOmittedFiles' classification as
// PLAIN repo-relative paths (ADR-117 A1.7, E94.3 / #4694), in ChangedFiles
// order: full has a `diff --git` header that is not the last surviving one,
// partial IS the last surviving header (its tail may be cut), omitted has no
// header at all. It applies the SAME gitDiffHeaderIndex + last-surviving-header
// rule, fail-closed and over-reporting exactly as documented above; the
// reviewed_head record (buildReviewedHead) reads these sets and the decorated
// truncation list is rendered from them.
func classifyTruncatedPatchFiles(diff policy.Diff) (full, partial, omitted []string) {
	patch := diff.Patch
	idxByFile := make([]int, len(diff.ChangedFiles))
	lastIdx := -1
	for i, f := range diff.ChangedFiles {
		idx := gitDiffHeaderIndex(patch, f.Path)
		idxByFile[i] = idx
		if idx > lastIdx {
			lastIdx = idx
		}
	}
	for i, f := range diff.ChangedFiles {
		switch {
		case idxByFile[i] < 0:
			omitted = append(omitted, f.Path)
		case idxByFile[i] == lastIdx:
			partial = append(partial, f.Path)
		default:
			full = append(full, f.Path)
		}
	}
	return full, partial, omitted
}

// gitDiffHeaderIndex returns the byte offset of the `diff --git ` header line
// for path in patch, or -1 when no such line is present (#2875). The match is a
// FULL LINE beginning with `diff --git ` and ending with ` b/<path>` — the
// destination-side token git always emits (for a rename the a/ side differs, so
// anchoring on ` b/<dest>` still identifies it). Anchoring on the whole
// ` b/<path>` line-suffix (never a bare substring) is what makes foo.go vs
// bar/foo.go non-colliding: bar/foo.go's line ends ` b/bar/foo.go`, which does
// not end with ` b/foo.go`. A git-C-quoted path (quote/backslash/control/
// non-ASCII byte) is written `"b/…"` with surrounding quotes and escapes, so its
// exact suffix never matches and the caller fails it closed to OMITTED.
func gitDiffHeaderIndex(patch, path string) int {
	if path == "" {
		return -1
	}
	const prefix = "diff --git "
	suffix := " b/" + path
	off := 0
	for off < len(patch) {
		lineStart := off
		var line string
		if nl := strings.IndexByte(patch[off:], '\n'); nl < 0 {
			line = patch[off:]
			off = len(patch)
		} else {
			line = patch[off : off+nl]
			off += nl + 1
		}
		if strings.HasPrefix(line, prefix) && strings.HasSuffix(line, suffix) {
			return lineStart
		}
	}
	return -1
}

// emitReviewDiffTruncated writes the operator-facing implement_review_diff_-
// truncated audit entry (#2875) once per review round, system actor, stage-
// anchored. The payload carries the COMPLETE omitted list (condition 3) with the
// prompt-cap residual, plus the reason, counts, delta flag, and the best-effort
// marker. Best-effort with a WARN on append failure and a nil-AuditRepo skip,
// exactly like emitConsolidatedReviewTruncated and the #1407 neighbour — it must
// never block or fail the review.
func (s *Server) emitReviewDiffTruncated(ctx context.Context, runID, stageID uuid.UUID, trunc reviewDiffTruncation, promptResidual int, deltaReReview bool) {
	if s.cfg.AuditRepo == nil {
		return
	}
	payload, _ := json.Marshal(reviewDiffTruncatedPayload{
		Reason:               trunc.Reason,
		ChangedFileCount:     trunc.ChangedFileCount,
		OmittedFileCount:     len(trunc.OmittedFiles),
		OmittedFiles:         trunc.OmittedFiles,
		OmittedFilesResidual: promptResidual,
		DeltaReReview:        deltaReReview,
		BestEffort:           trunc.BestEffort,
	})
	systemKind := audit.ActorKind("system")
	if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  reviewDiffTruncatedCategory,
		ActorKind: &systemKind,
		Payload:   payload,
	}); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "implement review: append implement_review_diff_truncated audit entry failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()))
	}
}

// subtractPaths returns a new slice of `paths` with every element present in
// `remove` dropped, preserving the order of the survivors. It is the single
// set-difference primitive both #1317 review-surface subtractions use
// (Trigger.ScopeDrift and the gate-evidence ScopeFacts). A nil/empty `remove`
// returns `paths` unchanged; a nil `paths` yields nil.
func subtractPaths(paths, remove []string) []string {
	if len(remove) == 0 || len(paths) == 0 {
		return paths
	}
	removeSet := make(map[string]struct{}, len(remove))
	for _, p := range remove {
		removeSet[p] = struct{}{}
	}
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if _, ok := removeSet[p]; ok {
			continue
		}
		out = append(out, p)
	}
	return out
}

// renamePair is a rename's (old, new) path pair collected from the
// committed diff's R rows by committedPathSet (#2398).
type renamePair struct {
	OldPath string
	NewPath string
}

// committedPathSet builds the rename-aware set of committed paths that
// both operatorScopeUndelivered and scopeProvenanceForReview use to
// decide whether a declared path was touched (#2398). It inserts every
// row's destination Path AND, for Status == StatusRenamed rows carrying
// a non-empty OldPath, the rename SOURCE — because porcelain rename
// detection collapses a declared delete+create pair into a single R row
// that records only the destination, so the source path never appears as
// a row of its own and would otherwise read as untouched. It also
// collects the (old, new) rename pairs so callers can render the source
// as a positively-touched declared path.
//
// A COPY (StatusCopied) source is deliberately NOT inserted: a copy
// leaves its source byte-unchanged, so treating it as touched would
// replace a false negative (source reported untouched) with a false
// positive (source reported touched when it genuinely was not).
//
// indeterminate is true when the diff carries any RENAME row with an
// EMPTY OldPath — a pre-field (legacy) bundle or the forge-compare
// consolidated-review diff, both of which report R statuses with no
// source path, so an absent declared path cannot be distinguished from a
// rename source and the untouched label is not determinable. COPY rows
// with an empty source do NOT set it (binding condition 2): a copy source
// is never counted as touched, so a missing copy source cannot turn an
// absent declared path into a secretly-touched one — the untouched label
// stays provably accurate there.
func committedPathSet(diff policy.Diff) (set map[string]struct{}, renames []renamePair, indeterminate bool) {
	set = make(map[string]struct{}, len(diff.ChangedFiles))
	for _, f := range diff.ChangedFiles {
		set[f.Path] = struct{}{}
		if f.Status == policy.StatusRenamed {
			if f.OldPath != "" {
				set[f.OldPath] = struct{}{}
				renames = append(renames, renamePair{OldPath: f.OldPath, NewPath: f.Path})
			} else {
				indeterminate = true
			}
		}
	}
	return set, renames, indeterminate
}

// operatorScopeUndelivered returns the order-preserving, deduped subset of
// operatorAdded paths the implement commit left UNTOUCHED — i.e. NOT present in
// the committed diff's file set (#1407). It is the deterministic detection
// behind the operator_scope_path_undelivered signal: an operator-deliberately-
// added scope path (add_scope_files fold or approved amendment) absent from the
// committed tree is a likely dropped operator-required edit. Detection is
// untouched-only; a path touched with the wrong content cannot be detected
// deterministically and stays a review concern. Trailing-slash directory-prefix
// entries and non-repo-relative tokens are skipped (mirroring MissingScopeFiles)
// — a directory or absolute/traversal token can never name a committed diff
// path, so it would only produce false positives.
//
// indeterminate mirrors committedPathSet: it is true when the diff carries a
// rename row with no source path, so an operator-added path absent from the
// committed set cannot be distinguished from a rename source. The caller
// preserves this so the operator-scope-undelivered surface HEDGES the warning
// as not-determinable rather than asserting it as fact — the same diff mode
// under which scopeProvenanceForReview hedges its untouched labels (#2398
// fixup). It is reported alongside a non-empty undelivered set so the reviewer
// still sees the candidate paths, just not as a definitive miss.
func operatorScopeUndelivered(operatorAdded []string, diff policy.Diff) (undelivered []string, indeterminate bool) {
	if len(operatorAdded) == 0 {
		return nil, false
	}
	committed, _, indeterminate := committedPathSet(diff)
	var out []string
	seen := make(map[string]struct{}, len(operatorAdded))
	for _, p := range operatorAdded {
		if strings.HasSuffix(p, "/") || !isRepoRelativePath(p) {
			continue
		}
		if _, ok := seen[p]; ok {
			continue
		}
		if _, ok := committed[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	return out, indeterminate
}

// routedFixupConcern is one concern routed back to a fix-up pass, read from the
// stage_fixup_triggered audit payload with its 1-based ROUTING POSITION captured
// at read time (#2896 binding condition 1). Position is captured here, before
// any classification or filtering, and copied verbatim through
// fixupattempt.Unattempted — it is never re-derived from a filtered slice, which
// is what would let the surviving finding of two id-less routed concerns be
// labelled "concern 1" when the concern actually dropped was the second.
type routedFixupConcern struct {
	ID       string
	Position int
	Severity string
	Category string
	Note     string
}

// resolveRoutedFixupConcerns returns the concerns routed back to the fix-up pass
// that produced THE DELTA UNDER REVIEW, plus the SHARED routed instruction text
// (the operator's free-text `operator_concern`). The fix-up `reason` is NOT part
// of it: it is an audit note the fix-up agent never sees, so a path named only
// there was never an instruction the pass could attempt (#5561).
//
// ENTRY SELECTION IS PINNED TO headSHA, not newest-wins (#2896 fix-up, item B).
// A stage routinely carries SEVERAL stage_fixup_triggered entries — re-routing a
// dropped concern in a further pass is this campaign's own standard workaround —
// and the review of pass N's delta can be assembled after pass N+1 has already
// been triggered. Selecting the newest entry would then classify pass N's diff
// against pass N+1's concerns and write a durable warning naming the WRONG
// routing round: a signal confidently pointing at the wrong concern, the same
// class of defect binding condition 1 forbids for positions.
//
// The association is anchored on the audit log's own ordering. The reviewed
// delta IS its head SHA; the fixup_pushed entry for (stage, headSHA) is where
// that delta entered the ledger; and the pass that produced it is the NEWEST
// stage_fixup_triggered entry recorded BEFORE that push. So the pin is
// `newest trigger with Sequence < fixupPushedSequence(stage, headSHA)`.
//
// When the delta cannot be pinned — an empty headSHA (the trace-time hook keys
// on the throwaway WIP verify sha, and unit callers pass ""), no fixup_pushed
// entry for that head, or a list error — the fallback is decided by AMBIGUITY,
// not by recency: with exactly ONE candidate trigger entry on the stage there is
// nothing to get wrong, so it is used; with TWO OR MORE the signal is SUPPRESSED
// (WARN). A wrong routing round is worse than no signal, for the same reason
// Implicated discards an ambiguous suffix rather than guessing.
//
// It deliberately does NOT reuse the #2737 block's anchor-pinned resolution
// (binding condition 5b: this is a SEPARATE ListForRunByCategory call, not a
// hoist of that one): the fixup_report_obligations_declared anchor is written
// only when the served prompt detected a REPORTING obligation, so keying off it
// would make this signal inert on the ordinary fix-up pass — exactly the "ships
// as coverage, checks nothing" failure this change exists to avoid. The #2737
// block and its tests are untouched by that choice.
//
// concern_ids[i] is paired with concerns[i] ONLY when the two arrays are the
// same length; writeFixupAudit writes both from the same selection-order slices
// and the deprecated positional path leaves concern_ids EMPTY rather than
// misaligned, so a future divergence degrades to an id-less, position-labelled
// concern instead of attributing a finding to the WRONG concern id.
//
// Returns ok=false when the AuditRepo is unconfigured, the list errors, the
// stage carries no fix-up trigger (the common, non-fix-up case), the delta is
// unpinnable across multiple triggers, or the governing trigger entry is
// UNDECODABLE — each a no-signal degrade, the fail-safe direction for an
// evidence-only surface. The last two are ONE rule, not two accidents: when the
// round that governs this delta cannot be identified (ambiguity) or cannot be
// read (malformed), the concerns it routed are unknowable, and falling back on
// a DIFFERENT round would emit a durable warning naming the wrong concern.
func (s *Server) resolveRoutedFixupConcerns(ctx context.Context, runID, stageID uuid.UUID, headSHA string) (concerns []routedFixupConcern, sharedText string, ok bool) {
	if s.cfg.AuditRepo == nil {
		return nil, "", false
	}
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryStageFixupTriggered)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "implement review: list stage_fixup_triggered audit for attempt check failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()),
		)
		return nil, "", false
	}
	// Pin the trigger to the delta under review. pinSeq > 0 means "consider only
	// entries recorded before this sequence"; pinned=false means the delta could
	// not be tied to a push, and the ambiguity guard below decides.
	pinSeq, pinned := s.fixupPushedSequenceForHead(ctx, runID, stageID, headSHA)
	if !pinned && countStageFixupTriggers(entries, stageID) > 1 {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"implement review: fix-up delta not pinnable to a routing round across multiple triggers — skipping attempt check",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("head_sha", headSHA),
		)
		return nil, "", false
	}
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if e.StageID == nil || *e.StageID != stageID {
			continue
		}
		if pinned && e.Sequence >= pinSeq {
			// Recorded at or after the push under review: a LATER routing round,
			// whose concerns this delta could not have been written against.
			continue
		}
		var payload struct {
			Concerns        []planreview.Concern `json:"concerns"`
			ConcernIDs      []string             `json:"concern_ids"`
			OperatorConcern string               `json:"operator_concern"`
		}
		if err := json.Unmarshal(e.Payload, &payload); err != nil {
			// A MALFORMED trigger inside the pinned window is NOT skipped
			// (#2896 fix-up, item B residual). This is the newest routing round
			// this delta could have been written against; if it cannot be
			// parsed, the concerns it routed are unknowable, and continuing the
			// backwards scan would attribute the delta to an OLDER round — the
			// exact wrong-round attribution the pinning exists to prevent,
			// reached by a different path. Same fail-safe as the unpinnable
			// multi-round case: no signal beats a confident wrong answer.
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"implement review: governing stage_fixup_triggered entry is undecodable — skipping attempt check",
				slog.String("run_id", runID.String()),
				slog.String("stage_id", stageID.String()),
				slog.String("head_sha", headSHA),
				slog.String("error", err.Error()),
			)
			return nil, "", false
		}
		if len(payload.Concerns) == 0 {
			// Decodable but routed nothing: not a routing round at all, the same
			// reading countStageFixupTriggers uses. Unlike the undecodable case
			// above, what this entry routed IS known — nothing — so the scan may
			// safely continue to the round that did route concerns.
			continue
		}
		idsAligned := len(payload.ConcernIDs) == len(payload.Concerns)
		out := make([]routedFixupConcern, 0, len(payload.Concerns))
		for idx, c := range payload.Concerns {
			rc := routedFixupConcern{
				Position: idx + 1,
				Severity: string(c.Severity),
				Category: string(c.Category),
				Note:     c.Note,
			}
			if idsAligned {
				rc.ID = payload.ConcernIDs[idx]
			}
			out = append(out, rc)
		}
		return out, payload.OperatorConcern, true
	}
	return nil, "", false
}

// countStageFixupTriggers counts the stage-bound stage_fixup_triggered entries
// carrying at least one concern — the number of ROUTING ROUNDS the attempt check
// could confuse for one another. One (or zero) means the newest-wins selection
// cannot pick the wrong round; two or more means an unpinnable delta must be
// refused rather than guessed.
func countStageFixupTriggers(entries []*audit.Entry, stageID uuid.UUID) int {
	n := 0
	for _, e := range entries {
		if e == nil || e.StageID == nil || *e.StageID != stageID {
			continue
		}
		var payload struct {
			Concerns []planreview.Concern `json:"concerns"`
		}
		if err := json.Unmarshal(e.Payload, &payload); err != nil || len(payload.Concerns) == 0 {
			continue
		}
		n++
	}
	return n
}

// fixupPushedSequenceForHead returns the audit sequence of the fixup_pushed
// entry that recorded headSHA for this stage — the ledger position of the delta
// under review — and whether one was found.
//
// An empty headSHA is unpinnable by construction and never scans: the trace-time
// review hook keys on the throwaway WIP verify sha (documented on
// bundle.ExtractHeadSHA), which never appears on a fixup_pushed entry, so a blind
// match would be a guess. A list error is likewise unpinnable rather than an
// error the caller must handle — the caller's ambiguity guard turns both into
// either a safe single-round selection or a suppressed signal.
func (s *Server) fixupPushedSequenceForHead(ctx context.Context, runID, stageID uuid.UUID, headSHA string) (int64, bool) {
	if headSHA == "" || s.cfg.AuditRepo == nil {
		return 0, false
	}
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, "fixup_pushed")
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"implement review: list fixup_pushed audit for attempt-check pinning failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()),
		)
		return 0, false
	}
	// Newest-first: a head re-pushed under the same sha resolves to its latest
	// ledger position, which is the round whose concerns it was written against.
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if e == nil || e.StageID == nil || *e.StageID != stageID {
			continue
		}
		var payload struct {
			HeadSHA string `json:"head_sha"`
		}
		if err := json.Unmarshal(e.Payload, &payload); err != nil {
			continue
		}
		if payload.HeadSHA == headSHA {
			return e.Sequence, true
		}
	}
	return 0, false
}

// fixupAttemptCandidates returns the repo-relative paths a routed concern's
// instruction text may be resolved against: the approved plan's declared
// scope.files UNION the paths the fix-up commit actually touched.
//
// Binding condition 4 on #2896 resolves the plan's internal conflict between
// "scope.files UNION committed paths" and the "nil plan / empty scope.files ->
// no signal" fail-safe in favour of the UNION, with ONE rule stated here: the
// candidate set is the union, and the SIGNAL is suppressed only when that union
// is EMPTY. So a nil approvedPlan or an empty scope.files does NOT by itself
// suppress the check — if the pass committed a diff, those committed paths are
// candidates and an entry IS emitted when the routed text names one and leaves
// it untouched. The union is what lets a concern naming a file the pass
// legitimately CREATED still resolve, and the empty-union guard is what stops
// the classifier running with nothing to anchor on (every concern would be
// undeterminable, so it could only ever emit a coverage-gap record about a pass
// it had no way to check).
func fixupAttemptCandidates(approvedPlan *plan.Plan, committed map[string]struct{}) []string {
	seen := make(map[string]struct{}, len(committed)+8)
	var out []string
	add := func(p string) {
		if p == "" || strings.HasSuffix(p, "/") || !isRepoRelativePath(p) {
			return
		}
		if _, dup := seen[p]; dup {
			return
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	if approvedPlan != nil {
		for _, f := range approvedPlan.Scope.Files {
			add(f.Path)
		}
	}
	for p := range committed {
		add(p)
	}
	// Committed paths arrive in map order; sort the whole set so the candidate
	// order (and therefore every rendered/audited file list) is deterministic.
	sort.Strings(out)
	return out
}

// isBundleDerivedGateEvidence reports whether a review round's gate evidence
// came from an uploaded trace bundle (#3400), as opposed to the #3042
// placeholder maybeBackstopFixupReReview allocates when NO bundle could be
// loaded — a GateEvidence carrying ONLY VerifyEvidenceUnavailableReason. The
// distinction gates the approval_conditions_unrecorded signal: only a round
// that had a bundle can say the runner's sidecar peek found no section. It is
// keyed on the placeholder's exact shape (reason set, nothing else populated)
// rather than on `reason != ""`, because resolveStageGateEvidence's PARTIAL
// path returns a real bundle WITH a reason stamped on it.
func isBundleDerivedGateEvidence(ev *prompt.GateEvidence) bool {
	if ev == nil {
		return false
	}
	if ev.VerifyEvidenceUnavailableReason == "" {
		return true
	}
	return len(ev.VerifyRuns) > 0 || ev.VerifySummary != nil || ev.ScopeFacts != nil ||
		len(ev.PolicyViolations) > 0 || ev.ApprovalConditionResponses != nil || ev.FixupCommitClaims != nil
}

// gateEvidenceForReview maps the bundle's gate_evidence wire struct into
// the prompt package's mirror (#963), keeping prompt free of a bundle
// import — the same boundary pattern renderDiffForReview applies to
// policy.Diff. Pure field copies; the runner already bounded and
// redacted every free-text field before packing.
// folded carries the runner's authoritative per-commit scope_amendments_folded
// set (#1317); it is subtracted from the ScopeFacts drift surfaces below
// (UndeclaredPaths + UndeclaredCategorized) for the same review-presentation
// reconciliation the trace handler applies to Trigger.ScopeDrift. nil/empty
// folded leaves ScopeFacts byte-identical to the pre-#1317 behavior.
func gateEvidenceForReview(ev bundle.GateEvidence, folded []string) *prompt.GateEvidence {
	out := &prompt.GateEvidence{
		FlakeRetries: ev.FlakeRetries,
	}
	for _, vr := range ev.VerifyRuns {
		out.VerifyRuns = append(out.VerifyRuns, prompt.GateVerifyRun{
			Command:  vr.Command,
			ExitCode: vr.ExitCode,
			// The commit the gate ran against (#3132). Carrier only — the
			// ordinary verify-runs block does not render it; it exists so
			// childSliceGateEvidence can name each slice's verified head
			// without a second bundle fetch.
			HeadSHA:       vr.HeadSHA,
			Outcome:       vr.Outcome,
			OutputTail:    vr.OutputTail,
			TailTruncated: vr.TailTruncated,
			// The non-passed run's failure-signal lines from the WHOLE output
			// (#5529); the render envelopes them as untrusted verify output.
			Failures:   vr.Failures,
			Superseded: vr.Superseded,
		})
	}
	if ev.VerifySummary != nil {
		out.VerifySummary = &prompt.GateVerifySummary{
			Outcome:       ev.VerifySummary.Outcome,
			Iterations:    ev.VerifySummary.Iterations,
			MaxIterations: ev.VerifySummary.MaxIterations,
			Detail:        ev.VerifySummary.Detail,
		}
	}
	if ev.ScopeFacts != nil {
		out.ScopeFacts = &prompt.GateScopeFacts{
			DeclaredFiles:   ev.ScopeFacts.DeclaredFiles,
			StagedFiles:     ev.ScopeFacts.StagedFiles,
			UndeclaredPaths: subtractPaths(ev.ScopeFacts.UndeclaredPaths, folded),
		}
		foldedSet := make(map[string]struct{}, len(folded))
		for _, p := range folded {
			foldedSet[p] = struct{}{}
		}
		for _, dp := range ev.ScopeFacts.UndeclaredCategorized {
			if _, ok := foldedSet[dp.Path]; ok {
				continue
			}
			out.ScopeFacts.UndeclaredCategorized = append(out.ScopeFacts.UndeclaredCategorized, prompt.GateDriftPath{
				Path:        dp.Path,
				Category:    dp.Category,
				Disposition: dp.Disposition,
			})
		}
	}
	for _, pv := range ev.PolicyViolations {
		out.PolicyViolations = append(out.PolicyViolations, prompt.GatePolicyViolation{
			Check:      pv.Check,
			Constraint: pv.Constraint,
			Detail:     pv.Detail,
			Files:      pv.Files,
		})
	}
	for _, ex := range ev.ScopeExemptions {
		out.ScopeExemptions = append(out.ScopeExemptions, prompt.GateScopeExemption{
			Path:   ex.Path,
			Reason: ex.Reason,
		})
	}
	if ev.FixupSelfReportDivergence != nil {
		out.FixupSelfReportDivergence = &prompt.GateFixupSelfReportDivergence{
			ClaimedVerifyStatus: ev.FixupSelfReportDivergence.ClaimedVerifyStatus,
			ActualVerifyStatus:  ev.FixupSelfReportDivergence.ActualVerifyStatus,
		}
	}
	// Fix-up per-obligation self-reports (#2737). Carrier only — the prompt
	// never renders these; runImplementReviews subtracts the `met` entries from
	// the declared set it re-derives and renders only the remainder. The wire
	// shape carries no agent-authored free text, by design.
	for _, r := range ev.FixupReportingObligations {
		out.FixupObligationReports = append(out.FixupObligationReports, prompt.GateFixupObligationReport{
			ID:     r.ID,
			Status: r.Status,
		})
	}
	// Fix-up counterfactual self-reports (#3042). Rendered under explicitly
	// AGENT-CLAIM authority — the runner never witnessed the mutation — as
	// distinct from the runner-OBSERVED verify tail above. The wire shape
	// carries no agent-authored free text, by design.
	for _, cf := range ev.FixupCounterfactuals {
		out.FixupCounterfactuals = append(out.FixupCounterfactuals, prompt.GateFixupCounterfactual{
			ControlPath: cf.ControlPath,
			Kind:        cf.Kind,
			Observed:    cf.Observed,
			Restored:    cf.Restored,
		})
	}
	// Commit-body approval-condition responses (#3400): the agent's OWN
	// statement, peeked from its PROPOSED commit message at pack time. Rendered
	// by writeGateEvidence inside an untrusted envelope; nil stays nil.
	if ev.ApprovalConditionResponses != nil {
		out.ApprovalConditionResponses = &prompt.GateApprovalConditionResponses{
			Source:    ev.ApprovalConditionResponses.Source,
			Text:      ev.ApprovalConditionResponses.Text,
			Truncated: ev.ApprovalConditionResponses.Truncated,
		}
	}
	// Fix-up commit-message claims cross-check (#4337). The tokens are
	// agent-influenced (they come from the commit message), so the runner's
	// charset limit is RE-VALIDATED here before anything reaches the prompt.
	out.FixupCommitClaims = fixupCommitClaimsForReview(ev.FixupCommitClaims)
	return out
}

// Bounds and charsets the #4337 claims mapper re-validates, mirroring the
// runner's fixupclaims.go (fixupClaimsMaxClaims, fixupClaimsMaxTokensPerKind,
// fixupClaimTokenMaxBytes, fixupClaimTokenCharsetRe, fixupClaimMarkerCharsetRe).
const (
	fixupClaimsReviewMaxClaims        = 16
	fixupClaimsReviewMaxTokensPerKind = 8
	fixupClaimReviewTokenMaxBytes     = 256
)

var (
	fixupClaimReviewTokenRe  = regexp.MustCompile(`^[A-Za-z0-9_./-]+$`)
	fixupClaimReviewMarkerRe = regexp.MustCompile(`^[A-Za-z]{4,8} #?[A-Za-z0-9][A-Za-z0-9.,-]{0,15}$`)
)

// fixupCommitClaimsForReview maps the bundle's fixup_commit_claims_unbacked
// member into the prompt mirror, re-validating every value against the
// runner's charsets (defense in depth: the bundle content is agent-influenced,
// and the prompt renders these tokens WITHOUT an untrusted envelope). A claim
// whose marker fails is dropped whole; a failing token is dropped; a claim left
// with no token is dropped; claims and tokens past the runner's bounds are
// dropped, and a claim dropped by the bound sets Truncated. Nil, or nothing
// surviving, maps to nil so the render stays byte-identical.
func fixupCommitClaimsForReview(ev *bundle.FixupCommitClaimsEvidence) *prompt.GateFixupCommitClaims {
	if ev == nil {
		return nil
	}
	out := &prompt.GateFixupCommitClaims{Truncated: ev.Truncated}
	for _, cl := range ev.Claims {
		if !fixupClaimReviewMarkerRe.MatchString(cl.Marker) {
			continue
		}
		refs := validFixupClaimTokens(cl.FileRefs)
		tests := validFixupClaimTokens(cl.TestNames)
		if len(refs) == 0 && len(tests) == 0 {
			continue
		}
		if len(out.Claims) == fixupClaimsReviewMaxClaims {
			out.Truncated = true
			break
		}
		out.Claims = append(out.Claims, prompt.GateFixupCommitClaim{Marker: cl.Marker, FileRefs: refs, TestNames: tests})
	}
	if len(out.Claims) == 0 {
		return nil
	}
	return out
}

// validFixupClaimTokens keeps the tokens that pass the charset and length
// re-validation, at most fixupClaimsReviewMaxTokensPerKind.
func validFixupClaimTokens(tokens []string) []string {
	var out []string
	for _, tok := range tokens {
		if len(tok) > fixupClaimReviewTokenMaxBytes || !fixupClaimReviewTokenRe.MatchString(tok) {
			continue
		}
		if len(out) == fixupClaimsReviewMaxTokensPerKind {
			break
		}
		out = append(out, tok)
	}
	return out
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// ADR-174. The audit decorator must still see every append. Only private
// insert/lookup operations go directly to the underlying audit pool.
func (s *Server) childPRPool() *pgxpool.Pool {
	repo := s.cfg.AuditRepo
	if ix, ok := repo.(*decisionindex.IndexingRepository); ok && ix != nil {
		repo = ix.FullRepository
	}
	pool, ok := audit.PostgresPool(repo)
	if !ok {
		return nil
	}
	return pool
}

// Scope each private statement to the committed audit anchor. Do not hold
// a pool connection across decorated audit reads or object storage calls.
func childPRQuery[P, R any](ctx context.Context, pool *pgxpool.Pool, entry *audit.Entry, query func(*auditdb.Queries, context.Context, P) (R, error), params P) (R, error) {
	var result R
	var account string
	if entry.AccountID != nil {
		account = entry.AccountID.String()
	}
	err := postgres.WithTenant(ctx, pool, account, func(tx pgx.Tx) error {
		var err error
		result, err = query(auditdb.New(tx), ctx, params)
		return err
	})
	return result, err
}

func childPRKey(stage *run.Stage, e *audit.Entry, role string) auditdb.GetChildPREvidenceParams {
	return auditdb.GetChildPREvidenceParams{
		EntryID: e.ID, EntryHash: e.EntryHash, RunID: stage.RunID, StageID: stage.ID,
		Attempt: run.StageAttemptToken(stage.DispatchedAt), Role: role,
	}
}

// The view checks the committed entry hash, category, run, account, child
// and implement stage. In particular a failed insert is never an upsert.
func (s *Server) insertChildPR(ctx context.Context, pool *pgxpool.Pool, entry *audit.Entry, key auditdb.GetChildPREvidenceParams, parent *auditdb.ChildPrBinding, bundleHash, bodyHash []byte) {
	p := auditdb.InsertChildPREvidenceParams{
		EntryID: key.EntryID, EntryHash: key.EntryHash, RunID: key.RunID, StageID: key.StageID,
		Attempt: key.Attempt, Role: key.Role, BundleSha256: bundleHash, BodySha256: bodyHash,
	}
	if parent != nil {
		p.ParentID, p.ParentRole = &parent.ID, parent.Role
	}
	if _, err := childPRQuery(ctx, pool, entry, (*auditdb.Queries).InsertChildPREvidence, p); err != nil {
		// Database errors can quote the complete tuple.
		s.cfg.Logger.WarnContext(ctx, "child PR association not recorded", "role", key.Role)
	}
}

// An upload records an observation only. A matching signed report must
// independently supply both expectations before it can become recoverable.
func (s *Server) recordChildPRUpload(ctx context.Context, stage *run.Stage, upload *audit.Entry, hash string, gz []byte) {
	if stage.Type != run.StageTypeImplement || stage.DispatchedAt == nil || upload == nil {
		return
	}
	pool := s.childPRPool()
	if pool == nil {
		return
	}
	digest := orchestrator.ChildPRBundleDigest(gz, stage.RunID, stage.ID)
	if digest == "" {
		return
	}
	b, _ := hex.DecodeString(hash)
	d, _ := hex.DecodeString(digest)
	s.insertChildPR(ctx, pool, upload, childPRKey(stage, upload, "upload"), nil, b, d)
}

// childPRReport is internal, never serialized. The signed report handler
// supplies Served only for a validated resume of the newest eligible
// checkpoint (including the held text/fit), selected BEFORE appending the
// new carrier or success. VerifiedTreeSHA then refers to the held tree.
type childPRReport struct {
	Signed                                    bool
	RunID, StageID                            uuid.UUID
	Attempt, TraceAttempt                     string
	Branch, HeadSHA, BaseSHA, VerifiedTreeSHA string
	Copy, BundleSHA256, BodySHA256            string
	Served                                    *audit.Entry
}

func (p childPRReport) matchesCheckpoint(e *audit.Entry) bool {
	var env checkpointEnvelope
	if e.Category != CategoryPushResumeCheckpoint || json.Unmarshal(e.Payload, &env) != nil || env.PushCheckpoint == nil {
		return false
	}
	cp := env.PushCheckpoint
	return cp.Branch == p.Branch && cp.HeadSHA == p.HeadSHA && cp.BaseSHA == p.BaseSHA &&
		isDeployCommitSHA(p.VerifiedTreeSHA) && cp.VerifiedTreeSHA == p.VerifiedTreeSHA
}

type childPRPush struct {
	Branch      string `json:"branch"`
	HeadSHA     string `json:"head_sha"`
	BaseSHA     string `json:"base_sha"`
	Auth        string `json:"auth_method"`
	Unavailable bool   `json:"pr_body_trace_unavailable"`
}

// bindChildPRCheckpoint is for signed dispatch only, after admission. The
// served row shares the selected checkpoint's anchor, never its attempt.
func (s *Server) bindChildPRCheckpoint(ctx context.Context, stage *run.Stage, checkpoint *audit.Entry) {
	pool := s.childPRPool()
	if pool == nil || checkpoint == nil || stage.DispatchedAt == nil {
		return
	}
	if _, err := childPRQuery(ctx, pool, checkpoint, (*auditdb.Queries).ServeChildPRCheckpoint, auditdb.ServeChildPRCheckpointParams{
		EntryID: checkpoint.ID, EntryHash: checkpoint.EntryHash, RunID: stage.RunID, StageID: stage.ID,
		Attempt: run.StageAttemptToken(stage.DispatchedAt),
	}); err != nil {
		s.cfg.Logger.WarnContext(ctx, "child PR checkpoint association not served")
	}
}

// recordChildPRReport runs once after the decorated append and before
// advance. Unconfirmed signed carriers may retain an attempt without hashes.
func (s *Server) recordChildPRReport(ctx context.Context, stage *run.Stage, entry *audit.Entry, p childPRReport) {
	pool := s.childPRPool()
	if pool == nil || entry == nil {
		return
	}
	key := childPRKey(stage, entry, "checkpoint")
	if !p.Signed || p.RunID != key.RunID || p.StageID != key.StageID ||
		p.Attempt == "" || p.Attempt != key.Attempt ||
		strings.TrimSpace(p.Branch) == "" || !isDeployCommitSHA(p.HeadSHA) || !isDeployCommitSHA(p.BaseSHA) {
		return
	}
	if entry.Category == "child_pushed" {
		var push childPRPush
		if json.Unmarshal(entry.Payload, &push) != nil || push.Auth != "ed25519" ||
			push.Branch != p.Branch || push.HeadSHA != p.HeadSHA || push.BaseSHA != p.BaseSHA {
			return
		}
		key.Role = "pushed"
	} else if !p.matchesCheckpoint(entry) {
		return
	}
	switch {
	case p.Served != nil && p.Copy != orchestrator.ChildPRCopyUnavailable:
		if !p.matchesCheckpoint(p.Served) {
			return
		}
		parent, err := childPRQuery(ctx, pool, entry, (*auditdb.Queries).GetChildPREvidence, childPRKey(stage, p.Served, "served"))
		if err != nil {
			return
		}
		if parent.UploadEntryID != nil {
			s.insertChildPR(ctx, pool, entry, key, &parent, parent.BundleSha256, parent.BodySha256)
			return
		}
	case p.Copy == orchestrator.ChildPRCopyMatched:
		if p.TraceAttempt != p.Attempt || !orchestrator.ValidChildPRSHA256(p.BundleSHA256) || !orchestrator.ValidChildPRSHA256(p.BodySHA256) {
			return
		}
		entries, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, key.RunID, "trace_uploaded")
		upload, _, _ := latestChildPRUpload(entries, key.StageID)
		if err != nil || upload == nil || upload.Sequence >= entry.Sequence {
			return
		}
		parent, err := childPRQuery(ctx, pool, entry, (*auditdb.Queries).GetChildPREvidence, childPRKey(stage, upload, "upload"))
		if err != nil {
			return
		}
		b, _ := hex.DecodeString(p.BundleSHA256)
		d, _ := hex.DecodeString(p.BodySHA256)
		// The insert checks both signed digests against the observation.
		s.insertChildPR(ctx, pool, entry, key, &parent, b, d)
		return
	}
	s.insertChildPR(ctx, pool, entry, key, nil, nil, nil)
}

// Unlike pickRedactedTraceHash, never walk past an ambiguous newer row.
// ListForRunByCategory is sequence ascending. A clean empty result denotes
// confirmed absence, distinct from malformed history.
func latestChildPRUpload(entries []*audit.Entry, stageID uuid.UUID) (*audit.Entry, string, bool) {
	for _, e := range slices.Backward(entries) {
		if e.StageID == nil || *e.StageID != stageID {
			continue
		}
		var ref struct {
			Variant tracestore.Variant `json:"variant"`
			Hash    string             `json:"content_hash"`
		}
		if json.Unmarshal(e.Payload, &ref) != nil || !ref.Variant.Valid() {
			return nil, "", false
		}
		if ref.Variant == tracestore.VariantRaw {
			continue
		}
		if !orchestrator.ValidChildPRSHA256(ref.Hash) {
			return nil, "", false
		}
		return e, ref.Hash, true
	}
	return nil, "", true
}

// childPRComparison never crosses the server boundary except for the
// protected trace response. Empty state means no disclosure at all.
type childPRComparison struct {
	state        orchestrator.ChildPRRecovery
	bundle, body string
}

// newestChildPush selects before decoding or checking visibility. Never
// substitute a prior success for a hidden or malformed one.
func (s *Server) newestChildPush(ctx context.Context, stage *run.Stage) *audit.Entry {
	rows, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, stage.RunID, "child_pushed")
	if err != nil || len(rows) == 0 {
		return nil
	}
	e := rows[len(rows)-1]
	if e.RunID == nil || *e.RunID != stage.RunID || e.StageID == nil || *e.StageID != stage.ID || e.Category != "child_pushed" {
		return nil
	}
	return e
}

func (s *Server) childPRExpectation(ctx context.Context, stage *run.Stage, e *audit.Entry, uploads []*audit.Entry) childPRComparison {
	unknown := childPRComparison{state: orchestrator.ChildPRUnknown}
	var push childPRPush
	if json.Unmarshal(e.Payload, &push) != nil || !isDeployCommitSHA(push.HeadSHA) ||
		!isDeployCommitSHA(push.BaseSHA) || strings.TrimSpace(push.Branch) == "" || stage.DispatchedAt == nil {
		return unknown
	}
	pool := s.childPRPool()
	if pool == nil || push.Auth != "ed25519" {
		return unknown
	}
	final, err := childPRQuery(ctx, pool, e, (*auditdb.Queries).GetChildPREvidence, childPRKey(stage, e, "pushed"))
	// 0135 makes the origin ID, origin attempt and two 32-byte hashes
	// all-or-none for a push. A hashless carrier proves no comparison.
	upload, hash, ok := latestChildPRUpload(uploads, stage.ID)
	if err != nil || !ok {
		return unknown
	}
	if push.Unavailable {
		if upload != nil && upload.Sequence >= e.Sequence {
			return unknown
		}
		return childPRComparison{state: orchestrator.ChildPRUnavailable}
	}
	if final.UploadEntryID == nil {
		return unknown
	}
	c := childPRComparison{state: orchestrator.ChildPRUnavailable, bundle: hex.EncodeToString(final.BundleSha256), body: hex.EncodeToString(final.BodySha256)}
	if upload == nil || upload.ID != *final.UploadEntryID || hash != c.bundle {
		return c
	}
	key := childPRKey(stage, upload, "upload")
	key.Attempt = *final.UploadAttempt
	origin, err := childPRQuery(ctx, pool, e, (*auditdb.Queries).GetChildPREvidence, key)
	if err != nil {
		return unknown
	}
	if !bytes.Equal(origin.BodySha256, final.BodySha256) || !bytes.Equal(origin.BundleSha256, final.BundleSha256) {
		// Inconsistent private data cannot supply trusted response headers.
		return childPRComparison{state: orchestrator.ChildPRUnavailable}
	}
	// Only this case is a candidate for a live read.
	c.state = orchestrator.ChildPRUnknown
	return c
}

// read checks one bounded object. Replay exactly the checked bytes, never
// reading past EOF a second time. Preserve streaming for oversized objects.
func (c *childPRComparison) read(ctx context.Context, stage *run.Stage, body io.Reader, limit int64) (io.Reader, error) {
	gz, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(gz)) > limit {
		c.state = orchestrator.ChildPRUnavailable
		return io.MultiReader(bytes.NewReader(gz), body), nil
	}
	if ctx.Err() == nil {
		c.state = orchestrator.MatchChildPRBundle(gz, stage.RunID, stage.ID, c.bundle, c.body)
	}
	return bytes.NewReader(gz), nil
}

func (c childPRComparison) needsRead() bool {
	return c.bundle != "" && c.state == orchestrator.ChildPRUnknown
}

// childPRRecovery is the fan-in seam. Pin the caller's exact newest push,
// then return only availability. Never return comparison data or trace text.
func (s *Server) childPRRecovery(ctx context.Context, push *audit.Entry) orchestrator.ChildPRRecovery {
	if push == nil || push.RunID == nil || push.StageID == nil || s.cfg.RunRepo == nil || s.cfg.AuditRepo == nil {
		return orchestrator.ChildPRUnknown
	}
	stage, err := s.cfg.RunRepo.GetStage(ctx, *push.StageID)
	if err != nil || stage == nil || stage.RunID != *push.RunID || stage.ID != *push.StageID || stage.Type != run.StageTypeImplement {
		return orchestrator.ChildPRUnknown
	}
	newest := s.newestChildPush(ctx, stage)
	if newest == nil || newest.ID != push.ID || newest.EntryHash != push.EntryHash {
		return orchestrator.ChildPRUnknown
	}
	uploads, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, stage.RunID, "trace_uploaded")
	if err != nil {
		return orchestrator.ChildPRUnknown
	}
	c := s.childPRExpectation(ctx, stage, newest, uploads)
	if !c.needsRead() || s.cfg.TraceStore == nil {
		return c.state
	}
	body, err := s.cfg.TraceStore.Get(ctx, tracestore.BundleRef{RunID: stage.RunID, Variant: tracestore.VariantRedacted, ContentHash: c.bundle})
	if err != nil {
		var api interface{ ErrorCode() string }
		if errors.Is(err, tracestore.ErrNotFound) || errors.Is(err, fs.ErrPermission) || (errors.As(err, &api) && api.ErrorCode() == "AccessDenied") {
			return orchestrator.ChildPRUnavailable
		}
		return orchestrator.ChildPRUnknown
	}
	defer func() { _ = body.Close() }()
	_, _ = c.read(ctx, stage, body, maxTraceBundleBytes)
	return c.state
}

// Reapply ownership to the handler's resolved stage even when middleware
// fell through. Anonymous reads have only the account boundary (repoFilterFor
// excludes anonymous identities), so use the repository's narrow owner read.
func (s *Server) traceOwner(w http.ResponseWriter, r *http.Request, stage *run.Stage) (*run.Run, bool) {
	ctx := r.Context()
	var owner *run.Run
	var err error
	if IdentityFrom(ctx).IsAnonymous() {
		owner = &run.Run{ID: stage.RunID}
		owner.AccountID, err = s.cfg.RunRepo.GetRunAccountID(ctx, stage.RunID)
	} else {
		owner, err = s.cfg.RunRepo.GetRun(ctx, stage.RunID)
	}
	if errors.Is(err, run.ErrNotFound) {
		s.writeError(w, r, http.StatusNotFound, "run_not_found", "owning run not found", nil)
		return nil, false
	}
	if err != nil || owner == nil || owner.ID != stage.RunID {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error", "load trace owner failed", nil)
		return nil, false
	}
	return owner, s.enforceAccount(w, r, readAccess, owner)
}

func authorizedChildPRComparison(id Identity, traceVisible, evidenceVisible bool, lookup func() childPRComparison) childPRComparison {
	if !traceVisible || !evidenceVisible || !hasAuditReadScope(id) || isRunBoundSubject(id.Subject) {
		return childPRComparison{}
	}
	return lookup()
}

func (s *Server) traceComparison(ctx context.Context, owner *run.Run, stage *run.Stage, traceVisible bool, e *audit.Entry, uploads []*audit.Entry) childPRComparison {
	if owner.DecomposedFrom == nil || stage.Type != run.StageTypeImplement {
		return childPRComparison{}
	}
	if e == nil || (e.AccountID == nil) != (owner.AccountID == "") || (e.AccountID != nil && e.AccountID.String() != owner.AccountID) {
		return childPRComparison{}
	}
	filter, err := s.repoFilterFor(ctx)
	if err != nil {
		return childPRComparison{}
	}
	visible, err := s.auditEntryVisible(ctx, filter, e, map[uuid.UUID]string{owner.ID: owner.Repo})
	return authorizedChildPRComparison(IdentityFrom(ctx), traceVisible, err == nil && visible, func() childPRComparison {
		return s.childPRExpectation(ctx, stage, e, uploads)
	})
}

// handleGetStageTrace implements GET /v0/stages/{stage_id}/trace (#218).
// For a protected comparison, keep the signed bytes intact and the expected
// pair distinct from the selected content hash, including after replacement.
//
// Streams the redacted trace bundle for the stage as gzipped JSONL
// bytes. The SPA gunzips via the browser's auto-decompression and
// parses line-by-line to render the agent transcript.
//
// "Most-recent" is the right shape because retried stages can ship
// multiple bundles; we want the latest. Audit log is the source of
// truth for the (stage_id, content_hash) mapping — the bundle key
// itself doesn't carry stage_id, so we read the trace_uploaded
// audit entries for the run, filter to this stage + redacted
// variant, take the highest-sequence one, and resolve to a
// BundleRef.
//
// Raw variant is intentionally not exposed here: it can carry
// secrets in agent output and lives behind S3 Object Lock for
// compliance reasons. Surfacing raw is a separate decision (see
// #218 "Out of scope").
func (s *Server) handleGetStageTrace(w http.ResponseWriter, r *http.Request) {
	if s.cfg.RunRepo == nil || s.cfg.AuditRepo == nil || s.cfg.TraceStore == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "trace_unconfigured",
			"trace endpoint requires run, audit, and tracestore repos to be configured", nil)
		return
	}

	stageID, err := uuid.Parse(r.PathValue("stage_id"))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"stage_id must be a valid UUID",
			map[string]any{"field": "stage_id", "got": r.PathValue("stage_id")})
		return
	}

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

	if stage == nil || stage.ID != stageID || stage.RunID == uuid.Nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error", "invalid trace stage", nil)
		return
	}
	owner, visible := s.traceOwner(w, r, stage)
	if !visible {
		return
	}

	// Pin the push before selecting the upload, as in childPRRecovery.
	// A resumed success cannot qualify an earlier snapshot of uploads.
	var push *audit.Entry
	if owner.DecomposedFrom != nil && stage.Type == run.StageTypeImplement {
		push = s.newestChildPush(r.Context(), stage)
	}
	entries, err := s.cfg.AuditRepo.ListForRunByCategory(r.Context(), stage.RunID, "trace_uploaded")
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"list trace audit entries failed", map[string]any{"error": err.Error()})
		return
	}

	contentHash, ok := pickRedactedTraceHash(entries, stageID)
	if !ok {
		s.writeError(w, r, http.StatusNotFound, "trace_not_found",
			"no redacted trace bundle uploaded for this stage yet",
			map[string]any{"stage_id": stageID.String()})
		return
	}

	body, err := s.cfg.TraceStore.Get(r.Context(), tracestore.BundleRef{
		RunID:       stage.RunID,
		Variant:     tracestore.VariantRedacted,
		ContentHash: contentHash,
	})
	if err != nil {
		if errors.Is(err, tracestore.ErrNotFound) {
			// Audit row says we should have a bundle but storage
			// disagrees — surface 410 so callers don't keep hammering
			// the same stage hoping the storage catches up. The
			// audit chain is the canonical record; the storage gap
			// needs a human (or the verifier).
			s.writeError(w, r, http.StatusGone, "trace_storage_missing",
				"audit log references a trace bundle that is no longer in storage",
				map[string]any{"stage_id": stageID.String(), "content_hash": contentHash})
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"get trace bundle failed", map[string]any{"error": err.Error()})
		return
	}
	defer func() {
		_ = body.Close()
	}()

	var stream io.Reader = body
	c := s.traceComparison(r.Context(), owner, stage, visible, push, entries)
	if c.needsRead() {
		stream, err = c.read(r.Context(), stage, body, maxTraceBundleBytes)
		if err != nil {
			s.writeError(w, r, http.StatusInternalServerError, "internal_error", "read trace bundle failed", nil)
			return
		}
	}
	if c.state != "" {
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("X-Fishhawk-Child-PR-Copy", string(c.state))
		if c.bundle != "" {
			w.Header().Set("X-Fishhawk-Expected-Child-PR-Bundle-SHA256", c.bundle)
			w.Header().Set("X-Fishhawk-Expected-Child-PR-Body-SHA256", c.body)
		}
	}

	// Set Content-Encoding: gzip so the browser auto-decompresses on
	// fetch — the bytes on disk are gzipped JSONL, the SPA wants
	// JSONL. Content-Type advertises the inner format. Disposition
	// is inline (the SPA reads the body via fetch; download isn't a
	// supported flow yet).
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Content-Encoding", "gzip")
	w.Header().Set("X-Fishhawk-Content-Hash", contentHash)
	w.WriteHeader(http.StatusOK)
	if _, err := io.Copy(w, stream); err != nil {
		// Headers already written; we can't return an error envelope.
		// Log and let the connection drop.
		s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn, "trace stream copy failed",
			slog.String("stage_id", stageID.String()),
			slog.String("error", err.Error()),
		)
	}
}

// implementReviewAlreadyStarted reports whether an implement_review_started
// audit entry for the given stage with the same head_sha already exists, so a
// retried raw trace upload can be deduped before re-dispatching the review
// (#797). It mirrors childPushAlreadyRecorded (#776): the entries are
// sequence-ascending per ListForRunByCategory's contract, and we skip any
// whose StageID is nil or mismatched. The keying is (stage_id, head_sha) — a
// FixupStage re-review reopens the SAME stage_id with a NEW head_sha and is
// not suppressed.
//
// CRUCIALLY it returns false immediately for an empty headSHA so an absent
// head_sha NEVER suppresses dispatch (fail-open): the no-verify path, the
// gate-skipped/infra-failure paths, and older entries without the field all
// degrade to the retained #793 raw-variant gate rather than blocking a review.
func implementReviewAlreadyStarted(entries []*audit.Entry, stageID uuid.UUID, headSHA string) bool {
	if headSHA == "" {
		return false
	}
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

// newestImplementReviewStartedHead returns the head_sha of the NEWEST
// implement_review_started entry for the given stage, and whether ANY such entry
// exists. It powers the fixup re-review backstop's conservative empty-head skip
// (#1932): a found entry whose head_sha is "" means the newest prior review round
// was unkeyed, so the backstop cannot tell a missed re-review from an already-run
// one and fails closed. found==false means NO review ever started for the stage
// (the trace-time hook never fired at all), so the backstop proceeds. Newest is
// resolved by (Timestamp, Sequence) exactly like resolvePriorReviewedHeadSHA; an
// undecodable payload is skipped, and its empty-string head_sha is returned as-is
// (the found result still reflects the newest entry).
func newestImplementReviewStartedHead(entries []*audit.Entry, stageID uuid.UUID) (string, bool) {
	var newest *audit.Entry
	var newestSHA string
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
		if newest == nil || e.Timestamp.After(newest.Timestamp) ||
			(e.Timestamp.Equal(newest.Timestamp) && e.Sequence > newest.Sequence) {
			newest = e
			newestSHA = payload.HeadSHA
		}
	}
	if newest == nil {
		return "", false
	}
	return newestSHA, true
}

// newestFixupTriggeredSequence returns the Sequence of the newest
// stage_fixup_triggered entry for the given stage, and whether ANY such entry
// exists. Entries are append-ordered per ListForRunByCategory, so the last
// stage-matching entry is the newest — the same keep-the-last scan
// maybeRecoverFixupFailure uses. found==false means the stage has no fix-up
// trigger at all (a non-fix-up caller shape), and the #1957 same-pass guard
// then passes through.
func newestFixupTriggeredSequence(entries []*audit.Entry, stageID uuid.UUID) (int64, bool) {
	var seq int64
	found := false
	for _, e := range entries {
		if e.StageID != nil && *e.StageID == stageID {
			seq = e.Sequence
			found = true
		}
	}
	return seq, found
}

// implementReviewStartedAfter reports whether ANY implement_review_started entry
// for the given stage carries a Sequence strictly greater than seq — the #1957
// signal that this fix-up pass's trace-time review hook (#793) already
// dispatched its round (whatever SHA it keyed on) after the pass's newest
// stage_fixup_triggered entry.
func implementReviewStartedAfter(entries []*audit.Entry, stageID uuid.UUID, seq int64) bool {
	for _, e := range entries {
		if e.StageID == nil || *e.StageID != stageID {
			continue
		}
		if e.Sequence > seq {
			return true
		}
	}
	return false
}

// ResolveDeploymentFromPollState records a delegating deploy stage's
// terminal outcome once the deploy reconciler has polled the external
// GitHub Actions run to completion (#1386 / E23.6, ADR-038). It is the
// deploy-side analogue of ResolveReviewFromPollState: the deployreconciler
// owns the GitHub polling + conclusion→outcome mapping; this method owns the
// server-internal persistence — artifact, audit, trace event, stage
// transition, and run advance — so all of it stays in the server package.
//
// Steps:
//  1. Re-read the stage; no-op when it is no longer parked at
//     awaiting_deployment (a webhook callback or an earlier tick already
//     resolved it — the resolve is idempotent).
//  2. Persist the deployment artifact (artifact.KindDeployment), deduped on
//     (stage_id, content_hash) exactly like handleShipDeployment so a repeat
//     tick before the transition lands does not double-write. Its sha is the
//     polled run's head_sha when that is a full commit SHA (E35.2 / #1599).
//  3. Append the deployment_outcome_recorded audit entry (same payload shape
//     the webhook callback writes, for consistent issue-comment rendering)
//     and the deploy_run trace event carrying the polled run's identity.
//  4. Transition awaiting_deployment → succeeded (outcome=succeeded) or →
//     failed (outcome=failed/partial; partial rides State=failed +
//     the artifact's outcome=partial per run.Stage.DeployOutcome's contract).
//  5. Advance the run so a terminal deploy stage completes the run.
//
// Best-effort audit: an audit-append failure WARN-logs and does NOT unwind
// the already-persisted artifact. A transition failure IS returned so the
// reconciler retries next tick.
func (s *Server) ResolveDeploymentFromPollState(ctx context.Context, runID, stageID uuid.UUID, outcome run.DeployOutcome, gitRef string, wr *githubclient.WorkflowRun) error {
	if s.cfg.RunRepo == nil || s.cfg.ArtifactRepo == nil || s.cfg.AuditRepo == nil {
		return errors.New("server: ResolveDeploymentFromPollState requires RunRepo, ArtifactRepo, and AuditRepo")
	}
	if !outcome.Valid() {
		return fmt.Errorf("server: ResolveDeploymentFromPollState invalid outcome %q", outcome)
	}

	stage, err := s.cfg.RunRepo.GetStage(ctx, stageID)
	if err != nil {
		return fmt.Errorf("resolve deployment from poll: get stage %s: %w", stageID, err)
	}
	if stage.State != run.StageStateAwaitingDeployment {
		// Already resolved by a prior tick or the webhook callback. Idempotent
		// no-op — the deploy executor never re-records a settled stage.
		return nil
	}

	externalURL := ""
	if wr != nil {
		externalURL = wr.HTMLURL
	}
	environment := s.deployEnvironmentForStage(ctx, runID, stageID)

	// Persist the deployment artifact (the durable carrier of the outcome —
	// partial/rolled_back are representable here even though the stage STATE
	// is only succeeded/failed). Mirrors handleShipDeployment's body shape.
	depBody := deploymentBody{
		Environment:    environment,
		Ref:            gitRef,
		ExternalRunURL: externalURL,
		Outcome:        string(outcome),
	}
	// The deployed commit (E35.2 / #1599). gitRef is the DISPATCH ref (e.g.
	// "main"), a symbolic name a post-deploy acceptance identity probe can
	// never match, so the resolved commit comes from the polled run's head_sha
	// — the commit the delegate workflow ran at. A malformed or empty head_sha
	// is omitted, never fatal: the artifact then carries no sha (byte-identical
	// to the pre-#1599 body) and a consuming acceptance stage fails closed.
	if wr != nil && isDeployCommitSHA(wr.HeadSHA) {
		depBody.SHA = strings.ToLower(wr.HeadSHA)
	}
	content, _ := json.Marshal(depBody)
	contentHash := sha256Hex(content)

	var artifactID uuid.UUID
	if existing, gerr := s.cfg.ArtifactRepo.GetByHash(ctx, stageID, contentHash); gerr == nil {
		artifactID = existing.ID
	} else if !errors.Is(gerr, artifact.ErrNotFound) {
		return fmt.Errorf("resolve deployment from poll: check existing artifact: %w", gerr)
	} else {
		created, cerr := s.cfg.ArtifactRepo.Create(ctx, artifact.CreateParams{
			StageID:     stageID,
			Kind:        artifact.KindDeployment,
			Content:     json.RawMessage(content),
			ContentHash: contentHash,
		})
		if cerr != nil {
			return fmt.Errorf("resolve deployment from poll: create artifact: %w", cerr)
		}
		artifactID = created.ID
	}

	systemKind := audit.ActorSystem
	outcomePayload, _ := json.Marshal(map[string]any{
		"run_id":           runID.String(),
		"stage_id":         stageID.String(),
		"artifact_id":      artifactID.String(),
		"content_hash":     contentHash,
		"environment":      environment,
		"ref":              gitRef,
		"sha":              depBody.SHA,
		"external_run_url": externalURL,
		"outcome":          string(outcome),
		"auth_method":      "reconciler",
	})
	if _, aerr := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  CategoryDeploymentOutcomeRecorded,
		ActorKind: &systemKind,
		Payload:   outcomePayload,
	}); aerr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"resolve deployment from poll: append outcome audit failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", aerr.Error()))
	}

	// deploy_run trace event: the governance record of the external run the
	// reconciler polled to terminal. Best-effort, like the outcome audit.
	var ghaRunID int64
	var conclusion, ghStatus string
	if wr != nil {
		ghaRunID, conclusion, ghStatus = wr.ID, wr.Conclusion, wr.Status
	}
	deployRunPayload, _ := json.Marshal(map[string]any{
		"run_id":           runID.String(),
		"stage_id":         stageID.String(),
		"gha_run_id":       ghaRunID,
		"external_run_url": externalURL,
		"conclusion":       conclusion,
		"status":           ghStatus,
		"outcome":          string(outcome),
	})
	if _, aerr := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  CategoryDeployRun,
		ActorKind: &systemKind,
		Payload:   deployRunPayload,
	}); aerr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"resolve deployment from poll: append deploy_run trace event failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", aerr.Error()))
	}

	if err := s.advanceDeployStageTerminal(ctx, stageID, outcome, conclusion); err != nil {
		return err
	}

	s.notifyStatusUpdate(ctx, runID, "deployment_recorded")
	s.advanceRunAfterReviewResolve(ctx, runID)
	return nil
}

// ResolveDeploymentRollbackFromPollState records a delegating deploy stage's
// ROLLBACK as terminal once the deploy reconciler has polled the rollback's
// external GitHub Actions run to completion (#1398 / E23.6, #1386 binding
// condition 2). It is the rollback-side analogue of ResolveDeploymentFromPollState:
// the deployreconciler owns the GitHub polling; this method owns the
// server-internal persistence — a rolled_back deployment artifact, the
// deployment_outcome_recorded + deploy_run trace + deployment_rollback_completed
// audit entries.
//
// Unlike the forward resolve, the deploy stage is ALREADY terminal
// (succeeded/failed) when a rollback is initiated, so this method does NOT
// transition the stage or advance the run. "Set DeployOutcome=rolled_back" is
// realized through the rolled_back deployment artifact + audit (DeployOutcome is
// in-memory only — no column per migration 0038), mirroring the webhook callback
// (deployment.go::handleShipDeployment with rollback_action=completed).
//
// Idempotency: a no-op when a deployment_rollback_completed entry already exists
// for the stage (a prior tick or the webhook callback already finalized the
// rollback). Best-effort audit: an audit-append failure WARN-logs and does NOT
// unwind the already-persisted artifact.
func (s *Server) ResolveDeploymentRollbackFromPollState(ctx context.Context, runID, stageID uuid.UUID, gitRef string, wr *githubclient.WorkflowRun) error {
	if s.cfg.RunRepo == nil || s.cfg.ArtifactRepo == nil || s.cfg.AuditRepo == nil {
		return errors.New("server: ResolveDeploymentRollbackFromPollState requires RunRepo, ArtifactRepo, and AuditRepo")
	}

	// Idempotency guard: if a rollback_completed entry already exists for this
	// stage, the rollback was already finalized (an earlier tick or the webhook
	// callback). Re-recording would double-write the artifact + audit.
	if entries, lerr := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, CategoryDeploymentRollbackCompleted); lerr == nil {
		for _, e := range entries {
			if e.StageID != nil && *e.StageID == stageID {
				return nil
			}
		}
	} else {
		// A read error is fail-open (proceed to record): a missed idempotency
		// check at worst double-writes a content-identical artifact, which the
		// hash dedup below collapses anyway.
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"resolve deployment rollback: read rollback_completed history failed; proceeding",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", lerr.Error()))
	}

	externalURL := ""
	if wr != nil {
		externalURL = wr.HTMLURL
	}
	environment := s.deployEnvironmentForStage(ctx, runID, stageID)

	// Persist the rolled_back deployment artifact — the durable carrier of the
	// rolled_back disposition. Deduped on (stage_id, content_hash) so a repeat
	// tick before the audit lands does not double-write. It deliberately
	// carries NO sha (E35.2 / #1599): the rollback workflow's head_sha is not
	// the deployed build, and a post-deploy acceptance stage must not read a
	// rolled-back record as a deployed identity.
	depBody := deploymentBody{
		Environment:    environment,
		Ref:            gitRef,
		ExternalRunURL: externalURL,
		Outcome:        string(run.DeployOutcomeRolledBack),
	}
	content, _ := json.Marshal(depBody)
	contentHash := sha256Hex(content)

	var artifactID uuid.UUID
	if existing, gerr := s.cfg.ArtifactRepo.GetByHash(ctx, stageID, contentHash); gerr == nil {
		artifactID = existing.ID
	} else if !errors.Is(gerr, artifact.ErrNotFound) {
		return fmt.Errorf("resolve deployment rollback: check existing artifact: %w", gerr)
	} else {
		created, cerr := s.cfg.ArtifactRepo.Create(ctx, artifact.CreateParams{
			StageID:     stageID,
			Kind:        artifact.KindDeployment,
			Content:     json.RawMessage(content),
			ContentHash: contentHash,
		})
		if cerr != nil {
			return fmt.Errorf("resolve deployment rollback: create artifact: %w", cerr)
		}
		artifactID = created.ID
	}

	systemKind := audit.ActorSystem
	outcomePayload, _ := json.Marshal(map[string]any{
		"run_id":           runID.String(),
		"stage_id":         stageID.String(),
		"artifact_id":      artifactID.String(),
		"content_hash":     contentHash,
		"environment":      environment,
		"ref":              gitRef,
		"external_run_url": externalURL,
		"outcome":          string(run.DeployOutcomeRolledBack),
		"auth_method":      "reconciler",
	})
	if _, aerr := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  CategoryDeploymentOutcomeRecorded,
		ActorKind: &systemKind,
		Payload:   outcomePayload,
	}); aerr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"resolve deployment rollback: append outcome audit failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", aerr.Error()))
	}

	// deploy_run trace event: the governance record of the rollback run the
	// reconciler polled to terminal. The actual conclusion is preserved here
	// even though the recorded outcome is always rolled_back.
	var ghaRunID int64
	var conclusion, ghStatus string
	if wr != nil {
		ghaRunID, conclusion, ghStatus = wr.ID, wr.Conclusion, wr.Status
	}
	deployRunPayload, _ := json.Marshal(map[string]any{
		"run_id":           runID.String(),
		"stage_id":         stageID.String(),
		"gha_run_id":       ghaRunID,
		"external_run_url": externalURL,
		"conclusion":       conclusion,
		"status":           ghStatus,
		"outcome":          string(run.DeployOutcomeRolledBack),
		"rollback":         true,
	})
	if _, aerr := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  CategoryDeployRun,
		ActorKind: &systemKind,
		Payload:   deployRunPayload,
	}); aerr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"resolve deployment rollback: append deploy_run trace event failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", aerr.Error()))
	}

	// deployment_rollback_completed: the terminal rollback marker, chaining the
	// deployment_rollback_initiated handle. This is what removes the stage from
	// the reconciler's rollback-pending scan on the next tick.
	rollbackPayload, _ := json.Marshal(map[string]any{
		"run_id":           runID.String(),
		"stage_id":         stageID.String(),
		"artifact_id":      artifactID.String(),
		"environment":      environment,
		"external_run_url": externalURL,
		"rollback_action":  "completed",
		"auth_method":      "reconciler",
	})
	if _, aerr := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  CategoryDeploymentRollbackCompleted,
		ActorKind: &systemKind,
		Payload:   rollbackPayload,
	}); aerr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"resolve deployment rollback: append rollback_completed audit failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", aerr.Error()))
	}

	// Refresh the sticky living-anchor comment so the rolled_back disposition
	// surfaces on the issue timeline. The stage is already terminal — no stage
	// transition, no run advance.
	s.notifyStatusUpdate(ctx, runID, "deployment_recorded")
	return nil
}

// advanceDeployStageTerminal transitions a parked deploy stage to its
// terminal state from the mapped outcome (#1386 / E23.6): succeeded →
// StageStateSucceeded; failed/partial → StageStateFailed (category C — the
// external pipeline, not a Fishhawk agent, produced the failure). A
// partial deploy is a failed STATE whose partial disposition rides the
// artifact's outcome field (run.Stage.DeployOutcome's contract). Shared by
// the reconciler resolve and the webhook callback so both surfaces map an
// outcome to a state identically.
func (s *Server) advanceDeployStageTerminal(ctx context.Context, stageID uuid.UUID, outcome run.DeployOutcome, conclusion string) error {
	switch outcome {
	case run.DeployOutcomeSucceeded:
		if _, err := s.cfg.RunRepo.TransitionStage(ctx, stageID, run.StageStateSucceeded, nil); err != nil {
			return fmt.Errorf("resolve deployment: awaiting_deployment → succeeded: %w", err)
		}
		return nil
	default:
		reason := fmt.Sprintf("external deploy pipeline reported %s (conclusion=%q)", outcome, conclusion)
		if _, err := run.FailStage(ctx, s.cfg.RunRepo, stageID, run.FailureC, reason); err != nil {
			return fmt.Errorf("resolve deployment: awaiting_deployment → failed: %w", err)
		}
		return nil
	}
}

// deploySpecStageForStage resolves the SPEC deploy stage the record side keys
// on for a SPECIFIC stage row (E23.19 / #2642). It loads the run and the stage
// row and delegates to the shared resolveDeploySpecStage, so the record keys on
// the SAME stage the gate that admitted the approval did — and, on a
// multi-deploy-stage workflow, on the stage actually being deployed (by its
// deploy ordinal) rather than the first deploy stage. (Distinct from
// deployStageForRun in deploy_rollback.go, which returns the persisted run.Stage
// ROW; this returns the parsed spec.Stage carrying the pre-flight constraints.)
// Best-effort: every failure (run/stage lookup failure, nil/absent spec, parse
// error, workflow not in spec, or a deploy ordinal with no spec counterpart)
// returns ok=false rather than erroring, since the environment label is
// best-effort and the authoritative outcome fields are external_run_url +
// outcome.
func (s *Server) deploySpecStageForStage(ctx context.Context, runID, stageID uuid.UUID) (spec.Stage, bool) {
	runRow, err := s.cfg.RunRepo.GetRun(ctx, runID)
	if err != nil {
		return spec.Stage{}, false
	}
	stage, err := s.cfg.RunRepo.GetStage(ctx, stageID)
	if err != nil {
		return spec.Stage{}, false
	}
	st, reason, _ := s.resolveDeploySpecStage(ctx, runRow, stage)
	return st, reason == deployStageResolveOK
}

// deployEnvironmentForStage resolves the environment label for a deploy record
// (E23.18 / #2324, stage-scoped E23.19 / #2642): the environment the operator
// ACTUALLY approved (deployApprovedEnvironment), falling back to the spec
// derivation (deployEnvironmentFromSpecStage) only when no explicit
// --environment= approval is recorded. Both deploy-record sites
// (ResolveDeploymentFromPollState and ResolveDeploymentRollbackFromPollState)
// call this so the deployment artifact body and the deployment_outcome_recorded
// audit carry the approved label, not a schema-order-derived one — and, on a
// multi-deploy-stage workflow, the label of the stage actually being deployed.
func (s *Server) deployEnvironmentForStage(ctx context.Context, runID, stageID uuid.UUID) string {
	if env := s.deployApprovedEnvironment(ctx, runID, stageID); env != "" {
		return env
	}
	return s.deployEnvironmentFromSpecStage(ctx, runID, stageID)
}

// deployApprovedEnvironment returns the environment the operator approved on the
// deploy stage (E23.18 / #2324): the LAST APPROVE decision carrying an explicit
// `--environment=` flag, re-checked for membership against the deploy stage's
// last-wins allowed_environments — the SAME fold the gate admitted it against
// (lastWinsAllowedEnvironments). Returns "" (meaning "no explicit operator
// choice recorded", the caller then falls back to the derivation) when:
//   - ApprovalRepo is not wired, or ListForStage errors (best-effort);
//   - no APPROVE approval carries an `--environment=` flag (a reject-decision
//     flag and a flag-less approve are both ignored);
//   - the approved value is not a member of the gate's allow-list (a value the
//     gate would have refused must never be published);
//   - the deploy stage's spec cannot be resolved at record time (fail-closed:
//     this audit surface carries operator-controlled input, so a value that
//     cannot be re-validated against the gate's allow-list must never be
//     published — #2324 high/security).
//
// Last-approve-wins mirrors the gate: the approval that advanced the stage is
// the one that passed the pre-flight, and ListForStage is submitted_at-ascending
// (approval.Repository contract).
func (s *Server) deployApprovedEnvironment(ctx context.Context, runID, stageID uuid.UUID) string {
	if s.cfg.ApprovalRepo == nil {
		return ""
	}
	approvals, err := s.cfg.ApprovalRepo.ListForStage(ctx, stageID)
	if err != nil {
		return ""
	}
	env := ""
	for _, a := range approvals {
		if a.Decision != approval.DecisionApprove {
			continue
		}
		if a.Comment == nil {
			continue
		}
		if e := parseEnvironmentFlag(*a.Comment); e != "" {
			env = e
		}
	}
	if env == "" {
		return ""
	}
	// Re-check the approved environment against the gate's last-wins allow-list —
	// the SAME fold the gate admitted it against. This is an audit surface
	// carrying operator-controlled input, so a validation that cannot RUN must
	// fail CLOSED: an unresolvable spec (ok=false — absent/unparseable at resolve
	// time) returns "" rather than publishing the unchecked value (#2324
	// high/security), and the caller falls back to the (also-spec-derived)
	// derivation. When the spec resolves, a non-member likewise returns "" so an
	// environment the gate would have refused is never published.
	st, ok := s.deploySpecStageForStage(ctx, runID, stageID)
	if !ok {
		return ""
	}
	allowed := lastWinsAllowedEnvironments(st)
	if len(allowed) > 0 && !sliceContains(allowed, env) {
		return ""
	}
	return env
}

// deployEnvironmentFromSpecStage derives the deployed environment label from the
// run's cached workflow spec — the deploy stage's FIRST allowed_environments
// entry, resolved for THIS stage row (E23.19 / #2642). This is the FALLBACK used
// by deployEnvironmentForStage only when no explicit `--environment=` approval is
// recorded (the genuinely single-environment case); it is NOT the primary
// answer, and it does NOT reflect the operator's choice on a multi-environment
// stage. First-wins here is retained deliberately as the #2218-characterized
// fallback fold (a duplicate-kind document reports its first entry). Best-effort:
// an unparseable/absent spec yields "" rather than failing the resolve, since the
// authoritative outcome fields are external_run_url + outcome, not the
// environment label.
func (s *Server) deployEnvironmentFromSpecStage(ctx context.Context, runID, stageID uuid.UUID) string {
	st, ok := s.deploySpecStageForStage(ctx, runID, stageID)
	if !ok {
		return ""
	}
	for _, c := range st.Constraints {
		if len(c.AllowedEnvironments) > 0 {
			return c.AllowedEnvironments[0]
		}
	}
	return ""
}

// pickRedactedTraceHash walks the run's trace_uploaded audit entries
// and returns the most recent redacted variant's content hash for
// the given stage. Returns false when none match.
//
// The audit entries are sequence-ascending (per ListForRunByCategory's
// contract), so we iterate in reverse to find the latest match.
func pickRedactedTraceHash(entries []*audit.Entry, stageID uuid.UUID) (string, bool) {
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if e.StageID == nil || *e.StageID != stageID {
			continue
		}
		var payload struct {
			Variant     string `json:"variant"`
			ContentHash string `json:"content_hash"`
		}
		if err := json.Unmarshal(e.Payload, &payload); err != nil {
			continue
		}
		if payload.Variant != string(tracestore.VariantRedacted) {
			continue
		}
		if len(payload.ContentHash) != 64 {
			continue
		}
		return payload.ContentHash, true
	}
	return "", false
}

// gateAcceptanceTranscriptFromSummary maps the acceptance_outcome_recorded
// `transcript` block (E72.5 / #3329) onto the review-prompt projection. Rows
// are carried only when the backend did NOT withhold them; a failed row's
// failing request (the LAST recorded request, per the one rule
// summarizeAcceptanceTranscript applies) becomes the three Failing* fields.
func gateAcceptanceTranscriptFromSummary(sum *acceptanceTranscriptSummary) *prompt.GateAcceptanceTranscript {
	out := &prompt.GateAcceptanceTranscript{ArtifactID: sum.ArtifactID, SummarySuppressed: sum.SummarySuppressed}
	if sum.SummarySuppressed != "" {
		return out
	}
	for _, c := range sum.Criteria {
		row := prompt.GateAcceptanceTranscriptCriterion{ID: c.ID, Outcome: c.Outcome, RequestCount: c.RequestCount}
		if c.FailingRequest != nil {
			row.FailingMethod = c.FailingRequest.Method
			row.FailingPath = c.FailingRequest.Path
			row.FailingStatus = c.FailingRequest.Status
		}
		out.Criteria = append(out.Criteria, row)
	}
	return out
}

// missingTraceUploadDeps names the trace-upload dependencies that are nil, in
// a fixed order so the message and its `reason` detail are deterministic.
//
// handleShipTrace refuses when ANY of the three is nil. The `||` chain knows
// exactly which one it tripped on; reporting all three made the operator
// eliminate two by hand — cross-referencing a signing_key_issued event and
// the audit chain — at the worst possible moment, because this 503 lands
// AFTER the agent has run to completion and been billed (E45.74 / #3599).
func missingTraceUploadDeps(cfg Config) []string {
	var missing []string
	if cfg.SigningRepo == nil {
		missing = append(missing, "signing")
	}
	if cfg.TraceStore == nil {
		missing = append(missing, "tracestore")
	}
	if cfg.AuditRepo == nil {
		missing = append(missing, "audit")
	}
	return missing
}

// traceUploadUnconfiguredMessage renders the refusal, naming the remedy for
// the common case.
//
// The remedy named for `tracestore` is FISHHAWKD_S3_BUCKET, deliberately NOT
// --dev-fixtures: dev fixtures do yield an in-memory trace store, but they
// ALSO deny every forge write (no branch push, no PR/MR), so pointing an
// operator there from a trace-storage error trades a loud failure for a quiet
// wrong outcome (E45.76 / #3601). signing and audit are repository wiring, so
// the message says so rather than naming an env var that does not exist.
func traceUploadUnconfiguredMessage(missing []string) string {
	msg := "trace upload is unconfigured: " + strings.Join(missing, ", ") +
		" not configured"
	for _, m := range missing {
		if m == "tracestore" {
			return msg + " (set FISHHAWKD_S3_BUCKET and its endpoint/region/credentials)"
		}
	}
	return msg + " (repository wiring)"
}
