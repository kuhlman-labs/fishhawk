package server

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// Absolute monotonic cutoffs let a fast scan donate time to the row and a
// fast row donate time to delivery. Capture start on handler entry and hook
// only once the event is stored and the ordinary stage and page work is done.
type watchClearanceWindow struct {
	readEnd, rowEnd, finish time.Time
}

func watchClearanceWindowFor(start, hook time.Time) watchClearanceWindow {
	finish := start.Add(23 * time.Second)
	if floor := hook.Add(4500 * time.Millisecond); floor.After(finish) {
		finish = floor
	}
	return watchClearanceWindow{
		readEnd: finish.Add(-2400 * time.Millisecond),
		rowEnd:  finish.Add(-1200 * time.Millisecond),
		finish:  finish,
	}
}

// Only stored events survive a disconnect. Use a fresh child for each phase,
// with rowEnd for persistence and finish for the notice.
func watchClearanceContext(parent context.Context, end time.Time) (context.Context, context.CancelFunc) {
	return context.WithDeadline(context.WithoutCancel(parent), end)
}

// A store can return success after the deadline, even before the timer fires.
func watchClearanceExpired(ctx context.Context) bool {
	end, bounded := ctx.Deadline()
	return ctx.Err() != nil || (bounded && !time.Now().Before(end))
}

func (s *Server) watchClearanceWired() bool {
	return s.cfg.RunRepo != nil && s.cfg.WatchSeatRepo != nil && s.watchCaptainRead != nil
}

// The sweep already has a run. Its answer affects only listing time and
// never establishes the identity for a later stored event.
func (s *Server) watchClearanceSweepSeat(parent context.Context, subject *run.Run) bool {
	if !s.watchClearanceWired() {
		return false
	}
	ctx, cancel := context.WithTimeout(parent, 200*time.Millisecond)
	defer cancel()
	return s.watchClearanceSeat(ctx, subject.AccountID, subject.Repo) != nil
}

// Unlike watchLiveSeat this probe neither writes HTTP errors nor retires a
// stale seat. Only the empty account denotes the untenanted partition.
func (s *Server) watchClearanceSeat(ctx context.Context, accountID, repo string) *watchseat.Seat {
	account := parseAccountUUID(accountID)
	if (accountID != "" && account == nil) || watchseat.ValidateRepository(repo) != nil || watchClearanceExpired(ctx) {
		return nil
	}
	seat, err := s.cfg.WatchSeatRepo.GetLive(ctx, accountID, repo)
	if err != nil || !seat.Live() || seat.ID == "" || seat.Generation < 1 ||
		seat.AccountID != accountID || seat.Repository != repo || watchClearanceExpired(ctx) {
		return nil
	}
	rec, err := s.watchCaptainRead(ctx, account, repo)
	if err != nil || !watchCaptainCurrent(seat, rec) || watchClearanceExpired(ctx) {
		return nil
	}
	return &seat
}

type watchClearanceCheck struct {
	subject  *run.Run
	seat     watchseat.Seat
	decision watchClearanceDecision
}

func (s *Server) watchClearanceProbe(ctx context.Context, id uuid.UUID) *watchClearanceCheck {
	if !s.watchClearanceWired() || watchClearanceExpired(ctx) {
		return nil
	}
	subject, err := s.cfg.RunRepo.GetRun(ctx, id)
	if err != nil || subject == nil || subject.ID != id {
		return nil
	}
	seat := s.watchClearanceSeat(ctx, subject.AccountID, subject.Repo)
	if seat == nil {
		return nil
	}
	return &watchClearanceCheck{subject: subject, seat: *seat}
}

// watchClearanceRead shares readEnd across the probe, scope, peer scan and
// lineage preparation. A nil result authorizes neither a row nor a notice.
// Confirmation can use the remaining read time and 100 ms of the
// row's 200 ms slack. A late probe cannot restart that clock.
func (s *Server) watchClearanceRead(parent context.Context, w watchClearanceWindow, id uuid.UUID,
	scan func(context.Context, *run.Run, watchseat.Seat) watchClearanceDecision,
) *watchClearanceCheck {
	ctx, cancel := watchClearanceContext(parent, w.readEnd)
	defer cancel()
	check := s.watchClearanceProbe(ctx, id)
	if check != nil {
		check.decision = scan(ctx, check.subject, check.seat)
	}
	expired := watchClearanceExpired(ctx)
	confirm, stop := watchClearanceContext(parent, w.readEnd.Add(100*time.Millisecond))
	defer stop()
	if check == nil {
		if !expired {
			return nil
		}
		// No trusted identity survived the first probe. Confirm from
		// scratch once, solely to report the timeout.
		check = s.watchClearanceProbe(confirm, id)
		if check == nil {
			return nil
		}
	} else {
		seat := check.seat
		live := s.watchClearanceSeat(confirm, seat.AccountID, seat.Repository)
		if live == nil || live.ID != seat.ID || live.Generation != seat.Generation ||
			live.CaptainSubject != seat.CaptainSubject || live.CaptainSequence != seat.CaptainSequence {
			return nil
		}
	}
	if expired {
		check.decision = watchClearanceAdvisory(watchClearanceDecision{
			Outcome:  watchClearanceOutcomeUnknown,
			Evidence: []string{watchClearanceEvidenceCheckTimeout},
		})
	}
	return check
}
