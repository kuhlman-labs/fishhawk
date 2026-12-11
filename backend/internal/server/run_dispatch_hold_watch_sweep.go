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
// run_dispatch_hold_renewed row, for the cache key only. A tick is then
// DISCOVERY, EXECUTE and SETTLE (the shared fair scheduler,
// notice_obligation.go, #6184):
//
//   - DISCOVERY evaluates each unsettled protected run, NEWEST first, with the
//     shared write-capable evaluator (evaluateOwnUntilMerged) under a
//     sweep-owned context (withHoldNoticeSweepOwned): a release it commits
//     spawns no detached delivery, so the release's notices are this tick's
//     candidates. It then collects every owed notice obligation
//     (holdNoticeCandidates): FRESH when never claimed (no grace: the first
//     tick after its act), RETRY when claimed or parked and due.
//   - EXECUTE: scheduleNotices and a noticeTick created after discovery
//     share the tick between the classes (noticeTickFreshShare,
//     noticeTickRetryShare, noticeTickBudget, noticeTickWallBudget); every
//     claim attempt spends one unit. A failed pre-read or a claim-append
//     failure parks the obligation (parkFailure, keyed by holdNoticeKey), so
//     a slow read stops spending a fresh slot every tick; lease_short parks
//     it until its retry_at. A parked obligation is a retry once due, never
//     fresh.
//   - SETTLE re-reads each evaluated run (below), then evaluateWatchHoldDelay
//     runs once per distinct (account, delay key).
//
// FAIRNESS BOUND (approval condition C3). With instantaneous claim failures
// (the tests), a tick starts min(F, share + spill) fresh attempts: 250 older
// obligations whose claim append fails and one newer healthy one give 200
// fresh attempts in tick 1 (fresh share 100 + the unused retry share 100: 200
// parked, 50 older and the newer deferred, nothing sent). In tick 2, one
// interval (60 s) later, the 200 are retries due after the 30 s park step:
// the 51 fresh fit the fresh share, the due retries take the other 149 slots
// (100 + the 49 the fresh class leaves unused), and the newer is sent on tick
// 2, not earlier. A fresh obligation with F ahead is attempted within
// ceil((F+1)/k_f) completed ticks, k_f >= noticeTickFreshShare while retries
// are due. ASSUMPTION, not tested: when one claim attempt takes latency L, a
// tick starts about 45 s / L attempts after its unconditional first per
// class, so k_f is about max(1, 45 s / (2 L)) and the bound in ticks grows
// with L. A pre-read that fails (or times out) parks its obligation like a
// failed claim, so a slow obligation spends at most one slot per park step.
//
// The settled cache (#5714 condition Q1). A run is skipped only while the
// cache holds its NEWEST HOLD-ROW SEQUENCE across the set, cleared and
// renewed categories AND the cache entry's deadline has not passed. So any
// new set, clear or renewal on the run unsettles it, and the notices that act
// owes are delivered by the next tick with no other trigger (#5714 f886e33e).
// The deadline is the earliest time-dependent event still ahead: the active
// episode's effective expiry, an owed notice's retryAt or park due, or (per
// key) the next delay multiple's projected crossing, the anchor's settle or a
// claim lease. A run is never settled while its active episode carries
// until_merged, while ANY supersede on its chain still owes its release (not
// only the latest set's), or while it owes ANY notice DUE now: one never
// claimed (including one the tick's budget deferred), or one past its retryAt
// and not parked (holdNoticesOwedParked). An owed notice inside its backoff,
// lease or park makes that end a deadline: the run is cached only until then
// (#5714 concern 0a59b183). A park entry counts only while no newer row of
// its obligation has been read: when the settle read returns one, its wakeAt
// decides, so an earlier durable retry_at is not hidden behind a later park
// due (D74 pass 2 item 1). The owed checks read the chain AFTER delivery, so
// an act committed between delivery's read and the sweep's own read keeps the
// run unsettled (#5714 da0b0c67). Projected crossings assume every open
// episode keeps running, so a clear or an expiry only makes the real crossing
// later: re-evaluating early is harmless, late is impossible. The cache and
// the park cache are local to the sweep goroutine; nothing else reads them.
// Park entries exist only for owed obligations: an entry is evicted when its
// obligation turns terminal and pruned when a run read successfully no longer
// owes it (a run whose evaluation or candidate read failed keeps its
// entries), so the cache is bounded by the owed obligations the sweep
// derives.

import (
	"context"
	"log/slog"
	"sort"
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

// holdSweepState is the sweep goroutine's cache: the settled runs and delay
// keys, and the park cache of owed notice obligations it could not claim
// (parkOwner names each parked key's held run, for pruning).
type holdSweepState struct {
	runs      map[uuid.UUID]holdSweepSettled
	keys      map[holdSweepKey]holdSweepSettled
	park      *noticeParkCache
	parkOwner map[string]uuid.UUID
}

// holdSweepKey is one (account, delay key).
type holdSweepKey struct {
	account  string
	delayKey string
}

func newHoldSweepState() *holdSweepState {
	return &holdSweepState{runs: map[uuid.UUID]holdSweepSettled{}, keys: map[holdSweepKey]holdSweepSettled{},
		park: newNoticeParkCache(), parkOwner: map[string]uuid.UUID{}}
}

// holdSweepFresh reports whether c is settled at newest and now.
func holdSweepFresh(c holdSweepSettled, ok bool, newest int64, now time.Time) bool {
	return ok && c.newest == newest && (c.until.IsZero() || now.Before(c.until))
}

// holdSweepTick is one tick's counts (logging and tests). Attempts is the
// notice claim attempts the tick spent, Claims the claims it won, Deferred
// the owed candidates the budget left for a later tick, Parked the
// obligations it parked.
type holdSweepTick struct {
	RunsEvaluated int
	RunsSkipped   int
	KeysEvaluated int
	KeysSkipped   int
	Attempts      int
	Claims        int
	Deferred      int
	Parked        int
}

// holdNoticePair is one scheduled hold notice obligation; seen is the newest
// row sequence discovery folded (the park cache records it).
type holdNoticePair struct {
	view *holdNoticeRunView
	ob   holdNoticeObligation
	seen int64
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

// sweepWatchHolds runs one tick: discovery, execute, settle. Every error is
// logged and the tick continues. Its context is sweep-owned, so a release it
// commits is delivered by its own scheduler, not a detached pass.
func (s *Server) sweepWatchHolds(ctx context.Context, st *holdSweepState) holdSweepTick {
	var tick holdSweepTick
	ctx = withHoldNoticeSweepOwned(ctx)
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
	// DISCOVERY: evaluate each unsettled protected run, newest first, then
	// collect its owed notice obligations.
	order := make([]uuid.UUID, 0, len(protected))
	for runID := range protected {
		order = append(order, runID)
	}
	sort.Slice(order, func(i, j int) bool { return runs[order[i]].newest > runs[order[j]].newest })
	var evaluated []uuid.UUID
	skipped := map[uuid.UUID]bool{}
	failed := map[uuid.UUID]bool{}
	live := map[string]bool{}
	var cands []noticeCandidate[holdNoticePair]
	for _, runID := range order {
		r := runs[runID]
		c, ok := st.runs[runID]
		if holdSweepFresh(c, ok, r.newest, now) {
			tick.RunsSkipped++
			skipped[runID] = true
			continue
		}
		tick.RunsEvaluated++
		evaluated = append(evaluated, runID)
		if _, err := holdSweepEvaluate(s, ctx, runID); err != nil {
			s.holdSweepWarn(ctx, "dispatch hold sweep: run evaluation failed; retried next tick", runID, err)
			failed[runID] = true
			continue
		}
		v, err := s.holdNoticeCandidates(ctx, runID)
		if err != nil {
			s.holdSweepWarn(ctx, "dispatch hold sweep: notice candidates unreadable; retried next tick", runID, err)
			failed[runID] = true
			continue
		}
		for _, d := range v.deliveries {
			st.parkEvict(holdNoticeKey(runID, d.ActSequence, d.Recipient))
		}
		view := &v
		for _, o := range v.open {
			key := holdNoticeKey(runID, o.ob.ActSequence, o.ob.Recipient)
			live[key] = true
			// A row newer than the park entry drops it: the fold's (earlier)
			// deadline wins (D74 item iii).
			if st.park.refresh(key, o.st.newest) {
				delete(st.parkOwner, key)
			}
			class, due, ready := noticeCandidateClass(o.st, st.park, key, now)
			if !ready {
				continue
			}
			cands = append(cands, noticeCandidate[holdNoticePair]{Class: class, Order: o.ob.ActSequence, Due: due,
				Item: holdNoticePair{view: view, ob: o.ob, seen: o.st.newest}})
		}
	}
	// Prune: an entry survives only while its evaluated run still owes it, or
	// while its run was skipped (cached) or FAILED evaluation or the candidate
	// read this tick: a transient read failure proves nothing about the
	// obligation, so its backoff and failure count stand (D74 item iv).
	st.park.prune(func(key string) bool {
		owner := st.parkOwner[key]
		keep := live[key] || skipped[owner] || failed[owner]
		if !keep {
			delete(st.parkOwner, key)
		}
		return keep
	})
	// EXECUTE.
	if sender, ready := s.holdNoticeReady(); len(cands) > 0 && !ready {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "dispatch hold sweep: notice delivery unavailable; retried next tick",
			slog.Int("candidates", len(cands)), slog.String("error", errHoldNoticeUnavailable.Error()))
		tick.Deferred += len(cands)
	} else if len(cands) > 0 {
		sched := scheduleNotices(cands)
		tick.Deferred += len(cands) - len(sched)
		nt := newNoticeTick(s.nowFunc)
		_, deferred := runNoticeSchedule(nt, sched, func(c noticeCandidate[holdNoticePair]) {
			d := s.deliverHoldNotice(ctx, sender, c.Item.view.heldRun, c.Item.ob)
			s.noteHoldNoticeDelivery(ctx, st, &tick, c.Item.view.runID, c.Item.ob, d, c.Item.seen)
		})
		tick.Deferred += deferred
		tick.Attempts = nt.Attempts()
	}
	// SETTLE.
	for _, runID := range evaluated {
		r := runs[runID]
		settled, until := false, time.Time{}
		if !failed[runID] {
			settled, until = s.holdSweepSettle(ctx, st, runID, now)
		}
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

// holdSweepWarn logs one run's sweep failure.
func (s *Server) holdSweepWarn(ctx context.Context, msg string, runID uuid.UUID, err error) {
	s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, msg, slog.String("run_id", runID.String()), slog.String("error", err.Error()))
}

// parkEvict drops key's park entry and owner.
func (st *holdSweepState) parkEvict(key string) {
	st.park.evict(key)
	delete(st.parkOwner, key)
}

// noteHoldNoticeDelivery folds one executed obligation into the sweep state:
// a terminal or claimed one drops its park entry; a pre-read failure or a
// claim-append failure parks it on the failure ladder; lease_short parks it
// until its retry_at. A park records seen, the newest row discovery folded.
func (s *Server) noteHoldNoticeDelivery(ctx context.Context, st *holdSweepState, tick *holdSweepTick, runID uuid.UUID,
	ob holdNoticeObligation, d holdNoticeDelivery, seen int64) {
	key := holdNoticeKey(runID, ob.ActSequence, ob.Recipient)
	attrs := []slog.Attr{slog.String("run_id", runID.String()), slog.Int64("act_sequence", ob.ActSequence), slog.String("recipient", ob.Recipient)}
	if d.Won {
		tick.Claims++
	}
	switch {
	case d.ReadErr != nil:
		st.park.parkFailure(ctx, s.cfg.Logger, key, noticeParkReadFailed, s.nowFunc().UTC(), d.ReadErr, attrs...)
		st.park.see(key, seen)
		st.parkOwner[key] = runID
		tick.Parked++
	case d.ClaimErr != nil:
		st.park.parkFailure(ctx, s.cfg.Logger, key, noticeParkClaimAppendFailed, s.nowFunc().UTC(), d.ClaimErr, attrs...)
		st.park.see(key, seen)
		st.parkOwner[key] = runID
		tick.Parked++
	case d.LeaseShort:
		st.park.parkUntil(ctx, s.cfg.Logger, key, noticeParkLeaseShort, d.Due, nil, attrs...)
		st.park.see(key, seen)
		st.parkOwner[key] = runID
		tick.Parked++
	case d.Phase != "":
		st.parkEvict(key)
	}
}

// holdSweepSettle re-reads one evaluated run and reports whether it is
// settled, and until when. Not settled: a read failed, a release or a
// supersede repair is still owed, the active episode waits on until_merged
// (no knowable deadline), or any notice is owed and due now. The owed checks
// re-read the chain and the notice rows AFTER the tick's execute phase and
// fold them in, so an act committed after the candidates' read is never
// settled over.
func (s *Server) holdSweepSettle(ctx context.Context, st *holdSweepState, runID uuid.UUID, now time.Time) (bool, time.Time) {
	warn := func(msg string, err error) { s.holdSweepWarn(ctx, msg, runID, err) }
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
	// delivery never saw. An owed notice due now (never claimed, deferred by
	// the budget, past its retryAt and not parked) is never settled; one inside
	// its backoff, lease or park caps the cache at that end.
	if owed, due := holdNoticesOwedParked(runID, sets, clears, renewals, notices, now, st.park); owed {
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
