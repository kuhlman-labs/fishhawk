package main

import (
	"context"
	"sync"
	"time"
)

const (
	targetWatchInterval     = 5 * time.Second
	targetWatchConfirmation = 500 * time.Millisecond
)

// Carry the gate's effective authority and expectation through every attempt.
// A permissively admitted target can prove its identity later in the stage.
type targetWatchSeed struct {
	authority    string
	expectedSHA  string
	everVerified bool
}

// Only the confirming observation is reportable. Never retain probe details.
type acceptanceTargetLoss struct {
	time    time.Time
	phase   string
	outcome probeOutcome
}

type targetWatchProbe func(context.Context, string, string) probeResult

type acceptanceTargetWatch struct {
	parent context.Context
	cancel context.CancelFunc
	done   chan struct{}
	once   sync.Once

	probe targetWatchProbe
	now   func() time.Time
	wait  func(context.Context, time.Duration) bool

	// Owned by the worker until done closes, then by stop.
	seed      targetWatchSeed
	confirmAt time.Time
	loss      *acceptanceTargetLoss
}

// Tests can replace the factory to drive the same worker with controlled waits.
var startAcceptanceTargetWatch = func(parent context.Context, seed targetWatchSeed, probe targetWatchProbe) *acceptanceTargetWatch {
	var timer targetWatchTimer
	return newAcceptanceTargetWatch(parent, seed, probe, time.Now, timer.wait)
}

func newAcceptanceTargetWatch(parent context.Context, seed targetWatchSeed, probe targetWatchProbe,
	now func() time.Time, wait func(context.Context, time.Duration) bool,
) *acceptanceTargetWatch {
	ctx, cancel := context.WithCancel(parent)
	w := &acceptanceTargetWatch{
		parent: parent, cancel: cancel, done: make(chan struct{}),
		seed: seed, probe: probe, now: now, wait: wait,
	}
	go func() {
		defer close(w.done)
		// Rearm after each complete cycle. A slow probe cannot queue ticks.
		for w.wait(ctx, targetWatchInterval) {
			w.cycle(ctx, "periodic")
		}
	}()
	return w
}

// A watch uses its timer serially, including after ownership passes to stop.
type targetWatchTimer struct {
	timer *time.Timer
}

func (t *targetWatchTimer) wait(ctx context.Context, delay time.Duration) bool {
	if t.timer == nil {
		t.timer = time.NewTimer(delay)
	} else {
		t.timer.Reset(delay)
	}
	defer t.timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.timer.C:
		return true
	}
}

// stop joins even on cleanup. Only the first caller can request a final
// check, under the still-live stage context rather than the cancelled child.
func (w *acceptanceTargetWatch) stop(finalAllowed bool) *acceptanceTargetLoss {
	if w == nil {
		return nil
	}
	w.once.Do(func() {
		w.cancel()
		<-w.done
		if finalAllowed && w.parent.Err() == nil && w.loss == nil {
			w.cycle(w.parent, "final")
		}
	})
	return w.loss
}

// One sample and at most one confirmation. A completed miss survives a
// cancelled wait or probe, so final work can resume at the original deadline.
func (w *acceptanceTargetWatch) cycle(ctx context.Context, phase string) {
	if w.confirmAt.IsZero() {
		w.sample(ctx, phase)
	}
	if !w.confirmAt.IsZero() {
		remaining := w.confirmAt.Sub(w.now())
		if remaining > 0 && !w.wait(ctx, remaining) {
			return
		}
		w.sample(ctx, phase)
	}
}

func (w *acceptanceTargetWatch) sample(ctx context.Context, phase string) {
	if ctx.Err() != nil {
		return
	}
	outcome := w.probe(ctx, w.seed.authority, w.seed.expectedSHA).outcome
	// Interrupted I/O can look just like an unreachable target.
	if ctx.Err() != nil {
		return
	}
	if outcome == probeVerified {
		w.seed.everVerified = true
	}
	suspect := outcome == probeUnreachable || outcome == probeStale ||
		(outcome == probeUnverifiable && w.seed.everVerified)
	if suspect && w.confirmAt.IsZero() {
		w.confirmAt = w.now().Add(targetWatchConfirmation)
		return
	}
	if suspect && w.loss == nil {
		w.loss = &acceptanceTargetLoss{time: w.now(), phase: phase, outcome: outcome}
	}
	w.confirmAt = time.Time{}
}
