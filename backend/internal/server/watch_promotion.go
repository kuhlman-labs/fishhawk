package server

// watch_promotion.go is the officer of the watch's PROMOTION arm (#6019,
// ADR-151 D2(c)): a watch seat holding the promotion grant may promote a
// queued stage (POST /v0/stages/{stage_id}/concurrency/promote, ADR-094 A1
// item 4) and a held merge-queue entry (POST /v0/runs/{run_id}/merge-queue/
// promote, ADR-093 D2), under server-enforced guardrails. Every other caller
// passes through both handlers unchanged: no Guard, no extra payload keys.
//
// The arm, in order (every refusal served to the watch writes exactly ONE
// watch_action_refused row: a 403 through writeError's hook, a 401, 404 or
// 503 explicitly through appendWatchRefusal):
//
//  1. A watch subject with no resolved seat on the context: 401
//     watch_seat_invalid, before any read (approval condition L4).
//  2. The seat does not hold promotion: 403 watch_grant_not_held (defense in
//     depth behind the fence).
//  3. Stage promote only: the stage's run is resolved. Missing or of another
//     account: 404 stage_not_found; another repository of the seat's account:
//     403 watch_repository_mismatch (the route's binding is payload, so the
//     handler binds it). A live merge-candidate verify trigger on the stage
//     (a held verify pass, ADR-092 Q4): 403 watch_promotion_not_granted; a
//     trigger read error: 503 watch_promotion_unverifiable. This is the fast
//     path; the Guard re-checks it under the group locks (condition L3).
//  4. The store Promote runs INSIDE WatchSeatRepo.WithLiveSeat, ON its
//     transaction (PromoteRequest.Tx, a savepoint): the order key, the act
//     row and the seat row's FOR SHARE lock commit or roll back together, so
//     a retirement either waits for the act or wins and the act is refused
//     401 watch_seat_retired with nothing recorded, and a failed seat COMMIT
//     leaves nothing committed.
//  5. The store's in-transaction Guard (mergequeue / concurrency README §
//     "Promote guard") decides on the complete passed set. Merge queue: a
//     non-empty ADR-150 D4 invalidation set is 403
//     watch_promotion_invalidates_pass (an in-flight pass is never cancelled).
//     Stage: a passed waiter of another repository is 403
//     watch_promotion_crosses_repository. Both: a passed entry or waiter
//     carrying an order key is checked against its LATEST promotion row
//     (highest sequence, filtered by entry_id or stage_id): an agent row
//     admits; the ADR-094 A7 head-of-line row (actor_kind system AND reason
//     head_of_line AND subject headOfLineAdmitSubject) admits, because an A7
//     promote does not count as a non-agent promotion (approval condition
//     T1); every other non-agent row (a human, the campaign-hotfix
//     auto-promote) is 403 watch_promotion_past_human_promotion (basis
//     non_agent_promotion); no matching row FAILS CLOSED with the same code
//     (basis promotion_record_missing). An audit read error is 503
//     watch_promotion_unverifiable. Any refusal rolls the promotion back.
//
// CONNECTIONS (approval condition T2). The promotion and every Guard read run
// on WithLiveSeat's transaction (watchPromotionReader on the savepoint the
// store hands it), never on another pooled connection while the seat lock or
// the base or group advisory lock is held. One watch act therefore holds ONE
// connection, within T2's bound of the seat connection plus the promote
// connection, and never waits for a second while holding the first (the
// hold-and-wait pglock.go invariant 1 forbids): concurrent watch promotes
// progress however many fill the pool.
//
// On success the act row's payload gains seat_id, seat_generation, passed
// (entry or stage ids) and notice_runs (the promoted run plus every passed
// run, deduplicated, complete); after commit startWatchActNoticeDelivery owes
// a notice to each (watch_act_notice.go). A no-change promote writes no act
// and sends nothing. For a host-scoped binding group (host:*,
// local-implement:*, local-verify:*) the stage arm withholds limit,
// old_position, new_position and holders[] from the response and the act row
// (approval condition T3, watchWithholdHostGroupCounts' rule).

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	auditdb "github.com/kuhlman-labs/fishhawk/backend/internal/audit/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concurrency"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// Refusal bases of watch_promotion_past_human_promotion.
const (
	watchPromotionBasisNonAgent = "non_agent_promotion"
	watchPromotionBasisMissing  = "promotion_record_missing"
)

// watchActFields are the act payload keys a watch promotion adds. Embedded as
// a nil pointer in a non-watch payload, they are omitted entirely.
type watchActFields struct {
	SeatID         string   `json:"seat_id"`
	SeatGeneration int      `json:"seat_generation"`
	Passed         []string `json:"passed"`
	NoticeRuns     []string `json:"notice_runs"`
}

// watchPromotion is one watch promote in flight. The Guard fills fields on
// admission; Record reads them and captures the act row.
type watchPromotion struct {
	seat watchseat.Seat
	// promotedRun is the promoted entry's or stage's run.
	promotedRun uuid.UUID
	fields      *watchActFields
	act         *audit.Entry
}

// watchPromotionRefusalKind selects a refusal's literal code (the mapping is
// writeWatchPromotionError).
type watchPromotionRefusalKind int

const (
	watchRefuseInvalidatesPass watchPromotionRefusalKind = iota + 1
	watchRefusePastPromotion
	watchRefuseCrossesRepository
	watchRefuseHeldVerifyPass
	watchRefuseUnverifiable
)

// watchPromotionRefusal is a Guard's typed refusal.
type watchPromotionRefusal struct {
	kind   watchPromotionRefusalKind
	basis  string
	passed string
	runIDs []string
	cause  error
}

func (e *watchPromotionRefusal) Error() string {
	msg := "watch promotion refused"
	if e.basis != "" {
		msg += ": " + e.basis
	}
	if e.cause != nil {
		msg += ": " + e.cause.Error()
	}
	return msg
}

// watchPromotion commit errors.
var (
	// errWatchPromotionSeatRetired: the seat retired before the act
	// committed; nothing was recorded (401 watch_seat_retired).
	errWatchPromotionSeatRetired = errors.New("watch promotion: the watch seat retired before the act committed")
	// errWatchPromotionUnavailable: no seat store (503 watch_seat_unverifiable).
	errWatchPromotionUnavailable = errors.New("watch promotion: the watch seat store is not configured")
)

// watchPromotionBeforeCommit is a test-only hook run after the arm admitted
// the caller and before WithLiveSeat, so a test can retire the seat there.
var watchPromotionBeforeCommit func(ctx context.Context, seat watchseat.Seat)

// watchPromotionInSeatTx is a test-only hook run inside WithLiveSeat's
// transaction, before the promote (promoted false) and after it returns nil
// (promoted true). A non-nil error rolls the seat transaction back.
var watchPromotionInSeatTx func(ctx context.Context, promoted bool) error

// watchPromotionArm classifies the caller. A non-watch caller returns (nil,
// true) and the handler proceeds unchanged. A watch caller returns its
// promotion, or writes the refusal and returns false.
func (s *Server) watchPromotionArm(w http.ResponseWriter, r *http.Request, id Identity) (*watchPromotion, bool) {
	if !watchseat.IsSubject(id.Subject) {
		return nil, true
	}
	seat, ok := watchSeatFrom(r.Context())
	if !ok {
		s.writeError(w, r, http.StatusUnauthorized, "watch_seat_invalid",
			"this watch identity carries no resolved watch seat, so it cannot promote", nil)
		s.appendWatchRefusal(r, id.Subject, nil, id.AccountID, "watch_seat_invalid", nil)
		return nil, false
	}
	if !seat.Holds(watchseat.GrantPromotion) {
		s.writeError(w, r, http.StatusForbidden, "watch_grant_not_held",
			"this watch seat was not granted \""+watchseat.GrantPromotion+"\" at attach",
			map[string]any{"grant": watchseat.GrantPromotion})
		return nil, false
	}
	return &watchPromotion{seat: seat}, true
}

// watchPromotionCommit runs promote under the seat's WithLiveSeat lock, with
// the seat as read under that lock on wp. promote receives WithLiveSeat's
// transaction (nil on the memory seat store) and must run the store's
// Promote on it (PromoteRequest.Tx), so the act takes no second connection
// and commits with the seat transaction.
func (s *Server) watchPromotionCommit(ctx context.Context, wp *watchPromotion, promote func(ctx context.Context, tx pgx.Tx) error) error {
	if s.cfg.WatchSeatRepo == nil {
		return errWatchPromotionUnavailable
	}
	if hook := watchPromotionBeforeCommit; hook != nil {
		hook(ctx, wp.seat)
	}
	err := s.cfg.WatchSeatRepo.WithLiveSeat(ctx, wp.seat.AccountID, wp.seat.ID, func(ctx context.Context, tx pgx.Tx, live watchseat.Seat) error {
		wp.seat = live
		hook := watchPromotionInSeatTx
		if hook != nil {
			if err := hook(ctx, false); err != nil {
				return err
			}
		}
		if err := promote(ctx, tx); err != nil {
			return err
		}
		if hook != nil {
			return hook(ctx, true)
		}
		return nil
	})
	if errors.Is(err, watchseat.ErrSeatRetired) || errors.Is(err, watchseat.ErrNotFound) {
		return errWatchPromotionSeatRetired
	}
	return err
}

// watchPromotionTxReader reads any run's chain on the promotion's own
// transaction (approval condition T2): the Guard never opens a second pooled
// connection while the store's advisory lock is held.
type watchPromotionTxReader struct{ q *auditdb.Queries }

// ListForRunByCategory implements audit.ChainReader on the transaction.
func (r watchPromotionTxReader) ListForRunByCategory(ctx context.Context, runID uuid.UUID, category string) ([]*audit.Entry, error) {
	rid := runID
	rows, err := r.q.ListAuditEntriesByCategory(ctx, auditdb.ListAuditEntriesByCategoryParams{RunID: &rid, Category: category})
	if err != nil {
		return nil, err
	}
	out := make([]*audit.Entry, 0, len(rows))
	for _, row := range rows {
		e := &audit.Entry{ID: row.ID, Sequence: row.Sequence, RunID: row.RunID, StageID: row.StageID,
			Timestamp: row.Ts.Time, Category: row.Category, ActorSubject: row.ActorSubject, Payload: row.Payload}
		if row.ActorKind != nil {
			k := audit.ActorKind(*row.ActorKind)
			e.ActorKind = &k
		}
		out = append(out, e)
	}
	return out, nil
}

// watchPromotionReader is the Guard's reader: the transaction it is handed
// (the Postgres stores), or the audit repository when the store hands none
// (the memory fakes, whose promote takes no advisory lock). nil when neither.
func (s *Server) watchPromotionReader(tx pgx.Tx) audit.ChainReader {
	if tx != nil {
		return watchPromotionTxReader{q: auditdb.New(tx)}
	}
	if s.cfg.AuditRepo == nil {
		return nil
	}
	return s.cfg.AuditRepo
}

// watchPromotionRowPayload is the subset of a promotion row the Guard reads.
type watchPromotionRowPayload struct {
	EntryID string `json:"entry_id"`
	StageID string `json:"stage_id"`
	Reason  string `json:"reason"`
}

// watchPassableRow reports whether the watch may pass the promotion recorded
// by e: an agent row, or exactly the ADR-094 A7 head-of-line row (approval
// condition T1). Every other actor (a human, any other system writer such as
// the campaign-hotfix auto-promote, or a row with no actor kind) stands.
func watchPassableRow(e *audit.Entry, p watchPromotionRowPayload) bool {
	if e.ActorKind == nil {
		return false
	}
	if *e.ActorKind == audit.ActorAgent {
		return true
	}
	return *e.ActorKind == audit.ActorSystem && e.Category == CategoryStageConcurrencyPromoted &&
		p.Reason == headOfLineAdmitReason && e.ActorSubject != nil && *e.ActorSubject == headOfLineAdmitSubject
}

// watchPassedPromotionStands decides one passed entry or waiter that carries
// an order key: its LATEST promotion row of category on runID whose payload
// names id (entry_id for the merge queue, stage_id for a stage) must be
// passable. No such row fails closed. A row whose payload cannot be read
// names no id, so it may be id's: when it is newer than every row naming id
// it is the latest and is NOT passable (basis non_agent_promotion), never
// skipped so that an older passable row stands.
func watchPassedPromotionStands(ctx context.Context, read audit.ChainReader, runID uuid.UUID, category, id string) error {
	if read == nil {
		return &watchPromotionRefusal{kind: watchRefuseUnverifiable, cause: errors.New("no audit reader")}
	}
	rows, err := read.ListForRunByCategory(ctx, runID, category)
	if err != nil {
		return &watchPromotionRefusal{kind: watchRefuseUnverifiable, cause: err}
	}
	var (
		latest     *audit.Entry
		lp         watchPromotionRowPayload
		unreadable *audit.Entry
	)
	for _, e := range rows {
		var p watchPromotionRowPayload
		if json.Unmarshal(e.Payload, &p) != nil {
			if unreadable == nil || e.Sequence > unreadable.Sequence {
				unreadable = e
			}
			continue
		}
		named := p.EntryID
		if category == CategoryStageConcurrencyPromoted {
			named = p.StageID
		}
		if named != id {
			continue
		}
		if latest == nil || e.Sequence > latest.Sequence {
			latest, lp = e, p
		}
	}
	if unreadable != nil && (latest == nil || unreadable.Sequence > latest.Sequence) {
		return &watchPromotionRefusal{kind: watchRefusePastPromotion, basis: watchPromotionBasisNonAgent, passed: id}
	}
	if latest == nil {
		return &watchPromotionRefusal{kind: watchRefusePastPromotion, basis: watchPromotionBasisMissing, passed: id}
	}
	if !watchPassableRow(latest, lp) {
		return &watchPromotionRefusal{kind: watchRefusePastPromotion, basis: watchPromotionBasisNonAgent, passed: id}
	}
	return nil
}

// watchNoticeRuns is the promoted run followed by every passed run, in order,
// deduplicated and complete.
func watchNoticeRuns(promoted uuid.UUID, passed []uuid.UUID) []string {
	seen := map[uuid.UUID]bool{promoted: true}
	out := []string{promoted.String()}
	for _, id := range passed {
		if !seen[id] {
			seen[id] = true
			out = append(out, id.String())
		}
	}
	return out
}

// watchMergeQueueGuard is the merge-queue arm's in-transaction Guard.
func (s *Server) watchMergeQueueGuard(wp *watchPromotion) func(ctx context.Context, tx pgx.Tx, c mergequeue.PromoteCheck) error {
	return func(ctx context.Context, tx pgx.Tx, c mergequeue.PromoteCheck) error {
		if len(c.Invalidated) > 0 {
			ids := make([]string, 0, len(c.Invalidated))
			for _, inv := range c.Invalidated {
				ids = append(ids, inv.RunID.String())
			}
			return &watchPromotionRefusal{kind: watchRefuseInvalidatesPass, runIDs: ids}
		}
		read := s.watchPromotionReader(tx)
		passed := make([]string, 0, len(c.Passed))
		runs := make([]uuid.UUID, 0, len(c.Passed))
		for _, p := range c.Passed {
			if p.Promoted {
				if err := watchPassedPromotionStands(ctx, read, p.RunID, CategoryMergeQueuePromoted, p.EntryID.String()); err != nil {
					return err
				}
			}
			passed = append(passed, p.EntryID.String())
			runs = append(runs, p.RunID)
		}
		wp.promotedRun = c.Entry.RunID
		wp.fields = &watchActFields{SeatID: wp.seat.ID, SeatGeneration: wp.seat.Generation,
			Passed: passed, NoticeRuns: watchNoticeRuns(c.Entry.RunID, runs)}
		return nil
	}
}

// watchStageGuard is the stage arm's in-transaction Guard for stageID of
// wp.promotedRun.
func (s *Server) watchStageGuard(wp *watchPromotion, stageID uuid.UUID) func(ctx context.Context, tx pgx.Tx, passed []concurrency.PassedWaiter) error {
	return func(ctx context.Context, tx pgx.Tx, passed []concurrency.PassedWaiter) error {
		read := s.watchPromotionReader(tx)
		// L3: the held verify pass, re-checked under the group locks.
		if held, err := watchHeldVerifyPass(ctx, read, wp.promotedRun, stageID); err != nil {
			return &watchPromotionRefusal{kind: watchRefuseUnverifiable, cause: err}
		} else if held {
			return &watchPromotionRefusal{kind: watchRefuseHeldVerifyPass}
		}
		for _, pw := range passed {
			if pw.Repo != wp.seat.Repository {
				// The refusal names no foreign stage, run or repository: the
				// watch learns only that its promotion would pass another
				// repository's waiter (the rule it is refused under), as
				// watch_status withholds cross-repository host detail.
				return &watchPromotionRefusal{kind: watchRefuseCrossesRepository}
			}
		}
		ids := make([]string, 0, len(passed))
		runs := make([]uuid.UUID, 0, len(passed))
		for _, pw := range passed {
			if pw.Promoted {
				if err := watchPassedPromotionStands(ctx, read, pw.RunID, CategoryStageConcurrencyPromoted, pw.StageID.String()); err != nil {
					return err
				}
			}
			ids = append(ids, pw.StageID.String())
			runs = append(runs, pw.RunID)
		}
		wp.fields = &watchActFields{SeatID: wp.seat.ID, SeatGeneration: wp.seat.Generation,
			Passed: ids, NoticeRuns: watchNoticeRuns(wp.promotedRun, runs)}
		return nil
	}
}

// watchHeldVerifyPass is liveMergeCandidateTrigger's predicate over read: the
// stage's newest merge-candidate verify trigger not consumed by a later
// same-stage merge_candidate_verified row. A malformed newest trigger is an
// error, as there.
func watchHeldVerifyPass(ctx context.Context, read audit.ChainReader, runID, stageID uuid.UUID) (bool, error) {
	if read == nil {
		return false, errors.New("no audit reader")
	}
	newest := func(category string) (*audit.Entry, error) {
		rows, err := read.ListForRunByCategory(ctx, runID, category)
		if err != nil {
			return nil, err
		}
		var out *audit.Entry
		for _, e := range rows {
			if e.StageID != nil && *e.StageID == stageID && (out == nil || e.Sequence > out.Sequence) {
				out = e
			}
		}
		return out, nil
	}
	trig, err := newest(CategoryStageMergeCandidateVerifyTriggered)
	if err != nil || trig == nil {
		return false, err
	}
	ver, err := newest(CategoryMergeCandidateVerified)
	if err != nil {
		return false, err
	}
	if ver != nil && ver.Sequence >= trig.Sequence {
		return false, nil
	}
	var payload mergeCandidateVerifyTrigger
	if err := json.Unmarshal(trig.Payload, &payload); err != nil || !payload.populated() {
		return false, errMergeCandidateTriggerPayload
	}
	return true, nil
}

// watchStagePrecheck is the stage arm's pre-write rungs (arm step 3): the
// stage's run, bound to the seat's account and repository, and the held
// verify pass fast path. On admission it sets wp.promotedRun and returns
// true; otherwise it writes the refusal and returns false.
func (s *Server) watchStagePrecheck(w http.ResponseWriter, r *http.Request, id Identity, wp *watchPromotion, stageID uuid.UUID) bool {
	ctx := r.Context()
	seat := wp.seat
	details := map[string]any{"stage_id": stageID.String()}
	notFound := func() bool {
		s.writeError(w, r, http.StatusNotFound, "stage_not_found", "no stage with that id", details)
		s.appendWatchRefusal(r, id.Subject, &seat, seat.AccountID, "stage_not_found", details)
		return false
	}
	unverifiable := func(err error) bool {
		d := map[string]any{"stage_id": stageID.String(), internalCauseKey: err.Error()}
		s.writeError(w, r, http.StatusServiceUnavailable, "watch_promotion_unverifiable",
			"the watch promotion's guardrails could not be checked; nothing was changed. Retry shortly", d)
		s.appendWatchRefusal(r, id.Subject, &seat, seat.AccountID, "watch_promotion_unverifiable", details)
		return false
	}
	st, err := s.cfg.RunRepo.GetStage(ctx, stageID)
	if errors.Is(err, run.ErrNotFound) {
		return notFound()
	}
	if err != nil {
		return unverifiable(err)
	}
	rn, err := s.cfg.RunRepo.GetRun(ctx, st.RunID)
	if errors.Is(err, run.ErrNotFound) {
		return notFound()
	}
	if err != nil {
		return unverifiable(err)
	}
	if rn.AccountID != seat.AccountID {
		return notFound()
	}
	if rn.Repo != seat.Repository {
		s.writeError(w, r, http.StatusForbidden, "watch_repository_mismatch",
			"a watch seat may promote only stages of its own repository "+strconv.Quote(seat.Repository), details)
		return false
	}
	wp.promotedRun = st.RunID
	held, err := watchHeldVerifyPass(ctx, s.watchPromotionReader(nil), st.RunID, stageID)
	if err != nil {
		return unverifiable(err)
	}
	if held {
		s.writeError(w, r, http.StatusForbidden, "watch_promotion_not_granted",
			"the stage holds a merge-candidate verify pass (ADR-092 Q4); the watch may not promote a held verify pass", details)
		return false
	}
	return true
}

// writeWatchPromotionError maps a watch arm error to its literal refusal and
// reports whether it did. Any other error is the handler's own mapping.
func (s *Server) writeWatchPromotionError(w http.ResponseWriter, r *http.Request, id Identity, wp *watchPromotion, err error) bool {
	seat := wp.seat
	var ref *watchPromotionRefusal
	switch {
	case errors.As(err, &ref):
		switch ref.kind {
		case watchRefuseInvalidatesPass:
			s.writeError(w, r, http.StatusForbidden, "watch_promotion_invalidates_pass",
				"this promotion would invalidate an in-flight speculative verify pass (ADR-150 D4); the watch never cancels one. Nothing was changed",
				map[string]any{"invalidated_run_ids": ref.runIDs})
		case watchRefusePastPromotion:
			s.writeError(w, r, http.StatusForbidden, "watch_promotion_past_human_promotion",
				"this promotion would pass an entry or stage whose latest promotion was not an agent's, or is unrecorded; a non-agent promotion stands. Nothing was changed",
				map[string]any{"basis": ref.basis, "passed": ref.passed})
		case watchRefuseCrossesRepository:
			s.writeError(w, r, http.StatusForbidden, "watch_promotion_crosses_repository",
				"this promotion would pass a waiter of another repository; the watch may reorder only its own repository's work. Nothing was changed",
				nil)
		case watchRefuseHeldVerifyPass:
			s.writeError(w, r, http.StatusForbidden, "watch_promotion_not_granted",
				"the stage holds a merge-candidate verify pass (ADR-092 Q4); the watch may not promote a held verify pass", nil)
		default:
			cause := "unknown"
			if ref.cause != nil {
				cause = ref.cause.Error()
			}
			s.writeError(w, r, http.StatusServiceUnavailable, "watch_promotion_unverifiable",
				"the watch promotion's guardrails could not be checked; nothing was changed. Retry shortly",
				map[string]any{internalCauseKey: cause})
			s.appendWatchRefusal(r, id.Subject, &seat, seat.AccountID, "watch_promotion_unverifiable", nil)
		}
		return true
	case errors.Is(err, errWatchPromotionSeatRetired):
		s.writeError(w, r, http.StatusUnauthorized, "watch_seat_retired",
			"this watch seat retired before the promotion committed; nothing was changed. The captain may attach a new seat", nil)
		s.appendWatchRefusal(r, id.Subject, &seat, seat.AccountID, "watch_seat_retired", nil)
		return true
	case errors.Is(err, errWatchPromotionUnavailable):
		s.writeError(w, r, http.StatusServiceUnavailable, "watch_seat_unverifiable",
			"the watch seat cannot be verified: the watch seat store is not configured; nothing was changed", nil)
		s.appendWatchRefusal(r, id.Subject, &seat, seat.AccountID, "watch_seat_unverifiable", nil)
		return true
	}
	return false
}

// watchWithholdPromoteCounts withholds, for a watch caller on a host-scoped
// binding group, the cross-repository counts of a stage promote response
// (approval condition T3): limit, old_position, new_position and holders[].
func watchWithholdPromoteCounts(resp *promoteQueuedStageResponse) {
	if !watchHostScopedGroup(resp.Group, "") {
		return
	}
	resp.Limit, resp.OldPosition, resp.NewPosition = 0, 0, 0
	resp.Holders = []concurrencyHolder{}
}
