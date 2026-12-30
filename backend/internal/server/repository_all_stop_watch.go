package server

// Watch all-stop handlers (ADR-151 D2(b)/D5). See watchseat.Routes for
// availability. The watch act deadline includes prechecks and seat waits.
// An error during commit leaves the outcome unconfirmed. Read status before
// deciding whether to repeat the act.
//
//   - allStopVerbGuard admits a watch seat holding all_stop (partition = the
//     seat's account); handleGetAllStop admits the same seat for the read.
//   - watchAllStopRepoBound: the repository named by the request must be the
//     seat's own, before any read or write (403 watch_repository_mismatch).
//   - ENGAGE: allstop.CheckWatchExpiry runs before any read or write against
//     the server's bound (Config.WatchAllStopMaxExpiry); a missing or too-far
//     expires_at is REFUSED, never clamped (Captain D23 A). Then the act runs
//     under WatchSeatRepo.WithLiveSeat, on the seat's transaction
//     (ApplyParams.Tx), with the decision-point notice audience computed under
//     the all-stop record lock (ApplyParams.InLock = watchAllStopAudienceTx).
//   - RELEASE: only a stop this seat's grant generation engaged
//     (allstop.WatchOwns): a fast pre-check answers 403
//     watch_all_stop_not_owned before the seat transaction; allstop.Release
//     re-checks ownership and state under the record lock. Check applicable
//     leases only under the ordered locks before
//     scanning the audience. Only the locked decision authorizes release.
//   - After COMMIT, startWatchActNoticeDelivery notifies every audience run
//     (detached; the sweep is the backstop).
//
// REFUSAL ROWS: every refusal a watch request receives makes exactly ONE
// watch_action_refused append ATTEMPT. A 403 is recorded by writeError's
// hook (recordWatchRefusal); every other status >= 400 by
// watchAllStopRefusalWriter.record, which skips 403. The arm makes no other
// appendWatchRefusal call, so nothing double-counts. The row persists
// whenever the audit store accepts it; a nil AuditRepo, and the H2
// RLS-enforced-role case (#6191: a tenanted row the audit WITH CHECK
// refuses), are logged only. A human caller never gets the writer.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/allstop"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// CharterLeaseReader reports active leases for the exact repo. A tenant
// stop includes that account and NULL. A NULL stop includes every partition.
// Active must return an error unless it can see the entire applicable set,
// even if the visible subset is empty. The transaction is required.
//
// The deciding read must use a fresh statement on the supplied READ COMMITTED
// savepoint after allstop.LockRecord, without changing the audience's view,
// taking a captain lock or publishing a lease. ADR-101 activation and
// reactivation must fence the captain first, then take LockRecord for the
// lease partition before publication and hold both through outer commit.
type CharterLeaseReader interface {
	Active(ctx context.Context, tx pgx.Tx, partition *uuid.UUID, repo string) (bool, error)
}

// One caller-capped budget through WithLiveSeat, its callback and commit.
// The 15s acquisition, 12s hold and 10s scan limits yield to this deadline.
// Both savepoint rollbacks share 5s beyond it. A refusal gets 1s more.
var watchAllStopActTimeout = 23 * time.Second
var watchAllStopHold = allstop.WatchRecordHold

const (
	watchAllStopRefusalTimeout    = time.Second
	watchAllStopPostCommitTimeout = time.Second
)

func watchAllStopMutation(r *http.Request) bool {
	return r.Method == http.MethodPost &&
		(r.URL.Path == "/v0/all-stop/engage" || r.URL.Path == "/v0/all-stop/release")
}

func watchAllStopDeadline(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if watchAllStopMutation(r) &&
			watchseat.IsSubject(IdentityFrom(r.Context()).Subject) {
			ctx, cancel := context.WithTimeout(r.Context(), watchAllStopActTimeout)
			defer cancel()
			// Context cancellation alone cannot interrupt a blocked body read.
			deadline, _ := ctx.Deadline()
			_ = http.NewResponseController(w).SetReadDeadline(deadline)
			r = r.WithContext(ctx)
		}
		next.ServeHTTP(w, r)
	})
}

// watchAllStopSetting names the server setting that bounds a watch engage's
// expires_at, as both the env var and the flag (constraint 10).
const watchAllStopSetting = "FISHHAWKD_WATCH_ALL_STOP_MAX_EXPIRY (--watch-all-stop-max-expiry)"

// watchAllStopRefusalFallbackCode is the code a watch_action_refused row
// carries when the refusal body is not a writeError envelope (no decodable
// error.code): the row is still written, exactly once.
const watchAllStopRefusalFallbackCode = "unclassified_refusal"

// watchAllStopRefusalBodyLimit bounds the refusal body the writer keeps to
// read the code from. A longer envelope (a validation message that echoes a
// long unknown field name) is cut here; refusalEnvelopeCode still reads its
// code, because errorBody marshals code before message and details.
const watchAllStopRefusalBodyLimit = 16 << 10

// errWatchAllStopSeatRetired: the seat retired (or vanished) before the act
// committed; nothing was recorded (401 watch_seat_retired).
var errWatchAllStopSeatRetired = errors.New("watch all stop: the watch seat retired before the act committed")

// errWatchAllStopSeatStoreMissing: no seat store is wired, so the seat's
// liveness cannot be locked (503 watch_seat_unverifiable).
var errWatchAllStopSeatStoreMissing = errors.New("watch all stop: the watch seat store is not configured")

// Seams. Tests substitute them; they must not run in parallel when they do.
var (
	// watchAllStopAudience is the decision-point audience the verbs run as
	// ApplyParams.InLock (repository_all_stop_watch_audience.go).
	watchAllStopAudience = watchAllStopAudienceTx

	// watchAllStopBeforeCommit is a test-only hook run after the arm
	// admitted the caller and before WithLiveSeat (a test retires the seat
	// there).
	watchAllStopBeforeCommit func(ctx context.Context, seat watchseat.Seat)

	// watchAllStopInSeatTx is a test-only hook run inside WithLiveSeat's
	// transaction, before Apply. A non-nil error rolls the act back.
	watchAllStopInSeatTx func(ctx context.Context, live watchseat.Seat) error
)

// watchAllStopMaxExpiry resolves Config.WatchAllStopMaxExpiry: zero is
// allstop.DefaultWatchMaxExpiry; any other value is returned as configured,
// so a negative bound reaches allstop.CheckWatchExpiry and is refused there
// (500 watch_all_stop_bound_invalid).
func (s *Server) watchAllStopMaxExpiry() time.Duration {
	if s.cfg.WatchAllStopMaxExpiry == 0 {
		return allstop.DefaultWatchMaxExpiry
	}
	return s.cfg.WatchAllStopMaxExpiry
}

// allStopWatchSeat is the watch rung shared by the read and both verbs, for
// a watch subject only (watchseat.IsSubject): a watch subject with no seat on
// the context is 403 all_stop_agent_forbidden; a seat without the all_stop
// grant is 403 watch_grant_not_held. It returns the seat, or writes the
// refusal (recorded by writeError's 403 hook) and returns false.
func (s *Server) allStopWatchSeat(w http.ResponseWriter, r *http.Request) (*watchseat.Seat, bool) {
	seat, ok := watchSeatFrom(r.Context())
	if !ok {
		s.writeError(w, r, http.StatusForbidden, "all_stop_agent_forbidden",
			"an agent subject cannot read, engage or release a repository all stop without a resolved watch seat (ADR-151 D5)", nil)
		return nil, false
	}
	if !seat.Holds(watchseat.GrantAllStop) {
		s.writeError(w, r, http.StatusForbidden, "watch_grant_not_held",
			"this watch seat was not granted \""+watchseat.GrantAllStop+"\" at attach",
			map[string]any{"grant": watchseat.GrantAllStop})
		return nil, false
	}
	return &seat, true
}

// watchAllStopRepoBound refuses a request naming a repository other than the
// seat's own, before any read or write. A nil seat (a human caller) passes.
func (s *Server) watchAllStopRepoBound(w http.ResponseWriter, r *http.Request, seat *watchseat.Seat, repo string) bool {
	if seat == nil {
		return true
	}
	if repo != seat.Repository {
		s.writeError(w, r, http.StatusForbidden, "watch_repository_mismatch",
			"a watch seat may read, engage or release an all stop only on its own repository "+strconv.Quote(seat.Repository), nil)
		return false
	}
	return true
}

// watchAllStopRefusalWriter captures the status and body a watch all-stop
// request is answered with, so record can make the request's ONE
// watch_action_refused append attempt for every refusal writeError's 403
// hook does not already record: every non-403 refusal, and a 403 whose body
// is not a writeError envelope.
type watchAllStopRefusalWriter struct {
	http.ResponseWriter
	s       *Server
	r       *http.Request
	seat    watchseat.Seat
	subject string
	status  int
	body    bytes.Buffer
}

// watchAllStopRefusals wraps w for a watch caller holding seat. The caller
// defers rec.record().
func (s *Server) watchAllStopRefusals(w http.ResponseWriter, r *http.Request, seat watchseat.Seat) (http.ResponseWriter, *watchAllStopRefusalWriter) {
	rec := &watchAllStopRefusalWriter{ResponseWriter: w, s: s, r: r, seat: seat, subject: IdentityFrom(r.Context()).Subject}
	return rec, rec
}

func (rw *watchAllStopRefusalWriter) WriteHeader(status int) {
	if rw.status == 0 {
		rw.status = status
	}
	rw.ResponseWriter.WriteHeader(status)
}

func (rw *watchAllStopRefusalWriter) Write(p []byte) (int, error) {
	if rw.status == 0 {
		rw.status = http.StatusOK
	}
	if rw.status >= 400 && rw.body.Len() < watchAllStopRefusalBodyLimit {
		n := min(len(p), watchAllStopRefusalBodyLimit-rw.body.Len())
		rw.body.Write(p[:n])
	}
	return rw.ResponseWriter.Write(p)
}

// record makes the ONE watch_action_refused append attempt a refusal owes,
// unless writeError's 403 hook made it: the code read from the writeError
// envelope, or watchAllStopRefusalFallbackCode when the body carries none.
// A 403 carrying a writeError envelope is the hook's (writeError appends
// every 403 served to a watch subject); a 403 without one (a raw
// WriteHeader, an undecodable body) gets the fallback attempt here. A
// success and a request answered nothing make no attempt.
func (rw *watchAllStopRefusalWriter) record() {
	if rw.status < 400 {
		return
	}
	code := refusalEnvelopeCode(rw.body.Bytes())
	if rw.status == http.StatusForbidden && code != "" {
		return
	}
	if code == "" {
		code = watchAllStopRefusalFallbackCode
	}
	seat := rw.seat
	rw.s.appendWatchRefusal(rw.r, rw.subject, &seat, seat.AccountID, code, nil)
}

// refusalEnvelopeCode reads error.code from a writeError envelope by
// streaming its tokens, so a body cut at watchAllStopRefusalBodyLimit still
// yields the code it opened with (errorBody marshals code first). It returns
// "" for a body that is not such an envelope or whose code is cut.
func refusalEnvelopeCode(body []byte) string {
	dec := json.NewDecoder(bytes.NewReader(body))
	if !jsonOpens(dec) {
		return ""
	}
	for dec.More() {
		key, ok := jsonKey(dec)
		if !ok {
			return ""
		}
		if key != "error" {
			if !jsonSkip(dec) {
				return ""
			}
			continue
		}
		if !jsonOpens(dec) {
			return ""
		}
		for dec.More() {
			k, ok := jsonKey(dec)
			if !ok {
				return ""
			}
			if k == "code" {
				v, ok := jsonKey(dec)
				if !ok {
					return ""
				}
				return v
			}
			if !jsonSkip(dec) {
				return ""
			}
		}
		return ""
	}
	return ""
}

// jsonOpens consumes one '{'.
func jsonOpens(dec *json.Decoder) bool {
	tok, err := dec.Token()
	d, ok := tok.(json.Delim)
	return err == nil && ok && d == '{'
}

// jsonKey consumes one string token (an object key or a string value).
func jsonKey(dec *json.Decoder) (string, bool) {
	tok, err := dec.Token()
	v, ok := tok.(string)
	return v, err == nil && ok
}

// jsonSkip consumes one whole value.
func jsonSkip(dec *json.Decoder) bool {
	var skip json.RawMessage
	return dec.Decode(&skip) == nil
}

// writeWatchAllStopExpiryRefusal answers a watch engage whose expires_at
// CheckWatchExpiry refused: each message and details.setting name the env
// var AND the flag. ErrExpiryNotFuture keeps the human 400 validation_failed.
func (s *Server) writeWatchAllStopExpiryRefusal(w http.ResponseWriter, r *http.Request, err error, now time.Time) bool {
	max := s.watchAllStopMaxExpiry()
	// latest_expires_at is RFC3339Nano: the exact latest instant
	// CheckWatchExpiry admits at now. RFC3339 drops fractional seconds, so
	// under a sub-second bound the hint could read an instant already past.
	details := map[string]any{
		"field":             "expires_at",
		"setting":           watchAllStopSetting,
		"max_expiry":        max.String(),
		"latest_expires_at": now.Add(max).UTC().Format(time.RFC3339Nano),
	}
	switch {
	case errors.Is(err, allstop.ErrWatchExpiryRequired):
		s.writeError(w, r, http.StatusBadRequest, "watch_all_stop_expiry_required",
			"an officer-of-the-watch all stop needs an expires_at within the server's bound "+max.String()+
				" (FISHHAWKD_WATCH_ALL_STOP_MAX_EXPIRY / --watch-all-stop-max-expiry)", details)
	case errors.Is(err, allstop.ErrWatchExpiryTooFar):
		s.writeError(w, r, http.StatusBadRequest, "watch_all_stop_expiry_too_far",
			"expires_at is beyond the server's officer-of-the-watch all-stop bound "+max.String()+
				" (FISHHAWKD_WATCH_ALL_STOP_MAX_EXPIRY / --watch-all-stop-max-expiry); it is refused, never clamped", details)
	case errors.Is(err, allstop.ErrWatchBoundInvalid):
		s.writeWatchAllStopBoundInvalid(w, r, err)
	default:
		return false
	}
	return true
}

// writeWatchAllStopBoundInvalid is ErrWatchBoundInvalid's own answer: a
// server configuration fault, never the generic 503.
func (s *Server) writeWatchAllStopBoundInvalid(w http.ResponseWriter, r *http.Request, err error) {
	s.writeError(w, r, http.StatusInternalServerError, "watch_all_stop_bound_invalid",
		"the server's watch all-stop expiry bound (FISHHAWKD_WATCH_ALL_STOP_MAX_EXPIRY / --watch-all-stop-max-expiry) is not a positive duration: a server configuration fault, not a request error",
		map[string]any{internalCauseKey: err.Error()})
}

// watchAllStopCommit runs apply under seat's WithLiveSeat lock and returns
// what it applied. apply receives the seat transaction (nil on the memory
// seat store) and the seat as read under the lock. A retired or vanished
// seat is errWatchAllStopSeatRetired with nothing recorded.
func (s *Server) watchAllStopCommit(ctx context.Context, seat watchseat.Seat, apply func(ctx context.Context, tx pgx.Tx, live watchseat.Seat) (*allstop.Applied, error)) (*allstop.Applied, error) {
	if s.cfg.WatchSeatRepo == nil {
		return nil, errWatchAllStopSeatStoreMissing
	}
	if hook := watchAllStopBeforeCommit; hook != nil {
		hook(ctx, seat)
	}
	ctx, done := allstop.WithWatchBudget(ctx, watchAllStopHold)
	defer done()
	var applied *allstop.Applied
	err := s.cfg.WatchSeatRepo.WithLiveSeat(ctx, seat.AccountID, seat.ID, func(ctx context.Context, tx pgx.Tx, live watchseat.Seat) error {
		if hook := watchAllStopInSeatTx; hook != nil {
			if err := hook(ctx, live); err != nil {
				return err
			}
		}
		a, err := apply(ctx, tx, live)
		if err != nil {
			return err
		}
		applied = a
		return nil
	})
	if errors.Is(err, watchseat.ErrSeatRetired) || errors.Is(err, watchseat.ErrNotFound) {
		return nil, errWatchAllStopSeatRetired
	}
	if err != nil {
		return nil, err
	}
	return applied, nil
}

// watchAllStopInLock is the ApplyParams.InLock both verbs pass: the
// decision-point audience of (partition, repo), stored into aud.
func watchAllStopInLock(partition *uuid.UUID, repo string, aud *watchAudience) func(ctx context.Context, tx pgx.Tx) error {
	return func(ctx context.Context, tx pgx.Tx) error {
		a, err := watchAllStopAudience(ctx, tx, partition, repo)
		if err != nil {
			return err
		}
		*aud = a
		return nil
	}
}

// watchAllStopEngage is the watch arm of POST /v0/all-stop/engage, after the
// guard, the body and the repository shape: binding, expiry bound, then the
// act under the seat lock with the decision-point audience.
func (s *Server) watchAllStopEngage(w http.ResponseWriter, r *http.Request, seat watchseat.Seat, partition *uuid.UUID, req allStopEngageRequest) {
	if !s.watchAllStopRepoBound(w, r, &seat, req.Repo) {
		return
	}
	now := s.nowFunc().UTC()
	max := s.watchAllStopMaxExpiry()
	if err := allstop.CheckWatchExpiry(req.ExpiresAt, now, max); err != nil {
		s.writeAllStopVerbError(w, r, req.Repo, allStopActEngage, err, "", nil)
		return
	}
	if !s.allStopStoreForAct(w, r, req.Repo, allStopActEngage) {
		return
	}
	ctx := r.Context()
	id := IdentityFrom(ctx)
	kind := actorKindForSubject(id.Subject)
	applied, err := s.watchAllStopCommit(ctx, seat, func(ctx context.Context, tx pgx.Tx, live watchseat.Seat) (*allstop.Applied, error) {
		owner := allstop.WatchOwner{SeatID: live.ID, Generation: live.Generation}
		var aud watchAudience
		return s.cfg.AllStopStore.Apply(ctx, allstop.ApplyParams{
			Partition: partition, Repo: req.Repo, Actor: id.Subject, ActorKind: kind, Timestamp: now,
			Tx: tx, InLock: watchAllStopInLock(partition, req.Repo, &aud),
		}, func(st allstop.State) (allstop.Event, error) {
			return allstop.Engage(st, allstop.EngageInput{
				Repo: req.Repo, Actor: id.Subject, ActorKind: string(kind), Agent: true,
				Partition: partition, Reason: req.Reason, ExpiresAt: req.ExpiresAt, Now: now,
				Watch: &owner, WatchMaxExpiry: max, NoticeRuns: aud.Runs,
			})
		})
	})
	if err != nil {
		s.writeAllStopVerbError(w, r, req.Repo, allStopActEngage, err, "", nil)
		return
	}
	s.startWatchActNoticeDelivery(ctx, applied.Entry)
	stop := allstop.Stop{
		StopID: applied.Event.StopID, Repo: req.Repo, Partition: partition, Reason: applied.Event.Reason,
		OwnerSubject: applied.Event.OwnerSubject, OwnerKind: applied.Event.OwnerKind, EngagedAt: now,
		ExpiresAt: applied.Event.ExpiresAt, OwnerSeatID: applied.Event.SeatID, OwnerSeatGeneration: applied.Event.SeatGeneration,
	}
	for _, st := range applied.State.Engaged {
		if st.StopID == applied.Event.StopID {
			stop = st
		}
	}
	s.writeAllStopEngaged(w, r, id, req.Repo, stop, applied)
}

// A transaction snapshot established by the seat read can predate a lease
// publication that won the record lock. Verify isolation, never change it.
func checkLockedCharterLease(ctx context.Context, reader CharterLeaseReader, tx pgx.Tx, partition *uuid.UUID, repo string) error {
	if tx == nil {
		return fmt.Errorf("%w: missing savepoint", errCharterLeaseUnverifiable)
	}
	var isolation string
	if err := tx.QueryRow(ctx, "SHOW transaction_isolation").Scan(&isolation); err != nil {
		return fmt.Errorf("%w: read isolation: %v", errCharterLeaseUnverifiable, err)
	}
	if isolation != string(pgx.ReadCommitted) {
		return fmt.Errorf("%w: unexpected isolation %q", errCharterLeaseUnverifiable, isolation)
	}
	// The stop fold also needs a fresh snapshot without a reader.
	if reader == nil {
		return nil
	}
	active, err := reader.Active(ctx, tx, partition, repo)
	if err != nil {
		return fmt.Errorf("%w: %v", errCharterLeaseUnverifiable, err)
	}
	if active {
		return errWatchAllStopCharterLease
	}
	return nil
}

// watchAllStopRelease is the watch arm of POST /v0/all-stop/release after
// the target stop was resolved among the stops binding the seat's partition:
// the fast ownership pre-check, then the act under the seat lock, where
// allstop.Release re-checks ownership and state on the fold read under the
// record lock.
func (s *Server) watchAllStopRelease(w http.ResponseWriter, r *http.Request, seat watchseat.Seat, partition *uuid.UUID, req allStopReleaseRequest, target allstop.Stop) {
	ctx := r.Context()
	id := IdentityFrom(ctx)
	if !allstop.WatchOwns(target, id.Subject, partition, allstop.WatchOwner{SeatID: seat.ID, Generation: seat.Generation}) {
		s.writeAllStopVerbError(w, r, req.Repo, allStopActRelease, allstop.ErrWatchStopNotOwned, "", &target)
		return
	}
	reader := s.cfg.CharterLeases
	kind := actorKindForSubject(id.Subject)
	applied, err := s.watchAllStopCommit(ctx, seat, func(ctx context.Context, tx pgx.Tx, live watchseat.Seat) (*allstop.Applied, error) {
		if reader != nil && tx == nil {
			return nil, fmt.Errorf("%w: missing seat transaction", errCharterLeaseUnverifiable)
		}
		owner := allstop.WatchOwner{SeatID: live.ID, Generation: live.Generation}
		var aud watchAudience
		audience := watchAllStopInLock(target.Partition, req.Repo, &aud)
		in := allstop.ReleaseInput{
			Repo: req.Repo, StopID: req.StopID, Actor: id.Subject, ActorKind: string(kind), Agent: true,
			Partition: partition, Acknowledgment: req.Acknowledgment, Watch: &owner,
		}
		return s.cfg.AllStopStore.Apply(ctx, allstop.ApplyParams{
			Partition: target.Partition, Repo: req.Repo, Actor: id.Subject, ActorKind: kind, Timestamp: s.nowFunc().UTC(),
			Tx: tx, OrderWithCharter: true,
			CheckLocked: func(st allstop.State) error {
				_, err := allstop.Release(st, in)
				return err
			},
			InLock: func(ctx context.Context, sp pgx.Tx) error {
				if reader != nil || sp != nil {
					if err := checkLockedCharterLease(ctx, reader, sp, target.Partition, req.Repo); err != nil {
						return err
					}
				}
				return audience(ctx, sp)
			},
		}, func(st allstop.State) (allstop.Event, error) {
			in.NoticeRuns = aud.Runs
			return allstop.Release(st, in)
		})
	})
	if err != nil {
		s.writeAllStopVerbError(w, r, req.Repo, allStopActRelease, err, "", &target)
		return
	}
	resume, cancel := context.WithTimeout(context.WithoutCancel(ctx), watchAllStopPostCommitTimeout)
	defer cancel()
	resumed := s.resumeMergeQueueAfterAllStopRelease(resume, req.Repo)
	s.startWatchActNoticeDelivery(ctx, applied.Entry)
	s.writeAllStopReleased(w, r, id, req.Repo, target, applied, resumed)
}
