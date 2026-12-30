package server

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/allstop"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
)

// WatchAllStopPageSweepInterval is the cadence after the boot pass.
const WatchAllStopPageSweepInterval = time.Minute

// Only the sweep goroutine owns the park cache and cost streak. Neither is
// evidence of delivery. A restart rebuilds every obligation from the chain.
type watchPageSweep struct {
	s      *Server
	reader audit.SequenceReader
	store  watchPageStore
	sender holdNoticeSender
	park   *noticeParkCache
	slow   int
}

func (s *Server) newWatchPageSweep() *watchPageSweep {
	store, _ := s.cfg.AllStopStore.(watchPageStore)
	return &watchPageSweep{s: s, reader: s.cfg.AuditSequence, store: store,
		sender: holdNoticeMailboxFromConfig(s), park: newNoticeParkCache()}
}

// Test barrier on the caller, before the worker can run.
var watchPageSweepRegistered func()

// StartWatchAllStopPageSweep registers with the same shutdown drain as the
// detached engagement and any repository pages launched during delivery.
func (s *Server) StartWatchAllStopPageSweep(ctx context.Context, interval time.Duration) {
	w := s.newWatchPageSweep()
	if w.store == nil || w.reader == nil || w.sender == nil {
		s.cfg.Logger.WarnContext(ctx, "watch all-stop page sweep not started",
			"page_store", w.store != nil, "audit_sequence", w.reader != nil, "mailbox", w.sender != nil)
		return
	}
	s.bgHoldNotices.Add(1)
	if hook := watchPageSweepRegistered; hook != nil {
		hook()
	}
	go func() {
		defer s.bgHoldNotices.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for ctx.Err() == nil {
			w.tick(ctx)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

type watchPageRecord struct {
	Repo      string `json:"repo"`
	StopID    string `json:"stop_id"`
	partition uuid.NullUUID
}

type watchPageHistory struct {
	acts, pages []allstop.ChainEntry
}

type watchPageInventory map[watchPageRecord]*watchPageHistory

// Partition by account value (including NULL), exact repository and stop
// before folding. Keep page rows apart from the two state-changing acts.
func (history watchPageInventory) add(e *audit.Entry) {
	var key watchPageRecord
	if e.RunID != nil || json.Unmarshal(e.Payload, &key) != nil {
		return
	}
	if e.AccountID != nil {
		key.partition = uuid.NullUUID{UUID: *e.AccountID, Valid: true}
	}
	h := history[key]
	if h == nil {
		h = &watchPageHistory{}
		history[key] = h
	}
	row := allstop.ChainEntry{Sequence: e.Sequence, Category: e.Category,
		Timestamp: e.Timestamp, AccountID: e.AccountID, Payload: e.Payload}
	if e.Category == allstop.CategoryWatchPage {
		h.pages = append(h.pages, row)
	} else {
		h.acts = append(h.acts, row)
	}
}

// Sequence allocation precedes commit. A lower sequence can become visible
// after a higher one, so After is local to a single complete discovery.
// Keep human releases and system outcomes alongside the watch engagements.
func (w *watchPageSweep) discover(ctx context.Context) ([]watchPageCandidate, int, error) {
	q := audit.SequenceReadParams{Limit: 500, Categories: []string{
		allstop.CategoryEngaged, allstop.CategoryReleased, allstop.CategoryWatchPage,
	}}
	history := make(watchPageInventory)
	scanned := 0
	for {
		if err := ctx.Err(); err != nil {
			return nil, scanned, err
		}
		rows, err := w.reader.ReadAfterSequence(ctx, q)
		if err != nil {
			return nil, scanned, err
		}
		scanned += len(rows)
		for _, e := range rows {
			history.add(e)
		}
		if len(rows) < q.Limit {
			break
		}
		q.After = rows[len(rows)-1].Sequence
	}

	now := w.s.nowFunc().UTC()
	var owed []watchPageCandidate
	for key, h := range history {
		if err := ctx.Err(); err != nil {
			return nil, scanned, err
		}
		state := allstop.Derive(key.Repo, h.acts)
		for _, c := range watchPageCandidates(state, h.pages, now) {
			if c.state.owed() {
				owed = append(owed, c)
			}
		}
	}
	return owed, scanned, nil
}

func (w *watchPageSweep) schedule(owed []watchPageCandidate) []noticeCandidate[watchPageCandidate] {
	now := w.s.nowFunc().UTC()
	live := make(map[string]bool, len(owed))
	var ready []noticeCandidate[watchPageCandidate]
	for _, c := range owed {
		key := c.id.key()
		live[key] = true
		w.park.refresh(key, c.state.newest)
		class, due, ok := noticeCandidateClass(c.state, w.park, key, now)
		if ok {
			ready = append(ready, noticeCandidate[watchPageCandidate]{
				Class: class, Order: c.id.ActSequence, Due: due, Item: c,
			})
		}
	}
	w.park.prune(func(key string) bool { return live[key] })
	// Stable within a class and due time: watchPageCandidates emits
	// engagement before expiry for the same source sequence.
	return scheduleNotices(ready)
}

func (w *watchPageSweep) tick(ctx context.Context) {
	start := w.s.nowFunc()
	// Bound the complete replay, including every read from sequence zero.
	discovery, cancel := context.WithTimeout(ctx, 30*time.Second)
	owed, rows, err := w.discover(discovery)
	if err == nil {
		err = discovery.Err()
	}
	cancel()
	elapsed := w.s.nowFunc().Sub(start)
	logger := w.s.cfg.Logger
	if err != nil {
		w.slow = 0
		logger.WarnContext(ctx, "watch all-stop page discovery failed, retrying from zero next tick",
			"elapsed", elapsed, "rows", rows, "error", err)
		return
	}
	level := slog.LevelInfo
	if elapsed >= 15*time.Second {
		w.slow++
		if w.slow == 3 {
			level = slog.LevelWarn
		}
	} else {
		w.slow = 0
	}
	logger.Log(ctx, level, "watch all-stop page discovery", "elapsed", elapsed, "rows", rows, "consecutive_slow", w.slow)

	schedule := w.schedule(owed)
	runNoticeSchedule(newNoticeTick(w.s.nowFunc), schedule, func(n noticeCandidate[watchPageCandidate]) {
		if ctx.Err() != nil {
			return
		}
		c := n.Item
		key := c.id.key()
		if err := w.s.deliverWatchPage(ctx, w.store, w.sender, c.id); err != nil {
			w.park.parkFailure(ctx, logger, key, noticeParkClaimAppendFailed, w.s.nowFunc().UTC(), err)
			w.park.see(key, c.state.newest)
			return
		}
		w.park.evict(key)
	})
}
