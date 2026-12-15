package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type watchTransport func(*http.Request) (*http.Response, error)

func (f watchTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

// Serial tests only. Exercise the gate classifier without any actual dial.
func useWatchTransport(t *testing.T, timeout time.Duration, transport watchTransport) {
	t.Helper()
	old := probeHTTPClient
	t.Cleanup(func() { probeHTTPClient = old })
	probeHTTPClient = &http.Client{Timeout: timeout, Transport: transport}
}

func watchSeed(verified bool) targetWatchSeed {
	return targetWatchSeed{authority: "preview.invalid:8043", expectedSHA: testExpectedSHA, everVerified: verified}
}

func checkWatchLoss(t *testing.T, got *acceptanceTargetLoss, when time.Time, phase string, outcome probeOutcome) {
	t.Helper()
	if phase == "" {
		if got != nil {
			t.Errorf("unexpected loss: %s %s at %v", got.phase, got.outcome, got.time)
		}
		return
	}
	if got == nil || got.phase != phase || got.outcome != outcome || !got.time.Equal(when) {
		t.Errorf("loss = %+v, want %s %s at %v", got, phase, outcome, when)
	}
}

// The fake clock drives the production timers. Wait for the worker to settle
// before inspecting any probe history or advancing to the next deadline.
func advanceWatch(d time.Duration) {
	synctest.Wait()
	time.Sleep(d)
	synctest.Wait()
}

func TestAcceptanceTargetWatch_Observations(t *testing.T) {
	type reply struct {
		status int
		body   string
		want   probeOutcome
	}
	verified := reply{200, `{"git_sha":"abc1234"}`, probeVerified}
	stale := reply{200, `{"git_sha":"1234567"}`, probeStale}
	dirty := reply{200, `{"git_sha":"abc1234-dirty"}`, probeStale}
	missing := reply{200, `{}`, probeUnverifiable}
	short := reply{200, `{"git_sha":"abc12"}`, probeUnverifiable}
	unknown := reply{200, `{"git_sha":"unknown"}`, probeUnverifiable}
	badGateway := reply{502, verified.body, probeUnverifiable}
	unavailable := reply{503, verified.body, probeUnverifiable}
	down := reply{0, "", probeUnreachable}

	// Absolute offsets in fake milliseconds distinguish confirmation from a
	// new cycle. Zero lossAt means no confirmed loss.
	for _, tc := range []struct {
		name             string
		admittedVerified bool
		replies          []reply
		at               []int64
		lossAt           int64
		kind             probeOutcome
	}{
		{"unreachable", true, []reply{down, down}, []int64{5000, 5500}, 5500, probeUnreachable},
		{"stale", true, []reply{stale, stale}, []int64{5000, 5500}, 5500, probeStale},
		{"dirty", true, []reply{dirty, dirty}, []int64{5000, 5500}, 5500, probeStale},
		{"mixedLoss", true, []reply{stale, down}, []int64{5000, 5500}, 5500, probeUnreachable},
		{"gateVerifiedOnly", true, []reply{missing, missing}, []int64{5000, 5500}, 5500, probeUnverifiable},
		{"laterVerified", false, []reply{missing, verified, short, unknown}, []int64{5000, 10000, 15000, 15500}, 15500, probeUnverifiable},
		{"confirmationVerified", false, []reply{down, verified, missing, missing}, []int64{5000, 5500, 10500, 11000}, 11000, probeUnverifiable},
		{"neverVerified", false, []reply{missing, missing, short, unknown}, []int64{5000, 10000, 15000, 20000}, 0, 0},
		{"neverVerifiedDown", false, []reply{down, down}, []int64{5000, 5500}, 5500, probeUnreachable},
		{"neverVerifiedStale", false, []reply{stale, stale}, []int64{5000, 5500}, 5500, probeStale},
		{"neverVerifiedGateway", false, []reply{badGateway, unavailable}, []int64{5000, 10000}, 0, 0},
		{"verifiedGateway", true, []reply{badGateway, unavailable}, []int64{5000, 5500}, 5500, probeUnverifiable},
		{"recoveredBlip", true, []reply{down, verified, stale, verified}, []int64{5000, 5500, 10500, 11000}, 0, 0},
		{"latchedAfterRecovery", true, []reply{down, down, verified, stale, stale}, []int64{5000, 5500, 10500, 15500, 16000}, 5500, probeUnreachable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var current reply
				useWatchTransport(t, time.Second, func(r *http.Request) (*http.Response, error) {
					if current.status == 0 {
						return nil, errors.New("offline")
					}
					return &http.Response{StatusCode: current.status, Body: io.NopCloser(strings.NewReader(current.body))}, nil
				})
				start := time.Now()
				var at []int64
				probe := func(ctx context.Context, host, sha string) probeResult {
					i := len(at)
					at = append(at, time.Since(start).Milliseconds())
					if host != "preview.invalid:8043" || sha != testExpectedSHA {
						t.Errorf("probe changed gate coordinates to %q %q", host, sha)
					}
					if i >= len(tc.replies) {
						return probeResult{outcome: probeVerified}
					}
					current = tc.replies[i]
					res := probeTargetIdentity(ctx, host, sha)
					if res.outcome != current.want {
						t.Errorf("sample %d classified %s, want %s", i, res.outcome, current.want)
					}
					return res
				}
				w := startAcceptanceTargetWatch(t.Context(), watchSeed(tc.admittedVerified), probe)
				advanceWatch(time.Duration(tc.at[len(tc.at)-1]) * time.Millisecond)
				loss := w.stop(false)
				phase := "periodic"
				if tc.lossAt == 0 {
					phase = ""
				}
				checkWatchLoss(t, loss, start.Add(time.Duration(tc.lossAt)*time.Millisecond), phase, tc.kind)
				if !slices.Equal(at, tc.at) {
					t.Errorf("probe times (ms) = %v, want %v", at, tc.at)
				}
			})
		})
	}

	t.Run("serialClock", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			release := make(chan struct{})
			var active, calls atomic.Int32
			probe := func(context.Context, string, string) probeResult {
				active.Add(1)
				calls.Add(1)
				<-release
				active.Add(-1)
				return probeResult{outcome: probeVerified}
			}
			w := startAcceptanceTargetWatch(t.Context(), watchSeed(true), probe)
			advanceWatch(5*time.Second - time.Nanosecond)
			if calls.Load() != 0 {
				t.Errorf("before first tick: %d probes", calls.Load())
			}
			advanceWatch(15*time.Second + time.Nanosecond)
			if active.Load() != 1 || calls.Load() != 1 {
				t.Errorf("across ticks: active=%d calls=%d, want 1/1", active.Load(), calls.Load())
			}
			close(release)
			advanceWatch(5*time.Second - time.Nanosecond)
			if active.Load() != 0 || calls.Load() != 1 {
				t.Errorf("catch-up after slow probe: active=%d calls=%d", active.Load(), calls.Load())
			}
			advanceWatch(time.Nanosecond)
			w.stop(false)
			if active.Load() != 0 || calls.Load() != 2 {
				t.Errorf("after rearm: active=%d calls=%d, want 0/2", active.Load(), calls.Load())
			}
		})
	})
}

func TestAcceptanceTargetWatch_Stop(t *testing.T) {
	run := func(name string, test func(*testing.T)) {
		t.Run(name, func(t *testing.T) { synctest.Test(t, test) })
	}
	run("nil", func(t *testing.T) {
		var w *acceptanceTargetWatch
		if w.stop(true) != nil || w.stop(false) != nil {
			t.Error("nil watch reported loss")
		}
	})
	run("cancelBeforeProbe", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		calls := 0
		w := startAcceptanceTargetWatch(ctx, watchSeed(true), func(context.Context, string, string) probeResult {
			calls++
			return probeResult{outcome: probeUnreachable}
		})
		<-w.done
		// Exercise the primitive independently of stop's parent check.
		w.sample(ctx, "periodic")
		if loss := w.stop(true); calls != 0 || loss != nil {
			t.Errorf("cancelled before probe: calls=%d loss=%+v, want zero/nil", calls, loss)
		}
	})
	run("cancelDuringDelay", func(t *testing.T) {
		ctx, rescue := context.WithCancel(t.Context())
		defer rescue()
		calls := 0
		var timer targetWatchTimer
		w := newAcceptanceTargetWatch(ctx, watchSeed(true), func(context.Context, string, string) probeResult {
			calls++
			return probeResult{outcome: probeStale}
		}, time.Now, timer.wait)
		advanceWatch(5250 * time.Millisecond)
		stopped := stopWatchAsync(w, false)
		synctest.Wait()
		select {
		case <-w.done:
		default:
			t.Error("confirmation delay not interrupted before rescue")
			rescue()
		}
		loss := <-stopped
		if timer.timer.Stop() {
			t.Error("confirmation timer still armed after join")
		}
		advanceWatch(10 * time.Second)
		if calls != 1 || loss != nil {
			t.Errorf("cleanup during delay: calls=%d loss=%+v, want one/nil", calls, loss)
		}
	})
	run("alreadyLost", func(t *testing.T) {
		start := time.Now()
		calls := 0
		w := startAcceptanceTargetWatch(t.Context(), watchSeed(true), func(context.Context, string, string) probeResult {
			calls++
			return probeResult{outcome: probeStale}
		})
		advanceWatch(5500 * time.Millisecond)
		checkWatchLoss(t, w.stop(true), start.Add(5500*time.Millisecond), "periodic", probeStale)
		if calls != 2 {
			t.Errorf("already lost: %d probes, want 2", calls)
		}
	})
	run("repeatStop", func(t *testing.T) {
		for _, outcome := range []probeOutcome{probeVerified, probeUnreachable} {
			start := time.Now()
			calls := 0
			w := startAcceptanceTargetWatch(t.Context(), watchSeed(true), func(context.Context, string, string) probeResult {
				calls++
				return probeResult{outcome: outcome}
			})
			loss := w.stop(true)
			want := 1
			if outcome == probeVerified {
				checkWatchLoss(t, loss, time.Time{}, "", 0)
			} else {
				checkWatchLoss(t, loss, start.Add(500*time.Millisecond), "final", outcome)
				want = 2
			}
			if w.stop(true) != loss || w.stop(false) != loss || calls != want {
				t.Errorf("%s repeat stop changed cached result or probe count: calls=%d, want %d", outcome, calls, want)
			}
		}
	})
	run("cancelDuringProbe", watchInterruption{}.test)
	run("cancelDuringFinal", watchInterruption{duringFinal: true}.test)
	run("pendingAtStop", watchInterruption{allowFinal: true, halfDelay: true}.test)
	run("expiredAtStop", watchInterruption{allowFinal: true}.test)
	run("initialAtStop", watchInterruption{allowFinal: true, initial: true}.test)
	run("cancelPending", func(t *testing.T) {
		parent, cancel := context.WithCancel(t.Context())
		defer cancel()
		var finalWaits, calls int
		var timer targetWatchTimer
		wait := func(ctx context.Context, d time.Duration) bool {
			if ctx == parent {
				finalWaits++
			}
			return timer.wait(ctx, d)
		}
		w := newAcceptanceTargetWatch(parent, watchSeed(true), func(context.Context, string, string) probeResult {
			calls++
			return probeResult{outcome: probeStale}
		}, time.Now, wait)
		advanceWatch(5250 * time.Millisecond)
		cancel()
		if loss := w.stop(true); calls != 1 || finalWaits != 0 || loss != nil {
			t.Errorf("cancelled parent: calls=%d final waits=%d loss=%+v, want 1/0/nil", calls, finalWaits, loss)
		}
	})
	run("stalledSchemes", testStalledWatchSchemes)
}

func stopWatchAsync(w *acceptanceTargetWatch, final bool) <-chan *acceptanceTargetLoss {
	stopped := make(chan *acceptanceTargetLoss, 1)
	go func() { stopped <- w.stop(final) }()
	return stopped
}

type watchInterruption struct {
	duringFinal bool
	allowFinal  bool
	initial     bool
	halfDelay   bool
}

// Hold transport return separately from cancellation. A missing cancel or
// join is observable before the rescue release, without a real timeout.
func (tc watchInterruption) test(t *testing.T) {
	parent, cancel := context.WithCancel(t.Context())
	defer cancel()
	release := make(chan struct{})
	interrupted := make(chan struct{})
	blockAt := 2
	if tc.initial {
		blockAt = 1
	}
	var calls atomic.Int32
	var w *acceptanceTargetWatch
	probe := func(ctx context.Context, _, _ string) probeResult {
		n := int(calls.Add(1))
		if n == blockAt {
			select {
			case <-ctx.Done():
				close(interrupted)
				<-release
			case <-release:
			}
		}
		return probeResult{outcome: probeUnreachable}
	}

	// Drive a confirmation while the injected clock is only halfway to
	// its deadline. Stop must preserve the miss and the residual delay.
	var finalWaits []time.Duration
	var timer targetWatchTimer
	wait := func(ctx context.Context, d time.Duration) bool {
		if ctx == parent {
			select {
			case <-w.done:
			default:
				t.Error("final wait started before worker exit")
				<-w.done
			}
			finalWaits = append(finalWaits, d)
		} else if tc.halfDelay && d == 500*time.Millisecond {
			d = 250 * time.Millisecond
		}
		return timer.wait(ctx, d)
	}
	original := startAcceptanceTargetWatch
	t.Cleanup(func() { startAcceptanceTargetWatch = original })
	startAcceptanceTargetWatch = func(ctx context.Context, seed targetWatchSeed, p targetWatchProbe) *acceptanceTargetWatch {
		return newAcceptanceTargetWatch(ctx, seed, p, time.Now, wait)
	}
	w = startAcceptanceTargetWatch(parent, watchSeed(true), probe)
	var stopped <-chan *acceptanceTargetLoss
	if tc.duringFinal {
		stopped = stopWatchAsync(w, true)
		advanceWatch(500 * time.Millisecond)
		cancel()
	} else {
		if tc.halfDelay {
			advanceWatch(5250 * time.Millisecond)
		} else {
			advanceWatch(5500 * time.Millisecond)
		}
		stopped = stopWatchAsync(w, tc.allowFinal)
	}
	synctest.Wait()
	select {
	case <-interrupted:
	default:
		t.Error("probe not interrupted before rescue")
		cancel()
	}
	if len(stopped) != 0 || int(calls.Load()) != blockAt {
		t.Errorf("stop returned or final probe overlapped blocked transport: calls=%d", calls.Load())
	}
	resumed := time.Now()
	close(release)
	loss := <-stopped
	advanceWatch(15 * time.Second)
	wantCalls := blockAt
	var wantWaits []time.Duration
	if tc.allowFinal {
		var remaining time.Duration
		if tc.halfDelay {
			remaining = 250 * time.Millisecond
		}
		wantCalls++
		if tc.initial {
			remaining = 500 * time.Millisecond
			wantCalls++
		}
		if remaining > 0 {
			wantWaits = []time.Duration{remaining}
		}
		checkWatchLoss(t, loss, resumed.Add(remaining), "final", probeUnreachable)
	} else {
		if tc.duringFinal {
			wantWaits = []time.Duration{500 * time.Millisecond}
		}
		checkWatchLoss(t, loss, time.Time{}, "", 0)
	}
	if int(calls.Load()) != wantCalls || !slices.Equal(finalWaits, wantWaits) {
		t.Errorf("calls=%d final waits=%v, want %d and %v", calls.Load(), finalWaits, wantCalls, wantWaits)
	}
}

func testStalledWatchSchemes(t *testing.T) {
	if probeHTTPClient.Timeout != 5*time.Second || targetWatchInterval != 5*time.Second || targetWatchConfirmation != 500*time.Millisecond {
		t.Fatal("watch timing changed: reconcile runner/README.md and docs/acceptance-preview.md")
	}
	timeout := scaledD(25 * time.Millisecond)
	var schemes []string
	active := 0
	useWatchTransport(t, timeout, func(r *http.Request) (*http.Response, error) {
		active++
		defer func() { active-- }()
		schemes = append(schemes, r.URL.Scheme)
		if len(schemes) > 4 {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"git_sha":"abc1234"}`))}, nil
		}
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	parent := t.Context()
	var waits []time.Duration
	var timer targetWatchTimer
	wait := func(ctx context.Context, d time.Duration) bool {
		if ctx == parent {
			waits = append(waits, d)
		}
		return timer.wait(ctx, d)
	}
	start := time.Now()
	w := newAcceptanceTargetWatch(parent, watchSeed(true), probeTargetIdentity, time.Now, wait)
	loss := w.stop(true)
	budget := 4*timeout + 500*time.Millisecond
	checkWatchLoss(t, loss, start.Add(budget), "final", probeUnreachable)
	if !slices.Equal(schemes, []string{"https", "http", "https", "http"}) || active != 0 {
		t.Errorf("scheme attempts=%v active=%d, want exactly four and zero active", schemes, active)
	}
	if !slices.Equal(waits, []time.Duration{500 * time.Millisecond}) || time.Since(start) != budget || parent.Err() != nil {
		t.Errorf("final waits=%v duration=%v parent=%v, want one delay within %v and live parent", waits, time.Since(start), parent.Err(), budget)
	}
}
