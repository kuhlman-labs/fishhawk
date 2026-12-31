package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/hostdispatcher"
)

// host_dispatcher.go is the per-run core of the ADR-104 host dispatcher (E88.2
// / #4526). It decides, for ONE candidate run at a time, whether to host-spawn
// the run's parked stage, and walks the single pre-marker sequence when it
// does:
//
//	repository all stop (fail closed) -> operator dispatch hold (fail
//	closed) -> campaign-link read (fail closed)
//	-> blocking-budget verdict (fail closed) -> review round and lineage-lock
//	holds -> gate (caps + pause, injected) -> acceptance admission and
//	provisioning preflight -> record run_auto_driven (fail
//	closed) -> host-dispatch marker -> spawn
//
// The core has NO goroutines and never acts on its own: the tick loop
// (host_dispatcher_loop.go, slice 3) is its only caller, so every marker POST
// and spawn passes the same campaign, cap and pause checks. It is
// dispatch-only: it holds no reference to AutoDriveRunGate, approval, merge or
// scope-amendment-decision client methods, so it never acts at a gate. A 409
// concurrency_slot_queued leaves the stage parked at awaiting_host_dispatch for
// a later tick (the queue record is ADR-094, amended by ADR-100 and ADR-115);
// there is no asynchronous slot waiter.

// Host-dispatcher refusal codes. Every refusal releases the gate reservation
// and any stale re-spawn reservation, and no spawn follows. A refusal before
// the record act commits nothing; one after it (a queued or refused marker)
// keeps that act's row, which covers the next attempt of the same dispatch.
const (
	hdRefuseNotLocal             = "runner_kind_not_local"
	hdRefuseRunTerminal          = "run_terminal"
	hdRefusePathOutside          = pathOutsideAllowedRootsCode
	hdRefuseWorkingDirUnbound    = "working_dir_unbound"
	hdRefuseWorkingDirAbsent     = "working_dir_absent"
	hdRefuseNotEligible          = "not_eligible"
	hdRefuseParentUnreadable     = "parent_unreadable"
	hdRefuseRunReadFailed        = "run_read_failed"
	hdRefuseStagesReadFailed     = "stages_read_failed"
	hdRefuseNothingDispatchable  = "nothing_dispatchable"
	hdRefuseInFlight             = "in_flight"
	hdRefuseStaleRunnerLive      = "stale_runner_live"
	hdRefuseStaleRunnerUnknown   = "stale_runner_unknown"
	hdRefuseStaleRespawnCap      = "stale_respawn_cap_reached"
	hdRefuseRespawnLedgerFailed  = "respawn_ledger_failed"
	hdRefuseForgeUnresolved      = "forge_unresolved"
	hdRefuseBaseBranchUnresolved = "base_branch_unresolved"
	hdRefuseExecutorUnsupported  = "executor_agent_unsupported"
	hdRefuseCampaignUnavailable  = "campaign_link_unavailable"
	hdRefuseCampaignUnresolved   = "campaign_link_unresolved"
	hdRefuseCampaignNotRunning   = "campaign_not_running"
	// The implement review round hold on a spawnable acceptance stage (#5298).
	// None is benign: each is logged once per unbroken run and recorded in the
	// status file's run_refusals.
	hdRefuseImplementReviewInFlight   = "implement_review_in_flight"
	hdRefuseImplementReviewNotStarted = "implement_review_not_started"
	hdRefuseReviewStatusReadFailed    = "review_status_read_failed"
	hdRefuseGateUnconfigured          = "gate_unconfigured"
	hdRefuseAcceptanceAdmission       = "acceptance_admission_failed"
	hdRefuseAcceptanceShortCircut     = "acceptance_short_circuited"
	hdRefuseAcceptanceNeedsTarget     = "acceptance_needs_target"
	// The two provisioning refusals (#4659 / #3796): an acceptance stage with
	// neither a declared target.provisioner nor the legacy
	// FISHHAWK_ACCEPTANCE_PREVIEW_CMD, and a declared provisioner whose
	// registry _CMD variable is unset in the dispatcher's environment.
	hdRefusePreviewUnconfigured     = acceptancePreviewUnconfiguredCode
	hdRefuseProvisionerUnregistered = acceptanceProvisionerUnregisteredCode
	hdRefuseRecordFailed            = "record_act_failed"
	hdRefuseSlotQueued              = concurrencySlotQueuedCode
	hdRefuseMemoryPressure          = hostMemoryPressureCode
	hdRefuseMarkerFailed            = "host_dispatch_failed"
	hdRefuseMarkerNotTransitioned   = "marker_not_transitioned"
	hdRefuseSpawnCancelled          = "spawn_refused_run_cancelled"
	hdRefuseSpawnFailed             = "spawn_failed"

	// The lineage-lock hold (#5485): a live runner still holds the run's
	// lineage lock, or the probe could not decide (fail closed). Neither is
	// benign: each is logged once per unbroken run and recorded in
	// run_refusals.
	hdRefuseLineageLockHeld        = "lineage_lock_held"
	hdRefuseLineageLockProbeFailed = "lineage_lock_probe_failed"

	// The operator per-run dispatch hold (E110.50 / #5486): the run, or a
	// decomposed_from / parent_run_id ancestor, carries a hold
	// (run_dispatch_held), or the backend could not read the hold
	// (dispatch_hold_unavailable, fail closed). Neither is benign: each is
	// logged once per unbroken run and recorded in run_refusals. Neither sets
	// CampaignRefused or Held, so a held run charges no per-tick budget and is
	// evaluated normally on the first tick after the clear.
	hdRefuseRunDispatchHeld         = "run_dispatch_held"
	hdRefuseDispatchHoldUnavailable = "dispatch_hold_unavailable"

	// The repository all stop (ADR-151 D5, E116.1 / #5710): a stop binds the
	// run's repository (repository_all_stop), or the backend could not read
	// the stop (repository_all_stop_unavailable, fail closed). They are the
	// backend marker's own refusal codes, so a refusal the dispatcher raises
	// early from the run read and one the marker answers record the same
	// code. Neither is benign: each is logged once per unbroken run and
	// recorded in run_refusals with a detail naming the stops by id only.
	// Neither sets CampaignRefused or StopMarkers, so the early refusal
	// charges no per-tick budget, other repositories keep dispatching, and
	// the run is evaluated normally on the first tick after the release.
	hdRefuseRepositoryAllStop            = allStopRefusalCode
	hdRefuseRepositoryAllStopUnavailable = allStopUnavailableRefusalCode

	// The blocking-budget verdict (ADR-030 Amendment A1 / #5473): a blocking
	// periodic budget of the run's workflow is over its limit (budget_blocked),
	// or the backend could not decide the verdict (budget_check_failed, fail
	// closed). Neither is benign: each is logged once per unbroken run and
	// recorded in run_refusals, and each sets CampaignRefused, so the candidate
	// moves last next tick and, when new (not a refresh), counts against the
	// per-tick cap.
	hdRefuseBudgetBlocked     = "budget_blocked"
	hdRefuseBudgetCheckFailed = budgetCheckFailedCode
)

// hdBudgetFieldMax bounds each server-sourced field of a budget_blocked
// detail, so a long workflow id cannot push the spend figures past the
// hostDispatchTextMax cut.
const hdBudgetFieldMax = 64

// defaultHostDispatchStaleAfter is how long a 'dispatched' stage this process
// is not running may sit before the core probes its runner's liveness. It
// matches drive_run's runner-liveness threshold.
const defaultHostDispatchStaleAfter = defaultDriveDispatchedStaleAfter

// hostDispatchCandidate is what the gate sees for one admission attempt.
type hostDispatchCandidate struct {
	RunID     string
	StageID   string
	StageType string
	// Respawn marks the once-per-marker-epoch stale re-spawn path.
	Respawn bool
}

// hostDispatchGate is the last local predicate before any POST (caps, the
// ledger reservation and the pause check; slice 3 implements it). Admit returns
// a non-empty refusal code to refuse, or a release func the core calls when the
// attempt does not end in a spawn. An error refuses (fail closed).
type hostDispatchGate interface {
	Admit(ctx context.Context, c hostDispatchCandidate) (release func(), refusal string, err error)
}

// hostDispatchRespawnCounter bounds the stale re-spawn to ONE per (stage id,
// marker epoch) (ADR-104 Q2). Allowed is the read-only early check; Reserve
// consumes the epoch's single re-spawn BEFORE any POST and reports whether it
// was still available. Release returns a reservation whose attempt ended
// before a spawn was tried (a gate-later refusal, a record or marker failure),
// so only an attempted spawn consumes the epoch; a Release error leaves the
// epoch consumed (fail safe). Slice 3 persists it in the ledger so a restart
// cannot grant a second re-spawn.
type hostDispatchRespawnCounter interface {
	Allowed(stageID string, epoch time.Time) bool
	Reserve(stageID string, epoch time.Time) (bool, error)
	Release(stageID string, epoch time.Time) error
}

// hostDispatchOutcome is one evaluation's result.
type hostDispatchOutcome struct {
	RunID     string
	StageID   string
	StageType string
	// Spawned is true only when a runner was started.
	Spawned bool
	// Respawn marks a spawn on the stale re-spawn path.
	Respawn bool
	// Refusal names why nothing was spawned ("" on a spawn).
	Refusal string
	Detail  string
	// QueueEpisode is true when the marker queued the stage: it stays at
	// awaiting_host_dispatch and the next tick should re-attempt it first.
	QueueEpisode bool
	// CampaignRefused marks a refusal after the campaign-link read and before
	// the gate: for campaign state, for the implement review round hold on an
	// acceptance stage (#5298), for the lineage-lock hold (#5485), or for the
	// blocking-budget verdict (budget_blocked / budget_check_failed, #5473). The tick
	// counts it against the per-tick cap, which therefore bounds the
	// campaign-link reads and the lineage-lock probes of NEW candidates only
	// (a refresh of a run this process recorded as queued is uncharged,
	// ADR-104 A3 item 3), and moves the run last next time; it never skips it
	// without a fresh read.
	CampaignRefused bool
	// Held marks a refusal AFTER the gate admitted the attempt (the server's
	// marker refused it, the record act failed, the acceptance target is
	// missing): the stage stays parked and the refusal tends to persist, so
	// the tick moves the run last next time, exactly as for CampaignRefused,
	// and older held runs cannot spend every tick's budget.
	Held bool
	// StopMarkers is true on 409 host_memory_pressure: the tick stops POSTing
	// markers for the rest of the round.
	StopMarkers bool
	LogPath     string
	// CapacityEvaluated is true only on a marker answer where the server
	// evaluated capacity: a queued 409, or a transitioned:true 200 carrying a
	// concurrency block. CapacityWarning is that answer's capacity_warning
	// (nil when none). Only an evaluated outcome changes status.json's
	// last_capacity_warning (#5615, R3).
	CapacityEvaluated bool
	CapacityWarning   *hostCapacityWarning
}

// hostDispatcher is the unexported per-run core.
type hostDispatcher struct {
	// r carries the api client and the allowed roots. It is built with
	// httpTransport false; the core confines working_dir itself.
	r *runResolver
	// binary is the resolved fishhawk-runner path.
	binary string
	gate   hostDispatchGate
	// respawns is the per-epoch stale re-spawn counter.
	respawns hostDispatchRespawnCounter
	// spawn is the detached-spawn seam (default spawnRunnerStageDetached).
	spawn driveSpawnFunc
	// probe is the runner liveness seam (default probeRunnerLiveness).
	probe func(ctx context.Context, stageID string) runnerLivenessVerdict
	// lineageLock is the lineage-lock probe seam (#5485; default execs
	// `<binary> lineage-lock-status` with the spawn's scrubbed env). nil
	// refuses lineage_lock_probe_failed (fail closed).
	lineageLock func(ctx context.Context, in hostDispatchLineageLockInput) hostDispatchLineageLock
	// now is the clock seam.
	now func() time.Time
	// environ is the process-environment seam (default os.Environ).
	environ    func() []string
	staleAfter time.Duration

	// running holds the stage ids THIS process spawned. A 'dispatched' stage in
	// it is in flight: this process's own detached reaper reports its runner's
	// exit (the stage goes failed, which selection never re-picks), so the core
	// never re-spawns a stage it is running itself.
	running map[string]bool
	// recorded maps a stage id to the dispatch attempt (hostDispatchAttempt)
	// its run_auto_driven row was written for. The row covers the whole held
	// episode: a queued or refused marker leaves the stage untouched, so a
	// re-attempt of the SAME attempt re-POSTs the marker without a second row.
	// Only this process's admitted marker clears it. A stage dispatched by
	// anyone in between carries a new dispatched_at, so its re-opened row no
	// longer matches and the next dispatch records a fresh row first.
	recorded map[string]string
}

func newHostDispatcher(r *runResolver, binary string, gate hostDispatchGate, respawns hostDispatchRespawnCounter) *hostDispatcher {
	h := &hostDispatcher{
		r:          r,
		binary:     binary,
		gate:       gate,
		respawns:   respawns,
		spawn:      spawnRunnerStageDetached,
		probe:      probeRunnerLiveness,
		now:        time.Now,
		environ:    os.Environ,
		staleAfter: defaultHostDispatchStaleAfter,
		running:    map[string]bool{},
		recorded:   map[string]string{},
	}
	// The probe exec carries the spawn's environment: never the dispatcher
	// bearer (hostDispatchRunnerEnv), the same custody rule as the spawn.
	h.lineageLock = func(ctx context.Context, in hostDispatchLineageLockInput) hostDispatchLineageLock {
		token := ""
		if h.r != nil && h.r.api != nil {
			token = h.r.api.token
		}
		return probeHostDispatchLineageLock(ctx, h.binary, hostDispatchRunnerEnv(h.environ(), token), in)
	}
	return h
}

// hostDispatchSpawnable is the dispatched-vs-fresh split for a stage
// driveDispatchableStage selected: a 'dispatched' stage takes the stale path,
// every other selected state (pending, awaiting_host_dispatch) is fresh.
func hostDispatchSpawnable(st Stage) (fresh bool) {
	return st.State != "dispatched"
}

// hostDispatchAttempt is the stage's dispatch-attempt identity: its
// dispatched_at, which the database re-stamps on every transition INTO
// 'dispatched' and never clears (migration 0072, run.StageAttemptToken). ""
// for a stage that has never been dispatched.
func hostDispatchAttempt(st Stage) string {
	if st.DispatchedAt == nil {
		return ""
	}
	return st.DispatchedAt.UTC().Format(time.RFC3339Nano)
}

// hostDispatchWorkingDirPresent reports whether workingDir exists on THIS
// host as a directory. Confinement accepts a path that does not exist, and
// nothing binds a marked run to the host that owns its checkout, so a
// dispatcher whose roots merely cover the path string must not spawn a runner
// against a missing checkout.
func hostDispatchWorkingDirPresent(workingDir string) bool {
	fi, err := os.Stat(workingDir)
	return err == nil && fi.IsDir()
}

// hostDispatchConfined reports whether workingDir is non-empty, absolute and
// inside one of roots. It is independent of the resolver's httpTransport: an
// empty working_dir would otherwise fall back to the process cwd. evaluate
// handles an empty working_dir separately before it calls this;
// the empty check here is defence in depth.
func hostDispatchConfined(workingDir string, roots []string) bool {
	if workingDir == "" || !filepath.IsAbs(workingDir) {
		return false
	}
	candidate, err := resolveForConfinement(workingDir)
	if err != nil {
		return false
	}
	for _, root := range roots {
		if !filepath.IsAbs(root) {
			continue
		}
		resolvedRoot, rerr := resolveForConfinement(root)
		if rerr != nil {
			continue
		}
		if pathWithinRoot(candidate, resolvedRoot) {
			return true
		}
	}
	return false
}

// hostDispatchRunnerEnv is the spawned runner's environment: env with every
// FISHHAWK_API_TOKEN entry removed, and any entry whose value equals the
// dispatcher's own bearer. NOTHING is appended — unlike the operator verbs,
// which forward FISHHAWK_API_TOKEN. The runner needs no bearer: its signing
// key, prompt fetch and uploads are Ed25519-signed, and the agent's bearer is
// the run-bound token the runner mints itself. Not forwarding the bearer fits
// ADR-104 Q1's permissive "may be the forwarded token" and is narrower than
// ADR-104 Q4; proposed amendment for Captain ratification.
func hostDispatchRunnerEnv(env []string, bearer string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		name, value, _ := strings.Cut(kv, "=")
		if name == "FISHHAWK_API_TOKEN" {
			continue
		}
		if bearer != "" && value == bearer {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// runnerEnv is the launch snapshot. Check supply on the very slice passed
// to the spawner, after stripping the dispatcher bearer and its aliases.
func (h *hostDispatcher) runnerEnv() []string {
	return hostDispatchRunnerEnv(h.environ(), h.r.api.token)
}

// Both the local overlay and the published refusal use fixed repairs.
// Never interpolate an interactive diagnosis, local error or checkout value.
func hdSpecProvisionRepair(code string) string {
	switch code {
	case specProvisionCapabilityMissing:
		return "Use a compatible runner and set FISHHAWK_RUNNER_SPEC_PROVISIONERS=1 in the dispatcher launcher."
	case specProvisionNotEnabled:
		return "Include the run repository in FISHHAWKD_ACCEPTANCE_SPEC_PROVISIONER_REPOS on fishhawkd."
	default:
		return specProvisionRepairs[code]
	}
}

func hdSpecProvisionDetail(code, repo string) string {
	return boundHostDispatchText(code + ": target.provision. " + hdSpecProvisionRepair(code) + " Run repository: " + repo)
}

// hdIneligibleRedactedParent is eligible()'s reason for an unmarked child
// whose parent links are redacted (E116.48 / #6201). It names the remedy and
// no run id: the parent id is exactly what the server withheld.
const hdIneligibleRedactedParent = "the child's parent is outside this dispatcher token's visibility; run fishhawk-mcp with a token that can read the parent"

// hdLineageLockRedactedParentDetail is the lineage_lock_probe_failed detail
// for a run whose decomposition parent is redacted (E116.48 / #6201): the
// lineage lock root is derived from decomposed_from, so it cannot be computed.
// It names the token remedy and no ancestor id.
const hdLineageLockRedactedParentDetail = "the run's decomposition parent is outside this dispatcher token's visibility (decomposed_from_redacted), so the lineage lock root cannot be computed; run fishhawk-mcp with an API token that can read the parent run"

func (*hostDispatcher) refuse(o hostDispatchOutcome, code, detail string) hostDispatchOutcome {
	o.Refusal = code
	o.Detail = detail
	return o
}

// eligible reports whether run carries the mark, or is a decomposition child
// whose parent does. A parent read error refuses (fail closed). A verify-only
// re-open is eligible only through the same mark: an unmarked run is never
// spawned, whatever re-opened it. An unmarked child whose parent links the
// server REDACTED (decomposed_from_redacted / parent_run_id_redacted, E116.48 /
// #6201: the parent is outside this dispatcher token's visibility) is
// ineligible with hdIneligibleRedactedParent, fail closed: its parent's mark
// cannot be read, and reporting "no parent reference" would misname the cause.
func (h *hostDispatcher) eligible(ctx context.Context, run *Run) (bool, string, error) {
	if run.AutoDispatch {
		return true, "", nil
	}
	if run.SliceIndex == nil {
		return false, "run carries no auto_dispatch mark", nil
	}
	parentID := ""
	switch {
	case run.DecomposedFrom != nil && *run.DecomposedFrom != "":
		parentID = *run.DecomposedFrom
	case run.ParentRunID != nil && *run.ParentRunID != "":
		parentID = *run.ParentRunID
	case run.DecomposedFromRedacted || run.ParentRunIDRedacted:
		return false, hdIneligibleRedactedParent, nil
	default:
		return false, "child carries no parent reference", nil
	}
	parentUUID, err := uuid.Parse(parentID)
	if err != nil {
		return false, "", fmt.Errorf("parent run id %q is not a UUID", parentID)
	}
	parent, err := h.r.api.GetRun(ctx, parentUUID)
	if err != nil {
		return false, "", fmt.Errorf("read parent run %s: %w", parentID, err)
	}
	if !parent.AutoDispatch {
		return false, "child of an unmarked parent", nil
	}
	return true, "", nil
}

// campaignPermits applies the campaign-link gate: proceed only when the run is
// unlinked, or linked with EVERY linked campaign running.
func campaignPermits(link *runCampaignLink) (string, string) {
	switch link.Status {
	case campaignLinkStatusUnlinked:
		return "", ""
	case campaignLinkStatusLinked:
		if len(link.Campaigns) == 0 {
			return hdRefuseCampaignUnresolved, "linked with no visible campaign"
		}
		for _, c := range link.Campaigns {
			if c.State != "running" {
				return hdRefuseCampaignNotRunning, fmt.Sprintf("campaign %s is %s", c.CampaignID, c.State)
			}
		}
		return "", ""
	case campaignLinkStatusUnresolved:
		return hdRefuseCampaignUnresolved, link.Reason
	default:
		return hdRefuseCampaignUnresolved, fmt.Sprintf("unknown campaign_link status %q", link.Status)
	}
}

// hdRoundHoldDetail is the refusal detail for an implement review round hold.
func hdRoundHoldDetail(hold string) string {
	if hold == hdRefuseImplementReviewNotStarted {
		return "the workflow declares implement agent reviewers but no review round is recorded for the implement stage's current head yet; acceptance dispatches on the first tick after the round starts and settles"
	}
	return "the implement review round is in flight; acceptance dispatches on the first tick after the round settles"
}

// hdLineageLockHeldDetail is the refusal detail for a held lineage lock. The
// holder and the guarantee precede the lock path, so the hostDispatchTextMax
// cut drops the path first.
func hdLineageLockHeldDetail(lock hostDispatchLineageLock) string {
	holderRun := lock.HolderRunID
	if holderRun == "" {
		holderRun = "unknown"
	}
	return fmt.Sprintf("the run's lineage lock is held by live pid %d (run %s), typically the previous stage's runner tearing down its preview; the stage spawns on the first tick that evaluates the run after the holder releases the lock; lock %s",
		lock.HolderPID, holderRun, lock.LockPath)
}

// hdRunDispatchHeldInheritedDetail is the run_dispatch_held refusal detail
// for EVERY inherited hold (E116.46 / #6198), whatever this dispatcher can
// see: the detail is stored in the heartbeat, which watch status and the
// campaign overlay re-serve to readers who may not see the ancestor, so it
// names no ancestor id, reason or holder. It must stay within
// hostDispatchTextMax: the overlay recognizes it by exact equality.
const hdRunDispatchHeldInheritedDetail = "an operator dispatch hold inherited from an ancestor run parks this run's new dispatches; the ancestor is not named (it may be outside the reader's visibility) and must be cleared there by a caller who can see it; the stage spawns on the next tick after it is cleared"

// hdRunDispatchHeldOwnPrefix and hdRunDispatchHeldOwnMarker are the fixed
// parts of an OWN hold's detail, which hdRunDispatchHeldDetailIsOwn reads to
// recognize it.
const (
	hdRunDispatchHeldOwnPrefix = "an operator dispatch hold on this run (held_run_id "
	hdRunDispatchHeldOwnMarker = ", inherited false, held_by "
)

// hdRunDispatchHeldDetail is the run_dispatch_held refusal detail. An
// inherited hold (redacted or visible) is hdRunDispatchHeldInheritedDetail;
// an own hold names this run, its holder and the clear remedy. It is bounded
// and carries NO hold reason: the reason is operator free text and is
// rendered only as the run.dispatch_hold.reason data field.
func hdRunDispatchHeldDetail(hold *RunDispatchHold) string {
	if hold.Inherited || hold.redacted() {
		return hdRunDispatchHeldInheritedDetail
	}
	return fmt.Sprintf(hdRunDispatchHeldOwnPrefix+"%s"+hdRunDispatchHeldOwnMarker+"%s) parks this run's new dispatches; clear it with fishhawk_hold_dispatch run_id %s action clear, and the stage spawns on the next tick",
		boundHostDispatchText(hold.HeldRunID), boundHostDispatchText(hold.HeldBy), boundHostDispatchText(hold.HeldRunID))
}

// hdRunDispatchHeldDetailIsOwn reports a detail hdRunDispatchHeldDetail
// rendered for an OWN hold on run runID (this dispatcher's, or a pre-#6198
// one's: the own form is unchanged). The held_run_id the detail embeds must
// equal runID by canonical UUID comparison (D85): an own-form detail naming
// another run, or whose id is missing or does not parse, is not this run's
// own hold. Any other run_dispatch_held detail, including the legacy
// inherited form a pre-upgrade dispatcher wrote (it names the ancestor), is
// not an own hold either: the overlay never directs a clear on this run for
// it and never echoes it.
func hdRunDispatchHeldDetailIsOwn(detail, runID string) bool {
	rest, ok := strings.CutPrefix(detail, hdRunDispatchHeldOwnPrefix)
	if !ok {
		return false
	}
	heldRunID, _, ok := strings.Cut(rest, hdRunDispatchHeldOwnMarker)
	if !ok {
		return false
	}
	held, err := uuid.Parse(heldRunID)
	if err != nil {
		return false
	}
	run, err := uuid.Parse(runID)
	return err == nil && held == run
}

// runDispatchHoldFromDetails reads a marker 409 run_dispatch_held refusal's
// details into the fields hdRunDispatchHeldDetail renders (held_run_id,
// inherited, held_by, and held for the redacted shape's fidelity). It never
// reads details.reason.
func runDispatchHoldFromDetails(details map[string]any) *RunDispatchHold {
	hold := &RunDispatchHold{}
	hold.Held, _ = details["held"].(bool)
	hold.HeldRunID, _ = details["held_run_id"].(string)
	hold.Inherited, _ = details["inherited"].(bool)
	hold.HeldBy, _ = details["held_by"].(string)
	return hold
}

// hdAllStopIDsMax bounds how many stop ids a repository_all_stop detail
// lists; past it the detail counts the rest.
const hdAllStopIDsMax = 8

// hdRepositoryAllStopDetail is the repository_all_stop refusal detail. It is
// rebuilt from the stop ids alone: a stop's reason and its owner are operator
// free text and identity, and campaign status shows a run-bound caller the
// heartbeat's run_refusals detail, so neither ever reaches it (the deviation
// from #5710 Proposal 5 the operator ruled). Only an id that parses as a UUID
// is rendered, in canonical form, so a non-id value in stop_id cannot carry
// text either. The ids lead and the remedy is short, so a one- or two-stop
// detail fits hostDispatchTextMax whole.
func hdRepositoryAllStopDetail(stopIDs []string) string {
	ids := make([]string, 0, len(stopIDs))
	dropped := 0
	for _, raw := range stopIDs {
		id, err := uuid.Parse(raw)
		if err != nil {
			dropped++
			continue
		}
		ids = append(ids, id.String())
	}
	more := 0
	if len(ids) > hdAllStopIDsMax {
		more = len(ids) - hdAllStopIDsMax
		ids = ids[:hdAllStopIDsMax]
	}
	named := "stop_id " + strings.Join(ids, ", ")
	if len(ids) == 0 {
		named = "no readable stop_id"
	}
	if more > 0 {
		named += fmt.Sprintf(" (+%d more)", more)
	}
	if dropped > 0 {
		named += fmt.Sprintf(" (+%d unreadable)", dropped)
	}
	return fmt.Sprintf("a repository all stop (%s) parks this run's new dispatches; release it with fishhawk_all_stop (action status, then release); the stage spawns on the first tick after every binding stop is released", named)
}

// hdRepositoryAllStopUnavailableDetail is the repository_all_stop_unavailable
// refusal detail.
const hdRepositoryAllStopUnavailableDetail = "the backend could not read the repository all stop for this run (repository_all_stop_unavailable); the stage is not spawned until the read succeeds on a later tick"

// allStopIDsFromBlock lists the stop ids of a run read's all_stop block.
func allStopIDsFromBlock(b *RunAllStop) []string {
	ids := make([]string, 0, len(b.Stops))
	for _, st := range b.Stops {
		ids = append(ids, st.StopID)
	}
	return ids
}

// allStopIDsFromDetails lists the stop ids of a marker refusal's details
// ({stops: [{stop_id, ...}]}). It reads stop_id only: never reason,
// owner_subject, owner_kind or release_by.
func allStopIDsFromDetails(details map[string]any) []string {
	stops, _ := details["stops"].([]any)
	ids := make([]string, 0, len(stops))
	for _, raw := range stops {
		st, _ := raw.(map[string]any)
		if id, ok := st["stop_id"].(string); ok {
			ids = append(ids, id)
		}
	}
	return ids
}

// hdRepositoryAllStopMarkerDetail is the recorded detail of a marker refusal
// with a repository all stop code. It is built from the refusal's code and
// stop ids, never from the error text: apiError.Error() appends the
// marshalled details, which carry the stop's reason and owner.
func hdRepositoryAllStopMarkerDetail(ae *apiError) string {
	if ae.Code == hdRefuseRepositoryAllStopUnavailable {
		if ae.ErrorRef != "" {
			return hdRepositoryAllStopUnavailableDetail + " (error_ref=" + boundHostDispatchText(ae.ErrorRef) + ")"
		}
		return hdRepositoryAllStopUnavailableDetail
	}
	return hdRepositoryAllStopDetail(allStopIDsFromDetails(ae.Details))
}

// hdBudgetRefusal decides the blocking-budget verdict for stageID: "", ""
// spawns, anything else refuses with that code and detail. A nil block and a
// clear or exempt verdict spawn; a blocked verdict refuses budget_blocked,
// except for a merge-candidate verify-only pass the backend named in
// verify_pass_stage_ids (it re-verifies an already-built head and is exempt).
// An unknown status refuses budget_check_failed (fail closed).
func hdBudgetRefusal(b *runDispatchBudget, stageID string) (code, detail string) {
	if b == nil {
		return "", ""
	}
	switch b.Status {
	case dispatchBudgetStatusClear, dispatchBudgetStatusExempt:
		return "", ""
	case dispatchBudgetStatusBlocked:
	default:
		return hdRefuseBudgetCheckFailed, "blocking budget check undecided, stage not spawned: unknown dispatch_budget status " + strconv.Quote(hdBoundBudgetField(b.Status))
	}
	if slices.Contains(b.VerifyPassStageIDs, stageID) {
		return "", ""
	}
	return hdRefuseBudgetBlocked, hdBudgetBlockedDetail(b)
}

// hdBudgetUndecidedExempt reports whether an undecided verdict (err) still
// admits stageID: the backend decides the verify-pass exemption BEFORE any
// budget read (approval condition D1) and names those stages on its 503
// budget_check_failed, so a verify-only pass spawns even when the budget read
// fails. Every other error refuses budget_check_failed.
func hdBudgetUndecidedExempt(err error, stageID string) bool {
	var ue *dispatchBudgetUndecidedError
	return errors.As(err, &ue) && slices.Contains(ue.VerifyPassStageIDs, stageID)
}

// hdBudgetCheckFailedDetail is the budget_check_failed refusal detail.
func hdBudgetCheckFailedDetail(err error) string {
	return "blocking budget check undecided, stage not spawned: " + err.Error()
}

// hdBoundBudgetField is boundHostDispatchText's semantics (invalid UTF-8 and
// control runes dropped) cut at hdBudgetFieldMax bytes.
func hdBoundBudgetField(s string) string {
	return boundHostDispatchTextTo(s, hdBudgetFieldMax)
}

// hdBudgetBlockedDetail renders a blocked verdict: the budget and its spend
// first, so the hostDispatchTextMax cut drops remedy text last, then the
// budget_source and the remedies that source makes honest (approval condition
// D4). Only a live_spec verdict says a default-branch limit or enforcement
// edit resumes spawning; an admission-spec verdict names the rollover and a
// per-run budget_override only. Every server-sourced field is bounded.
func hdBudgetBlockedDetail(b *runDispatchBudget) string {
	var d runDispatchBudgetDetail
	if b.Budget != nil {
		d = *b.Budget
	}
	end := hdBoundBudgetField(d.PeriodEnd)
	out := fmt.Sprintf("blocking %s budget of workflow %s is over its limit: spent $%.2f of $%.2f in %s..%s (budget_source %s)",
		hdBoundBudgetField(d.Period), hdBoundBudgetField(d.WorkflowID), d.SpentUSD, d.LimitUSD,
		hdBoundBudgetField(d.PeriodStart), end, hdBoundBudgetField(b.BudgetSource))
	if b.BudgetSource == dispatchBudgetSourceLive {
		out += "; spawns on the next tick after a default-branch limit_usd raise or enforcement: advisory, or at rollover " + end
	} else {
		out += "; admission spec decides (no live spec read): spawns at rollover " + end + " or as a new run with budget_override"
	}
	return boundHostDispatchText(out)
}

// hdLineageLockProbeFailedDetail is the refusal detail for an undecidable
// lineage-lock probe; the probe error leads with its discriminator and remedy.
func hdLineageLockProbeFailedDetail(err error) string {
	return "lineage lock probe undecided, stage not spawned: " + err.Error()
}

// evaluate decides one candidate run and walks the pre-marker sequence when it
// is admissible. It is synchronous; a refusal commits at most the one
// run_auto_driven row of the dispatch attempt it refused.
//
// The checks before the stage read run in this order (#5402, folded from
// #5267): runner_kind local, run not terminal, eligibility (the mark, or a
// marked parent: parent_unreadable / not_eligible), a bound working_dir
// (working_dir_unbound), confinement (path_outside_allowed_roots: relative or
// outside every allowed root), then the directory on this host
// (working_dir_absent). Eligibility comes first so an unmarked run always
// reads not_eligible, whatever its working_dir. For a missing directory
// the read-only stage selection can refine the refusal for target.provision.
// No campaign read, probe, reservation or admission follows that refusal.
//
// After the stage read and argv composition come the campaign-link read, then
// (ADR-030 Amendment A1 / #5473) the blocking-budget verdict on every selected
// stage, fresh or stale re-spawn (budget_blocked, or budget_check_failed when
// the backend cannot decide it; a merge-candidate verify-only pass the
// backend names is exempt), then (#5298) the implement review round hold on a fresh acceptance spawn
// (implement_review_in_flight, implement_review_not_started, or
// review_status_read_failed when the round cannot be read), then (#5485) the
// lineage-lock hold on every selected stage, fresh or stale re-spawn
// (lineage_lock_held, or lineage_lock_probe_failed when the probe cannot
// decide), then the gate. A held campaign therefore refuses for campaign state
// before the budget read, the budget before the round hold, the round hold
// before the lineage-lock probe, and all of them precede every reservation,
// act, marker and spawn.
//
// The repository all stop (ADR-151 D5 / #5710) and then the operator per-run
// dispatch hold (E110.50 / #5486) are decided earlier: right after the stage
// selection and the in-flight checks of the stale path, before the argv
// composition, on a spawnable stage or a stale re-spawn candidate
// (repository_all_stop, or repository_all_stop_unavailable when the backend
// could not read the stop; run_dispatch_held, or dispatch_hold_unavailable
// when the backend could not read the hold).
func (h *hostDispatcher) evaluate(ctx context.Context, runID uuid.UUID) hostDispatchOutcome {
	o := hostDispatchOutcome{RunID: runID.String()}
	view, err := h.r.fetchRunDriveView(ctx, runID)
	if err != nil {
		return h.refuse(o, hdRefuseRunReadFailed, err.Error())
	}
	run := &view.Run
	if run.RunnerKind != driveRunnerKindLocal {
		return h.refuse(o, hdRefuseNotLocal, "runner_kind "+run.RunnerKind)
	}
	if runStateIsTerminal(run.State) {
		return h.refuse(o, hdRefuseRunTerminal, "run is "+run.State)
	}
	ok, why, eerr := h.eligible(ctx, run)
	if eerr != nil {
		// E116.48 / #6201 (D108 R4): the refusal carries the REASON CODE
		// only. eerr can name the parent run (and a transport error its
		// URL); the detail reaches the heartbeat, the MCP overlay and REST
		// watch status, read by callers who may not see that parent.
		return h.refuse(o, hdRefuseParentUnreadable, hdRefuseParentUnreadable)
	}
	if !ok {
		return h.refuse(o, hdRefuseNotEligible, why)
	}
	switch {
	case run.WorkingDir == "":
		o = h.refuse(o, hdRefuseWorkingDirUnbound, "the run has no working_dir bound; start it with an absolute working_dir")
	case !hostDispatchConfined(run.WorkingDir, h.r.allowedRoots):
		return h.refuse(o, hdRefusePathOutside, fmt.Sprintf("working_dir %q is relative or outside every allowed root", run.WorkingDir))
	case !hostDispatchWorkingDirPresent(run.WorkingDir):
		o = h.refuse(o, hdRefuseWorkingDirAbsent, fmt.Sprintf("working_dir %q is not a directory on this host; the run's checkout lives elsewhere", run.WorkingDir))
	}

	stages, serr := h.r.api.ListRunStages(ctx, runID)
	disp := driveDispatchableStage(stages, nil, view.DerivedStatus == derivedAcceptancePending)
	if o.Refusal != "" {
		// Only a fresh spec dispatch can refine the directory refusal.
		// A failed list leaves no selected row.
		if disp == nil || !hostDispatchSpawnable(*disp) || !isSpecProvisionStage(*disp) {
			return o
		}
		o.StageID, o.StageType = disp.ID, disp.Type
		_, refusal, _ := h.r.checkAcceptanceDispatch(ctx, nil, acceptanceTargetOpts{
			dispatcher: true, provisioning: resolveStageProvisioning(*disp, run.Repo, h.runnerEnv(), nil),
		})
		return h.refuse(o, refusal.Code, hdSpecProvisionDetail(refusal.Code, run.Repo))
	}
	if serr != nil {
		return h.refuse(o, hdRefuseStagesReadFailed, serr.Error())
	}
	if disp == nil {
		return h.refuse(o, hdRefuseNothingDispatchable, "")
	}
	o.StageID, o.StageType = disp.ID, disp.Type
	stageUUID, perr := uuid.Parse(disp.ID)
	if perr != nil {
		return h.refuse(o, hdRefuseStagesReadFailed, fmt.Sprintf("stage id %q is not a UUID", disp.ID))
	}

	// The stale path: a 'dispatched' stage this process is not running.
	respawn := false
	var epoch time.Time
	if !hostDispatchSpawnable(*disp) {
		if h.running[disp.ID] {
			return h.refuse(o, hdRefuseInFlight, "this process spawned the runner")
		}
		epoch = disp.UpdatedAt
		if disp.StartedAt != nil && disp.StartedAt.After(epoch) {
			epoch = *disp.StartedAt
		}
		if epoch.IsZero() || h.now().Sub(epoch) <= h.staleAfter {
			return h.refuse(o, hdRefuseInFlight, "dispatched within the liveness threshold")
		}
		switch h.probe(ctx, disp.ID) {
		case runnerDead:
		case runnerLive:
			return h.refuse(o, hdRefuseStaleRunnerLive, "a runner process for the stage is live but never flipped it running")
		default:
			return h.refuse(o, hdRefuseStaleRunnerUnknown, "runner liveness could not be probed")
		}
		if h.respawns == nil || !h.respawns.Allowed(disp.ID, epoch) {
			return h.refuse(o, hdRefuseStaleRespawnCap, "the stale re-spawn for this marker epoch was already used")
		}
		respawn = true
		o.Respawn = true
	}

	// (0) The repository all stop (ADR-151 D5, E116.1 / #5710). Every
	// in-flight case has returned above, so the stage here is spawnable or a
	// stale re-spawn candidate: a stop never touches in-flight work, and a
	// stale dead-runner re-spawn is a new spawn the stop parks. A binding stop
	// and an unreadable stop (fail closed) refuse before the dispatch hold,
	// in the marker's own order, and before the argv, the campaign-link read,
	// the gate reservation, the run_auto_driven act, the marker and the
	// spawn. The detail names the stops by id only. The backend marker
	// refuses the same stop for every other spawner; this early refusal keeps
	// the dispatcher from committing an act it cannot use. After the release
	// the next tick's run read carries no block and the stage spawns.
	if run.AllStop != nil {
		return h.refuse(o, hdRefuseRepositoryAllStop, hdRepositoryAllStopDetail(allStopIDsFromBlock(run.AllStop)))
	}
	if run.AllStopUnavailable {
		return h.refuse(o, hdRefuseRepositoryAllStopUnavailable, hdRepositoryAllStopUnavailableDetail)
	}

	// (0a) The operator per-run dispatch hold (E110.50 / #5486). Every in-flight
	// case has returned above (this process runs it, or it was dispatched
	// within the liveness threshold, or its runner is live or unprobed), so
	// the stage here is spawnable (hostDispatchSpawnable) or a stale re-spawn
	// candidate: the hold never touches in-flight work, and a stale re-spawn
	// is a new spawn the hold parks. A present hold (own or inherited) and an
	// unreadable hold (dispatch_hold_unavailable, fail closed) refuse before
	// the argv, the campaign-link read, the gate reservation, the
	// run_auto_driven act, the marker and the spawn. The backend marker
	// enforces the same hold for every other spawner; this early refusal
	// keeps the dispatcher from committing an act it cannot use.
	if hold := run.DispatchHold; hold != nil {
		return h.refuse(o, hdRefuseRunDispatchHeld, hdRunDispatchHeldDetail(hold))
	}
	if run.DispatchHoldUnavailable {
		return h.refuse(o, hdRefuseDispatchHoldUnavailable, "the backend could not read this run's dispatch hold (dispatch_hold_unavailable); the stage is not spawned until the read succeeds on a later tick")
	}

	// Compose the argv before any POST: it reads no state the act or marker
	// changes, so an unsupported executor refuses with nothing committed.
	forgeTarget, ferr := h.r.resolveRunForgeTarget(ctx, runID)
	if ferr != nil {
		return h.refuse(o, hdRefuseForgeUnresolved, ferr.Error())
	}
	baseBranch, berr := forgeTarget.resolveSpawnBaseBranch(runID, "")
	if berr != nil {
		return h.refuse(o, hdRefuseBaseBranchUnresolved, berr.Error())
	}
	repo := forgeTarget.Repo
	if repo == "" {
		repo = run.Repo
	}
	isChild := run.SliceIndex != nil && disp.Type == "implement"
	compose := func(dir string) ([]string, error) {
		return h.r.composeStageRunnerArgv(RunStageInput{
			RunID: run.ID, Workflow: run.WorkflowID, Stage: disp.Type,
			WorkingDir: dir, GitHubRepo: repo, BaseBranch: baseBranch,
		}, *disp, repo, baseBranch, true, forgeTarget)
	}
	var argv []string
	var agent string
	if isChild {
		a, aerr := stageRunnerAgent(run.ID, disp.ID, disp.Executor)
		if aerr != nil {
			return h.refuse(o, hdRefuseExecutorUnsupported, aerr.Error())
		}
		agent = a
		argv = childRunnerArgv(run.ID, disp.ID, h.r.api.baseURL, run.WorkflowID, run.WorkingDir, repo, forgeTarget, agent, baseBranch)
	} else {
		a, aerr := compose(run.WorkingDir)
		if aerr != nil {
			return h.refuse(o, hdRefuseExecutorUnsupported, aerr.Error())
		}
		argv = a
	}

	// (1) Campaign-link read, fail closed.
	link, lerr := h.r.api.GetRunCampaignLink(ctx, runID)
	if lerr != nil {
		o.CampaignRefused = true
		return h.refuse(o, hdRefuseCampaignUnavailable, lerr.Error())
	}
	if code, detail := campaignPermits(link); code != "" {
		o.CampaignRefused = true
		return h.refuse(o, code, detail)
	}

	// (1a) The blocking-budget verdict (ADR-030 Amendment A1 / #5473), after
	// the campaign-link read so a paused or held campaign refuses for campaign
	// state first (and pays no budget read), and before the round hold, the
	// lineage-lock probe and the gate, so a blocked stage takes no
	// reservation and posts nothing. It applies to every selected stage, fresh
	// or stale re-spawn, because both start a new agent runner; every
	// in-flight case has already returned, so nothing running is touched. The
	// backend decides the exemptions (an override-bound run, a merge-candidate
	// verify-only pass) before its budget read. An undecided verdict refuses
	// budget_check_failed (fail closed; the next tick retries) unless the
	// backend named this stage a verify-only pass. A new candidate counts
	// against the per-tick cap (CampaignRefused); a refresh is uncharged.
	budget, bErr := h.r.api.GetRunDispatchBudget(ctx, runID)
	if bErr != nil {
		if !hdBudgetUndecidedExempt(bErr, disp.ID) {
			o.CampaignRefused = true
			return h.refuse(o, hdRefuseBudgetCheckFailed, hdBudgetCheckFailedDetail(bErr))
		}
	} else if code, detail := hdBudgetRefusal(budget, disp.ID); code != "" {
		o.CampaignRefused = true
		return h.refuse(o, code, detail)
	}

	// (1b) The implement review round hold (#5298), after the campaign-link
	// read so a paused or held campaign refuses for campaign state first, and
	// before the gate, so a held acceptance takes no reservation and posts
	// nothing. It applies only to a fresh acceptance spawn; the stale re-spawn
	// of a dispatched stage is not held. A read error refuses fail closed. The
	// candidate reached the campaign-link read, so a new one counts against the
	// per-tick cap (CampaignRefused) exactly as a campaign refusal does.
	if disp.Type == "acceptance" && hostDispatchSpawnable(*disp) {
		hold, revErr := h.r.acceptanceRoundHold(ctx, runID, stages)
		if revErr != nil {
			o.CampaignRefused = true
			return h.refuse(o, hdRefuseReviewStatusReadFailed, revErr.Error())
		}
		if hold != "" {
			o.CampaignRefused = true
			return h.refuse(o, hold, hdRoundHoldDetail(hold))
		}
	}

	// (1c) The lineage-lock hold (#5485), for every selected stage, fresh or
	// stale re-spawn: a live runner of this lineage (typically the previous
	// stage tearing down its preview after its stage already settled) still
	// holds the lock the spawn would take, and a spawn into it dies category C
	// lineage_lock_contention. The probe runs the spawn's own fishhawk-runner
	// with the lineage inputs the spawn carries. A held lock or an undecidable
	// probe refuses before the gate, so no reservation, act, marker or spawn
	// follows; a new candidate counts against the per-tick cap (CampaignRefused),
	// and the stage spawns on the first tick that evaluates it after the lock
	// frees.
	//
	// A run whose decomposed_from the server REDACTED (E116.48 / #6201: the
	// parent is outside this dispatcher token's visibility) refuses here,
	// BEFORE the probe: the probe would compute the lock root from an empty
	// decomposed_from, i.e. the wrong lineage, and could report "free" while
	// the shared lineage is held. Fail closed with the token remedy; no
	// ancestor id is known, so none is printed. It reuses
	// lineage_lock_probe_failed (an undecidable lock), so the refusal-code set
	// is unchanged.
	if run.DecomposedFromRedacted {
		o.CampaignRefused = true
		return h.refuse(o, hdRefuseLineageLockProbeFailed, hdLineageLockRedactedParentDetail)
	}
	if h.lineageLock == nil {
		o.CampaignRefused = true
		return h.refuse(o, hdRefuseLineageLockProbeFailed, "no lineage lock probe is configured; deploy a fishhawk-runner that supports lineage-lock-status beside fishhawk-mcp")
	}
	lock := h.lineageLock(ctx, hostDispatchLineageLockInputFor(run, isChild))
	if lock.Err != nil {
		o.CampaignRefused = true
		return h.refuse(o, hdRefuseLineageLockProbeFailed, hdLineageLockProbeFailedDetail(lock.Err))
	}
	if lock.Held {
		o.CampaignRefused = true
		return h.refuse(o, hdRefuseLineageLockHeld, hdLineageLockHeldDetail(lock))
	}

	// (2) The gate: caps, ledger reservation and pause — the last local
	// predicate before any POST.
	if h.gate == nil {
		return h.refuse(o, hdRefuseGateUnconfigured, "no admission gate configured")
	}
	release, gcode, gerr := h.gate.Admit(ctx, hostDispatchCandidate{RunID: run.ID, StageID: disp.ID, StageType: disp.Type, Respawn: respawn})
	if gerr != nil {
		return h.refuse(o, "gate_failed", gerr.Error())
	}
	if gcode != "" {
		return h.refuse(o, gcode, "")
	}
	if release == nil {
		release = func() {}
	}
	// respawnHeld is true once this attempt holds the epoch's re-spawn. Every
	// exit before the spawn returns it (releaseRespawn), so only an attempted
	// spawn consumes the epoch.
	respawnHeld := false
	releaseRespawn := func(code, detail string) string {
		if !respawnHeld {
			return detail
		}
		respawnHeld = false
		if err := h.respawns.Release(disp.ID, epoch); err != nil {
			if isSpecProvisionRefusal(code) {
				log.Print("host dispatcher: stale re-spawn reservation was not returned after target.provision refusal")
				return detail
			}
			detail += "; returning the stale re-spawn reservation also failed, so this marker epoch stays consumed: " + err.Error()
		}
		return detail
	}
	// fail ends an admitted attempt with nothing spawned. It keeps
	// h.recorded: the stage is untouched, so the row already written covers
	// the next attempt of the same dispatch.
	fail := func(code, detail string) hostDispatchOutcome {
		release()
		o.Held = !o.StopMarkers
		detail = releaseRespawn(code, detail)
		if isSpecProvisionRefusal(code) {
			// Cleanup errors also contain local data. Rebuild last.
			detail = hdSpecProvisionDetail(code, repo)
		}
		return h.refuse(o, code, detail)
	}

	if respawn {
		got, rerr := h.respawns.Reserve(disp.ID, epoch)
		if rerr != nil {
			return fail(hdRefuseRespawnLedgerFailed, rerr.Error())
		}
		if !got {
			return fail(hdRefuseStaleRespawnCap, "the stale re-spawn for this marker epoch was already used")
		}
		respawnHeld = true
	}

	env := h.runnerEnv()
	// Acceptance admission and target check run after the campaign and pause
	// checks so a held campaign's acceptance stage is never settled here.
	if disp.Type == "acceptance" {
		selected, admission, _, admitErr := h.r.admitAcceptance(ctx, runID, stageUUID, *disp)
		if admitErr != nil {
			return fail(hdRefuseAcceptanceAdmission, admitErr.Error())
		}
		if admission != nil && admission.ShortCircuited {
			return fail(hdRefuseAcceptanceShortCircut, "the server settled the acceptance stage without a runner")
		}
		checkedDir, refusal, _ := h.r.checkAcceptanceDispatch(ctx, admission, acceptanceTargetOpts{
			workingDir: run.WorkingDir, dirProvided: true, dispatcher: true, autoPreview: true,
			provisioning: resolveStageProvisioning(selected, repo, env, h.r.getenv),
		})
		if refusal != nil {
			code := refusal.Code
			if code == "" {
				code = hdRefuseAcceptanceNeedsTarget
			}
			return fail(code, refusal.Detail)
		}
		if checkedDir != run.WorkingDir {
			// Pin the canonical path used by both Git probes, not its alias.
			argv, err = compose(checkedDir)
			if err != nil {
				return fail(hdRefuseExecutorUnsupported, err.Error())
			}
		}
	}

	// (3) Record run_auto_driven, fail closed — once per dispatch attempt,
	// however many ticks its marker is queued or refused.
	attempt := hostDispatchAttempt(*disp)
	if prev, ok := h.recorded[disp.ID]; !ok || prev != attempt {
		note := ""
		if respawn {
			note = staleRedispatchNote
		}
		if _, rerr := h.r.api.RecordAutoDriveAct(ctx, runID, RecordAutoDriveAct{
			Action: autoDriveDispatchActionName,
			Stage:  disp.Type,
			Source: hostdispatcher.SourceTag,
			Note:   note,
		}); rerr != nil {
			return fail(hdRefuseRecordFailed, rerr.Error())
		}
		h.recorded[disp.ID] = attempt
	}

	// (4) The host-dispatch marker.
	hdr, hderr := h.r.api.HostDispatchStage(ctx, runID, stageUUID)
	if hderr != nil {
		if q, queued := asConcurrencySlotQueued(hderr); queued {
			release()
			o.CapacityEvaluated = true
			o.CapacityWarning = q.CapacityWarning
			o.QueueEpisode = true
			return h.refuse(o, hdRefuseSlotQueued, releaseRespawn(hdRefuseSlotQueued, hderr.Error()))
		}
		if asHostMemoryPressure(hderr) {
			o.StopMarkers = true
			return fail(hdRefuseMemoryPressure, hderr.Error())
		}
		code := hdRefuseMarkerFailed
		var ae *apiError
		if errors.As(hderr, &ae) && ae.Code != "" {
			code = ae.Code
		}
		if code == hdRefuseRunDispatchHeld {
			// A hold set between the run read and this POST (E110.50 /
			// #5486 L(f)). The 409's details carry the operator's free-text
			// reason, which hderr.Error() would append, so the recorded
			// detail is rebuilt from the hold's ids only.
			return fail(code, hdRunDispatchHeldDetail(runDispatchHoldFromDetails(ae.Details)))
		}
		if code == hdRefuseRepositoryAllStop || code == hdRefuseRepositoryAllStopUnavailable {
			// A stop engaged between the run read and this POST, or the
			// client's conversion of a 200 {transitioned:false} answer that
			// carries the all_stop block (a dead-runner re-spawn under a
			// stop). The 409's details carry the stop's reason and owner,
			// which hderr.Error() would append, so the recorded detail is
			// rebuilt from the stop ids only. It returns through fail, so
			// the gate reservation and the stale re-spawn reservation are
			// both handed back and nothing is spawned.
			return fail(code, hdRepositoryAllStopMarkerDetail(ae))
		}
		return fail(code, hderr.Error())
	}
	delete(h.recorded, disp.ID)
	if hdr.Transitioned && hdr.Concurrency != nil {
		o.CapacityEvaluated = true
		o.CapacityWarning = hdr.CapacityWarning
	}
	if !hdr.Transitioned && !respawn {
		release()
		return h.refuse(o, hdRefuseMarkerNotTransitioned, "another dispatcher won the marker")
	}
	if isChild && hdr.BaseBranch != "" {
		argv = childRunnerArgv(run.ID, disp.ID, h.r.api.baseURL, run.WorkflowID, run.WorkingDir, repo, forgeTarget, agent, hdr.BaseBranch)
	}

	report := func(ctx context.Context, category, reason, detail string, exitCode int) error {
		_, e := h.r.api.ReportStageFailure(ctx, runID, stageUUID, category, reason, detail, exitCode)
		return e
	}
	probe := h.r.stageStateProbe(runID, disp.ID)
	logPath, spawnErr := h.spawn(h.binary, argv, env, run.ID, disp.ID, report, probe)
	if spawnErr != nil {
		release()
		if errors.Is(spawnErr, errRunCancelledBeforeSpawn) {
			return h.refuse(o, hdRefuseSpawnCancelled, spawnErr.Error())
		}
		// The marker committed 'dispatched' before the spawn, and a failed
		// spawn has no reaper: report the category-C failure so the stage is
		// retryable rather than stranded (the run_children compensation).
		detail := spawnErr.Error()
		if rerr := report(ctx, "C", "runner_spawn_failed", detail, 0); rerr != nil {
			detail += "; the category-C failure report also failed: " + rerr.Error()
		}
		return h.refuse(o, hdRefuseSpawnFailed, detail)
	}
	h.running[disp.ID] = true
	o.Spawned = true
	o.LogPath = logPath
	return o
}
