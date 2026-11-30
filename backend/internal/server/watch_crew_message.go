package server

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// The officer of the watch's crew-message lane (ADR-151 D2/D7, E116.4 /
// #5713). A resolved watch-seat token sends as `watch` and only:
//
//   - a `notice` or an `escalation` (never work_request, consult, finding,
//     review_concern or decision_request): ADR-151 D2 places this type rule on
//     the ROUTE, so it lives here and nowhere else — not in the schema and not
//     in fileCrewWorkRequest, either of which would mask its counterfactual;
//   - to `captain`, or (a notice only) to `operator`;
//   - an escalation anchored on a repository, so no watch escalation reaches a
//     run chain (where autodrive's crewEscalationOpen would page and hold that
//     run without the hold_dispatch grant);
//   - on an anchor inside the seat: its own repository, or a run of that
//     repository in the seat's account. issue_ref and decision_record_id
//     anchors are refused.
//
// authorizeWatchSend runs after Parse and BEFORE Mailbox.Send, so every
// refusal records NOTHING on the message chains. Each refusal writes exactly
// ONE watch_action_refused row: a 403 through writeError's existing hook (the
// watch identity is on the context), any other status explicitly through
// appendWatchRefusal (the hook records 403s only, so the two cannot
// double-write).

// watchSendTypePermitted is the ADR-151 D2 type rule: the watch sends only
// notices and escalations.
func watchSendTypePermitted(t crewmessage.MessageType) bool {
	return t == crewmessage.TypeNotice || t == crewmessage.TypeEscalation
}

// watchRecipientPermitted is the ADR-151 D7 recipient rule: an escalation goes
// to the captain alone; a notice to the captain or to the operators. Neither
// recipient is a stage prompt (crewRecipientRoleForStage delivers only
// planner- and reviewer-addressed messages), so watch-authored text never
// reaches a plan or review prompt.
func watchRecipientPermitted(t crewmessage.MessageType, to crewmessage.Role) bool {
	if t == crewmessage.TypeEscalation {
		return to == crewmessage.RoleCaptain
	}
	return to == crewmessage.RoleCaptain || to == crewmessage.RoleOperator
}

// watchEscalationAnchorPermitted keeps watch escalations off run chains: an
// escalation must be repository-anchored.
func watchEscalationAnchorPermitted(m *crewmessage.Message) bool {
	return m.Type != crewmessage.TypeEscalation || m.Anchor.Repository != ""
}

// writeWatchCrewRefusal writes a watch refusal and its ONE
// watch_action_refused row. A 403 is recorded by writeError's hook; any other
// status is recorded here, explicitly, because the hook never sees it.
func (s *Server) writeWatchCrewRefusal(w http.ResponseWriter, r *http.Request, seat *watchseat.Seat, status int, code, msg string, details map[string]any) {
	s.writeError(w, r, status, code, msg, details)
	if status == http.StatusForbidden {
		return
	}
	acct := IdentityFrom(r.Context()).AccountID
	if seat != nil {
		acct = seat.AccountID
	}
	s.appendWatchRefusal(r, IdentityFrom(r.Context()).Subject, seat, acct, code, details)
}

// authorizeWatchSend applies the watch lane's rules to the parsed message, in
// order: type, recipient, escalation anchor, then the anchor's binding to the
// seat. It returns false having written the refusal. It deliberately does not
// reuse fenceWatchRun (which records explicitly and would double-write a 403
// once the identity is on the context) and does not call enforceAccount: the
// seat's account comparison is the binding.
func (s *Server) authorizeWatchSend(w http.ResponseWriter, r *http.Request, seat watchseat.Seat, m *crewmessage.Message) bool {
	if !watchSendTypePermitted(m.Type) {
		s.writeWatchCrewRefusal(w, r, &seat, http.StatusForbidden, "watch_type_not_permitted",
			"the officer of the watch sends only notice and escalation crew messages (ADR-151 D2)",
			map[string]any{"type": string(m.Type)})
		return false
	}
	if !watchRecipientPermitted(m.Type, m.RecipientRole) {
		s.writeWatchCrewRefusal(w, r, &seat, http.StatusForbidden, "watch_recipient_not_permitted",
			"the officer of the watch addresses an escalation to the captain, and a notice to the captain or the operators (ADR-151 D7)",
			map[string]any{"type": string(m.Type), "recipient_role": string(m.RecipientRole)})
		return false
	}
	if !watchEscalationAnchorPermitted(m) {
		s.writeWatchCrewRefusal(w, r, &seat, http.StatusForbidden, "watch_anchor_out_of_seat",
			"a watch escalation must be anchored on the seat's repository: set anchor.repository to "+strconv.Quote(seat.Repository),
			map[string]any{"reason": "escalation_requires_repository_anchor"})
		return false
	}
	switch {
	case m.Anchor.Repository != "":
		if m.Anchor.Repository != seat.Repository {
			s.writeWatchCrewRefusal(w, r, &seat, http.StatusForbidden, "watch_anchor_out_of_seat",
				"a watch seat may anchor a crew message only on its own repository "+strconv.Quote(seat.Repository),
				map[string]any{"reason": "repository_mismatch"})
			return false
		}
		return true
	case m.Anchor.RunID != "":
		return s.authorizeWatchSendRun(w, r, seat, m.Anchor.RunID)
	default:
		s.writeWatchCrewRefusal(w, r, &seat, http.StatusForbidden, "watch_anchor_out_of_seat",
			"a watch seat may anchor a crew message only on its repository or on a run of it; issue_ref and decision_record_id anchors are refused",
			map[string]any{"reason": "anchor_kind_not_permitted"})
		return false
	}
}

// authorizeWatchSendRun binds a run anchor to the seat: a run that is missing,
// unparseable or in another account is 404 run_not_found (the watch does not
// learn it exists), an unreadable run is 503 watch_seat_unverifiable, and a
// run of another repository is 403 watch_anchor_out_of_seat. Byte-exact.
func (s *Server) authorizeWatchSendRun(w http.ResponseWriter, r *http.Request, seat watchseat.Seat, raw string) bool {
	notFound := func() bool {
		s.writeWatchCrewRefusal(w, r, &seat, http.StatusNotFound, "run_not_found", "run not found",
			map[string]any{"field": "anchor.run_id"})
		return false
	}
	runID, err := uuid.Parse(raw)
	if err != nil {
		return notFound()
	}
	rn, err := s.cfg.RunRepo.GetRun(r.Context(), runID)
	if errors.Is(err, run.ErrNotFound) {
		return notFound()
	}
	if err != nil {
		s.writeWatchCrewRefusal(w, r, &seat, http.StatusServiceUnavailable, "watch_seat_unverifiable",
			"the anchor run could not be read, so the watch seat's repository binding cannot be checked; nothing was recorded, retry shortly",
			map[string]any{"reason": "run_unreadable", internalCauseKey: err.Error()})
		return false
	}
	if rn.AccountID != seat.AccountID {
		return notFound()
	}
	if rn.Repo != seat.Repository {
		s.writeWatchCrewRefusal(w, r, &seat, http.StatusForbidden, "watch_anchor_out_of_seat",
			"a watch seat may anchor a crew message only on a run of its own repository "+strconv.Quote(seat.Repository),
			map[string]any{"reason": "run_outside_repository"})
		return false
	}
	return true
}
