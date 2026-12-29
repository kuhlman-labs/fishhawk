package receiptcutover

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// Each query costs one nanosecond to start and two more to drain.
// Script only the obstacle under test. Later replies succeed by default.
type receiptObsScript struct {
	sessionSQL
	b                receiptObsBinding
	o                *receiptObserver
	terminal         receiptObsTerminal
	visibility, heap receiptObsRows
	live, locked     bool
	xid              string
	calls            []string
	sequence         uint64
	now              time.Duration
	closes           int
	onRead           func(int, *receiptObsRows)
}

func receiptObsNewScript(t *testing.T) *receiptObsScript {
	t.Helper()
	a := attempt{"primary EU", uuid.New(), time.Millisecond, 2 * time.Millisecond, release{"v1.2.3", releaseSHA, 141}}
	owner := sessionIdentity{"tcp", "peer", "cutover", "owner", "owner", 23, receiptObsTimestamp(10).Time}
	b := receiptObsBinding{reservation{a, testIssuer, testObserver, true, true, true, cleanHistory(a.Service)}, owner, time.Now()}
	q := &receiptObsScript{b: b, xid: "71"}
	q.terminal = receiptObsTerminal{result{committed, owner.PID, owner.BackendStart, acquisitionEvidence{Started: b.started}}, receiptObsTimestamp(12).Time}
	q.visibility.data = [][]any{{true, false, "off"}}
	q.heap.data = [][]any{{true, a.Service, a.Release.Migration, a.ObservationID, receiptObsTimestamp(12), owner.PID, receiptObsTimestamp(10), "71"}}
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	s := &receiptObsSession{ctx: ctx, cancel: cancel, q: q, owner: owner, closeConn: func(context.Context) error { q.closes++; return nil }}
	c := receiptObsLiveClock(b.started)
	c.origin.errorBound = 0
	c.read = func() receiptObsSample {
		q.sequence++
		now := b.started.Add(q.now)
		return receiptObsSample{clockSample{now, now.Round(0), true}, q.sequence, 0, true, true}
	}
	s.timeline = receiptObsRequireTimeline(t, b.started, c)
	q.o = &receiptObserver{binding: b, session: s}
	return q
}

func (q *receiptObsScript) Query(_ context.Context, sql string, _ ...any) (pgx.Rows, error) {
	q.calls = append(q.calls, sql)
	q.now++
	r := &receiptObsRows{}
	switch sql {
	case receiptObsInventorySQL:
		for i, name := range []string{"operator_action_receipts", "receipt_cutover_observation", "run_terminal_clocks", "runs", "schema_migrations"} {
			r.data = append(r.data, []any{uint32(7), name, uint32(i + 1)})
		}
	case receiptObsActivitySQL:
		if q.live {
			r.data = [][]any{{q.b.owner.PID, uint32(7), "owner", receiptObsTimestamp(10), q.xid}}
		}
	case receiptObsLocksSQL:
		r.data = [][]any{{true, int64(0)}}
		if q.locked {
			r.data = [][]any{{true, int64(2)},
				{false, int64(0), q.b.owner.PID, "relation", uint32(7), uint32(4), "ShareRowExclusiveLock", true, "3/8", ""},
				{false, int64(0), q.b.owner.PID, "transactionid", uint32(0), uint32(0), "ExclusiveLock", true, "3/8", q.xid}}
		}
	case receiptObsVisibilitySQL:
		r = &q.visibility
	case receiptObsObservationSQL:
		r = &q.heap
	default:
		panic("unexpected SQL: " + sql)
	}
	r.i = 0
	r.drain = func() { q.now += 2 }
	if q.onRead != nil {
		q.onRead(len(q.calls), r)
	}
	return r, r.query
}

func (q *receiptObsScript) sample(t *testing.T) {
	t.Helper()
	if err := sampleReceiptObserver(q.o); err != nil {
		t.Fatal(err)
	}
}

// Start the finish trace after a real scripted grant. Keep elapsed time
// and stamp sequence continuous across the sample and finish.
func (q *receiptObsScript) witness(t *testing.T) {
	t.Helper()
	q.live, q.locked = true, true
	q.sample(t)
	q.live, q.locked = false, false
	q.calls = nil
}

func (q *receiptObsScript) finish() receiptObsEvidence {
	return finishReceiptObserver(q.o, q.b, q.terminal)
}

func (q *receiptObsScript) requireStopped(t *testing.T) {
	t.Helper()
	n := len(q.calls)
	q.onRead = nil
	q.live, q.locked = false, false
	q.heap = receiptObsRows{data: [][]any{{true, q.b.Attempt.Service, q.b.Attempt.Release.Migration, q.b.Attempt.ObservationID,
		receiptObsTimestamp(12), q.b.owner.PID, receiptObsTimestamp(10), "71"}}}
	err := sampleReceiptObserver(q.o)
	ev := q.finish()
	if err == nil || ev != (receiptObsEvidence{}) || len(q.calls) != n {
		t.Fatalf("reused observer: sample=%v released=%t extra reads=%d", err, ev.released, len(q.calls)-n)
	}
}

func TestObserverEvidence(t *testing.T) {
	t.Run("setup", receiptObsSetupTest)
	t.Run("read-order", receiptObsOrderTest)
	t.Run("first-grant", receiptObsFirstGrantTest)
	t.Run("continuity", receiptObsContinuityTest)
	t.Run("terminal", receiptObsTerminalTest)
	t.Run("pending-then-clear", receiptObsPendingTest)
	t.Run("clearance", receiptObsClearanceTest)
	t.Run("outcomes", receiptObsOutcomesTest)
}

func receiptObsSetupTest(t *testing.T) {
	for _, name := range []string{"binding", "timeline", "dial", "gap"} {
		t.Run(name, func(t *testing.T) {
			q := receiptObsNewScript(t)
			b := q.b
			dials := 0
			c := receiptObsLiveClock(b.started)
			c.read = q.o.session.timeline.read
			in := receiptObsSetup{record: b.reservation, intended: b.Attempt, issuer: testIssuer, observer: testObserver,
				owner: b.owner, started: b.started, clock: c, lifetime: timescale.D(12 * time.Second),
				dsn: "postgres://owner@localhost/cutover?search_path=public", verifier: &receiptObsProof{}}
			in.factory.connect = func(context.Context, *pgx.ConnConfig) (*pgx.Conn, error) {
				dials++
				return nil, errors.New("unavailable")
			}
			wantDials, wantStamps := 0, uint64(0)
			switch name {
			case "binding":
				in.observer += "x"
			case "timeline":
				in.clock.covered = false
			case "gap":
				q.now = c.maxGap + 1
				wantStamps = 1
			case "dial":
				wantDials, wantStamps = 1, 2
			}
			got, err := openReceiptObserver(t.Context(), in)
			if err == nil || got != nil || dials != wantDials || q.sequence != wantStamps {
				t.Fatalf("open=%t err=%v dials=%d stamps=%d", got != nil, err, dials, q.sequence)
			}
		})
	}
	q := receiptObsNewScript(t)
	if err := closeReceiptObserver(q.o); err != nil || q.closes != 1 {
		t.Fatalf("closes=%d err=%v", q.closes, err)
	}
	q.requireStopped(t)
}

func receiptObsOrderTest(t *testing.T) {
	t.Run("endpoint-errors", func(t *testing.T) {
		q := receiptObsNewScript(t)
		q.o.session.timeline.last.errorBound = 1
		q.now = 20
		q.live, q.locked = true, true
		q.sample(t)
		q.sample(t)
		q.live, q.locked = false, false
		ev := q.finish()
		if !ev.released || ev.releaseUpper != 75 || !ev.held.confirmed || ev.held.firstUpper != 33 || ev.held.confirmingLower != 34 {
			t.Fatalf("first=%s lower=%s upper=%s", ev.held.firstUpper, ev.held.confirmingLower, ev.releaseUpper)
		}
	})
	q := receiptObsNewScript(t)
	q.live, q.locked = true, true
	q.onRead = func(n int, r *receiptObsRows) {
		if q.sequence != uint64(2*n-1) {
			t.Errorf("read %d started at stamp %d", n, q.sequence)
		}
		r.drain = func() {
			if q.sequence != uint64(2*n-1) {
				t.Errorf("read %d drained at stamp %d", n, q.sequence)
			}
			q.now += 2
		}
	}
	q.sample(t)
	if h := q.o.held; h.confirmed || h.firstUpper != 12 || h.grant.xid != "71" || h.grant.lock.relation != 4 {
		t.Fatalf("first upper=%s confirmed=%t xid=%q oid=%d", h.firstUpper, h.confirmed, h.grant.xid, h.grant.lock.relation)
	}
	q.now = q.b.Attempt.Total - 4
	q.sample(t)
	if h := q.o.held; !h.confirmed || h.firstUpper != 12 || h.confirmingLower != q.b.Attempt.Total-1 || q.now <= q.b.Attempt.Total {
		t.Fatalf("first=%s lower=%s confirmed=%t now=%s", h.firstUpper, h.confirmingLower, h.confirmed, q.now)
	}
	q.live, q.locked = false, false
	ev := q.finish()
	if !ev.released || ev.releaseUpper != q.b.Attempt.Total+38 || q.sequence != 36 || ev.held != q.o.held {
		t.Fatalf("release=%t upper=%s stamps=%d held=%t", ev.released, ev.releaseUpper, q.sequence, ev.held.confirmed)
	}
	for n := 1; n <= 10; n++ {
		q := receiptObsNewScript(t)
		q.witness(t)
		q.onRead = func(i int, r *receiptObsRows) {
			if i == n {
				r.drain = func() { q.now += q.b.Attempt.Total + 2 }
			}
		}
		ev := q.finish()
		if !ev.released || ev.releaseUpper != q.b.Attempt.Total+42 {
			t.Fatalf("pause on read %d: released=%t upper=%s", n, ev.released, ev.releaseUpper)
		}
	}
}

func receiptObsFirstGrantTest(t *testing.T) {
	for _, tc := range []struct {
		name           string
		locks          []bool
		xmin           string
		status         receiptObsStatus
		held, released bool
	}{
		{"before-acquisition", []bool{false, true, true}, "71", receiptObsMatched, true, true},
		{"before-other-xmin", []bool{false, true}, "72", receiptObsMismatch, false, false},
		{"never-granted", []bool{false}, "71", receiptObsUnwitnessed, false, false},
		{"lost-other-xmin", []bool{true, false}, "72", receiptObsMismatch, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := receiptObsNewScript(t)
			q.live = true
			for _, locked := range tc.locks {
				q.locked = locked
				q.sample(t)
			}
			q.live, q.locked = false, false
			q.heap.data[0][7] = tc.xmin
			ev := q.finish()
			if ev.held.confirmed != tc.held || ev.readback.status != tc.status || ev.released != tc.released ||
				(ev.releaseUpper > 0) != tc.released || (tc.status == receiptObsUnwitnessed && ev.held != (receiptObsHeldEvidence{})) ||
				(tc.held && (ev.held.firstUpper != 24 || ev.held.confirmingLower != 27)) {
				t.Fatalf("held=%t first=%s lower=%s xid=%q status=%s released=%t upper=%s (check receiptcutover/README.md and postgres/docs/0139-receipt-cutover-observation.md)",
					ev.held.confirmed, ev.held.firstUpper, ev.held.confirmingLower, ev.held.grant.xid, ev.readback.status, ev.released, ev.releaseUpper)
			}
		})
	}
}

func receiptObsContinuityTest(t *testing.T) {
	for _, name := range []string{"first-only", "partial", "changed", "lost", "held-then-lost", "held-then-error", "exit", "departed", "xmin"} {
		t.Run(name, func(t *testing.T) {
			q := receiptObsNewScript(t)
			q.live, q.locked = true, true
			if name == "partial" {
				q.onRead = func(i int, r *receiptObsRows) {
					if i == 4 {
						r.stream = errors.New("last row")
					}
				}
				err := sampleReceiptObserver(q.o)
				if err == nil || q.o.held != (receiptObsHeldEvidence{}) {
					t.Fatalf("partial sample err=%v first=%s", err, q.o.held.firstUpper)
				}
				q.onRead = nil
				q.live, q.locked = false, false
				again := sampleReceiptObserver(q.o)
				ev := q.finish()
				if again == nil || ev.released || len(q.calls) != 4 {
					t.Fatalf("after partial read: sample=%v released=%t reads=%d", again, ev.released, len(q.calls))
				}
				return
			}
			q.sample(t)
			switch name {
			case "lost", "changed":
				if name == "lost" {
					q.locked = false
				} else {
					q.xid = "72"
				}
				q.sample(t)
				if q.o.held.confirmed {
					t.Fatal("confirmed interrupted grant")
				}
				q.locked, q.xid = true, "71"
				q.sample(t)
				q.sample(t)
			case "held-then-lost", "held-then-error":
				q.sample(t)
				q.locked = false
				if name == "held-then-error" {
					q.onRead = func(_ int, r *receiptObsRows) { r.query = errors.New("lost session") }
					if sampleReceiptObserver(q.o) == nil {
						t.Fatal("accepted lost session")
					}
					q.onRead = nil
				} else {
					q.sample(t)
				}
			case "exit", "departed":
				q.live, q.locked = false, false
				if name == "departed" {
					q.live = true
					q.onRead = func(n int, _ *receiptObsRows) {
						if n == 7 {
							q.live = false
						}
					}
				}
				q.sample(t)
				q.live = true
				if sampleReceiptObserver(q.o) == nil {
					t.Fatal("accepted owner reappearance")
				}
				return
			case "xmin":
				q.heap.data[0][7] = "72"
			}
			q.live, q.locked = false, false
			ev := q.finish()
			held := name == "held-then-lost" || name == "held-then-error"
			if ev.held.confirmed != held || ev.held.firstUpper != 12 || ev.held.grant.xid != "71" ||
				(held && ev.held.confirmingLower != 15) || ev.released != (name != "held-then-error" && name != "xmin") ||
				(name == "xmin" && ev.readback.status != receiptObsMismatch) || (name == "held-then-error" && len(q.calls) != 9) {
				t.Fatalf("confirmed=%t first=%s lower=%s xid=%q released=%t status=%s reads=%d", ev.held.confirmed, ev.held.firstUpper, ev.held.confirmingLower, ev.held.grant.xid, ev.released, ev.readback.status, len(q.calls))
			}
		})
	}
}

func receiptObsTerminalTest(t *testing.T) {
	for _, name := range []string{"intended", "pid", "start", "epoch", "refused", "nonterminal", "invalid"} {
		t.Run(name, func(t *testing.T) {
			q := receiptObsNewScript(t)
			q.live, q.locked = true, true
			q.sample(t)
			q.sample(t)
			q.live, q.locked = false, false
			b, term := q.b, q.terminal
			switch name {
			case "intended":
				b.Attempt.Total++
			case "pid":
				term.result.PID++
			case "start":
				term.result.BackendStart = term.result.BackendStart.Add(time.Microsecond)
			case "epoch":
				term.result.Acquisition.Started = b.started.Round(0)
			case "refused":
				term.result.Outcome = refused
			case "nonterminal":
				term.result.Outcome = ""
			case "invalid":
				term.result.Outcome = "running"
			}
			ev := finishReceiptObserver(q.o, b, term)
			if ev != (receiptObsEvidence{}) || len(q.calls) != 8 {
				t.Fatalf("rejected use: held=%t release=%t extra reads=%d", ev.held.confirmed, ev.released, len(q.calls)-8)
			}
			q.requireStopped(t)
		})
	}
}

func receiptObsPendingTest(t *testing.T) {
	for _, name := range []string{"live", "residual", "grant", "departed", "changed-result", "changed-instant", "canceled"} {
		t.Run(name, func(t *testing.T) {
			q := receiptObsNewScript(t)
			if name != "grant" {
				q.witness(t)
			}
			stamps := q.sequence
			q.live, q.locked = name != "residual", name == "residual" || name == "grant"
			if name == "departed" {
				q.onRead = func(n int, _ *receiptObsRows) {
					if n == 3 {
						q.live = false
					}
				}
			}
			session, timeline := q.o.session, q.o.session.timeline
			ev := q.finish()
			if !ev.pending || ev.released || ev.releaseUpper != 0 || len(q.calls) != 4 || q.sequence != stamps+8 || ev.readback.status != receiptObsUnavailable {
				t.Fatalf("pending=%t released=%t reads=%d stamps=%d", ev.pending, ev.released, len(q.calls), q.sequence)
			}
			if err := sampleReceiptObserver(q.o); err == nil || len(q.calls) != 4 {
				t.Fatalf("sample during pending: err=%v reads=%d", err, len(q.calls))
			}
			q.now += q.b.Attempt.Total
			q.live, q.locked = false, false
			switch name {
			case "changed-result":
				q.terminal.result.Outcome = unknown
			case "changed-instant":
				q.terminal.inserted = time.Time{}
			case "canceled":
				session.cancel()
			case "grant":
				if ev.held.grant.xid != "71" || ev.held.firstUpper != 12 || ev.held.confirmed {
					t.Fatalf("pending grant=%q first=%s confirmed=%t", ev.held.grant.xid, ev.held.firstUpper, ev.held.confirmed)
				}
				q.heap.data[0][7] = "72"
			}
			ev = q.finish()
			switch name {
			case "changed-result", "changed-instant", "canceled":
				if ev.pending || ev.released || len(q.calls) != 4 {
					t.Fatalf("resumed: pending=%t release=%t reads=%d", ev.pending, ev.released, len(q.calls))
				}
			case "grant":
				if ev.released || ev.readback.status != receiptObsMismatch {
					t.Fatalf("forgot pending grant: release=%t status=%s", ev.released, ev.readback.status)
				}
			default:
				if ev.pending || !ev.released || ev.releaseUpper != q.b.Attempt.Total+54 || len(q.calls) != 14 || q.sequence != stamps+28 || q.o.session != session || q.o.session.timeline != timeline {
					t.Fatalf("continued: pending=%t release=%t upper=%s reads=%d stamps=%d sameSession=%t sameTimeline=%t", ev.pending, ev.released, ev.releaseUpper, len(q.calls), q.sequence, q.o.session == session, q.o.session.timeline == timeline)
				}
			}
			q.requireStopped(t)
		})
	}
}

func receiptObsClearanceTest(t *testing.T) {
	// A failed reader currently zeros its reply. Isolate the error
	// prerequisite even if a later reader preserves the decoded data.
	t.Run("error-with-data", func(t *testing.T) {
		ev := receiptObsEvidence{readback: receiptObsReadback{status: receiptObsMatched}}
		last := receiptObsCheck{exited: true, interval: receiptObsInterval{after: receiptObsBounds{upper: 42}}}
		ev.receiptObsRelease(committed, last, errors.New("trailing error"))
		if ev.released || ev.releaseUpper != 0 {
			t.Fatalf("failed final check returned release=%t upper=%s", ev.released, ev.releaseUpper)
		}
	})
	for _, tc := range []struct {
		name  string
		read  int
		fault func(*receiptObsScript, *receiptObsRows)
	}{
		{"session", 1, func(_ *receiptObsScript, r *receiptObsRows) { r.query = errors.New("disconnect") }},
		{"partial", 4, func(_ *receiptObsScript, r *receiptObsRows) { r.stream = errors.New("late") }},
		{"skipped", 3, func(q *receiptObsScript, _ *receiptObsRows) { q.sequence++ }},
		{"regression", 4, func(q *receiptObsScript, _ *receiptObsRows) { q.now = 0 }},
		{"gap", 4, func(q *receiptObsScript, _ *receiptObsRows) { q.now += q.o.session.timeline.maxGap }},
		{"cancel", 10, func(q *receiptObsScript, r *receiptObsRows) { r.drain = q.o.session.cancel }},
		{"last-gap", 10, func(q *receiptObsScript, _ *receiptObsRows) { q.now += q.o.session.timeline.maxGap }},
		{"last-row", 10, func(_ *receiptObsScript, r *receiptObsRows) { r.stream = errors.New("late") }},
		{"last-pid", 10, func(q *receiptObsScript, r *receiptObsRows) {
			r.data = [][]any{{q.b.owner.PID, uint32(7), "owner", receiptObsTimestamp(11), ""}}
		}},
		{"last-lock", 10, func(q *receiptObsScript, _ *receiptObsRows) { q.locked = true }},
		{"last-live", 10, func(q *receiptObsScript, _ *receiptObsRows) { q.live = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := receiptObsNewScript(t)
			q.witness(t)
			q.onRead = func(n int, r *receiptObsRows) {
				at := tc.read
				if tc.name == "last-lock" || tc.name == "last-live" {
					at = 7 // change the source before the final inventory
				}
				if n == at {
					tc.fault(q, r)
				}
			}
			ev := q.finish()
			want := receiptObsUnavailable
			if tc.read > 6 {
				want = receiptObsMatched
			}
			if ev.pending || ev.released || ev.releaseUpper != 0 || len(q.calls) != tc.read || ev.readback.status != want {
				t.Fatalf("pending=%t release=%t upper=%s reads=%d row=%s", ev.pending, ev.released, ev.releaseUpper, len(q.calls), ev.readback.status)
			}
			q.requireStopped(t)
		})
	}
}

func receiptObsOutcomesTest(t *testing.T) {
	for _, tc := range []struct {
		outcome outcome
		status  receiptObsStatus
		release bool
	}{
		{committed, receiptObsMatched, true}, {unknown, receiptObsMatched, true}, {aborted, receiptObsMatched, false},
		{aborted, receiptObsMissing, false}, {unknown, receiptObsMissing, false}, {committed, receiptObsMissing, false},
		{committed, receiptObsMismatch, false}, {committed, receiptObsUnavailable, false},
	} {
		t.Run(string(tc.outcome)+"-"+string(tc.status), func(t *testing.T) {
			q := receiptObsNewScript(t)
			q.witness(t)
			held := q.o.held
			q.terminal.result.Outcome = tc.outcome
			check := []string{receiptObsInventorySQL, receiptObsActivitySQL, receiptObsLocksSQL, receiptObsActivitySQL}
			want := slices.Concat(check, []string{receiptObsVisibilitySQL, receiptObsObservationSQL}, check)
			switch tc.status {
			case receiptObsMissing:
				q.heap.data = nil
			case receiptObsMismatch:
				q.terminal.inserted = q.terminal.inserted.Add(time.Microsecond)
			case receiptObsUnavailable:
				q.heap.stream = errors.New("truncated")
				want = want[:6]
			}
			original := q.terminal
			ev := q.finish()
			if ev.pending || ev.released != tc.release || (!tc.release && ev.releaseUpper != 0) || ev.readback.status != tc.status ||
				q.terminal != original || ev.binding != q.b || ev.held != held || !slices.Equal(q.calls, want) {
				t.Fatalf("pending=%t release=%t upper=%s row=%s reads=%d first=%s", ev.pending, ev.released, ev.releaseUpper, ev.readback.status, len(q.calls), ev.held.firstUpper)
			}
			q.requireStopped(t)
		})
	}
	var fields []string
	for _, f := range reflect.VisibleFields(reflect.TypeFor[receiptObsEvidence]()) {
		fields = append(fields, f.Name)
	}
	if !slices.Equal(fields, []string{"binding", "held", "readback", "releaseUpper", "released", "pending"}) {
		t.Fatalf("review measurement-only evidence fields %v", fields)
	}
}
