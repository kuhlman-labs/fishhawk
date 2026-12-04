package server

// run_dispatch_hold_watch_sweep.go is the TRAFFIC-INDEPENDENT sweep of
// watch-protected dispatch holds (E116.5 / #5714 R6): with no client reading
// a held run, a lapsed episode is still released, a lost supersede release is
// still repaired, a pending notice is still delivered and a crossed delay
// multiple is still escalated.
//
// Each tick enumerates EVERY run_dispatch_hold_set row (ListAll, Limit 0, no
// account filter: the system reader shape of the cost and alert scans), with
// no time window, and keeps every run with a watch-protected row, TERMINAL
// RUNS INCLUDED. It also lists every run_dispatch_hold_cleared and
// run_dispatch_hold_renewed row, for the cache key only. For each such run it calls the shared write-capable evaluator
// (evaluateOwnUntilMerged), then deliverHoldNotices; then evaluateWatchHoldDelay
// once per distinct (account, delay key).
//
// The settled cache (#5714 condition Q1). A run is skipped only while the
// cache holds its NEWEST HOLD-ROW SEQUENCE across the set, cleared and
// renewed categories AND the cache entry's deadline has not passed. So any
// new set, clear or renewal on the run unsettles it, and the notices that act
// owes are delivered by the next tick with no other trigger (#5714 f886e33e).
// The deadline is the earliest time-dependent event still ahead: the active
// episode's effective expiry, or (per key) the next delay multiple's projected
// crossing, the anchor's settle or a claim lease. A run is never settled while
// its active episode carries until_merged, while ANY supersede on its chain
// still owes its release (not only the latest set's), or while it owes ANY
// notice DUE now: one never claimed, a claim with no outcome, or a failed
// outcome under holdNoticeMaxAttempts past its retry backoff
// (holdNoticesOwed). A failed notice still INSIDE its backoff keeps the run
// owed but makes the backoff's end a deadline: the run is cached only until
// then, so it is re-evaluated when the next attempt is due and never before
// (#5714 concern 0a59b183). The owed checks read the
// chain AFTER delivery, so an act committed between delivery's read and the
// sweep's own read keeps the run unsettled (#5714 da0b0c67). Projected
// crossings assume every open episode keeps running, so a clear or an expiry
// only makes the real crossing later: re-evaluating early is harmless, late is
// impossible. The cache is local to the sweep goroutine; nothing else reads
// it.

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
)

// WatchHoldSweepInterval is the watch-hold sweep's tick (serve.go).
const WatchHoldSweepInterval = 60 * time.Second

// holdSweepEvaluate is the per-run write-capable evaluation the sweep runs: the
// shared evaluator that commits a due expiry, until_merged or supersede-repair
// release. A var ONLY so a test can count calls.
var holdSweepEvaluate = func(s *Server, ctx context.Context, runID uuid.UUID) (*runDispatchHoldPayload, error) {
	return s.evaluateOwnUntilMerged(ctx, runID, true)
}

// holdSweepAfterDeliver is a test-only hook run between a run's notice
// delivery and the sweep's own chain read, so a test can commit an act in
// that window.
var holdSweepAfterDeliver func(ctx context.Context, runID uuid.UUID)

// holdSweepSettled is one cache entry: the newest sequence it was settled at
// (for a run, across its set, cleared and renewed rows; for a key, its newest
// set) and the deadline past which it must be re-evaluated (zero = none).
type holdSweepSettled struct {
	newest int64
	until  time.Time
}

// holdSweepState is the sweep goroutine's cache.
type holdSweepState struct {
	runs map[uuid.UUID]holdSweepSettled
	keys map[holdSweepKey]holdSweepSettled
}

// holdSweepKey is one (account, delay key).
type holdSweepKey struct {
	account  string
	delayKey string
}

func newHoldSweepState() *holdSweepState {
	return &holdSweepState{runs: map[uuid.UUID]holdSweepSettled{}, keys: map[holdSweepKey]holdSweepSettled{}}
}

// holdSweepFresh reports whether c is settled at newest and now.
func holdSweepFresh(c holdSweepSettled, ok bool, newest int64, now time.Time) bool {
	return ok && c.newest == newest && (c.until.IsZero() || now.Before(c.until))
}

// holdSweepTick is one tick's counts (logging and tests).
type holdSweepTick struct {
	RunsEvaluated int
	RunsSkipped   int
	KeysEvaluated int
	KeysSkipped   int
}

// StartWatchHoldSweep starts the watch-hold sweep on its own goroutine and
// returns. It joins bgHoldNotices BEFORE the goroutine starts, so a
// Server.Shutdown that follows at once still drains the sweep: an Add from a
// zero counter inside the goroutine would race Shutdown's Wait.
func (s *Server) StartWatchHoldSweep(ctx context.Context, interval time.Duration) {
	s.bgHoldNotices.Add(1)
	go func() {
		defer s.bgHoldNotices.Done()
		s.runWatchHoldSweep(ctx, interval)
	}()
}

// runWatchHoldSweep sweeps once at boot and then on every interval tick,
// returning when ctx is cancelled. StartWatchHoldSweep owns its
// bgHoldNotices registration.
func (s *Server) runWatchHoldSweep(ctx context.Context, interval time.Duration) {
	st := newHoldSweepState()
	s.sweepWatchHolds(ctx, st)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.sweepWatchHolds(ctx, st)
		}
	}
}

// holdSweepRun is one run's view from the listing: newest is its newest set,
// cleared or renewed sequence.
type holdSweepRun struct {
	account string
	newest  int64
}

// holdSweepKeyCategories are the hold-row categories whose newest sequence
// keys a run's cache entry, after the set listing.
var holdSweepKeyCategories = []string{CategoryRunDispatchHoldCleared, CategoryRunDispatchHoldRenewed}

// sweepWatchHolds runs one tick. Every error is logged and the tick continues.
func (s *Server) sweepWatchHolds(ctx context.Context, st *holdSweepState) holdSweepTick {
	var tick holdSweepTick
	if s.cfg.AuditRepo == nil {
		return tick
	}
	category := CategoryRunDispatchHoldSet
	rows, err := s.cfg.AuditRepo.ListAll(ctx, audit.ListAllParams{Category: &category, Limit: 0})
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "dispatch hold sweep: set-row listing failed; tick skipped",
			slog.String("error", err.Error()))
		return tick
	}
	runs := map[uuid.UUID]*holdSweepRun{}
	protected := map[uuid.UUID]bool{}
	keyNewest := map[holdSweepKey]int64{}
	for _, e := range rows {
		if e == nil || e.RunID == nil || e.Category != CategoryRunDispatchHoldSet {
			continue
		}
		account := ""
		if e.AccountID != nil {
			account = e.AccountID.String()
		}
		r := runs[*e.RunID]
		if r == nil {
			r = &holdSweepRun{account: account}
			runs[*e.RunID] = r
		}
		if e.Sequence > r.newest {
			r.newest = e.Sequence
		}
		if watchProtectedEpisode(e) {
			protected[*e.RunID] = true
		}
		if setter := setterOf(e); setter.Kind == dispatchHoldSetterWatch && setter.DelayKey != "" {
			k := holdSweepKey{account: account, delayKey: setter.DelayKey}
			if e.Sequence > keyNewest[k] {
				keyNewest[k] = e.Sequence
			}
		}
	}
	// A clear or renewal moves its run's key: a cached run is unsettled by any
	// later act on it, not only by a new set.
	for _, category := range holdSweepKeyCategories {
		category := category
		acts, err := s.cfg.AuditRepo.ListAll(ctx, audit.ListAllParams{Category: &category, Limit: 0})
		if err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "dispatch hold sweep: act-row listing failed; tick skipped",
				slog.String("category", category), slog.String("error", err.Error()))
			return tick
		}
		for _, e := range acts {
			if e == nil || e.RunID == nil || e.Category != category {
				continue
			}
			if r := runs[*e.RunID]; r != nil && e.Sequence > r.newest {
				r.newest = e.Sequence
			}
		}
	}
	now := s.nowFunc().UTC()
	for runID := range protected {
		r := runs[runID]
		c, ok := st.runs[runID]
		if holdSweepFresh(c, ok, r.newest, now) {
			tick.RunsSkipped++
			continue
		}
		tick.RunsEvaluated++
		settled, until := s.sweepWatchHoldRun(ctx, runID, now)
		if settled {
			st.runs[runID] = holdSweepSettled{newest: r.newest, until: until}
		} else {
			delete(st.runs, runID)
		}
	}
	for k, newest := range keyNewest {
		c, ok := st.keys[k]
		if holdSweepFresh(c, ok, newest, now) {
			tick.KeysSkipped++
			continue
		}
		tick.KeysEvaluated++
		rep, err := s.evaluateWatchHoldDelay(ctx, k.account, k.delayKey)
		if err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "dispatch hold sweep: delay evaluation failed; retried next tick",
				slog.String("delay_key", k.delayKey), slog.String("error", err.Error()))
			delete(st.keys, k)
			continue
		}
		if !rep.NextDeadline.IsZero() && !now.Before(rep.NextDeadline) {
			delete(st.keys, k) // due now (a failed send): never settled
			continue
		}
		st.keys[k] = holdSweepSettled{newest: newest, until: rep.NextDeadline}
	}
	return tick
}

// sweepWatchHoldRun evaluates one run and reports whether it is settled, and
// until when. Not settled: an evaluation or read failed, a release or a
// supersede repair is still owed, the active episode waits on until_merged (no
// knowable deadline), or any notice is owed. The owed checks re-read the
// chain and the notice rows AFTER delivery and fold them in, so an act
// committed after delivery's own read is never settled over.
func (s *Server) sweepWatchHoldRun(ctx context.Context, runID uuid.UUID, now time.Time) (bool, time.Time) {
	warn := func(msg string, err error) {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, msg, slog.String("run_id", runID.String()), slog.String("error", err.Error()))
	}
	if _, err := holdSweepEvaluate(s, ctx, runID); err != nil {
		warn("dispatch hold sweep: run evaluation failed; retried next tick", err)
		return false, time.Time{}
	}
	rep, err := s.deliverHoldNotices(ctx, runID)
	if err != nil {
		warn("dispatch hold sweep: notice delivery failed; retried next tick", err)
		return false, time.Time{}
	}
	if rep.Outstanding > 0 && !rep.NextDue.After(now) {
		return false, time.Time{} // an owed notice due now: never settled
	}
	if hook := holdSweepAfterDeliver; hook != nil {
		hook(ctx, runID)
	}
	until := time.Time{}
	read := s.cfg.AuditRepo
	sets, err := read.ListForRunByCategory(ctx, runID, CategoryRunDispatchHoldSet)
	if err != nil {
		warn("dispatch hold sweep: set read failed", err)
		return false, time.Time{}
	}
	clears, err := read.ListForRunByCategory(ctx, runID, CategoryRunDispatchHoldCleared)
	if err != nil {
		warn("dispatch hold sweep: cleared read failed", err)
		return false, time.Time{}
	}
	renewals, err := read.ListForRunByCategory(ctx, runID, CategoryRunDispatchHoldRenewed)
	if err != nil {
		warn("dispatch hold sweep: renewed read failed", err)
		return false, time.Time{}
	}
	notices, err := read.ListForRunByCategory(ctx, runID, CategoryRunDispatchHoldNotice)
	if err != nil {
		warn("dispatch hold sweep: notice read failed", err)
		return false, time.Time{}
	}
	// An act committed after delivery's read (a clear, a renewal) owes notices
	// delivery never saw. An owed notice due now (never claimed, in flight
	// elsewhere, past its backoff) is never settled; one inside a failed
	// attempt's retry backoff caps the cache at the backoff's end.
	if owed, due := holdNoticesOwed(sets, clears, renewals, notices, now); owed {
		if !due.After(now) {
			return false, time.Time{}
		}
		until = holdDelayEarlier(until, due)
	}
	// EVERY supersede whose release is missing owes a repair, whichever set
	// is latest.
	if len(holdSupersedeReleasesOwed(sets, clears)) > 0 {
		return false, time.Time{}
	}
	// The latest set, read WITHOUT the lapse derivation: a lapsed episode with
	// no committed release still owes one.
	if active := latestBySequence(sets); active != nil && !holdSweepEnded(active, clears) {
		var p runDispatchHoldAuditPayload
		if decodeHoldPayload(active, &p) && len(p.UntilMerged) > 0 {
			return false, time.Time{}
		}
		if exp, ok := effectiveExpiry(active, renewals); ok {
			if !now.Before(exp) {
				return false, time.Time{} // lapsed with no release yet
			}
			until = holdDelayEarlier(until, exp)
		}
	}
	return true, until
}

// holdSweepEnded reports whether a cleared row ends set: one stamped for it, or
// a legacy (unstamped) clear newer than it.
func holdSweepEnded(set *audit.Entry, clears []*audit.Entry) bool {
	for _, c := range clears {
		var p runDispatchHoldAuditPayload
		if c == nil || !decodeHoldPayload(c, &p) {
			continue
		}
		if p.ClearsSetSequence == set.Sequence || (p.ClearsSetSequence == 0 && c.Sequence > set.Sequence) {
			return true
		}
	}
	return false
}
