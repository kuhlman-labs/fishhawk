package receiptcutover

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// Keep real elapsed time without exposing unrelated trials to wall steps.
// Each budget anchors on its first read. Observers supply the pre-dial epoch.
func newTestReader(underlying func() clockSample, origin *clockSample) func() clockSample {
	if underlying == nil {
		underlying = readClock
	}
	var first clockSample
	anchored := origin != nil
	if anchored {
		first = *origin
	}
	return func() clockSample {
		now := underlying()
		if !anchored {
			first, anchored = now, true
		}
		now.wall = first.wall.Add(now.instant.Sub(first.instant))
		return now
	}
}

func startTestBudget(ctx context.Context, v attempt) *budget {
	var c trialClock
	return c.start(ctx, v)
}

func requireProjectedWall(t *testing.T, first, now clockSample) {
	t.Helper()
	want := first.wall.UnixNano() + now.instant.Sub(first.instant).Nanoseconds()
	if got := now.wall.UnixNano(); got != want {
		t.Fatalf("receiptcutover/README.md clock projection: wall=%dns want=%dns (difference %+dns)", got, want, got-want)
	}
}

func TestCutoverDefaultClock(t *testing.T) {
	t.Run("default", func(t *testing.T) {
		var c trialClock
		b := c.start(t.Context(), attempt{Acquisition: cutoverWindow(), Total: 2 * cutoverWindow()})
		defer b.stop()
		b.mu.Lock()
		defer b.mu.Unlock()
		first := c.last
		for range 100 {
			if _, err := b.sampleLocked(); err != nil {
				t.Fatal(err)
			}
			requireProjectedWall(t, first, c.last)
		}
	})

	for _, tc := range []struct {
		name        string
		first, next int64
		certain     bool
		rawErr      error
		rawElapsed  time.Duration
	}{
		{"backward", 100, 98, true, errClock, 0},
		{"forward", 100, 110, true, nil, 10},
		{"fresh", 900, 901, true, nil, 3},
		{"uncertain", 100, 102, false, errClock, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := &fixture{dsn: "postgres://owner@127.0.0.1/clone?sslmode=disable"}
			a := newDriverTrial(t, db)
			var pair [2]clockSample
			var calls, directCalls int
			a.clock.underlying = func() clockSample {
				if calls == 0 {
					start := time.Now()
					pair[0] = clockSample{start, time.Unix(0, tc.first), true}
					pair[1] = clockSample{start.Add(3), time.Unix(0, tc.next), tc.certain}
				}
				calls++
				return pair[calls-1]
			}
			direct := func() clockSample {
				directCalls++
				return pair[directCalls-1]
			}
			type result struct {
				err, canceled error
				evidence      acquisitionEvidence
			}
			snapshot := func(b *budget) result {
				defer b.stop()
				err := b.acquired()
				return result{err, b.ctx.Err(), b.acquisitionEvidence()}
			}
			var got, raw result
			synctest.Test(t, func(t *testing.T) {
				got = snapshot(a.driver.start(t.Context(), a.want))
				raw = snapshot(startBudgetWithClock(t.Context(), a.want, direct))
			})
			want := result{evidence: acquisitionEvidence{pair[0].instant, 3, true}}
			if !tc.certain {
				want = result{errClock, context.Canceled, acquisitionEvidence{Started: pair[0].instant}}
			}
			last := pair[1]
			last.wall = time.Unix(0, tc.first+3)
			if calls != 2 || a.clock.prev != pair[0] || a.clock.last != last || got != want {
				t.Errorf("reads=%d previous=%+v last=%+v acquisition=%+v want=%+v", calls, a.clock.prev, a.clock.last, got, want)
			}
			wantRaw := result{err: tc.rawErr, evidence: acquisitionEvidence{pair[0].instant, tc.rawElapsed, tc.rawErr == nil}}
			if tc.rawErr != nil {
				wantRaw.canceled = context.Canceled
			}
			if directCalls != 2 || raw != wantRaw {
				t.Errorf("raw reads=%d acquisition=%+v want=%+v", directCalls, raw, wantRaw)
			}
		})
	}
}

func TestObserverDefaultClock(t *testing.T) {
	t.Run("default", func(t *testing.T) {
		c := receiptObsLiveClock(time.Now())
		for range 100 {
			requireProjectedWall(t, c.origin.clockSample, c.read().clockSample)
		}
	})

	t.Run("handoff", func(t *testing.T) {
		const ms = time.Millisecond
		start := time.Now()
		wall := start.Round(0)
		pair := [...]clockSample{
			{start.Add(3 * ms), wall.Add(ms), true},
			{start.Add(6 * ms), wall.Add(ms - 2), true},
		}
		reads := 0
		source := func() clockSample {
			reads++
			return pair[reads-1]
		}
		first := receiptObsLiveClock(start, receiptObsInput{underlying: source}).read()
		c := receiptObsLiveClock(start, receiptObsInput{underlying: source, first: &first.clockSample})
		line := receiptObsRequireTimeline(t, start, c)
		if c.origin.sequence != 0 || c.origin.errorBound != ms || reads != 1 {
			t.Fatalf("origin=%+v reads=%d", c.origin, reads)
		}
		var stamps [2]receiptObsSample
		for i, want := range []receiptObsBounds{{ms, 5 * ms}, {2 * ms, 10 * ms}} {
			got, ok := line.receiptObsStamp()
			s := line.last
			stamps[i] = s
			if !ok || got != want || reads != i+1 || s.sequence != uint64(i+1) || s.errorBound != ms ||
				!s.receiptObsValid() || s.instant != pair[i].instant || s.wall != wall.Add(time.Duration(i+1)*3*ms) ||
				(i == 0 && s != first) {
				t.Errorf("stamp %d wall=%s reads=%d bounds=%+v valid=%t want=%+v", i+1, s.wall.Sub(wall), reads, got, ok, want)
			}
		}

		// Replay with identical evidence except for the unprojected readings.
		raw := c
		n := 0
		raw.read = func() receiptObsSample {
			s := stamps[n]
			s.clockSample = pair[n]
			n++
			return s
		}
		line = receiptObsRequireTimeline(t, start, raw)
		receiptObsRequireStamp(t, line, receiptObsBounds{0, 5 * ms}, true)
		receiptObsRequireStamp(t, line, receiptObsBounds{}, false)
		receiptObsRequireStamp(t, line, receiptObsBounds{}, false)
		if line.valid || n != 2 {
			t.Fatalf("after wall regression valid=%t reads=%d", line.valid, n)
		}
	})
}

// A real claim and COMMIT are single-shot, even on a clock failure.
func TestCutoverHostInstall(t *testing.T) {
	db := newFixture(t)
	a := newDriverTrial(t, db)
	a.clock.read = readClock
	publishAttempt(t, db, a, false)
}

// Only the isolated idle watchdog probes may discard an attempt.
func repeatHostExpiry(run func() (string, error), logf func(string, ...any)) (string, error) {
	for n := 1; ; n++ {
		detail, err := run()
		if err != errClock || n == 3 {
			return detail, err
		}
		logf("attempt %d: %v%s", n, err, detail)
	}
}

func hostExpiryResult(b *budget, timeout <-chan time.Time, want error) error {
	select {
	case <-timeout:
		return errors.New("watchdog did not exit")
	case <-b.done:
	}
	if b.ctx.Err() != context.Canceled {
		return errors.New("watchdog did not cancel budget")
	}
	if b.failure == nil {
		return errors.New("watchdog exited without a cause")
	}
	if b.failure != want {
		return b.failure
	}
	return nil
}

func TestCutoverHostExpiry(t *testing.T) {
	early := timescale.D(100 * time.Millisecond)
	for _, tc := range []struct {
		name               string
		acquisition, total time.Duration
		want               error
	}{
		{"acquisition", early, 2 * early, errAcquisition},
		{"total", 2 * early, early, errTotal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			detail, err := repeatHostExpiry(func() (string, error) {
				c := trialClock{read: readClock}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				b := c.start(ctx, attempt{Acquisition: tc.acquisition, Total: tc.total})
				defer b.stop()
				err := hostExpiryResult(b, time.After(cutoverWindow()), tc.want)
				return c.diagnostic(b), err
			}, t.Logf)
			if err != nil {
				t.Fatalf("watchdog: %v%s, want %v", err, detail, tc.want)
			}
		})
	}
}

func TestCutoverClockRepeat(t *testing.T) {
	t.Run("watchdog", func(t *testing.T) {
		timeout := make(chan time.Time)
		close(timeout)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		done := make(chan struct{})
		close(done)
		for _, tc := range []struct {
			name    string
			b       *budget
			timeout <-chan time.Time
			want    string
		}{
			{"timeout", &budget{}, timeout, "watchdog did not exit"},
			{"uncanceled", &budget{done: done, ctx: t.Context(), failure: errClock}, nil, "watchdog did not cancel budget"},
			{"missing", &budget{done: done, ctx: ctx}, nil, "watchdog exited without a cause"},
		} {
			if err := hostExpiryResult(tc.b, tc.timeout, errTotal); err == nil || err == errClock || err.Error() != tc.want {
				t.Errorf("%s: got %v want %s", tc.name, err, tc.want)
			}
		}
		for _, cause := range []error{errAcquisition, errClock} {
			b := &budget{done: done, ctx: ctx, failure: cause}
			if err := hostExpiryResult(b, nil, errTotal); err != cause {
				t.Errorf("watchdog returned %v, want original cause %v", err, cause)
			}
		}
	})

	other := errors.New("unrelated")
	same := errors.New(errClock.Error())
	phase := fmt.Errorf("install: %w", errClock)
	joined := errors.Join(errClock, errors.New("cutover rollback unconfirmed"))
	for _, tc := range []struct {
		name        string
		results     []error
		calls, logs int
		want        error
	}{
		{"success", []error{nil}, 1, 0, nil},
		{"second", []error{errClock, nil}, 2, 1, nil},
		{"third", []error{errClock, errClock, nil}, 3, 2, nil},
		{"exhaustion", []error{errClock, errClock, errClock, nil}, 3, 2, errClock},
		{"other", []error{other, nil}, 1, 0, other},
		{"same-text", []error{same, nil}, 1, 0, same},
		{"phase-wrapped", []error{phase, nil}, 1, 0, phase},
		{"joined", []error{joined, nil}, 1, 0, joined},
		{"clock-then-other", []error{errClock, other, nil}, 2, 1, other},
	} {
		t.Run(tc.name, func(t *testing.T) {
			detail := func(n int) string {
				return fmt.Sprintf(" previous=(wall=+%dns monotonic=+0ns certain=true) current=(wall=+%dns monotonic=+3ns certain=true) delta=(wall=-2ns monotonic=+3ns)", n*100, n*100-2)
			}
			var calls, logs int
			got, err := repeatHostExpiry(func() (string, error) {
				if logs != calls {
					t.Errorf("before attempt %d: logs=%d want=%d", calls+1, logs, calls)
				}
				calls++
				return detail(calls), tc.results[calls-1]
			}, func(format string, args ...any) {
				logs++
				want := fmt.Sprintf("attempt %d: unreliable cutover clock%s", logs, detail(logs))
				if msg := fmt.Sprintf(format, args...); msg != want {
					t.Errorf("log=%q want=%q", msg, want)
				}
			})
			if calls != tc.calls || logs != tc.logs || err != tc.want || got != detail(tc.calls) {
				t.Fatalf("calls=%d logs=%d err=%v%s, want calls=%d logs=%d err=%v%s", calls, logs, err, got, tc.calls, tc.logs, tc.want, detail(tc.calls))
			}
		})
	}
}
