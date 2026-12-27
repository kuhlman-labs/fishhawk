package receiptcutover

import (
	"context"
	"errors"
	"io"
	"math"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// Each case owns its clock and all goroutines, including the watchdog.
// For exact boundary samples move the reading without dispatching a timer.
// For independent expiry advance the entire bubble with time.Sleep.
func budgetTrial(t *testing.T, name string, run func(*testing.T)) {
	t.Helper()
	t.Run(name, func(t *testing.T) { synctest.Test(t, run) })
}

// synctest deliberately omits Go's monotonic field. Its virtual time is
// itself monotonic. Supply both domains from that one controlled source.
func trialBudget(ctx context.Context, a attempt) *budget {
	return startBudgetWithClock(ctx, a, func() clockSample {
		now := time.Now()
		return clockSample{certain: true, instant: now, wall: now}
	})
}

func setReading(b *budget, sample clockSample) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.read = func() clockSample { return sample }
}

func atElapsed(b *budget, elapsed time.Duration) {
	now := b.acquisitionEvidence().Started.Add(elapsed)
	setReading(b, clockSample{certain: true, instant: now, wall: now.Round(0)})
}

func requireWindow(t *testing.T, w budgetWindow, err error, remaining, total time.Duration, deadline time.Time) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := w.callContext()
	defer cancel()
	d, ok := ctx.Deadline()
	if !ok || !d.Equal(deadline) || w.remaining != remaining || w.total != total || ctx.Err() != nil {
		t.Fatalf("window remaining=%s total=%s deadline=%v err=%v, want %s %s %v", w.remaining, w.total, d, ctx.Err(), remaining, total, deadline)
	}
}

func TestCutoverBudget(t *testing.T) {
	const s = time.Second
	limits := attempt{Acquisition: 4 * s, Total: 9 * s}
	t.Run("host_clock", func(t *testing.T) {
		b := startBudget(t.Context(), attempt{Acquisition: timescale.D(10 * s), Total: timescale.D(20 * s)})
		defer b.stop()
		if _, err := b.acquiring(); err != nil {
			t.Fatal(err)
		}
	})
	budgetTrial(t, "missing_initial_monotonic", func(t *testing.T) {
		b := startBudget(t.Context(), limits)
		defer b.stop()
		atElapsed(b, s)
		if _, err := b.acquiring(); !errors.Is(err, errClock) {
			t.Fatalf("accepted start without monotonic time: %v", err)
		}
	})
	for _, tc := range []struct {
		name    string
		a       attempt
		bound   time.Duration
		want    error
		install bool
	}{
		{"acquisition", limits, 4 * s, errAcquisition, false},
		{"total_first", attempt{Acquisition: 9 * s, Total: 4 * s}, 4 * s, errTotal, false},
		{"installation", limits, 9 * s, errTotal, true},
	} {
		for _, delta := range []time.Duration{-1, 0, 1} {
			budgetTrial(t, tc.name+"/"+delta.String(), func(t *testing.T) {
				start := time.Now()
				b := trialBudget(t.Context(), tc.a)
				defer b.stop()
				if tc.install {
					atElapsed(b, s)
					if err := b.acquired(); err != nil {
						t.Fatal(err)
					}
				}
				atElapsed(b, tc.bound+delta)
				var err error
				var w budgetWindow
				if tc.install {
					w, err = b.installing()
				} else {
					err = b.acquired()
				}
				ev := b.acquisitionEvidence()
				if delta >= 0 {
					if !errors.Is(err, tc.want) || ev.Complete != tc.install || w.ctx != nil {
						t.Fatalf("forbidden phase admitted or wrong refusal: error=%v evidence=%+v", err, ev)
					}
					return
				}
				elapsed := tc.bound + delta
				if tc.install {
					requireWindow(t, w, err, 1, 1, start.Add(tc.bound))
					elapsed = s
				}
				if err != nil || ev != (acquisitionEvidence{start, elapsed, true}) {
					t.Fatalf("timely evidence=%+v err=%v", ev, err)
				}
			})
		}
	}

	budgetTrial(t, "both_exhausted", func(t *testing.T) {
		b := trialBudget(t.Context(), limits)
		defer b.stop()
		atElapsed(b, 10*s)
		if err := b.acquired(); !errors.Is(err, errAcquisition) {
			t.Fatalf("missed first deadline: %v", err)
		}
	})
	budgetTrial(t, "before_dial", func(t *testing.T) {
		b := trialBudget(t.Context(), limits)
		defer b.stop()
		atElapsed(b, 4*s)
		dials := 0
		_, err := b.acquiring()
		if err == nil {
			dials++
		}
		if dials != 0 || !errors.Is(err, errAcquisition) {
			t.Fatalf("dials=%d after pre-dial delay, err=%v", dials, err)
		}
	})
	budgetTrial(t, "cumulative", func(t *testing.T) {
		start := time.Now()
		b := trialBudget(t.Context(), limits)
		defer b.stop()
		for _, elapsed := range []time.Duration{0, s, 3 * s} {
			atElapsed(b, elapsed)
			w, err := b.acquiring()
			requireWindow(t, w, err, 4*s-elapsed, 9*s-elapsed, start.Add(4*s))
		}
		atElapsed(b, 4*s)
		if err := b.acquired(); !errors.Is(err, errAcquisition) || b.acquisitionEvidence().Complete {
			t.Fatalf("cumulative waits crossed into installation: %v", err)
		}
	})
	budgetTrial(t, "past_acquisition", func(t *testing.T) {
		start := time.Now()
		b := trialBudget(t.Context(), limits)
		defer b.stop()
		atElapsed(b, 2*s)
		if err := b.acquired(); err != nil {
			t.Fatal(err)
		}
		atElapsed(b, 6*s)
		w, err := b.installing()
		requireWindow(t, w, err, 3*s, 3*s, start.Add(9*s))
		if err := b.acquired(); !errors.Is(err, errPhase) || b.acquisitionEvidence().Elapsed != 2*s {
			t.Fatalf("duplicate completion replaced evidence: %v", err)
		}
	})
	for _, tc := range []struct {
		name       string
		begin, end time.Duration
	}{
		{"additional_timely", 2 * s, 3 * s},
		{"additional_late_start", 4 * s, 5 * s},
		{"additional_late_reply", 3 * s, 4 * s},
	} {
		budgetTrial(t, tc.name, func(t *testing.T) {
			start := time.Now()
			b := trialBudget(t.Context(), limits)
			defer b.stop()
			atElapsed(b, s)
			if err := b.acquired(); err != nil {
				t.Fatal(err)
			}
			atElapsed(b, tc.begin)
			w, err := b.acquiring()
			if b.acquisitionEvidence().Complete {
				t.Fatal("old proof still authorizes installation with a pending lock")
			}
			if tc.begin >= 4*s {
				if !errors.Is(err, errAcquisition) {
					t.Fatalf("late lock submitted: %v", err)
				}
				return
			}
			requireWindow(t, w, err, 4*s-tc.begin, 9*s-tc.begin, start.Add(4*s))
			atElapsed(b, tc.end)
			err = b.acquired()
			ev := b.acquisitionEvidence()
			if tc.end >= 4*s {
				if !errors.Is(err, errAcquisition) || ev.Complete || ev.Elapsed != s {
					t.Fatalf("late lock authorized installation: %+v err=%v", ev, err)
				}
			} else if err != nil || ev != (acquisitionEvidence{start, tc.end, true}) {
				t.Fatalf("last lock evidence=%+v err=%v", ev, err)
			}
		})
	}
	budgetTrial(t, "missing_completion", func(t *testing.T) {
		b := trialBudget(t.Context(), limits)
		defer b.stop()
		if w, err := b.installing(); !errors.Is(err, errPhase) || w.ctx != nil {
			t.Fatalf("installation without lock sample: %v", err)
		}
		if err := b.acquired(); !errors.Is(err, errPhase) {
			t.Fatalf("failed phase revived: %v", err)
		}
	})
	budgetTrial(t, "clock_disagreement", func(t *testing.T) {
		start := time.Now()
		b := trialBudget(t.Context(), limits)
		defer b.stop()
		setReading(b, clockSample{certain: true, instant: start.Add(s), wall: start.Round(0).Add(2 * s)})
		w, err := b.acquiring()
		requireWindow(t, w, err, 2*s, 7*s, start.Add(3*s))
		// The monotonic clock advances faster now. Preserve the earlier pause.
		setReading(b, clockSample{certain: true, instant: start.Add(2 * s), wall: start.Round(0).Add(2 * s)})
		w, err = b.acquiring()
		requireWindow(t, w, err, s, 6*s, start.Add(3*s))
		setReading(b, clockSample{certain: true, instant: start.Add(3 * s), wall: start.Round(0).Add(3 * s)})
		if err := b.acquired(); !errors.Is(err, errAcquisition) {
			t.Fatalf("clock disagreement refunded a pause: %v", err)
		}
	})
	for _, name := range []string{"missing_sample", "missing_wall", "uncertain_monotonic", "monotonic_regression", "wall_regression"} {
		budgetTrial(t, name, func(t *testing.T) {
			start := time.Now()
			b := trialBudget(t.Context(), limits)
			defer b.stop()
			atElapsed(b, s)
			if _, err := b.acquiring(); err != nil {
				t.Fatal(err)
			}
			next := clockSample{certain: true, instant: start.Add(2 * s), wall: start.Round(0).Add(2 * s)}
			switch name {
			case "missing_sample":
				next = clockSample{}
			case "missing_wall":
				next.wall = time.Time{}
			case "uncertain_monotonic":
				next.certain = false
			case "monotonic_regression":
				next.instant = start
			case "wall_regression":
				next.wall = start.Round(0)
			}
			setReading(b, next)
			if err := b.acquired(); !errors.Is(err, errClock) || b.acquisitionEvidence().Complete {
				t.Fatalf("bad clock accepted for acquisition: %v", err)
			}
			atElapsed(b, 3*s)
			if err := b.acquired(); !errors.Is(err, errClock) {
				t.Fatalf("uncertain interval revived: %v", err)
			}
		})
	}
	for _, tc := range []struct {
		name      string
		left, cap time.Duration
		ms        int32
	}{
		{"floor", 3*time.Millisecond - 1, 0, 2},
		{"minimum", time.Millisecond, 0, 1},
		{"shorter", s, 17 * time.Millisecond, 17},
		{"looser", s, 2 * s, 1000},
		{"maximum", math.MaxInt64, 0, math.MaxInt32},
		{"exhausted", 0, 0, 0},
		{"negative", -s, 0, 0},
		{"fraction", time.Millisecond - 1, 0, 0},
		{"short_cap", s, time.Millisecond - 1, 0},
		{"negative_cap", s, -s, 0},
	} {
		t.Run("wait/"+tc.name, func(t *testing.T) {
			ms, err := (budgetWindow{remaining: tc.left}).waitMillis(tc.cap)
			if ms != tc.ms || (tc.ms == 0 && !errors.Is(err, errWait)) || (tc.ms > 0 && err != nil) {
				t.Fatalf("wait=%dms err=%v, want %dms (zero must refuse)", ms, err, tc.ms)
			}
		})
	}

	stamp := pgtype.Timestamptz{Time: time.Date(2041, 7, 1, 0, 0, 0, 42000, time.UTC), Valid: true}
	budgetTrial(t, "server_cutoff", func(t *testing.T) {
		b := trialBudget(t.Context(), limits)
		defer b.stop()
		atElapsed(b, s)
		if _, err := b.acquiring(); err != nil {
			t.Fatal(err)
		}
		atElapsed(b, 2*s+1)
		w, err := b.serverCutoff(stamp)
		want := stamp.Time.Add(7*s - time.Microsecond)
		if err != nil || w.sample != stamp.Time || w.cutoff != want {
			t.Fatalf("server interval=%+v err=%v, want original sample through %v", w, err, want)
		}
	})
	for _, name := range []string{"null", "zero", "infinite", "sub_microsecond", "expired"} {
		budgetTrial(t, "server/"+name, func(t *testing.T) {
			b := trialBudget(t.Context(), attempt{Acquisition: 10 * s, Total: 9 * s})
			defer b.stop()
			bad, want := stamp, errServerTime
			switch name {
			case "null":
				bad.Valid = false
			case "zero":
				bad.Time = time.Time{}
			case "infinite":
				bad.InfinityModifier = pgtype.Infinity
			case "sub_microsecond":
				atElapsed(b, 9*s-1)
			case "expired":
				atElapsed(b, 9*s)
				want = errTotal
			}
			if w, err := b.serverCutoff(bad); !errors.Is(err, want) || w != (serverWindow{}) {
				t.Fatalf("invalid server cutoff returned %+v, err=%v", w, err)
			}
		})
	}
	for _, name := range []string{"delay_after_final_reply", "canceled", "timely"} {
		budgetTrial(t, "commit/"+name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			b := trialBudget(ctx, limits)
			defer b.stop()
			atElapsed(b, s)
			if err := b.acquired(); err != nil {
				t.Fatal(err)
			}
			atElapsed(b, 8*s)
			if _, err := b.installing(); err != nil {
				t.Fatal(err)
			}
			wantSends := 0
			var want error
			switch name {
			case "delay_after_final_reply":
				atElapsed(b, 9*s)
				want = errTotal
			case "canceled":
				cancel()
				want = context.Canceled
			case "timely":
				wantSends = 1
			}
			sends := 0
			if _, err := b.installing(); err == nil {
				sends++
			} else if !errors.Is(err, want) {
				t.Fatalf("wrong pre-commit error: %v", err)
			}
			if sends != wantSends {
				t.Fatalf("commit sends=%d, want %d", sends, wantSends)
			}
		})
	}
}

// pgx's DialFunc gets an in-process transport with no server-side timers.
// The peer can only observe EOF when the client actually closes the pipe.
type watchedPipe struct {
	net.Conn
	closes atomic.Int32
	hold   chan struct{}
}

func (p *watchedPipe) Close() error {
	p.closes.Add(1)
	if p.hold != nil {
		<-p.hold
	}
	return p.Conn.Close()
}

func dialPipe(t *testing.T, b *budget, hold chan struct{}) (*watchedPipe, net.Conn, error) {
	t.Helper()
	client, peer := net.Pipe()
	t.Cleanup(func() {
		_ = client.Close()
		_ = peer.Close()
	})
	p := &watchedPipe{Conn: client, hold: hold}
	var dial pgconn.DialFunc = func(context.Context, string, string) (net.Conn, error) {
		return p, nil
	}
	var wrapped pgconn.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		if err := b.bindTransport(conn); err != nil {
			return nil, err
		}
		return conn, nil
	}
	_, err := wrapped(t.Context(), "pipe", "owner")
	return p, peer, err
}

func TestCutoverWatchdog(t *testing.T) {
	unit := timescale.D(3*time.Second + 137*time.Millisecond)
	limits := attempt{Acquisition: 2 * unit, Total: 4 * unit}
	for _, name := range []string{"stalled_acquisition", "simultaneous_handoff", "total_first", "after_handoff", "additional_lock", "canceled", "suspend"} {
		budgetTrial(t, name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			a := limits
			expiry, want := a.Acquisition, errAcquisition
			if name == "total_first" {
				a.Total = unit
				expiry, want = unit, errTotal
			}
			start := time.Now()
			b := trialBudget(ctx, a)
			defer b.stop()
			client, peer, err := dialPipe(t, b, nil)
			if err != nil {
				t.Fatal(err)
			}
			w, err := b.acquiring()
			requireWindow(t, w, err, expiry, a.Total, start.Add(expiry))
			if name == "after_handoff" || name == "additional_lock" {
				time.Sleep(unit)
				if err := b.acquired(); err != nil {
					t.Fatal(err)
				}
				if name == "after_handoff" {
					expiry, want = a.Total, errTotal
				} else if _, err := b.acquiring(); err != nil {
					t.Fatal(err)
				}
			}
			// No active call context and no owner operation during the stall.
			read := make(chan error, 1)
			go func() {
				_, err := peer.Read(make([]byte, 1))
				read <- err
			}()
			synctest.Wait()
			switch name {
			case "canceled":
				want = context.Canceled
				cancel()
			case "suspend":
				setReading(b, clockSample{certain: true, instant: start, wall: start.Round(0).Add(expiry)})
				time.Sleep(time.Second)
			default:
				time.Sleep(expiry - time.Since(start) - 1)
				synctest.Wait()
				if client.closes.Load() != 0 || b.ctx.Err() != nil {
					t.Fatal("watchdog fired before original deadline")
				}
				time.Sleep(time.Nanosecond)
			}
			if name == "simultaneous_handoff" {
				if err := b.acquired(); !errors.Is(err, errAcquisition) || b.acquisitionEvidence().Complete {
					t.Fatalf("handoff won at equality: %v", err)
				}
			}
			synctest.Wait()
			select {
			case err := <-read:
				if !errors.Is(err, io.EOF) {
					t.Fatalf("peer saw %v, want EOF", err)
				}
			default:
				t.Fatal("peer still blocked at watchdog expiry")
			}
			if client.closes.Load() != 1 || b.ctx.Err() == nil {
				t.Fatalf("watchdog closes=%d cancellation=%v", client.closes.Load(), b.ctx.Err())
			}
			if name == "after_handoff" {
				_, err = b.installing()
				if ev := b.acquisitionEvidence(); ev != (acquisitionEvidence{start, unit, true}) {
					t.Fatalf("lost acquisition evidence: %+v", ev)
				}
			} else {
				_, err = b.acquiring()
			}
			if !errors.Is(err, want) {
				t.Fatalf("expiry=%v, want %v", err, want)
			}
		})
	}
	budgetTrial(t, "uncertain_during_call", func(t *testing.T) {
		b := trialBudget(t.Context(), limits)
		defer b.stop()
		p, _, err := dialPipe(t, b, nil)
		if err != nil {
			t.Fatal(err)
		}
		w, err := b.acquiring()
		if err != nil {
			t.Fatal(err)
		}
		call, cancel := w.callContext()
		defer cancel()
		setReading(b, clockSample{})
		time.Sleep(time.Second)
		synctest.Wait()
		if call.Err() != context.Canceled || p.closes.Load() != 1 {
			t.Fatalf("call survived missing reading: err=%v closes=%d", call.Err(), p.closes.Load())
		}
	})
	budgetTrial(t, "late_dial", func(t *testing.T) {
		b := trialBudget(t.Context(), limits)
		defer b.stop()
		time.Sleep(limits.Acquisition)
		synctest.Wait()
		p, _, err := dialPipe(t, b, nil)
		if !errors.Is(err, errAcquisition) || p.closes.Load() != 1 {
			t.Fatalf("dial escaped expiry: closes=%d err=%v", p.closes.Load(), err)
		}
	})
	budgetTrial(t, "stop", func(t *testing.T) {
		b := trialBudget(t.Context(), limits)
		p, _, err := dialPipe(t, b, nil)
		if err != nil {
			t.Fatal(err)
		}
		b.stop()
		time.Sleep(limits.Total)
		synctest.Wait()
		if p.closes.Load() != 0 || b.ctx.Err() == nil {
			t.Fatalf("stopped watchdog closes=%d cancellation=%v", p.closes.Load(), b.ctx.Err())
		}
	})
	budgetTrial(t, "join_close", func(t *testing.T) {
		b := trialBudget(t.Context(), limits)
		hold := make(chan struct{})
		_, _, err := dialPipe(t, b, hold)
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(limits.Acquisition)
		synctest.Wait()
		returned := make(chan struct{})
		go func() {
			b.stop()
			close(returned)
		}()
		synctest.Wait()
		select {
		case <-returned:
			t.Error("stop returned during transport close")
		default:
		}
		close(hold)
		synctest.Wait()
		select {
		case <-returned:
		default:
			t.Fatal("stop failed to join watchdog")
		}
	})
	for _, name := range []string{"expiry_first", "reply_first", "reply_before_late_evaluation"} {
		budgetTrial(t, "commit/"+name, func(t *testing.T) {
			b := trialBudget(t.Context(), limits)
			defer b.stop()
			p, peer, err := dialPipe(t, b, nil)
			if err != nil {
				t.Fatal(err)
			}
			time.Sleep(unit)
			if err := b.acquired(); err != nil {
				t.Fatal(err)
			}
			time.Sleep(2 * unit)
			w, err := b.installing()
			requireWindow(t, w, err, unit, unit, b.acquisitionEvidence().Started.Add(limits.Total))
			if name == "expiry_first" {
				// No positive reply by the original total deadline.
				time.Sleep(unit)
				synctest.Wait()
				if p.closes.Load() != 1 || b.acknowledgeCommit() {
					t.Fatalf("expiry lost to late reply: closes=%d", p.closes.Load())
				}
				return
			}
			go func() { _, _ = peer.Write([]byte{1}) }()
			var reply [1]byte
			if _, err := io.ReadFull(p, reply[:]); err != nil || reply[0] != 1 {
				t.Fatalf("commit reply=%v err=%v", reply, err)
			}
			if name == "reply_before_late_evaluation" {
				// Advance the sample past total after receipt, with the timer
				// deliberately undispatched. Do not reclassify a known commit.
				atElapsed(b, limits.Total+unit)
			}
			if !b.acknowledgeCommit() {
				t.Fatal("positive reply discarded")
			}
			time.Sleep(2 * unit)
			synctest.Wait()
			if p.closes.Load() != 0 {
				t.Fatal("callback survived positive acknowledgment")
			}
		})
	}
}
