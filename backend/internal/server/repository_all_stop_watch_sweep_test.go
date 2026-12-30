package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/allstop"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captain"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

func checkPageDiscovery(t *testing.T, w *watchPageSweep, want ...string) {
	t.Helper()
	owed, _, err := w.discover(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range owed {
		got = append(got, c.id.key())
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("discovered %v, want %v before locked admission", got, want)
	}
}

func TestWatchPage_ClaimThenRelease(t *testing.T) {
	for _, tc := range []struct {
		name, kind, event string
		delay             time.Duration
	}{
		{"failed expiry", "expiry", "expiry", 30 * time.Second},
		{"missing outcome", "expiry", "expiry", 2 * time.Minute},
		{"released before expiry", "engage", "engagement", 30 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWatchPageFaults(t, tc.kind)
			if tc.kind == "expiry" {
				f.seedPage(pageIDFor(f.act, "engage"), "sent", 1, 0, f.clock.now())
			} else {
				f.clock.advance(-time.Second)
			}
			if tc.name == "missing outcome" {
				if _, err := f.s.claimWatchPage(t.Context(), f.store, f.id); err != nil {
					t.Fatal(err)
				}
			} else {
				f.deliver(f.id, watchPageSendFunc(func(context.Context, crewmessage.SendParams) (*crewmessage.Row, error) {
					return nil, errors.New("transient send failure")
				}))
			}
			f.pageRelease(f.act)
			f.restart()
			w := f.s.newWatchPageSweep()
			f.clock.advance(tc.delay - time.Microsecond)
			checkPageDiscovery(t, w, f.key)
			before := len(f.pageEntries(allstop.CategoryWatchPage))
			w.tick(t.Context())
			f.drain()
			f.reports(0)
			if len(f.pageEntries(allstop.CategoryWatchPage)) != before {
				t.Fatal("claimed historical report early")
			}
			f.clock.advance(time.Microsecond)
			w.tick(t.Context())
			f.drain()
			checkPageDiscovery(t, w)
			msg := watchPageSummary(t, f.reports(1)[0])
			if !strings.Contains(msg, "Delayed report of watch all-stop "+tc.event) || !strings.Contains(msg, "already been released") {
				t.Fatalf("historical report: %s", msg)
			}
		})
	}
}

func TestWatchPageSweep_Recovery(t *testing.T) {
	for _, kind := range []string{"engage", "expiry"} {
		t.Run(kind, func(t *testing.T) {
			f := newWatchPageFaults(t, kind)
			// Settle the other event independently. The test clock can then
			// cross arbitrary backoff boundaries without changing the inventory.
			other := "engage"
			if kind == other {
				other = "expiry"
			}
			f.seedPage(pageIDFor(f.act, other), "sent", 1, 0, f.clock.now())
			w := f.s.newWatchPageSweep()
			calls := 0
			w.sender = watchPageSendFunc(func(context.Context, crewmessage.SendParams) (*crewmessage.Row, error) {
				calls++
				return nil, errors.New("temporarily offline")
			})
			for i, d := range []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 30 * time.Minute, 30 * time.Minute} {
				checkPageDiscovery(t, w, f.key)
				w.tick(t.Context())
				rows := f.pageEntries(allstop.CategoryWatchPage)
				var p watchPagePayload
				if calls != i+1 || len(rows) != 1+2*calls || json.Unmarshal(rows[len(rows)-1].Payload, &p) != nil ||
					p.DedupeKey != f.key || p.Phase != "failed" || p.Attempt != i+1 || p.RetryAt == nil || !p.RetryAt.Equal(f.clock.now().Add(d)) {
					t.Fatalf("attempt %d: sends=%d rows=%d last=%+v, want failed with backoff %v", i+1, calls, len(rows), p, d)
				}
				f.clock.advance(d - time.Microsecond)
				w.tick(t.Context())
				if calls != i+1 || len(f.pageEntries(allstop.CategoryWatchPage)) != len(rows) {
					t.Fatalf("early retry of attempt %d", i+1)
				}
				f.clock.advance(time.Microsecond)
			}
			w.sender = f.s.cfg.CrewMailbox
			w.tick(t.Context())
			f.drain()
			f.clock.advance(time.Hour)
			w.tick(t.Context())
			f.drain()
			checkPageDiscovery(t, w)
			f.reports(1)
			rows := f.pageEntries(allstop.CategoryWatchPage)
			var sent watchPagePayload
			if len(rows) != 19 || json.Unmarshal(rows[18].Payload, &sent) != nil || sent.Phase != "sent" || sent.Attempt != 9 || sent.DedupeKey != f.key {
				t.Fatalf("recovery rows=%d last=%+v, want ninth attempt sent once", len(rows), sent)
			}
		})
	}
}

func TestWatchPageSweep_LongHistory(t *testing.T) {
	f := newWatchPageFaults(t, "engage")
	ctx := t.Context()
	// Hold a lower sequence open across the first pass in another partition.
	acct := seedPGAccount(t, f.pool)
	tx := actTx(t, f.pool, &acct)
	var late int64
	err := tx.QueryRow(ctx, `INSERT INTO audit_entries(id,category,payload,entry_hash,account_id)
		VALUES(gen_random_uuid(),$1,'{"repo":"other/repo","stop_id":"late","seat_id":"old"}','late',$2) RETURNING sequence`,
		allstop.CategoryEngaged, acct).Scan(&late)
	if err != nil {
		t.Fatal(err)
	}
	f.clock.advance(365 * 5 * 24 * time.Hour)
	released := f.pageEngage(nil, f.clock.now())
	settled := f.pageEngage(nil, f.clock.now().Add(time.Hour))
	f.seedPage(pageIDFor(settled, "engage"), "sent", 1, 0, f.clock.now())
	f.exec(`INSERT INTO audit_entries(id,category,payload,entry_hash)
		SELECT gen_random_uuid(), CASE WHEN i%3=0 THEN 'plan_generated'
		WHEN i%3=1 THEN 'repository_all_stop_engaged' ELSE 'repository_all_stop_released' END,
		jsonb_build_object('repo','noise/repo','stop_id','human-' || (i/3)), 'noise-' || i
		FROM generate_series(1,1503) i ORDER BY i`)
	f.pageRelease(released) // human, on the third page
	f.retire(f.seat)
	f.restart()
	current := &captainStub{}
	current.seat(nil, watchAllStopPGRepo, "github:new-captain", true)
	f.s.watchCaptainRead = current.read
	w := f.s.newWatchPageSweep()
	rec := &watchActSeqRecorder{inner: w.reader}
	w.reader = rec
	expiry := fmt.Sprintf("all-stop:%d:expiry", f.act.Entry.Sequence)
	historical := fmt.Sprintf("all-stop:%d:engage", released.Entry.Sequence)
	checkPageDiscovery(t, w, f.key, expiry, historical)
	if len(rec.params) != 3 || rec.params[0].After != 0 || rec.params[1].After <= 0 || rec.params[2].After <= rec.params[1].After {
		t.Fatalf("want three ascending pages from zero, got %+v", rec.params)
	}
	for _, p := range rec.params {
		if p.Limit != 500 || p.ActorSubjectPrefix != "" || len(p.Categories) != 3 {
			t.Fatalf("wrong discovery query %+v (update fishhawkd README if changing replay)", p)
		}
	}
	w.tick(ctx)
	f.drain()
	crew := f.pageEntries(crewmessage.CategorySent)
	if len(crew) != 3 || len(current.lookups()) != 3 || len(f.pager.calls()) != 3 {
		t.Fatalf("crew=%d captain reads=%d pages=%d", len(crew), len(current.lookups()), len(f.pager.calls()))
	}
	for i, key := range []string{f.key, expiry, historical} {
		if !strings.HasSuffix(watchPageSummary(t, crew[i]), "dedupe_key: "+key) || f.pager.calls()[i].CaptainSubject != "github:new-captain" {
			t.Fatalf("delivery %d: want %s to current captain", i, key)
		}
	}
	checkPageDiscovery(t, w)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	checkPageDiscovery(t, w, fmt.Sprintf("all-stop:%d:engage", late))
	w.tick(ctx)
	f.drain()
	f.restart()
	w = f.s.newWatchPageSweep()
	checkPageDiscovery(t, w)
	w.tick(ctx)
	f.drain()
	if got := f.pageEntries(crewmessage.CategorySent); len(got) != 4 || !allstop.SamePartition(got[3].AccountID, &acct) {
		t.Fatalf("want only late delivery after replay, total=%d", len(got))
	}
	state, err := f.store.Read(ctx, nil, watchAllStopPGRepo)
	if err != nil || len(state.Released) != 1 || state.Released[0].Stop.StopID != released.Event.StopID || len(state.Engaged) != 2 ||
		state.Engaged[0].StopID != f.act.Event.StopID || !state.Engaged[0].Expired(f.clock.now()) {
		t.Fatalf("sweep changed stop state: %+v err=%v", state, err)
	}
}

type pageSweepRead func(context.Context, audit.SequenceReadParams) ([]*audit.Entry, error)

func (read pageSweepRead) ReadAfterSequence(ctx context.Context, p audit.SequenceReadParams) ([]*audit.Entry, error) {
	return read(ctx, p)
}

func TestWatchPageSweep_ReadFailure(t *testing.T) {
	f := newWatchPageFaults(t, "engage")
	w := f.s.newWatchPageSweep()
	f.exec(`INSERT INTO audit_entries(id,category,payload,entry_hash)
		SELECT gen_random_uuid(),'repository_all_stop_released','{}','pad-'||i
		FROM generate_series(1,499) i`)
	reader := w.reader
	var cursors []int64
	w.reader = pageSweepRead(func(ctx context.Context, p audit.SequenceReadParams) ([]*audit.Entry, error) {
		cursors = append(cursors, p.After)
		if len(cursors) == 2 {
			return nil, errors.New("second page unavailable")
		}
		return reader.ReadAfterSequence(ctx, p)
	})
	w.tick(t.Context())
	f.drain()
	log := f.log.String()
	if !strings.Contains(log, "level=WARN") || !strings.Contains(log, "second page unavailable") || !strings.Contains(log, "rows=500") ||
		len(f.pageEntries(allstop.CategoryWatchPage)) != 0 || len(f.pageEntries(crewmessage.CategorySent)) != 0 {
		t.Fatalf("incomplete discovery must warn and attempt nothing: %s", log)
	}
	w.tick(t.Context())
	f.drain()
	if len(cursors) != 4 || cursors[2] != 0 || len(f.pageEntries(crewmessage.CategorySent)) != 2 {
		t.Fatalf("want both reports after complete replay, cursors=%v", cursors)
	}
}

func TestWatchPageSweep_ProbeRole(t *testing.T) {
	f := newWatchPageFaults(t, "engage")
	ctx := t.Context()
	acct := seedPGAccount(t, f.pool)
	tenant := f.pageEngage(&acct, f.clock.now())
	probe := newAudienceProbePool(ctx, t, f.pool, f.pool.Config().ConnString())
	f.s.cfg.AllStopStore = allstop.NewStore(probe)
	f.s.cfg.AuditSequence = audit.NewSequenceReader(probe)
	var log watchActLog
	f.s.cfg.Logger = slog.New(slog.NewTextHandler(&log, nil))
	f.s.newWatchPageSweep().tick(ctx)
	if !strings.Contains(log.String(), "level=WARN") || !strings.Contains(log.String(), "discovery failed") || !strings.Contains(log.String(), "42501") {
		t.Fatalf("want restricted discovery failure, got %s", log.String())
	}
	for _, a := range []*allstop.Applied{f.act, tenant} {
		f.s.startWatchAllStopPage(ctx, a.Entry)
		f.drain()
		if !strings.Contains(log.String(), "page claim failed") || !strings.Contains(log.String(), "dedupe_key="+pageIDFor(a, "engage").key()) {
			t.Fatalf("missing immediate claim failure: %s", log.String())
		}
		tx := actTx(t, probe, a.Event.Partition)
		if _, err := tx.Exec(ctx, "SET TRANSACTION READ ONLY"); err != nil {
			t.Fatal(err)
		}
		var seq int64
		err := tx.QueryRow(ctx, `SELECT sequence FROM audit_entries
			WHERE account_id IS NOT DISTINCT FROM $1 AND run_id IS NULL AND category=$2 ORDER BY sequence`,
			a.Event.Partition, allstop.CategoryEngaged).Scan(&seq)
		if err != nil || seq != a.Entry.Sequence {
			t.Fatalf("read-only recovery saw %d, want %d: %v", seq, a.Entry.Sequence, err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if f.count("SELECT count(*) FROM audit_entries WHERE category IN ($1,$2)", allstop.CategoryWatchPage, crewmessage.CategorySent) != 0 {
		t.Fatal("restricted role produced protocol or crew rows")
	}
}

// With identical stop IDs, neither a run-anchored release nor a different
// repo or partition can suppress a due expiry. Each account pointer is new.
func TestWatchPageSweep_RecordIdentity(t *testing.T) {
	acct, run := uuid.New(), uuid.New()
	s := New(Config{})
	w := s.newWatchPageSweep()
	same := acct
	raw := json.RawMessage(`{"repo":"a/b","stop_id":"s","seat_id":"x","expires_at":"2000-01-01T00:00:00Z"}`)
	rows := []*audit.Entry{
		{Sequence: 1, Category: allstop.CategoryEngaged, Payload: raw, AccountID: &acct},
		{Sequence: 2, Category: allstop.CategoryEngaged, Payload: raw},
		{Sequence: 3, Category: allstop.CategoryReleased, Payload: raw, AccountID: &same},
		{Sequence: 4, Category: allstop.CategoryReleased, Payload: raw, RunID: &run},
		{Sequence: 5, Category: allstop.CategoryReleased, Payload: json.RawMessage(`{"repo":"A/b","stop_id":"s"}`)},
		{Sequence: 6, Category: allstop.CategoryEngaged, Payload: raw, RunID: &run, AccountID: &run},
		{Sequence: 7, Category: allstop.CategoryEngaged, Payload: json.RawMessage(`{"seat_id":"x","repo":"a/b","stop_id":"x","unknown":`)},
	}
	w.reader = pageSweepRead(func(context.Context, audit.SequenceReadParams) ([]*audit.Entry, error) {
		return rows, nil
	})
	// Check grouping itself: Derive independently skips malformed rows
	// and rechecks partitions, which could mask mixing them here.
	history := make(watchPageInventory)
	for _, e := range rows {
		history.add(e)
	}
	if len(history) != 3 {
		t.Fatalf("grouped %d records, want three valid run-less identities", len(history))
	}
	key := watchPageRecord{Repo: "a/b", StopID: "s", partition: uuid.NullUUID{UUID: acct, Valid: true}}
	if h := history[key]; h == nil || len(h.acts) != 2 || h.acts[0].Sequence != 1 || h.acts[1].Sequence != 3 {
		t.Fatal("account engagement and release must share an isolated history")
	}
	checkPageDiscovery(t, w, "all-stop:1:engage", "all-stop:2:engage", "all-stop:2:expiry")
}

// A losing claim still spends a slot. Record actual calls to AppendWatchPage
// so a later eligibility or transport check cannot mask overscheduling.
type watchPageSweepFixture struct {
	*watchPageSweep
	clock  *testClock
	log    watchActLog
	rows   []*audit.Entry
	starts []string
	delay  time.Duration
	fail   string
}

func newWatchPageSweepFixture(n int) *watchPageSweepFixture {
	f := &watchPageSweepFixture{clock: &testClock{t: time.Date(2040, 1, 1, 0, 0, 0, 0, time.UTC)}}
	s := New(Config{Logger: slog.New(slog.NewTextHandler(&f.log, nil)), CrewMailbox: &crewmessage.Mailbox{}})
	s.nowFunc = f.clock.now
	s.cfg.AuditSequence = pageSweepRead(func(_ context.Context, p audit.SequenceReadParams) ([]*audit.Entry, error) {
		return f.rows[p.After:min(len(f.rows), int(p.After)+p.Limit)], nil
	})
	store := watchPageAppendFunc(func(_ context.Context, _ *uuid.UUID, _, stop string, _ time.Time, _ func(allstop.State, []allstop.ChainEntry) (json.RawMessage, error)) (*audit.Entry, error) {
		f.starts = append(f.starts, stop)
		f.clock.advance(f.delay)
		if stop == f.fail {
			return nil, errors.New("claim fault")
		}
		return nil, errNoticeClaimLost
	})
	s.cfg.AllStopStore = struct {
		AllStopStore
		watchPageStore
	}{nil, store}
	f.watchPageSweep = s.newWatchPageSweep()
	for i := 1; i <= n; i++ {
		f.rows = append(f.rows, &audit.Entry{Sequence: int64(i), Category: allstop.CategoryEngaged, Payload: json.RawMessage(
			fmt.Sprintf(`{"repo":"a/b","stop_id":"s%d","seat_id":"x","reason":"private-canary"}`, i))})
	}
	return f
}

func (f *watchPageSweepFixture) outcome(i int, phase string, due time.Time) {
	f.rows = append(f.rows, &audit.Entry{Sequence: int64(len(f.rows) + 1), Category: allstop.CategoryWatchPage,
		Payload: json.RawMessage(fmt.Sprintf(`{"repo":"a/b","stop_id":"s%d","act_sequence":%d,"page_kind":"engage","phase":%q,"attempt":1,"retry_at":%q}`, i, i, phase, due.Format(time.RFC3339Nano)))})
}

func TestWatchPageSweep_Fairness(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct{ fresh, retry, wantFresh, wantRetry int }{
		{130, 140, 100, 100}, {20, 210, 20, 180}, {220, 5, 195, 5},
	} {
		f := newWatchPageSweepFixture(tc.fresh + tc.retry + 1)
		for i := 1; i <= tc.retry; i++ {
			f.outcome(tc.fresh+i, "failed", f.clock.now())
		}
		f.outcome(tc.fresh+tc.retry+1, "failed", f.clock.now().Add(time.Minute))
		f.tick(ctx)
		var want []string
		for i := 1; i <= max(tc.wantFresh, tc.wantRetry); i++ {
			if i <= tc.wantFresh {
				want = append(want, fmt.Sprintf("s%d", i))
			}
			if i <= tc.wantRetry {
				want = append(want, fmt.Sprintf("s%d", tc.fresh+i))
			}
		}
		if !slices.Equal(f.starts, want) {
			t.Fatalf("reservations and spill %+v: started %d in order %v (see fishhawkd README)", tc, len(f.starts), f.starts)
		}
		// Another replica settles the winning claims.
		for i := 1; i <= tc.wantFresh; i++ {
			f.outcome(i, "sent", f.clock.now())
		}
		for i := 1; i <= tc.wantRetry; i++ {
			f.outcome(tc.fresh+i, "sent", f.clock.now())
		}
		f.starts = nil
		f.tick(ctx)
		if len(f.starts) != tc.fresh+tc.retry-200 {
			t.Fatalf("leftovers: %v", f.starts)
		}
	}
	f := newWatchPageSweepFixture(4)
	f.outcome(3, "failed", f.clock.now())
	f.outcome(4, "failed", f.clock.now().Add(-time.Second))
	f.delay = 45 * time.Second
	f.tick(ctx)
	if !slices.Equal(f.starts, []string{"s1", "s4"}) {
		t.Fatalf("want first of each class at cutoff, got %v", f.starts)
	}
	f = newWatchPageSweepFixture(3)
	f.fail = "s1"
	f.delay = 46 * time.Second
	f.tick(ctx)
	const key = "all-stop:1:engage"
	if !strings.Contains(f.log.String(), "reason=claim_append_failed") || !strings.Contains(f.log.String(), "dedupe_key="+key) {
		t.Errorf("missing park diagnostic: %s", f.log.String())
	}
	f.tick(ctx)
	if !slices.Equal(f.starts, []string{"s1", "s2"}) {
		t.Fatalf("stubborn head blocked fresh progress: %v", f.starts)
	}
	f.tick(ctx)
	if !slices.Equal(f.starts, []string{"s1", "s2", "s2", "s1"}) {
		t.Fatalf("due parked retry did not get independent first slot: %v", f.starts)
	}
	f.delay = 0
	f.starts = nil
	f.outcome(1, "failed", f.clock.now())
	f.tick(ctx)
	if !slices.Contains(f.starts, "s1") {
		t.Fatal("newer durable retry did not supersede the failure park")
	}
	e, ok := f.park.lookup(key)
	if !ok || e.failures != 1 || e.seen != 4 || !e.due.Equal(f.clock.now().Add(30*time.Second)) {
		t.Fatalf("refreshed park = %+v", e)
	}
	f.starts = nil
	f.tick(ctx)
	if slices.Contains(f.starts, "s1") {
		t.Fatal("retried while still parked at same sequence")
	}
	f.starts = nil
	f.fail = ""
	f.s.newWatchPageSweep().tick(ctx)
	if !slices.Contains(f.starts, "s1") {
		t.Fatal("restart retained local park")
	}
	f.outcome(1, "sent", f.clock.now())
	f.tick(ctx)
	if f.park.size() != 0 {
		t.Fatal("settled park not pruned")
	}
	f.fail = "s2"
	f.tick(ctx)
	f.clock.advance(30 * time.Second)
	f.fail = ""
	f.tick(ctx)
	if f.park.size() != 0 {
		t.Fatal("successful claim arbitration left a stale park")
	}
}

func TestWatchPageSweep_Cost(t *testing.T) {
	f := newWatchPageSweepFixture(1001)
	inner := f.reader
	var duration time.Duration
	f.reader = pageSweepRead(func(ctx context.Context, p audit.SequenceReadParams) ([]*audit.Entry, error) {
		if duration < 0 {
			return nil, errors.New("discovery failed")
		}
		if p.After == 1000 {
			f.clock.advance(duration)
		}
		return inner.ReadAfterSequence(ctx, p)
	})
	for i, seconds := range []int{16, 15, 14, 15, 15, 15, 16, 0, 16, 16, 17, -1, 15, 15, 15} {
		duration = time.Duration(seconds) * time.Second
		before := len(f.log.String())
		f.starts = nil
		f.tick(t.Context())
		line := f.log.String()[before:]
		if duration < 0 {
			if len(f.starts) != 0 || !strings.Contains(line, "level=WARN") || !strings.Contains(line, "discovery failed") {
				t.Fatalf("failed discovery: %s", line)
			}
			continue
		}
		if len(f.starts) != 200 || strings.Count(line, "\n") != 1 || !strings.Contains(line, "rows=1001") ||
			!strings.Contains(line, "elapsed="+duration.String()+" ") || strings.Contains(line, "private-canary") ||
			strings.Contains(line, "level=WARN") != (i == 5 || i == 10 || i == 14) {
			t.Fatalf("pass %d started %d, log %q (see fishhawkd README replay threshold)", i+1, len(f.starts), line)
		}
	}
}

func TestWatchPageSweep_Cancellation(t *testing.T) {
	for _, n := range []int{2, 501} {
		f := newWatchPageSweepFixture(n)
		ctx, cancel := context.WithCancel(t.Context())
		reads := 0
		reader := f.reader
		f.reader = pageSweepRead(func(ctx context.Context, p audit.SequenceReadParams) ([]*audit.Entry, error) {
			reads++
			cancel()
			return reader.ReadAfterSequence(ctx, p)
		})
		f.tick(ctx)
		if reads != 1 || len(f.starts) != 0 || !strings.Contains(f.log.String(), "context canceled") {
			t.Fatalf("shutdown during discovery: reads=%d starts=%v log=%s", reads, f.starts, f.log.String())
		}
	}
	f := newWatchPageFaults(t, "engage")
	w := f.s.newWatchPageSweep()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls, appends := 0, 0
	w.store = watchPageAppendFunc(func(ctx context.Context, part *uuid.UUID, repo, stop string, stamp time.Time,
		decide func(allstop.State, []allstop.ChainEntry) (json.RawMessage, error)) (*audit.Entry, error) {
		appends++
		return f.store.AppendWatchPage(ctx, part, repo, stop, stamp, decide)
	})
	w.sender = watchPageSendFunc(func(send context.Context, _ crewmessage.SendParams) (*crewmessage.Row, error) {
		calls++
		cancel()
		if !errors.Is(send.Err(), context.Canceled) {
			t.Fatal("send detached from sweep shutdown")
		}
		return nil, send.Err()
	})
	w.tick(ctx)
	f.drain()
	if calls != 1 || appends != 2 || len(f.pageEntries(allstop.CategoryWatchPage)) != 2 {
		t.Fatalf("shutdown during engagement must prevent the expiry attempt: sends=%d appends=%d", calls, appends)
	}
}

func TestStartWatchAllStopPageSweep_MissingDependencies(t *testing.T) {
	prev := watchPageSweepRegistered
	defer func() { watchPageSweepRegistered = prev }()
	starts := 0
	watchPageSweepRegistered = func() { starts++ }
	for _, missing := range []string{"page_store", "audit_sequence", "mailbox"} {
		f := newWatchPageSweepFixture(1)
		switch missing {
		case "page_store":
			f.s.cfg.AllStopStore = struct{ AllStopStore }{}
		case "audit_sequence":
			f.s.cfg.AuditSequence = nil
		case "mailbox":
			f.s.cfg.CrewMailbox = nil
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		f.s.StartWatchAllStopPageSweep(ctx, time.Minute)
		waitDetachedPages(t, f.s)
		log := f.log.String()
		if starts != 0 || len(f.starts) > 0 || !strings.Contains(log, "level=WARN") || !strings.Contains(log, missing+"=false") ||
			!strings.Contains(log, "sweep not started") {
			t.Fatalf("without %s: starts=%d attempts=%v log=%s", missing, starts, f.starts, log)
		}
	}
}

func TestWatchPageSweep_StartInterval(t *testing.T) {
	if WatchAllStopPageSweepInterval != 60*time.Second {
		t.Fatal("expected 60 s cadence (see fishhawkd README)")
	}
	synctest.Test(t, func(t *testing.T) {
		f := newWatchPageSweepFixture(1)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var passes []time.Duration
		boot := time.Now()
		reader := f.reader
		f.s.cfg.AuditSequence = pageSweepRead(func(ctx context.Context, p audit.SequenceReadParams) ([]*audit.Entry, error) {
			passes = append(passes, time.Since(boot))
			return reader.ReadAfterSequence(ctx, p)
		})
		prev := watchPageSweepRegistered
		defer func() { watchPageSweepRegistered = prev }()
		watchPageSweepRegistered = func() {
			// A second resolution in the worker would lose all three.
			f.s.cfg.AuditSequence, f.s.cfg.AllStopStore, f.s.cfg.CrewMailbox = nil, nil, nil
		}
		f.s.StartWatchAllStopPageSweep(ctx, WatchAllStopPageSweepInterval)
		time.Sleep(61 * time.Second) // virtual time
		cancel()
		waitDetachedPages(t, f.s)
		if !slices.Equal(passes, []time.Duration{0, time.Minute}) || len(f.starts) != 2 {
			t.Fatalf("want boot and minute tick, got passes=%v starts=%v", passes, f.starts)
		}
	})
}

func TestStartWatchAllStopPageSweep_StartThenImmediateDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newWatchPageSweepFixture(1)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		prev := watchPageSweepRegistered
		defer func() { watchPageSweepRegistered = prev }()
		drained := make(chan struct{})
		registered := false
		watchPageSweepRegistered = func() {
			registered = true
			// Launch a waiter before the worker can execute Add itself.
			go func() { f.s.waitHoldNotices(); close(drained) }()
			synctest.Wait()
			select {
			case <-drained:
				t.Error("caller did not register before launch")
			default:
			}
		}
		// Pause at the first read. Cancellation must reach that read and
		// the drain must remain blocked until the reader returns.
		entered, release := make(chan struct{}), make(chan struct{})
		f.s.cfg.AuditSequence = pageSweepRead(func(ctx context.Context, _ audit.SequenceReadParams) ([]*audit.Entry, error) {
			close(entered)
			<-ctx.Done()
			<-release
			return nil, ctx.Err()
		})
		f.s.StartWatchAllStopPageSweep(ctx, time.Minute)
		synctest.Wait()
		cancel()
		synctest.Wait()
		select {
		case <-entered:
		default:
			t.Error("worker lost the pinned reader")
		}
		select {
		case <-drained:
			t.Error("drained before discovery returned")
		default:
		}
		close(release)
		synctest.Wait()
		if !registered || len(f.starts) != 0 {
			t.Errorf("registration=%v attempts=%v", registered, f.starts)
		}
		select {
		case <-drained:
		default:
			t.Error("canceled sweep did not drain")
		}
	})

	// Hold the nested repository page after the crew send, cancel the
	// sweep, then prove Shutdown still waits for that detached child.
	f := newWatchPageFaults(t, "engage")
	f.seedPage(pageIDFor(f.act, "expiry"), "sent", 1, 0, f.clock.now())
	entered, release := make(chan struct{}), make(chan struct{})
	read := f.s.watchCaptainRead
	f.s.watchCaptainRead = func(ctx context.Context, part *uuid.UUID, repo string) (*captain.Record, error) {
		close(entered)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return read(ctx, part, repo)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.s.StartWatchAllStopPageSweep(ctx, time.Minute)
	select {
	case <-entered:
	case <-time.After(timescale.D(5 * time.Second)):
		close(release)
		t.Fatal("no nested page")
	}
	cancel()
	done := make(chan error, 1)
	go func() { done <- f.s.Shutdown(t.Context()) }()
	select {
	case err := <-done:
		close(release)
		t.Fatalf("shutdown finished with a nested page in flight: %v", err)
	case <-time.After(timescale.D(50 * time.Millisecond)):
	}
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(timescale.D(5 * time.Second)):
		t.Fatal("shutdown did not drain sweep and nested page")
	}
	f.drain()
	f.reports(1)
}

func TestWatchPageSweep_DiscoveryDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// No history to fold on a late empty read. The tick must still
		// distinguish expiry from a successful, empty discovery.
		empty := newWatchPageSweepFixture(0)
		empty.reader = pageSweepRead(func(ctx context.Context, _ audit.SequenceReadParams) ([]*audit.Entry, error) {
			time.Sleep(31 * time.Second)
			return nil, nil
		})
		empty.tick(t.Context())
		if !strings.Contains(empty.log.String(), "context deadline exceeded") {
			t.Errorf("late empty read accepted: %s", empty.log.String())
		}
		f := newWatchPageSweepFixture(501)
		reader := f.reader
		start := time.Now()
		var cursors []int64
		f.reader = pageSweepRead(func(ctx context.Context, p audit.SequenceReadParams) ([]*audit.Entry, error) {
			cursors = append(cursors, p.After)
			switch len(cursors) {
			case 1:
				time.Sleep(10 * time.Second)
			case 2:
				if end, ok := ctx.Deadline(); !ok || !end.Equal(start.Add(30*time.Second)) {
					t.Fatalf("second discovery read lost shared deadline: %v (update fishhawkd and allstop READMEs and self-hosted.md)", end)
				}
				<-ctx.Done()
				f.clock.advance(time.Since(start))
				// A late empty result must not permit partial delivery.
				return nil, nil
			}
			return reader.ReadAfterSequence(ctx, p)
		})
		f.tick(t.Context())
		log := f.log.String()
		if len(f.starts) != 0 || strings.Count(log, "level=WARN") != 1 || !strings.Contains(log, "elapsed=30s") ||
			!strings.Contains(log, "rows=500") || !strings.Contains(log, "context deadline exceeded") {
			t.Fatalf("timed out discovery: starts=%d log=%s", len(f.starts), log)
		}
		f.tick(t.Context())
		if !slices.Equal(cursors, []int64{0, 500, 0, 500}) || len(f.starts) != 200 {
			t.Fatalf("replay cursors=%v starts=%d", cursors, len(f.starts))
		}
	})
}
