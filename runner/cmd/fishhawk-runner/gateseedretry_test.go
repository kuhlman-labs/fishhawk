package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kuhlman-labs/fishhawk/runner/internal/gateiso"
)

// These tests mutate package vars (seedModCacheFn, gateSeedRetryBackoff,
// gateIsolation), so none call t.Parallel.

// seedFlakeIncidentErr is the run 1c207c6a seed error text verbatim (#5810).
const seedFlakeIncidentErr = `gateiso: go mod download into …/fishhawk-gatecache-…/gomodcache: exit status 1: go: github.com/go-openapi/swag/typeutils@v0.29.2: read "https://proxy.golang.org/…/v0.29.2.zip": stream error: stream ID 61; INTERNAL_ERROR; received from peer`

// seedFlakeCalls records the scripted seed's calls.
type seedFlakeCalls struct {
	mu       sync.Mutex
	timeouts []time.Duration
}

func (c *seedFlakeCalls) n() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.timeouts)
}

// seedFlakeScriptFn installs a seedModCacheFn stub that runs fn for each call
// (attempt is 0-based) and records every call's timeout argument.
func seedFlakeScriptFn(t *testing.T, fn func(attempt int, dest *gateiso.VisibleCaches) error) *seedFlakeCalls {
	t.Helper()
	calls := &seedFlakeCalls{}
	prev := seedModCacheFn
	seedModCacheFn = func(_ context.Context, _ gateiso.SeedExecFunc, _, _ string, dest *gateiso.VisibleCaches, _ []string, timeout time.Duration) (gateiso.SeedReport, error) {
		calls.mu.Lock()
		n := len(calls.timeouts)
		calls.timeouts = append(calls.timeouts, timeout)
		calls.mu.Unlock()
		return gateiso.SeedReport{}, fn(n, dest)
	}
	t.Cleanup(func() { seedModCacheFn = prev })
	return calls
}

// seedFlakeScript returns errs in order (nil = success); past the end it
// repeats the last one.
func seedFlakeScript(t *testing.T, errs ...error) *seedFlakeCalls {
	t.Helper()
	return seedFlakeScriptFn(t, func(attempt int, _ *gateiso.VisibleCaches) error {
		return errs[min(attempt, len(errs)-1)]
	})
}

// seedFlakeBackoff sets gateSeedRetryBackoff for the test.
func seedFlakeBackoff(t *testing.T, d ...time.Duration) {
	t.Helper()
	prev := gateSeedRetryBackoff
	gateSeedRetryBackoff = d
	t.Cleanup(func() { gateSeedRetryBackoff = prev })
}

// seedFlakeNoBackoff zeroes the retry backoff for the test.
func seedFlakeNoBackoff(t *testing.T) { seedFlakeBackoff(t, 0, 0) }

// seedFlakeCaches is a real visible-cache set, removed at cleanup.
func seedFlakeCaches(t *testing.T) *gateiso.VisibleCaches {
	t.Helper()
	vc, err := gateiso.NewVisibleCaches()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = vc.Remove() })
	return vc
}

// seedFlakeRunGate runs one container gate exec on a fresh dir with a
// container state logging to log, and returns the output, disposition and
// the number of runtime exec calls.
func seedFlakeRunGate(t *testing.T, log io.Writer) (string, gateDisposition, int) {
	t.Helper()
	st := containerState("img:1", "/nonexistent/daemon.sock", log)
	installGateState(t, st)
	scriptAuxExec(t, nil)
	execs := captureHostExec(t, false, 0)
	sel := st.selection(context.Background())
	lc := filepath.Join(t.TempDir(), "lc")
	out, _, disp := runGateInContainer(context.Background(), sel, []string{"true"}, t.TempDir(), lc, withIsolatedLintCache(sanitizedGateEnv(), lc), nil, time.Minute)
	return out, disp, len(*execs)
}

func TestSeedTransientSignature(t *testing.T) {
	rows := []struct {
		name string
		err  error
		want string
	}{
		{"incident http2 INTERNAL_ERROR", errors.New(seedFlakeIncidentErr), "http2_stream_internal_error"},
		{"connection reset", errors.New("go: read tcp 10.0.0.2:51234->142.250.1.1:443: read: connection reset by peer"), "connection_reset"},
		{"proxy 502", errors.New("go: example.com/x@v1.0.0: reading https://proxy.golang.org/x/@v/v1.0.0.zip: 502 Bad Gateway"), "proxy_http_5xx"},
		{"proxy 503", errors.New("reading https://proxy.golang.org/x/@v/list: 503 Service Unavailable"), "proxy_http_5xx"},
		{"i/o timeout", errors.New("dial tcp 142.250.1.1:443: i/o timeout"), "network_timeout"},
		{"TLS handshake timeout", errors.New("Get \"https://proxy.golang.org/x\": net/http: TLS handshake timeout"), "network_timeout"},
		{"response header timeout", errors.New("net/http: timeout awaiting response headers"), "network_timeout"},
		{"nil", nil, ""},
		{"checkout refusal carrying a transient text", fmt.Errorf("%w: go.sum is not a regular file; read: connection reset by peer", gateiso.ErrSeedCheckout), ""},
		{"destination not empty", fmt.Errorf("%w: /x already has 1 entries", gateiso.ErrDestinationNotEmpty), ""},
		{"context deadline exceeded", errors.New("go mod download: context deadline exceeded"), ""},
		{"signal killed", errors.New("go mod download: signal: killed"), ""},
		{"no such host", errors.New("dial tcp: lookup proxy.golang.org: no such host"), ""},
		{"proxy 404", errors.New("reading https://proxy.golang.org/x/@v/v9.9.9.mod: 404 Not Found"), ""},
		{"proxy 410", errors.New("reading https://proxy.golang.org/x/@v/v9.9.9.mod: 410 Gone"), ""},
		{"unknown revision", errors.New("go: example.com/x@v1.0.0: unknown revision v1.0.0"), ""},
		{"invalid version", errors.New("go: example.com/x@v1: invalid version: unknown revision"), ""},
		{"checksum mismatch", errors.New("verifying example.com/x@v1.0.0: checksum mismatch"), ""},
		{"plain failure", errors.New("exit status 1"), ""},
		// Approval condition 2: exclusions win over a transient class in the same text.
		{"signal killed plus i/o timeout", errors.New("dial tcp: i/o timeout; go mod download: signal: killed"), ""},
		{"404 plus connection reset", errors.New("read: connection reset by peer; reading https://proxy.golang.org/x/@v/v1.mod: 404 Not Found"), ""},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			if got := seedTransientSignature(r.err); got != r.want {
				t.Errorf("seedTransientSignature(%v) = %q, want %q", r.err, got, r.want)
			}
		})
	}
}

// TestRunGateInContainer_SeedFlakeTransientThenSucceeds: attempt 1 plants a
// partial entry in the module cache and fails transiently; attempt 2 refuses
// a non-empty destination (as SeedModCache does) else succeeds. The gate
// executes once, after exactly one retry naming the class.
func TestRunGateInContainer_SeedFlakeTransientThenSucceeds(t *testing.T) {
	classes := []struct{ sig, text string }{
		{"http2_stream_internal_error", seedFlakeIncidentErr},
		{"connection_reset", "read tcp 10.0.0.2:1->10.0.0.3:443: read: connection reset by peer"},
		{"proxy_http_5xx", "reading https://proxy.golang.org/x/@v/v1.0.0.zip: 502 Bad Gateway"},
		{"network_timeout", "dial tcp 142.250.1.1:443: i/o timeout"},
	}
	for _, c := range classes {
		t.Run(c.sig, func(t *testing.T) {
			seedFlakeNoBackoff(t)
			calls := seedFlakeScriptFn(t, func(attempt int, dest *gateiso.VisibleCaches) error {
				if attempt == 0 {
					if err := os.WriteFile(filepath.Join(dest.GoModCache, "partial"), []byte("x"), 0o444); err != nil {
						t.Fatal(err)
					}
					return errors.New(c.text)
				}
				if entries, _ := os.ReadDir(dest.GoModCache); len(entries) != 0 {
					return fmt.Errorf("%w: %s already has %d entries", gateiso.ErrDestinationNotEmpty, dest.GoModCache, len(entries))
				}
				return nil
			})
			var log strings.Builder
			out, disp, execs := seedFlakeRunGate(t, &log)
			if disp != gateExecuted || execs != 1 {
				t.Fatalf("disp=%s execs=%d out=%q, want gateExecuted with one runtime exec", disp, execs, out)
			}
			if calls.n() != 2 {
				t.Errorf("seed calls = %d, want 2", calls.n())
			}
			if got := strings.Count(log.String(), `"event":"gate_seed_retry"`); got != 1 {
				t.Errorf("gate_seed_retry lines = %d, want 1:\n%s", got, log.String())
			}
			if !strings.Contains(log.String(), fmt.Sprintf(`"signature":%q`, c.sig)) {
				t.Errorf("retry line does not name %s:\n%s", c.sig, log.String())
			}
		})
	}
}

// TestRunGateInContainer_SeedFlakeRetriesBounded: a persistent transient
// failure is attempted exactly 1+gateSeedMaxRetries times, then the gate is
// gateUnavailable with the persisted reason and never executes.
func TestRunGateInContainer_SeedFlakeRetriesBounded(t *testing.T) {
	seedFlakeNoBackoff(t)
	calls := seedFlakeScript(t, errors.New("read: connection reset by peer"))
	var log strings.Builder
	out, disp, execs := seedFlakeRunGate(t, &log)
	if calls.n() != 3 {
		t.Errorf("seed calls = %d, want 3", calls.n())
	}
	if got := strings.Count(log.String(), `"event":"gate_seed_retry"`); got != 2 {
		t.Errorf("gate_seed_retry lines = %d, want 2:\n%s", got, log.String())
	}
	if disp != gateUnavailable || execs != 0 {
		t.Errorf("disp=%s execs=%d, want gateUnavailable and no exec", disp, execs)
	}
	if !strings.HasPrefix(out, "gate container: seed module cache:") || !strings.Contains(out, "persisted through 3 attempts") {
		t.Errorf("output %q lacks the seed lead or the persisted count", out)
	}
}

// TestRunGateInContainer_SeedFlakeDeterministicNotRetried: deterministic
// seed failures are attempted once, log no retry and keep their disposition.
func TestRunGateInContainer_SeedFlakeDeterministicNotRetried(t *testing.T) {
	rows := []struct {
		name string
		err  error
		want gateDisposition
	}{
		{"checkout refusal", fmt.Errorf("%w: go.sum is not a regular file", gateiso.ErrSeedCheckout), gateCheckoutRefused},
		{"offline dns", errors.New("dial tcp: lookup proxy.golang.org: no such host"), gateUnavailable},
		{"proxy 404", errors.New("reading https://proxy.golang.org/x/@v/v9.mod: 404 Not Found"), gateUnavailable},
		{"seed deadline", errors.New("go mod download: signal: killed"), gateUnavailable},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			seedFlakeNoBackoff(t)
			calls := seedFlakeScript(t, r.err)
			var log strings.Builder
			_, disp, execs := seedFlakeRunGate(t, &log)
			if calls.n() != 1 || strings.Contains(log.String(), "gate_seed_retry") {
				t.Errorf("seed calls = %d, log:\n%s\nwant one call and no gate_seed_retry", calls.n(), log.String())
			}
			if disp != r.want || execs != 0 {
				t.Errorf("disp=%s execs=%d, want %s and no exec", disp, execs, r.want)
			}
		})
	}
}

// seedFlakeCancelSink cancels ctx the moment the gate_seed_retry line is
// written: the helper is then IN its backoff (approval condition 3).
type seedFlakeCancelSink struct {
	mu     sync.Mutex
	cancel context.CancelFunc
	logged bool
}

func (s *seedFlakeCancelSink) Write(p []byte) (int, error) {
	if strings.Contains(string(p), `"event":"gate_seed_retry"`) {
		s.mu.Lock()
		s.logged = true
		s.mu.Unlock()
		s.cancel()
	}
	return len(p), nil
}

// TestSeedModCacheWithRetry_ContextCancelledDuringBackoff: a ctx cancelled
// once the helper is in its (1h) backoff returns the seed error at once,
// without another attempt.
func TestSeedModCacheWithRetry_ContextCancelledDuringBackoff(t *testing.T) {
	seedFlakeBackoff(t, time.Hour)
	calls := seedFlakeScript(t, errors.New("read: connection reset by peer"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sink := &seedFlakeCancelSink{cancel: cancel}
	st := &gateIsolationState{logSink: sink}
	start := time.Now()
	err := st.seedModCacheWithRetry(ctx, t.TempDir(), seedFlakeCaches(t), nil, 2*time.Hour)
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("returned after %s, want an immediate return on cancel", took)
	}
	sink.mu.Lock()
	logged := sink.logged
	sink.mu.Unlock()
	if !logged {
		t.Fatalf("gate_seed_retry was not logged before the return: the cancel never landed in the backoff")
	}
	if err == nil || !strings.Contains(err.Error(), "connection reset by peer") || strings.Contains(err.Error(), "persisted through") {
		t.Errorf("err = %v, want the bare seed error", err)
	}
	if calls.n() != 1 {
		t.Errorf("seed calls = %d, want 1", calls.n())
	}
}

// TestSeedModCacheWithRetry_SharesSeedBudget: every attempt shares one budget.
func TestSeedModCacheWithRetry_SharesSeedBudget(t *testing.T) {
	t.Run("rerun gets the remainder", func(t *testing.T) {
		seedFlakeBackoff(t, time.Millisecond)
		calls := seedFlakeScript(t, errors.New("read: connection reset by peer"), nil)
		st := &gateIsolationState{logSink: io.Discard}
		if err := st.seedModCacheWithRetry(context.Background(), t.TempDir(), seedFlakeCaches(t), nil, gateSeedTimeout); err != nil {
			t.Fatalf("err = %v, want success on the re-run", err)
		}
		if len(calls.timeouts) != 2 || calls.timeouts[0] != gateSeedTimeout || calls.timeouts[1] >= gateSeedTimeout {
			t.Errorf("timeouts = %v, want [%s, <%s]", calls.timeouts, gateSeedTimeout, gateSeedTimeout)
		}
		for i, d := range calls.timeouts {
			if d <= 0 {
				t.Errorf("call %d got timeout %s, want > 0", i, d)
			}
		}
	})
	t.Run("budget under the backoff", func(t *testing.T) {
		seedFlakeBackoff(t, 10*time.Millisecond)
		calls := seedFlakeScript(t, errors.New("read: connection reset by peer"), nil)
		var log strings.Builder
		st := &gateIsolationState{logSink: &log}
		err := st.seedModCacheWithRetry(context.Background(), t.TempDir(), seedFlakeCaches(t), nil, time.Millisecond)
		if calls.n() != 1 {
			t.Errorf("seed calls = %d, want 1", calls.n())
		}
		// The pre-backoff check stops it before any retry is announced or
		// waited for (the post-wait floor would otherwise mask its absence).
		if strings.Contains(log.String(), "gate_seed_retry") {
			t.Errorf("a budget under the backoff still entered the backoff:\n%s", log.String())
		}
		if err == nil || !strings.Contains(err.Error(), "persisted through 1 attempts") {
			t.Errorf("err = %v, want the persisted error", err)
		}
	})
}

// TestSeedModCacheWithRetry_BudgetExhaustedBeforeRerun (approval condition
// 1): the pre-backoff check passes (budget left > backoff) but the backoff
// leaves less than the gateSeedMinAttempt floor, so the re-run is NOT
// called, and no call ever gets a timeout <= 0.
func TestSeedModCacheWithRetry_BudgetExhaustedBeforeRerun(t *testing.T) {
	const budget = 1500 * time.Millisecond
	seedFlakeBackoff(t, 600*time.Millisecond)
	calls := seedFlakeScript(t, errors.New("read: connection reset by peer"), nil)
	var log strings.Builder
	st := &gateIsolationState{logSink: &log}
	err := st.seedModCacheWithRetry(context.Background(), t.TempDir(), seedFlakeCaches(t), nil, budget)
	if !strings.Contains(log.String(), "gate_seed_retry") {
		t.Fatalf("the pre-backoff check refused; the fixture must reach the backoff:\n%s", log.String())
	}
	if calls.n() != 1 {
		t.Errorf("seed calls = %d (timeouts %v), want 1: the re-run must not start under the floor", calls.n(), calls.timeouts)
	}
	for i, d := range calls.timeouts {
		if d <= 0 {
			t.Errorf("call %d got timeout %s, want > 0", i, d)
		}
	}
	if err == nil || !strings.Contains(err.Error(), "persisted through 1 attempts") {
		t.Errorf("err = %v, want the persisted error", err)
	}
}

// TestSeedModCacheWithRetry_ResetFailureStops: a module cache that cannot be
// recreated stops the retry with the seed error and the reset reason.
func TestSeedModCacheWithRetry_ResetFailureStops(t *testing.T) {
	seedFlakeNoBackoff(t)
	seedErr := errors.New("read: connection reset by peer")
	calls := seedFlakeScript(t, seedErr, nil)
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	vc := &gateiso.VisibleCaches{GoModCache: filepath.Join(blocker, "gomodcache")}
	st := &gateIsolationState{logSink: io.Discard}
	err := st.seedModCacheWithRetry(context.Background(), t.TempDir(), vc, nil, gateSeedTimeout)
	if calls.n() != 1 {
		t.Errorf("seed calls = %d, want 1", calls.n())
	}
	if !errors.Is(err, seedErr) || !strings.Contains(fmt.Sprint(err), "reset module cache for re-run") {
		t.Errorf("err = %v, want the seed error wrapped with the reset reason", err)
	}
}

// TestSeedModCacheWithRetry_ContextCancelledDuringSeed: a ctx cancelled while
// the seed itself runs returns that seed error unchanged, with no retry line.
func TestSeedModCacheWithRetry_ContextCancelledDuringSeed(t *testing.T) {
	seedFlakeNoBackoff(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := seedFlakeScriptFn(t, func(int, *gateiso.VisibleCaches) error {
		cancel()
		return errors.New("read: connection reset by peer")
	})
	var log strings.Builder
	st := &gateIsolationState{logSink: &log}
	err := st.seedModCacheWithRetry(ctx, t.TempDir(), seedFlakeCaches(t), nil, gateSeedTimeout)
	if calls.n() != 1 || strings.Contains(log.String(), "gate_seed_retry") {
		t.Errorf("seed calls = %d, log:\n%s\nwant one call and no gate_seed_retry", calls.n(), log.String())
	}
	if err == nil || strings.Contains(err.Error(), "persisted through") {
		t.Errorf("err = %v, want the bare seed error", err)
	}
}
