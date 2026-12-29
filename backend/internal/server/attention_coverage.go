package server

import (
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// The queue tells a person "nothing needs you", so a wait on a person that it
// leaves out must be left out on purpose (#6518). The tables below give every
// stage state, campaign state and campaign awaiting reason one disposition: the
// item kinds that list it, or why it is not listed.
// TestAttentionCoverage_EveryWaitHasADisposition reads the declared constants
// from source and fails on one with no entry here.
//
// Two waits on a person are not run or campaign state, so no table names them
// and this queue does not list them:
//   - Open captain requests (ADR-159). The Web UI reads GET /v0/captain-requests
//     itself, beside this queue.
//   - Captain-addressed crew escalations appear by reference on that same
//     route. Now skips them until #5940 and marks its list incomplete.

// attentionDisposition is one table entry: exactly one of the two is set.
type attentionDisposition struct {
	// Kinds are the item kinds that can list the wait.
	Kinds []string
	// NotListed says why the queue leaves it out.
	NotListed string
}

func attentionListed(kinds ...string) attentionDisposition {
	return attentionDisposition{Kinds: kinds}
}

func attentionNotListed(why string) attentionDisposition {
	return attentionDisposition{NotListed: why}
}

const (
	// attentionDrivingWork is the deliberate exclusion of operator_dispatch
	// and stage_retry and everything like them: starting, retrying and
	// un-holding stages is the driving session's work, which the Web UI does
	// not offer, so listing it would ask a person for something they cannot do
	// here.
	attentionDrivingWork = "driving work: the driving session dispatches, retries or releases it; the Web UI offers no such action"
	attentionSystemWork  = "an agent or the system is working; nobody is waited on"
	attentionFinished    = "terminal: nothing is waiting"
)

// attentionStageStates covers every run.StageState.
var attentionStageStates = map[run.StageState]attentionDisposition{
	run.StageStateAwaitingApproval: attentionListed(attentionKindPlanGate,
		attentionKindReviewGate, attentionKindSplitVerdict, attentionKindPagedConcern),
	run.StageStateAwaitingInput:          attentionListed(attentionKindClarification),
	run.StageStateAwaitingDeployApproval: attentionListed(attentionKindDeployApproval),
	// A park that is only a pending amendment is listed as the amendment.
	run.StageStateAwaitingScopeDecision: attentionListed(attentionKindScopeCompleteness, attentionKindScopeAmendment),
	// A running implement stage can still wait on an amendment decision.
	run.StageStateRunning: attentionListed(attentionKindScopeAmendment),
	// A succeeded acceptance stage can still wait on its failed verdict's
	// disposition.
	run.StageStateSucceeded: attentionListed(attentionKindAcceptanceDisposition),

	run.StageStatePending:              attentionNotListed(attentionDrivingWork),
	run.StageStateAwaitingHostDispatch: attentionNotListed(attentionDrivingWork),
	run.StageStateFailed:               attentionNotListed(attentionDrivingWork),
	run.StageStateDispatched:           attentionNotListed(attentionSystemWork),
	run.StageStateAwaitingDeployment:   attentionNotListed(attentionSystemWork),
	run.StageStateAwaitingChildren:     attentionNotListed("the child runs do the work; each is scanned as its own run"),
	run.StageStateCancelled:            attentionNotListed(attentionFinished),
	run.StageStateSuperseded:           attentionNotListed(attentionFinished),
}

// attentionCampaignStates covers every campaign.State. The listed ones are
// exactly attentionCampaignScanStates. In all of them an item is ready for a
// person when its dependencies are met and it is human-led, whatever agent work
// the campaign has beside it.
var attentionCampaignStates = map[campaign.State]attentionDisposition{
	campaign.StatePending:       attentionListed(attentionKindAttendHumanLed),
	campaign.StateRunning:       attentionListed(attentionKindAttendHumanLed),
	campaign.StatePaused:        attentionListed(attentionKindAttendHumanLed),
	campaign.StateAwaitingHuman: attentionListed(attentionKindAttendHumanLed),

	campaign.StateSucceeded: attentionNotListed(attentionFinished),
	campaign.StateFailed:    attentionNotListed(attentionFinished),
	campaign.StateCancelled: attentionNotListed(attentionFinished),
}

// attentionAwaitingReasons covers every campaign awaiting reason
// (campaign_item_awaiting.go, campaign_item_host_dispatcher.go), the server's
// other statement of what a run waits on.
var attentionAwaitingReasons = map[string]attentionDisposition{
	awaitingReasonGateApproval: attentionListed(attentionKindPlanGate,
		attentionKindReviewGate, attentionKindSplitVerdict, attentionKindPagedConcern),
	awaitingReasonDeployApproval:        attentionListed(attentionKindDeployApproval),
	awaitingReasonInput:                 attentionListed(attentionKindClarification),
	awaitingReasonScopeDecision:         attentionListed(attentionKindScopeCompleteness, attentionKindScopeAmendment),
	awaitingReasonScopeAmendmentPending: attentionListed(attentionKindScopeAmendment),

	awaitingReasonOperatorDispatch:          attentionNotListed(attentionDrivingWork),
	awaitingReasonStageRetry:                attentionNotListed(attentionDrivingWork),
	awaitingReasonDispatchHeld:              attentionNotListed(attentionDrivingWork),
	awaitingReasonHostDispatchPaused:        attentionNotListed(attentionDrivingWork),
	awaitingReasonHostDispatchCapped:        attentionNotListed(attentionDrivingWork),
	awaitingReasonHostDispatchRefused:       attentionNotListed(attentionDrivingWork),
	awaitingReasonHostDispatchBudgetBlocked: attentionNotListed(attentionDrivingWork),
	awaitingReasonHostDispatcherAbsent:      attentionNotListed(attentionDrivingWork),
	// The marker is the campaign driver's note that it stopped routing a run
	// with no gate parked. It is released only when the driver next acts, so
	// it can outlive its cause (campaigndriver gateReleased), and what a
	// person can decide under it (a concern, a disposition) is already listed.
	awaitingReasonRunDecision: attentionNotListed("the campaign driver's own routing marker, which can outlive its cause; the campaign page shows it"),

	awaitingReasonHostDispatch:  attentionNotListed(attentionSystemWork),
	awaitingReasonInFlight:      attentionNotListed(attentionSystemWork),
	awaitingReasonChildren:      attentionNotListed("the child runs do the work; each is scanned as its own run"),
	awaitingReasonNoActiveStage: attentionNotListed("no stage is active; nothing is parked on a person"),
}
