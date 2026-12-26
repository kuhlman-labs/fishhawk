package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concurrency"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// Operator PROMOTE of a queued waiter in a local stage concurrency group
// (#4191): POST /v0/stages/{stage_id}/concurrency/promote moves the stage's
// queued slot row just ahead of every other fresh waiter in its group, so a
// stage that unblocks everyone else is admitted next. The store contract
// (lock order, refusals, the newest promote wins, the episode-restart rule
// that clears a promotion) is backend/internal/concurrency/README.md
// § "Promote". This verb never acts on the ADR-092/093 merge-candidate queue:
// that queue's promote is #4297's own verb (ADR-093 D7 merge_queue_promoted).

// Promote bounds: the request body and the recorded reason.
const (
	promoteBodyMax   = 8 << 10
	promoteReasonMax = 1000
)

// Promote response codes.
const (
	promoteCodeUnconfigured = "concurrency_promote_unconfigured"
	promoteCodeFailed       = "concurrency_promote_failed"
	promoteCodeNotQueued    = "concurrency_slot_not_queued"
	promoteCodeSlotHeld     = "concurrency_slot_held"
	promoteCodeNotLive      = "concurrency_waiter_not_live"
	promoteCodeSlotChanged  = "concurrency_slot_changed"
)

// promoteAuditAppender appends one chained audit row inside the caller's
// transaction (audit.AppendChainedTx's shape). It is the Server's injectable
// seam (promoteAuditAppendOverride), so a test can fail the append INSIDE the
// promotion transaction.
type promoteAuditAppender func(ctx context.Context, tx pgx.Tx, p audit.ChainAppendParams) (*audit.Entry, error)

// promoteAuditAppend returns the test override, or audit.AppendChainedTx.
func (s *Server) promoteAuditAppend() promoteAuditAppender {
	if s.promoteAuditAppendOverride != nil {
		return s.promoteAuditAppendOverride
	}
	return audit.AppendChainedTx
}

// promoteQueuedStageRequest is the POST body: exactly {"reason": string}.
type promoteQueuedStageRequest struct {
	Reason string `json:"reason"`
}

// promoteQueuedStageResponse is the 200 body. AuditSequence names the
// stage_concurrency_promoted row; it is omitted on a no-op (promoted:false,
// the stage was already first and nothing was written).
type promoteQueuedStageResponse struct {
	StageID       uuid.UUID           `json:"stage_id"`
	RunID         uuid.UUID           `json:"run_id"`
	Group         string              `json:"group"`
	Limit         int                 `json:"limit"`
	Promoted      bool                `json:"promoted"`
	OldPosition   int                 `json:"old_position"`
	NewPosition   int                 `json:"new_position"`
	Holders       []concurrencyHolder `json:"holders"`
	AuditSequence *int64              `json:"audit_sequence,omitempty"`
}

// stageConcurrencyPromotedPayload is the stage_concurrency_promoted payload.
type stageConcurrencyPromotedPayload struct {
	StageID     string `json:"stage_id"`
	RunID       string `json:"run_id"`
	Group       string `json:"group"`
	Limit       int    `json:"limit"`
	OldPosition int    `json:"old_position"`
	NewPosition int    `json:"new_position"`
	Reason      string `json:"reason"`
	Actor       string `json:"actor"`
	// watchActFields is set only for a watch act (watch_promotion.go):
	// seat_id, seat_generation, passed and notice_runs. nil omits them.
	*watchActFields
}

// parsePromoteBody is parseReasonBody with the promote verbs' missing-reason
// message (the concurrency promote and the merge-queue promote share it).
func (s *Server) parsePromoteBody(w http.ResponseWriter, r *http.Request) (reason string, ok bool) {
	return s.parseReasonBody(w, r, "reason is required: say why this waiter should be admitted ahead of the others")
}

// parseReasonBody strictly decodes the body: ONE JSON object whose only key
// is "reason" (unknown keys, a trailing document and a non-object refused),
// then requires a reason that is non-empty after TrimSpace and at most
// promoteReasonMax bytes; missingReason is the verb's own message for an
// empty one. ok=false means a 400 was written. It does not use
// decodeSingleJSONBody, which accepts unknown keys (approval condition 2).
// Shared by the promote verbs and the merge-queue withdraw-intent verb
// (#4685).
func (s *Server) parseReasonBody(w http.ResponseWriter, r *http.Request, missingReason string) (reason string, ok bool) {
	var body promoteQueuedStageRequest
	if r.Body != nil {
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, promoteBodyMax))
		dec.DisallowUnknownFields()
		decErr := dec.Decode(&body)
		switch {
		case decErr != nil && !errors.Is(decErr, io.EOF):
			s.writeError(w, r, http.StatusBadRequest, "validation_failed",
				`request body must be a single JSON object {"reason": string}`,
				map[string]any{"field": "body", "error": decErr.Error()})
			return "", false
		case decErr == nil:
			var trailing json.RawMessage
			if tErr := dec.Decode(&trailing); !errors.Is(tErr, io.EOF) {
				s.writeError(w, r, http.StatusBadRequest, "validation_failed",
					`request body must be a single JSON object {"reason": string}; trailing content is refused`,
					map[string]any{"field": "body"})
				return "", false
			}
		}
	}
	reason = strings.TrimSpace(body.Reason)
	if reason == "" {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed", missingReason,
			map[string]any{"field": "reason"})
		return "", false
	}
	if len(reason) > promoteReasonMax {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			fmt.Sprintf("reason must be at most %d bytes", promoteReasonMax),
			map[string]any{"field": "reason"})
		return "", false
	}
	return reason, true
}

// handlePromoteQueuedStage implements POST
// /v0/stages/{stage_id}/concurrency/promote. Every rung is decided before any
// write:
//
//	503 concurrency_promote_unconfigured — no concurrency store or run repo.
//	401 authentication_required          — anonymous.
//	403 run_token_forbidden              — a run-bound agent token, even for
//	                                       its own run.
//	403 insufficient_scope               — a token without write:runs.
//	400 validation_failed                — a non-UUID stage_id, or a body that
//	                                       is not exactly {"reason": string}
//	                                       with a 1..1000-byte trimmed reason.
//
// Then the store's single transaction (concurrency README § "Promote"):
// 404 stage_not_found, 409 concurrency_slot_not_queued / concurrency_slot_held
// (holders are never preempted) / concurrency_waiter_not_live /
// concurrency_slot_changed, or 500 concurrency_promote_failed (rolled back,
// nothing changed). The stage_concurrency_promoted audit row is appended
// INSIDE that transaction through the Record callback, so a failed append
// rolls the promotion back. A stage already first answers 200 promoted:false
// and appends nothing.
//
// Auth: memberWrite via requireStageAccount (the sibling /v0/stages operator
// controls' tier). A delegated operator-agent token IS admitted, unlike
// review_rerun.go: this is an operational ordering control like dispatch and
// retry, not an approval, and the audit row records the actor and actor_kind.
//
// The officer of the watch (a watch seat holding promotion, #6019) runs the
// watch arm (watch_promotion.go) before the store: 401 watch_seat_invalid,
// 403 watch_grant_not_held, 404 stage_not_found (another account), 403
// watch_repository_mismatch (another repository: this route's binding is
// payload), 403 watch_promotion_not_granted (a held verify pass) or 503
// watch_promotion_unverifiable. Then the store's promote under the seat's
// WithLiveSeat lock with an in-transaction Guard: 403
// watch_promotion_crosses_repository, 403
// watch_promotion_past_human_promotion (a passed waiter whose latest
// promotion is non-agent, other than the ADR-094 A7 head-of-line row, or is
// unrecorded), 403 watch_promotion_not_granted (re-checked under the locks),
// 503 watch_promotion_unverifiable, 401 watch_seat_retired. On a host-scoped
// binding group the watch's response and act row withhold limit, positions
// and holders.
func (s *Server) handlePromoteQueuedStage(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Concurrency == nil || s.cfg.RunRepo == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, promoteCodeUnconfigured,
			"concurrency promote requires the concurrency store and the run repository", nil)
		return
	}
	id := IdentityFrom(r.Context())
	if id.IsAnonymous() {
		s.writeError(w, r, http.StatusUnauthorized, "authentication_required",
			"an authenticated token is required", nil)
		return
	}
	if _, runBound := runBoundTokenRunID(id); runBound {
		s.writeError(w, r, http.StatusForbidden, "run_token_forbidden",
			"a run-bound agent token may not promote a queued stage; reordering a concurrency queue is an operator action", nil)
		return
	}
	if id.TokenID != "" && !hasScope(id, "write:runs") {
		s.writeError(w, r, http.StatusForbidden, "insufficient_scope",
			"token is missing required scope: write:runs",
			map[string]any{"required_scope": "write:runs"})
		return
	}
	stageID, err := uuid.Parse(r.PathValue("stage_id"))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"stage_id must be a valid UUID",
			map[string]any{"field": "stage_id", "got": r.PathValue("stage_id")})
		return
	}
	reason, ok := s.parsePromoteBody(w, r)
	if !ok {
		return
	}

	wp, ok := s.watchPromotionArm(w, r, id)
	if !ok {
		return
	}
	var (
		p        concurrency.Promotion
		auditSeq int64
	)
	if wp == nil {
		p, auditSeq, err = s.promoteQueuedStageRecorded(r.Context(), stageID, reason, actorKindForSubject(id.Subject), id.Subject)
	} else {
		if !s.watchStagePrecheck(w, r, id, wp, stageID) {
			return
		}
		err = s.watchPromotionCommit(r.Context(), wp, func(ctx context.Context, tx pgx.Tx) error {
			var perr error
			// Tx: one connection, the seat transaction (T2).
			p, auditSeq, perr = s.promoteQueuedStageCore(ctx, concurrency.PromoteRequest{StageID: stageID, Guard: s.watchStageGuard(wp, stageID), Tx: tx},
				reason, actorKindForSubject(id.Subject), id.Subject, wp)
			return perr
		})
	}
	if err != nil {
		if wp != nil && s.writeWatchPromotionError(w, r, id, wp, err) {
			return
		}
		s.writePromoteError(w, r, stageID, err)
		return
	}
	resp := promoteQueuedStageResponse{
		StageID:     p.StageID,
		RunID:       p.RunID,
		Group:       p.GroupKey,
		Limit:       p.Limit,
		Promoted:    p.Changed,
		OldPosition: p.OldPosition,
		NewPosition: p.NewPosition,
		Holders:     toConcurrencyHolders(p.Holders),
	}
	if p.Changed {
		resp.AuditSequence = &auditSeq
	}
	if wp != nil {
		watchWithholdPromoteCounts(&resp)
		if p.Changed && wp.act != nil {
			s.startWatchActNoticeDelivery(r.Context(), wp.act)
		}
	}
	s.writeJSON(w, r, http.StatusOK, resp)
}

// promoteQueuedStageRecorded is the promote core shared by three callers: the
// operator verb, the campaign hotfix auto-promote (#4234,
// campaign_dispatch_hold.go) and the merge-queue head-of-line admission
// (ADR-094 A7, stage_concurrency_head_of_line.go). It runs the store's single
// promote transaction with a Record callback that appends the
// stage_concurrency_promoted row INSIDE it, so a failed append rolls the
// promotion back. reason is recorded verbatim; the caller owns its rules.
// placement is optional (at most one; default concurrency.PlaceAheadOfAll):
// the head-of-line caller passes concurrency.PlaceBehindPromoted. auditSeq
// names the row and is meaningful only when p.Changed (a default-mode stage
// already first is a no-op: nothing appended).
func (s *Server) promoteQueuedStageRecorded(ctx context.Context, stageID uuid.UUID, reason string, actorKind audit.ActorKind, subject string, placement ...concurrency.PromotePlacement) (p concurrency.Promotion, auditSeq int64, err error) {
	req := concurrency.PromoteRequest{StageID: stageID}
	if len(placement) > 0 {
		req.Placement = placement[0]
	}
	return s.promoteQueuedStageCore(ctx, req, reason, actorKind, subject, nil)
}

// promoteQueuedStageCore runs req (its Record is set here) and appends the
// stage_concurrency_promoted row inside the promotion. wp is non-nil only for
// a watch act: the row then carries the Guard's watchActFields (a watch act
// never commits without them), withholds a host-scoped binding group's
// counts (approval condition T3), and is captured on wp.act for delivery.
func (s *Server) promoteQueuedStageCore(ctx context.Context, req concurrency.PromoteRequest, reason string, actorKind audit.ActorKind, subject string, wp *watchPromotion) (p concurrency.Promotion, auditSeq int64, err error) {
	record := func(ctx context.Context, tx pgx.Tx, p concurrency.Promotion) error {
		payload := stageConcurrencyPromotedPayload{
			StageID:     p.StageID.String(),
			RunID:       p.RunID.String(),
			Group:       p.GroupKey,
			Limit:       p.Limit,
			OldPosition: p.OldPosition,
			NewPosition: p.NewPosition,
			Reason:      reason,
			Actor:       subject,
		}
		if wp != nil {
			if wp.fields == nil {
				return errors.New("watch promotion: the guard did not record the act's notice obligations")
			}
			payload.watchActFields = wp.fields
			if watchHostScopedGroup(p.GroupKey, "") {
				payload.Limit, payload.OldPosition, payload.NewPosition = 0, 0, 0
			}
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("marshal %s payload: %w", CategoryStageConcurrencyPromoted, err)
		}
		sid := p.StageID
		entry, err := s.promoteAuditAppend()(ctx, tx, audit.ChainAppendParams{
			RunID:        p.RunID,
			StageID:      &sid,
			Timestamp:    time.Now().UTC(),
			Category:     CategoryStageConcurrencyPromoted,
			ActorKind:    &actorKind,
			ActorSubject: &subject,
			Payload:      raw,
		})
		if err != nil {
			return fmt.Errorf("append %s: %w", CategoryStageConcurrencyPromoted, err)
		}
		auditSeq = entry.Sequence
		if wp != nil {
			wp.act = entry
		}
		return nil
	}
	req.Record = record
	p, err = s.cfg.Concurrency.Promote(ctx, req)
	return p, auditSeq, err
}

// writePromoteError maps a Promote error to its response. Every refusal and
// failure leaves the queue unchanged (the store's transaction rolled back).
func (s *Server) writePromoteError(w http.ResponseWriter, r *http.Request, stageID uuid.UUID, err error) {
	details := map[string]any{"stage_id": stageID.String()}
	switch {
	case errors.Is(err, run.ErrNotFound):
		s.writeError(w, r, http.StatusNotFound, "stage_not_found", "no stage with that id", details)
	case errors.Is(err, concurrency.ErrSlotHeld):
		s.writeError(w, r, http.StatusConflict, promoteCodeSlotHeld,
			"the stage holds its concurrency slot; holders are never preempted, and only a queued waiter can be promoted", details)
	case errors.Is(err, concurrency.ErrNotQueued):
		s.writeError(w, r, http.StatusConflict, promoteCodeNotQueued,
			"the stage is not queued in a concurrency group (it never asked for a slot, or it is no longer pending/awaiting_host_dispatch); only a queued waiter can be promoted", details)
	case errors.Is(err, concurrency.ErrWaiterNotLive):
		s.writeError(w, r, http.StatusConflict, promoteCodeNotLive,
			"the stage's queued waiter is not live (no refresh within the queue TTL), so a promotion would be lost when it restarts at the tail; re-dispatch the stage to start a live waiter, then promote it", details)
	case errors.Is(err, concurrency.ErrSlotChanged):
		s.writeError(w, r, http.StatusConflict, promoteCodeSlotChanged,
			"the stage's slot row moved to another concurrency group during the promote; read the stage's concurrency block and retry", details)
	default:
		details[internalCauseKey] = err.Error()
		s.writeError(w, r, http.StatusInternalServerError, promoteCodeFailed,
			"the promotion failed and was rolled back; the queue order is unchanged", details)
	}
}
