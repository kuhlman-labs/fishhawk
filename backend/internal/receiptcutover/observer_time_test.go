package receiptcutover

import (
	"math"
	"testing"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

func receiptObsRequireTimeline(t *testing.T, started time.Time, c receiptObsClock) *receiptObsTimeline {
	t.Helper()
	timeline, ok := receiptObsNewTimeline(started, c)
	if !ok || timeline == nil {
		t.Fatal("valid origin refused")
	}
	return timeline
}

func receiptObsRequireStamp(t *testing.T, timeline *receiptObsTimeline, want receiptObsBounds, present bool) {
	t.Helper()
	got, ok := timeline.receiptObsStamp()
	if ok != present || got != want {
		t.Fatalf("stamp=(%d,%d,%t) want=(%d,%d,%t) ns", got.lower, got.upper, ok, want.lower, want.upper, present)
	}
}

func TestObserverTime(t *testing.T) {
	start := time.Now()
	// Move each domain independently without losing the monotonic field.
	at := func(seq uint64, mono, wall, bound time.Duration) receiptObsSample {
		return receiptObsSample{clockSample{start.Add(mono), start.Round(0).Add(wall), true}, seq, bound, true, true}
	}
	origin := at(0, 0, 0, 0)
	zero := receiptObsBounds{}
	clock := func(next *receiptObsSample) receiptObsClock {
		return receiptObsClock{origin, func() receiptObsSample { return *next }, true, 100}
	}
	reject := func(t *testing.T, epoch time.Time, c receiptObsClock) {
		t.Helper()
		if timeline, ok := receiptObsNewTimeline(epoch, c); ok || timeline != nil {
			t.Fatalf("invalid clock: ok=%t nil=%t", ok, timeline == nil)
		}
	}
	for name, change := range map[string]func(*receiptObsClock){
		"late":         func(c *receiptObsClock) { c.origin.instant = start.Add(1) },
		"wall":         func(c *receiptObsClock) { c.origin.wall = c.origin.wall.Add(1) },
		"no-source":    func(c *receiptObsClock) { c.read = nil },
		"uncovered":    func(c *receiptObsClock) { c.covered = false },
		"zero-gap":     func(c *receiptObsClock) { c.maxGap = 0 },
		"negative-gap": func(c *receiptObsClock) { c.maxGap = -1 },
		"unbounded":    func(c *receiptObsClock) { c.maxGap = math.MaxInt64 },
	} {
		t.Run("origin/"+name, func(t *testing.T) {
			next := at(1, 0, 0, 0)
			c := clock(&next)
			change(&c)
			reject(t, start, c)
		})
	}
	t.Run("origin/stripped-anchor", func(t *testing.T) {
		next := at(1, 0, 0, 0)
		reject(t, start.Round(0), clock(&next))
	})
	for name, change := range map[string]func(*receiptObsSample){
		"absent":         func(s *receiptObsSample) { s.present = false },
		"no-monotonic":   func(s *receiptObsSample) { s.instant = s.instant.Round(0) },
		"uncertain":      func(s *receiptObsSample) { s.certain = false },
		"unknown-error":  func(s *receiptObsSample) { s.errorKnown = false },
		"negative-error": func(s *receiptObsSample) { s.errorBound = -1 },
	} {
		t.Run("origin/"+name, func(t *testing.T) {
			next := at(1, 10, 10, 2)
			c := clock(&next)
			change(&c.origin)
			reject(t, c.origin.instant, c)
		})
		t.Run("step/"+name, func(t *testing.T) {
			next := at(1, 10, 10, 2)
			c := clock(&next)
			c.origin.errorBound = 3
			line := receiptObsRequireTimeline(t, start, c)
			change(&next)
			receiptObsRequireStamp(t, line, zero, false)
			next = at(2, 20, 20, 2)
			receiptObsRequireStamp(t, line, zero, false)
		})
	}

	for _, tc := range []struct {
		name        string
		first, next receiptObsSample
	}{
		{"skipped", origin, at(2, 1, 1, 0)},
		{"repeated", origin, at(0, 1, 1, 0)},
		{"wrap", at(math.MaxUint64, 0, 0, 0), at(0, 1, 1, 0)},
		{"wall-back", origin, at(1, 1, -1, 0)},
		{"mono-back", origin, at(1, -1, 1, 0)},
		{"charged-gap", at(0, 0, 0, 2), at(1, 95, 98, 1)},
		{"error-overflow", at(0, 0, 0, math.MaxInt64-1), at(1, 1, 1, 2)},
		{"step-overflow", origin, at(1, 2, 1, math.MaxInt64-1)},
	} {
		t.Run("step/"+tc.name, func(t *testing.T) {
			next := tc.next
			c := clock(&next)
			c.origin = tc.first
			line := receiptObsRequireTimeline(t, start, c)
			receiptObsRequireStamp(t, line, zero, false)
			next = at(next.sequence+1, 99, 99, 0)
			receiptObsRequireStamp(t, line, zero, false)
		})
	}

	t.Run("saturated", func(t *testing.T) {
		far := origin.clockSample
		far.wall = far.wall.AddDate(400, 0, 0)
		if _, wall, ok := receiptObsDelta(origin.clockSample, far); ok || wall != math.MaxInt64 {
			t.Fatalf("saturated delta: wall=%d ok=%t", wall, ok)
		}
	})
	t.Run("add", func(t *testing.T) {
		if sum, ok := receiptObsAdd(math.MaxInt64-2, 3); ok || sum != 0 {
			t.Fatalf("overflow: sum=%d ok=%t", sum, ok)
		}
		if sum, ok := receiptObsAdd(math.MaxInt64-2, 2); !ok || sum != math.MaxInt64 {
			t.Fatalf("exact sum=%d ok=%t", sum, ok)
		}
	})
	t.Run("cumulative-overflow", func(t *testing.T) {
		next := at(1, 0, 0, 0)
		c := clock(&next)
		c.maxGap, c.origin.errorBound = math.MaxInt64-1, math.MaxInt64-1
		line := receiptObsRequireTimeline(t, start, c)
		receiptObsRequireStamp(t, line, receiptObsBounds{0, math.MaxInt64 - 1}, true)
		next = at(2, 2, 2, 0)
		receiptObsRequireStamp(t, line, zero, false)
		next = at(3, 2, 2, 0)
		receiptObsRequireStamp(t, line, zero, false)
	})
	t.Run("exact-gap", func(t *testing.T) {
		next := at(1, 95, 97, 1)
		c := clock(&next)
		c.origin.errorBound = 2
		line := receiptObsRequireTimeline(t, start, c)
		receiptObsRequireStamp(t, line, receiptObsBounds{92, 100}, true)
	})
	t.Run("lost", func(t *testing.T) {
		reads := 0
		c := receiptObsClock{origin, func() receiptObsSample {
			reads++
			d := time.Duration(reads)
			s := at(uint64(reads), d, d, 0)
			s.certain = reads != 2
			return s
		}, true, 100}
		line := receiptObsRequireTimeline(t, start, c)
		receiptObsRequireStamp(t, line, receiptObsBounds{1, 1}, true)
		receiptObsRequireStamp(t, line, zero, false)
		receiptObsRequireStamp(t, line, zero, false)
		if reads != 2 {
			t.Fatalf("read past loss of coverage: reads=%d", reads)
		}
	})
	t.Run("asymmetric", func(t *testing.T) {
		var next receiptObsSample
		c := clock(&next)
		c.origin.errorBound = 2
		line := receiptObsRequireTimeline(t, start, c)
		for _, tc := range []struct {
			s    receiptObsSample
			want receiptObsBounds
		}{
			{at(1, 20, 23, 3), receiptObsBounds{15, 28}},
			{at(2, 20, 34, 1), receiptObsBounds{15, 43}}, // wall only
			{at(3, 27, 34, 4), receiptObsBounds{15, 55}}, // monotonic only
			{at(4, 30, 38, 5), receiptObsBounds{15, 68}}, // shorter than the uncertainty
			{at(5, 60, 55, 2), receiptObsBounds{25, 105}},
		} {
			next = tc.s
			receiptObsRequireStamp(t, line, tc.want, true)
		}
	})
	t.Run("limit", func(t *testing.T) {
		a := attempt{Total: 3*time.Second + 1}
		next := at(1, 0, 0, 0)
		c := clock(&next)
		c.maxGap = a.Total
		line := receiptObsRequireTimeline(t, start, c)
		receiptObsRequireStamp(t, line, zero, true)
		for i, elapsed := range []time.Duration{a.Total - 1, a.Total, a.Total + 1} {
			next = at(uint64(i+2), elapsed, elapsed, 0)
			receiptObsRequireStamp(t, line, receiptObsBounds{elapsed, elapsed}, true)
		}
	})
	t.Run("real-gap", func(t *testing.T) {
		gap := timescale.D(10 * time.Millisecond)
		first := receiptObsSample{readClock(), 0, time.Millisecond, true, true}
		var next receiptObsSample
		c := receiptObsClock{first, func() receiptObsSample { return next }, true, gap}
		line := receiptObsRequireTimeline(t, first.instant, c)
		time.Sleep(timescale.D(30 * time.Millisecond))
		next = receiptObsSample{readClock(), 1, time.Millisecond, true, true}
		elapsed := next.instant.Sub(first.instant)
		t.Logf("scale=%d elapsed=%s gap=%s", timescale.Factor(), elapsed, gap)
		if elapsed <= gap {
			t.Fatalf("pause %s did not exceed %s", elapsed, gap)
		}
		receiptObsRequireStamp(t, line, zero, false)
		next = receiptObsSample{readClock(), 2, time.Millisecond, true, true}
		receiptObsRequireStamp(t, line, zero, false)
	})
}
