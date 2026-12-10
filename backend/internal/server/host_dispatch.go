package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concurrency"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/runnerbackend"
)

// hostDispatchAnchorSource is the acceptance_dispatched payload discriminator
// identifying the host-dispatch marker as the emit site, distinguishing it from
// orchestrator.emitAcceptanceDispatched's backend-triggered entry (which carries
// no `source` field).
const hostDispatchAnchorSource = "host_dispatch"

// hostDispatchReasonDeployNotSucceeded is the `reason` detail on the
// post-deploy hold's 409 dispatch_not_admissible (E35.1 / #1598): the stage
// sits behind an earlier deploy stage that has not succeeded.
const hostDispatchReasonDeployNotSucceeded = "deploy_not_succeeded"

// hostDispatchReasonEarlierStageFailed is the `reason` detail on the
// failed-stage-ahead 409 dispatch_not_admissible (#4426): the stage is
// sequenced after a stage that FAILED while the run stayed non-terminal (the
// category-C infrastructure park), so retrying or cancelling the failed stage
// comes first.
const hostDispatchReasonEarlierStageFailed = "earlier_stage_failed"

// hostDispatchReasonFanInVerifyPending is the `reason` detail on the
// decomposed-parent fan-in verify hold's 409 dispatch_not_admissible (#4846):
// a top-level decomposed parent's PENDING acceptance stage is held until its
// consolidated head's fan-in merge-candidate verify settles.
const hostDispatchReasonFanInVerifyPending = "fan_in_verify_pending"

// HostAdmissionHold is the interim host-dispatch admission hold (E85.11 /
// #4330; Config.HostAdmissionHold). Held reports whether the measured host's
// memory pressure holds NEW admissions at now and a human-readable reason.
// Host is the label of the host whose pressure the hold measured (#5619), in
// the marker's {"host"} vocabulary; "" reads as concurrency.UnknownHost.
// Which markers a held hold refuses is hostAdmissionHoldApplies. Production
// is *opsmonitor.AdmissionHold, whose Held also reads false once the ops
// monitor has not updated it for 3 x its effective interval, so a dead
// ticker cannot pin it. INTERIM: ADR-100's adaptive concurrency controller
// absorbs it.
type HostAdmissionHold interface {
	Held(now time.Time) (held bool, reason string)
	Host() string
}

// measuredAdmissionHost is the hold's measured-host label, with "" read as
// concurrency.UnknownHost.
func measuredAdmissionHost(measured string) string {
	if measured == "" {
		return concurrency.UnknownHost
	}
	return measured
}

// hostAdmissionHoldApplies reports whether a held HostAdmissionHold refuses a
// marker (#5619). A marker naming the measured host is held. A marker naming
// NO host (concurrency.UnknownHost: a bodyless or pre-#4212 client) is held
// too, fail-closed, because it cannot show that it spawns elsewhere. Any
// other label is NOT held: that host's memory was not measured. An
// UNRESOLVED measured host ("" or concurrency.UnknownHost) has nothing to
// compare with, so it holds EVERY marker, also fail-closed.
func hostAdmissionHoldApplies(measured, requested string) bool {
	measured = measuredAdmissionHost(measured)
	if measured == concurrency.UnknownHost {
		return true
	}
	return requested == measured || requested == concurrency.UnknownHost
}

// hostDispatchHoldRetry is the `retry` detail on the 409
// host_memory_pressure refusal.
const hostDispatchHoldRetry = "re-dispatch once the ops monitor clears the condition"

// hostDispatchResponse is the 200 body of the host-dispatch marker endpoint
// (#1912). Transitioned is true when this call drove the stage
// pending|awaiting_host_dispatch → dispatched (the spawn marker), false on the
// idempotent no-op path (the stage was already 'dispatched' — a legal manual
// re-dispatch of a stage whose spawned runner died). StageState is the stage's
// state after the call.
//
// BaseBranch (#2363) is the branch a DECOMPOSED FAN-OUT CHILD must spawn
// against: the parent's consolidated branch, returned only once every
// dependency slice this child declares is provably merged onto it. It is
// omitted (empty) for every other caller — a non-decomposed run, the parent's
// own re-dispatch, and a wave-0 child declaring no dependencies — and those
// callers keep whatever base they had. The server is the authority on the
// per-wave re-base; the client derives nothing.
//
// Concurrency (#3964 / ADR-087) is present only on a GROUPED admission (the
// stage took a concurrency slot): its group, limit, and whether/how long it
// queued first. With a slot store wired every stage on the admitting arm is
// grouped (it holds a host capacity slot, ADR-094 D4 / #4241), so it is
// omitted only on the nil-store and idempotent arms.
//
// CapacityWarning (ADR-094 A5) is present only on a grouped admission whose
// request sent a capacity that differs from the host's governing capacity:
// it names both values and the governing source. The request's capacity is
// validated but never sizes admission.
//
// AllStop / AllStopUnavailable (ADR-151 D5, #5710) ride ONLY the idempotent
// {transitioned:false} arms (the early already-dispatched arm and the
// post-CAS StageStateChangedError re-load arm): the stops binding the run's
// repository under the caller-aware render, or all_stop_unavailable when the
// stop read failed. The marker still answers 200 there (slot waiters
// recognise their own admission by it); the MCP client turns either field
// into a refusal, so no spawner re-spawns a dead runner under a stop.
type hostDispatchResponse struct {
	Transitioned       bool                     `json:"transitioned"`
	StageState         string                   `json:"stage_state"`
	BaseBranch         string                   `json:"base_branch,omitempty"`
	Concurrency        *hostDispatchConcurrency `json:"concurrency,omitempty"`
	CapacityWarning    *hostCapacityWarning     `json:"capacity_warning,omitempty"`
	AllStop            *allStopBlock            `json:"all_stop,omitempty"`
	AllStopUnavailable bool                     `json:"all_stop_unavailable,omitempty"`
}

// handleHostDispatchStage implements
// POST /v0/runs/{run_id}/stages/{stage_id}/host-dispatch (#1912).
//
// It is the SPAWN MARKER for a runner_kind-locked-local run: the backend cannot
// spawn the host-local runner (ADR-024), so orchestrator.dispatchStage parks an
// agent stage at 'awaiting_host_dispatch' rather than 'dispatched'. The MCP
// host-spawn verbs (fishhawk_run_stage, fishhawk_dispatch_stage,
// fishhawk_drive_run) call this endpoint fail-closed IMMEDIATELY BEFORE spawning
// the runner, so post-#1912 'dispatched' unambiguously means "a spawn attempt
// exists". It CAS-transitions {pending, awaiting_host_dispatch} → dispatched:
//
//   - awaiting_host_dispatch → dispatched: the parked-local common case.
//   - pending → dispatched: the first plan-stage spawn, which today sits at
//     'pending' until trace time (the local first-stage semantics, #1030) —
//     marking it here stamps the spawn signal at spawn time.
//
// Concurrency groups (#3964 / ADR-087, ADR-094 D4/D5 / #4241): with
// Config.Concurrency wired, EVERY stage on the admitting arm is grouped: it
// holds one slot of host:<host>:capacity at the host's GOVERNING capacity
// (ADR-094 A5: the fresh dispatcher declaration for the run's account and
// this label, else fishhawkd's --default-host-capacity, else 3; the
// request's capacity is validated and, when it differs, answered with a
// capacity_warning) plus its type's default groups (local-implement:<host> for an
// implement, local-verify:<host> for a merge-candidate verify pass) plus any
// spec-declared groups. It takes that CAS only when every group of its set
// has a free slot; otherwise it is QUEUED — 409 concurrency_slot_queued, the
// stage left untouched at awaiting_host_dispatch. See stage_concurrency.go.
//
// Idempotent: a stage already 'dispatched' returns 200 {transitioned:false} — a
// spawned runner died and the operator is re-dispatching, which the caller
// proceeds on. A running/terminal/awaiting_* gate state returns 409
// dispatch_not_admissible so a live or settled stage can never be re-marked.
//
// Eligibility (the #1912 fix-up): before the state CAS the endpoint validates
// that the target is a legitimate host-spawn — the marker's 'dispatched'
// meaning is only sound for a stage the backend would PARK for a host spawn.
// A run LOCKED to a non-local runner_kind (github_actions), a human-executed
// stage, and an auto-merge check-gate review stage each return 409
// dispatch_not_admissible: none is ever host-spawned, so marking it 'dispatched'
// would misrepresent state and could wedge the stage.
//
// Post-deploy hold (E35.1 / #1598, ADR-053; widened E35.3 / #1600): a stage in
// either admissible arm — `pending` or `awaiting_host_dispatch` — sequenced
// behind a deploy stage that has not SUCCEEDED (in flight, failed or cancelled)
// returns 409 dispatch_not_admissible with reason deploy_not_succeeded, leaving
// the stage state unchanged — the same orchestrator.DeployAheadNotSucceeded
// predicate Orchestrator.Advance enforces. The idempotent `dispatched` arm is
// deliberately NOT checked (a dead-runner re-spawn of an already-marked stage).
// A stage-list read error there answers 500 dependency_check_failed.
//
// Failed-stage-ahead refusal (#4426): on the same two admissible arms, and
// reusing the post-deploy hold's one stage-list read, a stage sequenced after
// a FAILED stage returns 409 dispatch_not_admissible with reason
// earlier_stage_failed (details failed_stage_id, failed_stage_type,
// failure_category), leaving the stage state unchanged. It mirrors
// Orchestrator.Advance, which never dispatches past a failed stage. Before
// #4426 a failed stage made its run terminal, so the terminal-run refusal
// covered it; a parked category-C failure (#4356 acceptance, #4426 implement)
// leaves the run running, so this refusal is what keeps a downstream stage
// from being host-spawned while the failed stage awaits a retry. The
// idempotent `dispatched` arm is unchanged, exactly like the deploy hold.
//
// Campaign dispatch hold (E83.100 / #4234): with Config.CampaignRepo wired,
// an IMPLEMENT stage in either admissible arm whose run (or nearest
// campaign-linked ancestor, via DecomposedFrom / ParentRunID) is a campaign
// item under an active hotfix hold returns 409 campaign_dispatch_held, at the
// same point as the host memory hold below, so it commits nothing. Expedited
// items are exempt; an unresolvable ancestry is held while a campaign on the
// stage's repository, in the stage's account or untenanted, holds
// dispatches (admitted when none does); a read error is 500
// dependency_check_failed and an unrecordable release 503
// campaign_audit_unavailable (guardCampaignDispatchHold).
//
// Operator per-run dispatch hold (E110.50 / #5486): a stage of ANY type in
// either admissible arm whose run, or any DecomposedFrom / ParentRunID
// ancestor within maxCampaignAncestorDepth hops, carries an active operator
// dispatch hold (an active episode: the latest run_dispatch_hold_set row not
// ended by a run_dispatch_hold_cleared row stamped for it, or by a newer
// legacy unstamped one; an until_merged hold whose targets all merged is
// released by the marker's own write-capable read first, #4762) returns a
// plain 409 run_dispatch_held, after
// the state switch and the repository all stop (#5710), and BEFORE the
// fan-in verify hold, the superseded
// pass, the host memory hold, the campaign dispatch hold and the CAS / slot
// admission, so it commits nothing and takes no queue row; an MCP slot waiter
// re-POSTing the marker stops on it. The idempotent `dispatched` arm is
// exempt. A hold read error answers 500 dependency_check_failed. There is no
// per-dispatch override: POST /v0/runs/{held_run_id}/dispatch-hold action
// clear is the operator's audited override (guardRunDispatchHold).
//
// Repository all stop (ADR-151 D5, E116.1 / #5710): a stage of ANY type in
// either admissible arm whose run's repository is bound by an engaged stop
// (allstop.Binds over the run's admission scope: an untenanted run sees every
// partition's stops) answers 409 repository_all_stop, or 503
// repository_all_stop_unavailable when the stop read fails, right after the
// state switch and BEFORE the operator per-run dispatch hold, the fan-in
// verify hold, the superseded pass, the host memory hold, the campaign
// dispatch hold and the CAS / slot admission, so it commits nothing and takes
// no queue row. A refused local stage stays awaiting_host_dispatch, and the
// host dispatcher re-posts it on its first tick after the release. The
// idempotent `dispatched` arm (and the post-CAS StageStateChangedError
// re-load arm) still answers 200 {transitioned:false} but carries the
// all_stop block (or all_stop_unavailable: true), which the MCP client turns
// into a refusal to re-spawn. A running or terminal stage keeps its 409
// dispatch_not_admissible. See guardRepositoryAllStop.
//
// Superseded merge-candidate pass (#4811): an IMPLEMENT stage in either
// admissible arm whose live verify-only pass was triggered for a head that a
// recorded head write sequenced after the trigger has since moved past is
// settled not_executed (the ADR-090 settle, pinned to the checked trigger)
// and answers 409 dispatch_not_admissible with reason
// merge_candidate_pass_superseded, after the state switch and BEFORE the host
// memory hold, so it never takes a slot. A malformed newest trigger reads as
// no pass (admitted); a stage-list or chain read error answers 500
// dependency_check_failed. The idempotent `dispatched` arm is untouched (a
// declared residual, #5164). See refuseSupersededMergeCandidatePass.
//
// Decomposed-parent fan-in verify hold (#4846): a top-level decomposed
// parent's acceptance stage on the PENDING arm only is refused 409
// dispatch_not_admissible with reason fan_in_verify_pending while the shared
// read-only orchestrator.DecomposedParentFanInHold predicate holds it (the
// consolidated head's fan-in merge-candidate verify has not settled, or the
// consolidated PR is not opened yet). It sits after the state switch and
// BEFORE the #4811 superseded-pass refusal. The refusal is PURELY READ-ONLY:
// no audit row, no CAS, no queued Advance and no DispatchConsolidatedReview;
// its only reads are the stage list, the children read and the hook's
// read-only forge compare, so two concurrent refusals are two identical reads
// that change nothing and need no bound. Release stays with the event-driven
// paths (children settle, then Advance starts the fan_in pass; the
// merge_candidate_verified report settles, then Advance). A wired children-read
// or hook error answers 500 dependency_check_failed, nothing written; a
// fail-open release's fan_in_verify_unavailable row is recorded only once
// the CAS has admitted the stage. awaiting_host_dispatch and dispatched are
// untouched (an operator re-open, run.FixupStage, tolerates only pending). See
// refuseFanInVerifyPending.
//
// Host memory hold (E85.11 / #4330, INTERIM until ADR-100's adaptive
// concurrency controller): with Config.HostAdmissionHold wired and held, a
// stage in either admissible arm — `pending` or `awaiting_host_dispatch` —
// returns 409 host_memory_pressure (details reason, retry, host,
// request_host) AFTER every eligibility and dependency guard and BEFORE the
// CAS / slot admission, so it commits no transition and no queue row. The
// hold is keyed to the host whose memory was measured (#5619): it refuses a
// marker naming that host or no host, and every marker when the measured host
// is unresolved; any other host's marker is admitted with a WARN (see
// hostAdmissionHoldApplies). The body is therefore parsed, and a malformed one
// answers 400 validation_failed, whenever the hold or a slot store is wired.
// The idempotent `dispatched` arm is deliberately NOT checked (a spawn attempt
// already exists), and nothing in flight is refused or killed. A plain 409,
// not the queued one: an MCP slot waiter stops on it and the operator
// re-dispatches.
//
// Decomposed-parent acceptance (#4080): an ACCEPTANCE stage of a run that has
// decomposed children returns 409 acceptance_integration_incomplete — on every
// state arm, idempotent included, and leaving the stage untouched — unless the
// parent's newest slices_integrated covers EVERY child, every child succeeded,
// and a consolidated branch is recorded (guardDecomposedParentAcceptance). It
// stands down on a deployment with no slice-integration authority (no GitHub
// client / no installation id), where no such record is ever written. A
// children-list or audit read error answers 500 dependency_check_failed.
//
// Dev mode (E72.13 / #3500): a daemon with a dev-only surface mounted
// (Config.DevFixtures / Config.DevStubForge — what `scripts/dev preview`
// runs) refuses EVERY caller, identity-independent, with 403
// host_dispatch_refused_dev_mode and a host_dispatch_refused audit row, BEFORE
// the auth ladder and every dependency guard. The acceptance agent's escape
// did not depend on which credential it held, so the marker refuses an
// anonymous caller, an fhm_ token and a write:runs operator token identically;
// only the run_id/stage_id parse precedes it, so a malformed id still answers
// 400. The stage row is never read on that path, so its state is untouched.
// A production daemon (no dev surface) never enters the branch and its
// 401/403 ladder below is byte-identical to pre-#3500.
//
// Auth mirrors the reap-failure endpoint: an authenticated identity carrying
// write:runs. Anonymous → 401; an authenticated token without write:runs → 403;
// a cookie session with an empty TokenID is not scope-gated (matching the
// sibling write handlers). The operator/MCP token that drives dispatch already
// carries write:runs, so the auth-change impact inventory is empty.
func (s *Server) handleHostDispatchStage(w http.ResponseWriter, r *http.Request) {
	if s.devModeActive() {
		runID, stageID, ok := s.parseHostDispatchIDs(w, r)
		if !ok {
			return
		}
		s.refuseHostDispatchDevMode(w, r, runID, stageID)
		return
	}

	// Auth ladder BEFORE the nil-dependency guard (the #1915 revive convention)
	// so an anonymous caller gets 401 rather than a 503 that would leak
	// configuration state before authentication.
	id := IdentityFrom(r.Context())
	if id.IsAnonymous() {
		s.writeError(w, r, http.StatusUnauthorized, "authentication_required",
			"an authenticated token is required", nil)
		return
	}
	if id.TokenID != "" && !hasScope(id, "write:runs") {
		s.writeError(w, r, http.StatusForbidden, "insufficient_scope",
			"token is missing required scope: write:runs",
			map[string]any{"required_scope": "write:runs"})
		return
	}

	if s.cfg.RunRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "host_dispatch_unconfigured",
			"host-dispatch endpoint requires a configured run repository", nil)
		return
	}

	runID, stageID, ok := s.parseHostDispatchIDs(w, r)
	if !ok {
		return
	}

	// Optional {"host", "admission_nonce", "capacity"} body (#3964, #4241):
	// the client's host label keys the host groups, a slot waiter's nonce is
	// recorded on the slot it is admitted to, and the capacity is validated
	// but no longer sizes the host capacity group (ADR-094 A5: it only
	// decides the capacity_warning). The host label also keys the host
	// memory hold (#5619). Parsed only when a slot store or the memory hold
	// is wired (with both nil the marker keeps ignoring the body),
	// after the dev-mode refusal, the auth ladder and the id parse, and
	// before any stage read — a 400 leaves the stage untouched.
	body := hostDispatchRequest{host: concurrency.UnknownHost}
	if s.cfg.Concurrency != nil || s.cfg.HostAdmissionHold != nil {
		if body, ok = s.parseHostDispatchBody(w, r); !ok {
			return
		}
	}
	host, nonce := body.host, body.nonce

	// Fence against a concurrent acceptance-admission short-circuit walk (#1936).
	// When an orchestrator is wired, acquire the SAME per-stage admission lock
	// TryShortCircuitAcceptance holds across its read -> admissibility-check -> walk,
	// and hold it here across the stage load -> eligibility checks -> CAS. This
	// closes the mid-walk window: the marker can no longer observe a walk-intermediate
	// 'dispatched' and return the idempotent {transitioned:false} proceed while the
	// walk continues to succeeded. It instead either waits for the walk to complete
	// (then observes the settled stage and 409s dispatch_not_admissible — the MCP
	// verb's fail-closed marker handling spawns nothing) or wins the CAS first (then
	// the late admission re-reads 'dispatched' under the lock and no-ops, since
	// 'dispatched' is non-admissible post-#1936). When Orchestrator is nil the
	// admission endpoint never walks, so no lock is taken and behavior is unchanged.
	// Held via defer through the response write — the response touches no stage
	// state, so the extra hold is harmless, while defer guarantees no early-return
	// path leaks the lock and wedges the stage forever.
	//
	// Pool use (#3964 approval condition 4): this lock is a process-local
	// sync.Mutex — it holds NO pooled connection and NO transaction. Every read
	// below borrows and returns its own connection, and a grouped admission
	// (concurrency.Store.Admit) runs as ONE transaction on ONE connection that
	// never waits on another admission (a group try-lock miss answers queued).
	// Full lock order: this admission mutex → the group advisory lock → the
	// stage row (FOR UPDATE) → the run row (only on paths that already take
	// stage-then-run; Admit itself never locks a run row).
	//
	// postUnlock hooks (#4811) run AFTER the fence below is released: this
	// defer is registered first, so it runs last (defers are LIFO). The
	// superseded-pass refusal queues its Orchestrator.Advance here, because
	// Advance never runs under the admission lock.
	var postUnlock []func()
	defer func() {
		for _, f := range postUnlock {
			f()
		}
	}()
	if s.cfg.Orchestrator != nil {
		unlock := s.cfg.Orchestrator.LockStageAdmission(stageID)
		defer unlock()
	}

	// Load the stage and validate the (run_id, stage_id) handle: a stage whose
	// run_id differs from the path does not exist AT THIS PATH → 404.
	stage, err := s.cfg.RunRepo.GetStage(r.Context(), stageID)
	if err != nil {
		s.writeError(w, r, http.StatusNotFound, "stage_not_found",
			"stage does not exist", map[string]any{"stage_id": stageID.String()})
		return
	}
	if stage.RunID != runID {
		s.writeError(w, r, http.StatusNotFound, "stage_not_found",
			"stage does not belong to the supplied run",
			map[string]any{"stage_id": stageID.String(), "run_id": runID.String()})
		return
	}

	// Host-dispatch eligibility (#1912 fix-up): the marker stamps 'dispatched'
	// to mean "a host spawn attempt exists", which is only meaningful for a stage
	// the backend actually PARKS for a host-side spawn — an agent-executed stage
	// on a run destined for the LOCAL runner. Without these checks a write:runs
	// caller could mark a GitHub Actions stage, or a human/auto-merge review-gate
	// stage, 'dispatched' with no host spawn — breaking the meaning of
	// 'dispatched' and potentially wedging that stage. The two guards below
	// mirror the admission surface EXACTLY: orchestrator.dispatchStage's
	// park predicate (agent executor, not an auto-merge check-gate review) and
	// the MCP guardHostDispatch runner_kind posture (reject a run LOCKED to a
	// non-local kind; allow an un-resolved run, whose first host dispatch
	// auto-resolves it to local, and a locked-local run).
	runRow, err := s.cfg.RunRepo.GetRun(r.Context(), runID)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"could not load the stage's run to validate host-dispatch eligibility",
			map[string]any{"run_id": runID.String(), "error": err.Error()})
		return
	}
	// Admit a host spawn only when the resolved kind is KNOWN and host-dispatched
	// (local). This site rejects unknown resolved kinds too — a runner_kind
	// fishhawkd doesn't recognize is never a legitimate LOCAL host spawn — the
	// opposite unknown-kind posture from the MCP guardHostDispatch, which the
	// KindHostDispatched (hostDispatched, known) two-value shape keeps explicit.
	if runRow.RunnerKindResolved {
		if hostDispatched, known := runnerbackend.KindHostDispatched(runRow.RunnerKind); !known || !hostDispatched {
			s.writeError(w, r, http.StatusConflict, "dispatch_not_admissible",
				"run is locked to a non-local runner_kind; host-dispatch marks a LOCAL host spawn",
				map[string]any{"run_id": runID.String(), "runner_kind": runRow.RunnerKind})
			return
		}
	}
	// A TERMINAL run's stage is never host-spawned (#3964 fix-up). Cancel
	// (handleCancelRun) and a run failure transition only the run row, so a
	// stage parked at awaiting_host_dispatch — or one a slot waiter keeps
	// re-POSTing for, up to its 3h cap — would otherwise be admitted and
	// spawn a runner for a dead run. Refused before every state arm and any
	// slot admission, so the refusal commits nothing; the waiter stops on this
	// non-queued 4xx. This pre-read is the cheap early refusal (and the only
	// one on the idempotent already-dispatched arm, which does no CAS): the
	// admitting transaction re-checks liveness (#4035) — Admit's live-run CAS
	// on the grouped arm, StageLiveRunCASTransitioner on the bare arm — so a
	// run that goes terminal after this read is refused with the same 409.
	if runRow.State.IsTerminal() {
		s.writeTerminalRunRefusal(w, r, runID, runRow.State)
		return
	}
	if stage.ExecutorKind != run.ExecutorAgent || isAutoMergeReviewStage(stage) {
		s.writeError(w, r, http.StatusConflict, "dispatch_not_admissible",
			"stage is not an agent-executed host-spawn target (human or auto-merge review-gate stages are never host-spawned)",
			map[string]any{"stage_id": stageID.String(),
				"executor_kind": string(stage.ExecutorKind), "stage_type": string(stage.Type)})
		return
	}

	// Decomposition wave-order guard (#2546). For a fan-out child carrying
	// decomposed_from + slice_index this resolves the child's declared
	// dependencies from the parent's approved plan and refuses when a
	// dependency slice has not reached run state 'succeeded'. It sits AFTER the
	// eligibility checks and BEFORE the state switch/CAS below, inside the
	// held stage-admission lock, so a refusal commits NO state and the stage
	// stays parked at awaiting_host_dispatch. Non-child runs (the parent's own
	// re-dispatch, every non-decomposed run) take the inert admit path with no
	// extra reads. Fail-OPEN on ABSENT dependency data (no plan / no
	// decomposition / out-of-range slice — refusing there would wedge every
	// legitimate dispatch behind an unresolvable plan) but fail-CLOSED on an
	// ERRORED read (retryable 500, never a silent admit).
	//
	// Do NOT infer atomicity from the held stage-admission lock: that lock is
	// keyed to THIS stage and serializes no sibling-RUN write, so the guard's
	// sibling snapshot is not atomic with the CAS below. What makes the window
	// safe is that run state 'succeeded' is absorbing — see the "Atomicity of
	// the predicate vs the CAS (#2586)" section on guardDecompositionWaveOrder,
	// including the plan-revision window that argument does NOT cover.
	if depErr, derr := s.guardDecompositionWaveOrder(r.Context(), runRow); derr != nil {
		s.writeError(w, r, http.StatusInternalServerError, "dependency_check_failed",
			"could not resolve the run's decomposition dependencies to validate wave order",
			map[string]any{"run_id": runID.String(), "error": derr.Error()})
		return
	} else if depErr != nil {
		s.writeError(w, r, http.StatusConflict, "dependency_not_satisfied",
			depErr.message(), depErr.details())
		return
	}

	// Per-wave RE-BASE + integration guard (#2363). The wave-order guard above
	// proves every dependency slice SUCCEEDED; this proves they are MERGED. Run
	// state flips to succeeded before the between-wave integration merges the
	// slice branches, so a child admitted on state alone would spawn on a base
	// missing its predecessors' symbols (#1302). Admitting returns the parent's
	// consolidated branch as base_branch — the server, not the client, is the
	// authority on the re-base — and refusing 409 wave_not_integrated happens
	// HERE, before the state switch/CAS below, so a refusal commits NO state and
	// the child stays cleanly re-dispatchable once the sweeper integrates.
	//
	// A NON-EMPTY consolidated branch is deliberately not sufficient: the
	// coverage predicate is keyed to the DEPENDENCY SET, so a stale integration
	// (an earlier wave merged, this child's newly-succeeded dependency not) is
	// refused too. See resolveDependentChildBase.
	baseBranch, waveErr, werr := s.resolveDependentChildBase(r.Context(), runRow)
	if werr != nil {
		s.writeError(w, r, http.StatusInternalServerError, "dependency_check_failed",
			"could not resolve the parent's slice integration state to derive this child's base branch",
			map[string]any{"run_id": runID.String(), "error": werr.Error()})
		return
	}
	if waveErr != nil {
		s.writeError(w, r, http.StatusConflict, "wave_not_integrated",
			waveErr.message(), waveErr.details())
		return
	}

	// Decomposed-parent acceptance integration gate (#4080). A decomposed
	// PARENT's acceptance stage validates the consolidated branch, so spawning
	// it before the parent's newest slices_integrated covers EVERY child
	// validates a partial tree and fails as a wrong-tree false negative (run
	// f16f2e77: 3 of 4 slices integrated, 5/5 criteria failed). Refusing 409
	// acceptance_integration_incomplete HERE — after the wave guards, before
	// the post-deploy hold and the state switch/CAS, inside the held
	// stage-admission lock — commits NO state, so the stage stays parked and
	// re-dispatchable once the fan-in completes. Like the wave-order guard it
	// covers BOTH admissible arms AND the idempotent already-dispatched arm (a
	// dead-runner re-spawn must not validate a partial tree either). Inert for
	// every non-acceptance stage (no reads), every non-parent run, and a
	// deployment with no slice-integration authority (C3); fail-CLOSED on an
	// errored read. See guardDecomposedParentAcceptance.
	if accErr, aerr := s.guardDecomposedParentAcceptance(r.Context(), runRow, stage); aerr != nil {
		s.writeError(w, r, http.StatusInternalServerError, "dependency_check_failed",
			"could not read the decomposed parent's children or slices_integrated record to validate acceptance integration coverage",
			map[string]any{"run_id": runID.String(), "error": aerr.Error()})
		return
	} else if accErr != nil {
		s.writeError(w, r, http.StatusConflict, "acceptance_integration_incomplete",
			accErr.message(), accErr.details())
		return
	}

	// Post-deploy hold (E35.1 / #1598, ADR-053): the SAME predicate
	// Orchestrator.Advance enforces, so an operator dispatch cannot spawn a
	// stage the orchestrator is holding. A stage behind an earlier deploy stage
	// is admitted only once EVERY earlier deploy SUCCEEDED — in flight, failed
	// and cancelled all refuse. Failed matters here and not only in Advance:
	// ResolveDeploymentFromPollState commits the deploy's failure before the run
	// advance that fails the run, so a `failed` deploy under a still-`running`
	// run is a reachable window the terminal-run guard above does not cover.
	// Checked inside the held stage-admission lock and BEFORE the state
	// switch/CAS, so a refusal commits NO state and the stage stays in its
	// observed state. BOTH admissible arms are checked (E35.3 / #1600):
	// Orchestrator.Advance parks a stage at awaiting_host_dispatch only after
	// this same hold cleared, but post-deploy acceptance makes a re-open path
	// reachable that can park a stage there without passing Advance's hold, so
	// the marker re-checks rather than trusting that the park implies every
	// earlier deploy succeeded. The idempotent `dispatched` arm is deliberately
	// unchanged: a spawn attempt already exists and the caller is re-spawning a
	// dead runner.
	// Sequence 0 has nothing ahead of it, so it skips the read. Fail-CLOSED on a
	// stage-list read error (retryable 500), the wave-order guard's posture.
	// The list is hoisted into runStages so the #4846 fan-in verify hold below
	// reuses it rather than reading it again.
	var runStages []*run.Stage
	if (stage.State == run.StageStatePending || stage.State == run.StageStateAwaitingHostDispatch) && stage.Sequence > 0 {
		var lerr error
		runStages, lerr = s.cfg.RunRepo.ListStagesForRun(r.Context(), runID)
		if lerr != nil {
			s.writeError(w, r, http.StatusInternalServerError, "dependency_check_failed",
				"could not list the run's stages to check for an unsucceeded deploy stage or a failed stage ahead of this one",
				map[string]any{"run_id": runID.String(), "stage_id": stageID.String(), "error": lerr.Error()})
			return
		}
		if deploy := orchestrator.DeployAheadNotSucceeded(runStages, stage); deploy != nil {
			s.writeError(w, r, http.StatusConflict, "dispatch_not_admissible",
				"stage is held behind an earlier deploy stage that has not succeeded; it is dispatchable only once every earlier deploy stage succeeded",
				map[string]any{"stage_id": stageID.String(), "reason": hostDispatchReasonDeployNotSucceeded,
					"deploy_stage_id": deploy.ID.String(), "deploy_state": string(deploy.State)})
			return
		}
		// Failed-stage-ahead refusal (#4426): a parked category-C failure keeps
		// the run non-terminal, so the terminal-run guard above no longer
		// protects the stages sequenced after it. Same scope as the deploy hold
		// (both admissible arms, never the idempotent dispatched arm) and the
		// same posture as Orchestrator.Advance's walk, which never dispatches
		// past a failed stage. A failed deploy ahead answers deploy_not_succeeded
		// above; every other failed stage answers here.
		if failed := failedStageAhead(runStages, stage); failed != nil {
			category := ""
			if failed.FailureCategory != nil {
				category = string(*failed.FailureCategory)
			}
			s.writeError(w, r, http.StatusConflict, "dispatch_not_admissible",
				"stage is sequenced after a failed stage; retry or cancel the failed stage first",
				map[string]any{"stage_id": stageID.String(), "reason": hostDispatchReasonEarlierStageFailed,
					"failed_stage_id": failed.ID.String(), "failed_stage_type": string(failed.Type),
					"failure_category": category})
			return
		}
	}

	switch stage.State {
	case run.StageStateDispatched:
		// Idempotent no-op: a spawn attempt already exists. The manual
		// dead-runner re-dispatch lands here; the caller proceeds and re-spawns
		// — so it needs the derived base too, exactly as the transitioned arm.
		// Under a repository all stop it carries the all_stop block, so the
		// caller does NOT re-spawn (#5710); the state is left untouched.
		//
		// ADR-156 approval condition C1: a crash after the slot-grant CAS and
		// before its post-CAS re-check or undo leaves this stage dispatched; a
		// retry must not spawn its pass under a standing operator merge
		// window. The same undo and refusal as the post-CAS re-check apply. A
		// window refusal whose undo stopped after its verdict (no live trigger
		// left) is completed and refused too (#5753 fix-up F1).
		if s.refuseMergeWindowPassDispatched(w, r, runRow, stage, &postUnlock) { // ADR-156 C1 dispatched-arm window check
			return
		}
		s.writeHostDispatch(w, r, runRow, stageID, s.hostDispatchIdempotent(r, runRow, stage.State, baseBranch))
		return
	case run.StageStatePending, run.StageStateAwaitingHostDispatch:
		// Admissible: mark the spawn. Fall through to the CAS below.
	default:
		// running / any terminal / any awaiting_* gate state: a live or settled
		// stage can never be re-marked as a fresh spawn.
		s.writeError(w, r, http.StatusConflict, "dispatch_not_admissible",
			"stage is not in a host-dispatchable state",
			map[string]any{"stage_id": stageID.String(), "state": string(stage.State)})
		return
	}

	// Repository all stop (ADR-151 D5, #5710): the FIRST pre-admission hold,
	// after the state switch (so the idempotent dispatched arm above answers
	// 200 with the block instead) and BEFORE every later hold and the CAS /
	// slot admission, so a refused stage commits nothing and takes no queue
	// row. A read error fails closed with 503. See guardRepositoryAllStop.
	if s.guardRepositoryAllStop(w, r, runRow) {
		return
	}

	// Operator per-run dispatch hold (E110.50 / #5486): a hold on this run, or
	// on any DecomposedFrom / ParentRunID ancestor (at most
	// maxCampaignAncestorDepth hops), refuses EVERY stage type with a plain
	// 409 run_dispatch_held, so an MCP slot waiter stops. After the state
	// switch (the idempotent dispatched arm stays exempt, so in-flight work
	// is never touched) and the repository all stop, and BEFORE every later hold and the CAS / slot
	// admission, so a held stage commits nothing and takes no queue row. A
	// read error answers 500 dependency_check_failed. See run_dispatch_hold.go.
	if refusal := s.guardRunDispatchHold(r.Context(), runRow, stage); refusal != nil {
		s.writeCampaignSourceRefusal(w, r, refusal)
		return
	}

	// Decomposed-parent fan-in verify hold (#4846): a top-level decomposed
	// parent's PENDING acceptance stage is refused while the shared read-only
	// hold predicate holds it. Read-only (R7): the refusal writes nothing and
	// queues nothing. A fail-open release is recorded only after the CAS below
	// admits the stage (fanInRelease), so a request a later hold refuses or
	// queues records nothing. awaiting_host_dispatch is deliberately not
	// checked (an operator re-open's recovery path, #4846 R1).
	var fanInRelease orchestrator.FanInHold
	if stage.Type == run.StageTypeAcceptance && stage.State == run.StageStatePending {
		if s.refuseFanInVerifyPending(w, r, runRow, stage, runStages, &fanInRelease) {
			return
		}
	}

	// Superseded merge-candidate pass (#4811): an implement stage whose live
	// verify-only pass was triggered for a head the run has since moved past
	// is settled not_executed and refused, never spawned. Only the two
	// admissible arms reach here, and it precedes the host memory hold and the
	// CAS / slot admission, so a refusal never takes a slot.
	if s.refuseSupersededMergeCandidatePass(w, r, runRow, stage, &postUnlock) {
		return
	}

	// Operator merge window (ADR-156 D3, #5753): an implement stage whose
	// live non-fan_in verify pass targets a base with a standing window is
	// settled not_executed with the window's id (its entry returns to held
	// at its place) and refused before the CAS / slot admission, so no slot
	// is taken. The resolved pass is re-checked after the grant (X1).
	windowRefused, windowTarget := s.refuseMergeWindowPass(w, r, runRow, stage, &postUnlock)
	if windowRefused { // ADR-156 D3 slot-grant pre-check
		return
	}
	if hostDispatchAfterWindowPrecheck != nil {
		hostDispatchAfterWindowPrecheck(r.Context())
	}

	// Host memory hold (E85.11 / #4330, INTERIM): only the two admissible
	// arms reach here (the idempotent dispatched arm returned above), so the
	// hold refuses NEW admissions and nothing already spawned. Keyed to the
	// measured host (#5619, hostAdmissionHoldApplies): a marker for another
	// host is admitted and WARN-logged. Before the CAS / slot admission, so a
	// refusal commits no state.
	if s.cfg.HostAdmissionHold != nil {
		if held, reason := s.cfg.HostAdmissionHold.Held(time.Now()); held {
			measured := measuredAdmissionHost(s.cfg.HostAdmissionHold.Host())
			if hostAdmissionHoldApplies(measured, host) {
				s.writeError(w, r, http.StatusConflict, "host_memory_pressure",
					fmt.Sprintf("new host-dispatch admissions for host %q are held while its memory pressure is critical", measured),
					map[string]any{"stage_id": stageID.String(), "state": string(stage.State),
						"reason": reason, "retry": hostDispatchHoldRetry,
						"host": measured, "request_host": host})
				return
			}
			s.cfg.Logger.LogAttrs(r.Context(), slog.LevelWarn,
				"host dispatch: memory hold is held for another host; this marker is not held by it",
				slog.String("stage_id", stageID.String()), slog.String("run_id", runID.String()),
				slog.String("measured_host", measured), slog.String("request_host", host),
				slog.String("reason", reason))
		}
	}

	// Campaign dispatch hold (E83.100 / #4234): a campaign-level
	// PRE-admission refusal beside the host-memory hold, BEFORE the CAS /
	// slot admission, so a refusal commits no state and ADR-094's
	// resource-group admission is unchanged. Inert for every non-implement
	// stage and with no campaign repository. While a hotfix holds its
	// campaign, every NEW implement admission of the campaign's other items
	// (and their decomposed children) answers 409 campaign_dispatch_held; a
	// plain 409, so an MCP slot waiter stops. Expedited items are exempt.
	// A due hold is released here first. See campaign_dispatch_hold.go.
	expedited, holdRefusal := s.guardCampaignDispatchHold(r.Context(), runRow, stage)
	if holdRefusal != nil {
		s.writeCampaignSourceRefusal(w, r, holdRefusal)
		return
	}

	// CAS the observed state → dispatched under the row lock (production
	// postgresRepo). A concurrent writer that flipped the stage between the load
	// and this call refuses atomically with StageStateChangedError rather than
	// being stomped; we re-classify below. Production prefers the live-run
	// variant (StageLiveRunCASTransitioner, #4035), which also refuses a run
	// gone terminal since the pre-read with run.RunTerminalError. In-memory
	// fakes without either capability fall back to the plain table-validated
	// TransitionStage.
	//
	// Concurrency groups (#3964 / ADR-087): when a slot store is wired and the
	// stage resolves to a group, the bare CAS is replaced by Store.Admit, which
	// performs the SAME pinned CAS (with the same #4035 run-liveness read)
	// inside its admission transaction when a slot is free, or commits a FIFO
	// queue row and leaves the stage untouched when it is not (409
	// concurrency_slot_queued). Its drift refusal is the same
	// StageStateChangedError, reclassified below exactly as the bare CAS's.
	from := stage.State
	var updated *run.Stage
	var slot *hostDispatchConcurrency
	//
	// Every stage that reaches this arm with a slot store wired is grouped
	// (ADR-094 D4/D5, #4241): it holds one slot of host:<host>:capacity at
	// the host's governing capacity, resolved ONCE here before Admit
	// (ADR-094 A5, resolveHostLimits). The same resolved limits size every
	// other host-scoped group of the set (local-verify:<host>,
	// host:<host>:preview-target, ...; ADR-094 A6, applyHostGroupLimits). A
	// fresh declared host_implement_limit, else fishhawkd's
	// --default-host-implement-limit (ADR-154 D2), caps local-implement:<host>
	// (applyHostImplementCeiling), and a request capacity that differs from
	// the governing one is answered with capacity_warning on the 200 and on
	// the queued 409. The resolved provenance of EVERY group of the set
	// (stageGroupProvenance: the host rung per host-sized group, the A8
	// default preview-target included, spec or default for an implement group
	// the host value does not bind, spec for a repository group; on the
	// declaration rung the declaring token id; and a stale or dropped host
	// declaration that did not govern as ignored_declaration) is stamped on
	// the group requests, so Admit records it on each slot row (ADR-154 D3,
	// #5745), and is recorded on the queued and admitted audit rows (#5672).
	// The 200 block and the 409 details carry none of it.
	var groups []concurrency.GroupRequest
	var capWarning *hostCapacityWarning
	var prov map[string]hostLimitProvenance
	grouped := false
	if s.cfg.Concurrency != nil {
		limits := s.resolveHostLimits(r.Context(), runRow, host)
		capWarning = capacityWarning(body.capacity, limits)
		var rerr error
		var specSized map[string]bool
		groups, specSized, rerr = s.resolveStageConcurrencySet(r.Context(), runRow, stage, host, limits)
		groups = applyHostImplementCeiling(groups, host, limits.implementCeiling())
		grouped = true
		if rerr != nil {
			// Unreachable for a validated spec (ADR-094 A1 keys admit no ':'
			// in a host label, repository or group name). Fail closed: no
			// admission, no CAS.
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"could not resolve the stage's concurrency groups",
				map[string]any{"stage_id": stageID.String(), "error": rerr.Error()})
			return
		}
		prov = stageGroupProvenance(groups, host, limits, specSized)
		groups = withGroupProvenance(groups, prov)
	}
	liveCAS, isLiveCAS := s.cfg.RunRepo.(run.StageLiveRunCASTransitioner)
	switch cas, isCAS := s.cfg.RunRepo.(run.StageCASTransitioner); {
	case grouped:
		var queued bool
		updated, slot, queued, err = s.admitGroupedStage(w, r, stage, groups, host, nonce, expedited, capWarning, prov)
		if queued {
			return
		}
	case isLiveCAS:
		// Production postgresRepo: the CAS plus an in-transaction run-liveness
		// read (#4035), so a run that went terminal after the pre-read above
		// refuses with run.RunTerminalError instead of being admitted.
		updated, err = liveCAS.TransitionStageFromLiveRun(r.Context(), stageID, from, run.StageStateDispatched)
	case isCAS:
		updated, err = cas.TransitionStageFrom(r.Context(), stageID, from, run.StageStateDispatched, nil)
	default:
		updated, err = s.cfg.RunRepo.TransitionStage(r.Context(), stageID, run.StageStateDispatched, nil)
	}
	if err != nil {
		// The run went terminal between the pre-read and the admitting
		// transaction (#4035): the CAS rolled back, so answer the pre-read's
		// exact refusal and the slot waiter stops without spawning.
		var rte run.RunTerminalError
		if errors.As(err, &rte) {
			s.writeTerminalRunRefusal(w, r, runID, rte.State)
			return
		}
		// A concurrent writer changed the state under us. Re-load and honour the
		// same idempotency contract: if the winner already marked the spawn
		// (dispatched), return the benign no-op; otherwise the stage moved to a
		// non-admissible state → 409.
		var sce run.StageStateChangedError
		if errors.As(err, &sce) {
			if cur, gerr := s.cfg.RunRepo.GetStage(r.Context(), stageID); gerr == nil {
				if cur.State == run.StageStateDispatched {
					if s.refuseMergeWindowPassDispatched(w, r, runRow, cur, &postUnlock) { // ADR-156 C1 re-load dispatched-arm window check
						return
					}
					// The same idempotent arm as the early dispatched one,
					// so it carries the all_stop block too (V6b, #5710).
					s.writeHostDispatch(w, r, runRow, stageID, s.hostDispatchIdempotent(r, runRow, cur.State, baseBranch))
					return
				}
				s.writeError(w, r, http.StatusConflict, "dispatch_not_admissible",
					"stage is not in a host-dispatchable state",
					map[string]any{"stage_id": stageID.String(), "state": string(cur.State)})
				return
			}
		}
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"could not mark the stage dispatched",
			map[string]any{"stage_id": stageID.String(), "state": string(from), "error": err.Error()})
		return
	}

	// ADR-156 X1 (#5753): the grant committed, so re-read the pass's base
	// window under the base advisory lock. A window that opened before this
	// lock (before the CAS, or between it and here) undoes the grant: the
	// not_executed settle with the window id, FailStage C (releasing the
	// slot under the derived-holder rule) and the restore, then a 409 with
	// granted_then_undone, so the runner never spawns.
	if s.refuseMergeWindowPassAfterGrant(w, r, runRow, stage, windowTarget, &postUnlock) { // ADR-156 D3 slot-grant post-CAS re-check
		return
	}

	// The CAS admitted the stage, so a fail-open fan-in release (#4846) is now
	// certain: record its fan_in_verify_unavailable row (deduplicated per
	// stage and reason; a no-op for a zero, held or verified answer).
	if s.cfg.Orchestrator != nil {
		s.cfg.Orchestrator.RecordFanInHoldRelease(context.WithoutCancel(r.Context()), runRow, stage, fanInRelease)
	}

	// Acceptance spawn anchor (E64.53 / #3174). THIS is the site that marks a
	// real local spawn, so it is where the acceptance_dispatched anchor belongs
	// for a host-dispatched run. Before this, the only emit site was
	// orchestrator.Advance, which for a locked-local run fires at PARK time —
	// and the fix-up re-open path (reopenAcceptanceOnFixupPush →
	// run.ReopenAcceptanceStage) never calls Advance at all, so the acceptance
	// RE-dispatch wrote no new anchor and latestAcceptanceDispatchSeq stayed
	// pinned at the ORIGINAL dispatch. The verdict then bound to the PRE-fix-up
	// head, because acceptanceValidatedHeadSHA's `e.Sequence <= dispatchSeq`
	// bound filtered out the later fixup_pushed head. Emitting here makes every
	// local dispatch that TRANSITIONS the stage — first spawn, re-open spawn,
	// fix-up re-dispatch — advance the anchor.
	//
	// Deliberately NOT emitted on either idempotent {transitioned:false} arm
	// (the early already-dispatched arm above and the post-CAS
	// StageStateChangedError re-load arm): an anchor already exists from the
	// first mark, so that is not an anchorless spawn, and a fix-up re-opens the
	// stage to 'pending' — which makes the NEXT mark a real transition that DOES
	// emit.
	//
	// Runs INSIDE the held stage-admission lock (deferred through this response
	// write), so no concurrent admission walk interleaves between the CAS and
	// the anchor.
	if stage.Type == run.StageTypeAcceptance {
		s.emitHostDispatchAcceptanceAnchor(r.Context(), runID, stage)
	}

	s.writeHostDispatch(w, r, runRow, stageID, hostDispatchResponse{
		Transitioned:    true,
		StageState:      string(updated.State),
		BaseBranch:      baseBranch,
		Concurrency:     slot,
		CapacityWarning: capWarning,
	})
}

// writeHostDispatch confirms the local channel before releasing a spawn to the
// caller. Both a fresh grant and an authorized replay can be the first
// observation. A queued, stopped or undone grant cannot establish the channel.
func (s *Server) writeHostDispatch(w http.ResponseWriter, r *http.Request, row *run.Run, stageID uuid.UUID, resp hostDispatchResponse) {
	if !row.RunnerKindResolved && resp.AllStop == nil && !resp.AllStopUnavailable {
		resolver, ok := s.cfg.RunRepo.(runnerKindResolver)
		if !ok {
			s.writeError(w, r, http.StatusServiceUnavailable, "host_dispatch_unconfigured", "host dispatch requires runner kind resolution", nil)
			return
		}
		res, err := resolver.ResolveRunnerKind(r.Context(), row.ID, run.RunnerKindLocal)
		if err != nil {
			// The grant already committed. Replaying the marker retries the
			// confirmation before authorizing the caller to spawn.
			s.writeError(w, r, http.StatusInternalServerError, "internal_error", "could not confirm local runner kind", nil)
			return
		}
		s.emitRunnerKindReconcileAudit(r.Context(), row.ID, stageID, res)
		if res.Mismatch {
			s.writeError(w, r, http.StatusConflict, "dispatch_not_admissible",
				"run is locked to a non-local runner_kind; host-dispatch marks a LOCAL host spawn",
				map[string]any{"run_id": row.ID.String(), "runner_kind": res.Locked})
			return
		}
	}
	s.writeJSON(w, r, http.StatusOK, resp)
}

// guardRepositoryAllStop is the marker's repository all stop refusal
// (ADR-151 D5, #5710). It reads the stops binding runRow.Repo for the run's
// admission scope (runRow.AccountID: an untenanted run sees every partition's
// stops, a tenanted one its own partition's and the untenanted partition's)
// and, when any binds, answers 409 repository_all_stop under the caller-aware
// render. A read failure (or an unparseable run account) answers 503
// repository_all_stop_unavailable: the marker never admits on an unreadable
// record. It reports whether it wrote a refusal. Inert (false) without a
// store. It changes no state, so a refused stage keeps its observed state.
func (s *Server) guardRepositoryAllStop(w http.ResponseWriter, r *http.Request, runRow *run.Run) bool {
	stops, err := s.repositoryAllStop(r.Context(), runRow.AccountID, runRow.Repo)
	if err != nil {
		s.writeRepositoryAllStopUnavailable(w, r, runRow.Repo, err)
		return true
	}
	if len(stops) > 0 {
		s.writeRepositoryAllStop(w, r, runRow.Repo, stops)
		return true
	}
	return false
}

// hostDispatchIdempotent is the 200 {transitioned:false} body of both
// idempotent arms (the early already-dispatched arm and the post-CAS
// StageStateChangedError re-load arm). It carries the run's all_stop block,
// or all_stop_unavailable: true on a read failure (#5710), so the MCP
// client refuses to re-spawn under a stop; it transitions nothing either way.
func (s *Server) hostDispatchIdempotent(r *http.Request, runRow *run.Run, state run.StageState, baseBranch string) hostDispatchResponse {
	resp := hostDispatchResponse{
		Transitioned: false,
		StageState:   string(state),
		BaseBranch:   baseBranch,
	}
	resp.AllStop, resp.AllStopUnavailable = s.allStopStatusBlock(r.Context(), IdentityFrom(r.Context()), runRow.AccountID, runRow.Repo)
	return resp
}

// parseHostDispatchIDs parses the run_id / stage_id path values, answering
// 400 validation_failed (and returning ok=false) on a malformed one. Shared by
// the dev-mode refusal and the production path so both answer a bad id the
// same way.
func (s *Server) parseHostDispatchIDs(w http.ResponseWriter, r *http.Request) (runID, stageID uuid.UUID, ok bool) {
	runID, err := uuid.Parse(r.PathValue("run_id"))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"run_id must be a valid UUID",
			map[string]any{"field": "run_id", "got": r.PathValue("run_id")})
		return uuid.Nil, uuid.Nil, false
	}
	stageID, err = uuid.Parse(r.PathValue("stage_id"))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"stage_id must be a valid UUID",
			map[string]any{"field": "stage_id", "got": r.PathValue("stage_id")})
		return uuid.Nil, uuid.Nil, false
	}
	return runID, stageID, true
}

// emitHostDispatchAcceptanceAnchor writes the acceptance_dispatched audit entry
// that anchors a LOCAL acceptance dispatch to the moment of the spawn (E64.53 /
// #3174). The payload is compatible-plus-discriminator with
// orchestrator.emitAcceptanceDispatched's — the same stage_id/sequence/executor
// keys, plus a `source: "host_dispatch"` field so the two emit sites are
// distinguishable in the ledger.
//
// Best-effort, mirroring the orchestrator's posture: a nil AuditRepo skips with
// a WARN, and a failed append is logged at WARN and NEVER unwinds the CAS or
// changes the 200 response — the stage is genuinely dispatched, and refusing
// here would wedge it. A FIRST dispatch whose append fails leaves the stage
// anchorless, so the #3091 head_unresolved clamp records `undecidable`
// (fail-closed). A RE-dispatch whose append fails leaves the PREVIOUS episode's
// anchor on the chain, but that stale anchor is NO LONGER trusted: the resolver's
// episode-restart staleness guard (acceptanceValidatedHeadSHA, E64.54 / #3176)
// treats an anchor at or below the newest acceptance_reopened marker as
// unresolvable and clamps to undecidable. The remaining residual, narrower than
// #3174's, is an episode whose acceptance_reopened append ALSO failed (no restart
// marker on the chain) — unclosable by any write-based fix, since a write is what
// is failing.
func (s *Server) emitHostDispatchAcceptanceAnchor(ctx context.Context, runID uuid.UUID, stage *run.Stage) {
	if s.cfg.AuditRepo == nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"host-dispatch: AuditRepo not configured; skipping acceptance_dispatched anchor",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stage.ID.String()))
		return
	}
	payload, err := json.Marshal(map[string]any{
		"stage_id": stage.ID.String(),
		"sequence": stage.Sequence,
		"executor": string(stage.ExecutorKind),
		"source":   hostDispatchAnchorSource,
	})
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"host-dispatch: marshal acceptance_dispatched payload failed; anchor not written",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stage.ID.String()),
			slog.String("error", err.Error()))
		return
	}
	systemKind := audit.ActorSystem
	stageID := stage.ID
	if _, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  CategoryAcceptanceDispatched,
		ActorKind: &systemKind,
		Payload:   payload,
	}); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
			"host-dispatch: append acceptance_dispatched anchor failed; the acceptance verdict may bind to a stale or unresolvable head",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stage.ID.String()),
			slog.String("error", err.Error()))
	}
}

// writeTerminalRunRefusal answers the terminal-run 409. The handler's pre-read
// guard and the admitting transaction's run.RunTerminalError (#4035) both call
// it, so the two refusals are byte-identical on the wire.
func (s *Server) writeTerminalRunRefusal(w http.ResponseWriter, r *http.Request, runID uuid.UUID, state run.State) {
	s.writeError(w, r, http.StatusConflict, "dispatch_not_admissible",
		"run is "+string(state)+"; a terminal run's stage is never host-spawned",
		map[string]any{"run_id": runID.String(), "run_state": string(state)})
}

// refuseSupersededMergeCandidatePass is the host-dispatch marker's arm of the
// #4811 supersede (merge_candidate_supersede.go). It reports whether it wrote
// a response. It is inert, with no reads, for every non-implement stage; the
// core is inert without an AuditRepo. The handler's own stage ID is passed to
// the core, so a stage that is not the run's implement stage short-circuits
// before any write (approval condition D5).
//
// The handler holds the stage's raw admission lock, so with an Orchestrator
// wired the core runs on a context marked as holding it: nested fence
// acquisitions on this stage stay re-entrant.
//
//   - a detection read error (the stage list, R2, or the audit chain) and a
//     settle-time read error (approval condition D3) answer 500
//     dependency_check_failed, the stage untouched;
//   - a superseded pass answers 409 dispatch_not_admissible with reason
//     merge_candidate_pass_superseded. A settle that did not finish answers
//     the same 409 (fail-closed) with settle_step, plus left_state on
//     before_restore_failed;
//   - after settled or restore_failed (mergeCandidateSupersedeAdvances, the
//     producer arm's condition, approval condition D4), Orchestrator.Advance
//     is queued on *postUnlock, so it runs after the fence is released and
//     the 409 is written, on a context a client disconnect cannot cancel. It
//     is skipped when no Orchestrator is wired (approval condition D2);
//   - no stale pass answers false and the marker proceeds unchanged.
func (s *Server) refuseSupersededMergeCandidatePass(w http.ResponseWriter, r *http.Request,
	runRow *run.Run, stage *run.Stage, postUnlock *[]func()) bool {
	if stage.Type != run.StageTypeImplement {
		return false
	}
	ctx := r.Context()
	if s.cfg.Orchestrator != nil {
		ctx = withStageAdmissionHeld(ctx, stage.ID)
	}
	sup, err := s.supersedeStaleMergeCandidatePass(ctx, runRow.ID, stage.ID, "")
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "dependency_check_failed",
			"could not read the run's stages or merge-candidate chain to check the stage's verify pass against the run's head",
			map[string]any{"run_id": runRow.ID.String(), "stage_id": stage.ID.String(), "error": err.Error()})
		return true
	}
	if !sup.Superseded {
		return false
	}
	details := map[string]any{
		"stage_id":             stage.ID.String(),
		"reason":               hostDispatchReasonMergeCandidatePassSuperseded,
		"trigger_sequence":     sup.Stale.TriggerSequence,
		"expected_head_sha":    sup.Stale.ExpectedHead,
		"superseding_head_sha": sup.Stale.SupersedingHead,
		"superseding_category": sup.Stale.Source,
		"superseding_sequence": sup.Stale.SupersedingSequence,
		"settled":              sup.Settled,
	}
	if !sup.Settled {
		details["settle_step"] = mergeCandidateSettleStepName(sup.Step)
	}
	if sup.Step == mergeCandidateSettleBeforeRestoreFailed {
		details["left_state"] = string(sup.LeftState)
	}
	if mergeCandidateSupersedeAdvances(sup.Step) && s.cfg.Orchestrator != nil {
		runID := runRow.ID
		actx := context.WithoutCancel(r.Context())
		*postUnlock = append(*postUnlock, func() {
			if aerr := mergeCandidateSupersedeAdvance(actx, s, runID); aerr != nil {
				s.cfg.Logger.LogAttrs(actx, slog.LevelWarn,
					"host-dispatch: orchestrator advance after settling a superseded merge-candidate pass failed",
					slog.String("run_id", runID.String()),
					slog.String("error", aerr.Error()))
			}
		})
	}
	s.writeError(w, r, http.StatusConflict, "dispatch_not_admissible",
		"the stage's merge-candidate verify pass was triggered for a head the run has since moved past; it was settled not_executed instead of spending a slot",
		details)
	return true
}

// refuseFanInVerifyPending is the host-dispatch marker's arm of the #4846
// decomposed-parent fan-in verify hold. It reports whether it wrote a
// response. The handler calls it only for an ACCEPTANCE stage on the PENDING
// arm, after the state switch and before the #4811 superseded-pass refusal.
//
// It is PURELY READ-ONLY (R7): it appends no audit row, performs no CAS,
// queues no Orchestrator.Advance and fires no DispatchConsolidatedReview. Its
// only reads are the run's stage list (reused from the deploy hold when that
// block ran), the children read and the hook's read-only forge compare, so N
// concurrent refusals are N identical reads that change nothing and need no
// bound. Release is owned by the event-driven paths: the children settle and
// Advance starts the fan_in pass through the D5 hold, and the pass's
// merge_candidate_verified report runs the post-verify Advance.
//
//   - A child run answers false with no reads.
//   - No Orchestrator wired: it reads the children (Limit 1) and, for a
//     decomposed parent, WARN-logs the admit with no hold (the #4792
//     record-not-hold posture); a read error WARNs and admits. Either way it
//     answers false. Production never takes this arm: fishhawkd always wires
//     the Orchestrator.
//   - A stage-list, children-read or hook error answers 500
//     dependency_check_failed, nothing written (fail-closed).
//   - Held answers 409 dispatch_not_admissible, reason fan_in_verify_pending,
//     with hold_cause, consolidated_branch, head_sha, implement_stage_id and
//     implement_state, and a message naming the remedy for that state.
//   - Released answers false and stores the answer in *release; the handler
//     records a fail-open release (RecordFanInHoldRelease) only once its CAS
//     has admitted the stage.
func (s *Server) refuseFanInVerifyPending(w http.ResponseWriter, r *http.Request, runRow *run.Run,
	stage *run.Stage, runStages []*run.Stage, release *orchestrator.FanInHold) bool {
	if runRow.DecomposedFrom != nil {
		return false
	}
	ctx := r.Context()
	if s.cfg.Orchestrator == nil {
		children, err := s.cfg.RunRepo.ListRuns(ctx, run.ListRunsFilter{DecomposedFrom: &runRow.ID, Limit: 1})
		if err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"host-dispatch: could not read decomposed children with no orchestrator wired; acceptance admitted with no fan-in verify hold (#4792 record-not-hold posture)",
				slog.String("run_id", runRow.ID.String()),
				slog.String("stage_id", stage.ID.String()),
				slog.String("error", err.Error()))
			return false
		}
		if len(children) > 0 {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn,
				"host-dispatch: decomposed parent acceptance admitted with no fan-in verify hold: no orchestrator wired",
				slog.String("run_id", runRow.ID.String()),
				slog.String("stage_id", stage.ID.String()),
				slog.String("posture", "#4792 record-not-hold"))
		}
		return false
	}
	if runStages == nil {
		var err error
		runStages, err = s.cfg.RunRepo.ListStagesForRun(ctx, runRow.ID)
		if err != nil {
			s.writeError(w, r, http.StatusInternalServerError, "dependency_check_failed",
				"could not list the run's stages to check the decomposed parent's fan-in verify hold",
				map[string]any{"run_id": runRow.ID.String(), "stage_id": stage.ID.String(), "error": err.Error()})
			return true
		}
	}
	fanIn, ferr := s.cfg.Orchestrator.DecomposedParentFanInHold(ctx, runRow, runStages)
	if ferr != nil {
		s.writeError(w, r, http.StatusInternalServerError, "dependency_check_failed",
			"could not evaluate the decomposed parent's fan-in verify hold; fix the forge or store cause the error names (GitHub App installation, permissions, repository access), then dispatch this pending acceptance stage again (fishhawk_dispatch_stage): a settled head is admitted, and an unsettled one answers 409 fan_in_verify_pending naming the verify-pass remedy",
			map[string]any{"run_id": runRow.ID.String(), "stage_id": stage.ID.String(), "error": ferr.Error()})
		return true
	}
	if fanIn.Held {
		impl := consolidatedImplementStage(runStages)
		implID, implState := "", ""
		if impl != nil {
			implID, implState = impl.ID.String(), string(impl.State)
		}
		s.cfg.Logger.LogAttrs(ctx, slog.LevelInfo,
			"host-dispatch: decomposed parent acceptance refused: held by the fan-in verify hold",
			slog.String("run_id", runRow.ID.String()),
			slog.String("stage_id", stage.ID.String()),
			slog.String("hold_cause", fanIn.HoldCause),
			slog.String("consolidated_branch", fanIn.ConsolidatedBranch),
			slog.String("head_sha", fanIn.HeadSHA),
			slog.String("implement_state", implState))
		s.writeError(w, r, http.StatusConflict, "dispatch_not_admissible",
			fanInVerifyPendingMessage(fanIn, impl),
			map[string]any{
				"stage_id":            stage.ID.String(),
				"reason":              hostDispatchReasonFanInVerifyPending,
				"hold_cause":          fanIn.HoldCause,
				"consolidated_branch": fanIn.ConsolidatedBranch,
				"head_sha":            fanIn.HeadSHA,
				"implement_stage_id":  implID,
				"implement_state":     implState,
			})
		return true
	}
	*release = fanIn
	return false
}

// fanInVerifyPendingMessage is the fan_in_verify_pending 409's message: the
// concrete remedy for the hold cause and the parent implement stage's state
// (#4846 R10, approval conditions C1 and C2). backend/internal/orchestrator
// README.md § "Consolidation before acceptance" carries the full list.
func fanInVerifyPendingMessage(h orchestrator.FanInHold, impl *run.Stage) string {
	const prefix = "decomposed parent acceptance is held until the consolidated head's fan-in merge-candidate verify settles; "
	if h.HoldCause == orchestrator.FanInHoldCauseConsolidatedPRNotOpened {
		return prefix + "the consolidated PR is not opened yet and the next orchestrator Advance opens it. If that open keeps failing, fix the cause its error names (installation id, App permission, default-branch read); fishhawk_rebase_run_branch and fishhawk_rerun_review both need the PR, so then cancel with fishhawk_cancel_run and start a fresh run (see backend/internal/orchestrator/README.md, Consolidation before acceptance)"
	}
	state := run.StageState("")
	if impl != nil {
		state = impl.State
	}
	switch state {
	case run.StageStatePending, run.StageStateAwaitingHostDispatch:
		return prefix + "the verify-only pass is queued on the re-opened implement stage, so dispatch the IMPLEMENT stage (fishhawk_dispatch_stage), not acceptance; its merge_candidate_verified report releases the hold"
	case run.StageStateDispatched, run.StageStateRunning:
		return prefix + "the verify-only pass is running on the implement stage; its merge_candidate_verified report releases the hold, so wait for it rather than dispatching acceptance"
	}
	return prefix + "no verify pass is in flight. Start it with fishhawk_rebase_run_branch (confirm:true) on the up-to-date consolidated branch, whose already-up-to-date arm starts the fan_in pass directly, or, without moving the branch, with fishhawk_rerun_review, whose first consolidated round runs the D5 hold that starts the pass; then dispatch the re-opened implement stage. If the rebase merged an advanced base and answered not_queued, use fishhawk_rerun_review. Cancel (fishhawk_cancel_run) only where rerun_review is ineligible: gating reviewer authority, no agent reviewers, or no PR"
}

// failedStageAhead returns the lowest-sequence stage of stages that is
// sequenced before target and FAILED, or nil when none is (#4426). Stages
// arrive sequence-ordered from ListStagesForRun, so the first match is the
// earliest failure.
//
// The refusal is CATEGORY-AGNOSTIC by design: any failed stage ahead refuses,
// whatever its failure category or type. Today the only non-terminal run
// carrying a failed stage is a category-C infrastructure park (#4356
// acceptance, #4426 implement); a later shape that leaves a failed stage on a
// live run for a different reason must revisit this predicate rather than
// inherit the refusal unexamined.
func failedStageAhead(stages []*run.Stage, target *run.Stage) *run.Stage {
	for _, s := range stages {
		if s != nil && s.ID != target.ID && s.Sequence < target.Sequence && s.State == run.StageStateFailed {
			return s
		}
	}
	return nil
}

// isAutoMergeReviewStage mirrors orchestrator.isAutoMergeStage (unexported in
// that package): a review stage carrying a check-only gate is queued for GitHub
// auto-merge and walked straight to succeeded, never host-spawned. Replicated
// here so the host-dispatch endpoint refuses to mark such a stage 'dispatched'.
func isAutoMergeReviewStage(s *run.Stage) bool {
	return s.Type == run.StageTypeReview && s.Gate != nil && s.Gate.Kind == run.GateKindCheck
}
