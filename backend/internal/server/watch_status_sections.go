package server

// watch_status_sections.go holds the PURE section projections of the ADR-151
// D3 watch status read (#5712): JSON-tagged section types and builders over
// inputs the composer (watch_status.go) has already read. Nothing here reads
// a store, appends audit or transitions state, so every rule below is pinned
// by an in-memory test in watch_status_sections_test.go.
//
// Each named control is a one-line body so a counterfactual can mutate it in
// isolation: watchRowVisible, watchSlotCounts, watchHostSpawnable,
// watchDispatcherPaused, watchDispatcherTickFailing, watchDispatcherCapped,
// watchHolderLocal and watchPlanGateOpen; the failed-input gate is the
// `return nil, failed` line of watchStrandedStages, and the head-of-line
// overlay is the single watchOverlayHeadOfLine line of watchOverlayQueueBase.

import (
	"errors"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/concurrency"
	"github.com/kuhlman-labs/fishhawk/backend/internal/dispatcherheartbeat"
	"github.com/kuhlman-labs/fishhawk/backend/internal/hostdispatcher"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// watchStatusStrandedAfter is the quiet period after which an undispatched,
// unexcluded stage reads stranded: several dispatcher ticks and a slot
// waiter's refresh, well under the 28-68 minute strandings #5683 measured.
// The response echoes it as stranded_after_seconds.
const watchStatusStrandedAfter = 10 * time.Minute

// `unavailable` sources. repository_all_stop and merge_queue_wait_statistics
// have no code on main yet and are always listed with reason not_implemented
// (the remaining scope of #5712). dispatch_hold_until_merged is listed only
// read_failed, when an until_merged target of a projected hold could not be
// evaluated (#4762).
const (
	watchSourceRepositoryAllStop        = "repository_all_stop"
	watchSourceDispatchHoldUntilMerged  = "dispatch_hold_until_merged"
	watchSourceMergeQueueWaitStatistics = "merge_queue_wait_statistics"
	watchSourceConcurrency              = "concurrency"
	watchSourceHostDispatcherHeartbeats = "host_dispatcher_heartbeats"
	watchSourceDispatchHold             = "dispatch_hold"
	watchSourceRunStages                = "run_stages"
	watchSourceMergeQueue               = "merge_queue"
	watchSourceScopeAmendments          = "scope_amendments"
	watchSourceCampaignItems            = "campaign_items"
	watchSourceCampaignAccount          = "campaign_account"
	watchSourceCampaignItemAwaiting     = "campaign_item_awaiting"
	watchSourceRepositoryVisibility     = "repository_visibility"
	// The withheld sources (#5845): listed, always and only, on a watch
	// seat's read with reason withheld (watchWithheld).
	watchSourceHostDispatchers       = "host_dispatchers"
	watchSourceAwaitingHostCounts    = "awaiting_host_dispatcher_counts"
	watchSourceConcurrencyHostGroups = "concurrency_host_groups"
)

// `unavailable` reasons. withheld (#5845) names account- or host-wide state a
// watch seat may not see: it spans repositories, and a seat sees only its
// own. A withheld section reads as unknown, never as healthy or empty.
const (
	watchReasonNotImplemented = "not_implemented"
	watchReasonReadFailed     = "read_failed"
	watchReasonUnconfigured   = "unconfigured"
	watchReasonNotDerived     = "not_derived"
	watchReasonWithheld       = "withheld"
)

// The withheld entries' server-constant details.
const (
	watchWithheldHostDispatchersDetail = "host_dispatchers describes the account's host dispatchers across every repository; a watch seat sees only its own repository, so it is withheld (read it as unknown, never healthy)"
	watchWithheldAwaitingDetail        = "an item's awaiting.host_dispatcher daily_cap, spawns_today, last_heartbeat_at and budget_source describe the account's host dispatcher across repositories and are withheld from a watch seat; state, host, the refusal fields, tick_failure_code and cap_resets_at stay. A capped item's next_step may still name the withheld daily_cap"
	watchWithheldConcurrencyDetail     = "limit, position and other_holders of a host-scoped concurrency group (host:*, local-implement:*, local-verify:*) count work across repositories and are withheld from a watch seat: they read 0 (unknown); its own holders and its stage's queued or holding status stay"
	watchWithheldAdmissionHoldDetail   = "the deployment's host admission hold spans repositories and is withheld from a watch seat (read it as unknown)"
	watchWithheldCrossingsDetail       = "the account's ops-monitor threshold crossings span repositories and are withheld from a watch seat (read them as unknown)"
)

// watchWithheld is the unavailable entry for a source withheld from a watch
// seat.
func watchWithheld(source, detail string) watchUnavailable {
	return watchUnavailable{Source: source, Reason: watchReasonWithheld, Detail: detail}
}

// watchHostScopedGroup reports whether a concurrency group counts work across
// repositories: a host-scoped key (host:<host>:capacity and every other
// host:<host>:* group) or a local-implement:/local-verify: group.
func watchHostScopedGroup(group, scope string) bool {
	return scope == string(concurrency.ScopeHost) || strings.HasPrefix(group, "host:") ||
		strings.HasPrefix(group, concurrency.DefaultGroupPrefix) || strings.HasPrefix(group, concurrency.VerifyGroupPrefix)
}

// watchWithholdHostGroupCounts zeroes, for a watch seat, the cross-repository
// counts of every host-scoped group in b: limit, position and other_holders,
// on the binding group's top-level fields and on each groups[] entry. The
// local holders and the stage's status stay. Nil-safe.
func watchWithholdHostGroupCounts(b *watchStageConcurrency) {
	if b == nil {
		return
	}
	if watchHostScopedGroup(b.Group, "") {
		b.Limit, b.Position, b.OtherHolders = 0, 0, 0
	}
	for i := range b.Groups {
		if g := &b.Groups[i]; watchHostScopedGroup(g.Group, g.Scope) {
			g.Limit, g.Position, g.OtherHolders = 0, 0, 0
		}
	}
}

// watchWithholdAwaitingHostCounts drops, for a watch seat, the
// account-scoped fields of an item's awaiting.host_dispatcher: daily_cap,
// spawns_today, last_heartbeat_at and budget_source (each omitted when zero).
// state, host, refusal_code, refusal_detail, refusal_first_at,
// tick_failure_code and cap_resets_at stay: they are why this repository's
// own work is blocked. Nil-safe.
func watchWithholdAwaitingHostCounts(a *campaignItemAwaitingPayload) {
	if a == nil || a.HostDispatcher == nil {
		return
	}
	obs := *a.HostDispatcher
	obs.DailyCap, obs.SpawnsToday, obs.LastHeartbeatAt, obs.BudgetSource = 0, 0, time.Time{}, ""
	a.HostDispatcher = &obs
}

// errWatchSourceUnconfigured marks an unwired input (a nil store) when it is
// handed to a builder as an error, so the builder names it unconfigured
// rather than read_failed.
var errWatchSourceUnconfigured = errors.New("watch status: source unconfigured")

// watchUnavailable names one source the read could not use, and why. A
// section derived from it is omitted, never rendered empty. Detail is
// server-constant text, never a store error.
type watchUnavailable struct {
	Source     string `json:"source"`
	Reason     string `json:"reason"`
	Detail     string `json:"detail,omitempty"`
	CampaignID string `json:"campaign_id,omitempty"`
	ItemID     string `json:"item_id,omitempty"`
	RunID      string `json:"run_id,omitempty"`
}

// watchUnavailableFor is the entry for a failed (read_failed) or unwired
// (errWatchSourceUnconfigured, unconfigured) input.
func watchUnavailableFor(source string, err error) watchUnavailable {
	if errors.Is(err, errWatchSourceUnconfigured) {
		return watchUnavailable{Source: source, Reason: watchReasonUnconfigured}
	}
	return watchUnavailable{Source: source, Reason: watchReasonReadFailed}
}

// watchNotImplementedSources is the always-listed pair with no source on
// main: repository all stops (#5710) and the ADR-150 D8 wait statistics
// (#5651). until_merged holds (#4762) are projected now (watchUntilMergedUnavailable).
func watchNotImplementedSources() []watchUnavailable {
	return []watchUnavailable{
		{Source: watchSourceRepositoryAllStop, Reason: watchReasonNotImplemented},
		{Source: watchSourceMergeQueueWaitStatistics, Reason: watchReasonNotImplemented},
	}
}

// watchUntilMergedUnavailable names dispatch_hold_until_merged read_failed for
// runID when hold (projectRunDispatchHold, which writes nothing) carries an
// until_merged target whose evaluation failed (state unknown). The hold block
// itself is kept: an unknown target fails toward held. nil otherwise.
func watchUntilMergedUnavailable(runID uuid.UUID, hold *runDispatchHoldPayload) *watchUnavailable {
	if hold == nil {
		return nil
	}
	for _, t := range hold.UntilMerged {
		if t.State == untilMergedStateUnknown {
			return &watchUnavailable{Source: watchSourceDispatchHoldUntilMerged, Reason: watchReasonReadFailed, RunID: runID.String(),
				Detail: "an until_merged target of the run's dispatch hold could not be evaluated; it reads as state unknown and the hold stays"}
		}
	}
	return nil
}

// watchRowVisible is enforceAccount's ownership predicate (middleware.go): a
// row is visible when it is untenanted or the caller's own. With caller empty
// it admits untenanted rows only, which the list queries do NOT do (an empty
// AccountID filter there is no constraint), so the composer re-filters every
// listed row through it.
func watchRowVisible(caller, row string) bool { return row == "" || row == caller }

// watchSlotCounts reports whether an ACTIVE slot row marks its stage as on
// its way to dispatch: a held row always counts; a queued row counts only
// while its waiter is live (hostDispatcherQueuedStages' liveness rule).
func watchSlotCounts(st concurrency.Status) bool {
	return st.State == concurrency.SlotHeld || st.WaiterLive
}

// watchHostSpawnable reports whether the host dispatcher, not an operator,
// dispatches the run's pending stages: auto_dispatch and runner_kind local
// (hostDispatchKind, ADR-104 Q3). Only such a run can strand.
func watchHostSpawnable(r *run.Run) bool {
	k, _ := hostDispatchKind(r)
	return k == awaitingKindHostDispatcher
}

// Dispatcher-wide causes a FRESH heartbeat blocks every stage of its account
// with, the predicates hostDispatcherRecordVerdict applies.
const (
	watchDispatcherCausePaused      = "paused"
	watchDispatcherCauseTickFailure = "tick_failure"
	watchDispatcherCauseDailyCap    = "daily_cap"
)

func watchDispatcherPaused(hb hostdispatcher.Heartbeat) bool { return hb.Paused }

func watchDispatcherTickFailing(hb hostdispatcher.Heartbeat) bool { return hb.TickFailureCode != "" }

// watchDispatcherCapped is the daily cap as hostDispatcherRecordVerdict reads
// it: a cap is set, it is reached, and the count is for today (UTC).
func watchDispatcherCapped(hb hostdispatcher.Heartbeat, now time.Time) bool {
	return hb.DailyCap > 0 && hb.SpawnsToday >= hb.DailyCap && hb.SpawnsDay == now.UTC().Format(time.DateOnly)
}

// watchDispatcherCause is rec's dispatcher-wide cause, or "" when it blocks
// nothing. The caller has already established that rec is fresh.
func watchDispatcherCause(rec dispatcherheartbeat.Record, now time.Time) string {
	switch hb := rec.Heartbeat; {
	case watchDispatcherPaused(hb):
		return watchDispatcherCausePaused
	case watchDispatcherTickFailing(hb):
		return watchDispatcherCauseTickFailure
	case watchDispatcherCapped(hb, now):
		return watchDispatcherCauseDailyCap
	}
	return ""
}

// watchRecordNamesRun reports whether any of hb's run_refusals names runID,
// whatever stage it names (the `since` fold).
func watchRecordNamesRun(hb hostdispatcher.Heartbeat, runID string) bool {
	return slices.ContainsFunc(hb.RunRefusals, func(r hostdispatcher.RunRefusal) bool { return r.RunID == runID })
}

// watchActiveStage is the run's ACTIVE stage, classifyCampaignItemAwaiting's
// rule: the earliest failed-or-non-terminal stage by sequence; nil with none.
func watchActiveStage(stages []*run.Stage) *run.Stage {
	ordered := slices.Clone(stages)
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i] == nil || ordered[j] == nil {
			return ordered[j] == nil && ordered[i] != nil
		}
		return ordered[i].Sequence < ordered[j].Sequence
	})
	for _, st := range ordered {
		if st != nil && (st.State == run.StageStateFailed || !st.State.IsTerminal()) {
			return st
		}
	}
	return nil
}

// watchStrandedCandidate is one live run's classifier input.
type watchStrandedCandidate struct {
	Run    *run.Run
	Stages []*run.Stage
	// Slot is the ACTIVE stage's active slot row; nil means it has none.
	Slot *concurrency.Status
	// Records are the heartbeats listed for the run's account, fresh or
	// stale.
	Records []dispatcherheartbeat.Record
	// Hold is the run's EFFECTIVE dispatch hold (own or inherited); nil none.
	Hold *runDispatchHoldPayload
	// LatestHoldClear is the newest run_dispatch_hold_cleared on the run and
	// its VISIBLE ancestors (#6201: the composer skips an ancestor the caller
	// could not GET); zero with none.
	LatestHoldClear time.Time
	Now             time.Time
	Bound           time.Duration
}

// watchStrandedStage is one stranded_stages entry.
type watchStrandedStage struct {
	RunID        string    `json:"run_id"`
	StageID      string    `json:"stage_id"`
	StageType    string    `json:"stage_type"`
	StageState   string    `json:"stage_state"`
	Since        time.Time `json:"since"`
	QuietSeconds int64     `json:"quiet_seconds"`
}

// watchDispatcherBlockedStage is one dispatcher_blocked_stages entry: a stage
// that would read stranded but for a fresh dispatcher's paused, failing or
// capped state, which is its reported cause.
type watchDispatcherBlockedStage struct {
	RunID           string    `json:"run_id"`
	StageID         string    `json:"stage_id"`
	StageType       string    `json:"stage_type"`
	StageState      string    `json:"stage_state"`
	Since           time.Time `json:"since"`
	Host            string    `json:"host"`
	Cause           string    `json:"cause"`
	TickFailureCode string    `json:"tick_failure_code,omitempty"`
}

// watchStageVerdict is the classifier's result: at most one of the two is
// set; neither means the stage is not stuck (or not eligible).
type watchStageVerdict struct {
	Stranded *watchStrandedStage
	Blocked  *watchDispatcherBlockedStage
}

// watchClassifyStage classifies a live run's active stage. It is stranded
// only when the run is host-spawnable, the active stage is pending or
// awaiting_host_dispatch, no counting slot row exists, no FRESH heartbeat
// carries the run's entry (hostDispatcherRunEntry, which discards an entry
// naming another stage), no effective hold exists, no fresh heartbeat is
// paused, failing its tick or at its daily cap, and the stage has been quiet
// for longer than Bound (watchStageSince). When a fresh heartbeat is paused,
// failing or capped and every other condition holds, the stage is reported
// as dispatcher_blocked with that cause instead. A failed or unwired input is
// the section gate's concern (watchStrandedStages), never this function's:
// it reads absent inputs as absent.
func watchClassifyStage(c watchStrandedCandidate) watchStageVerdict {
	if c.Run == nil || !watchHostSpawnable(c.Run) {
		return watchStageVerdict{}
	}
	active := watchActiveStage(c.Stages)
	if active == nil || (active.State != run.StageStatePending && active.State != run.StageStateAwaitingHostDispatch) {
		return watchStageVerdict{}
	}
	if c.Slot != nil && watchSlotCounts(*c.Slot) {
		return watchStageVerdict{}
	}
	if c.Hold != nil {
		return watchStageVerdict{}
	}
	runID, stageID := c.Run.ID.String(), active.ID.String()
	var blocker *dispatcherheartbeat.Record
	var cause string
	for i := range c.Records {
		rec := &c.Records[i]
		if !hostDispatcherRecordFresh(*rec, c.Now) {
			continue
		}
		if hostDispatcherRunEntry(rec.Heartbeat, runID, stageID) != nil {
			return watchStageVerdict{}
		}
		if rc := watchDispatcherCause(*rec, c.Now); rc != "" && (blocker == nil || watchRecordNewer(*rec, *blocker)) {
			blocker, cause = rec, rc
		}
	}
	since := watchStageSince(c, active)
	if c.Now.Sub(since) <= c.Bound {
		return watchStageVerdict{}
	}
	if blocker != nil {
		out := &watchDispatcherBlockedStage{
			RunID: runID, StageID: stageID, StageType: string(active.Type), StageState: string(active.State),
			Since: since, Host: blocker.HostLabel, Cause: cause,
		}
		if cause == watchDispatcherCauseTickFailure {
			out.TickFailureCode = blocker.Heartbeat.TickFailureCode
		}
		return watchStageVerdict{Blocked: out}
	}
	return watchStageVerdict{Stranded: &watchStrandedStage{
		RunID: runID, StageID: stageID, StageType: string(active.Type), StageState: string(active.State),
		Since: since, QuietSeconds: int64(c.Now.Sub(since) / time.Second),
	}}
}

// watchRecordNewer orders blocking records: the newest received_at, then the
// lower host label (the heartbeat classifier's tie-break).
func watchRecordNewer(a, b dispatcherheartbeat.Record) bool {
	if !a.ReceivedAt.Equal(b.ReceivedAt) {
		return a.ReceivedAt.After(b.ReceivedAt)
	}
	return a.HostLabel < b.HostLabel
}

// watchStageSince is the newest observable activity bearing on the active
// stage: its own UpdatedAt and every earlier-sequence stage's, the run's
// CreatedAt, the newest hold clear on the run or a VISIBLE ancestor (#6201),
// and the ReceivedAt of every listed heartbeat (fresh or stale) whose
// run_refusals names the run. A queued slot row's end is not observable once the row goes
// inactive, so a stage whose slot wait ended recently can read stranded up to
// one bound early (the documented approximation).
func watchStageSince(c watchStrandedCandidate, active *run.Stage) time.Time {
	since := c.Run.CreatedAt
	for _, st := range c.Stages {
		if st != nil && st.Sequence <= active.Sequence {
			since = watchLater(since, st.UpdatedAt)
		}
	}
	since = watchLater(since, c.LatestHoldClear)
	runID := c.Run.ID.String()
	for _, rec := range c.Records {
		if watchRecordNamesRun(rec.Heartbeat, runID) {
			since = watchLater(since, rec.ReceivedAt)
		}
	}
	return since
}

func watchLater(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// watchStrandedSection carries both stuck-stage lists. Neither is ever nil.
type watchStrandedSection struct {
	StrandedAfterSeconds int64                         `json:"stranded_after_seconds"`
	StrandedStages       []watchStrandedStage          `json:"stranded_stages"`
	DispatcherBlocked    []watchDispatcherBlockedStage `json:"dispatcher_blocked_stages"`
}

// watchStrandedStages is the section gate. Any failed or unwired input
// (concurrency, heartbeats, dispatch holds, a live run's stages) omits the
// WHOLE section and passes
// the entries through: the composer builds candidates even when an input
// failed, and such a candidate reads exactly like a stranded stage (no slot
// row, no refusal, no hold), so this guard alone keeps a failed read from
// yielding a stranded entry. The bound is the first candidate's (every
// candidate shares the composer's).
func watchStrandedStages(cands []watchStrandedCandidate, failed []watchUnavailable) (*watchStrandedSection, []watchUnavailable) {
	if len(failed) > 0 {
		return nil, failed
	}
	out := &watchStrandedSection{
		StrandedAfterSeconds: int64(watchStatusStrandedAfter / time.Second),
		StrandedStages:       []watchStrandedStage{},
		DispatcherBlocked:    []watchDispatcherBlockedStage{},
	}
	if len(cands) > 0 {
		out.StrandedAfterSeconds = int64(cands[0].Bound / time.Second)
	}
	for _, c := range cands {
		v := watchClassifyStage(c)
		if v.Stranded != nil {
			out.StrandedStages = append(out.StrandedStages, *v.Stranded)
		}
		if v.Blocked != nil {
			out.DispatcherBlocked = append(out.DispatcherBlocked, *v.Blocked)
		}
	}
	return out, nil
}

// Queue-phase overlay vocabulary (#5683's): a live verifying entry is
// reported verifying only while its pass stage has a live runner (dispatched
// or running; fishhawkd cannot probe host processes, so that is the server's
// view of a live runner). ADR-151 D3.
const (
	watchQueuePhaseVerifying                   = string(mergequeue.PhaseVerifying)
	watchQueuePhaseVerifyQueued                = "verify_queued"
	watchQueuePhaseVerifyNotDispatched         = "verify_not_dispatched"
	watchQueuePhaseVerifySettled               = "verify_settled"
	watchQueuePhaseVerifyAwaitingScopeDecision = "verify_awaiting_scope_decision"
)

// watchVerifySlot names a verify_queued pass stage's binding slot row.
type watchVerifySlot struct {
	Group    string `json:"group"`
	Status   string `json:"status"`
	Position int    `json:"position,omitempty"`
}

// watchQueuePhaseFields are the overlay's added wire fields, on both
// entries[] and head_of_line.
type watchQueuePhaseFields struct {
	StoredPhase      string           `json:"stored_phase,omitempty"`
	PhaseUnavailable bool             `json:"phase_unavailable,omitempty"`
	PassStageID      string           `json:"pass_stage_id,omitempty"`
	PassStageState   string           `json:"pass_stage_state,omitempty"`
	VerifySlot       *watchVerifySlot `json:"verify_slot,omitempty"`
}

// watchQueueOverlay is one entry's derived phase: Phase replaces the stored
// phase ("" omits it), Fields are added, and Unavailable names the input the
// phase could not be derived without.
type watchQueueOverlay struct {
	Phase       string
	Fields      watchQueuePhaseFields
	Unavailable *watchUnavailable
}

// watchQueuePhase derives a queue entry's phase. A held entry, or a live one
// whose stored phase is not verifying, is unchanged. For a live verifying
// entry the pass stage decides, and only dispatched or running reads
// verifying (ADR-151 D3): succeeded, failed, cancelled or superseded, and
// awaiting_approval (the pre-pass gate the settle path restores), read
// verify_settled; awaiting_scope_decision reads
// verify_awaiting_scope_decision; pending or awaiting_host_dispatch reads
// verify_queued with a counting slot row (watchSlotCounts) and
// verify_not_dispatched without one. Every other state (awaiting_input,
// awaiting_children, awaiting_deploy_approval, awaiting_deployment, and any
// state added later) OMITS the phase with phase_unavailable and a
// run_stages/not_derived `unavailable` entry. When the pass stage is unknown
// (passErr, or none), or it is pending and the slot read failed (slotErr),
// the phase is likewise OMITTED with phase_unavailable and an `unavailable`
// entry, never verify_not_dispatched. stored_phase, pass_stage_id and
// pass_stage_state are attached whenever known.
func watchQueuePhase(runID, storedPhase string, live bool, pass *run.Stage, passErr error,
	slot *concurrency.Status, slotErr error) watchQueueOverlay {
	ov := watchQueueOverlay{Phase: storedPhase, Fields: watchQueuePhaseFields{StoredPhase: storedPhase}}
	if pass != nil && passErr == nil {
		ov.Fields.PassStageID, ov.Fields.PassStageState = pass.ID.String(), string(pass.State)
	}
	if !live || storedPhase != watchQueuePhaseVerifying {
		return ov
	}
	if passErr != nil || pass == nil {
		u := watchUnavailable{Source: watchSourceRunStages, Reason: watchReasonNotDerived, RunID: runID}
		if passErr != nil {
			u = watchUnavailableFor(watchSourceRunStages, passErr)
			u.RunID = runID
		}
		return watchQueuePhaseOmitted(ov, u)
	}
	switch pass.State {
	case run.StageStateDispatched, run.StageStateRunning:
		ov.Phase = watchQueuePhaseVerifying
	case run.StageStateAwaitingApproval:
		ov.Phase = watchQueuePhaseVerifySettled
	case run.StageStateAwaitingScopeDecision:
		ov.Phase = watchQueuePhaseVerifyAwaitingScopeDecision
	case run.StageStatePending, run.StageStateAwaitingHostDispatch:
		if slotErr != nil {
			u := watchUnavailableFor(watchSourceConcurrency, slotErr)
			u.RunID = runID
			return watchQueuePhaseOmitted(ov, u)
		}
		if slot != nil && watchSlotCounts(*slot) {
			ov.Phase = watchQueuePhaseVerifyQueued
			blk := toStageConcurrency(*slot)
			ov.Fields.VerifySlot = &watchVerifySlot{Group: blk.Group, Status: blk.Status, Position: blk.Position}
			return ov
		}
		ov.Phase = watchQueuePhaseVerifyNotDispatched
	default:
		if !pass.State.IsTerminal() {
			return watchQueuePhaseOmitted(ov, watchUnavailable{Source: watchSourceRunStages, Reason: watchReasonNotDerived, RunID: runID})
		}
		ov.Phase = watchQueuePhaseVerifySettled
	}
	return ov
}

func watchQueuePhaseOmitted(ov watchQueueOverlay, u watchUnavailable) watchQueueOverlay {
	ov.Phase = ""
	ov.Fields.PhaseUnavailable = true
	ov.Unavailable = &u
	return ov
}

// watchQueueEntry is a merge-queue entry with the phase overlay.
type watchQueueEntry struct {
	mergeQueueEntryView
	watchQueuePhaseFields
}

// watchQueueHeadOfLine is the head of line with the phase overlay.
type watchQueueHeadOfLine struct {
	mergeQueueHeadOfLine
	watchQueuePhaseFields
}

// watchQueueBase is one base's queue with every entry and the head of line
// overlaid.
type watchQueueBase struct {
	BaseRef    string                   `json:"base_ref"`
	Entries    []watchQueueEntry        `json:"entries"`
	HeadOfLine *watchQueueHeadOfLine    `json:"head_of_line,omitempty"`
	ETABasis   mergeQueueETABasis       `json:"eta_basis"`
	Ejections  []mergeQueueEjectionView `json:"ejections"`
}

// watchOverlayQueueBase applies overlays (keyed by entry id) to every
// entries[i] AND to the head of line: mergeQueueHeadOfLineFor copies the
// stored phase into head_of_line separately, so overlaying entries alone
// would leave a stale `verifying` there. An entry with no overlay is
// unchanged.
func watchOverlayQueueBase(view mergeQueueBaseView, overlays map[string]watchQueueOverlay) watchQueueBase {
	base := watchQueueBase{
		BaseRef:   view.BaseRef,
		Entries:   make([]watchQueueEntry, 0, len(view.Entries)),
		ETABasis:  view.ETABasis,
		Ejections: view.Ejections,
	}
	if base.Ejections == nil {
		base.Ejections = []mergeQueueEjectionView{}
	}
	for _, e := range view.Entries {
		we := watchQueueEntry{mergeQueueEntryView: e}
		if ov, ok := overlays[e.EntryID]; ok {
			we.Phase, we.watchQueuePhaseFields = ov.Phase, ov.Fields
		}
		base.Entries = append(base.Entries, we)
	}
	if view.HeadOfLine != nil {
		base.HeadOfLine = &watchQueueHeadOfLine{mergeQueueHeadOfLine: *view.HeadOfLine}
	}
	base.HeadOfLine = watchOverlayHeadOfLine(base.HeadOfLine, overlays)
	return base
}

func watchOverlayHeadOfLine(h *watchQueueHeadOfLine, overlays map[string]watchQueueOverlay) *watchQueueHeadOfLine {
	if h == nil {
		return nil
	}
	if ov, ok := overlays[h.EntryID]; ok {
		h.Phase, h.watchQueuePhaseFields = ov.Phase, ov.Fields
	}
	return h
}

// watchHolderLocal reports whether a holder may be named: its run is one of
// this repository's visible live runs. Holders are account-scoped, not
// repository-scoped (concurrency/store.go), so every other holder is counted,
// never named.
func watchHolderLocal(h concurrencyHolder, local map[uuid.UUID]bool) bool { return local[h.RunID] }

// watchConcurrencyGroupState is a group of a redacted block.
type watchConcurrencyGroupState struct {
	Group        string              `json:"group"`
	Scope        string              `json:"scope,omitempty"`
	Limit        int                 `json:"limit"`
	Position     int                 `json:"position,omitempty"`
	Holders      []concurrencyHolder `json:"holders"`
	OtherHolders int                 `json:"other_holders"`
}

// watchStageConcurrency is a stage's concurrency block with every holder
// outside the visible live runs reduced to a count (other_holders). It copies
// stageConcurrency field by field, so a holder-bearing field added there does
// not reach this read until it is redacted here.
type watchStageConcurrency struct {
	Status           string                       `json:"status"`
	Group            string                       `json:"group"`
	Limit            int                          `json:"limit"`
	Position         int                          `json:"position,omitempty"`
	Holders          []concurrencyHolder          `json:"holders"`
	OtherHolders     int                          `json:"other_holders"`
	EnqueuedAt       time.Time                    `json:"enqueued_at"`
	AcquiredAt       *time.Time                   `json:"acquired_at,omitempty"`
	WaiterLive       bool                         `json:"waiter_live"`
	Promoted         bool                         `json:"promoted,omitempty"`
	Host             string                       `json:"host,omitempty"`
	HeldDispatchedAt *time.Time                   `json:"held_dispatched_at,omitempty"`
	AdmissionNonce   string                       `json:"admission_nonce,omitempty"`
	Groups           []watchConcurrencyGroupState `json:"groups"`
}

// watchRedactConcurrency is the ONLY path a concurrency block takes into the
// watch response: runs[].stages[].concurrency, concurrency_groups[] (through
// watchConcurrencyGroups) and any copy nested in a campaign item. local is
// the set of this repository's visible live run ids. Nil in, nil out.
func watchRedactConcurrency(block *stageConcurrency, local map[uuid.UUID]bool) *watchStageConcurrency {
	if block == nil {
		return nil
	}
	out := &watchStageConcurrency{
		Status: block.Status, Group: block.Group, Limit: block.Limit, Position: block.Position,
		EnqueuedAt: block.EnqueuedAt, AcquiredAt: block.AcquiredAt, WaiterLive: block.WaiterLive,
		Promoted: block.Promoted, Host: block.Host, HeldDispatchedAt: block.HeldDispatchedAt,
		AdmissionNonce: block.AdmissionNonce, Groups: make([]watchConcurrencyGroupState, 0, len(block.Groups)),
	}
	out.Holders, out.OtherHolders = watchRedactHolders(block.Holders, local)
	for _, g := range block.Groups {
		wg := watchConcurrencyGroupState{Group: g.Group, Scope: g.Scope, Limit: g.Limit, Position: g.Position}
		wg.Holders, wg.OtherHolders = watchRedactHolders(g.Holders, local)
		out.Groups = append(out.Groups, wg)
	}
	return out
}

// watchRedactHolders keeps the local holders (never nil) and counts the rest.
func watchRedactHolders(hs []concurrencyHolder, local map[uuid.UUID]bool) ([]concurrencyHolder, int) {
	kept := make([]concurrencyHolder, 0, len(hs))
	for _, h := range hs {
		if watchHolderLocal(h, local) {
			kept = append(kept, h)
		}
	}
	return kept, len(hs) - len(kept)
}

// watchConcurrencyBlock is one queried stage's redacted block, the
// aggregation input.
type watchConcurrencyBlock struct {
	RunID   uuid.UUID
	StageID uuid.UUID
	Block   *watchStageConcurrency
}

// watchConcurrencyWaiter is a queried stage of this repository queued in the
// group. The group's full waiter list is not read (remaining scope).
type watchConcurrencyWaiter struct {
	RunID      uuid.UUID `json:"run_id"`
	StageID    uuid.UUID `json:"stage_id"`
	Position   int       `json:"position,omitempty"`
	WaiterLive bool      `json:"waiter_live"`
}

// watchConcurrencyGroup is one concurrency_groups[] entry.
type watchConcurrencyGroup struct {
	Group        string                   `json:"group"`
	Scope        string                   `json:"scope,omitempty"`
	Limit        int                      `json:"limit"`
	Holders      []concurrencyHolder      `json:"holders"`
	OtherHolders int                      `json:"other_holders"`
	Waiters      []watchConcurrencyWaiter `json:"waiters"`
}

// watchConcurrencyGroups aggregates REDACTED blocks by group key. Holders are
// the union of the blocks' local holders (deduplicated by stage); every
// block's group view comes from one StatusForStages read, so other_holders is
// the largest count any block carries. waiters lists the queried stages of
// local runs that are queued in the group, in position order. Groups sort by
// key.
func watchConcurrencyGroups(blocks []watchConcurrencyBlock, local map[uuid.UUID]bool) []watchConcurrencyGroup {
	byKey := map[string]*watchConcurrencyGroup{}
	seen := map[string]map[uuid.UUID]bool{}
	for _, b := range blocks {
		if b.Block == nil {
			continue
		}
		for _, g := range b.Block.Groups {
			agg := byKey[g.Group]
			if agg == nil {
				agg = &watchConcurrencyGroup{Group: g.Group, Scope: g.Scope, Limit: g.Limit,
					Holders: []concurrencyHolder{}, Waiters: []watchConcurrencyWaiter{}}
				byKey[g.Group], seen[g.Group] = agg, map[uuid.UUID]bool{}
			}
			agg.OtherHolders = max(agg.OtherHolders, g.OtherHolders)
			for _, h := range g.Holders {
				if !seen[g.Group][h.StageID] {
					seen[g.Group][h.StageID] = true
					agg.Holders = append(agg.Holders, h)
				}
			}
			if b.Block.Status == stageConcurrencyStatusQueued && local[b.RunID] {
				agg.Waiters = append(agg.Waiters, watchConcurrencyWaiter{
					RunID: b.RunID, StageID: b.StageID, Position: g.Position, WaiterLive: b.Block.WaiterLive})
			}
		}
	}
	out := make([]watchConcurrencyGroup, 0, len(byKey))
	for _, g := range byKey {
		sort.SliceStable(g.Waiters, func(i, j int) bool { return g.Waiters[i].Position < g.Waiters[j].Position })
		out = append(out, *g)
	}
	sort.Slice(out, func(i, j int) bool { return strings.Compare(out[i].Group, out[j].Group) < 0 })
	return out
}

// watchHostDispatcher is one host_dispatchers[] entry. Fresh and
// stale_after_seconds use the record's own interval (hostdispatcher
// StaleAfter); run_refusals keeps only entries naming a visible live run.
type watchHostDispatcher struct {
	Host               string                      `json:"host"`
	LastHeartbeatAt    time.Time                   `json:"last_heartbeat_at"`
	AgeSeconds         int64                       `json:"age_seconds"`
	Fresh              bool                        `json:"fresh"`
	StaleAfterSeconds  int64                       `json:"stale_after_seconds"`
	Paused             bool                        `json:"paused"`
	TickFailureCode    string                      `json:"tick_failure_code,omitempty"`
	InFlight           int                         `json:"in_flight"`
	DailyCap           int                         `json:"daily_cap,omitempty"`
	SpawnsToday        int                         `json:"spawns_today"`
	HostCapacity       *int                        `json:"host_capacity,omitempty"`
	HostImplementLimit *int                        `json:"host_implement_limit,omitempty"`
	RunRefusals        []hostdispatcher.RunRefusal `json:"run_refusals"`
}

// watchRefusalParentUnreadable is the host dispatcher's parent_unreadable
// refusal code (mcpserver hdRefuseParentUnreadable).
const watchRefusalParentUnreadable = "parent_unreadable"

// watchHostDispatchers projects the caller's listed heartbeats. A record the
// caller may not see (watchRowVisible on its account) is dropped, and so is
// every refusal whose run is not in local (an unparseable run id included).
// A parent_unreadable refusal's detail is replaced by its code (#6201).
func watchHostDispatchers(caller string, records []dispatcherheartbeat.Record, local map[uuid.UUID]bool, now time.Time) []watchHostDispatcher {
	out := make([]watchHostDispatcher, 0, len(records))
	for _, rec := range records {
		if !watchRowVisible(caller, rec.AccountID) {
			continue
		}
		hb := rec.Heartbeat
		d := watchHostDispatcher{
			Host: rec.HostLabel, LastHeartbeatAt: rec.ReceivedAt,
			AgeSeconds:        max(0, int64(now.Sub(rec.ReceivedAt)/time.Second)),
			Fresh:             hostDispatcherRecordFresh(rec, now),
			StaleAfterSeconds: int64(hostdispatcher.StaleAfter(hb.IntervalSeconds) / time.Second),
			Paused:            hb.Paused, TickFailureCode: hb.TickFailureCode, InFlight: hb.InFlight,
			DailyCap: hb.DailyCap, SpawnsToday: hb.SpawnsToday,
			HostCapacity: hb.HostCapacity, HostImplementLimit: hb.HostImplementLimit,
			RunRefusals: []hostdispatcher.RunRefusal{},
		}
		for _, ref := range hb.RunRefusals {
			if id, err := uuid.Parse(ref.RunID); err == nil && local[id] {
				if ref.Code == watchRefusalParentUnreadable {
					// E116.48 / #6201 (D108 R4): reason code only; a
					// pre-upgrade dispatcher wrote the parent run id here.
					ref.Detail = watchRefusalParentUnreadable
				}
				d.RunRefusals = append(d.RunRefusals, ref)
			}
		}
		out = append(out, d)
	}
	return out
}

// watchPendingAmendmentView is one pending scope amendment with its age and
// the time left in the agent's AmendmentPollWindowSeconds window.
type watchPendingAmendmentView struct {
	scopeAmendmentResponse
	AgeSeconds                 int64 `json:"age_seconds"`
	PollWindowSecondsRemaining int64 `json:"poll_window_seconds_remaining"`
}

// watchPendingAmendment wraps a pending amendment; age is clamped at zero and
// the remaining window at zero once it has passed.
func watchPendingAmendment(a scopeAmendmentResponse, now time.Time) watchPendingAmendmentView {
	age := max(0, int64(now.Sub(a.RequestedAt)/time.Second))
	return watchPendingAmendmentView{
		scopeAmendmentResponse:     a,
		AgeSeconds:                 age,
		PollWindowSecondsRemaining: max(0, int64(AmendmentPollWindowSeconds)-age),
	}
}

// watchPlanGate is a campaign item's plan_gate signal: its linked run's plan
// stage awaits approval and no dispatch hold applies.
type watchPlanGate struct {
	RunID   string    `json:"run_id"`
	StageID string    `json:"stage_id"`
	Since   time.Time `json:"since"`
}

// watchPlanGateOpen is the plan-gate predicate.
func watchPlanGateOpen(st *run.Stage, hold *runDispatchHoldPayload) bool {
	return st.Type == run.StageTypePlan && st.State == run.StageStateAwaitingApproval && hold == nil
}

// watchItemPlanGate derives plan_gate from the linked run's OWN stages, never
// from the awaiting block (which is null for a plain plan gate on a
// non-running item, #5736). The newest plan stage awaiting approval decides:
// with no hold it is the gate; with a hold there is none; when the hold read
// failed (holdErr) there is none and an `unavailable` entry names it.
func watchItemPlanGate(runID uuid.UUID, stages []*run.Stage, hold *runDispatchHoldPayload, holdErr error) (*watchPlanGate, *watchUnavailable) {
	var gate *run.Stage
	for _, st := range stages {
		if st != nil && st.Type == run.StageTypePlan && st.State == run.StageStateAwaitingApproval &&
			(gate == nil || st.Sequence > gate.Sequence) {
			gate = st
		}
	}
	if gate == nil {
		return nil, nil
	}
	if holdErr != nil {
		u := watchUnavailableFor(watchSourceDispatchHold, holdErr)
		u.RunID = runID.String()
		return nil, &u
	}
	if !watchPlanGateOpen(gate, hold) {
		return nil, nil
	}
	return &watchPlanGate{RunID: runID.String(), StageID: gate.ID.String(), Since: gate.UpdatedAt}, nil
}
