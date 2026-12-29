package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/firstofficer"
	"github.com/kuhlman-labs/fishhawk/backend/internal/prompt"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// The crew-message REST surface (E77.3 / #3737, ADR-081 #3727 D4 and rules
// 3-4). Five handlers over the E77.2 chain-authoritative mailbox:
//
//	POST /v0/crew-messages                                  send (+ work_request filing)
//	GET  /v0/crew-messages                                  list (recipient OR anchor)
//	GET  /v0/crew-messages/{sequence}                       get one (+ opt-in ?wait=)
//	POST /v0/crew-messages/{sequence}/respond               refusal ladder
//	POST /v0/crew-messages/{sequence}/escalation-decision   captain decision
//
// Two invariants carry the design; the long-form contract is in this
// package's README ("Crew messages"):
//
//   - The SENDER ROLE is derived server-side from the caller's identity — a
//     run-bound token's executing stage (plan -> planner, review -> reviewer;
//     nothing else), `first_officer` for a first-officer seat token (E85.6 /
//     #4148), `watch` for a resolved watch-seat token (ADR-151 D2/D7, E116.4 /
//     #5713; its lane is watch_crew_message.go), or `captain` for an operator
//     identity — and a body naming a DIFFERENT role is refused
//     (crewmessage.WithSenderRole).
//   - A crew message's TEXT leaves this server only in prompt.RenderCrewMessages'
//     quarantine envelope. No response carries the raw payload, and every read
//     route applies the SAME run-bound gate as send (write:messages AND the
//     token's own run), so an implement-stage token — which is never minted
//     write:messages — cannot read one (ARCHITECTURE.md §6 invariant #8).

// scopeWriteMessages is the stage-typed run-token scope handleIssueMCPToken
// mints for plan and review stages ONLY (mcptoken.go).
const scopeWriteMessages = "write:messages"

// crewMessageMaxBodyBytes caps a send / decision body. A crew message is a
// bounded, contract-closed document; 64 KiB is far above any legal one.
const crewMessageMaxBodyBytes = 64 << 10

// maxCrewMessageWaitSeconds caps the opt-in ?wait= long-poll on GET one,
// mirroring maxScopeAmendmentWaitSeconds' forward-safe posture (fishhawkd
// sets no WriteTimeout). A held wait returns the unchanged single-read
// envelope on EXPIRY — the message stays open; an expiry is never a denial.
const maxCrewMessageWaitSeconds = 30

// crewMessageWaitPollInterval is how often the ?wait long-poll re-reads the
// row and its thread. A package var so tests can shorten it.
var crewMessageWaitPollInterval = 500 * time.Millisecond

// crewMessageListLimitMax caps ?limit on the recipient list.
const crewMessageListLimitMax = 500

// crewAnchorResponse is the wire anchor: exactly one member is set.
type crewAnchorResponse struct {
	RunID            *uuid.UUID `json:"run_id,omitempty"`
	IssueRef         string     `json:"issue_ref,omitempty"`
	DecisionRecordID string     `json:"decision_record_id,omitempty"`
	// Repository is the ADR-151 D7 repository anchor (E116.4 / #5713).
	Repository string `json:"repository,omitempty"`
}

// crewMessageResponse is one crew_messages row's CONTRACT-CLOSED metadata.
// It deliberately carries no payload field: the message text reaches a caller
// only through Rendered (GET one) — never raw.
type crewMessageResponse struct {
	SentSequence        int64              `json:"sent_sequence"`
	ThreadRootSequence  int64              `json:"thread_root_sequence"`
	MessageType         string             `json:"message_type"`
	SenderRole          string             `json:"sender_role"`
	RecipientRole       string             `json:"recipient_role"`
	Anchor              crewAnchorResponse `json:"anchor"`
	ResponseRequired    bool               `json:"response_required"`
	Deadline            *time.Time         `json:"deadline,omitempty"`
	State               string             `json:"state"`
	DispositionSequence *int64             `json:"disposition_sequence,omitempty"`
	ReasonSequence      *int64             `json:"reason_sequence,omitempty"`
	Round               int                `json:"round"`
	SentAt              time.Time          `json:"sent_at"`
	DisposedAt          *time.Time         `json:"disposed_at,omitempty"`
	// ProjectionDegraded is set on a send/decision whose chain entry
	// COMMITTED but whose derived row did not project: the operation
	// HAPPENED and must not be retried (crewmessage.ProjectionError).
	ProjectionDegraded bool `json:"projection_degraded,omitempty"`
	// ConsultDeadline and ConsultBudgetRemaining are set ONLY on the send
	// response of a run-bound response_required consult (E77.5 / #3739): the
	// effective deadline the responder is held to, and how many more consults
	// the stage may send. Both omitempty, so every other response is
	// byte-identical to E77.3's.
	ConsultDeadline        *time.Time `json:"consult_deadline,omitempty"`
	ConsultBudgetRemaining *int       `json:"consult_budget_remaining,omitempty"`
	// WorkItem and WorkItemFilingError are set ONLY on the send response of a
	// `work_request` (E77.7 / #3741, ADR-081 rule 2): the one work item the
	// request filed, or the named filing branch that failed. A filing failure
	// never un-sends the message — its chain entry is the record — so the
	// response stays 201 and carries the error here. Both omitempty, so every
	// other response is byte-identical to E77.5's.
	WorkItem            *deferFiledIssue         `json:"work_item,omitempty"`
	WorkItemFilingError *crewWorkItemFilingError `json:"work_item_filing_error,omitempty"`
	// BlockingConcernID and BlockingConversionError are set ONLY on the send
	// response of a BLOCKING first-officer finding (ADR-089 D4, E85.6 /
	// #4148): the first_officer concern it was converted into, or why the
	// conversion did not land (the finding then stays OPEN and advisory).
	// Both omitempty, so every other response is byte-identical.
	BlockingConcernID       *uuid.UUID `json:"blocking_concern_id,omitempty"`
	BlockingConversionError string     `json:"blocking_conversion_error,omitempty"`
}

// crewMessageAnswer is the first visible later reply in the thread, in
// rendered form only.
type crewMessageAnswer struct {
	SentSequence int64  `json:"sent_sequence"`
	SenderRole   string `json:"sender_role"`
	Rendered     string `json:"rendered"`
}

// crewMessageGetResponse is GET one: metadata plus the prompt-rendered form.
type crewMessageGetResponse struct {
	crewMessageResponse
	// Rendered is prompt.RenderCrewMessages over this one message — the SAME
	// bytes the three reviewed prompts embed.
	Rendered string `json:"rendered"`
	// Answered reports whether a visible reply exists in the thread after this
	// message; Answer carries it, rendered.
	Answered bool               `json:"answered"`
	Answer   *crewMessageAnswer `json:"answer,omitempty"`
}

type crewMessageListResponse struct {
	Items []crewMessageResponse `json:"items"`
}

// crewEscalationDecisionRequest is the escalation-decision body.
type crewEscalationDecisionRequest struct {
	Decision string `json:"decision"` // accepted | rejected
	Reason   string `json:"reason"`
}

func crewRowToResponse(row crewmessage.Row) crewMessageResponse {
	return crewMessageResponse{
		SentSequence:       row.SentSequence,
		ThreadRootSequence: row.ThreadRootSequence,
		MessageType:        string(row.MessageType),
		SenderRole:         string(row.SenderRole),
		RecipientRole:      string(row.RecipientRole),
		Anchor: crewAnchorResponse{
			RunID: row.RunID, IssueRef: row.IssueRef, DecisionRecordID: row.DecisionRecordID,
			Repository: row.Repository,
		},
		ResponseRequired:    row.ResponseRequired,
		Deadline:            row.Deadline,
		State:               string(row.State),
		DispositionSequence: row.DispositionSequence,
		ReasonSequence:      row.ReasonSequence,
		Round:               row.Round,
		SentAt:              row.SentAt,
		DisposedAt:          row.DisposedAt,
	}
}

// crewSenderRoleForStage maps a run-bound token's executing stage type onto
// the crew role it sends as. A POSITIVE allow-list over the two stage types
// write:messages is minted for: a future stage type — and implement, deploy
// and acceptance today — derives no role and is refused, so a token that
// outlived its stage cannot send under the next stage's identity.
func crewSenderRoleForStage(st run.StageType) (crewmessage.Role, bool) {
	switch st {
	case run.StageTypePlan:
		return crewmessage.RolePlanner, true
	case run.StageTypeReview:
		return crewmessage.RoleReviewer, true
	}
	return "", false
}

// parseCrewMessageWaitSeconds parses the opt-in ?wait= value. Absent, empty,
// non-integer, zero or negative is 0 (single read); anything above the cap is
// clamped to maxCrewMessageWaitSeconds.
func parseCrewMessageWaitSeconds(raw string) int {
	if raw == "" {
		return 0
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0
	}
	if n > maxCrewMessageWaitSeconds {
		return maxCrewMessageWaitSeconds
	}
	return n
}

// A crewReader carries the request's resolved authority across wait refreshes
// and reply selection. Run tokens use only their exact run anchor.
type crewReader struct {
	account string
	seat    *watchseat.Seat
	runID   *uuid.UUID
}

// crewAccountVisible follows GET /v0/audit for bound readers: a run-less
// message must belong to their account. Legacy runs may lack an account.
// Unbound operators read across partitions. Watch seats always match exactly,
// including a seat with no account. Compare canonical strings directly so a
// malformed nonempty identity cannot become an unbound reader.
func crewAccountVisible(reader crewReader, row crewmessage.Row) bool {
	if reader.account == "" {
		return reader.seat == nil || row.AccountID == nil
	}
	if row.AccountID == nil {
		return row.RunID != nil
	}
	return reader.account == row.AccountID.String()
}

// crewConfigured answers 503 crew_message_unconfigured unless the mailbox and
// the run and audit repositories it reads through are wired. Dropping
// cfg.CrewMailbox in serve.go is the documented partial rollback.
func (s *Server) crewConfigured(w http.ResponseWriter, r *http.Request) bool {
	if s.cfg.CrewMailbox == nil || s.cfg.RunRepo == nil || s.cfg.AuditRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "crew_message_unconfigured",
			"crew-message endpoints require the crew mailbox, run, and audit repositories", nil)
		return false
	}
	return true
}

// crewAuthenticated answers 401 for an anonymous caller.
func (s *Server) crewAuthenticated(w http.ResponseWriter, r *http.Request) (Identity, bool) {
	id := IdentityFrom(r.Context())
	if id.IsAnonymous() {
		s.writeError(w, r, http.StatusUnauthorized, "authentication_required",
			"an authenticated token is required", nil)
		return id, false
	}
	return id, true
}

// requireCrewMessagesScope is the run-bound half of every send AND read: the
// token must hold write:messages, which is minted for plan and review stages
// only — so an implement-stage token is refused here on every route.
func (s *Server) requireCrewMessagesScope(w http.ResponseWriter, r *http.Request, id Identity) bool {
	if !hasScope(id, scopeWriteMessages) {
		s.writeError(w, r, http.StatusForbidden, "insufficient_scope",
			"token is missing required scope: "+scopeWriteMessages,
			map[string]any{"required_scope": scopeWriteMessages})
		return false
	}
	return true
}

// writeCrossRunCrewMessage is the run-anchor binding refusal: a run-bound
// token's authority is its run, so another run's anchor AND every run-less
// anchor are refused.
func (s *Server) writeCrossRunCrewMessage(w http.ResponseWriter, r *http.Request, tokenRunID uuid.UUID, anchorRunID string) {
	details := map[string]any{"token_run_id": tokenRunID.String()}
	if anchorRunID == "" {
		details["anchor"] = "run_less"
	} else {
		details["anchor_run_id"] = anchorRunID
	}
	s.writeError(w, r, http.StatusForbidden, "cross_run_crew_message",
		"a run-bound token may only send or read crew messages anchored on its own run", details)
}

// resolveCrewReader checks the route scope before a mailbox read. Watch
// authority comes from the resolved seat, even if its account is empty.
func (s *Server) resolveCrewReader(w http.ResponseWriter, r *http.Request, id Identity) (crewReader, bool) {
	if runID, ok := runBoundTokenRunID(id); ok {
		return crewReader{runID: &runID}, s.requireCrewMessagesScope(w, r, id)
	}
	reader := crewReader{account: id.AccountID}
	if watchseat.IsSubject(id.Subject) {
		seat, ok := watchSeatFrom(r.Context())
		if !ok {
			s.writeWatchCrewRefusal(w, r, nil, http.StatusUnauthorized, "watch_seat_invalid",
				"the watch identity reached the crew-message read without a resolved watch seat", nil)
			return crewReader{}, false
		}
		reader.seat = &seat
		reader.account = seat.AccountID
	}
	return reader, s.requireWriteScope(w, r, "read:audit")
}

// authorizeCrewRead checks each fetched row before waiting or rendering.
// A hidden message has exactly the same response as an absent sequence.
func (s *Server) authorizeCrewRead(w http.ResponseWriter, r *http.Request, reader crewReader, row crewmessage.Row) bool {
	if reader.runID != nil {
		if row.RunID == nil || *row.RunID != *reader.runID {
			anchor := ""
			if row.RunID != nil {
				anchor = row.RunID.String()
			}
			s.writeCrossRunCrewMessage(w, r, *reader.runID, anchor)
			return false
		}
		return true
	}
	if !crewAccountVisible(reader, row) || (reader.seat != nil && row.Repository != reader.seat.Repository) {
		if reader.seat != nil {
			s.writeWatchCrewRefusal(w, r, reader.seat, http.StatusNotFound, "crew_message_not_found", "no crew message at that sequence", nil)
		} else {
			s.writeCrewMessageError(w, r, crewmessage.ErrMessageNotFound)
		}
		return false
	}
	return true
}

// readCrewBody reads a bounded request body.
func (s *Server) readCrewBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, crewMessageMaxBodyBytes))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			s.writeError(w, r, http.StatusRequestEntityTooLarge, "body_too_large",
				"request body exceeds size cap", map[string]any{"limit_bytes": crewMessageMaxBodyBytes})
			return nil, false
		}
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"could not read request body", map[string]any{"error": err.Error()})
		return nil, false
	}
	return body, true
}

// parseCrewSequence reads the {sequence} path value.
func (s *Server) parseCrewSequence(w http.ResponseWriter, r *http.Request) (int64, bool) {
	raw := r.PathValue("sequence")
	seq, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || seq <= 0 {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"sequence must be a positive integer", map[string]any{"field": "sequence", "got": raw})
		return 0, false
	}
	return seq, true
}

// writeCrewMessageError maps the crewmessage sentinels onto named HTTP
// refusals. Every refusal it maps is returned BEFORE the mailbox appends.
func (s *Server) writeCrewMessageError(w http.ResponseWriter, r *http.Request, err error) {
	var (
		schemaErr *crewmessage.SchemaError
		parseErr  *crewmessage.ParseError
	)
	switch {
	case errors.Is(err, crewmessage.ErrSenderRoleNotSettable):
		s.writeError(w, r, http.StatusBadRequest, "sender_role_not_settable", err.Error(),
			map[string]any{"field": "sender_role"})
	case errors.Is(err, crewmessage.ErrRecipientNotAddressable):
		s.writeError(w, r, http.StatusUnprocessableEntity, "recipient_not_addressable", err.Error(),
			map[string]any{"field": "recipient_role"})
	case errors.Is(err, crewmessage.ErrDuplicateMember),
		errors.Is(err, crewmessage.ErrResponseNotAnswerable):
		s.writeError(w, r, http.StatusBadRequest, "validation_failed", err.Error(), nil)
	case errors.As(err, &schemaErr):
		s.writeError(w, r, http.StatusBadRequest, "validation_failed", schemaErr.Message,
			map[string]any{"instance_location": schemaErr.Path})
	case errors.As(err, &parseErr):
		s.writeError(w, r, http.StatusBadRequest, "validation_failed", parseErr.Error(), nil)
	case errors.Is(err, crewmessage.ErrMessageNotFound):
		s.writeError(w, r, http.StatusNotFound, "crew_message_not_found",
			"no crew message at that sequence", nil)
	case errors.Is(err, crewmessage.ErrAlreadyDisposed):
		s.writeError(w, r, http.StatusConflict, "crew_message_already_disposed",
			"the crew message is no longer open", nil)
	case errors.Is(err, crewmessage.ErrInvalidDisposition):
		s.writeError(w, r, http.StatusBadRequest, "validation_failed", err.Error(),
			map[string]any{"field": "decision"})
	case errors.Is(err, crewmessage.ErrRoundBoundExhausted):
		s.writeError(w, r, http.StatusUnprocessableEntity, "crew_round_bound_exhausted",
			"the thread's reject-and-reply round bound is exhausted; it has been escalated", nil)
	case errors.Is(err, crewmessage.ErrThreadRootNotFound),
		errors.Is(err, crewmessage.ErrThreadRootNotRoot),
		errors.Is(err, crewmessage.ErrThreadCrossAccount),
		errors.Is(err, crewmessage.ErrThreadAnchorMismatch):
		s.writeError(w, r, http.StatusUnprocessableEntity, "crew_thread_invalid", err.Error(), nil)
	default:
		s.writeError(w, r, http.StatusInternalServerError, "internal_error",
			"crew message operation failed", map[string]any{"error": err.Error()})
	}
}

// handleSendCrewMessage implements POST /v0/crew-messages. The body is a
// crew-message-v1 document whose sender_role may be omitted (it is derived)
// or equal to the derived role; any other value is refused
// sender_role_not_settable with NO chain entry.
func (s *Server) handleSendCrewMessage(w http.ResponseWriter, r *http.Request) {
	if !s.crewConfigured(w, r) {
		return
	}
	id, ok := s.crewAuthenticated(w, r)
	if !ok {
		return
	}
	ctx := r.Context()

	var (
		role      crewmessage.Role
		actor     crewmessage.Actor
		execStage *run.Stage
		seat      firstofficer.Anchor
		watchSeat watchseat.Seat
	)
	// The first-officer seat branch (ADR-089 D4, E85.6 / #4148) comes FIRST: a
	// seat-subject token sends as first_officer, never as the captain. The
	// bearer middleware already refuses an unparseable seat subject; this
	// re-check keeps the handler fail-closed when reached without it.
	isSeat := firstofficer.IsSeatSubject(id.Subject)
	// The watch-seat branch (ADR-151 D2/D7, E116.4 / #5713) comes BEFORE the
	// run-bound and operator branches: without it a watch identity would fall
	// into the operator branch and send as captain.
	isWatch := !isSeat && watchseat.IsSubject(id.Subject)
	tokenRunID, runBound := runBoundTokenRunID(id)
	if isSeat {
		var perr error
		if seat, perr = firstofficer.ParseSubject(id.Subject); perr != nil {
			s.writeError(w, r, http.StatusUnauthorized, "first_officer_seat_invalid",
				"the token subject carries the first-officer prefix but is not first_officer/campaign/<uuid> or first_officer/run/<uuid>", nil)
			return
		}
		if !s.requireCrewMessagesScope(w, r, id) {
			return
		}
		role = crewmessage.RoleFirstOfficer
		actor = crewmessage.Actor{Kind: audit.ActorAgent, Subject: id.Subject}
	} else if isWatch {
		// bearerAuth's resolveWatchSeat puts the live seat on the context; a
		// watch subject reached without one fails closed.
		var hasSeat bool
		if watchSeat, hasSeat = watchSeatFrom(ctx); !hasSeat {
			s.writeWatchCrewRefusal(w, r, nil, http.StatusUnauthorized, "watch_seat_invalid",
				"the watch identity reached the crew-message send without a resolved watch seat", nil)
			return
		}
		if !s.requireCrewMessagesScope(w, r, id) {
			return
		}
		role = crewmessage.RoleWatch
		actor = crewmessage.Actor{Kind: audit.ActorAgent, Subject: id.Subject}
	} else if runBound {
		if !s.requireCrewMessagesScope(w, r, id) {
			return
		}
		runRow, err := s.cfg.RunRepo.GetRun(ctx, tokenRunID)
		if err != nil {
			if errors.Is(err, run.ErrNotFound) {
				s.writeError(w, r, http.StatusNotFound, "run_not_found", "the token's run does not exist", nil)
				return
			}
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"get run failed", map[string]any{"error": err.Error()})
			return
		}
		var st run.StageType
		if execStage = s.resolveExecutingStage(r, runRow); execStage != nil {
			st = execStage.Type
		}
		derived, ok := crewSenderRoleForStage(st)
		if !ok {
			s.writeError(w, r, http.StatusForbidden, "crew_sender_not_derivable",
				"the token's run has no executing plan or review stage to derive a crew sender role from",
				map[string]any{"stage_type": string(st)})
			return
		}
		role = derived
		actor = crewmessage.Actor{Kind: audit.ActorAgent, Subject: id.Subject}
	} else {
		if !s.requireWriteScope(w, r, "write:stages") {
			return
		}
		role = crewmessage.RoleCaptain
		// The operator branch records the actor kind derived from the
		// subject (#5927): an operator-agent identity sends as captain but is
		// attributed as an agent, never as a human.
		actor = crewmessage.Actor{Kind: actorKindForSubject(id.Subject), Subject: id.Subject}
	}

	body, ok := s.readCrewBody(w, r)
	if !ok {
		return
	}
	// WithSenderRole walks the caller's RAW bytes for duplicate members
	// before anything can collapse them, then refuses a different role.
	doc, err := crewmessage.WithSenderRole(body, role)
	if err != nil {
		s.writeCrewMessageError(w, r, err)
		return
	}
	// Parse once here to read the anchor from the SAME single interpretation
	// Send will record (Send re-parses; both see identical bytes).
	msg, err := crewmessage.Parse(doc)
	if err != nil {
		s.writeCrewMessageError(w, r, err)
		return
	}
	var seatRun *run.Run
	if isSeat {
		if seatRun, ok = s.authorizeFirstOfficerSend(w, r, seat, msg); !ok {
			return
		}
	} else if isWatch {
		// Every watch refusal lands here, after Parse and BEFORE the consult
		// branch and Mailbox.Send, so nothing is appended to a message chain.
		if !s.authorizeWatchSend(w, r, watchSeat, msg) {
			return
		}
	} else if runBound {
		anchorRun, perr := uuid.Parse(msg.Anchor.RunID)
		if msg.Anchor.RunID == "" || perr != nil || anchorRun != tokenRunID {
			s.writeCrossRunCrewMessage(w, r, tokenRunID, msg.Anchor.RunID)
			return
		}
	} else if msg.Anchor.RunID != "" {
		anchorRun, perr := uuid.Parse(msg.Anchor.RunID)
		if perr != nil {
			s.writeError(w, r, http.StatusBadRequest, "validation_failed",
				"anchor.run_id must be a valid UUID", map[string]any{"field": "anchor.run_id"})
			return
		}
		runRow, gerr := s.cfg.RunRepo.GetRun(ctx, anchorRun)
		if gerr != nil {
			if errors.Is(gerr, run.ErrNotFound) {
				s.writeError(w, r, http.StatusNotFound, "run_not_found", "no run with that id",
					map[string]any{"field": "anchor.run_id"})
				return
			}
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"get run failed", map[string]any{"error": gerr.Error()})
			return
		}
		if !s.enforceAccount(w, r, memberWrite, runRow) {
			return
		}
	}

	// The consult branch (E77.5 / #3739): a run-bound response_required
	// consult is bounded and routed BEFORE Send, so both refusals append
	// NOTHING. It reads the SAME parsed msg the chain will record.
	params := crewmessage.SendParams{RawMessage: doc, Actor: actor, AccountID: identityAccountID(ctx)}
	var (
		consult       *CrewConsultRequest
		responder     CrewResponder
		budgetRemains int
	)
	if runBound && msg.Type == crewmessage.TypeConsult && msg.ResponseRequired {
		// The consult's ACCOUNT SCOPE is part of the request a responder reads
		// with (CrewConsultRequest.AccountID), resolved FIRST and with the same
		// fail-closed rule the precedent handler applies: a non-empty account
		// id that is not a UUID is a corrupted sessions invariant and refuses
		// the send with 500 rather than handing a responder a nil — i.e.
		// WIDENING — account. Refused before the budget read, the responder
		// lookup and the chain append, so nothing is counted and nothing is
		// recorded.
		acct, acctOK := s.callerAccountUUID(w, r)
		if !acctOK {
			return
		}
		used, err := s.crewConsultBudgetUsed(ctx, tokenRunID, execStage.ID)
		if err != nil {
			s.writeError(w, r, http.StatusInternalServerError, "internal_error",
				"count crew consults failed", map[string]any{"error": err.Error()})
			return
		}
		if used >= maxCrewConsultsPerStage {
			s.writeError(w, r, http.StatusUnprocessableEntity, "crew_consult_budget_exhausted",
				"this stage has exhausted its consult budget; proceed on what you can infer",
				map[string]any{"max": maxCrewConsultsPerStage, "used": used})
			return
		}
		var found bool
		if responder, found = s.cfg.CrewResponders.Lookup(msg.RecipientRole); !found {
			s.writeError(w, r, http.StatusUnprocessableEntity, "crew_responder_unavailable",
				"no responder is registered for the consulted role; proceed on what you can infer",
				map[string]any{"recipient_role": string(msg.RecipientRole)})
			return
		}
		stageID := execStage.ID
		params.StageID = &stageID
		budgetRemains = maxCrewConsultsPerStage - used - 1
		consult = &CrewConsultRequest{
			RunID: tokenRunID, StageID: stageID, AccountID: acct,
			SenderRole: msg.SenderRole, RecipientRole: msg.RecipientRole, Anchor: msg.Anchor,
			Question: msg.Payload.Question, WhatICanInfer: msg.Payload.WhatICanInfer, Context: msg.Payload.Context,
			Evidence: msg.Evidence, Deadline: crewConsultDeadline(msg, time.Now().UTC()),
		}
	}

	// A seat FINDING's evidence is resolved BEFORE Send (ADR-089 D4): a read
	// error refuses the send with nothing appended, so an outage is never
	// recorded as an advisory finding.
	var blocking *firstOfficerBlockingBasis
	if isSeat && msg.Type == crewmessage.TypeFinding {
		var berr error
		if blocking, berr = s.resolveFirstOfficerBlockingEvidence(ctx, seatRun, msg.Evidence); berr != nil {
			s.writeError(w, r, http.StatusServiceUnavailable, "first_officer_evidence_unreadable",
				"the finding's cited specialist-job evidence could not be read; nothing was recorded, retry shortly",
				map[string]any{internalCauseKey: berr.Error()})
			return
		}
	}

	row, err := s.cfg.CrewMailbox.Send(ctx, params)
	var projErr *crewmessage.ProjectionError
	degraded := errors.As(err, &projErr) && row != nil
	if err != nil && !degraded {
		s.writeCrewMessageError(w, r, err)
		return
	}
	resp := crewRowToResponse(*row)
	resp.ProjectionDegraded = degraded
	// E77.6 (#3740): a newly sent ROOT escalation pages the captain. Fired after
	// the response-shaping decision above, so a notifier outage can never turn a
	// recorded send into an HTTP error and never suppresses the
	// ProjectionError-degraded 200.
	s.notifyRootEscalationPage(ctx, msg, params.ThreadRootSequence, row)
	if consult != nil {
		// The consult is on the chain (a projection gap does not undo it), so
		// the responder runs either way; Dispose falls back to upserting the
		// terminal row when the send projection never landed.
		consult.SentSequence = row.SentSequence
		deadline := consult.Deadline
		resp.ConsultDeadline = &deadline
		resp.ConsultBudgetRemaining = &budgetRemains
		s.dispatchCrewConsult(ctx, responder, *consult)
	}
	// E77.7 (#3741): a work_request files exactly one work item AFTER the send
	// recorded it, and never creates a run. The message is on the chain either
	// way, so a filing failure degrades the response rather than failing it.
	if msg.Type == crewmessage.TypeWorkRequest {
		resp.WorkItem, resp.WorkItemFilingError = s.fileCrewWorkRequest(ctx, id, msg, row)
	}
	// ADR-089 D4: a blocking seat finding becomes a first_officer concern
	// (insert-then-dispose). The message is on the chain either way, so a
	// conversion failure degrades the response rather than failing it.
	if blocking != nil {
		resp.BlockingConcernID, resp.BlockingConversionError = s.convertBlockingFirstOfficerFinding(ctx, seatRun.ID, msg, row, blocking)
	}
	s.writeJSON(w, r, http.StatusCreated, resp)
}

// notifyRootEscalationPage fires the pings-only page-class hook for a newly
// SENT crew escalation (E77.6 / #3740). Before this, neither crew-message
// handler called a notifier at all, so the escalation chain entries were silent
// on the issue thread.
//
// The send-time condition MATCHES the projection (binding approval condition 2):
// issuecomment's crew_message_sent case yields a page ONLY for a thread ROOT of
// type `escalation`, so notifying on a THREADED reply would page for an event
// the projection never produces — the ping would find nothing new and the log
// line would be the only trace. threadRoot non-nil therefore notifies NOTHING.
//
// A run-less anchor has no run chain and no anchor comment, so row.RunID ==
// nil never reaches the run page-class hook. An issue_ref or
// decision_record_id anchor still pages nothing. A REPOSITORY anchor (every
// watch escalation is one, authorizeWatchSend) addressed to the captain pages
// the sitting captain through the run-less pager and records one
// crew_escalation_page row (pageRepositoryEscalation, ADR-151 D10 / #5769),
// DETACHED on a bounded budget (pageRepositoryEscalationDetached), so a
// client disconnect never suppresses the page and a stalled page never pins
// the send. Every send site goes through this one function: the HTTP send, the threaded
// responder reply (a reply, so it pages nothing) and a successful hold-delay
// escalation send (escalateHoldDelayOnAnchor).
func (s *Server) notifyRootEscalationPage(ctx context.Context, msg *crewmessage.Message, threadRoot *int64, row *crewmessage.Row) {
	if msg == nil || row == nil {
		return
	}
	if msg.Type != crewmessage.TypeEscalation || threadRoot != nil {
		return
	}
	if row.RunID == nil {
		s.pageRepositoryEscalationDetached(ctx, row)
		return
	}
	s.notifyPageClass(ctx, *row.RunID, crewmessage.CategorySent)
}

// handleGetCrewMessage implements GET /v0/crew-messages/{sequence}: the row's
// metadata plus ONLY the prompt-rendered form. ?wait=<seconds> (clamped)
// holds the request until the message leaves open or a visible reply appears in its
// thread; on expiry the unchanged single-read envelope is returned.
func (s *Server) handleGetCrewMessage(w http.ResponseWriter, r *http.Request) {
	if !s.crewConfigured(w, r) {
		return
	}
	id, ok := s.crewAuthenticated(w, r)
	if !ok {
		return
	}
	reader, ok := s.resolveCrewReader(w, r, id)
	if !ok {
		return
	}
	seq, ok := s.parseCrewSequence(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	store := s.cfg.CrewMailbox.Store()
	wait := parseCrewMessageWaitSeconds(r.URL.Query().Get("wait"))
	deadline := time.Now().Add(time.Duration(wait) * time.Second)
	var row crewmessage.Row
	var reply *crewmessage.Row
	var err error
	for {
		row, err = store.Get(ctx, seq)
		if err != nil {
			s.writeCrewMessageError(w, r, err)
			return
		}
		if !s.authorizeCrewRead(w, r, reader, row) {
			return
		}
		reply, err = s.crewThreadReply(ctx, reader, row)
		if err != nil {
			s.writeCrewMessageError(w, r, err)
			return
		}
		if wait == 0 || row.State != crewmessage.StateOpen || reply != nil || !time.Now().Before(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(crewMessageWaitPollInterval):
		}
	}

	rendered, err := s.renderCrewRow(ctx, row)
	if err != nil {
		s.writeCrewMessageError(w, r, err)
		return
	}
	resp := crewMessageGetResponse{crewMessageResponse: crewRowToResponse(row), Rendered: rendered}
	if reply != nil {
		answer, err := s.renderCrewRow(ctx, *reply)
		if err != nil {
			s.writeCrewMessageError(w, r, err)
			return
		}
		resp.Answered = true
		resp.Answer = &crewMessageAnswer{
			SentSequence: reply.SentSequence, SenderRole: string(reply.SenderRole), Rendered: answer,
		}
	}
	s.writeJSON(w, r, http.StatusOK, resp)
}

// crewThreadReply returns the first visible message in row's thread sent AFTER row,
// or nil. Replies share the thread root's anchor, so the anchor list holds
// every one.
func (s *Server) crewThreadReply(ctx context.Context, reader crewReader, row crewmessage.Row) (*crewmessage.Row, error) {
	rows, err := s.cfg.CrewMailbox.Store().ListByAnchor(ctx, crewmessage.AnchorFilter{
		RunID: row.RunID, IssueRef: row.IssueRef, DecisionRecordID: row.DecisionRecordID,
		Repository: row.Repository,
	})
	if err != nil {
		return nil, err
	}
	for i := range rows {
		if rows[i].ThreadRootSequence == row.ThreadRootSequence && rows[i].SentSequence > row.SentSequence && crewAccountVisible(reader, rows[i]) {
			return &rows[i], nil
		}
	}
	return nil, nil
}

// crewSentDocument resolves row's crew_message_sent chain entry — the
// authority; the row holds no text — and parses its document. The entry hash
// must match the row's citation, so a row can never render another entry.
func (s *Server) crewSentDocument(ctx context.Context, row crewmessage.Row) (*crewmessage.Message, error) {
	var (
		entries []*audit.Entry
		err     error
	)
	if row.RunID != nil {
		entries, err = s.cfg.AuditRepo.ListForRunByCategory(ctx, *row.RunID, crewmessage.CategorySent)
	} else {
		category := crewmessage.CategorySent
		params := audit.ListAllParams{Category: &category}
		if row.AccountID != nil {
			params.AccountID = row.AccountID.String()
		}
		entries, err = s.cfg.AuditRepo.ListAll(ctx, params)
	}
	if err != nil {
		return nil, fmt.Errorf("crew message %d: read chain: %w", row.SentSequence, err)
	}
	for _, e := range entries {
		if e.Sequence != row.SentSequence {
			continue
		}
		if e.Category != crewmessage.CategorySent || e.EntryHash != row.SentEntryHash {
			return nil, fmt.Errorf("crew message %d: chain entry does not match the row's citation", row.SentSequence)
		}
		var payload struct {
			Message json.RawMessage `json:"message"`
		}
		if err := json.Unmarshal(e.Payload, &payload); err != nil {
			return nil, fmt.Errorf("crew message %d: decode chain payload: %w", row.SentSequence, err)
		}
		msg, err := crewmessage.Parse(payload.Message)
		if err != nil {
			return nil, fmt.Errorf("crew message %d: recorded document no longer parses: %v", row.SentSequence, err)
		}
		return msg, nil
	}
	return nil, fmt.Errorf("crew message %d: chain entry not found", row.SentSequence)
}

// renderCrewRow renders one row through prompt.RenderCrewMessages — the ONE
// exported form a crew message's text may leave the prompt package in. This
// handler never assembles an envelope of its own.
func (s *Server) renderCrewRow(ctx context.Context, row crewmessage.Row) (string, error) {
	msg, err := s.crewSentDocument(ctx, row)
	if err != nil {
		return "", err
	}
	return prompt.RenderCrewMessages([]prompt.CrewMessage{crewMessageForPrompt(msg)}), nil
}

// crewMessageForPrompt flattens a parsed message onto the prompt's input
// shape. Every payload field is untrusted prose and goes into MessageText,
// which the renderer quarantines; the rest is contract-closed metadata.
func crewMessageForPrompt(msg *crewmessage.Message) prompt.CrewMessage {
	anchor := ""
	switch {
	case msg.Anchor.RunID != "":
		anchor = "run_id " + msg.Anchor.RunID
	case msg.Anchor.IssueRef != "":
		anchor = "issue_ref " + msg.Anchor.IssueRef
	case msg.Anchor.DecisionRecordID != "":
		anchor = "decision_record_id " + msg.Anchor.DecisionRecordID
	case msg.Anchor.Repository != "":
		anchor = "repository " + msg.Anchor.Repository
	}
	p := msg.Payload
	var b strings.Builder
	for _, f := range []struct{ name, value string }{
		{"question", p.Question}, {"what_i_can_infer", p.WhatICanInfer}, {"context", p.Context},
		{"title", p.Title}, {"summary", p.Summary}, {"severity", p.Severity}, {"detail", p.Detail},
		{"rationale", p.Rationale}, {"recommended_default", p.RecommendedDefault}, {"tradeoffs", p.Tradeoffs},
	} {
		if f.value == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString(f.name + ": " + f.value)
	}
	refs := make([]string, 0, len(msg.Evidence))
	for _, e := range msg.Evidence {
		refs = append(refs, string(e.Kind)+":"+e.Ref)
	}
	return prompt.CrewMessage{
		Type:         string(msg.Type),
		SenderRole:   string(msg.SenderRole),
		AnchorRef:    anchor,
		MessageText:  b.String(),
		EvidenceRefs: refs,
	}
}

// handleListCrewMessages implements GET /v0/crew-messages. Exactly one filter
// family: recipient (?recipient_role, ?state, ?limit) or anchor (?run_id |
// ?issue_ref | ?decision_record_id | ?repository). A run-bound token may list
// only its own run's anchor. Both families apply crewAccountVisible.
// For watch seats the REST fence (watchseat.BindingRepositoryQuery) binds
// the repository query and the handler filters that anchor by seat account.
func (s *Server) handleListCrewMessages(w http.ResponseWriter, r *http.Request) {
	if !s.crewConfigured(w, r) {
		return
	}
	id, ok := s.crewAuthenticated(w, r)
	if !ok {
		return
	}
	reader, ok := s.resolveCrewReader(w, r, id)
	if !ok {
		return
	}

	q := r.URL.Query()
	recipientFamily := q.Has("recipient_role") || q.Has("state") || q.Has("limit")
	anchorFamily := q.Has("run_id") || q.Has("issue_ref") || q.Has("decision_record_id") || q.Has("repository")
	if recipientFamily && anchorFamily {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"name EITHER a recipient filter (recipient_role, state, limit) OR an anchor filter (run_id, issue_ref, decision_record_id, repository), not both", nil)
		return
	}

	ctx := r.Context()
	store := s.cfg.CrewMailbox.Store()
	var (
		items = []crewMessageResponse{}
		err   error
	)
	if anchorFamily {
		f, ok := s.parseCrewAnchorFilter(w, r)
		if !ok {
			return
		}
		if reader.runID != nil && (f.RunID == nil || *f.RunID != *reader.runID) {
			anchor := ""
			if f.RunID != nil {
				anchor = f.RunID.String()
			}
			s.writeCrossRunCrewMessage(w, r, *reader.runID, anchor)
			return
		}
		var rows []crewmessage.Row
		rows, err = store.ListByAnchor(ctx, f)
		items = appendVisibleCrew(items, reader, rows, 0)
	} else {
		if reader.runID != nil {
			// A recipient listing spans every anchor, so it is operator-only.
			s.writeCrossRunCrewMessage(w, r, *reader.runID, "")
			return
		}
		f := crewmessage.ListFilter{
			RecipientRole: crewmessage.Role(q.Get("recipient_role")),
			State:         crewmessage.State(q.Get("state")),
		}
		if raw := q.Get("limit"); raw != "" {
			n, perr := strconv.Atoi(raw)
			if perr != nil || n <= 0 || n > crewMessageListLimitMax {
				s.writeError(w, r, http.StatusBadRequest, "validation_failed",
					fmt.Sprintf("limit must be an integer in 1..%d", crewMessageListLimitMax),
					map[string]any{"field": "limit", "got": raw})
				return
			}
			f.Limit = n
		}
		items, err = listCrewRecipients(ctx, store, reader, f)
	}
	if err != nil {
		s.writeCrewMessageError(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, crewMessageListResponse{Items: items})
}

func appendVisibleCrew(items []crewMessageResponse, reader crewReader, rows []crewmessage.Row, limit int) []crewMessageResponse {
	for _, row := range rows {
		if !crewAccountVisible(reader, row) {
			continue
		}
		items = append(items, crewRowToResponse(row))
		if len(items) == limit {
			break
		}
	}
	return items
}

// Page only bounded, account-filtered reads. A batch of hidden messages
// advances the scan without consuming any of the visible limit.
func listCrewRecipients(ctx context.Context, store *crewmessage.Store, reader crewReader, f crewmessage.ListFilter) ([]crewMessageResponse, error) {
	limit := f.Limit
	paged := limit > 0 && (reader.account != "" || reader.seat != nil)
	if paged {
		f.Limit = crewMessageListLimitMax
	}
	items := []crewMessageResponse{}
	for {
		rows, err := store.ListByRecipient(ctx, f)
		if err != nil {
			return nil, err
		}
		items = appendVisibleCrew(items, reader, rows, limit)
		if !paged || len(items) == limit || len(rows) < f.Limit {
			return items, nil
		}
		f.AfterSequence = rows[len(rows)-1].SentSequence
	}
}

// parseCrewAnchorFilter reads exactly one anchor query parameter.
func (s *Server) parseCrewAnchorFilter(w http.ResponseWriter, r *http.Request) (crewmessage.AnchorFilter, bool) {
	q := r.URL.Query()
	named := 0
	for _, k := range []string{"run_id", "issue_ref", "decision_record_id", "repository"} {
		if q.Get(k) != "" {
			named++
		}
	}
	if named != 1 {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"name exactly one non-empty anchor filter: run_id, issue_ref, decision_record_id or repository", nil)
		return crewmessage.AnchorFilter{}, false
	}
	var f crewmessage.AnchorFilter
	if raw := q.Get("run_id"); raw != "" {
		u, err := uuid.Parse(raw)
		if err != nil {
			s.writeError(w, r, http.StatusBadRequest, "validation_failed",
				"run_id must be a valid UUID", map[string]any{"field": "run_id", "got": raw})
			return f, false
		}
		f.RunID = &u
	}
	f.IssueRef = q.Get("issue_ref")
	f.DecisionRecordID = q.Get("decision_record_id")
	f.Repository = q.Get("repository")
	return f, true
}

// handleRespondCrewMessage implements POST /v0/crew-messages/{sequence}/respond
// as a REFUSAL LADDER (ADR-081 rule 4): only a fishhawkd-invoked responder
// answers a consult, and no HTTP caller is one. A run-bound token is refused
// first (agent_token_required), then every other identity
// (responder_required). The behaviour lives in RespondToCrewMessage, the
// in-process entry point E77.5's consult dispatcher (crew_consult.go) calls; if a later change admits an
// HTTP responder identity, the responder_required rung is the single place to
// widen.
func (s *Server) handleRespondCrewMessage(w http.ResponseWriter, r *http.Request) {
	id, ok := s.crewAuthenticated(w, r)
	if !ok {
		return
	}
	if _, runBound := runBoundTokenRunID(id); runBound {
		s.writeError(w, r, http.StatusForbidden, "agent_token_required",
			"a stage agent cannot answer a crew message; only a fishhawkd-invoked responder can", nil)
		return
	}
	s.writeError(w, r, http.StatusForbidden, "responder_required",
		"crew messages are answered in-process by a fishhawkd-invoked responder, never over HTTP", nil)
}

// RespondParams is one in-process response to an open crew message.
type RespondParams struct {
	// SentSequence is the message being answered.
	SentSequence int64
	// Reply is the reply's crew-message-v1 document; its sender_role is
	// derived from ResponderRole exactly as the HTTP send derives it.
	Reply         []byte
	ResponderRole crewmessage.Role
	Actor         crewmessage.Actor
}

// RespondToCrewMessage is the in-process responder entry point
// (runCrewConsult in crew_consult.go calls it, E77.5 #3739): it sends the reply threaded under the answered message's thread
// root, then disposes the answered message as accepted. The two chain
// entries are sequential, not one transaction: a failure between them leaves
// a recorded reply on a still-open message, which a retried Dispose closes.
//
// An ESCALATION is refused (ErrInvalidDisposition): only the captain's
// escalation-decision endpoint may terminally dispose one, because that
// terminal state is what makes a ruling binding prompt text (E77.6 / #3740).
func (s *Server) RespondToCrewMessage(ctx context.Context, p RespondParams) (reply, answered *crewmessage.Row, err error) {
	if s.cfg.CrewMailbox == nil {
		return nil, nil, errors.New("crew mailbox not configured")
	}
	row, err := s.cfg.CrewMailbox.Store().Get(ctx, p.SentSequence)
	if err != nil {
		return nil, nil, err
	}
	// E77.6 (#3740): an ESCALATION is never answered here. This entry point
	// disposes the answered message `accepted`, and
	// resolveDecidedCrewEscalations (prompt.go) promotes an accepted or
	// rejected escalation ROOT into TRUSTED binding plan text — so admitting an
	// escalation would let an in-process responder manufacture a binding
	// "ruling" (with a non-captain reason, or none) the captain never made.
	// handleDecideCrewEscalation is the ONLY path that may terminally dispose
	// an escalation. Today the sole caller is the consult dispatcher, which
	// already gates on type `consult` (crew_consult.go); this refusal keeps
	// that true for the next caller rather than leaving it a property of one
	// call site.
	if row.MessageType == crewmessage.TypeEscalation {
		return nil, nil, fmt.Errorf(
			"crew message %d: an escalation is ruled on by the captain's escalation decision, never answered in-process: %w",
			p.SentSequence, crewmessage.ErrInvalidDisposition)
	}
	if row.State != crewmessage.StateOpen {
		return nil, nil, fmt.Errorf("crew message %d: %w", p.SentSequence, crewmessage.ErrAlreadyDisposed)
	}
	doc, err := crewmessage.WithSenderRole(p.Reply, p.ResponderRole)
	if err != nil {
		return nil, nil, err
	}
	root := row.ThreadRootSequence
	reply, err = s.cfg.CrewMailbox.Send(ctx, crewmessage.SendParams{
		RawMessage: doc, Actor: p.Actor, AccountID: row.AccountID, ThreadRootSequence: &root,
	})
	var projErr *crewmessage.ProjectionError
	if err != nil && !errors.As(err, &projErr) {
		return nil, nil, err
	}
	// E77.6 (#3740): the SAME send-time seam the HTTP handler uses. A responder's
	// reply is always THREADED (root is non-nil just above), so this notifies
	// nothing — which is the point: the discrimination lives in one function
	// rather than in two call sites hoping to agree.
	if replyMsg, perr := crewmessage.Parse(doc); perr == nil {
		s.notifyRootEscalationPage(ctx, replyMsg, &root, reply)
	}
	answered, err = s.cfg.CrewMailbox.Dispose(ctx, crewmessage.DisposeParams{
		SentSequence: p.SentSequence, Disposition: crewmessage.DispositionAccepted, Actor: p.Actor,
	})
	if err != nil && !errors.As(err, &projErr) {
		return reply, nil, err
	}
	return reply, answered, nil
}

// errCodeCrewEscalationRequiresHuman is the 403 code the crew-escalation
// ruling verb serves an agent identity (#5927). Ruling on a crew escalation is
// the captain's decision (ADR-081 rule 2; the E77.6 / #3740 round bound makes
// a rejection binding plan text), so an agent identity must not rule on a
// captain-reserved escalation, and the ruling is not delegable.
const errCodeCrewEscalationRequiresHuman = "crew_escalation_requires_human"

// CategoryCrewEscalationDecisionRefused is the global-chain audit category
// written once per refusal the crew-escalation ruling verb serves an agent
// identity (#5927, ADR-081 rule 2, E77.6 / #3740): the agent-identity arm
// and the run-bound arm alike, so every refused ruling attempt leaves a record
// while nothing reaches the message chain.
const CategoryCrewEscalationDecisionRefused = "crew_escalation_decision_refused"

// refusedActorRunToken is the refused_actor value on a
// crew_escalation_decision_refused row whose caller was a run-bound agent
// token (#5927, ADR-081 rule 2, E77.6 / #3740). Every other agent identity
// records refusedActorAgentToken (concern_human_only.go).
const refusedActorRunToken = "run_token"

// crewEscalationDecisionVerb is the fixed verb label a
// crew_escalation_decision_refused row carries in place of the request path:
// the path embeds the caller-controlled sequence segment, and the refusal row
// stores no raw caller-controlled request value.
const crewEscalationDecisionVerb = "crew_escalation_decision"

// refuseAgentCrewEscalationDecision is the crew-escalation ruling verb's
// agent-identity guard (#5927, ADR-081 rule 2). It runs before the scope
// check, the sequence parse, the body read and any mailbox read, so a refused
// caller learns nothing about the target message:
//
//   - a run-bound agent token is refused self_decision (its code and message
//     predate this guard and are unchanged);
//   - every other agent identity (isAgentSubject: operator-agent,
//     first-officer seat, host-dispatcher, watch seat) is refused
//     crew_escalation_requires_human — rulings are not delegable;
//   - a human identity falls through (false).
//
// Each refusal appends one crew_escalation_decision_refused row to the
// caller account's global chain. Over the HTTP MCP route an agent reaches
// this guard only while holding the verb's scope: one lacking it is refused
// insufficient_scope by the route's scope check first, and the watch-seat and
// host-dispatcher route fences refuse those identities before any handler.
func (s *Server) refuseAgentCrewEscalationDecision(w http.ResponseWriter, r *http.Request, id Identity) bool {
	var refusedActor, code string
	_, runBound := runBoundTokenRunID(id)
	switch {
	case runBound:
		refusedActor, code = refusedActorRunToken, "self_decision"
		s.writeError(w, r, http.StatusForbidden, code,
			"a run-bound agent token cannot decide a crew escalation; the captain decides", nil)
	case isAgentSubject(id.Subject):
		refusedActor, code = refusedActorAgentToken, errCodeCrewEscalationRequiresHuman
		s.writeError(w, r, http.StatusForbidden, code,
			"ruling on a crew escalation is the captain's decision (ADR-081 rule 2): an agent identity cannot rule on it and rulings are not delegable; a human operator must decide it",
			map[string]any{"subject": id.Subject, "refused_actor": refusedActor})
	default:
		return false
	}
	s.appendCrewEscalationDecisionRefused(r, id, refusedActor, code)
	return true
}

// appendCrewEscalationDecisionRefused records one
// crew_escalation_decision_refused row on the caller account's global chain
// (#5927). Best-effort, like appendWatchRefusal: a nil AuditRepo records
// nothing and a failed append is logged at WARN, never changing the response.
// The actor kind is agent because every refused subject is an agent identity;
// actorKindForSubject is not used because it classifies a run-bound subject
// as user.
//
// Payload hygiene: the row stores no raw caller-controlled request value. It
// carries a fixed verb label instead of the request path (the path embeds the
// sequence segment), and sent_sequence only when that segment parses as a
// positive integer — the parsed integer, never the raw string. The row is
// written before any mailbox read, so it reveals nothing about the target.
func (s *Server) appendCrewEscalationDecisionRefused(r *http.Request, id Identity, refusedActor, code string) {
	if s.cfg.AuditRepo == nil {
		return
	}
	body := map[string]any{
		"refused_actor": refusedActor,
		"code":          code,
		"method":        r.Method,
		"verb":          crewEscalationDecisionVerb,
	}
	rawSeq := r.PathValue("sequence")
	if seq, err := strconv.ParseInt(rawSeq, 10, 64); err == nil && seq > 0 {
		body["sent_sequence"] = seq
	}
	payload, _ := json.Marshal(body)
	ctx := context.WithoutCancel(r.Context())
	actor := audit.ActorAgent
	subject := id.Subject
	if _, err := s.cfg.AuditRepo.AppendGlobalChained(ctx, audit.GlobalChainAppendParams{
		Timestamp: time.Now().UTC(), Category: CategoryCrewEscalationDecisionRefused,
		ActorKind: &actor, ActorSubject: &subject, Payload: payload,
		AccountID: identityAccountID(ctx),
	}); err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "crew escalation decision refusal: audit append failed",
			slog.String("refused_actor", refusedActor), slog.String("code", code), slog.String("error", err.Error()))
	}
}

// handleDecideCrewEscalation implements POST
// /v0/crew-messages/{sequence}/escalation-decision: the captain's answer to an
// escalation. The refusal ladder: refuseAgentCrewEscalationDecision refuses a
// run-bound token self_decision and every other agent identity
// crew_escalation_requires_human (each with one
// crew_escalation_decision_refused row) BEFORE the scope check; then an
// identity without write:stages is refused insufficient_scope; the message
// must be an escalation in the caller's account. The ruling records the actor
// kind derived from the subject (actorKindForSubject), never a hard-coded one.
func (s *Server) handleDecideCrewEscalation(w http.ResponseWriter, r *http.Request) {
	if !s.crewConfigured(w, r) {
		return
	}
	id, ok := s.crewAuthenticated(w, r)
	if !ok {
		return
	}
	if s.refuseAgentCrewEscalationDecision(w, r, id) {
		return
	}
	if !s.requireWriteScope(w, r, "write:stages") {
		return
	}
	seq, ok := s.parseCrewSequence(w, r)
	if !ok {
		return
	}
	body, ok := s.readCrewBody(w, r)
	if !ok {
		return
	}
	var req crewEscalationDecisionRequest
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"request body must be valid JSON {decision, reason}", map[string]any{"error": err.Error()})
		return
	}
	disposition := crewmessage.Disposition(req.Decision)
	if disposition != crewmessage.DispositionAccepted && disposition != crewmessage.DispositionRejected {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"decision must be accepted or rejected", map[string]any{"field": "decision", "got": req.Decision})
		return
	}

	ctx := r.Context()
	row, err := s.cfg.CrewMailbox.Store().Get(ctx, seq)
	if err != nil {
		s.writeCrewMessageError(w, r, err)
		return
	}
	if !crewAccountVisible(crewReader{account: id.AccountID}, row) {
		s.writeError(w, r, http.StatusNotFound, "crew_message_not_found",
			"no crew message at that sequence", nil)
		return
	}
	if row.MessageType != crewmessage.TypeEscalation {
		s.writeError(w, r, http.StatusUnprocessableEntity, "crew_message_not_escalation",
			"only an escalation takes an escalation decision",
			map[string]any{"message_type": string(row.MessageType)})
		return
	}

	disposed, err := s.cfg.CrewMailbox.Dispose(ctx, crewmessage.DisposeParams{
		SentSequence: seq,
		Disposition:  disposition,
		Reason:       req.Reason,
		Actor:        crewmessage.Actor{Kind: actorKindForSubject(id.Subject), Subject: id.Subject},
	})
	var projErr *crewmessage.ProjectionError
	if errors.As(err, &projErr) && disposed != nil {
		resp := crewRowToResponse(*disposed)
		resp.ProjectionDegraded = true
		s.writeJSON(w, r, http.StatusOK, resp)
		return
	}
	if err != nil {
		s.writeCrewMessageError(w, r, err)
		// E77.6 (#3740): the captain's rejection exhausted the thread's
		// reject-and-reply round bound. Mailbox.escalate appends the
		// crew_message_escalated entry INSIDE the transaction that then reports
		// exhaustion, so the notify follows a DURABLE row, and the refusal
		// written just above is unchanged — best-effort, after the
		// response-shaping decision, exactly like the other notify sites.
		if errors.Is(err, crewmessage.ErrRoundBoundExhausted) && row.RunID != nil {
			s.notifyOperatorVisible(ctx, *row.RunID, crewmessage.CategoryEscalated)
		}
		return
	}
	s.writeJSON(w, r, http.StatusOK, crewRowToResponse(*disposed))
}
