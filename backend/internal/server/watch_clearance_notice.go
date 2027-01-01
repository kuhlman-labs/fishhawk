package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// watchClearanceAnswerKey keeps the full answer for comparison, including
// diagnostics that never appear in the captain's summary. Stage, timestamp
// and sequence belong to the audit envelope. Only the amendment id varies
// per request in the payload. The row builder already orders peers and targets.
func watchClearanceAnswerKey(a watchClearanceAnsweredPayload) watchClearanceAnsweredPayload {
	a.AmendmentID = ""
	a.Evidence = slices.Clone(a.Evidence)
	slices.Sort(a.Evidence)
	a.Evidence = slices.Compact(a.Evidence)
	return a
}

func watchClearanceAnswersEqual(a, b watchClearanceAnsweredPayload) bool {
	return reflect.DeepEqual(watchClearanceAnswerKey(a), watchClearanceAnswerKey(b))
}

// watchClearanceNotice builds the complete root document for both sending
// and delivery proof. The confirmed seat supplies the actor, repository and
// partition. Only evidence[1].ref varies with the committed answer sequence.
func watchClearanceNotice(seat watchseat.Seat, a watchClearanceAnsweredPayload, sequence int64, unchecked bool) (crewmessage.SendParams, error) {
	account := parseAccountUUID(seat.AccountID)
	if seat.AccountID != "" && account == nil {
		return crewmessage.SendParams{}, errors.New("invalid clearance notice account")
	}
	if a.Trigger != watchClearanceTriggerPlanSubmitted && a.Trigger != watchClearanceTriggerAmendmentPending {
		return crewmessage.SendParams{}, errors.New("invalid clearance notice trigger")
	}

	outcome, reason, triage := watchClearanceNoticeTriage(a.Outcome, a.Reason)
	runID := a.RunID.String()
	detail := fmt.Sprintf("Run %s. Trigger %s. Reason %s. Watch seat generation %d. ", runID, a.Trigger, reason, a.SeatGeneration) +
		"This check set no hold. Fishhawk does not hold runs automatically yet. " +
		"ADR-151 D4’s automatic until_merged hold for confirmed overlap with the hold_dispatch grant follows in #6632."
	evidence := []crewmessage.EvidenceReference{{Kind: crewmessage.EvidenceRun, Ref: runID}}
	if sequence > 0 {
		evidence = append(evidence, crewmessage.EvidenceReference{Kind: crewmessage.EvidenceAuditEntry, Ref: strconv.FormatInt(sequence, 10)})
	} else {
		detail += " The answer could not be recorded, so there is no audit reference."
		unchecked = true
	}
	if outcome == watchClearanceOutcomeHoldRecommended {
		if sequence > 0 {
			detail += " Review the run and the cited answer."
		} else {
			detail += " Review the run and verify the overlap."
		}
		detail += " To set a hold by hand, use fishhawk_hold_dispatch with action set, a reason and appropriate until_merged targets. A watch needs the hold_dispatch grant. Refusal rules still apply."
	}
	if unchecked {
		detail += " This notice went out without a check for a repeat."
	}

	// Message omits false by default. Keep the flag explicit so a missing
	// member cannot prove delivery under whole-document JSONB equality.
	raw, err := json.Marshal(struct {
		crewmessage.Message
		ResponseRequired bool `json:"response_required"`
	}{Message: crewmessage.Message{
		SchemaVersion: crewmessage.SchemaVersion,
		Type:          crewmessage.TypeNotice,
		SenderRole:    crewmessage.RoleWatch,
		RecipientRole: crewmessage.RoleCaptain,
		Anchor:        crewmessage.Anchor{Repository: seat.Repository},
		Payload:       crewmessage.Payload{Summary: outcome + " " + triage, Detail: detail},
		Evidence:      evidence,
	}})
	return crewmessage.SendParams{
		RawMessage: raw,
		AccountID:  account,
		Actor:      crewmessage.Actor{Kind: audit.ActorAgent, Subject: seat.Subject()},
	}, err
}

// Only advisory outcome/reason pairs may reach crew text. Never interpolate
// a diagnostic string, even for an unknown answer.
func watchClearanceNoticeTriage(outcome, reason string) (string, string, string) {
	const attention = "Captain attention required."
	switch outcome {
	case watchClearanceOutcomeClearance:
		if reason == watchClearanceReasonNoCodeOverlap {
			return outcome, reason, "No action needed."
		}
	case watchClearanceOutcomeStale:
		if reason == watchClearanceReasonTargetsStale {
			return outcome, reason, "The overlapping targets are stale."
		}
	case watchClearanceOutcomeHoldWithheld:
		switch reason {
		case watchClearanceReasonUntenantedPeerOnly:
			return outcome, reason, attention + " A real overlap exists with work that cannot be named here."
		case watchClearanceReasonSeatUnverifiable:
			return outcome, reason, attention + " The watch seat could not be verified. The captain can set the hold by hand."
		case watchClearanceReasonHotfixLineage:
			return outcome, reason, attention + " Live work overlaps. A watch cannot hold a hotfix lineage. The captain can set the hold by hand."
		case watchClearanceReasonAlreadyHeld:
			return outcome, reason, "An existing hold already covers this run."
		}
	case watchClearanceOutcomeHoldRecommended:
		switch reason {
		case watchClearanceReasonReciprocalHold:
			return outcome, reason, attention + " The other run already waits for this one. A hold here would make both wait."
		case watchClearanceReasonNoGrant, watchClearanceReasonTargetOverflow,
			watchClearanceReasonAutomaticHoldsUnavailable, watchClearanceReasonSatisfiedHoldNewOverlap:
			return outcome, reason, attention
		}
	case watchClearanceOutcomeUnknown:
		if _, ok := watchClearanceEvidenceVocabulary[reason]; ok && reason != watchClearanceEvidenceUntenantedPeer {
			return outcome, reason, attention
		}
	}
	return watchClearanceOutcomeUnknown, watchClearanceEvidenceScopeUnresolved, attention
}
