package receiptcutover

import (
	"math"
	"time"
)

// The source attests coverage between consecutive readings and bounds the
// error of each endpoint, including the original driver sample. Use
// readClock for live readings (instant and its Round(0) wall time).
// The clock alone supplies neither guarantee.
type receiptObsSample struct {
	clockSample
	sequence            uint64
	errorBound          time.Duration
	present, errorKnown bool
}

func (s receiptObsSample) receiptObsValid() bool {
	// A certain reading must still carry its monotonic component.
	return s.present && s.certain && s.instant != s.instant.Round(0) &&
		s.errorKnown && s.errorBound >= 0
}

type receiptObsClock struct {
	origin  receiptObsSample
	read    func() receiptObsSample
	covered bool
	maxGap  time.Duration
}

type receiptObsBounds struct {
	lower, upper time.Duration
}

// One observer owns the entire timeline. Stamp before each operation and
// again after its replies drain. The next stamp also charges any idle gap.
type receiptObsTimeline struct {
	read    func() receiptObsSample
	maxGap  time.Duration
	last    receiptObsSample
	elapsed receiptObsBounds
	valid   bool
}

func receiptObsNewTimeline(started time.Time, c receiptObsClock) (*receiptObsTimeline, bool) {
	if !c.covered || c.maxGap <= 0 || c.maxGap == math.MaxInt64 || c.read == nil ||
		!c.origin.receiptObsValid() || c.origin.instant != started || c.origin.wall != started.Round(0) {
		return nil, false
	}
	return &receiptObsTimeline{read: c.read, maxGap: c.maxGap, last: c.origin, valid: true}, true
}

func (t *receiptObsTimeline) receiptObsStamp() (receiptObsBounds, bool) {
	if !t.valid {
		return receiptObsBounds{}, false
	}
	next := t.read()
	t.elapsed, t.valid = t.receiptObsAdvance(next)
	t.last = next
	return t.elapsed, t.valid
}

// Sub saturates at the duration limits. A saturated positive delta cannot
// establish an upper bound, even before applying the coverage limit.
func receiptObsDelta(prev, next clockSample) (mono, wall time.Duration, ok bool) {
	mono = next.instant.Sub(prev.instant)
	wall = next.wall.Sub(prev.wall)
	return mono, wall, mono >= 0 && wall >= 0 && max(mono, wall) < math.MaxInt64
}

// Both operands are nonnegative.
func receiptObsAdd(a, b time.Duration) (time.Duration, bool) {
	if b > math.MaxInt64-a {
		return 0, false
	}
	return a + b, true
}

func (t *receiptObsTimeline) receiptObsAdvance(next receiptObsSample) (receiptObsBounds, bool) {
	prev := t.last
	if !next.receiptObsValid() || next.sequence == 0 || next.sequence != prev.sequence+1 {
		return receiptObsBounds{}, false
	}
	mono, wall, ok := receiptObsDelta(prev.clockSample, next.clockSample)
	if !ok {
		return receiptObsBounds{}, false
	}
	uncertainty, ok := receiptObsAdd(prev.errorBound, next.errorBound)
	if !ok {
		return receiptObsBounds{}, false
	}
	step, ok := receiptObsAdd(max(mono, wall), uncertainty)
	if !ok || step > t.maxGap {
		return receiptObsBounds{}, false
	}
	upper, ok := receiptObsAdd(t.elapsed.upper, step)
	if !ok {
		return receiptObsBounds{}, false
	}
	// The checked upper sum also bounds the nonnegative lower sum.
	lower := t.elapsed.lower + max(0, min(mono, wall)-uncertainty)
	return receiptObsBounds{lower, upper}, true
}
